// Package devtask 是项目工作空间（kind = project）之上的任务编排内核（docs/firmware/devtask.md）：
// 一个工作空间里有主对话（收用户消息、维护需求池、写任务书）、编排对话（派任务、看验证结果作决定）、
// 若干执行对话（在任务自己的 worktree 里干活、交报告）与一段段审查对话（对照任务书审 diff），四类都是
// internal/devchat 的会话（带角色），在工作空间所在的工作节点上以终端同一种方式拉起。
//
// 内核不是对话：它是任务表与状态机的唯一写入者，机械步骤（建分支与 worktree、准备命令、拉起执行对话、
// 跑检查、起审查对话、提交、合入、推送、收尾、重启恢复、通知）全由它执行。编排对话的每个决定都是对
// 内核的一次 MCP 工具调用（mcp.go），内核按状态机校验，非法调用答错误。不变量由内核保证：并发上限、
// 检查不过不能通过、返修轮次上限、推送策略、执行配置须可用。
//
// 主对话与编排对话不直接对话：任务事件经内核进对方的收件箱（devchat 的收件箱），澄清走任务上的注记。
//
// 每个工作空间的状态转移串行（space.mu）；慢的步骤（SSH 上的 Git 与命令）在后台 worker 里跑，跑完再
// 加锁核对状态落结果。合入按工作空间串行。
//
// §15.1：日志只记空间 / 任务 / 对话 id、状态与时长；任务书、报告、审查结论、检查输出、反馈是产品数据，
// 进库不进日志。
package devtask

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/agenthost"
	"github.com/llm-net/llm-gate/firmware/internal/devchat"
	"github.com/llm-net/llm-gate/firmware/internal/store"
)

const (
	// WaitFor 是一次陪等的上限。
	WaitFor = 25 * time.Second
	// maxReviewers 是一个工作空间里同时跑的审查对话上限（不计入 max_running）。
	maxReviewers = 2
	// actionTimeout 是一次后台步骤（建 worktree、跑检查、合入）连同 SSH 的整体上限之外的余量。
	actionTimeout = 3 * time.Hour
)

// launchRetryDelays 是执行对话拉不起来（节点不可达等）时的退避；用完投 task_failed。变量只为测试调短。
var launchRetryDelays = []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 15 * time.Minute}

// 事件的 actor。
const (
	ActorMain         = store.DevTaskRoleMain
	ActorOrchestrator = store.DevTaskRoleOrchestrator
	ActorExecutor     = store.DevTaskRoleExecutor
	ActorReviewer     = store.DevTaskRoleReviewer
	ActorUser         = "user"
	ActorKernel       = "kernel"
)

// 决策包（投进编排对话收件箱的 decision 项，也是 deciding 状态的 decision 字段）。
const (
	DecisionReady       = "task_ready"
	DecisionVerified    = "task_verified"
	DecisionFailed      = "task_failed"
	DecisionConflict    = "merge_conflict"
	DecisionPushFailed  = "push_failed"
	DecisionNote        = "task_note"
	DecisionReturned    = "takeover_returned"
	noticeApproval      = "approval"
	noticeBlocked       = "task_blocked"
	noticeClarification = "clarification"
)

// 错误码（管理面按它映射 HTTP 状态；MCP 工具把 Msg 原样交给模型）。
const (
	CodeInvalid     = "invalid_input"
	CodeNotFound    = "task_not_found"
	CodeState       = "invalid_transition"
	CodeNotReady    = "devtask_not_ready"
	CodeUnavailable = "devtask_unavailable"
	CodeConflict    = "conflict"
)

// Error 是可展示的业务错误。
type Error struct {
	Code string
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

func invalid(format string, args ...any) error {
	return &Error{Code: CodeInvalid, Msg: fmt.Sprintf(format, args...)}
}

func badState(format string, args ...any) error {
	return &Error{Code: CodeState, Msg: fmt.Sprintf(format, args...)}
}

// Opener 打开到工作节点的 SSH 连接（agenthost.Manager 满足）。
type Opener interface {
	Open(ctx context.Context, id int64) (*agenthost.Conn, error)
}

// Options 装配内核。
type Options struct {
	Store *store.Store
	Chats *devchat.Manager
	Hosts Opener
	// Logger 为 nil 取 slog.Default。
	Logger *slog.Logger
}

// Kernel 是任务编排内核。
type Kernel struct {
	st    *store.Store
	chats *devchat.Manager
	hosts Opener
	log   *slog.Logger

	bg   context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup

	mu     sync.Mutex
	spaces map[string]*space
	tokens map[string]*mcpSession
	// detached 是正在删除的工作空间：它的对话回调一律不理、不再签令牌（删之前先摘下，免得关进程时触发续接）。
	detached map[string]bool
	closed   bool
}

// space 是一个工作空间的运行态。
type space struct {
	id string
	// mu 串行化这个空间的状态转移；merge 串行化合入。
	mu    sync.Mutex
	merge sync.Mutex

	// rev / notify 归 Kernel.mu。
	rev    int64
	notify chan struct{}

	// 以下归 mu。
	workers   map[string]bool         // 「任务 id/步骤」→ 正在跑
	exec      map[string]*execState   // 执行对话这一段的簿记
	review    map[string]*reviewState // 审查对话这一段的簿记
	reviewers int                     // 正在跑的审查对话
	reviewQ   []pendingReview         // 等空位的审查
}

// execState 是执行对话当前这一段（一次派发 / 一轮返修）的簿记，只在内存里：重启后从头算。
type execState struct {
	askedReport bool // 已追问过一次「请用 task_report 交报告」
	continued   bool // 已自动续接过一次「继续」
	launchFails int  // 连续拉不起来的次数
}

// reviewState 是审查对话这一段的簿记。
type reviewState struct {
	asked bool // 已追问过一次「请用 review_verdict 给出结论」
}

// pendingReview 是等审查空位的一次验证。
type pendingReview struct {
	taskID string
	round  int
	brief  string
}

// New 装配内核并把自己接到对话管理器上（带角色的对话的回调）。
func New(o Options) *Kernel {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	bg, stop := context.WithCancel(context.Background())
	k := &Kernel{st: o.Store, chats: o.Chats, hosts: o.Hosts, log: o.Logger.With("srv", "devtask"), bg: bg, stop: stop,
		spaces: map[string]*space{}, tokens: map[string]*mcpSession{}, detached: map[string]bool{}}
	if o.Chats != nil {
		o.Chats.SetRoles(k)
	}
	return k
}

func (k *Kernel) space(wsID string) *space {
	k.mu.Lock()
	defer k.mu.Unlock()
	sp := k.spaces[wsID]
	if sp == nil {
		sp = &space{id: wsID, notify: make(chan struct{}), workers: map[string]bool{}, exec: map[string]*execState{}, review: map[string]*reviewState{}}
		k.spaces[wsID] = sp
	}
	return sp
}

// lock 取空间并加锁；调用方 defer sp.mu.Unlock()。
func (k *Kernel) lock(wsID string) *space {
	sp := k.space(wsID)
	sp.mu.Lock()
	return sp
}

// bump 让这个空间的陪等者醒来（任务、需求池、收件箱有变化）。
func (k *Kernel) bump(wsID string) {
	sp := k.space(wsID)
	k.mu.Lock()
	sp.rev++
	close(sp.notify)
	sp.notify = make(chan struct{})
	k.mu.Unlock()
}

// Revision 是空间此刻的 revision（任务、需求池、收件箱合一）。
func (k *Kernel) Revision(wsID string) int64 {
	sp := k.space(wsID)
	k.mu.Lock()
	defer k.mu.Unlock()
	return sp.rev
}

// Wait 陪等空间的 revision 变化（或到 WaitFor），返回新的 revision。
func (k *Kernel) Wait(ctx context.Context, wsID string, revision int64) int64 {
	sp := k.space(wsID)
	deadline := time.NewTimer(WaitFor)
	defer deadline.Stop()
	for {
		k.mu.Lock()
		rev, notify := sp.rev, sp.notify
		k.mu.Unlock()
		if rev != revision {
			return rev
		}
		select {
		case <-ctx.Done():
			return rev
		case <-deadline.C:
			return rev
		case <-notify:
			// 一次动作往往连着改几处：攒一下再回。
			select {
			case <-ctx.Done():
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
}

// inactive 报告内核已停或这个工作空间正在删除：对话回调一律不理（停机、删空间时关进程引起的中止不是任务失败，
// 任务留在原状态等重启恢复）。
func (k *Kernel) inactive(wsID string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.closed || k.detached[wsID]
}

// Detach 在删工作空间、关它的对话进程之前调用：之后它的对话回调不理、不再签令牌。
func (k *Kernel) Detach(wsID string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.detached[wsID] = true
	for tok, s := range k.tokens {
		if s.wsID == wsID {
			delete(k.tokens, tok)
		}
	}
}

// Shutdown 停后台步骤（在对话管理器关进程之前调用）；之后对话的回调一律不理。
func (k *Kernel) Shutdown() {
	k.mu.Lock()
	k.closed = true
	k.mu.Unlock()
	k.stop()
	done := make(chan struct{})
	go func() {
		k.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
	}
}

// spawn 起一个后台步骤（同一个任务的同一种步骤同时只有一个）；步骤里自己加锁核对状态。调用方持 sp.mu。
func (k *Kernel) spawn(sp *space, taskID, kind string, fn func(ctx context.Context)) {
	key := taskID + "/" + kind
	if sp.workers[key] {
		return
	}
	k.mu.Lock()
	closed := k.closed
	k.mu.Unlock()
	if closed {
		return
	}
	sp.workers[key] = true
	k.wg.Add(1)
	go func() {
		defer k.wg.Done()
		ctx, cancel := context.WithTimeout(k.bg, actionTimeout)
		defer cancel()
		started := time.Now()
		fn(ctx)
		sp.mu.Lock()
		delete(sp.workers, key)
		sp.mu.Unlock()
		k.log.Info("任务步骤结束", "workspace_id", sp.id, "task_id", taskID, "step", kind, "duration_ms", time.Since(started).Milliseconds())
	}()
}

// after 在 d 之后执行 fn（不持锁）；设备关闭后不再执行。
func (k *Kernel) after(d time.Duration, fn func()) {
	time.AfterFunc(d, func() {
		k.mu.Lock()
		closed := k.closed
		k.mu.Unlock()
		if !closed {
			fn()
		}
	})
}

// workspace 取工作空间行，只认节点上的项目工作空间（开发工作空间没有任务编排）。
func (k *Kernel) workspace(ctx context.Context, wsID string) (*store.Workspace, error) {
	ws, err := k.st.GetWorkspace(ctx, wsID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, &Error{Code: CodeNotFound, Msg: "工作空间不存在"}
	}
	if err != nil {
		return nil, err
	}
	if !ws.IsProject() || !ws.OnHost() {
		return nil, invalid("任务编排只在项目工作空间里")
	}
	return ws, nil
}

// task 按 id 取任务并核对属于这个空间。
func (k *Kernel) task(ctx context.Context, wsID, id string) (*store.DevTask, error) {
	t, err := k.st.GetDevTask(ctx, id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && t.WorkspaceID != wsID) {
		return nil, &Error{Code: CodeNotFound, Msg: "任务不存在"}
	}
	return t, err
}

// taskBySeq 按空间内序号取任务。
func (k *Kernel) taskBySeq(ctx context.Context, wsID string, seq int64) (*store.DevTask, error) {
	t, err := k.st.GetDevTaskBySeq(ctx, wsID, seq)
	if errors.Is(err, store.ErrNotFound) {
		return nil, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("没有任务 #%d", seq)}
	}
	return t, err
}

// save 写回任务并唤醒陪等者。调用方持 sp.mu。
func (k *Kernel) save(ctx context.Context, t *store.DevTask) error {
	if err := k.st.SaveDevTask(context.WithoutCancel(ctx), t); err != nil {
		return err
	}
	k.bump(t.WorkspaceID)
	return nil
}

// event 落一条任务事件（失败只记日志：时间线是展示）。
func (k *Kernel) event(ctx context.Context, t *store.DevTask, kind, actor, body string, meta map[string]any) {
	ev := store.DevTaskEvent{TaskID: t.ID, Kind: kind, Actor: actor, Body: body}
	if len(meta) > 0 {
		b, _ := json.Marshal(meta)
		ev.Meta = string(b)
	}
	if _, err := k.st.AppendDevTaskEvent(context.WithoutCancel(ctx), ev); err != nil && !errors.Is(err, store.ErrNotFound) {
		k.log.Warn("落任务事件失败", "task_id", t.ID, "kind", kind, "error", err.Error())
	}
	k.bump(t.WorkspaceID)
}

// inform 往主对话或编排对话的收件箱投一项（没有这个对话时略过：对话建起来时 resync 补投决策包）。
func (k *Kernel) inform(ctx context.Context, wsID, role, category, kind string, t *store.DevTask, body string) {
	row, err := k.st.GetDevChatByRole(context.WithoutCancel(ctx), wsID, role)
	if err != nil {
		return
	}
	in := devchat.InboxInput{Source: store.InboxSourceSystem, Category: category, Kind: kind, Body: body}
	if t != nil {
		in.TaskID = t.ID
		in.Meta = map[string]any{"task_seq": t.Seq}
	}
	if _, err := k.chats.Enqueue(context.WithoutCancel(ctx), row, in); err != nil {
		k.log.Warn("投收件箱失败", "workspace_id", wsID, "role", role, "kind", kind, "error", err.Error())
	}
}

// label 是任务在消息里的称呼：#seq「标题」。
func label(t *store.DevTask) string { return fmt.Sprintf("#%d「%s」", t.Seq, t.Title) }

// ---- 设置与配置 ----

// Settings 取工作空间的编排设置。
func (k *Kernel) Settings(ctx context.Context, wsID string) (store.DevTaskSettings, error) {
	return k.st.GetDevTaskSettings(ctx, wsID)
}

// SaveSettings 写编排设置；并发上限调大时立刻补派排队的任务。
func (k *Kernel) SaveSettings(ctx context.Context, ws *store.Workspace, st store.DevTaskSettings) error {
	st.WorkspaceID = ws.ID
	st.PrepareCmd, st.CheckCmd = strings.TrimSpace(st.PrepareCmd), strings.TrimSpace(st.CheckCmd)
	if err := k.st.PutDevTaskSettings(ctx, st); err != nil {
		if errors.Is(err, store.ErrInvalidDevTask) {
			return &Error{Code: CodeInvalid, Msg: strings.TrimPrefix(err.Error(), store.ErrInvalidDevTask.Error()+"：")}
		}
		return err
	}
	sp := k.lock(ws.ID)
	defer sp.mu.Unlock()
	k.bump(ws.ID)
	k.promote(ctx, sp, ws)
	return nil
}

// Profiles 列工作空间的全部配置。
func (k *Kernel) Profiles(ctx context.Context, wsID string) ([]store.DevTaskProfile, error) {
	return k.st.ListDevTaskProfiles(ctx, wsID)
}

// validateProfile 核对配置：工具认得、模型与档位形态。
func (k *Kernel) validateProfile(p store.DevTaskProfile) error {
	if _, ok := k.chats.Tool(p.Tool); !ok {
		return invalid("不支持的工具 %q", p.Tool)
	}
	if err := p.Validate(); err != nil {
		return &Error{Code: CodeInvalid, Msg: strings.TrimPrefix(err.Error(), store.ErrInvalidDevTask.Error()+"：")}
	}
	return nil
}

// CreateProfile 新建一份配置；主对话 / 编排对话的配置建好即建（或更新）对应的对话。
func (k *Kernel) CreateProfile(ctx context.Context, ws *store.Workspace, p store.DevTaskProfile) (*store.DevTaskProfile, error) {
	p.WorkspaceID = ws.ID
	if err := k.validateProfile(p); err != nil {
		return nil, err
	}
	saved, err := k.st.CreateDevTaskProfile(ctx, p)
	if errors.Is(err, store.ErrConflict) {
		return nil, &Error{Code: CodeConflict, Msg: "这个角色已有配置（主对话、编排对话、审查各一份）"}
	}
	if err != nil {
		return nil, err
	}
	k.bump(ws.ID)
	if err := k.syncRoleChats(ctx, ws); err != nil {
		k.log.Warn("同步角色对话失败", "workspace_id", ws.ID, "error", err.Error())
	}
	return saved, nil
}

// UpdateProfile 改一份配置。主对话 / 编排对话的配置改了工具或启动方式时原生会话接不上：关旧进程、清空会话 id，
// 下一轮新开；只改模型 / 档位时当场切换（进程开着）或记下。
func (k *Kernel) UpdateProfile(ctx context.Context, ws *store.Workspace, p store.DevTaskProfile) (*store.DevTaskProfile, error) {
	old, err := k.st.GetDevTaskProfile(ctx, p.ID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && old.WorkspaceID != ws.ID) {
		return nil, &Error{Code: CodeNotFound, Msg: "配置不存在"}
	}
	if err != nil {
		return nil, err
	}
	p.WorkspaceID, p.Role = ws.ID, old.Role
	if err := k.validateProfile(p); err != nil {
		return nil, err
	}
	saved, err := k.st.UpdateDevTaskProfile(ctx, p)
	if err != nil {
		return nil, err
	}
	k.bump(ws.ID)
	if err := k.syncRoleChats(ctx, ws); err != nil {
		k.log.Warn("同步角色对话失败", "workspace_id", ws.ID, "error", err.Error())
	}
	return saved, nil
}

// DeleteProfile 删一份配置。主对话 / 编排对话本身留着（不能删），缺配置时拉不起来、面板给引导。
func (k *Kernel) DeleteProfile(ctx context.Context, ws *store.Workspace, id string) error {
	old, err := k.st.GetDevTaskProfile(ctx, id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && old.WorkspaceID != ws.ID) {
		return &Error{Code: CodeNotFound, Msg: "配置不存在"}
	}
	if err != nil {
		return err
	}
	if err := k.st.DeleteDevTaskProfile(ctx, id); err != nil {
		return err
	}
	k.bump(ws.ID)
	return nil
}

// ProbeModels 按工具与启动方式在工作空间目录拉一次 CLI 读出可选模型（与 devchat 同一来源）。
func (k *Kernel) ProbeModels(ctx context.Context, ws *store.Workspace, tool string, viaGate bool) ([]devchat.Model, error) {
	return k.chats.Probe(ctx, *ws, tool, viaGate)
}

// roleProfile 取主对话 / 编排对话 / 审查的配置；没有 nil。
func roleProfile(profiles []store.DevTaskProfile, role string) *store.DevTaskProfile {
	for i := range profiles {
		if profiles[i].Role == role {
			return &profiles[i]
		}
	}
	return nil
}

// EnsureRoleChats 按配置建（或更新）主对话与编排对话（每空间恒一个、常驻、不能归档）。
func (k *Kernel) EnsureRoleChats(ctx context.Context, ws *store.Workspace) error {
	return k.syncRoleChats(ctx, ws)
}

// syncRoleChats 让主对话与编排对话跟上配置：没有就建（并补投待处理的决策包），工具或启动方式变了就关进程、
// 清会话，模型或档位变了就切换。
func (k *Kernel) syncRoleChats(ctx context.Context, ws *store.Workspace) error {
	profiles, err := k.st.ListDevTaskProfiles(ctx, ws.ID)
	if err != nil {
		return err
	}
	for _, role := range []string{store.DevChatRoleMain, store.DevChatRoleOrchestrator} {
		p := roleProfile(profiles, role)
		if p == nil {
			continue
		}
		row, err := k.st.GetDevChatByRole(ctx, ws.ID, role)
		if errors.Is(err, store.ErrNotFound) {
			title := "主对话"
			if role == store.DevChatRoleOrchestrator {
				title = "编排"
			}
			row, err = k.st.CreateDevChatWith(ctx, store.NewDevChat{WorkspaceID: ws.ID, Tool: p.Tool, ViaGate: p.ViaGate, Role: role,
				ProfileID: p.ID, Title: title, Model: p.Model, Effort: p.Effort})
			if errors.Is(err, store.ErrConflict) {
				continue // 并发建过了
			}
			if err != nil {
				return err
			}
			if role == store.DevChatRoleOrchestrator {
				k.resyncDecisions(ctx, ws)
			}
			k.bump(ws.ID)
			continue
		}
		if err != nil {
			return err
		}
		switch {
		case row.Tool != p.Tool || row.ViaGate != p.ViaGate:
			k.chats.StopFor(ctx, row.ID, "配置换了工具或启动方式，原会话接不上：已关闭进程，下一轮开新会话")
			if err := k.st.SetDevChatLaunch(ctx, row.ID, p.Tool, p.ViaGate, p.ID, p.Model, p.Effort); err != nil {
				return err
			}
			k.bump(ws.ID)
		case row.ProfileID != p.ID || row.Model != p.Model || row.Effort != p.Effort:
			k.switchModel(ctx, row, p)
		}
	}
	return nil
}

// switchModel 把主 / 编排对话的模型与档位换成配置里的：进程开着就当场切（对话忙、CLI 还没报过清单或拒绝时
// 只记下，下次拉起后生效）；原生会话照旧。
func (k *Kernel) switchModel(ctx context.Context, row *store.DevChat, p *store.DevTaskProfile) {
	if p.Model != row.Model {
		if p.Model == "" || k.chats.SetModel(ctx, row, p.Model) != nil {
			_ = k.st.SetDevChatModel(ctx, row.ID, p.Model, p.Effort)
		}
		if fresh, err := k.st.GetDevChat(ctx, row.ID); err == nil {
			row = fresh
		}
	}
	if p.Effort != row.Effort {
		if p.Effort == "" || k.chats.SetEffort(ctx, row, p.Effort) != nil {
			_ = k.st.SetDevChatEffort(ctx, row.ID, p.Effort)
		}
	}
	_ = k.st.SetDevChatProfile(ctx, row.ID, p.ID)
	k.bump(row.WorkspaceID)
}

// resyncDecisions 在编排对话建起来时补投待处理的决策包（它不在时投不进去）。
func (k *Kernel) resyncDecisions(ctx context.Context, ws *store.Workspace) {
	tasks, err := k.st.ListDevTasks(ctx, ws.ID)
	if err != nil {
		return
	}
	for i := range tasks {
		t := &tasks[i]
		switch t.Status {
		case store.DevTaskReady:
			k.inform(ctx, ws.ID, ActorOrchestrator, store.InboxDecision, DecisionReady, t, readyBody(t))
		case store.DevTaskDeciding:
			k.inform(ctx, ws.ID, ActorOrchestrator, store.InboxDecision, t.Decision, t, fmt.Sprintf("%s 等你决定（%s）：先 task_get 看详情。", label(t), t.Decision))
		}
	}
}

// Readiness 是任务编排能不能跑起来的读数（面板据此给引导）。
type Readiness struct {
	MainChatID         string   `json:"main_chat_id"`
	OrchestratorChatID string   `json:"orchestrator_chat_id"`
	Missing            []string `json:"missing" i18n:"text"`
}

// Ready 核对配置是否齐全（缺主对话 / 编排对话 / 执行配置时给出缺什么），顺手建好角色对话。
func (k *Kernel) Ready(ctx context.Context, ws *store.Workspace) (Readiness, error) {
	if err := k.syncRoleChats(ctx, ws); err != nil {
		return Readiness{}, err
	}
	profiles, err := k.st.ListDevTaskProfiles(ctx, ws.ID)
	if err != nil {
		return Readiness{}, err
	}
	r := Readiness{Missing: []string{}}
	if roleProfile(profiles, store.DevTaskRoleMain) == nil {
		r.Missing = append(r.Missing, "主对话配置")
	}
	if roleProfile(profiles, store.DevTaskRoleOrchestrator) == nil {
		r.Missing = append(r.Missing, "编排对话配置")
	}
	hasExec := false
	for _, p := range profiles {
		if p.Role == store.DevTaskRoleExecutor && p.Enabled {
			hasExec = true
		}
	}
	if !hasExec {
		r.Missing = append(r.Missing, "启用的执行配置")
	}
	if row, err := k.st.GetDevChatByRole(ctx, ws.ID, store.DevChatRoleMain); err == nil {
		r.MainChatID = row.ID
	}
	if row, err := k.st.GetDevChatByRole(ctx, ws.ID, store.DevChatRoleOrchestrator); err == nil {
		r.OrchestratorChatID = row.ID
	}
	return r, nil
}

// ---- 读数 ----

// Tasks 列工作空间的全部任务。
func (k *Kernel) Tasks(ctx context.Context, wsID string) ([]store.DevTask, error) {
	return k.st.ListDevTasks(ctx, wsID)
}

// Task 取一个任务与它的事件。
func (k *Kernel) Task(ctx context.Context, wsID, id string) (*store.DevTask, []store.DevTaskEvent, error) {
	t, err := k.task(ctx, wsID, id)
	if err != nil {
		return nil, nil, err
	}
	evs, err := k.st.ListDevTaskEvents(ctx, t.ID)
	return t, evs, err
}

// Backlog 列需求池（含已关闭的）。
func (k *Kernel) Backlog(ctx context.Context, wsID string) ([]store.DevTaskBacklog, error) {
	return k.st.ListDevTaskBacklog(ctx, wsID, true)
}

// ---- 删工作空间与重启恢复 ----

// ForgetWorkspace 在删工作空间前调用：停后台步骤的后续、尽力收节点上的 worktree 与任务分支（对话进程由调用方
// 按 devchat 收，行随级联删除）。
func (k *Kernel) ForgetWorkspace(ctx context.Context, ws *store.Workspace) {
	tasks, err := k.st.ListDevTasks(ctx, ws.ID)
	if err == nil && len(tasks) > 0 {
		if err := k.removeAllWorktrees(ctx, *ws, tasks); err != nil {
			k.log.Warn("收工作空间的 worktree 失败", "workspace_id", ws.ID, "error", err.Error())
		}
	}
	k.mu.Lock()
	delete(k.spaces, ws.ID)
	for tok, s := range k.tokens {
		if s.wsID == ws.ID {
			delete(k.tokens, tok)
		}
	}
	k.mu.Unlock()
}

// Recover 在固件启动后按库恢复（设备重启时 CLI 进程随 SSH 连接消失）：running / fixing 的任务续接执行对话并
// 投「继续」；verifying 重跑；committing / merging 幂等续做；queued 补派；deciding 与 approving 原地等
// （收件箱是持久的）；主对话与编排对话有待处理项就唤醒。
func (k *Kernel) Recover(ctx context.Context) {
	tasks, err := k.st.ListOpenDevTasks(ctx)
	if err != nil {
		k.log.Warn("读未完成的任务失败", "error", err.Error())
		return
	}
	byWS := map[string][]store.DevTask{}
	for _, t := range tasks {
		byWS[t.WorkspaceID] = append(byWS[t.WorkspaceID], t)
	}
	wsIDs := make([]string, 0, len(byWS))
	for id := range byWS {
		wsIDs = append(wsIDs, id)
	}
	sort.Strings(wsIDs)
	for _, wsID := range wsIDs {
		ws, err := k.workspace(ctx, wsID)
		if err != nil {
			continue
		}
		sp := k.lock(wsID)
		for i := range byWS[wsID] {
			t := byWS[wsID][i]
			switch t.Status {
			case store.DevTaskRunning, store.DevTaskFixing:
				if t.ExecutorChatID == "" || t.Feedback != "" {
					// 还没拉起执行对话，或返修反馈还没投出去：从头走一遍（worktree 已在就沿用）。
					k.spawn(sp, t.ID, "start", func(ctx context.Context) { k.startWorker(ctx, ws, t.ID) })
				} else {
					sp.exec[t.ID] = &execState{}
					k.drive(ctx, ws, &t, "设备重启过，执行对话的进程已结束。继续，先用 task_get 看任务书与进度。")
					k.event(ctx, &t, "resumed", ActorKernel, "设备重启后续接执行对话", nil)
				}
			case store.DevTaskVerifying:
				k.spawn(sp, t.ID, "verify", func(ctx context.Context) { k.verifyWorker(ctx, ws, t.ID) })
			case store.DevTaskCommitting:
				k.spawn(sp, t.ID, "commit", func(ctx context.Context) { k.commitWorker(ctx, ws, t.ID) })
			case store.DevTaskMerging:
				k.spawn(sp, t.ID, "merge", func(ctx context.Context) { k.mergeWorker(ctx, ws, t.ID) })
			}
		}
		k.promote(ctx, sp, ws)
		sp.mu.Unlock()
	}
	k.WakeRoleChats(ctx)
}

// WakeRoleChats 让全部主对话与编排对话看一眼收件箱（重启后）。
func (k *Kernel) WakeRoleChats(ctx context.Context) {
	all, err := k.st.ListWorkspaces(ctx)
	if err != nil {
		return
	}
	for _, ws := range all {
		if !ws.IsProject() {
			continue
		}
		for _, role := range []string{store.DevChatRoleMain, store.DevChatRoleOrchestrator} {
			if row, err := k.st.GetDevChatByRole(ctx, ws.ID, role); err == nil {
				k.chats.Wake(row.ID)
			}
		}
	}
}
