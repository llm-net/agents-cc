// Package devchat 是开发 / 项目工作空间（kind = dev / project）终端面板里的**对话**：在工作空间所在的工作节点上，
// 以与终端相同的方式拉起开发工具（`gate <tool>` 或 `<tool>`，登录交互 shell，cwd 是工作空间），
// 只是换成无头协议模式——Claude Code stream-json、Codex app-server、Grok ACP——由设备读写它的
// stdin / stdout，把每轮的回复、命令、文件改动落成时间线。
//
// 与创作工作空间（internal/studio、internal/nodeengine）完全独立，也刻意不同：
//   - 效果与终端相同：沿用使用者自己的配置目录、登录、gate 保存的 Key 与设备地址、AGENTS.md、
//     技能、MCP、hooks；设备不解析密钥、不改写配置、不转发模型调用。
//   - 会话落在节点上：CLI 原生保存会话，设备只记会话 id 与时间线显示缓存；进程空闲关掉后下一条
//     指令按 id 原生续接，终端里 `claude --resume <id>` / `codex resume <id>` / `grok --resume <id>`
//     也能接着聊。
//   - 工具审批一律放行；开对话即信任工作空间目录。
//   - 模型与终端里 /model 同一份：CLI 拉起后自己报可选模型（连同每个模型可选的思考强度），使用者
//     选的模型与思考强度记在对话行上，每次拉起（含续接）后让 CLI 切过去；进程开着时换模型 / 换
//     思考强度当场生效于之后各轮。
//
// 每个对话至多一个 CLI 进程、同一时刻至多一轮；不排队（进行中再提交答 chat_busy）。唯一的例外是
// 预先拉起（Start：新对话打开时先把 CLI 拉起来，好读出可选模型）期间提交的一条指令，它排在拉起
// 之后执行。页面按 revision 陪等（Wait）。
//
// §15.1：本包日志只记对话 id、工具、启动方式、时长与结局；指令、回复、命令与输出都不进日志
// （它们进数据库，那是产品功能）。
package devchat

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

	"github.com/llm-net/llm-gate/firmware/internal/agenthost"
	"github.com/llm-net/llm-gate/firmware/internal/store"
)

const (
	// IdleTimeout 是一轮结束后没有新指令多久关掉 CLI 进程（会话在节点上，下次原生续接）。
	IdleTimeout = 30 * time.Minute
	// RunTimeout 是一轮的整体上限。
	RunTimeout = 2 * time.Hour
	// WaitFor 是一次陪等的上限。
	WaitFor = 25 * time.Second
	// waitCoalesce 是有变化后再攒一会儿的时间：流式输出时每段增量都会改 revision，攒一下让页面
	// 每秒最多来回几次，不是每段增量一个请求。
	waitCoalesce = 300 * time.Millisecond
	// handshakeTimeout 覆盖 gate 启动前的准备（取配置、模型目录）与 CLI 冷启动、连 MCP。
	handshakeTimeout = 2 * time.Minute
	// commandBodyLimit 是命令输出在时间线上保留的尾段。
	commandBodyLimit = 16 << 10
	// gateBusyRetries 是撞上 gate 操作锁（另一个 gate 正在准备启动）时的重试次数。
	gateBusyRetries = 6
	// modelSwitchTimeout 是让 CLI 切换模型或思考强度的上限。
	modelSwitchTimeout = 15 * time.Second
)

// gateBusyDelay 是撞上 gate 操作锁后的重试间隔（变量只为测试调短）。
var gateBusyDelay = 2 * time.Second

// 状态。
const (
	StatusIdle     = "idle"
	StatusStarting = "starting"
	StatusRunning  = "running"
)

// 错误码（管理面按它映射 HTTP 状态）。
const (
	CodeChatNotFound = "chat_not_found"
	CodeChatBusy     = "chat_busy"
	CodeChatArchived = "chat_archived"
	CodeInvalidInput = "invalid_input"
	CodeUnavailable  = "devchat_unavailable"
	// CodeModelFailed 是 CLI 没能切换到所选模型。
	CodeModelFailed = "model_switch_failed"
	// CodeEffortFailed 是 CLI 没能切换到所选思考强度。
	CodeEffortFailed = "effort_switch_failed"
	// CodeInboxGone 是要撤回 / 改写的收件箱消息已被取走或不存在。
	CodeInboxGone = "inbox_item_gone"
)

// Error 是可展示的业务错误。
type Error struct {
	Code string
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

// Options 装配 Manager。
type Options struct {
	Store *store.Store
	Hosts Opener
	// Tools 是可用的工具（Claude、Codex、Grok）。
	Tools   []Tool
	Version string
	Logger  *slog.Logger
	// IdleTimeout 为零取 IdleTimeout（测试可调小）。
	IdleTimeout time.Duration
	// Roles 是任务编排内核（internal/devtask）的回调；nil = 没有带角色的对话（带角色的对话拉不起来）。
	Roles RoleHooks
	// Upstream 是设备自己的回环基址：带角色的对话的 MCP 远程转发回到这里的 /devtask-mcp。
	Upstream string
}

// Manager 管全部对话的运行态。
type Manager struct {
	o   Options
	log *slog.Logger

	mu        sync.Mutex
	chats     map[string]*chat
	hostLocks map[int64]*sync.Mutex
	closed    bool
}

// New 装配 Manager。
func New(o Options) *Manager {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.IdleTimeout <= 0 {
		o.IdleTimeout = IdleTimeout
	}
	return &Manager{o: o, log: o.Logger.With("srv", "devchat"), chats: map[string]*chat{}, hostLocks: map[int64]*sync.Mutex{}}
}

// SetRoles 接上任务编排内核的回调（装配期、在任何对话拉起之前调用一次）。
func (m *Manager) SetRoles(h RoleHooks) { m.o.Roles = h }

// SetUpstream 设设备自己的回环基址（带角色的对话的 MCP 远程转发回到这里；装配期调用一次）。
func (m *Manager) SetUpstream(base string) { m.o.Upstream = base }

// Tool 按名字取工具。
func (m *Manager) Tool(name string) (Tool, bool) {
	for _, t := range m.o.Tools {
		if t.Name == name {
			return t, true
		}
	}
	return Tool{}, false
}

// ToolNames 是可用工具的名字（界面按它列菜单）。
func (m *Manager) ToolNames() []string {
	out := make([]string, 0, len(m.o.Tools))
	for _, t := range m.o.Tools {
		out = append(out, t.Name)
	}
	return out
}

// State 是一个对话的运行态快照。
type State struct {
	Revision int64  `json:"revision"`
	Status   string `json:"status"`
	// Warm 为真 = 正在预先拉起 CLI、还没有指令要跑（Status 是 starting）：这时提交的指令排在拉起之后。
	Warm bool `json:"warm"`
	// Engine 为真 = 节点上的 CLI 进程开着。
	Engine bool `json:"engine"`
	// Partial 是这一轮还没写完的助手正文。
	Partial string `json:"partial"`
	// Model 是当前模型的 id：CLI 报的生效模型，进程关掉后是最后的读数，其后换过就是换成的那个；
	// 本次开机还没拉起过时为空（看对话行上选的模型）。
	Model string `json:"model"`
	// Models 是 CLI 最近一次报的可选模型（各带可选的思考强度）；本次开机还没拉起过时为 nil。
	Models []Model `json:"models"`
	// Effort 是当前思考强度（档位值）：CLI 生效的档位，进程关掉后是最后的读数，其后换过就是换成的
	// 那个；空 = 模型的缺省档位或还不知道。
	Effort string `json:"effort"`
}

// chat 是一个对话的运行态。
type chat struct {
	m  *Manager
	id string

	mu      sync.Mutex
	rev     int64
	notify  chan struct{}
	status  string
	partial string
	sess    Session
	proc    *remoteProc
	cancel  context.CancelFunc
	idle    *time.Timer
	// warmDone 在预先拉起期间非 nil，拉起结束（成败都算）时关闭；warmErr 是它失败的原因。
	warmDone chan struct{}
	warmErr  error
	// queued 为真 = 预先拉起期间提交了一条指令，那一轮等拉起结束后执行。
	queued bool
	// switching 为真 = 正在让 CLI 切换模型或思考强度。
	switching bool
	// models / model / effort 是 CLI 最近报的可选模型、当前模型与思考强度（见 State）；进程关掉后保留。
	models []Model
	model  string
	effort string
	// primed 为真 = 这个进程已经收到过角色说明（带角色的对话每个进程第一条指令加前缀）。
	primed bool
	// wake 是收件箱的唤醒定时器；pumping 为真 = 正在取收件箱；launchFailures 是连续拉不起来的次数（退避用）。
	wake           *time.Timer
	pumping        bool
	launchFailures int
}

func (m *Manager) chat(id string) *chat {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.chats[id]
	if c == nil {
		c = &chat{m: m, id: id, notify: make(chan struct{}), status: StatusIdle}
		m.chats[id] = c
	}
	return c
}

// bumpLocked 让陪等者醒来；调用方持 c.mu。
func (c *chat) bumpLocked() {
	c.rev++
	close(c.notify)
	c.notify = make(chan struct{})
}

func (c *chat) bump() {
	c.mu.Lock()
	c.bumpLocked()
	c.mu.Unlock()
}

func (c *chat) snapshot() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stateLocked()
}

// stateLocked 是运行态快照；调用方持 c.mu。models 只整体替换、不原地改，快照可以共用。
func (c *chat) stateLocked() State {
	return State{Revision: c.rev, Status: c.status, Warm: c.warmDone != nil && !c.queued, Engine: c.sess != nil,
		Partial: c.partial, Model: c.model, Models: c.models, Effort: c.effort}
}

// stopIdleLocked 撤掉空闲关闭；调用方持 c.mu。
func (c *chat) stopIdleLocked() {
	if c.idle != nil {
		c.idle.Stop()
		c.idle = nil
	}
}

// Snapshot 是一个对话此刻的运行态。
func (m *Manager) Snapshot(chatID string) State { return m.chat(chatID).snapshot() }

// Wait 陪等运行态的 revision 变化（或到 WaitFor）。
func (m *Manager) Wait(ctx context.Context, chatID string, revision int64) State {
	c := m.chat(chatID)
	deadline := time.NewTimer(WaitFor)
	defer deadline.Stop()
	for {
		c.mu.Lock()
		notify := c.notify
		st := c.stateLocked()
		c.mu.Unlock()
		if st.Revision != revision {
			if revision >= 0 {
				select {
				case <-ctx.Done():
				case <-time.After(waitCoalesce):
				}
			}
			return c.snapshot()
		}
		select {
		case <-ctx.Done():
			return st
		case <-deadline.C:
			return st
		case <-notify:
		}
	}
}

// runnable 核对对话能不能拉起 CLI（没归档、工具认得、设备没在关），返回工具。
func (m *Manager) runnable(row *store.DevChat) (Tool, error) {
	if row.ArchivedAt != nil {
		return Tool{}, &Error{Code: CodeChatArchived, Msg: "对话已归档，只能查看"}
	}
	tool, ok := m.Tool(row.Tool)
	if !ok {
		return Tool{}, &Error{Code: CodeInvalidInput, Msg: fmt.Sprintf("不支持的工具 %q", row.Tool)}
	}
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed {
		return Tool{}, &Error{Code: CodeUnavailable, Msg: "设备正在关闭"}
	}
	return tool, nil
}

// Start 预先拉起 CLI、不执行指令（新对话打开时先拉起来，页面就能读到可选模型）。进程已开着、
// 正在执行或正在启动时什么也不做。
func (m *Manager) Start(ws *store.Workspace, row *store.DevChat) error {
	tool, err := m.runnable(row)
	if err != nil {
		return err
	}
	c := m.chat(row.ID)
	c.mu.Lock()
	if c.status != StatusIdle || c.sess != nil || c.switching {
		c.mu.Unlock()
		return nil
	}
	c.status = StatusStarting
	c.warmDone, c.warmErr = make(chan struct{}), nil
	c.stopIdleLocked()
	runCtx, cancel := context.WithTimeout(context.Background(), RunTimeout)
	c.cancel = cancel
	c.bumpLocked()
	c.mu.Unlock()
	go c.warm(runCtx, cancel, *ws, *row, tool)
	return nil
}

// warm 是预先拉起的后台执行。期间有指令排队时，收尾（包括失败的说明）交给那一轮。
func (c *chat) warm(ctx context.Context, cancel context.CancelFunc, ws store.Workspace, row store.DevChat, tool Tool) {
	defer cancel()
	_, err := c.ensureSession(ctx, ws, row, tool)
	c.mu.Lock()
	done, queued := c.warmDone, c.queued
	c.warmDone, c.warmErr, c.queued = nil, err, false
	if !queued {
		c.finishLocked()
	}
	c.mu.Unlock()
	close(done)
	if err != nil && !queued {
		reason := err.Error()
		if ctx.Err() != nil {
			reason = "启动已取消"
		}
		c.event(context.Background(), store.DevChatEventSession, "start_failed", reason, nil)
	}
	if !queued && hasInbox(row) {
		c.m.wakeAfter(c.id, 0)
	}
}

// Submit 提交一条指令（正文与附图至少一样，附图先经 DecodeImages）：落 user 事件（附图一并存下）、按需
// 拉起 CLI（续接节点上的会话），后台执行这一轮。
func (m *Manager) Submit(ctx context.Context, ws *store.Workspace, row *store.DevChat, p Prompt) error {
	p.Text = strings.TrimSpace(p.Text)
	switch {
	case p.Text == "" && len(p.Images) == 0:
		return &Error{Code: CodeInvalidInput, Msg: "指令不能为空"}
	case len(p.Text) > MaxTextBytes:
		return &Error{Code: CodeInvalidInput, Msg: fmt.Sprintf("指令正文不能超过 %d KiB", MaxTextBytes>>10)}
	case len(p.Images) > MaxImages:
		return &Error{Code: CodeInvalidInput, Msg: fmt.Sprintf("一条指令最多附 %d 张图片", MaxImages)}
	}
	tool, err := m.runnable(row)
	if err != nil {
		return err
	}
	c := m.chat(row.ID)
	runCtx, cancel, warmDone, err := c.begin()
	if err != nil {
		return err
	}
	c.prompt(ctx, p)
	title := ""
	if row.Title == "" {
		title = autoTitle(p.Text)
	}
	if err := m.o.Store.UpdateDevChat(ctx, row.ID, title, ""); err != nil && !errors.Is(err, store.ErrNotFound) {
		m.log.Warn("更新对话失败", "chat_id", row.ID, "error", err.Error())
	}
	go c.run(runCtx, cancel, warmDone, *ws, *row, tool, p, nil)
	return nil
}

// begin 占下对话开始一轮：空闲时进 starting / running，预先拉起中则排在拉起之后（warmDone 非 nil）；
// 忙时 CodeChatBusy。返回这一轮的 context 与取消函数。
func (c *chat) begin() (context.Context, context.CancelFunc, chan struct{}, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var warmDone chan struct{}
	switch {
	case c.switching:
		return nil, nil, nil, &Error{Code: CodeChatBusy, Msg: "正在切换模型"}
	case c.warmDone != nil && !c.queued:
		// 预先拉起中：这一轮排在拉起之后。
		warmDone, c.queued = c.warmDone, true
	case c.status != StatusIdle:
		return nil, nil, nil, &Error{Code: CodeChatBusy, Msg: "上一条指令还在执行"}
	default:
		c.status = StatusStarting
		if c.sess != nil {
			c.status = StatusRunning
		}
	}
	c.stopIdleLocked()
	runCtx, cancel := context.WithTimeout(context.Background(), RunTimeout)
	if prev := c.cancel; warmDone != nil && prev != nil {
		// 中止要连拉起一起取消。
		c.cancel = func() { prev(); cancel() }
	} else {
		c.cancel = cancel
	}
	c.bumpLocked()
	return runCtx, cancel, warmDone, nil
}

// prompt 落指令的 user 事件（附图一并存下）并唤醒陪等者。落库失败只记日志（时间线是显示缓存）。
func (c *chat) prompt(ctx context.Context, p Prompt) {
	images := make([]store.DevChatImage, 0, len(p.Images))
	for _, img := range p.Images {
		images = append(images, store.DevChatImage{MIME: img.MIME, Width: img.Width, Height: img.Height, Data: img.Data})
	}
	if _, err := c.m.o.Store.AppendDevChatPrompt(ctx, c.id, p.Text, images); err != nil && !errors.Is(err, store.ErrNotFound) {
		c.m.log.Warn("落事件失败", "chat_id", c.id, "kind", store.DevChatEventUser, "images", len(images), "error", err.Error())
	}
	c.bump()
}

func autoTitle(text string) string {
	line, _, _ := strings.Cut(text, "\n")
	line = strings.TrimSpace(line)
	if utf8.RuneCountInString(line) > 40 {
		r := []rune(line)
		line = string(r[:40]) + "…"
	}
	return line
}

// run 是一轮的后台执行。warmDone 非 nil 时这一轮排在预先拉起之后：等它结束，拉起失败就以它的
// 原因收尾，不再拉一次。inbox 非 nil 时这一轮取自收件箱：CLI 拉起之后才把取走的项落进时间线，拉不起来
// 就放回收件箱按退避再试。带角色的对话每个进程第一条指令前面加角色说明，一轮结束后回调编排内核。
func (c *chat) run(ctx context.Context, cancel context.CancelFunc, warmDone <-chan struct{}, ws store.Workspace, row store.DevChat, tool Tool, p Prompt, inbox *inboxTurn) {
	defer cancel()
	m := c.m
	started := time.Now()
	var sess Session
	var err error
	if warmDone != nil {
		<-warmDone
		c.mu.Lock()
		err = c.warmErr
		c.mu.Unlock()
	}
	if err == nil {
		sess, err = c.ensureSession(ctx, ws, row, tool)
	}
	if err != nil {
		out := Outcome{Status: OutcomeFailed, Error: err.Error()}
		if ctx.Err() != nil {
			out = Outcome{Status: OutcomeInterrupted, Error: "启动已取消"}
		}
		c.event(context.Background(), store.DevChatEventTurn, out.Status, out.Error, nil)
		c.finish()
		if inbox != nil {
			c.retryInbox(inbox, row)
		}
		c.turnDone(row, TurnResult{Outcome: out, TimedOut: errors.Is(ctx.Err(), context.DeadlineExceeded)})
		return
	}
	c.mu.Lock()
	c.status = StatusRunning
	c.launchFailures = 0
	primed := c.primed
	c.primed = true
	c.bumpLocked()
	c.mu.Unlock()
	if inbox != nil {
		c.recordInbox(inbox)
	}
	if !primed && HasRole(row) && m.o.Roles != nil {
		if pre := strings.TrimSpace(m.o.Roles.Preamble(ctx, row)); pre != "" {
			p.Text = strings.TrimSpace(pre + "\n\n---\n\n" + p.Text)
		}
	}

	root := ws.Path
	if row.Dir != "" {
		root = row.Dir
	}
	sink := &runSink{c: c, root: root}
	out, err := sess.Run(ctx, p, sink)
	sink.flush()
	if err != nil && out.Status == "" {
		out = Outcome{Status: OutcomeFailed, Error: err.Error()}
	}
	if out.Status == "" {
		out.Status = OutcomeCompleted
	}
	meta := map[string]any{"duration_ms": time.Since(started).Milliseconds()}
	if sink.usageIn > 0 || sink.usageOut > 0 {
		meta["input_tokens"], meta["output_tokens"] = sink.usageIn, sink.usageOut
	}
	c.event(context.Background(), store.DevChatEventTurn, out.Status, out.Error, meta)
	if id := sess.NativeID(); id != "" && id != row.SessionID {
		if err := m.o.Store.UpdateDevChat(context.Background(), row.ID, "", id); err != nil && !errors.Is(err, store.ErrNotFound) {
			m.log.Warn("记下会话 id 失败", "chat_id", row.ID, "error", err.Error())
		}
	}
	select {
	case <-sess.Done():
		c.closeEngine("CLI 进程已退出")
	default:
	}
	c.finish()
	if hasInbox(row) {
		m.wakeAfter(c.id, 0)
	}
	c.turnDone(row, TurnResult{Outcome: out, Started: true, TimedOut: errors.Is(ctx.Err(), context.DeadlineExceeded), LastMessage: sink.last})
}

// turnDone 把带角色的对话一轮的结局交给编排内核（对话已回到空闲）。
func (c *chat) turnDone(row store.DevChat, res TurnResult) {
	if HasRole(row) && c.m.o.Roles != nil {
		c.m.o.Roles.TurnDone(row, res)
	}
}

// finish 回到空闲并排上空闲关闭。
func (c *chat) finish() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finishLocked()
}

// finishLocked 是 finish 的实现；调用方持 c.mu。
func (c *chat) finishLocked() {
	c.status, c.partial, c.cancel = StatusIdle, "", nil
	if c.sess != nil {
		c.idle = time.AfterFunc(c.m.o.IdleTimeout, func() {
			c.mu.Lock()
			idle := c.status == StatusIdle && !c.switching
			c.mu.Unlock()
			if idle {
				c.closeEngine("空闲超时，已关闭（会话保存在节点上，下一条指令自动续接）")
			}
		})
	}
	c.bumpLocked()
}

// ensureSession 返回开着的会话，没有就拉起（续接节点上的会话；续接不了就开新会话）。
func (c *chat) ensureSession(ctx context.Context, ws store.Workspace, row store.DevChat, tool Tool) (Session, error) {
	c.mu.Lock()
	sess := c.sess
	c.mu.Unlock()
	if sess != nil {
		select {
		case <-sess.Done():
			c.closeEngine("CLI 进程已退出")
		default:
			return sess, nil
		}
	}
	resume := row.SessionID
	sess, proc, err := c.m.start(ctx, ws, row, tool, resume)
	if err != nil && resume != "" && ctx.Err() == nil && !isLaunchError(err) {
		c.event(context.Background(), store.DevChatEventSession, "resume_failed", "续接节点上的会话失败，改开新会话："+err.Error(), nil)
		resume = ""
		sess, proc, err = c.m.start(ctx, ws, row, tool, "")
	}
	if err != nil {
		return nil, err
	}
	note := applyModel(ctx, sess, row.Model)
	effortNote := applyEffort(ctx, sess, row.Effort)
	models, current := sess.Models()
	if models == nil {
		models = []Model{} // 拉起过但 CLI 没报：与「还不知道」（nil）区分开
	}
	effort := sess.Effort()
	c.mu.Lock()
	c.sess, c.proc = sess, proc
	c.models, c.model, c.effort = models, current, effort
	c.primed = false
	c.bumpLocked()
	c.mu.Unlock()
	title, body := "started", fmt.Sprintf("%s · %s", tool.Label, viaLabel(row.ViaGate))
	if resume != "" {
		title = "resumed"
	}
	if current != "" {
		body += " · " + modelLabel(models, current)
	}
	if effort != "" {
		body += " · " + fmt.Sprintf("思考强度 %s", effortLabel(modelEfforts(models, current), effort))
	}
	c.event(context.Background(), store.DevChatEventSession, title, body, nil)
	if note != "" {
		c.event(context.Background(), store.DevChatEventSession, "model_failed", note, nil)
	}
	if effortNote != "" {
		c.event(context.Background(), store.DevChatEventSession, "effort_failed", effortNote, nil)
	}
	return sess, nil
}

// applyModel 让刚拉起的 CLI 切到对话选的模型；切不过去时返回一句说明（这时沿用 CLI 的当前模型）。
func applyModel(ctx context.Context, sess Session, want string) string {
	models, current := sess.Models()
	if want == "" || want == current {
		return ""
	}
	if !hasModel(models, want) {
		return fmt.Sprintf("所选模型 %s 已不在可选模型里，沿用 %s", want, modelLabel(models, current))
	}
	cctx, cancel := context.WithTimeout(ctx, modelSwitchTimeout)
	defer cancel()
	if err := sess.SetModel(cctx, want); err != nil {
		return fmt.Sprintf("未能切换到所选模型 %s：%s", modelLabel(models, want), err.Error())
	}
	return ""
}

func hasModel(models []Model, id string) bool {
	for _, m := range models {
		if m.ID == id {
			return true
		}
	}
	return false
}

// applyEffort 让刚拉起（并已切好模型）的 CLI 切到对话选的思考强度；切不过去时返回一句说明（这时沿用
// CLI 当前的档位）。
func applyEffort(ctx context.Context, sess Session, want string) string {
	if want == "" || want == sess.Effort() {
		return ""
	}
	models, current := sess.Models()
	efforts := modelEfforts(models, current)
	if !hasEffort(efforts, want) {
		return fmt.Sprintf("模型 %s 没有所选的思考强度 %s，沿用当前档位", modelLabel(models, current), effortLabel(efforts, want))
	}
	cctx, cancel := context.WithTimeout(ctx, modelSwitchTimeout)
	defer cancel()
	if err := sess.SetEffort(cctx, want); err != nil {
		return fmt.Sprintf("未能切换到所选思考强度 %s：%s", effortLabel(efforts, want), err.Error())
	}
	return ""
}

// modelEfforts 是模型 id 可选的思考强度；不在清单里时为空。
func modelEfforts(models []Model, id string) []Effort {
	for _, m := range models {
		if m.ID == id {
			return m.Efforts
		}
	}
	return nil
}

func hasEffort(efforts []Effort, id string) bool {
	for _, e := range efforts {
		if e.ID == id {
			return true
		}
	}
	return false
}

// effortLabel 是档位的界面名；不在清单里时按 newEffort 配。
func effortLabel(efforts []Effort, id string) string {
	for _, e := range efforts {
		if e.ID == id {
			return e.Label
		}
	}
	return newEffort(id, "").Label
}

// modelLabel 是模型的界面名；不在清单里时是 id 本身，空 id 是「缺省模型」。
func modelLabel(models []Model, id string) string {
	for _, m := range models {
		if m.ID == id {
			return m.Label
		}
	}
	if id == "" {
		return "缺省模型"
	}
	return id
}

// SetModel 给对话换模型：进程开着就当场让 CLI 切换，之后各轮生效；没开着就只记下，下次拉起后
// 切换。只接受 CLI 最近报过的可选模型；启动中、执行中不换。所选思考强度新模型不支持时一并清空
// （回到新模型的缺省档位）。
func (m *Manager) SetModel(ctx context.Context, row *store.DevChat, id string) error {
	id = strings.TrimSpace(id)
	if row.ArchivedAt != nil {
		return &Error{Code: CodeChatArchived, Msg: "对话已归档，只能查看"}
	}
	if id == "" {
		return &Error{Code: CodeInvalidInput, Msg: "请选择模型"}
	}
	c := m.chat(row.ID)
	c.mu.Lock()
	if c.status != StatusIdle || c.switching {
		c.mu.Unlock()
		return &Error{Code: CodeChatBusy, Msg: "对话正在启动或执行，结束后再换模型"}
	}
	models, sess := c.models, c.sess
	if !hasModel(models, id) {
		c.mu.Unlock()
		if models == nil {
			return &Error{Code: CodeInvalidInput, Msg: "还不知道可选模型：先启动对话"}
		}
		return &Error{Code: CodeInvalidInput, Msg: fmt.Sprintf("模型 %s 不在可选模型里", id)}
	}
	c.switching = true
	c.bumpLocked()
	c.mu.Unlock()

	effort := row.Effort
	if !hasEffort(modelEfforts(models, id), effort) {
		effort = ""
	}
	var err error
	if sess != nil {
		cctx, cancel := context.WithTimeout(ctx, modelSwitchTimeout)
		if err = sess.SetModel(cctx, id); err != nil {
			err = &Error{Code: CodeModelFailed, Msg: err.Error()}
		}
		cancel()
	}
	if err == nil {
		if err = m.o.Store.SetDevChatModel(ctx, row.ID, id, effort); errors.Is(err, store.ErrNotFound) {
			err = &Error{Code: CodeChatNotFound, Msg: "对话不存在"}
		}
	}
	c.mu.Lock()
	c.switching = false
	switch {
	case sess != nil:
		// 成败都按 CLI 的读数：切换失败时 CLI 可能已换了一半。
		_, c.model = sess.Models()
		c.effort = sess.Effort()
	case err == nil:
		c.model = id
		if effort != "" || !hasEffort(modelEfforts(models, id), c.effort) {
			c.effort = effort
		}
	}
	c.bumpLocked()
	c.mu.Unlock()
	if err != nil {
		return err
	}
	body := modelLabel(models, id)
	if row.Effort != "" && effort == "" {
		body += " · " + fmt.Sprintf("新模型没有所选的思考强度 %s，回到缺省档位", effortLabel(modelEfforts(models, row.Model), row.Effort))
	}
	c.event(ctx, store.DevChatEventSession, "model", body, nil)
	if hasInbox(*row) {
		m.wakeAfter(row.ID, 0)
	}
	return nil
}

// SetEffort 给对话换思考强度：进程开着就当场让 CLI 切换，之后各轮生效；没开着就只记下，下次拉起后
// 切换。只接受 CLI 最近报过的、当前模型可选的档位；启动中、执行中不换。
func (m *Manager) SetEffort(ctx context.Context, row *store.DevChat, id string) error {
	id = strings.TrimSpace(id)
	if row.ArchivedAt != nil {
		return &Error{Code: CodeChatArchived, Msg: "对话已归档，只能查看"}
	}
	if id == "" {
		return &Error{Code: CodeInvalidInput, Msg: "请选择思考强度"}
	}
	c := m.chat(row.ID)
	c.mu.Lock()
	if c.status != StatusIdle || c.switching {
		c.mu.Unlock()
		return &Error{Code: CodeChatBusy, Msg: "对话正在启动或执行，结束后再换思考强度"}
	}
	models, model, sess := c.models, c.model, c.sess
	if model == "" {
		model = row.Model
	}
	efforts := modelEfforts(models, model)
	if !hasEffort(efforts, id) {
		c.mu.Unlock()
		switch {
		case models == nil:
			return &Error{Code: CodeInvalidInput, Msg: "还不知道可选的思考强度：先启动对话"}
		case len(efforts) == 0:
			return &Error{Code: CodeInvalidInput, Msg: fmt.Sprintf("模型 %s 没有可选的思考强度", modelLabel(models, model))}
		}
		return &Error{Code: CodeInvalidInput, Msg: fmt.Sprintf("思考强度 %s 不在模型 %s 的可选档位里", id, modelLabel(models, model))}
	}
	c.switching = true
	c.bumpLocked()
	c.mu.Unlock()

	var err error
	if sess != nil {
		cctx, cancel := context.WithTimeout(ctx, modelSwitchTimeout)
		if err = sess.SetEffort(cctx, id); err != nil {
			err = &Error{Code: CodeEffortFailed, Msg: err.Error()}
		}
		cancel()
	}
	if err == nil {
		if err = m.o.Store.SetDevChatEffort(ctx, row.ID, id); errors.Is(err, store.ErrNotFound) {
			err = &Error{Code: CodeChatNotFound, Msg: "对话不存在"}
		}
	}
	c.mu.Lock()
	c.switching = false
	switch {
	case sess != nil:
		c.effort = sess.Effort() // 成败都按 CLI 的读数（CLI 可能采用了别的档位）
	case err == nil:
		c.effort = id
	}
	c.bumpLocked()
	c.mu.Unlock()
	if err != nil {
		return err
	}
	c.event(ctx, store.DevChatEventSession, "effort", effortLabel(efforts, id), nil)
	if hasInbox(*row) {
		m.wakeAfter(row.ID, 0)
	}
	return nil
}

func viaLabel(viaGate bool) string {
	if viaGate {
		return "经 gate"
	}
	return "直接启动"
}

// start 在节点上拉起 CLI 并握手。同一台主机上串行（gate 的操作锁不允许并发准备），撞上锁就重试。
func (m *Manager) start(ctx context.Context, ws store.Workspace, row store.DevChat, tool Tool, resume string) (Session, *remoteProc, error) {
	return m.startWith(ctx, ws, row, tool, resume, false)
}

// Probe 在工作空间目录以 viaGate 方式拉起工具，只为读出可选模型（与终端里 /model 同一份；经 gate 与直接启动的
// 清单不同），读完即关。Codex 不开线程；Grok 的清单随 session/new 才报，节点上会多一个空会话。
func (m *Manager) Probe(ctx context.Context, ws store.Workspace, toolName string, viaGate bool) ([]Model, error) {
	tool, ok := m.Tool(toolName)
	if !ok {
		return nil, &Error{Code: CodeInvalidInput, Msg: fmt.Sprintf("不支持的工具 %q", toolName)}
	}
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed {
		return nil, &Error{Code: CodeUnavailable, Msg: "设备正在关闭"}
	}
	row := store.DevChat{ID: "probe", WorkspaceID: ws.ID, Tool: tool.Name, ViaGate: viaGate, Role: store.DevChatRoleFree}
	sess, proc, err := m.startWith(ctx, ws, row, tool, "", true)
	if err != nil {
		return nil, err
	}
	models, _ := sess.Models()
	_ = sess.Close()
	proc.terminate()
	if models == nil {
		models = []Model{}
	}
	return models, nil
}

// CheckTool 核对节点上登录 shell 的 PATH 里有没有这个工具（经 gate 时看 gate）：派发任务前确认执行配置能拉起。
func (m *Manager) CheckTool(ctx context.Context, hostID int64, toolName string, viaGate bool) error {
	if _, ok := m.Tool(toolName); !ok {
		return &Error{Code: CodeInvalidInput, Msg: fmt.Sprintf("不支持的工具 %q", toolName)}
	}
	prog := toolName
	if viaGate {
		prog = "gate"
	}
	conn, err := m.o.Hosts.Open(ctx, hostID)
	if err != nil {
		return err
	}
	defer conn.Close()
	script := "exec \"${SHELL:-/bin/sh}\" -lic " + shellQuote("command -v "+prog+" >/dev/null 2>&1")
	res, err := conn.Run(ctx, agenthost.RunRequest{Command: "/bin/sh -c " + shellQuote(script), Timeout: time.Minute})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("节点上找不到 %s（登录 shell 的 PATH 里没有）", prog)
	}
	return nil
}

func (m *Manager) startWith(ctx context.Context, ws store.Workspace, row store.DevChat, tool Tool, resume string, probe bool) (Session, *remoteProc, error) {
	m.mu.Lock()
	lock := m.hostLocks[ws.HostID]
	if lock == nil {
		lock = &sync.Mutex{}
		m.hostLocks[ws.HostID] = lock
	}
	m.mu.Unlock()
	lock.Lock()
	defer lock.Unlock()

	dir := ws.Path
	if row.Dir != "" {
		dir = row.Dir
	}
	args := LaunchArgs{Dir: dir, Resume: resume}
	prep := fixedCommand(launchCommand(tool, row.ViaGate, args, nil))
	var rl *RoleLaunch
	if HasRole(row) {
		if m.o.Roles == nil {
			return nil, nil, launchError{errors.New("本进程未接入任务编排")}
		}
		got, err := m.o.Roles.Launch(ctx, ws, row)
		if err != nil {
			return nil, nil, launchError{err}
		}
		rl = &got
		prep = func(conn *agenthost.Conn) (string, *roleRemote, error) {
			return m.prepareRole(ctx, conn, tool, row, args, got)
		}
	}
	started := time.Now()
	for attempt := 0; ; attempt++ {
		proc, err := launch(ctx, m.o.Hosts, ws.HostID, prep)
		if err != nil {
			m.releaseRole(row.ID, rl)
			return nil, nil, launchError{err}
		}
		req := StartRequest{Proc: proc, Dir: dir, Resume: resume, ViaGate: row.ViaGate, Version: m.o.Version, Probe: probe, Log: m.log.With("chat_id", row.ID)}
		if proc.role != nil {
			req.Role = &proc.role.args
		}
		hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
		sess, err := tool.Start(hctx, req)
		cancel()
		if err == nil {
			m.log.Info("对话的 CLI 已启动", "chat_id", row.ID, "tool", tool.Name, "via_gate", row.ViaGate, "resume", resume != "",
				"role", row.Role, "duration_ms", time.Since(started).Milliseconds())
			return sess, proc, nil
		}
		launchErr := proc.launchFailure()
		if launchErr != nil {
			err = launchErr
		}
		tail := proc.StderrTail()
		proc.kill()
		if row.ViaGate && gateBusy(tail) && attempt < gateBusyRetries && ctx.Err() == nil {
			select {
			case <-time.After(gateBusyDelay):
				continue
			case <-ctx.Done():
			}
		}
		m.log.Warn("对话的 CLI 启动失败", "chat_id", row.ID, "tool", tool.Name, "via_gate", row.ViaGate)
		m.releaseRole(row.ID, rl)
		if launchErr != nil {
			return nil, nil, launchError{err}
		}
		return nil, nil, err
	}
}

// launchError 是 CLI 还没开始握手就失败了（连不上节点、准备失败、目录不在、程序找不到、配置缺失）：
// 换成新会话也没用，不改开新会话。
type launchError struct{ err error }

func (e launchError) Error() string { return e.err.Error() }
func (e launchError) Unwrap() error { return e.err }

func isLaunchError(err error) bool {
	var le launchError
	return errors.As(err, &le)
}

// releaseRole 让编排内核作废这一段会话的令牌（拉起失败或进程关掉后）。
func (m *Manager) releaseRole(chatID string, rl *RoleLaunch) {
	if rl != nil && m.o.Roles != nil {
		m.o.Roles.Released(chatID, rl.Token)
	}
}

// closeEngine 关掉 CLI 进程（会话留在节点上）。
func (c *chat) closeEngine(reason string) {
	c.mu.Lock()
	sess, proc := c.sess, c.proc
	c.sess, c.proc = nil, nil
	c.stopIdleLocked()
	if sess != nil {
		c.bumpLocked()
	}
	c.mu.Unlock()
	if sess == nil {
		return
	}
	_ = sess.Close()
	if proc != nil {
		proc.terminate()
		if proc.role != nil {
			c.m.releaseRole(c.id, &RoleLaunch{Token: proc.role.args.MCPToken})
		}
	}
	c.event(context.Background(), store.DevChatEventSession, "closed", reason, nil)
}

// Interrupt 中止正在执行的一轮（启动中的直接取消）。
func (m *Manager) Interrupt(ctx context.Context, chatID string) error {
	c := m.chat(chatID)
	c.mu.Lock()
	status, sess, cancel := c.status, c.sess, c.cancel
	c.mu.Unlock()
	switch {
	case status == StatusStarting && cancel != nil:
		cancel()
		return nil
	case status == StatusRunning && sess != nil:
		return sess.Interrupt(ctx)
	}
	return nil
}

// Stop 关掉对话的 CLI 进程（正在执行的一轮先中止）。
func (m *Manager) Stop(ctx context.Context, chatID string) {
	m.stop(ctx, chatID, "已手动关闭（会话保存在节点上，下一条指令自动续接）")
}

// stop 是 Stop 的实现；reason 落进时间线的关闭事件。
func (m *Manager) stop(ctx context.Context, chatID, reason string) {
	c := m.chat(chatID)
	c.mu.Lock()
	cancel := c.cancel
	c.mu.Unlock()
	if cancel != nil {
		_ = m.Interrupt(ctx, chatID)
		cancel()
	}
	c.closeEngine(reason)
}

// StopFor 关掉对话的 CLI 进程（正在执行的一轮先中止），reason 落进时间线（编排内核换配置、任务收尾时用）。
func (m *Manager) StopFor(ctx context.Context, chatID, reason string) { m.stop(ctx, chatID, reason) }

// Reopen 重开会话：关掉进程、清空原生会话 id（下一条指令开新会话），时间线保留。
func (m *Manager) Reopen(ctx context.Context, row *store.DevChat) error {
	c := m.chat(row.ID)
	c.mu.Lock()
	busy := c.status != StatusIdle || c.switching
	c.mu.Unlock()
	if busy {
		return &Error{Code: CodeChatBusy, Msg: "对话正在启动或执行，结束后再重开"}
	}
	m.stop(ctx, row.ID, "重开会话，已关闭进程")
	if err := m.o.Store.ClearDevChatSession(ctx, row.ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return &Error{Code: CodeChatNotFound, Msg: "对话不存在"}
		}
		return err
	}
	c.event(ctx, store.DevChatEventSession, "reopened", "下一条指令开新会话（事实以需求池与任务表为准）", nil)
	return nil
}

// Busy 报告对话此刻是否在启动、执行或切换模型。
func (m *Manager) Busy(chatID string) bool {
	c := m.chat(chatID)
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status != StatusIdle || c.switching
}

// Forget 关掉进程并丢掉运行态（对话删除后）。
func (m *Manager) Forget(ctx context.Context, chatID string) {
	m.Stop(ctx, chatID)
	c := m.chat(chatID)
	c.mu.Lock()
	if c.wake != nil {
		c.wake.Stop()
		c.wake = nil
	}
	c.mu.Unlock()
	m.mu.Lock()
	delete(m.chats, chatID)
	m.mu.Unlock()
}

// Shutdown 关掉全部 CLI 进程（固件停机：CLI 挂在固件的 SSH 连接上，留不下来）。
func (m *Manager) Shutdown(ctx context.Context) {
	m.mu.Lock()
	m.closed = true
	ids := make([]string, 0, len(m.chats))
	for id := range m.chats {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			m.stop(ctx, id, "固件重启，已关闭（会话保存在节点上，下一条指令自动续接）")
		}(id)
	}
	wg.Wait()
}

// event 落一条事件并唤醒陪等者。落库失败只记日志（时间线是显示缓存）。
func (c *chat) event(ctx context.Context, kind, title, body string, meta map[string]any) {
	ev := store.DevChatEvent{ChatID: c.id, Kind: kind, Title: title, Body: body}
	if len(meta) > 0 {
		b, _ := json.Marshal(meta)
		ev.Meta = string(b)
	}
	if _, err := c.m.o.Store.AppendDevChatEvent(ctx, ev); err != nil && !errors.Is(err, store.ErrNotFound) {
		c.m.log.Warn("落事件失败", "chat_id", c.id, "kind", kind, "error", err.Error())
	}
	c.bump()
}

// runSink 把驱动报来的事实落成事件。
type runSink struct {
	c                 *chat
	root              string
	usageIn, usageOut int64
	// last 是这一轮最后一段助手正文。
	last string
}

func (k *runSink) Delta(text string) {
	k.c.mu.Lock()
	k.c.partial += text
	k.c.bumpLocked()
	k.c.mu.Unlock()
}

// flush 清掉「正在输出」的正文（一段正文写完或一轮结束时）。
func (k *runSink) flush() {
	k.c.mu.Lock()
	if k.c.partial != "" {
		k.c.partial = ""
		k.c.bumpLocked()
	}
	k.c.mu.Unlock()
}

func (k *runSink) Message(text string) {
	k.flush()
	if strings.TrimSpace(text) != "" {
		k.last = text
		k.c.event(context.Background(), store.DevChatEventAssistant, "", text, nil)
	}
}

func (k *runSink) Reasoning(text string) {
	if strings.TrimSpace(text) != "" {
		k.c.event(context.Background(), store.DevChatEventReasoning, "", text, nil)
	}
}

func (k *runSink) Command(command, output string, exitCode *int, dur time.Duration) {
	meta := map[string]any{"duration_ms": dur.Milliseconds()}
	if exitCode != nil {
		meta["exit_code"] = *exitCode
	}
	if len(output) > commandBodyLimit {
		cut := len(output) - commandBodyLimit
		for cut < len(output) && !utf8.RuneStart(output[cut]) {
			cut++
		}
		output = output[cut:]
		meta["truncated"] = true
	}
	k.c.event(context.Background(), store.DevChatEventCommand, command, output, meta)
}

func (k *runSink) FileChange(path, action string) {
	k.c.event(context.Background(), store.DevChatEventFile, relative(k.root, path), "", map[string]any{"action": action})
}

func (k *runSink) ToolUse(name, target string) {
	k.c.event(context.Background(), store.DevChatEventTool, name, relative(k.root, target), nil)
}

func (k *runSink) Usage(input, output int64) { k.usageIn, k.usageOut = input, output }

// relative 把工作空间以内的绝对路径换成相对路径；其余原样。
func relative(root, path string) string {
	prefix := strings.TrimSuffix(root, "/") + "/"
	if rest, ok := strings.CutPrefix(path, prefix); ok && rest != "" {
		return rest
	}
	return path
}
