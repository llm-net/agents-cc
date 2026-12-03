package devchat

// Claude Code：终端里的 `claude` / `gate claude` 换成 stream-json 无头模式（与 Claude Agent SDK
// 驱动 CLI 的方式相同）。不加 --bare / --setting-sources / --settings / --model / --tools 之类：
// 沿用使用者自己的配置、AGENTS.md、技能、MCP 与 hooks，效果与终端里跑一样（gate 会在最前面自己
// 注入 --settings）。选模型走控制请求 set_model，与终端里 /model 同效；思考强度走 apply_flag_settings
// {settings:{effortLevel}}（只改这个会话，不写使用者的配置文件；终端里 /effort 在 Remote Control 下发的就是它）。
// stdin / stdout 上每行一条 JSON：
//
//   - 设备 → CLI：`{"type":"user","message":{...}}` 是一条指令；`{"type":"control_request",
//     "request_id","request":{"subtype":"initialize"|"interrupt"|"set_model"|"apply_flag_settings"|"get_settings"}}`
//     是握手、中止、切换模型、切换思考强度与读回生效设置（initialize 的应答带 models：与 /model 同一份可选模型，
//     value 是 set_model 认的值，含「default」= 缺省模型；支持思考强度的模型带 supportsEffort 与
//     supportedEffortLevels。get_settings 应答的 applied.effort 是实际发给模型的档位——CLI 按模型降级、
//     受环境变量 CLAUDE_CODE_EFFORT_LEVEL 与上限约束之后的值；apply_flag_settings 对不认的档位静默忽略，
//     所以切换后按它读回核对）；
//     `{"type":"control_response","response":{"subtype":"success"|"error","request_id",...}}`
//     应答 CLI 的反向请求。
//   - CLI → 设备：system / assistant / user / stream_event / result 消息；`control_request`
//     （subtype can_use_tool：`--permission-prompt-tool stdio` 下每次要用工具都先问一声）；
//     `control_response`（应答设备的请求）。
//
// 协议事实：assistant 消息逐块给出 text / thinking / tool_use；工具结果在随后的 user 消息里
// （tool_result.content 是字符串或文本块数组，Bash 非零退出时 is_error 为真、正文以「Exit code N」
// 起头）；--include-partial-messages 下正文增量是 stream_event 的 content_block_delta / text_delta；
// 一轮以 result 收尾（subtype success / error_*，usage 是这一轮的合计）；interrupt 后这一轮以
// result（error_during_execution）收尾，进程照常等下一条指令。带 parent_tool_use_id 的是子智能体
// 内部的消息，不上时间线。

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// claudeHandshakeTimeout 覆盖 CLI 冷启动、加载插件与连上使用者配置的 MCP 服务器。
	claudeHandshakeTimeout = 90 * time.Second
	claudeControlTimeout   = 10 * time.Second
	claudeInterruptGrace   = 10 * time.Second
	// claudeExitGrace 是进程已退出、stdout 还没 EOF 时，留给读循环读完剩下几行的时间。
	claudeExitGrace = 2 * time.Second
	// claudeReasonMax / claudeTargetMax 是失败原因与工具对象摘要的字数上限。
	claudeReasonMax = 500
	claudeTargetMax = 200
	claudeTailMax   = 1000
)

// claudeAskDeny 是 AskUserQuestion 的拒绝说明：一条指令执行时没有人守着回答提问。
const claudeAskDeny = "没有人在场作答，请按你自己的判断继续。"

// Claude 是 Claude Code 的协议驱动。
var Claude = Tool{
	Name:  "claude",
	Label: "Claude Code",
	Args:  claudeArgs,
	Start: startClaude,
}

// claudeReadOnlyDenied 是只读角色禁用的改文件工具（与角色说明里的禁令一起生效）。
const claudeReadOnlyDenied = "Edit,Write,NotebookEdit,MultiEdit"

// claudeArgs 是跟在 `claude` / `gate claude` 后面的参数；cwd 由启动器设成 dir。带角色时以 --mcp-config
// 附加设备的 MCP 服务器（不带 --strict-mcp-config：使用者自己的 MCP 照旧），只读角色再禁用改文件的工具。
// 两者都是可变参数的选项，紧跟着别的选项，不会吞掉后面的参数。
func claudeArgs(a LaunchArgs) []string {
	args := []string{"-p"}
	if r := a.Role; r != nil {
		if r.ConfigFile != "" {
			args = append(args, "--mcp-config", r.ConfigFile)
		}
		if r.ReadOnly {
			args = append(args, "--disallowedTools", claudeReadOnlyDenied)
		}
	}
	args = append(args, "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--include-partial-messages", "--replay-user-messages", "--permission-prompt-tool", "stdio")
	if a.Resume != "" {
		args = append(args, "--resume", a.Resume)
	}
	return args
}

// startClaude 起读循环、做 initialize 握手。
func startClaude(ctx context.Context, req StartRequest) (Session, error) {
	log := req.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	log = log.With("tool", "claude")
	started := time.Now()
	s := &claudeSession{
		proc:     req.Proc,
		w:        req.Proc.Stdin(),
		log:      log,
		nativeID: req.Resume,
		pending:  map[string]chan claudeControlResult{},
		done:     make(chan struct{}),
	}
	go s.readLoop(req.Proc.Stdout())
	go s.watchProc()
	hctx, cancel := context.WithTimeout(ctx, claudeHandshakeTimeout)
	defer cancel()
	body, err := s.control(hctx, map[string]any{"subtype": "initialize"})
	if err != nil {
		s.Close()
		log.Warn("开发对话握手失败", "duration_ms", time.Since(started).Milliseconds())
		return nil, errors.New("Claude Code 握手失败：" + err.Error() + claudeTail(req.Proc.StderrTail()))
	}
	var init claudeInitResult
	_ = json.Unmarshal(body, &init)
	for _, m := range init.Models {
		if m.Value == "" {
			continue
		}
		label := m.DisplayName
		if label == "" {
			label = m.Value
		}
		model := Model{ID: m.Value, Label: label, Description: m.Description}
		if m.SupportsEffort {
			for _, e := range m.SupportedEffortLevels {
				if e != "" {
					model.Efforts = append(model.Efforts, newEffort(e, ""))
				}
			}
		}
		s.models = append(s.models, model)
		if m.Value == claudeDefaultModel {
			s.model = claudeDefaultModel
		}
	}
	// 读出生效的思考强度（使用者自己的设置、模型缺省）；旧版没有 get_settings 时就不知道，不算握手失败。
	ectx, ecancel := context.WithTimeout(hctx, claudeControlTimeout)
	s.effort, _ = s.appliedEffort(ectx)
	ecancel()
	log.Info("开发对话会话已启动", "session_id", s.NativeID(), "duration_ms", time.Since(started).Milliseconds())
	return s, nil
}

// claudeControlResult 是设备发出的控制请求的应答。
type claudeControlResult struct {
	ok   bool
	msg  string
	body json.RawMessage
}

// claudeInitResult 是 initialize 应答里本驱动关心的字段。
type claudeInitResult struct {
	Models []struct {
		Value                 string   `json:"value"`
		DisplayName           string   `json:"displayName"`
		Description           string   `json:"description"`
		SupportsEffort        bool     `json:"supportsEffort"`
		SupportedEffortLevels []string `json:"supportedEffortLevels"`
	} `json:"models"`
}

// claudeDefaultModel 是 models 里代表「缺省模型」的那一项（不加 --model、不 set_model 时生效的就是它）。
const claudeDefaultModel = "default"

// claudeSession 是一段 stream-json 会话。
type claudeSession struct {
	proc Proc
	log  *slog.Logger

	wMu sync.Mutex
	w   io.Writer

	mu       sync.Mutex
	nativeID string
	models   []Model
	model    string // 当前生效的模型（models 里的 value）；不知道时为空
	effort   string // 当前生效的思考强度（get_settings 的 applied.effort）；不知道或模型不支持时为空
	turn     *claudeTurn
	pending  map[string]chan claudeControlResult
	closed   bool
	nextID   atomic.Int64

	doneOnce sync.Once
	done     chan struct{}
}

// claudeTurn 是正在执行的一条指令。
type claudeTurn struct {
	sink Sink
	// text 是这一轮的指令；acked 在 CLI 回显它（--replay-user-messages）之后置真。回显之前的输出属于
	// CLI 自己插进来的轮次——续接时先处理上个进程留下的后台任务通知，会单独跑一轮、给出一个
	// num_turns = 0 的 result——不算这一轮的事实，更不能当成这一轮的结局。
	text string
	// images 是这一轮附的图片张数：回显按正文与张数一起认（只有图片时正文为空）。
	images      int
	acked       bool
	msgs        chan json.RawMessage
	over        chan struct{}
	interrupted atomic.Bool
	// tools 是已发出、还没收到结果的工具调用（tool_use id → 调用）。
	tools map[string]claudeToolCall
}

type claudeToolCall struct {
	name    string
	input   map[string]any
	started time.Time
}

func (s *claudeSession) finish() { s.doneOnce.Do(func() { close(s.done) }) }

func (s *claudeSession) Done() <-chan struct{} { return s.done }

func (s *claudeSession) NativeID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nativeID
}

// send 写一行 JSON（加锁，整行写）。
func (s *claudeSession) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	s.wMu.Lock()
	defer s.wMu.Unlock()
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return errClosed
	}
	_, err = s.w.Write(b)
	return err
}

// watchProc 兜底：进程已退出而 stdout 迟迟不 EOF（SSH 会话断得不干净）时，稍等后判会话结束。
func (s *claudeSession) watchProc() {
	select {
	case <-s.done:
		return
	case <-s.proc.Done():
	}
	t := time.NewTimer(claudeExitGrace)
	defer t.Stop()
	select {
	case <-s.done:
	case <-t.C:
		s.finish()
	}
}

// claudeEnvelope 是读循环分派要看的字段。
type claudeEnvelope struct {
	Type            string          `json:"type"`
	Subtype         string          `json:"subtype"`
	SessionID       string          `json:"session_id"`
	ParentToolUseID *string         `json:"parent_tool_use_id"`
	RequestID       string          `json:"request_id"`
	Request         json.RawMessage `json:"request"`
	Response        struct {
		Subtype   string          `json:"subtype"`
		RequestID string          `json:"request_id"`
		Error     string          `json:"error"`
		Response  json.RawMessage `json:"response"`
	} `json:"response"`
}

// readLoop 读 CLI 的输出：反向请求当场作答，控制应答交给等它的人，会话 id 随手记下，其余交给
// 当前这一轮。
func (s *claudeSession) readLoop(r io.Reader) {
	defer s.finish()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxLine)
	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}
		line := append([]byte(nil), sc.Bytes()...)
		var env claudeEnvelope
		if json.Unmarshal(line, &env) != nil {
			continue // 非 JSON 行不是协议消息
		}
		s.mu.Lock()
		closed := s.closed
		s.mu.Unlock()
		if closed {
			continue // 已关闭：只把剩下的输出读干
		}
		switch env.Type {
		case "control_request":
			s.answer(env.RequestID, env.Request)
			continue
		case "control_response":
			s.mu.Lock()
			ch, ok := s.pending[env.Response.RequestID]
			delete(s.pending, env.Response.RequestID)
			s.mu.Unlock()
			if ok {
				ch <- claudeControlResult{ok: env.Response.Subtype == "success", msg: env.Response.Error, body: env.Response.Response}
			}
			continue
		case "control_cancel_request", "keep_alive":
			continue
		}
		if env.ParentToolUseID != nil && *env.ParentToolUseID != "" {
			continue // 子智能体内部的消息
		}
		if env.SessionID != "" && (env.Type == "result" || (env.Type == "system" && env.Subtype == "init")) {
			s.mu.Lock()
			s.nativeID = env.SessionID
			s.mu.Unlock()
		}
		s.mu.Lock()
		t := s.turn
		s.mu.Unlock()
		if t != nil {
			select {
			case t.msgs <- line:
			case <-t.over:
			}
		}
	}
}

// answer 应答 CLI 的反向请求：工具调用一律放行（与终端里使用者自己的权限相同，每次调用都落
// 时间线）；AskUserQuestion 没人作答，拒绝并让它自行判断；其它请求答不支持。
func (s *claudeSession) answer(id string, raw json.RawMessage) {
	var req struct {
		Subtype  string          `json:"subtype"`
		ToolName string          `json:"tool_name"`
		Input    json.RawMessage `json:"input"`
	}
	_ = json.Unmarshal(raw, &req)
	var resp map[string]any
	switch {
	case req.Subtype == "can_use_tool" && req.ToolName == "AskUserQuestion":
		resp = map[string]any{"subtype": "success", "request_id": id,
			"response": map[string]any{"behavior": "deny", "message": claudeAskDeny}}
	case req.Subtype == "can_use_tool":
		input := req.Input
		if len(input) == 0 || string(input) == "null" {
			input = json.RawMessage("{}")
		}
		resp = map[string]any{"subtype": "success", "request_id": id,
			"response": map[string]any{"behavior": "allow", "updatedInput": input}}
	default:
		resp = map[string]any{"subtype": "error", "request_id": id, "error": "unsupported"}
	}
	if err := s.send(map[string]any{"type": "control_response", "response": resp}); err != nil {
		s.log.Warn("应答反向请求失败", "subtype", req.Subtype, "error", err.Error())
	}
}

// control 发一个控制请求并等应答，返回应答的 response 部分。
func (s *claudeSession) control(ctx context.Context, request map[string]any) (json.RawMessage, error) {
	id, ch := s.register()
	defer s.unregister(id)
	if err := s.send(map[string]any{"type": "control_request", "request_id": id, "request": request}); err != nil {
		return nil, errClosed
	}
	select {
	case res := <-ch:
		if !res.ok {
			if res.msg == "" {
				res.msg = "CLI 拒绝了请求"
			}
			return nil, errors.New(res.msg)
		}
		return res.body, nil
	case <-s.done:
		return nil, errors.New("进程已退出")
	case <-ctx.Done():
		return nil, errors.New("CLI 未在期限内应答")
	}
}

func (s *claudeSession) register() (string, chan claudeControlResult) {
	id := "llmgate-" + strconv.FormatInt(s.nextID.Add(1), 10)
	ch := make(chan claudeControlResult, 1)
	s.mu.Lock()
	s.pending[id] = ch
	s.mu.Unlock()
	return id, ch
}

func (s *claudeSession) unregister(id string) {
	s.mu.Lock()
	delete(s.pending, id)
	s.mu.Unlock()
}

// Run 执行一条指令：写一条 user 消息，处理流式事实直到这一轮的 result。
func (s *claudeSession) Run(ctx context.Context, p Prompt, sink Sink) (Outcome, error) {
	if err := ctx.Err(); err != nil {
		return Outcome{}, err
	}
	select {
	case <-s.done:
		return Outcome{}, errClosed
	default:
	}
	s.mu.Lock()
	switch {
	case s.closed:
		s.mu.Unlock()
		return Outcome{}, errClosed
	case s.turn != nil:
		s.mu.Unlock()
		return Outcome{}, errors.New("会话上已有指令在执行")
	}
	t := &claudeTurn{sink: sink, text: p.Text, images: len(p.Images), msgs: make(chan json.RawMessage, 1024), over: make(chan struct{}), tools: map[string]claudeToolCall{}}
	s.turn = t
	s.mu.Unlock()
	started := time.Now()
	out := s.runTurn(ctx, t, p)
	s.mu.Lock()
	s.turn = nil
	s.mu.Unlock()
	close(t.over)
	s.log.Info("开发对话一轮结束", "session_id", s.NativeID(), "outcome", out.Status, "duration_ms", time.Since(started).Milliseconds())
	return out, nil
}

func (s *claudeSession) runTurn(ctx context.Context, t *claudeTurn, p Prompt) Outcome {
	msg := map[string]any{
		"type":               "user",
		"message":            map[string]any{"role": "user", "content": claudeContent(p)},
		"parent_tool_use_id": nil,
		"session_id":         "",
	}
	if err := s.send(msg); err != nil {
		return Outcome{Status: OutcomeFailed, Error: "Claude Code 进程已退出" + claudeTail(s.proc.StderrTail())}
	}
	for {
		select {
		case line := <-t.msgs:
			if out, done := s.handle(t, line); done {
				return out
			}
		case <-s.done:
			if out, done := s.drain(t); done {
				return out
			}
			return Outcome{Status: OutcomeFailed, Error: "Claude Code 进程已退出" + claudeTail(s.proc.StderrTail())}
		case <-ctx.Done():
			return s.abort(t)
		}
	}
}

// abort 是 ctx 取消后的收尾：发中止（不等应答，免得读循环被这一轮的消息堵住），再等这一轮的
// result；超时就关掉会话，免得下一轮混进残留消息。
func (s *claudeSession) abort(t *claudeTurn) Outcome {
	t.interrupted.Store(true)
	id := "llmgate-" + strconv.FormatInt(s.nextID.Add(1), 10)
	_ = s.send(map[string]any{"type": "control_request", "request_id": id, "request": map[string]any{"subtype": "interrupt"}})
	grace := time.NewTimer(claudeInterruptGrace)
	defer grace.Stop()
	for {
		select {
		case line := <-t.msgs:
			if out, done := s.handle(t, line); done {
				return out
			}
		case <-s.done:
			if out, done := s.drain(t); done {
				return out
			}
			return Outcome{Status: OutcomeInterrupted}
		case <-grace.C:
			_ = s.Close()
			return Outcome{Status: OutcomeInterrupted}
		}
	}
}

// drain 处理读循环结束前已经送来、还没处理的消息（result 可能恰好在 EOF 之前到）。
func (s *claudeSession) drain(t *claudeTurn) (Outcome, bool) {
	for {
		select {
		case line := <-t.msgs:
			if out, done := s.handle(t, line); done {
				return out, true
			}
		default:
			return Outcome{}, false
		}
	}
}

// claudeMessage 是 CLI 输出里本驱动关心的字段。
type claudeMessage struct {
	Type  string `json:"type"`
	Event struct {
		Type  string `json:"type"`
		Delta struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"delta"`
	} `json:"event"`
	Message struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	// result 消息。
	Subtype string          `json:"subtype"`
	IsError bool            `json:"is_error"`
	Result  string          `json:"result"`
	Errors  []string        `json:"errors"`
	Usage   json.RawMessage `json:"usage"`
}

type claudeBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     map[string]any  `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

// handle 处理一条消息；done 为真表示这一轮结束。
func (s *claudeSession) handle(t *claudeTurn, line json.RawMessage) (Outcome, bool) {
	var m claudeMessage
	if json.Unmarshal(line, &m) != nil {
		return Outcome{}, false
	}
	if !t.acked {
		if m.Type == "user" {
			if text, images := claudeUserInput(m.Message.Content); text == t.text && images == t.images {
				t.acked = true
			}
		}
		return Outcome{}, false
	}
	switch m.Type {
	case "stream_event":
		if m.Event.Type == "content_block_delta" && m.Event.Delta.Type == "text_delta" && m.Event.Delta.Text != "" {
			t.sink.Delta(m.Event.Delta.Text)
		}
	case "assistant":
		var blocks []claudeBlock
		if json.Unmarshal(m.Message.Content, &blocks) != nil {
			break
		}
		for _, b := range blocks {
			switch b.Type {
			case "text":
				if strings.TrimSpace(b.Text) != "" {
					t.sink.Message(b.Text)
				}
			case "thinking":
				if strings.TrimSpace(b.Thinking) != "" {
					t.sink.Reasoning(b.Thinking)
				}
			case "tool_use":
				t.tools[b.ID] = claudeToolCall{name: b.Name, input: b.Input, started: time.Now()}
			}
		}
	case "user":
		var blocks []claudeBlock
		if json.Unmarshal(m.Message.Content, &blocks) != nil {
			break // 字符串 content 是回放的指令，不是工具结果
		}
		for _, b := range blocks {
			if b.Type != "tool_result" {
				continue
			}
			call, ok := t.tools[b.ToolUseID]
			if !ok {
				continue
			}
			delete(t.tools, b.ToolUseID)
			claudeReport(t.sink, call, claudeResultText(b.Content), b.IsError)
		}
	case "result":
		var u struct {
			InputTokens              int64 `json:"input_tokens"`
			CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
			CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
			OutputTokens             int64 `json:"output_tokens"`
		}
		if len(m.Usage) > 0 && json.Unmarshal(m.Usage, &u) == nil {
			t.sink.Usage(u.InputTokens+u.CacheCreationInputTokens+u.CacheReadInputTokens, u.OutputTokens)
		}
		switch {
		case t.interrupted.Load():
			return Outcome{Status: OutcomeInterrupted}, true
		case m.Subtype == "success" && !m.IsError:
			return Outcome{Status: OutcomeCompleted}, true
		default:
			reason := strings.TrimSpace(strings.Join(m.Errors, "；"))
			if reason == "" {
				reason = strings.TrimSpace(m.Result)
			}
			if reason == "" {
				reason = "Claude Code 报告执行失败（" + m.Subtype + "）"
			}
			return Outcome{Status: OutcomeFailed, Error: claudeCut(reason, claudeReasonMax)}, true
		}
	}
	return Outcome{}, false
}

// claudeReport 把一次工具调用落成时间线事实。
func claudeReport(sink Sink, call claudeToolCall, output string, isError bool) {
	switch call.name {
	case "Bash":
		var code *int
		if !isError {
			zero := 0
			code = &zero
		} else if rest, ok := strings.CutPrefix(output, "Exit code "); ok {
			num, after, _ := strings.Cut(rest, "\n")
			if n, err := strconv.Atoi(strings.TrimSpace(num)); err == nil {
				code = &n
				output = after
			}
		}
		sink.Command(claudeStr(call.input["command"]), output, code, time.Since(call.started))
	case "Edit", "Write", "MultiEdit", "NotebookEdit":
		if isError {
			return
		}
		path := claudeStr(call.input["file_path"])
		if path == "" {
			path = claudeStr(call.input["notebook_path"])
		}
		sink.FileChange(path, FileWrite)
	case "Read":
		sink.ToolUse(call.name, claudeStr(call.input["file_path"]))
	case "Glob", "Grep":
		sink.ToolUse(call.name, claudeStr(call.input["pattern"]))
	default:
		sink.ToolUse(call.name, claudeTarget(call.input))
	}
}

// claudeTargetKeys 是其它工具入参里最能说明「对谁做」的字段，按优先级排。
var claudeTargetKeys = []string{"file_path", "notebook_path", "path", "url", "query", "pattern", "command", "description", "skill", "prompt"}

// claudeTarget 是其它工具（MCP、Task、WebFetch 等）入参的简短摘要：先挑常见字段，没有就用紧凑 JSON。
func claudeTarget(input map[string]any) string {
	if len(input) == 0 {
		return ""
	}
	for _, k := range claudeTargetKeys {
		if v := strings.TrimSpace(claudeStr(input[k])); v != "" {
			return claudeCut(v, claudeTargetMax)
		}
	}
	b, err := json.Marshal(input)
	if err != nil {
		return ""
	}
	return claudeCut(string(b), claudeTargetMax)
}

// claudeUserInput 取 user 消息里的指令文本（字符串 content，或文本块拼起来）与图片块张数；含工具结果的
// 不是指令，张数为 -1（不会与任何一轮对上）。
func claudeUserInput(raw json.RawMessage) (string, int) {
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return str, 0
	}
	var blocks []claudeBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return "", 0
	}
	var b strings.Builder
	images := 0
	for _, blk := range blocks {
		switch blk.Type {
		case "text":
			b.WriteString(blk.Text)
		case "image":
			images++
		case "tool_result":
			return "", -1
		}
	}
	return b.String(), images
}

// claudeContent 是一条指令的 content 块：正文（有才有）在前，图片按 base64 块随后，与终端里贴图同形。
func claudeContent(p Prompt) []map[string]any {
	blocks := make([]map[string]any, 0, 1+len(p.Images))
	if p.Text != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": p.Text})
	}
	for _, img := range p.Images {
		blocks = append(blocks, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": img.MIME, "data": img.base64Data()}})
	}
	return blocks
}

// claudeResultText 取 tool_result.content 的文本：字符串，或文本块数组拼起来。
func claudeResultText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// Interrupt 请求中止当前这一轮；没有进行中的一轮时无操作。
func (s *claudeSession) Interrupt(ctx context.Context) error {
	s.mu.Lock()
	t := s.turn
	s.mu.Unlock()
	if t == nil {
		return nil
	}
	t.interrupted.Store(true)
	cctx, cancel := context.WithTimeout(ctx, claudeControlTimeout)
	defer cancel()
	_, err := s.control(cctx, map[string]any{"subtype": "interrupt"})
	return err
}

func (s *claudeSession) Models() ([]Model, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.models, s.model
}

// SetModel 发 set_model（CLI 不认的模型会拒绝，并在应答的 error 里说明）。思考强度是会话状态，换模型
// 不重置，新模型不支持的档位由 CLI 自己降级（max / xhigh → high，不支持思考强度的模型没有档位），
// 所以换完读回生效的档位。
func (s *claudeSession) SetModel(ctx context.Context, id string) error {
	cctx, cancel := context.WithTimeout(ctx, claudeControlTimeout)
	defer cancel()
	if _, err := s.control(cctx, map[string]any{"subtype": "set_model", "model": id}); err != nil {
		return errors.New("Claude Code 未能切换模型：" + err.Error())
	}
	effort, err := s.appliedEffort(cctx)
	s.mu.Lock()
	s.model = id
	if err == nil {
		s.effort = effort
	}
	s.mu.Unlock()
	return nil
}

func (s *claudeSession) Effort() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.effort
}

// SetEffort 发 apply_flag_settings {effortLevel}，再读回生效的档位核对：CLI 对不认的档位静默忽略，
// 环境变量 CLAUDE_CODE_EFFORT_LEVEL 或上限也会盖过所选档位。旧版没有 get_settings 时按已切换算。
func (s *claudeSession) SetEffort(ctx context.Context, id string) error {
	cctx, cancel := context.WithTimeout(ctx, claudeControlTimeout)
	defer cancel()
	if _, err := s.control(cctx, map[string]any{"subtype": "apply_flag_settings", "settings": map[string]any{"effortLevel": id}}); err != nil {
		return errors.New("Claude Code 未能切换思考强度：" + err.Error())
	}
	got, err := s.appliedEffort(cctx)
	if err != nil {
		got = id
	}
	s.mu.Lock()
	s.effort = got
	s.mu.Unlock()
	if got != id {
		return fmt.Errorf("Claude Code 没有采用思考强度 %s，生效的是 %s（环境变量 CLAUDE_CODE_EFFORT_LEVEL 或思考强度上限优先）", id, effortLabelOr(got, "模型缺省"))
	}
	return nil
}

// appliedEffort 发 get_settings，取 applied.effort（null = 模型不支持思考强度，记为空）。应答里还有使用者的
// 全部设置（可能含 env、apiKeyHelper），只解出这一个字段，其余不留、不进日志。
func (s *claudeSession) appliedEffort(ctx context.Context) (string, error) {
	body, err := s.control(ctx, map[string]any{"subtype": "get_settings"})
	if err != nil {
		return "", err
	}
	var res struct {
		Applied struct {
			Effort *string `json:"effort"`
		} `json:"applied"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return "", err
	}
	if res.Applied.Effort == nil {
		return "", nil
	}
	return *res.Applied.Effort, nil
}

// Close 关 stdin 让 CLI 退出、停掉驱动（进程收尾归启动器）。可重复调用。
func (s *claudeSession) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	err := s.proc.CloseStdin()
	s.finish()
	s.log.Info("开发对话会话已关闭", "session_id", s.NativeID())
	return err
}

func claudeStr(v any) string {
	s, _ := v.(string)
	return s
}

// claudeCut 按字截断。
func claudeCut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// claudeTail 把 stderr 尾段附在错误后面帮助诊断（只进返回的错误，不进日志）。
func claudeTail(tail string) string {
	tail = strings.TrimSpace(tail)
	if tail == "" {
		return ""
	}
	if r := []rune(tail); len(r) > claudeTailMax {
		tail = "…" + string(r[len(r)-claudeTailMax:])
	}
	return "（stderr：" + tail + "）"
}
