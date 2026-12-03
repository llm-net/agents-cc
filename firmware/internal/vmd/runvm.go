package vmd

// run-vm 包装（docs/firmware/hosts.md#microvm）：每台 VM 的实例单元 llmgate-vm@<id>.service 跑的就是它。它准备 jailer chroot（硬链接内核与
// 两块盘、chown 给这台 VM 的 uid）、按当前网络渲染 Firecracker 配置、建 tap、在 chroot 里听 vsock 关机通知、
// 起 jailer（jailer exec 成 Firecracker），自己留在前台：收 Firecracker 日志（FIFO → 每台 VM 有上限的环形文件）、
// 等它退出，并把几种结局分开：
//
//   - guest 重启：reboot=k 让 Firecracker 退出（没有停止标记）→ 以 ExitRestart 结束，systemd 重新拉起；
//   - guest 关机：镜像里的关机钩子经 vsock 写一行 ShutdownMessage → 结束 Firecracker，以 ExitStopped 结束；
//   - 管理员停止：vmd 先写停止标记再发 SendCtrlAltDel，Firecracker 退出后包装看到标记 → ExitStopped；
//   - systemctl stop / 节点关机（SIGTERM，这时 vmd 未必在）：包装自己先经 API 发 SendCtrlAltDel、等 guest 落盘关掉
//     （StopGrace）；没停下、API 不通，或 vmd 已经等过一轮（停止标记写着 force）再 SIGTERM / SIGKILL；ExitStopped。
//
// 停止标记与看门狗标记只属于「这一轮」：包装起 jailer 之前先清掉上一轮留下的（vmd 中途退出会留下它们，留着这台
// VM 会一直显示「停止中」、被看门狗跳过、下一次 guest 重启被当成停机）。
//
// Firecracker 异常退出（非零、被信号杀掉，包括看门狗的 SIGKILL——看门狗动手前写下看门狗标记，原因由包装记）同样
// 以 ExitRestart 结束，原因写进运行事实；新一轮稳定跑过 ClearErrorAfter 就把它清掉。拉起也没用的错（VM 不在、盘
// 缺失、Firecracker 没装）以 ExitConfig 结束，单元的 RestartPreventExitStatus 拦住；准备阶段就收到 SIGTERM 的按
// 停止处理（ExitStopped），不记错。包装不记盘内容、串口与 Firecracker 日志正文到自己的日志里。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// RunOptions 是 RunVM 的入参。
type RunOptions struct {
	Sys       System
	ConfigDir string
	ID        string
	Logger    *slog.Logger
	// KillWait 是结束 Firecracker 时 SIGTERM 之后等它退出的上限，超时 SIGKILL（0 = 10 s）。
	KillWait time.Duration
	// StopGrace 是收到 SIGTERM 后经 API 发 SendCtrlAltDel、等 guest 自己关掉的上限（0 = 45 s）。
	StopGrace time.Duration
	// ClearErrorAfter：上一轮留下了错误（崩溃、看门狗）时，新一轮稳定跑过这么久就清掉它（0 = 60 s）。
	ClearErrorAfter time.Duration
}

// logRingMax 是每台 VM 的 Firecracker 日志上限（满了轮转成 .1，最多两份）。
const logRingMax = 1 << 20

// watchdogMessage 是看门狗动手后记进运行事实的原因。
const watchdogMessage = "看门狗：Firecracker 无响应，已强制结束并由 systemd 重新拉起"

// RunVM 跑一台 VM 直到它结束，回单元的退出码（ExitStopped / ExitRestart / ExitConfig / ExitFailure）。
// ctx 结束（systemctl stop 的 SIGTERM）即先让 guest 自己关、再结束 Firecracker。
func RunVM(ctx context.Context, o RunOptions) int {
	if o.Sys == nil {
		o.Sys = OSSystem{}
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.KillWait <= 0 {
		o.KillWait = vmKillWait
	}
	if o.StopGrace <= 0 {
		o.StopGrace = vmStopGrace
	}
	if o.ClearErrorAfter <= 0 {
		o.ClearErrorAfter = time.Minute
	}
	r := &vmRun{o: o, sys: o.Sys, id: o.ID, log: o.Logger.With("vm", o.ID)}
	return r.run(ctx)
}

type vmRun struct {
	o   RunOptions
	sys System
	id  string
	log *slog.Logger
	ctx context.Context
	l   layout
	rt  vmRuntime
}

// fail 记下拉不起来的原因并回 code；准备阶段就收到了 SIGTERM（ctx 已结束）的，按停止处理、不记错。
func (r *vmRun) fail(code int, msg string) int {
	if r.ctx.Err() != nil {
		return r.stoppedEarly()
	}
	r.rt.PID = 0
	r.rt.LastError = msg
	writeRuntime(r.l, r.id, r.rt)
	r.log.Error("vm 未能拉起", "exit", code)
	return code
}

// stoppedEarly 是还没起 Firecracker 就被停止：ExitStopped，运行事实里不添错误。
func (r *vmRun) stoppedEarly() int {
	r.rt.PID = 0
	r.rt.LastExit = "stopped"
	writeRuntime(r.l, r.id, r.rt)
	r.log.Info("vm 在拉起前被停止")
	return ExitStopped
}

func (r *vmRun) run(ctx context.Context) int {
	r.ctx = ctx
	if !vmIDRE.MatchString(r.id) {
		return ExitConfig
	}
	cfg, err := ReadConfig(r.sys, r.o.ConfigDir)
	if err != nil {
		return ExitConfig
	}
	r.l = newLayout(r.sys, cfg.StateDir)
	m, err := readMeta(r.l, r.id)
	if err != nil {
		return ExitConfig
	}
	r.rt = readRuntime(r.l, r.id)
	r.rt.LastExit = ""
	os.Remove(r.l.vmFile(r.id, vmStoppingMark))
	os.Remove(r.l.vmFile(r.id, vmWatchdogMark))
	if m.Creating {
		return r.fail(ExitConfig, "VM 没建完")
	}
	fcDir, fcVersion := currentFirecracker(r.l)
	if fcDir == "" {
		return r.fail(ExitConfig, "节点上没装 Firecracker")
	}
	for _, f := range []string{vmKernel, vmSystemDisk, vmDataDisk} {
		if _, err := os.Stat(r.l.vmFile(r.id, f)); err != nil {
			return r.fail(ExitConfig, "VM 缺文件 "+f)
		}
	}
	if cfg.Subnet == "" {
		return r.fail(ExitConfig, "VM 私网还没设好（vmd 没有起来过）")
	}
	parentCgroup, err := unitCgroup(r.sys)
	if err != nil {
		return r.fail(ExitConfig, err.Error())
	}
	ns, err := applyNetwork(ctx, r.sys, cfg.StateDir, cfg.Subnet, false)
	if err != nil {
		return r.fail(ExitFailure, err.Error())
	}
	chroot, err := r.prepareChroot(m, ns)
	if err != nil {
		return r.fail(ExitFailure, "准备 chroot 失败："+oneLine(err.Error(), 200))
	}
	defer os.RemoveAll(r.l.jailDir(r.id))

	ring := newRingLog(r.l.vmFile(r.id, vmLogFile), logRingMax)
	fifo, err := os.OpenFile(filepath.Join(chroot, chrootLogFIFO), os.O_RDWR, 0)
	if err != nil {
		return r.fail(ExitFailure, "打开日志管道失败："+oneLine(err.Error(), 200))
	}
	var logWG sync.WaitGroup
	logWG.Add(1)
	go func() { defer logWG.Done(); io.Copy(ring, fifo) }()
	defer func() { fifo.Close(); logWG.Wait() }()

	poweroff, closeVsock, err := r.listenShutdown(chroot, m.UID)
	if err != nil {
		return r.fail(ExitFailure, "监听关机通知失败："+oneLine(err.Error(), 200))
	}
	defer closeVsock()

	if err := setupTap(ctx, r.sys, r.id, m.UID, m.IP, m.MAC); err != nil {
		return r.fail(ExitFailure, err.Error())
	}
	defer removeTap(context.WithoutCancel(ctx), r.sys, r.id, m.IP)
	if ctx.Err() != nil {
		return r.stoppedEarly()
	}

	jailer := filepath.Join(fcDir, "jailer")
	args := JailerArgs(r.id, filepath.Join(fcDir, "firecracker"), m.UID, r.l.jailBase(), parentCgroup)
	proc, err := r.sys.StartProcess(jailer, args, nil, ring.prefixed("jailer: "))
	if err != nil {
		return r.fail(ExitFailure, "起 jailer 失败："+oneLine(err.Error(), 200))
	}
	start := r.sys.Now()
	r.rt = vmRuntime{PID: proc.Pid(), FirecrackerVersion: fcVersion, StartedAt: start.UTC().Format(time.RFC3339), LastError: r.rt.LastError}
	writeRuntime(r.l, r.id, r.rt)
	r.log.Info("vm 已拉起", "pid", proc.Pid(), "firecracker", fcVersion)

	code := r.wait(ctx, proc, poweroff, ring, m.UID, chroot)
	r.rt.PID = 0
	writeRuntime(r.l, r.id, r.rt)
	r.log.Info("vm 已结束", "exit", code, "reason", r.rt.LastExit, "duration_ms", r.sys.Now().Sub(start).Milliseconds())
	return code
}

// wait 留在前台等这一轮结束：Firecracker 自己退出、guest 关机通知、SIGTERM；其间上一轮的错误在稳定跑过
// ClearErrorAfter 后清掉。
func (r *vmRun) wait(ctx context.Context, proc Process, poweroff <-chan struct{}, ring *ringLog, uid int, chroot string) int {
	exited := make(chan ExitStatus, 1)
	go func() { exited <- proc.Wait() }()
	var clearErr <-chan time.Time
	if r.rt.LastError != "" {
		t := time.NewTimer(r.o.ClearErrorAfter)
		defer t.Stop()
		clearErr = t.C
	}
	for {
		select {
		case st := <-exited:
			return r.afterExit(st, ring)
		case <-poweroff:
			r.terminate(proc, exited)
			r.rt.LastExit = "poweroff"
			return ExitStopped
		case <-ctx.Done():
			r.shutdown(proc, exited, poweroff, uid, chroot)
			r.rt.LastExit = "stopped"
			return ExitStopped
		case <-clearErr:
			clearErr = nil
			r.rt.LastError = ""
			writeRuntime(r.l, r.id, r.rt)
			r.log.Info("vm 已稳定运行，清掉上一轮的错误")
		}
	}
}

// afterExit 判断 Firecracker 自己退出的缘由。
func (r *vmRun) afterExit(st ExitStatus, ring *ringLog) int {
	if mark := r.l.vmFile(r.id, vmStoppingMark); fileExists(mark) {
		os.Remove(mark)
		r.rt.LastExit = "stopped"
		return ExitStopped
	}
	if mark := r.l.vmFile(r.id, vmWatchdogMark); fileExists(mark) {
		os.Remove(mark)
		r.rt.LastExit = "watchdog"
		r.rt.LastError = watchdogMessage
		return ExitRestart
	}
	if st.Signal == 0 && st.Code == 0 {
		r.rt.LastExit = "reboot"
		return ExitRestart
	}
	r.rt.LastExit = "crashed"
	msg := "Firecracker 异常退出（" + st.String() + "）"
	if last := ring.lastLine(); last != "" {
		msg += "：" + oneLine(last, 200)
	}
	r.rt.LastError = msg
	return ExitRestart
}

// shutdown 收拾 SIGTERM（systemctl stop、节点关机）：先经 chroot 里的 API socket 发 SendCtrlAltDel，guest 走重启
// 流程、落盘后 Firecracker 退出（reboot=k）；等到 StopGrace（其间 guest 的关机通知也算关好了）。API 不通、没在时限
// 内停下，或 vmd 已经等过一轮（停止标记写着 force）即 SIGTERM / SIGKILL。
func (r *vmRun) shutdown(proc Process, exited <-chan ExitStatus, poweroff <-chan struct{}, uid int, chroot string) {
	if !stopForced(r.l, r.id) {
		actx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := sendCtrlAltDel(actx, r.sys, filepath.Join(chroot, chrootAPISocket), uid)
		cancel()
		if err != nil {
			r.log.Warn("发 SendCtrlAltDel 失败，直接结束 Firecracker", "error", oneLine(err.Error(), 200))
		} else {
			t := time.NewTimer(r.o.StopGrace)
			defer t.Stop()
			select {
			case <-exited:
				return
			case <-poweroff:
			case <-t.C:
				r.log.Warn("guest 没在时限内关掉，强制结束 Firecracker", "grace_ms", r.o.StopGrace.Milliseconds())
			}
		}
	}
	r.terminate(proc, exited)
}

// terminate 结束 Firecracker：SIGTERM，等 KillWait，还在就 SIGKILL。
func (r *vmRun) terminate(proc Process, exited <-chan ExitStatus) {
	proc.Signal(syscall.SIGTERM)
	t := time.NewTimer(r.o.KillWait)
	defer t.Stop()
	select {
	case <-exited:
	case <-t.C:
		proc.Signal(syscall.SIGKILL)
		<-exited
	}
}

// unitCgroup 读 run-vm 自己所在的 cgroup（/proc/self/cgroup 的 0:: 行），回相对 cgroup2 根的路径——jailer
// --parent-cgroup 要的形状（见 JailerArgs）。不在 cgroup v2 统一层级、在根 cgroup、路径形状不对都算错。
func unitCgroup(sys System) (string, error) {
	raw, err := os.ReadFile(rootPath(sys, "/proc/self/cgroup"))
	if err != nil {
		return "", fmt.Errorf("读不出 run-vm 所在的 cgroup：%w", err)
	}
	p, ok := cgroupV2Path(string(raw))
	if !ok {
		return "", errors.New("run-vm 不在 cgroup v2 统一层级里")
	}
	rel := strings.TrimPrefix(p, "/")
	if !strings.HasPrefix(p, "/") || rel == "" || path.Clean(p) != p {
		return "", fmt.Errorf("run-vm 所在的 cgroup %q 不能交给 jailer（run-vm 要在 systemd 实例单元里跑）", oneLine(p, 120))
	}
	return rel, nil
}

// cgroupV2Path 取 /proc/<pid>/cgroup 内容里 cgroup v2 那一行（0::<路径>）的路径。
func cgroupV2Path(content string) (string, bool) {
	for _, line := range strings.Split(content, "\n") {
		if p, ok := strings.CutPrefix(line, "0::"); ok {
			return p, true
		}
	}
	return "", false
}

func fileExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// prepareChroot 摆好这台 VM 的 jailer chroot：清掉上一轮的残留（jailer 用 mknod 建设备节点，已存在会失败），
// 硬链接内核与两块盘（盘属 VM 的 uid、0600；内核属 root、0644），写配置，建 run/ 与日志 FIFO。
func (r *vmRun) prepareChroot(m *vmMeta, ns netState) (string, error) {
	if err := os.RemoveAll(r.l.jailDir(r.id)); err != nil {
		return "", err
	}
	chroot := r.l.chroot(r.id)
	if err := os.MkdirAll(chroot, 0o700); err != nil {
		return "", err
	}
	if err := r.sys.Chown(chroot, m.UID, m.UID); err != nil {
		return "", err
	}
	for _, f := range []struct {
		name  string
		owner int
		mode  os.FileMode
	}{{vmKernel, 0, 0o644}, {vmSystemDisk, m.UID, 0o600}, {vmDataDisk, m.UID, 0o600}} {
		src := r.l.vmFile(r.id, f.name)
		if err := r.sys.Chown(src, f.owner, f.owner); err != nil {
			return "", err
		}
		if err := os.Chmod(src, f.mode); err != nil {
			return "", err
		}
		if err := os.Link(src, filepath.Join(chroot, f.name)); err != nil {
			return "", err
		}
	}
	cfgBytes := FirecrackerConfig(m.ID, m.Hostname, m.VCPUs, m.MemoryMiB, m.IP, m.MAC, ns.Gateway.String(), ns.mask(), ns.DNS)
	if err := writeFileAtomic(r.l.vmFile(r.id, vmConfigFile), cfgBytes, 0o644); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(chroot, strings.TrimPrefix(chrootConfig, "/")), cfgBytes, 0o644); err != nil {
		return "", err
	}
	run := filepath.Join(chroot, "run")
	if err := os.Mkdir(run, 0o700); err != nil {
		return "", err
	}
	if err := r.sys.Chown(run, m.UID, m.UID); err != nil {
		return "", err
	}
	fifo := filepath.Join(chroot, strings.TrimPrefix(chrootLogFIFO, "/"))
	if err := r.sys.Mkfifo(fifo, 0o600); err != nil {
		return "", err
	}
	if err := r.sys.Chown(fifo, m.UID, m.UID); err != nil {
		return "", err
	}
	return chroot, nil
}

// listenShutdown 在 chroot 里听 guest 的关机通知（Firecracker 把 guest 连 CID 2 端口 VsockShutdownPort 的连接接到
// <uds_path>_<port>）。收到一行 ShutdownMessage 即往回来的通道里放一个信号。
func (r *vmRun) listenShutdown(chroot string, uid int) (<-chan struct{}, func(), error) {
	sock := filepath.Join(chroot, strings.TrimPrefix(chrootVsock, "/")+"_"+strconv.Itoa(VsockShutdownPort))
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return nil, nil, err
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		ln.Close()
		return nil, nil, err
	}
	if err := r.sys.Chown(sock, uid, uid); err != nil {
		ln.Close()
		return nil, nil, err
	}
	ch := make(chan struct{}, 1)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				c.SetReadDeadline(time.Now().Add(10 * time.Second))
				buf := make([]byte, 64)
				n, _ := io.ReadAtLeast(c, buf, len(ShutdownMessage))
				if strings.TrimSpace(string(buf[:n])) == ShutdownMessage {
					select {
					case ch <- struct{}{}:
					default:
					}
				}
			}(c)
		}
	}()
	return ch, func() { ln.Close() }, nil
}

// ---- 有上限的日志 ----

// ringLog 是每台 VM 的 Firecracker 日志：写满 max 字节就把当前文件轮转成 .1 再从头写（最多两份）。
type ringLog struct {
	mu   sync.Mutex
	path string
	max  int64
	f    *os.File
	size int64
	last []byte
}

func newRingLog(path string, max int64) *ringLog { return &ringLog{path: path, max: max} }

func (r *ringLog) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil || r.size+int64(len(p)) > r.max {
		if r.f != nil {
			r.f.Close()
			os.Rename(r.path, r.path+".1")
		} else if st, err := os.Stat(r.path); err == nil && st.Size()+int64(len(p)) > r.max {
			os.Rename(r.path, r.path+".1")
		}
		f, err := os.OpenFile(r.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return len(p), nil
		}
		st, _ := f.Stat()
		r.f, r.size = f, 0
		if st != nil {
			r.size = st.Size()
		}
	}
	n, _ := r.f.Write(p)
	r.size += int64(n)
	if s := strings.TrimSpace(string(p)); s != "" {
		lines := strings.Split(s, "\n")
		r.last = []byte(lines[len(lines)-1])
	}
	return len(p), nil
}

func (r *ringLog) lastLine() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.last)
}

// prefixed 给写进来的每一段加前缀（jailer 的 stderr）。
func (r *ringLog) prefixed(prefix string) io.Writer {
	return writerFunc(func(p []byte) (int, error) {
		r.Write(append([]byte(prefix), p...))
		return len(p), nil
	})
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// ErrNotRoot 由 cmd 在非 root 下跑 serve / run-vm 时报。
var ErrNotRoot = errors.New("llmgate-vmd 须以 root 运行")
