package vmd

// HTTP 入口进程（llmgate-vmd ingress，单元 IngressUnitName）：在节点上收明文 HTTP，按 Host 精确匹配把请求转给本节点
// 某台 VM 的某个端口（路由表由 vmd 写，见 routes.go）。HTTPS 由节点前面的代理终止，入口不碰证书。
//
//   - 以 IngressUID 运行（非 root），只有 CAP_NET_BIND_SERVICE，路由表只读。vmd 改完路由表发 SIGHUP（systemctl
//     reload），入口整份换上新表，在途连接不断；新表读不出来就沿用旧表。监听地址变了由 vmd 重启单元。
//   - Host 规范后精确匹配：没有这个域名、或直接用 IP 访问 → 404；VM 连不上 → 502；设了前置代理而请求不是从它们那里
//     来的 → 403。这几个回应都是固定的短文本，不回显 Host、不列路由。
//   - 原样保留 Host（VM 里的应用可以自己按域名分站点）。X-Forwarded-For / -Proto / -Host、Forwarded、X-Real-IP：
//     请求来自前置代理的原样保留（X-Forwarded-For 再追加代理的地址），其余丢掉后由入口重设（X-Forwarded-Proto 即
//     http）。WebSocket 升级与流式响应照常透传，不缓冲。
//   - 只拨路由表里的地址（VM 私网上的 <IP>:<端口>），不读代理环境变量，不解压、不改写正文。
//   - 日志（§15.1）：不记请求体、请求头、路径与查询串；也不逐条记访问（开发服务器的热更新会刷满日志），只记启动、
//     重载（路由条数）与连不上 VM（VM id，每台每分钟至多一条）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 入口的固定回应（不回显 Host、不列路由）。
const (
	ingressNoRoute   = "404 Not Found: no VM is published under this host name"
	ingressForbidden = "403 Forbidden: requests must come through the front proxy"
	ingressBadGW     = "502 Bad Gateway: the VM behind this host name is not answering"
)

// ingressUnreachableEvery 是同一台 VM「连不上」日志的最小间隔。
const ingressUnreachableEvery = time.Minute

// Ingress 是入口的 HTTP 处理器：Load 整份换上一张路由表，ServeHTTP 按 Host 转发。并发安全。
type Ingress struct {
	log   *slog.Logger
	cur   atomic.Pointer[ingressRoutes]
	proxy *httputil.ReverseProxy

	mu      sync.Mutex
	lastLog map[string]time.Time
}

// ingressRoutes 是一张已解析的路由表。
type ingressRoutes struct {
	byHost  map[string]IngressTarget
	addrs   map[string]bool
	trusted []netip.Prefix
}

// ingressCallKey 把这次请求命中的路由经 context 交给 Rewrite / ErrorHandler。
type ingressCallKey struct{}

type ingressCall struct {
	target  IngressTarget
	trusted bool
}

// NewIngress 建一个空路由表的入口（每个请求都 404，直到 Load）。
func NewIngress(logger *slog.Logger) *Ingress {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	g := &Ingress{log: logger, lastLog: map[string]time.Time{}}
	g.cur.Store(&ingressRoutes{byHost: map[string]IngressTarget{}, addrs: map[string]bool{}})
	g.proxy = &httputil.ReverseProxy{
		Rewrite:       g.rewrite,
		Transport:     newIngressTransport(g.allowed),
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0),
		ErrorHandler:  g.proxyError,
	}
	return g
}

// Load 校验并整份换上一张路由表；表里有不合规的条目即整份拒绝、沿用原来的。
func (g *Ingress) Load(t IngressTable) error {
	rt := &ingressRoutes{byHost: make(map[string]IngressTarget, len(t.Routes)), addrs: map[string]bool{}}
	for _, r := range t.Routes {
		host, err := NormalizeRouteHost(r.Host)
		if err != nil || host != r.Host {
			return fmt.Errorf("路由表里的域名 %q 不合规", r.Host)
		}
		if _, dup := rt.byHost[host]; dup {
			return fmt.Errorf("路由表里的域名 %s 重复", host)
		}
		ap, err := netip.ParseAddrPort(r.Addr)
		if err != nil || ap.Port() == 0 {
			return fmt.Errorf("路由表里 %s 的地址 %q 不合规", host, r.Addr)
		}
		rt.byHost[host] = IngressTarget{Host: host, VM: r.VM, Addr: ap.String()}
		rt.addrs[ap.String()] = true
	}
	for _, p := range t.TrustedProxies {
		pp, err := netip.ParsePrefix(p)
		if err != nil {
			return fmt.Errorf("路由表里的前置代理 %q 不合规", p)
		}
		rt.trusted = append(rt.trusted, pp.Masked())
	}
	g.cur.Store(rt)
	return nil
}

// requestHost 是请求 Host 头规范后的样子（去端口、转小写、去末尾的点）；IP 字面量原样留着，查表查不到即 404。
func requestHost(h string) string {
	h = strings.TrimSpace(h)
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.TrimSuffix(strings.ToLower(h), ".")
}

func ingressReply(w http.ResponseWriter, code int, msg string) {
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	io.WriteString(w, msg+"\n")
}

// ServeHTTP 实现 http.Handler。
func (g *Ingress) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rt := g.cur.Load()
	trusted := false
	if len(rt.trusted) > 0 {
		peer, err := netip.ParseAddrPort(r.RemoteAddr)
		if err == nil {
			ip := peer.Addr().Unmap()
			for _, p := range rt.trusted {
				if p.Contains(ip) {
					trusted = true
					break
				}
			}
		}
		if !trusted {
			ingressReply(w, http.StatusForbidden, ingressForbidden)
			return
		}
	}
	target, ok := rt.byHost[requestHost(r.Host)]
	if !ok {
		ingressReply(w, http.StatusNotFound, ingressNoRoute)
		return
	}
	ctx := context.WithValue(r.Context(), ingressCallKey{}, ingressCall{target: target, trusted: trusted})
	g.proxy.ServeHTTP(w, r.WithContext(ctx))
}

// forwardedHeaders 是来自前置代理时原样保留的转发头（Rewrite 之前 ReverseProxy 已从出站请求里删掉前四个）。
var forwardedHeaders = []string{"X-Forwarded-Proto", "X-Forwarded-Host", "Forwarded", "X-Real-Ip"}

func (g *Ingress) rewrite(pr *httputil.ProxyRequest) {
	call, _ := pr.In.Context().Value(ingressCallKey{}).(ingressCall)
	pr.SetURL(&url.URL{Scheme: "http", Host: call.target.Addr})
	pr.Out.Host = pr.In.Host
	if call.trusted {
		if v := pr.In.Header.Values("X-Forwarded-For"); len(v) > 0 {
			pr.Out.Header["X-Forwarded-For"] = append([]string(nil), v...)
		}
		pr.SetXForwarded()
		for _, h := range forwardedHeaders {
			if v := pr.In.Header.Values(h); len(v) > 0 {
				pr.Out.Header[h] = append([]string(nil), v...)
			}
		}
		return
	}
	pr.Out.Header.Del("X-Real-Ip")
	pr.SetXForwarded()
}

// allowed 报告 addr 是当前路由表里的一个目标（入口只拨这些地址）。
func (g *Ingress) allowed(addr string) bool {
	return g.cur.Load().addrs[addr]
}

// errIngressDial 是拨号目标不在路由表里（表刚换掉）。
var errIngressDial = errors.New("目标不在路由表里")

// newIngressTransport 是入口拨 VM 的 Transport：只拨路由表里的地址，不走代理、不解压、不升 HTTP/2。
func newIngressTransport(allowed func(addr string) bool) *http.Transport {
	d := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if !allowed(addr) {
				return nil, errIngressDial
			}
			return d.DialContext(ctx, network, addr)
		},
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
		DisableCompression:    true,
	}
}

func (g *Ingress) proxyError(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil || errors.Is(err, context.Canceled) {
		// 客户端先走了：没有人等这个回应。
		return
	}
	call, _ := r.Context().Value(ingressCallKey{}).(ingressCall)
	g.noteUnreachable(call.target.VM, err)
	ingressReply(w, http.StatusBadGateway, ingressBadGW)
}

// noteUnreachable 记一条「连不上 VM」（每台每分钟至多一条）。
func (g *Ingress) noteUnreachable(vm string, err error) {
	now := time.Now()
	g.mu.Lock()
	last, seen := g.lastLog[vm]
	if seen && now.Sub(last) < ingressUnreachableEvery {
		g.mu.Unlock()
		return
	}
	g.lastLog[vm] = now
	g.mu.Unlock()
	g.log.Warn("连不上 VM", "vm", vm, "error", oneLine(err.Error(), 160))
}

// ---- 进程 ----

// IngressOptions 是 RunIngress 的入参。
type IngressOptions struct {
	// TablePath 是路由表（空 = IngressTableFile）。
	TablePath string
	Logger    *slog.Logger
	// Reload 每来一次就重读路由表（main 把 SIGHUP 接进来）。
	Reload <-chan os.Signal
	// Ready 在开始监听之后调用一次（main 里是 NotifyReady）；Listening 拿到实际监听地址（测试用）。
	Ready     func()
	Listening func(addr net.Addr)
}

// ReadIngressTable 读路由表；文件不在即空表（缺省监听地址）。
func ReadIngressTable(path string) (IngressTable, error) {
	var t IngressTable
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return IngressTable{Listen: DefaultIngressListen}, nil
	}
	if err != nil {
		return t, err
	}
	if err := json.Unmarshal(raw, &t); err != nil {
		return t, fmt.Errorf("%s 不是合法 JSON", path)
	}
	if t.Listen == "" {
		t.Listen = DefaultIngressListen
	}
	return t, nil
}

// RunIngress 是入口进程：读路由表、监听、服务，收到 Reload 重读路由表，ctx 结束时收掉（等在途请求至多 10 秒；
// 已升级的 WebSocket 连接随进程退出断开）。
func RunIngress(ctx context.Context, o IngressOptions) error {
	if o.TablePath == "" {
		o.TablePath = IngressTableFile
	}
	logger := o.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	table, err := ReadIngressTable(o.TablePath)
	if err != nil {
		return fmt.Errorf("读路由表：%w", err)
	}
	g := NewIngress(logger)
	if err := g.Load(table); err != nil {
		return err
	}
	listen := table.Listen
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("监听 %s：%w", listen, err)
	}
	srv := &http.Server{
		Handler:           g,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	if o.Listening != nil {
		o.Listening(ln.Addr())
	}
	if o.Ready != nil {
		o.Ready()
	}
	logger.Info("HTTP 入口已启动", "listen", ln.Addr().String(), "routes", len(table.Routes), "trusted_proxies", len(table.TrustedProxies))
	for {
		select {
		case <-ctx.Done():
			sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = srv.Shutdown(sctx)
			return nil
		case err := <-errCh:
			return err
		case <-o.Reload:
			next, err := ReadIngressTable(o.TablePath)
			if err == nil {
				err = g.Load(next)
			}
			if err != nil {
				logger.Error("重读路由表失败，沿用原来的", "error", oneLine(err.Error(), 200))
				continue
			}
			if next.Listen != listen {
				logger.Warn("监听地址变了，重启入口单元后才生效", "listen", listen, "want", next.Listen)
			}
			logger.Info("HTTP 入口已重载", "routes", len(next.Routes), "trusted_proxies", len(next.TrustedProxies))
		}
	}
}

// NotifyReady 告诉 systemd 入口已经起来（Type=notify）：往 $NOTIFY_SOCKET 写 READY=1；不在 systemd 下即空操作。
func NotifyReady() {
	addr := os.Getenv("NOTIFY_SOCKET")
	if addr == "" {
		return
	}
	if addr[0] == '@' {
		addr = "\x00" + addr[1:]
	}
	c, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: addr, Net: "unixgram"})
	if err != nil {
		return
	}
	defer c.Close()
	c.Write([]byte("READY=1"))
}
