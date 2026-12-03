package vmd

// vmd 碰节点的一切都经 System：跑命令（ip / bridge / nft / systemctl / cp / mke2fs，以及隔离着跑的
// firecracker / jailer --version）、文件系统根（真机是 "/"，测试是临时目录，/proc、/sys、/etc 下的事实都从根下读）、
// 时钟、网络探测（VM 的 22 端口、设备的 gate 地址、制品下载）、VM 的 Firecracker API socket（只认 VM 自己的 uid）、
// 进程（run-vm 起 jailer、看门狗发信号）。守护进程与 run-vm 包装的其余代码只调这个接口，所以整套生命周期、网络与
// 安装都能在离线测试里用假实现跑（internal/vmd/vmdtest）。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// System 是节点操作系统的全部入口。实现须并发安全。
type System interface {
	// Root 是节点文件系统的根：真机 "/"，测试是临时目录。vmd 读写的每个节点路径都拼在它下面。
	Root() string
	Now() time.Time
	// Run 跑一条命令（stdin 可为 nil），回 stdout。非零退出回 *CommandError（带 stderr 末尾）。
	// 参数里从不放秘密：主机私钥只落 0600 文件（§15.1）。
	Run(ctx context.Context, stdin io.Reader, name string, args ...string) ([]byte, error)
	// RunUntrusted 跑一个刚核对过摘要、还没入库的程序（Firecracker / jailer 的 --version 自述）：空环境、工作目录 /、
	// 一次性的 uid / gid（UntrustedUID）、不带附加组，回 stdout。错误同 Run。
	RunUntrusted(ctx context.Context, path string, args ...string) ([]byte, error)
	// LookPath 在 PATH 里找程序。
	LookPath(name string) (string, error)
	// LookupUser 查用户的 uid / gid 与家目录（socket 属主、Info 自述）。
	LookupUser(name string) (uid, gid int, home string, err error)
	// Statfs 报告 path 所在文件系统的总字节与（非特权可用的）剩余字节。
	Statfs(path string) (total, free int64, err error)
	// Chown 改属主，不跟随符号链接。
	Chown(path string, uid, gid int) error
	// Mkfifo 建命名管道。
	Mkfifo(path string, mode uint32) error
	// DialTCP 探一个 TCP 地址能不能连上（节点到 VM 的 22 端口）。
	DialTCP(ctx context.Context, addr string) error
	// DialAPI 以 root 连一台 VM 在 jailer chroot 里的 Firecracker API socket。chroot 属 VM 的 uid，里面的东西 VM 进程
	// 都改得动，所以只认：所在目录不是符号链接、socket 本身（不跟随符号链接）属 uid，并且连上之后对端（SO_PEERCRED）
	// 也以 uid 运行——换成指向别处的链接或别人的 socket 一律拒绝，一个字节都不发。
	DialAPI(ctx context.Context, socket string, uid int) (net.Conn, error)
	// ProbeHTTP 对 url 发一条短超时的 GET，回状态码（节点到设备 gate 地址的可达性）。
	ProbeHTTP(ctx context.Context, url string) (int, error)
	// Download 打开一个制品下载流（只跟随 https 重定向）；调用方负责关。
	Download(ctx context.Context, url string) (io.ReadCloser, error)
	// Signal 给一个进程发信号（看门狗 SIGKILL 卡死的 Firecracker）。
	Signal(pid int, sig syscall.Signal) error
	// StartProcess 起一个子进程（run-vm 起 jailer）；stdout / stderr 为 nil 即丢弃。
	StartProcess(name string, args []string, stdout, stderr io.Writer) (Process, error)
}

// Process 是 StartProcess 起来的子进程。
type Process interface {
	Pid() int
	// Wait 等它结束（只调一次）。
	Wait() ExitStatus
	Signal(sig syscall.Signal) error
}

// ExitStatus 是子进程的结局：Signal 非零 = 被信号杀死，否则看 Code。
type ExitStatus struct {
	Code   int
	Signal syscall.Signal
}

func (e ExitStatus) String() string {
	if e.Signal != 0 {
		return "signal " + e.Signal.String()
	}
	return "exit " + strconv.Itoa(e.Code)
}

// CommandError 是命令非零退出（或起不来）。Stderr 只留末尾一段，不含秘密（参数里没有秘密）。
type CommandError struct {
	Name   string
	Code   int
	Stderr string
	Err    error
}

func (e *CommandError) Error() string {
	msg := e.Name
	if e.Err != nil {
		msg += "：" + e.Err.Error()
	} else {
		msg += fmt.Sprintf(" 退出码 %d", e.Code)
	}
	if s := strings.TrimSpace(e.Stderr); s != "" {
		msg += "：" + oneLine(s, 300)
	}
	return msg
}

func (e *CommandError) Unwrap() error { return e.Err }

// ---- 真机实现 ----

// OSSystem 是真机上的 System（根 "/"）。
type OSSystem struct{}

// Root 实现 System。
func (OSSystem) Root() string { return "/" }

// Now 实现 System。
func (OSSystem) Now() time.Time { return time.Now() }

// Run 实现 System。
func (OSSystem) Run(ctx context.Context, stdin io.Reader, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = stdin
	var stdout bytes.Buffer
	stderr := &tailWriter{limit: 4 << 10}
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		ce := &CommandError{Name: name, Stderr: stderr.String()}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			ce.Code = ee.ExitCode()
		} else {
			ce.Code = -1
			ce.Err = err
		}
		return stdout.Bytes(), ce
	}
	return stdout.Bytes(), nil
}

// LookPath 实现 System。
func (OSSystem) LookPath(name string) (string, error) { return exec.LookPath(name) }

// LookupUser 实现 System。
func (OSSystem) LookupUser(name string) (int, int, string, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, 0, "", err
	}
	uid, err1 := strconv.Atoi(u.Uid)
	gid, err2 := strconv.Atoi(u.Gid)
	if err1 != nil || err2 != nil {
		return 0, 0, "", fmt.Errorf("用户 %s 的 uid / gid 不是数字", name)
	}
	return uid, gid, u.HomeDir, nil
}

// Statfs 实现 System。
func (OSSystem) Statfs(path string) (int64, int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	return int64(st.Blocks) * int64(st.Bsize), int64(st.Bavail) * int64(st.Bsize), nil
}

// Chown 实现 System。
func (OSSystem) Chown(path string, uid, gid int) error { return os.Lchown(path, uid, gid) }

// Mkfifo 实现 System。
func (OSSystem) Mkfifo(path string, mode uint32) error { return syscall.Mkfifo(path, mode) }

// UntrustedUID 是 RunUntrusted 用的一次性 uid / gid：紧挨着 VM 的 uid 区间下方，不对应任何账号与文件。
const UntrustedUID = VMUIDBase - 1

// RunUntrusted 实现 System。程序在状态目录里（root、0700，别的 uid 进不去）：先以 root 打开它，经 ExtraFiles 交给
// 子进程的 fd 3，再 exec /proc/self/fd/3——这个魔法链接不再逐级检查目录权限，程序本身 0755 即可由一次性 uid 执行。
func (OSSystem) RunUntrusted(ctx context.Context, path string, args ...string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, &CommandError{Name: path, Code: -1, Err: err}
	}
	defer f.Close()
	cmd := exec.CommandContext(ctx, "/proc/self/fd/3")
	cmd.Args = append([]string{filepath.Base(path)}, args...)
	cmd.ExtraFiles = []*os.File{f}
	cmd.Env = []string{}
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: UntrustedUID, Gid: UntrustedUID},
		Setpgid:    true,
	}
	var stdout bytes.Buffer
	stderr := &tailWriter{limit: 4 << 10}
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		ce := &CommandError{Name: filepath.Base(path), Stderr: stderr.String()}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			ce.Code = ee.ExitCode()
		} else {
			ce.Code = -1
			ce.Err = err
		}
		return stdout.Bytes(), ce
	}
	return stdout.Bytes(), nil
}

// DialTCP 实现 System。
func (OSSystem) DialTCP(ctx context.Context, addr string) error {
	d := net.Dialer{Timeout: 3 * time.Second}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return c.Close()
}

// DialAPI 实现 System。
func (OSSystem) DialAPI(ctx context.Context, socket string, uid int) (net.Conn, error) {
	if err := ownedSocket(socket, uid); err != nil {
		return nil, err
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, err
	}
	if err := peerIs(c, uid); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// ownedSocket 核对 socket 所在目录不是符号链接、socket 本身（Lstat，不跟随）是 uid 名下的 Unix socket。
func ownedSocket(path string, uid int) error {
	dir := filepath.Dir(path)
	if st, err := os.Lstat(dir); err != nil {
		return err
	} else if !st.IsDir() {
		return fmt.Errorf("%s 不是目录（符号链接不跟随）", dir)
	}
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s 不是 Unix socket（符号链接不跟随）", path)
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); !ok || int(sys.Uid) != uid {
		return fmt.Errorf("%s 不属于 VM 的 uid %d", path, uid)
	}
	return nil
}

// peerIs 核对 Unix socket 连接的对端（监听方）以 uid 运行。
func peerIs(c net.Conn, uid int) error {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return errors.New("不是 Unix socket 连接")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return err
	}
	if credErr != nil {
		return credErr
	}
	if int(cred.Uid) != uid {
		return fmt.Errorf("API socket 的对端以 uid %d 运行，不是 VM 的 uid %d", cred.Uid, uid)
	}
	return nil
}

// ProbeHTTP 实现 System。
func (OSSystem) ProbeHTTP(ctx context.Context, url string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := newProbeClient().Do(req)
	if err != nil {
		return 0, err
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	return resp.StatusCode, nil
}

// Download 实现 System。
func (OSSystem) Download(ctx context.Context, url string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := newDownloadClient().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return resp.Body, nil
}

// Signal 实现 System。
func (OSSystem) Signal(pid int, sig syscall.Signal) error { return syscall.Kill(pid, sig) }

// StartProcess 实现 System。
func (OSSystem) StartProcess(name string, args []string, stdout, stderr io.Writer) (Process, error) {
	cmd := exec.Command(name, args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &osProcess{cmd: cmd}, nil
}

type osProcess struct{ cmd *exec.Cmd }

func (p *osProcess) Pid() int { return p.cmd.Process.Pid }

func (p *osProcess) Signal(sig syscall.Signal) error { return p.cmd.Process.Signal(sig) }

func (p *osProcess) Wait() ExitStatus {
	err := p.cmd.Wait()
	st := ExitStatus{}
	if ps := p.cmd.ProcessState; ps != nil {
		if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			st.Signal = ws.Signal()
			return st
		}
		st.Code = ps.ExitCode()
		return st
	}
	if err != nil {
		st.Code = -1
	}
	return st
}

// tailWriter 只留写进来的末尾 limit 字节。
type tailWriter struct {
	limit int
	buf   []byte
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	if len(w.buf) > w.limit {
		w.buf = append([]byte(nil), w.buf[len(w.buf)-w.limit:]...)
	}
	return len(p), nil
}

func (w *tailWriter) String() string { return string(w.buf) }

// oneLine 把多行文字折成一行并截断。
func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		s = string(r[:max]) + "…"
	}
	return s
}
