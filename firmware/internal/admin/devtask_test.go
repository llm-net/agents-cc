package admin_test

// 任务编排端点的验收：路由档位恒 LANOnly、未接入时 503、只接受项目工作空间、设置的校验、配置的角色唯一与主 /
// 编排对话随配置建起、角色对话上不允许的动作（归档、在对话里换模型、没接管就给执行对话下指令）、主对话的消息
// 进收件箱（改写、撤回）、重开会话、任务清单 / 详情 / 陪等与状态机外的动作答 409、取消。节点上的流程由
// internal/devtask 自己的端到端用例验，这里的主机连接一律失败。

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/llm-net/llm-gate/firmware/internal/devchat"
	"github.com/llm-net/llm-gate/firmware/internal/devtask"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/tunnelctx"
)

func TestDevTaskEndpoints(t *testing.T) {
	e := newEnv(t)
	lister := e.h.(tunnelctx.RouteLister)
	tiers := map[string]tunnelctx.Exposure{}
	for _, r := range lister.TunnelRoutes() {
		tiers[r.Pattern] = r.Exposure
	}
	for _, pattern := range []string{
		"GET /admin/v1/workspaces/{id}/devtask",
		"GET /admin/v1/workspaces/{id}/devtask/settings",
		"PUT /admin/v1/workspaces/{id}/devtask/settings",
		"GET /admin/v1/workspaces/{id}/devtask/profiles",
		"POST /admin/v1/workspaces/{id}/devtask/profiles",
		"POST /admin/v1/workspaces/{id}/devtask/profiles/models",
		"PATCH /admin/v1/workspaces/{id}/devtask/profiles/{profile_id}",
		"DELETE /admin/v1/workspaces/{id}/devtask/profiles/{profile_id}",
		"GET /admin/v1/workspaces/{id}/devtask/backlog",
		"GET /admin/v1/workspaces/{id}/devtask/tasks",
		"GET /admin/v1/workspaces/{id}/devtask/tasks/{task_id}",
		"POST /admin/v1/workspaces/{id}/devtask/tasks/{task_id}/cancel",
		"POST /admin/v1/workspaces/{id}/devtask/tasks/{task_id}/approve",
		"POST /admin/v1/workspaces/{id}/devtask/tasks/{task_id}/retry",
		"POST /admin/v1/workspaces/{id}/devtask/tasks/{task_id}/takeover",
		"POST /admin/v1/workspaces/{id}/devtask/tasks/{task_id}/return",
		"GET /admin/v1/workspaces/{id}/devtask/wait",
		"GET /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/inbox",
		"PATCH /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/inbox/{item_id}",
		"DELETE /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/inbox/{item_id}",
		"POST /admin/v1/workspaces/{id}/devchat/chats/{chat_id}/reopen",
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
	ws, err := e.st.CreateWorkspace(ctx, store.NewWorkspace{Kind: store.WorkspaceKindProject, HostID: host.ID, Name: "demo", Path: "/home/pi/workspaces/demo"})
	if err != nil {
		t.Fatal(err)
	}
	base := "/admin/v1/workspaces/" + ws.ID + "/devtask"
	resp := e.do("GET", base, root, "")
	wantStatus(t, resp, http.StatusServiceUnavailable)
	if code := errCode(t, resp); code != devtask.CodeUnavailable {
		t.Fatalf("未接入时错误码 = %q", code)
	}

	m := devchat.New(devchat.Options{Store: e.st, Hosts: unreachableHosts{}, Tools: devchat.DefaultTools(), Version: "test", Upstream: "http://127.0.0.1:1"})
	k := devtask.New(devtask.Options{Store: e.st, Chats: m, Hosts: unreachableHosts{}})
	t.Cleanup(func() {
		k.Shutdown()
		m.Shutdown(context.Background())
	})
	e.srv.SetDevChat(m)
	e.srv.SetDevTask(k)

	type overview struct {
		Revision  int64 `json:"revision"`
		Readiness struct {
			MainChatID         string   `json:"main_chat_id"`
			OrchestratorChatID string   `json:"orchestrator_chat_id"`
			Missing            []string `json:"missing"`
		} `json:"readiness"`
		Settings struct {
			PushPolicy      string `json:"push_policy"`
			MaxRunning      int    `json:"max_running"`
			MaxFixRounds    int    `json:"max_fix_rounds"`
			CheckTimeoutSec int    `json:"check_timeout_sec"`
			CheckCmd        string `json:"check_cmd"`
		} `json:"settings"`
		Profiles []map[string]any `json:"profiles"`
		Tools    []map[string]any `json:"tools"`
	}
	var ov overview
	resp = e.do("GET", base, root, "")
	wantStatus(t, resp, http.StatusOK)
	decodeInto(t, resp, &ov)
	if len(ov.Readiness.Missing) != 3 || ov.Readiness.MainChatID != "" || ov.Settings.MaxRunning != 2 || ov.Settings.PushPolicy != "confirm" ||
		ov.Settings.CheckTimeoutSec != 900 || len(ov.Tools) != 3 || len(ov.Profiles) != 0 {
		t.Fatalf("空的编排 = %+v", ov)
	}

	// 设置：取值范围由存储校验，答 400。
	wantStatus(t, e.do("PUT", base+"/settings", root, `{"push_policy":"auto","max_running":9,"max_fix_rounds":3,"check_timeout_sec":600}`), http.StatusBadRequest)
	wantStatus(t, e.do("PUT", base+"/settings", root, `{"push_policy":"maybe","max_running":2,"max_fix_rounds":3,"check_timeout_sec":600}`), http.StatusBadRequest)
	resp = e.do("PUT", base+"/settings", root, `{"prepare_cmd":"npm ci","check_cmd":" make test ","push_policy":"auto","max_running":4,"max_fix_rounds":2,"check_timeout_sec":600}`)
	wantStatus(t, resp, http.StatusOK)
	var sres struct {
		Settings struct {
			CheckCmd   string `json:"check_cmd"`
			MaxRunning int    `json:"max_running"`
			PushPolicy string `json:"push_policy"`
		} `json:"settings"`
	}
	decodeInto(t, resp, &sres)
	if sres.Settings.CheckCmd != "make test" || sres.Settings.MaxRunning != 4 || sres.Settings.PushPolicy != "auto" {
		t.Fatalf("设置写回 = %+v", sres)
	}

	// 配置：主 / 编排 / 审查各一份，执行配置多份；工具要认得。
	wantStatus(t, e.do("POST", base+"/profiles", root, `{"name":"主","role":"main","tool":"vim","via_gate":true}`), http.StatusBadRequest)
	wantStatus(t, e.do("POST", base+"/profiles", root, `{"name":"主","role":"boss","tool":"claude","via_gate":true}`), http.StatusBadRequest)
	type profileResp struct {
		Profile struct {
			ID      string `json:"id"`
			Role    string `json:"role"`
			Enabled bool   `json:"enabled"`
			ViaGate bool   `json:"via_gate"`
			Model   string `json:"model"`
		} `json:"profile"`
	}
	var pr profileResp
	resp = e.do("POST", base+"/profiles", root, `{"name":"主","role":"main","tool":"claude","via_gate":true,"model":"opus"}`)
	wantStatus(t, resp, http.StatusCreated)
	decodeInto(t, resp, &pr)
	if pr.Profile.Role != "main" || !pr.Profile.Enabled || !pr.Profile.ViaGate || pr.Profile.Model != "opus" {
		t.Fatalf("主配置 = %+v", pr)
	}
	resp = e.do("POST", base+"/profiles", root, `{"name":"又一个主","role":"main","tool":"codex","via_gate":false}`)
	wantStatus(t, resp, http.StatusConflict)
	if code := errCode(t, resp); code != devtask.CodeConflict {
		t.Fatalf("第二份主配置错误码 = %q", code)
	}
	wantStatus(t, e.do("POST", base+"/profiles", root, `{"name":"编排","role":"orchestrator","tool":"codex","via_gate":false}`), http.StatusCreated)
	resp = e.do("POST", base+"/profiles", root, `{"name":"Codex 高档","role":"executor","tool":"codex","via_gate":true,"effort":"high","description":"跨包重构"}`)
	wantStatus(t, resp, http.StatusCreated)
	decodeInto(t, resp, &pr)
	execID := pr.Profile.ID
	resp = e.do("PATCH", base+"/profiles/"+execID, root, `{"name":"Codex 高档","role":"main","tool":"codex","via_gate":true,"enabled":false,"description":"停用"}`)
	wantStatus(t, resp, http.StatusOK)
	decodeInto(t, resp, &pr)
	if pr.Profile.Role != "executor" || pr.Profile.Enabled {
		t.Fatalf("改配置不改角色：%+v", pr)
	}
	wantStatus(t, e.do("PATCH", base+"/profiles/nope", root, `{"name":"x","tool":"codex","via_gate":true}`), http.StatusNotFound)
	resp = e.do("POST", base+"/profiles/models", root, `{"tool":"codex","via_gate":true}`)
	wantStatus(t, resp, http.StatusBadGateway)
	if code := errCode(t, resp); code != "probe_failed" {
		t.Fatalf("节点不可达时读模型错误码 = %q", code)
	}

	// 主 / 编排对话随配置建起。
	resp = e.do("GET", base, root, "")
	wantStatus(t, resp, http.StatusOK)
	decodeInto(t, resp, &ov)
	if ov.Readiness.MainChatID == "" || ov.Readiness.OrchestratorChatID == "" || len(ov.Readiness.Missing) != 1 || !strings.Contains(ov.Readiness.Missing[0], "执行配置") {
		t.Fatalf("有主 / 编排配置后 = %+v", ov.Readiness)
	}
	chats := "/admin/v1/workspaces/" + ws.ID + "/devchat/chats/"
	mainPath := chats + ov.Readiness.MainChatID
	var page struct {
		Chat  map[string]any   `json:"chat"`
		Inbox []map[string]any `json:"inbox"`
	}
	resp = e.do("GET", mainPath, root, "")
	wantStatus(t, resp, http.StatusOK)
	decodeInto(t, resp, &page)
	if page.Chat["role"] != "main" || page.Chat["tool"] != "claude" || page.Chat["model"] != "opus" || page.Inbox == nil {
		t.Fatalf("主对话 = %+v", page)
	}
	resp = e.do("POST", mainPath+"/archive", root, `{"archived":true}`)
	wantStatus(t, resp, http.StatusConflict)
	if code := errCode(t, resp); code != "chat_role_fixed" {
		t.Fatalf("归档主对话错误码 = %q", code)
	}
	wantStatus(t, e.do("DELETE", mainPath, root, ""), http.StatusConflict)
	wantStatus(t, e.do("POST", mainPath+"/model", root, `{"model":"x"}`), http.StatusConflict)

	// 主对话的消息进收件箱：界面立刻看到排队中，可改写、撤回。
	resp = e.do("POST", mainPath+"/messages", root, `{"text":"帮我加个登录页"}`)
	wantStatus(t, resp, http.StatusAccepted)
	decodeInto(t, resp, &page)
	if len(page.Inbox) != 1 || page.Inbox[0]["body"] != "帮我加个登录页" || page.Inbox[0]["source"] != "user" {
		t.Fatalf("收件箱 = %+v", page.Inbox)
	}
	itemPath := mainPath + fmt.Sprintf("/inbox/%d", int64(page.Inbox[0]["id"].(float64)))
	resp = e.do("PATCH", itemPath, root, `{"text":"帮我加个登录页（带验证码）"}`)
	wantStatus(t, resp, http.StatusOK)
	decodeInto(t, resp, &page)
	if len(page.Inbox) != 1 || page.Inbox[0]["body"] != "帮我加个登录页（带验证码）" {
		t.Fatalf("改写后 = %+v", page.Inbox)
	}
	resp = e.do("DELETE", itemPath, root, "")
	wantStatus(t, resp, http.StatusOK)
	decodeInto(t, resp, &page)
	if len(page.Inbox) != 0 {
		t.Fatalf("撤回后 = %+v", page.Inbox)
	}
	resp = e.do("DELETE", itemPath, root, "")
	wantStatus(t, resp, http.StatusConflict)
	if code := errCode(t, resp); code != devchat.CodeInboxGone {
		t.Fatalf("撤回两次错误码 = %q", code)
	}
	wantStatus(t, e.do("POST", mainPath+"/reopen", root, `{}`), http.StatusOK)

	// 任务：清单、详情、陪等；状态机外的动作答 409；取消。
	task, err := k.CreateTask(ctx, ws, devtask.TaskInput{Kind: "feature", Title: "登录页", CreatedBy: devtask.ActorMain,
		Spec: devtask.Spec{Goal: "做登录页", Acceptance: []string{"能登录"}, Scope: []string{"web/"}}})
	if err != nil {
		t.Fatal(err)
	}
	var tasks struct {
		Revision int64            `json:"revision"`
		Tasks    []map[string]any `json:"tasks"`
	}
	resp = e.do("GET", base+"/tasks", root, "")
	wantStatus(t, resp, http.StatusOK)
	decodeInto(t, resp, &tasks)
	if len(tasks.Tasks) != 1 || tasks.Tasks[0]["seq"] != float64(1) || tasks.Tasks[0]["status"] != "ready" || tasks.Tasks[0]["checks_passed"] != nil {
		t.Fatalf("任务清单 = %+v", tasks)
	}
	var detail struct {
		Task map[string]any `json:"task"`
	}
	resp = e.do("GET", base+"/tasks/"+task.ID, root, "")
	wantStatus(t, resp, http.StatusOK)
	decodeInto(t, resp, &detail)
	if !strings.Contains(detail.Task["spec"].(string), "## 验收标准") || len(detail.Task["events"].([]any)) != 1 || detail.Task["report"] != nil {
		t.Fatalf("任务详情 = %+v", detail.Task)
	}
	wantStatus(t, e.do("GET", base+"/tasks/nope", root, ""), http.StatusNotFound)
	for _, action := range []string{"approve", "takeover", "return", "retry"} {
		resp = e.do("POST", base+"/tasks/"+task.ID+"/"+action, root, `{}`)
		wantStatus(t, resp, http.StatusConflict)
		if code := errCode(t, resp); code != devtask.CodeState {
			t.Fatalf("%s 错误码 = %q", action, code)
		}
	}
	var waited struct {
		Revision int64            `json:"revision"`
		Tasks    []map[string]any `json:"tasks"`
		Backlog  []map[string]any `json:"backlog"`
		Inbox    map[string]int   `json:"inbox"`
		Chats    map[string]struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"chats"`
	}
	resp = e.do("GET", base+"/wait?revision=-1", root, "")
	wantStatus(t, resp, http.StatusOK)
	decodeInto(t, resp, &waited)
	if waited.Revision < 1 || len(waited.Tasks) != 1 || waited.Backlog == nil || waited.Inbox == nil ||
		waited.Chats["main"].ID != ov.Readiness.MainChatID || waited.Chats["orchestrator"].Status == "" {
		t.Fatalf("陪等 = %+v", waited)
	}
	resp = e.do("POST", base+"/tasks/"+task.ID+"/cancel", root, `{"reason":"不做了"}`)
	wantStatus(t, resp, http.StatusOK)
	decodeInto(t, resp, &detail)
	if detail.Task["status"] != "cancelled" || !strings.Contains(detail.Task["reason"].(string), "不做了") {
		t.Fatalf("取消后 = %+v", detail.Task)
	}
	wantStatus(t, e.do("POST", base+"/tasks/"+task.ID+"/cancel", root, `{}`), http.StatusConflict)

	// 执行对话：没接管时不能下指令、不能归档；审查对话只读。
	exec, err := e.st.CreateDevChatWith(ctx, store.NewDevChat{WorkspaceID: ws.ID, Tool: "claude", Role: store.DevChatRoleExecutor, TaskID: "nope", Title: "#9 x"})
	if err != nil {
		t.Fatal(err)
	}
	resp = e.do("POST", chats+exec.ID+"/messages", root, `{"text":"hi"}`)
	wantStatus(t, resp, http.StatusConflict)
	if code := errCode(t, resp); code != devtask.CodeState {
		t.Fatalf("没接管时给执行对话下指令错误码 = %q", code)
	}
	wantStatus(t, e.do("POST", chats+exec.ID+"/interrupt", root, `{}`), http.StatusConflict)
	// 任务不存在（已结束）时，执行对话可以归档。
	wantStatus(t, e.do("POST", chats+exec.ID+"/archive", root, `{"archived":true}`), http.StatusOK)

	// 创作工作空间与开发工作空间都不接受：任务编排只在项目工作空间里。
	studioWS, err := e.st.CreateWorkspace(ctx, store.NewWorkspace{Kind: store.WorkspaceKindStudio, HostID: host.ID, Name: "poster", Path: "/home/pi/workspaces/poster", Template: "general"})
	if err != nil {
		t.Fatal(err)
	}
	devWS, err := e.st.CreateWorkspace(ctx, store.NewWorkspace{HostID: host.ID, Name: "plain", Path: "/home/pi/workspaces/plain"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{studioWS.ID, devWS.ID} {
		for _, path := range []string{"/devtask", "/devtask/settings", "/devtask/tasks", "/devtask/wait?revision=0"} {
			resp = e.do("GET", "/admin/v1/workspaces/"+id+path, root, "")
			wantStatus(t, resp, http.StatusConflict)
			if code := errCode(t, resp); code != "workspace_kind_mismatch" {
				t.Fatalf("%s%s 错误码 = %q", id, path, code)
			}
		}
		resp = e.do("POST", "/admin/v1/workspaces/"+id+"/devtask/profiles", root, `{"role":"main","tool":"claude","via_gate":true,"name":"x"}`)
		wantStatus(t, resp, http.StatusConflict)
	}
	// 开发工作空间的对话照旧只有普通对话：对话清单里没有角色对话被建起来。
	resp = e.do("GET", "/admin/v1/workspaces/"+devWS.ID+"/devchat", root, "")
	wantStatus(t, resp, http.StatusOK)
	if list, err := e.st.ListDevChats(ctx, devWS.ID); err != nil || len(list) != 0 {
		t.Fatalf("开发工作空间的对话 = %+v（err=%v）", list, err)
	}
}
