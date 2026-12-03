package vmd_test

// HTTP 入口在 vmd 这边的验收：域名与入口设置的规范、每台 VM 的路由（规范、排序、本节点内不重名）、整份路由表的
// 内容与属主、入口单元的启停与重载（有路由才启用、改监听地址即重启、撤光路由即停）、删 VM 连路由一起收走、
// vmd 重启后按路由表重放、端口被占与让入口生效失败的读数。

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/llm-net/llm-gate/firmware/internal/vmd"
	"github.com/llm-net/llm-gate/firmware/internal/vmd/vmdtest"
)

func TestNormalizeRouteHost(t *testing.T) {
	for in, want := range map[string]string{
		"App.Example.COM":      "app.example.com",
		" app.example.com. ":   "app.example.com",
		"gitlab":               "gitlab",
		"xn--fiqs8s.example":   "xn--fiqs8s.example",
		"a-b.c-d.example.io":   "a-b.c-d.example.io",
		"1st.example.com":      "1st.example.com",
		"preview-3000.dev.lan": "preview-3000.dev.lan",
	} {
		if got, err := vmd.NormalizeRouteHost(in); err != nil || got != want {
			t.Fatalf("NormalizeRouteHost(%q) = %q, %v；期望 %q", in, got, err, want)
		}
	}
	for _, bad := range []string{
		"", "*.example.com", "app.example.com:8080", "http://app.example.com", "app.example.com/x", "10.0.0.5", "::1",
		"-app.example.com", "app-.example.com", "app..example.com", "app_x.example.com", "例子.com", "app.example.123",
		strings.Repeat("a", 64) + ".com", strings.Repeat("abcdefghi.", 26) + "com",
	} {
		if got, err := vmd.NormalizeRouteHost(bad); err == nil {
			t.Fatalf("NormalizeRouteHost(%q) = %q，应拒绝", bad, got)
		}
	}
}

func TestNormalizeRoutes(t *testing.T) {
	got, err := vmd.NormalizeRoutes([]vmd.HTTPRoute{{Host: "B.example.com", Port: 8080}, {Host: "a.example.com", Port: 3000}})
	if err != nil || len(got) != 2 || got[0] != (vmd.HTTPRoute{Host: "a.example.com", Port: 3000}) || got[1].Host != "b.example.com" {
		t.Fatalf("NormalizeRoutes = %+v %v", got, err)
	}
	if got, err := vmd.NormalizeRoutes(nil); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("空路由 = %#v %v", got, err)
	}
	for name, in := range map[string][]vmd.HTTPRoute{
		"重名":     {{Host: "a.example.com", Port: 1}, {Host: "A.example.com.", Port: 2}},
		"端口 0":   {{Host: "a.example.com", Port: 0}},
		"端口越界":   {{Host: "a.example.com", Port: 65536}},
		"sshd":   {{Host: "a.example.com", Port: 22}},
		"泛域名":    {{Host: "*.example.com", Port: 80}},
		"超过上限条数": make([]vmd.HTTPRoute, vmd.MaxRoutesPerVM+1),
	} {
		if _, err := vmd.NormalizeRoutes(in); err == nil {
			t.Fatalf("%s：应拒绝 %+v", name, in)
		}
	}
}

func TestNormalizeIngressSettings(t *testing.T) {
	got, err := vmd.NormalizeIngressSettings(vmd.IngressSettings{Listen: " :8080 ", TrustedProxies: []string{" 10.0.0.5 ", "192.168.7.9/16", "10.0.0.5/32", "", "::ffff:10.1.1.1", "fd00::1"}})
	if err != nil || got.Listen != ":8080" || strings.Join(got.TrustedProxies, ",") != "10.0.0.5/32,192.168.0.0/16,10.1.1.1/32,fd00::1/128" {
		t.Fatalf("NormalizeIngressSettings = %+v %v", got, err)
	}
	if got, err := vmd.NormalizeIngressSettings(vmd.IngressSettings{Listen: "10.0.0.5:80"}); err != nil || got.Listen != "10.0.0.5:80" || got.TrustedProxies == nil {
		t.Fatalf("指定地址的监听 = %+v %v", got, err)
	}
	if got, err := vmd.NormalizeIngressSettings(vmd.IngressSettings{}); err != nil || got.Listen != "" {
		t.Fatalf("缺省设置 = %+v %v", got, err)
	}
	for _, bad := range []vmd.IngressSettings{
		{Listen: "80"}, {Listen: ":0"}, {Listen: ":70000"}, {Listen: "node.lan:80"}, {Listen: "[fe80::1%eth0]:80"},
		{TrustedProxies: []string{"nginx.lan"}}, {TrustedProxies: []string{"10.0.0.0/33"}},
	} {
		if _, err := vmd.NormalizeIngressSettings(bad); err == nil {
			t.Fatalf("应拒绝 %+v", bad)
		}
	}
	many := make([]string, vmd.MaxTrustedProxies+1)
	for i := range many {
		many[i] = "10.0.0." + strconv.Itoa(i+1)
	}
	if _, err := vmd.NormalizeIngressSettings(vmd.IngressSettings{TrustedProxies: many}); err == nil {
		t.Fatal("前置代理超过上限应拒绝")
	}
}

func putRoutes(t *testing.T, h http.Handler, id string, routes ...vmd.HTTPRoute) (int, []byte) {
	t.Helper()
	if routes == nil {
		routes = []vmd.HTTPRoute{}
	}
	rec := vmdtest.DoJSON(h, http.MethodPut, "/v1/vms/"+id+"/http-routes", vmd.HTTPRoutesRequest{Routes: routes})
	return rec.Code, rec.Body.Bytes()
}

func readTable(t *testing.T, f *vmdtest.FakeSystem) vmd.IngressTable {
	t.Helper()
	raw := f.ReadFile(vmd.IngressTableFile)
	var tb vmd.IngressTable
	if err := json.Unmarshal([]byte(raw), &tb); err != nil {
		t.Fatalf("路由表 %q: %v", raw, err)
	}
	return tb
}

func TestHTTPRoutes(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true, Node: vmdtest.Options{ListeningPorts: []int{80}}})
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)

	// 装好之后、还没有路由：入口单元停着，路由表是空的，属 root:IngressUID、0640；80 被别的程序占着如实报出。
	if u := f.Ingress(); u.Enabled || u.Active != "inactive" || u.Starts != 0 {
		t.Fatalf("没有路由时的入口单元 = %+v", u)
	}
	if tb := readTable(t, f); len(tb.Routes) != 0 || tb.Listen != ":80" || tb.TrustedProxies == nil {
		t.Fatalf("空路由表 = %+v", tb)
	}
	if uid, gid, ok := f.Owner(vmd.IngressTableFile); !ok || uid != 0 || gid != vmd.IngressUID {
		t.Fatalf("路由表属主 = %d:%d %v", uid, gid, ok)
	}
	if uid, gid, ok := f.Owner(vmd.IngressDir); !ok || uid != 0 || gid != vmd.IngressUID {
		t.Fatalf("路由表目录属主 = %d:%d %v", uid, gid, ok)
	}
	st := decode[vmd.IngressState](t, vmdtest.Do(h, http.MethodGet, "/v1/ingress", nil).Body.Bytes())
	if st.Active != "inactive" || !st.PortBusy || st.Listen != ":80" || len(st.Routes) != 0 || st.LastError != "" {
		t.Fatalf("没有路由时的入口读数 = %+v", st)
	}

	a := create(t, h, vmdtest.CreateRequest(t, "route001"))
	b := create(t, h, vmdtest.CreateRequest(t, "route002"))

	// 给 a 发布两个域名：规范、排序；入口单元启用并起来；路由表指向 a 的 IP。
	code, body := putRoutes(t, h, a.ID, vmd.HTTPRoute{Host: "App.Example.com.", Port: 3000}, vmd.HTTPRoute{Host: "api.example.com", Port: 8080})
	if code != 200 {
		t.Fatalf("发布路由 = %d %s", code, body)
	}
	resp := decode[vmd.HTTPRoutesResponse](t, body)
	if len(resp.VM.HTTPRoutes) != 2 || resp.VM.HTTPRoutes[0] != (vmd.HTTPRoute{Host: "api.example.com", Port: 8080}) ||
		resp.VM.HTTPRoutes[1] != (vmd.HTTPRoute{Host: "app.example.com", Port: 3000}) || resp.Ingress.Active != "active" || resp.Ingress.PortBusy {
		t.Fatalf("发布路由的回执 = %+v", resp)
	}
	if u := f.Ingress(); !u.Enabled || u.Active != "active" || u.Starts != 1 || u.Reloads != 0 {
		t.Fatalf("发布之后的入口单元 = %+v", u)
	}
	tb := readTable(t, f)
	if len(tb.Routes) != 2 || tb.Routes[0] != (vmd.IngressTarget{Host: "api.example.com", VM: a.ID, Addr: a.IP + ":8080"}) ||
		tb.Routes[1] != (vmd.IngressTarget{Host: "app.example.com", VM: a.ID, Addr: a.IP + ":3000"}) {
		t.Fatalf("路由表 = %+v", tb)
	}
	if got := getVM(t, h, a.ID); len(got.HTTPRoutes) != 2 {
		t.Fatalf("VM 读数里的路由 = %+v", got.HTTPRoutes)
	}
	if got := getVM(t, h, b.ID); got.HTTPRoutes == nil || len(got.HTTPRoutes) != 0 {
		t.Fatalf("没有路由的 VM 读数 = %#v", got.HTTPRoutes)
	}

	// 本节点内域名不能重名；不合规的入参与不存在的 VM 照常拒绝。
	if code, body := putRoutes(t, h, b.ID, vmd.HTTPRoute{Host: "APP.example.com", Port: 80}); code != 409 {
		t.Fatalf("重名的域名 = %d %s", code, body)
	} else if c, _ := errCode(t, body); c != vmd.CodeRouteConflict {
		t.Fatalf("重名的错误码 = %s", c)
	}
	for _, bad := range []vmd.HTTPRoute{{Host: "x.example.com", Port: 22}, {Host: "*.example.com", Port: 80}, {Host: "10.0.0.9", Port: 80}} {
		if code, body := putRoutes(t, h, b.ID, bad); code != 400 {
			t.Fatalf("不合规的路由 %+v = %d %s", bad, code, body)
		}
	}
	if code, _ := putRoutes(t, h, "nosuchvm", vmd.HTTPRoute{Host: "x.example.com", Port: 80}); code != 404 {
		t.Fatalf("不存在的 VM = %d", code)
	}
	if code, _ := putRoutes(t, h, "BAD", vmd.HTTPRoute{Host: "x.example.com", Port: 80}); code != 400 {
		t.Fatalf("不合形状的 id = %d", code)
	}

	// 给 b 发布：入口在跑，只重载。
	if code, body := putRoutes(t, h, b.ID, vmd.HTTPRoute{Host: "docs.example.com", Port: 4000}); code != 200 {
		t.Fatalf("给 b 发布 = %d %s", code, body)
	}
	if u := f.Ingress(); u.Starts != 1 || u.Reloads != 1 || u.Restarts != 0 {
		t.Fatalf("第二次发布后的入口单元 = %+v", u)
	}
	rep := decode[vmd.NodeReport](t, vmdtest.Do(h, http.MethodGet, "/v1/node", nil).Body.Bytes())
	if len(rep.Ingress.Routes) != 3 || rep.Ingress.Routes[1] != (vmd.IngressRouteView{Host: "app.example.com", VM: a.ID, Port: 3000}) {
		t.Fatalf("节点读数里的入口 = %+v", rep.Ingress)
	}

	// 改入口设置：监听地址变了即重启，前置代理规范后写进配置与路由表；只改前置代理即重载。
	rec := vmdtest.DoJSON(h, http.MethodPut, "/v1/ingress", vmd.IngressSettings{Listen: ":8080", TrustedProxies: []string{"10.0.0.5", "192.168.1.0/24"}})
	if rec.Code != 200 {
		t.Fatalf("改入口设置 = %d %s", rec.Code, rec.Body)
	}
	st = decode[vmd.IngressState](t, rec.Body.Bytes())
	if st.Listen != ":8080" || strings.Join(st.Settings.TrustedProxies, ",") != "10.0.0.5/32,192.168.1.0/24" || st.PortBusy {
		t.Fatalf("改完的入口读数 = %+v", st)
	}
	if u := f.Ingress(); u.Restarts != 1 || u.Reloads != 1 {
		t.Fatalf("改监听地址后的入口单元 = %+v", u)
	}
	if tb := readTable(t, f); tb.Listen != ":8080" || len(tb.TrustedProxies) != 2 || len(tb.Routes) != 3 {
		t.Fatalf("改完设置的路由表 = %+v", tb)
	}
	if cfg, _ := vmd.ReadConfig(f, ""); cfg.Ingress.Listen != ":8080" || len(cfg.Ingress.TrustedProxies) != 2 {
		t.Fatalf("配置里的入口设置 = %+v", cfg.Ingress)
	}
	if rec := vmdtest.DoJSON(h, http.MethodPut, "/v1/ingress", vmd.IngressSettings{Listen: ":8080", TrustedProxies: []string{"10.0.0.5"}}); rec.Code != 200 {
		t.Fatalf("只改前置代理 = %d %s", rec.Code, rec.Body)
	}
	if u := f.Ingress(); u.Restarts != 1 || u.Reloads != 2 {
		t.Fatalf("只改前置代理后的入口单元 = %+v", u)
	}
	if rec := vmdtest.DoJSON(h, http.MethodPut, "/v1/ingress", vmd.IngressSettings{Listen: "nginx:80"}); rec.Code != 400 {
		t.Fatalf("不合规的监听地址 = %d", rec.Code)
	}

	// vmd 重启：按路由表重放（重载在跑的入口）。
	srv.Stop()
	srv2 := restartVMD(t, f)
	h = srv2.Handler()
	if u := f.Ingress(); u.Reloads != 3 || !u.Enabled {
		t.Fatalf("vmd 重启后的入口单元 = %+v", u)
	}

	// 删掉 a：它的路由随目录一起没了，路由表只剩 b 的；入口照跑。
	if rec := vmdtest.Do(h, http.MethodDelete, "/v1/vms/"+a.ID, nil); rec.Code != 204 {
		t.Fatalf("删 a = %d %s", rec.Code, rec.Body)
	}
	if tb := readTable(t, f); len(tb.Routes) != 1 || tb.Routes[0].VM != b.ID {
		t.Fatalf("删 a 之后的路由表 = %+v", tb)
	}
	if u := f.Ingress(); u.Active != "active" || !u.Enabled {
		t.Fatalf("删 a 之后的入口单元 = %+v", u)
	}

	// 撤下 b 的路由：入口单元停掉、不再自启。
	if code, body := putRoutes(t, h, b.ID); code != 200 {
		t.Fatalf("撤下路由 = %d %s", code, body)
	}
	if u := f.Ingress(); u.Active != "inactive" || u.Enabled {
		t.Fatalf("撤光路由后的入口单元 = %+v", u)
	}
	if tb := readTable(t, f); len(tb.Routes) != 0 {
		t.Fatalf("撤光路由后的路由表 = %+v", tb)
	}
}

func TestHTTPRoutesIngressFailure(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true})
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)
	vm := create(t, h, vmdtest.CreateRequest(t, "routefa1"))

	// 入口起不来（端口被占时 Type=notify 的 start 即失败）：路由照样存下，回执里带着原因，单元状态如实报出。
	f.FailCommand("reload-or-restart " + vmd.IngressUnitName)
	code, body := putRoutes(t, h, vm.ID, vmd.HTTPRoute{Host: "app.example.com", Port: 3000})
	if code != 200 {
		t.Fatalf("入口起不来时发布路由 = %d %s", code, body)
	}
	resp := decode[vmd.HTTPRoutesResponse](t, body)
	if resp.Ingress.LastError == "" || !strings.Contains(resp.Ingress.LastError, "启动 HTTP 入口") || len(resp.VM.HTTPRoutes) != 1 {
		t.Fatalf("入口起不来时的回执 = %+v", resp)
	}
	f.ClearFailures()
	f.SetIngressActive("failed")
	if st := decode[vmd.IngressState](t, vmdtest.Do(h, http.MethodGet, "/v1/ingress", nil).Body.Bytes()); st.Active != "failed" || st.LastError == "" {
		t.Fatalf("入口失败的读数 = %+v", st)
	}
	// 再改一次（恢复之后）：错误清掉。
	if code, body := putRoutes(t, h, vm.ID, vmd.HTTPRoute{Host: "app.example.com", Port: 3001}); code != 200 {
		t.Fatalf("恢复后发布 = %d %s", code, body)
	} else if resp := decode[vmd.HTTPRoutesResponse](t, body); resp.Ingress.LastError != "" || resp.Ingress.Active != "active" {
		t.Fatalf("恢复后的回执 = %+v", resp.Ingress)
	}
}

func TestHTTPRoutesIngressUserMissing(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true})
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)
	vm := create(t, h, vmdtest.CreateRequest(t, "routeus1"))

	// 没有入口账号的节点（更早的 vmd 装的）：systemd 拉不起按数字 uid 运行的入口单元（217/USER），vmd 不去启它，
	// 回执直接说缺账号、要重装 vmd；路由照样存下。
	f.DropIngressUser()
	code, body := putRoutes(t, h, vm.ID, vmd.HTTPRoute{Host: "app.example.com", Port: 3000})
	if code != 200 {
		t.Fatalf("没有入口账号时发布路由 = %d %s", code, body)
	}
	resp := decode[vmd.HTTPRoutesResponse](t, body)
	if e := resp.Ingress.LastError; !strings.Contains(e, vmd.IngressUser) || !strings.Contains(e, "重新安装 vmd") || len(resp.VM.HTTPRoutes) != 1 {
		t.Fatalf("没有入口账号时的回执 = %+v", resp)
	}
	if u := f.Ingress(); u.Active == "active" || u.Starts != 0 {
		t.Fatalf("没有入口账号时的入口单元 = %+v", u)
	}

	// 重装 vmd 建出账号；vmd 重启时按路由表把入口拉起来，错误清掉。
	if _, err := vmd.Install(t.Context(), f, vmd.InstallOptions{User: "dev"}); err != nil {
		t.Fatal(err)
	}
	h = restartVMD(t, f).Handler()
	if u := f.Ingress(); u.Active != "active" || !u.Enabled || u.Starts != 1 {
		t.Fatalf("重装后的入口单元 = %+v", u)
	}
	if st := decode[vmd.IngressState](t, vmdtest.Do(h, http.MethodGet, "/v1/ingress", nil).Body.Bytes()); st.LastError != "" || len(st.Routes) != 1 {
		t.Fatalf("重装后的读数 = %+v", st)
	}
}
