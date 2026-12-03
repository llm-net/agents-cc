package devtask

// 任务与状态机（docs/firmware/devtask.md#任务流转）：
//
//	ready → queued → running → verifying → deciding → committing → (approving) → merging → done
//	                    ↑                      │  └→ fixing → verifying（rounds + 1）
//	                    └──── task_retry ──────┤  └→ blocked（需要人决定）
//	running / fixing ⇄ paused（接管 / 交还）；任何非终态 → cancelled
//
// 每个转移都在 space.mu 里：先按状态机核对、再写库落事件、再投收件箱；慢步骤交给后台 worker。并发只数
// running / fixing / paused（活着的执行对话进程），审查对话不计入。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/llm-net/llm-gate/firmware/internal/devchat"
	"github.com/llm-net/llm-gate/firmware/internal/store"
)

// Report 是执行者经 task_report 交的结构化报告（没交时内核把末条回复当报告，Inferred 为真）。
type Report struct {
	Round         int       `json:"round"`
	Summary       string    `json:"summary"`
	Verification  string    `json:"verification,omitempty"`
	Assumptions   string    `json:"assumptions,omitempty"`
	CommitMessage string    `json:"commit_message,omitempty"`
	Inferred      bool      `json:"inferred,omitempty"`
	At            time.Time `json:"at"`
}

// Review 是审查结论。Verdict 是 approve / reject；审查者没给结论时是 none（Inferred），没有审查配置时是 skipped。
type Review struct {
	Round    int       `json:"round"`
	Verdict  string    `json:"verdict"`
	Summary  string    `json:"summary"`
	Findings []Finding `json:"findings,omitempty"`
	Inferred bool      `json:"inferred,omitempty"`
	At       time.Time `json:"at"`
}

// Finding 是审查的一条发现。
type Finding struct {
	Severity string `json:"severity,omitempty"`
	File     string `json:"file,omitempty"`
	Line     int    `json:"line,omitempty"`
	Issue    string `json:"issue"`
}

// Checks 是确定性检查的结论。
type Checks struct {
	Round int `json:"round"`
	// Skipped 为真 = research 型任务，没有改动可查。
	Skipped bool `json:"skipped,omitempty"`
	Passed  bool `json:"passed"`
	// Empty 为真 = diff 为空。
	Empty      bool       `json:"empty,omitempty"`
	Files      []string   `json:"files"`
	Added      int        `json:"added"`
	Deleted    int        `json:"deleted"`
	OutOfScope []string   `json:"out_of_scope,omitempty"`
	Forbidden  []string   `json:"forbidden,omitempty"`
	Command    *cmdResult `json:"command,omitempty"`
	// Rebased 为真 = 合入前 rebase 改变了基线后重跑的检查。
	Rebased bool   `json:"rebased,omitempty"`
	Error   string `json:"error,omitempty"`
}

func parseReport(s string) *Report {
	if s == "" {
		return nil
	}
	var r Report
	if json.Unmarshal([]byte(s), &r) != nil {
		return nil
	}
	return &r
}

func parseReview(s string) *Review {
	if s == "" {
		return nil
	}
	var r Review
	if json.Unmarshal([]byte(s), &r) != nil {
		return nil
	}
	return &r
}

func parseChecks(s string) *Checks {
	if s == "" {
		return nil
	}
	var c Checks
	if json.Unmarshal([]byte(s), &c) != nil {
		return nil
	}
	return &c
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// occupies 报告状态是否占一个并发名额（活着的执行对话进程）。
func occupies(status string) bool {
	return status == store.DevTaskRunning || status == store.DevTaskFixing || status == store.DevTaskPaused
}

// TaskInput 是新建任务的入参。
type TaskInput struct {
	Kind       string
	Title      string
	Spec       Spec
	Priority   int
	DependsOn  []int64
	BacklogIDs []int64
	// CreatedBy 是 main（主对话经工具）或 user。
	CreatedBy string
}

// CreateTask 建一个任务（进 ready），关联的需求改成 tasked，给编排对话投 task_ready。
func (k *Kernel) CreateTask(ctx context.Context, ws *store.Workspace, in TaskInput) (*store.DevTask, error) {
	in.Title = strings.TrimSpace(in.Title)
	if !store.ValidDevTaskKind(in.Kind) {
		return nil, invalid("kind 须是 feature、change、bugfix、research 或 chore")
	}
	if in.Title == "" || utf8.RuneCountInString(in.Title) > titleMax {
		return nil, invalid("标题须是 1–%d 个字", titleMax)
	}
	if err := in.Spec.normalize(); err != nil {
		return nil, err
	}
	sp := k.lock(ws.ID)
	defer sp.mu.Unlock()
	if err := k.checkDeps(ctx, ws.ID, 0, in.DependsOn); err != nil {
		return nil, err
	}
	for _, id := range in.BacklogIDs {
		if _, err := k.st.GetDevTaskBacklog(ctx, ws.ID, id); err != nil {
			return nil, invalid("需求池里没有条目 %d", id)
		}
	}
	t, err := k.st.CreateDevTask(ctx, store.DevTask{WorkspaceID: ws.ID, Kind: in.Kind, Title: in.Title, Spec: in.Spec.Markdown(),
		Scope: in.Spec.Scope, Forbidden: in.Spec.Forbidden, Priority: in.Priority, DependsOn: in.DependsOn, BacklogIDs: in.BacklogIDs,
		CreatedBy: in.CreatedBy})
	if err != nil {
		return nil, err
	}
	if len(in.BacklogIDs) > 0 {
		_ = k.st.SetDevTaskBacklogStatus(ctx, ws.ID, in.BacklogIDs, store.BacklogTasked)
	}
	actor := ActorMain
	if in.CreatedBy == ActorUser {
		actor = ActorUser
	}
	k.event(ctx, t, "created", actor, t.Title, map[string]any{"kind": t.Kind, "priority": t.Priority})
	k.inform(ctx, ws.ID, ActorOrchestrator, store.InboxDecision, DecisionReady, t, readyBody(t))
	k.log.Info("任务已建", "workspace_id", ws.ID, "task_id", t.ID, "seq", t.Seq)
	return t, nil
}

func readyBody(t *store.DevTask) string {
	var b strings.Builder
	fmt.Fprintf(&b, "主对话建了任务 %s（%s，优先级 %d", label(t), t.Kind, t.Priority)
	if len(t.DependsOn) > 0 {
		deps := make([]string, 0, len(t.DependsOn))
		for _, d := range t.DependsOn {
			deps = append(deps, fmt.Sprintf("#%d", d))
		}
		b.WriteString("，依赖 " + strings.Join(deps, " "))
	}
	b.WriteString("）。")
	if len(t.Scope) > 0 {
		b.WriteString("范围：" + clip(strings.Join(t.Scope, "；"), 200) + "。")
	}
	b.WriteString("先 task_get 看任务书，再按 profiles_list 选执行配置 task_dispatch；与进行中的任务范围重叠时可先 task_update 调优先级、暂不派。")
	return b.String()
}

// checkDeps 核对依赖：都存在、不含自己。
func (k *Kernel) checkDeps(ctx context.Context, wsID string, self int64, deps []int64) error {
	for _, d := range deps {
		if d == self {
			return invalid("任务不能依赖自己")
		}
		if _, err := k.st.GetDevTaskBySeq(ctx, wsID, d); err != nil {
			return invalid("依赖的任务 #%d 不存在", d)
		}
	}
	return nil
}

// TaskUpdate 是改任务的入参（nil = 不改）。
type TaskUpdate struct {
	Title     *string
	Priority  *int
	DependsOn *[]int64
	Spec      *Spec
}

// UpdateTask 改优先级 / 依赖（非终态）或任务书（还没派出去或已阻塞时）。
func (k *Kernel) UpdateTask(ctx context.Context, ws *store.Workspace, seq int64, actor string, u TaskUpdate) (*store.DevTask, error) {
	sp := k.lock(ws.ID)
	defer sp.mu.Unlock()
	t, err := k.taskBySeq(ctx, ws.ID, seq)
	if err != nil {
		return nil, err
	}
	if store.DevTaskTerminal(t.Status) {
		return nil, badState("任务 %s 已结束（%s）", label(t), t.Status)
	}
	var changed []string
	if u.Title != nil {
		title := strings.TrimSpace(*u.Title)
		if title == "" || utf8.RuneCountInString(title) > titleMax {
			return nil, invalid("标题须是 1–%d 个字", titleMax)
		}
		t.Title = title
		changed = append(changed, "标题")
	}
	if u.Priority != nil {
		t.Priority = *u.Priority
		changed = append(changed, "优先级")
	}
	if u.DependsOn != nil {
		if err := k.checkDeps(ctx, ws.ID, t.Seq, *u.DependsOn); err != nil {
			return nil, err
		}
		t.DependsOn = *u.DependsOn
		changed = append(changed, "依赖")
	}
	if u.Spec != nil {
		if t.Status != store.DevTaskReady && t.Status != store.DevTaskQueued && t.Status != store.DevTaskBlocked {
			return nil, badState("任务 %s 已在执行（%s），不能改任务书：用 task_note 补充，或阻塞后再改", label(t), t.Status)
		}
		spec := *u.Spec
		if err := spec.normalize(); err != nil {
			return nil, err
		}
		t.Spec, t.Scope, t.Forbidden = spec.Markdown(), spec.Scope, spec.Forbidden
		changed = append(changed, "任务书")
	}
	if len(changed) == 0 {
		return t, nil
	}
	if err := k.save(ctx, t); err != nil {
		return nil, err
	}
	k.event(ctx, t, "updated", actor, "改了"+strings.Join(changed, "、"), map[string]any{"priority": t.Priority, "depends_on": t.DependsOn})
	if actor == ActorMain && t.Status != store.DevTaskReady {
		k.inform(ctx, ws.ID, ActorOrchestrator, store.InboxInfo, "task_updated", t, fmt.Sprintf("主对话改了任务 %s 的%s。", label(t), strings.Join(changed, "、")))
	}
	k.promote(ctx, sp, ws)
	return t, nil
}

// executorProfile 取一份可用的执行配置：存在、属于这个空间、角色是 executor、已启用。
func (k *Kernel) executorProfile(ctx context.Context, wsID, id string) (*store.DevTaskProfile, error) {
	p, err := k.st.GetDevTaskProfile(ctx, id)
	if err != nil || p.WorkspaceID != wsID {
		return nil, invalid("没有执行配置 %q（用 profiles_list 查看）", id)
	}
	if p.Role != store.DevTaskRoleExecutor {
		return nil, invalid("配置「%s」不是执行配置", p.Name)
	}
	if !p.Enabled {
		return nil, invalid("执行配置「%s」已停用", p.Name)
	}
	return p, nil
}

// checkProfileTool 核对节点上装有配置的工具（经 gate 时看 gate）。
func (k *Kernel) checkProfileTool(ctx context.Context, ws *store.Workspace, p *store.DevTaskProfile) error {
	cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if err := k.chats.CheckTool(cctx, ws.HostID, p.Tool, p.ViaGate); err != nil {
		return &Error{Code: CodeNotReady, Msg: fmt.Sprintf("执行配置「%s」用不了：%s", p.Name, err.Error())}
	}
	return nil
}

// Dispatch 派一个 ready（或 blocked）的任务：定下执行配置与补充说明，进 queued，有空位即开始。reason 必填，
// 落 dispatched 事件（任务面板显示）。
func (k *Kernel) Dispatch(ctx context.Context, ws *store.Workspace, seq int64, profileID, extra, reason string) (*store.DevTask, error) {
	reason, extra = strings.TrimSpace(reason), strings.TrimSpace(extra)
	if reason == "" {
		return nil, invalid("task_dispatch 须带一句理由（reason）")
	}
	if len(extra) > specFieldMax {
		return nil, invalid("补充说明过长")
	}
	p, err := k.executorProfile(ctx, ws.ID, profileID)
	if err != nil {
		return nil, err
	}
	if err := k.checkProfileTool(ctx, ws, p); err != nil {
		return nil, err
	}
	sp := k.lock(ws.ID)
	defer sp.mu.Unlock()
	t, err := k.taskBySeq(ctx, ws.ID, seq)
	if err != nil {
		return nil, err
	}
	if t.Status != store.DevTaskReady && t.Status != store.DevTaskBlocked {
		return nil, badState("只能派 ready 或 blocked 的任务；%s 现在是 %s", label(t), t.Status)
	}
	if t.ProfileID != p.ID && t.ExecutorChatID != "" {
		k.retireExecutor(ctx, t)
	}
	t.ProfileID, t.Extra, t.Decision, t.Reason = p.ID, extra, "", ""
	t.Status = store.DevTaskQueued
	if err := k.save(ctx, t); err != nil {
		return nil, err
	}
	k.event(ctx, t, "dispatched", ActorOrchestrator, reason, map[string]any{"profile_id": p.ID, "profile": p.Name, "extra": extra != ""})
	k.inform(ctx, ws.ID, ActorMain, store.InboxInfo, "dispatched", t, fmt.Sprintf("任务 %s 已派给「%s」：%s", label(t), p.Name, reason))
	k.promote(ctx, sp, ws)
	return t, nil
}

// retireExecutor 把任务当前的执行对话归档、关进程（换执行配置时；worktree 与改动留着）。
func (k *Kernel) retireExecutor(ctx context.Context, t *store.DevTask) {
	if t.ExecutorChatID == "" {
		return
	}
	id := t.ExecutorChatID
	_ = k.st.ArchiveDevChat(context.WithoutCancel(ctx), id, true)
	go k.chats.StopFor(context.Background(), id, "任务换了执行配置，这段执行对话已退役")
	t.ExecutorChatID = ""
}

// promote 按优先级、序号把排队的任务补进空位（依赖没完成的跳过）。调用方持 sp.mu。
func (k *Kernel) promote(ctx context.Context, sp *space, ws *store.Workspace) {
	settings, err := k.st.GetDevTaskSettings(ctx, ws.ID)
	if err != nil {
		return
	}
	tasks, err := k.st.ListDevTasks(ctx, ws.ID)
	if err != nil {
		return
	}
	busy := 0
	done := map[int64]bool{}
	var queued []store.DevTask
	for _, t := range tasks {
		if occupies(t.Status) {
			busy++
		}
		if t.Status == store.DevTaskDone {
			done[t.Seq] = true
		}
		if t.Status == store.DevTaskQueued {
			queued = append(queued, t)
		}
	}
	slices.SortStableFunc(queued, func(a, b store.DevTask) int {
		if a.Priority != b.Priority {
			return b.Priority - a.Priority
		}
		return int(a.Seq - b.Seq)
	})
	for i := range queued {
		if busy >= settings.MaxRunning {
			return
		}
		t := queued[i]
		ready := true
		for _, d := range t.DependsOn {
			if !done[d] {
				ready = false
			}
		}
		if !ready {
			continue
		}
		t.Status = store.DevTaskRunning
		if t.Rounds > 0 && t.Feedback != "" {
			t.Status = store.DevTaskFixing
		}
		if t.StartedAt == nil {
			now := time.Now()
			t.StartedAt = &now
		}
		if err := k.save(ctx, &t); err != nil {
			k.log.Warn("排队任务开始失败", "task_id", t.ID, "error", err.Error())
			continue
		}
		busy++
		sp.exec[t.ID] = &execState{}
		k.spawn(sp, t.ID, "start", func(ctx context.Context) { k.startWorker(ctx, ws, t.ID) })
	}
}

// startWorker 让一个刚进 running / fixing 的任务动起来：没建 worktree 就 fetch、建分支与 worktree、跑准备命令；
// 再建（或沿用）执行对话，投任务书、返修反馈或「继续」。
func (k *Kernel) startWorker(ctx context.Context, ws *store.Workspace, taskID string) {
	t, err := k.task(ctx, ws.ID, taskID)
	if err != nil || (t.Status != store.DevTaskRunning && t.Status != store.DevTaskFixing) {
		return
	}
	research := t.Kind == "research"
	var su setup
	var prep *cmdResult
	if !research && (t.Worktree == "" || t.BaseBranch == "") {
		sp := k.lock(ws.ID)
		if t, err = k.task(ctx, ws.ID, taskID); err != nil || (t.Status != store.DevTaskRunning && t.Status != store.DevTaskFixing) {
			sp.mu.Unlock()
			return
		}
		if t.Worktree == "" {
			wt, err := worktreePath(*ws, t.Seq)
			if err != nil {
				k.decide(ctx, sp, ws, t, DecisionFailed, err.Error())
				sp.mu.Unlock()
				return
			}
			t.Worktree, t.Branch = wt, branchName(t.Seq, t.Title)
			if ws.Branch != "" {
				t.BaseBranch = ws.Branch
			}
			_ = k.save(ctx, t)
		}
		sp.mu.Unlock()
		if su, err = k.setupWorktree(ctx, *ws, t); err != nil {
			sp := k.lock(ws.ID)
			if t, e := k.task(ctx, ws.ID, taskID); e == nil && (t.Status == store.DevTaskRunning || t.Status == store.DevTaskFixing) {
				k.decide(ctx, sp, ws, t, DecisionFailed, err.Error())
			}
			sp.mu.Unlock()
			return
		}
		if settings, err := k.st.GetDevTaskSettings(ctx, ws.ID); err == nil && settings.PrepareCmd != "" && !su.reused {
			r := k.runCommand(ctx, ws.HostID, t.Worktree, settings.PrepareCmd, settings.CheckTimeout)
			prep = &r
		}
	}

	sp := k.lock(ws.ID)
	defer sp.mu.Unlock()
	if t, err = k.task(ctx, ws.ID, taskID); err != nil || (t.Status != store.DevTaskRunning && t.Status != store.DevTaskFixing) {
		return
	}
	if su.base != "" {
		t.BaseBranch = su.base
		if t.BaseCommit == "" {
			t.BaseCommit = su.start
		}
	}
	if prep != nil && (prep.ExitCode != 0 || prep.TimedOut) {
		_ = k.save(ctx, t)
		k.event(ctx, t, "failed", ActorKernel, "准备命令失败", map[string]any{"prepare": prep})
		k.decide(ctx, sp, ws, t, DecisionFailed, fmt.Sprintf("准备命令失败（退出码 %d）：%s", prep.ExitCode, clip(tail(prep.Output, 1500), 1500)))
		return
	}
	p, err := k.executorProfile(ctx, ws.ID, t.ProfileID)
	if err != nil {
		k.decide(ctx, sp, ws, t, DecisionFailed, err.Error())
		return
	}
	newChat := t.ExecutorChatID == ""
	if !newChat {
		if row, err := k.st.GetDevChat(ctx, t.ExecutorChatID); err != nil || row.ProfileID != p.ID || row.ArchivedAt != nil {
			k.retireExecutor(ctx, t)
			newChat = true
		}
	}
	if newChat {
		dir := t.Worktree
		if research {
			dir = ""
		}
		row, err := k.st.CreateDevChatWith(ctx, store.NewDevChat{WorkspaceID: ws.ID, Tool: p.Tool, ViaGate: p.ViaGate, Role: store.DevChatRoleExecutor,
			TaskID: t.ID, Dir: dir, ProfileID: p.ID, Title: fmt.Sprintf("#%d %s", t.Seq, t.Title), Model: p.Model, Effort: p.Effort})
		if err != nil {
			k.decide(ctx, sp, ws, t, DecisionFailed, "建执行对话失败："+err.Error())
			return
		}
		t.ExecutorChatID = row.ID
	}
	var text string
	switch {
	case newChat:
		text = k.executorBrief(ctx, ws, t, p)
	case t.Feedback != "":
		text = fixInstruction(t)
	default:
		text = "继续这个任务：先用 task_get 看任务书与进度，做完后用 task_report 交报告。"
	}
	t.Feedback = ""
	if err := k.save(ctx, t); err != nil {
		return
	}
	meta := map[string]any{"profile": p.Name, "chat_id": t.ExecutorChatID, "round": t.Rounds}
	if t.Branch != "" {
		meta["branch"], meta["worktree"], meta["base"] = t.Branch, t.Worktree, t.BaseBranch
	}
	if prep != nil {
		meta["prepare"] = prep
	}
	body := fmt.Sprintf("执行对话开始（%s）", p.Name)
	if t.Rounds > 0 {
		body = fmt.Sprintf("第 %d 轮返修开始（%s）", t.Rounds, p.Name)
	}
	k.event(ctx, t, "started", ActorKernel, body, meta)
	sp.exec[t.ID] = &execState{}
	k.drive(ctx, ws, t, text)
}

// fixInstruction 是返修指令：编排对话的反馈，投给同一段执行对话（原生续接，保留上下文）。
func fixInstruction(t *store.DevTask) string {
	return fmt.Sprintf("第 %d 轮返修。编排对话的反馈：\n\n%s\n\n按反馈修改（仍只改任务书「范围」内的文件、不提交不推送），改完用 task_report 重新交报告。", t.Rounds, t.Feedback)
}

// drive 给任务的执行对话投一条指令；对话正忙时稍后再投。调用方持 sp.mu。
func (k *Kernel) drive(ctx context.Context, ws *store.Workspace, t *store.DevTask, text string) {
	row, err := k.st.GetDevChat(ctx, t.ExecutorChatID)
	if err != nil {
		k.log.Warn("取执行对话失败", "task_id", t.ID, "error", err.Error())
		return
	}
	err = k.chats.Submit(context.WithoutCancel(ctx), ws, row, devchat.Prompt{Text: text})
	var de *devchat.Error
	if errors.As(err, &de) && de.Code == devchat.CodeChatBusy {
		taskID, chatID := t.ID, t.ExecutorChatID
		k.after(5*time.Second, func() {
			sp := k.lock(ws.ID)
			defer sp.mu.Unlock()
			if t, err := k.task(k.bg, ws.ID, taskID); err == nil && t.ExecutorChatID == chatID &&
				(t.Status == store.DevTaskRunning || t.Status == store.DevTaskFixing) {
				k.drive(k.bg, ws, t, text)
			}
		})
		return
	}
	if err != nil {
		k.log.Warn("给执行对话投指令失败", "task_id", t.ID, "error", err.Error())
	}
}

// executorTurnDone 是执行对话一轮结束：交了报告就去验证；没交就追问一次，再没有就把末条回复当报告；
// 拉不起来按退避重试；失败自动续接一次，再失败投 task_failed。
func (k *Kernel) executorTurnDone(row store.DevChat, res devchat.TurnResult) {
	ctx := k.bg
	sp := k.lock(row.WorkspaceID)
	defer sp.mu.Unlock()
	t, err := k.task(ctx, row.WorkspaceID, row.TaskID)
	if err != nil || t.ExecutorChatID != row.ID || (t.Status != store.DevTaskRunning && t.Status != store.DevTaskFixing) {
		return
	}
	ws, err := k.workspace(ctx, row.WorkspaceID)
	if err != nil {
		return
	}
	st := sp.exec[t.ID]
	if st == nil {
		st = &execState{}
		sp.exec[t.ID] = st
	}
	if rep := parseReport(t.Report); rep != nil && rep.Round == t.Rounds {
		k.toVerifying(ctx, sp, ws, t)
		return
	}
	switch {
	case res.TimedOut:
		k.decide(ctx, sp, ws, t, DecisionFailed, "单轮超过 2 小时上限，已中止")
	case !res.Started:
		if st.launchFails >= len(launchRetryDelays) {
			k.decide(ctx, sp, ws, t, DecisionFailed, "执行对话拉不起来："+res.Outcome.Error)
			return
		}
		delay := launchRetryDelays[st.launchFails]
		st.launchFails++
		if st.launchFails == 1 {
			k.event(ctx, t, "failed", ActorKernel, fmt.Sprintf("执行对话拉不起来，%s 后重试：%s", delay, clip(res.Outcome.Error, 500)), nil)
		}
		taskID, chatID := t.ID, t.ExecutorChatID
		k.after(delay, func() {
			sp := k.lock(ws.ID)
			defer sp.mu.Unlock()
			if t, err := k.task(k.bg, ws.ID, taskID); err == nil && t.ExecutorChatID == chatID &&
				(t.Status == store.DevTaskRunning || t.Status == store.DevTaskFixing) && !k.chats.Busy(chatID) {
				k.drive(k.bg, ws, t, "继续这个任务：先用 task_get 看任务书与进度，做完后用 task_report 交报告。")
			}
		})
	case res.Outcome.Status == devchat.OutcomeCompleted:
		st.launchFails = 0
		if !st.askedReport {
			st.askedReport = true
			k.drive(ctx, ws, t, "这一轮结束了，但还没收到报告。请用 task_report 交报告（摘要、做过的验证、做了哪些假设、建议的提交说明）；还没做完就继续做完再交。")
			return
		}
		rep := Report{Round: t.Rounds, Summary: strings.TrimSpace(res.LastMessage), Inferred: true, At: time.Now()}
		if rep.Summary == "" {
			rep.Summary = "（执行者没有交报告，也没有回复正文）"
		}
		t.Report = mustJSON(rep)
		k.event(ctx, t, "report", ActorKernel, "执行者没有用 task_report 交报告，取末条回复作报告", map[string]any{"round": t.Rounds, "inferred": true})
		k.toVerifying(ctx, sp, ws, t)
	default:
		st.launchFails = 0
		if !st.continued {
			st.continued = true
			k.event(ctx, t, "resumed", ActorKernel, "执行对话这一轮异常结束，自动续接一次："+clip(res.Outcome.Error, 300), nil)
			k.drive(ctx, ws, t, "上一轮异常结束了。继续这个任务：先用 task_get 看任务书与进度，做完后用 task_report 交报告。")
			return
		}
		reason := res.Outcome.Error
		if reason == "" {
			reason = "执行对话异常结束（" + res.Outcome.Status + "）"
		}
		k.decide(ctx, sp, ws, t, DecisionFailed, reason)
	}
}

// SubmitReport 是 task_report：记下执行者这一轮的报告；这一轮结束后内核开始验证。
func (k *Kernel) SubmitReport(ctx context.Context, wsID, taskID, chatID string, rep Report) (string, error) {
	rep.Summary = strings.TrimSpace(rep.Summary)
	if rep.Summary == "" {
		return "", invalid("summary 不能为空")
	}
	if len(rep.Summary)+len(rep.Verification)+len(rep.Assumptions)+len(rep.CommitMessage) > 64<<10 {
		return "", invalid("报告过长（合计不超过 64 KiB）")
	}
	sp := k.lock(wsID)
	defer sp.mu.Unlock()
	t, err := k.task(ctx, wsID, taskID)
	if err != nil {
		return "", err
	}
	if t.ExecutorChatID != chatID {
		return "", badState("你不是任务 %s 当前的执行者", label(t))
	}
	switch t.Status {
	case store.DevTaskRunning, store.DevTaskFixing, store.DevTaskPaused:
	default:
		return "", badState("任务 %s 现在是 %s，不收报告", label(t), t.Status)
	}
	rep.Round, rep.Inferred, rep.At = t.Rounds, false, time.Now()
	t.Report = mustJSON(rep)
	if err := k.save(ctx, t); err != nil {
		return "", err
	}
	k.event(ctx, t, "report", ActorExecutor, clip(rep.Summary, 300), map[string]any{"round": t.Rounds})
	return "报告已收到。这一轮结束后系统开始验证（检查命令与审查）；请直接结束这一轮，不要再改文件。", nil
}

// toVerifying 进 verifying，后台跑检查与审查。调用方持 sp.mu。
func (k *Kernel) toVerifying(ctx context.Context, sp *space, ws *store.Workspace, t *store.DevTask) {
	t.Status, t.Decision = store.DevTaskVerifying, ""
	if err := k.save(ctx, t); err != nil {
		return
	}
	delete(sp.exec, t.ID)
	id := t.ID
	k.spawn(sp, id, "verify", func(ctx context.Context) { k.verifyWorker(ctx, ws, id) })
	k.promote(ctx, sp, ws)
}

// decide 进 deciding，给编排对话投决策包。调用方持 sp.mu。
func (k *Kernel) decide(ctx context.Context, sp *space, ws *store.Workspace, t *store.DevTask, decision, reason string) {
	t.Status, t.Decision = store.DevTaskDeciding, decision
	if decision != DecisionVerified {
		t.Reason = reason
	}
	if err := k.save(ctx, t); err != nil {
		return
	}
	delete(sp.exec, t.ID)
	var body string
	switch decision {
	case DecisionFailed:
		k.event(ctx, t, "failed", ActorKernel, clip(reason, 2000), nil)
		body = fmt.Sprintf("任务 %s 执行失败：%s\n可以 task_retry（可换执行配置）或 task_block。", label(t), clip(reason, 800))
	case DecisionConflict:
		k.event(ctx, t, "conflict", ActorKernel, clip(reason, 2000), nil)
		body = fmt.Sprintf("任务 %s 合入前 rebase 冲突：%s\n可以 task_request_fix 让执行者 rebase 解冲突，或 task_block。", label(t), clip(reason, 800))
	case DecisionPushFailed:
		k.event(ctx, t, "failed", ActorKernel, "推送失败："+clip(reason, 2000), nil)
		body = fmt.Sprintf("任务 %s 已提交，但推送失败：%s\n可以 task_retry 重试合入推送，或 task_block。", label(t), clip(reason, 800))
	default:
		body = reason
	}
	k.inform(ctx, ws.ID, ActorOrchestrator, store.InboxDecision, decision, t, body)
	k.promote(ctx, sp, ws)
}

// Accept 是 task_accept：检查必须通过（审查驳回时须给理由），然后提交；research 型任务直接完成。
func (k *Kernel) Accept(ctx context.Context, ws *store.Workspace, seq int64, commitMessage, reason string) (*store.DevTask, error) {
	sp := k.lock(ws.ID)
	defer sp.mu.Unlock()
	t, err := k.taskBySeq(ctx, ws.ID, seq)
	if err != nil {
		return nil, err
	}
	if t.Status != store.DevTaskDeciding || t.Decision != DecisionVerified {
		return nil, badState("只能通过验证完成、等决定的任务；%s 现在是 %s %s", label(t), t.Status, t.Decision)
	}
	ck, rv := parseChecks(t.Checks), parseReview(t.Review)
	if ck == nil || ck.Round != t.Rounds || !ck.Passed {
		return nil, badState("任务 %s 的检查没有通过，不能通过：用 task_request_fix 返修或 task_block", label(t))
	}
	reason = strings.TrimSpace(reason)
	approved := rv != nil && rv.Round == t.Rounds && rv.Verdict == "approve"
	if !approved && reason == "" {
		return nil, invalid("审查没有给出 approve，通过须写明理由（reason）")
	}
	meta := map[string]any{"verdict": "accept", "round": t.Rounds}
	if !approved {
		meta["override_review"] = true
	}
	body := "通过"
	if reason != "" {
		body += "：" + reason
	}
	k.event(ctx, t, "decision", ActorOrchestrator, body, meta)
	if t.Kind == "research" {
		k.finish(ctx, sp, ws, t, store.DevTaskDone, "")
		rep := parseReport(t.Report)
		summary := ""
		if rep != nil {
			summary = clip(rep.Summary, 1500)
		}
		k.inform(ctx, ws.ID, ActorMain, store.InboxInfo, "done", t, fmt.Sprintf("调研任务 %s 已完成。报告摘要：%s\n全文用 task_get 查看。", label(t), summary))
		return t, nil
	}
	msg := strings.TrimSpace(commitMessage)
	if msg == "" {
		if rep := parseReport(t.Report); rep != nil {
			msg = strings.TrimSpace(rep.CommitMessage)
		}
	}
	if msg == "" {
		msg = t.Title
	}
	if len(msg) > 16<<10 {
		return nil, invalid("提交说明过长")
	}
	t.CommitMessage, t.Status, t.Decision = msg, store.DevTaskCommitting, ""
	if err := k.save(ctx, t); err != nil {
		return nil, err
	}
	id := t.ID
	k.spawn(sp, id, "commit", func(ctx context.Context) { k.commitWorker(ctx, ws, id) })
	return t, nil
}

// commitWorker 在 worktree 里提交，然后按推送策略进 approving 或 merging。
func (k *Kernel) commitWorker(ctx context.Context, ws *store.Workspace, taskID string) {
	t, err := k.task(ctx, ws.ID, taskID)
	if err != nil || t.Status != store.DevTaskCommitting {
		return
	}
	head, cerr := k.commit(ctx, *ws, t, t.CommitMessage)
	sp := k.lock(ws.ID)
	defer sp.mu.Unlock()
	if t, err = k.task(ctx, ws.ID, taskID); err != nil || t.Status != store.DevTaskCommitting {
		return
	}
	if cerr != nil {
		k.decide(ctx, sp, ws, t, DecisionFailed, cerr.Error())
		return
	}
	t.HeadCommit = head
	k.event(ctx, t, "committed", ActorKernel, head[:min(12, len(head))], map[string]any{"head": head, "branch": t.Branch})
	settings, _ := k.st.GetDevTaskSettings(ctx, ws.ID)
	if settings.PushPolicy == store.DevTaskPushConfirm && !t.Approved {
		t.Status = store.DevTaskApproving
		if err := k.save(ctx, t); err != nil {
			return
		}
		k.event(ctx, t, "approval_requested", ActorKernel, "等用户确认推送", nil)
		k.inform(ctx, ws.ID, ActorMain, store.InboxDecision, noticeApproval, t, fmt.Sprintf(
			"任务 %s 已通过验证并提交（%s，分支 %s），合入并推送到 %s 前需要用户确认。请转述给用户：用户同意后调用 task_approve；不同意就留在待确认（也可 task_cancel）。",
			label(t), head[:min(12, len(head))], t.Branch, t.BaseBranch))
		return
	}
	t.Status = store.DevTaskMerging
	if err := k.save(ctx, t); err != nil {
		return
	}
	k.spawn(sp, t.ID, "merge", func(ctx context.Context) { k.mergeWorker(ctx, ws, t.ID) })
}

// Approve 是 task_approve（主对话替用户批准，或任务面板上直接批准）：approving → merging。
func (k *Kernel) Approve(ctx context.Context, ws *store.Workspace, taskID, actor string) (*store.DevTask, error) {
	sp := k.lock(ws.ID)
	defer sp.mu.Unlock()
	t, err := k.task(ctx, ws.ID, taskID)
	if err != nil {
		return nil, err
	}
	if t.Status != store.DevTaskApproving {
		return nil, badState("任务 %s 不在待确认推送（现在是 %s）", label(t), t.Status)
	}
	t.Approved, t.Status = true, store.DevTaskMerging
	if err := k.save(ctx, t); err != nil {
		return nil, err
	}
	k.event(ctx, t, "approved", actor, "已确认推送", nil)
	k.spawn(sp, t.ID, "merge", func(ctx context.Context) { k.mergeWorker(ctx, ws, t.ID) })
	return t, nil
}

// mergeWorker 合入（同一空间串行）：fetch、rebase 到 origin/<base>；rebase 改变了基线就重跑检查命令；推送；
// 尽力把本地检出 ff 到新尖；收 worktree 与任务分支；done。冲突投 merge_conflict，推送失败投 push_failed。
func (k *Kernel) mergeWorker(ctx context.Context, ws *store.Workspace, taskID string) {
	sp := k.space(ws.ID)
	sp.merge.Lock()
	defer sp.merge.Unlock()
	t, err := k.task(ctx, ws.ID, taskID)
	if err != nil || t.Status != store.DevTaskMerging {
		return
	}
	fail := func(decision, reason string) {
		sp := k.lock(ws.ID)
		defer sp.mu.Unlock()
		if t, err := k.task(ctx, ws.ID, taskID); err == nil && t.Status == store.DevTaskMerging {
			k.decide(ctx, sp, ws, t, decision, reason)
		}
	}
	cred, err := k.credential(ctx, *ws)
	if err != nil {
		fail(DecisionPushFailed, err.Error())
		return
	}
	rb, err := k.rebase(ctx, *ws, t, cred)
	if err != nil {
		if rb.conflict {
			target := t.BaseBranch
			if rb.remote {
				target = "origin/" + t.BaseBranch
			}
			fail(DecisionConflict, fmt.Sprintf("任务分支 rebase 到最新的 %s 时冲突。%s", target, err.Error()))
		} else {
			fail(DecisionPushFailed, err.Error())
		}
		return
	}
	if rb.old != rb.head {
		settings, _ := k.st.GetDevTaskSettings(ctx, ws.ID)
		if settings.CheckCmd != "" {
			r := k.runCommand(ctx, ws.HostID, t.Worktree, settings.CheckCmd, settings.CheckTimeout)
			if r.ExitCode != 0 || r.TimedOut {
				sp := k.lock(ws.ID)
				if t, err := k.task(ctx, ws.ID, taskID); err == nil && t.Status == store.DevTaskMerging {
					ck := parseChecks(t.Checks)
					if ck == nil {
						ck = &Checks{}
					}
					ck.Round, ck.Passed, ck.Rebased, ck.Command = t.Rounds, false, true, &r
					t.Checks, t.HeadCommit = mustJSON(ck), rb.head
					_ = k.save(ctx, t)
					k.event(ctx, t, "checks", ActorKernel, "rebase 后检查命令未通过", map[string]any{"passed": false, "rebased": true, "exit_code": r.ExitCode})
					k.decide(ctx, sp, ws, t, DecisionVerified, fmt.Sprintf("任务 %s 合入前 rebase 到最新的 %s 后，检查命令未通过（退出码 %d）。先 task_get 看检查输出，再 task_request_fix 或 task_block。", label(t), t.BaseBranch, r.ExitCode))
				}
				sp.mu.Unlock()
				return
			}
		}
	}
	pr, err := k.push(ctx, *ws, t, cred)
	if err != nil {
		if pr.conflict {
			fail(DecisionConflict, err.Error())
		} else {
			fail(DecisionPushFailed, err.Error())
		}
		return
	}
	sp.mu.Lock()
	t, err = k.task(ctx, ws.ID, taskID)
	if err != nil || t.Status != store.DevTaskMerging {
		sp.mu.Unlock()
		return
	}
	t.MergeCommit, t.HeadCommit = rb.head, rb.head
	short := rb.head[:min(12, len(rb.head))]
	if rb.remote {
		k.event(ctx, t, "pushed", ActorKernel, fmt.Sprintf("%s 已推送到 origin/%s", short, t.BaseBranch), map[string]any{"commit": rb.head, "rebased": rb.old != rb.head})
		switch pr.local {
		case "updated":
			k.event(ctx, t, "merged", ActorKernel, "本地检出已快进到新尖", nil)
		default:
			k.event(ctx, t, "merged", ActorKernel, fmt.Sprintf("本地检出有未推提交、改动或不在 %s 上，没有自动更新：请在终端里 git pull", t.BaseBranch), map[string]any{"local": pr.local})
		}
	} else {
		k.event(ctx, t, "merged", ActorKernel, fmt.Sprintf("%s 已合入本地分支 %s", short, t.BaseBranch), map[string]any{"commit": rb.head})
	}
	k.finish(ctx, sp, ws, t, store.DevTaskDone, "")
	where := "origin/" + t.BaseBranch
	if !rb.remote {
		where = "本地分支 " + t.BaseBranch
	}
	msg := fmt.Sprintf("任务 %s 已合入 %s（%s）。", label(t), where, short)
	if rb.remote && pr.local != "updated" {
		msg += "本地检出没有自动更新，提醒用户在终端里 git pull。"
	}
	k.inform(ctx, ws.ID, ActorMain, store.InboxInfo, "merged", t, msg)
	k.inform(ctx, ws.ID, ActorOrchestrator, store.InboxInfo, "merged", t, msg)
	sp.mu.Unlock()
}

// finish 让任务进终态：归档执行 / 审查对话、关进程、收 worktree（后台），关联需求随之更新，补派排队的任务。
// 调用方持 sp.mu。
func (k *Kernel) finish(ctx context.Context, sp *space, ws *store.Workspace, t *store.DevTask, status, reason string) {
	now := time.Now()
	t.Status, t.Decision, t.FinishedAt = status, "", &now
	if reason != "" {
		t.Reason = reason
	}
	if err := k.save(ctx, t); err != nil {
		return
	}
	delete(sp.exec, t.ID)
	for _, id := range []string{t.ExecutorChatID, t.ReviewerChatID} {
		if id == "" {
			continue
		}
		_ = k.st.ArchiveDevChat(context.WithoutCancel(ctx), id, true)
		chatID := id
		go k.chats.StopFor(context.Background(), chatID, "任务已结束")
	}
	if rs := sp.review[t.ID]; rs != nil {
		delete(sp.review, t.ID)
		k.releaseReviewer(ctx, sp, ws)
	}
	if status == store.DevTaskDone && len(t.BacklogIDs) > 0 {
		_ = k.st.SetDevTaskBacklogStatus(ctx, ws.ID, t.BacklogIDs, store.BacklogClosed)
	}
	if status == store.DevTaskCancelled {
		k.event(ctx, t, "cancelled", ActorKernel, reason, nil)
	}
	if t.Worktree != "" {
		cp := *t
		k.wg.Add(1)
		go func() {
			defer k.wg.Done()
			cctx, cancel := context.WithTimeout(k.bg, gitTimeout)
			defer cancel()
			if err := k.removeWorktree(cctx, *ws, &cp); err != nil {
				k.log.Warn("收 worktree 失败", "task_id", cp.ID, "error", err.Error())
			}
		}()
	}
	k.log.Info("任务结束", "workspace_id", ws.ID, "task_id", t.ID, "status", status)
	k.promote(ctx, sp, ws)
}

// RequestFix 是 task_request_fix：反馈作为下一条指令投给同一段执行对话（原生续接），rounds 加一；到上限拒绝。
func (k *Kernel) RequestFix(ctx context.Context, ws *store.Workspace, seq int64, feedback string) (*store.DevTask, error) {
	feedback = strings.TrimSpace(feedback)
	if feedback == "" {
		return nil, invalid("feedback 不能为空")
	}
	if len(feedback) > specFieldMax {
		return nil, invalid("反馈过长")
	}
	sp := k.lock(ws.ID)
	defer sp.mu.Unlock()
	t, err := k.taskBySeq(ctx, ws.ID, seq)
	if err != nil {
		return nil, err
	}
	if t.Status != store.DevTaskDeciding && t.Status != store.DevTaskBlocked {
		return nil, badState("只能对等决定或已阻塞的任务返修；%s 现在是 %s", label(t), t.Status)
	}
	if t.ProfileID == "" || (t.Kind != "research" && t.Worktree == "") {
		return nil, badState("任务 %s 还没执行过：用 task_dispatch 派发", label(t))
	}
	settings, err := k.st.GetDevTaskSettings(ctx, ws.ID)
	if err != nil {
		return nil, err
	}
	if t.Rounds >= settings.MaxFixRounds {
		return nil, badState("任务 %s 已返修 %d 轮（上限 %d）：只能 task_accept（检查通过时）、task_block 或 task_cancel", label(t), t.Rounds, settings.MaxFixRounds)
	}
	if t.Decision == DecisionConflict {
		target := t.BaseBranch
		if t.Reason != "" && strings.Contains(t.Reason, "origin/") {
			target = "origin/" + t.BaseBranch
		}
		feedback += fmt.Sprintf("\n\n（合入前 rebase 冲突：请在 worktree 里执行 git rebase %s，解决冲突后 git rebase --continue；不要推送。）", target)
	}
	t.Rounds++
	t.Feedback, t.Decision, t.Reason = feedback, "", ""
	t.Status = store.DevTaskQueued
	if err := k.save(ctx, t); err != nil {
		return nil, err
	}
	k.event(ctx, t, "fix_round", ActorOrchestrator, clip(feedback, 2000), map[string]any{"round": t.Rounds})
	k.promote(ctx, sp, ws)
	return t, nil
}

// Block 是 task_block：进 blocked（需要人决定），给主对话投决策项（带问题时是澄清请求）；执行对话的进程先关掉。
func (k *Kernel) Block(ctx context.Context, ws *store.Workspace, seq int64, reason, question, actor string) (*store.DevTask, error) {
	reason, question = strings.TrimSpace(reason), strings.TrimSpace(question)
	if reason == "" {
		return nil, invalid("reason 不能为空")
	}
	sp := k.lock(ws.ID)
	defer sp.mu.Unlock()
	t, err := k.taskBySeq(ctx, ws.ID, seq)
	if err != nil {
		return nil, err
	}
	switch t.Status {
	case store.DevTaskReady, store.DevTaskQueued, store.DevTaskDeciding:
	default:
		return nil, badState("只能阻塞 ready、queued 或等决定的任务；%s 现在是 %s", label(t), t.Status)
	}
	k.block(ctx, sp, ws, t, reason, question, actor)
	return t, nil
}

// block 是阻塞的实现。调用方持 sp.mu。
func (k *Kernel) block(ctx context.Context, sp *space, ws *store.Workspace, t *store.DevTask, reason, question, actor string) {
	t.Status, t.Decision, t.Reason = store.DevTaskBlocked, "", reason
	if err := k.save(ctx, t); err != nil {
		return
	}
	delete(sp.exec, t.ID)
	if t.ExecutorChatID != "" {
		id := t.ExecutorChatID
		go k.chats.StopFor(context.Background(), id, "任务已阻塞，关闭进程（会话保存在节点上）")
	}
	meta := map[string]any{}
	if question != "" {
		meta["question"] = question
	}
	k.event(ctx, t, "blocked", actor, reason, meta)
	body := fmt.Sprintf("任务 %s 被阻塞：%s", label(t), reason)
	if question != "" {
		body += "\n需要澄清的问题：" + question + "\n请和用户消掉歧义后用 task_note 答复（编排对话会据此重派或返修），不需要了就 task_cancel。"
	} else {
		body += "\n需要人决定：可以和用户商量后用 task_note 给出方向，或 task_cancel。"
	}
	k.inform(ctx, ws.ID, ActorMain, store.InboxDecision, noticeBlocked, t, body)
	if actor != ActorOrchestrator {
		k.inform(ctx, ws.ID, ActorOrchestrator, store.InboxInfo, noticeBlocked, t, body)
	}
	k.promote(ctx, sp, ws)
}

// Retry 是 task_retry（也是任务面板的「重派」）：失败 / 阻塞的任务重新拉起执行对话（可换执行配置），推送失败的
// 重新合入推送。
func (k *Kernel) Retry(ctx context.Context, ws *store.Workspace, taskID, profileID, actor string) (*store.DevTask, error) {
	var p *store.DevTaskProfile
	if profileID != "" {
		var err error
		if p, err = k.executorProfile(ctx, ws.ID, profileID); err != nil {
			return nil, err
		}
		if err := k.checkProfileTool(ctx, ws, p); err != nil {
			return nil, err
		}
	}
	sp := k.lock(ws.ID)
	defer sp.mu.Unlock()
	t, err := k.task(ctx, ws.ID, taskID)
	if err != nil {
		return nil, err
	}
	switch {
	case t.Status == store.DevTaskDeciding && t.Decision == DecisionPushFailed:
		t.Status, t.Decision, t.Reason = store.DevTaskMerging, "", ""
		if err := k.save(ctx, t); err != nil {
			return nil, err
		}
		k.event(ctx, t, "decision", actor, "重试合入推送", map[string]any{"verdict": "retry"})
		k.spawn(sp, t.ID, "merge", func(ctx context.Context) { k.mergeWorker(ctx, ws, t.ID) })
		return t, nil
	case t.Status == store.DevTaskDeciding && t.Decision == DecisionFailed, t.Status == store.DevTaskBlocked:
	default:
		return nil, badState("只能重试执行失败、推送失败或已阻塞的任务；%s 现在是 %s %s", label(t), t.Status, t.Decision)
	}
	if p == nil && t.ProfileID == "" {
		return nil, badState("任务 %s 还没派过：先 task_dispatch", label(t))
	}
	body := "重新拉起执行对话"
	if p != nil && p.ID != t.ProfileID {
		k.retireExecutor(ctx, t)
		t.ProfileID = p.ID
		body = fmt.Sprintf("换执行配置「%s」重新执行", p.Name)
	}
	t.Status, t.Decision, t.Reason = store.DevTaskQueued, "", ""
	if err := k.save(ctx, t); err != nil {
		return nil, err
	}
	k.event(ctx, t, "decision", actor, body, map[string]any{"verdict": "retry", "profile_id": t.ProfileID})
	k.promote(ctx, sp, ws)
	return t, nil
}

// Cancel 取消一个非终态的任务：关执行 / 审查对话，收 worktree（未提交的改动随之丢弃）。
func (k *Kernel) Cancel(ctx context.Context, ws *store.Workspace, taskID, reason, actor string) (*store.DevTask, error) {
	sp := k.lock(ws.ID)
	defer sp.mu.Unlock()
	t, err := k.task(ctx, ws.ID, taskID)
	if err != nil {
		return nil, err
	}
	if store.DevTaskTerminal(t.Status) {
		return nil, badState("任务 %s 已结束（%s）", label(t), t.Status)
	}
	if t.Status == store.DevTaskCommitting || t.Status == store.DevTaskMerging {
		// 提交与推送在节点上进行中：取消会和推送赛跑（推送可能在取消之后落地），等它有结局再说。
		return nil, badState("任务 %s 正在%s，等它结束（成功或进入等决定）后再取消", label(t), map[string]string{
			store.DevTaskCommitting: "提交", store.DevTaskMerging: "合入推送"}[t.Status])
	}
	reason = strings.TrimSpace(reason)
	body := "已取消"
	if reason != "" {
		body += "：" + reason
	}
	k.finish(ctx, sp, ws, t, store.DevTaskCancelled, body)
	msg := fmt.Sprintf("任务 %s %s（取消者：%s）。", label(t), body, actorLabel(actor))
	if actor != ActorMain {
		k.inform(ctx, ws.ID, ActorMain, store.InboxInfo, "cancelled", t, msg)
	}
	if actor != ActorOrchestrator {
		k.inform(ctx, ws.ID, ActorOrchestrator, store.InboxInfo, "cancelled", t, msg)
	}
	return t, nil
}

func actorLabel(actor string) string {
	switch actor {
	case ActorMain:
		return "主对话"
	case ActorOrchestrator:
		return "编排对话"
	case ActorUser:
		return "用户"
	}
	return "系统"
}

// Note 是 task_note：任务上的注记，双方都读得到。主对话的注记给编排对话投 task_note 决策包（澄清的答复），
// 编排对话的注记给主对话投澄清请求。
func (k *Kernel) Note(ctx context.Context, ws *store.Workspace, seq int64, note, actor string) (*store.DevTask, error) {
	note = strings.TrimSpace(note)
	if note == "" {
		return nil, invalid("note 不能为空")
	}
	if len(note) > specFieldMax {
		return nil, invalid("注记过长")
	}
	sp := k.lock(ws.ID)
	defer sp.mu.Unlock()
	t, err := k.taskBySeq(ctx, ws.ID, seq)
	if err != nil {
		return nil, err
	}
	if store.DevTaskTerminal(t.Status) {
		return nil, badState("任务 %s 已结束（%s）", label(t), t.Status)
	}
	k.event(ctx, t, "note", actor, note, nil)
	switch actor {
	case ActorMain:
		k.inform(ctx, ws.ID, ActorOrchestrator, store.InboxDecision, DecisionNote, t, fmt.Sprintf("主对话在任务 %s（%s）上答复：\n%s\n按答复重新 task_dispatch 或 task_request_fix。", label(t), t.Status, note))
	case ActorOrchestrator:
		k.inform(ctx, ws.ID, ActorMain, store.InboxDecision, noticeClarification, t, fmt.Sprintf("编排对话在任务 %s 上提了澄清：\n%s\n请和用户消掉歧义后用 task_note 答复。", label(t), note))
	}
	return t, nil
}

// Takeover 让用户接管执行对话（任务进 paused，执行对话标签可以输入；内核不再驱动它）。
func (k *Kernel) Takeover(ctx context.Context, ws *store.Workspace, taskID string) (*store.DevTask, error) {
	sp := k.lock(ws.ID)
	defer sp.mu.Unlock()
	t, err := k.task(ctx, ws.ID, taskID)
	if err != nil {
		return nil, err
	}
	if (t.Status != store.DevTaskRunning && t.Status != store.DevTaskFixing) || t.ExecutorChatID == "" {
		return nil, badState("只能接管执行中的任务（%s 现在是 %s）", label(t), t.Status)
	}
	t.PausedFrom, t.Status = t.Status, store.DevTaskPaused
	if err := k.save(ctx, t); err != nil {
		return nil, err
	}
	delete(sp.exec, t.ID)
	k.event(ctx, t, "taken_over", ActorUser, "用户接管了执行对话", nil)
	k.inform(ctx, ws.ID, ActorOrchestrator, store.InboxInfo, "taken_over", t, fmt.Sprintf("用户接管了任务 %s 的执行对话，交还前内核不驱动它。", label(t)))
	return t, nil
}

// Return 交还接管的执行对话：回到接管前的状态，内核索要报告（这一轮已交过报告就直接去验证）。
func (k *Kernel) Return(ctx context.Context, ws *store.Workspace, taskID string) (*store.DevTask, error) {
	sp := k.lock(ws.ID)
	defer sp.mu.Unlock()
	t, err := k.task(ctx, ws.ID, taskID)
	if err != nil {
		return nil, err
	}
	if t.Status != store.DevTaskPaused {
		return nil, badState("任务 %s 没有被接管（现在是 %s）", label(t), t.Status)
	}
	t.Status = t.PausedFrom
	if t.Status != store.DevTaskFixing {
		t.Status = store.DevTaskRunning
	}
	t.PausedFrom = ""
	if err := k.save(ctx, t); err != nil {
		return nil, err
	}
	k.event(ctx, t, "returned", ActorUser, "用户交还了执行对话", nil)
	k.inform(ctx, ws.ID, ActorOrchestrator, store.InboxInfo, DecisionReturned, t, fmt.Sprintf("用户交还了任务 %s 的执行对话，内核已索要报告，报告到了会重新验证。", label(t)))
	sp.exec[t.ID] = &execState{}
	if rep := parseReport(t.Report); rep != nil && rep.Round == t.Rounds && !k.chats.Busy(t.ExecutorChatID) {
		k.toVerifying(ctx, sp, ws, t)
		return t, nil
	}
	k.drive(ctx, ws, t, "用户交还了这个执行对话。先用 task_get 核对任务书；已经做完就用 task_report 交报告（写明你与用户一起做了什么），还没做完就继续做完再交。")
	return t, nil
}

// UserCanSubmit 报告用户能不能在这个对话里直接下指令：执行对话只有被接管时能，审查对话不能。
func (k *Kernel) UserCanSubmit(ctx context.Context, row *store.DevChat) error {
	switch row.Role {
	case store.DevChatRoleExecutor:
		t, err := k.st.GetDevTask(ctx, row.TaskID)
		if err == nil && t.Status == store.DevTaskPaused && t.ExecutorChatID == row.ID {
			return nil
		}
		return &Error{Code: CodeState, Msg: "执行对话由编排内核驱动：先在任务面板「接管」再输入"}
	case store.DevChatRoleReviewer:
		return &Error{Code: CodeState, Msg: "审查对话只读"}
	}
	return nil
}
