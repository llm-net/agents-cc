package vmd_test

// HTTP 入口进程的验收（真 HTTP、回环上的假 VM）：按 Host 精确匹配转发并保留 Host；未发布的域名与 IP 访问 404、
// VM 连不上 502、前置代理之外的来源 403，回应不回显 Host；X-Forwarded-* 在两种信任模式下的取舍；WebSocket 升级
// 与流式响应不缓冲；重载整份换表、坏表沿用旧表；RunIngress 的监听、就绪与 SIGHUP 重读。

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/vmd"
)

// echoed 是假 VM 收到的请求。
type echoed struct {
	Host   string              `json:"host"`
	Path   string              `json:"path"`
	Header map[string][]string `json:"header"`
}

func echoBackend(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(echoed{Host: r.Host, Path: r.URL.RequestURI(), Header: r.Header})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func ingressFront(t *testing.T, g *vmd.Ingress) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	return srv
}

func get(t *testing.T, front, host string, hdr map[string]string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, front+"/api/items?x=1", nil)
	req.Host = host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func backendAddr(srv *httptest.Server) string { return strings.TrimPrefix(srv.URL, "http://") }

func TestIngressRouting(t *testing.T) {
	app, api := echoBackend(t), echoBackend(t)
	g := vmd.NewIngress(nil)
	if err := g.Load(vmd.IngressTable{Routes: []vmd.IngressTarget{
		{Host: "app.example.com", VM: "vm000001", Addr: backendAddr(app)},
		{Host: "api.example.com", VM: "vm000001", Addr: backendAddr(api)},
	}}); err != nil {
		t.Fatal(err)
	}
	front := ingressFront(t, g).URL

	// 命中：Host 原样带给 VM（含端口、大小写规范前的样子），路径与查询串照传；伪造的转发头丢掉、由入口重设。
	code, body := get(t, front, "APP.example.com:80", map[string]string{
		"X-Forwarded-For": "6.6.6.6", "X-Forwarded-Proto": "https", "X-Forwarded-Host": "evil.example", "X-Real-Ip": "6.6.6.6",
		"Forwarded": "for=6.6.6.6",
	})
	if code != 200 {
		t.Fatalf("命中的请求 = %d %s", code, body)
	}
	var e echoed
	json.Unmarshal([]byte(body), &e)
	if e.Host != "APP.example.com:80" || e.Path != "/api/items?x=1" {
		t.Fatalf("VM 收到的 = %+v", e)
	}
	h := http.Header(e.Header)
	if h.Get("X-Forwarded-For") != "127.0.0.1" || h.Get("X-Forwarded-Proto") != "http" || h.Get("X-Forwarded-Host") != "APP.example.com:80" ||
		h.Get("X-Real-Ip") != "" || h.Get("Forwarded") != "" {
		t.Fatalf("不信任来源时的转发头 = %v", h)
	}
	// 另一个域名到另一个端口；末尾带点的 Host 也认。
	if code, body := get(t, front, "api.example.com.", nil); code != 200 || !strings.Contains(body, `"host":"api.example.com."`) {
		t.Fatalf("第二个域名 = %d %s", code, body)
	}

	// 未发布的域名、IP 访问、空 Host：404，固定文本，不回显 Host。
	for _, host := range []string{"other.example.com", "127.0.0.1", "[::1]:80", ""} {
		code, body := get(t, front, host, nil)
		if code != 404 || strings.Contains(body, "other") || !strings.Contains(body, "no VM is published") {
			t.Fatalf("Host %q = %d %s", host, code, body)
		}
	}

	// VM 连不上：502。
	dead, _ := net.Listen("tcp", "127.0.0.1:0")
	deadAddr := dead.Addr().String()
	dead.Close()
	if err := g.Load(vmd.IngressTable{Routes: []vmd.IngressTarget{{Host: "app.example.com", VM: "vm000001", Addr: deadAddr}}}); err != nil {
		t.Fatal(err)
	}
	if code, body := get(t, front, "app.example.com", nil); code != 502 || !strings.Contains(body, "not answering") {
		t.Fatalf("VM 连不上 = %d %s", code, body)
	}
	// 重载后旧路由没了：404。
	if code, _ := get(t, front, "api.example.com", nil); code != 404 {
		t.Fatalf("换表后旧域名 = %d", code)
	}
}

func TestIngressTrustedProxy(t *testing.T) {
	app := echoBackend(t)
	g := vmd.NewIngress(nil)
	route := []vmd.IngressTarget{{Host: "app.example.com", VM: "vm000001", Addr: backendAddr(app)}}
	if err := g.Load(vmd.IngressTable{TrustedProxies: []string{"10.9.9.9/32"}, Routes: route}); err != nil {
		t.Fatal(err)
	}
	front := ingressFront(t, g).URL
	// 设了前置代理：别的来源一律 403（连路由都不查）。
	if code, body := get(t, front, "app.example.com", nil); code != 403 || !strings.Contains(body, "front proxy") {
		t.Fatalf("前置代理之外的来源 = %d %s", code, body)
	}
	if code, _ := get(t, front, "nothing.example.com", nil); code != 403 {
		t.Fatalf("前置代理之外的来源（未发布的域名）= %d", code)
	}

	// 来自前置代理：它带来的转发头原样保留，X-Forwarded-For 追加代理自己的地址。
	if err := g.Load(vmd.IngressTable{TrustedProxies: []string{"127.0.0.0/8"}, Routes: route}); err != nil {
		t.Fatal(err)
	}
	code, body := get(t, front, "app.example.com", map[string]string{
		"X-Forwarded-For": "203.0.113.7", "X-Forwarded-Proto": "https", "X-Forwarded-Host": "app.example.com", "X-Real-Ip": "203.0.113.7",
	})
	if code != 200 {
		t.Fatalf("来自前置代理 = %d %s", code, body)
	}
	var e echoed
	json.Unmarshal([]byte(body), &e)
	h := http.Header(e.Header)
	if h.Get("X-Forwarded-For") != "203.0.113.7, 127.0.0.1" || h.Get("X-Forwarded-Proto") != "https" || h.Get("X-Real-Ip") != "203.0.113.7" ||
		h.Get("X-Forwarded-Host") != "app.example.com" {
		t.Fatalf("信任来源时的转发头 = %v", h)
	}
	// 前置代理没带 X-Forwarded-Proto：入口照实设成 http。
	_, body = get(t, front, "app.example.com", nil)
	json.Unmarshal([]byte(body), &e)
	if h := http.Header(e.Header); h.Get("X-Forwarded-Proto") != "http" || h.Get("X-Forwarded-For") != "127.0.0.1" {
		t.Fatalf("代理没带转发头时 = %v", h)
	}
}

func TestIngressLoadRejectsBadTable(t *testing.T) {
	g := vmd.NewIngress(nil)
	good := vmd.IngressTable{Routes: []vmd.IngressTarget{{Host: "app.example.com", VM: "vm000001", Addr: "10.231.250.2:3000"}}}
	if err := g.Load(good); err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]vmd.IngressTable{
		"大写域名":  {Routes: []vmd.IngressTarget{{Host: "App.example.com", Addr: "10.0.0.2:80"}}},
		"泛域名":   {Routes: []vmd.IngressTarget{{Host: "*.example.com", Addr: "10.0.0.2:80"}}},
		"重名":    {Routes: []vmd.IngressTarget{{Host: "a.example.com", Addr: "10.0.0.2:80"}, {Host: "a.example.com", Addr: "10.0.0.3:80"}}},
		"地址是域名": {Routes: []vmd.IngressTarget{{Host: "a.example.com", Addr: "vm.lan:80"}}},
		"端口为零":  {Routes: []vmd.IngressTarget{{Host: "a.example.com", Addr: "10.0.0.2:0"}}},
		"前置代理":  {TrustedProxies: []string{"nginx"}},
	} {
		if err := g.Load(bad); err == nil {
			t.Fatalf("%s：应整份拒绝", name)
		}
	}
}

func TestIngressWebSocketAndStreaming(t *testing.T) {
	release := make(chan struct{})
	vm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ws":
			if r.Header.Get("Upgrade") != "websocket" {
				http.Error(w, "no upgrade", 400)
				return
			}
			conn, rw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			rw.Flush()
			line, _ := rw.ReadString('\n')
			rw.WriteString("echo:" + line)
			rw.Flush()
		case "/events":
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: first\n\n")
			w.(http.Flusher).Flush()
			<-release
			io.WriteString(w, "data: second\n\n")
		}
	}))
	t.Cleanup(vm.Close)
	g := vmd.NewIngress(nil)
	if err := g.Load(vmd.IngressTable{Routes: []vmd.IngressTarget{{Host: "dev.example.com", VM: "vm000001", Addr: backendAddr(vm)}}}); err != nil {
		t.Fatal(err)
	}
	front := ingressFront(t, g)

	// WebSocket：升级握手透传，之后双向是原始字节。
	conn, err := net.Dial("tcp", backendAddr(front))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	io.WriteString(conn, "GET /ws HTTP/1.1\r\nHost: dev.example.com\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("升级握手 = %v %v", resp, err)
	}
	io.WriteString(conn, "hello\n")
	if line, err := br.ReadString('\n'); err != nil || line != "echo:hello\n" {
		t.Fatalf("升级之后的字节 = %q %v", line, err)
	}

	// 流式响应：第一段在 VM 还没写完时就到了客户端。
	req, _ := http.NewRequest(http.MethodGet, front.URL+"/events", nil)
	req.Host = "dev.example.com"
	sresp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer sresp.Body.Close()
	sr := bufio.NewReader(sresp.Body)
	got := make(chan string, 1)
	go func() { line, _ := sr.ReadString('\n'); got <- line }()
	select {
	case line := <-got:
		if line != "data: first\n" {
			t.Fatalf("第一段 = %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("流式响应被缓冲了：第一段没有及时到达")
	}
	close(release)
}

func TestRunIngress(t *testing.T) {
	app := echoBackend(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "table.json")
	write := func(tb vmd.IngressTable) {
		raw, _ := json.Marshal(tb)
		if err := os.WriteFile(path, raw, 0o640); err != nil {
			t.Fatal(err)
		}
	}
	write(vmd.IngressTable{Listen: "127.0.0.1:0", Routes: []vmd.IngressTarget{{Host: "a.example.com", VM: "vm000001", Addr: backendAddr(app)}}})
	ctx, cancel := context.WithCancel(context.Background())
	reload := make(chan os.Signal, 1)
	addrCh := make(chan net.Addr, 1)
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- vmd.RunIngress(ctx, vmd.IngressOptions{TablePath: path, Reload: reload,
			Listening: func(a net.Addr) { addrCh <- a }, Ready: func() { close(ready) }})
	}()
	var front string
	select {
	case a := <-addrCh:
		front = "http://" + a.String()
	case err := <-done:
		t.Fatalf("入口没起来：%v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("入口没起来")
	}
	<-ready
	if code, _ := get(t, front, "a.example.com", nil); code != 200 {
		t.Fatalf("起来后的请求 = %d", code)
	}

	// SIGHUP：整份换表。
	write(vmd.IngressTable{Listen: "127.0.0.1:0", Routes: []vmd.IngressTarget{{Host: "b.example.com", VM: "vm000002", Addr: backendAddr(app)}}})
	reload <- os.Interrupt
	waitCode(t, front, "b.example.com", 200)
	if code, _ := get(t, front, "a.example.com", nil); code != 404 {
		t.Fatalf("换表后旧域名 = %d", code)
	}
	// 坏表：沿用原来的。
	os.WriteFile(path, []byte("{not json"), 0o640)
	reload <- os.Interrupt
	time.Sleep(50 * time.Millisecond)
	if code, _ := get(t, front, "b.example.com", nil); code != 200 {
		t.Fatalf("坏表之后 = %d", code)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("收掉入口 = %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("入口没有退出")
	}

	// 路由表不在：空表、缺省地址；监听失败即报错（不就绪）。
	if tb, err := vmd.ReadIngressTable(filepath.Join(dir, "missing.json")); err != nil || tb.Listen != vmd.DefaultIngressListen || len(tb.Routes) != 0 {
		t.Fatalf("路由表不在 = %+v %v", tb, err)
	}
	busy, _ := net.Listen("tcp", "127.0.0.1:0")
	defer busy.Close()
	write(vmd.IngressTable{Listen: busy.Addr().String()})
	err := vmd.RunIngress(context.Background(), vmd.IngressOptions{TablePath: path, Ready: func() { t.Error("监听失败时不该就绪") }})
	if err == nil || !strings.Contains(err.Error(), "监听") {
		t.Fatalf("端口被占 = %v", err)
	}
}

func waitCode(t *testing.T, front, host string, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if code, _ := get(t, front, host, nil); code == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s 一直不是 %d", host, want)
}
