package admin_test

// 「智能体 → 工作空间」端点验收：路由暴露档位、读数形状、先校验后落地（仓库 / 分支 / 凭证
// 不通就不建）、凭证明文只经设备解封交给假主机（不回响应、不进日志）、删除可选连同目录、
// 主机解除纳管级联。

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/llm-net/llm-gate/firmware/internal/devhost/devhosttest"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/tunnelctx"
)

type workspaceDTO struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	HostID    int64  `json:"host_id"`
	HostName  string `json:"host_name"`
	HostReady bool   `json:"host_ready"`
	Devd      *struct {
		Status  string `json:"status"`
		Version string `json:"version"`
	} `json:"devd"`
	Name            string `json:"name"`
	Path            string `json:"path"`
	RepoURL         string `json:"repo_url"`
	Branch          string `json:"branch"`
	CredentialID    string `json:"credential_id"`
	CredentialLabel string `json:"credential_label"`
	Template        string `json:"template"`
	TemplateName    string `json:"template_name"`
	CreatedAt       string `json:"created_at"`
}

type workspacesBody struct {
	Workspaces    []workspaceDTO `json:"workspaces"`
	DaemonVersion string         `json:"daemon_version"`
	Hosts         []struct {
		ID        int64  `json:"id"`
		Name      string `json:"name"`
		DevdReady bool   `json:"devd_ready"`
	} `json:"hosts"`
	Credentials []struct {
		ID    string `json:"id"`
		Label string `json:"label"`
	} `json:"credentials"`
}

func TestWorkspacesExposure(t *testing.T) {
	e := newEnv(t)
	lister, ok := e.h.(tunnelctx.RouteLister)
	if !ok {
		t.Fatal("管理面 handler 不暴露路由表")
	}
	tiers := map[string]tunnelctx.Exposure{}
	for _, r := range lister.TunnelRoutes() {
		tiers[r.Pattern] = r.Exposure
	}
	for pattern, want := range map[string]tunnelctx.Exposure{
		"GET /admin/v1/workspaces":                   tunnelctx.Admin,
		"POST /admin/v1/workspaces":                  tunnelctx.LANOnly,
		"GET /admin/v1/workspaces/{id}":              tunnelctx.Admin,
		"DELETE /admin/v1/workspaces/{id}":           tunnelctx.LANOnly,
		"PUT /admin/v1/workspaces/{id}/launch-modes": tunnelctx.LANOnly,
	} {
		tier, found := tiers[pattern]
		if !found {
			t.Fatalf("路由 %s 没注册", pattern)
		}
		if tier != want {
			t.Fatalf("%s 档位 = %v，期望 %v", pattern, tier, want)
		}
	}
	for _, ep := range []struct{ method, path string }{
		{"GET", "/admin/v1/workspaces"}, {"POST", "/admin/v1/workspaces"},
		{"GET", "/admin/v1/workspaces/x"}, {"DELETE", "/admin/v1/workspaces/x"},
	} {
		wantStatus(t, e.do(ep.method, ep.path, "", `{}`), http.StatusUnauthorized)
	}
}

// TestWorkspacesLifecycle：读数形状、同步校验，以及存量（dir 布局）工作空间照旧可用——列表标旧式、按原形状删除；
// 主机上有工作空间（新旧都算）就不能再建，删光之后才空出来；主机解除纳管级联。新布局的建立流程见
// workspacejob_test.go。
func TestWorkspacesLifecycle(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	host := withDevHosts(t, e, devhosttest.Options{Username: "dev", Git: "git version 2.43.0", Repos: map[string]devhosttest.FakeRepo{
		"https://github.com/octocat/hello.git": {Branches: []string{"main"}},
	}})
	id := enrollDevHost(t, e, root, host, "worker", "dev", true)
	hostID, _ := strconv.ParseInt(id, 10, 64)

	// 空读数：工作节点在可选列表里（没装 devd → devd_ready=false），凭证列表空，带上固件内嵌的 devd 版本。
	var list workspacesBody
	response := e.do("GET", "/admin/v1/workspaces", root, "")
	wantStatus(t, response, http.StatusOK)
	decodeInto(t, response, &list)
	if len(list.Workspaces) != 0 || len(list.Hosts) != 1 || list.Hosts[0].ID != hostID || list.Hosts[0].DevdReady || len(list.Credentials) != 0 ||
		list.DaemonVersion == "" {
		t.Fatalf("初始读数 = %+v", list)
	}
	var one struct {
		Credential credentialDTO `json:"credential"`
	}
	response = e.do("POST", "/admin/v1/credentials", root,
		`{"kind":"git","name":"工作账号","host":"github.com","username":"octocat","secret":"`+testCredentialToken+`"}`)
	wantStatus(t, response, http.StatusCreated)
	decodeInto(t, response, &one)
	credID := one.Credential.ID

	// 同步校验：不建任务。
	for name, body := range map[string]string{
		"缺名称":    `{"host_id":` + id + `}`,
		"名称非法":   `{"host_id":` + id + `,"name":"a b"}`,
		"地址非法":   `{"host_id":` + id + `,"name":"x","repo_url":"ftp://x/y"}`,
		"没仓库有分支": `{"host_id":` + id + `,"name":"x","branch":"main"}`,
		"没仓库有凭证": `{"host_id":` + id + `,"name":"x","credential_id":"` + credID + `"}`,
		"未知类型":   `{"kind":"other","host_id":` + id + `,"name":"x"}`,
	} {
		response = e.do("POST", "/admin/v1/workspaces", root, body)
		wantStatus(t, response, http.StatusBadRequest)
		if code := errCode(t, response); code != "invalid_workspace" {
			t.Fatalf("%s：错误码 = %q", name, code)
		}
	}
	response = e.do("POST", "/admin/v1/workspaces", root, `{"host_id":999,"name":"x"}`)
	wantStatus(t, response, http.StatusNotFound)
	response = e.do("POST", "/admin/v1/workspaces", root, `{"host_id":`+id+`,"name":"x","repo_url":"https://github.com/octocat/hello.git","credential_id":"nope"}`)
	wantStatus(t, response, http.StatusNotFound)
	if code := errCode(t, response); code != "credential_not_found" {
		t.Fatalf("错误码 = %q", code)
	}

	// 存量：同一台主机上的两个 dir 布局工作空间（升级前建的）照旧列出、标旧式。
	ctx := t.Context()
	home := host.Home()
	legacy, err := e.st.CreateWorkspace(ctx, store.NewWorkspace{HostID: hostID, Name: "private", Path: home + "/workspaces/private",
		RepoURL: "https://github.com/octocat/hello.git", Branch: "main", CredentialID: credID})
	if err != nil {
		t.Fatal(err)
	}
	scratch, err := e.st.CreateWorkspace(ctx, store.NewWorkspace{Kind: store.WorkspaceKindProject, HostID: hostID, Name: "scratch", Path: home + "/workspaces/scratch"})
	if err != nil {
		t.Fatal(err)
	}
	var detailed struct {
		Workspaces []hostWorkspaceDTO `json:"workspaces"`
		Hosts      []struct {
			ID       int64 `json:"id"`
			Occupied bool  `json:"occupied"`
		} `json:"hosts"`
	}
	response = e.do("GET", "/admin/v1/workspaces", root, "")
	decodeInto(t, response, &detailed)
	if len(detailed.Workspaces) != 2 || !detailed.Workspaces[0].Legacy || detailed.Workspaces[0].Layout != "dir" ||
		detailed.Workspaces[0].CredentialLabel != "工作账号（octocat@github.com）" || !detailed.Hosts[0].Occupied {
		t.Fatalf("存量读数 = %+v", detailed)
	}
	// 有工作空间的主机不能再建（新旧都算），不连主机。
	before := len(host.Execs())
	response = e.do("POST", "/admin/v1/workspaces", root, `{"host_id":`+id+`,"name":"fresh"}`)
	wantStatus(t, response, http.StatusConflict)
	if code := errCode(t, response); code != "host_has_workspace" || len(host.Execs()) != before {
		t.Fatalf("错误码 = %q，连了主机 %v", code, len(host.Execs()) != before)
	}
	// 凭证删掉：空间还在，凭证字段缺席。
	wantStatus(t, e.do("DELETE", "/admin/v1/credentials/"+credID, root, ""), http.StatusNoContent)
	if got := getHostWorkspace(t, e, root, legacy.ID); got.CredentialID != "" || got.CredentialLabel != "" {
		t.Fatalf("删凭证后 = %+v", got)
	}
	// 存量按原形状删除：不删目录 / 连同目录。
	wantStatus(t, e.do("DELETE", "/admin/v1/workspaces/"+scratch.ID, root, `{}`), http.StatusNoContent)
	wantStatus(t, e.do("DELETE", "/admin/v1/workspaces/"+legacy.ID, root, `{"remove_dir":true}`), http.StatusNoContent)
	wantStatus(t, e.do("DELETE", "/admin/v1/workspaces/"+legacy.ID, root, ""), http.StatusNotFound)

	// 删光以后主机空出来：新建的是 host 布局。
	ws := createWorkspace(t, e, root, `{"host_id":`+id+`,"name":"hello","repo_url":"https://github.com/octocat/hello.git"}`)
	if ws.Layout != "host" || ws.Legacy || !strings.HasSuffix(ws.Path, "/workspace") || ws.HostName != "工作站" {
		t.Fatalf("新布局 = %+v", ws)
	}

	// 主机解除纳管：空间级联删除。
	wantStatus(t, e.do("DELETE", "/admin/v1/agent-hosts/"+id, root, `{"remove_key":false}`), http.StatusOK)
	response = e.do("GET", "/admin/v1/workspaces", root, "")
	decodeInto(t, response, &list)
	if len(list.Workspaces) != 0 || len(list.Hosts) != 0 {
		t.Fatalf("主机解除纳管后 = %+v", list)
	}
}

func TestWorkspacesRefusedForManagedHost(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	host := withDevHosts(t, e, devhosttest.Options{Username: "root", Git: "git version 2.43.0"})
	id := enrollDevHost(t, e, root, host, "managed", "root", false)
	response := e.do("POST", "/admin/v1/workspaces", root, `{"host_id":`+id+`,"name":"x"}`)
	wantStatus(t, response, http.StatusConflict)
	if code := errCode(t, response); code != "host_kind_not_allowed" {
		t.Fatalf("错误码 = %q", code)
	}
	// 受控纳管的主机不在可选列表里。
	var list workspacesBody
	response = e.do("GET", "/admin/v1/workspaces", root, "")
	decodeInto(t, response, &list)
	if len(list.Hosts) != 0 {
		t.Fatalf("可选主机 = %+v", list.Hosts)
	}
}

// TestWorkspaceLaunchModes：开发工具勾选的启动方式缺省是空表，整份替换后在读数里；工具名、取值与「至少一种」校验，
// VM 工作空间同样可以勾直接启动，创作工作空间没有这一项。
func TestWorkspaceLaunchModes(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	ctx := t.Context()
	node, err := e.st.CreateAgentHost(ctx, store.NewAgentHost{Kind: store.AgentHostKindVMNode, Address: "10.0.0.9", Port: 22, Username: "root"})
	if err != nil {
		t.Fatal(err)
	}
	vmHost, err := e.st.CreateAgentHost(ctx, store.NewAgentHost{Kind: store.AgentHostKindWorker, ViaHostID: node.ID, Address: "172.30.250.2", Port: 22, Username: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	direct, err := e.st.CreateAgentHost(ctx, store.NewAgentHost{Kind: store.AgentHostKindWorker, Address: "192.168.1.10", Port: 22, Username: "pi"})
	if err != nil {
		t.Fatal(err)
	}
	dev, err := e.st.CreateWorkspace(ctx, store.NewWorkspace{HostID: direct.ID, Name: "demo", Path: "/home/pi/workspaces/demo"})
	if err != nil {
		t.Fatal(err)
	}
	poster, err := e.st.CreateWorkspace(ctx, store.NewWorkspace{Kind: store.WorkspaceKindStudio, HostID: direct.ID, Name: "poster", Path: "/home/pi/workspaces/poster", Template: "general"})
	if err != nil {
		t.Fatal(err)
	}
	onVM, err := e.st.CreateWorkspace(ctx, store.NewWorkspace{Kind: store.WorkspaceKindProject, HostID: vmHost.ID, Name: "vm", Path: "/home/dev/workspace", Layout: store.WorkspaceLayoutHost})
	if err != nil {
		t.Fatal(err)
	}
	type one struct {
		Workspace struct {
			LaunchModes map[string][]string `json:"launch_modes"`
		} `json:"workspace"`
	}
	read := func(resp *http.Response) map[string][]string {
		t.Helper()
		var body one
		decodeInto(t, resp, &body)
		if body.Workspace.LaunchModes == nil {
			t.Fatal("读数缺 launch_modes")
		}
		return body.Workspace.LaunchModes
	}
	put := func(id, body string) *http.Response {
		return e.do("PUT", "/admin/v1/workspaces/"+id+"/launch-modes", root, body)
	}

	resp := e.do("GET", "/admin/v1/workspaces/"+dev.ID, root, "")
	wantStatus(t, resp, http.StatusOK)
	if got := read(resp); len(got) != 0 {
		t.Fatalf("缺省启动方式 = %v", got)
	}
	// 去重、按「经 gate、直接启动」的顺序存。
	resp = put(dev.ID, `{"launch_modes":{"claude":["direct"],"codex":["direct","gate","direct"]}}`)
	wantStatus(t, resp, http.StatusOK)
	if got := read(resp); len(got) != 2 || !slices.Equal(got["claude"], []string{"direct"}) || !slices.Equal(got["codex"], []string{"gate", "direct"}) {
		t.Fatalf("写入后 = %v", got)
	}
	resp = e.do("GET", "/admin/v1/workspaces/"+dev.ID, root, "")
	wantStatus(t, resp, http.StatusOK)
	if got := read(resp); !slices.Equal(got["claude"], []string{"direct"}) {
		t.Fatalf("重读 = %v", got)
	}
	for _, bad := range []string{`{"launch_modes":{"vim":["gate"]}}`, `{"launch_modes":{"claude":["ssh"]}}`, `{"launch_modes":{"claude":[]}}`} {
		resp = put(dev.ID, bad)
		wantStatus(t, resp, http.StatusBadRequest)
		if code := errCode(t, resp); code != "invalid_launch_modes" {
			t.Fatalf("%s 错误码 = %q", bad, code)
		}
	}
	// 整份替换：空表回到全部两种都给。
	resp = put(dev.ID, `{"launch_modes":{}}`)
	wantStatus(t, resp, http.StatusOK)
	if got := read(resp); len(got) != 0 {
		t.Fatalf("清空后 = %v", got)
	}

	// VM 工作空间与直连主机一样，可以勾直接启动。
	resp = put(onVM.ID, `{"launch_modes":{"claude":["gate","direct"],"codex":["direct"]}}`)
	wantStatus(t, resp, http.StatusOK)
	if got := read(resp); !slices.Equal(got["claude"], []string{"gate", "direct"}) || !slices.Equal(got["codex"], []string{"direct"}) {
		t.Fatalf("VM 写入后 = %v", got)
	}

	resp = put(poster.ID, `{"launch_modes":{"claude":["gate"]}}`)
	wantStatus(t, resp, http.StatusConflict)
	if code := errCode(t, resp); code != "invalid_workspace" {
		t.Fatalf("创作工作空间错误码 = %q", code)
	}
	wantStatus(t, put("01MISSING", `{"launch_modes":{}}`), http.StatusNotFound)
}
