package vmd

// 看门狗（4.3，官方生产建议）：vmd 在节点本地定期探各台在跑的 VM 的 Firecracker API socket（GET /），连续
// WatchdogFailures 次没有应答就 SIGKILL 那个 Firecracker 进程，run-vm 包装看到它被杀掉即以 ExitRestart 结束，
// 交给 systemd 拉起。这是节点本地行为，不是设备轮询。不管的：刚拉起的（WatchdogGrace 之内）、正在停的、有动作在
// 做的、读不出单元状态的（这一拍整个跳过）。
//
// 动手要非常确定：
//   - 进程号属于这台 VM 的 Firecracker——/proc/<pid>/comm 是 firecracker，并且 /proc/<pid>/cgroup 落在这台 VM 的
//     实例单元 llmgate-vm@<id>.service 里（进程号被复用成另一台 VM 的 Firecracker 时 comm 也对得上）；
//   - 它不是卡在不可中断的 I/O 里（任一线程处于 D 状态，比如宿主盘一次长 fsync）：这时 API 不应答是 I/O 慢，
//     SIGKILL 也要等 I/O 回来才生效，杀掉只会把一台好好的 VM 重启；这一拍不计失败；
//   - 连续失败的窗口够长（缺省 6 次 × 20 秒，每次等 10 秒）。
//
// 动手前写下看门狗标记，原因由 run-vm 记进运行事实（runtime.json 只由包装写）；systemd 拉起后新一轮稳定运行一段
// 时间即清掉。

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func (s *Server) watchdogLoop(ctx context.Context) {
	t := time.NewTicker(s.opt.WatchdogInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.WatchdogPass(ctx)
		}
	}
}

// WatchdogPass 把全部 VM 探一轮（看门狗的一拍；测试直接调它）。
func (s *Server) WatchdogPass(ctx context.Context) {
	l := s.layout()
	ids := listVMIDs(l)
	states, err := s.unitStates(ctx, ids)
	if err != nil {
		s.log.Warn("看门狗：读不出 VM 单元状态，这一拍跳过", "error", oneLine(err.Error(), 200))
		return
	}
	for _, id := range ids {
		if s.busyOf(id) != "" || stoppingMarked(l, id) || states[id].Active != "active" {
			s.resetWatchdog(id)
			continue
		}
		rt := readRuntime(l, id)
		if rt.PID <= 0 {
			continue
		}
		if started, err := time.Parse(time.RFC3339, rt.StartedAt); err == nil && s.sys.Now().Sub(started) < s.opt.WatchdogGrace {
			continue
		}
		if !isVMFirecracker(s.sys, rt.PID, id) {
			s.resetWatchdog(id)
			continue
		}
		m, err := readMeta(l, id)
		if err != nil {
			continue
		}
		if err := s.probeAPI(ctx, l, m); err == nil {
			s.resetWatchdog(id)
			continue
		}
		if procInIOWait(s.sys, rt.PID) {
			s.log.Info("看门狗：Firecracker 在等 I/O，这一拍不计", "vm", id, "pid", rt.PID)
			continue
		}
		s.mu.Lock()
		s.wdFail[id]++
		n := s.wdFail[id]
		s.mu.Unlock()
		if n < s.opt.WatchdogFailures {
			continue
		}
		s.resetWatchdog(id)
		unlock, err := s.lockVM(id)
		if err != nil {
			continue // 有动作开始做了：交给它
		}
		s.kill(l, id, rt.PID)
		unlock()
	}
}

// kill 写看门狗标记（run-vm 据此记原因）后 SIGKILL；动手前再核对一次进程身份。调用方持这台 VM 的锁。
func (s *Server) kill(l layout, id string, pid int) {
	if !isVMFirecracker(s.sys, pid, id) {
		return
	}
	mark := l.vmFile(id, vmWatchdogMark)
	if err := os.WriteFile(mark, []byte(s.now()+"\n"), 0o600); err != nil {
		s.log.Warn("看门狗：写标记失败", "vm", id, "error", oneLine(err.Error(), 200))
	}
	if err := s.sys.Signal(pid, syscall.SIGKILL); err != nil {
		os.Remove(mark)
		s.log.Warn("看门狗结束 Firecracker 失败", "vm", id, "pid", pid, "error", err.Error())
		return
	}
	s.log.Warn("看门狗：Firecracker API 无响应，已强制结束", "vm", id, "pid", pid)
}

func (s *Server) resetWatchdog(id string) {
	s.mu.Lock()
	delete(s.wdFail, id)
	s.mu.Unlock()
}

// probeAPI 对一台 VM 的 Firecracker API 发 GET /（实例信息），WatchdogTimeout 内答 2xx 即活着。
func (s *Server) probeAPI(ctx context.Context, l layout, m *vmMeta) error {
	return firecrackerAPI(ctx, s.sys, l.apiSocket(m.ID), m.UID, s.opt.WatchdogTimeout, "GET", "/", "")
}

// procComm 读 /proc/<pid>/comm。
func procComm(sys System, pid int) string {
	return readTrim(rootPath(sys, "/proc/"+strconv.Itoa(pid)+"/comm"))
}

// isVMFirecracker 报告 pid 是这台 VM 的 Firecracker：comm 是 firecracker，cgroup 是它的实例单元。
func isVMFirecracker(sys System, pid int, id string) bool {
	if procComm(sys, pid) != "firecracker" {
		return false
	}
	raw, err := os.ReadFile(rootPath(sys, "/proc/"+strconv.Itoa(pid)+"/cgroup"))
	if err != nil {
		return false
	}
	p, ok := cgroupV2Path(string(raw))
	return ok && strings.HasSuffix(p, "/"+vmUnit(id))
}

// procInIOWait 报告进程有线程处于 D 状态（不可中断的睡眠，多半在等盘）。
func procInIOWait(sys System, pid int) bool {
	dir := rootPath(sys, "/proc/"+strconv.Itoa(pid))
	stats := []string{filepath.Join(dir, "stat")}
	if entries, err := os.ReadDir(filepath.Join(dir, "task")); err == nil {
		stats = stats[:0]
		for _, e := range entries {
			stats = append(stats, filepath.Join(dir, "task", e.Name(), "stat"))
		}
	}
	for _, p := range stats {
		if procState(readTrim(p)) == 'D' {
			return true
		}
	}
	return false
}

// procState 取 /proc/<pid>/stat 的第三个字段（状态）。comm 可以含空格与括号，所以从最后一个 ')' 往后找。
func procState(stat string) byte {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return 0
	}
	rest := strings.TrimLeft(stat[i+1:], " ")
	if rest == "" {
		return 0
	}
	return rest[0]
}
