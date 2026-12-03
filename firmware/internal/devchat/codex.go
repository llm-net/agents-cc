package devchat

// Codex：终端里的 `codex` / `gate codex` 换成 `codex app-server`（stdio 上的行分隔 JSON-RPC）。
// 不传 model / sandbox / approvalPolicy / config / ephemeral：沿用使用者自己的 config.toml、
// AGENTS.md、技能与 MCP，线程照常落盘，终端里 `codex resume <id>` 能接着聊。唯一的额外参数是
// 把工作空间标成受信任——开对话即信任；未受信任时 app-server 只读运行，也不读项目里的
// .codex/config.toml。
//
// 协议事实（codex-cli 0.157.0 的 generate-json-schema --experimental 核实）：
//
//   - 握手 `initialize`（capabilities.experimentalApi 打开，turn/start 的 collaborationMode 才生效）
//     → 通知 `initialized` → `model/list`（与 TUI 的 /model 同一份：经 gate 是 gate 下发的模型；按
//     nextCursor 翻页，hidden 的不列）→ `thread/start {cwd}` / `thread/resume {threadId, cwd}`；应答带
//     thread.id、model、reasoningEffort、serviceTier。
//   - 换模型只改之后每轮 collaborationMode 里的 model（TUI 的 /model 也是这样生效）；原档位新模型不支持
//     时换成新模型的 defaultReasoningEffort。思考强度同样只改之后每轮的 reasoning_effort，可选档位是
//     model/list 里这个模型的 supportedReasoningEfforts（TUI 的 /model 第二步列的同一份）。
//   - 每条指令一个 `turn/start`：带 collaborationMode {mode:"default", settings:{model,
//     reasoning_effort, developer_instructions:null}}，与终端 TUI 发的一致（不带时档位掉回模型缺省）；
//     serviceTier 是字符串，非空时一并带上。中止用 `turn/interrupt {threadId, turnId}`。
//   - 通知都带 threadId；条目、增量、用量、error 带 turnId，turn/completed 在 turn.id 里。
//     reasoning 条目的 summary / content 是字符串数组；fileChange 的 kind 是 {type:add|delete|update}
//     （update 可带 move_path）。
//   - thread/tokenUsage/updated 的 total 是线程累计，last 是最近一次模型请求（一轮里有多次请求），
//     所以一轮的用量按 total 的差值算；inputTokens 已含 cachedInputTokens，outputTokens 已含
//     reasoningOutputTokens。
//   - 反向请求（审批、MCP elicitation、模型提问）没有服务端超时，不答这一轮就一直挂着，每种都要答。
//
// §15.1：日志只有线程 id、耗时、结局与反向请求的方法名；指令、回复、命令与输出不进日志。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// codexHandshakeTimeout 覆盖 CLI 冷启动、连上使用者配置的 MCP 服务器与开 / 续接线程。
	codexHandshakeTimeout = 90 * time.Second
	codexCallTimeout      = 60 * time.Second
	codexInterruptGrace   = 10 * time.Second
	// codexTargetMax 是工具对象摘要的字数上限；codexTailMax 是附在失败原因后的 stderr 字数上限。
	codexTargetMax = 200
	codexTailMax   = 1000
)

// Codex 是 Codex CLI 的协议驱动。
var Codex = Tool{
	Name:  "codex",
	Label: "Codex",
	Args:  codexArgs,
	Start: startCodex,
}

// codexArgs 是跟在 `codex` / `gate codex` 后面的参数；续接走协议（thread/resume），不进参数。带角色时以
// -c 附加设备的 MCP 服务器：地址进参数，令牌只经 bearer_token_env_var 指的环境变量进 CLI 进程。
func codexArgs(a LaunchArgs) []string {
	args := []string{"-c", "projects." + codexTOMLString(a.Dir) + `.trust_level="trusted"`}
	if r := a.Role; r != nil && r.MCPURL != "" {
		args = append(args,
			"-c", "mcp_servers."+r.MCPName+".url="+codexTOMLString(r.MCPURL),
			"-c", "mcp_servers."+r.MCPName+".bearer_token_env_var="+codexTOMLString(r.TokenEnv))
	}
	return append(args, "app-server")
}

// codexTOMLString 把 s 写成 TOML 基本字符串（带引号）。
func codexTOMLString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				b.WriteString(`\u00`)
				b.WriteByte("0123456789ABCDEF"[r>>4])
				b.WriteByte("0123456789ABCDEF"[r&0xf])
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// startCodex 起读循环、握手、开（或续接）线程。
func startCodex(ctx context.Context, req StartRequest) (Session, error) {
	log := req.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	log = log.With("tool", "codex")
	started := time.Now()
	s := &codexSession{proc: req.Proc, log: log, ready: make(chan struct{})}
	s.rpc = newRPC(req.Proc.Stdout(), req.Proc.Stdin(), s.onNotify, s.onRequest)
	close(s.ready)

	hctx, cancel := context.WithTimeout(ctx, codexHandshakeTimeout)
	defer cancel()
	// 进程先退出（stdout 却没 EOF）时不必等满超时。
	go func() {
		select {
		case <-req.Proc.Done():
			cancel()
		case <-hctx.Done():
		}
	}()
	if err := s.handshake(hctx, req); err != nil {
		_ = s.Close()
		log.Warn("开发对话握手失败", "duration_ms", time.Since(started).Milliseconds())
		select {
		case <-req.Proc.Done():
			err = errors.New("进程已退出")
		default:
		}
		return nil, errors.New("Codex 握手失败：" + err.Error() + codexTail(req.Proc.StderrTail()))
	}
	log.Info("开发对话会话已启动", "thread_id", s.threadID, "resume", req.Resume != "", "duration_ms", time.Since(started).Milliseconds())
	return s, nil
}

// codexModel 是 model/list 的一项里本驱动关心的字段。
type codexModel struct {
	ID                        string `json:"id"`
	Model                     string `json:"model"`
	DisplayName               string `json:"displayName"`
	Description               string `json:"description"`
	Hidden                    bool   `json:"hidden"`
	DefaultReasoningEffort    string `json:"defaultReasoningEffort"`
	SupportedReasoningEfforts []struct {
		ReasoningEffort string `json:"reasoningEffort"`
		Description     string `json:"description"`
	} `json:"supportedReasoningEfforts"`
}

// efforts 是这个模型可选的思考强度。
func (m codexModel) efforts() []Effort {
	var out []Effort
	for _, e := range m.SupportedReasoningEfforts {
		if e.ReasoningEffort != "" {
			out = append(out, newEffort(e.ReasoningEffort, e.Description))
		}
	}
	return out
}

// codexModelPages 是 model/list 最多翻几页（防御：nextCursor 不收敛时不死循环）。
const codexModelPages = 10

// listModels 取可选模型。旧版 CLI 没有 model/list 时返回空清单（界面上就没有模型可选），不算握手失败。
func (s *codexSession) listModels(ctx context.Context) ([]codexModel, error) {
	var out []codexModel
	cursor := ""
	for page := 0; page < codexModelPages; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var res struct {
			Data       []codexModel `json:"data"`
			NextCursor *string      `json:"nextCursor"`
		}
		if err := s.rpc.Call(ctx, "model/list", params, &res); err != nil {
			var rpcErr *RPCError
			if errors.As(err, &rpcErr) {
				return nil, nil
			}
			return nil, err
		}
		for _, m := range res.Data {
			if m.Model == "" {
				m.Model = m.ID
			}
			if m.Model != "" && !m.Hidden {
				out = append(out, m)
			}
		}
		if res.NextCursor == nil || *res.NextCursor == "" || *res.NextCursor == cursor {
			break
		}
		cursor = *res.NextCursor
	}
	return out, nil
}

// codexThreadResult 是 thread/start 与 thread/resume 应答里本驱动关心的字段。
type codexThreadResult struct {
	Thread struct {
		ID string `json:"id"`
	} `json:"thread"`
	Model           string  `json:"model"`
	ReasoningEffort *string `json:"reasoningEffort"`
	ServiceTier     *string `json:"serviceTier"`
}

func (s *codexSession) handshake(ctx context.Context, req StartRequest) error {
	init := map[string]any{
		"clientInfo":   map[string]any{"name": "llmgate", "title": "Agents Gate", "version": req.Version},
		"capabilities": map[string]any{"experimentalApi": true},
	}
	if err := s.rpc.Call(ctx, "initialize", init, nil); err != nil {
		return err
	}
	if err := s.rpc.Notify("initialized", nil); err != nil {
		return err
	}
	models, err := s.listModels(ctx)
	if err != nil {
		return err
	}
	if req.Probe {
		// 只读模型：不开线程，免得在节点上留下一个空会话。
		s.mu.Lock()
		s.catalog = models
		s.mu.Unlock()
		return nil
	}
	var res codexThreadResult
	params := map[string]any{"cwd": req.Dir}
	if req.Role != nil && req.Role.ReadOnly {
		// 只读角色：沙箱是硬约束（普通对话不传，沿用 config.toml）。
		params["sandbox"] = "read-only"
	}
	if req.Resume != "" {
		params["threadId"] = req.Resume
		if err := s.rpc.Call(ctx, "thread/resume", params, &res); err != nil {
			return err
		}
	} else if err := s.rpc.Call(ctx, "thread/start", params, &res); err != nil {
		return err
	}
	if res.Thread.ID == "" {
		return errors.New("应答里没有线程 id")
	}
	s.mu.Lock()
	s.catalog = models
	s.threadID = res.Thread.ID
	s.model = res.Model
	if res.ReasoningEffort != nil {
		s.effort = *res.ReasoningEffort
	}
	if res.ServiceTier != nil {
		s.tier = *res.ServiceTier
	}
	s.mu.Unlock()
	return nil
}

// codexSession 是一段 app-server 会话（一条线程）。
type codexSession struct {
	proc  Proc
	log   *slog.Logger
	rpc   *rpcConn
	ready chan struct{} // rpc 赋值后关闭；读循环的回调先等它

	mu       sync.Mutex
	catalog  []codexModel
	threadID string
	model    string
	effort   string
	tier     string
	turn     *codexTurn
	closed   bool
	// haveTotal / totalIn / totalOut 是线程累计用量（thread/tokenUsage/updated 的 total）的最新读数。
	haveTotal         bool
	totalIn, totalOut int64
}

// codexNote 是一条转给当前这一轮的通知。
type codexNote struct {
	method string
	turnID string
	params json.RawMessage
}

// codexTurn 是正在执行的一轮。queue / id / wantInterrupt 归 codexSession.mu 管，其余只在 Run 的
// goroutine 里用。
type codexTurn struct {
	sink   Sink
	signal chan struct{} // 容量 1：queue 有新通知
	queue  []codexNote
	// id 是 turn/start 应答给的轮次 id；拿到之前通知先攒着。
	id            string
	wantInterrupt bool

	lastError string
	// 用量：base 是本轮开始时的线程累计；haveBase 为假时用本轮第一条读数的 total − last 补上。
	haveBase        bool
	baseIn, baseOut int64
	haveUsage       bool
	usedIn, usedOut int64
}

func (s *codexSession) NativeID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.threadID
}

func (s *codexSession) Done() <-chan struct{} { return s.rpc.Done() }

// Close 关 stdin，CLI 读到 EOF 自行退出；可重复调用。
func (s *codexSession) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	id := s.threadID
	s.mu.Unlock()
	err := s.proc.CloseStdin()
	if id != "" {
		s.log.Info("开发对话会话已关闭", "thread_id", id)
	}
	return err
}

func (s *codexSession) Models() ([]Model, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Model, 0, len(s.catalog))
	for _, m := range s.catalog {
		label := m.DisplayName
		if label == "" {
			label = m.Model
		}
		out = append(out, Model{ID: m.Model, Label: label, Description: m.Description, Efforts: m.efforts(), DefaultEffort: m.DefaultReasoningEffort})
	}
	return out, s.model
}

func (s *codexSession) Effort() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.effort
}

// SetEffort 换之后每轮的思考强度（collaborationMode.settings.reasoning_effort）；只接受当前模型报过的档位。
func (s *codexSession) SetEffort(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.catalog {
		if m.Model != s.model {
			continue
		}
		for _, e := range m.SupportedReasoningEfforts {
			if e.ReasoningEffort == id {
				s.effort = id
				return nil
			}
		}
	}
	return fmt.Errorf("Codex 的模型 %s 没有思考强度 %q", s.model, id)
}

// SetModel 换之后每轮的模型；原档位新模型不支持时换成新模型的缺省档位（空 = 交给 CLI 按模型缺省）。
func (s *codexSession) SetModel(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.catalog {
		if m.Model != id {
			continue
		}
		if s.effort != "" {
			ok := false
			for _, e := range m.SupportedReasoningEfforts {
				ok = ok || e.ReasoningEffort == s.effort
			}
			if !ok {
				s.effort = m.DefaultReasoningEffort
			}
		}
		s.model = id
		return nil
	}
	return fmt.Errorf("Codex 的可选模型里没有 %q", id)
}

// codexNotifyRelevant 是要转给当前这一轮的通知；其余（命令输出增量、计划、MCP 启动状态……）丢弃。
var codexNotifyRelevant = map[string]bool{
	"item/agentMessage/delta":   true,
	"item/completed":            true,
	"thread/tokenUsage/updated": true,
	"turn/completed":            true,
	"error":                     true,
}

// onNotify 在读循环里同步调用，不能阻塞：只认本线程的通知，记下累计用量，转给当前这一轮。
func (s *codexSession) onNotify(method string, params json.RawMessage) {
	if !codexNotifyRelevant[method] {
		return
	}
	var h struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
		Turn     struct {
			ID string `json:"id"`
		} `json:"turn"`
		TokenUsage *codexTokenUsage `json:"tokenUsage"`
	}
	if json.Unmarshal(params, &h) != nil {
		return
	}
	turnID := h.TurnID
	if turnID == "" {
		turnID = h.Turn.ID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.threadID == "" || h.ThreadID != s.threadID {
		return
	}
	if method == "thread/tokenUsage/updated" && h.TokenUsage != nil {
		s.haveTotal = true
		s.totalIn, s.totalOut = h.TokenUsage.Total.InputTokens, h.TokenUsage.Total.OutputTokens
	}
	t := s.turn
	if t == nil {
		return
	}
	t.queue = append(t.queue, codexNote{method: method, turnID: turnID, params: params})
	select {
	case t.signal <- struct{}{}:
	default:
	}
}

// onRequest 应答 CLI 的反向请求：审批一律放行（与终端里使用者的权限相同，工作空间已受信任），
// MCP elicitation 接受，模型提问答空（没有人在场作答，让模型自己往下走）；动态工具、ChatGPT
// 令牌刷新、证明与未知方法答 -32601。
func (s *codexSession) onRequest(id json.RawMessage, method string, params json.RawMessage) {
	<-s.ready
	var result any
	switch method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		result = map[string]any{"decision": "accept"}
	case "execCommandApproval", "applyPatchApproval":
		result = map[string]any{"decision": "approved"}
	case "item/permissions/requestApproval":
		// 照原样授予请求的权限（RequestPermissionProfile 与 GrantedPermissionProfile 同形），只限这一轮。
		var p struct {
			Permissions json.RawMessage `json:"permissions"`
		}
		_ = json.Unmarshal(params, &p)
		perms := any(map[string]any{})
		if len(p.Permissions) > 0 && string(p.Permissions) != "null" {
			perms = p.Permissions
		}
		result = map[string]any{"permissions": perms, "scope": "turn"}
	case "mcpServer/elicitation/request":
		result = map[string]any{"action": "accept", "content": map[string]any{}}
	case "item/tool/requestUserInput":
		result = map[string]any{"answers": map[string]any{}}
	case "currentTime/read":
		// 实验接口：模型问当前时刻，终端里由 CLI 自己答本机时间；这里答设备时间（整秒 Unix 时间）。
		result = map[string]any{"currentTimeAt": time.Now().Unix()}
	default:
		if err := s.rpc.ReplyError(id, -32601, "method not found"); err != nil {
			s.log.Warn("应答 Codex 反向请求失败", "method", method, "error", err.Error())
		}
		return
	}
	if err := s.rpc.Reply(id, result); err != nil {
		s.log.Warn("应答 Codex 反向请求失败", "method", method, "error", err.Error())
	}
}

// Run 执行一条指令：turn/start 后处理通知直到这一轮的 turn/completed。
func (s *codexSession) Run(ctx context.Context, p Prompt, sink Sink) (Outcome, error) {
	if err := ctx.Err(); err != nil {
		return Outcome{}, err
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
	t := &codexTurn{sink: sink, signal: make(chan struct{}, 1), haveBase: s.haveTotal, baseIn: s.totalIn, baseOut: s.totalOut}
	s.turn = t
	params := map[string]any{
		"threadId": s.threadID,
		"input":    codexInput(p),
	}
	if s.model != "" {
		settings := map[string]any{"model": s.model, "reasoning_effort": nil, "developer_instructions": nil}
		if s.effort != "" {
			settings["reasoning_effort"] = s.effort
		}
		params["collaborationMode"] = map[string]any{"mode": "default", "settings": settings}
	}
	if s.tier != "" {
		params["serviceTier"] = s.tier
	}
	threadID := s.threadID
	s.mu.Unlock()

	started := time.Now()
	out := s.runTurn(ctx, t, params)
	if t.haveUsage {
		sink.Usage(t.usedIn, t.usedOut)
	}
	s.mu.Lock()
	s.turn = nil
	s.mu.Unlock()
	s.log.Info("开发对话一轮结束", "thread_id", threadID, "outcome", out.Status, "duration_ms", time.Since(started).Milliseconds())
	return out, nil
}

// codexInput 是 turn/start 的 input：正文（有才有）在前，图片以 data URI 的 image 项随后（TUI 贴的本地图片
// 也是读成 data URI 发给模型）。
func codexInput(p Prompt) []map[string]any {
	items := make([]map[string]any, 0, 1+len(p.Images))
	if p.Text != "" {
		items = append(items, map[string]any{"type": "text", "text": p.Text, "text_elements": []any{}})
	}
	for _, img := range p.Images {
		items = append(items, map[string]any{"type": "image", "url": img.dataURI()})
	}
	return items
}

func (s *codexSession) runTurn(ctx context.Context, t *codexTurn, params map[string]any) Outcome {
	type startResult struct {
		id  string
		err error
	}
	// turn/start 不跟 ctx 走：取消时也要拿到轮次 id 才能 turn/interrupt。
	startCh := make(chan startResult, 1)
	go func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), codexCallTimeout)
		defer cancel()
		var res struct {
			Turn struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		err := s.rpc.Call(cctx, "turn/start", params, &res)
		startCh <- startResult{res.Turn.ID, err}
	}()

	var grace <-chan time.Time
	ctxDone := ctx.Done()
	stopping := false
	for {
		select {
		case r := <-startCh:
			startCh = nil
			if r.err != nil {
				var rpcErr *RPCError
				if errors.As(r.err, &rpcErr) {
					return Outcome{Status: OutcomeFailed, Error: "Codex 未能开始执行：" + rpcErr.Message}
				}
				if stopping {
					return Outcome{Status: OutcomeInterrupted}
				}
				return s.exited()
			}
			s.mu.Lock()
			t.id = r.id
			want := t.wantInterrupt
			s.mu.Unlock()
			if want || stopping {
				s.sendInterrupt(t.id)
			}
			if out, done := s.drain(t); done {
				return out
			}
		case <-t.signal:
			if out, done := s.drain(t); done {
				return out
			}
		case <-s.rpc.Done():
			// 通道断开时 turn/start 的应答（若有）已经送达，Call 马上返回；先拿到轮次 id，
			// 再处理断开前攒下的通知。
			if startCh != nil {
				if r := <-startCh; r.err == nil {
					s.mu.Lock()
					t.id = r.id
					s.mu.Unlock()
				}
			}
			if out, done := s.drain(t); done {
				return out
			}
			if stopping {
				return Outcome{Status: OutcomeInterrupted}
			}
			return s.exited()
		case <-ctxDone:
			// 指令被取消：请 CLI 中止这一轮，再等一小会儿 turn/completed。
			ctxDone = nil
			stopping = true
			timer := time.NewTimer(codexInterruptGrace)
			defer timer.Stop()
			grace = timer.C
			s.mu.Lock()
			id := t.id
			s.mu.Unlock()
			if id != "" {
				s.sendInterrupt(id)
			}
		case <-grace:
			return Outcome{Status: OutcomeInterrupted}
		}
	}
}

// exited 是进程退出 / 通道断开时的结局。
func (s *codexSession) exited() Outcome {
	return Outcome{Status: OutcomeFailed, Error: "Codex 进程已退出" + codexTail(s.proc.StderrTail())}
}

// sendInterrupt 发 turn/interrupt，不等应答（结局以随后的 turn/completed 为准）。
func (s *codexSession) sendInterrupt(turnID string) {
	s.mu.Lock()
	threadID := s.threadID
	s.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), codexInterruptGrace)
		defer cancel()
		_ = s.rpc.Call(ctx, "turn/interrupt", map[string]any{"threadId": threadID, "turnId": turnID}, nil)
	}()
}

// Interrupt 请求中止正在执行的那一轮；没有进行中的一轮时什么也不做。轮次 id 还没拿到时记下，
// 拿到后由 Run 发出。
func (s *codexSession) Interrupt(ctx context.Context) error {
	s.mu.Lock()
	t := s.turn
	if t == nil {
		s.mu.Unlock()
		return nil
	}
	if t.id == "" {
		t.wantInterrupt = true
		s.mu.Unlock()
		return nil
	}
	threadID, turnID := s.threadID, t.id
	s.mu.Unlock()
	cctx, cancel := context.WithTimeout(ctx, codexInterruptGrace)
	defer cancel()
	return s.rpc.Call(cctx, "turn/interrupt", map[string]any{"threadId": threadID, "turnId": turnID}, nil)
}

// drain 处理已攒下的通知；轮次 id 未知时先不动。done 为真表示这一轮结束。
func (s *codexSession) drain(t *codexTurn) (Outcome, bool) {
	for {
		s.mu.Lock()
		if t.id == "" || len(t.queue) == 0 {
			s.mu.Unlock()
			return Outcome{}, false
		}
		n := t.queue[0]
		t.queue = t.queue[1:]
		id := t.id
		s.mu.Unlock()
		if n.turnID != "" && n.turnID != id {
			continue // 别的轮次（上一轮中止后的残留）
		}
		if out, done := s.handle(t, n); done {
			return out, true
		}
	}
}

// codexTokenUsage 是 thread/tokenUsage/updated 的 tokenUsage。
type codexTokenUsage struct {
	Total codexTokens `json:"total"`
	Last  codexTokens `json:"last"`
}

type codexTokens struct {
	InputTokens  int64 `json:"inputTokens"`
	OutputTokens int64 `json:"outputTokens"`
}

// codexItem 是 ThreadItem 里本驱动关心的字段。
type codexItem struct {
	Type string `json:"type"`
	// agentMessage
	Text string `json:"text"`
	// reasoning
	Summary []json.RawMessage `json:"summary"`
	Content []json.RawMessage `json:"content"`
	// commandExecution / fileChange / mcpToolCall
	Status           string  `json:"status"`
	Command          string  `json:"command"`
	AggregatedOutput *string `json:"aggregatedOutput"`
	ExitCode         *int    `json:"exitCode"`
	DurationMs       *int64  `json:"durationMs"`
	Changes          []struct {
		Path string `json:"path"`
		Kind struct {
			Type     string `json:"type"`
			MovePath string `json:"move_path"`
		} `json:"kind"`
	} `json:"changes"`
	Server    string          `json:"server"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	// webSearch
	Query  string `json:"query"`
	Action *struct {
		Query string `json:"query"`
		URL   string `json:"url"`
	} `json:"action"`
}

// handle 处理本轮的一条通知；done 为真表示这一轮结束。
func (s *codexSession) handle(t *codexTurn, n codexNote) (Outcome, bool) {
	switch n.method {
	case "item/agentMessage/delta":
		var p struct {
			Delta string `json:"delta"`
		}
		if json.Unmarshal(n.params, &p) == nil && p.Delta != "" {
			t.sink.Delta(p.Delta)
		}
	case "item/completed":
		var p struct {
			Item codexItem `json:"item"`
		}
		if json.Unmarshal(n.params, &p) == nil {
			codexReportItem(t.sink, p.Item)
		}
	case "thread/tokenUsage/updated":
		var p struct {
			TokenUsage codexTokenUsage `json:"tokenUsage"`
		}
		if json.Unmarshal(n.params, &p) != nil {
			break
		}
		tot := p.TokenUsage.Total
		if !t.haveBase {
			t.haveBase = true
			t.baseIn, t.baseOut = tot.InputTokens-p.TokenUsage.Last.InputTokens, tot.OutputTokens-p.TokenUsage.Last.OutputTokens
		}
		t.haveUsage = true
		t.usedIn, t.usedOut = max(tot.InputTokens-t.baseIn, 0), max(tot.OutputTokens-t.baseOut, 0)
	case "error":
		var p struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
			WillRetry bool `json:"willRetry"`
		}
		if json.Unmarshal(n.params, &p) == nil && !p.WillRetry && p.Error.Message != "" {
			t.lastError = p.Error.Message
		}
	case "turn/completed":
		var p struct {
			Turn struct {
				Status string `json:"status"`
				Error  *struct {
					Message string `json:"message"`
				} `json:"error"`
			} `json:"turn"`
		}
		if json.Unmarshal(n.params, &p) != nil {
			return Outcome{Status: OutcomeFailed, Error: "Codex 回报了无法解析的结局"}, true
		}
		switch p.Turn.Status {
		case "completed":
			return Outcome{Status: OutcomeCompleted}, true
		case "interrupted":
			return Outcome{Status: OutcomeInterrupted}, true
		default:
			reason := t.lastError
			if p.Turn.Error != nil && p.Turn.Error.Message != "" {
				reason = p.Turn.Error.Message
			}
			if reason == "" {
				reason = "Codex 报告执行失败"
			}
			return Outcome{Status: OutcomeFailed, Error: reason}, true
		}
	}
	return Outcome{}, false
}

// codexReportItem 把一个写完的条目报给 sink；不关心的条目类型忽略。
func codexReportItem(sink Sink, it codexItem) {
	switch it.Type {
	case "agentMessage":
		sink.Message(it.Text)
	case "reasoning":
		parts := make([]string, 0, len(it.Summary)+len(it.Content))
		for _, raw := range append(append([]json.RawMessage{}, it.Summary...), it.Content...) {
			if s := strings.TrimSpace(codexText(raw)); s != "" {
				parts = append(parts, s)
			}
		}
		if len(parts) > 0 {
			sink.Reasoning(strings.Join(parts, "\n\n"))
		}
	case "commandExecution":
		var output string
		if it.AggregatedOutput != nil {
			output = *it.AggregatedOutput
		}
		var dur time.Duration
		if it.DurationMs != nil {
			dur = time.Duration(*it.DurationMs) * time.Millisecond
		}
		sink.Command(codexUnwrapShell(it.Command), output, it.ExitCode, dur)
	case "fileChange":
		if it.Status != "completed" {
			return
		}
		for _, ch := range it.Changes {
			switch {
			case ch.Kind.Type == "delete":
				sink.FileChange(ch.Path, FileDelete)
			case ch.Kind.MovePath != "" && ch.Kind.MovePath != ch.Path:
				// 改名：原路径没了，内容落在新路径。
				sink.FileChange(ch.Path, FileDelete)
				sink.FileChange(ch.Kind.MovePath, FileWrite)
			default:
				sink.FileChange(ch.Path, FileWrite)
			}
		}
	case "mcpToolCall":
		sink.ToolUse(it.Server+"/"+it.Tool, codexArgsSummary(it.Arguments))
	case "webSearch":
		q := it.Query
		if q == "" && it.Action != nil {
			q = it.Action.Query
			if q == "" {
				q = it.Action.URL
			}
		}
		sink.ToolUse("web_search", codexClip(q, codexTargetMax))
	}
}

// codexText 取字符串或 {text} 形态的文本段。
func codexText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var o struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &o)
	return o.Text
}

// codexArgsSummary 是 MCP 工具参数的一行摘要（紧凑 JSON，截到 codexTargetMax 字）。
func codexArgsSummary(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return ""
	}
	if m, ok := v.(map[string]any); ok && len(m) == 0 {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return codexClip(string(b), codexTargetMax)
}

// codexClip 把 s 截到 n 个字，截了就补「…」。
func codexClip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// codexShells 是 codex 包在命令外面的那层 shell。
var codexShells = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true}

// codexUnwrapShell 剥掉 `<shell> -lc '…'` / `-lc "…"` / `-lc …` 这层包装，还原模型写的那条命令；
// 认不出（引号不成对、中间还有别的引号段）原样返回。
func codexUnwrapShell(cmd string) string {
	c := strings.TrimSpace(cmd)
	prog, rest, ok := strings.Cut(c, " ")
	if !ok || !codexShells[path.Base(prog)] {
		return cmd
	}
	flag, body, ok := strings.Cut(strings.TrimLeft(rest, " "), " ")
	if !ok || (flag != "-lc" && flag != "-c") {
		return cmd
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return cmd
	}
	switch body[0] {
	case '\'':
		if len(body) < 2 || body[len(body)-1] != '\'' {
			return cmd
		}
		inner := body[1 : len(body)-1]
		// 单引号里只认 `'\''` 与 `'"'"'` 两种嵌单引号的写法；还有别的单引号说明不是一整段。
		for _, esc := range []string{`'\''`, `'"'"'`} {
			inner = strings.ReplaceAll(inner, esc, "\x00")
		}
		if strings.Contains(inner, "'") {
			return cmd
		}
		return strings.ReplaceAll(inner, "\x00", "'")
	case '"':
		if len(body) < 2 || body[len(body)-1] != '"' {
			return cmd
		}
		inner := body[1 : len(body)-1]
		var b strings.Builder
		for i := 0; i < len(inner); i++ {
			ch := inner[i]
			switch {
			case ch == '\\' && i+1 < len(inner) && strings.IndexByte("\"\\$`", inner[i+1]) >= 0:
				b.WriteByte(inner[i+1])
				i++
			case ch == '"':
				return cmd
			default:
				b.WriteByte(ch)
			}
		}
		return b.String()
	default:
		return body
	}
}

// codexTail 是附在失败原因后面的 stderr 尾段。
func codexTail(tail string) string {
	tail = strings.TrimSpace(tail)
	if tail == "" {
		return ""
	}
	if r := []rune(tail); len(r) > codexTailMax {
		tail = "…" + string(r[len(r)-codexTailMax:])
	}
	return "（stderr：" + tail + "）"
}
