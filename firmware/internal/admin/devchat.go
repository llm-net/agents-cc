package admin

// 开发 / 项目工作空间的对话（internal/devchat）：终端面板里与 tmux 终端并列的对话标签。只接受 kind = dev
// 或 project 的工作空间；创作工作空间的对话在 studio.go，两边各自独立。在工作节点上拉起开发工具与终端同属
// 内网能力，读写端点恒 LANOnly。
//
//	GET    /admin/v1/workspaces/{id}/devchat                          可用工具与对话清单
//	POST   /admin/v1/workspaces/{id}/devchat/chats                    新建对话 {tool, via_gate}
//	GET    /admin/v1/workspaces/{id}/devchat/chats/{chat_id}           对话、运行态与最近的事件
//	GET    /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/wait      按 revision 陪等（?revision=&after=）
//	POST   /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/start     预先拉起 CLI（读出可选模型），不执行指令
//	POST   /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/model     换模型 {model}（CLI 报的可选模型 id）
//	POST   /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/effort    换思考强度 {effort}（当前模型可选的档位）
//	POST   /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/messages  提交一条指令 {text, images}（images 是 data URI）
//	GET    /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/images/{image_id} 指令附图（时间线显示）
//	POST   /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/interrupt 中止正在执行的一轮
//	POST   /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/stop      关掉节点上的 CLI 进程
//	POST   /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/archive   归档 / 取消归档 {archived}
//	DELETE /admin/v1/workspaces/{id}/devchat/chats/{chat_id}           删除（只删设备上的记录）
//	GET    /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/inbox     主 / 编排对话收件箱里待处理的项
//	PATCH  /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/inbox/{item_id} 改写还没取走的用户消息 {text}
//	DELETE /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/inbox/{item_id} 撤回还没取走的用户消息
//	POST   /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/reopen    重开会话（主 / 编排对话：清空原生会话 id，时间线保留）
//
// 项目工作空间任务编排的角色对话（internal/devtask）也在这里：主对话与编排对话的指令进收件箱（空闲时一轮取走全部），
// 不能归档、删除，模型与思考强度随「任务编排设置」里的配置；执行对话只有被接管时能输入；审查对话只读。
//
// §15.1：审计只记对话 id、工具与启动方式，不记指令文本。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/devchat"
	"github.com/llm-net/llm-gate/firmware/internal/devtask"
	"github.com/llm-net/llm-gate/firmware/internal/store"
)

// 审计事件名。
const (
	EventDevChatCreate    = "devchat.chat_create"
	EventDevChatDelete    = "devchat.chat_delete"
	EventDevChatArchive   = "devchat.chat_archive"
	EventDevChatModel     = "devchat.model"
	EventDevChatEffort    = "devchat.effort"
	EventDevChatMessage   = "devchat.instruction"
	EventDevChatInterrupt = "devchat.interrupt"
	EventDevChatStop      = "devchat.session_stop"
	EventDevChatInbox     = "devchat.inbox"
	EventDevChatReopen    = "devchat.reopen"
)

// devChatInitialEvents 是打开对话时带回的最近事件条数。
const devChatInitialEvents = 500

// devChatMessageBodyLimit 是提交指令的请求体上限：正文加上 base64 之后的全部附图，再留些余量。
const devChatMessageBodyLimit = devchat.MaxTextBytes + devchat.MaxPromptImageBytes*4/3 + 64<<10

// SetDevChat 注入开发 / 项目工作空间对话管理器（gatewayd 装配期调用一次）。
func (s *Server) SetDevChat(m *devchat.Manager) { s.devChat = m }

// forgetDevChats 关掉这些开发 / 项目工作空间里全部对话的 CLI 进程并丢掉运行态：对话行随工作空间级联
// 删除，节点上开着的进程不会，不收就留到空闲超时。
func (s *Server) forgetDevChats(ctx context.Context, workspaceIDs ...string) {
	if s.devChat == nil {
		return
	}
	for _, id := range workspaceIDs {
		chats, err := s.st.ListDevChats(ctx, id)
		if err != nil {
			s.log.Warn("列工作空间的对话失败", "workspace_id", id, "error", err.Error())
			continue
		}
		for _, c := range chats {
			s.devChat.Forget(ctx, c.ID)
		}
	}
}

// forgetHostDevChats 是解除纳管时的同一件事：主机上的工作空间随主机级联删除。
func (s *Server) forgetHostDevChats(ctx context.Context, hostID int64) {
	if s.devChat == nil {
		return
	}
	all, err := s.st.ListWorkspaces(ctx)
	if err != nil {
		s.log.Warn("列工作空间失败", "host_id", hostID, "error", err.Error())
		return
	}
	for _, ws := range all {
		if ws.HostID == hostID && !ws.IsStudio() {
			if ws.IsProject() {
				s.detachDevTask(ws.ID)
			}
			s.forgetDevChats(ctx, ws.ID)
		}
	}
}

type devChatToolJSON struct {
	Name  string `json:"name"`
	Label string `json:"label"`
}

type devChatJSON struct {
	ID         string     `json:"id"`
	Tool       string     `json:"tool"`
	ViaGate    bool       `json:"via_gate"`
	Title      string     `json:"title"`
	Model      string     `json:"model"`
	Effort     string     `json:"effort"`
	SessionID  string     `json:"session_id"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	ArchivedAt *time.Time `json:"archived_at"`
	Status     string     `json:"status"`
	Engine     bool       `json:"engine"`
	// Role 是任务编排里的角色（free / main / orchestrator / executor / reviewer）；TaskID 是执行 / 审查对话所属的任务。
	Role      string `json:"role"`
	TaskID    string `json:"task_id"`
	Dir       string `json:"dir"`
	ProfileID string `json:"profile_id"`
}

type devChatInboxJSON struct {
	ID        int64           `json:"id"`
	Source    string          `json:"source"`
	Category  string          `json:"category"`
	Kind      string          `json:"kind"`
	TaskID    string          `json:"task_id"`
	Body      string          `json:"body"`
	Meta      json.RawMessage `json:"meta"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}

type devChatEventJSON struct {
	ID    int64           `json:"id"`
	At    time.Time       `json:"at"`
	Kind  string          `json:"kind"`
	Title string          `json:"title"`
	Body  string          `json:"body"`
	Meta  json.RawMessage `json:"meta"`
}

type devChatPageJSON struct {
	Chat   devChatJSON        `json:"chat"`
	State  devchat.State      `json:"state"`
	Events []devChatEventJSON `json:"events"`
	// Inbox 是主 / 编排对话收件箱里待处理的项（其余对话为 null）。
	Inbox []devChatInboxJSON `json:"inbox"`
}

func (s *Server) devChatJSON(c store.DevChat) devChatJSON {
	st := s.devChat.Snapshot(c.ID)
	return devChatJSON{ID: c.ID, Tool: c.Tool, ViaGate: c.ViaGate, Title: c.Title, Model: c.Model, Effort: c.Effort, SessionID: c.SessionID,
		CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt, ArchivedAt: c.ArchivedAt, Status: st.Status, Engine: st.Engine,
		Role: c.Role, TaskID: c.TaskID, Dir: c.Dir, ProfileID: c.ProfileID}
}

// devChatInbox 是主 / 编排对话收件箱里待处理的项；别的对话为 nil。
func (s *Server) devChatInbox(ctx context.Context, c store.DevChat) ([]devChatInboxJSON, error) {
	if c.Role != store.DevChatRoleMain && c.Role != store.DevChatRoleOrchestrator {
		return nil, nil
	}
	items, err := s.devChat.Inbox(ctx, c.ID)
	if err != nil {
		return nil, err
	}
	out := make([]devChatInboxJSON, 0, len(items))
	for _, it := range items {
		out = append(out, devChatInboxJSON{ID: it.ID, Source: it.Source, Category: it.Category, Kind: it.Kind, TaskID: it.TaskID,
			Body: it.Body, Meta: rawOrNull(it.Meta), CreatedAt: it.CreatedAt, UpdatedAt: it.UpdatedAt})
	}
	return out, nil
}

// devChatRoleGuard 挡住角色对话上不允许的动作：主 / 编排对话不能归档、删除，也不在对话里换模型（随配置）；
// 执行对话只有被接管时能由用户操作；审查对话只读。允许时返回 true。
func (s *Server) devChatRoleGuard(w http.ResponseWriter, r *http.Request, c *store.DevChat, action string) bool {
	switch c.Role {
	case store.DevChatRoleMain, store.DevChatRoleOrchestrator:
		switch action {
		case "archive", "delete":
			writeError(w, http.StatusConflict, "chat_role_fixed", "主对话与编排对话常驻，不能归档或删除")
			return false
		case "model":
			writeError(w, http.StatusConflict, "chat_role_fixed", "主对话与编排对话的模型与思考强度在「任务编排设置」的配置里改")
			return false
		}
	case store.DevChatRoleExecutor, store.DevChatRoleReviewer:
		if action == "archive" || action == "delete" {
			if t, err := s.st.GetDevTask(r.Context(), c.TaskID); err == nil && !store.DevTaskTerminal(t.Status) {
				writeError(w, http.StatusConflict, "chat_role_fixed", "任务还没结束：执行与审查对话由任务编排管理")
				return false
			}
			return true
		}
		if s.devTask == nil {
			writeError(w, http.StatusServiceUnavailable, devtask.CodeUnavailable, "本进程未接入任务编排")
			return false
		}
		if err := s.devTask.UserCanSubmit(r.Context(), c); err != nil {
			s.writeDevTaskError(w, r, err)
			return false
		}
	}
	return true
}

func devChatEventsJSON(evs []store.DevChatEvent) []devChatEventJSON {
	out := make([]devChatEventJSON, 0, len(evs))
	for _, ev := range evs {
		e := devChatEventJSON{ID: ev.ID, At: ev.At, Kind: ev.Kind, Title: ev.Title, Body: ev.Body, Meta: json.RawMessage("null")}
		if ev.Meta != "" && json.Valid([]byte(ev.Meta)) {
			e.Meta = json.RawMessage(ev.Meta)
		}
		out = append(out, e)
	}
	return out
}

// devChatWorkspaceRow 取工作空间行并确认它是节点上的开发或项目工作空间（两者的对话相同，项目工作空间另有带角色的对话）。
func (s *Server) devChatWorkspaceRow(w http.ResponseWriter, r *http.Request) (*store.Workspace, bool) {
	if s.devChat == nil {
		writeError(w, http.StatusServiceUnavailable, devchat.CodeUnavailable, "本进程未接入开发工作空间对话")
		return nil, false
	}
	ws, err := s.st.GetWorkspace(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeWorkspaceError(w, r, err)
		return nil, false
	}
	if ws.IsStudio() || !ws.OnHost() {
		writeError(w, http.StatusConflict, "workspace_kind_mismatch", "这不是开发或项目工作空间")
		return nil, false
	}
	return ws, true
}

func (s *Server) devChatRow(w http.ResponseWriter, r *http.Request) (*store.Workspace, *store.DevChat, bool) {
	ws, ok := s.devChatWorkspaceRow(w, r)
	if !ok {
		return nil, nil, false
	}
	c, err := s.st.GetDevChat(r.Context(), r.PathValue("chat_id"))
	if err != nil || c.WorkspaceID != ws.ID {
		if err == nil || errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, devchat.CodeChatNotFound, "对话不存在")
		} else {
			s.internalError(w, r, err)
		}
		return nil, nil, false
	}
	return ws, c, true
}

func (s *Server) writeDevChatError(w http.ResponseWriter, r *http.Request, err error) {
	var de *devchat.Error
	if !errors.As(err, &de) {
		s.internalError(w, r, err)
		return
	}
	status := http.StatusConflict
	switch de.Code {
	case devchat.CodeInvalidInput:
		status = http.StatusBadRequest
	case devchat.CodeChatNotFound:
		status = http.StatusNotFound
	case devchat.CodeUnavailable:
		status = http.StatusServiceUnavailable
	case devchat.CodeModelFailed, devchat.CodeEffortFailed:
		status = http.StatusBadGateway
	}
	writeError(w, status, de.Code, de.Msg)
}

func (s *Server) handleDevChatList(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.devChatWorkspaceRow(w, r)
	if !ok {
		return
	}
	rows, err := s.st.ListDevChats(r.Context(), ws.ID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	tools := []devChatToolJSON{}
	for _, name := range s.devChat.ToolNames() {
		t, _ := s.devChat.Tool(name)
		tools = append(tools, devChatToolJSON{Name: t.Name, Label: t.Label})
	}
	chats := make([]devChatJSON, 0, len(rows))
	for _, c := range rows {
		chats = append(chats, s.devChatJSON(c))
	}
	writeJSON(w, http.StatusOK, struct {
		Tools []devChatToolJSON `json:"tools"`
		Chats []devChatJSON     `json:"chats"`
	}{tools, chats})
}

func (s *Server) handleDevChatCreate(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.devChatWorkspaceRow(w, r)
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
	t, ok := s.devChat.Tool(req.Tool)
	if !ok || req.ViaGate == nil {
		writeError(w, http.StatusBadRequest, devchat.CodeInvalidInput, "请选择工具与启动方式")
		return
	}
	c, err := s.st.CreateDevChat(r.Context(), ws.ID, t.Name, *req.ViaGate)
	if err != nil {
		s.writeWorkspaceError(w, r, err)
		return
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventDevChatCreate, Entity: workspaceEntity(ws.ID),
		Detail:   fmt.Sprintf("在工作空间 %s 新建对话 %s（%s，%s）", ws.Name, c.ID, t.Label, devChatVia(c.ViaGate)),
		RemoteIP: remoteIP(r)})
	writeJSON(w, http.StatusCreated, struct {
		Chat devChatJSON `json:"chat"`
	}{s.devChatJSON(*c)})
}

func devChatVia(viaGate bool) string {
	if viaGate {
		return "经 gate"
	}
	return "直接启动"
}

func (s *Server) handleDevChatGet(w http.ResponseWriter, r *http.Request) {
	_, c, ok := s.devChatRow(w, r)
	if !ok {
		return
	}
	st := s.devChat.Snapshot(c.ID)
	events, err := s.st.ListDevChatEvents(r.Context(), c.ID, 0, devChatInitialEvents)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	inbox, err := s.devChatInbox(r.Context(), *c)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, devChatPageJSON{Chat: s.devChatJSON(*c), State: st, Events: devChatEventsJSON(events), Inbox: inbox})
}

func (s *Server) handleDevChatWait(w http.ResponseWriter, r *http.Request) {
	_, c, ok := s.devChatRow(w, r)
	if !ok {
		return
	}
	revision, err1 := queryInt64(r, "revision")
	after, err2 := queryInt64(r, "after")
	if err1 != nil || err2 != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "revision 与 after 须是整数")
		return
	}
	st := s.devChat.Wait(r.Context(), c.ID, revision)
	if r.Context().Err() != nil {
		return
	}
	events, err := s.st.ListDevChatEvents(r.Context(), c.ID, after, 1000)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if fresh, err := s.st.GetDevChat(r.Context(), c.ID); err == nil {
		c = fresh
	}
	inbox, err := s.devChatInbox(r.Context(), *c)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, devChatPageJSON{Chat: s.devChatJSON(*c), State: st, Events: devChatEventsJSON(events), Inbox: inbox})
}

func (s *Server) handleDevChatStart(w http.ResponseWriter, r *http.Request) {
	ws, c, ok := s.devChatRow(w, r)
	if !ok || !s.devChatRoleGuard(w, r, c, "start") {
		return
	}
	if err := s.devChat.Start(ws, c); err != nil {
		s.writeDevChatError(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, struct {
		State devchat.State `json:"state"`
	}{s.devChat.Snapshot(c.ID)})
}

func (s *Server) handleDevChatModel(w http.ResponseWriter, r *http.Request) {
	ws, c, ok := s.devChatRow(w, r)
	if !ok || !s.devChatRoleGuard(w, r, c, "model") {
		return
	}
	var req struct {
		Model string `json:"model"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := s.devChat.SetModel(r.Context(), c, req.Model); err != nil {
		s.writeDevChatError(w, r, err)
		return
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventDevChatModel, Entity: workspaceEntity(ws.ID),
		Detail: fmt.Sprintf("把工作空间 %s 的对话 %s 换成模型 %s", ws.Name, c.ID, strings.TrimSpace(req.Model)), RemoteIP: remoteIP(r)})
	s.writeDevChatChoice(w, r, c.ID)
}

func (s *Server) handleDevChatEffort(w http.ResponseWriter, r *http.Request) {
	ws, c, ok := s.devChatRow(w, r)
	if !ok || !s.devChatRoleGuard(w, r, c, "model") {
		return
	}
	var req struct {
		Effort string `json:"effort"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := s.devChat.SetEffort(r.Context(), c, req.Effort); err != nil {
		s.writeDevChatError(w, r, err)
		return
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventDevChatEffort, Entity: workspaceEntity(ws.ID),
		Detail: fmt.Sprintf("把工作空间 %s 的对话 %s 的思考强度换成 %s", ws.Name, c.ID, strings.TrimSpace(req.Effort)), RemoteIP: remoteIP(r)})
	s.writeDevChatChoice(w, r, c.ID)
}

// writeDevChatChoice 回换模型 / 换思考强度之后的对话行与运行态。
func (s *Server) writeDevChatChoice(w http.ResponseWriter, r *http.Request, chatID string) {
	c, err := s.st.GetDevChat(r.Context(), chatID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Chat  devChatJSON   `json:"chat"`
		State devchat.State `json:"state"`
	}{s.devChatJSON(*c), s.devChat.Snapshot(c.ID)})
}

func (s *Server) handleDevChatMessage(w http.ResponseWriter, r *http.Request) {
	ws, c, ok := s.devChatRow(w, r)
	if !ok {
		return
	}
	var req struct {
		Text   string   `json:"text"`
		Images []string `json:"images"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, devChatMessageBodyLimit)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, devchat.CodeInvalidInput, fmt.Sprintf("指令连同图片超过 %d MiB", devChatMessageBodyLimit>>20))
			return
		}
		writeError(w, http.StatusBadRequest, "bad_request", "请求体不是合法的 JSON 或含未知字段")
		return
	}
	images, err := devchat.DecodeImages(req.Images)
	if err != nil {
		s.writeDevChatError(w, r, err)
		return
	}
	if c.Role == store.DevChatRoleMain || c.Role == store.DevChatRoleOrchestrator {
		// 主 / 编排对话：进收件箱（界面立刻显示为排队中），空闲时一轮取走全部。
		if _, err := s.devChat.Enqueue(r.Context(), c, devchat.InboxInput{Source: store.InboxSourceUser, Body: req.Text, Images: images}); err != nil {
			s.writeDevChatError(w, r, err)
			return
		}
		s.audit(r.Context(), store.AuditEvent{Event: EventDevChatMessage, Entity: workspaceEntity(ws.ID),
			Detail: fmt.Sprintf("向工作空间 %s 的%s %s 的收件箱放一条消息（附 %d 张图片）", ws.Name, devChatRoleLabel(c.Role), c.ID, len(images)), RemoteIP: remoteIP(r)})
		s.writeDevChatPageNow(w, r, c)
		return
	}
	if !s.devChatRoleGuard(w, r, c, "message") {
		return
	}
	if err := s.devChat.Submit(r.Context(), ws, c, devchat.Prompt{Text: req.Text, Images: images}); err != nil {
		s.writeDevChatError(w, r, err)
		return
	}
	detail := fmt.Sprintf("向工作空间 %s 的对话 %s 提交指令", ws.Name, c.ID)
	if len(images) > 0 {
		detail = fmt.Sprintf("向工作空间 %s 的对话 %s 提交指令（附 %d 张图片）", ws.Name, c.ID, len(images))
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventDevChatMessage, Entity: workspaceEntity(ws.ID), Detail: detail, RemoteIP: remoteIP(r)})
	writeJSON(w, http.StatusAccepted, struct {
		State devchat.State `json:"state"`
	}{s.devChat.Snapshot(c.ID)})
}

// handleDevChatImage 回一张指令附图。图片按 id 只增不改（URL 里带对话 id），可以长缓存；类型只会是入库时
// 嗅探过的四种位图之一。
func (s *Server) handleDevChatImage(w http.ResponseWriter, r *http.Request) {
	_, c, ok := s.devChatRow(w, r)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("image_id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "not_found", "图片不存在")
		return
	}
	img, err := s.st.GetDevChatImage(r.Context(), c.ID, id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "图片不存在")
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", img.MIME)
	h.Set("Content-Length", strconv.Itoa(len(img.Data)))
	h.Set("Cache-Control", "private, max-age=31536000, immutable")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(img.Data)
	}
}

func (s *Server) handleDevChatInterrupt(w http.ResponseWriter, r *http.Request) {
	ws, c, ok := s.devChatRow(w, r)
	if !ok || !s.devChatRoleGuard(w, r, c, "interrupt") {
		return
	}
	if err := s.devChat.Interrupt(r.Context(), c.ID); err != nil {
		writeError(w, http.StatusBadGateway, "devchat_interrupt_failed", "中止请求没有送达："+err.Error())
		return
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventDevChatInterrupt, Entity: workspaceEntity(ws.ID),
		Detail: fmt.Sprintf("中止工作空间 %s 的对话 %s", ws.Name, c.ID), RemoteIP: remoteIP(r)})
	writeJSON(w, http.StatusOK, struct {
		State devchat.State `json:"state"`
	}{s.devChat.Snapshot(c.ID)})
}

func (s *Server) handleDevChatStop(w http.ResponseWriter, r *http.Request) {
	ws, c, ok := s.devChatRow(w, r)
	if !ok || !s.devChatRoleGuard(w, r, c, "stop") {
		return
	}
	s.devChat.Stop(r.Context(), c.ID)
	s.audit(r.Context(), store.AuditEvent{Event: EventDevChatStop, Entity: workspaceEntity(ws.ID),
		Detail: fmt.Sprintf("关闭工作空间 %s 的对话 %s 的 CLI 进程", ws.Name, c.ID), RemoteIP: remoteIP(r)})
	writeJSON(w, http.StatusOK, struct {
		State devchat.State `json:"state"`
	}{s.devChat.Snapshot(c.ID)})
}

func (s *Server) handleDevChatArchive(w http.ResponseWriter, r *http.Request) {
	ws, c, ok := s.devChatRow(w, r)
	if !ok || !s.devChatRoleGuard(w, r, c, "archive") {
		return
	}
	var req struct {
		Archived bool `json:"archived"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Archived {
		s.devChat.Stop(r.Context(), c.ID)
	}
	if err := s.st.ArchiveDevChat(r.Context(), c.ID, req.Archived); err != nil {
		s.internalError(w, r, err)
		return
	}
	verb := "归档"
	if !req.Archived {
		verb = "取消归档"
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventDevChatArchive, Entity: workspaceEntity(ws.ID),
		Detail: fmt.Sprintf("%s工作空间 %s 的对话 %s", verb, ws.Name, c.ID), RemoteIP: remoteIP(r)})
	c, err := s.st.GetDevChat(r.Context(), c.ID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Chat devChatJSON `json:"chat"`
	}{s.devChatJSON(*c)})
}

func (s *Server) handleDevChatDelete(w http.ResponseWriter, r *http.Request) {
	ws, c, ok := s.devChatRow(w, r)
	if !ok || !s.devChatRoleGuard(w, r, c, "delete") {
		return
	}
	s.devChat.Forget(r.Context(), c.ID)
	if err := s.st.DeleteDevChat(r.Context(), c.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.internalError(w, r, err)
		return
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventDevChatDelete, Entity: workspaceEntity(ws.ID),
		Detail: fmt.Sprintf("删除工作空间 %s 的对话 %s（%s）", ws.Name, c.ID, c.Tool), RemoteIP: remoteIP(r)})
	w.WriteHeader(http.StatusNoContent)
}

func devChatRoleLabel(role string) string {
	switch role {
	case store.DevChatRoleMain:
		return "主对话"
	case store.DevChatRoleOrchestrator:
		return "编排对话"
	case store.DevChatRoleExecutor:
		return "执行对话"
	case store.DevChatRoleReviewer:
		return "审查对话"
	}
	return "对话"
}

// writeDevChatPageNow 回对话此刻的行、运行态与收件箱（不带事件：页面按陪等取）。
func (s *Server) writeDevChatPageNow(w http.ResponseWriter, r *http.Request, c *store.DevChat) {
	if fresh, err := s.st.GetDevChat(r.Context(), c.ID); err == nil {
		c = fresh
	}
	inbox, err := s.devChatInbox(r.Context(), *c)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, devChatPageJSON{Chat: s.devChatJSON(*c), State: s.devChat.Snapshot(c.ID), Events: []devChatEventJSON{}, Inbox: inbox})
}

func (s *Server) handleDevChatInbox(w http.ResponseWriter, r *http.Request) {
	_, c, ok := s.devChatRow(w, r)
	if !ok {
		return
	}
	if c.Role != store.DevChatRoleMain && c.Role != store.DevChatRoleOrchestrator {
		writeError(w, http.StatusNotFound, devchat.CodeChatNotFound, "这个对话没有收件箱")
		return
	}
	inbox, err := s.devChatInbox(r.Context(), *c)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Inbox []devChatInboxJSON `json:"inbox"`
	}{inbox})
}

// inboxItemID 取路径里的收件箱项 id。
func inboxItemID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("item_id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, devchat.CodeInboxGone, "这条消息已被取走或不存在")
		return 0, false
	}
	return id, true
}

func (s *Server) handleDevChatInboxWithdraw(w http.ResponseWriter, r *http.Request) {
	ws, c, ok := s.devChatRow(w, r)
	if !ok {
		return
	}
	id, ok := inboxItemID(w, r)
	if !ok {
		return
	}
	if err := s.devChat.WithdrawInbox(r.Context(), c, id); err != nil {
		s.writeDevChatError(w, r, err)
		return
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventDevChatInbox, Entity: workspaceEntity(ws.ID),
		Detail: fmt.Sprintf("撤回工作空间 %s 的%s %s 收件箱里的消息 %d", ws.Name, devChatRoleLabel(c.Role), c.ID, id), RemoteIP: remoteIP(r)})
	s.handleDevChatInbox(w, r)
}

func (s *Server) handleDevChatInboxRewrite(w http.ResponseWriter, r *http.Request) {
	ws, c, ok := s.devChatRow(w, r)
	if !ok {
		return
	}
	id, ok := inboxItemID(w, r)
	if !ok {
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := s.devChat.RewriteInbox(r.Context(), c, id, req.Text); err != nil {
		s.writeDevChatError(w, r, err)
		return
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventDevChatInbox, Entity: workspaceEntity(ws.ID),
		Detail: fmt.Sprintf("改写工作空间 %s 的%s %s 收件箱里的消息 %d", ws.Name, devChatRoleLabel(c.Role), c.ID, id), RemoteIP: remoteIP(r)})
	s.handleDevChatInbox(w, r)
}

// handleDevChatReopen 重开主 / 编排对话的会话：关进程、清空原生会话 id，下一轮开新会话（事实以需求池与任务表为准）。
func (s *Server) handleDevChatReopen(w http.ResponseWriter, r *http.Request) {
	ws, c, ok := s.devChatRow(w, r)
	if !ok {
		return
	}
	if c.Role != store.DevChatRoleMain && c.Role != store.DevChatRoleOrchestrator {
		writeError(w, http.StatusConflict, "chat_role_fixed", "只有主对话与编排对话能重开会话")
		return
	}
	if err := s.devChat.Reopen(r.Context(), c); err != nil {
		s.writeDevChatError(w, r, err)
		return
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventDevChatReopen, Entity: workspaceEntity(ws.ID),
		Detail: fmt.Sprintf("重开工作空间 %s 的%s %s 的会话", ws.Name, devChatRoleLabel(c.Role), c.ID), RemoteIP: remoteIP(r)})
	s.writeDevChatChoice(w, r, c.ID)
}
