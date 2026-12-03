package devchat

// 带角色的对话（任务编排 internal/devtask 的主对话、编排对话、执行对话、审查对话）比普通对话多三样，
// 都只对 role ≠ free 的对话生效，是「与终端同效」原则的有限例外：
//
//   - 按角色附加的 MCP 服务器：设备的 /devtask-mcp 经这个对话自己那条 SSH 连接远程转发到节点回环
//     （agenthost.Conn.Listen，同 nodeengine），CLI 连的是节点回环端口；令牌按会话（一次拉起）签发、
//     关进程即作废。Claude 以 --mcp-config 附加节点上 0600 的配置文件（令牌在请求头里，关进程即删），
//     Codex 以 -c mcp_servers.* 附加、令牌只进 CLI 进程环境，Grok 在 session/new / session/load 的
//     mcpServers 里给出。
//   - 角色说明：每个进程第一条指令的前缀（续接后的第一条同样加），由编排内核渲染。
//   - cwd：执行对话是任务的 worktree（store.DevChat.Dir）。
//
// 只读角色（主对话、编排对话、审查对话）另加约束：Codex 线程以 sandbox read-only 开；Claude 禁用改文件
// 的工具；Grok 只有角色说明。
//
// 主对话与编排对话另有收件箱（inbox.go）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"crypto/rand"
	"encoding/hex"

	"github.com/llm-net/llm-gate/firmware/internal/agenthost"
	"github.com/llm-net/llm-gate/firmware/internal/store"
)

const (
	// MCPPath 是设备上任务编排 MCP 端点的路径（网关按 LANOnly 挂载）。
	MCPPath = "/devtask-mcp"
	// MCPServerName 是 CLI 里这个 MCP 服务器的名字（工具名形如 mcp__llmgate__task_get）。
	MCPServerName = "llmgate"
	// mcpTokenEnv 是 Codex 取令牌的环境变量。
	mcpTokenEnv = "LLMGATE_DEVTASK_TOKEN"
	// roleSetupTimeout 是在节点上落 0600 文件的上限。
	roleSetupTimeout = 30 * time.Second
	exitRoleSetup    = 90
)

// RoleHooks 由编排内核实现：带角色的对话在拉起前、每轮结束、关进程与收件箱变化时回调。回调里不能
// 阻塞太久（TurnDone 在一轮的后台 goroutine 上调用，可以直接提交下一条指令）。
type RoleHooks interface {
	// Launch 在带角色的对话拉起前调用：签发这一段会话的 MCP 令牌、给出只读约束。返回错误时不拉起，
	// 原因进时间线。
	Launch(ctx context.Context, ws store.Workspace, row store.DevChat) (RoleLaunch, error)
	// Released 在这一段会话结束（进程关掉，或拉起失败）后调用：令牌作废。
	Released(chatID, token string)
	// Preamble 是每个进程第一条指令前面加的角色说明（续接后的第一条同样加）；空 = 不加。
	Preamble(ctx context.Context, row store.DevChat) string
	// TurnDone 在一轮结束、对话回到空闲之后调用。
	TurnDone(row store.DevChat, res TurnResult)
	// InboxChanged 在主对话或编排对话的收件箱变化后调用。
	InboxChanged(workspaceID string)
}

// RoleLaunch 是 RoleHooks.Launch 的结果。
type RoleLaunch struct {
	// Token 是这一段会话的 MCP 承载令牌。
	Token string
	// ReadOnly 为真 = 只读角色。
	ReadOnly bool
}

// TurnResult 是带角色的对话一轮的结局。
type TurnResult struct {
	Outcome Outcome
	// Started 为假 = 这一轮没能把 CLI 拉起来（节点不可达、程序不在、握手失败、配置缺失……）。
	Started bool
	// TimedOut 为真 = 这一轮超过了 RunTimeout 被中止。
	TimedOut bool
	// LastMessage 是这一轮助手最后一段正文（执行者没交报告时内核拿它当报告）。
	LastMessage string
}

// HasRole 报告对话是不是任务编排里带角色的对话。
func HasRole(row store.DevChat) bool { return row.Role != "" && row.Role != store.DevChatRoleFree }

// hasInbox 报告对话有没有收件箱（主对话与编排对话）。
func hasInbox(row store.DevChat) bool {
	return row.Role == store.DevChatRoleMain || row.Role == store.DevChatRoleOrchestrator
}

// roleRemote 是带角色的对话在它那条 SSH 连接上多开的资源。
type roleRemote struct {
	ln  net.Listener
	srv *http.Server
	// dir 是节点上的 0600 目录（${XDG_CACHE_HOME:-$HOME/.cache}/llmgate/devtask/<对话>）；空 = 没落文件。
	dir  string
	args RoleArgs
}

// teardown 删节点上的目录、撤转发；nil 安全，可重复调用。连接由调用方关。
func (r *roleRemote) teardown(conn *agenthost.Conn) {
	if r == nil {
		return
	}
	if r.dir != "" && conn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, _ = conn.Run(ctx, agenthost.RunRequest{Command: "/bin/sh -s", Stdin: "rm -rf -- " + shellQuote(r.dir) + "\n", Timeout: 10 * time.Second})
		cancel()
		r.dir = ""
	}
	if r.srv != nil {
		r.srv.Close()
		r.srv = nil
	}
	if r.ln != nil {
		r.ln.Close()
		r.ln = nil
	}
}

// chatIDRE 是对话 id（ULID）的形状：它要拼进节点上的目录名。
var chatIDRE = regexp.MustCompile(`^[0-9A-Za-z]{10,40}$`)

// roleDirRE 是节点上 0600 目录应有的形状（setup 脚本输出的路径；删目录前核对）。
var roleDirRE = regexp.MustCompile(`^/.+/llmgate/devtask/[0-9A-Za-z]{10,40}$`)

// prepareRole 在连接上开远程转发与转发服务、落 0600 文件，返回拉起命令与资源。失败时已开的资源已收。
func (m *Manager) prepareRole(ctx context.Context, conn *agenthost.Conn, tool Tool, row store.DevChat, a LaunchArgs, rl RoleLaunch) (string, *roleRemote, error) {
	if m.o.Upstream == "" {
		return "", nil, errors.New("本进程未接入任务编排的 MCP 端点")
	}
	if !chatIDRE.MatchString(row.ID) {
		return "", nil, fmt.Errorf("对话 id 形态异常：%q", row.ID)
	}
	proxy, err := mcpProxy(m.o.Upstream)
	if err != nil {
		return "", nil, err
	}
	r := &roleRemote{}
	ok := false
	defer func() {
		if !ok {
			r.teardown(conn)
		}
	}()
	if r.ln, err = conn.Listen("127.0.0.1:0"); err != nil {
		return "", nil, err
	}
	r.srv = &http.Server{Handler: proxy, ReadHeaderTimeout: 30 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	go r.srv.Serve(r.ln)
	port := r.ln.Addr().(*net.TCPAddr).Port
	r.args = RoleArgs{MCPName: MCPServerName, MCPURL: "http://127.0.0.1:" + strconv.Itoa(port) + MCPPath, MCPToken: rl.Token,
		TokenEnv: mcpTokenEnv, ReadOnly: rl.ReadOnly}

	var pre []string
	files := roleFiles(tool.Name, r.args)
	if len(files) > 0 {
		script, err := roleSetupScript(row.ID, files)
		if err != nil {
			return "", nil, err
		}
		sctx, cancel := context.WithTimeout(ctx, roleSetupTimeout)
		res, err := conn.Run(sctx, agenthost.RunRequest{Command: "/bin/sh -s", Stdin: script, Timeout: roleSetupTimeout})
		cancel()
		if err != nil {
			return "", nil, fmt.Errorf("在节点上准备 MCP 配置失败：%w", err)
		}
		if res.ExitCode != 0 {
			return "", nil, fmt.Errorf("在节点上准备 MCP 配置失败（退出码 %d）：建不了 ~/.cache/llmgate/devtask 下的目录%s", res.ExitCode, stderrNote(res.Stderr))
		}
		for _, line := range strings.Split(res.Stdout, "\n") {
			if v, found := strings.CutPrefix(strings.TrimSpace(line), "dir="); found {
				r.dir = v
			}
		}
		if !roleDirRE.MatchString(r.dir) || strings.ContainsAny(r.dir, "\n\x00") {
			return "", nil, fmt.Errorf("节点上的 MCP 配置目录形态异常：%q", r.dir)
		}
		pre = roleFileArgs(tool.Name, r.dir, &r.args)
	}
	a.Role = &r.args
	ok = true
	return launchCommand(tool, row.ViaGate, a, pre), r, nil
}

// roleFiles 是各工具要落在节点 0600 目录里的文件：Claude 的 MCP 配置（令牌在请求头里）、Codex 的令牌
// （拉起前读进环境即删）；Grok 经协议拿到地址与请求头，不落文件。
func roleFiles(tool string, a RoleArgs) map[string]string {
	switch tool {
	case "claude":
		cfg := map[string]any{"mcpServers": map[string]any{a.MCPName: map[string]any{
			"type": "http", "url": a.MCPURL, "headers": map[string]string{"Authorization": "Bearer " + a.MCPToken}}}}
		b, _ := json.Marshal(cfg)
		return map[string]string{"mcp.json": string(b)}
	case "codex":
		return map[string]string{"token": a.MCPToken}
	}
	return nil
}

// roleFileArgs 按落好的 0600 目录补上拉起参数：Claude 的 --mcp-config 文件；Codex 在 exec 之前把令牌读进环境、随即删掉
// 文件（返回要插在 exec 之前的几行）。
func roleFileArgs(tool, dir string, a *RoleArgs) []string {
	switch tool {
	case "claude":
		a.ConfigFile = dir + "/mcp.json"
	case "codex":
		tok := shellQuote(dir + "/token")
		return []string{mcpTokenEnv + "=$(cat -- " + tok + ") && export " + mcpTokenEnv + "; rm -f -- " + tok}
	}
	return nil
}

var roleFileNameRE = regexp.MustCompile(`^[a-z][a-z0-9._-]*$`)

// roleSetupScript 是交给节点 /bin/sh -s 的准备脚本：建（先清掉上一次留下的）对话目录、以 0600 落文件、输出
// dir=<路径>。文件内容经 heredoc（随机定界符）原样落盘，不进 argv。
func roleSetupScript(chatID string, files map[string]string) (string, error) {
	if !chatIDRE.MatchString(chatID) {
		return "", fmt.Errorf("对话 id 形态异常：%q", chatID)
	}
	var b strings.Builder
	b.WriteString("umask 077\n")
	b.WriteString(`base="${XDG_CACHE_HOME:-$HOME/.cache}/llmgate/devtask"` + "\n")
	fmt.Fprintf(&b, "mkdir -p \"$base\" || exit %d\n", exitRoleSetup)
	fmt.Fprintf(&b, "d=\"$base/%s\"\n", chatID)
	fmt.Fprintf(&b, "rm -rf -- \"$d\" && mkdir -m 700 \"$d\" || exit %d\n", exitRoleSetup)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !roleFileNameRE.MatchString(name) {
			return "", fmt.Errorf("文件名形态异常：%q", name)
		}
		content := files[name]
		if !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		delim := heredocDelimiter(content)
		fmt.Fprintf(&b, "cat > \"$d/%s\" <<'%s' || exit %d\n%s%s\n", name, delim, exitRoleSetup, content, delim)
	}
	b.WriteString("printf 'dir=%s\\n' \"$d\"\n")
	return b.String(), nil
}

// heredocDelimiter 取一个不出现在内容里的随机定界符。
func heredocDelimiter(content string) string {
	for {
		var buf [8]byte
		_, _ = rand.Read(buf[:])
		delim := "LLMGATE_EOF_" + hex.EncodeToString(buf[:])
		if !strings.Contains(content, delim) {
			return delim
		}
	}
}

// mcpProxy 是远程转发上的服务：只放行 POST /devtask-mcp，原样交给设备的回环网关（由网关按 LANOnly 挂载的
// 端点再核对回环与令牌）。
func mcpProxy(upstream string) (http.Handler, error) {
	target, err := url.Parse(strings.TrimRight(upstream, "/"))
	if err != nil || target.Host == "" {
		return nil, fmt.Errorf("设备回环地址形态异常：%q", upstream)
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = target.Host
		},
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0),
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != MCPPath || r.URL.RawQuery != "" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		rp.ServeHTTP(w, r)
	}), nil
}

// stderrNote 把 stderr 尾段附在错误后面（只进返回的错误，不进日志）。
func stderrNote(stderr string) string {
	if tail := cleanStderr(stderr); tail != "" {
		return "：" + tail
	}
	return ""
}
