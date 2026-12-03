package devchat

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestClaudeArgs(t *testing.T) {
	want := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--include-partial-messages", "--replay-user-messages", "--permission-prompt-tool", "stdio"}
	if got := Claude.Args(LaunchArgs{Dir: "/w"}); !reflect.DeepEqual(got, want) {
		t.Fatalf("新会话参数：%q", got)
	}
	got := Claude.Args(LaunchArgs{Dir: "/w", Resume: "sess-1"})
	if !reflect.DeepEqual(got, append(slices.Clone(want), "--resume", "sess-1")) {
		t.Fatalf("续接参数：%q", got)
	}
	for _, bad := range []string{"--bare", "--setting-sources", "--settings", "--model", "--tools",
		"--no-session-persistence", "--append-system-prompt", "--append-system-prompt-file"} {
		if slices.Contains(got, bad) {
			t.Fatalf("参数里不该有 %s：%q", bad, got)
		}
	}
	if Claude.Name != "claude" || Claude.Label != "Claude Code" || len(Claude.Env) != 0 || Claude.Start == nil {
		t.Fatalf("Tool 字段不对：%+v", Claude)
	}
}

// claudeStart 走完握手，返回会话；resume 非空时模拟续接。
func claudeStart(t *testing.T, p *fakeProc, resume string) Session {
	t.Helper()
	return claudeStartWith(t, p, resume, map[string]any{})
}

// claudeStartWith 同 claudeStart，initialize 的应答由调用方给；get_settings 答没有思考强度。
func claudeStartWith(t *testing.T, p *fakeProc, resume string, initResp map[string]any) Session {
	t.Helper()
	return claudeStartEffort(t, p, resume, initResp, nil)
}

// claudeStartEffort 同 claudeStartWith，握手后的 get_settings 答 applied.effort = effort。
func claudeStartEffort(t *testing.T, p *fakeProc, resume string, initResp map[string]any, effort any) Session {
	t.Helper()
	type res struct {
		s   Session
		err error
	}
	ch := make(chan res, 1)
	go func() {
		s, err := Claude.Start(context.Background(), StartRequest{Proc: p, Dir: "/w", Resume: resume, Version: "test"})
		ch <- res{s, err}
	}()
	req := p.Recv(t)
	if req["type"] != "control_request" {
		t.Fatalf("握手首行：%v", req)
	}
	inner, _ := req["request"].(map[string]any)
	if inner["subtype"] != "initialize" {
		t.Fatalf("握手请求：%v", req)
	}
	id, _ := req["request_id"].(string)
	if id == "" {
		t.Fatalf("握手请求缺 request_id：%v", req)
	}
	p.Send(t, map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": id, "response": initResp}})
	claudeAnswerSettings(t, p, effort)
	r := <-ch
	if r.err != nil {
		t.Fatalf("握手：%v", r.err)
	}
	t.Cleanup(func() { r.s.Close(); p.Exit() })
	return r.s
}

// claudeAnswerSettings 收一个 get_settings，答 applied.effort = effort（另带一段不该被留下的设置）。
func claudeAnswerSettings(t *testing.T, p *fakeProc, effort any) {
	t.Helper()
	req := p.Recv(t)
	inner, _ := req["request"].(map[string]any)
	if req["type"] != "control_request" || inner["subtype"] != "get_settings" {
		t.Fatalf("应发 get_settings：%v", req)
	}
	p.Send(t, map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": req["request_id"],
		"response": map[string]any{"effective": map[string]any{"apiKeyHelper": "cat /secret"}, "applied": map[string]any{"model": "x", "effort": effort}}}})
}

type claudeRunResult struct {
	out Outcome
	err error
}

func claudeRun(ctx context.Context, s Session, text string, sink Sink) <-chan claudeRunResult {
	ch := make(chan claudeRunResult, 1)
	go func() {
		out, err := s.Run(ctx, Prompt{Text: text}, sink)
		ch <- claudeRunResult{out, err}
	}()
	return ch
}

func claudeWait(t *testing.T, ch <-chan claudeRunResult) claudeRunResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("等 Run 返回超时")
		return claudeRunResult{}
	}
}

// claudeRecvUser 读驱动写来的指令行并核对格式，再像 --replay-user-messages 那样把它回显出去，返回正文。
func claudeRecvUser(t *testing.T, p *fakeProc) string {
	t.Helper()
	m := p.Recv(t)
	if m["type"] != "user" {
		t.Fatalf("期望 user 消息：%v", m)
	}
	msg, _ := m["message"].(map[string]any)
	content, _ := msg["content"].([]any)
	if msg["role"] != "user" || len(content) != 1 {
		t.Fatalf("user 消息格式：%v", m)
	}
	block, _ := content[0].(map[string]any)
	if block["type"] != "text" {
		t.Fatalf("user 消息块：%v", m)
	}
	s, _ := block["text"].(string)
	p.Send(t, map[string]any{"type": "user", "parent_tool_use_id": nil, "uuid": "u-echo", "message": msg})
	return s
}

func claudeAssistant(blocks ...map[string]any) map[string]any {
	return map[string]any{"type": "assistant", "parent_tool_use_id": nil, "message": map[string]any{"role": "assistant", "content": blocks}}
}

func claudeToolResult(id string, content any, isError bool) map[string]any {
	return map[string]any{"type": "user", "parent_tool_use_id": nil, "message": map[string]any{"role": "user", "content": []map[string]any{
		{"type": "tool_result", "tool_use_id": id, "content": content, "is_error": isError},
	}}}
}

func claudeToolUse(id, name string, input map[string]any) map[string]any {
	return map[string]any{"type": "tool_use", "id": id, "name": name, "input": input}
}

// canUseTool 以 CLI 身份请求工具权限，返回驱动的应答 response.response。
func claudeCanUseTool(t *testing.T, p *fakeProc, reqID, tool string, input map[string]any) map[string]any {
	t.Helper()
	p.Send(t, map[string]any{"type": "control_request", "request_id": reqID, "request": map[string]any{
		"subtype": "can_use_tool", "tool_name": tool, "input": input, "tool_use_id": "x",
	}})
	m := p.Recv(t)
	resp, _ := m["response"].(map[string]any)
	if m["type"] != "control_response" || resp["subtype"] != "success" || resp["request_id"] != reqID {
		t.Fatalf("can_use_tool 应答：%v", m)
	}
	inner, _ := resp["response"].(map[string]any)
	return inner
}

func TestClaudeHandshakeKeepsResumeID(t *testing.T) {
	p := newFakeProc()
	s := claudeStart(t, p, "old-sess")
	if s.NativeID() != "old-sess" {
		t.Fatalf("续接会话的 NativeID：%q", s.NativeID())
	}
}

func TestClaudeModels(t *testing.T) {
	p := newFakeProc()
	s := claudeStartEffort(t, p, "", map[string]any{"models": []any{
		map[string]any{"value": "default", "displayName": "Default (recommended)", "description": "Use the default model"},
		map[string]any{"value": "sonnet", "displayName": "Agents Gate · Claude Sonnet 5", "description": "From Agents Gate", "supportsEffort": true,
			"supportedEffortLevels": []any{"low", "high", "max"}},
		map[string]any{"value": "haiku", "displayName": "Haiku", "supportedEffortLevels": []any{"low"}},
		map[string]any{"value": "", "displayName": "无 value 的不列"},
	}}, nil)
	models, current := s.Models()
	want := []Model{
		{ID: "default", Label: "Default (recommended)", Description: "Use the default model"},
		{ID: "sonnet", Label: "Agents Gate · Claude Sonnet 5", Description: "From Agents Gate", Efforts: []Effort{{ID: "low", Label: "低"}, {ID: "high", Label: "高"}, {ID: "max", Label: "最高"}}},
		{ID: "haiku", Label: "Haiku"},
	}
	if !reflect.DeepEqual(models, want) || current != "default" || s.Effort() != "" {
		t.Fatalf("可选模型 = %+v，当前 = %q，思考强度 = %q", models, current, s.Effort())
	}

	done := make(chan error, 1)
	go func() { done <- s.SetModel(context.Background(), "sonnet") }()
	req := p.Recv(t)
	inner, _ := req["request"].(map[string]any)
	if req["type"] != "control_request" || inner["subtype"] != "set_model" || inner["model"] != "sonnet" {
		t.Fatalf("切换模型的请求：%v", req)
	}
	p.Send(t, map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": req["request_id"]}})
	claudeAnswerSettings(t, p, "high") // 换完读回生效的档位
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, current = s.Models(); current != "sonnet" || s.Effort() != "high" {
		t.Fatalf("换后当前 = %q，思考强度 = %q", current, s.Effort())
	}

	// CLI 拒绝：报出它的说明，当前模型不变。
	go func() { done <- s.SetModel(context.Background(), "bogus") }()
	req = p.Recv(t)
	p.Send(t, map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error", "request_id": req["request_id"], "error": `Model "bogus" is restricted`}})
	if err := <-done; err == nil || !strings.Contains(err.Error(), "restricted") {
		t.Fatalf("CLI 拒绝时 = %v", err)
	}
	if _, current = s.Models(); current != "sonnet" {
		t.Fatalf("拒绝后当前 = %q", current)
	}
}

func TestClaudeEffort(t *testing.T) {
	p := newFakeProc()
	s := claudeStartEffort(t, p, "", map[string]any{"models": []any{
		map[string]any{"value": "default", "displayName": "Default", "supportsEffort": true, "supportedEffortLevels": []any{"low", "high", "max"}},
	}}, "high")
	if s.Effort() != "high" {
		t.Fatalf("握手后的思考强度 = %q", s.Effort())
	}

	// apply_flag_settings 只带 effortLevel，读回核对。
	done := make(chan error, 1)
	go func() { done <- s.SetEffort(context.Background(), "low") }()
	req := p.Recv(t)
	inner, _ := req["request"].(map[string]any)
	if req["type"] != "control_request" || inner["subtype"] != "apply_flag_settings" || !reflect.DeepEqual(inner["settings"], map[string]any{"effortLevel": "low"}) {
		t.Fatalf("切换思考强度的请求：%v", req)
	}
	p.Send(t, map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": req["request_id"]}})
	claudeAnswerSettings(t, p, "low")
	if err := <-done; err != nil || s.Effort() != "low" {
		t.Fatalf("换思考强度 = %v，当前 = %q", err, s.Effort())
	}

	// CLI 答 success 却没采用（环境变量盖过）：报错，读数是 CLI 实际生效的档位。
	go func() { done <- s.SetEffort(context.Background(), "max") }()
	req = p.Recv(t)
	p.Send(t, map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": req["request_id"]}})
	claudeAnswerSettings(t, p, "medium")
	if err := <-done; err == nil || !strings.Contains(err.Error(), "CLAUDE_CODE_EFFORT_LEVEL") || s.Effort() != "medium" {
		t.Fatalf("没采用时 = %v，当前 = %q", err, s.Effort())
	}

	// 旧版没有 get_settings：按已切换算。
	go func() { done <- s.SetEffort(context.Background(), "high") }()
	req = p.Recv(t)
	p.Send(t, map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": req["request_id"]}})
	req = p.Recv(t)
	p.Send(t, map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error", "request_id": req["request_id"], "error": "Unsupported control request subtype: get_settings"}})
	if err := <-done; err != nil || s.Effort() != "high" {
		t.Fatalf("没有 get_settings 时 = %v，当前 = %q", err, s.Effort())
	}

	// CLI 拒绝 apply_flag_settings：报出它的说明。
	go func() { done <- s.SetEffort(context.Background(), "low") }()
	req = p.Recv(t)
	p.Send(t, map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error", "request_id": req["request_id"], "error": "Unsupported control request subtype: apply_flag_settings"}})
	if err := <-done; err == nil || !strings.Contains(err.Error(), "apply_flag_settings") || s.Effort() != "high" {
		t.Fatalf("CLI 拒绝时 = %v，当前 = %q", err, s.Effort())
	}
}

func TestClaudeTurn(t *testing.T) {
	p := newFakeProc()
	s := claudeStart(t, p, "")
	if s.NativeID() != "" {
		t.Fatalf("新会话 NativeID 应为空：%q", s.NativeID())
	}
	sink := &recSink{}
	ch := claudeRun(context.Background(), s, "修一下构建", sink)
	if got := claudeRecvUser(t, p); got != "修一下构建" {
		t.Fatalf("指令正文：%q", got)
	}

	p.Send(t, map[string]any{"type": "system", "subtype": "init", "session_id": "sess-A", "tools": []string{"Bash"}})
	p.Send(t, map[string]any{"type": "stream_event", "parent_tool_use_id": nil, "event": map[string]any{
		"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "好的，"}}})
	p.Send(t, map[string]any{"type": "stream_event", "parent_tool_use_id": nil, "event": map[string]any{
		"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "input_json_delta", "partial_json": "{"}}})
	p.Send(t, claudeAssistant(
		map[string]any{"type": "thinking", "thinking": "先看看 Makefile"},
		map[string]any{"type": "thinking", "thinking": "  "},
		map[string]any{"type": "text", "text": "好的，我来看看。"},
		claudeToolUse("t1", "Bash", map[string]any{"command": "make build"}),
		claudeToolUse("t2", "Bash", map[string]any{"command": "make test"}),
	))

	// 权限请求：放行并原样回写入参。
	input := map[string]any{"command": "make build", "description": "构建", "timeout": float64(60000)}
	resp := claudeCanUseTool(t, p, "perm-1", "Bash", input)
	if resp["behavior"] != "allow" || !reflect.DeepEqual(resp["updatedInput"], input) {
		t.Fatalf("放行应答：%v", resp)
	}
	resp = claudeCanUseTool(t, p, "perm-2", "AskUserQuestion", map[string]any{"questions": []any{}})
	if resp["behavior"] != "deny" || resp["message"] != claudeAskDeny {
		t.Fatalf("AskUserQuestion 应答：%v", resp)
	}
	// 不认识的反向请求答 error。
	p.Send(t, map[string]any{"type": "control_request", "request_id": "x-9", "request": map[string]any{"subtype": "mcp_message"}})
	if m := p.Recv(t); m["response"].(map[string]any)["subtype"] != "error" || m["response"].(map[string]any)["request_id"] != "x-9" {
		t.Fatalf("未知反向请求应答：%v", m)
	}

	p.Send(t, claudeToolResult("t1", "ok\n", false))
	p.Send(t, claudeToolResult("t2", []map[string]any{{"type": "text", "text": "Exit code 2\nFAIL pkg"}}, true))

	// 子智能体内部的消息一律跳过。
	p.Send(t, map[string]any{"type": "assistant", "parent_tool_use_id": "task-1", "message": map[string]any{"content": []map[string]any{
		{"type": "text", "text": "子智能体的话"}, claudeToolUse("sub1", "Bash", map[string]any{"command": "rm -rf /"}),
	}}})
	p.Send(t, map[string]any{"type": "user", "parent_tool_use_id": "task-1", "message": map[string]any{"content": []map[string]any{
		{"type": "tool_result", "tool_use_id": "sub1", "content": "x"},
	}}})
	p.Send(t, map[string]any{"type": "stream_event", "parent_tool_use_id": "task-1", "event": map[string]any{
		"type": "content_block_delta", "delta": map[string]any{"type": "text_delta", "text": "子增量"}}})

	p.Send(t, claudeAssistant(
		claudeToolUse("t3", "Edit", map[string]any{"file_path": "/w/main.go", "old_string": "a", "new_string": "b"}),
		claudeToolUse("t4", "Write", map[string]any{"file_path": "/w/bad.go", "content": "x"}),
		claudeToolUse("t5", "NotebookEdit", map[string]any{"notebook_path": "/w/n.ipynb", "new_source": "x"}),
		claudeToolUse("t6", "Read", map[string]any{"file_path": "/w/go.mod"}),
		claudeToolUse("t7", "Grep", map[string]any{"pattern": "TODO", "path": "/w"}),
		claudeToolUse("t8", "mcp__github__get_issue", map[string]any{"owner": "o", "repo": "r", "issue_number": float64(7)}),
		claudeToolUse("t9", "WebFetch", map[string]any{"url": "https://example.com/" + strings.Repeat("a", 300), "prompt": "摘要"}),
	))
	p.Send(t, map[string]any{"type": "user", "parent_tool_use_id": nil, "message": map[string]any{"role": "user", "content": []map[string]any{
		{"type": "tool_result", "tool_use_id": "t3", "content": "edited"},
		{"type": "tool_result", "tool_use_id": "t4", "content": "permission denied", "is_error": true},
		{"type": "tool_result", "tool_use_id": "t5", "content": "ok"},
		{"type": "tool_result", "tool_use_id": "t6", "content": "module x"},
		{"type": "tool_result", "tool_use_id": "t7", "content": "a.go"},
		{"type": "tool_result", "tool_use_id": "t8", "content": []map[string]any{{"type": "text", "text": "{}"}}},
		{"type": "tool_result", "tool_use_id": "t9", "content": "page"},
		{"type": "tool_result", "tool_use_id": "unknown", "content": "orphan"},
	}}})
	p.Send(t, claudeAssistant(map[string]any{"type": "text", "text": "完成。"}))
	if _, err := p.outW.Write([]byte("not json\n")); err != nil {
		t.Fatal(err)
	}
	p.Send(t, map[string]any{"type": "result", "subtype": "success", "is_error": false, "session_id": "sess-B", "result": "完成。",
		"usage": map[string]any{"input_tokens": 10, "cache_creation_input_tokens": 100, "cache_read_input_tokens": 1000, "output_tokens": 42}})

	r := claudeWait(t, ch)
	if r.err != nil || r.out.Status != OutcomeCompleted {
		t.Fatalf("结局：%+v %v", r.out, r.err)
	}
	if s.NativeID() != "sess-B" {
		t.Fatalf("NativeID 应随 result 更新：%q", s.NativeID())
	}

	sink.mu.Lock()
	defer sink.mu.Unlock()
	if !reflect.DeepEqual(sink.deltas, []string{"好的，"}) {
		t.Fatalf("增量：%q", sink.deltas)
	}
	if !reflect.DeepEqual(sink.messages, []string{"好的，我来看看。", "完成。"}) {
		t.Fatalf("正文：%q", sink.messages)
	}
	if !reflect.DeepEqual(sink.reasoning, []string{"先看看 Makefile"}) {
		t.Fatalf("推理：%q", sink.reasoning)
	}
	if len(sink.commands) != 2 {
		t.Fatalf("命令：%+v", sink.commands)
	}
	if c := sink.commands[0]; c.Command != "make build" || c.Output != "ok\n" || c.ExitCode == nil || *c.ExitCode != 0 {
		t.Fatalf("成功的命令：%+v", c)
	}
	if c := sink.commands[1]; c.Command != "make test" || c.Output != "FAIL pkg" || c.ExitCode == nil || *c.ExitCode != 2 {
		t.Fatalf("失败的命令：%+v", c)
	}
	wantFiles := [][2]string{{"/w/main.go", FileWrite}, {"/w/n.ipynb", FileWrite}}
	if !reflect.DeepEqual(sink.files, wantFiles) {
		t.Fatalf("文件：%v", sink.files)
	}
	if len(sink.tools) != 4 {
		t.Fatalf("工具：%q", sink.tools)
	}
	if sink.tools[0] != [2]string{"Read", "/w/go.mod"} || sink.tools[1] != [2]string{"Grep", "TODO"} {
		t.Fatalf("Read / Grep：%q", sink.tools[:2])
	}
	if sink.tools[2] != [2]string{"mcp__github__get_issue", `{"issue_number":7,"owner":"o","repo":"r"}`} {
		t.Fatalf("MCP 工具：%q", sink.tools[2])
	}
	if name, target := sink.tools[3][0], sink.tools[3][1]; name != "WebFetch" || !strings.HasPrefix(target, "https://example.com/") ||
		len([]rune(target)) != claudeTargetMax+1 {
		t.Fatalf("WebFetch：%q（%d 字）", sink.tools[3], len([]rune(target)))
	}
	if sink.usageIn != 1110 || sink.usageOut != 42 {
		t.Fatalf("用量：%d / %d", sink.usageIn, sink.usageOut)
	}
}

func TestClaudeSystemInitUpdatesNativeID(t *testing.T) {
	p := newFakeProc()
	s := claudeStart(t, p, "")
	ch := claudeRun(context.Background(), s, "hi", &recSink{})
	claudeRecvUser(t, p)
	p.Send(t, map[string]any{"type": "system", "subtype": "init", "session_id": "sess-init"})
	p.Send(t, map[string]any{"type": "result", "subtype": "error_max_turns", "is_error": true, "errors": []string{"超出轮数"}})
	r := claudeWait(t, ch)
	if r.out.Status != OutcomeFailed || r.out.Error != "超出轮数" {
		t.Fatalf("结局：%+v", r.out)
	}
	if s.NativeID() != "sess-init" {
		t.Fatalf("NativeID：%q", s.NativeID())
	}
}

func TestClaudeResultFailureReason(t *testing.T) {
	p := newFakeProc()
	s := claudeStart(t, p, "")
	ch := claudeRun(context.Background(), s, "hi", &recSink{})
	claudeRecvUser(t, p)
	p.Send(t, map[string]any{"type": "result", "subtype": "success", "is_error": true, "result": strings.Repeat("错", 600)})
	r := claudeWait(t, ch)
	if r.out.Status != OutcomeFailed || len([]rune(r.out.Error)) != claudeReasonMax+1 {
		t.Fatalf("结局：%s（%d 字）", r.out.Status, len([]rune(r.out.Error)))
	}

	ch = claudeRun(context.Background(), s, "hi", &recSink{})
	claudeRecvUser(t, p)
	p.Send(t, map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true})
	r = claudeWait(t, ch)
	if r.out.Status != OutcomeFailed || !strings.Contains(r.out.Error, "error_during_execution") {
		t.Fatalf("结局：%+v", r.out)
	}
}

func TestClaudeConcurrentRunRejected(t *testing.T) {
	p := newFakeProc()
	s := claudeStart(t, p, "")
	ch := claudeRun(context.Background(), s, "one", &recSink{})
	claudeRecvUser(t, p)
	if _, err := s.Run(context.Background(), Prompt{Text: "two"}, &recSink{}); err == nil {
		t.Fatal("并发的第二轮应当报错")
	}
	p.Send(t, map[string]any{"type": "result", "subtype": "success"})
	if r := claudeWait(t, ch); r.out.Status != OutcomeCompleted {
		t.Fatalf("结局：%+v", r.out)
	}
}

func TestClaudeInterrupt(t *testing.T) {
	p := newFakeProc()
	s := claudeStart(t, p, "")
	if err := s.Interrupt(context.Background()); err != nil {
		t.Fatalf("空闲时中止应无操作：%v", err)
	}
	sink := &recSink{}
	ch := claudeRun(context.Background(), s, "跑很久", sink)
	claudeRecvUser(t, p)
	ierr := make(chan error, 1)
	go func() { ierr <- s.Interrupt(context.Background()) }()
	m := p.Recv(t)
	req, _ := m["request"].(map[string]any)
	if m["type"] != "control_request" || req["subtype"] != "interrupt" {
		t.Fatalf("中止请求：%v", m)
	}
	p.Send(t, map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": m["request_id"]}})
	if err := <-ierr; err != nil {
		t.Fatalf("Interrupt：%v", err)
	}
	p.Send(t, map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true,
		"usage": map[string]any{"input_tokens": 5, "output_tokens": 1}})
	r := claudeWait(t, ch)
	if r.err != nil || r.out.Status != OutcomeInterrupted {
		t.Fatalf("结局：%+v %v", r.out, r.err)
	}
	if sink.usageIn != 5 || sink.usageOut != 1 {
		t.Fatalf("中止的一轮也记用量：%d / %d", sink.usageIn, sink.usageOut)
	}

	// 中止之后会话照常可用。
	ch = claudeRun(context.Background(), s, "再来", &recSink{})
	if got := claudeRecvUser(t, p); got != "再来" {
		t.Fatalf("下一轮：%q", got)
	}
	p.Send(t, map[string]any{"type": "result", "subtype": "success"})
	if r := claudeWait(t, ch); r.out.Status != OutcomeCompleted {
		t.Fatalf("下一轮结局：%+v", r.out)
	}
}

func TestClaudeContextCancel(t *testing.T) {
	p := newFakeProc()
	s := claudeStart(t, p, "")
	ctx, cancel := context.WithCancel(context.Background())
	ch := claudeRun(ctx, s, "跑很久", &recSink{})
	claudeRecvUser(t, p)
	cancel()
	m := p.Recv(t)
	req, _ := m["request"].(map[string]any)
	if req["subtype"] != "interrupt" {
		t.Fatalf("ctx 取消应发中止：%v", m)
	}
	p.Send(t, map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true})
	if r := claudeWait(t, ch); r.out.Status != OutcomeInterrupted {
		t.Fatalf("结局：%+v", r.out)
	}
}

func TestClaudeProcessExitMidTurn(t *testing.T) {
	p := newFakeProc()
	s := claudeStart(t, p, "")
	ch := claudeRun(context.Background(), s, "hi", &recSink{})
	claudeRecvUser(t, p)
	p.Send(t, claudeAssistant(map[string]any{"type": "text", "text": "半截"}))
	p.Exit()
	r := claudeWait(t, ch)
	if r.err != nil || r.out.Status != OutcomeFailed || !strings.Contains(r.out.Error, "进程已退出") {
		t.Fatalf("结局：%+v %v", r.out, r.err)
	}
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("进程退出后 Done 应关闭")
	}
	if _, err := s.Run(context.Background(), Prompt{Text: "again"}, &recSink{}); err == nil {
		t.Fatal("会话结束后的 Run 应报错")
	}
}

func TestClaudeResultBeforeExit(t *testing.T) {
	p := newFakeProc()
	s := claudeStart(t, p, "")
	ch := claudeRun(context.Background(), s, "hi", &recSink{})
	claudeRecvUser(t, p)
	p.Send(t, map[string]any{"type": "result", "subtype": "success"})
	p.Exit()
	if r := claudeWait(t, ch); r.out.Status != OutcomeCompleted {
		t.Fatalf("EOF 前已到的 result 不应丢：%+v", r.out)
	}
}

func TestClaudeHandshakeProcessExit(t *testing.T) {
	p := newFakeProc()
	errc := make(chan error, 1)
	go func() {
		_, err := Claude.Start(context.Background(), StartRequest{Proc: p, Dir: "/w"})
		errc <- err
	}()
	p.Recv(t)
	p.Exit()
	select {
	case err := <-errc:
		if err == nil || !strings.Contains(err.Error(), "握手失败") {
			t.Fatalf("握手期间进程退出应报错：%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("等 Start 返回超时")
	}
}

func TestClaudeCloseIdempotent(t *testing.T) {
	p := newFakeProc()
	s := claudeStart(t, p, "")
	if err := s.Close(); err != nil {
		t.Fatalf("Close：%v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("重复 Close：%v", err)
	}
	select {
	case <-s.Done():
	default:
		t.Fatal("Close 后 Done 应关闭")
	}
	if p.Recv(t) != nil {
		t.Fatal("Close 应关掉 stdin")
	}
	if _, err := s.Run(context.Background(), Prompt{Text: "x"}, &recSink{}); err == nil {
		t.Fatal("关闭后的 Run 应报错")
	}
}

// 续接时 CLI 先为上个进程留下的后台任务通知单独跑一轮（num_turns = 0 的 result），之后才回显并执行
// 这一轮的指令：回显之前的输出与 result 都不属于这一轮。
func TestClaudeIgnoresTurnsBeforeEcho(t *testing.T) {
	p := newFakeProc()
	s := claudeStart(t, p, "sess-old")
	sink := &recSink{}
	ch := claudeRun(context.Background(), s, "接着", sink)
	m := p.Recv(t)
	msg, _ := m["message"].(map[string]any)
	p.Send(t, map[string]any{"type": "system", "subtype": "task_notification", "task_id": "bg-1", "status": "stopped"})
	p.Send(t, claudeAssistant(map[string]any{"type": "text", "text": "后台任务已停止"}))
	p.Send(t, map[string]any{"type": "result", "subtype": "success", "is_error": false, "num_turns": 0, "result": ""})
	p.Send(t, map[string]any{"type": "user", "parent_tool_use_id": nil, "message": msg})
	p.Send(t, claudeAssistant(map[string]any{"type": "text", "text": "`echo hi`"}))
	p.Send(t, map[string]any{"type": "result", "subtype": "success", "is_error": false, "num_turns": 1, "session_id": "sess-old"})
	r := claudeWait(t, ch)
	if r.out.Status != OutcomeCompleted || len(sink.messages) != 1 || sink.messages[0] != "`echo hi`" {
		t.Fatalf("结局 %+v，正文 %v", r.out, sink.messages)
	}
}
