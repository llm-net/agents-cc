package vmd_test

// Firecracker 槽位与 VM 镜像的安装 / 上传：摘要核对、解包守卫（路径白名单、非普通文件、越界、重复）、ELF 架构、
// 自述版本、ext4 与版本标记、gzip 炸弹、槽位切换与幂等、镜像保留两版与删除闸、上传停滞放弃（不永远占着锁）。

import (
	"archive/tar"
	"bytes"
	"debug/elf"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/vmd"
	"github.com/llm-net/llm-gate/firmware/internal/vmd/vmdtest"
)

func uploadFC(t *testing.T, h http.Handler, a vmd.FirecrackerArtifact, body []byte) (int, string) {
	t.Helper()
	rec := vmdtest.Do(h, http.MethodPut, "/v1/firecracker/upload?artifact="+vmdtest.ArtifactParam(a), bytes.NewReader(body))
	if rec.Code == 200 {
		return 200, ""
	}
	code, _ := errCode(t, rec.Body.Bytes())
	return rec.Code, code
}

func TestFirecrackerInstallDownloadAndSlots(t *testing.T) {
	tgz1, a1 := vmdtest.FirecrackerRelease("1.16.0")
	tgz2, a2 := vmdtest.FirecrackerRelease("1.17.0")
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true, Node: vmdtest.Options{Downloads: map[string][]byte{a1.URL: tgz1, a2.URL: tgz2}}})
	h := srv.Handler()
	install := func(a vmd.FirecrackerArtifact) (int, vmd.FirecrackerState, string) {
		rec := vmdtest.DoJSON(h, http.MethodPost, "/v1/firecracker/install", a)
		if rec.Code != 200 {
			code, _ := errCode(t, rec.Body.Bytes())
			return rec.Code, vmd.FirecrackerState{}, code
		}
		return 200, decode[vmd.FirecrackerState](t, rec.Body.Bytes()), ""
	}
	st := decode[vmd.FirecrackerState](t, vmdtest.Do(h, http.MethodGet, "/v1/firecracker", nil).Body.Bytes())
	if st.Current != "" || len(st.Slots) != 2 {
		t.Fatalf("初始槽位 = %+v", st)
	}
	code, st, _ := install(a1)
	if code != 200 || st.Current != "1.16.0" || !st.Slots[0].Current || st.Slots[0].Version != "1.16.0" {
		t.Fatalf("装 1.16.0 = %d %+v", code, st)
	}
	// 装进非活动槽位再切换；只解出两个文件（包里的其他工具与指向包外的符号链接不落盘）。
	code, st, _ = install(a2)
	if code != 200 || st.Current != "1.17.0" || !st.Slots[1].Current || st.Slots[0].Version != "1.16.0" {
		t.Fatalf("装 1.17.0 = %d %+v", code, st)
	}
	if tree := f.Tree(vmd.DefaultStateDir + "/firecracker/b"); strings.Join(tree, ",") != "firecracker,jailer,release.json" {
		t.Fatalf("槽位 b = %v", tree)
	}
	if target, _ := os.Readlink(f.Path(vmd.DefaultStateDir + "/firecracker/current")); target != "b" {
		t.Fatalf("current → %s", target)
	}
	if st, _ := os.Stat(f.Path(vmd.DefaultStateDir + "/firecracker/b/jailer")); st.Mode().Perm() != 0o755 {
		t.Fatalf("jailer 权限 = %v", st.Mode())
	}
	// 同一个包再装：不再下载；装回旧版本：它还在非活动槽位里，只切换。
	f.ResetCommands()
	if code, st, _ = install(a2); code != 200 || st.Current != "1.17.0" {
		t.Fatalf("重装 = %d %+v", code, st)
	}
	if code, st, _ = install(a1); code != 200 || st.Current != "1.16.0" || !st.Slots[0].Current {
		t.Fatalf("切回 = %d %+v", code, st)
	}
	for _, c := range f.Commands() {
		if strings.HasPrefix(c, "GET ") {
			t.Fatalf("已有的包不该再下载：%s", c)
		}
	}
	// 只接受官方整包地址；下载失败是 artifact_download_failed（设备据此改走中转）。
	bad := a2
	bad.URL = "https://mirror.example/firecracker.tgz"
	if code, _, ec := install(bad); code != 400 || ec != vmd.CodeInvalid {
		t.Fatalf("非官方地址 = %d %s", code, ec)
	}
	_, a3 := vmdtest.FirecrackerRelease("1.18.0")
	if code, _, ec := install(a3); code != 502 || ec != vmd.CodeDownloadFailed {
		t.Fatalf("下载失败 = %d %s", code, ec)
	}
	if left, _ := os.ReadDir(f.Path(vmd.DefaultStateDir + "/tmp")); len(left) != 0 {
		t.Fatalf("临时文件没收：%v", left)
	}
}

func TestFirecrackerUploadGuards(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true})
	h := srv.Handler()
	const v = "1.17.0"
	dir := "release-v" + v + "-x86_64/"
	fc, jailer := vmdtest.FirecrackerBinary("firecracker", v), vmdtest.FirecrackerBinary("jailer", v)
	good := []vmdtest.TarEntry{{Name: dir + "firecracker-v" + v + "-x86_64", Body: fc}, {Name: dir + "jailer-v" + v + "-x86_64", Body: jailer}}
	cases := []struct {
		name    string
		entries []vmdtest.TarEntry
		fc, jl  []byte
		mut     func(a *vmd.FirecrackerArtifact)
		status  int
		code    string
	}{
		{name: "整包摘要不对", entries: good, mut: func(a *vmd.FirecrackerArtifact) { a.SHA256 = strings.Repeat("0", 64) }, status: 400, code: vmd.CodeDigestMismatch},
		{name: "整包长度不对", entries: good, mut: func(a *vmd.FirecrackerArtifact) { a.Size-- }, status: 400, code: vmd.CodeDigestMismatch},
		{name: "包内文件摘要不对", entries: good, mut: func(a *vmd.FirecrackerArtifact) { a.Jailer.SHA256 = strings.Repeat("1", 64) }, status: 400, code: vmd.CodeDigestMismatch},
		{name: "缺 jailer", entries: good[:1], status: 400, code: vmd.CodeArtifactInvalid},
		{name: "目标是符号链接", entries: []vmdtest.TarEntry{good[0], {Name: dir + "jailer-v" + v + "-x86_64", Type: tar.TypeSymlink, Linkname: "/bin/sh"}}, status: 400, code: vmd.CodeArtifactInvalid},
		{name: "目标是硬链接", entries: []vmdtest.TarEntry{good[0], {Name: dir + "jailer-v" + v + "-x86_64", Type: tar.TypeLink, Linkname: dir + "firecracker-v" + v + "-x86_64"}}, status: 400, code: vmd.CodeArtifactInvalid},
		{name: "重复条目", entries: append(append([]vmdtest.TarEntry{}, good...), good[1]), status: 400, code: vmd.CodeArtifactInvalid},
		{name: "越界路径", entries: append([]vmdtest.TarEntry{{Name: "../../etc/cron.d/x", Body: []byte("x")}}, good...), status: 400, code: vmd.CodeArtifactInvalid},
		{name: "绝对路径", entries: append([]vmdtest.TarEntry{{Name: "/etc/passwd", Body: []byte("x")}}, good...), status: 400, code: vmd.CodeArtifactInvalid},
		{name: "ELF 架构不对", fc: append(vmdtest.ELF(elf.EM_AARCH64, elf.ET_EXEC), []byte("\nfake-firecracker:firecracker:"+v+"\n")...), status: 400, code: vmd.CodeArtifactInvalid},
		{name: "不是 ELF", fc: []byte("#!/bin/sh\necho Firecracker v" + v + "\n"), status: 400, code: vmd.CodeArtifactInvalid},
		{name: "自述版本不符", jl: vmdtest.FirecrackerBinary("jailer", "1.16.0"), status: 400, code: vmd.CodeArtifactInvalid},
		{name: "版本串不对", entries: good, mut: func(a *vmd.FirecrackerArtifact) { a.Version = "v1.17" }, status: 400, code: vmd.CodeInvalid},
		{name: "架构不对", entries: good, mut: func(a *vmd.FirecrackerArtifact) { a.Arch = "aarch64" }, status: 400, code: vmd.CodeInvalid},
		{name: "包内路径不对", entries: good, mut: func(a *vmd.FirecrackerArtifact) { a.Firecracker.Path = "firecracker" }, status: 400, code: vmd.CodeInvalid},
	}
	for _, c := range cases {
		entries, fcb, jlb := c.entries, fc, jailer
		if c.fc != nil || c.jl != nil {
			if c.fc != nil {
				fcb = c.fc
			}
			if c.jl != nil {
				jlb = c.jl
			}
			entries = []vmdtest.TarEntry{{Name: dir + "firecracker-v" + v + "-x86_64", Body: fcb}, {Name: dir + "jailer-v" + v + "-x86_64", Body: jlb}}
		}
		tgz := vmdtest.Tgz(entries)
		a := vmdtest.ArtifactFor(v, tgz, fcb, jlb)
		if c.mut != nil {
			c.mut(&a)
		}
		if status, code := uploadFC(t, h, a, tgz); status != c.status || code != c.code {
			t.Fatalf("%s: %d %s，要 %d %s", c.name, status, code, c.status, c.code)
		}
	}
	for _, p := range []string{"/etc/passwd", "/etc/cron.d/x"} {
		if _, err := os.Stat(f.Path(p)); err == nil {
			t.Fatalf("越界条目落了盘：%s", p)
		}
	}
	if st := decode[vmd.FirecrackerState](t, vmdtest.Do(h, http.MethodGet, "/v1/firecracker", nil).Body.Bytes()); st.Current != "" {
		t.Fatalf("失败的上传不该装上：%+v", st)
	}
	if left, _ := os.ReadDir(f.Path(vmd.DefaultStateDir + "/tmp")); len(left) != 0 {
		t.Fatalf("临时文件没收：%v", left)
	}
	if left := f.Tree(vmd.DefaultStateDir + "/firecracker"); len(left) != 0 {
		t.Fatalf("暂存目录没收：%v", left)
	}
	// artifact 参数本身不合法。
	if rec := vmdtest.Do(h, http.MethodPut, "/v1/firecracker/upload?artifact=%%%", nil); rec.Code != 400 {
		t.Fatalf("坏参数 = %d", rec.Code)
	}
	tgz, a := vmdtest.FirecrackerRelease(v)
	if status, _ := uploadFC(t, h, a, tgz); status != 200 {
		t.Fatalf("正常上传 = %d", status)
	}
}

func TestImageInstallUploadPruneDelete(t *testing.T) {
	k1, r1, a1 := vmdtest.ImageParts(imgV1)
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true, Node: vmdtest.Options{Downloads: map[string][]byte{a1.Kernel.URL: k1, a1.Rootfs.URL: r1}}})
	h := srv.Handler()
	// 在线安装：两部分一起下、解压核对入库；rootfs 稀疏写。
	rec := vmdtest.DoJSON(h, http.MethodPost, "/v1/images/install", a1)
	if rec.Code != 200 {
		t.Fatalf("安装镜像 = %d %s", rec.Code, rec.Body)
	}
	im := decode[vmd.Image](t, rec.Body.Bytes())
	if !im.Complete || im.Version != imgV1 || im.KernelBytes != a1.Kernel.Size || im.RootfsBytes != a1.Rootfs.Size || len(im.Parts) != 2 {
		t.Fatalf("镜像 = %+v", im)
	}
	rootfs := f.Path(vmd.DefaultStateDir + "/images/" + imgV1 + "/rootfs.ext4")
	if raw, _ := os.ReadFile(rootfs); !bytes.Equal(raw, vmdtest.Rootfs(imgV1)) {
		t.Fatal("rootfs 内容不对")
	}
	if st, _ := os.Stat(f.Path(vmd.DefaultStateDir + "/images/" + imgV1 + "/vmlinux")); st.Mode().Perm() != 0o644 {
		t.Fatalf("内核权限 = %v", st.Mode())
	}

	// 离线上传：一次一部分，只到了一部分时是半截。
	upload := func(a vmd.ImageArtifact, part string, body []byte) (int, vmd.Image, string) {
		rec := vmdtest.Do(h, http.MethodPut, "/v1/images/upload?part="+part+"&artifact="+vmdtest.ArtifactParam(a), bytes.NewReader(body))
		if rec.Code != 200 {
			code, _ := errCode(t, rec.Body.Bytes())
			return rec.Code, vmd.Image{}, code
		}
		return 200, decode[vmd.Image](t, rec.Body.Bytes()), ""
	}
	k2, r2, a2 := vmdtest.ImageParts(imgV2)
	if code, im, _ := upload(a2, "kernel", k2); code != 200 || im.Complete || strings.Join(im.Parts, ",") != "kernel" {
		t.Fatalf("上传内核 = %d %+v", code, im)
	}
	list := decode[vmd.ImageList](t, vmdtest.Do(h, http.MethodGet, "/v1/images", nil).Body.Bytes())
	if len(list.Images) != 2 || list.Images[0].Version != imgV2 || list.Images[0].Complete {
		t.Fatalf("列表 = %+v", list)
	}
	if code, _, ec := upload(a2, "initrd", k2); code != 400 || ec != vmd.CodeInvalid {
		t.Fatalf("坏 part = %d %s", code, ec)
	}
	if code, im, _ := upload(a2, "rootfs", r2); code != 200 || !im.Complete {
		t.Fatalf("上传 rootfs = %d %+v", code, im)
	}
	// 同一部分再传：幂等。
	if code, im, _ := upload(a2, "rootfs", r2); code != 200 || !im.Complete {
		t.Fatalf("重传 = %d %+v", code, im)
	}
	// 同版本不同内容：拒绝。
	_, _, other := vmdtest.ImagePartsFrom(imgV2, vmdtest.Kernel(), append(vmdtest.Rootfs(imgV2), 1))
	if code, _, ec := upload(other, "kernel", k2); code != 400 || ec != vmd.CodeInvalid {
		t.Fatalf("同版本不同内容 = %d %s", code, ec)
	}

	// 第三个完整版本进来：只留最近两个。
	k3, r3, a3 := vmdtest.ImageParts(imgV3)
	upload(a3, "kernel", k3)
	upload(a3, "rootfs", r3)
	list = decode[vmd.ImageList](t, vmdtest.Do(h, http.MethodGet, "/v1/images", nil).Body.Bytes())
	if len(list.Images) != 2 || list.Images[0].Version != imgV3 || list.Images[1].Version != imgV2 {
		t.Fatalf("清理后 = %+v", list)
	}

	// 删除：能删非唯一的完整版本，唯一的不删；不存在 404；版本串不合法 400。
	if rec := vmdtest.Do(h, http.MethodDelete, "/v1/images/"+imgV2, nil); rec.Code != 204 {
		t.Fatalf("删除 = %d %s", rec.Code, rec.Body)
	}
	rec = vmdtest.Do(h, http.MethodDelete, "/v1/images/"+imgV3, nil)
	if code, _ := errCode(t, rec.Body.Bytes()); rec.Code != 409 || code != vmd.CodeImageInUse {
		t.Fatalf("删唯一版本 = %d %s", rec.Code, rec.Body)
	}
	if rec := vmdtest.Do(h, http.MethodDelete, "/v1/images/"+imgV1, nil); rec.Code != 404 {
		t.Fatalf("删不存在的 = %d", rec.Code)
	}
	if rec := vmdtest.Do(h, http.MethodDelete, "/v1/images/latest", nil); rec.Code != 400 {
		t.Fatalf("坏版本串 = %d", rec.Code)
	}
	// 半截的可以删。
	kx, _, ax := vmdtest.ImageParts("2611011200-0000")
	upload(ax, "kernel", kx)
	if rec := vmdtest.Do(h, http.MethodDelete, "/v1/images/2611011200-0000", nil); rec.Code != 204 {
		t.Fatalf("删半截 = %d", rec.Code)
	}
}

func TestImageShapeGuards(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true})
	h := srv.Handler()
	const v = "2612011200-aaaa"
	up := func(a vmd.ImageArtifact, part string, body []byte) (int, string) {
		rec := vmdtest.Do(h, http.MethodPut, "/v1/images/upload?part="+part+"&artifact="+vmdtest.ArtifactParam(a), bytes.NewReader(body))
		if rec.Code == 200 {
			return 200, ""
		}
		code, _ := errCode(t, rec.Body.Bytes())
		return rec.Code, code
	}
	noMagic := vmdtest.Rootfs(v)
	noMagic[1080], noMagic[1081] = 0, 0
	cases := []struct {
		name   string
		kernel []byte
		rootfs []byte
		part   string
		mut    func(a *vmd.ImageArtifact)
		status int
		code   string
	}{
		{name: "内核不是 x86-64", kernel: vmdtest.ELF(elf.EM_AARCH64, elf.ET_EXEC), part: "kernel", status: 400, code: vmd.CodeArtifactInvalid},
		{name: "内核不是 ELF", kernel: []byte("MZ bzImage"), part: "kernel", status: 400, code: vmd.CodeArtifactInvalid},
		{name: "rootfs 不是 ext4", rootfs: noMagic, part: "rootfs", status: 400, code: vmd.CodeArtifactInvalid},
		{name: "rootfs 版本标记不对", rootfs: vmdtest.Rootfs("2612011200-bbbb"), part: "rootfs", status: 400, code: vmd.CodeArtifactInvalid},
		{name: "压缩包摘要不对", part: "rootfs", mut: func(a *vmd.ImageArtifact) { a.Rootfs.GzSHA256 = strings.Repeat("a", 64) }, status: 400, code: vmd.CodeDigestMismatch},
		{name: "解压后摘要不对", part: "kernel", mut: func(a *vmd.ImageArtifact) { a.Kernel.SHA256 = strings.Repeat("b", 64) }, status: 400, code: vmd.CodeDigestMismatch},
		// 解压后的长度写小了（gzip 炸弹）：读到上限即停，长度对不上。
		{name: "解压超长", part: "rootfs", mut: func(a *vmd.ImageArtifact) { a.Rootfs.Size = 4096 }, status: 400, code: vmd.CodeDigestMismatch},
		{name: "版本串不对", part: "kernel", mut: func(a *vmd.ImageArtifact) { a.Version = "../../etc" }, status: 400, code: vmd.CodeInvalid},
		{name: "架构不对", part: "kernel", mut: func(a *vmd.ImageArtifact) { a.Arch = "aarch64" }, status: 400, code: vmd.CodeInvalid},
	}
	for _, c := range cases {
		kernel, rootfs := vmdtest.Kernel(), vmdtest.Rootfs(v)
		if c.kernel != nil {
			kernel = c.kernel
		}
		if c.rootfs != nil {
			rootfs = c.rootfs
		}
		kgz, rgz, a := vmdtest.ImagePartsFrom(v, kernel, rootfs)
		if c.mut != nil {
			c.mut(&a)
		}
		body := kgz
		if c.part == "rootfs" {
			body = rgz
		}
		if status, code := up(a, c.part, body); status != c.status || code != c.code {
			t.Fatalf("%s: %d %s，要 %d %s", c.name, status, code, c.status, c.code)
		}
	}
	// 不是 gzip。
	_, _, a := vmdtest.ImageParts(v)
	a.Kernel.GzSize = 5
	a.Kernel.GzSHA256 = "a25c6a1d3f0b1bb9a0a4f5fd0e2f0e71f2ef3fb2c2f6d28c9f44ab0b6a1d3b36"
	if status, code := up(a, "kernel", []byte("hello")); status != 400 || (code != vmd.CodeDigestMismatch && code != vmd.CodeArtifactInvalid) {
		t.Fatalf("不是 gzip = %d %s", status, code)
	}
	if left, _ := os.ReadDir(f.Path(vmd.DefaultStateDir + "/tmp")); len(left) != 0 {
		t.Fatalf("临时文件没收：%v", left)
	}
	for _, im := range decode[vmd.ImageList](t, vmdtest.Do(h, http.MethodGet, "/v1/images", nil).Body.Bytes()).Images {
		if len(im.Parts) != 0 || im.Complete {
			t.Fatalf("失败的上传不该入库：%+v", im)
		}
	}
}

// 上传停住（连接还在、字节不来）：UploadIdle 之后放弃这次上传，fcMu / imgMu 放开，后面的上传照常。走真的 HTTP 连接：
// 读停滞靠连接的读截止时间打断。
func TestUploadStallIsAbandoned(t *testing.T) {
	srv, _ := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true, UploadIdle: 300 * time.Millisecond})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	tgz, fa := vmdtest.FirecrackerRelease("1.17.0")
	kernel, _, ia := vmdtest.ImageParts(imgV1)
	for _, c := range []struct {
		name, path string
		body       []byte
	}{
		{"firecracker", "/v1/firecracker/upload?artifact=" + vmdtest.ArtifactParam(fa), tgz},
		{"image", "/v1/images/upload?part=kernel&artifact=" + vmdtest.ArtifactParam(ia), kernel},
	} {
		pr, pw := io.Pipe()
		// 先于 ts.Close 关掉（defer 后进先出）：出错时不让停住的连接把 ts.Close 卡住。
		defer pw.Close()
		stalled := make(chan int, 1)
		go func() {
			req, _ := http.NewRequest(http.MethodPut, ts.URL+c.path, pr)
			resp, err := ts.Client().Do(req)
			if err != nil {
				stalled <- -1
				return
			}
			resp.Body.Close()
			stalled <- resp.StatusCode
		}()
		if _, err := pw.Write(c.body[:64]); err != nil {
			t.Fatal(err)
		}
		// 停住的那条放弃后，同一把锁后面的上传做得完。
		time.Sleep(100 * time.Millisecond)
		done := make(chan int, 1)
		go func() {
			req, _ := http.NewRequest(http.MethodPut, ts.URL+c.path, bytes.NewReader(c.body))
			resp, err := ts.Client().Do(req)
			if err != nil {
				done <- -1
				return
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			done <- resp.StatusCode
		}()
		select {
		case code := <-stalled:
			if code != -1 && code != http.StatusBadRequest {
				t.Fatalf("%s：停住的上传 = %d", c.name, code)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s：停住的上传一直没被放弃", c.name)
		}
		select {
		case code := <-done:
			if code != http.StatusOK {
				t.Fatalf("%s：后面的上传 = %d", c.name, code)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s：后面的上传被停住的那条卡住了", c.name)
		}
		pw.Close()
	}
}
