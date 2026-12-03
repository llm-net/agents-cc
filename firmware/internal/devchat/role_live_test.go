package devchat

// 带角色的对话的真机验收（出网，缺省 skip）：LLMGATE_DEVCHAT_LIVE_SSH=<ssh 别名> 时，在那台工作节点上以只读角色、用与
// 生产同一套拉起参数（roleSetupScript 落 0600 文件、roleFileArgs、launchCommand）起真 CLI；系统 ssh 的 -R 把节点回环上的
// 端口转回本机的 MCP 端点（生产里是设备经同一条 SSH 连接转回的 /devtask-mcp），让它调一个 llmgate 工具，核对：
//   - CLI 加载了 llmgate MCP 服务器（Claude --mcp-config 的请求头、Codex bearer_token_env_var、Grok ACP http 形的 mcpServers）；
//   - 工具调用带着这一段的令牌、参数对，调用被自动放行，这一轮正常收尾；
//   - 只读约束（Codex sandbox read-only、Claude 禁用改文件的工具）不妨碍 MCP 工具。
// LLMGATE_DEVCHAT_LIVE_VIA / LLMGATE_DEVCHAT_LIVE_TOOLS 同 TestDevChatLive。结束时删临时目录与这次的会话文件。

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/mcpserve"
)

type liveMCPSession struct {
	mu    *sync.Mutex
	calls *[]string
}

func (s liveMCPSession) CallTool(_ context.Context, name string, args json.RawMessage) mcpserve.Result {
	var a struct {
		Word string `json:"word"`
	}
	_ = json.Unmarshal(args, &a)
	s.mu.Lock()
	*s.calls = append(*s.calls, name+":"+a.Word)
	s.mu.Unlock()
	return mcpserve.TextResult("pong-"+a.Word, false)
}

func TestDevChatRoleLive(t *testing.T) {
	host := os.Getenv("LLMGATE_DEVCHAT_LIVE_SSH")
	if host == "" {
		t.Skip("出网测试：设置 LLMGATE_DEVCHAT_LIVE_SSH=<ssh 别名> 才跑")
	}
	viaGate := os.Getenv("LLMGATE_DEVCHAT_LIVE_VIA") != "direct"
	want := map[string]bool{}
	for _, n := range strings.Split(os.Getenv("LLMGATE_DEVCHAT_LIVE_TOOLS"), ",") {
		if n = strings.TrimSpace(n); n != "" {
			want[n] = true
		}
	}
	for _, tool := range DefaultTools() {
		if len(want) > 0 && !want[tool.Name] {
			continue
		}
		t.Run(tool.Name, func(t *testing.T) { roleLiveOne(t, host, tool, viaGate) })
	}
}

func roleLiveOne(t *testing.T, host string, tool Tool, viaGate bool) {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	token := hex.EncodeToString(buf[:])
	codeword := "LG" + strings.ToUpper(hex.EncodeToString(buf[:3]))
	chatID := "01LIVE" + strings.ToUpper(hex.EncodeToString(buf[3:13]))

	// 本机的 MCP 端点：只认这一段的令牌，一个工具。
	var mu sync.Mutex
	var calls []string
	schema := json.RawMessage(`{"type":"object","additionalProperties":false,"required":["word"],"properties":{"word":{"type":"string"}}}`)
	mcp := &mcpserve.Server{Name: MCPServerName, Catalog: mcpserve.Catalog{Instructions: "live test tools",
		Tools: []mcpserve.ToolDef{{Name: "live_ping", Description: "Records a word and answers with pong-<word>. Call it when the user asks.", InputSchema: schema}}},
		Lookup: func(tok string) mcpserve.Session {
			if tok != token {
				return nil
			}
			return liveMCPSession{mu: &mu, calls: &calls}
		}}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != MCPPath {
			http.NotFound(w, r)
			return
		}
		mcp.ServeHTTP(w, r)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	lport := ln.Addr().(*net.TCPAddr).Port

	dir := liveSSH(t, host, "mktemp -d /tmp/devtask-live.XXXXXXXX")
	var sessionID, roleDir string
	t.Cleanup(func() {
		script := "rm -rf " + shellQuote(dir) + " /tmp/claude-*/" + shellQuote(liveNonAlnum.ReplaceAllString(dir, "-")) + "\n"
		if roleDir != "" {
			script += "rm -rf " + shellQuote(roleDir) + "\n"
		}
		if sessionID != "" {
			script += "find \"$HOME/.claude/projects\" \"$HOME/.claude/session-env\" \"$HOME/.codex/sessions\" \"$HOME/.grok\" \"$HOME/.config/gate/tools\" /tmp/sessions " +
				"-depth -name " + shellQuote("*"+sessionID+"*") + " -exec rm -rf {} + 2>/dev/null; true\n"
		}
		_, _ = exec.Command("ssh", "-o", "BatchMode=yes", host, "/bin/sh -c "+shellQuote(script)).CombinedOutput()
	})
	liveSSH(t, host, "/bin/sh -c "+shellQuote("cd "+shellQuote(dir)+" && git init -q && printf '# live\\n' > AGENTS.md"))

	for attempt := 0; attempt < 3; attempt++ {
		n, _ := rand.Int(rand.Reader, big.NewInt(20000))
		rport := 30000 + int(n.Int64())
		args := RoleArgs{MCPName: MCPServerName, MCPURL: "http://127.0.0.1:" + strconv.Itoa(rport) + MCPPath, MCPToken: token, TokenEnv: mcpTokenEnv, ReadOnly: true}
		var pre []string
		if files := roleFiles(tool.Name, args); len(files) > 0 {
			script, err := roleSetupScript(chatID, files)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("ssh", "-o", "BatchMode=yes", host, "/bin/sh -s")
			cmd.Stdin = strings.NewReader(script)
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("落 0600 文件：%v", err)
			}
			roleDir = strings.TrimPrefix(strings.TrimSpace(string(out)), "dir=")
			if !roleDirRE.MatchString(roleDir) {
				t.Fatalf("目录形态异常：%q", roleDir)
			}
			pre = roleFileArgs(tool.Name, roleDir, &args)
		}
		command := launchCommand(tool, viaGate, LaunchArgs{Dir: dir, Role: &args}, pre)
		p, ok := liveLaunchForward(t, host, rport, lport, command)
		if !ok {
			continue // 节点上这个端口被占了：换一个
		}
		func() {
			defer p.terminate(t, host)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			sess, err := tool.Start(ctx, StartRequest{Proc: p, Dir: dir, ViaGate: viaGate, Version: "live-test", Role: &args})
			if err != nil {
				t.Fatalf("握手：%v", err)
			}
			defer sess.Close()
			sink := &liveSink{}
			out, err := sess.Run(ctx, Prompt{Text: fmt.Sprintf("Call the tool `live_ping` from the MCP server named `llmgate` with word %q. "+
				"Do not use any other tool. After it returns, reply with exactly the text the tool returned.", codeword)}, sink)
			sessionID = sess.NativeID()
			if err != nil {
				t.Fatalf("Run：%v（stderr：%s）", err, p.StderrTail())
			}
			mu.Lock()
			got := append([]string(nil), calls...)
			mu.Unlock()
			text := strings.Join(sink.messages, "\n")
			t.Logf("%s（%s）：%s，工具调用 %q，回复 %q，其它工具 %d 次", tool.Name, viaLabel(viaGate), out.Status, got, text, len(sink.tools))
			if out.Status != OutcomeCompleted {
				t.Fatalf("这一轮结局 %+v（stderr：%s）", out, p.StderrTail())
			}
			if len(got) == 0 || got[0] != "live_ping:"+codeword {
				t.Fatalf("MCP 端点没收到带令牌的 live_ping(%s)：%q", codeword, got)
			}
			if !strings.Contains(text, "pong-"+codeword) {
				t.Fatalf("回复里没有工具的结果：%s", text)
			}
		}()
		if tool.Name == "claude" || tool.Name == "codex" {
			// Codex 的令牌文件拉起前读进环境就删了；Claude 的配置文件留到关进程（生产里由 teardown 删）。
			left := liveSSH(t, host, "/bin/sh -c "+shellQuote("ls -A "+shellQuote(roleDir)+" 2>/dev/null; true"))
			if tool.Name == "codex" && strings.Contains(left, "token") {
				t.Fatalf("Codex 的令牌文件没删：%q", left)
			}
		}
		return
	}
	t.Fatal("节点上挑不到可用的回环端口")
}

// liveLaunchForward 同 liveLaunch，多一条 ssh -R：节点回环上的 rport 转回本机的 lport。端口被占（ssh 按
// ExitOnForwardFailure 退出）时 ok 为假。
func liveLaunchForward(t *testing.T, host string, rport, lport int, command string) (*sshProc, bool) {
	t.Helper()
	cmd := exec.Command("ssh", "-o", "BatchMode=yes", "-o", "ExitOnForwardFailure=yes",
		"-R", fmt.Sprintf("127.0.0.1:%d:127.0.0.1:%d", rport, lport), host, command)
	p := &sshProc{cmd: cmd, stderr: &liveTail{}, done: make(chan struct{})}
	var err error
	if p.stdin, err = cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = p.stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait(); close(p.done) }()
	p.stdout = bufio.NewReaderSize(out, 64<<10)
	line, err := p.stdout.ReadString('\n')
	pid, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), sentinel)
	if err != nil || !ok {
		<-p.done
		if strings.Contains(p.StderrTail(), "remote port forwarding failed") {
			return nil, false
		}
		t.Fatalf("没有哨兵行：%q %v（stderr：%s）", line, err, p.StderrTail())
	}
	p.pid, _ = strconv.Atoi(pid)
	return p, true
}
