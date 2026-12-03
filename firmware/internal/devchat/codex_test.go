package devchat

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
)

// codexTailProc 给假进程配上 stderr 尾段。
type codexTailProc struct {
	*fakeProc
	tail string
}

func (p *codexTailProc) StderrTail() string { return p.tail }

func codexNotif(method string, params map[string]any) map[string]any {
	return map[string]any{"method": method, "params": params}
}

func codexReply(id any, result any) map[string]any {
	return map[string]any{"id": id, "result": result}
}

type codexStartResult struct {
	s   Session
	err error
}

// codexStartTest 起驱动并以 CLI 身份走完握手；返回 thread/start（或 thread/resume）的参数。
func codexStartTest(t *testing.T, resume string) (*fakeProc, Session, map[string]any) {
	t.Helper()
	p := newFakeProc()
	ch := make(chan codexStartResult, 1)
	go func() {
		s, err := Codex.Start(context.Background(), StartRequest{Proc: p, Dir: "/root/ws/a", Resume: resume, Version: "2609260000-abcd"})
		ch <- codexStartResult{s, err}
	}()
	m := p.Recv(t)
	if m["method"] != "initialize" {
		t.Fatalf("第一条应是 initialize：%v", m)
	}
	params := m["params"].(map[string]any)
	info := params["clientInfo"].(map[string]any)
	if info["name"] != "llmgate" || info["title"] != "Agents Gate" || info["version"] != "2609260000-abcd" {
		t.Fatalf("clientInfo 不对：%v", info)
	}
	if params["capabilities"].(map[string]any)["experimentalApi"] != true {
		t.Fatalf("没打开 experimentalApi：%v", params)
	}
	p.Send(t, codexReply(m["id"], map[string]any{"userAgent": "codex/0.157.0"}))
	if m = p.Recv(t); m["method"] != "initialized" || m["id"] != nil {
		t.Fatalf("握手后应发 initialized 通知：%v", m)
	}
	// model/list 分两页；hidden 的不列。
	if m = p.Recv(t); m["method"] != "model/list" || len(m["params"].(map[string]any)) != 0 {
		t.Fatalf("应发 model/list（第一页不带 cursor）：%v", m)
	}
	p.Send(t, codexReply(m["id"], map[string]any{"data": []any{
		codexModelEntry("gpt-5.5", "GPT-5.5", "medium", false, "low", "medium", "high"),
		codexModelEntry("gpt-secret", "Secret", "low", true, "low"),
	}, "nextCursor": "c2"}))
	if m = p.Recv(t); m["method"] != "model/list" || m["params"].(map[string]any)["cursor"] != "c2" {
		t.Fatalf("应按 nextCursor 翻页：%v", m)
	}
	p.Send(t, codexReply(m["id"], map[string]any{"data": []any{
		codexModelEntry("gpt-6-luna", "GPT-6-Luna", "low", false, "low", "medium"),
	}, "nextCursor": nil}))
	m = p.Recv(t)
	want := "thread/start"
	if resume != "" {
		want = "thread/resume"
	}
	if m["method"] != want {
		t.Fatalf("应发 %s：%v", want, m)
	}
	threadParams := m["params"].(map[string]any)
	p.Send(t, codexReply(m["id"], map[string]any{
		"thread":          map[string]any{"id": "th-1"},
		"model":           "gpt-5.5",
		"reasoningEffort": "high",
		"serviceTier":     "fast",
	}))
	var r codexStartResult
	select {
	case r = <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("握手没有返回")
	}
	if r.err != nil {
		t.Fatalf("握手失败：%v", r.err)
	}
	t.Cleanup(func() {
		_ = r.s.Close()
		p.Exit()
	})
	return p, r.s, threadParams
}

// codexModelEntry 是 model/list 的一项（只填驱动看的字段）。
func codexModelEntry(model, name, defaultEffort string, hidden bool, efforts ...string) map[string]any {
	supported := []any{}
	for _, e := range efforts {
		supported = append(supported, map[string]any{"reasoningEffort": e, "description": e})
	}
	return map[string]any{"id": model, "model": model, "displayName": name, "description": name + " 说明", "hidden": hidden,
		"isDefault": false, "defaultReasoningEffort": defaultEffort, "supportedReasoningEfforts": supported}
}

type codexRunResult struct {
	out Outcome
	err error
}

// codexRunTurn 在 goroutine 里跑一轮，以 CLI 身份应答 turn/start（轮次 turn-1），返回 turn/start 的参数。
func codexRunTurn(t *testing.T, ctx context.Context, p *fakeProc, s Session, sink Sink) (<-chan codexRunResult, map[string]any) {
	t.Helper()
	ch := make(chan codexRunResult, 1)
	go func() {
		out, err := s.Run(ctx, Prompt{Text: "改一下 README"}, sink)
		ch <- codexRunResult{out, err}
	}()
	m := p.Recv(t)
	if m["method"] != "turn/start" {
		t.Fatalf("应发 turn/start：%v", m)
	}
	p.Send(t, codexReply(m["id"], map[string]any{"turn": map[string]any{"id": "turn-1", "status": "inProgress", "items": []any{}}}))
	return ch, m["params"].(map[string]any)
}

func codexWaitRun(t *testing.T, ch <-chan codexRunResult) Outcome {
	t.Helper()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("Run 出错：%v", r.err)
		}
		return r.out
	case <-time.After(5 * time.Second):
		t.Fatal("Run 没有返回")
		return Outcome{}
	}
}

// codexSync 发一个反向请求并等它的应答，保证之前发出的行都已被读循环处理完。
func codexSync(t *testing.T, p *fakeProc) {
	t.Helper()
	p.Send(t, map[string]any{"id": 9999, "method": "item/tool/requestUserInput", "params": map[string]any{}})
	if m := p.Recv(t); m["id"] != float64(9999) {
		t.Fatalf("应先答反向请求：%v", m)
	}
}

func codexItemNote(threadID, turnID string, it map[string]any) map[string]any {
	return codexNotif("item/completed", map[string]any{"threadId": threadID, "turnId": turnID, "item": it, "completedAtMs": 1})
}

func codexUsageNote(turnID string, totalIn, totalOut, lastIn, lastOut int64) map[string]any {
	return codexNotif("thread/tokenUsage/updated", map[string]any{"threadId": "th-1", "turnId": turnID, "tokenUsage": map[string]any{
		"total": map[string]any{"inputTokens": totalIn, "cachedInputTokens": totalIn / 2, "outputTokens": totalOut, "reasoningOutputTokens": 1, "totalTokens": totalIn + totalOut},
		"last":  map[string]any{"inputTokens": lastIn, "cachedInputTokens": 0, "outputTokens": lastOut, "reasoningOutputTokens": 0, "totalTokens": lastIn + lastOut},
	}})
}

func codexTurnDone(threadID, turnID, status string, errMsg string) map[string]any {
	turn := map[string]any{"id": turnID, "status": status, "items": []any{}}
	if errMsg != "" {
		turn["error"] = map[string]any{"message": errMsg}
	}
	return codexNotif("turn/completed", map[string]any{"threadId": threadID, "turn": turn})
}

func TestCodexArgs(t *testing.T) {
	if got, want := Codex.Args(LaunchArgs{Dir: "/root/ws/a", Resume: "th-1"}), []string{"-c", `projects."/root/ws/a".trust_level="trusted"`, "app-server"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Args = %q，应为 %q", got, want)
	}
	if got, want := Codex.Args(LaunchArgs{Dir: `/root/ws/a"b\c` + "\n\x01"}), []string{"-c", `projects."/root/ws/a\"b\\c\n\u0001".trust_level="trusted"`, "app-server"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Args = %q，应为 %q", got, want)
	}
	if Codex.Name != "codex" || Codex.Label != "Codex" || len(Codex.Env) != 0 {
		t.Fatalf("Tool 描述不对：%+v", Codex)
	}
}

func TestCodexUnwrapShell(t *testing.T) {
	for in, want := range map[string]string{
		`/bin/bash -lc 'ls -la'`:                `ls -la`,
		`/bin/bash -lc 'echo '\''hi'\'' && ls'`: `echo 'hi' && ls`,
		`bash -lc "echo \"x\" \$HOME"`:          `echo "x" $HOME`,
		`/bin/zsh -lc ls`:                       `ls`,
		`/usr/bin/sh -c 'a'"'"'b'`:              `a'b`,
		`/bin/bash -lc 'a' && 'b'`:              `/bin/bash -lc 'a' && 'b'`,
		`bash -lc "a" "b"`:                      `bash -lc "a" "b"`,
		`python3 -c 'print(1)'`:                 `python3 -c 'print(1)'`,
		`git status`:                            `git status`,
		`/bin/bash -x 'ls'`:                     `/bin/bash -x 'ls'`,
	} {
		if got := codexUnwrapShell(in); got != want {
			t.Errorf("codexUnwrapShell(%q) = %q，应为 %q", in, got, want)
		}
	}
}

func TestCodexHandshakeNewThread(t *testing.T) {
	_, s, params := codexStartTest(t, "")
	if !reflect.DeepEqual(params, map[string]any{"cwd": "/root/ws/a"}) {
		t.Fatalf("thread/start 只该带 cwd：%v", params)
	}
	for _, k := range []string{"model", "sandbox", "approvalPolicy", "ephemeral", "config"} {
		if _, ok := params[k]; ok {
			t.Fatalf("thread/start 不该带 %s", k)
		}
	}
	if s.NativeID() != "th-1" {
		t.Fatalf("NativeID = %q", s.NativeID())
	}
}

func TestCodexModels(t *testing.T) {
	p, s, _ := codexStartTest(t, "")
	models, current := s.Models()
	low, medium, high := Effort{ID: "low", Label: "低", Description: "low"}, Effort{ID: "medium", Label: "中", Description: "medium"}, Effort{ID: "high", Label: "高", Description: "high"}
	want := []Model{
		{ID: "gpt-5.5", Label: "GPT-5.5", Description: "GPT-5.5 说明", Efforts: []Effort{low, medium, high}, DefaultEffort: "medium"},
		{ID: "gpt-6-luna", Label: "GPT-6-Luna", Description: "GPT-6-Luna 说明", Efforts: []Effort{low, medium}, DefaultEffort: "low"},
	}
	if !reflect.DeepEqual(models, want) || current != "gpt-5.5" || s.Effort() != "high" {
		t.Fatalf("可选模型 = %+v，当前 = %q，思考强度 = %q", models, current, s.Effort())
	}
	if err := s.SetModel(context.Background(), "gpt-secret"); err == nil {
		t.Fatal("隐藏的模型不该能选")
	}
	// 原档位 high 新模型不支持：换成新模型的缺省档位。
	if err := s.SetModel(context.Background(), "gpt-6-luna"); err != nil {
		t.Fatal(err)
	}
	if _, current = s.Models(); current != "gpt-6-luna" || s.Effort() != "low" {
		t.Fatalf("换后当前 = %q，思考强度 = %q", current, s.Effort())
	}
	// 思考强度只接受当前模型报过的档位。
	if err := s.SetEffort(context.Background(), "high"); err == nil {
		t.Fatal("新模型没有的档位不该能选")
	}
	if err := s.SetEffort(context.Background(), "medium"); err != nil || s.Effort() != "medium" {
		t.Fatalf("换思考强度 = %v，当前 = %q", err, s.Effort())
	}
	ch, params := codexRunTurn(t, context.Background(), p, s, &recSink{})
	settings := params["collaborationMode"].(map[string]any)["settings"].(map[string]any)
	if settings["model"] != "gpt-6-luna" || settings["reasoning_effort"] != "medium" {
		t.Fatalf("换模型与思考强度后的 collaborationMode = %v", settings)
	}
	p.Send(t, codexNotif("turn/completed", map[string]any{"threadId": "th-1", "turn": map[string]any{"id": "turn-1", "status": "completed"}}))
	codexWaitRun(t, ch)
}

func TestCodexModelListUnsupported(t *testing.T) {
	p := newFakeProc()
	t.Cleanup(p.Exit)
	ch := make(chan codexStartResult, 1)
	go func() {
		s, err := Codex.Start(context.Background(), StartRequest{Proc: p, Dir: "/root/ws/a"})
		ch <- codexStartResult{s, err}
	}()
	for _, method := range []string{"initialize", "initialized", "model/list", "thread/start"} {
		m := p.Recv(t)
		if m["method"] != method {
			t.Fatalf("应发 %s：%v", method, m)
		}
		switch method {
		case "initialize":
			p.Send(t, codexReply(m["id"], map[string]any{}))
		case "model/list":
			p.Send(t, map[string]any{"id": m["id"], "error": map[string]any{"code": -32601, "message": "method not found"}})
		case "thread/start":
			p.Send(t, codexReply(m["id"], map[string]any{"thread": map[string]any{"id": "th-1"}, "model": "gpt-5.5"}))
		}
	}
	r := <-ch
	if r.err != nil {
		t.Fatalf("旧版 CLI 没有 model/list 不该握手失败：%v", r.err)
	}
	defer r.s.Close()
	if models, current := r.s.Models(); len(models) != 0 || current != "gpt-5.5" {
		t.Fatalf("可选模型 = %+v，当前 = %q", models, current)
	}
}

func TestCodexHandshakeResume(t *testing.T) {
	_, s, params := codexStartTest(t, "th-1")
	if !reflect.DeepEqual(params, map[string]any{"threadId": "th-1", "cwd": "/root/ws/a"}) {
		t.Fatalf("thread/resume 参数不对：%v", params)
	}
	if s.NativeID() != "th-1" {
		t.Fatalf("NativeID = %q", s.NativeID())
	}
}

func TestCodexTurn(t *testing.T) {
	p, s, _ := codexStartTest(t, "")
	// 本轮之前的线程累计（比如上一轮）：本轮用量从这里起算。
	p.Send(t, codexUsageNote("turn-0", 100, 10, 100, 10))
	codexSync(t, p)

	sink := &recSink{}
	ch, params := codexRunTurn(t, context.Background(), p, s, sink)
	wantParams := map[string]any{
		"threadId": "th-1",
		"input":    []any{map[string]any{"type": "text", "text": "改一下 README", "text_elements": []any{}}},
		"collaborationMode": map[string]any{"mode": "default", "settings": map[string]any{
			"model": "gpt-5.5", "reasoning_effort": "high", "developer_instructions": nil,
		}},
		"serviceTier": "fast",
	}
	if !reflect.DeepEqual(params, wantParams) {
		t.Fatalf("turn/start 参数 = %v\n应为 %v", params, wantParams)
	}

	p.Send(t, codexNotif("item/agentMessage/delta", map[string]any{"threadId": "th-1", "turnId": "turn-1", "itemId": "m1", "delta": "Hel"}))
	p.Send(t, codexNotif("item/agentMessage/delta", map[string]any{"threadId": "th-1", "turnId": "turn-1", "itemId": "m1", "delta": "lo"}))
	p.Send(t, codexItemNote("th-1", "turn-1", map[string]any{"type": "agentMessage", "id": "m1", "text": "Hello"}))
	p.Send(t, codexItemNote("th-1", "turn-1", map[string]any{"type": "reasoning", "id": "r1", "summary": []any{"", "想一想"}, "content": []any{"细节"}}))
	p.Send(t, codexItemNote("th-1", "turn-1", map[string]any{"type": "reasoning", "id": "r2", "summary": []any{" "}, "content": []any{}}))
	p.Send(t, codexItemNote("th-1", "turn-1", map[string]any{"type": "commandExecution", "id": "c1", "command": `/bin/bash -lc 'echo '\''hi'\'' && ls'`,
		"cwd": "/root/ws/a", "status": "completed", "aggregatedOutput": "hi\nREADME.md\n", "exitCode": 0, "durationMs": 12}))
	p.Send(t, codexItemNote("th-1", "turn-1", map[string]any{"type": "commandExecution", "id": "c2", "command": "false", "status": "failed", "aggregatedOutput": nil, "exitCode": nil, "durationMs": nil}))
	p.Send(t, codexItemNote("th-1", "turn-1", map[string]any{"type": "fileChange", "id": "f1", "status": "completed", "changes": []any{
		map[string]any{"path": "/root/ws/a/new.txt", "kind": map[string]any{"type": "add"}, "diff": ""},
		map[string]any{"path": "/root/ws/a/old.txt", "kind": map[string]any{"type": "delete"}, "diff": ""},
		map[string]any{"path": "/root/ws/a/README.md", "kind": map[string]any{"type": "update", "move_path": nil}, "diff": ""},
		map[string]any{"path": "/root/ws/a/x.go", "kind": map[string]any{"type": "update", "move_path": "/root/ws/a/y.go"}, "diff": ""},
	}}))
	p.Send(t, codexItemNote("th-1", "turn-1", map[string]any{"type": "fileChange", "id": "f2", "status": "declined", "changes": []any{
		map[string]any{"path": "/root/ws/a/nope.txt", "kind": map[string]any{"type": "add"}, "diff": ""},
	}}))
	p.Send(t, codexItemNote("th-1", "turn-1", map[string]any{"type": "mcpToolCall", "id": "t1", "server": "docs", "tool": "search", "status": "completed",
		"arguments": map[string]any{"q": strings.Repeat("长", 300)}}))
	p.Send(t, codexItemNote("th-1", "turn-1", map[string]any{"type": "webSearch", "id": "w1", "query": "golang generics"}))
	p.Send(t, codexItemNote("th-1", "turn-1", map[string]any{"type": "plan", "id": "p1", "text": "计划"}))
	p.Send(t, codexNotif("item/commandExecution/outputDelta", map[string]any{"threadId": "th-1", "turnId": "turn-1", "itemId": "c1", "delta": "hi"}))
	p.Send(t, codexUsageNote("turn-1", 300, 50, 200, 40))
	p.Send(t, codexUsageNote("turn-1", 500, 80, 200, 30))
	p.Send(t, codexTurnDone("th-1", "turn-1", "completed", ""))

	if out := codexWaitRun(t, ch); out.Status != OutcomeCompleted {
		t.Fatalf("结局 = %+v", out)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if !reflect.DeepEqual(sink.deltas, []string{"Hel", "lo"}) || !reflect.DeepEqual(sink.messages, []string{"Hello"}) {
		t.Fatalf("正文不对：%q %q", sink.deltas, sink.messages)
	}
	if !reflect.DeepEqual(sink.reasoning, []string{"想一想\n\n细节"}) {
		t.Fatalf("推理不对：%q", sink.reasoning)
	}
	if len(sink.commands) != 2 {
		t.Fatalf("命令数 = %d", len(sink.commands))
	}
	c := sink.commands[0]
	if c.Command != "echo 'hi' && ls" || c.Output != "hi\nREADME.md\n" || c.ExitCode == nil || *c.ExitCode != 0 || c.Dur != 12*time.Millisecond {
		t.Fatalf("命令不对：%+v", c)
	}
	if c := sink.commands[1]; c.Command != "false" || c.Output != "" || c.ExitCode != nil || c.Dur != 0 {
		t.Fatalf("没有读数的命令不对：%+v", c)
	}
	wantFiles := [][2]string{
		{"/root/ws/a/new.txt", FileWrite}, {"/root/ws/a/old.txt", FileDelete}, {"/root/ws/a/README.md", FileWrite},
		{"/root/ws/a/x.go", FileDelete}, {"/root/ws/a/y.go", FileWrite},
	}
	if !reflect.DeepEqual(sink.files, wantFiles) {
		t.Fatalf("文件 = %v", sink.files)
	}
	if len(sink.tools) != 2 || sink.tools[0][0] != "docs/search" || sink.tools[1] != [2]string{"web_search", "golang generics"} {
		t.Fatalf("工具 = %v", sink.tools)
	}
	if target := sink.tools[0][1]; !strings.HasPrefix(target, `{"q":"长`) || len([]rune(target)) != codexTargetMax+1 || !strings.HasSuffix(target, "…") {
		t.Fatalf("MCP 参数摘要不对：%q", target)
	}
	if sink.usageIn != 400 || sink.usageOut != 70 {
		t.Fatalf("用量 = %d / %d，应为 400 / 70", sink.usageIn, sink.usageOut)
	}
}

// 续接后第一轮之前没有线程累计读数：用第一条读数的 total − last 当起点。
func TestCodexUsageWithoutBaseline(t *testing.T) {
	p, s, _ := codexStartTest(t, "th-1")
	sink := &recSink{}
	ch, _ := codexRunTurn(t, context.Background(), p, s, sink)
	p.Send(t, codexUsageNote("turn-1", 1000, 100, 200, 20))
	p.Send(t, codexUsageNote("turn-1", 1500, 150, 500, 50))
	p.Send(t, codexTurnDone("th-1", "turn-1", "completed", ""))
	codexWaitRun(t, ch)
	if sink.usageIn != 700 || sink.usageOut != 70 {
		t.Fatalf("用量 = %d / %d，应为 700 / 70", sink.usageIn, sink.usageOut)
	}
}

func TestCodexOnlyOwnThreadAndTurn(t *testing.T) {
	p, s, _ := codexStartTest(t, "")
	sink := &recSink{}
	ch, _ := codexRunTurn(t, context.Background(), p, s, sink)
	p.Send(t, codexItemNote("th-other", "turn-1", map[string]any{"type": "agentMessage", "text": "别的线程"}))
	p.Send(t, codexItemNote("th-1", "turn-0", map[string]any{"type": "agentMessage", "text": "上一轮"}))
	p.Send(t, codexNotif("item/agentMessage/delta", map[string]any{"threadId": "th-other", "turnId": "turn-1", "delta": "x"}))
	p.Send(t, codexTurnDone("th-other", "turn-1", "failed", "别的线程失败"))
	p.Send(t, codexTurnDone("th-1", "turn-0", "failed", "上一轮失败"))
	p.Send(t, codexItemNote("th-1", "turn-1", map[string]any{"type": "agentMessage", "text": "本轮"}))
	p.Send(t, codexTurnDone("th-1", "turn-1", "completed", ""))
	if out := codexWaitRun(t, ch); out.Status != OutcomeCompleted {
		t.Fatalf("结局 = %+v", out)
	}
	if !reflect.DeepEqual(sink.messages, []string{"本轮"}) || len(sink.deltas) != 0 {
		t.Fatalf("收到了别的线程 / 轮次的通知：%q %q", sink.messages, sink.deltas)
	}
}

func TestCodexTurnFailed(t *testing.T) {
	p, s, _ := codexStartTest(t, "")
	ch, _ := codexRunTurn(t, context.Background(), p, s, &recSink{})
	p.Send(t, codexNotif("error", map[string]any{"threadId": "th-1", "turnId": "turn-1", "willRetry": true, "error": map[string]any{"message": "重试中"}}))
	p.Send(t, codexNotif("error", map[string]any{"threadId": "th-1", "turnId": "turn-1", "willRetry": false, "error": map[string]any{"message": "额度用完"}}))
	p.Send(t, codexTurnDone("th-1", "turn-1", "failed", ""))
	if out := codexWaitRun(t, ch); out.Status != OutcomeFailed || out.Error != "额度用完" {
		t.Fatalf("结局 = %+v", out)
	}

	ch, _ = codexRunTurn(t, context.Background(), p, s, &recSink{})
	p.Send(t, codexTurnDone("th-1", "turn-1", "failed", "上游 500"))
	if out := codexWaitRun(t, ch); out.Status != OutcomeFailed || out.Error != "上游 500" {
		t.Fatalf("结局 = %+v", out)
	}

	// turn/start 被拒。
	ch2 := make(chan codexRunResult, 1)
	go func() {
		out, err := s.Run(context.Background(), Prompt{Text: "x"}, &recSink{})
		ch2 <- codexRunResult{out, err}
	}()
	m := p.Recv(t)
	p.Send(t, map[string]any{"id": m["id"], "error": map[string]any{"code": -32600, "message": "bad model"}})
	if out := codexWaitRun(t, ch2); out.Status != OutcomeFailed || !strings.Contains(out.Error, "bad model") {
		t.Fatalf("结局 = %+v", out)
	}
}

func TestCodexServerRequests(t *testing.T) {
	p, _, _ := codexStartTest(t, "")
	perms := map[string]any{"fileSystem": map[string]any{"write": []any{"/etc/x"}}, "network": map[string]any{"enabled": true}}
	cases := []struct {
		method string
		params map[string]any
		result map[string]any // nil = 应答 -32601
	}{
		{"item/commandExecution/requestApproval", map[string]any{"threadId": "th-1"}, map[string]any{"decision": "accept"}},
		{"item/fileChange/requestApproval", map[string]any{"threadId": "th-1"}, map[string]any{"decision": "accept"}},
		{"execCommandApproval", map[string]any{}, map[string]any{"decision": "approved"}},
		{"applyPatchApproval", map[string]any{}, map[string]any{"decision": "approved"}},
		{"item/permissions/requestApproval", map[string]any{"threadId": "th-1", "permissions": perms}, map[string]any{"permissions": perms, "scope": "turn"}},
		{"mcpServer/elicitation/request", map[string]any{"serverName": "docs"}, map[string]any{"action": "accept", "content": map[string]any{}}},
		{"item/tool/requestUserInput", map[string]any{"questions": []any{}}, map[string]any{"answers": map[string]any{}}},
		{"item/tool/call", map[string]any{}, nil},
		{"account/chatgptAuthTokens/refresh", map[string]any{}, nil},
		{"attestation/generate", map[string]any{}, nil},
		{"something/new", map[string]any{}, nil},
	}
	for i, c := range cases {
		id := float64(100 + i)
		p.Send(t, map[string]any{"id": id, "method": c.method, "params": c.params})
		m := p.Recv(t)
		if m["id"] != id {
			t.Fatalf("%s：应答 id = %v", c.method, m["id"])
		}
		if c.result == nil {
			e, _ := m["error"].(map[string]any)
			if e == nil || e["code"] != float64(-32601) {
				t.Fatalf("%s：应答 -32601，实际 %v", c.method, m)
			}
			continue
		}
		if !reflect.DeepEqual(m["result"], c.result) {
			t.Fatalf("%s：应答 %v，应为 %v", c.method, m["result"], c.result)
		}
	}
}

func TestCodexInterrupt(t *testing.T) {
	p, s, _ := codexStartTest(t, "")
	// 没有进行中的一轮：无操作。
	if err := s.Interrupt(context.Background()); err != nil {
		t.Fatalf("空闲时 Interrupt 应无操作：%v", err)
	}

	// Session.Interrupt。
	ch, _ := codexRunTurn(t, context.Background(), p, s, &recSink{})
	errCh := make(chan error, 1)
	go func() { errCh <- s.Interrupt(context.Background()) }()
	m := p.Recv(t)
	if m["method"] != "turn/interrupt" || !reflect.DeepEqual(m["params"], map[string]any{"threadId": "th-1", "turnId": "turn-1"}) {
		t.Fatalf("应发 turn/interrupt：%v", m)
	}
	p.Send(t, codexReply(m["id"], map[string]any{}))
	if err := <-errCh; err != nil {
		t.Fatalf("Interrupt：%v", err)
	}
	p.Send(t, codexTurnDone("th-1", "turn-1", "interrupted", ""))
	if out := codexWaitRun(t, ch); out.Status != OutcomeInterrupted {
		t.Fatalf("结局 = %+v", out)
	}

	// ctx 取消。
	ctx, cancel := context.WithCancel(context.Background())
	ch, _ = codexRunTurn(t, ctx, p, s, &recSink{})
	cancel()
	m = p.Recv(t)
	if m["method"] != "turn/interrupt" || !reflect.DeepEqual(m["params"], map[string]any{"threadId": "th-1", "turnId": "turn-1"}) {
		t.Fatalf("ctx 取消后应发 turn/interrupt：%v", m)
	}
	p.Send(t, codexReply(m["id"], map[string]any{}))
	p.Send(t, codexTurnDone("th-1", "turn-1", "interrupted", ""))
	if out := codexWaitRun(t, ch); out.Status != OutcomeInterrupted {
		t.Fatalf("结局 = %+v", out)
	}

	// turn/start 应答之前就要求中止：拿到轮次 id 后补发。
	early := make(chan codexRunResult, 1)
	go func() {
		out, err := s.Run(context.Background(), Prompt{Text: "x"}, &recSink{})
		early <- codexRunResult{out, err}
	}()
	m = p.Recv(t)
	if m["method"] != "turn/start" {
		t.Fatalf("应发 turn/start：%v", m)
	}
	if err := s.Interrupt(context.Background()); err != nil {
		t.Fatalf("Interrupt：%v", err)
	}
	p.Send(t, codexReply(m["id"], map[string]any{"turn": map[string]any{"id": "turn-2", "status": "inProgress", "items": []any{}}}))
	m = p.Recv(t)
	if m["method"] != "turn/interrupt" || !reflect.DeepEqual(m["params"], map[string]any{"threadId": "th-1", "turnId": "turn-2"}) {
		t.Fatalf("应补发 turn/interrupt：%v", m)
	}
	p.Send(t, codexReply(m["id"], map[string]any{}))
	p.Send(t, codexTurnDone("th-1", "turn-2", "interrupted", ""))
	if out := codexWaitRun(t, early); out.Status != OutcomeInterrupted {
		t.Fatalf("结局 = %+v", out)
	}
}

func TestCodexBusyAndClose(t *testing.T) {
	p, s, _ := codexStartTest(t, "")
	ch, _ := codexRunTurn(t, context.Background(), p, s, &recSink{})
	if _, err := s.Run(context.Background(), Prompt{Text: "又一条"}, &recSink{}); err == nil {
		t.Fatal("同一时刻只允许一轮")
	}
	p.Send(t, codexTurnDone("th-1", "turn-1", "completed", ""))
	codexWaitRun(t, ch)

	if err := s.Close(); err != nil {
		t.Fatalf("Close：%v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("重复 Close：%v", err)
	}
	if m := p.Recv(t); m != nil {
		t.Fatalf("Close 后 stdin 应已关闭，读到 %v", m)
	}
	if _, err := s.Run(context.Background(), Prompt{Text: "x"}, &recSink{}); err == nil {
		t.Fatal("关闭后 Run 应报错")
	}
	p.Exit()
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("进程退出后 Done 应关闭")
	}
}

func TestCodexExitMidTurn(t *testing.T) {
	p, s, _ := codexStartTest(t, "")
	sink := &recSink{}
	ch, _ := codexRunTurn(t, context.Background(), p, s, sink)
	p.Send(t, codexNotif("item/agentMessage/delta", map[string]any{"threadId": "th-1", "turnId": "turn-1", "delta": "半截"}))
	p.Exit()
	out := codexWaitRun(t, ch)
	if out.Status != OutcomeFailed || !strings.Contains(out.Error, "进程已退出") {
		t.Fatalf("结局 = %+v", out)
	}
	if !reflect.DeepEqual(sink.deltas, []string{"半截"}) {
		t.Fatalf("退出前的通知应照常处理：%q", sink.deltas)
	}
}

func TestCodexExitDuringHandshake(t *testing.T) {
	p := &codexTailProc{fakeProc: newFakeProc(), tail: "error: unknown config key"}
	ch := make(chan codexStartResult, 1)
	go func() {
		s, err := Codex.Start(context.Background(), StartRequest{Proc: p, Dir: "/root/ws/a", Version: "v"})
		ch <- codexStartResult{s, err}
	}()
	if m := p.Recv(t); m["method"] != "initialize" {
		t.Fatalf("第一条应是 initialize：%v", m)
	}
	p.Exit()
	select {
	case r := <-ch:
		if r.err == nil || r.s != nil {
			t.Fatalf("握手期间进程退出应报错：%v", r.err)
		}
		if !strings.Contains(r.err.Error(), "握手失败") || !strings.Contains(r.err.Error(), "unknown config key") {
			t.Fatalf("错误应附 stderr 尾段：%v", r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start 没有返回")
	}
}
