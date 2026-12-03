package store

// devchat 仓储验收：对话建行 / 改 / 归档 / 删、事件追加与按 id 翻页、指令附图、随工作空间级联删除。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestDevChatLifecycle(t *testing.T) {
	s, _ := mustOpen(t)
	ctx := context.Background()
	host, err := s.CreateAgentHost(ctx, NewAgentHost{Kind: AgentHostKindWorker, Address: "192.168.1.10", Port: 22, Username: "pi"})
	if err != nil {
		t.Fatal(err)
	}
	w, err := s.CreateWorkspace(ctx, NewWorkspace{HostID: host.ID, Name: "demo", Path: "/home/pi/workspaces/demo"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateDevChat(ctx, "nope", "claude", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的工作空间 = %v", err)
	}
	c, err := s.CreateDevChat(ctx, w.ID, "codex", false)
	if err != nil || c.Tool != "codex" || c.ViaGate || c.SessionID != "" || c.ArchivedAt != nil {
		t.Fatalf("新对话 = %+v（err=%v）", c, err)
	}
	if err := s.UpdateDevChat(ctx, c.ID, "修复登录", "thr_1"); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateDevChat(ctx, c.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetDevChat(ctx, c.ID); got.Title != "修复登录" || got.SessionID != "thr_1" {
		t.Fatalf("改后 = %+v", got)
	}
	if c.Model != "" || c.Effort != "" {
		t.Fatalf("新对话的模型 = %q，思考强度 = %q", c.Model, c.Effort)
	}
	if err := s.SetDevChatModel(ctx, c.ID, "gpt-6-sol", "high"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetDevChat(ctx, c.ID); got.Model != "gpt-6-sol" || got.Effort != "high" || got.Title != "修复登录" {
		t.Fatalf("换模型后 = %+v", got)
	}
	if err := s.SetDevChatEffort(ctx, c.ID, "low"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetDevChat(ctx, c.ID); got.Model != "gpt-6-sol" || got.Effort != "low" {
		t.Fatalf("换思考强度后 = %+v", got)
	}
	if err := s.SetDevChatModel(ctx, "nope", "x", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的对话换模型 = %v", err)
	}
	if err := s.SetDevChatEffort(ctx, "nope", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的对话换思考强度 = %v", err)
	}
	if err := s.ArchiveDevChat(ctx, c.ID, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetDevChat(ctx, c.ID); got.ArchivedAt == nil {
		t.Fatal("归档后 archived_at 为空")
	}
	if err := s.ArchiveDevChat(ctx, c.ID, false); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetDevChat(ctx, c.ID); got.ArchivedAt != nil {
		t.Fatal("取消归档后 archived_at 仍在")
	}
	for i := 0; i < 5; i++ {
		if _, err := s.AppendDevChatEvent(ctx, DevChatEvent{ChatID: c.ID, Kind: DevChatEventUser, Body: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	all, _ := s.ListDevChatEvents(ctx, c.ID, 0, 3)
	if len(all) != 3 || all[0].ID >= all[2].ID {
		t.Fatalf("最近 3 条 = %+v", all)
	}
	after, _ := s.ListDevChatEvents(ctx, c.ID, all[0].ID, 10)
	if len(after) != 2 {
		t.Fatalf("之后 = %d 条", len(after))
	}
	if _, err := s.AppendDevChatEvent(ctx, DevChatEvent{ChatID: "nope", Kind: DevChatEventUser}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的对话 = %v", err)
	}
	if list, _ := s.ListDevChats(ctx, w.ID); len(list) != 1 {
		t.Fatalf("清单 = %+v", list)
	}
	if err := s.DeleteWorkspace(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetDevChat(ctx, c.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("随工作空间级联 = %v", err)
	}
	if err := s.DeleteDevChat(ctx, c.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("删不存在的 = %v", err)
	}
}

func TestDevChatPromptImages(t *testing.T) {
	s, _ := mustOpen(t)
	ctx := context.Background()
	host, err := s.CreateAgentHost(ctx, NewAgentHost{Kind: AgentHostKindWorker, Address: "192.168.1.10", Port: 22, Username: "pi"})
	if err != nil {
		t.Fatal(err)
	}
	w, err := s.CreateWorkspace(ctx, NewWorkspace{HostID: host.ID, Name: "demo", Path: "/home/pi/workspaces/demo"})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := s.CreateDevChat(ctx, w.ID, "claude", true)
	b, _ := s.CreateDevChat(ctx, w.ID, "codex", true)

	// 没有图片：与普通事件相同，meta 为空。
	ev, err := s.AppendDevChatPrompt(ctx, a.ID, "只有正文", nil)
	if err != nil || ev.Kind != DevChatEventUser || ev.Body != "只有正文" || ev.Meta != "" {
		t.Fatalf("无图指令 = %+v（err=%v）", ev, err)
	}
	ev, err = s.AppendDevChatPrompt(ctx, a.ID, "看图", []DevChatImage{
		{MIME: "image/png", Width: 4, Height: 3, Data: []byte("png-bytes")},
		{MIME: "image/webp", Data: []byte("webp")},
	})
	if err != nil {
		t.Fatal(err)
	}
	evs, _ := s.ListDevChatEvents(ctx, a.ID, 0, 10)
	if len(evs) != 2 || evs[1].ID != ev.ID || evs[1].Meta != ev.Meta {
		t.Fatalf("事件 = %+v", evs)
	}
	var meta struct {
		Images []DevChatImageRef `json:"images"`
	}
	if err := json.Unmarshal([]byte(ev.Meta), &meta); err != nil || len(meta.Images) != 2 {
		t.Fatalf("meta = %q（err=%v）", ev.Meta, err)
	}
	if r := meta.Images[0]; r.MIME != "image/png" || r.Width != 4 || r.Height != 3 || r.Bytes != 9 {
		t.Fatalf("第一张引用 = %+v", r)
	}
	if !strings.Contains(ev.Meta, `"mime":"image/webp","bytes":4`) {
		t.Fatalf("尺寸未知时不写宽高：%q", ev.Meta)
	}
	img, err := s.GetDevChatImage(ctx, a.ID, meta.Images[1].ID)
	if err != nil || img.MIME != "image/webp" || string(img.Data) != "webp" {
		t.Fatalf("取图 = %+v（err=%v）", img, err)
	}
	// 别的对话的 id 取不到。
	if _, err := s.GetDevChatImage(ctx, b.ID, meta.Images[1].ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("跨对话取图 = %v", err)
	}
	if _, err := s.AppendDevChatPrompt(ctx, "nope", "x", []DevChatImage{{MIME: "image/png", Data: []byte("x")}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的对话 = %v", err)
	}
	// 删工作空间：对话、事件、图片一并级联。
	if err := s.DeleteWorkspace(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetDevChatImage(ctx, a.ID, meta.Images[0].ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("级联删除后取图 = %v", err)
	}
}
