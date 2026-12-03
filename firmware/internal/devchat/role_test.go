package devchat

// 带角色的对话（任务编排）的离线验收：各工具附加 MCP 服务器与只读约束的方式、节点上 0600 的配置目录、远程转发上
// 只放行 /devtask-mcp、每个进程第一条指令前加角色说明、一轮结束回调、关进程作废令牌、收件箱在拉不起来时放回。

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/store"
)

func TestRoleArgs(t *testing.T) {
	role := &RoleArgs{MCPName: "llmgate", MCPURL: "http://127.0.0.1:4242/devtask-mcp", MCPToken: "tok", ConfigFile: "/h/.cache/llmgate/devtask/C1/mcp.json",
		TokenEnv: "LLMGATE_DEVTASK_TOKEN", ReadOnly: true}
	got := Claude.Args(LaunchArgs{Dir: "/w", Resume: "s1", Role: role})
	want := []string{"-p", "--mcp-config", "/h/.cache/llmgate/devtask/C1/mcp.json", "--disallowedTools", claudeReadOnlyDenied,
		"--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--include-partial-messages", "--replay-user-messages",
		"--permission-prompt-tool", "stdio", "--resume", "s1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Claude 角色参数 = %q", got)
	}
	if slices.Contains(got, "--strict-mcp-config") || slices.Contains(got, "tok") {
		t.Fatalf("不能带 --strict-mcp-config，令牌不进参数：%q", got)
	}
	rw := *role
	rw.ReadOnly = false
	if got := Claude.Args(LaunchArgs{Dir: "/w", Role: &rw}); slices.Contains(got, "--disallowedTools") {
		t.Fatalf("执行者不禁用改文件的工具：%q", got)
	}
	got = Codex.Args(LaunchArgs{Dir: "/w", Role: role})
	want = []string{"-c", `projects."/w".trust_level="trusted"`, "-c", `mcp_servers.llmgate.url="http://127.0.0.1:4242/devtask-mcp"`,
		"-c", `mcp_servers.llmgate.bearer_token_env_var="LLMGATE_DEVTASK_TOKEN"`, "app-server"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Codex 角色参数 = %q", got)
	}
	if got := Grok.Args(LaunchArgs{Dir: "/w", Role: role}); !reflect.DeepEqual(got, []string{"agent", "stdio"}) {
		t.Fatalf("Grok 参数不变：%q", got)
	}
	servers := grokMCPServers(role)
	b, _ := json.Marshal(servers)
	if string(b) != `[{"headers":[{"name":"Authorization","value":"Bearer tok"}],"name":"llmgate","type":"http","url":"http://127.0.0.1:4242/devtask-mcp"}]` {
		t.Fatalf("Grok mcpServers = %s", b)
	}
	if got := grokMCPServers(nil); len(got) != 0 {
		t.Fatalf("普通对话不带 mcpServers：%v", got)
	}
}

// TestCodexRoleSandboxAndProbe：只读角色的线程以 sandbox read-only 开（续接同样带上）；只读模型时不开线程。
func TestCodexRoleSandboxAndProbe(t *testing.T) {
	handshake := func(req StartRequest) (map[string]any, error) {
		p := newFakeProc()
		req.Proc = p
		ch := make(chan codexStartResult, 1)
		go func() {
			s, err := Codex.Start(context.Background(), req)
			ch <- codexStartResult{s, err}
		}()
		m := p.Recv(t)
		p.Send(t, codexReply(m["id"], map[string]any{}))
		p.Recv(t) // initialized
		m = p.Recv(t)
		p.Send(t, codexReply(m["id"], map[string]any{"data": []any{codexModelEntry("gpt-5.5", "GPT-5.5", "medium", false, "low", "medium")}}))
		var thread map[string]any
		if !req.Probe {
			m = p.Recv(t)
			thread = m["params"].(map[string]any)
			thread["method"] = m["method"]
			p.Send(t, codexReply(m["id"], map[string]any{"thread": map[string]any{"id": "th-9"}, "model": "gpt-5.5"}))
		}
		r := <-ch
		if r.err == nil {
			if models, _ := r.s.Models(); len(models) != 1 {
				t.Fatalf("模型清单 = %v", models)
			}
			_ = r.s.Close()
		}
		p.Exit()
		return thread, r.err
	}
	thread, err := handshake(StartRequest{Dir: "/w", Role: &RoleArgs{ReadOnly: true}})
	if err != nil || thread["method"] != "thread/start" || thread["sandbox"] != "read-only" {
		t.Fatalf("只读角色 thread/start = %v（err=%v）", thread, err)
	}
	thread, err = handshake(StartRequest{Dir: "/w", Resume: "th-1", Role: &RoleArgs{ReadOnly: true}})
	if err != nil || thread["method"] != "thread/resume" || thread["sandbox"] != "read-only" || thread["threadId"] != "th-1" {
		t.Fatalf("只读角色 thread/resume = %v（err=%v）", thread, err)
	}
	thread, err = handshake(StartRequest{Dir: "/w", Role: &RoleArgs{}})
	if err != nil || thread["sandbox"] != nil {
		t.Fatalf("执行者不传 sandbox：%v（err=%v）", thread, err)
	}
	if _, err := handshake(StartRequest{Dir: "/w", Probe: true}); err != nil {
		t.Fatalf("只读模型的握手：%v", err)
	}
}

func TestGrokRoleMCPServers(t *testing.T) {
	p := newFakeProc()
	ch := make(chan grokStarted, 1)
	go func() {
		s, err := Grok.Start(context.Background(), StartRequest{Proc: p, Dir: "/home/u/ws", Role: &RoleArgs{MCPName: "llmgate", MCPURL: "http://127.0.0.1:1/devtask-mcp", MCPToken: "tok"}})
		ch <- grokStarted{s, err}
	}()
	grokReply(t, p, grokRecv(t, p, "initialize"), map[string]any{"protocolVersion": 1, "_meta": map[string]any{}})
	nw := grokRecv(t, p, "session/new")
	servers, _ := grokParams(nw)["mcpServers"].([]any)
	if len(servers) != 1 || servers[0].(map[string]any)["url"] != "http://127.0.0.1:1/devtask-mcp" {
		t.Fatalf("session/new 的 mcpServers = %v", grokParams(nw)["mcpServers"])
	}
	grokReply(t, p, nw, map[string]any{"sessionId": grokSID})
	r := grokWaitStart(t, ch)
	if r.err != nil {
		t.Fatal(r.err)
	}
	_ = r.s.Close()
	p.Exit()
}

func TestRoleSetupScript(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("本机没有 /bin/sh")
	}
	if _, err := roleSetupScript("../evil", map[string]string{"a": "b"}); err == nil {
		t.Fatal("对话 id 形态异常应被拒绝")
	}
	if _, err := roleSetupScript("01ABCDEFGHJKMNPQRSTVWXYZ00", map[string]string{"../x": "b"}); err == nil {
		t.Fatal("文件名形态异常应被拒绝")
	}
	home := t.TempDir()
	script, err := roleSetupScript("01ABCDEFGHJKMNPQRSTVWXYZ00", map[string]string{"mcp.json": `{"k":"it's $HOME"}`, "token": "tok"})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-s")
	cmd.Stdin, cmd.Env = strings.NewReader(script), []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".cache", "llmgate", "devtask", "01ABCDEFGHJKMNPQRSTVWXYZ00")
	if strings.TrimSpace(string(out)) != "dir="+dir || !roleDirRE.MatchString(dir) {
		t.Fatalf("输出 = %q", out)
	}
	for name, want := range map[string]string{"mcp.json": `{"k":"it's $HOME"}` + "\n", "token": "tok\n"} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q（err=%v）", name, got, err)
		}
		if fi, _ := os.Stat(filepath.Join(dir, name)); fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s 权限 = %v", name, fi.Mode().Perm())
		}
	}
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Fatalf("目录权限 = %v", fi.Mode().Perm())
	}
}

func TestMCPProxyOnlyForwardsEndpoint(t *testing.T) {
	var got []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusAccepted)
	}))
	defer up.Close()
	proxy, err := mcpProxy(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(proxy)
	defer srv.Close()
	for _, c := range []struct {
		method, path string
		code         int
	}{
		{http.MethodPost, MCPPath, http.StatusAccepted},
		{http.MethodGet, MCPPath, http.StatusMethodNotAllowed},
		{http.MethodPost, "/agents/claude/v1/messages", http.StatusNotFound},
		{http.MethodPost, "/devtask-mcp/../admin/v1/keys", http.StatusNotFound},
		{http.MethodPost, MCPPath + "?x=1", http.StatusNotFound},
	} {
		req, _ := http.NewRequest(c.method, srv.URL+c.path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer tok")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != c.code {
			t.Errorf("%s %s = %d，应为 %d", c.method, c.path, resp.StatusCode, c.code)
		}
	}
	if !reflect.DeepEqual(got, []string{"POST /devtask-mcp Bearer tok"}) {
		t.Fatalf("上游收到 = %q", got)
	}
	if _, err := mcpProxy("not a url"); err == nil {
		t.Fatal("回环地址形态异常应报错")
	}
}

// stubRoles 是编排内核的替身。
type stubRoles struct {
	mu        sync.Mutex
	launchErr error
	launched  []string
	released  []string
	turns     []TurnResult
	preambles int
}

func (s *stubRoles) Launch(_ context.Context, _ store.Workspace, row store.DevChat) (RoleLaunch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.launchErr != nil {
		return RoleLaunch{}, s.launchErr
	}
	tok := "tok-" + row.ID + "-" + string(rune('a'+len(s.launched)))
	s.launched = append(s.launched, tok)
	return RoleLaunch{Token: tok, ReadOnly: row.Role != store.DevChatRoleExecutor}, nil
}

func (s *stubRoles) Released(_, token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.released = append(s.released, token)
}

func (s *stubRoles) Preamble(context.Context, store.DevChat) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.preambles++
	return "ROLE-PREAMBLE"
}

func (s *stubRoles) TurnDone(_ store.DevChat, res TurnResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turns = append(s.turns, res)
}

func (s *stubRoles) InboxChanged(string) {}

func (s *stubRoles) snapshot() (launched, released []string, turns []TurnResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.launched), slices.Clone(s.released), slices.Clone(s.turns)
}

// TestDevChatRoleLaunch：执行对话在 worktree 里拉起，MCP 经远程转发可达（只到 /devtask-mcp、带令牌），角色说明只加在每个
// 进程第一条前面，关进程后令牌作废、节点上的配置目录删掉。
func TestDevChatRoleLaunch(t *testing.T) {
	e := newDevEnv(t)
	ctx := context.Background()
	var mcpHits []string
	var hitMu sync.Mutex
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		hitMu.Lock()
		mcpHits = append(mcpHits, r.URL.Path+" "+r.Header.Get("Authorization")+" "+string(body))
		hitMu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer up.Close()
	roles := &stubRoles{}
	e.m.SetRoles(roles)
	e.m.SetUpstream(up.URL)
	wt := filepath.Join(e.home, "workspaces", ".llmgate", "demo", "t1")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	row, err := e.st.CreateDevChatWith(ctx, store.NewDevChat{WorkspaceID: e.wsRow.ID, Tool: "claude", ViaGate: false, Role: store.DevChatRoleExecutor,
		TaskID: "T1", Dir: wt, Title: "#1 任务"})
	if err != nil {
		t.Fatal(err)
	}
	evs := e.submit(row, "第一条")
	msg := find(evs, store.DevChatEventAssistant)
	if msg == nil || !strings.Contains(msg.Body, "cwd="+wt) || !strings.Contains(msg.Body, "--mcp-config") || strings.Contains(msg.Body, "--disallowedTools") {
		t.Fatalf("执行对话的回复 = %s", dump(evs))
	}
	if user := find(evs, store.DevChatEventUser); user == nil || user.Body != "第一条" {
		t.Fatalf("时间线上的指令不带角色说明：%s", dump(evs))
	}
	cfgPath := filepath.Join(e.home, ".cache", "llmgate", "devtask", row.ID, "mcp.json")
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("节点上应有 MCP 配置：%v", err)
	}
	var cfg struct {
		MCPServers map[string]struct {
			Type    string            `json:"type"`
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	srv := cfg.MCPServers[MCPServerName]
	launched, _, _ := roles.snapshot()
	if srv.Type != "http" || !strings.HasPrefix(srv.URL, "http://127.0.0.1:") || !strings.HasSuffix(srv.URL, MCPPath) || srv.Headers["Authorization"] != "Bearer "+launched[0] {
		t.Fatalf("MCP 配置 = %+v", srv)
	}
	// 节点回环上的端口经这条 SSH 连接回到设备，只放行 /devtask-mcp。
	resp, err := http.Post(srv.URL, "application/json", strings.NewReader(`{"ping":1}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	other, _ := http.Post(strings.TrimSuffix(srv.URL, MCPPath)+"/agents/claude/v1/messages", "application/json", strings.NewReader("{}"))
	if other != nil {
		other.Body.Close()
	}
	hitMu.Lock()
	hits := slices.Clone(mcpHits)
	hitMu.Unlock()
	if resp.StatusCode != http.StatusAccepted || len(hits) != 1 || !strings.HasPrefix(hits[0], MCPPath+" ") || other == nil || other.StatusCode != http.StatusNotFound {
		t.Fatalf("远程转发：%d %q %v", resp.StatusCode, hits, other)
	}

	e.submit(row, "第二条")
	logText, _ := os.ReadFile(filepath.Join(e.home, "prompts.log"))
	prompts := strings.Split(strings.TrimSuffix(string(logText), "=====\n"), "=====\n")
	if len(prompts) != 2 || !strings.HasPrefix(prompts[0], "ROLE-PREAMBLE") || !strings.Contains(prompts[0], "第一条") || strings.Contains(prompts[1], "ROLE-PREAMBLE") {
		t.Fatalf("角色说明只加在进程的第一条前面：%q", prompts)
	}
	_, _, turns := roles.snapshot()
	if len(turns) != 2 || !turns[0].Started || turns[0].Outcome.Status != OutcomeCompleted || !strings.Contains(turns[1].LastMessage, "cwd=") {
		t.Fatalf("一轮结束的回调 = %+v", turns)
	}

	e.m.Stop(ctx, row.ID)
	_, released, _ := roles.snapshot()
	if len(released) != 1 || released[0] != launched[0] {
		t.Fatalf("关进程后令牌应作废：%q", released)
	}
	if _, err := os.Stat(filepath.Dir(cfgPath)); !os.IsNotExist(err) {
		t.Fatalf("关进程后节点上的配置目录应删掉：%v", err)
	}
	// 续接的新进程重新签令牌、重新加角色说明。
	e.submit(row, "第三条")
	logText, _ = os.ReadFile(filepath.Join(e.home, "prompts.log"))
	if prompts = strings.Split(strings.TrimSuffix(string(logText), "=====\n"), "=====\n"); len(prompts) != 3 || !strings.HasPrefix(prompts[2], "ROLE-PREAMBLE") {
		t.Fatalf("续接后的第一条也加角色说明：%q", prompts)
	}
	if launched, _, _ = roles.snapshot(); len(launched) != 2 || launched[0] == launched[1] {
		t.Fatalf("每次拉起一个令牌：%q", launched)
	}
}

// TestDevChatInbox：主对话的用户消息先排队（可改写、撤回），攒一会儿与系统项一起合成一轮；拉不起来时放回收件箱、
// 不重复落时间线。
func TestDevChatInbox(t *testing.T) {
	oldCoalesce, oldDelays := userCoalesce, inboxRetryDelays
	userCoalesce, inboxRetryDelays = 300*time.Millisecond, []time.Duration{time.Hour}
	t.Cleanup(func() { userCoalesce, inboxRetryDelays = oldCoalesce, oldDelays })
	e := newDevEnv(t)
	ctx := context.Background()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusAccepted) }))
	defer up.Close()
	roles := &stubRoles{launchErr: errors.New("还没有主对话配置")}
	e.m.SetRoles(roles)
	e.m.SetUpstream(up.URL)
	main, err := e.st.CreateDevChatWith(ctx, store.NewDevChat{WorkspaceID: e.wsRow.ID, Tool: "claude", Role: store.DevChatRoleMain, Title: "主对话"})
	if err != nil {
		t.Fatal(err)
	}
	free, _ := e.st.CreateDevChat(ctx, e.wsRow.ID, "claude", false)
	if _, err := e.m.Enqueue(ctx, free, InboxInput{Source: store.InboxSourceUser, Body: "x"}); err == nil {
		t.Fatal("普通对话没有收件箱")
	}
	a, err := e.m.Enqueue(ctx, main, InboxInput{Source: store.InboxSourceUser, Body: "第一件"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := e.m.Enqueue(ctx, main, InboxInput{Source: store.InboxSourceUser, Body: "第二件"})
	if _, err := e.m.Enqueue(ctx, main, InboxInput{Source: store.InboxSourceSystem, Category: store.InboxInfo, Kind: "merged", Body: "#1 合入了", Meta: map[string]any{"task_seq": 1}}); err != nil {
		t.Fatal(err)
	}
	if err := e.m.RewriteInbox(ctx, main, a.ID, "第一件（改）"); err != nil {
		t.Fatal(err)
	}
	if err := e.m.WithdrawInbox(ctx, main, b.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.m.WithdrawInbox(ctx, main, b.ID); err == nil {
		t.Fatal("撤回两次应报错")
	}
	// 拉不起来：取走的项放回收件箱，时间线上只有这一轮的失败。
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, _, turns := roles.snapshot(); len(turns) == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	_, _, turns := roles.snapshot()
	if len(turns) != 1 || turns[0].Started || turns[0].Outcome.Status != OutcomeFailed {
		t.Fatalf("拉不起来的回调 = %+v", turns)
	}
	e.waitIdle(main.ID)
	pending, _ := e.m.Inbox(ctx, main.ID)
	if len(pending) != 2 || pending[0].Body != "第一件（改）" || pending[1].Kind != "merged" {
		t.Fatalf("拉不起来时应放回收件箱：%+v", pending)
	}
	evs, _ := e.st.ListDevChatEvents(ctx, main.ID, 0, 100)
	if find(evs, store.DevChatEventUser) != nil || find(evs, store.DevChatEventTurn) == nil || !strings.Contains(find(evs, store.DevChatEventTurn).Body, "还没有主对话配置") {
		t.Fatalf("时间线 = %s", dump(evs))
	}
	// 配置补齐后唤醒：一轮取走全部，编号合成，用户消息与系统项各自落时间线。
	roles.mu.Lock()
	roles.launchErr = nil
	roles.mu.Unlock()
	e.m.Wake(main.ID)
	deadline = time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if _, _, turns := roles.snapshot(); len(turns) == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.waitIdle(main.ID)
	logText, _ := os.ReadFile(filepath.Join(e.home, "prompts.log"))
	if !strings.Contains(string(logText), "收件箱里有 2 条") || !strings.Contains(string(logText), "〔系统 · 通知 · merged〕") || strings.Contains(string(logText), "第二件") {
		t.Fatalf("合成的指令：%s", logText)
	}
	if pending, _ := e.m.Inbox(ctx, main.ID); len(pending) != 0 {
		t.Fatalf("取走后收件箱 = %+v", pending)
	}
	evs, _ = e.st.ListDevChatEvents(ctx, main.ID, 0, 100)
	user, notice := find(evs, store.DevChatEventUser), find(evs, store.DevChatEventNotice)
	if user == nil || user.Body != "第一件（改）" || notice == nil || notice.Title != "merged" || !strings.Contains(notice.Meta, `"category":"info"`) {
		t.Fatalf("时间线 = %s", dump(evs))
	}
	// 执行中来的只是通知（info）：不单独唤醒，随下一轮附上。
	if _, err := e.m.Enqueue(ctx, main, InboxInput{Source: store.InboxSourceSystem, Category: store.InboxInfo, Kind: "dispatched", Body: "派了"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if pending, _ := e.m.Inbox(ctx, main.ID); len(pending) != 1 {
		t.Fatalf("通知不单独唤醒：%+v", pending)
	}
	if err := e.m.Reopen(ctx, main); err != nil {
		t.Fatal(err)
	}
	if e.row(main.ID).SessionID != "" {
		t.Fatal("重开会话应清空会话 id")
	}
}
