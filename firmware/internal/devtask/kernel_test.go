package devtask

// 编排内核的端到端离线验收：假工作节点（agenthosttest，真跑 SSH 协议）把命令交给本机 /bin/sh，登录 shell 是
// 本机 bash、HOME 是临时目录；工作空间是一个真 Git 仓库（远端是本机的裸仓库）。「节点上的 claude」是本测试
// 二进制按 helper-process 分身的假 CLI（stream-json）：它按角色说明认出自己的角色，读 --mcp-config 里的地址与
// 令牌，经 SSH 远程转发回到设备的 MCP 端点调 task_report / review_verdict。覆盖：
//   - 派发 → worktree → 执行对话交报告 → 检查命令与范围检查 → 审查对话 → task_verified → 通过 → 提交 →
//     等用户确认 → 合入推送 → 本地检出快进 → 收 worktree 与分支 → done；
//   - 检查不过不能通过、返修轮次与上限、执行者不交报告时追问再推断、并发上限与排队、取消、接管 / 交还、
//     调研任务、合入冲突、MCP 工具按角色裁剪、主对话收件箱把连发的消息合成一轮。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/agenthost"
	"github.com/llm-net/llm-gate/firmware/internal/agenthost/agenthosttest"
	"github.com/llm-net/llm-gate/firmware/internal/devchat"
	"github.com/llm-net/llm-gate/firmware/internal/store"
)

const testPassword = "pw-devtask"

// TestDevTaskHelperProcess 是节点上「claude」的分身（GO_WANT_DEVTASK_HELPER=1 时生效）。
func TestDevTaskHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_DEVTASK_HELPER") != "1" {
		return
	}
	args := os.Args
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	fakeCLI(args)
	os.Exit(0)
}

// fakeCLI 是 stream-json 的假 Claude Code：执行者在 cwd 里写文件并交报告，审查者给结论，主 / 编排对话只回一句。
// 行为由 $HOME/behavior（执行者）与 $HOME/verdict（审查者）控制；收到的每条指令记进 $HOME/<角色>.log。
func fakeCLI(args []string) {
	var mcpURL, auth string
	resume := ""
	for i, a := range args {
		switch {
		case a == "--mcp-config" && i+1 < len(args):
			raw, _ := os.ReadFile(args[i+1])
			var cfg struct {
				MCPServers map[string]struct {
					URL     string            `json:"url"`
					Headers map[string]string `json:"headers"`
				} `json:"mcpServers"`
			}
			_ = json.Unmarshal(raw, &cfg)
			if s, ok := cfg.MCPServers["llmgate"]; ok {
				mcpURL, auth = s.URL, s.Headers["Authorization"]
			}
		case a == "--resume" && i+1 < len(args):
			resume = args[i+1]
		}
	}
	home := os.Getenv("HOME")
	cwd, _ := os.Getwd()
	sid := resume
	if sid == "" {
		sid = fmt.Sprintf("sess-%d", time.Now().UnixNano())
	}
	role := ""
	hanging := false // 这一轮挂着不收尾，等中止
	out := json.NewEncoder(os.Stdout)
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 64<<10), 16<<20)
	mcp := func(name string, arguments map[string]any) string {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": arguments}})
		req, _ := http.NewRequest(http.MethodPost, mcpURL, bytes.NewReader(body))
		req.Header.Set("Authorization", auth)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "ERR " + err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	for in.Scan() {
		var m map[string]any
		if json.Unmarshal(in.Bytes(), &m) != nil {
			continue
		}
		switch m["type"] {
		case "control_request":
			req, _ := m["request"].(map[string]any)
			resp := map[string]any{"subtype": "success", "request_id": m["request_id"], "response": map[string]any{}}
			switch req["subtype"] {
			case "initialize":
				resp["response"] = map[string]any{"models": []any{map[string]any{"value": "default", "displayName": "Default"}}}
			case "get_settings":
				resp["response"] = map[string]any{"applied": map[string]any{"effort": nil}}
			}
			out.Encode(map[string]any{"type": "control_response", "response": resp})
			if req["subtype"] == "interrupt" && hanging {
				hanging = false
				out.Encode(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "session_id": sid})
			}
		case "user":
			out.Encode(m) // --replay-user-messages
			text := ""
			if content, ok := m["message"].(map[string]any)["content"].([]any); ok {
				for _, b := range content {
					if blk, _ := b.(map[string]any); blk["type"] == "text" {
						text += blk["text"].(string)
					}
				}
			}
			switch {
			case strings.Contains(text, "# 角色：执行者"):
				role = "executor"
			case strings.Contains(text, "# 角色：审查者"):
				role = "reviewer"
			case strings.Contains(text, "# 角色：主对话"):
				role = "main"
			case strings.Contains(text, "# 角色：编排对话"):
				role = "orchestrator"
			}
			logf, _ := os.OpenFile(filepath.Join(home, role+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			fmt.Fprintf(logf, "%s\n=====\n", text)
			reply := "好的"
			failed := false
			switch role {
			case "executor":
				behavior, _ := os.ReadFile(filepath.Join(home, "behavior"))
				b := strings.TrimSpace(string(behavior))
				research := strings.Contains(text, "这是调研任务")
				switch {
				case b == "fail":
					failed = true
				case b == "hang":
					hanging = true
				case research:
				case b == "forbidden":
					_ = os.WriteFile(filepath.Join(cwd, ".env"), []byte("SECRET=1\n"), 0o644)
				default:
					_ = os.Remove(filepath.Join(cwd, ".env")) // 按返修反馈把碰了禁区的文件删掉
					_ = os.WriteFile(filepath.Join(cwd, "feature.txt"), []byte("line from "+sid+"\n"), 0o644)
				}
				if !failed && !hanging && b != "noreport" {
					fmt.Fprintf(logf, "task_report → %s\n", mcp("task_report", map[string]any{"summary": "做完了：写了 feature.txt", "verification": "cat feature.txt",
						"commit_message": "feat: 加 feature.txt"}))
				}
				reply = "执行者的最后一段回复"
			case "reviewer":
				verdict, _ := os.ReadFile(filepath.Join(home, "verdict"))
				v := strings.TrimSpace(string(verdict))
				if v == "" {
					v = "approve"
				}
				if v != "silent" {
					fmt.Fprintf(logf, "review_verdict → %s\n", mcp("review_verdict", map[string]any{"verdict": v, "summary": "审查结论：" + v,
						"findings": []any{map[string]any{"severity": "minor", "file": "feature.txt", "issue": "可以更好"}}}))
				}
			}
			logf.Close()
			out.Encode(map[string]any{"type": "system", "subtype": "init", "session_id": sid})
			if hanging {
				continue
			}
			out.Encode(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": reply}}}})
			if failed {
				out.Encode(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "errors": []any{"模拟失败"}, "session_id": sid})
				continue
			}
			out.Encode(map[string]any{"type": "result", "subtype": "success", "is_error": false, "session_id": sid, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}})
		}
	}
}

type env struct {
	t      *testing.T
	home   string
	wsDir  string
	origin string
	st     *store.Store
	chats  *devchat.Manager
	k      *Kernel
	ws     *store.Workspace
	exec   *store.DevTaskProfile
	gitEnv []string
	hosts  *agenthost.Manager
	mcp    *httptest.Server
}

func (e *env) git(dir string, args ...string) string {
	e.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = dir, e.gitEnv
	out, err := cmd.CombinedOutput()
	if err != nil {
		e.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newEnv(t *testing.T) *env {
	t.Helper()
	for _, bin := range []string{"/bin/bash", "git", "base64", "timeout"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("本机没有 %s", bin)
		}
	}
	oldDelays := launchRetryDelays
	launchRetryDelays = []time.Duration{50 * time.Millisecond, 50 * time.Millisecond}
	t.Cleanup(func() { launchRetryDelays = oldDelays })

	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	wsDir := filepath.Join(home, "workspaces", "demo")
	bin := filepath.Join(home, ".local", "bin")
	origin := filepath.Join(dir, "origin.git")
	for _, d := range []string{filepath.Dir(wsDir), bin, filepath.Join(dir, "data")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	e := &env{t: t, home: home, wsDir: wsDir, origin: origin,
		gitEnv: []string{"HOME=" + home, "PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "LANG=C.UTF-8"}}
	e.git(dir, "init", "--quiet", "--bare", "-b", "main", origin)
	e.git(filepath.Dir(wsDir), "clone", "--quiet", origin, wsDir)
	_ = os.WriteFile(filepath.Join(wsDir, "AGENTS.md"), []byte("# demo\n"), 0o644)
	e.git(wsDir, "add", "-A")
	e.git(wsDir, "-c", "user.name=seed", "-c", "user.email=seed@x", "commit", "--quiet", "-m", "seed")
	e.git(wsDir, "push", "--quiet", "origin", "HEAD:refs/heads/main")
	e.git(wsDir, "remote", "set-head", "origin", "main")

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\nGO_WANT_DEVTASK_HELPER=1 exec '"+self+"' -test.run='^TestDevTaskHelperProcess$' -- \"$@\"\n"), 0o755)
	_ = os.WriteFile(filepath.Join(home, ".bash_profile"), []byte("export PATH=\""+bin+":$PATH\"\n"), 0o644)

	shEnv := []string{"HOME=" + home, "PATH=/usr/bin:/bin", "SHELL=/bin/bash", "LANG=C.UTF-8", "GIT_CONFIG_NOSYSTEM=1"}
	shell := func(command string, stdin io.Reader, stdout, stderr io.Writer) int {
		cmd := exec.Command("/bin/sh", "-c", command)
		cmd.Env, cmd.Dir = shEnv, home
		cmd.Stdout, cmd.Stderr = stdout, stderr
		w, err := cmd.StdinPipe()
		if err != nil {
			return 127
		}
		go func() {
			io.Copy(w, stdin)
			w.Close()
		}()
		err = cmd.Run()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		if err != nil {
			return 127
		}
		return 0
	}
	fake := agenthosttest.New(t, agenthosttest.Options{Password: testPassword, Username: "dev",
		CommandStderr: func(command, stdin string) (string, string, int, bool) {
			if command != "/bin/sh -s" {
				return "", "", 0, false
			}
			var out, errOut strings.Builder
			code := shell(command, strings.NewReader(stdin), &out, &errOut)
			return out.String(), errOut.String(), code, true
		},
		Stream: func(command string, stdin io.Reader, stdout, stderr io.Writer) (int, bool) {
			if !strings.HasPrefix(command, "/bin/sh -c ") {
				return 0, false
			}
			return shell(command, stdin, stdout, stderr), true
		},
	})
	st, err := store.Open(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	hosts := agenthost.New(agenthost.Options{Store: st, Dial: fake.Dial})
	ctx := context.Background()
	if _, err := hosts.GenerateCertificate(ctx); err != nil {
		t.Fatal(err)
	}
	addr, port := fake.Addr()
	host, err := hosts.Enroll(ctx, agenthost.EnrollRequest{Name: "node", Kind: store.AgentHostKindWorker, Address: addr, Port: port, Username: "dev", Password: testPassword})
	if err != nil {
		t.Fatalf("enroll: %v", err)
	}
	ws, err := st.CreateWorkspace(ctx, store.NewWorkspace{Kind: store.WorkspaceKindProject, HostID: host.ID, Name: "demo", Path: wsDir, RepoURL: "https://git.example/demo.git", Branch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	e.st, e.ws, e.hosts = st, ws, hosts
	e.start()
	t.Cleanup(e.stop)
	k := e.k

	for _, p := range []store.DevTaskProfile{
		{Name: "主", Role: store.DevTaskRoleMain, Tool: "claude", Enabled: true},
		{Name: "编排", Role: store.DevTaskRoleOrchestrator, Tool: "claude", Enabled: true},
		{Name: "Claude 执行", Role: store.DevTaskRoleExecutor, Tool: "claude", Description: "小修", Enabled: true},
	} {
		saved, err := k.CreateProfile(ctx, ws, p)
		if err != nil {
			t.Fatal(err)
		}
		if saved.Role == store.DevTaskRoleExecutor {
			e.exec = saved
		}
	}
	e.settings(func(s *store.DevTaskSettings) { s.CheckCmd = "test -f feature.txt" })
	return e
}

// start 装配对话管理器与内核（MCP 端点另起一个回环服务）。
func (e *env) start() {
	e.chats = devchat.New(devchat.Options{Store: e.st, Hosts: e.hosts, Tools: []devchat.Tool{devchat.Claude}, Version: "test"})
	e.k = New(Options{Store: e.st, Chats: e.chats, Hosts: e.hosts})
	e.mcp = httptest.NewServer(e.k.MCPHandler())
	e.chats.SetUpstream(e.mcp.URL)
}

// stop 模拟固件停机：先停内核，再关全部 CLI 进程。
func (e *env) stop() {
	e.k.Shutdown()
	e.chats.Shutdown(context.Background())
	e.mcp.Close()
}

func (e *env) settings(fn func(*store.DevTaskSettings)) {
	e.t.Helper()
	st, _ := e.st.GetDevTaskSettings(context.Background(), e.ws.ID)
	fn(&st)
	if err := e.k.SaveSettings(context.Background(), e.ws, st); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) behave(executor, verdict string) {
	_ = os.WriteFile(filepath.Join(e.home, "behavior"), []byte(executor), 0o644)
	_ = os.WriteFile(filepath.Join(e.home, "verdict"), []byte(verdict), 0o644)
}

func (e *env) create(title string, kind string, scope ...string) *store.DevTask {
	e.t.Helper()
	t, err := e.k.CreateTask(context.Background(), e.ws, TaskInput{Kind: kind, Title: title, CreatedBy: ActorMain,
		Spec: Spec{Background: "测试", Goal: "写 feature.txt", Acceptance: []string{"有 feature.txt"}, Scope: scope, Forbidden: []string{"不抬版本"}}})
	if err != nil {
		e.t.Fatal(err)
	}
	return t
}

// wait 等任务进入 want 之一（30 秒），返回任务。
func (e *env) wait(id string, want ...string) *store.DevTask {
	e.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var t *store.DevTask
	for time.Now().Before(deadline) {
		var err error
		if t, err = e.st.GetDevTask(context.Background(), id); err != nil {
			e.t.Fatal(err)
		}
		for _, w := range want {
			if t.Status == w {
				return t
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	evs, _ := e.st.ListDevTaskEvents(context.Background(), id)
	var b strings.Builder
	for _, ev := range evs {
		fmt.Fprintf(&b, "  %s %s %s\n", ev.Kind, ev.Actor, ev.Body)
	}
	e.t.Fatalf("任务 #%d 没进 %v（现在是 %s %s，原因 %q）；事件：\n%s", t.Seq, want, t.Status, t.Decision, t.Reason, b.String())
	return nil
}

func (e *env) events(id string) map[string]int {
	evs, _ := e.st.ListDevTaskEvents(context.Background(), id)
	out := map[string]int{}
	for _, ev := range evs {
		out[ev.Kind]++
	}
	return out
}

func (e *env) readLog(role string) string {
	b, _ := os.ReadFile(filepath.Join(e.home, role+".log"))
	return string(b)
}

func TestDevTaskHappyPath(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	ready, err := e.k.Ready(ctx, e.ws)
	if err != nil || ready.MainChatID == "" || ready.OrchestratorChatID == "" || len(ready.Missing) != 0 {
		t.Fatalf("就绪 = %+v（err=%v）", ready, err)
	}
	task := e.create("Add feature", "feature", "feature.txt")
	if task.Seq != 1 || task.Status != store.DevTaskReady {
		t.Fatalf("新任务 = %+v", task)
	}
	// 编排对话收到 task_ready 决策包、跑了一轮（角色说明在前）。
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(e.readLog("orchestrator"), "task_ready") && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	orchLog := e.readLog("orchestrator")
	if !strings.Contains(orchLog, "# 角色：编排对话") || !strings.Contains(orchLog, "task_ready") || !strings.Contains(orchLog, "Claude 执行") {
		t.Fatalf("编排对话收到的指令：\n%s", orchLog)
	}

	if _, err := e.k.Dispatch(ctx, e.ws, 1, e.exec.ID, "补一句", ""); err == nil {
		t.Fatal("没有理由的派发应被拒绝")
	}
	if _, err := e.k.Dispatch(ctx, e.ws, 1, "nope", "", "理由"); err == nil {
		t.Fatal("不存在的配置应被拒绝")
	}
	if _, err := e.k.Dispatch(ctx, e.ws, 1, e.exec.ID, "补一句", "小改动，Claude 够用"); err != nil {
		t.Fatal(err)
	}
	task = e.wait(task.ID, store.DevTaskDeciding)
	if task.Decision != DecisionVerified {
		t.Fatalf("决策 = %s（%s）", task.Decision, task.Reason)
	}
	ck, rv, rep := parseChecks(task.Checks), parseReview(task.Review), parseReport(task.Report)
	if ck == nil || !ck.Passed || len(ck.Files) != 1 || ck.Files[0] != "feature.txt" || ck.Command == nil || ck.Command.ExitCode != 0 {
		t.Fatalf("检查 = %+v", ck)
	}
	if rv == nil || rv.Verdict != "approve" || len(rv.Findings) != 1 || rep == nil || rep.Inferred || rep.CommitMessage != "feat: 加 feature.txt" {
		t.Fatalf("审查 = %+v，报告 = %+v", rv, rep)
	}
	if task.Branch != "llmgate/t1-add-feature" || task.BaseBranch != "main" || !strings.HasSuffix(task.Worktree, "/workspaces/.llmgate/demo/t1") || task.BaseCommit == "" {
		t.Fatalf("分支与 worktree = %+v", task)
	}
	execLog := e.readLog("executor")
	if !strings.Contains(execLog, "# 角色：执行者") || !strings.Contains(execLog, "补一句") || !strings.Contains(execLog, "## 验收标准") {
		t.Fatalf("执行者收到的指令：\n%s", execLog)
	}
	if revLog := e.readLog("reviewer"); !strings.Contains(revLog, "# 角色：审查者") || !strings.Contains(revLog, "+line from") {
		t.Fatalf("审查者收到的指令（应含 diff）：\n%s", revLog)
	}
	if reviewer, _ := e.st.GetDevChat(ctx, task.ReviewerChatID); reviewer == nil || reviewer.ArchivedAt == nil || reviewer.Role != store.DevChatRoleReviewer {
		t.Fatalf("审查对话应已归档：%+v", reviewer)
	}
	if executor, _ := e.st.GetDevChat(ctx, task.ExecutorChatID); executor == nil || executor.Dir != task.Worktree || executor.ArchivedAt != nil {
		t.Fatalf("执行对话 = %+v", executor)
	}
	if _, err := os.Stat(filepath.Join(e.wsDir, "feature.txt")); !os.IsNotExist(err) {
		t.Fatal("执行者的改动不该出现在工作空间目录里（它在 worktree 里干活）")
	}

	if _, err := e.k.Accept(ctx, e.ws, 1, "feat: 加 feature.txt", ""); err != nil {
		t.Fatal(err)
	}
	task = e.wait(task.ID, store.DevTaskApproving)
	if task.HeadCommit == "" || e.git(e.origin, "rev-parse", "main") == task.HeadCommit {
		t.Fatalf("提交后、确认前不该推送：head=%s", task.HeadCommit)
	}
	if !e.inboxHas(store.DevChatRoleMain, "approval") {
		t.Fatal("主对话没收到待确认推送")
	}
	if _, err := e.k.Approve(ctx, e.ws, task.ID, ActorUser); err != nil {
		t.Fatal(err)
	}
	task = e.wait(task.ID, store.DevTaskDone)
	if head := e.git(e.origin, "rev-parse", "main"); head != task.MergeCommit {
		t.Fatalf("远端 main = %s，任务合入的是 %s", head, task.MergeCommit)
	}
	if msg := e.git(e.origin, "log", "-1", "--format=%s", "main"); msg != "feat: 加 feature.txt" {
		t.Fatalf("提交说明 = %q", msg)
	}
	if got, _ := os.ReadFile(filepath.Join(e.wsDir, "feature.txt")); !strings.HasPrefix(string(got), "line from") {
		t.Fatalf("本地检出应快进到新尖：feature.txt = %q", got)
	}
	evs := e.events(task.ID)
	for _, kind := range []string{"created", "dispatched", "started", "report", "checks", "review", "decision", "committed", "approval_requested", "approved", "pushed", "merged"} {
		if evs[kind] == 0 {
			t.Errorf("缺事件 %s（%v）", kind, evs)
		}
	}
	// 收尾：worktree 与任务分支删掉，执行对话归档。
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(task.Worktree); os.IsNotExist(err) && e.git(e.wsDir, "branch", "--list", "llmgate/*") == "" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := os.Stat(task.Worktree); !os.IsNotExist(err) {
		t.Fatalf("worktree 没收掉：%v", err)
	}
	if branches := e.git(e.wsDir, "branch", "--list", "llmgate/*"); branches != "" {
		t.Fatalf("任务分支没删：%q", branches)
	}
	if executor, _ := e.st.GetDevChat(ctx, task.ExecutorChatID); executor.ArchivedAt == nil {
		t.Fatal("执行对话应已归档")
	}
}

// inboxHas 报告角色对话的收件箱或时间线里有没有种类为 kind 的系统项。
func (e *env) inboxHas(role, kind string) bool {
	ctx := context.Background()
	row, err := e.st.GetDevChatByRole(ctx, e.ws.ID, role)
	if err != nil {
		return false
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		items, _ := e.st.PendingInbox(ctx, row.ID)
		for _, it := range items {
			if it.Kind == kind {
				return true
			}
		}
		evs, _ := e.st.ListDevChatEvents(ctx, row.ID, 0, 10000)
		for _, ev := range evs {
			if ev.Kind == store.DevChatEventNotice && ev.Title == kind {
				return true
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

func TestDevTaskChecksFixRoundsAndAutoPush(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.settings(func(s *store.DevTaskSettings) { s.MaxFixRounds, s.PushPolicy = 1, store.DevTaskPushAuto })
	e.behave("forbidden", "reject")
	task := e.create("Fix", "bugfix", "feature.txt")
	if _, err := e.k.Dispatch(ctx, e.ws, 1, e.exec.ID, "", "试试"); err != nil {
		t.Fatal(err)
	}
	task = e.wait(task.ID, store.DevTaskDeciding)
	ck := parseChecks(task.Checks)
	if ck == nil || ck.Passed || len(ck.Forbidden) != 1 || ck.Forbidden[0] != ".env" || len(ck.OutOfScope) != 1 || ck.Command == nil || ck.Command.ExitCode == 0 {
		t.Fatalf("检查应不过（碰了 .env、越出范围、检查命令失败）：%+v", ck)
	}
	if _, err := e.k.Accept(ctx, e.ws, 1, "x", "硬过"); err == nil || !strings.Contains(err.Error(), "检查没有通过") {
		t.Fatalf("检查不过时通过 = %v", err)
	}
	e.behave("", "approve")
	if _, err := e.k.RequestFix(ctx, e.ws, 1, "删掉 .env，写 feature.txt"); err != nil {
		t.Fatal(err)
	}
	task = e.wait(task.ID, store.DevTaskDeciding)
	for task.Rounds != 1 {
		time.Sleep(20 * time.Millisecond)
		task = e.wait(task.ID, store.DevTaskDeciding)
	}
	if !strings.Contains(e.readLog("executor"), "第 1 轮返修") {
		t.Fatalf("返修反馈没投给同一段执行对话：\n%s", e.readLog("executor"))
	}
	if rows, _ := e.st.ListDevChatsByTask(ctx, task.ID); len(rows) != 3 {
		// 同一段执行对话 + 两轮各一段审查对话。
		t.Fatalf("任务的对话 = %d 段", len(rows))
	}
	if _, err := e.k.RequestFix(ctx, e.ws, 1, "再改"); err == nil || !strings.Contains(err.Error(), "上限") {
		t.Fatalf("到上限还能返修：%v", err)
	}
	if !parseChecks(task.Checks).Passed {
		t.Fatalf("修好之后检查 = %+v", parseChecks(task.Checks))
	}
	if _, err := e.k.Accept(ctx, e.ws, 1, "fix: feature", ""); err != nil {
		t.Fatal(err)
	}
	task = e.wait(task.ID, store.DevTaskDone)
	if e.git(e.origin, "rev-parse", "main") != task.MergeCommit {
		t.Fatal("自动推送策略下应直接合入推送")
	}
}

func TestDevTaskMaxRoundsBlocks(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.settings(func(s *store.DevTaskSettings) { s.MaxFixRounds = 0 })
	e.behave("forbidden", "approve")
	task := e.create("Blocked", "bugfix", "feature.txt")
	if _, err := e.k.Dispatch(ctx, e.ws, 1, e.exec.ID, "", "试试"); err != nil {
		t.Fatal(err)
	}
	task = e.wait(task.ID, store.DevTaskBlocked)
	if !strings.Contains(task.Reason, "返修 0 轮") {
		t.Fatalf("阻塞原因 = %q", task.Reason)
	}
	if !e.inboxHas(store.DevChatRoleMain, noticeBlocked) {
		t.Fatal("到返修上限阻塞后主对话没收到")
	}
	// 主对话答复后编排对话收到 task_note；阻塞的任务可以换个说法重派。
	if _, err := e.k.Note(ctx, e.ws, 1, "用户说 .env 本来就不该碰", ActorMain); err != nil {
		t.Fatal(err)
	}
	if !e.inboxHas(store.DevChatRoleOrchestrator, DecisionNote) {
		t.Fatal("编排对话没收到 task_note")
	}
	e.behave("", "approve")
	if _, err := e.k.Retry(ctx, e.ws, task.ID, "", ActorOrchestrator); err != nil {
		t.Fatal(err)
	}
	task = e.wait(task.ID, store.DevTaskDeciding)
	if !parseChecks(task.Checks).Passed || !strings.Contains(e.readLog("executor"), "继续这个任务") {
		t.Fatalf("重派后 = %+v\n%s", parseChecks(task.Checks), e.readLog("executor"))
	}
}

func TestDevTaskInferredReportAndReviewOverride(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.settings(func(s *store.DevTaskSettings) { s.PushPolicy = store.DevTaskPushAuto })
	e.behave("noreport", "silent")
	task := e.create("No report", "chore")
	if _, err := e.k.Dispatch(ctx, e.ws, 1, e.exec.ID, "", "试试"); err != nil {
		t.Fatal(err)
	}
	task = e.wait(task.ID, store.DevTaskDeciding)
	rep, rv := parseReport(task.Report), parseReview(task.Review)
	if rep == nil || !rep.Inferred || rep.Summary != "执行者的最后一段回复" {
		t.Fatalf("推断的报告 = %+v", rep)
	}
	if rv == nil || rv.Verdict != "none" || !rv.Inferred {
		t.Fatalf("审查者不给结论时 = %+v", rv)
	}
	if log := e.readLog("executor"); !strings.Contains(log, "还没收到报告") {
		t.Fatalf("应追问一次报告：\n%s", log)
	}
	if log := e.readLog("reviewer"); !strings.Contains(log, "还没收到结论") {
		t.Fatalf("应追问一次结论：\n%s", log)
	}
	if _, err := e.k.Accept(ctx, e.ws, 1, "chore", ""); err == nil || !strings.Contains(err.Error(), "理由") {
		t.Fatalf("审查没给 approve 时不带理由通过 = %v", err)
	}
	if _, err := e.k.Accept(ctx, e.ws, 1, "", "审查者没说话，检查已过"); err != nil {
		t.Fatal(err)
	}
	task = e.wait(task.ID, store.DevTaskDone)
	if msg := e.git(e.origin, "log", "-1", "--format=%s", "main"); msg != "No report" {
		t.Fatalf("没有提交说明时用标题：%q", msg)
	}
}

func TestDevTaskConcurrencyQueue(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.settings(func(s *store.DevTaskSettings) { s.MaxRunning = 1 })
	e.behave("hang", "approve")
	a := e.create("A", "feature")
	b := e.create("B", "feature")
	c := e.create("C", "feature")
	if _, err := e.k.UpdateTask(ctx, e.ws, 3, ActorOrchestrator, TaskUpdate{DependsOn: &[]int64{2}}); err != nil {
		t.Fatal(err)
	}
	for _, seq := range []int64{1, 2, 3} {
		if _, err := e.k.Dispatch(ctx, e.ws, seq, e.exec.ID, "", "一起派"); err != nil {
			t.Fatal(err)
		}
	}
	e.wait(a.ID, store.DevTaskRunning)
	if cur, _ := e.st.GetDevTask(ctx, b.ID); cur.Status != store.DevTaskQueued {
		t.Fatalf("并发上限 1：第二个任务应排队，现在是 %s", cur.Status)
	}
	// 取消第一个，空出名额：第二个开始；第三个依赖第二个，继续排队。
	if _, err := e.k.Cancel(ctx, e.ws, a.ID, "不要了", ActorUser); err != nil {
		t.Fatal(err)
	}
	e.wait(b.ID, store.DevTaskRunning)
	if cur, _ := e.st.GetDevTask(ctx, c.ID); cur.Status != store.DevTaskQueued {
		t.Fatalf("依赖没完成的任务应继续排队，现在是 %s", cur.Status)
	}
	cancelled, _ := e.st.GetDevTask(ctx, a.ID)
	if cancelled.Status != store.DevTaskCancelled || cancelled.FinishedAt == nil || !strings.Contains(cancelled.Reason, "不要了") {
		t.Fatalf("取消后 = %+v", cancelled)
	}
	if !e.inboxHas(store.DevChatRoleOrchestrator, "cancelled") {
		t.Fatal("编排对话没收到取消通知")
	}
}

func TestDevTaskTakeoverAndReturn(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.behave("hang", "approve")
	task := e.create("Takeover", "feature")
	if _, err := e.k.Dispatch(ctx, e.ws, 1, e.exec.ID, "", "试试"); err != nil {
		t.Fatal(err)
	}
	task = e.wait(task.ID, store.DevTaskRunning)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if task, _ = e.st.GetDevTask(ctx, task.ID); task.ExecutorChatID != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	row, _ := e.st.GetDevChat(ctx, task.ExecutorChatID)
	if err := e.k.UserCanSubmit(ctx, row); err == nil {
		t.Fatal("没接管时用户不该能在执行对话里输入")
	}
	if _, err := e.k.Takeover(ctx, e.ws, task.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.k.UserCanSubmit(ctx, row); err != nil {
		t.Fatalf("接管后应能输入：%v", err)
	}
	// 用户中止挂着的那一轮、改成正常干活，再交还：内核索要报告，之后照常验证。
	_ = e.chats.Interrupt(ctx, row.ID)
	e.behave("", "approve")
	for e.chats.Busy(row.ID) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if cur, _ := e.st.GetDevTask(ctx, task.ID); cur.Status != store.DevTaskPaused {
		t.Fatalf("接管期间内核不该驱动：%s", cur.Status)
	}
	if _, err := e.k.Return(ctx, e.ws, task.ID); err != nil {
		t.Fatal(err)
	}
	task = e.wait(task.ID, store.DevTaskDeciding)
	if !strings.Contains(e.readLog("executor"), "用户交还了这个执行对话") {
		t.Fatal("交还后内核应索要报告")
	}
	evs := e.events(task.ID)
	if evs["taken_over"] != 1 || evs["returned"] != 1 {
		t.Fatalf("事件 = %v", evs)
	}
}

func TestDevTaskResearch(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	task := e.create("Survey", "research")
	if _, err := e.k.Dispatch(ctx, e.ws, 1, e.exec.ID, "", "调研"); err != nil {
		t.Fatal(err)
	}
	task = e.wait(task.ID, store.DevTaskDeciding)
	if task.Worktree != "" || task.Branch != "" {
		t.Fatalf("调研任务不建分支与 worktree：%+v", task)
	}
	if ck := parseChecks(task.Checks); ck == nil || !ck.Skipped || !ck.Passed {
		t.Fatalf("调研任务的检查 = %+v", ck)
	}
	if row, _ := e.st.GetDevChat(ctx, task.ExecutorChatID); row.Dir != "" {
		t.Fatalf("调研任务的执行对话在工作空间目录里：%q", row.Dir)
	}
	if _, err := e.k.Accept(ctx, e.ws, 1, "", ""); err != nil {
		t.Fatal(err)
	}
	task = e.wait(task.ID, store.DevTaskDone)
	if task.HeadCommit != "" {
		t.Fatal("调研任务不提交")
	}
	if !e.inboxHas(store.DevChatRoleMain, "done") {
		t.Fatal("主对话没收到调研报告")
	}
}

func TestDevTaskMergeConflict(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.settings(func(s *store.DevTaskSettings) { s.PushPolicy = store.DevTaskPushAuto; s.CheckCmd = "" })
	task := e.create("Conflict", "feature")
	if _, err := e.k.Dispatch(ctx, e.ws, 1, e.exec.ID, "", "试试"); err != nil {
		t.Fatal(err)
	}
	task = e.wait(task.ID, store.DevTaskDeciding)
	// 别人先往远端推了同一个文件的不同内容。
	other := filepath.Join(filepath.Dir(e.origin), "other")
	e.git(filepath.Dir(e.origin), "clone", "--quiet", e.origin, other)
	_ = os.WriteFile(filepath.Join(other, "feature.txt"), []byte("theirs\n"), 0o644)
	e.git(other, "add", "-A")
	e.git(other, "-c", "user.name=o", "-c", "user.email=o@x", "commit", "--quiet", "-m", "theirs")
	e.git(other, "push", "--quiet", "origin", "HEAD:refs/heads/main")
	if _, err := e.k.Accept(ctx, e.ws, 1, "feat", ""); err != nil {
		t.Fatal(err)
	}
	task = e.wait(task.ID, store.DevTaskDeciding)
	if task.Decision != DecisionConflict || !strings.Contains(task.Reason, "origin/main") {
		t.Fatalf("应投 merge_conflict：%s %q", task.Decision, task.Reason)
	}
	if _, err := e.k.Retry(ctx, e.ws, task.ID, "", ActorOrchestrator); err == nil {
		t.Fatal("冲突不能 retry，要 request_fix")
	}
	if _, err := e.k.RequestFix(ctx, e.ws, 1, "解冲突"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(e.readLog("executor"), "git rebase origin/main") && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(e.readLog("executor"), "git rebase origin/main") {
		t.Fatalf("返修反馈应说明怎么 rebase：\n%s", e.readLog("executor"))
	}
}

func TestDevTaskMCPRoles(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	main, err := e.st.GetDevChatByRole(ctx, e.ws.ID, store.DevChatRoleMain)
	if err != nil {
		t.Fatal(err)
	}
	orch, _ := e.st.GetDevChatByRole(ctx, e.ws.ID, store.DevChatRoleOrchestrator)
	srv := httptest.NewServer(e.k.MCPHandler())
	defer srv.Close()
	call := func(token, method string, params any) map[string]any {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req, _ := http.NewRequest(http.MethodPost, srv.URL, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return map[string]any{"status": resp.StatusCode}
		}
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}
	toolNames := func(res map[string]any) []string {
		var names []string
		for _, t := range res["result"].(map[string]any)["tools"].([]any) {
			names = append(names, t.(map[string]any)["name"].(string))
		}
		return names
	}
	text := func(res map[string]any) (string, bool) {
		r := res["result"].(map[string]any)
		return r["content"].([]any)[0].(map[string]any)["text"].(string), r["isError"].(bool)
	}
	ml, err := e.k.Launch(ctx, *e.ws, *main)
	if err != nil || !ml.ReadOnly {
		t.Fatalf("主对话令牌 = %+v（err=%v）", ml, err)
	}
	if names := toolNames(call(ml.Token, "tools/list", nil)); len(names) != len(roleTools[store.DevChatRoleMain]) || names[0] != "backlog_list" {
		t.Fatalf("主对话的工具 = %v", names)
	}
	if out, isErr := text(call(ml.Token, "tools/call", map[string]any{"name": "task_dispatch", "arguments": map[string]any{"task": 1}})); !isErr || !strings.Contains(out, "不属于你的角色") {
		t.Fatalf("主对话越权派发 = %q", out)
	}
	if out, isErr := text(call(ml.Token, "tools/call", map[string]any{"name": "backlog_upsert", "arguments": map[string]any{"kind": "feature", "title": "登录页", "source": "用户说的"}})); isErr {
		t.Fatalf("记需求 = %q", out)
	}
	if out, isErr := text(call(ml.Token, "tools/call", map[string]any{"name": "task_create", "arguments": map[string]any{"kind": "feature", "title": "登录页",
		"goal": "做登录页", "acceptance": []any{"能登录"}, "scope": []any{"web/"}, "backlog_ids": []any{1}}})); isErr || !strings.Contains(out, "#1") {
		t.Fatalf("建任务 = %q", out)
	}
	if items, _ := e.st.ListDevTaskBacklog(ctx, e.ws.ID, false); len(items) != 1 || items[0].Status != store.BacklogTasked {
		t.Fatalf("关联的需求应改成 tasked：%+v", items)
	}
	ol, _ := e.k.Launch(ctx, *e.ws, *orch)
	if out, isErr := text(call(ol.Token, "tools/call", map[string]any{"name": "profiles_list", "arguments": map[string]any{}})); isErr || !strings.Contains(out, "Claude 执行") || !strings.Contains(out, "小修") {
		t.Fatalf("执行配置清单 = %q", out)
	}
	if out, isErr := text(call(ol.Token, "tools/call", map[string]any{"name": "task_accept", "arguments": map[string]any{"task": 1, "commit_message": "x"}})); !isErr || !strings.Contains(out, "只能通过") {
		t.Fatalf("状态机外的通过 = %q", out)
	}
	if out, isErr := text(call(ol.Token, "tools/call", map[string]any{"name": "task_get", "arguments": map[string]any{"task": 1}})); isErr || !strings.Contains(out, "## 验收标准") {
		t.Fatalf("task_get = %q", out)
	}
	e.k.Released(orch.ID, ol.Token)
	if res := call(ol.Token, "tools/list", nil); res["status"] != http.StatusUnauthorized {
		t.Fatalf("作废的令牌 = %v", res)
	}
	// 执行 / 审查对话的令牌只在它是任务当前那一段时签发。
	stray, _ := e.st.CreateDevChatWith(ctx, store.NewDevChat{WorkspaceID: e.ws.ID, Tool: "claude", Role: store.DevChatRoleExecutor, TaskID: "nope"})
	if _, err := e.k.Launch(ctx, *e.ws, *stray); err == nil {
		t.Fatal("不属于任何任务的执行对话不该拿到令牌")
	}
}

func TestDevTaskMainInboxCoalesces(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	main, _ := e.st.GetDevChatByRole(ctx, e.ws.ID, store.DevChatRoleMain)
	var wg sync.WaitGroup
	for _, text := range []string{"第一件事", "第二件事"} {
		wg.Add(1)
		go func(text string) {
			defer wg.Done()
			if _, err := e.chats.Enqueue(ctx, main, devchat.InboxInput{Source: store.InboxSourceUser, Body: text}); err != nil {
				t.Error(err)
			}
		}(text)
	}
	wg.Wait()
	if items, _ := e.chats.Inbox(ctx, main.ID); len(items) != 2 {
		t.Fatalf("连发的两条应先排队：%d", len(items))
	}
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(e.readLog("main"), "=====") && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	log := e.readLog("main")
	if strings.Count(log, "=====") != 1 || !strings.Contains(log, "收件箱里有 2 条") || !strings.Contains(log, "第一件事") || !strings.Contains(log, "第二件事") ||
		!strings.Contains(log, "# 角色：主对话") {
		t.Fatalf("两条消息应合成一轮（带角色说明）：\n%s", log)
	}
	evs, _ := e.st.ListDevChatEvents(ctx, main.ID, 0, 1000)
	users := 0
	for _, ev := range evs {
		if ev.Kind == store.DevChatEventUser {
			users++
			if strings.Contains(ev.Body, "角色") {
				t.Fatal("时间线上的用户消息不该带角色说明")
			}
		}
	}
	if users != 2 {
		t.Fatalf("时间线上应各自落一条用户消息：%d", users)
	}
}

// TestDevTaskRecover：设备重启（CLI 进程随 SSH 连接消失）后按库恢复：执行中的任务续接执行对话并投「继续」，报告到了
// 照常验证；等决定的任务原地等。
func TestDevTaskRecover(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.behave("hang", "approve")
	a := e.create("Running", "feature")
	b := e.create("Waiting", "feature")
	if _, err := e.k.Dispatch(ctx, e.ws, 1, e.exec.ID, "", "试试"); err != nil {
		t.Fatal(err)
	}
	a = e.wait(a.ID, store.DevTaskRunning)
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(e.readLog("executor"), "=====") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	e.stop()
	if cur, _ := e.st.GetDevTask(ctx, a.ID); cur.Status != store.DevTaskRunning {
		t.Fatalf("停机不改任务状态：%s", cur.Status)
	}
	if evs := e.events(a.ID); evs["resumed"] != 0 || evs["failed"] != 0 {
		t.Fatalf("停机时关进程引起的中止不是任务失败：%v", evs)
	}
	e.behave("", "approve")
	e.start()
	e.k.Recover(ctx)
	a = e.wait(a.ID, store.DevTaskDeciding)
	if !strings.Contains(e.readLog("executor"), "设备重启过") || e.events(a.ID)["resumed"] != 1 {
		t.Fatalf("重启后应续接执行对话并投「继续」：\n%s", e.readLog("executor"))
	}
	if row, _ := e.st.GetDevChat(ctx, a.ExecutorChatID); row.SessionID == "" {
		t.Fatal("执行对话应按会话 id 续接")
	}
	if cur, _ := e.st.GetDevTask(ctx, b.ID); cur.Status != store.DevTaskReady {
		t.Fatalf("没派的任务原地等：%s", cur.Status)
	}
}
