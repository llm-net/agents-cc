package devchat

// Grok 以 ACP（`grok agent stdio`，行分隔 JSON-RPC）运行，与终端里 `grok` / `gate grok` 同一个程序、同一份
// GROK_HOME：不改配置、不换 agent profile，只把工作空间视为已信任的目录。协议正文只在内存里流转；日志只记会话 id、
// 时长与结局，协议错误只展示错误码，不带 Grok 返回的正文（可能含凭据片段）。
//
// 模型与思考强度（grok 1.0.41 实测）：session/new、session/load 的应答带 models（availableModels 每项的 _meta 里
// 有 reasoningEfforts：value / description / default）与 configOptions（ACP 的会话配置项：id 为 model 的一项，
// 当前模型有档位菜单时还有 category 为 thought_level、id 为 reasoning_effort 的一项）。两者都用
// session/set_config_option {sessionId, configId, value（字符串）} 切换，与终端里 /model、/effort 同效，应答带
// 全量 configOptions。切模型时 Grok 不纠正档位：新模型菜单里没有原档位也照原样发给上游，所以由驱动改设成新模型
// 的缺省档位。档位随会话保存，session/load 自行恢复。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/llm-net/llm-gate/firmware/internal/grokhelper"
)

const grokHandshakeTimeout = 90 * time.Second

// grokInterruptGrace 是中止后等这一轮收尾的上限（测试里调短）。
var grokInterruptGrace = 10 * time.Second

const (
	// grokExitGrace 是进程已结束、等读循环把 stdout 余下的消息交完的上限。
	grokExitGrace = 2 * time.Second
	// grokTargetMax 是 ToolUse 对象摘要的上限（字符）。
	grokTargetMax = 200
)

// Grok 是 `grok agent stdio`。GROK_FOLDER_TRUST=0 让 ACP 把 cwd 当作已信任目录（未受信任时不读 AGENTS.md）；
// 打开对话即表示信任这个工作空间。
var Grok = Tool{
	Name:  "grok",
	Label: "Grok Build",
	Args:  func(LaunchArgs) []string { return []string{"agent", "stdio"} },
	Env:   map[string]string{"GROK_FOLDER_TRUST": "0"},
	Start: startGrok,
}

func startGrok(ctx context.Context, req StartRequest) (Session, error) {
	log := req.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	s := &grokSession{proc: req.Proc, log: log, viaGate: req.ViaGate}
	s.rpc = newRPC(req.Proc.Stdout(), req.Proc.Stdin(), s.onNotify, s.onRequest)
	ok := false
	defer func() {
		if !ok {
			_ = s.Close()
		}
	}()
	start := time.Now()
	hctx, cancel := context.WithTimeout(ctx, grokHandshakeTimeout)
	defer cancel()
	var init struct {
		ProtocolVersion int `json:"protocolVersion"`
		Meta            struct {
			DefaultAuth string `json:"defaultAuthMethodId"`
		} `json:"_meta"`
	}
	// 不声明客户端文件 / 终端能力：Grok 用节点上自己的工具，执行事实从 session/update 接收。
	err := s.rpc.Call(hctx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
		"clientInfo":         map[string]string{"name": "llmgate", "version": req.Version},
	}, &init)
	if err != nil {
		return nil, s.startError("握手失败", err)
	}
	if init.ProtocolVersion != 1 {
		return nil, errors.New("Grok ACP 协议版本不受支持，请升级节点上的 Grok")
	}
	// 缺省认证方式为空 = 已登录或无需认证；非空时按它做一次无头认证（沿用节点上 grok 的登录态）。
	if init.Meta.DefaultAuth != "" {
		err = s.rpc.Call(hctx, "authenticate", map[string]any{"methodId": init.Meta.DefaultAuth, "_meta": map[string]any{"headless": true}}, nil)
		if err != nil {
			return nil, s.startError("认证失败", err)
		}
	}
	if req.Resume == "" {
		// 不带 _meta：agentProfile 会换掉缺省 agent，也不绕过目录信任，与终端里的 grok 就不一样了。
		var res struct {
			SessionID string `json:"sessionId"`
			grokLoaded
		}
		if err = s.rpc.Call(hctx, "session/new", map[string]any{"cwd": req.Dir, "mcpServers": grokMCPServers(req.Role)}, &res); err != nil {
			return nil, s.startError("创建会话失败", err)
		}
		if res.SessionID == "" {
			return nil, errors.New("Grok 创建会话失败：未返回会话 id")
		}
		s.id = res.SessionID
		s.setModels(res.grokLoaded)
	} else {
		// load 期间 Grok 用 session/update 回放历史；此时还没有进行中的一轮，回放一律丢弃。
		s.id = req.Resume
		var loaded grokLoaded
		if err = s.rpc.Call(hctx, "session/load", map[string]any{"sessionId": req.Resume, "cwd": req.Dir, "mcpServers": grokMCPServers(req.Role)}, &loaded); err != nil {
			return nil, s.startError("续接会话失败", err)
		}
		s.setModels(loaded)
		if err = s.restoreGateModel(hctx, loaded); err != nil {
			return nil, s.startError("续接后切回 gate 模型失败", err)
		}
	}
	s.mu.Lock()
	s.ready = true
	s.mu.Unlock()
	log.Info("对话会话已就绪", "srv", "devchat", "tool", "grok", "session", s.id, "resumed", req.Resume != "", "dur", time.Since(start).Round(time.Millisecond))
	ok = true
	return s, nil
}

// grokMCPServers 是 session/new / session/load 的 mcpServers：普通对话为空（使用者自己配置的照旧）；带角色时是
// 设备的 MCP 服务器（ACP 的 http 形：地址与请求头，令牌只经协议通道交给 CLI）。
func grokMCPServers(r *RoleArgs) []any {
	if r == nil || r.MCPURL == "" {
		return []any{}
	}
	return []any{map[string]any{"type": "http", "name": r.MCPName, "url": r.MCPURL,
		"headers": []any{map[string]any{"name": "Authorization", "value": "Bearer " + r.MCPToken}}}}
}

// grokLoaded 是 session/new 与 session/load 应答里本驱动关心的模型与配置项字段。
type grokLoaded struct {
	Models struct {
		CurrentModelID string `json:"currentModelId"`
		Available      []struct {
			ModelID     string  `json:"modelId"`
			Name        string  `json:"name"`
			Description *string `json:"description"`
			Meta        struct {
				ReasoningEffort  string `json:"reasoningEffort"`
				ReasoningEfforts []struct {
					Value       string `json:"value"`
					Description string `json:"description"`
					Default     bool   `json:"default"`
				} `json:"reasoningEfforts"`
			} `json:"_meta"`
		} `json:"availableModels"`
	} `json:"models"`
	ConfigOptions []grokConfigOption `json:"configOptions"`
}

// grokConfigOption 是 ACP 的一个会话配置项（select 型）。
type grokConfigOption struct {
	ID           string          `json:"id"`
	Category     string          `json:"category"`
	CurrentValue json.RawMessage `json:"currentValue"`
	Options      []struct {
		Value       string `json:"value"`
		Description string `json:"description"`
	} `json:"options"`
}

// grokThoughtLevel 是思考强度那一项配置的 category（ACP 规范的类别名；id 在 1.0.41 是 reasoning_effort）。
const grokThoughtLevel = "thought_level"

// setModels 记下可选模型与当前模型。经 gate 时只列 gate 的受管条目（`llmgate-<模型>`）：同一份清单里
// 还有 Grok 的内置模型，选了就绕开设备直连 xAI（没有 xAI 登录时 401），与「经 gate」相悖。
func (s *grokSession) setModels(loaded grokLoaded) {
	managed := grokhelper.EntryKey("")
	var models []Model
	for _, m := range loaded.Models.Available {
		if m.ModelID == "" || (s.viaGate && !strings.HasPrefix(m.ModelID, managed)) {
			continue
		}
		label := m.Name
		if label == "" {
			label = m.ModelID
		}
		model := Model{ID: m.ModelID, Label: label, DefaultEffort: m.Meta.ReasoningEffort}
		if m.Description != nil {
			model.Description = *m.Description
		}
		for _, e := range m.Meta.ReasoningEfforts {
			if e.Value == "" {
				continue
			}
			model.Efforts = append(model.Efforts, newEffort(e.Value, e.Description))
			if e.Default {
				model.DefaultEffort = e.Value
			}
		}
		models = append(models, model)
	}
	s.mu.Lock()
	s.models, s.model = models, loaded.Models.CurrentModelID
	s.mu.Unlock()
	s.applyConfig(loaded.ConfigOptions)
}

// applyConfig 按 configOptions（全量）记下思考强度那一项的 id 与当前档位；没有这一项 = 当前模型没有档位菜单。
// 模型的 _meta 里没报档位时，用这一项的选项补上当前模型的可选档位。
func (s *grokSession) applyConfig(opts []grokConfigOption) {
	if opts == nil {
		return // 应答没带配置项（旧版）：保持原读数
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.effortOpt, s.effort = "", ""
	for _, o := range opts {
		if o.Category != grokThoughtLevel {
			continue
		}
		s.effortOpt = o.ID
		_ = json.Unmarshal(o.CurrentValue, &s.effort)
		for i := range s.models {
			if s.models[i].ID != s.model || len(s.models[i].Efforts) > 0 {
				continue
			}
			efforts := make([]Effort, 0, len(o.Options))
			for _, v := range o.Options {
				if v.Value != "" {
					efforts = append(efforts, newEffort(v.Value, v.Description))
				}
			}
			s.models = append([]Model(nil), s.models...) // 快照可能被共用，只整体替换
			s.models[i].Efforts = efforts
		}
		return
	}
}

func (s *grokSession) Models() ([]Model, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.models, s.model
}

// SetModel 切到 id（取自 Models）；原档位不在新模型的档位菜单里时改设成新模型的缺省档位（Grok 自己不纠正）。
func (s *grokSession) SetModel(ctx context.Context, id string) error {
	if err := s.switchModel(ctx, id); err != nil {
		return s.switchError("模型", ctx, err)
	}
	s.mu.Lock()
	opt, cur, fallback := s.effortOpt, s.effort, ""
	efforts := modelEfforts(s.models, id)
	for _, m := range s.models {
		if m.ID == id {
			fallback = m.DefaultEffort
		}
	}
	s.mu.Unlock()
	if opt == "" || cur == "" || len(efforts) == 0 || hasEffort(efforts, cur) || fallback == "" {
		return nil
	}
	if err := s.setConfig(ctx, opt, fallback); err != nil {
		return errors.New("Grok 已切换模型，但未能换到新模型的缺省思考强度：" + s.switchError("思考强度", ctx, err).Error())
	}
	return nil
}

// switchError 说明切换失败：超时，或只给错误码。
func (s *grokSession) switchError(what string, ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return errors.New("Grok 未能切换" + what + "：未在期限内应答")
	}
	return errors.New("Grok 未能切换" + what + "：" + s.runError(err))
}

// switchModel 发 session/set_config_option（不认时退回 session/set_model），成功后记下当前模型。
func (s *grokSession) switchModel(ctx context.Context, id string) error {
	err := s.setConfig(ctx, "model", id)
	var rpc *RPCError
	if errors.As(err, &rpc) && rpc.Code == -32601 {
		err = s.rpc.Call(ctx, "session/set_model", map[string]any{"sessionId": s.id, "modelId": id}, nil)
	}
	if err == nil {
		s.mu.Lock()
		s.model = id
		s.mu.Unlock()
	}
	return err
}

// setConfig 发 session/set_config_option，按应答里的全量 configOptions 刷新思考强度读数。
func (s *grokSession) setConfig(ctx context.Context, configID, value string) error {
	var res struct {
		ConfigOptions []grokConfigOption `json:"configOptions"`
	}
	if err := s.rpc.Call(ctx, "session/set_config_option", map[string]any{"sessionId": s.id, "configId": configID, "value": value}, &res); err != nil {
		return err
	}
	if configID == "model" {
		s.mu.Lock()
		s.model = value // applyConfig 按新模型补档位
		s.mu.Unlock()
	}
	s.applyConfig(res.ConfigOptions)
	return nil
}

func (s *grokSession) Effort() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.effort
}

// SetEffort 经思考强度那一项配置切换档位（取自当前模型的 Efforts）。
func (s *grokSession) SetEffort(ctx context.Context, id string) error {
	s.mu.Lock()
	opt := s.effortOpt
	s.mu.Unlock()
	if opt == "" {
		return errors.New("Grok 的当前模型没有可选的思考强度")
	}
	if err := s.setConfig(ctx, opt, id); err != nil {
		return s.switchError("思考强度", ctx, err)
	}
	return nil
}

// restoreGateModel 续接后把模型切回 gate 的受管条目。gate 下发的条目键是 `llmgate-<模型>`
// （grokhelper.EntryKey，前缀是防劫持约束），但 Grok 1.0.41 续接并跑过一轮的会话会把模型存成上游名
// `<模型>`，再续接就落到同名的内置模型、直连 xAI 而 401（终端里 `gate grok --resume` 同样复现）。
// 每次续接都按当时的模型名找对应的受管条目切回去；已经是受管条目、或没有对应条目（直接启动用
// 自己的登录）时不动。切回只影响这个进程，会话文件里仍是上游名，所以每次续接都要做。
func (s *grokSession) restoreGateModel(ctx context.Context, loaded grokLoaded) error {
	cur := loaded.Models.CurrentModelID
	if cur == "" || strings.HasPrefix(cur, grokhelper.EntryKey("")) {
		return nil
	}
	want := grokhelper.EntryKey(cur)
	found := false
	for _, m := range loaded.Models.Available {
		if m.ModelID == want {
			found = true
			break
		}
	}
	if !found {
		return nil
	}
	err := s.switchModel(ctx, want)
	if err == nil {
		s.log.Info("续接后已切回 gate 模型条目", "srv", "devchat", "tool", "grok", "session", s.id)
	}
	return err
}

type grokSession struct {
	proc    Proc
	rpc     *rpcConn
	log     *slog.Logger
	id      string
	viaGate bool

	// mu 护着 ready / turn / closed / models / model / effortOpt / effort，也串行化对 Sink 的调用（读循环与 Run 的
	// 收尾不并发报事实）。
	mu     sync.Mutex
	ready  bool
	turn   *grokTurn
	closed bool
	models []Model
	model  string
	// effortOpt 是思考强度那一项配置的 id（空 = 当前模型没有档位菜单）；effort 是它的当前值。
	effortOpt string
	effort    string

	closeOnce sync.Once
}

type grokTurn struct {
	sink          Sink
	text, thought strings.Builder
	tools         map[string]*grokTool
	interrupt     chan struct{}
	once          sync.Once
}

// grokTool 是按 toolCallId 合并的一次工具调用；tool_call / tool_call_update 后到的字段覆盖先到的。
type grokTool struct {
	Title     string          `json:"title"`
	Kind      string          `json:"kind"`
	Status    string          `json:"status"`
	Input     map[string]any  `json:"rawInput"`
	Output    json.RawMessage `json:"rawOutput"`
	Content   []grokContent   `json:"content"`
	Locations []struct {
		Path string `json:"path"`
	} `json:"locations"`

	started  time.Time
	reported bool
}

type grokContent struct {
	Type    string `json:"type"`
	Content struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Path string `json:"path"`
}

func (s *grokSession) NativeID() string      { return s.id }
func (s *grokSession) Done() <-chan struct{} { return s.rpc.Done() }

func (s *grokSession) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		_ = s.proc.CloseStdin()
	})
	return nil
}

func (s *grokSession) Interrupt(context.Context) error {
	s.mu.Lock()
	turn := s.turn
	s.mu.Unlock()
	if turn == nil {
		return nil
	}
	var err error
	turn.once.Do(func() {
		close(turn.interrupt)
		err = s.rpc.Notify("session/cancel", map[string]any{"sessionId": s.id})
	})
	return err
}

type grokPromptResult struct {
	StopReason string `json:"stopReason"`
	Meta       struct {
		Input  int64 `json:"inputTokens"`
		Output int64 `json:"outputTokens"`
		Usage  *struct {
			ModelUsage map[string]struct {
				Input  int64 `json:"inputTokens"`
				Output int64 `json:"outputTokens"`
			} `json:"modelUsage"`
		} `json:"usage"`
	} `json:"_meta"`
}

func (s *grokSession) Run(ctx context.Context, p Prompt, sink Sink) (Outcome, error) {
	s.mu.Lock()
	if s.closed || !s.ready {
		s.mu.Unlock()
		return Outcome{}, errors.New("Grok 会话已关闭")
	}
	if s.turn != nil {
		s.mu.Unlock()
		return Outcome{}, errors.New("Grok 正在执行上一条指令")
	}
	turn := &grokTurn{sink: sink, tools: map[string]*grokTool{}, interrupt: make(chan struct{})}
	s.turn = turn
	s.mu.Unlock()
	start := time.Now()
	out, res := s.wait(ctx, turn, p)
	// 读循环按到达顺序处理消息：应答交到这里时，它之前的正文与工具通知都已落到 turn 上。
	s.mu.Lock()
	turn.flush()
	if res != nil {
		in, o := res.Meta.Input, res.Meta.Output
		if res.Meta.Usage != nil {
			in, o = 0, 0
			for _, u := range res.Meta.Usage.ModelUsage {
				in += u.Input
				o += u.Output
			}
		}
		sink.Usage(in, o)
	}
	s.turn = nil
	s.mu.Unlock()
	s.log.Info("对话指令结束", "srv", "devchat", "tool", "grok", "session", s.id, "dur", time.Since(start).Round(time.Millisecond), "outcome", out.Status)
	return out, nil
}

// grokPromptBlocks 是 session/prompt 的 prompt：正文（有才有）在前，图片以 ACP 的 image 内容块随后。Grok 1.0.41 的
// initialize 报 promptCapabilities.image = false，但 image 块照常交给模型（实测能认出颜色），所以不按
// 这个能力位拦。
func grokPromptBlocks(p Prompt) []map[string]string {
	blocks := make([]map[string]string, 0, 1+len(p.Images))
	if p.Text != "" {
		blocks = append(blocks, map[string]string{"type": "text", "text": p.Text})
	}
	for _, img := range p.Images {
		blocks = append(blocks, map[string]string{"type": "image", "mimeType": img.MIME, "data": img.base64Data()})
	}
	return blocks
}

// wait 发 session/prompt 并等它的应答；中止后最多再等 grokInterruptGrace，超时就关掉会话，免得下一轮混入残留。
// 拿到应答时返回它（用于报用量）。
func (s *grokSession) wait(ctx context.Context, turn *grokTurn, p Prompt) (Outcome, *grokPromptResult) {
	callCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type response struct {
		res grokPromptResult
		err error
	}
	done := make(chan response, 1)
	go func() {
		var r response
		r.err = s.rpc.Call(callCtx, "session/prompt", map[string]any{
			"sessionId": s.id,
			"prompt":    grokPromptBlocks(p),
		}, &r.res)
		done <- r
	}()
	var grace, exited <-chan time.Time
	stopTimer := func(t *time.Timer) {
		if t != nil {
			t.Stop()
		}
	}
	var graceTimer, exitTimer *time.Timer
	defer func() { stopTimer(graceTimer); stopTimer(exitTimer) }()
	ctxDone, interrupted, procDone := ctx.Done(), (<-chan struct{})(turn.interrupt), s.proc.Done()
	for {
		select {
		case r := <-done:
			switch {
			case r.err == nil && turn.interrupted():
				return Outcome{Status: OutcomeInterrupted}, &r.res
			case r.err == nil:
				return grokOutcome(r.res.StopReason), &r.res
			case turn.interrupted():
				return Outcome{Status: OutcomeInterrupted}, nil
			default:
				return Outcome{Status: OutcomeFailed, Error: s.runError(r.err)}, nil
			}
		case <-ctxDone:
			ctxDone = nil
			_ = s.Interrupt(context.Background())
		case <-interrupted:
			interrupted = nil
			graceTimer = time.NewTimer(grokInterruptGrace)
			grace = graceTimer.C
		case <-grace:
			_ = s.Close()
			return Outcome{Status: OutcomeInterrupted}, nil
		case <-procDone:
			// 进程已结束：stdout 余下的消息仍可能在路上，稍等读循环交完（Call 会以通道断开返回）。
			procDone = nil
			exitTimer = time.NewTimer(grokExitGrace)
			exited = exitTimer.C
		case <-exited:
			if turn.interrupted() {
				return Outcome{Status: OutcomeInterrupted}, nil
			}
			return Outcome{Status: OutcomeFailed, Error: s.withStderr("Grok 进程已退出")}, nil
		}
	}
}

func grokOutcome(stop string) Outcome {
	switch stop {
	case "cancelled":
		return Outcome{Status: OutcomeInterrupted}
	case "refusal":
		return Outcome{Status: OutcomeFailed, Error: "模型拒绝了这条指令"}
	default: // end_turn / max_tokens / max_turn_requests 及未知值：这一轮已经收尾
		return Outcome{Status: OutcomeCompleted}
	}
}

func (t *grokTurn) interrupted() bool {
	select {
	case <-t.interrupt:
		return true
	default:
		return false
	}
}

func (t *grokTurn) flushText() {
	if t.text.Len() > 0 {
		t.sink.Message(t.text.String())
		t.text.Reset()
	}
}

func (t *grokTurn) flushThought() {
	if t.thought.Len() > 0 {
		t.sink.Reasoning(t.thought.String())
		t.thought.Reset()
	}
}

func (t *grokTurn) flush() {
	t.flushThought()
	t.flushText()
}

// onRequest 应答 Grok 的反向请求。工具权限一律放行，选 allow_once（不把放行规则写进使用者的 Grok 配置）；
// 已请求中止的一轮按 ACP 约定答 cancelled。其它（fs/*、terminal/* 等）未声明能力，答 -32601。
func (s *grokSession) onRequest(id json.RawMessage, method string, params json.RawMessage) {
	if method != "session/request_permission" {
		_ = s.rpc.ReplyError(id, -32601, "method not found")
		return
	}
	var req struct {
		Options []struct {
			ID   string `json:"optionId"`
			Kind string `json:"kind"`
		} `json:"options"`
	}
	_ = json.Unmarshal(params, &req)
	s.mu.Lock()
	cancelled := s.turn != nil && s.turn.interrupted()
	s.mu.Unlock()
	pick := ""
	if !cancelled {
		for _, want := range []string{"allow_once", "allow_always"} {
			for _, o := range req.Options {
				if pick == "" && o.Kind == want {
					pick = o.ID
				}
			}
		}
		if pick == "" && len(req.Options) > 0 {
			pick = req.Options[0].ID
		}
	}
	outcome := map[string]string{"outcome": "cancelled"}
	if pick != "" {
		outcome = map[string]string{"outcome": "selected", "optionId": pick}
	}
	_ = s.rpc.Reply(id, map[string]any{"outcome": outcome})
}

// onNotify 只收本会话、进行中那一轮的 session/update；握手（含 session/load 的历史回放）与两轮之间到达的一律丢弃。
func (s *grokSession) onNotify(method string, params json.RawMessage) {
	if method != "session/update" {
		return
	}
	var env struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	if json.Unmarshal(params, &env) != nil {
		return
	}
	var head struct {
		Type    string          `json:"sessionUpdate"`
		CallID  string          `json:"toolCallId"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(env.Update, &head) != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	turn := s.turn
	if turn == nil || !s.ready || env.SessionID != s.id {
		return
	}
	switch head.Type {
	case "agent_message_chunk", "agent_thought_chunk":
		var chunk struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(head.Content, &chunk) != nil || chunk.Type != "text" || chunk.Text == "" {
			return
		}
		if head.Type == "agent_message_chunk" {
			turn.flushThought()
			turn.text.WriteString(chunk.Text)
			turn.sink.Delta(chunk.Text)
		} else {
			turn.flushText()
			turn.thought.WriteString(chunk.Text)
		}
	case "tool_call", "tool_call_update":
		if head.CallID == "" {
			return
		}
		call := turn.tools[head.CallID]
		if call == nil {
			call = &grokTool{started: time.Now()}
			turn.tools[head.CallID] = call
		}
		if call.reported || json.Unmarshal(env.Update, call) != nil {
			return
		}
		turn.flush()
		if call.Status == "completed" || call.Status == "failed" {
			call.reported = true
			call.report(turn.sink)
		}
	}
}

// report 把一次收尾的工具调用报给 Sink。字段形态以 grok 1.0.x 实测为准：命令在 rawInput.command，输出在
// rawOutput（output 是字符串或数值字节数组，另有 stdout / stderr / exit_code），content 里是展示用文本。
func (c *grokTool) report(sink Sink) {
	switch c.Kind {
	case "execute":
		output, code := c.execOutput()
		sink.Command(c.command(), output, code, time.Since(c.started))
	case "edit", "delete", "move":
		if c.Status == "failed" {
			// 没改成的文件不报 FileChange，只留一条工具调用。
			sink.ToolUse(grokFirst(c.Title, c.Kind), grokClip(c.inputString("path", "file_path")))
			return
		}
		action := FileWrite
		if c.Kind == "delete" {
			action = FileDelete
		}
		for _, p := range c.paths() {
			sink.FileChange(p, action)
		}
	default:
		sink.ToolUse(grokFirst(c.Title, c.Kind, "tool"), c.target())
	}
}

func (c *grokTool) inputString(keys ...string) string {
	for _, k := range keys {
		if v, ok := c.Input[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

func (c *grokTool) command() string {
	if cmd := c.inputString("command", "cmd"); cmd != "" {
		return cmd
	}
	if argv, ok := c.Input["command"].([]any); ok {
		parts := make([]string, 0, len(argv))
		for _, a := range argv {
			if s, ok := a.(string); ok {
				parts = append(parts, s)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, " ")
		}
	}
	return c.Title
}

func (c *grokTool) execOutput() (string, *int) {
	var raw struct {
		Output   json.RawMessage `json:"output"`
		Stdout   string          `json:"stdout"`
		Stderr   string          `json:"stderr"`
		ExitCode *int            `json:"exit_code"`
		Exit     *int            `json:"exitCode"`
	}
	var output string
	if json.Unmarshal(c.Output, &output) != nil {
		_ = json.Unmarshal(c.Output, &raw)
		if json.Unmarshal(raw.Output, &output) != nil {
			// Grok 1.0 的命令输出是数值字节数组（不是 base64 字符串）。
			var b []byte
			var nums []int
			if json.Unmarshal(raw.Output, &nums) == nil {
				b = make([]byte, 0, len(nums))
				for _, n := range nums {
					b = append(b, byte(n))
				}
			}
			output = string(b)
		}
		if output == "" {
			output = raw.Stdout
		}
		output += raw.Stderr
	}
	if output == "" {
		for _, part := range c.Content {
			if part.Type == "content" && part.Content.Type == "text" {
				output += part.Content.Text
			}
		}
	}
	code := raw.ExitCode
	if code == nil {
		code = raw.Exit
	}
	return output, code
}

func (c *grokTool) paths() []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, l := range c.Locations {
		add(l.Path)
	}
	for _, part := range c.Content {
		if part.Type == "diff" {
			add(part.Path)
		}
	}
	if len(out) == 0 {
		add(c.inputString("path", "file_path"))
	}
	return out
}

// target 是 ToolUse 的对象摘要：路径优先，其次常见入参，再次整个入参的 JSON。
func (c *grokTool) target() string {
	for _, l := range c.Locations {
		if l.Path != "" {
			return grokClip(l.Path)
		}
	}
	if v := c.inputString("path", "file_path", "pattern", "query", "url"); v != "" {
		return grokClip(v)
	}
	if len(c.Input) == 0 {
		return ""
	}
	b, err := json.Marshal(c.Input)
	if err != nil {
		return ""
	}
	return grokClip(string(b))
}

func grokFirst(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// grokClip 把摘要截到 grokTargetMax 个字符。
func grokClip(s string) string {
	if utf8.RuneCountInString(s) <= grokTargetMax {
		return s
	}
	r := []rune(s)
	return string(r[:grokTargetMax]) + "…"
}

// startError 说明握手失败：协议错误只给错误码；进程先退出时附 stderr 尾段。
func (s *grokSession) startError(step string, err error) error {
	var rpc *RPCError
	switch {
	case errors.As(err, &rpc):
		return fmt.Errorf("Grok %s（错误码 %d）%s", step, rpc.Code, grokCodeHint(rpc.Code))
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("Grok %s：未在期限内应答", step)
	case errors.Is(err, context.Canceled):
		return err
	default:
		return errors.New(s.withStderr("Grok " + step + "：进程已退出"))
	}
}

func (s *grokSession) runError(err error) string {
	var rpc *RPCError
	if errors.As(err, &rpc) {
		return fmt.Sprintf("Grok 请求失败（错误码 %d）%s", rpc.Code, grokCodeHint(rpc.Code))
	}
	return s.withStderr("Grok 进程已退出")
}

// grokCodeHint 按 ACP / JSON-RPC 错误码给一句说明（对端正文不展示）。
func grokCodeHint(code int) string {
	switch code {
	case -32000:
		return "：需要登录——直接启动用的是 grok 自己的登录，先在终端里运行 grok 完成登录，或改用经 gate 启动"
	case -32603:
		return "：Grok 内部错误，常见原因是上游拒绝认证或模型不可用，可在终端里用同一启动方式运行 grok 查看详情"
	}
	return ""
}

func (s *grokSession) withStderr(msg string) string {
	if tail := strings.TrimSpace(s.proc.StderrTail()); tail != "" {
		return msg + "：" + tail
	}
	return msg
}
