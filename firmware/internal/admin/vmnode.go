package admin

// 智能体——Firecracker 节点页（agent_hosts.kind = vm_node，节点上的守护进程 vmd，internal/vmd）：
//
//	GET    /admin/v1/vm-nodes/{id}[?gate=<站点根>]          节点检查、容量、网络、Firecracker 与镜像、VM 列表（经 vmd 实时读）
//	PUT    /admin/v1/vm-nodes/{id}/settings                 网段、内存预留                                  （LAN）
//	PUT    /admin/v1/vm-nodes/{id}/ingress                  HTTP 入口：监听地址、前置代理（vmingress.go）   （LAN）
//	POST   /admin/v1/vm-nodes/{id}/components/check         在线取两类节点组件的签名清单                    （LAN）
//	POST   /admin/v1/vm-nodes/{id}/manifests                离线导入一份清单与签名                          （LAN）
//	POST   /admin/v1/vm-nodes/{id}/firecracker/install      按清单安装 / 升级 Firecracker                   （LAN）
//	POST   /admin/v1/vm-nodes/{id}/firecracker/upload       离线上传官方整包 tgz（裸二进制体）              （LAN）
//	POST   /admin/v1/vm-nodes/{id}/images/install           按清单安装一个 VM 镜像版本                      （LAN）
//	POST   /admin/v1/vm-nodes/{id}/images/upload            离线上传镜像的一部分（kernel / rootfs 的 gzip） （LAN）
//	DELETE /admin/v1/vm-nodes/{id}/images/{version}         删一个镜像版本                                  （LAN）
//
// 节点组件（Firecracker、VM 镜像）不装在设备上：设备只验签名清单与防回退（internal/firecracker、internal/vmimage），
// 把清单里的精确 asset、长度与摘要交给 vmd，由 vmd 在节点上核对整包、解包白名单、ELF 架构与自述版本后装进槽位。
// 传输三条路按顺序：节点直连下载 → 失败时设备边下边经 SSH 流给节点 → 离线时管理员导入清单与签名、上传制品、设备边收
// 边转。设备不落盘。
//
// 安装与上传都是管理员动作，设备做完即断，不轮询；页面在打开与每次动作之后读一次。审计 vm.node_* 只记节点、组件与版本。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/devhost"
	"github.com/llm-net/llm-gate/firmware/internal/nodecomponent"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/vmd"
)

// 审计事件名。
const (
	EventVMNodeSettings    = "vm.node_settings"
	EventVMNodeManifest    = "vm.node_manifest"
	EventVMNodeFirecracker = "vm.node_firecracker"
	EventVMNodeImage       = "vm.node_image"
	EventVMNodeImageDelete = "vm.node_image_delete"
)

const (
	// vmNodeInstallWait 是一次节点组件安装（含下载 GB 级镜像）的上限；动作脱离页面请求的取消，页面走开也照做完。
	vmNodeInstallWait = 2 * time.Hour
	// vmNodeUploadMax 是离线上传一份制品的上限（rootfs 压缩后按 1 GiB 目标，留足余量）。
	vmNodeUploadMax = 4 << 30
)

// vmNodeVMJSON 是节点页 VM 列表的一行：vmd 的实时读数并上设备侧的工作空间归属。
type vmNodeVMJSON struct {
	vmd.VM
	WorkspaceID   string `json:"workspace_id,omitempty"`
	WorkspaceName string `json:"workspace_name,omitempty"`
	HostID        int64  `json:"host_id,omitempty"`
	// StaleFirecracker 报告这台 VM 还在旧版本的 Firecracker 上（下次启动才换）。
	StaleFirecracker bool `json:"stale_firecracker"`
	// Orphan 报告设备上没有这台 VM 的记录（手工建的，或设备侧记录已丢）。
	Orphan bool `json:"orphan"`
}

type vmNodeJSON struct {
	Node agentHostJSON `json:"node"`
	// DaemonVersion 是固件内嵌的 vmd 版本（空 = 没有制品）。
	DaemonVersion string `json:"daemon_version,omitempty"`
	// Report 是 vmd 的实时读数；vmd 没装或连不上时为空，原因在 ReportError。
	Report      *vmd.NodeReport    `json:"report,omitempty"`
	ReportError *vmNodeErrorJSON   `json:"report_error,omitempty"`
	VMs         []vmNodeVMJSON     `json:"vms"`
	Components  nodeComponentsJSON `json:"components"`
}

// vmNodeErrorJSON 是读不到 vmd 时的原因（中文源文，按请求语言本地化）。
type vmNodeErrorJSON struct {
	Code    string `json:"code"`
	Message string `json:"message" i18n:"text"`
}

// vmNodeRow 取节点行并确认它是 Firecracker 节点。
func (s *Server) vmNodeRow(w http.ResponseWriter, r *http.Request) (*store.AgentHost, bool) {
	if !s.requireAgentHosts(w) || !s.requireDevHosts(w) {
		return nil, false
	}
	id, ok := agentHostID(w, r)
	if !ok {
		return nil, false
	}
	node, err := s.st.GetAgentHost(r.Context(), id)
	if err != nil {
		s.writeAgentHostError(w, r, err)
		return nil, false
	}
	if !node.IsVMNode() {
		writeError(w, http.StatusConflict, "host_kind_not_allowed", "这台主机不是 Firecracker 节点。")
		return nil, false
	}
	return node, true
}

func (s *Server) handleVMNode(w http.ResponseWriter, r *http.Request) {
	node, ok := s.vmNodeRow(w, r)
	if !ok {
		return
	}
	s.writeVMNode(w, r, node, r.URL.Query().Get("gate"))
}

// writeVMNode 读一次 vmd 并拼整页读数。
func (s *Server) writeVMNode(w http.ResponseWriter, r *http.Request, node *store.AgentHost, gate string) {
	ctx := r.Context()
	cert, _ := s.hosts.CurrentCertificate(ctx)
	out := vmNodeJSON{DaemonVersion: s.devHosts.VMDaemonVersion(), VMs: []vmNodeVMJSON{}, Components: s.nodeComponents(ctx)}
	var report *vmd.NodeReport
	if node.Devd.Installed() {
		rep, err := s.devHosts.VMNodeReport(ctx, node.ID, strings.TrimSpace(gate))
		if err != nil {
			code, msg := wsErrorCode(err)
			out.ReportError = &vmNodeErrorJSON{Code: code, Message: msg}
		} else {
			report = rep
			out.Report = rep
		}
	}
	// 节点行在 vmd 读数之后再取一次：透传把可达性记回了行里。
	if fresh, err := s.st.GetAgentHost(ctx, node.ID); err == nil {
		node = fresh
	}
	out.Node = hostJSON(*node, cert)
	rows, _ := s.st.ListVMInstances(ctx, node.ID)
	known := map[string]store.VMInstance{}
	for _, row := range rows {
		known[row.ID] = row
	}
	wsNames := map[string]string{}
	if list, err := s.st.ListWorkspaces(ctx); err == nil {
		for _, ws := range list {
			wsNames[ws.ID] = ws.Name
		}
	}
	current := ""
	seen := map[string]bool{}
	if report != nil {
		current = report.Firecracker.Current
		for _, vm := range report.VMs {
			seen[vm.ID] = true
			row, ok := known[vm.ID]
			j := vmNodeVMJSON{VM: vm, Orphan: !ok}
			if ok {
				s.observeVM(ctx, &vm)
				j.WorkspaceID, j.HostID = row.WorkspaceID, row.HostID
				j.WorkspaceName = wsNames[row.WorkspaceID]
			}
			j.StaleFirecracker = current != "" && vm.FirecrackerVersion != "" && vm.FirecrackerVersion != current && vm.State == vmd.VMRunning
			out.VMs = append(out.VMs, j)
		}
	}
	// 设备记着、vmd 这次没报（或读不到 vmd）的 VM 也列出来，状态按库里最近的读数。
	for _, row := range rows {
		if seen[row.ID] {
			continue
		}
		state := row.State
		if report != nil {
			state = store.VMStateFailed
		}
		out.VMs = append(out.VMs, vmNodeVMJSON{VM: vmd.VM{ID: row.ID, Hostname: row.Name, VCPUs: row.VCPUs, MemoryMiB: row.MemoryMiB, DiskGiB: row.DiskGiB,
			IP: row.IP, MAC: row.MAC, ImageVersion: row.ImageVersion, FirecrackerVersion: row.FirecrackerVersion, State: state, Autostart: row.Autostart,
			LastError: row.LastError, CreatedAt: fmtRFC3339(row.CreatedAt)},
			WorkspaceID: row.WorkspaceID, WorkspaceName: wsNames[row.WorkspaceID], HostID: row.HostID})
	}
	writeJSON(w, http.StatusOK, out)
}

// handleVMNodeSettings 改网段与内存预留（改网段要求节点上没有 VM，vmd 答 node_has_vms）。
func (s *Server) handleVMNodeSettings(w http.ResponseWriter, r *http.Request) {
	node, ok := s.vmNodeRow(w, r)
	if !ok {
		return
	}
	var req vmd.Settings
	if !decodeJSON(w, r, &req) {
		return
	}
	release, err := s.acquireNode(r.Context(), node.ID, nodeBusyWait)
	if err != nil {
		s.writeNodeComponentError(w, r, err)
		return
	}
	_, err = s.devHosts.UpdateVMNodeSettings(r.Context(), node.ID, req)
	release()
	if err != nil {
		s.writeDevHostError(w, r, err)
		return
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventVMNodeSettings, Entity: agentHostEntity(node.ID), RemoteIP: remoteIP(r),
		Detail: fmt.Sprintf("节点 %s 设置：网段 %s，内存预留 %d MiB", node.Name, orText(req.Subnet, "自动"), req.MemoryReserveMiB)})
	s.writeVMNode(w, r, node, "")
}

func orText(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

// ---- Firecracker ----

type vmNodeInstallRequest struct {
	// Version 空 = 清单里的最新版本。
	Version string `json:"version"`
}

type vmNodeFirecrackerJSON struct {
	Firecracker *vmd.FirecrackerState `json:"firecracker"`
	// Via 是这次走的传输路：node（节点直连下载）或 device（设备下载后经 SSH 流给节点）。
	Via string `json:"via"`
}

// handleVMNodeFirecrackerInstall 按签名清单安装 / 升级 Firecracker：先让节点直连下载，失败再由设备下载、经 SSH 流给节点。
func (s *Server) handleVMNodeFirecrackerInstall(w http.ResponseWriter, r *http.Request) {
	node, ok := s.vmNodeRow(w, r)
	if !ok {
		return
	}
	var req vmNodeInstallRequest
	if !decodeJSONOptional(w, r, &req) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), vmNodeInstallWait)
	defer cancel()
	art, err := s.firecrackerArtifact(ctx, strings.TrimSpace(req.Version), true)
	if err != nil {
		s.writeNodeComponentError(w, r, err)
		return
	}
	release, err := s.acquireNode(ctx, node.ID, nodeBusyWait)
	if err != nil {
		s.writeNodeComponentError(w, r, err)
		return
	}
	defer release()
	via := "node"
	state, err := s.devHosts.InstallFirecracker(ctx, node.ID, art)
	if err != nil && devhostCode(err) == vmd.CodeDownloadFailed {
		// 节点直连不了官方地址：设备下载、边下边经 SSH 写给节点（设备不落盘）。
		via = "device"
		state, err = s.relayFirecracker(ctx, node.ID, art)
	}
	if err != nil {
		s.writeNodeComponentError(w, r, err)
		return
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventVMNodeFirecracker, Entity: agentHostEntity(node.ID), RemoteIP: remoteIP(r),
		Detail: fmt.Sprintf("在节点 %s 上安装 Firecracker %s（%s）", node.Name, art.Version, map[string]string{"node": "节点直连下载", "device": "经设备中转"}[via])})
	writeJSON(w, http.StatusOK, vmNodeFirecrackerJSON{Firecracker: state, Via: via})
}

// handleVMNodeFirecrackerUpload 离线上传官方整包：版本按已导入的清单核对，正文边收边转给节点。
func (s *Server) handleVMNodeFirecrackerUpload(w http.ResponseWriter, r *http.Request) {
	node, ok := s.vmNodeRow(w, r)
	if !ok {
		return
	}
	art, err := s.firecrackerArtifact(r.Context(), strings.TrimSpace(r.URL.Query().Get("version")), false)
	if err != nil {
		s.writeNodeComponentError(w, r, err)
		return
	}
	if r.ContentLength > 0 && r.ContentLength != art.Size {
		writeError(w, http.StatusBadRequest, vmd.CodeDigestMismatch, fmt.Sprintf("上传的文件大小 %d 与清单里的 %d 不符：请上传清单对应的官方整包 %s", r.ContentLength, art.Size, firecrackerAssetName(art)))
		return
	}
	body := http.MaxBytesReader(w, r.Body, art.Size+1)
	release, err := s.acquireNode(r.Context(), node.ID, nodeBusyWait)
	if err != nil {
		s.writeNodeComponentError(w, r, err)
		return
	}
	state, err := s.devHosts.UploadFirecracker(r.Context(), node.ID, art, body)
	release()
	if err != nil {
		s.writeNodeComponentError(w, r, err)
		return
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventVMNodeFirecracker, Entity: agentHostEntity(node.ID), RemoteIP: remoteIP(r),
		Detail: fmt.Sprintf("向节点 %s 离线上传 Firecracker %s", node.Name, art.Version)})
	writeJSON(w, http.StatusOK, vmNodeFirecrackerJSON{Firecracker: state, Via: "upload"})
}

func firecrackerAssetName(a vmd.FirecrackerArtifact) string {
	return "firecracker-v" + a.Version + "-" + a.Arch + ".tgz"
}

// ---- 镜像 ----

type vmNodeImagesJSON struct {
	Images []vmd.Image `json:"images"`
	Via    string      `json:"via"`
}

// handleVMNodeImageInstall 按签名清单安装一个镜像版本（两部分），传输路同 Firecracker。
func (s *Server) handleVMNodeImageInstall(w http.ResponseWriter, r *http.Request) {
	node, ok := s.vmNodeRow(w, r)
	if !ok {
		return
	}
	var req vmNodeInstallRequest
	if !decodeJSONOptional(w, r, &req) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), vmNodeInstallWait)
	defer cancel()
	art, err := s.imageArtifact(ctx, strings.TrimSpace(req.Version), true)
	if err != nil {
		s.writeNodeComponentError(w, r, err)
		return
	}
	release, err := s.acquireNode(ctx, node.ID, nodeBusyWait)
	if err != nil {
		s.writeNodeComponentError(w, r, err)
		return
	}
	defer release()
	via := "node"
	images, err := s.devHosts.InstallImage(ctx, node.ID, art)
	if err != nil && devhostCode(err) == vmd.CodeDownloadFailed {
		via = "device"
		images, err = s.relayImage(ctx, node.ID, art)
	}
	if err != nil {
		s.writeNodeComponentError(w, r, err)
		return
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventVMNodeImage, Entity: agentHostEntity(node.ID), RemoteIP: remoteIP(r),
		Detail: fmt.Sprintf("在节点 %s 上安装 VM 镜像 %s（%s）", node.Name, art.Version, map[string]string{"node": "节点直连下载", "device": "经设备中转"}[via])})
	writeJSON(w, http.StatusOK, vmNodeImagesJSON{Images: images, Via: via})
}

// handleVMNodeImageUpload 离线上传镜像的一部分：?version=&part=kernel|rootfs，正文是清单里那份 gzip。
func (s *Server) handleVMNodeImageUpload(w http.ResponseWriter, r *http.Request) {
	node, ok := s.vmNodeRow(w, r)
	if !ok {
		return
	}
	part := r.URL.Query().Get("part")
	if part != vmd.ImagePartKernel && part != vmd.ImagePartRootfs {
		writeError(w, http.StatusBadRequest, vmd.CodeInvalid, "part 只能是 kernel 或 rootfs")
		return
	}
	art, err := s.imageArtifact(r.Context(), strings.TrimSpace(r.URL.Query().Get("version")), false)
	if err != nil {
		s.writeNodeComponentError(w, r, err)
		return
	}
	want := art.Kernel.GzSize
	if part == vmd.ImagePartRootfs {
		want = art.Rootfs.GzSize
	}
	if want <= 0 || want > vmNodeUploadMax {
		writeError(w, http.StatusBadRequest, vmd.CodeArtifactInvalid, "清单里这一部分的大小不合法")
		return
	}
	if r.ContentLength > 0 && r.ContentLength != want {
		writeError(w, http.StatusBadRequest, vmd.CodeDigestMismatch, fmt.Sprintf("上传的文件大小 %d 与清单里的 %d 不符", r.ContentLength, want))
		return
	}
	body := http.MaxBytesReader(w, r.Body, want+1)
	release, err := s.acquireNode(r.Context(), node.ID, nodeBusyWait)
	if err != nil {
		s.writeNodeComponentError(w, r, err)
		return
	}
	images, err := s.devHosts.UploadImagePart(r.Context(), node.ID, art, part, body)
	release()
	if err != nil {
		s.writeNodeComponentError(w, r, err)
		return
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventVMNodeImage, Entity: agentHostEntity(node.ID), RemoteIP: remoteIP(r),
		Detail: fmt.Sprintf("向节点 %s 离线上传 VM 镜像 %s 的 %s", node.Name, art.Version, part)})
	writeJSON(w, http.StatusOK, vmNodeImagesJSON{Images: images, Via: "upload"})
}

func (s *Server) handleVMNodeImageDelete(w http.ResponseWriter, r *http.Request) {
	node, ok := s.vmNodeRow(w, r)
	if !ok {
		return
	}
	version := r.PathValue("version")
	release, err := s.acquireNode(r.Context(), node.ID, nodeBusyWait)
	if err != nil {
		s.writeNodeComponentError(w, r, err)
		return
	}
	images, err := s.devHosts.DeleteImage(r.Context(), node.ID, version)
	release()
	if err != nil {
		s.writeDevHostError(w, r, err)
		return
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventVMNodeImageDelete, Entity: agentHostEntity(node.ID), RemoteIP: remoteIP(r),
		Detail: fmt.Sprintf("删除节点 %s 上的 VM 镜像 %s", node.Name, version)})
	writeJSON(w, http.StatusOK, vmNodeImagesJSON{Images: images})
}

// writeNodeComponentError 把节点组件链路上的错误折成统一错误体（清单与签名的错误、官网取不到、vmd 的核对失败）。
func (s *Server) writeNodeComponentError(w http.ResponseWriter, r *http.Request, err error) {
	var ce *wsCreateError
	if errors.As(err, &ce) {
		writeError(w, ce.status, ce.code, ce.msg)
		return
	}
	var de *devhost.Error
	if errors.As(err, &de) {
		s.writeDevHostError(w, r, err)
		return
	}
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		writeError(w, http.StatusRequestEntityTooLarge, "upload_too_large", "上传的文件比清单里记的大")
		return
	}
	s.internalError(w, r, err)
}

// ---- 节点组件清单 ----

// nodeComponentJSON 是一类节点组件（Firecracker / VM 镜像）在设备上已接受的签名清单的读数。
type nodeComponentJSON struct {
	// Revision 是已接受清单的 revision；0 = 还没有清单（在线取不到时请离线导入）。
	Revision int64 `json:"revision"`
	// Source 是清单来路：online（官网）或 offline（管理员导入）；没有清单为空。
	Source     string `json:"source,omitempty"`
	AcceptedAt string `json:"accepted_at,omitempty"`
	// Versions 是清单里本节点平台（linux-amd64）可装的版本，新的在前；Latest 是其中最新的。
	Versions []string `json:"versions"`
	Latest   string   `json:"latest,omitempty"`
}

// nodeComponentsJSON 是两类节点组件的清单读数。
type nodeComponentsJSON struct {
	Firecracker nodeComponentJSON `json:"firecracker"`
	VMImage     nodeComponentJSON `json:"vm_image"`
}

// nodeComponentsCheckJSON 是在线检查的结果：各自的清单读数与取不到时的原因。
type nodeComponentsCheckJSON struct {
	Components       nodeComponentsJSON `json:"components"`
	FirecrackerError string             `json:"firecracker_error,omitempty" i18n:"text"`
	VMImageError     string             `json:"vm_image_error,omitempty" i18n:"text"`
}

// nodeManifestImportRequest 是离线导入：component 是 firecracker 或 vm-image，manifest 与 signature 分别是清单和对应签名文件的原文。
type nodeManifestImportRequest struct {
	Component string `json:"component"`
	Manifest  string `json:"manifest"`
	Signature string `json:"signature"`
}

// nodePlatform 是节点组件的平台：Firecracker 节点只支持 x86-64（节点检查的必需项），恒 linux-amd64。
const nodePlatform = "linux-amd64"

// SetNodeComponents 注入节点组件清单的设备侧状态（gatewayd 装配期调用一次）。nil = 节点组件端点答 503。
func (s *Server) SetNodeComponents(m *nodecomponent.Manager) { s.nodeComps = m }

func errNodeComponentsUnavailable() error {
	return &wsCreateError{status: http.StatusServiceUnavailable, code: "node_components_unavailable", msg: "本进程未接入节点组件清单"}
}

// nodeComponentErr 把节点组件清单链路的错误折成可读的 HTTP 错误。
func nodeComponentErr(err error) error {
	var ce *wsCreateError
	if err == nil || errors.As(err, &ce) {
		return err
	}
	switch {
	case errors.Is(err, nodecomponent.ErrManifestStale):
		return &wsCreateError{status: http.StatusConflict, code: "component_manifest_stale", msg: err.Error()}
	case errors.Is(err, nodecomponent.ErrNotNodeComponent):
		return &wsCreateError{status: http.StatusBadRequest, code: "component_manifest_rejected", msg: err.Error()}
	case nodecomponent.IsRejected(err):
		return &wsCreateError{status: http.StatusBadRequest, code: "component_manifest_rejected", msg: err.Error()}
	case errors.Is(err, nodecomponent.ErrNoManifest):
		return &wsCreateError{status: http.StatusConflict, code: "component_manifest_missing", msg: err.Error()}
	case errors.Is(err, nodecomponent.ErrReleaseNotListed):
		return &wsCreateError{status: http.StatusNotFound, code: "component_version_not_found", msg: err.Error()}
	case errors.Is(err, nodecomponent.ErrReleaseBlocked), errors.Is(err, nodecomponent.ErrNeedsFirmware):
		return &wsCreateError{status: http.StatusConflict, code: "component_version_unavailable", msg: err.Error()}
	case errors.Is(err, nodecomponent.ErrNoWebsite):
		return &wsCreateError{status: http.StatusServiceUnavailable, code: "official_site_unavailable", msg: err.Error()}
	case errors.Is(err, nodecomponent.ErrNotPublished):
		return &wsCreateError{status: http.StatusNotFound, code: "component_not_published", msg: err.Error()}
	case errors.Is(err, nodecomponent.ErrDigestMismatch), errors.Is(err, nodecomponent.ErrArtifactNotListed):
		return &wsCreateError{status: http.StatusBadGateway, code: vmd.CodeDigestMismatch, msg: err.Error()}
	}
	var de *devhost.Error
	if errors.As(err, &de) {
		return err
	}
	return &wsCreateError{status: http.StatusBadGateway, code: "component_fetch_failed", msg: "从 Agents Gate 官网取节点组件失败：" + err.Error()}
}

func componentView(st *nodecomponent.Status, versions []string) nodeComponentJSON {
	j := nodeComponentJSON{Versions: versions}
	if j.Versions == nil {
		j.Versions = []string{}
	}
	if len(j.Versions) > 0 {
		j.Latest = j.Versions[0]
	}
	if st != nil {
		j.Revision = st.Revision
		j.Source = map[string]string{nodecomponent.SourceWebsite: "online", nodecomponent.SourceUpload: "offline"}[st.Source]
		if !st.AcceptedAt.IsZero() {
			j.AcceptedAt = fmtRFC3339(st.AcceptedAt)
		}
	}
	return j
}

// nodeComponents 读两类节点组件已接受的清单（不出网）。
func (s *Server) nodeComponents(ctx context.Context) nodeComponentsJSON {
	out := nodeComponentsJSON{Firecracker: componentView(nil, nil), VMImage: componentView(nil, nil)}
	if s.nodeComps == nil {
		return out
	}
	if v, st, err := s.nodeComps.Firecracker(ctx); err == nil && v != nil {
		var versions []string
		for _, r := range v.Index.Available(nodePlatform) {
			versions = append(versions, r.Version)
		}
		out.Firecracker = componentView(st, versions)
	}
	if v, st, err := s.nodeComps.VMImage(ctx); err == nil && v != nil {
		var versions []string
		for _, r := range v.Index.Available(nodePlatform) {
			versions = append(versions, r.Version)
		}
		out.VMImage = componentView(st, versions)
	}
	return out
}

// handleVMNodeComponentsCheck 在线取两类节点组件的签名清单（验签、防回退后接受）；取不到的一类带原因，不挡另一类。
func (s *Server) handleVMNodeComponentsCheck(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.vmNodeRow(w, r); !ok {
		return
	}
	if s.nodeComps == nil {
		s.writeNodeComponentError(w, r, errNodeComponentsUnavailable())
		return
	}
	out := nodeComponentsCheckJSON{}
	if _, err := s.nodeComps.Check(r.Context(), nodecomponent.Firecracker); err != nil {
		out.FirecrackerError = nodeComponentErr(err).Error()
	}
	if _, err := s.nodeComps.Check(r.Context(), nodecomponent.VMImage); err != nil {
		out.VMImageError = nodeComponentErr(err).Error()
	}
	out.Components = s.nodeComponents(r.Context())
	writeJSON(w, http.StatusOK, out)
}

// handleVMNodeManifestImport 离线导入一份节点组件清单与签名（离线时先导入清单，再上传制品）。
func (s *Server) handleVMNodeManifestImport(w http.ResponseWriter, r *http.Request) {
	node, ok := s.vmNodeRow(w, r)
	if !ok {
		return
	}
	if s.nodeComps == nil {
		s.writeNodeComponentError(w, r, errNodeComponentsUnavailable())
		return
	}
	var req nodeManifestImportRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	var component string
	switch req.Component {
	case "firecracker":
		component = nodecomponent.Firecracker
	case "vm-image", "vm_image":
		component = nodecomponent.VMImage
	default:
		writeError(w, http.StatusBadRequest, "component_manifest_rejected", "组件只能是 firecracker 或 vm-image")
		return
	}
	st, err := s.nodeComps.Accept(r.Context(), component, []byte(req.Manifest), []byte(req.Signature), nodecomponent.SourceUpload)
	if err != nil {
		s.writeNodeComponentError(w, r, nodeComponentErr(err))
		return
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventVMNodeManifest, Entity: agentHostEntity(node.ID), RemoteIP: remoteIP(r),
		Detail: fmt.Sprintf("离线导入节点组件清单 %s revision %d（签名 %s）", component, st.Revision, st.KeyID)})
	writeJSON(w, http.StatusOK, struct {
		Components nodeComponentsJSON `json:"components"`
	}{s.nodeComponents(r.Context())})
}

// firecrackerArtifact 在已接受的清单里取要装的版本。online 为真时先尽力在线取一次清单（取不到就用已有的）。
func (s *Server) firecrackerArtifact(ctx context.Context, version string, online bool) (vmd.FirecrackerArtifact, error) {
	if s.nodeComps == nil {
		return vmd.FirecrackerArtifact{}, errNodeComponentsUnavailable()
	}
	var checkErr error
	if online {
		if _, checkErr = s.nodeComps.Check(ctx, nodecomponent.Firecracker); checkErr != nil && !errors.Is(checkErr, nodecomponent.ErrNoWebsite) {
			s.log.Info("在线取 Firecracker 清单失败，沿用设备上已接受的", "error", checkErr.Error())
		}
	}
	rel, err := s.nodeComps.FirecrackerRelease(ctx, nodePlatform, version)
	if errors.Is(err, nodecomponent.ErrNoManifest) && errors.Is(checkErr, nodecomponent.ErrNotPublished) {
		err = checkErr
	}
	if err != nil {
		return vmd.FirecrackerArtifact{}, nodeComponentErr(err)
	}
	return rel.ToArtifact(), nil
}

// imageArtifact 同 firecrackerArtifact，取 VM 镜像。
func (s *Server) imageArtifact(ctx context.Context, version string, online bool) (vmd.ImageArtifact, error) {
	if s.nodeComps == nil {
		return vmd.ImageArtifact{}, errNodeComponentsUnavailable()
	}
	var checkErr error
	if online {
		if _, checkErr = s.nodeComps.Check(ctx, nodecomponent.VMImage); checkErr != nil && !errors.Is(checkErr, nodecomponent.ErrNoWebsite) {
			s.log.Info("在线取 VM 镜像清单失败，沿用设备上已接受的", "error", checkErr.Error())
		}
	}
	rel, err := s.nodeComps.ImageRelease(ctx, nodePlatform, version)
	if errors.Is(err, nodecomponent.ErrNoManifest) && errors.Is(checkErr, nodecomponent.ErrNotPublished) {
		err = checkErr
	}
	if err != nil {
		return vmd.ImageArtifact{}, nodeComponentErr(err)
	}
	return rel.ToArtifact(), nil
}

// errRelayReceiverDone 是节点那头结束接收后关管道用的标记：下载那头见到它说明是节点先停的，不是官网的错。
var errRelayReceiverDone = errors.New("节点已结束接收")

// relayFirecracker 是第二条传输路：设备从官方地址下载，边下边经 SSH 流给节点（设备不落盘）；vmd 照样核对。
func (s *Server) relayFirecracker(ctx context.Context, nodeID int64, art vmd.FirecrackerArtifact) (*vmd.FirecrackerState, error) {
	pr, pw := io.Pipe()
	fetchErr := make(chan error, 1)
	go func() {
		err := s.nodeComps.StreamFirecracker(ctx, art, pw)
		pw.CloseWithError(err)
		fetchErr <- err
	}()
	state, err := s.devHosts.UploadFirecracker(ctx, nodeID, art, pr)
	pr.CloseWithError(errRelayReceiverDone)
	ferr := <-fetchErr
	// 节点先答了错（它提前停止接收，下载那头只会看到管道被关）：节点的原因才是真因。
	if err != nil {
		return nil, err
	}
	if ferr != nil && !errors.Is(ferr, errRelayReceiverDone) {
		return nil, nodeComponentErr(ferr)
	}
	return state, nil
}

// relayImage 同 relayFirecracker，镜像的两部分依次流给节点。
func (s *Server) relayImage(ctx context.Context, nodeID int64, art vmd.ImageArtifact) ([]vmd.Image, error) {
	var images []vmd.Image
	for _, part := range []string{vmd.ImagePartKernel, vmd.ImagePartRootfs} {
		pr, pw := io.Pipe()
		fetchErr := make(chan error, 1)
		go func() {
			err := s.nodeComps.StreamImagePart(ctx, art, part, pw)
			pw.CloseWithError(err)
			fetchErr <- err
		}()
		got, err := s.devHosts.UploadImagePart(ctx, nodeID, art, part, pr)
		pr.CloseWithError(errRelayReceiverDone)
		ferr := <-fetchErr
		if err != nil {
			return nil, err
		}
		if ferr != nil && !errors.Is(ferr, errRelayReceiverDone) {
			return nil, nodeComponentErr(ferr)
		}
		images = got
	}
	return images, nil
}
