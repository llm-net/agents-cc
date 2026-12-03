package admin

// 智能体——工作空间（store/workspaces.go + internal/devhost/workspace.go）：
//
//	GET    /admin/v1/workspaces                    读数：全部工作空间 + 建立中的任务 + 可选的工作节点、Firecracker 节点与 git 凭证
//	POST   /admin/v1/workspaces                    建立一个工作空间：排成建立任务（workspacejob.go），答 202    （LAN）
//	POST   /admin/v1/workspaces/refresh            向各 Firecracker 节点读一次 VM 现状并写回、补查在跑的 VM 里的 devd   （LAN）
//	GET    /admin/v1/workspaces/{id}               一个工作空间（打开页用）
//	GET    /admin/v1/workspaces/{id}/delete-check  删除前检查：未提交改动、未推送的分支与 stash
//	DELETE /admin/v1/workspaces/{id}               删除记录；VM 工作空间连带销毁 VM、归档专属 Key            （LAN）
//	GET    /admin/v1/workspaces/{id}/vm            VM 状态与规格（向 vmd 读一次）
//	POST   /admin/v1/workspaces/{id}/vm/{action}   start / stop / restart / rebuild / resize / autostart          （LAN）
//	PUT    /admin/v1/workspaces/{id}/vm/http-routes  VM 发布的域名（节点 HTTP 入口，vmingress.go）               （LAN）
//	PUT    /admin/v1/workspaces/{id}/launch-modes  开发工具勾选的启动方式（经 gate / 直接启动，整份替换）         （LAN）
//
// 工作空间独占一台主机（docs/firmware/workspaces.md#放置）：新建的工作空间一律是 host 布局——直连一台还没有工作空间的
// 工作节点，或在 Firecracker 节点上为它新起一台 VM——根固定为 ~/workspace；存量的 dir 布局（~/workspaces/<name>，同一
// 台主机上可以有多个）照旧可用，读数标 legacy。打开工作空间走 devd 的透传端点
// （/admin/v1/agent-hosts/{id}/console/* 与 /terminal），本文件不另起一套。
// 项目工作空间（kind = project）形态与开发工作空间相同、创建与删除走同一条路，另有任务编排（devtask.go）；
// 删除时先摘下任务编排、尽力收掉它在节点上建的 worktree 与任务分支。
// 创作工作空间（kind = studio，internal/studio）同样独占一台主机、不克隆仓库；早先的创作空间也可能落在设备数据目录下
// （host_* 全空），那种不再新建、只能管理文件。它的文件与智能体对话端点在 studio.go。
//
// §15.1：凭证令牌由设备解封一次、经 SSH 会话的 stdin 交给主机上的脚本，不回响应、不进
// 日志、不进审计 detail（审计只记凭证的账号@站点）。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/devd"
	"github.com/llm-net/llm-gate/firmware/internal/devhost"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/studio"
	"github.com/llm-net/llm-gate/firmware/internal/vmd"
)

// 审计事件名。
const (
	EventWorkspaceCreate      = "workspace.create"
	EventWorkspaceDelete      = "workspace.delete"
	EventWorkspaceLaunchModes = "workspace.launch_modes"
)

// workspaceJSON 是一个工作空间的读数，连同它所在主机与所用凭证的展示信息。
type workspaceJSON struct {
	ID string `json:"id"`
	// Kind 是类型：dev（开发工作空间，独占一台主机）、project（同 dev，另有任务编排）或 studio（创作工作空间；设备上的存量
	// 创作空间 host_* 全空）。
	Kind        string `json:"kind"`
	HostID      int64  `json:"host_id"`
	HostName    string `json:"host_name"`
	HostAddress string `json:"host_address"`
	// HostReady 报告这台主机的 devd 当前可用（装了 devd 且最近一次连得上）：打开工作空间
	// 要靠它。
	HostReady bool `json:"host_ready"`
	// Devd 是这台主机上 devd 的读数（形同主机行的 devd）：devd 归工作空间，清单页在卡片上显示它；没装即缺席。
	Devd    *agentHostDevdJSON `json:"devd,omitempty"`
	Name    string             `json:"name"`
	Path    string             `json:"path"`
	RepoURL string             `json:"repo_url,omitempty"`
	Branch  string             `json:"branch,omitempty"`
	// CredentialID / CredentialLabel 是克隆时用的凭证；凭证已删除时两者都缺席。
	CredentialID    string `json:"credential_id,omitempty"`
	CredentialLabel string `json:"credential_label,omitempty"`
	// Template / TemplateName 是创作工作空间的创作类型（studio.Template）：创建时选定一次、之后不改；
	// 开发 / 项目工作空间两者都缺席。
	Template     string `json:"template,omitempty"`
	TemplateName string `json:"template_name,omitempty" i18n:"text"`
	// Layout 是主机上的布局：host（独占主机，根在 ~/workspace）或 dir（存量，~/workspaces/<name>）；Legacy 即 dir。
	Layout string `json:"layout"`
	Legacy bool   `json:"legacy"`
	// GitAuth 是仓库凭据的形态（host / deploy_key / token）；GitDeployPub 是 deploy key 公钥。
	GitAuth      string `json:"git_auth"`
	GitDeployPub string `json:"git_deploy_pub,omitempty"`
	// KeyID / KeyLabel 是工作空间的专属 Key；没有即缺席。
	KeyID    int64  `json:"key_id,omitempty"`
	KeyLabel string `json:"key_label,omitempty"`
	// LaunchModes 是开发 / 项目工作空间里每个开发工具勾选的启动方式（工具名 → gate / direct 的非空组合，工具配置里设）；
	// 没写的工具两种都给，由界面判。恒在（可能是空对象）。
	LaunchModes map[string][]string `json:"launch_modes"`
	// VM 非空 = 这个工作空间独占 Firecracker 节点上的一台 VM（读数是最近一次向 vmd 读到的）。
	VM        *workspaceVMJSON `json:"vm,omitempty"`
	CreatedAt string           `json:"created_at"`
	UpdatedAt string           `json:"updated_at"`
}

// workspaceVMJSON 是 VM 工作空间的 VM 读数。
type workspaceVMJSON struct {
	ID                 string `json:"id"`
	NodeID             int64  `json:"node_id"`
	NodeName           string `json:"node_name"`
	NodeAddress        string `json:"node_address"`
	State              string `json:"state"`
	LastError          string `json:"last_error,omitempty"`
	VCPUs              int    `json:"vcpus"`
	MemoryMiB          int    `json:"memory_mib"`
	DiskGiB            int    `json:"disk_gib"`
	IP                 string `json:"ip"`
	ImageVersion       string `json:"image_version,omitempty"`
	FirecrackerVersion string `json:"firecracker_version,omitempty"`
	Autostart          bool   `json:"autostart"`
	// SSHJump 是客户从自己电脑登录这台 VM 的命令（ssh -J <节点> dev@<VM>）。
	SSHJump string `json:"ssh_jump,omitempty"`
	// HTTPRoutes 是这台 VM 发布的域名（节点 HTTP 入口按 Host 转到 VM 里的端口；设备侧的记录，按域名排序）。
	HTTPRoutes []workspaceHTTPRouteJSON `json:"http_routes"`
}

// workspaceHostJSON 是创建对话框可选的工作节点（直连放置）。
type workspaceHostJSON struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Address  string `json:"address"`
	Username string `json:"username"`
	// DevdReady 报告 devd 可用；没装 devd 也能创建，只是打不开。
	DevdReady bool `json:"devd_ready"`
	// Occupied 报告主机上已有工作空间（一个工作空间独占一台主机，不能再选）。
	Occupied bool `json:"occupied"`
}

// workspaceNodeJSON 是创建对话框可选的 Firecracker 节点（容量等实时读数在选中后另读节点页端点）。
type workspaceNodeJSON struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Address string `json:"address"`
	// DaemonReady 报告 vmd 装着且最近一次连得上。
	DaemonReady bool `json:"daemon_ready"`
	VMs         int  `json:"vms"`
}

// workspaceCredentialJSON 是创建对话框可选的 git 凭证。
type workspaceCredentialJSON struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type workspacesJSON struct {
	Workspaces []workspaceJSON `json:"workspaces"`
	// Jobs 是还没结束的建立任务（进行中、等确认、失败待处理、设备重启后中断的）。
	Jobs        []wsJobJSON               `json:"jobs"`
	Hosts       []workspaceHostJSON       `json:"hosts"`
	VMNodes     []workspaceNodeJSON       `json:"vm_nodes"`
	Credentials []workspaceCredentialJSON `json:"credentials"`
	// StudioTemplates 是创建对话框可选的创作类型（按展示顺序，首项是缺省）。
	StudioTemplates []studio.Template `json:"studio_templates"`
	// DaemonVersion 是固件内嵌的 devd 版本：卡片据此标出主机上的 devd 与固件不是同一版；空 = 没有制品或未接入管理器。
	DaemonVersion string `json:"daemon_version,omitempty"`
}

type workspaceOneJSON struct {
	Workspace workspaceJSON `json:"workspace"`
}

// workspaceRequest 是建立的入参。Kind 空即 dev；project 与 dev 同形（可选仓库 / 分支 / 凭证）；Template 只对
// studio 有意义。Placement 是 vm（VM 带节点与规格）或 host（HostID 那台空闲的工作节点；缺省按 HostID 推断）；
// GitAuth 空按放置方式取缺省；Key 是专属 Key 的选项（VM 恒新建）；Tools 是要经 gate 装的开发工具；GateBaseURL
// 是主机访问本设备的地址（装 gate、调模型都走它）。
type workspaceRequest struct {
	Kind         string               `json:"kind"`
	Placement    string               `json:"placement"`
	HostID       int64                `json:"host_id"`
	VM           *workspaceVMRequest  `json:"vm"`
	Name         string               `json:"name"`
	RepoURL      string               `json:"repo_url"`
	Branch       string               `json:"branch"`
	GitAuth      string               `json:"git_auth"`
	CredentialID string               `json:"credential_id"`
	Template     string               `json:"template"`
	Key          *workspaceKeyRequest `json:"key"`
	Tools        []string             `json:"tools"`
	GateBaseURL  string               `json:"gate_base_url"`
}

// workspaceDeleteRequest 是删除的可选入参。
type workspaceDeleteRequest struct {
	// RemoveDir 为真时连主机上的目录一起删（直连主机与存量布局）；主机够不着即整个删除失败、行保留。VM 工作空间恒
	// 连 VM 一起销毁，忽略它。
	RemoveDir bool `json:"remove_dir"`
	// ArchiveKey 为真时归档工作空间的专属 Key（VM 工作空间恒归档）。
	ArchiveKey bool `json:"archive_key"`
	// Force 为真时节点够不着也照删 VM 工作空间的设备侧记录（节点上的 VM 由管理员自己清理）。
	Force bool `json:"force"`
}

func credentialLabel(c store.Credential) string {
	label := c.Username + "@" + c.Host
	if c.Name != "" {
		label = c.Name + "（" + label + "）"
	}
	return label
}

func workspaceView(w store.Workspace, hosts map[int64]store.AgentHost, creds map[string]store.Credential, vms map[int64]store.VMInstance, keys map[int64]store.APIKey, routes map[string][]store.VMHTTPRoute) workspaceJSON {
	kind := w.Kind
	if kind == "" {
		kind = store.WorkspaceKindDev
	}
	j := workspaceJSON{
		ID: w.ID, Kind: kind, HostID: w.HostID, Name: w.Name, Path: w.Path, RepoURL: w.RepoURL, Branch: w.Branch,
		Layout: w.Layout, Legacy: w.OnHost() && !w.HostLayout(), GitAuth: w.GitAuth, GitDeployPub: w.GitDeployPub, KeyID: w.KeyID,
		LaunchModes: w.LaunchModes, CreatedAt: fmtRFC3339(w.CreatedAt), UpdatedAt: fmtRFC3339(w.UpdatedAt),
	}
	if j.LaunchModes == nil {
		j.LaunchModes = map[string][]string{}
	}
	if k, ok := keys[w.KeyID]; ok && w.KeyID != 0 {
		j.KeyLabel = k.Label
	}
	if h, ok := hosts[w.HostID]; ok {
		j.HostName, j.HostAddress = h.Name, h.Address
		j.HostReady = h.Devd.Installed() && h.Devd.Status == store.DevdStatusReady
		j.Devd = devdJSON(h.Devd)
		if vm, ok := vms[h.ID]; ok && h.IsVM() {
			j.VM = vmView(vm, hosts[vm.NodeID], h, routes[vm.ID])
			// VM 没在跑时 devd 连不上：打开页据此给「启动」按钮，不自动启动。
			j.HostReady = j.HostReady && vm.State == store.VMStateRunning
		}
	}
	if c, ok := creds[w.CredentialID]; ok && w.CredentialID != "" {
		j.CredentialID, j.CredentialLabel = c.ID, credentialLabel(c)
	}
	if w.IsStudio() {
		if tpl, ok := studio.TemplateByID(w.Template); ok {
			j.Template, j.TemplateName = tpl.ID, tpl.Name
		} else {
			j.Template = w.Template
		}
	}
	return j
}

// vmView 拼 VM 工作空间的 VM 读数。
func vmView(vm store.VMInstance, node, host store.AgentHost, routes []store.VMHTTPRoute) *workspaceVMJSON {
	j := &workspaceVMJSON{ID: vm.ID, NodeID: vm.NodeID, NodeName: node.Name, NodeAddress: node.Address, State: vm.State, LastError: vm.LastError,
		VCPUs: vm.VCPUs, MemoryMiB: vm.MemoryMiB, DiskGiB: vm.DiskGiB, IP: vm.IP, ImageVersion: vm.ImageVersion,
		FirecrackerVersion: vm.FirecrackerVersion, Autostart: vm.Autostart, HTTPRoutes: httpRoutesView(routes)}
	if node.Address != "" && vm.IP != "" {
		jump := node.Username + "@" + node.Address
		if node.Port != 0 && node.Port != 22 {
			jump += ":" + strconv.Itoa(node.Port)
		}
		j.SSHJump = "ssh -J " + jump + " " + host.Username + "@" + vm.IP
	}
	return j
}

// wsContext 是拼工作空间读数要的几张表（一次读齐）。
type wsContext struct {
	hosts map[int64]store.AgentHost
	creds map[string]store.Credential
	// vms 按登记成的主机行索引。
	vms  map[int64]store.VMInstance
	keys map[int64]store.APIKey
	// routes 按 VM id 索引 VM 发布的域名。
	routes map[string][]store.VMHTTPRoute
}

func (c wsContext) view(w store.Workspace) workspaceJSON {
	return workspaceView(w, c.hosts, c.creds, c.vms, c.keys, c.routes)
}

// workspaceContext 一次读出主机表、凭证表、VM 表（连同发布的域名）与 Key 表，供读数拼装。
func (s *Server) workspaceContext(r *http.Request) (wsContext, error) {
	ctx := r.Context()
	hostRows, err := s.st.ListAgentHosts(ctx)
	if err != nil {
		return wsContext{}, err
	}
	credRows, err := s.st.ListCredentials(ctx)
	if err != nil {
		return wsContext{}, err
	}
	vmRows, err := s.st.ListVMInstances(ctx, 0)
	if err != nil {
		return wsContext{}, err
	}
	keyRows, err := s.st.ListAllAPIKeys(ctx)
	if err != nil {
		return wsContext{}, err
	}
	routeRows, err := s.st.ListVMHTTPRoutes(ctx, "")
	if err != nil {
		return wsContext{}, err
	}
	c := wsContext{hosts: make(map[int64]store.AgentHost, len(hostRows)), creds: make(map[string]store.Credential, len(credRows)),
		vms: map[int64]store.VMInstance{}, keys: make(map[int64]store.APIKey, len(keyRows)), routes: map[string][]store.VMHTTPRoute{}}
	for _, rt := range routeRows {
		c.routes[rt.VMID] = append(c.routes[rt.VMID], rt)
	}
	for _, h := range hostRows {
		c.hosts[h.ID] = h
	}
	for _, cr := range credRows {
		c.creds[cr.ID] = cr
	}
	for _, v := range vmRows {
		if v.HostID != 0 {
			c.vms[v.HostID] = v
		}
	}
	for _, k := range keyRows {
		c.keys[k.ID] = k
	}
	return c, nil
}

func (s *Server) handleWorkspaces(w http.ResponseWriter, r *http.Request) {
	rows, err := s.st.ListWorkspaces(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	c, err := s.workspaceContext(r)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	out := workspacesJSON{Workspaces: make([]workspaceJSON, 0, len(rows)), Jobs: s.pendingJobs(r.Context()), Hosts: []workspaceHostJSON{},
		VMNodes: []workspaceNodeJSON{}, Credentials: []workspaceCredentialJSON{}, StudioTemplates: studio.Templates()}
	if s.devHosts != nil {
		out.DaemonVersion = s.devHosts.DaemonVersion()
	}
	occupied := map[int64]bool{}
	for _, ws := range rows {
		out.Workspaces = append(out.Workspaces, c.view(ws))
		occupied[ws.HostID] = true
	}
	nodeVMs := map[int64]int{}
	for _, v := range c.vms {
		nodeVMs[v.NodeID]++
	}
	hostRows, _ := s.st.ListAgentHosts(r.Context())
	for _, h := range hostRows {
		switch {
		case h.IsVMNode():
			out.VMNodes = append(out.VMNodes, workspaceNodeJSON{ID: h.ID, Name: h.Name, Address: h.Address,
				DaemonReady: h.Devd.Installed() && h.Devd.Status == store.DevdStatusReady, VMs: nodeVMs[h.ID]})
		case h.AllowsWorkspaces() && !h.IsVM():
			out.Hosts = append(out.Hosts, workspaceHostJSON{ID: h.ID, Name: h.Name, Address: h.Address, Username: h.Username,
				DevdReady: h.Devd.Installed() && h.Devd.Status == store.DevdStatusReady, Occupied: occupied[h.ID]})
		}
	}
	credRows, _ := s.st.ListCredentials(r.Context())
	for _, cr := range credRows {
		if cr.Kind == store.CredentialKindGit {
			out.Credentials = append(out.Credentials, workspaceCredentialJSON{ID: cr.ID, Label: credentialLabel(cr)})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetWorkspace(w http.ResponseWriter, r *http.Request) {
	ws, err := s.st.GetWorkspace(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeWorkspaceError(w, r, err)
		return
	}
	c, err := s.workspaceContext(r)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, workspaceOneJSON{Workspace: c.view(*ws)})
}

// handleWorkspaceLaunchModes 整份替换开发工具的启动方式（工具配置弹框里每张开发工具卡片上勾选的「经 gate」「直接启动」）。
// 只对开发 / 项目工作空间；工具名限于 devd.DevTools，每个工具至少勾一种（gate / direct，去重后按这个顺序存），没写的
// 工具两种都给。这是界面上新建终端或对话时给出哪些方式，不动主机。
func (s *Server) handleWorkspaceLaunchModes(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LaunchModes map[string][]string `json:"launch_modes"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	ws, err := s.st.GetWorkspace(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeWorkspaceError(w, r, err)
		return
	}
	if ws.IsStudio() || !ws.OnHost() {
		writeError(w, http.StatusConflict, "invalid_workspace", "只有开发 / 项目工作空间有开发工具的启动方式")
		return
	}
	order := []string{store.LaunchModeGate, store.LaunchModeDirect}
	modes := make(map[string][]string, len(req.LaunchModes))
	for tool, list := range req.LaunchModes {
		if !slices.Contains(devd.DevTools, tool) {
			writeError(w, http.StatusBadRequest, "invalid_launch_modes", fmt.Sprintf("未知的开发工具：%s", tool))
			return
		}
		for _, mode := range list {
			if !slices.Contains(order, mode) {
				writeError(w, http.StatusBadRequest, "invalid_launch_modes", "启动方式只能是 gate 或 direct")
				return
			}
		}
		if len(list) == 0 {
			writeError(w, http.StatusBadRequest, "invalid_launch_modes", "每个开发工具至少要勾一种启动方式")
			return
		}
		for _, mode := range order {
			if slices.Contains(list, mode) {
				modes[tool] = append(modes[tool], mode)
			}
		}
	}
	if err := s.st.SetWorkspaceLaunchModes(r.Context(), ws.ID, modes); err != nil {
		s.writeWorkspaceError(w, r, err)
		return
	}
	// 审计按 devd.DevTools 的顺序列出写明的工具，没写的不列（两种都给）。
	parts := make([]string, 0, len(modes))
	for _, tool := range devd.DevTools {
		list, ok := modes[tool]
		if !ok {
			continue
		}
		labels := make([]string, 0, len(list))
		for _, mode := range list {
			if mode == store.LaunchModeDirect {
				labels = append(labels, "直接启动")
			} else {
				labels = append(labels, "经 gate")
			}
		}
		parts = append(parts, tool+" "+strings.Join(labels, "+"))
	}
	detail := "全部两种都给"
	if len(parts) > 0 {
		detail = strings.Join(parts, "、")
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventWorkspaceLaunchModes, Entity: workspaceEntity(ws.ID),
		Detail: fmt.Sprintf("工作空间 %s 的开发工具启动方式：%s", ws.Name, detail), RemoteIP: remoteIP(r)})
	s.handleGetWorkspace(w, r)
}

// handleCreateWorkspace 建立一个工作空间：先校验（名称、放置方式、git 凭据形态、专属 Key、要装的工具；VM 放置另问
// 一次节点的就绪与容量），通过后排成建立任务，答 202 与任务快照（workspacejob.go）。
func (s *Server) handleCreateWorkspace(w http.ResponseWriter, r *http.Request) {
	var req workspaceRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Kind != "" && !store.ValidWorkspaceKind(req.Kind) {
		writeError(w, http.StatusBadRequest, "invalid_workspace", "未知的工作空间类型")
		return
	}
	if req.Kind == store.WorkspaceKindStudio {
		if !s.requireStudio(w) {
			return
		}
		if req.HostID <= 0 && req.Placement == "" {
			writeError(w, http.StatusBadRequest, "invalid_workspace", "创作工作空间须落在一台工作节点或 Firecracker 节点上：智能体在主机上运行，设备上不再新建创作空间")
			return
		}
	}
	s.createWorkspaceJob(w, r, req)
}

func (s *Server) writeCreatedWorkspace(w http.ResponseWriter, r *http.Request, ws *store.Workspace) {
	c, err := s.workspaceContext(r)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, workspaceOneJSON{Workspace: c.view(*ws)})
}

func (s *Server) handleDeleteWorkspace(w http.ResponseWriter, r *http.Request) {
	var req workspaceDeleteRequest
	if !decodeJSONOptional(w, r, &req) {
		return
	}
	ws, err := s.st.GetWorkspace(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeWorkspaceError(w, r, err)
		return
	}
	// VM 工作空间：先找出 VM（主机行是经节点中转的那一行）。
	var vm *store.VMInstance
	if ws.OnHost() {
		if host, err := s.st.GetAgentHost(r.Context(), ws.HostID); err == nil && host.IsVM() {
			if row, err := s.st.GetVMInstanceByHost(r.Context(), host.ID); err == nil {
				vm = row
			}
		}
	}
	if vm != nil && !s.requireDevHosts(w) {
		return
	}
	ip := remoteIP(r)
	// VM 工作空间先销毁节点上的 VM（单元、盘、chroot、IP）：节点够不着时整个删除失败、什么都不动（对话、任务编排
	// 照旧），除非管理员选了 force。
	if vm != nil {
		if err := s.destroyVM(r.Context(), vm.NodeID, vm.ID, ip); err != nil {
			if !req.Force {
				s.writeWSJobError(w, r, err)
				return
			}
			s.log.Warn("节点够不着，按管理员选择只删设备侧记录", "vm", vm.ID, "node_id", vm.NodeID)
		}
	}
	detail := "删除工作空间 " + ws.Name + "（" + ws.Path + "）"
	if ws.IsStudio() && !ws.OnHost() {
		// 设备上的创作工作空间：删记录就连目录一起删（留下的文件没有别的入口）。
		if !s.requireStudio(w) {
			return
		}
		s.studio.WorkspaceRemoved(r.Context(), ws.ID)
		if err := s.studio.RemoveDir(ws); err != nil {
			s.internalError(w, r, err)
			return
		}
		detail = "删除创作工作空间 " + ws.Name + " 及设备上的目录 " + ws.Path
	} else if ws.IsStudio() {
		// 主机上的创作工作空间：先收会话与设备上的缩略图缓存，主机上的目录按 remove_dir 决定。
		if !s.requireStudio(w) {
			return
		}
		s.studio.WorkspaceRemoved(r.Context(), ws.ID)
		if req.RemoveDir && vm == nil {
			if !s.requireDevHosts(w) {
				return
			}
			host, err := s.devHosts.RemoveWorkspaceDir(r.Context(), ws)
			if err != nil {
				s.writeDevHostError(w, r, err)
				return
			}
			detail = fmt.Sprintf("删除创作工作空间 %s，并删除 %s@%s:%d 上的目录 %s", ws.Name, host.Username, host.Address, host.Port, ws.Path)
		}
		_ = s.studio.RemoveDir(ws)
	} else {
		// 开发 / 项目工作空间：先关掉它的对话在节点上开着的 CLI 进程（行随工作空间级联删除，进程不会）。项目工作空间
		// 先摘下任务编排，关完进程再尽力收掉任务编排在节点上建的 worktree 与任务分支（在工作空间目录之外；VM 整台
		// 销毁，不必再收）。
		if ws.IsProject() {
			s.detachDevTask(ws.ID)
		}
		s.forgetDevChats(r.Context(), ws.ID)
		if ws.IsProject() && vm == nil {
			s.forgetDevTask(r.Context(), ws)
		}
		if req.RemoveDir && vm == nil {
			if !s.requireDevHosts(w) {
				return
			}
			host, err := s.devHosts.RemoveWorkspaceDir(r.Context(), ws)
			if err != nil {
				s.writeDevHostError(w, r, err)
				return
			}
			detail = fmt.Sprintf("删除工作空间 %s，并删除 %s@%s:%d 上的目录 %s", ws.Name, host.Username, host.Address, host.Port, ws.Path)
		}
	}
	if vm != nil {
		detail = fmt.Sprintf("删除工作空间 %s 并销毁节点 %d 上的 VM %s", ws.Name, vm.NodeID, vm.ID)
		// VM 行先于工作空间行删：两者之间的读数不会把这台 VM 当成「设备重启后中断的建立任务」。
		if err := s.st.DeleteVMInstance(r.Context(), vm.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			s.internalError(w, r, err)
			return
		}
	}
	if ws.KeyID != 0 && (vm != nil || req.ArchiveKey) {
		if err := s.st.ArchiveAPIKey(r.Context(), ws.KeyID); err == nil {
			s.audit(r.Context(), store.AuditEvent{Event: EventKeyArchive, Entity: entityKey(ws.KeyID), RemoteIP: ip, Detail: "随工作空间 " + ws.Name + " 删除归档"})
			detail += fmt.Sprintf("，归档专属 Key %d", ws.KeyID)
		} else if !errors.Is(err, store.ErrKeyArchived) && !errors.Is(err, store.ErrNotFound) {
			s.internalError(w, r, err)
			return
		}
	}
	if err := s.st.DeleteWorkspace(r.Context(), ws.ID); err != nil {
		s.writeWorkspaceError(w, r, err)
		return
	}
	if vm != nil {
		if s.hostAgent != nil {
			s.hostAgent.HostRemoved(r.Context(), ws.HostID)
		}
		if err := s.st.DeleteAgentHost(r.Context(), ws.HostID); err != nil && !errors.Is(err, store.ErrNotFound) {
			s.internalError(w, r, err)
			return
		}
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventWorkspaceDelete, Entity: workspaceEntity(ws.ID), Detail: detail, RemoteIP: ip})
	w.WriteHeader(http.StatusNoContent)
}

// handleWorkspaceDeleteCheck 是删除前检查：在工作空间根与各任务 worktree 里报未提交改动、未推送的分支与 stash 数，
// 删除对话框展示、管理员确认后再删。VM 没在跑时连不上，答 vm_not_running。
func (s *Server) handleWorkspaceDeleteCheck(w http.ResponseWriter, r *http.Request) {
	if !s.requireDevHosts(w) {
		return
	}
	ws, err := s.st.GetWorkspace(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeWorkspaceError(w, r, err)
		return
	}
	if !ws.OnHost() {
		writeJSON(w, http.StatusOK, map[string]any{"check": devhost.DeleteCheck{Repos: []devhost.RepoCheck{}}})
		return
	}
	if vm, err := s.st.GetVMInstanceByHost(r.Context(), ws.HostID); err == nil && vm.State != store.VMStateRunning {
		writeError(w, http.StatusConflict, "vm_not_running", "VM 没在运行，读不到仓库状态：可以先启动再检查，也可以直接删除（VM 与其中未推送的改动一并销毁）。")
		return
	}
	check, err := s.devHosts.WorkspaceDeleteCheck(r.Context(), ws)
	if err != nil {
		s.writeDevHostError(w, r, err)
		return
	}
	if check.Repos == nil {
		check.Repos = []devhost.RepoCheck{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"check": check})
}

// ---- VM 生命周期 ----

// workspaceVM 取 VM 工作空间的 VM 行；不是 VM 工作空间答 409 workspace_not_vm。
func (s *Server) workspaceVM(w http.ResponseWriter, r *http.Request) (*store.Workspace, *store.VMInstance, bool) {
	if !s.requireDevHosts(w) {
		return nil, nil, false
	}
	ws, err := s.st.GetWorkspace(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeWorkspaceError(w, r, err)
		return nil, nil, false
	}
	vm, err := s.st.GetVMInstanceByHost(r.Context(), ws.HostID)
	if err != nil || !ws.OnHost() {
		writeError(w, http.StatusConflict, "workspace_not_vm", "这个工作空间不在 Firecracker 节点的 VM 上")
		return nil, nil, false
	}
	return ws, vm, true
}

type workspaceVMOneJSON struct {
	VM *workspaceVMJSON `json:"vm"`
}

// writeVM 回一份 VM 读数（从库里拼，调用方先写回）。
func (s *Server) writeVM(w http.ResponseWriter, r *http.Request, ws *store.Workspace, vmID string) {
	row, err := s.st.GetVMInstance(r.Context(), vmID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, workspaceVMOneJSON{VM: s.vmViewFor(r.Context(), ws, row)})
}

// vmViewFor 从库里拼一台 VM 的读数（节点、登记成的主机行与发布的域名另读）。
func (s *Server) vmViewFor(ctx context.Context, ws *store.Workspace, row *store.VMInstance) *workspaceVMJSON {
	node, _ := s.st.GetAgentHost(ctx, row.NodeID)
	host, _ := s.st.GetAgentHost(ctx, ws.HostID)
	var n, h store.AgentHost
	if node != nil {
		n = *node
	}
	if host != nil {
		h = *host
	}
	routes, _ := s.st.ListVMHTTPRoutes(ctx, row.ID)
	return vmView(*row, n, h, routes)
}

// handleWorkspaceVM 向 vmd 读一次 VM 状态并写回（打开页面时一次，不轮询）；节点够不着时回库里的读数并标 unknown。
func (s *Server) handleWorkspaceVM(w http.ResponseWriter, r *http.Request) {
	ws, vm, ok := s.workspaceVM(w, r)
	if !ok {
		return
	}
	live, err := s.devHosts.GetVM(r.Context(), vm.NodeID, vm.ID)
	switch {
	case err == nil:
		s.observeVM(r.Context(), live)
	case devhostCode(err) == vmd.CodeNotFound:
		_, _ = s.st.ObserveVMInstance(r.Context(), store.VMObservation{ID: vm.ID, State: store.VMStateFailed, LastError: "节点上已经没有这台 VM"})
	default:
		_, msg := wsErrorCode(err)
		_, _ = s.st.ObserveVMInstance(r.Context(), store.VMObservation{ID: vm.ID, State: store.VMStateUnknown, LastError: msg})
	}
	s.writeVM(w, r, ws, vm.ID)
}

// workspacesRefreshStep 是刷新里每一步（读一个节点的 VM、查一台 VM 里的 devd）的时限：够不着的节点不该把清单页拖上
// 几分钟。
const workspacesRefreshStep = 20 * time.Second

// handleWorkspacesRefresh 向各 Firecracker 节点读一次 VM 现状并写回（清单进页与点刷新时一次，不轮询）：节点断过又恢复
// 之后，库里的 VM 状态与 devd 读数还停在断开那阵（unknown、devd 连不上），没有别的时机会改回来。每个节点一次 vmd
// 读数；读到 VM 在跑、而它的 devd 还标着连不上，就连一次 VM 里的 devd 刷新它。节点够不着的把那些 VM 标成 unknown。
// 只看已建成的工作空间的 VM（建立中的 VM 归建立任务管）。界面中途走开也读完（读数照常写回，免得把「取消」记成主机的
// 错）。答 204，调用方随后重取一次清单。
func (s *Server) handleWorkspacesRefresh(w http.ResponseWriter, r *http.Request) {
	if !s.requireDevHosts(w) {
		return
	}
	rows, err := s.st.ListWorkspaces(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	c, err := s.workspaceContext(r)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	byNode := map[int64][]store.VMInstance{}
	for _, ws := range rows {
		if h, ok := c.hosts[ws.HostID]; ok && h.IsVM() {
			if vm, ok := c.vms[h.ID]; ok {
				byNode[vm.NodeID] = append(byNode[vm.NodeID], vm)
			}
		}
	}
	ctx := context.WithoutCancel(r.Context())
	var wg sync.WaitGroup
	for nodeID, vms := range byNode {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.refreshNodeVMs(ctx, nodeID, vms, c.hosts)
		}()
	}
	wg.Wait()
	w.WriteHeader(http.StatusNoContent)
}

// refreshNodeVMs 读一次节点上的 VM 并写回 vms 这几行，再给在跑而 devd 标着连不上的 VM 主机补查一次 devd（结果由
// devhost.Check 写回主机行：连上即 ready，连不上记下这次的原因）。
func (s *Server) refreshNodeVMs(ctx context.Context, nodeID int64, vms []store.VMInstance, hosts map[int64]store.AgentHost) {
	lctx, cancel := context.WithTimeout(ctx, workspacesRefreshStep)
	live, err := s.devHosts.ListVMs(lctx, nodeID)
	cancel()
	if err != nil {
		_, msg := wsErrorCode(err)
		for _, vm := range vms {
			_, _ = s.st.ObserveVMInstance(ctx, store.VMObservation{ID: vm.ID, State: store.VMStateUnknown, LastError: msg})
		}
		return
	}
	byID := make(map[string]*vmd.VM, len(live))
	for i := range live {
		byID[live[i].ID] = &live[i]
	}
	var wg sync.WaitGroup
	for _, vm := range vms {
		got, ok := byID[vm.ID]
		if !ok {
			_, _ = s.st.ObserveVMInstance(ctx, store.VMObservation{ID: vm.ID, State: store.VMStateFailed, LastError: "节点上已经没有这台 VM"})
			continue
		}
		s.observeVM(ctx, got)
		if h := hosts[vm.HostID]; got.State == vmd.VMRunning && h.Devd.Status == store.DevdStatusError {
			wg.Add(1)
			go func() {
				defer wg.Done()
				cctx, cancel := context.WithTimeout(ctx, workspacesRefreshStep)
				defer cancel()
				_, _ = s.devHosts.Check(cctx, h.ID)
			}()
		}
	}
	wg.Wait()
}

// vmActionRequest 是生命周期动作的可选入参：rebuild 可指定镜像版本（空 = 节点上最新的），resize 给新规格（零值不改），
// autostart 给开关。
type vmActionRequest struct {
	ImageVersion string `json:"image_version"`
	VCPUs        int    `json:"vcpus"`
	MemoryMiB    int    `json:"memory_mib"`
	DiskGiB      int    `json:"disk_gib"`
	Autostart    *bool  `json:"autostart"`
}

// handleWorkspaceVMAction 执行一个生命周期动作（同一节点上的 vmd 动作串行），动作后写回一次读数。
func (s *Server) handleWorkspaceVMAction(w http.ResponseWriter, r *http.Request) {
	ws, vm, ok := s.workspaceVM(w, r)
	if !ok {
		return
	}
	action := r.PathValue("action")
	var req vmActionRequest
	if !decodeJSONOptional(w, r, &req) {
		return
	}
	var (
		event  string
		detail string
		call   func(ctx context.Context) (*vmd.VM, error)
	)
	switch action {
	case "start", "stop", "restart":
		event = map[string]string{"start": EventVMStart, "stop": EventVMStop, "restart": EventVMRestart}[action]
		detail = fmt.Sprintf("%s 节点 %d 上的 VM %s", map[string]string{"start": "启动", "stop": "停止", "restart": "重启"}[action], vm.NodeID, vm.ID)
		call = func(ctx context.Context) (*vmd.VM, error) { return s.devHosts.VMAction(ctx, vm.NodeID, vm.ID, action) }
	case "rebuild":
		event = EventVMRebuild
		detail = fmt.Sprintf("重建节点 %d 上 VM %s 的系统盘（镜像 %s）", vm.NodeID, vm.ID, map[bool]string{true: "最新", false: req.ImageVersion}[req.ImageVersion == ""])
		call = func(ctx context.Context) (*vmd.VM, error) {
			return s.devHosts.RebuildVM(ctx, vm.NodeID, vm.ID, req.ImageVersion)
		}
	case "resize":
		if req.VCPUs == 0 && req.MemoryMiB == 0 && req.DiskGiB == 0 {
			writeError(w, http.StatusBadRequest, "invalid_workspace", "没有要改的规格")
			return
		}
		vcpus, mem, disk := orInt(req.VCPUs, vm.VCPUs), orInt(req.MemoryMiB, vm.MemoryMiB), orInt(req.DiskGiB, vm.DiskGiB)
		if err := checkVMSpec(vcpus, mem, disk); err != nil {
			s.writeWSJobError(w, r, err)
			return
		}
		if disk < vm.DiskGiB {
			writeError(w, http.StatusBadRequest, "invalid_workspace", "数据盘只能扩大，不能缩小")
			return
		}
		event = EventVMResize
		detail = fmt.Sprintf("改节点 %d 上 VM %s 的规格为 %d vCPU、%d MiB 内存、%d GiB 数据盘", vm.NodeID, vm.ID, vcpus, mem, disk)
		call = func(ctx context.Context) (*vmd.VM, error) {
			return s.devHosts.ResizeVM(ctx, vm.NodeID, vm.ID, vmd.ResizeRequest{VCPUs: req.VCPUs, MemoryMiB: req.MemoryMiB, DiskGiB: req.DiskGiB})
		}
	case "autostart":
		if req.Autostart == nil {
			writeError(w, http.StatusBadRequest, "invalid_workspace", "缺少 autostart")
			return
		}
		event = EventVMAutostart
		detail = fmt.Sprintf("节点 %d 上 VM %s 的自动启动：%s", vm.NodeID, vm.ID, enabledLabel(*req.Autostart))
		call = func(ctx context.Context) (*vmd.VM, error) {
			live, err := s.devHosts.SetVMAutostart(ctx, vm.NodeID, vm.ID, *req.Autostart)
			if err == nil {
				_ = s.st.SetVMInstanceAutostart(ctx, vm.ID, *req.Autostart)
			}
			return live, err
		}
	default:
		writeError(w, http.StatusNotFound, "not_found", "未知的 VM 动作")
		return
	}
	release, err := s.acquireNode(r.Context(), vm.NodeID, nodeBusyWait)
	if err != nil {
		s.writeWSJobError(w, r, err)
		return
	}
	live, err := call(r.Context())
	release()
	if err != nil {
		s.observeVMError(r.Context(), vm.ID, err)
		s.writeDevHostError(w, r, err)
		return
	}
	s.observeVM(r.Context(), live)
	s.audit(r.Context(), store.AuditEvent{Event: event, Entity: vmEntity(vm.ID), Detail: detail, RemoteIP: remoteIP(r)})
	// 重建系统盘换掉了 /usr/local/bin 与系统单元：devd 随之没了，重新装一次（gate 与开发工具在家目录的数据盘上，
	// 照旧可用）。装不上不回滚重建，如实报出，管理员可在工具配置页再装。
	if action == "rebuild" {
		if _, err := s.devHosts.Install(r.Context(), devhost.InstallRequest{ID: ws.HostID}); err != nil {
			code, msg := wsErrorCode(err)
			writeError(w, http.StatusBadGateway, code, "系统盘已重建，但重新安装 devd 失败："+msg)
			return
		}
	}
	s.writeVM(w, r, ws, vm.ID)
}

func orInt(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

// writeWorkspaceError 把本域错误映射成统一错误体。
func (s *Server) writeWorkspaceError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "workspace_not_found", "工作空间不存在")
	case errors.Is(err, store.ErrHostHasWorkspace):
		writeError(w, http.StatusConflict, "host_has_workspace", "这台主机上已经有工作空间了")
	case errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, "workspace_exists", "这台主机上已有同名工作空间")
	case errors.Is(err, store.ErrInvalidWorkspace):
		writeError(w, http.StatusBadRequest, "invalid_workspace", err.Error())
	default:
		s.internalError(w, r, err)
	}
}

func workspaceEntity(id string) string { return "workspace:" + id }
