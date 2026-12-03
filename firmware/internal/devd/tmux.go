package devd

// 终端：每个标签页是一个 tmux 会话——tmux 在主机上常驻，浏览器断开、设备重启都
// 不丢会话，下次 attach 回到原处。守护进程为每次 attach 起一个 `tmux new-session -A`
// 客户端挂在伪终端上，把终端字节按 wire 帧搬运；浏览器那头关掉就杀这个客户端
// （会话本身留着）。主机上没有 tmux 时退化成直接起登录 shell（会话不持久）。
//
// 鼠标与剪贴板：浏览器里的 xterm.js 要靠 tmux 的 mouse 模式才能滚轮翻历史、拖选复制，
// 所以每次 attach 都把内嵌的 tmux.conf source 进主机的 tmux 服务器（写到 StateDir，
// 内容不同才重写），不依赖使用者自己的 ~/.tmux.conf。

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/devd/wire"
)

// TmuxSession 是一个 tmux 会话的读数。Tool 是会话里正在跑的开发工具（DevTools 之一，
// 见 devtool_detect.go），没有即缺省；State 是它的运行态（ToolBusy / ToolWaiting / ToolIdle，
// 见 devtool_state.go），没有 Tool 或读不出屏幕时缺省。
type TmuxSession struct {
	Name     string `json:"name"`
	Windows  int    `json:"windows"`
	Attached int    `json:"attached"`
	Created  string `json:"created,omitempty"`
	Tool     string `json:"tool,omitempty"`
	State    string `json:"state,omitempty"`
}

// TmuxList 是会话清单。Launch 是「新终端」能启动的开发工具，随清单一起带回。
type TmuxList struct {
	Available bool          `json:"available"`
	Sessions  []TmuxSession `json:"sessions"`
	Launch    LaunchTools   `json:"launch"`
}

// LaunchTools 是主机上能在新终端里启动的开发工具：Gate 是经 gate 启动的前提（ready，或
// gate_missing / gate_unconfigured 两个错误码之一），Tools 是主机上已安装的工具（DevTools
// 顺序；gate 关联表里的程序、PATH 或 ~/.local/bin 上的同名程序）。不带路径，只报名字。
type LaunchTools struct {
	Gate  string   `json:"gate"`
	Tools []string `json:"tools"`
}

//go:embed tmux.conf
var tmuxConf []byte

// tmuxConfName 是 StateDir 里 tmux.conf 的文件名。
const tmuxConfName = "tmux.conf"

var sessionNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$`)

// DevTools 是「新终端直接启动开发工具」认得的工具名（封闭词汇表）：会话建好后往里敲
// `gate <tool>`，由主机上的 gate 用它保存的设备地址与 Key 拉起对应工具；直接启动时敲的是
// 工具自己的程序（toolBinary）。设备不能往主机塞任意命令，只能从这张表里选。
var DevTools = []string{"codex", "claude", "grok", "cursor", "antigravity", "opencode", "mcode"}

// 错误码（补充 devd.go 的那组）：主机上没有 gate / gate 没配 Key / 直接启动的工具没装时不建会话。
const (
	CodeGateMissing      = "gate_missing"
	CodeGateUnconfigured = "gate_unconfigured"
	CodeToolMissing      = "tool_missing"
)

// toolBinary 是工具的程序名：cursor 的程序叫 cursor-agent，antigravity 的叫 agy，其余与
// 工具名相同。
func toolBinary(tool string) string {
	switch tool {
	case "cursor":
		return "cursor-agent"
	case "antigravity":
		return "agy"
	}
	return tool
}

// toolApproveArgs 是新终端启动开发工具时接在命令后的审批放行参数（与对话的「审批一律放行」
// 一致）：经 gate 与直接启动都带，gate 原样透传给工具。表里没有的工具不加参数。
var toolApproveArgs = map[string]string{
	"claude": "--dangerously-skip-permissions",
	"codex":  "--dangerously-bypass-approvals-and-sandbox",
	"grok":   "--always-approve",
}

// withApproveArgs 给敲进终端的启动命令接上 tool 的审批放行参数（toolApproveArgs）。
func withApproveArgs(command, tool string) string {
	if args := toolApproveArgs[tool]; args != "" {
		return command + " " + args
	}
	return command
}

// ValidTool 报告 tool 在 DevTools 词汇表里；不在即答 bad_request。
func ValidTool(tool string) error {
	for _, t := range DevTools {
		if t == tool {
			return nil
		}
	}
	return &Error{Code: CodeBadRequest, Msg: "不认识的开发工具：" + tool}
}

// gateConfig 是主机上 gate 配置里本文件要看的两项：API Key 只判非空、明文不出 gateReady，
// Tools 是 gate 的关联表（工具名 → 程序路径）。
type gateConfig struct {
	APIKey string `json:"api_key"`
	Tools  map[string]struct {
		BinaryPath string `json:"binary_path"`
	} `json:"tools"`
}

// readGateConfig 读主机上 gate 的配置；没有或读不懂答 nil。
func (s *Server) readGateConfig() *gateConfig {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		dir = filepath.Join(s.home, ".config")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "gate", "config.json"))
	if err != nil {
		return nil
	}
	var cfg gateConfig
	if json.Unmarshal(raw, &cfg) != nil {
		return nil
	}
	return &cfg
}

// gateReady 看主机上 gate 在不在、配置里有没有 Key：PATH 找不到就看 ~/.local/bin/gate
// （安装脚本的缺省位置；登录 shell 的 PATH 由安装脚本补上），配置只读 api_key 非空。
func (s *Server) gateReady(cfg *gateConfig) error {
	if _, err := lookPath("gate"); err != nil && !executable(filepath.Join(s.home, ".local", "bin", "gate")) {
		return &Error{Code: CodeGateMissing, Msg: "主机上没有 gate：请先在这个工作空间的「工具配置」页安装 gate。"}
	}
	if cfg == nil || strings.TrimSpace(cfg.APIKey) == "" {
		return &Error{Code: CodeGateUnconfigured, Msg: "主机上的 gate 还没有 API 密钥：请先在这个工作空间的「工具配置」页配置密钥。"}
	}
	return nil
}

// toolCommand 是直接启动 tool 时敲进 shell 的命令：PATH 上有同名程序就只敲名字（与使用者
// 自己敲的一样），否则用 gate 关联表里的程序或 ~/.local/bin 下的同名程序的绝对路径（按
// shell 字面量引起来）；都没有答空串，即主机上没装。
func (s *Server) toolCommand(cfg *gateConfig, tool string) string {
	bin := toolBinary(tool)
	if _, err := lookPath(bin); err == nil {
		return bin
	}
	if cfg != nil {
		if p := cfg.Tools[tool].BinaryPath; filepath.IsAbs(p) && executable(p) {
			return shellQuote(p)
		}
	}
	if p := filepath.Join(s.home, ".local", "bin", bin); executable(p) {
		return shellQuote(p)
	}
	return ""
}

// launchTools 汇总新终端能启动的开发工具（见 LaunchTools）。
func (s *Server) launchTools() LaunchTools {
	cfg := s.readGateConfig()
	out := LaunchTools{Gate: "ready", Tools: []string{}}
	if err := s.gateReady(cfg); err != nil {
		out.Gate = err.(*Error).Code
	}
	for _, tool := range DevTools {
		if s.toolCommand(cfg, tool) != "" {
			out.Tools = append(out.Tools, tool)
		}
	}
	return out
}

func executable(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}

var shellSafeRE = regexp.MustCompile(`^[A-Za-z0-9_./+-]+$`)

// shellQuote 把 s 引成 POSIX shell 的单引号字面量；只含安全字符时原样返回。
func shellQuote(s string) string {
	if shellSafeRE.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func validSessionName(name string) error {
	if !sessionNameRE.MatchString(name) {
		return &Error{Code: CodeInvalidSession, Msg: "会话名须是 1–32 位字母、数字、点、下划线或连字符，且以字母或数字开头"}
	}
	return nil
}

func tmuxPath() string {
	p, err := exec.LookPath("tmux")
	if err != nil {
		return ""
	}
	return p
}

func (s *Server) tmuxList(ctx context.Context) (*TmuxList, error) {
	tmux := tmuxPath()
	out := &TmuxList{Available: tmux != "", Sessions: []TmuxSession{}, Launch: s.launchTools()}
	if tmux == "" {
		return out, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, tmux, "list-sessions", "-F", "#{session_name}\t#{session_windows}\t#{session_attached}\t#{session_created}")
	cmd.Env = s.childEnv()
	raw, err := cmd.Output()
	if err != nil {
		// 没有任何会话时 tmux 以非零退出并报 "no server running"：这是空清单，不是错误。
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return out, nil
		}
		return nil, &Error{Code: CodeTmuxFailed, Msg: fmt.Sprintf("tmux 未能执行：%s", err)}
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) < 3 {
			continue
		}
		sess := TmuxSession{Name: f[0]}
		sess.Windows, _ = strconv.Atoi(f[1])
		sess.Attached, _ = strconv.Atoi(f[2])
		if len(f) > 3 {
			if secs, err := strconv.ParseInt(f[3], 10, 64); err == nil {
				sess.Created = time.Unix(secs, 0).UTC().Format(time.RFC3339)
			}
		}
		out.Sessions = append(out.Sessions, sess)
	}
	s.fillTools(ctx, tmux, out.Sessions)
	return out, nil
}

// fillTools 给每个会话标上正在跑的开发工具及其运行态：列出全部 pane 的 shell pid，按会话归组，
// 再在一次 /proc 快照里沿子进程树找；找到工具的那个 pane 再读一屏判运行态（paneState）。
// tmux 或 /proc 读不出来就都不标，清单照常返回。
func (s *Server) fillTools(ctx context.Context, tmux string, sessions []TmuxSession) {
	if len(sessions) == 0 {
		return
	}
	cmd := exec.CommandContext(ctx, tmux, "list-panes", "-a", "-F", paneFormat)
	cmd.Env = s.childEnv()
	raw, err := cmd.Output()
	if err != nil {
		return
	}
	panes := parsePanes(string(raw))
	procs := snapshotProcs()
	if procs == nil {
		return
	}
	now := time.Now()
	for i := range sessions {
		for _, p := range panes[sessions[i].Name] {
			if tool := procs.toolOf(p.pid); tool != "" {
				sessions[i].Tool = tool
				sessions[i].State = s.paneState(ctx, tmux, p, now)
				break
			}
		}
	}
}

// tmuxPane 是 list-panes 的一行：pane 里 shell 的 pid、pane id（%N）与所在窗口最后一次输出的
// 时刻（零值是 tmux 没报）。
type tmuxPane struct {
	pid      int
	id       string
	activity time.Time
}

// paneFormat 是 list-panes 每行的格式：会话名、pane pid、pane id、窗口最后一次输出的时刻（秒）。
const paneFormat = "#{session_name}\t#{pane_pid}\t#{pane_id}\t#{window_activity}"

// parsePanes 把 list-panes 的输出（paneFormat）按会话名归组。pid 读不出来的行不要；后两列缺了
// 或读不出来照留，只是判不了运行态。
func parsePanes(raw string) map[string][]tmuxPane {
	panes := map[string][]tmuxPane{}
	for _, line := range strings.Split(raw, "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 2 {
			continue
		}
		pid, err := strconv.Atoi(f[1])
		if err != nil || pid <= 0 {
			continue
		}
		p := tmuxPane{pid: pid}
		if len(f) > 2 && strings.HasPrefix(f[2], "%") {
			p.id = f[2]
		}
		if len(f) > 3 {
			if secs, err := strconv.ParseInt(f[3], 10, 64); err == nil && secs > 0 {
				p.activity = time.Unix(secs, 0)
			}
		}
		panes[f[0]] = append(panes[f[0]], p)
	}
	return panes
}

// paneState 读 pane 当前的一屏（capture-pane -p：只有可见的一屏、不带转义序列与历史），交给
// screenState 判运行态；读不出来就不标。tmux 没报最后输出时刻时只凭字样判。屏幕字样只在内存里
// 比对（§15.1）。
func (s *Server) paneState(ctx context.Context, tmux string, p tmuxPane, now time.Time) string {
	if p.id == "" {
		return ""
	}
	cmd := exec.CommandContext(ctx, tmux, "capture-pane", "-p", "-t", p.id)
	cmd.Env = s.childEnv()
	screen, err := cmd.Output()
	if err != nil {
		return ""
	}
	var quiet time.Duration
	if !p.activity.IsZero() {
		quiet = max(now.Sub(p.activity), 0)
	}
	return screenState(screen, quiet)
}

// tmuxNew 建一个后台 tmux 会话（登录 shell、起始目录 dir）。tool 非空时先确认主机上的
// gate 可用，会话建好后把 `gate <tool>` 当作按键敲进去：使用者在终端里看得见实际执行的
// 命令，gate 报错也留在终端里，工具退出后回到 shell、会话仍在。direct 为真时不经 gate，
// 敲的是工具自己的程序（toolCommand，用它自己的配置与登录）；主机上没装答 tool_missing。
// 两种方式都接上工具的审批放行参数（toolApproveArgs）。
func (s *Server) tmuxNew(ctx context.Context, name, dir, tool string, direct bool) error {
	if err := validSessionName(name); err != nil {
		return err
	}
	if tool != "" {
		if err := ValidTool(tool); err != nil {
			return err
		}
	}
	tmux := tmuxPath()
	if tmux == "" {
		return &Error{Code: CodeTmuxMissing, Msg: "主机上没有 tmux：请先安装（Debian/Ubuntu：sudo apt install tmux）"}
	}
	cwd, err := s.resolvePath(dir)
	if err != nil {
		return err
	}
	command := ""
	if tool != "" {
		cfg := s.readGateConfig()
		if direct {
			command = s.toolCommand(cfg, tool)
			if command == "" {
				return &Error{Code: CodeToolMissing, Msg: fmt.Sprintf("主机上没有安装 %s：请先在这个工作空间的「工具配置」页安装。", toolBinary(tool))}
			}
		} else {
			if err := s.gateReady(cfg); err != nil {
				return err
			}
			command = "gate " + tool
		}
		command = withApproveArgs(command, tool)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, tmux, "new-session", "-d", "-s", name, "-c", cwd)
	cmd.Env = s.childEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(msg, "duplicate session") {
			return &Error{Code: CodeSessionExists, Msg: fmt.Sprintf("会话 %s 已存在", name)}
		}
		if msg == "" {
			msg = err.Error()
		}
		return &Error{Code: CodeTmuxFailed, Msg: "创建 tmux 会话失败：" + msg}
	}
	if command == "" {
		return nil
	}
	// 命令文本按字面（-l）敲入，再单独送一个回车；tmux 把键排进 pane 的输入队列，shell
	// 起来后照常读到。目标写成 `=<会话>:`（精确匹配会话名、取它当前窗口的活动 pane），
	// 光 `=<会话>` 对 send-keys 解析不成 pane。发不进去就把刚建的会话收掉，不留半成品。
	for _, keys := range [][]string{{"-l", command}, {"Enter"}} {
		cmd := exec.CommandContext(ctx, tmux, append([]string{"send-keys", "-t", "=" + name + ":"}, keys...)...)
		cmd.Env = s.childEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			exec.Command(tmux, "kill-session", "-t", "="+name).Run()
			msg := strings.TrimSpace(string(out))
			if msg == "" {
				msg = err.Error()
			}
			return &Error{Code: CodeTmuxFailed, Msg: "向新会话发送启动命令失败：" + msg}
		}
	}
	return nil
}

func (s *Server) tmuxKill(ctx context.Context, name string) error {
	if err := validSessionName(name); err != nil {
		return err
	}
	tmux := tmuxPath()
	if tmux == "" {
		return &Error{Code: CodeTmuxMissing, Msg: "主机上没有 tmux"}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, tmux, "kill-session", "-t", "="+name)
	cmd.Env = s.childEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(msg, "can't find session") || strings.Contains(msg, "no server running") {
			return &Error{Code: CodeNotFound, Msg: fmt.Sprintf("会话 %s 不存在", name)}
		}
		if msg == "" {
			msg = err.Error()
		}
		return &Error{Code: CodeTmuxFailed, Msg: "结束 tmux 会话失败：" + msg}
	}
	return nil
}

// childEnv 是交给 tmux / shell 的环境：家目录、用户与 TERM 钉死，其余继承守护进程。
func (s *Server) childEnv() []string {
	env := os.Environ()
	set := func(k, v string) {
		prefix := k + "="
		for i, kv := range env {
			if strings.HasPrefix(kv, prefix) {
				env[i] = prefix + v
				return
			}
		}
		env = append(env, prefix+v)
	}
	set("HOME", s.home)
	set("TERM", "xterm-256color")
	set("COLORTERM", "truecolor")
	set("LANG", langOrDefault())
	if s.user != "" {
		set("USER", s.user)
		set("LOGNAME", s.user)
	}
	if s.shell != "" {
		set("SHELL", s.shell)
	}
	return env
}

func langOrDefault() string {
	if v := os.Getenv("LANG"); v != "" {
		return v
	}
	return "C.UTF-8"
}

// termSession 是一次 attach：一个挂在伪终端上的 tmux 客户端（或 shell）。
type termSession struct {
	cmd    *exec.Cmd
	pty    *ptyPair
	done   chan struct{}
	once   sync.Once
	exit   error
	name   string
	closed bool
	mu     sync.Mutex
}

// ensureTmuxConf 把内嵌的 tmux.conf 放到 StateDir 里（已有且内容一致就不动），返回路径。
// 没给 StateDir 也没经 ListenAndServe 时，用进程私有的临时目录。
func (s *Server) ensureTmuxConf() (string, error) {
	s.confMu.Lock()
	defer s.confMu.Unlock()
	if s.stateDir == "" {
		dir, err := os.MkdirTemp("", "llmgate-devd-")
		if err != nil {
			return "", err
		}
		s.stateDir = dir
	}
	path := filepath.Join(s.stateDir, tmuxConfName)
	if cur, err := os.ReadFile(path); err == nil && bytes.Equal(cur, tmuxConf) {
		return path, nil
	}
	if err := os.MkdirAll(s.stateDir, 0o700); err != nil {
		return "", err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, tmuxConf, 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return "", err
	}
	return path, nil
}

// attach 起一个 tmux 客户端（会话不存在则一并创建）挂到伪终端上，并把内嵌的 tmux.conf
// source 进去（`new-session -A` 后串一条 `source-file`，新建与重新 attach 都走到）。
func (s *Server) attach(name, dir string, cols, rows uint16) (*termSession, error) {
	cwd, err := s.resolvePath(dir)
	if err != nil {
		return nil, err
	}
	var cmd *exec.Cmd
	if tmux := tmuxPath(); tmux != "" {
		if err := validSessionName(name); err != nil {
			return nil, err
		}
		args := []string{"-u", "new-session", "-A", "-s", name, "-c", cwd}
		if conf, err := s.ensureTmuxConf(); err == nil {
			args = append(args, ";", "source-file", "-q", conf)
		} else {
			// 配置落不下只是少了鼠标支持，终端照常开。
			s.log.Warn("写 tmux.conf 失败", "error", err.Error())
		}
		cmd = exec.Command(tmux, args...)
	} else {
		shell := s.shell
		if shell == "" {
			shell = "/bin/sh"
		}
		cmd = exec.Command(shell, "-l")
		cmd.Dir = cwd
	}
	cmd.Env = s.childEnv()
	p, err := openPTY()
	if err != nil {
		return nil, &Error{Code: CodeTmuxFailed, Msg: "打开伪终端失败：" + err.Error()}
	}
	if cols == 0 || rows == 0 {
		cols, rows = 80, 24
	}
	setWinsize(p.master, cols, rows)
	if err := startWithPTY(cmd, p); err != nil {
		p.master.Close()
		p.slave.Close()
		return nil, &Error{Code: CodeTmuxFailed, Msg: "启动终端失败：" + err.Error()}
	}
	ts := &termSession{cmd: cmd, pty: p, done: make(chan struct{}), name: name}
	go func() {
		ts.exit = cmd.Wait()
		close(ts.done)
	}()
	return ts, nil
}

// serve 在 conn 上搬运帧直到任一侧结束。返回时终端客户端已被杀掉、伪终端已关闭。
func (ts *termSession) serve(conn net.Conn) {
	defer ts.close()
	go func() {
		// 浏览器 → 终端：Data 写进伪终端，Resize 调窗口尺寸；读到错误即结束。
		fr := wire.NewReader(conn)
		for {
			f, err := fr.Next()
			if err != nil {
				ts.close()
				return
			}
			switch f.Type {
			case wire.Data:
				if _, err := ts.pty.master.Write(f.Payload); err != nil {
					ts.close()
					return
				}
			case wire.Resize:
				if cols, rows, ok := wire.ParseResize(f.Payload); ok && cols > 0 && rows > 0 {
					setWinsize(ts.pty.master, cols, rows)
				}
			}
		}
	}()
	// 终端 → 浏览器：伪终端读到什么就打成 Data 帧。
	buf := make([]byte, 32<<10)
	for {
		n, err := ts.pty.master.Read(buf)
		if n > 0 {
			if werr := wire.Write(conn, wire.Data, buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			break
		}
	}
	<-ts.done
	reason := ""
	if ts.exit != nil {
		var exit *exec.ExitError
		if errors.As(ts.exit, &exit) {
			reason = fmt.Sprintf("终端进程退出（%d）", exit.ExitCode())
		}
	}
	wire.Write(conn, wire.Exit, []byte(reason))
}

func (ts *termSession) close() {
	ts.once.Do(func() {
		ts.mu.Lock()
		ts.closed = true
		ts.mu.Unlock()
		if ts.cmd.Process != nil {
			ts.cmd.Process.Signal(os.Interrupt)
			select {
			case <-ts.done:
			case <-time.After(500 * time.Millisecond):
				ts.cmd.Process.Kill()
			}
		}
		ts.pty.master.Close()
	})
}
