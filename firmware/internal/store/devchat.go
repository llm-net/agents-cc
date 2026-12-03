package store

// 开发 / 项目工作空间的对话仓储（internal/devchat；「智能体 → 工作空间」里 kind = dev / project 的空间）。与创作
// 工作空间的 studio_* 各自独立。约定同 repo.go：context 化、未命中 → ErrNotFound、时间入库经
// fmtTime；语句不多，直接走 s.db（同 mediajobs.go）。
//
//   - 对话（devchat_chats）：新建时选定工具与启动方式（经 gate / 直接），之后不改；模型与思考强度
//     随时可换（每轮之间）；CLI 自己的会话 id 在第一轮之后记下，会话本体落在工作节点上。可归档（只能查看）、
//     可删（只删设备上的记录）。
//   - 事件（devchat_events）：时间线的显示缓存，id 单调递增，页面按 id 陪等新事件。
//   - 图片（devchat_images）：随指令附上的图片的显示副本，user 事件的 meta.images 按 id 引用；随对话级联删除。
//   - 角色（role）：free 是普通对话；main / orchestrator / executor / reviewer 是项目工作空间任务编排（internal/devtask）的
//     主对话、编排对话、执行对话与审查对话，main / orchestrator 每空间恒一个（唯一索引）。收件箱
//     （devchat_inbox，devchat_inbox.go）只属于主对话与编排对话。
//
// 表里没有凭据；指令与回复是产品数据，不进日志（§15.1）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// devchat_events.kind 的词汇表。
const (
	DevChatEventUser      = "user"      // 使用者的指令（body；meta.images = 附图，见 AppendDevChatPrompt）
	DevChatEventAssistant = "assistant" // 助手正文（body）
	DevChatEventReasoning = "reasoning" // 推理摘要（body）
	DevChatEventCommand   = "command"   // 执行的命令（title = 命令，body = 输出尾段，meta = 退出码 / 耗时 / 是否截断）
	DevChatEventFile      = "file"      // 文件改动（title = 路径，meta = 动作）
	DevChatEventTool      = "tool"      // 其它工具调用（title = 工具名，body = 对象摘要）
	DevChatEventTurn      = "turn"      // 一轮的结局（title = completed / interrupted / failed，body = 原因，meta = 用量 / 耗时）
	DevChatEventSession   = "session"   // CLI 进程起止（title = started / resumed / closed，body = 说明）
	DevChatEventNotice    = "notice"    // 收件箱里的系统项（title = 种类，body = 正文，meta = 类别 / 任务），随一轮取走时落
)

// devchat_chats.role 的封闭词汇表（与 0066 迁移的 CHECK 同步维护）。
const (
	DevChatRoleFree         = "free"
	DevChatRoleMain         = "main"
	DevChatRoleOrchestrator = "orchestrator"
	DevChatRoleExecutor     = "executor"
	DevChatRoleReviewer     = "reviewer"
)

// DevChat 是开发 / 项目工作空间里的一个对话。
type DevChat struct {
	ID          string
	WorkspaceID string
	// Tool 是工具名（claude / codex / grok）；ViaGate 为真 = 经 gate 启动（用节点上 gate 保存的
	// Key 与设备地址），假 = 直接启动（用工具自己的登录）。
	Tool    string
	ViaGate bool
	Title   string
	// Model 是使用者选的模型（CLI 自己报的模型 id）；空 = 沿用 CLI 的缺省。
	Model string
	// Effort 是使用者选的思考强度（CLI 报的、所选模型可选的档位 id）；空 = 沿用模型的缺省档位。
	Effort string
	// SessionID 是节点上 CLI 自己的会话 / 线程 id；空 = 还没起过。
	SessionID string
	// Role 是任务编排里的角色（DevChatRole*）；普通对话是 free。
	Role string
	// TaskID 是执行 / 审查对话所属的任务（devtask_tasks.id）；其余为空。
	TaskID string
	// Dir 是 CLI 的 cwd（节点上的绝对路径）；空 = 工作空间目录。执行对话是任务的 worktree。
	Dir string
	// ProfileID 是拉起所用的任务编排配置（devtask_profiles.id）；普通对话为空。
	ProfileID  string
	CreatedAt  time.Time
	UpdatedAt  time.Time
	ArchivedAt *time.Time
}

// DevChatEvent 是时间线上的一条。
type DevChatEvent struct {
	ID     int64
	ChatID string
	At     time.Time
	Kind   string
	Title  string
	Body   string
	// Meta 是小 JSON（空串 = 没有）。
	Meta string
}

// DevChatImage 是随指令附上的一张图片。
type DevChatImage struct {
	ID     int64
	ChatID string
	// MIME 是按内容嗅探出的类型（image/png、image/jpeg、image/gif、image/webp）。
	MIME string
	// Width、Height 是像素尺寸（读不出时为 0）。
	Width, Height int
	Data          []byte
}

// DevChatImageRef 是 user 事件 meta.images 里的一项：页面按 id 取图，按尺寸预留版面。
type DevChatImageRef struct {
	ID     int64  `json:"id"`
	MIME   string `json:"mime"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
	Bytes  int    `json:"bytes"`
}

const devChatColumns = `id, workspace_id, tool, via_gate, title, model, effort, session_id, role, task_id, dir, profile_id, created_at, updated_at, archived_at`

// NewDevChat 是 [Store.CreateDevChatWith] 的入参。
type NewDevChat struct {
	WorkspaceID string
	Tool        string
	ViaGate     bool
	// Role 空取 DevChatRoleFree。
	Role, TaskID, Dir, ProfileID string
	Title, Model, Effort         string
}

// CreateDevChat 落一个普通对话。工作空间不存在返回 ErrNotFound。
func (s *Store) CreateDevChat(ctx context.Context, workspaceID, tool string, viaGate bool) (*DevChat, error) {
	return s.CreateDevChatWith(ctx, NewDevChat{WorkspaceID: workspaceID, Tool: tool, ViaGate: viaGate})
}

// CreateDevChatWith 落一个对话（可带角色）。工作空间不存在返回 ErrNotFound；同一空间已有这个角色的主对话 /
// 编排对话时返回 ErrConflict。
func (s *Store) CreateDevChatWith(ctx context.Context, nc NewDevChat) (*DevChat, error) {
	if nc.Role == "" {
		nc.Role = DevChatRoleFree
	}
	at := time.Now()
	id := NewULID(at)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO devchat_chats (id, workspace_id, tool, via_gate, title, model, effort, role, task_id, dir, profile_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, nc.WorkspaceID, nc.Tool, nc.ViaGate, nc.Title, nc.Model, nc.Effort, nc.Role, nc.TaskID, nc.Dir, nc.ProfileID, fmtTime(at), fmtTime(at)); err != nil {
		err = mapErr(err)
		if errors.Is(err, ErrConflict) && strings.Contains(err.Error(), "FOREIGN KEY") {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("落对话: %w", err)
	}
	return s.GetDevChat(ctx, id)
}

// GetDevChatByRole 取一个工作空间的主对话或编排对话；没有 ErrNotFound。
func (s *Store) GetDevChatByRole(ctx context.Context, workspaceID, role string) (*DevChat, error) {
	c, err := scanDevChat(s.db.QueryRowContext(ctx, `SELECT `+devChatColumns+` FROM devchat_chats WHERE workspace_id = ? AND role = ? ORDER BY created_at LIMIT 1`, workspaceID, role))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return c, err
}

// SetDevChatLaunch 换对话的工具与启动方式（任务编排的主 / 编排对话随配置换）：原生会话接不上，一并清空会话 id；
// 模型与思考强度一起换成新配置的。不刷新活动时刻。
func (s *Store) SetDevChatLaunch(ctx context.Context, id, tool string, viaGate bool, profileID, model, effort string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE devchat_chats SET tool = ?, via_gate = ?, profile_id = ?, model = ?, effort = ?, session_id = '' WHERE id = ?`,
		tool, viaGate, profileID, model, effort, id)
	return affectedOne(res, err)
}

// SetDevChatProfile 记下对话所用的编排配置（只改模型 / 档位时，原生会话照旧）。
func (s *Store) SetDevChatProfile(ctx context.Context, id, profileID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE devchat_chats SET profile_id = ? WHERE id = ?`, profileID, id)
	return affectedOne(res, err)
}

// ClearDevChatSession 清空对话的原生会话 id（重开会话：下一条指令开新会话，时间线保留）。
func (s *Store) ClearDevChatSession(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE devchat_chats SET session_id = '' WHERE id = ?`, id)
	return affectedOne(res, err)
}

// ListDevChatsByTask 列一个任务的执行 / 审查对话，先建的在前。
func (s *Store) ListDevChatsByTask(ctx context.Context, taskID string) ([]DevChat, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+devChatColumns+` FROM devchat_chats WHERE task_id = ? ORDER BY created_at, id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DevChat{}
	for rows.Next() {
		c, err := scanDevChat(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// GetDevChat 按 id 取一个对话；不存在 ErrNotFound。
func (s *Store) GetDevChat(ctx context.Context, id string) (*DevChat, error) {
	c, err := scanDevChat(s.db.QueryRowContext(ctx, `SELECT `+devChatColumns+` FROM devchat_chats WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return c, err
}

// ListDevChats 列一个工作空间的全部对话，最近活动的在前。
func (s *Store) ListDevChats(ctx context.Context, workspaceID string) ([]DevChat, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+devChatColumns+` FROM devchat_chats WHERE workspace_id = ? ORDER BY updated_at DESC, id DESC`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DevChat{}
	for rows.Next() {
		c, err := scanDevChat(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// UpdateDevChat 改标题 / 原生会话 id（空串 = 不改）并刷新活动时刻。
func (s *Store) UpdateDevChat(ctx context.Context, id, title, sessionID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE devchat_chats SET
		title = CASE WHEN ? = '' THEN title ELSE ? END,
		session_id = CASE WHEN ? = '' THEN session_id ELSE ? END,
		updated_at = ? WHERE id = ?`, title, title, sessionID, sessionID, fmtTime(time.Now()), id)
	return affectedOne(res, err)
}

// SetDevChatModel 记下对话选的模型与随之调整的思考强度（空串 = 回到 CLI / 模型的缺省）。不刷新活动
// 时刻：换模型不算活动。
func (s *Store) SetDevChatModel(ctx context.Context, id, model, effort string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE devchat_chats SET model = ?, effort = ? WHERE id = ?`, model, effort, id)
	return affectedOne(res, err)
}

// SetDevChatEffort 记下对话选的思考强度（空串 = 回到模型的缺省档位）。不刷新活动时刻。
func (s *Store) SetDevChatEffort(ctx context.Context, id, effort string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE devchat_chats SET effort = ? WHERE id = ?`, effort, id)
	return affectedOne(res, err)
}

// ArchiveDevChat 归档（archived 为假 = 取消归档）。
func (s *Store) ArchiveDevChat(ctx context.Context, id string, archived bool) error {
	var at any
	if archived {
		at = fmtTime(time.Now())
	}
	res, err := s.db.ExecContext(ctx, `UPDATE devchat_chats SET archived_at = ? WHERE id = ?`, at, id)
	return affectedOne(res, err)
}

// DeleteDevChat 删一个对话（事件级联）。
func (s *Store) DeleteDevChat(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM devchat_chats WHERE id = ?`, id)
	return affectedOne(res, err)
}

// AppendDevChatEvent 追加一条事件，返回落库后的行（带 id）。
func (s *Store) AppendDevChatEvent(ctx context.Context, ev DevChatEvent) (*DevChatEvent, error) {
	if ev.At.IsZero() {
		ev.At = time.Now()
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO devchat_events (chat_id, at, kind, title, body, meta) VALUES (?, ?, ?, ?, ?, ?)`,
		ev.ChatID, fmtTime(ev.At), ev.Kind, ev.Title, ev.Body, ev.Meta)
	if err != nil {
		err = mapErr(err)
		if errors.Is(err, ErrConflict) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("落事件: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	ev.ID = id
	return &ev, nil
}

// AppendDevChatPrompt 在同一个事务里落一条指令附带的图片与它的 user 事件：body 是正文，meta.images 是
// 按顺序落库的图片（DevChatImageRef）；没有图片时与 AppendDevChatEvent 相同。对话不存在 ErrNotFound。
func (s *Store) AppendDevChatPrompt(ctx context.Context, chatID, text string, images []DevChatImage) (*DevChatEvent, error) {
	if len(images) == 0 {
		return s.AppendDevChatEvent(ctx, DevChatEvent{ChatID: chatID, Kind: DevChatEventUser, Body: text})
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("落指令: %w", err)
	}
	defer tx.Rollback()
	at := time.Now()
	refs := make([]DevChatImageRef, 0, len(images))
	for _, img := range images {
		res, err := tx.ExecContext(ctx, `INSERT INTO devchat_images (chat_id, mime, width, height, data, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			chatID, img.MIME, img.Width, img.Height, img.Data, fmtTime(at))
		if err != nil {
			err = mapErr(err)
			if errors.Is(err, ErrConflict) {
				return nil, ErrNotFound
			}
			return nil, fmt.Errorf("落图片: %w", err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return nil, err
		}
		refs = append(refs, DevChatImageRef{ID: id, MIME: img.MIME, Width: img.Width, Height: img.Height, Bytes: len(img.Data)})
	}
	meta, err := json.Marshal(map[string]any{"images": refs})
	if err != nil {
		return nil, err
	}
	ev := DevChatEvent{ChatID: chatID, At: at, Kind: DevChatEventUser, Body: text, Meta: string(meta)}
	res, err := tx.ExecContext(ctx, `INSERT INTO devchat_events (chat_id, at, kind, title, body, meta) VALUES (?, ?, ?, ?, ?, ?)`,
		ev.ChatID, fmtTime(ev.At), ev.Kind, ev.Title, ev.Body, ev.Meta)
	if err != nil {
		return nil, fmt.Errorf("落事件: %w", mapErr(err))
	}
	if ev.ID, err = res.LastInsertId(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("落指令: %w", err)
	}
	return &ev, nil
}

// GetDevChatImage 取一个对话里的一张图片；不存在或不属于这个对话 ErrNotFound。
func (s *Store) GetDevChatImage(ctx context.Context, chatID string, id int64) (*DevChatImage, error) {
	img := DevChatImage{ID: id, ChatID: chatID}
	err := s.db.QueryRowContext(ctx, `SELECT mime, width, height, data FROM devchat_images WHERE id = ? AND chat_id = ?`, id, chatID).
		Scan(&img.MIME, &img.Width, &img.Height, &img.Data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &img, nil
}

// ListDevChatEvents 列一个对话 id 大于 afterID 的事件，按 id 升序，至多 limit 条；afterID 为 0 时
// 取最近的 limit 条（仍按升序）。
func (s *Store) ListDevChatEvents(ctx context.Context, chatID string, afterID int64, limit int) ([]DevChatEvent, error) {
	if limit <= 0 {
		limit = 1000
	}
	q := `SELECT id, chat_id, at, kind, title, body, meta FROM devchat_events WHERE chat_id = ? AND id > ? ORDER BY id ASC LIMIT ?`
	if afterID <= 0 {
		q = `SELECT * FROM (SELECT id, chat_id, at, kind, title, body, meta FROM devchat_events WHERE chat_id = ? AND id > ? ORDER BY id DESC LIMIT ?) ORDER BY id ASC`
	}
	rows, err := s.db.QueryContext(ctx, q, chatID, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DevChatEvent{}
	for rows.Next() {
		var ev DevChatEvent
		var at string
		if err := rows.Scan(&ev.ID, &ev.ChatID, &at, &ev.Kind, &ev.Title, &ev.Body, &ev.Meta); err != nil {
			return nil, err
		}
		if ev.At, err = parseTime(at); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

func scanDevChat(row interface{ Scan(...any) error }) (*DevChat, error) {
	var c DevChat
	var created, updated string
	var archived sql.NullString
	if err := row.Scan(&c.ID, &c.WorkspaceID, &c.Tool, &c.ViaGate, &c.Title, &c.Model, &c.Effort, &c.SessionID, &c.Role, &c.TaskID, &c.Dir, &c.ProfileID, &created, &updated, &archived); err != nil {
		return nil, err
	}
	var err error
	if c.CreatedAt, err = parseTime(created); err != nil {
		return nil, err
	}
	if c.UpdatedAt, err = parseTime(updated); err != nil {
		return nil, err
	}
	if archived.Valid {
		t, err := parseTime(archived.String)
		if err != nil {
			return nil, err
		}
		c.ArchivedAt = &t
	}
	return &c, nil
}

func affectedOne(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
