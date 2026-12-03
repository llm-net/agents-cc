package admin_test

// 工作空间建立任务的端点验收（workspacejob.go / workspaces.go / vmnode.go）：
//
//   - 直连主机：一对一（有工作空间的主机 409 host_has_workspace）、固定路径 ~/workspace、先校验后落地（clone 失败任务
//     停在那一步、可重试）、deploy key 等确认、专属 Key 与 gate / 开发工具、删除前检查、删除按选择归档 Key；第一步补齐
//     基础环境（devd / git / tmux：缺 root 与免密 sudo 时建任务前 409 或那一步 sudo_failed，没有包管理器装不了 git 即
//     tool_missing，tmux 装不上只标 warning）；
//   - Firecracker 节点：假节点上的真 vmd + 假 Firecracker，建 VM → 经节点中转预置纳管 → devd → Key / gate / 工具 →
//     deploy key 确认 → clone → 写行，全程不出网；VM 生命周期、VM 上直接启动、删除连 VM 一起销毁并归档 Key；
//   - 失败放弃销毁、设备重启后中断的任务只能放弃；新路由的暴露档位。

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/agenthost"
	"github.com/llm-net/llm-gate/firmware/internal/devchat"
	"github.com/llm-net/llm-gate/firmware/internal/devhost"
	"github.com/llm-net/llm-gate/firmware/internal/devhost/devhosttest"
	"github.com/llm-net/llm-gate/firmware/internal/devtask"
	"github.com/llm-net/llm-gate/firmware/internal/gatehelper"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/tunnelctx"
	"github.com/llm-net/llm-gate/firmware/internal/vmd"
	"github.com/llm-net/llm-gate/firmware/internal/vmd/vmdtest"
)

type wsJobStepDTO struct {
	Name      string `json:"name"`
	Status    string `json:"status"`
	Warning   bool   `json:"warning"`
	Detail    string `json:"detail"`
	Error     string `json:"error"`
	ErrorCode string `json:"error_code"`
}

type wsJobDTO struct {
	ID          string         `json:"id"`
	Kind        string         `json:"kind"`
	Name        string         `json:"name"`
	Placement   string         `json:"placement"`
	HostID      int64          `json:"host_id"`
	NodeID      int64          `json:"node_id"`
	Status      string         `json:"status"`
	Error       string         `json:"error"`
	ErrorCode   string         `json:"error_code"`
	Revision    int64          `json:"revision"`
	Steps       []wsJobStepDTO `json:"steps"`
	GitAuth     string         `json:"git_auth"`
	DeployKey   string         `json:"deploy_key"`
	Confirmed   bool           `json:"confirmed"`
	KeyID       int64          `json:"key_id"`
	KeyLabel    string         `json:"key_label"`
	Interrupted bool           `json:"interrupted"`
	VM          *struct {
		ID string `json:"id"`
		IP string `json:"ip"`
	} `json:"vm"`
}

type wsVMDTO struct {
	ID                 string `json:"id"`
	NodeID             int64  `json:"node_id"`
	NodeName           string `json:"node_name"`
	State              string `json:"state"`
	VCPUs              int    `json:"vcpus"`
	MemoryMiB          int    `json:"memory_mib"`
	DiskGiB            int    `json:"disk_gib"`
	IP                 string `json:"ip"`
	ImageVersion       string `json:"image_version"`
	FirecrackerVersion string `json:"firecracker_version"`
	Autostart          bool   `json:"autostart"`
	SSHJump            string `json:"ssh_jump"`
}

type hostWorkspaceDTO struct {
	workspaceDTO
	Layout       string   `json:"layout"`
	Legacy       bool     `json:"legacy"`
	GitAuth      string   `json:"git_auth"`
	GitDeployPub string   `json:"git_deploy_pub"`
	KeyID        int64    `json:"key_id"`
	KeyLabel     string   `json:"key_label"`
	VM           *wsVMDTO `json:"vm"`
}

// withFleet 装配能连多台假主机的管理器：不钉拨号目标，按纳管时记下的地址（各假主机的回环端口）真拨；经节点中转
// 的 VM 走节点的转发。
func withFleet(t *testing.T, e *env) *devhost.Manager {
	t.Helper()
	hosts := agenthost.New(agenthost.Options{Store: e.st})
	e.srv.SetAgentHosts(hosts)
	dev := devhost.New(devhost.Options{Store: e.st, Hosts: hosts, Binaries: devhosttest.FakeBinaries{}})
	e.srv.SetDevHosts(dev)
	return dev
}

// fleetHost 起一台假主机并按 kind 纳管（第一次纳管前生成访问证书、纳管时配置免密 sudo），回主机 id。
func fleetHost(t *testing.T, e *env, root string, opt devhosttest.Options, kind, name string) (*devhosttest.Host, string) {
	t.Helper()
	return fleetHostSudo(t, e, root, opt, kind, name, true)
}

// fleetHostSudo 同 fleetHost，sudo 为假时纳管不配置免密 sudo。
func fleetHostSudo(t *testing.T, e *env, root string, opt devhosttest.Options, kind, name string, sudo bool) (*devhosttest.Host, string) {
	t.Helper()
	if opt.Password == "" {
		opt.Password = devPassword
	}
	if opt.Username == "" {
		opt.Username = "dev"
	}
	host := devhosttest.New(t, opt)
	e.do("POST", "/admin/v1/agent-hosts/certificate", root, `{}`)
	addr, port := host.Addr()
	body := `{"name":"` + name + `","kind":"` + kind + `","address":"` + addr + `","port":` + strconv.Itoa(port) + `,"username":"` + opt.Username +
		`","password":"` + devPassword + `","configure_sudo":` + strconv.FormatBool(sudo) + `}`
	resp := e.do("POST", "/admin/v1/agent-hosts", root, body)
	wantStatus(t, resp, http.StatusOK)
	var one struct {
		Host struct {
			ID     int64  `json:"id"`
			Status string `json:"status"`
		} `json:"host"`
	}
	decodeInto(t, resp, &one)
	if one.Host.Status != "ready" {
		t.Fatalf("纳管 %s 后 = %+v", name, one.Host)
	}
	return host, strconv.FormatInt(one.Host.ID, 10)
}

// postWorkspace 发起建立，期望 202，回任务快照。
func postWorkspace(t *testing.T, e *env, root, body string) wsJobDTO {
	t.Helper()
	resp := e.do("POST", "/admin/v1/workspaces", root, body)
	wantStatus(t, resp, http.StatusAccepted)
	var one struct {
		Job wsJobDTO `json:"job"`
	}
	decodeInto(t, resp, &one)
	if one.Job.ID == "" || len(one.Job.Steps) == 0 {
		t.Fatalf("任务快照 = %+v", one.Job)
	}
	return one.Job
}

// waitJob 陪等到任务不再执行中（成功、失败、等确认或已放弃）。
func waitJob(t *testing.T, e *env, root, id string) wsJobDTO {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	rev := int64(-1)
	for time.Now().Before(deadline) {
		resp := e.do("GET", "/admin/v1/workspaces/"+id+"/job/wait?revision="+strconv.FormatInt(rev, 10), root, "")
		wantStatus(t, resp, http.StatusOK)
		var one struct {
			Job wsJobDTO `json:"job"`
		}
		decodeInto(t, resp, &one)
		switch one.Job.Status {
		case "succeeded", "failed", "waiting", "aborted":
			return one.Job
		}
		rev = one.Job.Revision
	}
	t.Fatalf("任务 %s 没在时限内结束", id)
	return wsJobDTO{}
}

// createWorkspace 建立并等它成功，回工作空间读数。
func createWorkspace(t *testing.T, e *env, root, body string) hostWorkspaceDTO {
	t.Helper()
	job := postWorkspace(t, e, root, body)
	done := waitJob(t, e, root, job.ID)
	if done.Status != "succeeded" {
		t.Fatalf("建立任务 = %+v", done)
	}
	return getHostWorkspace(t, e, root, job.ID)
}

func getHostWorkspace(t *testing.T, e *env, root, id string) hostWorkspaceDTO {
	t.Helper()
	resp := e.do("GET", "/admin/v1/workspaces/"+id, root, "")
	wantStatus(t, resp, http.StatusOK)
	var one struct {
		Workspace hostWorkspaceDTO `json:"workspace"`
	}
	decodeInto(t, resp, &one)
	return one.Workspace
}

func stepOf(job wsJobDTO, name string) wsJobStepDTO {
	for _, st := range job.Steps {
		if st.Name == name {
			return st
		}
	}
	return wsJobStepDTO{}
}

func TestWorkspaceJobExposure(t *testing.T) {
	e := newEnv(t)
	lister := e.h.(tunnelctx.RouteLister)
	tiers := map[string]tunnelctx.Exposure{}
	for _, r := range lister.TunnelRoutes() {
		tiers[r.Pattern] = r.Exposure
	}
	for pattern, want := range map[string]tunnelctx.Exposure{
		"GET /admin/v1/workspaces/{id}/job":                tunnelctx.Admin,
		"GET /admin/v1/workspaces/{id}/job/wait":           tunnelctx.Admin,
		"POST /admin/v1/workspaces/{id}/job/continue":      tunnelctx.LANOnly,
		"POST /admin/v1/workspaces/{id}/job/retry":         tunnelctx.LANOnly,
		"POST /admin/v1/workspaces/{id}/job/abort":         tunnelctx.LANOnly,
		"GET /admin/v1/workspaces/{id}/delete-check":       tunnelctx.Admin,
		"POST /admin/v1/workspaces/refresh":                tunnelctx.LANOnly,
		"GET /admin/v1/workspaces/{id}/vm":                 tunnelctx.Admin,
		"POST /admin/v1/workspaces/{id}/vm/{action}":       tunnelctx.LANOnly,
		"GET /admin/v1/vm-nodes/{id}":                      tunnelctx.Admin,
		"PUT /admin/v1/vm-nodes/{id}/settings":             tunnelctx.LANOnly,
		"PUT /admin/v1/vm-nodes/{id}/ingress":              tunnelctx.LANOnly,
		"PUT /admin/v1/workspaces/{id}/vm/http-routes":     tunnelctx.LANOnly,
		"POST /admin/v1/vm-nodes/{id}/components/check":    tunnelctx.LANOnly,
		"POST /admin/v1/vm-nodes/{id}/manifests":           tunnelctx.LANOnly,
		"POST /admin/v1/vm-nodes/{id}/firecracker/install": tunnelctx.LANOnly,
		"POST /admin/v1/vm-nodes/{id}/firecracker/upload":  tunnelctx.LANOnly,
		"POST /admin/v1/vm-nodes/{id}/images/install":      tunnelctx.LANOnly,
		"POST /admin/v1/vm-nodes/{id}/images/upload":       tunnelctx.LANOnly,
		"DELETE /admin/v1/vm-nodes/{id}/images/{version}":  tunnelctx.LANOnly,
	} {
		tier, found := tiers[pattern]
		if !found {
			t.Fatalf("路由 %s 没注册", pattern)
		}
		if tier != want {
			t.Fatalf("%s 档位 = %v，期望 %v", pattern, tier, want)
		}
	}
	wantStatus(t, e.do("GET", "/admin/v1/workspaces/x/job", "", ""), http.StatusUnauthorized)
	wantStatus(t, e.do("GET", "/admin/v1/vm-nodes/1", "", ""), http.StatusUnauthorized)
}

// TestWorkspaceJobDirectHost：直连主机的新布局全流程。
func TestWorkspaceJobDirectHost(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	withFleet(t, e)
	const repo = "https://github.com/acme/private.git"
	host, id := fleetHost(t, e, root, devhosttest.Options{Git: "git version 2.43.0", Repos: map[string]devhosttest.FakeRepo{
		repo: {Branches: []string{"main"}, User: "octocat", Token: testCredentialToken},
	}}, "worker", "工作站")
	_, other := fleetHost(t, e, root, devhosttest.Options{Git: "git version 2.43.0"}, "worker", "备用机")
	resp := e.do("POST", "/admin/v1/credentials", root,
		`{"kind":"git","name":"工作账号","host":"github.com","username":"octocat","secret":"`+testCredentialToken+`"}`)
	wantStatus(t, resp, http.StatusCreated)
	var cred struct {
		Credential credentialDTO `json:"credential"`
	}
	decodeInto(t, resp, &cred)

	// 同步校验：放置方式、git 凭据形态与仓库地址的组合不对就 400，不建任务。
	for name, body := range map[string]string{
		"没有放置方式":             `{"name":"x"}`,
		"令牌不给凭证":             `{"host_id":` + id + `,"name":"x","repo_url":"` + repo + `","git_auth":"token"}`,
		"deploy key 配 https": `{"host_id":` + id + `,"name":"x","repo_url":"` + repo + `","git_auth":"deploy_key"}`,
		"未知工具":               `{"host_id":` + id + `,"name":"x","tools":["vim"],"gate_base_url":"http://10.0.0.2"}`,
		"新 Key 没设备地址":        `{"host_id":` + id + `,"name":"x","key":{"mode":"new"}}`,
	} {
		resp = e.do("POST", "/admin/v1/workspaces", root, body)
		wantStatus(t, resp, http.StatusBadRequest)
		if code := errCode(t, resp); code != "invalid_workspace" {
			t.Fatalf("%s：错误码 = %q", name, code)
		}
	}

	// 私有仓库没带凭证：任务停在 clone（repo_auth_failed），主机上不留目录、设备上不落行；带上凭证重试不行
	// （凭证是建任务时定的），放弃后按正确入参重建。
	job := postWorkspace(t, e, root, `{"host_id":`+id+`,"name":"app","repo_url":"`+repo+`"}`)
	if job.Placement != "host" || job.GitAuth != "host" || len(job.Steps) != 3 || job.Steps[0].Name != "base" || job.Steps[1].Name != "clone" ||
		job.Steps[2].Name != "finish" {
		t.Fatalf("直连主机、没有 Key 与工具的任务只有基础环境、clone 与写行：%+v", job)
	}
	// 同一台主机上的第二个任务 409。
	resp = e.do("POST", "/admin/v1/workspaces", root, `{"host_id":`+id+`,"name":"again"}`)
	wantStatus(t, resp, http.StatusConflict)
	if code := errCode(t, resp); code != "host_has_workspace" {
		t.Fatalf("错误码 = %q", code)
	}
	failed := waitJob(t, e, root, job.ID)
	if failed.Status != "failed" || failed.ErrorCode != "repo_auth_failed" || stepOf(failed, "clone").Status != "failed" ||
		stepOf(failed, "base").Status != "succeeded" {
		t.Fatalf("失败的任务 = %+v", failed)
	}
	// 基础环境那一步装上了 devd（主机上原本没有）。
	if !host.Installed() {
		t.Fatal("基础环境那一步没装 devd")
	}
	if len(host.Workspaces()) != 0 {
		t.Fatalf("失败的 clone 留下了目录：%+v", host.Workspaces())
	}
	var list struct {
		Workspaces []hostWorkspaceDTO `json:"workspaces"`
		Jobs       []wsJobDTO         `json:"jobs"`
		Hosts      []struct {
			ID       int64 `json:"id"`
			Occupied bool  `json:"occupied"`
		} `json:"hosts"`
	}
	resp = e.do("GET", "/admin/v1/workspaces", root, "")
	decodeInto(t, resp, &list)
	if len(list.Workspaces) != 0 || len(list.Jobs) != 1 || list.Jobs[0].ID != job.ID || list.Jobs[0].Status != "failed" {
		t.Fatalf("失败任务应列在 jobs 里：%+v", list)
	}
	// 重试同一步照样失败（凭证没变）；放弃后任务结束、主机空出来。
	resp = e.do("POST", "/admin/v1/workspaces/"+job.ID+"/job/retry", root, "")
	wantStatus(t, resp, http.StatusOK)
	if again := waitJob(t, e, root, job.ID); again.Status != "failed" || again.ErrorCode != "repo_auth_failed" {
		t.Fatalf("重试 = %+v", again)
	}
	wantStatus(t, e.do("POST", "/admin/v1/workspaces/"+job.ID+"/job/abort", root, ""), http.StatusAccepted)
	if aborted := waitJob(t, e, root, job.ID); aborted.Status != "aborted" {
		t.Fatalf("放弃 = %+v", aborted)
	}

	// 带凭证：成功，固定路径 ~/workspace，令牌只到主机、不进响应与日志。
	ws := createWorkspace(t, e, root, `{"host_id":`+id+`,"name":"app","repo_url":"`+repo+`","branch":"main","credential_id":"`+cred.Credential.ID+`"}`)
	if ws.Layout != "host" || ws.Legacy || !strings.HasSuffix(ws.Path, "/workspace") || ws.GitAuth != "host" || ws.KeyID != 0 || ws.VM != nil ||
		ws.CredentialID != cred.Credential.ID {
		t.Fatalf("新布局工作空间 = %+v", ws)
	}
	if got := host.Workspaces()["app"]; got.User != "octocat" || got.Token != testCredentialToken || got.Path != ws.Path {
		t.Fatalf("主机上的工作空间 = %+v", got)
	}
	if strings.Contains(e.buf.String(), testCredentialToken) {
		t.Fatal("令牌写进了日志")
	}
	// 一对一：这台主机不能再建，列表里标 occupied。
	resp = e.do("POST", "/admin/v1/workspaces", root, `{"host_id":`+id+`,"name":"second"}`)
	wantStatus(t, resp, http.StatusConflict)
	if code := errCode(t, resp); code != "host_has_workspace" {
		t.Fatalf("错误码 = %q", code)
	}
	resp = e.do("GET", "/admin/v1/workspaces", root, "")
	decodeInto(t, resp, &list)
	for _, h := range list.Hosts {
		if strconv.FormatInt(h.ID, 10) == id && !h.Occupied {
			t.Fatalf("有工作空间的主机应标 occupied：%+v", list.Hosts)
		}
	}
	if len(list.Jobs) != 0 {
		t.Fatalf("成功与放弃的任务不再列出：%+v", list.Jobs)
	}

	// 删除前检查：主机报的未提交改动 / 未推送分支 / stash 原样带回。
	host.SetRepoStatus(ws.Path, devhosttest.FakeRepoStatus{Dirty: 2, Unpushed: []string{"feature/x"}, Stashes: 1})
	resp = e.do("GET", "/admin/v1/workspaces/"+ws.ID+"/delete-check", root, "")
	wantStatus(t, resp, http.StatusOK)
	var check struct {
		Check devhost.DeleteCheck `json:"check"`
	}
	decodeInto(t, resp, &check)
	if !check.Check.Exists || len(check.Check.Repos) == 0 || check.Check.Repos[0].Dirty != 2 || check.Check.Repos[0].Stashes != 1 ||
		len(check.Check.Repos[0].Unpushed) != 1 {
		t.Fatalf("删除前检查 = %+v", check.Check)
	}

	// 另一台主机：新建专属 Key、装 gate 与 codex；删除时按选择归档 Key、收目录。
	otherHost := list.Hosts
	_ = otherHost
	ws2 := createWorkspace(t, e, root, `{"host_id":`+other+`,"name":"scratch","key":{"mode":"new"},"tools":["codex"],"gate_base_url":"http://10.0.0.2"}`)
	if ws2.KeyID == 0 || ws2.KeyLabel != "工作空间 scratch" {
		t.Fatalf("专属 Key = %d / %q", ws2.KeyID, ws2.KeyLabel)
	}
	key, err := e.st.GetAPIKeyByID(context.Background(), ws2.KeyID)
	if err != nil || key.Archived() {
		t.Fatalf("专属 Key = %+v（err=%v）", key, err)
	}
	wantStatus(t, e.do("DELETE", "/admin/v1/workspaces/"+ws2.ID, root, `{"remove_dir":true,"archive_key":true}`), http.StatusNoContent)
	if key, _ := e.st.GetAPIKeyByID(context.Background(), ws2.KeyID); !key.Archived() {
		t.Fatal("删除时选了归档，专属 Key 应已归档")
	}
	// 删除之后主机空出来，可以再建。
	createWorkspace(t, e, root, `{"host_id":`+other+`,"name":"again"}`)
	wantStatus(t, e.do("DELETE", "/admin/v1/workspaces/"+ws.ID, root, `{"remove_dir":true}`), http.StatusNoContent)
	if _, still := host.Workspaces()["app"]; still {
		t.Fatal("连同目录的删除没删主机上的 ~/workspace")
	}
}

// TestWorkspaceJobDirectHostExistingKey：直连主机选一把现有 Key：只写进主机上的 gate，不建专属 Key、不记进工作空间
// 行，删除时选了归档、放弃任务都不归档它。
func TestWorkspaceJobDirectHostExistingKey(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	withFleet(t, e)
	const repo = "https://github.com/acme/private.git"
	host, id := fleetHost(t, e, root, devhosttest.Options{Git: "git version 2.43.0", Repos: map[string]devhosttest.FakeRepo{
		repo: {Branches: []string{"main"}, User: "octocat", Token: testCredentialToken},
	}}, "worker", "工作站")
	key, plaintext := e.createKey(root, "团队共用")
	keyID := strconv.FormatInt(key.ID, 10)
	off, _ := e.createKey(root, "停用的")
	wantStatus(t, e.do("PATCH", "/admin/v1/keys/"+strconv.FormatInt(off.ID, 10), root, `{"disabled":true}`), http.StatusOK)

	for name, c := range map[string]struct {
		body   string
		status int
		code   string
	}{
		"没选 Key":    {`{"host_id":` + id + `,"name":"x","key":{"mode":"existing"},"gate_base_url":"http://10.0.0.2"}`, http.StatusBadRequest, "invalid_workspace"},
		"Key 不存在":   {`{"host_id":` + id + `,"name":"x","key":{"mode":"existing","key_id":999},"gate_base_url":"http://10.0.0.2"}`, http.StatusNotFound, "key_not_found"},
		"Key 已停用":   {`{"host_id":` + id + `,"name":"x","key":{"mode":"existing","key_id":` + strconv.FormatInt(off.ID, 10) + `},"gate_base_url":"http://10.0.0.2"}`, http.StatusConflict, "key_disabled"},
		"没有设备地址":    {`{"host_id":` + id + `,"name":"x","key":{"mode":"existing","key_id":` + keyID + `}}`, http.StatusBadRequest, "invalid_workspace"},
		"未知 Key 选项": {`{"host_id":` + id + `,"name":"x","key":{"mode":"keep"},"gate_base_url":"http://10.0.0.2"}`, http.StatusBadRequest, "invalid_workspace"},
	} {
		resp := e.do("POST", "/admin/v1/workspaces", root, c.body)
		wantStatus(t, resp, c.status)
		if code := errCode(t, resp); code != c.code {
			t.Fatalf("%s：错误码 = %q", name, code)
		}
	}

	// 私有仓库没带凭证：gate 那一步已把所选 Key 写进主机，clone 失败；放弃任务不归档这把共用的 Key。
	job := postWorkspace(t, e, root, `{"host_id":`+id+`,"name":"app","repo_url":"`+repo+`","key":{"mode":"existing","key_id":`+keyID+`},"gate_base_url":"http://10.0.0.2"}`)
	var names []string
	for _, st := range job.Steps {
		names = append(names, st.Name)
	}
	if want := []string{"base", "gate", "clone", "finish"}; !slices.Equal(names, want) {
		t.Fatalf("步骤 = %v，期望 %v", names, want)
	}
	failed := waitJob(t, e, root, job.ID)
	if failed.Status != "failed" || stepOf(failed, "gate").Status != "succeeded" || failed.KeyID != 0 {
		t.Fatalf("失败的任务 = %+v", failed)
	}
	if g := host.Gate(); g.LastKey != plaintext || g.Base != "http://10.0.0.2" || !g.HasKey {
		t.Fatalf("主机上的 gate 没用上所选 Key：%+v", g)
	}
	wantStatus(t, e.do("POST", "/admin/v1/workspaces/"+job.ID+"/job/abort", root, `{}`), http.StatusAccepted)
	if aborted := waitJob(t, e, root, job.ID); aborted.Status != "aborted" {
		t.Fatalf("放弃后 = %+v", aborted)
	}
	if k, err := e.st.GetAPIKeyByID(context.Background(), key.ID); err != nil || k.Archived() {
		t.Fatalf("放弃任务归档了共用的 Key：%+v（err=%v）", k, err)
	}

	// 不带仓库重建：成功，工作空间行没有专属 Key；删除时选了归档也不动这把 Key。
	ws := createWorkspace(t, e, root, `{"host_id":`+id+`,"name":"app","key":{"mode":"existing","key_id":`+keyID+`},"gate_base_url":"http://10.0.0.2"}`)
	if ws.KeyID != 0 || ws.KeyLabel != "" {
		t.Fatalf("现有 Key 不应记成专属 Key：%d / %q", ws.KeyID, ws.KeyLabel)
	}
	// 主机上已装的 gate 与固件内嵌的版本不同：gate 那一步设置之后再 gate update（内嵌制品由 make 生成，没有时不比）。
	if gatehelper.Version() != "" && host.Gate().Version != "fake-gate-updated" {
		t.Fatalf("建立任务没升级版本不同的 gate：%+v", host.Gate())
	}
	wantStatus(t, e.do("DELETE", "/admin/v1/workspaces/"+ws.ID, root, `{"remove_dir":true,"archive_key":true}`), http.StatusNoContent)
	if k, err := e.st.GetAPIKeyByID(context.Background(), key.ID); err != nil || k.Archived() {
		t.Fatalf("删除工作空间归档了共用的 Key：%+v（err=%v）", k, err)
	}
	if strings.Contains(e.buf.String(), plaintext) {
		t.Fatal("Key 明文写进了日志")
	}
}

// TestWorkspaceJobRetryEditTools：装工具那一步失败（claude 装不上）时，重试可带 tools 改选开发工具：去掉 claude 后
// 那一步通过；装好工具之后再改选答 409。
func TestWorkspaceJobRetryEditTools(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	withFleet(t, e)
	const repo = "https://github.com/acme/private.git"
	_, id := fleetHost(t, e, root, devhosttest.Options{Git: "git version 2.43.0", Repos: map[string]devhosttest.FakeRepo{
		repo: {Branches: []string{"main"}, User: "octocat", Token: testCredentialToken},
	}, Command: func(command, _ string) (string, int, bool) {
		if strings.HasSuffix(command, "' claude install") {
			return "gate: 这把 API Key 当前没有可用于 claude 的模型；请在管理台配置\n", 1, true
		}
		return "", 0, false
	}}, "worker", "工作站")

	job := postWorkspace(t, e, root, `{"kind":"project","host_id":`+id+`,"name":"app","repo_url":"`+repo+`","key":{"mode":"new"},"tools":["codex","claude"],"gate_base_url":"http://10.0.0.2"}`)
	failed := waitJob(t, e, root, job.ID)
	if failed.Status != "failed" || stepOf(failed, "tools").Status != "failed" || !strings.Contains(stepOf(failed, "tools").Error, "claude") {
		t.Fatalf("装 claude 失败的任务 = %+v", failed)
	}
	// 不认识的工具 400，任务原样留在失败上。
	resp := e.do("POST", "/admin/v1/workspaces/"+job.ID+"/job/retry", root, `{"tools":["vim"]}`)
	wantStatus(t, resp, http.StatusBadRequest)
	if code := errCode(t, resp); code != "invalid_workspace" {
		t.Fatalf("错误码 = %q", code)
	}
	// 去掉 claude 重试：装工具那一步通过，前面成功的步骤不重跑；私有仓库没带凭证，停在 clone。
	resp = e.do("POST", "/admin/v1/workspaces/"+job.ID+"/job/retry", root, `{"tools":["codex"]}`)
	wantStatus(t, resp, http.StatusOK)
	var one struct {
		Job wsJobDTO `json:"job"`
	}
	decodeInto(t, resp, &one)
	if one.Job.KeyID != failed.KeyID || stepOf(one.Job, "key").Status != "succeeded" || stepOf(one.Job, "tools").Status == "failed" {
		t.Fatalf("改选后的任务 = %+v", one.Job)
	}
	again := waitJob(t, e, root, job.ID)
	if again.Status != "failed" || stepOf(again, "tools").Status != "succeeded" || stepOf(again, "clone").Status != "failed" {
		t.Fatalf("去掉 claude 后 = %+v", again)
	}
	var tools struct {
		Job struct {
			Tools []string `json:"tools"`
		} `json:"job"`
	}
	decodeInto(t, e.do("GET", "/admin/v1/workspaces/"+job.ID+"/job", root, ""), &tools)
	if !slices.Equal(tools.Job.Tools, []string{"codex"}) {
		t.Fatalf("任务的工具清单 = %v", tools.Job.Tools)
	}
	// 工具已经装好：再改选 409。
	resp = e.do("POST", "/admin/v1/workspaces/"+job.ID+"/job/retry", root, `{"tools":[]}`)
	wantStatus(t, resp, http.StatusConflict)
	if code := errCode(t, resp); code != "workspace_job_state" {
		t.Fatalf("错误码 = %q", code)
	}
	wantStatus(t, e.do("POST", "/admin/v1/workspaces/"+job.ID+"/job/abort", root, `{}`), http.StatusAccepted)
	waitJob(t, e, root, job.ID)

	// 去掉全部工具：装工具那一步从步骤里拿掉，任务建成。
	job = postWorkspace(t, e, root, `{"host_id":`+id+`,"name":"plain","key":{"mode":"new"},"tools":["claude"],"gate_base_url":"http://10.0.0.2"}`)
	if failed := waitJob(t, e, root, job.ID); failed.Status != "failed" || stepOf(failed, "tools").Status != "failed" {
		t.Fatalf("装 claude 失败的任务 = %+v", failed)
	}
	wantStatus(t, e.do("POST", "/admin/v1/workspaces/"+job.ID+"/job/retry", root, `{"tools":[]}`), http.StatusOK)
	done := waitJob(t, e, root, job.ID)
	var names []string
	for _, st := range done.Steps {
		names = append(names, st.Name)
	}
	if done.Status != "succeeded" || !slices.Equal(names, []string{"base", "key", "gate", "clone", "finish"}) {
		t.Fatalf("去掉全部工具后 = %+v（步骤 %v）", done, names)
	}
}

// TestWorkspaceJobDeployKey：deploy key 形态在 clone 前等管理员确认。
func TestWorkspaceJobDeployKey(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	withFleet(t, e)
	const repo = "git@github.com:acme/app.git"
	host, id := fleetHost(t, e, root, devhosttest.Options{Git: "git version 2.43.0", Repos: map[string]devhosttest.FakeRepo{
		repo: {Branches: []string{"main"}},
	}}, "worker", "工作站")
	job := postWorkspace(t, e, root, `{"kind":"project","host_id":`+id+`,"name":"app","repo_url":"`+repo+`","git_auth":"deploy_key"}`)
	waiting := waitJob(t, e, root, job.ID)
	if waiting.Status != "waiting" || stepOf(waiting, "clone").Status != "waiting" || !strings.HasPrefix(waiting.DeployKey, "ssh-ed25519 ") ||
		waiting.DeployKey != strings.TrimSpace(host.DeployKey()) {
		t.Fatalf("等确认的任务 = %+v（主机上的公钥 %q）", waiting, host.DeployKey())
	}
	// 管理员没真加就点继续：clone 失败，加上之后重试成功。
	wantStatus(t, e.do("POST", "/admin/v1/workspaces/"+job.ID+"/job/continue", root, ""), http.StatusOK)
	failed := waitJob(t, e, root, job.ID)
	if failed.Status != "failed" || failed.ErrorCode != "repo_auth_failed" {
		t.Fatalf("没加 deploy key 就继续 = %+v", failed)
	}
	host.AddDeployKey(repo, waiting.DeployKey)
	wantStatus(t, e.do("POST", "/admin/v1/workspaces/"+job.ID+"/job/retry", root, ""), http.StatusOK)
	if done := waitJob(t, e, root, job.ID); done.Status != "succeeded" {
		t.Fatalf("加上 deploy key 后重试 = %+v", done)
	}
	ws := getHostWorkspace(t, e, root, job.ID)
	if ws.Kind != "project" || ws.GitAuth != "deploy_key" || ws.GitDeployPub != waiting.DeployKey {
		t.Fatalf("工作空间 = %+v", ws)
	}
	if got := host.Workspaces()["app"]; !strings.Contains(got.SSHCommand, "llmgate_deploy_ed25519") {
		t.Fatalf("仓库没设 core.sshCommand：%+v", got)
	}
	// 不是 deploy key 形态的任务不能 continue。
	wantStatus(t, e.do("POST", "/admin/v1/workspaces/"+job.ID+"/job/continue", root, ""), http.StatusConflict)
}

// currentDevd 把主机行记成「devd 已就绪、就是本固件内嵌的版本」（假二进制提供者的版本是 test），基础环境那一步据此跳过 devd。
func currentDevd(t *testing.T, e *env, id string) {
	t.Helper()
	if _, err := e.st.SetAgentHostDevd(context.Background(), store.AgentHostDevdState{ID: mustID(t, id), Version: "test", Home: "/home/dev",
		Status: store.DevdStatusReady}); err != nil {
		t.Fatal(err)
	}
}

// TestWorkspaceJobBaseInstalls：直连主机的第一步把缺的 devd、git、tmux 都装上（免密 sudo，主机有包管理器），之后 clone
// 空工作空间也用得上 git。
func TestWorkspaceJobBaseInstalls(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	withFleet(t, e)
	host, id := fleetHost(t, e, root, devhosttest.Options{Pkg: "apt-get"}, "worker", "裸机")
	if host.Installed() || host.Git() != "" || host.Tmux() != "" {
		t.Fatal("假主机起步应什么都没装")
	}
	job := postWorkspace(t, e, root, `{"host_id":`+id+`,"name":"fresh"}`)
	if job.Steps[0].Name != "base" {
		t.Fatalf("直连主机的第一步应是 base：%+v", job.Steps)
	}
	done := waitJob(t, e, root, job.ID)
	base := stepOf(done, "base")
	if done.Status != "succeeded" || base.Status != "succeeded" || base.Warning || base.Detail != "已安装 devd、git、tmux" {
		t.Fatalf("基础环境装齐后的任务 = %+v", done)
	}
	if !host.Installed() || host.Git() == "" || host.Tmux() == "" {
		t.Fatalf("主机上 devd %v、git %q、tmux %q", host.Installed(), host.Git(), host.Tmux())
	}
	row, err := e.st.GetAgentHost(context.Background(), mustID(t, id))
	if err != nil || row.Devd.Status != store.DevdStatusReady || row.Devd.Version == "" {
		t.Fatalf("主机行的 devd = %+v（err=%v）", row.Devd, err)
	}
	if ws := getHostWorkspace(t, e, root, job.ID); !ws.HostReady || !strings.HasSuffix(ws.Path, "/workspace") ||
		ws.Devd == nil || ws.Devd.Status != store.DevdStatusReady || ws.Devd.Version != row.Devd.Version {
		t.Fatalf("工作空间 = %+v（devd %+v）", ws, ws.Devd)
	}
}

// TestWorkspaceJobBaseTmuxWarning：主机上没有包管理器时 tmux 装不上——不挡建立，基础环境那一步标 warning 并说明终端不持久；
// devd 已是内嵌版本且就绪时不重装。
func TestWorkspaceJobBaseTmuxWarning(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	withFleet(t, e)
	host, id := fleetHost(t, e, root, devhosttest.Options{Git: "git version 2.43.0"}, "worker", "无包管理器")
	currentDevd(t, e, id)
	done := waitJob(t, e, root, postWorkspace(t, e, root, `{"host_id":`+id+`,"name":"plain"}`).ID)
	base := stepOf(done, "base")
	if done.Status != "succeeded" || base.Status != "succeeded" || !base.Warning || !strings.Contains(base.Detail, "tmux") ||
		!strings.Contains(base.Detail, "不持久") {
		t.Fatalf("tmux 装不上的任务 = %+v", done)
	}
	if host.Installed() {
		t.Fatal("devd 已是内嵌版本且就绪，不该重装")
	}
}

// TestWorkspaceJobBaseChecksDevd：devd 装着、版本也对，只是最近一次检查不就绪（多半是上次没连上）——建任务前不要求
// root，基础环境那一步先检查一次，就绪了就不重装。
func TestWorkspaceJobBaseChecksDevd(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	withFleet(t, e)
	host, id := fleetHost(t, e, root, devhosttest.Options{Git: "git version 2.43.0", Tmux: "tmux 3.4"}, "worker", "上次没连上")
	wantStatus(t, e.do("POST", "/admin/v1/agent-hosts/"+id+"/devd/install", root, `{}`), http.StatusOK)
	if _, err := e.st.SetAgentHostDevd(context.Background(), store.AgentHostDevdState{ID: mustID(t, id), Version: "test", Home: "/home/dev",
		Status: store.DevdStatusError, LastError: "连不上"}); err != nil {
		t.Fatal(err)
	}
	installs := 0
	for _, cmd := range host.Execs() {
		if strings.Contains(cmd.Command+cmd.Stdin, "install --user") {
			installs++
		}
	}
	if installs == 0 {
		t.Fatal("没认出先前那次安装 devd 的命令")
	}
	done := waitJob(t, e, root, postWorkspace(t, e, root, `{"host_id":`+id+`,"name":"recheck"}`).ID)
	base := stepOf(done, "base")
	if done.Status != "succeeded" || base.Status != "succeeded" || base.Warning || base.Detail != "主机基础环境已就绪" {
		t.Fatalf("先检查 devd 的任务 = %+v", done)
	}
	after := 0
	for _, cmd := range host.Execs() {
		if strings.Contains(cmd.Command+cmd.Stdin, "install --user") {
			after++
		}
	}
	if after != installs {
		t.Fatalf("devd 检查就绪后不该重装：安装命令 %d → %d", installs, after)
	}
}

// TestWorkspaceJobBaseNeedsRoot：要装东西须 root 或免密 sudo——devd 要装时建任务之前就 409 sudo_failed（不连主机）；
// devd 就绪而缺 git 时那一步 sudo_failed、不去装；只缺 tmux 时只标 warning；有免密 sudo 但没有包管理器装不了 git 即
// tool_missing。
func TestWorkspaceJobBaseNeedsRoot(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	withFleet(t, e)

	// 没有 devd、非 root、没有免密 sudo：建任务之前 409，不建任务、不连主机。
	bare, bareID := fleetHostSudo(t, e, root, devhosttest.Options{Pkg: "apt-get", Git: "git version 2.43.0"}, "worker", "无免密 sudo", false)
	before := len(bare.Execs())
	resp := e.do("POST", "/admin/v1/workspaces", root, `{"host_id":`+bareID+`,"name":"x"}`)
	wantStatus(t, resp, http.StatusConflict)
	if code := errCode(t, resp); code != "sudo_failed" {
		t.Fatalf("错误码 = %q", code)
	}
	if len(bare.Execs()) != before {
		t.Fatal("建任务前的校验不该连主机")
	}
	var list struct {
		Jobs []wsJobDTO `json:"jobs"`
	}
	decodeInto(t, e.do("GET", "/admin/v1/workspaces", root, ""), &list)
	if len(list.Jobs) != 0 {
		t.Fatalf("被拒的请求不该建任务：%+v", list.Jobs)
	}

	// devd 已就绪、缺 git：那一步 sudo_failed，说明缺的是 git，主机上不去装。
	currentDevd(t, e, bareID)
	bareNoGit, noGitID := fleetHostSudo(t, e, root, devhosttest.Options{Pkg: "apt-get"}, "worker", "无 git", false)
	currentDevd(t, e, noGitID)
	failed := waitJob(t, e, root, postWorkspace(t, e, root, `{"host_id":`+noGitID+`,"name":"nogit"}`).ID)
	if failed.Status != "failed" || failed.ErrorCode != "sudo_failed" || stepOf(failed, "base").Status != "failed" ||
		!strings.Contains(failed.Error, "git") || !strings.Contains(failed.Error, "免密 sudo") {
		t.Fatalf("缺 git 又没有免密 sudo 的任务 = %+v", failed)
	}
	if bareNoGit.Git() != "" {
		t.Fatal("没有免密 sudo 时不该去装 git")
	}

	// devd 就绪、git 在、只缺 tmux：没有免密 sudo 装不了，照样建成、标 warning。
	done := waitJob(t, e, root, postWorkspace(t, e, root, `{"host_id":`+bareID+`,"name":"notmux"}`).ID)
	base := stepOf(done, "base")
	if done.Status != "succeeded" || !base.Warning || !strings.Contains(base.Detail, "tmux") || bare.Tmux() != "" {
		t.Fatalf("只缺 tmux 的任务 = %+v", done)
	}

	// 有免密 sudo、缺 git、没有包管理器：tool_missing，请管理员手工装。
	_, noPkgID := fleetHost(t, e, root, devhosttest.Options{}, "worker", "无包管理器")
	currentDevd(t, e, noPkgID)
	missing := waitJob(t, e, root, postWorkspace(t, e, root, `{"host_id":`+noPkgID+`,"name":"nopkg"}`).ID)
	if missing.Status != "failed" || missing.ErrorCode != "tool_missing" || !strings.Contains(missing.Error, "手工装好 git") {
		t.Fatalf("没有包管理器、缺 git 的任务 = %+v", missing)
	}
}

// fcNode 起一台假 Firecracker 节点：纳管成 vm_node、装 vmd、装好 Firecracker 与一个镜像；VM 里的假主机带 git 与仓库。
func fcNode(t *testing.T, e *env, root string, repos map[string]devhosttest.FakeRepo) (*devhosttest.Host, string) {
	t.Helper()
	node, id := fleetHost(t, e, root, devhosttest.Options{Username: "root", Arch: "x86_64"}, "vm_node", "fc-01")
	node.SetVMNodeOptions(vmdtest.Options{})
	resp := e.do("POST", "/admin/v1/agent-hosts/"+id+"/devd/install", root, `{}`)
	wantStatus(t, resp, http.StatusOK)
	if !node.VMNode().Installed() {
		t.Fatal("假节点上没装上 vmd")
	}
	node.VMNode().Provision("1.17.0", "2609011200-abcd")
	node.VMNode().SetVMOptions(func(_ string, opt devhosttest.Options) devhosttest.Options {
		opt.Git = "git version 2.43.0"
		opt.Repos = repos
		return opt
	})
	return node, id
}

// TestVMWorkspaceLifecycle：Firecracker 节点上的 VM 工作空间全流程。
func TestVMWorkspaceLifecycle(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	withFleet(t, e)
	const repo = "git@github.com:acme/app.git"
	node, nodeID := fcNode(t, e, root, map[string]devhosttest.FakeRepo{repo: {Branches: []string{"main"}}})

	// 节点页：vmd 的实时读数。
	resp := e.do("GET", "/admin/v1/vm-nodes/"+nodeID, root, "")
	wantStatus(t, resp, http.StatusOK)
	var page struct {
		Report *vmd.NodeReport `json:"report"`
		VMs    []struct {
			ID            string `json:"id"`
			WorkspaceName string `json:"workspace_name"`
		} `json:"vms"`
	}
	decodeInto(t, resp, &page)
	if page.Report == nil || !page.Report.Ready || page.Report.Firecracker.Current != "1.17.0" || len(page.Report.Images) != 1 || len(page.VMs) != 0 {
		t.Fatalf("节点页 = %+v", page)
	}
	// 规格越界与容量不足同步拒绝。
	resp = e.do("POST", "/admin/v1/workspaces", root, `{"placement":"vm","vm":{"node_id":`+nodeID+`,"vcpus":64},"name":"x","gate_base_url":"http://10.0.0.2"}`)
	wantStatus(t, resp, http.StatusBadRequest)
	resp = e.do("POST", "/admin/v1/workspaces", root, `{"placement":"vm","vm":{"node_id":`+nodeID+`,"memory_mib":65536},"name":"x","gate_base_url":"http://10.0.0.2"}`)
	wantStatus(t, resp, http.StatusConflict)
	if code := errCode(t, resp); code != vmd.CodeCapacity {
		t.Fatalf("容量不足错误码 = %q", code)
	}
	// VM 必须给设备地址。
	resp = e.do("POST", "/admin/v1/workspaces", root, `{"placement":"vm","vm":{"node_id":`+nodeID+`},"name":"x"}`)
	wantStatus(t, resp, http.StatusBadRequest)

	job := postWorkspace(t, e, root, `{"kind":"project","placement":"vm","vm":{"node_id":`+nodeID+`,"vcpus":2,"memory_mib":4096,"disk_gib":32},"name":"demo","repo_url":"`+repo+`","tools":["codex"],"gate_base_url":"http://10.0.0.2"}`)
	want := []string{"vm", "provision", "devd", "deploy_key", "key", "gate", "tools", "clone", "setup", "finish"}
	if len(job.Steps) != len(want) || job.GitAuth != "deploy_key" {
		t.Fatalf("VM 任务的步骤 = %+v", job)
	}
	for i, name := range want {
		if job.Steps[i].Name != name {
			t.Fatalf("第 %d 步 = %q，期望 %q", i, job.Steps[i].Name, name)
		}
	}
	waiting := waitJob(t, e, root, job.ID)
	if waiting.Status != "waiting" || waiting.VM == nil || waiting.VM.IP == "" || waiting.DeployKey == "" || waiting.KeyID == 0 || waiting.HostID == 0 {
		t.Fatalf("等 deploy key 确认的 VM 任务 = %+v", waiting)
	}
	vmHost := node.VMNode().VMHost(waiting.VM.ID)
	if vmHost == nil {
		t.Fatal("节点上没起 VM")
	}
	// VM 里的 gate 用的是专属 Key，codex 经 gate 装上了。
	if g := vmHost.Gate(); g.Version == "" || !g.HasKey || g.Base != "http://10.0.0.2" {
		t.Fatalf("VM 里的 gate = %+v", g)
	}
	if _, ok := vmHost.DevTools()["codex"]; !ok {
		t.Fatalf("VM 里没装 codex：%+v", vmHost.DevTools())
	}
	vmHost.AddDeployKey(repo, waiting.DeployKey)
	wantStatus(t, e.do("POST", "/admin/v1/workspaces/"+job.ID+"/job/continue", root, ""), http.StatusOK)
	if done := waitJob(t, e, root, job.ID); done.Status != "succeeded" {
		t.Fatalf("确认后的任务 = %+v", done)
	}
	if runs := vmHost.VMSetupRuns(); runs != 1 {
		t.Fatalf("clone 之后应补跑一次 setup，实际 %d 次", runs)
	}
	ws := getHostWorkspace(t, e, root, job.ID)
	if ws.VM == nil || ws.VM.State != "running" || ws.VM.VCPUs != 2 || ws.VM.MemoryMiB != 4096 || ws.VM.DiskGiB != 32 || ws.VM.NodeName != "fc-01" ||
		ws.VM.ImageVersion != "2609011200-abcd" || !strings.HasPrefix(ws.VM.SSHJump, "ssh -J root@") || !ws.HostReady || ws.KeyLabel != "工作空间 demo" ||
		!strings.HasSuffix(ws.Path, "/workspace") {
		t.Fatalf("VM 工作空间 = %+v（vm %+v）", ws, ws.VM)
	}
	// 登记成的主机行：经节点中转，不能单独解除纳管；节点有 VM 不能解除纳管。
	vmHostID := strconv.FormatInt(ws.HostID, 10)
	resp = e.do("DELETE", "/admin/v1/agent-hosts/"+vmHostID, root, `{}`)
	wantStatus(t, resp, http.StatusConflict)
	if code := errCode(t, resp); code != "vm_host_managed" {
		t.Fatalf("错误码 = %q", code)
	}
	resp = e.do("DELETE", "/admin/v1/agent-hosts/"+nodeID, root, `{}`)
	wantStatus(t, resp, http.StatusConflict)
	if code := errCode(t, resp); code != "node_has_vms" {
		t.Fatalf("错误码 = %q", code)
	}
	// VM 上同样可以直接启动：直接启动的终端照常转给 VM 里的 devd。
	resp = e.do("POST", "/admin/v1/agent-hosts/"+vmHostID+"/console/tmux/sessions", root, `{"name":"ws-demo-main","tool":"codex","direct":true}`)
	if resp.StatusCode == http.StatusConflict && errCode(t, resp) == "direct_launch_not_allowed" {
		t.Fatal("VM 上直接启动的终端不该被拒")
	}

	// 生命周期：停 → 读数 stopped、打不开；改规格；启动。
	var one struct {
		VM wsVMDTO `json:"vm"`
	}
	resp = e.do("POST", "/admin/v1/workspaces/"+ws.ID+"/vm/stop", root, "")
	wantStatus(t, resp, http.StatusOK)
	decodeInto(t, resp, &one)
	if one.VM.State != "stopped" {
		t.Fatalf("停止后 = %+v", one.VM)
	}
	if again := getHostWorkspace(t, e, root, ws.ID); again.HostReady {
		t.Fatal("VM 停着时工作空间不该可打开")
	}
	resp = e.do("POST", "/admin/v1/workspaces/"+ws.ID+"/vm/resize", root, `{"memory_mib":8192,"disk_gib":64}`)
	wantStatus(t, resp, http.StatusOK)
	decodeInto(t, resp, &one)
	if one.VM.MemoryMiB != 8192 || one.VM.DiskGiB != 64 {
		t.Fatalf("改规格后 = %+v", one.VM)
	}
	resp = e.do("POST", "/admin/v1/workspaces/"+ws.ID+"/vm/resize", root, `{"disk_gib":16}`)
	wantStatus(t, resp, http.StatusBadRequest)
	resp = e.do("POST", "/admin/v1/workspaces/"+ws.ID+"/vm/start", root, "")
	wantStatus(t, resp, http.StatusOK)
	decodeInto(t, resp, &one)
	if one.VM.State != "running" {
		t.Fatalf("启动后 = %+v", one.VM)
	}
	resp = e.do("GET", "/admin/v1/workspaces/"+ws.ID+"/vm", root, "")
	wantStatus(t, resp, http.StatusOK)
	// 重建系统盘：vmd 换盘后设备重新装 devd（它在系统盘上）。
	before := len(vmHost.Execs())
	resp = e.do("POST", "/admin/v1/workspaces/"+ws.ID+"/vm/rebuild", root, "")
	wantStatus(t, resp, http.StatusOK)
	decodeInto(t, resp, &one)
	if one.VM.State != "running" || !vmHost.Installed() || len(vmHost.Execs()) == before {
		t.Fatalf("重建系统盘后 = %+v（devd 装着 %v）", one.VM, vmHost.Installed())
	}
	resp = e.do("POST", "/admin/v1/workspaces/"+ws.ID+"/vm/autostart", root, `{"autostart":false}`)
	wantStatus(t, resp, http.StatusOK)
	decodeInto(t, resp, &one)
	if one.VM.Autostart {
		t.Fatal("自动启动应关")
	}
	resp = e.do("POST", "/admin/v1/workspaces/"+ws.ID+"/vm/explode", root, "")
	wantStatus(t, resp, http.StatusNotFound)

	// 删除：VM 连同盘销毁、主机行删掉、专属 Key 归档；节点空了之后可以解除纳管。
	wantStatus(t, e.do("DELETE", "/admin/v1/workspaces/"+ws.ID, root, `{}`), http.StatusNoContent)
	if key, _ := e.st.GetAPIKeyByID(context.Background(), ws.KeyID); !key.Archived() {
		t.Fatal("VM 工作空间删除后专属 Key 应归档")
	}
	if _, err := e.st.GetAgentHost(context.Background(), ws.HostID); err == nil {
		t.Fatal("VM 主机行应删除")
	}
	if vms, _ := e.st.ListVMInstances(context.Background(), 0); len(vms) != 0 {
		t.Fatalf("VM 行应删除：%+v", vms)
	}
	resp = e.do("GET", "/admin/v1/vm-nodes/"+nodeID, root, "")
	decodeInto(t, resp, &page)
	if len(page.VMs) != 0 || len(page.Report.VMs) != 0 {
		t.Fatalf("删除后节点上仍有 VM：%+v", page)
	}
	wantStatus(t, e.do("DELETE", "/admin/v1/agent-hosts/"+nodeID, root, `{"remove_key":false}`), http.StatusOK)
}

// TestVMWorkspaceRefresh：节点断开那阵留下的读数（VM unknown、VM 里的 devd 连不上）在清单刷新时改回来；节点够不着时
// VM 标成 unknown，devd 的读数不动。
func TestVMWorkspaceRefresh(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	withFleet(t, e)
	node, nodeID := fcNode(t, e, root, nil)
	job := postWorkspace(t, e, root, `{"placement":"vm","vm":{"node_id":`+nodeID+`},"name":"demo","gate_base_url":"http://10.0.0.2"}`)
	if done := waitJob(t, e, root, job.ID); done.Status != "succeeded" {
		t.Fatalf("建立 = %+v", done)
	}
	ws := getHostWorkspace(t, e, root, job.ID)
	if ws.VM == nil || ws.VM.State != "running" || !ws.HostReady {
		t.Fatalf("建成的 VM 工作空间 = %+v", ws)
	}

	// 节点断开那阵：打开页把 VM 记成 unknown，终端透传把 VM 里的 devd 记成连不上。
	ctx := context.Background()
	if _, err := e.st.ObserveVMInstance(ctx, store.VMObservation{ID: ws.VM.ID, State: store.VMStateUnknown, LastError: "连接节点失败"}); err != nil {
		t.Fatal(err)
	}
	host, err := e.st.GetAgentHost(ctx, ws.HostID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.SetAgentHostDevd(ctx, store.AgentHostDevdState{ID: host.ID, Version: host.Devd.Version, Home: host.Devd.Home, Tmux: host.Devd.Tmux,
		Status: store.DevdStatusError, LastError: "中转节点：no route to host"}); err != nil {
		t.Fatal(err)
	}
	if stale := getHostWorkspace(t, e, root, ws.ID); stale.HostReady || stale.VM.State != "unknown" || stale.Devd == nil || stale.Devd.Status != "error" {
		t.Fatalf("断开后的读数 = %+v（vm %+v）", stale, stale.VM)
	}

	// 节点恢复后刷新：VM 读回 running，VM 里的 devd 补查成 ready。
	wantStatus(t, e.do("POST", "/admin/v1/workspaces/refresh", root, ""), http.StatusNoContent)
	back := getHostWorkspace(t, e, root, ws.ID)
	if back.VM.State != "running" || !back.HostReady || back.Devd == nil || back.Devd.Status != "ready" {
		t.Fatalf("刷新后的读数 = %+v（vm %+v）", back, back.VM)
	}
	if row, _ := e.st.GetVMInstance(ctx, ws.VM.ID); row.LastError != "" {
		t.Fatalf("刷新后 VM 的 last_error = %q", row.LastError)
	}

	// 节点够不着：VM 标成 unknown 并记下原因，devd 读数不动。
	node.SSH.Close()
	wantStatus(t, e.do("POST", "/admin/v1/workspaces/refresh", root, ""), http.StatusNoContent)
	down := getHostWorkspace(t, e, root, ws.ID)
	if down.VM.State != "unknown" || down.HostReady || down.Devd == nil || down.Devd.Status != "ready" {
		t.Fatalf("节点够不着时的读数 = %+v（vm %+v）", down, down.VM)
	}
	if row, _ := e.st.GetVMInstance(ctx, ws.VM.ID); row.LastError == "" {
		t.Fatal("节点够不着时应记下原因")
	}
}

// TestVMWorkspaceAbortAndInterrupted：失败的 VM 任务放弃即销毁；设备重启后孤立的 VM 列成中断任务、只能放弃。
func TestVMWorkspaceAbortAndInterrupted(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	withFleet(t, e)
	// VM 里的假主机没有这个仓库：clone 失败。
	node, nodeID := fcNode(t, e, root, nil)
	job := postWorkspace(t, e, root, `{"placement":"vm","vm":{"node_id":`+nodeID+`},"name":"broken","repo_url":"https://github.com/acme/none.git","gate_base_url":"http://10.0.0.2"}`)
	failed := waitJob(t, e, root, job.ID)
	if failed.Status != "failed" || stepOf(failed, "clone").Status != "failed" || failed.VM == nil || failed.KeyID == 0 {
		t.Fatalf("clone 失败的 VM 任务 = %+v", failed)
	}
	wantStatus(t, e.do("POST", "/admin/v1/workspaces/"+job.ID+"/job/abort", root, ""), http.StatusAccepted)
	if aborted := waitJob(t, e, root, job.ID); aborted.Status != "aborted" {
		t.Fatalf("放弃 = %+v", aborted)
	}
	if vms, _ := e.st.ListVMInstances(context.Background(), 0); len(vms) != 0 {
		t.Fatalf("放弃后 VM 行应收掉：%+v", vms)
	}
	if key, _ := e.st.GetAPIKeyByID(context.Background(), failed.KeyID); !key.Archived() {
		t.Fatal("放弃后专属 Key 应归档")
	}
	if n, _ := e.st.CountNodeVMs(context.Background(), mustID(t, nodeID)); n != 0 {
		t.Fatalf("放弃后节点上还记着 %d 台 VM", n)
	}
	if list := node.VMNode().System(); list == nil {
		t.Fatal("假节点丢了")
	}

	// 设备重启后：只剩 vm_instances 里的行（没有任务、没有工作空间行）→ 列成中断的任务，重试 409、放弃可行。
	if _, err := e.st.CreateVMInstance(context.Background(), store.NewVMInstance{ID: "orphan01", NodeID: mustID(t, nodeID), WorkspaceID: "01ORPHANWORKSPACE000000000",
		Name: "lost", VCPUs: 1, MemoryMiB: 2048, DiskGiB: 16}); err != nil {
		t.Fatal(err)
	}
	var list struct {
		Jobs []wsJobDTO `json:"jobs"`
	}
	resp := e.do("GET", "/admin/v1/workspaces", root, "")
	decodeInto(t, resp, &list)
	if len(list.Jobs) != 1 || !list.Jobs[0].Interrupted || list.Jobs[0].ID != "01ORPHANWORKSPACE000000000" || list.Jobs[0].Status != "failed" {
		t.Fatalf("孤立的 VM 应列成中断任务：%+v", list.Jobs)
	}
	resp = e.do("POST", "/admin/v1/workspaces/01ORPHANWORKSPACE000000000/job/retry", root, "")
	wantStatus(t, resp, http.StatusConflict)
	wantStatus(t, e.do("POST", "/admin/v1/workspaces/01ORPHANWORKSPACE000000000/job/abort", root, ""), http.StatusAccepted)
	if aborted := waitJob(t, e, root, "01ORPHANWORKSPACE000000000"); aborted.Status != "aborted" {
		t.Fatalf("放弃中断任务 = %+v", aborted)
	}
	if vms, _ := e.st.ListVMInstances(context.Background(), 0); len(vms) != 0 {
		t.Fatalf("放弃后孤立的 VM 行应收掉：%+v", vms)
	}
}

func mustID(t *testing.T, s string) int64 {
	t.Helper()
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// TestVMWorkspaceDirectLaunch：VM 工作空间与直连主机一样，对话、任务编排的角色配置与读模型都可以直接启动。
func TestVMWorkspaceDirectLaunch(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	ctx := context.Background()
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
	onVM, err := e.st.CreateWorkspace(ctx, store.NewWorkspace{Kind: store.WorkspaceKindProject, HostID: vmHost.ID, Name: "vm", Path: "/home/dev/workspace", Layout: store.WorkspaceLayoutHost})
	if err != nil {
		t.Fatal(err)
	}
	onHost, err := e.st.CreateWorkspace(ctx, store.NewWorkspace{Kind: store.WorkspaceKindProject, HostID: direct.ID, Name: "direct", Path: "/home/pi/workspace", Layout: store.WorkspaceLayoutHost})
	if err != nil {
		t.Fatal(err)
	}
	m := devchat.New(devchat.Options{Store: e.st, Hosts: unreachableHosts{}, Tools: devchat.DefaultTools(), Version: "test", Upstream: "http://127.0.0.1:1"})
	k := devtask.New(devtask.Options{Store: e.st, Chats: m, Hosts: unreachableHosts{}})
	t.Cleanup(func() {
		k.Shutdown()
		m.Shutdown(context.Background())
	})
	e.srv.SetDevChat(m)
	e.srv.SetDevTask(k)

	wantStatus(t, e.do("POST", "/admin/v1/workspaces/"+onVM.ID+"/devchat/chats", root, `{"tool":"claude","via_gate":false}`), http.StatusCreated)
	wantStatus(t, e.do("POST", "/admin/v1/workspaces/"+onVM.ID+"/devtask/profiles", root, `{"name":"直启执行","role":"executor","tool":"codex","via_gate":false}`), http.StatusCreated)
	// 读模型要连主机（这里连不上），只验不再因直接启动被拒。
	if resp := e.do("POST", "/admin/v1/workspaces/"+onVM.ID+"/devtask/profiles/models", root, `{"tool":"codex","via_gate":false}`); resp.StatusCode == http.StatusConflict && errCode(t, resp) == "direct_launch_not_allowed" {
		t.Fatal("VM 上直接启动的读模型不该被拒")
	}
	// 经 gate 照常；直连主机上直接启动照常。
	wantStatus(t, e.do("POST", "/admin/v1/workspaces/"+onVM.ID+"/devchat/chats", root, `{"tool":"claude","via_gate":true}`), http.StatusCreated)
	wantStatus(t, e.do("POST", "/admin/v1/workspaces/"+onHost.ID+"/devchat/chats", root, `{"tool":"claude","via_gate":false}`), http.StatusCreated)
	wantStatus(t, e.do("POST", "/admin/v1/workspaces/"+onVM.ID+"/devtask/profiles", root, `{"name":"经 gate 执行","role":"executor","tool":"codex","via_gate":true}`), http.StatusCreated)
}

// TestVMWorkspaceAbortAfterProvisionFailure：预置纳管建了主机行却没连上（VM 不认设备证书）时放弃，主机行一并删掉，
// 节点随后可以解除纳管；通用透传不通往节点上的 vmd；订阅账号在建任务前就核对。
func TestVMWorkspaceAbortAfterProvisionFailure(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	withFleet(t, e)
	node, nodeID := fcNode(t, e, root, nil)
	node.VMNode().SetVMOptions(func(_ string, opt devhosttest.Options) devhosttest.Options {
		opt.AuthorizedKeys = nil
		return opt
	})

	// 订阅账号不存在：建任务前 400，不碰节点。
	resp := e.do("POST", "/admin/v1/workspaces", root, `{"placement":"vm","vm":{"node_id":`+nodeID+`},"name":"x","gate_base_url":"http://10.0.0.2","key":{"mode":"new","subscriptions":{"codex":999}}}`)
	wantStatus(t, resp, http.StatusBadRequest)
	if code := errCode(t, resp); code != "agent_account_invalid" {
		t.Fatalf("错误码 = %q", code)
	}
	// 通用透传不通往 vmd。
	resp = e.do("POST", "/admin/v1/agent-hosts/"+nodeID+"/console/vms", root, `{}`)
	wantStatus(t, resp, http.StatusConflict)
	if code := errCode(t, resp); code != "host_kind_not_allowed" {
		t.Fatalf("错误码 = %q", code)
	}

	job := postWorkspace(t, e, root, `{"placement":"vm","vm":{"node_id":`+nodeID+`},"name":"lost","gate_base_url":"http://10.0.0.2"}`)
	failed := waitJob(t, e, root, job.ID)
	if failed.Status != "failed" || stepOf(failed, "provision").Status != "failed" {
		t.Fatalf("预置纳管失败的任务 = %+v", failed)
	}
	if failed.HostID == 0 {
		t.Fatal("预置纳管建了行却没连上时，任务应记下那一行")
	}
	// 解除纳管节点：有进行中的任务时拒绝。
	resp = e.do("DELETE", "/admin/v1/agent-hosts/"+nodeID, root, `{"remove_key":false}`)
	wantStatus(t, resp, http.StatusConflict)
	wantStatus(t, e.do("POST", "/admin/v1/workspaces/"+job.ID+"/job/abort", root, ""), http.StatusAccepted)
	if aborted := waitJob(t, e, root, job.ID); aborted.Status != "aborted" {
		t.Fatalf("放弃 = %+v", aborted)
	}
	if _, err := e.st.GetAgentHost(context.Background(), failed.HostID); err == nil {
		t.Fatal("放弃后预置纳管留下的主机行应删掉")
	}
	// 放弃过的任务不能重试。
	wantStatus(t, e.do("POST", "/admin/v1/workspaces/"+job.ID+"/job/retry", root, ""), http.StatusConflict)
	wantStatus(t, e.do("DELETE", "/admin/v1/agent-hosts/"+nodeID, root, `{"remove_key":false}`), http.StatusOK)
}
