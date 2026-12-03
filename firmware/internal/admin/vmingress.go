package admin

// 智能体——Firecracker 节点的 HTTP 入口（节点上的入口进程按 Host 把明文 HTTP 转给本节点 VM 的某个端口，internal/vmd 的
// routes.go / ingress.go）：
//
//	PUT /admin/v1/workspaces/{id}/vm/http-routes   整份替换 VM 工作空间发布的域名（域名 → VM 里的端口）    （LAN）
//	PUT /admin/v1/vm-nodes/{id}/ingress            节点入口的设置：监听地址、前置代理                       （LAN）
//
// 读数不另设端点：工作空间读数的 vm.http_routes 来自设备侧的记录（store.vm_http_routes），节点页的 report.ingress 与
// 各台 VM 的 http_routes 是 vmd 的实时读数。改路由先经 vmd 写到节点（vmd 在节点内查重名），成功后整份替换设备侧的
// 记录；域名在整台设备内唯一（前置代理把一个域名只转给一个节点）。入口没起来（端口被占、单元缺失）不算改路由失败：
// 回执带着入口读数，界面据此提示。HTTPS、证书与前置代理的配置都在 Agents Gate 之外。审计记域名与端口，不记别的。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/llm-net/llm-gate/firmware/internal/devhost"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/vmd"
)

// 审计事件名。
const (
	EventVMHTTPRoutes  = "vm.http_routes"
	EventVMNodeIngress = "vm.node_ingress"
)

// workspaceHTTPRouteJSON 是 VM 工作空间发布的一个域名。
type workspaceHTTPRouteJSON struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

func httpRoutesView(rows []store.VMHTTPRoute) []workspaceHTTPRouteJSON {
	out := make([]workspaceHTTPRouteJSON, 0, len(rows))
	for _, r := range rows {
		out = append(out, workspaceHTTPRouteJSON{Host: r.Host, Port: r.Port})
	}
	return out
}

type vmRoutesRequest struct {
	Routes []vmd.HTTPRoute `json:"routes"`
}

// workspaceVMRoutesJSON 是改路由的回执：VM 读数（含改完的路由）与节点入口的实时读数。
type workspaceVMRoutesJSON struct {
	VM      *workspaceVMJSON  `json:"vm"`
	Ingress *vmd.IngressState `json:"ingress"`
}

// handleWorkspaceVMRoutes 整份替换 VM 工作空间发布的域名。
func (s *Server) handleWorkspaceVMRoutes(w http.ResponseWriter, r *http.Request) {
	ws, vm, ok := s.workspaceVM(w, r)
	if !ok {
		return
	}
	var req vmRoutesRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	routes, err := vmd.NormalizeRoutes(req.Routes)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_http_route", err.Error())
		return
	}
	ctx := r.Context()
	for _, rt := range routes {
		owner, err := s.st.HTTPRouteOwner(ctx, rt.Host)
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		if owner != "" && owner != vm.ID {
			writeError(w, http.StatusConflict, vmd.CodeRouteConflict, s.routeTakenMessage(ctx, rt.Host, owner))
			return
		}
	}
	release, err := s.acquireNode(ctx, vm.NodeID, nodeBusyWait)
	if err != nil {
		s.writeWSJobError(w, r, err)
		return
	}
	out, err := s.devHosts.SetVMHTTPRoutes(ctx, vm.NodeID, vm.ID, routes)
	release()
	if err != nil {
		s.writeDevHostError(w, r, s.vmdOutdated(ctx, vm.NodeID, err))
		return
	}
	rows := make([]store.VMHTTPRoute, 0, len(routes))
	for _, rt := range routes {
		rows = append(rows, store.VMHTTPRoute{Host: rt.Host, Port: rt.Port})
	}
	if err := s.st.ReplaceVMHTTPRoutes(ctx, vm.ID, rows); err != nil {
		// 节点上已经改了：另一条请求刚把同一个域名记到了别的 VM 名下。如实报出，管理员改名后再存一次即可。
		var taken *store.ErrHTTPRouteTaken
		if errors.As(err, &taken) {
			writeError(w, http.StatusConflict, vmd.CodeRouteConflict, s.routeTakenMessage(ctx, taken.Host, taken.Owner))
			return
		}
		s.internalError(w, r, err)
		return
	}
	s.observeVM(ctx, &out.VM)
	s.audit(ctx, store.AuditEvent{Event: EventVMHTTPRoutes, Entity: vmEntity(vm.ID), RemoteIP: remoteIP(r),
		Detail: fmt.Sprintf("节点 %d 上 VM %s 发布的域名：%s", vm.NodeID, vm.ID, routesText(routes))})
	row, err := s.st.GetVMInstance(ctx, vm.ID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, workspaceVMRoutesJSON{VM: s.vmViewFor(ctx, ws, row), Ingress: &out.Ingress})
}

// routesText 是审计里的路由清单。
func routesText(routes []vmd.HTTPRoute) string {
	if len(routes) == 0 {
		return "（无）"
	}
	parts := make([]string, 0, len(routes))
	for _, rt := range routes {
		parts = append(parts, fmt.Sprintf("%s → %d", rt.Host, rt.Port))
	}
	return strings.Join(parts, "、")
}

// routeTakenMessage 说清域名在哪个工作空间名下。
func (s *Server) routeTakenMessage(ctx context.Context, host, vmID string) string {
	if row, err := s.st.GetVMInstance(ctx, vmID); err == nil {
		if ws, err := s.st.GetWorkspace(ctx, row.WorkspaceID); err == nil {
			return fmt.Sprintf("域名 %s 已发布到工作空间 %s", host, ws.Name)
		}
	}
	return fmt.Sprintf("域名 %s 已发布到 VM %s", host, vmID)
}

// vmdOutdated 把旧版本 vmd 对新端点答的「路径不存在」改说成要重装 vmd（节点上的 vmd 与固件内嵌的不是同一版时）。
func (s *Server) vmdOutdated(ctx context.Context, nodeID int64, err error) error {
	if devhostCode(err) != vmd.CodeNotFound {
		return err
	}
	node, gerr := s.st.GetAgentHost(ctx, nodeID)
	want := s.devHosts.VMDaemonVersion()
	if gerr != nil || want == "" || node.Devd.Version == want {
		return err
	}
	return &devhost.Error{Code: "vmd_outdated", Status: http.StatusConflict,
		Msg: fmt.Sprintf("节点 %s 上的 vmd（%s）还不支持 HTTP 入口：请在节点页重新安装 vmd（%s）。", node.Name, orText(node.Devd.Version, "版本未知"), want)}
}

// handleVMNodeIngress 改节点 HTTP 入口的设置，回整页读数。
func (s *Server) handleVMNodeIngress(w http.ResponseWriter, r *http.Request) {
	node, ok := s.vmNodeRow(w, r)
	if !ok {
		return
	}
	var req vmd.IngressSettings
	if !decodeJSON(w, r, &req) {
		return
	}
	norm, err := vmd.NormalizeIngressSettings(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_ingress", err.Error())
		return
	}
	release, err := s.acquireNode(r.Context(), node.ID, nodeBusyWait)
	if err != nil {
		s.writeNodeComponentError(w, r, err)
		return
	}
	_, err = s.devHosts.UpdateVMNodeIngress(r.Context(), node.ID, norm)
	release()
	if err != nil {
		s.writeDevHostError(w, r, s.vmdOutdated(r.Context(), node.ID, err))
		return
	}
	s.audit(r.Context(), store.AuditEvent{Event: EventVMNodeIngress, Entity: agentHostEntity(node.ID), RemoteIP: remoteIP(r),
		Detail: fmt.Sprintf("节点 %s 的 HTTP 入口：监听 %s，前置代理 %s", node.Name, orText(norm.Listen, vmd.DefaultIngressListen),
			orText(strings.Join(norm.TrustedProxies, "、"), "不限来源"))})
	s.writeVMNode(w, r, node, "")
}
