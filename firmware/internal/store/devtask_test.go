package store

// 任务编排仓储验收：编排设置的缺省与校验、配置的角色唯一、需求池、任务序号与读改写、任务事件、
// 角色对话（主 / 编排对话每空间唯一）、收件箱的取走 / 放回 / 撤回 / 改写，全部随工作空间级联删除。

import (
	"context"
	"errors"
	"testing"
	"time"
)

func devTaskFixture(t *testing.T) (*Store, *Workspace) {
	t.Helper()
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
	return s, w
}

func TestDevTaskSettings(t *testing.T) {
	s, w := devTaskFixture(t)
	ctx := context.Background()
	st, err := s.GetDevTaskSettings(ctx, w.ID)
	if err != nil || st.MaxRunning != 2 || st.MaxFixRounds != 3 || st.PushPolicy != DevTaskPushConfirm || st.CheckTimeout != 15*time.Minute {
		t.Fatalf("缺省设置 = %+v（err=%v）", st, err)
	}
	st.MaxRunning, st.PushPolicy, st.CheckCmd, st.CheckTimeout = 8, DevTaskPushAuto, "make test", 90*time.Second
	if err := s.PutDevTaskSettings(ctx, st); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetDevTaskSettings(ctx, w.ID)
	if got.MaxRunning != 8 || got.PushPolicy != DevTaskPushAuto || got.CheckCmd != "make test" || got.CheckTimeout != 90*time.Second || got.UpdatedAt.IsZero() {
		t.Fatalf("写回后 = %+v", got)
	}
	for _, bad := range []DevTaskSettings{
		{WorkspaceID: w.ID, PushPolicy: "sometimes", MaxRunning: 2, MaxFixRounds: 3, CheckTimeout: time.Minute},
		{WorkspaceID: w.ID, PushPolicy: DevTaskPushAuto, MaxRunning: 9, MaxFixRounds: 3, CheckTimeout: time.Minute},
		{WorkspaceID: w.ID, PushPolicy: DevTaskPushAuto, MaxRunning: 0, MaxFixRounds: 3, CheckTimeout: time.Minute},
		{WorkspaceID: w.ID, PushPolicy: DevTaskPushAuto, MaxRunning: 2, MaxFixRounds: 11, CheckTimeout: time.Minute},
		{WorkspaceID: w.ID, PushPolicy: DevTaskPushAuto, MaxRunning: 2, MaxFixRounds: 3, CheckTimeout: time.Second},
	} {
		if err := s.PutDevTaskSettings(ctx, bad); !errors.Is(err, ErrInvalidDevTask) {
			t.Fatalf("不合法的设置 %+v = %v", bad, err)
		}
	}
	if err := s.PutDevTaskSettings(ctx, DefaultDevTaskSettings("nope")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的工作空间 = %v", err)
	}
}

func TestDevTaskProfiles(t *testing.T) {
	s, w := devTaskFixture(t)
	ctx := context.Background()
	main, err := s.CreateDevTaskProfile(ctx, DevTaskProfile{WorkspaceID: w.ID, Name: " 主 ", Role: DevTaskRoleMain, Tool: "claude", ViaGate: true, Enabled: true})
	if err != nil || main.Name != "主" || !main.ViaGate {
		t.Fatalf("主配置 = %+v（err=%v）", main, err)
	}
	if _, err := s.CreateDevTaskProfile(ctx, DevTaskProfile{WorkspaceID: w.ID, Name: "又一个主", Role: DevTaskRoleMain, Tool: "codex"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("第二份主配置 = %v", err)
	}
	e1, err := s.CreateDevTaskProfile(ctx, DevTaskProfile{WorkspaceID: w.ID, Name: "Codex 高档", Role: DevTaskRoleExecutor, Tool: "codex", Effort: "high", Sort: 2, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateDevTaskProfile(ctx, DevTaskProfile{WorkspaceID: w.ID, Name: "Claude 中档", Role: DevTaskRoleExecutor, Tool: "claude", Sort: 1, Enabled: true}); err != nil {
		t.Fatalf("执行配置可以多份：%v", err)
	}
	if _, err := s.CreateDevTaskProfile(ctx, DevTaskProfile{WorkspaceID: w.ID, Name: "审查", Role: DevTaskRoleReviewer, Tool: "claude"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateDevTaskProfile(ctx, DevTaskProfile{WorkspaceID: w.ID, Name: "编排", Role: DevTaskRoleOrchestrator, Tool: "codex"}); err != nil {
		t.Fatal(err)
	}
	list, _ := s.ListDevTaskProfiles(ctx, w.ID)
	var order []string
	for _, p := range list {
		order = append(order, p.Role+":"+p.Name)
	}
	want := []string{"main:主", "orchestrator:编排", "executor:Claude 中档", "executor:Codex 高档", "reviewer:审查"}
	if len(order) != len(want) {
		t.Fatalf("清单 = %v", order)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("清单顺序 = %v，应为 %v", order, want)
		}
	}
	e1.Description, e1.Enabled, e1.Model = "跨包重构", false, "gpt-6"
	up, err := s.UpdateDevTaskProfile(ctx, *e1)
	if err != nil || up.Description != "跨包重构" || up.Enabled || up.Model != "gpt-6" || up.Role != DevTaskRoleExecutor {
		t.Fatalf("改后 = %+v（err=%v）", up, err)
	}
	for _, bad := range []DevTaskProfile{
		{WorkspaceID: w.ID, Name: "", Role: DevTaskRoleExecutor, Tool: "codex"},
		{WorkspaceID: w.ID, Name: "x", Role: "boss", Tool: "codex"},
		{WorkspaceID: w.ID, Name: "x", Role: DevTaskRoleExecutor, Tool: ""},
		{WorkspaceID: w.ID, Name: "x", Role: DevTaskRoleExecutor, Tool: "codex", Model: "a\nb"},
	} {
		if _, err := s.CreateDevTaskProfile(ctx, bad); !errors.Is(err, ErrInvalidDevTask) {
			t.Fatalf("不合法的配置 %+v = %v", bad, err)
		}
	}
	if _, err := s.CreateDevTaskProfile(ctx, DevTaskProfile{WorkspaceID: "nope", Name: "x", Role: DevTaskRoleExecutor, Tool: "codex"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的工作空间 = %v", err)
	}
	if err := s.DeleteDevTaskProfile(ctx, e1.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetDevTaskProfile(ctx, e1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("删后 = %v", err)
	}
}

func TestDevTaskBacklogAndTasks(t *testing.T) {
	s, w := devTaskFixture(t)
	ctx := context.Background()
	b, err := s.UpsertDevTaskBacklog(ctx, DevTaskBacklog{WorkspaceID: w.ID, Kind: "feature", Status: BacklogCollecting, Title: "登录页", Source: "用户：加个登录页"})
	if err != nil || b.ID == 0 {
		t.Fatalf("新需求 = %+v（err=%v）", b, err)
	}
	b.Status, b.Body = BacklogReady, "细节"
	if b, err = s.UpsertDevTaskBacklog(ctx, *b); err != nil || b.Status != BacklogReady || b.Body != "细节" {
		t.Fatalf("改需求 = %+v（err=%v）", b, err)
	}
	if _, err := s.UpsertDevTaskBacklog(ctx, DevTaskBacklog{ID: 999, WorkspaceID: w.ID, Kind: "feature", Status: BacklogReady, Title: "x"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("改不存在的需求 = %v", err)
	}
	if _, err := s.UpsertDevTaskBacklog(ctx, DevTaskBacklog{WorkspaceID: w.ID, Kind: "epic", Status: BacklogReady, Title: "x"}); !errors.Is(err, ErrInvalidDevTask) {
		t.Fatalf("不合法的种类 = %v", err)
	}

	t1, err := s.CreateDevTask(ctx, DevTask{WorkspaceID: w.ID, Kind: "feature", Title: "登录页", Spec: "## 目标", Scope: []string{"web/"}, BacklogIDs: []int64{b.ID}})
	if err != nil || t1.Seq != 1 || t1.Status != DevTaskReady || t1.CreatedBy != DevTaskRoleMain || len(t1.Scope) != 1 {
		t.Fatalf("任务 1 = %+v（err=%v）", t1, err)
	}
	t2, err := s.CreateDevTask(ctx, DevTask{WorkspaceID: w.ID, Kind: "research", Title: "调研", DependsOn: []int64{1}, CreatedBy: "user"})
	if err != nil || t2.Seq != 2 || len(t2.DependsOn) != 1 || t2.CreatedBy != "user" {
		t.Fatalf("任务 2 = %+v（err=%v）", t2, err)
	}
	if _, err := s.CreateDevTask(ctx, DevTask{WorkspaceID: w.ID, Kind: "epic", Title: "x"}); !errors.Is(err, ErrInvalidDevTask) {
		t.Fatalf("不合法的种类 = %v", err)
	}
	now := time.Now()
	t1.Status, t1.Branch, t1.Rounds, t1.Report, t1.StartedAt, t1.Approved, t1.Feedback = DevTaskRunning, "llmgate/t1-x", 2, `{"round":2}`, &now, true, "再改改"
	if err := s.SaveDevTask(ctx, t1); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetDevTaskBySeq(ctx, w.ID, 1)
	if got.Status != DevTaskRunning || got.Branch != "llmgate/t1-x" || got.Rounds != 2 || got.Report != `{"round":2}` || got.StartedAt == nil ||
		!got.Approved || got.Feedback != "再改改" || got.FinishedAt != nil {
		t.Fatalf("读回 = %+v", got)
	}
	open, _ := s.ListOpenDevTasks(ctx)
	if len(open) != 2 {
		t.Fatalf("未结束的任务 = %d", len(open))
	}
	t2.Status = DevTaskDone
	_ = s.SaveDevTask(ctx, t2)
	if open, _ = s.ListOpenDevTasks(ctx); len(open) != 1 || open[0].ID != t1.ID {
		t.Fatalf("done 之后未结束的任务 = %+v", open)
	}
	if _, err := s.AppendDevTaskEvent(ctx, DevTaskEvent{TaskID: t1.ID, Kind: "created", Actor: "main", Body: "登录页"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendDevTaskEvent(ctx, DevTaskEvent{TaskID: t1.ID, Kind: "dispatched", Actor: "orchestrator", Meta: `{"profile":"x"}`}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendDevTaskEvent(ctx, DevTaskEvent{TaskID: "nope", Kind: "x"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的任务落事件 = %v", err)
	}
	evs, _ := s.ListDevTaskEvents(ctx, t1.ID)
	if len(evs) != 2 || evs[0].Kind != "created" || evs[1].Meta != `{"profile":"x"}` {
		t.Fatalf("事件 = %+v", evs)
	}
	if err := s.SetDevTaskBacklogStatus(ctx, w.ID, []int64{b.ID}, BacklogClosed); err != nil {
		t.Fatal(err)
	}
	if items, _ := s.ListDevTaskBacklog(ctx, w.ID, false); len(items) != 0 {
		t.Fatalf("关掉后未关闭的需求 = %+v", items)
	}
	if items, _ := s.ListDevTaskBacklog(ctx, w.ID, true); len(items) != 1 {
		t.Fatalf("全部需求 = %+v", items)
	}

	// 级联：删工作空间，任务、事件、需求、设置、配置都没了。
	_ = s.PutDevTaskSettings(ctx, DefaultDevTaskSettings(w.ID))
	if _, err := s.CreateDevTaskProfile(ctx, DevTaskProfile{WorkspaceID: w.ID, Name: "e", Role: DevTaskRoleExecutor, Tool: "codex"}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteWorkspace(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetDevTask(ctx, t1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("级联后任务 = %v", err)
	}
	if evs, _ := s.ListDevTaskEvents(ctx, t1.ID); len(evs) != 0 {
		t.Fatalf("级联后事件 = %+v", evs)
	}
	if ps, _ := s.ListDevTaskProfiles(ctx, w.ID); len(ps) != 0 {
		t.Fatalf("级联后配置 = %+v", ps)
	}
	if items, _ := s.ListDevTaskBacklog(ctx, w.ID, true); len(items) != 0 {
		t.Fatalf("级联后需求 = %+v", items)
	}
}

func TestDevChatRolesAndInbox(t *testing.T) {
	s, w := devTaskFixture(t)
	ctx := context.Background()
	main, err := s.CreateDevChatWith(ctx, NewDevChat{WorkspaceID: w.ID, Tool: "claude", ViaGate: true, Role: DevChatRoleMain, ProfileID: "p1", Title: "主对话", Model: "opus"})
	if err != nil || main.Role != DevChatRoleMain || main.ProfileID != "p1" || main.Title != "主对话" || main.Model != "opus" {
		t.Fatalf("主对话 = %+v（err=%v）", main, err)
	}
	if _, err := s.CreateDevChatWith(ctx, NewDevChat{WorkspaceID: w.ID, Tool: "codex", Role: DevChatRoleMain}); !errors.Is(err, ErrConflict) {
		t.Fatalf("第二个主对话 = %v", err)
	}
	if _, err := s.CreateDevChatWith(ctx, NewDevChat{WorkspaceID: "nope", Tool: "codex", Role: DevChatRoleMain}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的工作空间 = %v", err)
	}
	ex1, _ := s.CreateDevChatWith(ctx, NewDevChat{WorkspaceID: w.ID, Tool: "codex", Role: DevChatRoleExecutor, TaskID: "T1", Dir: "/home/pi/workspaces/.llmgate/demo/t1"})
	ex2, _ := s.CreateDevChatWith(ctx, NewDevChat{WorkspaceID: w.ID, Tool: "codex", Role: DevChatRoleExecutor, TaskID: "T1"})
	if ex1.Dir == "" || ex1.TaskID != "T1" {
		t.Fatalf("执行对话 = %+v", ex1)
	}
	if byTask, _ := s.ListDevChatsByTask(ctx, "T1"); len(byTask) != 2 || byTask[0].ID != ex1.ID || byTask[1].ID != ex2.ID {
		t.Fatalf("任务的对话 = %+v", byTask)
	}
	if got, err := s.GetDevChatByRole(ctx, w.ID, DevChatRoleMain); err != nil || got.ID != main.ID {
		t.Fatalf("按角色取 = %+v（err=%v）", got, err)
	}
	if _, err := s.GetDevChatByRole(ctx, w.ID, DevChatRoleOrchestrator); !errors.Is(err, ErrNotFound) {
		t.Fatalf("没有编排对话 = %v", err)
	}
	if err := s.UpdateDevChat(ctx, main.ID, "", "sess-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDevChatProfile(ctx, main.ID, "p2"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetDevChat(ctx, main.ID); got.ProfileID != "p2" || got.SessionID != "sess-1" {
		t.Fatalf("换配置（只改模型）不清会话：%+v", got)
	}
	if err := s.SetDevChatLaunch(ctx, main.ID, "codex", false, "p3", "gpt", "high"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetDevChat(ctx, main.ID); got.Tool != "codex" || got.ViaGate || got.SessionID != "" || got.Model != "gpt" || got.Effort != "high" || got.ProfileID != "p3" {
		t.Fatalf("换工具后 = %+v", got)
	}
	_ = s.UpdateDevChat(ctx, main.ID, "", "sess-2")
	if err := s.ClearDevChatSession(ctx, main.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetDevChat(ctx, main.ID); got.SessionID != "" {
		t.Fatalf("重开后会话 = %q", got.SessionID)
	}

	// 收件箱：按到达顺序取走全部；放回；撤回 / 改写只对没取走的用户消息。
	a, err := s.AppendInbox(ctx, InboxItem{ChatID: main.ID, Source: InboxSourceUser, Category: InboxDecision, Body: "第一条"})
	if err != nil {
		t.Fatal(err)
	}
	sys, _ := s.AppendInbox(ctx, InboxItem{ChatID: main.ID, Source: InboxSourceSystem, Category: InboxInfo, Kind: "merged", TaskID: "T1", Body: "合入了", Meta: `{"task_seq":1}`})
	c, _ := s.AppendInbox(ctx, InboxItem{ChatID: main.ID, Source: InboxSourceUser, Category: InboxDecision, Body: "第三条"})
	if _, err := s.AppendInbox(ctx, InboxItem{ChatID: "nope", Source: InboxSourceUser, Category: InboxDecision, Body: "x"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的对话 = %v", err)
	}
	if err := s.RewriteInbox(ctx, main.ID, c.ID, "第三条（改）"); err != nil {
		t.Fatal(err)
	}
	if err := s.RewriteInbox(ctx, main.ID, sys.ID, "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("改写系统项 = %v", err)
	}
	if err := s.WithdrawInbox(ctx, main.ID, sys.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("撤回系统项 = %v", err)
	}
	pending, _ := s.PendingInbox(ctx, main.ID)
	if len(pending) != 3 || pending[2].Body != "第三条（改）" || pending[1].Meta != `{"task_seq":1}` {
		t.Fatalf("待处理 = %+v", pending)
	}
	taken, err := s.TakeInbox(ctx, main.ID)
	if err != nil || len(taken) != 3 || taken[0].ID != a.ID || taken[0].TakenAt == nil {
		t.Fatalf("取走 = %+v（err=%v）", taken, err)
	}
	if pending, _ := s.PendingInbox(ctx, main.ID); len(pending) != 0 {
		t.Fatalf("取走后还剩 %d", len(pending))
	}
	if err := s.WithdrawInbox(ctx, main.ID, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("撤回已取走的 = %v", err)
	}
	if again, _ := s.TakeInbox(ctx, main.ID); len(again) != 0 {
		t.Fatalf("再取 = %+v", again)
	}
	if err := s.ReturnInbox(ctx, main.ID, []int64{a.ID, c.ID}); err != nil {
		t.Fatal(err)
	}
	if pending, _ := s.PendingInbox(ctx, main.ID); len(pending) != 2 || pending[0].ID != a.ID || pending[1].ID != c.ID || pending[0].TakenAt != nil {
		t.Fatalf("放回后 = %+v", pending)
	}
	if err := s.WithdrawInbox(ctx, main.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	refs, err := s.AddDevChatImages(ctx, main.ID, []DevChatImage{{MIME: "image/png", Width: 1, Height: 1, Data: []byte("png")}})
	if err != nil || len(refs) != 1 || refs[0].Bytes != 3 {
		t.Fatalf("存图 = %+v（err=%v）", refs, err)
	}
	if err := s.DeleteDevChatImages(ctx, main.ID, []int64{refs[0].ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetDevChatImage(ctx, main.ID, refs[0].ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("删图后 = %v", err)
	}
	if err := s.DeleteDevChat(ctx, main.ID); err != nil {
		t.Fatal(err)
	}
	if pending, _ := s.PendingInbox(ctx, main.ID); len(pending) != 0 {
		t.Fatalf("删对话后收件箱 = %+v", pending)
	}
}
