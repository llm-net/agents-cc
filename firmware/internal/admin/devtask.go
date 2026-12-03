package admin

// 项目工作空间的任务编排（internal/devtask，docs/firmware/devtask.md）：设置、主 / 编排 / 执行 / 审查配置、
// 需求池、任务与任务上的动作。主对话与编排对话仍走 devchat 端点（devchat.go），只多收件箱与重开会话。只接受
// 项目工作空间（开发 / 创作工作空间答 409 workspace_kind_mismatch）；在工作节点上建 worktree、拉起开发工具、推送都属
// 内网能力，读写端点恒 LANOnly。
//
//	GET    /admin/v1/workspaces/{id}/devtask                                  就绪情况、设置、配置、可选工具、revision
//	GET    /admin/v1/workspaces/{id}/devtask/settings                         编排设置
//	PUT    /admin/v1/workspaces/{id}/devtask/settings                         改编排设置
//	GET    /admin/v1/workspaces/{id}/devtask/profiles                         配置清单
//	POST   /admin/v1/workspaces/{id}/devtask/profiles                         新建配置
//	POST   /admin/v1/workspaces/{id}/devtask/profiles/models                  读取可选模型 {tool, via_gate}（在节点上拉一次 CLI）
//	PATCH  /admin/v1/workspaces/{id}/devtask/profiles/{profile_id}            改配置
//	DELETE /admin/v1/workspaces/{id}/devtask/profiles/{profile_id}            删配置
//	GET    /admin/v1/workspaces/{id}/devtask/backlog                          需求池
//	GET    /admin/v1/workspaces/{id}/devtask/tasks                            任务清单
//	GET    /admin/v1/workspaces/{id}/devtask/tasks/{task_id}                  任务详情与事件时间线
//	POST   /admin/v1/workspaces/{id}/devtask/tasks/{task_id}/cancel           取消 {reason}
//	POST   /admin/v1/workspaces/{id}/devtask/tasks/{task_id}/approve          批准推送
//	POST   /admin/v1/workspaces/{id}/devtask/tasks/{task_id}/retry            重派 / 重试 {profile_id?}
//	POST   /admin/v1/workspaces/{id}/devtask/tasks/{task_id}/takeover         接管执行对话
//	POST   /admin/v1/workspaces/{id}/devtask/tasks/{task_id}/return           交还执行对话
//	GET    /admin/v1/workspaces/{id}/devtask/wait?revision=                   任务、需求池、收件箱合一的 revision，陪等 25 秒
//
// §15.1：审计 devtask.* 只记 id、状态与配置名，不记任务书、报告、反馈等正文。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/devchat"
	"github.com/llm-net/llm-gate/firmware/internal/devtask"
	"github.com/llm-net/llm-gate/firmware/internal/store"
)

// 审计事件名。
const (
	EventDevTaskSettings      = "devtask.settings"
	EventDevTaskProfileCreate = "devtask.profile_create"
	EventDevTaskProfileUpdate = "devtask.profile_update"
	EventDevTaskProfileDelete = "devtask.profile_delete"
	EventDevTaskCancel        = "devtask.task_cancel"
	EventDevTaskApprove       = "devtask.task_approve"
	EventDevTaskRetry         = "devtask.task_retry"
	EventDevTaskTakeover      = "devtask.task_takeover"
	EventDevTaskReturn        = "devtask.task_return"
)

// SetDevTask 注入任务编排内核（gatewayd 装配期调用一次）。
func (s *Server) SetDevTask(k *devtask.Kernel) { s.devTask = k }

// detachDevTask 在关一个项目工作空间的对话进程之前摘下任务编排：之后它的对话回调不理（关进程引起的中止不再触发续接）。
func (s *Server) detachDevTask(wsID string) {
	if s.devTask != nil {
		s.devTask.Detach(wsID)
	}
}

// forgetDevTask 在删项目工作空间前尽力收节点上的 worktree 与任务分支（行随级联删除）。
func (s *Server) forgetDevTask(ctx context.Context, ws *store.Workspace) {
	if s.devTask == nil {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	s.devTask.ForgetWorkspace(cctx, ws)
}

type devTaskSettingsJSON struct {
	PrepareCmd      string    `json:"prepare_cmd"`
	CheckCmd        string    `json:"check_cmd"`
	CheckTimeoutSec int       `json:"check_timeout_sec"`
	PushPolicy      string    `json:"push_policy"`
	MaxRunning      int       `json:"max_running"`
	MaxFixRounds    int       `json:"max_fix_rounds"`
	UpdatedAt       time.Time `json:"updated_at"`
}

func devTaskSettingsOut(st store.DevTaskSettings) devTaskSettingsJSON {
	return devTaskSettingsJSON{PrepareCmd: st.PrepareCmd, CheckCmd: st.CheckCmd, CheckTimeoutSec: int(st.CheckTimeout / time.Second),
		PushPolicy: st.PushPolicy, MaxRunning: st.MaxRunning, MaxFixRounds: st.MaxFixRounds, UpdatedAt: st.UpdatedAt}
}

type devTaskProfileJSON struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Role        string    `json:"role"`
	Tool        string    `json:"tool"`
	ViaGate     bool      `json:"via_gate"`
	Model       string    `json:"model"`
	Effort      string    `json:"effort"`
	Description string    `json:"description"`
	Enabled     bool      `json:"enabled"`
	Sort        int       `json:"sort"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func devTaskProfileOut(p store.DevTaskProfile) devTaskProfileJSON {
	return devTaskProfileJSON{ID: p.ID, Name: p.Name, Role: p.Role, Tool: p.Tool, ViaGate: p.ViaGate, Model: p.Model, Effort: p.Effort,
		Description: p.Description, Enabled: p.Enabled, Sort: p.Sort, CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt}
}

type devTaskBacklogJSON struct {
	ID        int64     `json:"id"`
	Kind      string    `json:"kind"`
	Status    string    `json:"status"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	Source    string    `json:"source"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type devTaskJSON struct {
	ID             string     `json:"id"`
	Seq            int64      `json:"seq"`
	Kind           string     `json:"kind"`
	Title          string     `json:"title"`
	Status         string     `json:"status"`
	Decision       string     `json:"decision"`
	Priority       int        `json:"priority"`
	DependsOn      []int64    `json:"depends_on"`
	BacklogIDs     []int64    `json:"backlog_ids"`
	ProfileID      string     `json:"profile_id"`
	ProfileName    string     `json:"profile_name"`
	ExecutorChatID string     `json:"executor_chat_id"`
	ReviewerChatID string     `json:"reviewer_chat_id"`
	BaseBranch     string     `json:"base_branch"`
	Branch         string     `json:"branch"`
	Worktree       string     `json:"worktree"`
	BaseCommit     string     `json:"base_commit"`
	HeadCommit     string     `json:"head_commit"`
	MergeCommit    string     `json:"merge_commit"`
	Rounds         int        `json:"rounds"`
	Approved       bool       `json:"approved"`
	Reason         string     `json:"reason"`
	CreatedBy      string     `json:"created_by"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	StartedAt      *time.Time `json:"started_at"`
	FinishedAt     *time.Time `json:"finished_at"`
	// Passed / Verdict 是最近一次检查与审查的结论（列表显示用；没有为空）。
	ChecksPassed *bool  `json:"checks_passed"`
	Verdict      string `json:"verdict"`
}

type devTaskDetailJSON struct {
	devTaskJSON
	Spec          string             `json:"spec"`
	Scope         []string           `json:"scope"`
	Forbidden     []string           `json:"forbidden"`
	Extra         string             `json:"extra"`
	Feedback      string             `json:"feedback"`
	CommitMessage string             `json:"commit_message"`
	Report        json.RawMessage    `json:"report"`
	Checks        json.RawMessage    `json:"checks"`
	Review        json.RawMessage    `json:"review"`
	Events        []devTaskEventJSON `json:"events"`
	Chats         []devChatJSON      `json:"chats"`
}

type devTaskEventJSON struct {
	ID    int64           `json:"id"`
	At    time.Time       `json:"at"`
	Kind  string          `json:"kind"`
	Actor string          `json:"actor"`
	Body  string          `json:"body"`
	Meta  json.RawMessage `json:"meta"`
}

func rawOrNull(s string) json.RawMessage {
	if s == "" || !json.Valid([]byte(s)) {
		return json.RawMessage("null")
	}
	return json.RawMessage(s)
}

func nonNil[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}

func devTaskOut(t store.DevTask, names map[string]string) devTaskJSON {
	out := devTaskJSON{ID: t.ID, Seq: t.Seq, Kind: t.Kind, Title: t.Title, Status: t.Status, Decision: t.Decision, Priority: t.Priority,
		DependsOn: nonNil(t.DependsOn), BacklogIDs: nonNil(t.BacklogIDs), ProfileID: t.ProfileID, ProfileName: names[t.ProfileID],
		ExecutorChatID: t.ExecutorChatID, ReviewerChatID: t.ReviewerChatID, BaseBranch: t.BaseBranch, Branch: t.Branch, Worktree: t.Worktree,
		BaseCommit: t.BaseCommit, HeadCommit: t.HeadCommit, MergeCommit: t.MergeCommit, Rounds: t.Rounds, Approved: t.Approved, Reason: t.Reason,
		CreatedBy: t.CreatedBy, CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt, StartedAt: t.StartedAt, FinishedAt: t.FinishedAt}
	var ck struct {
		Round  int  `json:"round"`
		Passed bool `json:"passed"`
	}
	if t.Checks != "" && json.Unmarshal([]byte(t.Checks), &ck) == nil && ck.Round == t.Rounds {
		out.ChecksPassed = &ck.Passed
	}
	var rv struct {
		Round   int    `json:"round"`
		Verdict string `json:"verdict"`
	}
	if t.Review != "" && json.Unmarshal([]byte(t.Review), &rv) == nil && rv.Round == t.Rounds {
		out.Verdict = rv.Verdict
	}
	return out
}

// devTaskWorkspace 取工作空间行并确认它是节点上的项目工作空间、本进程接了任务编排；任务编排只在项目工作空间里，
// 开发 / 创作工作空间答 409 workspace_kind_mismatch。
func (s *Server) devTaskWorkspace(w http.ResponseWriter, r *http.Request) (*store.Workspace, bool) {
	if s.devTask == nil || s.devChat == nil {
		writeError(w, http.StatusServiceUnavailable, devtask.CodeUnavailable, "本进程未接入任务编排")
		return nil, false
	}
	ws, ok := s.devChatWorkspaceRow(w, r)
	if !ok {
		return nil, false
	}
	if !ws.IsProject() {
		writeError(w, http.StatusConflict, "workspace_kind_mismatch", "任务编排只在项目工作空间里")
		return nil, false
	}
	return ws, true
}

func (s *Server) writeDevTaskError(w http.ResponseWriter, r *http.Request, err error) {
	var de *devtask.Error
	if !errors.As(err, &de) {
		var ce *devchat.Error
		if errors.As(err, &ce) {
			s.writeDevChatError(w, r, err)
			return
		}
		s.internalError(w, r, err)
		return
	}
	status := http.StatusConflict
	switch de.Code {
	case devtask.CodeInvalid:
		status = http.StatusBadRequest
	case devtask.CodeNotFound:
		status = http.StatusNotFound
	case devtask.CodeUnavailable:
		status = http.StatusServiceUnavailable
	}
	writeError(w, status, de.Code, de.Msg)
}

func (s *Server) devTaskProfileNames(ctx context.Context, wsID string) map[string]string {
	names := map[string]string{}
	if profiles, err := s.devTask.Profiles(ctx, wsID); err == nil {
		for _, p := range profiles {
			names[p.ID] = p.Name
		}
	}
	return names
}

func (s *Server) handleDevTaskOverview(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.devTaskWorkspace(w, r)
	if !ok {
		return
	}
	rev := s.devTask.Revision(ws.ID)
	ready, err := s.devTask.Ready(r.Context(), ws)
	if err != nil {
		s.writeDevTaskError(w, r, err)
		return
	}
	settings, err := s.devTask.Settings(r.Context(), ws.ID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	profiles, err := s.devTask.Profiles(r.Context(), ws.ID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	pj := make([]devTaskProfileJSON, 0, len(profiles))
	for _, p := range profiles {
		pj = append(pj, devTaskProfileOut(p))
	}
	tools := []devChatToolJSON{}
	for _, name := range s.devChat.ToolNames() {
		t, _ := s.devChat.Tool(name)
		tools = append(tools, devChatToolJSON{Name: t.Name, Label: t.Label})
	}
	writeJSON(w, http.StatusOK, struct {
		Revision  int64                `json:"revision"`
		Readiness devtask.Readiness    `json:"readiness"`
		Settings  devTaskSettingsJSON  `json:"settings"`
		Profiles  []devTaskProfileJSON `json:"profiles"`
		Tools     []devChatToolJSON    `json:"tools"`
	}{rev, ready, devTaskSettingsOut(settings), pj, tools})
}

func (s *Server) handleDevTaskSettingsGet(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.devTaskWorkspace(w, r)
	if !ok {
		return
	}
	st, err := s.devTask.Settings(r.Context(), ws.ID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Settings devTaskSettingsJSON `json:"settings"`
	}{devTaskSettingsOut(st)})
}

func (s *Server) handleDevTaskSettingsPut(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.devTaskWorkspace(w, r)
	if !ok {
		return
	}
	var req struct {
		PrepareCmd      string `json:"prepare_cmd"`
		CheckCmd        string `json:"check_cmd"`
		CheckTimeoutSec int    `json:"check_timeout_sec"`
		PushPolicy      string `json:"push_policy"`
		MaxRunning      int    `json:"max_running"`
		MaxFixRounds    int    `json:"max_fix_rounds"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	st := store.DevTaskSettings{PrepareCmd: req.PrepareCmd, CheckCmd: req.CheckCmd, CheckTimeout: time.Duration(req.CheckTimeoutSec) * time.Second,
		PushPolicy: req.PushPolicy, MaxRunning: req.MaxRunning, MaxFixRounds: req.MaxFixRounds}
	if err := s.devTask.SaveSettings(r.Context(), ws, st); err != nil {
		s.writeDevTaskError(w, r, err)
		return
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventDevTaskSettings, Entity: workspaceEntity(ws.ID),
		Detail:   fmt.Sprintf("改工作空间 %s 的任务编排设置（推送策略 %s，并发上限 %d，返修上限 %d）", ws.Name, req.PushPolicy, req.MaxRunning, req.MaxFixRounds),
		RemoteIP: remoteIP(r)})
	s.handleDevTaskSettingsGet(w, r)
}

func (s *Server) handleDevTaskProfiles(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.devTaskWorkspace(w, r)
	if !ok {
		return
	}
	profiles, err := s.devTask.Profiles(r.Context(), ws.ID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	out := make([]devTaskProfileJSON, 0, len(profiles))
	for _, p := range profiles {
		out = append(out, devTaskProfileOut(p))
	}
	writeJSON(w, http.StatusOK, struct {
		Profiles []devTaskProfileJSON `json:"profiles"`
	}{out})
}

type devTaskProfileReq struct {
	Name        string `json:"name"`
	Role        string `json:"role"`
	Tool        string `json:"tool"`
	ViaGate     *bool  `json:"via_gate"`
	Model       string `json:"model"`
	Effort      string `json:"effort"`
	Description string `json:"description"`
	Enabled     *bool  `json:"enabled"`
	Sort        int    `json:"sort"`
}

func (req devTaskProfileReq) profile() store.DevTaskProfile {
	p := store.DevTaskProfile{Name: req.Name, Role: req.Role, Tool: req.Tool, ViaGate: true, Model: strings.TrimSpace(req.Model),
		Effort: strings.TrimSpace(req.Effort), Description: req.Description, Enabled: true, Sort: req.Sort}
	if req.ViaGate != nil {
		p.ViaGate = *req.ViaGate
	}
	if req.Enabled != nil {
		p.Enabled = *req.Enabled
	}
	return p
}

func (s *Server) handleDevTaskProfileCreate(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.devTaskWorkspace(w, r)
	if !ok {
		return
	}
	var req devTaskProfileReq
	if !decodeJSON(w, r, &req) {
		return
	}
	p, err := s.devTask.CreateProfile(r.Context(), ws, req.profile())
	if err != nil {
		s.writeDevTaskError(w, r, err)
		return
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventDevTaskProfileCreate, Entity: workspaceEntity(ws.ID),
		Detail: fmt.Sprintf("在工作空间 %s 新建%s配置「%s」（%s，%s）", ws.Name, p.Role, p.Name, p.Tool, devChatVia(p.ViaGate)), RemoteIP: remoteIP(r)})
	writeJSON(w, http.StatusCreated, struct {
		Profile devTaskProfileJSON `json:"profile"`
	}{devTaskProfileOut(*p)})
}

func (s *Server) handleDevTaskProfileUpdate(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.devTaskWorkspace(w, r)
	if !ok {
		return
	}
	var req devTaskProfileReq
	if !decodeJSON(w, r, &req) {
		return
	}
	p := req.profile()
	p.ID = r.PathValue("profile_id")
	saved, err := s.devTask.UpdateProfile(r.Context(), ws, p)
	if err != nil {
		s.writeDevTaskError(w, r, err)
		return
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventDevTaskProfileUpdate, Entity: workspaceEntity(ws.ID),
		Detail: fmt.Sprintf("改工作空间 %s 的%s配置「%s」（%s，%s）", ws.Name, saved.Role, saved.Name, saved.Tool, devChatVia(saved.ViaGate)), RemoteIP: remoteIP(r)})
	writeJSON(w, http.StatusOK, struct {
		Profile devTaskProfileJSON `json:"profile"`
	}{devTaskProfileOut(*saved)})
}

func (s *Server) handleDevTaskProfileDelete(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.devTaskWorkspace(w, r)
	if !ok {
		return
	}
	id := r.PathValue("profile_id")
	if err := s.devTask.DeleteProfile(r.Context(), ws, id); err != nil {
		s.writeDevTaskError(w, r, err)
		return
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventDevTaskProfileDelete, Entity: workspaceEntity(ws.ID),
		Detail: fmt.Sprintf("删除工作空间 %s 的配置 %s", ws.Name, id), RemoteIP: remoteIP(r)})
	w.WriteHeader(http.StatusNoContent)
}

// handleDevTaskModels 在节点上按工具与启动方式拉一次 CLI 读出可选模型（与对话里的模型选择同一来源）。
func (s *Server) handleDevTaskModels(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.devTaskWorkspace(w, r)
	if !ok {
		return
	}
	var req struct {
		Tool    string `json:"tool"`
		ViaGate *bool  `json:"via_gate"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.ViaGate == nil {
		writeError(w, http.StatusBadRequest, devtask.CodeInvalid, "请选择工具与启动方式")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	models, err := s.devTask.ProbeModels(ctx, ws, req.Tool, *req.ViaGate)
	if err != nil {
		var de *devchat.Error
		if errors.As(err, &de) {
			s.writeDevChatError(w, r, err)
			return
		}
		writeError(w, http.StatusBadGateway, "probe_failed", "读取可选模型失败："+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Models []devchat.Model `json:"models"`
	}{models})
}

func (s *Server) devTaskBacklogOut(ctx context.Context, wsID string) ([]devTaskBacklogJSON, error) {
	items, err := s.devTask.Backlog(ctx, wsID)
	if err != nil {
		return nil, err
	}
	out := make([]devTaskBacklogJSON, 0, len(items))
	for _, b := range items {
		out = append(out, devTaskBacklogJSON{ID: b.ID, Kind: b.Kind, Status: b.Status, Title: b.Title, Body: b.Body, Source: b.Source,
			CreatedAt: b.CreatedAt, UpdatedAt: b.UpdatedAt})
	}
	return out, nil
}

func (s *Server) handleDevTaskBacklog(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.devTaskWorkspace(w, r)
	if !ok {
		return
	}
	out, err := s.devTaskBacklogOut(r.Context(), ws.ID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Backlog []devTaskBacklogJSON `json:"backlog"`
	}{out})
}

func (s *Server) devTasksOut(ctx context.Context, wsID string) ([]devTaskJSON, error) {
	tasks, err := s.devTask.Tasks(ctx, wsID)
	if err != nil {
		return nil, err
	}
	names := s.devTaskProfileNames(ctx, wsID)
	out := make([]devTaskJSON, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, devTaskOut(t, names))
	}
	return out, nil
}

func (s *Server) handleDevTaskList(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.devTaskWorkspace(w, r)
	if !ok {
		return
	}
	rev := s.devTask.Revision(ws.ID)
	out, err := s.devTasksOut(r.Context(), ws.ID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Revision int64         `json:"revision"`
		Tasks    []devTaskJSON `json:"tasks"`
	}{rev, out})
}

// handleDevTaskWait 陪等空间的 revision 变化（任务、需求池、收件箱合一），回任务清单、需求池与两个角色对话的待处理数。
func (s *Server) handleDevTaskWait(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.devTaskWorkspace(w, r)
	if !ok {
		return
	}
	revision, err := queryInt64(r, "revision")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "revision 须是整数")
		return
	}
	rev := s.devTask.Wait(r.Context(), ws.ID, revision)
	if r.Context().Err() != nil {
		return
	}
	tasks, err := s.devTasksOut(r.Context(), ws.ID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	backlog, err := s.devTaskBacklogOut(r.Context(), ws.ID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	pending := map[string]int{}
	chats := map[string]devTaskRoleChatJSON{}
	for _, role := range []string{store.DevChatRoleMain, store.DevChatRoleOrchestrator} {
		if row, err := s.st.GetDevChatByRole(r.Context(), ws.ID, role); err == nil {
			if items, err := s.devChat.Inbox(r.Context(), row.ID); err == nil {
				pending[role] = len(items)
			}
			st := s.devChat.Snapshot(row.ID)
			chats[role] = devTaskRoleChatJSON{ID: row.ID, Status: st.Status, Engine: st.Engine}
		}
	}
	writeJSON(w, http.StatusOK, struct {
		Revision int64                          `json:"revision"`
		Tasks    []devTaskJSON                  `json:"tasks"`
		Backlog  []devTaskBacklogJSON           `json:"backlog"`
		Inbox    map[string]int                 `json:"inbox"`
		Chats    map[string]devTaskRoleChatJSON `json:"chats"`
	}{rev, tasks, backlog, pending, chats})
}

// devTaskRoleChatJSON 是主 / 编排对话此刻的运行态（固定标签上的状态点；一轮开始取收件箱与一轮结束都会让 revision 变）。
type devTaskRoleChatJSON struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Engine bool   `json:"engine"`
}

func (s *Server) handleDevTaskGet(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.devTaskWorkspace(w, r)
	if !ok {
		return
	}
	t, evs, err := s.devTask.Task(r.Context(), ws.ID, r.PathValue("task_id"))
	if err != nil {
		s.writeDevTaskError(w, r, err)
		return
	}
	s.writeDevTaskDetail(w, r, ws, t, evs)
}

func (s *Server) writeDevTaskDetail(w http.ResponseWriter, r *http.Request, ws *store.Workspace, t *store.DevTask, evs []store.DevTaskEvent) {
	if evs == nil {
		var err error
		if _, evs, err = s.devTask.Task(r.Context(), ws.ID, t.ID); err != nil {
			s.internalError(w, r, err)
			return
		}
	}
	out := devTaskDetailJSON{devTaskJSON: devTaskOut(*t, s.devTaskProfileNames(r.Context(), ws.ID)), Spec: t.Spec, Scope: nonNil(t.Scope),
		Forbidden: nonNil(t.Forbidden), Extra: t.Extra, Feedback: t.Feedback, CommitMessage: t.CommitMessage, Report: rawOrNull(t.Report),
		Checks: rawOrNull(t.Checks), Review: rawOrNull(t.Review), Events: []devTaskEventJSON{}, Chats: []devChatJSON{}}
	for _, ev := range evs {
		out.Events = append(out.Events, devTaskEventJSON{ID: ev.ID, At: ev.At, Kind: ev.Kind, Actor: ev.Actor, Body: ev.Body, Meta: rawOrNull(ev.Meta)})
	}
	if chats, err := s.st.ListDevChatsByTask(r.Context(), t.ID); err == nil {
		for _, c := range chats {
			out.Chats = append(out.Chats, s.devChatJSON(c))
		}
	}
	writeJSON(w, http.StatusOK, struct {
		Task devTaskDetailJSON `json:"task"`
	}{out})
}

// devTaskAction 是任务上的动作端点的公共部分：跑动作、记审计、回任务详情。
func (s *Server) devTaskAction(w http.ResponseWriter, r *http.Request, event, verb string, act func(ctx context.Context, ws *store.Workspace, id string) (*store.DevTask, error)) {
	ws, ok := s.devTaskWorkspace(w, r)
	if !ok {
		return
	}
	t, err := act(r.Context(), ws, r.PathValue("task_id"))
	if err != nil {
		s.writeDevTaskError(w, r, err)
		return
	}
	s.audit(r.Context(), store.AuditEvent{Event: event, Entity: workspaceEntity(ws.ID),
		Detail: fmt.Sprintf("%s工作空间 %s 的任务 #%d（%s，现在是 %s）", verb, ws.Name, t.Seq, t.ID, t.Status), RemoteIP: remoteIP(r)})
	s.writeDevTaskDetail(w, r, ws, t, nil)
}

func (s *Server) handleDevTaskCancel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
	}
	if !decodeJSONOptional(w, r, &req) {
		return
	}
	s.devTaskAction(w, r, EventDevTaskCancel, "取消", func(ctx context.Context, ws *store.Workspace, id string) (*store.DevTask, error) {
		return s.devTask.Cancel(ctx, ws, id, req.Reason, devtask.ActorUser)
	})
}

func (s *Server) handleDevTaskApprove(w http.ResponseWriter, r *http.Request) {
	s.devTaskAction(w, r, EventDevTaskApprove, "批准推送", func(ctx context.Context, ws *store.Workspace, id string) (*store.DevTask, error) {
		return s.devTask.Approve(ctx, ws, id, devtask.ActorUser)
	})
}

func (s *Server) handleDevTaskRetry(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProfileID string `json:"profile_id"`
	}
	if !decodeJSONOptional(w, r, &req) {
		return
	}
	s.devTaskAction(w, r, EventDevTaskRetry, "重派", func(ctx context.Context, ws *store.Workspace, id string) (*store.DevTask, error) {
		return s.devTask.Retry(ctx, ws, id, strings.TrimSpace(req.ProfileID), devtask.ActorUser)
	})
}

func (s *Server) handleDevTaskTakeover(w http.ResponseWriter, r *http.Request) {
	s.devTaskAction(w, r, EventDevTaskTakeover, "接管", s.devTask.Takeover)
}

func (s *Server) handleDevTaskReturn(w http.ResponseWriter, r *http.Request) {
	s.devTaskAction(w, r, EventDevTaskReturn, "交还", s.devTask.Return)
}
