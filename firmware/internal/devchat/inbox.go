package devchat

// 主对话与编排对话的收件箱：用户消息与编排内核投来的系统项先落 devchat_inbox，界面立刻显示为排队中，
// 未取走前可撤回或改写。对话空闲时把全部待处理项按到达顺序编号合成一条指令交给 CLI（只有一条用户消息
// 时原样交），执行期间新来的继续排，一轮结束再取——零散消息就在这一步汇集。
//
// 唤醒：用户消息立即唤醒（攒 2 秒合并连发）；系统项 decision 立即唤醒，info 不单独唤醒、随下一轮附上。
// 取走的项在 CLI 拉起之后才落进时间线（用户消息是 user 事件，系统项是 notice 事件）；拉不起来就放回收件箱、
// 按退避再试，不重复落时间线。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/store"
)

// userCoalesce 是用户消息唤醒前攒的时间（合并连发）；变量只为测试调短。
var userCoalesce = 2 * time.Second

// inboxRetryDelays 是一轮没能拉起 CLI 之后再取收件箱的退避；变量只为测试调短。
var inboxRetryDelays = []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute}

// InboxInput 是放进收件箱的一项。
type InboxInput struct {
	// Source 是 store.InboxSourceUser / InboxSourceSystem；Category 是 store.InboxDecision / InboxInfo
	// （用户消息恒为 decision）。
	Source, Category string
	// Kind 是系统项的种类（决策包 / 通知）；TaskID 是它关于的任务。
	Kind, TaskID string
	Body         string
	// Meta 随系统项落进时间线（任务序号等）。
	Meta map[string]any
	// Images 是用户消息的附图（DecodeImages 校验过）。
	Images []Image
}

// Enqueue 往主对话或编排对话的收件箱里放一项并按唤醒规则唤醒。
func (m *Manager) Enqueue(ctx context.Context, row *store.DevChat, in InboxInput) (*store.InboxItem, error) {
	if !hasInbox(*row) {
		return nil, &Error{Code: CodeInvalidInput, Msg: "只有主对话与编排对话有收件箱"}
	}
	in.Body = strings.TrimSpace(in.Body)
	switch {
	case in.Source != store.InboxSourceUser && in.Source != store.InboxSourceSystem:
		return nil, &Error{Code: CodeInvalidInput, Msg: "收件箱来源无效"}
	case in.Source == store.InboxSourceUser && in.Body == "" && len(in.Images) == 0:
		return nil, &Error{Code: CodeInvalidInput, Msg: "指令不能为空"}
	case in.Source == store.InboxSourceSystem && in.Body == "":
		return nil, &Error{Code: CodeInvalidInput, Msg: "系统项不能为空"}
	case len(in.Body) > MaxTextBytes:
		return nil, &Error{Code: CodeInvalidInput, Msg: fmt.Sprintf("指令正文不能超过 %d KiB", MaxTextBytes>>10)}
	case len(in.Images) > MaxImages:
		return nil, &Error{Code: CodeInvalidInput, Msg: fmt.Sprintf("一条指令最多附 %d 张图片", MaxImages)}
	case in.Source == store.InboxSourceSystem && len(in.Images) > 0:
		return nil, &Error{Code: CodeInvalidInput, Msg: "系统项不带图片"}
	}
	if in.Source == store.InboxSourceUser {
		in.Category = store.InboxDecision
	} else if in.Category != store.InboxDecision && in.Category != store.InboxInfo {
		return nil, &Error{Code: CodeInvalidInput, Msg: "收件箱类别无效"}
	}
	meta := map[string]any{}
	for k, v := range in.Meta {
		meta[k] = v
	}
	if len(in.Images) > 0 {
		images := make([]store.DevChatImage, 0, len(in.Images))
		for _, img := range in.Images {
			images = append(images, store.DevChatImage{MIME: img.MIME, Width: img.Width, Height: img.Height, Data: img.Data})
		}
		refs, err := m.o.Store.AddDevChatImages(ctx, row.ID, images)
		if err != nil {
			return nil, err
		}
		meta["images"] = refs
	}
	it := store.InboxItem{ChatID: row.ID, Source: in.Source, Category: in.Category, Kind: in.Kind, TaskID: in.TaskID, Body: in.Body}
	if len(meta) > 0 {
		b, _ := json.Marshal(meta)
		it.Meta = string(b)
	}
	saved, err := m.o.Store.AppendInbox(ctx, it)
	if errors.Is(err, store.ErrNotFound) {
		return nil, &Error{Code: CodeChatNotFound, Msg: "对话不存在"}
	}
	if err != nil {
		return nil, err
	}
	m.inboxChanged(row)
	switch {
	case in.Source == store.InboxSourceUser:
		m.wakeAfter(row.ID, userCoalesce)
	case in.Category == store.InboxDecision:
		m.wakeAfter(row.ID, 0)
	}
	return saved, nil
}

// Inbox 列对话收件箱里待处理的项（按到达顺序）。
func (m *Manager) Inbox(ctx context.Context, chatID string) ([]store.InboxItem, error) {
	return m.o.Store.PendingInbox(ctx, chatID)
}

// WithdrawInbox 撤回一条还没被取走的用户消息（连同它的附图）。
func (m *Manager) WithdrawInbox(ctx context.Context, row *store.DevChat, id int64) error {
	it, err := m.o.Store.GetInbox(ctx, row.ID, id)
	if err == nil {
		err = m.o.Store.WithdrawInbox(ctx, row.ID, id)
	}
	if errors.Is(err, store.ErrNotFound) {
		return &Error{Code: CodeInboxGone, Msg: "这条消息已被取走或不存在"}
	}
	if err != nil {
		return err
	}
	if refs := inboxImageRefs(it.Meta); len(refs) > 0 {
		ids := make([]int64, 0, len(refs))
		for _, r := range refs {
			ids = append(ids, r.ID)
		}
		if err := m.o.Store.DeleteDevChatImages(ctx, row.ID, ids); err != nil {
			m.log.Warn("删撤回消息的附图失败", "chat_id", row.ID, "error", err.Error())
		}
	}
	m.inboxChanged(row)
	return nil
}

// RewriteInbox 改写一条还没被取走的用户消息的正文（附图不变；正文与附图至少留一样）。
func (m *Manager) RewriteInbox(ctx context.Context, row *store.DevChat, id int64, body string) error {
	body = strings.TrimSpace(body)
	if len(body) > MaxTextBytes {
		return &Error{Code: CodeInvalidInput, Msg: fmt.Sprintf("指令正文不能超过 %d KiB", MaxTextBytes>>10)}
	}
	it, err := m.o.Store.GetInbox(ctx, row.ID, id)
	if err == nil && body == "" && len(inboxImageRefs(it.Meta)) == 0 {
		return &Error{Code: CodeInvalidInput, Msg: "指令不能为空（要撤回请用撤回）"}
	}
	if err == nil {
		err = m.o.Store.RewriteInbox(ctx, row.ID, id, body)
	}
	if errors.Is(err, store.ErrNotFound) {
		return &Error{Code: CodeInboxGone, Msg: "这条消息已被取走或不存在"}
	}
	if err != nil {
		return err
	}
	m.inboxChanged(row)
	return nil
}

// Wake 让对话看一眼收件箱（重启恢复、配置补齐后）：有要唤醒的项且空闲就跑一轮。
func (m *Manager) Wake(chatID string) { m.wakeAfter(chatID, 0) }

func (m *Manager) inboxChanged(row *store.DevChat) {
	m.chat(row.ID).bump()
	if m.o.Roles != nil {
		m.o.Roles.InboxChanged(row.WorkspaceID)
	}
}

// wakeAfter 在 d 之后取一次收件箱；d 为零立即（在新 goroutine 上）。再次调用会重排：用户连发时一直往后攒，
// 决策项到来时立即。
func (m *Manager) wakeAfter(chatID string, d time.Duration) {
	c := m.chat(chatID)
	c.mu.Lock()
	if c.wake != nil {
		c.wake.Stop()
	}
	c.wake = time.AfterFunc(d, func() { m.pump(chatID) })
	c.mu.Unlock()
}

// wakeful 报告待处理项里有没有要唤醒的（用户消息或决策项）。
func wakeful(items []store.InboxItem) bool {
	for _, it := range items {
		if it.Source == store.InboxSourceUser || it.Category == store.InboxDecision {
			return true
		}
	}
	return false
}

// pump 在对话空闲时取走收件箱里全部待处理的项、跑一轮；没有要唤醒的项、对话忙或不可用时什么也不做
// （忙的对话一轮结束时会再来一次）。
func (m *Manager) pump(chatID string) {
	ctx := context.Background()
	c := m.chat(chatID)
	c.mu.Lock()
	if c.pumping || c.status != StatusIdle || c.switching {
		c.mu.Unlock()
		return
	}
	c.pumping = true
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.pumping = false
		c.mu.Unlock()
	}()
	row, err := m.o.Store.GetDevChat(ctx, chatID)
	if err != nil || !hasInbox(*row) {
		return
	}
	pending, err := m.o.Store.PendingInbox(ctx, chatID)
	if err != nil || !wakeful(pending) {
		return
	}
	ws, err := m.o.Store.GetWorkspace(ctx, row.WorkspaceID)
	if err != nil {
		return
	}
	tool, err := m.runnable(row)
	if err != nil {
		return
	}
	runCtx, cancel, warmDone, err := c.begin()
	if err != nil {
		return
	}
	items, err := m.o.Store.TakeInbox(ctx, chatID)
	if err != nil || len(items) == 0 {
		cancel()
		c.finish()
		return
	}
	p := m.compose(ctx, *row, items)
	ids := make([]int64, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	m.inboxChanged(row)
	go c.run(runCtx, cancel, warmDone, *ws, *row, tool, p, &inboxTurn{ids: ids, items: items})
}

// inboxTurn 是一轮取走的收件箱项：CLI 拉起之后才落进时间线；拉不起来就放回。
type inboxTurn struct {
	ids   []int64
	items []store.InboxItem
}

// record 把取走的项落进时间线：用户消息是 user 事件（附图按 id 引用），系统项是 notice 事件。
func (c *chat) recordInbox(it *inboxTurn) {
	for _, item := range it.items {
		meta := map[string]any{}
		if item.Meta != "" {
			_ = json.Unmarshal([]byte(item.Meta), &meta)
		}
		meta["inbox_id"] = item.ID
		if item.Source == store.InboxSourceUser {
			c.event(context.Background(), store.DevChatEventUser, "", item.Body, meta)
			continue
		}
		meta["category"] = item.Category
		if item.TaskID != "" {
			meta["task_id"] = item.TaskID
		}
		c.event(context.Background(), store.DevChatEventNotice, item.Kind, item.Body, meta)
	}
}

// compose 把取走的项合成一条指令：只有一条用户消息时原样交（与直接对话一样）；否则按到达顺序编号，
// 标出来源与类别。用户消息的附图按顺序附上（读不出的略过）。
func (m *Manager) compose(ctx context.Context, row store.DevChat, items []store.InboxItem) Prompt {
	var p Prompt
	for _, it := range items {
		for _, ref := range inboxImageRefs(it.Meta) {
			img, err := m.o.Store.GetDevChatImage(ctx, row.ID, ref.ID)
			if err != nil {
				continue
			}
			p.Images = append(p.Images, Image{MIME: img.MIME, Data: img.Data, Width: img.Width, Height: img.Height})
		}
	}
	if len(items) == 1 && items[0].Source == store.InboxSourceUser {
		p.Text = items[0].Body
		return p
	}
	var b strings.Builder
	fmt.Fprintf(&b, "收件箱里有 %d 条待处理（按到达顺序）：\n", len(items))
	for i, it := range items {
		b.WriteString("\n")
		switch {
		case it.Source == store.InboxSourceUser:
			fmt.Fprintf(&b, "%d.〔用户 %s〕", i+1, it.CreatedAt.Local().Format("15:04"))
			if n := len(inboxImageRefs(it.Meta)); n > 0 {
				fmt.Fprintf(&b, "（附图 %d 张）", n)
			}
		case it.Category == store.InboxDecision:
			fmt.Fprintf(&b, "%d.〔系统 · 需决定 · %s〕", i+1, it.Kind)
		default:
			fmt.Fprintf(&b, "%d.〔系统 · 通知 · %s〕", i+1, it.Kind)
		}
		b.WriteString("\n")
		b.WriteString(it.Body)
		b.WriteString("\n")
	}
	p.Text = strings.TrimSpace(b.String())
	return p
}

// inboxImageRefs 取收件箱项 meta.images 里的图片引用。
func inboxImageRefs(meta string) []store.DevChatImageRef {
	if meta == "" {
		return nil
	}
	var m struct {
		Images []store.DevChatImageRef `json:"images"`
	}
	if json.Unmarshal([]byte(meta), &m) != nil {
		return nil
	}
	return m.Images
}

// retryInbox 在一轮没能拉起 CLI 之后把取走的项放回，按退避再试。
func (c *chat) retryInbox(it *inboxTurn, row store.DevChat) {
	m := c.m
	if err := m.o.Store.ReturnInbox(context.Background(), c.id, it.ids); err != nil {
		m.log.Warn("放回收件箱失败", "chat_id", c.id, "error", err.Error())
	}
	c.mu.Lock()
	delay := inboxRetryDelays[min(c.launchFailures, len(inboxRetryDelays)-1)]
	c.launchFailures++
	c.mu.Unlock()
	m.inboxChanged(&row)
	m.wakeAfter(c.id, delay)
}
