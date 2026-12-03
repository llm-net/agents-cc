package devchat

// 在工作节点上拉起 CLI：与终端同一个拉起方式——终端是 tmux 在工作空间目录里起使用者的登录交互
// shell，再敲 `gate <tool>` 或 `<tool>`；这里经 SSH 起同一个登录交互 shell（`$SHELL -lic`），
// 在工作空间目录里 exec 同一条命令，只多了无头协议参数。不用 `-lc`：常见的 ~/.bashrc 对非交互
// shell 直接 return，gate 与工具所在的 ~/.local/bin 就不在 PATH 上。
//
// 协议通道只走 fd 3：外层 /bin/sh 先把 fd 3 指向 SSH 的 stdout、再把 stdout 指到 stderr，rc 文件
// 里的任何输出都落进 stderr，不会混进协议流。外层 sh 往 fd 3 写一行哨兵（带自己的 pid）后 exec
// 登录 shell，登录 shell 再 exec 程序——pid 始终不变，收尾按它收整棵进程树。

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/agenthost"
)

const (
	// sentinel 是外层 sh 写在协议流最前面的一行（后跟 pid）。
	sentinel = "\x1eLLMGATE-DEVCHAT "
	// sentinelTimeout 覆盖 SSH 会话建立到外层 sh 跑起来。
	sentinelTimeout = 30 * time.Second
	// exitGrace 是关 stdin 之后等 CLI 自己退出的时间，过了就收进程树。
	exitGrace = 5 * time.Second

	exitNoDir = 95
)

// Opener 打开到工作节点的 SSH 连接（agenthost.Manager 满足）。
type Opener interface {
	Open(ctx context.Context, id int64) (*agenthost.Conn, error)
}

// program 是终端菜单里同一条命令：经 gate 是 `gate <tool>`，直接是 `<tool>`。
func program(t Tool, viaGate bool) []string {
	if viaGate {
		return []string{"gate", t.Name}
	}
	return []string{t.Name}
}

// launchCommand 是交给 SSH 的整条命令（由使用者的登录 shell 解释，所以外面包一层 /bin/sh -c，
// 不依赖登录 shell 的语法）。pre 是 exec 之前额外的几行（已引用好；带角色的对话从 0600 文件里取令牌）。
func launchCommand(t Tool, viaGate bool, a LaunchArgs, pre []string) string {
	var inner strings.Builder
	inner.WriteString("cd -- " + shellQuote(a.Dir) + " || exit " + strconv.Itoa(exitNoDir) + "\n")
	keys := make([]string, 0, len(t.Env))
	for k := range t.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		inner.WriteString("export " + k + "=" + shellQuote(t.Env[k]) + "\n")
	}
	for _, line := range pre {
		inner.WriteString(line + "\n")
	}
	inner.WriteString("exec")
	argv := append(program(t, viaGate), t.Args(a)...)
	for _, a := range argv {
		inner.WriteString(" " + shellQuote(a))
	}
	inner.WriteString(" 1>&3 3>&-")

	outer := "exec 3>&1 1>&2\n" +
		"export TERM=xterm-256color COLORTERM=truecolor\n" +
		"printf '" + strings.ReplaceAll(sentinel, "\x1e", `\036`) + "%s\\n' \"$$\" >&3\n" +
		"exec \"${SHELL:-/bin/sh}\" -lic " + shellQuote(inner.String())
	return "/bin/sh -c " + shellQuote(outer)
}

// shellQuote 按 POSIX sh 单引号规则引用。
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// remoteProc 是节点上的一条 CLI 进程（实现 Proc）。
type remoteProc struct {
	conn   *agenthost.Conn
	stream *agenthost.Stream
	stdout *bufio.Reader
	pid    int
	// role 是带角色的对话在这条连接上多开的资源（MCP 远程转发、节点上的 0600 目录）；普通对话为 nil。
	role *roleRemote
}

func (p *remoteProc) Stdin() io.Writer      { return p.stream.Stdin }
func (p *remoteProc) Stdout() io.Reader     { return p.stdout }
func (p *remoteProc) CloseStdin() error     { return p.stream.Stdin.Close() }
func (p *remoteProc) Done() <-chan struct{} { return p.stream.Done() }
func (p *remoteProc) StderrTail() string    { return cleanStderr(p.stream.StderrTail()) }

// prepFunc 在连上节点之后、拉起之前准备命令：普通对话直接给出命令；带角色的对话先在这条连接上开远程
// 转发、落 0600 文件，命令里要用到它们。失败时自己开的资源自己收（连接由 launch 收）。
type prepFunc func(conn *agenthost.Conn) (cmd string, role *roleRemote, err error)

// fixedCommand 是不需要准备的命令。
func fixedCommand(cmd string) prepFunc {
	return func(*agenthost.Conn) (string, *roleRemote, error) { return cmd, nil, nil }
}

// launch 打开连接、准备、拉起命令、读哨兵。失败时连接与准备的资源都已收掉。
func launch(ctx context.Context, hosts Opener, hostID int64, prep prepFunc) (*remoteProc, error) {
	conn, err := hosts.Open(ctx, hostID)
	if err != nil {
		return nil, err
	}
	cmd, role, err := prep(conn)
	if err != nil {
		conn.Close()
		return nil, err
	}
	stream, err := conn.Start(cmd)
	if err != nil {
		role.teardown(conn)
		conn.Close()
		return nil, err
	}
	p := &remoteProc{conn: conn, stream: stream, stdout: bufio.NewReaderSize(stream.Stdout, 64<<10), role: role}
	type res struct {
		line string
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		line, err := p.stdout.ReadString('\n')
		ch <- res{line, err}
	}()
	timer := time.NewTimer(sentinelTimeout)
	defer timer.Stop()
	select {
	case r := <-ch:
		pid, ok := strings.CutPrefix(strings.TrimSuffix(r.line, "\n"), sentinel)
		if r.err == nil && ok {
			if p.pid, err = strconv.Atoi(pid); err == nil && p.pid > 1 {
				return p, nil
			}
		}
		p.kill()
		return nil, p.exitError("节点上的外层 shell 没有按预期启动")
	case <-timer.C:
	case <-ctx.Done():
	}
	p.kill()
	return nil, errors.New("等节点上的 shell 启动超时")
}

// exitError 按退出码说明启动失败（进程已结束时）。
func (p *remoteProc) exitError(fallback string) error {
	select {
	case <-p.stream.Done():
	case <-time.After(2 * time.Second):
	}
	code, ok := p.stream.ExitCode()
	tail := p.StderrTail()
	msg := fallback
	if ok {
		switch code {
		case exitNoDir:
			msg = "工作空间目录在节点上不存在"
		case 126:
			msg = "节点上的程序无法执行"
		case 127:
			msg = "节点上找不到程序（登录 shell 的 PATH 里没有）"
		default:
			msg = fmt.Sprintf("%s（退出码 %d）", fallback, code)
		}
	}
	if tail != "" {
		msg += "：" + tail
	}
	return errors.New(msg)
}

// launchFailure 在握手失败后判断是不是拉起那一步就失败了（目录不在、程序找不到 / 执行不了）：
// 是就按退出码给出说明，否则为 nil（交给驱动的报错）。
func (p *remoteProc) launchFailure() error {
	select {
	case <-p.stream.Done():
	case <-time.After(time.Second):
		return nil
	}
	code, ok := p.stream.ExitCode()
	if !ok || (code != exitNoDir && code != 126 && code != 127) {
		return nil
	}
	return p.exitError("")
}

// terminate 关 stdin 等 CLI 自己退出，过了宽限期就按 pid 收整棵进程树，最后断开连接。
func (p *remoteProc) terminate() {
	_ = p.stream.Stdin.Close()
	select {
	case <-p.stream.Done():
	case <-time.After(exitGrace):
		p.killTree()
	}
	p.stream.Close(2 * time.Second)
	p.role.teardown(p.conn)
	p.conn.Close()
}

// kill 立即收掉（启动失败时）。
func (p *remoteProc) kill() {
	_ = p.stream.Stdin.Close()
	if p.pid > 1 {
		p.killTree()
	}
	p.stream.Close(time.Second)
	p.role.teardown(p.conn)
	p.conn.Close()
}

// killTree 在同一条连接上另开一个会话，TERM 再 KILL pid 的全部后代与它自己。
func (p *remoteProc) killTree() {
	if p.pid <= 1 {
		return
	}
	script := killTreeScript(p.pid)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = p.conn.Run(ctx, agenthost.RunRequest{Command: "/bin/sh -s", Stdin: script, Timeout: 10 * time.Second})
}

func killTreeScript(pid int) string {
	return fmt.Sprintf(`kids() { for c in $(ps -o pid= --ppid "$1" 2>/dev/null || pgrep -P "$1" 2>/dev/null); do kids "$c"; echo "$c"; done; }
all="$(kids %d) %d"
kill -TERM $all 2>/dev/null
sleep 2
kill -KILL $all 2>/dev/null
true
`, pid, pid)
}

// cleanStderr 去掉交互 shell 在没有终端时必打的 job control 警告，只留末尾几行。
func cleanStderr(s string) string {
	var keep []string
	for _, line := range strings.Split(s, "\n") {
		l := strings.TrimSpace(line)
		if l == "" || strings.Contains(l, "no job control in this shell") || strings.Contains(l, "cannot set terminal process group") ||
			strings.Contains(l, "Inappropriate ioctl for device") {
			continue
		}
		keep = append(keep, l)
	}
	if len(keep) > 8 {
		keep = keep[len(keep)-8:]
	}
	return strings.Join(keep, "\n")
}

// gateBusy 报告启动失败是不是撞上了 gate 的操作锁（另一个 gate 正在启动 / 安装）。
func gateBusy(stderr string) bool {
	return strings.Contains(stderr, "正在安装、更新或运行工具")
}
