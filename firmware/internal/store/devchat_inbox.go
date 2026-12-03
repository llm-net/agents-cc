package store

// 主对话与编排对话的收件箱（devchat_inbox，internal/devchat 的角色扩展）：用户消息与编排内核投来的
// 决策包 / 通知先落在这里，对话空闲时一轮取走全部待处理项、按到达顺序编号合成一条指令。未取走的
// 用户消息可以撤回或改写；取走即定稿（taken_at 非空）。
//
// 正文是产品数据，不进日志（§15.1）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// devchat_inbox.source / category 的词汇表（与 0066 迁移的 CHECK 同步维护）。
const (
	InboxSourceUser   = "user"
	InboxSourceSystem = "system"

	// InboxDecision 需要对话作决定：立即唤醒（用户消息同样立即唤醒，攒一小会儿合并连发）。
	InboxDecision = "decision"
	// InboxInfo 只是通知：不单独唤醒，随下一轮附上。
	InboxInfo = "info"
)

// InboxItem 是收件箱里的一项。
type InboxItem struct {
	ID       int64
	ChatID   string
	Source   string
	Category string
	// Kind 是系统项的种类（决策包 task_ready、通知 merged 等）；用户消息为空。
	Kind string
	// TaskID 是系统项关于的任务（devtask_tasks.id）；没有为空。
	TaskID string
	Body   string
	// Meta 是小 JSON（空串 = 没有）：用户消息的附图引用（images）、系统项的任务序号等。
	Meta      string
	CreatedAt time.Time
	UpdatedAt time.Time
	// TakenAt 是被一轮取走的时刻；nil = 待处理。
	TakenAt *time.Time
}

const inboxColumns = `id, chat_id, source, category, kind, task_id, body, meta, created_at, updated_at, taken_at`

// AppendInbox 往对话的收件箱里放一项，返回带 id 的行。对话不存在 ErrNotFound。
func (s *Store) AppendInbox(ctx context.Context, it InboxItem) (*InboxItem, error) {
	at := time.Now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO devchat_inbox (chat_id, source, category, kind, task_id, body, meta, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, it.ChatID, it.Source, it.Category, it.Kind, it.TaskID, it.Body, it.Meta, fmtTime(at), fmtTime(at))
	if err != nil {
		err = mapErr(err)
		if errors.Is(err, ErrConflict) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("落收件箱: %w", err)
	}
	if it.ID, err = res.LastInsertId(); err != nil {
		return nil, err
	}
	it.CreatedAt, it.UpdatedAt, it.TakenAt = at, at, nil
	return &it, nil
}

// PendingInbox 列对话收件箱里待处理的项，按到达顺序。
func (s *Store) PendingInbox(ctx context.Context, chatID string) ([]InboxItem, error) {
	return s.queryInbox(ctx, `SELECT `+inboxColumns+` FROM devchat_inbox WHERE chat_id = ? AND taken_at IS NULL ORDER BY id`, chatID)
}

// TakeInbox 取走对话收件箱里全部待处理的项（记下取走时刻），按到达顺序返回；没有时为空。一条 UPDATE … RETURNING
// 完成读与写，不会先读后写撞上并发写入。
func (s *Store) TakeInbox(ctx context.Context, chatID string) ([]InboxItem, error) {
	at := time.Now()
	items, err := s.queryInbox(ctx, `UPDATE devchat_inbox SET taken_at = ? WHERE chat_id = ? AND taken_at IS NULL RETURNING `+inboxColumns, fmtTime(at), chatID)
	if err != nil {
		return nil, err
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	return items, nil
}

// ReturnInbox 把取走的项放回待处理（一轮没能交给 CLI 时）。
func (s *Store) ReturnInbox(ctx context.Context, chatID string, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	args := []any{chatID}
	marks := make([]string, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
		marks = append(marks, "?")
	}
	_, err := s.db.ExecContext(ctx, `UPDATE devchat_inbox SET taken_at = NULL WHERE chat_id = ? AND id IN (`+strings.Join(marks, ",")+`)`, args...)
	return err
}

// GetInbox 取一项；不存在或不属于这个对话 ErrNotFound。
func (s *Store) GetInbox(ctx context.Context, chatID string, id int64) (*InboxItem, error) {
	items, err := s.queryInbox(ctx, `SELECT `+inboxColumns+` FROM devchat_inbox WHERE chat_id = ? AND id = ?`, chatID, id)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, ErrNotFound
	}
	return &items[0], nil
}

// WithdrawInbox 撤回一条还没被取走的用户消息；已取走、不是用户消息或不存在 ErrNotFound。
func (s *Store) WithdrawInbox(ctx context.Context, chatID string, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM devchat_inbox WHERE chat_id = ? AND id = ? AND source = ? AND taken_at IS NULL`, chatID, id, InboxSourceUser)
	return affectedOne(res, err)
}

// RewriteInbox 改写一条还没被取走的用户消息的正文；已取走、不是用户消息或不存在 ErrNotFound。
func (s *Store) RewriteInbox(ctx context.Context, chatID string, id int64, body string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE devchat_inbox SET body = ?, updated_at = ? WHERE chat_id = ? AND id = ? AND source = ? AND taken_at IS NULL`,
		body, fmtTime(time.Now()), chatID, id, InboxSourceUser)
	return affectedOne(res, err)
}

// DeleteDevChatImages 删对话里的几张图片（撤回带图的收件箱消息时）。
func (s *Store) DeleteDevChatImages(ctx context.Context, chatID string, ids []int64) error {
	for _, id := range ids {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM devchat_images WHERE chat_id = ? AND id = ?`, chatID, id); err != nil {
			return err
		}
	}
	return nil
}

// AddDevChatImages 存几张图片的显示副本（收件箱消息先存图，取走时 user 事件按 id 引用），返回引用。
func (s *Store) AddDevChatImages(ctx context.Context, chatID string, images []DevChatImage) ([]DevChatImageRef, error) {
	refs := make([]DevChatImageRef, 0, len(images))
	if len(images) == 0 {
		return refs, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	at := time.Now()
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
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return refs, nil
}

func (s *Store) queryInbox(ctx context.Context, q string, args ...any) ([]InboxItem, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return scanInboxRows(rows)
}

func scanInboxRows(rows *sql.Rows) ([]InboxItem, error) {
	defer rows.Close()
	out := []InboxItem{}
	for rows.Next() {
		var it InboxItem
		var created, updated string
		var taken sql.NullString
		if err := rows.Scan(&it.ID, &it.ChatID, &it.Source, &it.Category, &it.Kind, &it.TaskID, &it.Body, &it.Meta, &created, &updated, &taken); err != nil {
			return nil, err
		}
		var err error
		if it.CreatedAt, err = parseTime(created); err != nil {
			return nil, err
		}
		if it.UpdatedAt, err = parseTime(updated); err != nil {
			return nil, err
		}
		if taken.Valid {
			t, err := parseTime(taken.String)
			if err != nil {
				return nil, err
			}
			it.TakenAt = &t
		}
		out = append(out, it)
	}
	return out, rows.Err()
}
