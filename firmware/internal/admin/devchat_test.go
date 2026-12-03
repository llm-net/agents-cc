package admin_test

// 开发 / 项目工作空间对话端点的验收：路由档位恒 LANOnly、未接入时 503、只接受开发 / 项目工作空间、对话的建 /
// 列 / 取 / 陪等 / 预先拉起 / 换模型校验 / 提交校验 / 附图与取图 / 归档 / 删除。拉起 CLI 的流程由 internal/devchat 自己的端到端用例验，
// 这里的主机连接一律失败（提交后这一轮以失败收尾）。

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/admin"
	"github.com/llm-net/llm-gate/firmware/internal/agenthost"
	"github.com/llm-net/llm-gate/firmware/internal/devchat"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/tunnelctx"
)

type unreachableHosts struct{}

func (unreachableHosts) Open(context.Context, int64) (*agenthost.Conn, error) {
	return nil, errors.New("主机不可达")
}

func TestDevChatEndpoints(t *testing.T) {
	e := newEnv(t)
	lister := e.h.(tunnelctx.RouteLister)
	tiers := map[string]tunnelctx.Exposure{}
	for _, r := range lister.TunnelRoutes() {
		tiers[r.Pattern] = r.Exposure
	}
	for _, pattern := range []string{
		"GET /admin/v1/workspaces/{id}/devchat",
		"POST /admin/v1/workspaces/{id}/devchat/chats",
		"GET /admin/v1/workspaces/{id}/devchat/chats/{chat_id}",
		"GET /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/wait",
		"POST /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/start",
		"POST /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/model",
		"POST /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/effort",
		"POST /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/messages",
		"GET /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/images/{image_id}",
		"POST /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/interrupt",
		"POST /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/stop",
		"POST /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/archive",
		"DELETE /admin/v1/workspaces/{id}/devchat/chats/{chat_id}",
	} {
		if tier, ok := tiers[pattern]; !ok || tier != tunnelctx.LANOnly {
			t.Fatalf("%s 档位 = %v（注册 %v），期望 LANOnly", pattern, tier, ok)
		}
	}

	root := e.rootSession()
	ctx := context.Background()
	host, err := e.st.CreateAgentHost(ctx, store.NewAgentHost{Kind: store.AgentHostKindWorker, Address: "192.168.1.10", Port: 22, Username: "pi"})
	if err != nil {
		t.Fatal(err)
	}
	ws, err := e.st.CreateWorkspace(ctx, store.NewWorkspace{HostID: host.ID, Name: "demo", Path: "/home/pi/workspaces/demo"})
	if err != nil {
		t.Fatal(err)
	}
	base := "/admin/v1/workspaces/" + ws.ID + "/devchat"

	resp := e.do("GET", base, root, "")
	wantStatus(t, resp, http.StatusServiceUnavailable)
	if code := errCode(t, resp); code != devchat.CodeUnavailable {
		t.Fatalf("未接入时错误码 = %q", code)
	}

	m := devchat.New(devchat.Options{Store: e.st, Hosts: unreachableHosts{}, Tools: devchat.DefaultTools(), Version: "test"})
	t.Cleanup(func() { m.Shutdown(context.Background()) })
	e.srv.SetDevChat(m)

	var list struct {
		Tools []struct{ Name, Label string } `json:"tools"`
		Chats []map[string]any               `json:"chats"`
	}
	resp = e.do("GET", base, root, "")
	wantStatus(t, resp, http.StatusOK)
	decodeInto(t, resp, &list)
	if len(list.Tools) != 3 || list.Tools[0].Name != "codex" || list.Tools[1].Name != "claude" || list.Tools[2].Name != "grok" || len(list.Chats) != 0 {
		t.Fatalf("清单 = %+v", list)
	}

	wantStatus(t, e.do("POST", base+"/chats", root, `{"tool":"claude"}`), http.StatusBadRequest)
	wantStatus(t, e.do("POST", base+"/chats", root, `{"tool":"vim","via_gate":true}`), http.StatusBadRequest)
	var created struct {
		Chat struct {
			ID         string  `json:"id"`
			Tool       string  `json:"tool"`
			ViaGate    bool    `json:"via_gate"`
			Status     string  `json:"status"`
			ArchivedAt *string `json:"archived_at"`
		} `json:"chat"`
	}
	resp = e.do("POST", base+"/chats", root, `{"tool":"codex","via_gate":false}`)
	wantStatus(t, resp, http.StatusCreated)
	decodeInto(t, resp, &created)
	if created.Chat.Tool != "codex" || created.Chat.ViaGate || created.Chat.Status != devchat.StatusIdle {
		t.Fatalf("新对话 = %+v", created.Chat)
	}
	chatPath := base + "/chats/" + created.Chat.ID

	var page struct {
		Chat   map[string]any   `json:"chat"`
		State  devchat.State    `json:"state"`
		Events []map[string]any `json:"events"`
	}
	resp = e.do("GET", chatPath, root, "")
	wantStatus(t, resp, http.StatusOK)
	decodeInto(t, resp, &page)
	if page.Chat["id"] != created.Chat.ID || page.Chat["model"] != "" || page.Chat["effort"] != "" || len(page.Events) != 0 || page.State.Status != devchat.StatusIdle || page.State.Models != nil {
		t.Fatalf("对话页 = %+v", page)
	}
	wantStatus(t, e.do("GET", base+"/chats/nope", root, ""), http.StatusNotFound)

	// 还没拉起过：不知道可选模型，不能换。
	resp = e.do("POST", chatPath+"/model", root, `{"model":"gpt-6-sol"}`)
	wantStatus(t, resp, http.StatusBadRequest)
	if code := errCode(t, resp); code != devchat.CodeInvalidInput {
		t.Fatalf("没拉起过就换模型的错误码 = %q", code)
	}
	wantStatus(t, e.do("POST", chatPath+"/model", root, `{"model":" "}`), http.StatusBadRequest)
	resp = e.do("POST", chatPath+"/effort", root, `{"effort":"high"}`)
	wantStatus(t, resp, http.StatusBadRequest)
	if code := errCode(t, resp); code != devchat.CodeInvalidInput {
		t.Fatalf("没拉起过就换思考强度的错误码 = %q", code)
	}
	wantStatus(t, e.do("POST", chatPath+"/effort", root, `{"effort":" "}`), http.StatusBadRequest)

	// 预先拉起：主机不可达，落一条 start_failed，回到空闲。
	wantStatus(t, e.do("POST", chatPath+"/start", root, `{}`), http.StatusAccepted)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp = e.do("GET", chatPath+"/wait?revision=-1&after=0", root, "")
		wantStatus(t, resp, http.StatusOK)
		decodeInto(t, resp, &page)
		if page.State.Status == devchat.StatusIdle && len(page.Events) >= 1 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(page.Events) != 1 || page.Events[0]["title"] != "start_failed" || !strings.Contains(page.Events[0]["body"].(string), "主机不可达") {
		t.Fatalf("预先拉起失败的事件 = %+v", page.Events)
	}

	resp = e.do("POST", chatPath+"/messages", root, `{"text":"  "}`)
	wantStatus(t, resp, http.StatusBadRequest)
	if code := errCode(t, resp); code != devchat.CodeInvalidInput {
		t.Fatalf("空指令错误码 = %q", code)
	}

	// 提交：主机不可达，这一轮以失败收尾；陪等能拿到新事件。
	resp = e.do("POST", chatPath+"/messages", root, `{"text":"修一下登录"}`)
	wantStatus(t, resp, http.StatusAccepted)
	deadline = time.Now().Add(10 * time.Second)
	var events []map[string]any
	for time.Now().Before(deadline) {
		resp = e.do("GET", chatPath+"/wait?revision=-1&after=0", root, "")
		wantStatus(t, resp, http.StatusOK)
		decodeInto(t, resp, &page)
		events = page.Events
		if page.State.Status == devchat.StatusIdle && len(events) >= 3 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	events = events[1:] // 去掉预先拉起那条
	if len(events) < 2 || events[0]["kind"] != store.DevChatEventUser || events[len(events)-1]["kind"] != store.DevChatEventTurn ||
		events[len(events)-1]["title"] != devchat.OutcomeFailed || !strings.Contains(events[len(events)-1]["body"].(string), "主机不可达") {
		t.Fatalf("事件 = %+v", events)
	}
	if page.Chat["title"] != "修一下登录" {
		t.Fatalf("自动标题 = %v", page.Chat["title"])
	}

	// 附图：data URI 按内容嗅探，不是图片的拒掉；收下的存成显示副本，user 事件按 id 引用，经图片端点取回。
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 5, 4))); err != nil {
		t.Fatal(err)
	}
	pngURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBuf.Bytes())
	htmlURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("<html><script>alert(1)</script></html>"))
	resp = e.do("POST", chatPath+"/messages", root, `{"text":"看图","images":["`+htmlURI+`"]}`)
	wantStatus(t, resp, http.StatusBadRequest)
	if code := errCode(t, resp); code != devchat.CodeInvalidInput {
		t.Fatalf("非图片附件的错误码 = %q", code)
	}
	wantStatus(t, e.do("POST", chatPath+"/messages", root, `{"images":["`+pngURI+`"]}`), http.StatusAccepted)
	var imgEvent map[string]any
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && imgEvent == nil {
		resp = e.do("GET", chatPath+"/wait?revision=-1&after=0", root, "")
		wantStatus(t, resp, http.StatusOK)
		decodeInto(t, resp, &page)
		for i := len(page.Events) - 1; i >= 0 && page.State.Status == devchat.StatusIdle; i-- {
			if page.Events[i]["kind"] == store.DevChatEventUser {
				imgEvent = page.Events[i]
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	meta, _ := imgEvent["meta"].(map[string]any)
	refs, _ := meta["images"].([]any)
	if imgEvent["body"] != "" || len(refs) != 1 {
		t.Fatalf("附图的 user 事件 = %+v", imgEvent)
	}
	ref, _ := refs[0].(map[string]any)
	if ref["mime"] != "image/png" || ref["width"] != float64(5) || ref["height"] != float64(4) || ref["bytes"] != float64(pngBuf.Len()) {
		t.Fatalf("图片引用 = %+v", ref)
	}
	imagePath := fmt.Sprintf("%s/images/%.0f", chatPath, ref["id"])
	resp = e.do("GET", imagePath, root, "")
	wantStatus(t, resp, http.StatusOK)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(body, pngBuf.Bytes()) || resp.Header.Get("Content-Type") != "image/png" || resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(resp.Header.Get("Cache-Control"), "immutable") {
		t.Fatalf("取图：%d 字节，头 %v", len(body), resp.Header)
	}
	wantStatus(t, e.do("GET", chatPath+"/images/999999", root, ""), http.StatusNotFound)
	wantStatus(t, e.do("GET", chatPath+"/images/abc", root, ""), http.StatusNotFound)
	other, err := e.st.CreateDevChat(ctx, ws.ID, "claude", true)
	if err != nil {
		t.Fatal(err)
	}
	wantStatus(t, e.do("GET", fmt.Sprintf("%s/chats/%s/images/%.0f", base, other.ID, ref["id"]), root, ""), http.StatusNotFound)
	wantStatus(t, e.do("GET", imagePath, "", ""), http.StatusUnauthorized)
	db, err := sql.Open("sqlite", filepath.Join(e.dir, store.DBFileName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event = ? AND detail LIKE '%附 1 张图片%'`, admin.EventDevChatMessage).Scan(&n); err != nil || n != 1 {
		t.Fatalf("附图指令的审计应记张数：%d 条（err=%v）", n, err)
	}

	// 创作工作空间不接受。
	studioWS, err := e.st.CreateWorkspace(ctx, store.NewWorkspace{Kind: store.WorkspaceKindStudio, HostID: host.ID, Name: "poster", Path: "/home/pi/workspaces/poster", Template: "general"})
	if err != nil {
		t.Fatal(err)
	}
	resp = e.do("GET", "/admin/v1/workspaces/"+studioWS.ID+"/devchat", root, "")
	wantStatus(t, resp, http.StatusConflict)
	if code := errCode(t, resp); code != "workspace_kind_mismatch" {
		t.Fatalf("创作空间错误码 = %q", code)
	}
	wantStatus(t, e.do("GET", "/admin/v1/workspaces/"+studioWS.ID+"/devchat/chats/"+created.Chat.ID, root, ""), http.StatusConflict)

	// 归档后只读。
	resp = e.do("POST", chatPath+"/archive", root, `{"archived":true}`)
	wantStatus(t, resp, http.StatusOK)
	decodeInto(t, resp, &created)
	if created.Chat.ArchivedAt == nil {
		t.Fatal("归档后 archived_at 为空")
	}
	resp = e.do("POST", chatPath+"/messages", root, `{"text":"hi"}`)
	wantStatus(t, resp, http.StatusConflict)
	if code := errCode(t, resp); code != devchat.CodeChatArchived {
		t.Fatalf("归档后提交错误码 = %q", code)
	}
	wantStatus(t, e.do("POST", chatPath+"/stop", root, `{}`), http.StatusOK)
	wantStatus(t, e.do("POST", chatPath+"/interrupt", root, `{}`), http.StatusOK)
	for path, body := range map[string]string{"/start": `{}`, "/model": `{"model":"gpt-6-sol"}`, "/effort": `{"effort":"high"}`} {
		resp = e.do("POST", chatPath+path, root, body)
		wantStatus(t, resp, http.StatusConflict)
		if code := errCode(t, resp); code != devchat.CodeChatArchived {
			t.Fatalf("归档后 %s 错误码 = %q", path, code)
		}
	}

	wantStatus(t, e.do("DELETE", chatPath, root, ""), http.StatusNoContent)
	wantStatus(t, e.do("GET", chatPath, root, ""), http.StatusNotFound)
}

// blockingHosts 让拉起卡在「打开连接」，直到 ctx 取消；canceled 记下被取消。
type blockingHosts struct{ canceled chan struct{} }

func (b blockingHosts) Open(ctx context.Context, _ int64) (*agenthost.Conn, error) {
	<-ctx.Done()
	close(b.canceled)
	return nil, ctx.Err()
}

// 删除开发工作空间要先收掉它的对话在节点上的进程：行随工作空间级联删除，进程不会。（解除纳管走
// 同一个 forgetDevChats，测试环境没有主机管理器，那条路径不在这里验。）
func TestDevChatStoppedWithWorkspace(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	ctx := context.Background()
	host, err := e.st.CreateAgentHost(ctx, store.NewAgentHost{Kind: store.AgentHostKindWorker, Address: "192.168.1.10", Port: 22, Username: "pi"})
	if err != nil {
		t.Fatal(err)
	}
	ws, err := e.st.CreateWorkspace(ctx, store.NewWorkspace{HostID: host.ID, Name: "demo", Path: "/home/pi/workspaces/demo"})
	if err != nil {
		t.Fatal(err)
	}
	hosts := blockingHosts{canceled: make(chan struct{})}
	m := devchat.New(devchat.Options{Store: e.st, Hosts: hosts, Tools: devchat.DefaultTools(), Version: "test"})
	t.Cleanup(func() { m.Shutdown(context.Background()) })
	e.srv.SetDevChat(m)
	chat, err := e.st.CreateDevChat(ctx, ws.ID, "claude", true)
	if err != nil {
		t.Fatal(err)
	}
	wantStatus(t, e.do("POST", "/admin/v1/workspaces/"+ws.ID+"/devchat/chats/"+chat.ID+"/messages", root, `{"text":"hi"}`), http.StatusAccepted)
	if st := m.Snapshot(chat.ID); st.Status != devchat.StatusStarting {
		t.Fatalf("提交后状态 = %+v", st)
	}
	wantStatus(t, e.do("DELETE", "/admin/v1/workspaces/"+ws.ID, root, ""), http.StatusNoContent)
	select {
	case <-hosts.canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("删除工作空间后对话的拉起没有被取消")
	}
}
