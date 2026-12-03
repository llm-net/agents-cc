package devtask

// 任务编排的 MCP 工具端点（tools.json，经 /devtask-mcp 暴露，服务器名 llmgate）：
//
//	POST /devtask-mcp   Authorization: Bearer <会话令牌>
//
// 走 internal/mcpserve（只收回环、令牌按会话签发）：带角色的对话每拉起一次签一个令牌（Launch），关进程即
// 作废（Released）；节点上的 CLI 经这个对话自己那条 SSH 连接的远程转发到这里（internal/devchat/role.go）。
// 清单按角色裁剪，越权调用答错误。令牌只授权该会话自己的工具。
//
// 每次改动性的工具调用都落任务事件（状态机里）并记审计 devtask.*（只记 id、状态与配置名，不记正文）。

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/devchat"
	"github.com/llm-net/llm-gate/firmware/internal/mcpserve"
	"github.com/llm-net/llm-gate/firmware/internal/store"
)

//go:embed tools.json
var toolsJSON []byte

var catalog = mcpserve.MustCatalog(toolsJSON)

// roleTools 是每个角色能用的工具（docs/firmware/devtask.md#mcp-工具）。
var roleTools = map[string][]string{
	store.DevChatRoleMain: {"backlog_list", "backlog_upsert", "backlog_close", "task_create", "tasks_list", "task_get", "task_update",
		"task_cancel", "task_approve", "task_note"},
	store.DevChatRoleOrchestrator: {"tasks_list", "task_get", "profiles_list", "task_dispatch", "task_request_fix", "task_accept",
		"task_block", "task_retry", "task_update", "task_cancel", "task_note"},
	store.DevChatRoleExecutor: {"task_get", "task_report"},
	store.DevChatRoleReviewer: {"task_get", "review_verdict"},
}

// mcpSession 是一段带角色的会话（一次拉起）。
type mcpSession struct {
	k      *Kernel
	token  string
	chatID string
	wsID   string
	role   string
	taskID string
}

// MCPHandler 是 /devtask-mcp 的处理器（网关按 LANOnly 挂载）。
func (k *Kernel) MCPHandler() http.Handler {
	return &mcpserve.Server{Name: devchat.MCPServerName, Catalog: catalog, Lookup: func(token string) mcpserve.Session {
		k.mu.Lock()
		defer k.mu.Unlock()
		if s := k.tokens[token]; s != nil {
			return s
		}
		return nil
	}}
}

// Launch 在带角色的对话拉起前签发令牌（devchat.RoleHooks）：主 / 编排对话要有配置；执行 / 审查对话要是任务当前的那一段。
func (k *Kernel) Launch(ctx context.Context, ws store.Workspace, row store.DevChat) (devchat.RoleLaunch, error) {
	if k.inactive(ws.ID) {
		return devchat.RoleLaunch{}, errors.New("任务编排已停止或工作空间正在删除")
	}
	readOnly := true
	switch row.Role {
	case store.DevChatRoleMain, store.DevChatRoleOrchestrator:
		profiles, err := k.st.ListDevTaskProfiles(ctx, ws.ID)
		if err != nil {
			return devchat.RoleLaunch{}, err
		}
		if roleProfile(profiles, row.Role) == nil {
			what := "主对话"
			if row.Role == store.DevChatRoleOrchestrator {
				what = "编排对话"
			}
			return devchat.RoleLaunch{}, fmt.Errorf("还没有%s配置：在工作空间的「任务编排设置」里添加", what)
		}
	case store.DevChatRoleExecutor:
		t, err := k.st.GetDevTask(ctx, row.TaskID)
		if err != nil || t.ExecutorChatID != row.ID || !occupies(t.Status) {
			return devchat.RoleLaunch{}, errors.New("这段执行对话已不是任务当前的执行者，或任务不在执行中")
		}
		readOnly = t.Kind == "research"
	case store.DevChatRoleReviewer:
		t, err := k.st.GetDevTask(ctx, row.TaskID)
		if err != nil || t.ReviewerChatID != row.ID || t.Status != store.DevTaskVerifying {
			return devchat.RoleLaunch{}, errors.New("这段审查对话已结束")
		}
	default:
		return devchat.RoleLaunch{}, fmt.Errorf("未知角色 %q", row.Role)
	}
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return devchat.RoleLaunch{}, err
	}
	token := hex.EncodeToString(buf[:])
	k.mu.Lock()
	k.tokens[token] = &mcpSession{k: k, token: token, chatID: row.ID, wsID: ws.ID, role: row.Role, taskID: row.TaskID}
	k.mu.Unlock()
	return devchat.RoleLaunch{Token: token, ReadOnly: readOnly}, nil
}

// Released 作废这一段会话的令牌（devchat.RoleHooks）。
func (k *Kernel) Released(chatID, token string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if s := k.tokens[token]; s != nil && s.chatID == chatID {
		delete(k.tokens, token)
	}
}

// Tools 按角色裁剪 tools/list。
func (s *mcpSession) Tools() []mcpserve.ToolDef {
	allowed := roleTools[s.role]
	out := make([]mcpserve.ToolDef, 0, len(allowed))
	for _, t := range catalog.Tools {
		if slices.Contains(allowed, t.Name) {
			out = append(out, t)
		}
	}
	return out
}

// toolErr 把错误交给模型（业务错误原样，其余带前缀）。
func toolErr(err error) mcpserve.Result {
	var e *Error
	if errors.As(err, &e) {
		return mcpserve.TextResult(e.Msg, true)
	}
	return mcpserve.TextResult("操作失败："+err.Error(), true)
}

func textJSON(v any) mcpserve.Result {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return toolErr(err)
	}
	return mcpserve.TextResult(string(b), false)
}

// CallTool 执行一次工具调用。
func (s *mcpSession) CallTool(ctx context.Context, name string, raw json.RawMessage) mcpserve.Result {
	if !slices.Contains(roleTools[s.role], name) {
		return mcpserve.TextResult(fmt.Sprintf("工具 %s 不属于你的角色（%s）", name, s.role), true)
	}
	ws, err := s.k.workspace(ctx, s.wsID)
	if err != nil {
		return toolErr(err)
	}
	k := s.k
	actor := s.role
	switch name {
	case "backlog_list":
		var a struct {
			IncludeClosed bool `json:"include_closed"`
		}
		if err := mcpserve.DecodeArgs(raw, &a); err != nil {
			return toolErr(invalid("参数须是 JSON 对象"))
		}
		items, err := k.st.ListDevTaskBacklog(ctx, ws.ID, a.IncludeClosed)
		if err != nil {
			return toolErr(err)
		}
		out := make([]map[string]any, 0, len(items))
		for _, b := range items {
			out = append(out, map[string]any{"id": b.ID, "kind": b.Kind, "status": b.Status, "title": b.Title, "body": b.Body, "source": b.Source})
		}
		if len(out) == 0 {
			return mcpserve.TextResult("（需求池是空的）", false)
		}
		return textJSON(out)

	case "backlog_upsert":
		var a struct {
			ID     int64  `json:"id"`
			Kind   string `json:"kind"`
			Status string `json:"status"`
			Title  string `json:"title"`
			Body   string `json:"body"`
			Source string `json:"source"`
		}
		if err := mcpserve.DecodeArgs(raw, &a); err != nil {
			return toolErr(invalid("参数须是 JSON 对象"))
		}
		if a.Status == "" {
			a.Status = store.BacklogCollecting
		}
		if len(a.Body)+len(a.Source) > 64<<10 {
			return toolErr(invalid("正文过长"))
		}
		b, err := k.st.UpsertDevTaskBacklog(ctx, store.DevTaskBacklog{ID: a.ID, WorkspaceID: ws.ID, Kind: a.Kind, Status: a.Status, Title: a.Title, Body: a.Body, Source: a.Source})
		if errors.Is(err, store.ErrNotFound) {
			return toolErr(invalid("需求池里没有条目 %d", a.ID))
		}
		if errors.Is(err, store.ErrInvalidDevTask) {
			return toolErr(invalid("kind、status 或 title 不合法"))
		}
		if err != nil {
			return toolErr(err)
		}
		k.bump(ws.ID)
		k.audit(ctx, "devtask.backlog_upsert", ws, fmt.Sprintf("需求 %d（%s，%s）", b.ID, b.Kind, b.Status))
		return mcpserve.TextResult(fmt.Sprintf("已记下需求 [%d]（%s · %s）。", b.ID, b.Kind, b.Status), false)

	case "backlog_close":
		var a struct {
			ID     int64  `json:"id"`
			Reason string `json:"reason"`
		}
		if err := mcpserve.DecodeArgs(raw, &a); err != nil {
			return toolErr(invalid("参数须是 JSON 对象"))
		}
		b, err := k.st.GetDevTaskBacklog(ctx, ws.ID, a.ID)
		if err != nil {
			return toolErr(invalid("需求池里没有条目 %d", a.ID))
		}
		b.Status = store.BacklogClosed
		if r := strings.TrimSpace(a.Reason); r != "" {
			b.Body = strings.TrimSpace(b.Body + "\n\n关闭原因：" + r)
		}
		if _, err := k.st.UpsertDevTaskBacklog(ctx, *b); err != nil {
			return toolErr(err)
		}
		k.bump(ws.ID)
		k.audit(ctx, "devtask.backlog_close", ws, fmt.Sprintf("需求 %d", b.ID))
		return mcpserve.TextResult(fmt.Sprintf("需求 [%d] 已关闭。", b.ID), false)

	case "task_create":
		var a struct {
			Kind       string  `json:"kind"`
			Title      string  `json:"title"`
			Priority   int     `json:"priority"`
			DependsOn  []int64 `json:"depends_on"`
			BacklogIDs []int64 `json:"backlog_ids"`
			Spec
		}
		if err := mcpserve.DecodeArgs(raw, &a); err != nil {
			return toolErr(invalid("参数须是 JSON 对象"))
		}
		t, err := k.CreateTask(ctx, ws, TaskInput{Kind: a.Kind, Title: a.Title, Spec: a.Spec, Priority: a.Priority, DependsOn: a.DependsOn,
			BacklogIDs: a.BacklogIDs, CreatedBy: ActorMain})
		if err != nil {
			return toolErr(err)
		}
		k.audit(ctx, "devtask.task_create", ws, fmt.Sprintf("任务 #%d（%s）", t.Seq, t.ID))
		return mcpserve.TextResult(fmt.Sprintf("已建任务 #%d，状态 ready，编排对话会决定何时派给谁。", t.Seq), false)

	case "tasks_list":
		var a struct {
			IncludeDone bool `json:"include_done"`
		}
		if err := mcpserve.DecodeArgs(raw, &a); err != nil {
			return toolErr(invalid("参数须是 JSON 对象"))
		}
		return k.toolTasksList(ctx, ws, a.IncludeDone)

	case "task_get":
		var a struct {
			Task int64 `json:"task"`
		}
		if err := mcpserve.DecodeArgs(raw, &a); err != nil {
			return toolErr(invalid("参数须是 JSON 对象"))
		}
		return s.taskGet(ctx, ws, a.Task)

	case "task_update":
		var a struct {
			Task      int64    `json:"task"`
			Title     *string  `json:"title"`
			Priority  *int     `json:"priority"`
			DependsOn *[]int64 `json:"depends_on"`
			Spec      *Spec    `json:"spec"`
		}
		if err := mcpserve.DecodeArgs(raw, &a); err != nil {
			return toolErr(invalid("参数须是 JSON 对象"))
		}
		t, err := k.UpdateTask(ctx, ws, a.Task, actor, TaskUpdate{Title: a.Title, Priority: a.Priority, DependsOn: a.DependsOn, Spec: a.Spec})
		if err != nil {
			return toolErr(err)
		}
		k.audit(ctx, "devtask.task_update", ws, fmt.Sprintf("任务 #%d（%s）", t.Seq, t.Status))
		return mcpserve.TextResult(fmt.Sprintf("任务 #%d 已更新（%s，优先级 %d）。", t.Seq, t.Status, t.Priority), false)

	case "task_cancel":
		var a struct {
			Task   int64  `json:"task"`
			Reason string `json:"reason"`
		}
		if err := mcpserve.DecodeArgs(raw, &a); err != nil {
			return toolErr(invalid("参数须是 JSON 对象"))
		}
		t, err := k.taskBySeq(ctx, ws.ID, a.Task)
		if err != nil {
			return toolErr(err)
		}
		if t, err = k.Cancel(ctx, ws, t.ID, a.Reason, actor); err != nil {
			return toolErr(err)
		}
		k.audit(ctx, "devtask.task_cancel", ws, fmt.Sprintf("任务 #%d", t.Seq))
		return mcpserve.TextResult(fmt.Sprintf("任务 #%d 已取消。", t.Seq), false)

	case "task_approve":
		var a struct {
			Task int64 `json:"task"`
		}
		if err := mcpserve.DecodeArgs(raw, &a); err != nil {
			return toolErr(invalid("参数须是 JSON 对象"))
		}
		t, err := k.taskBySeq(ctx, ws.ID, a.Task)
		if err != nil {
			return toolErr(err)
		}
		if t, err = k.Approve(ctx, ws, t.ID, actor); err != nil {
			return toolErr(err)
		}
		k.audit(ctx, "devtask.task_approve", ws, fmt.Sprintf("任务 #%d", t.Seq))
		return mcpserve.TextResult(fmt.Sprintf("已确认推送，任务 #%d 开始合入。", t.Seq), false)

	case "task_note":
		var a struct {
			Task int64  `json:"task"`
			Note string `json:"note"`
		}
		if err := mcpserve.DecodeArgs(raw, &a); err != nil {
			return toolErr(invalid("参数须是 JSON 对象"))
		}
		t, err := k.Note(ctx, ws, a.Task, a.Note, actor)
		if err != nil {
			return toolErr(err)
		}
		k.audit(ctx, "devtask.task_note", ws, fmt.Sprintf("任务 #%d（%s）", t.Seq, actor))
		return mcpserve.TextResult(fmt.Sprintf("注记已落在任务 #%d 上，对方会收到。", t.Seq), false)

	case "profiles_list":
		profiles, err := k.st.ListDevTaskProfiles(ctx, ws.ID)
		if err != nil {
			return toolErr(err)
		}
		out := []map[string]any{}
		for _, p := range profiles {
			if p.Role == store.DevTaskRoleExecutor && p.Enabled {
				out = append(out, map[string]any{"id": p.ID, "name": p.Name, "tool": p.Tool, "via_gate": p.ViaGate, "model": p.Model,
					"effort": p.Effort, "description": p.Description})
			}
		}
		if len(out) == 0 {
			return mcpserve.TextResult("（还没有启用的执行配置：请用户在「任务编排设置」里添加）", false)
		}
		return textJSON(out)

	case "task_dispatch":
		var a struct {
			Task      int64  `json:"task"`
			ProfileID string `json:"profile_id"`
			Extra     string `json:"extra"`
			Reason    string `json:"reason"`
		}
		if err := mcpserve.DecodeArgs(raw, &a); err != nil {
			return toolErr(invalid("参数须是 JSON 对象"))
		}
		t, err := k.Dispatch(ctx, ws, a.Task, a.ProfileID, a.Extra, a.Reason)
		if err != nil {
			return toolErr(err)
		}
		k.audit(ctx, "devtask.task_dispatch", ws, fmt.Sprintf("任务 #%d → 配置 %s（%s）", t.Seq, t.ProfileID, t.Status))
		return mcpserve.TextResult(fmt.Sprintf("任务 #%d 已派发，现在是 %s。", t.Seq, t.Status), false)

	case "task_request_fix":
		var a struct {
			Task     int64  `json:"task"`
			Feedback string `json:"feedback"`
		}
		if err := mcpserve.DecodeArgs(raw, &a); err != nil {
			return toolErr(invalid("参数须是 JSON 对象"))
		}
		t, err := k.RequestFix(ctx, ws, a.Task, a.Feedback)
		if err != nil {
			return toolErr(err)
		}
		k.audit(ctx, "devtask.task_request_fix", ws, fmt.Sprintf("任务 #%d 第 %d 轮", t.Seq, t.Rounds))
		return mcpserve.TextResult(fmt.Sprintf("任务 #%d 进入第 %d 轮返修（%s）。", t.Seq, t.Rounds, t.Status), false)

	case "task_accept":
		var a struct {
			Task          int64  `json:"task"`
			CommitMessage string `json:"commit_message"`
			Reason        string `json:"reason"`
		}
		if err := mcpserve.DecodeArgs(raw, &a); err != nil {
			return toolErr(invalid("参数须是 JSON 对象"))
		}
		t, err := k.Accept(ctx, ws, a.Task, a.CommitMessage, a.Reason)
		if err != nil {
			return toolErr(err)
		}
		k.audit(ctx, "devtask.task_accept", ws, fmt.Sprintf("任务 #%d（%s）", t.Seq, t.Status))
		return mcpserve.TextResult(fmt.Sprintf("任务 #%d 已通过，现在是 %s。", t.Seq, t.Status), false)

	case "task_block":
		var a struct {
			Task     int64  `json:"task"`
			Reason   string `json:"reason"`
			Question string `json:"question"`
		}
		if err := mcpserve.DecodeArgs(raw, &a); err != nil {
			return toolErr(invalid("参数须是 JSON 对象"))
		}
		t, err := k.Block(ctx, ws, a.Task, a.Reason, a.Question, actor)
		if err != nil {
			return toolErr(err)
		}
		k.audit(ctx, "devtask.task_block", ws, fmt.Sprintf("任务 #%d", t.Seq))
		return mcpserve.TextResult(fmt.Sprintf("任务 #%d 已阻塞，主对话会和用户商量。", t.Seq), false)

	case "task_retry":
		var a struct {
			Task      int64  `json:"task"`
			ProfileID string `json:"profile_id"`
		}
		if err := mcpserve.DecodeArgs(raw, &a); err != nil {
			return toolErr(invalid("参数须是 JSON 对象"))
		}
		t, err := k.taskBySeq(ctx, ws.ID, a.Task)
		if err != nil {
			return toolErr(err)
		}
		if t, err = k.Retry(ctx, ws, t.ID, a.ProfileID, actor); err != nil {
			return toolErr(err)
		}
		k.audit(ctx, "devtask.task_retry", ws, fmt.Sprintf("任务 #%d（%s）", t.Seq, t.Status))
		return mcpserve.TextResult(fmt.Sprintf("任务 #%d 重试，现在是 %s。", t.Seq, t.Status), false)

	case "task_report":
		var a struct {
			Summary       string `json:"summary"`
			Verification  string `json:"verification"`
			Assumptions   string `json:"assumptions"`
			CommitMessage string `json:"commit_message"`
		}
		if err := mcpserve.DecodeArgs(raw, &a); err != nil {
			return toolErr(invalid("参数须是 JSON 对象"))
		}
		msg, err := k.SubmitReport(ctx, ws.ID, s.taskID, s.chatID, Report{Summary: a.Summary, Verification: a.Verification,
			Assumptions: a.Assumptions, CommitMessage: a.CommitMessage})
		if err != nil {
			return toolErr(err)
		}
		return mcpserve.TextResult(msg, false)

	case "review_verdict":
		var a struct {
			Verdict  string    `json:"verdict"`
			Summary  string    `json:"summary"`
			Findings []Finding `json:"findings"`
		}
		if err := mcpserve.DecodeArgs(raw, &a); err != nil {
			return toolErr(invalid("参数须是 JSON 对象"))
		}
		msg, err := k.SubmitVerdict(ctx, ws.ID, s.taskID, s.chatID, Review{Verdict: a.Verdict, Summary: a.Summary, Findings: a.Findings})
		if err != nil {
			return toolErr(err)
		}
		return mcpserve.TextResult(msg, false)
	}
	return mcpserve.TextResult("未知工具 "+name, true)
}

// audit 记一条 devtask.* 审计（只记 id、状态与配置名）。
func (k *Kernel) audit(ctx context.Context, event string, ws *store.Workspace, detail string) {
	if err := k.st.AppendAudit(context.WithoutCancel(ctx), store.AuditEvent{Event: event, Entity: "workspace:" + ws.ID,
		Detail: fmt.Sprintf("工作空间 %s：%s", ws.Name, detail), RemoteIP: "mcp"}); err != nil {
		k.log.Warn("审计写入失败", "event", event, "error", err.Error())
	}
}

// toolTasksList 是 tasks_list 的结果。
func (k *Kernel) toolTasksList(ctx context.Context, ws *store.Workspace, includeDone bool) mcpserve.Result {
	tasks, err := k.st.ListDevTasks(ctx, ws.ID)
	if err != nil {
		return toolErr(err)
	}
	names := k.profileNames(ctx, ws.ID)
	out := []map[string]any{}
	for _, t := range tasks {
		if store.DevTaskTerminal(t.Status) && !includeDone {
			continue
		}
		m := map[string]any{"task": t.Seq, "kind": t.Kind, "title": t.Title, "status": t.Status, "priority": t.Priority, "rounds": t.Rounds}
		if t.Decision != "" {
			m["decision"] = t.Decision
		}
		if len(t.DependsOn) > 0 {
			m["depends_on"] = t.DependsOn
		}
		if t.ProfileID != "" {
			m["profile"] = names[t.ProfileID]
		}
		if t.Branch != "" {
			m["branch"] = t.Branch
		}
		if t.MergeCommit != "" {
			m["merge_commit"] = t.MergeCommit
		} else if t.HeadCommit != "" {
			m["head_commit"] = t.HeadCommit
		}
		if t.Reason != "" {
			m["reason"] = clip(t.Reason, 300)
		}
		out = append(out, m)
	}
	if len(out) == 0 {
		return mcpserve.TextResult("（没有任务）", false)
	}
	return textJSON(out)
}

func (k *Kernel) profileNames(ctx context.Context, wsID string) map[string]string {
	names := map[string]string{}
	if profiles, err := k.st.ListDevTaskProfiles(ctx, wsID); err == nil {
		for _, p := range profiles {
			names[p.ID] = p.Name
		}
	}
	return names
}

// taskGet 是 task_get：主 / 编排对话看任意任务的全部；执行者与审查者只能看自己的任务。
func (s *mcpSession) taskGet(ctx context.Context, ws *store.Workspace, seq int64) mcpserve.Result {
	k := s.k
	var t *store.DevTask
	var err error
	own := s.role == store.DevChatRoleExecutor || s.role == store.DevChatRoleReviewer
	if own {
		if t, err = k.task(ctx, ws.ID, s.taskID); err != nil {
			return toolErr(err)
		}
		if seq != 0 && seq != t.Seq {
			return toolErr(invalid("你只能看自己的任务 #%d", t.Seq))
		}
	} else if t, err = k.taskBySeq(ctx, ws.ID, seq); err != nil {
		return toolErr(err)
	}
	m := map[string]any{"task": t.Seq, "kind": t.Kind, "title": t.Title, "status": t.Status, "priority": t.Priority, "rounds": t.Rounds,
		"spec": t.Spec}
	settings, _ := k.st.GetDevTaskSettings(ctx, ws.ID)
	m["max_fix_rounds"] = settings.MaxFixRounds
	if t.Decision != "" {
		m["decision"] = t.Decision
	}
	if t.Extra != "" {
		m["extra"] = t.Extra
	}
	if t.Reason != "" {
		m["reason"] = t.Reason
	}
	if len(t.DependsOn) > 0 {
		m["depends_on"] = t.DependsOn
	}
	if t.ProfileID != "" {
		m["profile"] = k.profileNames(ctx, ws.ID)[t.ProfileID]
	}
	for key, v := range map[string]string{"branch": t.Branch, "base_branch": t.BaseBranch, "base_commit": t.BaseCommit, "head_commit": t.HeadCommit,
		"merge_commit": t.MergeCommit, "worktree": t.Worktree} {
		if v != "" {
			m[key] = v
		}
	}
	if rep := parseReport(t.Report); rep != nil {
		m["report"] = rep
	}
	if ck := parseChecks(t.Checks); ck != nil {
		if ck.Command != nil && len(ck.Command.Output) > 4000 {
			cp := *ck.Command
			cp.Output = tail(cp.Output, 4000)
			ck.Command = &cp
		}
		m["checks"] = ck
	}
	if rv := parseReview(t.Review); rv != nil && s.role != store.DevChatRoleReviewer {
		m["review"] = rv
	}
	evs, _ := k.st.ListDevTaskEvents(ctx, t.ID)
	var notes, feedback []string
	timeline := []map[string]any{}
	for _, ev := range evs {
		switch ev.Kind {
		case "note":
			notes = append(notes, actorLabel(ev.Actor)+"："+ev.Body)
		case "fix_round":
			feedback = append(feedback, ev.Body)
		}
		timeline = append(timeline, map[string]any{"at": ev.At.Format(time.RFC3339), "kind": ev.Kind, "actor": ev.Actor, "body": clip(ev.Body, 300)})
	}
	if len(notes) > 0 {
		m["notes"] = notes
	}
	if len(feedback) > 0 {
		m["feedback"] = feedback
	}
	if !own {
		if len(timeline) > 30 {
			timeline = timeline[len(timeline)-30:]
		}
		m["events"] = timeline
	}
	return textJSON(m)
}
