package vmd

// Firecracker 与 jailer 的两个槽位（docs/firmware/hosts.md#节点组件）：firecracker/{a,b}/ 各放一对二进制与 release.json，current 是指向当前
// 槽位的符号链接。安装与上传走同一条路：整包按流写临时文件、边写边算摘要 → 长度与 SHA-256 对上 → 只解出包内
// 两个精确路径的普通文件（别的条目一概不落盘）→ 两个文件各自的长度与摘要 → ELF x86-64 → `--version` 自述 →
// 装进非活动槽位 → 原子切换 current。只接受官方整包地址；运行中的 VM 不受影响（jailer 启动时把二进制拷进
// chroot），下次启动才用新版本。

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// fcRelease 是一个槽位里装着的版本（slot/release.json）。
type fcRelease struct {
	Version     string     `json:"version"`
	SHA256      string     `json:"sha256"`
	Firecracker FileDigest `json:"firecracker"`
	Jailer      FileDigest `json:"jailer"`
	InstalledAt string     `json:"installed_at"`
}

var fcSlots = []string{"a", "b"}

// OfficialFirecrackerURL 是官方整包地址。
func OfficialFirecrackerURL(version, arch string) string {
	return "https://github.com/firecracker-microvm/firecracker/releases/download/v" + version +
		"/firecracker-v" + version + "-" + arch + ".tgz"
}

// firecrackerPaths 是官方整包里两个文件的精确路径。
func firecrackerPaths(version, arch string) (fc, jailer string) {
	dir := "release-v" + version + "-" + arch + "/"
	return dir + "firecracker-v" + version + "-" + arch, dir + "jailer-v" + version + "-" + arch
}

func validateFirecrackerArtifact(a FirecrackerArtifact, download bool) error {
	if !fcVersionRE.MatchString(a.Version) {
		return newErr(CodeInvalid, "Firecracker 版本须形如 1.17.0")
	}
	if a.Arch != nodeArch {
		return newErr(CodeInvalid, "Firecracker 架构须是 "+nodeArch)
	}
	if a.Size <= 0 || a.Size > maxFirecrackerTgz || !validSHA(a.SHA256) {
		return newErr(CodeInvalid, "Firecracker 整包的长度或 SHA-256 不合法")
	}
	fcPath, jailerPath := firecrackerPaths(a.Version, a.Arch)
	for _, f := range []struct {
		d    FileDigest
		want string
	}{{a.Firecracker, fcPath}, {a.Jailer, jailerPath}} {
		if f.d.Path != f.want {
			return newErr(CodeInvalid, "包内文件路径须是 "+f.want)
		}
		if f.d.Size <= 0 || f.d.Size > maxFirecrackerFile || !validSHA(f.d.SHA256) {
			return newErr(CodeInvalid, "包内文件的长度或 SHA-256 不合法")
		}
	}
	if download && a.URL != OfficialFirecrackerURL(a.Version, a.Arch) {
		return newErr(CodeInvalid, "只接受 Firecracker 官方整包地址 "+OfficialFirecrackerURL(a.Version, a.Arch))
	}
	return nil
}

func currentSlotName(l layout) string {
	target, err := os.Readlink(l.fcCurrent())
	if err != nil {
		return ""
	}
	name := filepath.Base(target)
	for _, s := range fcSlots {
		if s == name {
			return name
		}
	}
	return ""
}

func slotRelease(l layout, name string) *fcRelease {
	var rel fcRelease
	if err := readJSON(filepath.Join(l.fcSlot(name), "release.json"), &rel); err != nil || rel.Version == "" {
		return nil
	}
	return &rel
}

// currentFirecracker 是当前槽位的目录与版本（没装回空串）。
func currentFirecracker(l layout) (dir, version string) {
	name := currentSlotName(l)
	if name == "" {
		return "", ""
	}
	rel := slotRelease(l, name)
	if rel == nil {
		return "", ""
	}
	return l.fcSlot(name), rel.Version
}

func firecrackerState(l layout) FirecrackerState {
	cur := currentSlotName(l)
	st := FirecrackerState{Slots: []FirecrackerSlot{}}
	for _, name := range fcSlots {
		slot := FirecrackerSlot{Name: name, Current: name == cur}
		if rel := slotRelease(l, name); rel != nil {
			slot.Version = rel.Version
			if slot.Current {
				st.Current = rel.Version
			}
		}
		st.Slots = append(st.Slots, slot)
	}
	return st
}

// installFirecracker 装一个 Firecracker 版本：body 为 nil 时节点直连官方地址下载，否则 body 就是官方整包。
func (s *Server) installFirecracker(ctx context.Context, a FirecrackerArtifact, body io.Reader) (*FirecrackerState, error) {
	if err := validateFirecrackerArtifact(a, body == nil); err != nil {
		return nil, err
	}
	s.fcMu.Lock()
	defer s.fcMu.Unlock()
	l := s.layout()
	// 同一个包已在当前槽位：什么都不做；已在非活动槽位：只切换。
	cur := currentSlotName(l)
	for _, name := range fcSlots {
		rel := slotRelease(l, name)
		if rel == nil || rel.Version != a.Version || rel.SHA256 != a.SHA256 {
			continue
		}
		if name != cur {
			if err := switchSlot(l, name); err != nil {
				return nil, sysErr("切换 Firecracker 槽位", err)
			}
			s.log.Info("firecracker 切换槽位", "slot", name, "version", a.Version)
		}
		if body != nil {
			io.Copy(io.Discard, io.LimitReader(body, a.Size+1))
		}
		st := firecrackerState(l)
		return &st, nil
	}
	start := s.sys.Now()
	tgz, err := s.fetchToTemp(ctx, l, "fc-*.tgz", a.URL, body, a.Size, a.SHA256, "Firecracker 整包")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tgz)
	staging, err := os.MkdirTemp(l.fcDir(), ".staging-")
	if err != nil {
		return nil, sysErr("建暂存目录", err)
	}
	defer os.RemoveAll(staging)
	if err := extractFirecracker(tgz, staging, a); err != nil {
		return nil, err
	}
	for _, f := range []struct{ name, what string }{{"firecracker", "firecracker"}, {"jailer", "jailer"}} {
		p := filepath.Join(staging, f.name)
		if err := checkELFx86(p, f.what); err != nil {
			return nil, err
		}
		if err := os.Chmod(p, 0o755); err != nil {
			return nil, sysErr("设置权限", err)
		}
		if err := selfReport(ctx, s.sys, p, f.what, a.Version); err != nil {
			return nil, err
		}
	}
	rel := fcRelease{Version: a.Version, SHA256: a.SHA256, Firecracker: a.Firecracker, Jailer: a.Jailer, InstalledAt: s.now()}
	if err := writeJSON0600(filepath.Join(staging, "release.json"), rel); err != nil {
		return nil, sysErr("写槽位清单", err)
	}
	if err := os.Chmod(staging, 0o755); err != nil {
		return nil, sysErr("设置权限", err)
	}
	target := "a"
	if cur == "a" {
		target = "b"
	}
	if err := os.RemoveAll(l.fcSlot(target)); err != nil {
		return nil, sysErr("清空非活动槽位", err)
	}
	if err := os.Rename(staging, l.fcSlot(target)); err != nil {
		return nil, sysErr("装入槽位", err)
	}
	if err := switchSlot(l, target); err != nil {
		return nil, sysErr("切换 Firecracker 槽位", err)
	}
	s.log.Info("firecracker 已安装", "slot", target, "version", a.Version, "bytes", a.Size, "duration_ms", s.sys.Now().Sub(start).Milliseconds())
	st := firecrackerState(l)
	return &st, nil
}

// switchSlot 原子地把 current 指向 name。
func switchSlot(l layout, name string) error {
	tmp := l.fcCurrent() + ".new"
	os.Remove(tmp)
	if err := os.Symlink(name, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, l.fcCurrent())
}

// extractFirecracker 从已核对过摘要的整包里只解出两个精确路径的普通文件到 dir/{firecracker,jailer}，并核对它们
// 各自的长度与摘要。越界路径、同名条目重复、目标条目不是普通文件（符号链接、硬链接……）一律拒绝。
func extractFirecracker(tgzPath, dir string, a FirecrackerArtifact) error {
	f, err := os.Open(tgzPath)
	if err != nil {
		return sysErr("打开整包", err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return newErr(CodeArtifactInvalid, "整包不是 gzip")
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	want := map[string]struct {
		out string
		d   FileDigest
	}{
		a.Firecracker.Path: {"firecracker", a.Firecracker},
		a.Jailer.Path:      {"jailer", a.Jailer},
	}
	seen := map[string]bool{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return newErr(CodeArtifactInvalid, "整包不是合法的 tar")
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		clean := path.Clean(name)
		if strings.HasPrefix(name, "/") || clean == ".." || strings.HasPrefix(clean, "../") {
			return newErr(CodeArtifactInvalid, "整包里有越界路径")
		}
		w, ok := want[clean]
		if !ok {
			continue
		}
		if seen[clean] {
			return newErr(CodeArtifactInvalid, "整包里 "+clean+" 出现了不止一次")
		}
		seen[clean] = true
		if hdr.Typeflag != tar.TypeReg {
			return newErr(CodeArtifactInvalid, "整包里的 "+clean+" 不是普通文件")
		}
		if hdr.Size != w.d.Size {
			return newErr(CodeDigestMismatch, fmt.Sprintf("%s 长度不对：清单 %d 字节，包内 %d 字节", clean, w.d.Size, hdr.Size))
		}
		out, err := os.OpenFile(filepath.Join(dir, w.out), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
		if err != nil {
			return sysErr("写暂存文件", err)
		}
		d := newDigest()
		_, err = io.Copy(io.MultiWriter(out, d), io.LimitReader(tr, w.d.Size+1))
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return newErr(CodeArtifactInvalid, "解包 "+clean+" 失败")
		}
		if err := d.check(clean+" ", w.d.Size, w.d.SHA256); err != nil {
			return err
		}
	}
	for p := range want {
		if !seen[p] {
			return newErr(CodeArtifactInvalid, "整包里没有 "+p)
		}
	}
	return nil
}

// fetchToTemp 把制品按流写进临时文件并核对长度与摘要：body 为 nil 时从 url 下载（读停滞即放弃）。回临时文件路径。
func (s *Server) fetchToTemp(ctx context.Context, l layout, pattern, url string, body io.Reader, size int64, sha, what string) (string, error) {
	src, done, err := s.openSource(ctx, url, body)
	if err != nil {
		return "", err
	}
	defer done()
	tmp, err := tmpFile(l, pattern)
	if err != nil {
		return "", sysErr("建临时文件", err)
	}
	d := newDigest()
	_, err = io.Copy(io.MultiWriter(tmp, d), io.LimitReader(src, size+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp.Name())
		return "", s.readErr(body == nil, what, err)
	}
	if err := d.check(what, size, sha); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	return tmp.Name(), nil
}

// openSource 给出制品字节流：上传即请求体；下载即节点直连 url（带读停滞看门狗）。done 收尾。
func (s *Server) openSource(ctx context.Context, url string, body io.Reader) (io.Reader, func(), error) {
	if body != nil {
		return body, func() {}, nil
	}
	dctx, cancel := context.WithCancel(ctx)
	rc, err := s.sys.Download(dctx, url)
	if err != nil {
		cancel()
		return nil, nil, newErr(CodeDownloadFailed, "节点直连下载失败："+oneLine(err.Error(), 200))
	}
	idle := newIdleReader(rc, downloadIdle, cancel)
	return idle, func() { idle.stop(); rc.Close(); cancel() }, nil
}

// readErr 把读制品流时的错折成错误码：下载断了是 artifact_download_failed，上传断了是 vm_invalid。
func (s *Server) readErr(download bool, what string, err error) error {
	var ve *Error
	if errors.As(err, &ve) {
		return ve
	}
	if download {
		return newErr(CodeDownloadFailed, what+"下载中断："+oneLine(err.Error(), 200))
	}
	return newErr(CodeInvalid, what+"上传中断："+oneLine(err.Error(), 200))
}
