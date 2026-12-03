package admin_test

// Firecracker 节点 HTTP 入口在设备侧的验收（假节点上跑真 vmd）：VM 工作空间发布域名（规范、写到节点、设备侧记录、
// 入口单元起来）、整台设备内不重名（设备先拦，说出占用的工作空间）、不合规入参、节点页的实时读数、入口设置、
// 审计、删工作空间连路由一起收走。

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/llm-net/llm-gate/firmware/internal/admin"
	"github.com/llm-net/llm-gate/firmware/internal/vmd"
)

type wsRoutesDTO struct {
	VM *struct {
		ID         string          `json:"id"`
		HTTPRoutes []vmd.HTTPRoute `json:"http_routes"`
	} `json:"vm"`
	Ingress *vmd.IngressState `json:"ingress"`
}

func TestVMWorkspaceHTTPRoutes(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	withFleet(t, e)
	node, nodeID := fcNode(t, e, root, nil)
	fs := node.VMNode().System()
	a := createWorkspace(t, e, root, `{"placement":"vm","vm":{"node_id":`+nodeID+`,"vcpus":2,"memory_mib":4096,"disk_gib":32},"name":"alpha","gate_base_url":"http://10.0.0.2"}`)
	b := createWorkspace(t, e, root, `{"placement":"vm","vm":{"node_id":`+nodeID+`,"vcpus":2,"memory_mib":4096,"disk_gib":32},"name":"beta","gate_base_url":"http://10.0.0.2"}`)
	if a.VM == nil || b.VM == nil {
		t.Fatalf("VM 工作空间 = %+v / %+v", a, b)
	}

	// 发布：规范、排序，写到节点（路由表指向 VM 的 IP），设备侧记下，入口单元起来。
	resp := e.do("PUT", "/admin/v1/workspaces/"+a.ID+"/vm/http-routes", root,
		`{"routes":[{"host":"App.Example.com.","port":3000},{"host":"api.example.com","port":8080}]}`)
	wantStatus(t, resp, http.StatusOK)
	var out wsRoutesDTO
	decodeInto(t, resp, &out)
	if out.VM == nil || len(out.VM.HTTPRoutes) != 2 || out.VM.HTTPRoutes[0] != (vmd.HTTPRoute{Host: "api.example.com", Port: 8080}) ||
		out.Ingress == nil || out.Ingress.Active != "active" || len(out.Ingress.Routes) != 2 {
		t.Fatalf("发布的回执 = %+v / %+v", out.VM, out.Ingress)
	}
	if u := fs.Ingress(); !u.Enabled || u.Active != "active" {
		t.Fatalf("节点上的入口单元 = %+v", u)
	}
	var table vmd.IngressTable
	if err := json.Unmarshal([]byte(fs.ReadFile(vmd.IngressTableFile)), &table); err != nil || len(table.Routes) != 2 ||
		table.Routes[1] != (vmd.IngressTarget{Host: "app.example.com", VM: a.VM.ID, Addr: a.VM.IP + ":3000"}) {
		t.Fatalf("节点上的路由表 = %+v %v", table, err)
	}
	var ws struct {
		Workspace struct {
			VM struct {
				HTTPRoutes []vmd.HTTPRoute `json:"http_routes"`
			} `json:"vm"`
		} `json:"workspace"`
	}
	resp = e.do("GET", "/admin/v1/workspaces/"+a.ID, root, "")
	wantStatus(t, resp, http.StatusOK)
	decodeInto(t, resp, &ws)
	if got := ws.Workspace.VM.HTTPRoutes; len(got) != 2 || got[1].Host != "app.example.com" {
		t.Fatalf("工作空间读数里的域名 = %+v", got)
	}
	if !strings.Contains(strings.Join(e.auditDetails(admin.EventVMHTTPRoutes), "\n"), "app.example.com → 3000") {
		t.Fatalf("审计 = %v", e.auditDetails(admin.EventVMHTTPRoutes))
	}

	// 另一个工作空间用同一个域名：设备先拦，说出占用它的工作空间；节点上不动。
	resp = e.do("PUT", "/admin/v1/workspaces/"+b.ID+"/vm/http-routes", root, `{"routes":[{"host":"app.example.com","port":80}]}`)
	wantStatus(t, resp, http.StatusConflict)
	if code := errCode(t, resp); code != vmd.CodeRouteConflict {
		t.Fatalf("重名的错误码 = %q", code)
	}
	if got := fs.ReadFile(vmd.IngressTableFile); strings.Count(got, `"host"`) != 2 {
		t.Fatalf("被拒之后节点上的路由表 = %s", got)
	}
	for _, bad := range []string{
		`{"routes":[{"host":"*.example.com","port":80}]}`,
		`{"routes":[{"host":"x.example.com","port":22}]}`,
		`{"routes":[{"host":"x.example.com:8080","port":80}]}`,
	} {
		resp = e.do("PUT", "/admin/v1/workspaces/"+b.ID+"/vm/http-routes", root, bad)
		wantStatus(t, resp, http.StatusBadRequest)
		if code := errCode(t, resp); code != "invalid_http_route" {
			t.Fatalf("%s 的错误码 = %q", bad, code)
		}
	}
	wantStatus(t, e.do("PUT", "/admin/v1/workspaces/"+b.ID+"/vm/http-routes", root, `{"routes":[{"host":"docs.example.com","port":4000}]}`), http.StatusOK)

	// 节点页：vmd 的实时读数里有全部路由与每台 VM 的路由。
	resp = e.do("GET", "/admin/v1/vm-nodes/"+nodeID, root, "")
	wantStatus(t, resp, http.StatusOK)
	var page struct {
		Report *vmd.NodeReport `json:"report"`
		VMs    []struct {
			ID            string          `json:"id"`
			WorkspaceName string          `json:"workspace_name"`
			HTTPRoutes    []vmd.HTTPRoute `json:"http_routes"`
		} `json:"vms"`
	}
	decodeInto(t, resp, &page)
	if page.Report == nil || len(page.Report.Ingress.Routes) != 3 || page.Report.Ingress.Listen != ":80" {
		t.Fatalf("节点页的入口读数 = %+v", page.Report)
	}
	for _, v := range page.VMs {
		if (v.WorkspaceName == "alpha" && len(v.HTTPRoutes) != 2) || (v.WorkspaceName == "beta" && len(v.HTTPRoutes) != 1) {
			t.Fatalf("节点页的 VM = %+v", v)
		}
	}

	// 入口设置：规范后写到节点；不合规的同步拒绝。
	resp = e.do("PUT", "/admin/v1/vm-nodes/"+nodeID+"/ingress", root, `{"listen":":8080","trusted_proxies":["10.0.0.5"," 192.168.1.9/24 "]}`)
	wantStatus(t, resp, http.StatusOK)
	decodeInto(t, resp, &page)
	if st := page.Report.Ingress; st.Listen != ":8080" || strings.Join(st.Settings.TrustedProxies, ",") != "10.0.0.5/32,192.168.1.0/24" {
		t.Fatalf("改完的入口设置 = %+v", st)
	}
	if u := fs.Ingress(); u.Restarts == 0 {
		t.Fatalf("改监听地址后入口单元没重启：%+v", u)
	}
	if d := strings.Join(e.auditDetails(admin.EventVMNodeIngress), "\n"); !strings.Contains(d, ":8080") || !strings.Contains(d, "10.0.0.5/32") {
		t.Fatalf("入口设置的审计 = %s", d)
	}
	resp = e.do("PUT", "/admin/v1/vm-nodes/"+nodeID+"/ingress", root, `{"listen":"nginx:80"}`)
	wantStatus(t, resp, http.StatusBadRequest)
	if code := errCode(t, resp); code != "invalid_ingress" {
		t.Fatalf("不合规入口设置的错误码 = %q", code)
	}

	// 删掉 alpha：VM 与它的路由一起没了，域名腾出来；beta 的照旧。
	wantStatus(t, e.do("DELETE", "/admin/v1/workspaces/"+a.ID, root, `{}`), http.StatusNoContent)
	if rows, _ := e.st.ListVMHTTPRoutes(t.Context(), ""); len(rows) != 1 || rows[0].Host != "docs.example.com" {
		t.Fatalf("删掉 alpha 之后设备侧的路由 = %+v", rows)
	}
	if got := fs.ReadFile(vmd.IngressTableFile); strings.Contains(got, "app.example.com") || !strings.Contains(got, "docs.example.com") {
		t.Fatalf("删掉 alpha 之后节点上的路由表 = %s", got)
	}
	wantStatus(t, e.do("PUT", "/admin/v1/workspaces/"+b.ID+"/vm/http-routes", root, `{"routes":[{"host":"app.example.com","port":80}]}`), http.StatusOK)

	// 撤光：入口单元停掉。
	wantStatus(t, e.do("PUT", "/admin/v1/workspaces/"+b.ID+"/vm/http-routes", root, `{"routes":[]}`), http.StatusOK)
	if u := fs.Ingress(); u.Enabled || u.Active != "inactive" {
		t.Fatalf("撤光之后的入口单元 = %+v", u)
	}
}
