package vmd

// 纯函数与小部件：稀疏写、跨块的版本标记扫描、路由与 DNS 解析、网段挑选、OpenSSH 私钥解析、环形日志、
// /proc 的状态与 cgroup 解析；以及真 OSSystem 的两处安全边界：DialAPI 只连 VM 自己 uid 的 socket（不跟随符号链接、
// 核对对端），RunUntrusted 以空环境与一次性 uid 跑程序。

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestSparseWriter(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "img"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	data := make([]byte, 8<<20)
	copy(data[5000:], "hello")
	data[len(data)-1] = 1
	w := &sparseWriter{f: f}
	// 以不对齐的小块写进去。
	for off := 0; off < len(data); off += 3001 {
		end := min(off+3001, len(data))
		if _, err := w.Write(data[off:end]); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.finish(); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(f.Name())
	if !bytes.Equal(got, data) {
		t.Fatal("稀疏写读回的内容不对")
	}
	var st syscall.Stat_t
	if err := syscall.Stat(f.Name(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Blocks*512 >= int64(len(data))/2 {
		t.Fatalf("全零块不该占盘：%d 字节", st.Blocks*512)
	}
	// 结尾全零也要截到最终长度。
	g, _ := os.Create(filepath.Join(t.TempDir(), "tail"))
	defer g.Close()
	w = &sparseWriter{f: g}
	w.Write(make([]byte, 10000))
	w.finish()
	if st, _ := g.Stat(); st.Size() != 10000 {
		t.Fatalf("长度 = %d", st.Size())
	}
}

func TestMarkerScanner(t *testing.T) {
	marker := imageMarker("2609291200-ab12")
	stream := append(bytes.Repeat([]byte{0}, 1000), []byte(marker)...)
	stream = append(stream, bytes.Repeat([]byte{1}, 500)...)
	for chunk := 1; chunk <= len(marker)+2; chunk++ {
		m := newMarkerScanner(marker)
		for off := 0; off < len(stream); off += chunk {
			m.Write(stream[off:min(off+chunk, len(stream))])
		}
		if !m.found {
			t.Fatalf("块长 %d 时没认出标记", chunk)
		}
	}
	m := newMarkerScanner(marker)
	m.Write([]byte(imageMarker("2609291200-ab13")))
	if m.found {
		t.Fatal("别的版本的标记不该算")
	}
}

func TestRoutesDNSAndSubnet(t *testing.T) {
	sys := &rootSys{root: t.TempDir()}
	write := func(p, s string) {
		os.MkdirAll(filepath.Dir(filepath.Join(sys.root, p)), 0o755)
		os.WriteFile(filepath.Join(sys.root, p), []byte(s), 0o644)
	}
	write(routePath, "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n"+
		"eth0\t00000000\t0100000A\t0003\t0\t0\t100\t00000000\t0\t0\t0\n"+ // 默认路由：不算
		"eth0\t0000E70A\t00000000\t0001\t0\t0\t100\t0000FFFF\t0\t0\t0\n"+ // 10.231.0.0/16
		"llmgate-vm0\t00FA1EAC\t00000000\t0001\t0\t0\t0\t00FFFFFF\t0\t0\t0\n") // 本网桥：不算
	routes := nodeRoutes(sys)
	if len(routes) != 1 || routes[0].String() != "10.231.0.0/16" {
		t.Fatalf("路由 = %v", routes)
	}
	if got, err := chooseSubnet(sys); err != nil || got != "172.30.250.0/24" {
		t.Fatalf("挑网段 = %s %v", got, err)
	}
	if err := validateSettingsSubnet(sys, "10.231.5.0/24"); err == nil {
		t.Fatal("重叠的网段应被拒")
	}
	if err := validateSettingsSubnet(sys, "172.30.250.0/24"); err != nil {
		t.Fatalf("本网桥上的旧网段不算冲突：%v", err)
	}
	write("/run/systemd/resolve/resolv.conf", "# resolved\nnameserver 127.0.0.53\nnameserver fe80::1\nnameserver 192.168.1.1\nnameserver 192.168.1.1\nnameserver 8.8.8.8\nnameserver 9.9.9.9\n")
	write("/etc/resolv.conf", "nameserver 127.0.0.53\n")
	if got := strings.Join(resolvers(sys), ","); got != "192.168.1.1,8.8.8.8" {
		t.Fatalf("DNS = %s", got)
	}
	os.Remove(filepath.Join(sys.root, "/run/systemd/resolve/resolv.conf"))
	write("/etc/resolv.conf", "nameserver 127.0.0.53\n")
	if got := resolvers(sys); len(got) != 0 {
		t.Fatalf("只有本机桩时不下发 DNS：%v", got)
	}
	n, gw, err := parseSubnet("10.77.3.9/20")
	if err != nil || n.String() != "10.77.0.0/20" || gw.String() != "10.77.0.1" || hostCount(n) != 4093 {
		t.Fatalf("网段 = %v %v %v", n, gw, err)
	}
	if guestMAC(hostIP(n, 2)) != "06:00:0a:4d:00:02" {
		t.Fatalf("MAC = %s", guestMAC(hostIP(n, 2)))
	}
}

func TestOpenSSHPrivateKeyParse(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	block, _ := ssh.MarshalPrivateKey(priv, "")
	sshPub, _ := ssh.NewPublicKey(pub)
	got, err := openSSHPrivatePublic(string(pem.EncodeToMemory(block)))
	if err != nil || !bytes.Equal(got, sshPub.Marshal()) {
		t.Fatalf("解析 = %v", err)
	}
	enc, _ := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte("pw"))
	if _, err := openSSHPrivatePublic(string(pem.EncodeToMemory(enc))); err == nil {
		t.Fatal("加密的私钥应被拒")
	}
	for _, bad := range []string{"", "junk", string(pem.EncodeToMemory(&pem.Block{Type: "OPENSSH PRIVATE KEY", Bytes: []byte("openssh-key-v1\x00\xff\xff")}))} {
		if _, err := openSSHPrivatePublic(bad); err == nil {
			t.Fatalf("坏私钥应被拒：%q", bad)
		}
	}
}

func TestRingLogRotates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fc.log")
	r := newRingLog(path, 100)
	for i := 0; i < 30; i++ {
		r.Write([]byte("line of log\n"))
	}
	st, _ := os.Stat(path)
	old, _ := os.Stat(path + ".1")
	if st == nil || old == nil || st.Size() > 100 || old.Size() > 100 {
		t.Fatalf("轮转 = %v %v", st, old)
	}
	if r.lastLine() != "line of log" {
		t.Fatalf("最后一行 = %q", r.lastLine())
	}
}

// rootSys 只给路径类的函数提供根。
type rootSys struct {
	OSSystem
	root string
}

func (r *rootSys) Root() string { return r.root }

func TestProcParsing(t *testing.T) {
	for stat, want := range map[string]byte{
		"4001 (firecracker) S 1 1 1 0 -1":      'S',
		"4001 (fc_vcpu 0) D 1 1 1 0 -1":        'D',
		"4001 (evil) D (x)) R 1 1 1 0 -1":      'R',
		"4001 (firecracker)":                   0,
		"garbage":                              0,
		"4001 (firecracker)   D 1 2 3 4 5 6 7": 'D',
	} {
		if got := procState(stat); got != want {
			t.Fatalf("procState(%q) = %q，要 %q", stat, got, want)
		}
	}
	if p, ok := cgroupV2Path("12:pids:/x\n0::/llmgate.slice/llmgate-vm.slice/llmgate-vm@abcd1234.service\n"); !ok || p != "/llmgate.slice/llmgate-vm.slice/llmgate-vm@abcd1234.service" {
		t.Fatalf("cgroupV2Path = %q %v", p, ok)
	}
	sys := &rootSys{root: t.TempDir()}
	os.MkdirAll(filepath.Join(sys.root, "/proc/self"), 0o755)
	for content, want := range map[string]string{
		"0::/llmgate.slice/llmgate-vm.slice/llmgate-vm@abcd1234.service\n":         "llmgate.slice/llmgate-vm.slice/llmgate-vm@abcd1234.service",
		"0::/system.slice/system-code\\x2dserver.slice/code-server@root.service\n": "system.slice/system-code\\x2dserver.slice/code-server@root.service",
		"0::/\n":                      "",
		"0::/a/../b\n":                "",
		"0::/a/./b\n":                 "",
		"0::relative\n":               "",
		"1:name=systemd:/x.service\n": "",
	} {
		os.WriteFile(filepath.Join(sys.root, "/proc/self/cgroup"), []byte(content), 0o644)
		got, err := unitCgroup(sys)
		if want == "" && err == nil || want != "" && (err != nil || got != want) {
			t.Fatalf("unitCgroup(%q) = %q %v，要 %q", content, got, err, want)
		}
	}
	listing := "table ip filter {\n\tchain FORWARD {\n\t\ttype filter hook forward priority filter; policy drop;\n\t}\n}\n" +
		"table ip nat {\n\tchain POSTROUTING {\n\t\ttype nat hook postrouting priority srcnat; policy accept;\n\t}\n}\n" +
		"table inet llmgate_vm {\n\tchain forward {\n\t\ttype filter hook forward priority filter; policy drop;\n\t}\n}\n" +
		"table inet custom {\n\tchain fwd {\n\t\ttype filter hook forward priority 0; policy accept;\n\t}\n}\n"
	if got := strings.Join(nftForwardDrops(listing), "; "); got != "ip filter FORWARD policy drop" {
		t.Fatalf("nftForwardDrops = %q", got)
	}
}

// DialAPI 只连 VM 自己 uid 名下的 socket：符号链接（socket 本身或所在目录）、别人的 socket、对端不是这个 uid 的，
// 一律拒绝，一个字节都不发。
func TestOSDialAPI(t *testing.T) {
	dir, err := os.MkdirTemp("", "vmd-api")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	run := filepath.Join(dir, "run")
	os.Mkdir(run, 0o755)
	sock := filepath.Join(run, "firecracker.socket")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan int, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 16)
			c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
			n, _ := c.Read(buf)
			got <- n
			c.Close()
		}
	}()
	ctx := context.Background()
	me := os.Geteuid()
	c, err := OSSystem{}.DialAPI(ctx, sock, me)
	if err != nil {
		t.Fatalf("自己的 socket 连不上：%v", err)
	}
	c.Close()
	<-got
	if _, err := (OSSystem{}).DialAPI(ctx, sock, me+1); err == nil {
		t.Fatal("别的 uid 的 socket 不该连")
	}
	link := filepath.Join(run, "link.socket")
	os.Symlink(sock, link)
	if _, err := (OSSystem{}).DialAPI(ctx, link, me); err == nil {
		t.Fatal("socket 是符号链接时不该连")
	}
	os.Symlink(run, filepath.Join(dir, "runlink"))
	if _, err := (OSSystem{}).DialAPI(ctx, filepath.Join(dir, "runlink", "firecracker.socket"), me); err == nil {
		t.Fatal("所在目录是符号链接时不该连")
	}
	// socket 文件属 uid，但对端（监听方）不是它：连上也立即断开，不发请求。
	if me == 0 {
		const other = 1234567
		if err := os.Lchown(sock, other, other); err != nil {
			t.Fatal(err)
		}
		_, err := OSSystem{}.DialAPI(ctx, sock, other)
		if err == nil || !strings.Contains(err.Error(), "对端") {
			t.Fatalf("对端不是 VM 的 uid 却连上了：%v", err)
		}
		select {
		case n := <-got:
			if n != 0 {
				t.Fatalf("对端不对还发了 %d 字节", n)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("连接没有被断开")
		}
	}
}

// RunUntrusted：空环境、一次性 uid / gid、不带附加组；程序在别的 uid 进不去的目录里也跑得起来（经 fd 执行）。
func TestOSRunUntrusted(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("要以 root 跑（切换到一次性 uid）")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	copyBin := func(name string) string {
		src, err := exec.LookPath(name)
		if err != nil {
			t.Skipf("没有 %s", name)
		}
		raw, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(dir, name)
		if err := os.WriteFile(dst, raw, 0o755); err != nil {
			t.Fatal(err)
		}
		return dst
	}
	id, env := copyBin("id"), copyBin("env")
	t.Setenv("LLMGATE_SECRET_PROBE", "x")
	ctx := context.Background()
	out, err := OSSystem{}.RunUntrusted(ctx, id, "-u")
	if err != nil || strings.TrimSpace(string(out)) != strconv.Itoa(UntrustedUID) {
		t.Fatalf("id -u = %q %v", out, err)
	}
	if out, err = (OSSystem{}).RunUntrusted(ctx, id, "-G"); err != nil || strings.TrimSpace(string(out)) != strconv.Itoa(UntrustedUID) {
		t.Fatalf("id -G = %q %v", out, err)
	}
	if out, err = (OSSystem{}).RunUntrusted(ctx, env); err != nil || strings.TrimSpace(string(out)) != "" {
		t.Fatalf("环境不空：%q %v", out, err)
	}
	if _, err := (OSSystem{}).RunUntrusted(ctx, id, "--no-such-flag"); err == nil {
		t.Fatal("非零退出应报错")
	}
}
