package devchat

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
)

// 测试扮演 `grok agent stdio`：按 grok 1.0.x 实测的 ACP 消息形态应答。

const grokSID = "sess_grok"

// grokTailProc 给假进程带上 stderr 尾段。
type grokTailProc struct {
	*fakeProc
	tail string
}

func (p grokTailProc) StderrTail() string { return p.tail }

func grokRecv(t *testing.T, p *fakeProc, method string) map[string]any {
	t.Helper()
	m := p.Recv(t)
	if m == nil {
		t.Fatalf("等 %s 时 stdin 已关", method)
	}
	if m["method"] != method {
		t.Fatalf("想要 %s，驱动写了 %v", method, m)
	}
	return m
}

func grokParams(m map[string]any) map[string]any {
	p, _ := m["params"].(map[string]any)
	return p
}

func grokReply(t *testing.T, p *fakeProc, req map[string]any, result any) {
	t.Helper()
	p.Send(t, map[string]any{"jsonrpc": "2.0", "id": req["id"], "result": result})
}

func grokUpdate(t *testing.T, p *fakeProc, sid string, update map[string]any) {
	t.Helper()
	p.Send(t, map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": sid, "update": update}})
}

func grokChunk(kind, text string) map[string]any {
	return map[string]any{"sessionUpdate": kind, "content": map[string]string{"type": "text", "text": text}}
}

type grokStarted struct {
	s   Session
	err error
}

func grokStartAsync(proc Proc, resume string) <-chan grokStarted {
	ch := make(chan grokStarted, 1)
	go func() {
		s, err := Grok.Start(context.Background(), StartRequest{Proc: proc, Dir: "/home/u/ws", Resume: resume, Version: "2609261200-abcd"})
		ch <- grokStarted{s, err}
	}()
	return ch
}

func grokWaitStart(t *testing.T, ch <-chan grokStarted) grokStarted {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("握手未返回")
		return grokStarted{}
	}
}

// grokStart 完成一次不需认证的新会话握手。
func grokStart(t *testing.T, p *fakeProc) Session {
	t.Helper()
	ch := grokStartAsync(p, "")
	grokReply(t, p, grokRecv(t, p, "initialize"), map[string]any{"protocolVersion": 1, "_meta": map[string]any{}})
	grokReply(t, p, grokRecv(t, p, "session/new"), map[string]any{"sessionId": grokSID})
	r := grokWaitStart(t, ch)
	if r.err != nil {
		t.Fatal(r.err)
	}
	t.Cleanup(func() { _ = r.s.Close(); p.Exit() })
	return r.s
}

type grokRunResult struct {
	o   Outcome
	err error
}

func grokRun(ctx context.Context, s Session, text string, sink Sink) <-chan grokRunResult {
	ch := make(chan grokRunResult, 1)
	go func() {
		o, err := s.Run(ctx, Prompt{Text: text}, sink)
		ch <- grokRunResult{o, err}
	}()
	return ch
}

func grokWait(t *testing.T, ch <-chan grokRunResult) grokRunResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("Run 未返回")
		return grokRunResult{}
	}
}

// grokPrompt 读 session/prompt 并核对它的形态。
func grokPrompt(t *testing.T, p *fakeProc, text string) map[string]any {
	t.Helper()
	m := grokRecv(t, p, "session/prompt")
	want := map[string]any{"sessionId": grokSID, "prompt": []any{map[string]any{"type": "text", "text": text}}}
	if !reflect.DeepEqual(grokParams(m), want) {
		t.Fatalf("session/prompt 参数 %v", grokParams(m))
	}
	return m
}

func TestGrokArgsEnv(t *testing.T) {
	if got := Grok.Args(LaunchArgs{Dir: "/w"}); !reflect.DeepEqual(got, []string{"agent", "stdio"}) {
		t.Fatal(got)
	}
	if got := Grok.Args(LaunchArgs{Dir: "/w", Resume: "sess_1"}); !reflect.DeepEqual(got, []string{"agent", "stdio"}) {
		t.Fatal(got)
	}
	if !reflect.DeepEqual(Grok.Env, map[string]string{"GROK_FOLDER_TRUST": "0"}) || Grok.Name != "grok" || Grok.Label != "Grok Build" {
		t.Fatalf("%+v", Grok)
	}
}

func TestGrokHandshakeNewWithAuth(t *testing.T) {
	p := newFakeProc()
	defer p.Exit()
	ch := grokStartAsync(p, "")
	init := grokRecv(t, p, "initialize")
	wantInit := map[string]any{
		"protocolVersion":    float64(1),
		"clientCapabilities": map[string]any{},
		"clientInfo":         map[string]any{"name": "llmgate", "version": "2609261200-abcd"},
	}
	if !reflect.DeepEqual(grokParams(init), wantInit) {
		t.Fatalf("initialize 参数 %v", grokParams(init))
	}
	grokReply(t, p, init, map[string]any{"protocolVersion": 1, "_meta": map[string]any{"defaultAuthMethodId": "cached_token"}})
	auth := grokRecv(t, p, "authenticate")
	if !reflect.DeepEqual(grokParams(auth), map[string]any{"methodId": "cached_token", "_meta": map[string]any{"headless": true}}) {
		t.Fatalf("authenticate 参数 %v", grokParams(auth))
	}
	grokReply(t, p, auth, map[string]any{})
	nw := grokRecv(t, p, "session/new")
	if !reflect.DeepEqual(grokParams(nw), map[string]any{"cwd": "/home/u/ws", "mcpServers": []any{}}) {
		t.Fatalf("session/new 不该带 _meta：%v", grokParams(nw))
	}
	grokReply(t, p, nw, map[string]any{"sessionId": "sess_new"})
	r := grokWaitStart(t, ch)
	if r.err != nil {
		t.Fatal(r.err)
	}
	defer r.s.Close()
	if r.s.NativeID() != "sess_new" {
		t.Fatal(r.s.NativeID())
	}
}

func TestGrokHandshakeAuthFailure(t *testing.T) {
	p := newFakeProc()
	defer p.Exit()
	ch := grokStartAsync(p, "")
	grokReply(t, p, grokRecv(t, p, "initialize"), map[string]any{"protocolVersion": 1, "_meta": map[string]any{"defaultAuthMethodId": "xai.api_key"}})
	auth := grokRecv(t, p, "authenticate")
	p.Send(t, map[string]any{"jsonrpc": "2.0", "id": auth["id"], "error": map[string]any{"code": -32000, "message": "bad key xai-SECRET"}})
	r := grokWaitStart(t, ch)
	if r.err == nil || !strings.Contains(r.err.Error(), "-32000") || strings.Contains(r.err.Error(), "SECRET") {
		t.Fatalf("err=%v", r.err)
	}
	if p.Recv(t) != nil {
		t.Fatal("握手失败后 stdin 应关闭")
	}
}

func TestGrokHandshakeLoadDropsReplay(t *testing.T) {
	p := newFakeProc()
	defer p.Exit()
	ch := grokStartAsync(p, "sess_old")
	grokReply(t, p, grokRecv(t, p, "initialize"), map[string]any{"protocolVersion": 1})
	load := grokRecv(t, p, "session/load")
	if !reflect.DeepEqual(grokParams(load), map[string]any{"sessionId": "sess_old", "cwd": "/home/u/ws", "mcpServers": []any{}}) {
		t.Fatalf("session/load 参数 %v", grokParams(load))
	}
	// 回放历史：不能当成新事实。
	grokUpdate(t, p, "sess_old", map[string]any{"sessionUpdate": "user_message_chunk", "content": map[string]string{"type": "text", "text": "旧指令"}})
	grokUpdate(t, p, "sess_old", grokChunk("agent_message_chunk", "旧回复"))
	grokUpdate(t, p, "sess_old", map[string]any{"sessionUpdate": "tool_call", "toolCallId": "old1", "kind": "execute", "status": "completed", "rawInput": map[string]string{"command": "rm -rf old"}})
	grokReply(t, p, load, map[string]any{})
	r := grokWaitStart(t, ch)
	if r.err != nil {
		t.Fatal(r.err)
	}
	defer r.s.Close()
	if r.s.NativeID() != "sess_old" {
		t.Fatal(r.s.NativeID())
	}
	sink := &recSink{}
	run := grokRun(t.Context(), r.s, "继续", sink)
	m := grokRecv(t, p, "session/prompt")
	if grokParams(m)["sessionId"] != "sess_old" {
		t.Fatal(m)
	}
	grokUpdate(t, p, "sess_old", grokChunk("agent_message_chunk", "新回复"))
	grokReply(t, p, m, map[string]any{"stopReason": "end_turn"})
	res := grokWait(t, run)
	if res.err != nil || res.o.Status != OutcomeCompleted {
		t.Fatalf("%+v", res)
	}
	if !reflect.DeepEqual(sink.messages, []string{"新回复"}) || len(sink.commands) != 0 || !reflect.DeepEqual(sink.deltas, []string{"新回复"}) {
		t.Fatalf("回放混进了事实：messages=%v commands=%v deltas=%v", sink.messages, sink.commands, sink.deltas)
	}
}

func TestGrokTurn(t *testing.T) {
	p := newFakeProc()
	s := grokStart(t, p)
	sink := &recSink{}
	run := grokRun(t.Context(), s, "看看目录", sink)
	m := grokPrompt(t, p, "看看目录")

	grokUpdate(t, p, grokSID, grokChunk("agent_thought_chunk", "先"))
	grokUpdate(t, p, grokSID, grokChunk("agent_thought_chunk", "看看"))
	grokUpdate(t, p, grokSID, grokChunk("agent_message_chunk", "你好"))
	grokUpdate(t, p, grokSID, grokChunk("agent_message_chunk", "世界"))
	// 别的会话的通知一律忽略。
	grokUpdate(t, p, "other", grokChunk("agent_message_chunk", "串台"))
	grokUpdate(t, p, "other", map[string]any{"sessionUpdate": "tool_call", "toolCallId": "x1", "kind": "execute", "status": "completed"})

	// 命令：tool_call 先到（无 kind），kind 在 update 里补上，输出是数值字节数组。
	grokUpdate(t, p, grokSID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "c1", "title": "run_terminal_command", "status": "pending", "rawInput": map[string]string{"command": "ls nope"}})
	grokUpdate(t, p, grokSID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "c1", "kind": "execute", "status": "in_progress"})

	// 权限：allow_once 优先。
	p.Send(t, map[string]any{"jsonrpc": "2.0", "id": "perm-1", "method": "session/request_permission", "params": map[string]any{
		"sessionId": grokSID, "toolCall": map[string]any{"toolCallId": "c1"},
		"options": []any{
			map[string]string{"kind": "reject_once", "optionId": "no"},
			map[string]string{"kind": "allow_always", "optionId": "always"},
			map[string]string{"kind": "allow_once", "optionId": "once"},
		},
	}})
	if rep := p.Recv(t); rep["id"] != "perm-1" || !reflect.DeepEqual(rep["result"], map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "once"}}) {
		t.Fatalf("权限应答 %v", rep)
	}
	// 未声明的客户端能力答 -32601。
	p.Send(t, map[string]any{"jsonrpc": "2.0", "id": 9, "method": "fs/read_text_file", "params": map[string]any{"sessionId": grokSID, "path": "/etc/passwd"}})
	if rep := p.Recv(t); rep["id"] != float64(9) || rep["error"].(map[string]any)["code"] != float64(-32601) {
		t.Fatalf("反向请求应答 %v", rep)
	}

	var out []int
	for _, b := range []byte("no such file") {
		out = append(out, int(b))
	}
	grokUpdate(t, p, grokSID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "c1", "status": "completed", "rawOutput": map[string]any{"exit_code": 2, "output": out}})
	// 重复终态不重复报。
	grokUpdate(t, p, grokSID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "c1", "status": "completed"})

	// 改文件：locations 与 diff 路径去重。
	grokUpdate(t, p, grokSID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "e1", "title": "edit", "kind": "edit", "status": "in_progress", "locations": []any{map[string]string{"path": "/home/u/ws/a.md"}}})
	grokUpdate(t, p, grokSID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "e1", "status": "completed", "content": []any{
		map[string]any{"type": "diff", "path": "/home/u/ws/a.md", "oldText": "a", "newText": "b"},
	}})
	grokUpdate(t, p, grokSID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "d1", "title": "delete", "kind": "delete", "status": "completed", "rawInput": map[string]string{"path": "/home/u/ws/old.txt"}})
	// 没改成的文件不报 FileChange。
	grokUpdate(t, p, grokSID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "e2", "title": "edit", "kind": "edit", "status": "failed", "locations": []any{map[string]string{"path": "/home/u/ws/ro.md"}}, "rawInput": map[string]string{"path": "/home/u/ws/ro.md"}})
	// 读文件 / 搜索：ToolUse。
	grokUpdate(t, p, grokSID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "r1", "title": "read_file", "kind": "read", "status": "pending", "locations": []any{map[string]string{"path": "/home/u/ws/b.go"}}})
	grokUpdate(t, p, grokSID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "r1", "status": "completed"})
	long := strings.Repeat("好", 300)
	grokUpdate(t, p, grokSID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "s1", "kind": "search", "status": "completed", "rawInput": map[string]any{"q": long}})

	grokUpdate(t, p, grokSID, grokChunk("agent_message_chunk", "尾帧"))
	grokReply(t, p, m, map[string]any{"stopReason": "end_turn", "_meta": map[string]any{
		"inputTokens": 1, "outputTokens": 1,
		"usage": map[string]any{"modelUsage": map[string]any{
			"grok-a": map[string]int{"inputTokens": 100, "outputTokens": 7},
			"grok-b": map[string]int{"inputTokens": 23, "outputTokens": 1},
		}},
	}})
	// 应答之后才到的通知不属于这一轮。
	res := grokWait(t, run)
	if res.err != nil || res.o.Status != OutcomeCompleted {
		t.Fatalf("%+v", res)
	}
	grokUpdate(t, p, grokSID, grokChunk("agent_message_chunk", "迟到"))

	if !reflect.DeepEqual(sink.reasoning, []string{"先看看"}) {
		t.Fatalf("reasoning=%v", sink.reasoning)
	}
	if !reflect.DeepEqual(sink.deltas, []string{"你好", "世界", "尾帧"}) || !reflect.DeepEqual(sink.messages, []string{"你好世界", "尾帧"}) {
		t.Fatalf("deltas=%v messages=%v", sink.deltas, sink.messages)
	}
	if len(sink.commands) != 1 {
		t.Fatalf("commands=%+v", sink.commands)
	}
	c := sink.commands[0]
	if c.Command != "ls nope" || c.Output != "no such file" || c.ExitCode == nil || *c.ExitCode != 2 || c.Dur < 0 {
		t.Fatalf("command=%+v", c)
	}
	wantFiles := [][2]string{{"/home/u/ws/a.md", FileWrite}, {"/home/u/ws/old.txt", FileDelete}}
	if !reflect.DeepEqual(sink.files, wantFiles) {
		t.Fatalf("files=%v", sink.files)
	}
	if len(sink.tools) != 3 || sink.tools[0] != [2]string{"edit", "/home/u/ws/ro.md"} || sink.tools[1] != [2]string{"read_file", "/home/u/ws/b.go"} || sink.tools[2][0] != "search" {
		t.Fatalf("tools=%v", sink.tools)
	}
	if n := len([]rune(sink.tools[2][1])); n > grokTargetMax+1 || !strings.HasPrefix(sink.tools[2][1], `{"q":"好`) {
		t.Fatalf("摘要 %d 字：%q", n, sink.tools[2][1])
	}
	if sink.usageIn != 123 || sink.usageOut != 8 {
		t.Fatalf("usage=%d/%d", sink.usageIn, sink.usageOut)
	}
}

func TestGrokExecuteOutputFallbacks(t *testing.T) {
	p := newFakeProc()
	s := grokStart(t, p)
	sink := &recSink{}
	run := grokRun(t.Context(), s, "跑", sink)
	m := grokPrompt(t, p, "跑")
	// 输出只在 content 里、没有退出码。
	grokUpdate(t, p, grokSID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "c1", "kind": "execute", "status": "completed", "title": "bash",
		"content": []any{map[string]any{"type": "content", "content": map[string]string{"type": "text", "text": "hi\n"}}}})
	// 输出是字符串，带 stderr；命令缺省时用标题。
	grokUpdate(t, p, grokSID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "c2", "kind": "execute", "status": "failed", "title": "make",
		"rawOutput": map[string]any{"output": "out;", "stderr": "err", "exit_code": 0}})
	grokReply(t, p, m, map[string]any{"stopReason": "max_tokens"})
	if res := grokWait(t, run); res.o.Status != OutcomeCompleted {
		t.Fatalf("%+v", res)
	}
	if len(sink.commands) != 2 {
		t.Fatalf("%+v", sink.commands)
	}
	if c := sink.commands[0]; c.Command != "bash" || c.Output != "hi\n" || c.ExitCode != nil {
		t.Fatalf("%+v", c)
	}
	if c := sink.commands[1]; c.Command != "make" || c.Output != "out;err" || c.ExitCode == nil || *c.ExitCode != 0 {
		t.Fatalf("%+v", c)
	}
	// 没有用量字段时报 0。
	if sink.usageIn != 0 || sink.usageOut != 0 {
		t.Fatal(sink.usageIn, sink.usageOut)
	}
}

func TestGrokPermissionFallbacks(t *testing.T) {
	p := newFakeProc()
	s := grokStart(t, p)
	run := grokRun(t.Context(), s, "x", &recSink{})
	m := grokPrompt(t, p, "x")
	cases := []struct {
		options []any
		want    map[string]any
	}{
		{[]any{map[string]string{"kind": "reject_once", "optionId": "no"}, map[string]string{"kind": "allow_always", "optionId": "yes"}}, map[string]any{"outcome": "selected", "optionId": "yes"}},
		{[]any{map[string]string{"kind": "custom", "optionId": "first"}, map[string]string{"kind": "reject_once", "optionId": "no"}}, map[string]any{"outcome": "selected", "optionId": "first"}},
		{[]any{}, map[string]any{"outcome": "cancelled"}},
	}
	for i, c := range cases {
		p.Send(t, map[string]any{"jsonrpc": "2.0", "id": i, "method": "session/request_permission", "params": map[string]any{"sessionId": grokSID, "options": c.options}})
		rep := p.Recv(t)
		if !reflect.DeepEqual(rep["result"], map[string]any{"outcome": c.want}) {
			t.Fatalf("第 %d 个：%v", i, rep)
		}
	}
	grokReply(t, p, m, map[string]any{"stopReason": "end_turn"})
	grokWait(t, run)
}

func TestGrokStopReasons(t *testing.T) {
	p := newFakeProc()
	s := grokStart(t, p)
	for _, c := range []struct{ stop, status, err string }{
		{"end_turn", OutcomeCompleted, ""},
		{"max_tokens", OutcomeCompleted, ""},
		{"max_turn_requests", OutcomeCompleted, ""},
		{"cancelled", OutcomeInterrupted, ""},
		{"refusal", OutcomeFailed, "模型拒绝了这条指令"},
		{"something_new", OutcomeCompleted, ""},
	} {
		run := grokRun(t.Context(), s, c.stop, &recSink{})
		grokReply(t, p, grokPrompt(t, p, c.stop), map[string]any{"stopReason": c.stop})
		res := grokWait(t, run)
		if res.err != nil || res.o.Status != c.status || res.o.Error != c.err {
			t.Fatalf("%s：%+v", c.stop, res)
		}
	}
}

func TestGrokConcurrentRunRejected(t *testing.T) {
	p := newFakeProc()
	s := grokStart(t, p)
	run := grokRun(t.Context(), s, "a", &recSink{})
	m := grokPrompt(t, p, "a")
	if _, err := s.Run(t.Context(), Prompt{Text: "b"}, &recSink{}); err == nil {
		t.Fatal("同一时刻只允许一轮")
	}
	grokReply(t, p, m, map[string]any{"stopReason": "end_turn"})
	grokWait(t, run)
}

func TestGrokInterrupt(t *testing.T) {
	p := newFakeProc()
	s := grokStart(t, p)
	// 没有进行中的一轮时无操作。
	if err := s.Interrupt(t.Context()); err != nil {
		t.Fatal(err)
	}
	sink := &recSink{}
	run := grokRun(t.Context(), s, "slow", sink)
	m := grokPrompt(t, p, "slow")
	grokUpdate(t, p, grokSID, grokChunk("agent_message_chunk", "做到一半"))
	go func() { _ = s.Interrupt(context.Background()) }()
	c := grokRecv(t, p, "session/cancel")
	if _, hasID := c["id"]; hasID || !reflect.DeepEqual(grokParams(c), map[string]any{"sessionId": grokSID}) {
		t.Fatalf("session/cancel %v", c)
	}
	// 中止后到的权限请求答 cancelled。
	p.Send(t, map[string]any{"jsonrpc": "2.0", "id": "perm", "method": "session/request_permission", "params": map[string]any{"sessionId": grokSID, "options": []any{map[string]string{"kind": "allow_once", "optionId": "once"}}}})
	if rep := p.Recv(t); !reflect.DeepEqual(rep["result"], map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}) {
		t.Fatalf("%v", rep)
	}
	grokReply(t, p, m, map[string]any{"stopReason": "cancelled"})
	res := grokWait(t, run)
	if res.err != nil || res.o.Status != OutcomeInterrupted {
		t.Fatalf("%+v", res)
	}
	if !reflect.DeepEqual(sink.messages, []string{"做到一半"}) {
		t.Fatalf("%v", sink.messages)
	}
	// 会话仍可用。
	run = grokRun(t.Context(), s, "next", &recSink{})
	grokReply(t, p, grokPrompt(t, p, "next"), map[string]any{"stopReason": "end_turn"})
	if res := grokWait(t, run); res.o.Status != OutcomeCompleted {
		t.Fatalf("%+v", res)
	}
}

func TestGrokContextCancel(t *testing.T) {
	p := newFakeProc()
	s := grokStart(t, p)
	ctx, cancel := context.WithCancel(t.Context())
	run := grokRun(ctx, s, "slow", &recSink{})
	m := grokPrompt(t, p, "slow")
	cancel()
	grokRecv(t, p, "session/cancel")
	grokReply(t, p, m, map[string]any{"stopReason": "end_turn"})
	if res := grokWait(t, run); res.err != nil || res.o.Status != OutcomeInterrupted {
		t.Fatalf("%+v", res)
	}
}

func TestGrokInterruptTimeoutCloses(t *testing.T) {
	old := grokInterruptGrace
	grokInterruptGrace = 50 * time.Millisecond
	defer func() { grokInterruptGrace = old }()
	p := newFakeProc()
	s := grokStart(t, p)
	run := grokRun(t.Context(), s, "stuck", &recSink{})
	grokPrompt(t, p, "stuck")
	go func() { _ = s.Interrupt(context.Background()) }()
	grokRecv(t, p, "session/cancel")
	res := grokWait(t, run)
	if res.err != nil || res.o.Status != OutcomeInterrupted {
		t.Fatalf("%+v", res)
	}
	if p.Recv(t) != nil {
		t.Fatal("中止超时后 stdin 应关闭")
	}
	if _, err := s.Run(t.Context(), Prompt{Text: "again"}, &recSink{}); err == nil {
		t.Fatal("关闭后的会话不能再跑")
	}
}

func TestGrokProcessExitMidTurn(t *testing.T) {
	fp := newFakeProc()
	proc := grokTailProc{fp, "panic: boom\n"}
	ch := grokStartAsync(proc, "")
	grokReply(t, fp, grokRecv(t, fp, "initialize"), map[string]any{"protocolVersion": 1})
	grokReply(t, fp, grokRecv(t, fp, "session/new"), map[string]any{"sessionId": grokSID})
	r := grokWaitStart(t, ch)
	if r.err != nil {
		t.Fatal(r.err)
	}
	defer r.s.Close()
	run := grokRun(t.Context(), r.s, "x", &recSink{})
	grokPrompt(t, fp, "x")
	fp.Exit()
	res := grokWait(t, run)
	if res.err != nil || res.o.Status != OutcomeFailed || !strings.Contains(res.o.Error, "退出") || !strings.Contains(res.o.Error, "panic: boom") {
		t.Fatalf("%+v", res)
	}
	select {
	case <-r.s.Done():
	case <-time.After(time.Second):
		t.Fatal("Done 未关闭")
	}
}

func TestGrokHandshakeProcessExit(t *testing.T) {
	fp := newFakeProc()
	ch := grokStartAsync(grokTailProc{fp, "grok: unknown command\n"}, "")
	grokRecv(t, fp, "initialize")
	fp.Exit()
	r := grokWaitStart(t, ch)
	if r.err == nil || !strings.Contains(r.err.Error(), "grok: unknown command") {
		t.Fatalf("err=%v", r.err)
	}
}

func TestGrokErrorsHideBody(t *testing.T) {
	p := newFakeProc()
	defer p.Exit()
	ch := grokStartAsync(p, "")
	grokReply(t, p, grokRecv(t, p, "initialize"), map[string]any{"protocolVersion": 1})
	nw := grokRecv(t, p, "session/new")
	p.Send(t, map[string]any{"jsonrpc": "2.0", "id": nw["id"], "error": map[string]any{"code": -32603, "message": "token sk_LEAK", "data": "sk_LEAK"}})
	if r := grokWaitStart(t, ch); r.err == nil || strings.Contains(r.err.Error(), "LEAK") || !strings.Contains(r.err.Error(), "-32603") {
		t.Fatalf("err=%v", r.err)
	}

	p2 := newFakeProc()
	s := grokStart(t, p2)
	run := grokRun(t.Context(), s, "x", &recSink{})
	m := grokPrompt(t, p2, "x")
	p2.Send(t, map[string]any{"jsonrpc": "2.0", "id": m["id"], "error": map[string]any{"code": -32000, "message": "upstream said sk_LEAK"}})
	res := grokWait(t, run)
	if res.o.Status != OutcomeFailed || strings.Contains(res.o.Error, "LEAK") || !strings.Contains(res.o.Error, "-32000") {
		t.Fatalf("%+v", res)
	}
}

func TestGrokCloseIdempotent(t *testing.T) {
	p := newFakeProc()
	s := grokStart(t, p)
	if s.Close() != nil || s.Close() != nil {
		t.Fatal("Close")
	}
	if p.Recv(t) != nil {
		t.Fatal("Close 应关 stdin")
	}
}

// 续接落到内置模型（会话里存的是上游名）且有对应的 gate 受管条目：握手里切回受管条目。
func TestGrokLoadRestoresGateModel(t *testing.T) {
	p := newFakeProc()
	defer p.Exit()
	ch := grokStartAsync(p, "sess_old")
	grokReply(t, p, grokRecv(t, p, "initialize"), map[string]any{"protocolVersion": 1})
	grokReply(t, p, grokRecv(t, p, "session/load"), map[string]any{"models": map[string]any{
		"currentModelId":  "grok-4.5",
		"availableModels": []any{map[string]any{"modelId": "grok-4.5"}, map[string]any{"modelId": "llmgate-grok-4.5"}, map[string]any{"modelId": "llmgate-grok-4.7"}},
	}})
	set := grokRecv(t, p, "session/set_config_option")
	if !reflect.DeepEqual(grokParams(set), map[string]any{"sessionId": "sess_old", "configId": "model", "value": "llmgate-grok-4.5"}) {
		t.Fatalf("切模型参数 %v", grokParams(set))
	}
	// 老版本不认 set_config_option：退回 set_model。
	p.Send(t, map[string]any{"jsonrpc": "2.0", "id": set["id"], "error": map[string]any{"code": -32601, "message": "method not found"}})
	setModel := grokRecv(t, p, "session/set_model")
	if !reflect.DeepEqual(grokParams(setModel), map[string]any{"sessionId": "sess_old", "modelId": "llmgate-grok-4.5"}) {
		t.Fatalf("set_model 参数 %v", grokParams(setModel))
	}
	grokReply(t, p, setModel, map[string]any{})
	r := grokWaitStart(t, ch)
	if r.err != nil {
		t.Fatal(r.err)
	}
	if _, current := r.s.Models(); current != "llmgate-grok-4.5" {
		t.Fatalf("切回后当前模型 = %q", current)
	}
	r.s.Close()
}

func TestGrokModels(t *testing.T) {
	desc := "SpaceXAI's latest frontier model"
	newResp := map[string]any{"sessionId": grokSID, "models": map[string]any{
		"currentModelId": "llmgate-grok-4.5",
		"availableModels": []any{
			map[string]any{"modelId": "grok-4.6", "name": "Grok 4.6", "description": desc},
			map[string]any{"modelId": "llmgate-grok-4.5", "name": "Agents Gate · Grok 4.5", "description": nil},
			map[string]any{"modelId": "llmgate-grok-4.7", "name": "Agents Gate · Grok 4.7", "description": desc},
		},
	}}
	for _, tc := range []struct {
		viaGate bool
		want    []Model
	}{
		// 经 gate 只列受管条目：内置模型会绕开设备直连 xAI。
		{true, []Model{{ID: "llmgate-grok-4.5", Label: "Agents Gate · Grok 4.5"}, {ID: "llmgate-grok-4.7", Label: "Agents Gate · Grok 4.7", Description: desc}}},
		{false, []Model{{ID: "grok-4.6", Label: "Grok 4.6", Description: desc}, {ID: "llmgate-grok-4.5", Label: "Agents Gate · Grok 4.5"}, {ID: "llmgate-grok-4.7", Label: "Agents Gate · Grok 4.7", Description: desc}}},
	} {
		p := newFakeProc()
		ch := make(chan grokStarted, 1)
		go func() {
			s, err := Grok.Start(context.Background(), StartRequest{Proc: p, Dir: "/home/u/ws", ViaGate: tc.viaGate})
			ch <- grokStarted{s, err}
		}()
		grokReply(t, p, grokRecv(t, p, "initialize"), map[string]any{"protocolVersion": 1})
		grokReply(t, p, grokRecv(t, p, "session/new"), newResp)
		r := grokWaitStart(t, ch)
		if r.err != nil {
			t.Fatal(r.err)
		}
		models, current := r.s.Models()
		if !reflect.DeepEqual(models, tc.want) || current != "llmgate-grok-4.5" {
			t.Fatalf("经 gate=%v：可选模型 = %+v，当前 = %q", tc.viaGate, models, current)
		}
		done := make(chan error, 1)
		go func() { done <- r.s.SetModel(context.Background(), "llmgate-grok-4.7") }()
		set := grokRecv(t, p, "session/set_config_option")
		if !reflect.DeepEqual(grokParams(set), map[string]any{"sessionId": grokSID, "configId": "model", "value": "llmgate-grok-4.7"}) {
			t.Fatalf("切模型参数 %v", grokParams(set))
		}
		grokReply(t, p, set, map[string]any{})
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if _, current = r.s.Models(); current != "llmgate-grok-4.7" {
			t.Fatalf("换后当前 = %q", current)
		}
		// 失败只报错误码，当前模型不变。
		go func() { done <- r.s.SetModel(context.Background(), "llmgate-grok-4.5") }()
		set = grokRecv(t, p, "session/set_config_option")
		p.Send(t, map[string]any{"jsonrpc": "2.0", "id": set["id"], "error": map[string]any{"code": -32602, "message": "secret-body"}})
		if err := <-done; err == nil || strings.Contains(err.Error(), "secret-body") || !strings.Contains(err.Error(), "-32602") {
			t.Fatalf("切换失败 = %v", err)
		}
		if _, current = r.s.Models(); current != "llmgate-grok-4.7" {
			t.Fatalf("失败后当前 = %q", current)
		}
		r.s.Close()
		p.Exit()
	}
}

// 已经是受管条目、或没有对应受管条目（直接启动）：不切。
func TestGrokLoadKeepsModel(t *testing.T) {
	for _, models := range []map[string]any{
		{"currentModelId": "llmgate-grok-4.5", "availableModels": []any{map[string]any{"modelId": "llmgate-grok-4.5"}}},
		{"currentModelId": "grok-4.5", "availableModels": []any{map[string]any{"modelId": "grok-4.5"}, map[string]any{"modelId": "grok-4.7"}}},
	} {
		p := newFakeProc()
		ch := grokStartAsync(p, "sess_old")
		grokReply(t, p, grokRecv(t, p, "initialize"), map[string]any{"protocolVersion": 1})
		grokReply(t, p, grokRecv(t, p, "session/load"), map[string]any{"models": models})
		r := grokWaitStart(t, ch)
		if r.err != nil {
			t.Fatal(r.err)
		}
		r.s.Close()
		if m := p.Recv(t); m != nil {
			t.Fatalf("不该再发请求：%v", m)
		}
		p.Exit()
	}
}

// grokEffortOpt 是 configOptions 里思考强度那一项。
func grokEffortOpt(current string, values ...string) map[string]any {
	opts := []any{}
	for _, v := range values {
		opts = append(opts, map[string]any{"value": v, "name": v, "description": v + " 说明"})
	}
	return map[string]any{"id": "reasoning_effort", "name": "Reasoning Effort", "category": "thought_level", "type": "select", "currentValue": current, "options": opts}
}

// grokModelOpt 是 configOptions 里模型那一项。
func grokModelOpt(current string) map[string]any {
	return map[string]any{"id": "model", "name": "Model", "category": "model", "type": "select", "currentValue": current, "options": []any{}}
}

// grokEfforts 是 availableModels[]._meta 里的档位菜单。
func grokEfforts(def string, values ...string) map[string]any {
	list := []any{}
	for _, v := range values {
		list = append(list, map[string]any{"id": v, "value": v, "label": v, "description": v + " 说明", "default": v == def})
	}
	return map[string]any{"supportsReasoningEffort": true, "reasoningEffort": def, "reasoningEfforts": list}
}

func TestGrokEffort(t *testing.T) {
	p := newFakeProc()
	ch := make(chan grokStarted, 1)
	go func() {
		s, err := Grok.Start(context.Background(), StartRequest{Proc: p, Dir: "/home/u/ws", ViaGate: true})
		ch <- grokStarted{s, err}
	}()
	grokReply(t, p, grokRecv(t, p, "initialize"), map[string]any{"protocolVersion": 1})
	grokReply(t, p, grokRecv(t, p, "session/new"), map[string]any{"sessionId": grokSID,
		"models": map[string]any{"currentModelId": "llmgate-grok-4.7", "availableModels": []any{
			map[string]any{"modelId": "llmgate-grok-4.7", "name": "Agents Gate · Grok 4.7", "_meta": grokEfforts("high", "xhigh", "high", "medium", "low")},
			map[string]any{"modelId": "llmgate-grok-4.5", "name": "Agents Gate · Grok 4.5", "_meta": grokEfforts("high", "high", "medium", "low")},
			map[string]any{"modelId": "llmgate-grok-plain", "name": "Agents Gate · Plain"},
			map[string]any{"modelId": "llmgate-grok-4.8", "name": "Agents Gate · Grok 4.8"},
		}},
		"configOptions": []any{grokModelOpt("llmgate-grok-4.7"), grokEffortOpt("high", "xhigh", "high", "medium", "low")},
	})
	r := grokWaitStart(t, ch)
	if r.err != nil {
		t.Fatal(r.err)
	}
	s := r.s
	t.Cleanup(func() { _ = s.Close(); p.Exit() })
	models, _ := s.Models()
	if m := models[1]; m.DefaultEffort != "high" || !reflect.DeepEqual(m.Efforts, []Effort{{ID: "high", Label: "高", Description: "high 说明"}, {ID: "medium", Label: "中", Description: "medium 说明"}, {ID: "low", Label: "低", Description: "low 说明"}}) {
		t.Fatalf("Grok 4.5 的档位 = %+v", m)
	}
	if models[0].Efforts[0].Label != "超高" || len(models[2].Efforts) != 0 || s.Effort() != "high" {
		t.Fatalf("可选模型 = %+v，当前档位 = %q", models, s.Effort())
	}

	// 换档位：经思考强度那一项配置，值是字符串；应答的全量配置项刷新读数。
	done := make(chan error, 1)
	go func() { done <- s.SetEffort(context.Background(), "xhigh") }()
	set := grokRecv(t, p, "session/set_config_option")
	if !reflect.DeepEqual(grokParams(set), map[string]any{"sessionId": grokSID, "configId": "reasoning_effort", "value": "xhigh"}) {
		t.Fatalf("换档位参数 %v", grokParams(set))
	}
	grokReply(t, p, set, map[string]any{"configOptions": []any{grokModelOpt("llmgate-grok-4.7"), grokEffortOpt("xhigh", "xhigh", "high", "medium", "low")}})
	if err := <-done; err != nil || s.Effort() != "xhigh" {
		t.Fatalf("换档位 = %v，当前 = %q", err, s.Effort())
	}

	// 换到没有 xhigh 的模型：Grok 沿用旧档位，驱动改设成新模型的缺省档位。
	go func() { done <- s.SetModel(context.Background(), "llmgate-grok-4.5") }()
	set = grokRecv(t, p, "session/set_config_option")
	grokReply(t, p, set, map[string]any{"configOptions": []any{grokModelOpt("llmgate-grok-4.5"), grokEffortOpt("xhigh", "high", "medium", "low")}})
	set = grokRecv(t, p, "session/set_config_option")
	if grokParams(set)["configId"] != "reasoning_effort" || grokParams(set)["value"] != "high" {
		t.Fatalf("应改设成新模型的缺省档位：%v", grokParams(set))
	}
	grokReply(t, p, set, map[string]any{"configOptions": []any{grokModelOpt("llmgate-grok-4.5"), grokEffortOpt("high", "high", "medium", "low")}})
	if err := <-done; err != nil || s.Effort() != "high" {
		t.Fatalf("换模型 = %v，当前档位 = %q", err, s.Effort())
	}

	// Grok 拒绝：只报错误码。
	go func() { done <- s.SetEffort(context.Background(), "medium") }()
	set = grokRecv(t, p, "session/set_config_option")
	p.Send(t, map[string]any{"jsonrpc": "2.0", "id": set["id"], "error": map[string]any{"code": -32602, "message": "secret-body"}})
	if err := <-done; err == nil || strings.Contains(err.Error(), "secret-body") || !strings.Contains(err.Error(), "-32602") || s.Effort() != "high" {
		t.Fatalf("拒绝时 = %v，当前 = %q", err, s.Effort())
	}

	// 没有档位菜单的模型：配置项里没有思考强度那一项，不能换，也不发请求。
	go func() { done <- s.SetModel(context.Background(), "llmgate-grok-plain") }()
	grokReply(t, p, grokRecv(t, p, "session/set_config_option"), map[string]any{"configOptions": []any{grokModelOpt("llmgate-grok-plain")}})
	if err := <-done; err != nil || s.Effort() != "" {
		t.Fatalf("换到没有档位的模型 = %v，当前档位 = %q", err, s.Effort())
	}
	if err := s.SetEffort(context.Background(), "low"); err == nil {
		t.Fatal("没有档位菜单时不该能换")
	}

	// 模型 _meta 没报档位：用配置项的选项补上当前模型的可选档位。
	go func() { done <- s.SetModel(context.Background(), "llmgate-grok-4.8") }()
	grokReply(t, p, grokRecv(t, p, "session/set_config_option"), map[string]any{"configOptions": []any{grokModelOpt("llmgate-grok-4.8"), grokEffortOpt("low", "high", "low")}})
	if err := <-done; err != nil || s.Effort() != "low" {
		t.Fatalf("换到 4.8 = %v，当前档位 = %q", err, s.Effort())
	}
	models, current := s.Models()
	if efforts := modelEfforts(models, current); len(efforts) != 2 || efforts[0].ID != "high" || efforts[1].Description != "low 说明" {
		t.Fatalf("补上的档位 = %+v", efforts)
	}
}
