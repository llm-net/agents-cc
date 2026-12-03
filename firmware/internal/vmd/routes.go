package vmd

// HTTP 入口在 vmd 这边的一半：每台 VM 的 HTTP 路由、入口设置、整份路由表的生成与入口单元的启停（入口进程本身在
// ingress.go）。
//
//   - 路由存在 vms/<id>/http-routes.json，与 vm.json 分开：生命周期动作拿着内存里的元数据回写 vm.json，路由放在一起
//     会被并发的回写冲掉。删 VM 连目录一起删，路由随之消失。
//   - 路由表（IngressTableFile，root:IngressUID、0640）由全部 VM 的路由与元数据里的 IP 现算：改路由、改入口设置、
//     删掉有路由的 VM、vmd 启动时整份重写，再让入口进程重读（systemctl reload-or-restart；监听地址变了即 restart）。
//     读不出元数据的 VM 不进路由表（失败关闭）。有路由才启用入口单元，没有就 disable --now、不占端口。
//   - ingMu 串行这些写入，不拿 VM 的操作锁：改路由不必等一台正在开机的 VM。
//
// 日志只记 VM id 与条数，不记域名。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const vmRoutesFile = "http-routes.json"

// IngressUID 是入口进程的 uid / gid：紧挨着 UntrustedUID 下方，账号是 IngressUser（安装时建），只拥有入口路由表。
const IngressUID = VMUIDBase - 2

var routeLabelRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// NormalizeRouteHost 把域名规范成路由表的键：去首尾空白、转小写、去掉末尾的点。只收 ASCII 主机名（中文域名先转成
// punycode），不带协议、端口与路径，不收泛域名与 IP 地址。设备与 vmd 共用这一份规则。
func NormalizeRouteHost(s string) (string, error) {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), ".")
	switch {
	case h == "":
		return "", errors.New("域名不能为空")
	case strings.HasPrefix(h, "*"):
		return "", fmt.Errorf("域名 %s：不支持泛域名，请逐个填写完整域名", s)
	case strings.ContainsAny(h, ":/?#@ "):
		return "", fmt.Errorf("域名 %s：只填域名本身，不带协议、端口与路径", s)
	case net.ParseIP(h) != nil:
		return "", fmt.Errorf("%s 是 IP 地址：HTTP 入口按域名分发，请填域名", s)
	case len(h) > maxRouteHostLength:
		return "", fmt.Errorf("域名 %s 太长（至多 %d 个字符）", s, maxRouteHostLength)
	}
	labels := strings.Split(h, ".")
	for _, l := range labels {
		if !routeLabelRE.MatchString(l) {
			return "", fmt.Errorf("域名 %s 不合法：每一段只能是 1–63 位字母、数字与连字符，不以连字符开头或结尾（中文域名请先转成 punycode）", s)
		}
	}
	if _, err := strconv.Atoi(labels[len(labels)-1]); err == nil {
		return "", fmt.Errorf("域名 %s 不合法：最后一段不能全是数字", s)
	}
	return h, nil
}

// NormalizeRoutes 校验并规范一台 VM 的路由：域名规范且不重复，端口 1–65535 且不是 22（sshd），至多 MaxRoutesPerVM
// 条；按域名排序。空入参回空数组。
func NormalizeRoutes(in []HTTPRoute) ([]HTTPRoute, error) {
	if len(in) > MaxRoutesPerVM {
		return nil, fmt.Errorf("一台 VM 至多发布 %d 个域名", MaxRoutesPerVM)
	}
	out := make([]HTTPRoute, 0, len(in))
	seen := map[string]bool{}
	for _, r := range in {
		host, err := NormalizeRouteHost(r.Host)
		if err != nil {
			return nil, err
		}
		if seen[host] {
			return nil, fmt.Errorf("域名 %s 重复了", host)
		}
		seen[host] = true
		if r.Port < 1 || r.Port > 65535 {
			return nil, fmt.Errorf("域名 %s 的端口须在 1–65535 之间", host)
		}
		if r.Port == GuestSSHPort {
			return nil, fmt.Errorf("域名 %s 的端口不能是 %d（VM 的 sshd）", host, GuestSSHPort)
		}
		out = append(out, HTTPRoute{Host: host, Port: r.Port})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Host < out[j].Host })
	return out, nil
}

// NormalizeIngressSettings 校验并规范入口设置：监听地址是 [IP]:端口（IP 空 = 全部地址；空串 = 缺省 :80），前置代理是
// IP 或网段（规范成网段、去重，至多 MaxTrustedProxies 个）。设备与 vmd 共用。
func NormalizeIngressSettings(in IngressSettings) (IngressSettings, error) {
	out := IngressSettings{TrustedProxies: []string{}}
	if listen := strings.TrimSpace(in.Listen); listen != "" {
		host, port, err := net.SplitHostPort(listen)
		if err != nil {
			return out, fmt.Errorf("监听地址 %s 须形如 :80 或 10.0.0.5:80", listen)
		}
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return out, fmt.Errorf("监听地址 %s 的端口须在 1–65535 之间", listen)
		}
		if host != "" {
			ip, err := netip.ParseAddr(host)
			if err != nil || ip.Zone() != "" {
				return out, fmt.Errorf("监听地址 %s 只能写 IP，不能写主机名", listen)
			}
			host = ip.String()
		}
		out.Listen = net.JoinHostPort(host, strconv.Itoa(n))
	}
	seen := map[string]bool{}
	for _, raw := range in.TrustedProxies {
		v := strings.TrimSpace(raw)
		if v == "" {
			continue
		}
		var p netip.Prefix
		if strings.Contains(v, "/") {
			pp, err := netip.ParsePrefix(v)
			if err != nil {
				return out, fmt.Errorf("前置代理 %s 不是合法的 IP 或网段", v)
			}
			p = pp.Masked()
		} else {
			ip, err := netip.ParseAddr(v)
			if err != nil || ip.Zone() != "" {
				return out, fmt.Errorf("前置代理 %s 不是合法的 IP 或网段", v)
			}
			ip = ip.Unmap()
			p = netip.PrefixFrom(ip, ip.BitLen())
		}
		if s := p.String(); !seen[s] {
			seen[s] = true
			out.TrustedProxies = append(out.TrustedProxies, s)
		}
	}
	if len(out.TrustedProxies) > MaxTrustedProxies {
		return out, fmt.Errorf("前置代理至多 %d 个", MaxTrustedProxies)
	}
	return out, nil
}

// ingressListen 是设置生效的监听地址。
func ingressListen(s IngressSettings) string {
	if s.Listen == "" {
		return DefaultIngressListen
	}
	return s.Listen
}

// ---- 每台 VM 的路由 ----

// readRoutes 读一台 VM 的路由；没有文件或读不出来都是空（读不出来的那台不发布，失败关闭）。
func readRoutes(l layout, id string) []HTTPRoute {
	var routes []HTTPRoute
	if err := readJSON(l.vmFile(id, vmRoutesFile), &routes); err != nil {
		return []HTTPRoute{}
	}
	if routes == nil {
		routes = []HTTPRoute{}
	}
	return routes
}

// writeRoutes 写一台 VM 的路由；空即删掉文件。
func writeRoutes(l layout, id string, routes []HTTPRoute) error {
	path := l.vmFile(id, vmRoutesFile)
	if len(routes) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return writeJSON0600(path, routes)
}

// buildIngress 由全部 VM 的路由与 IP 现算路由表与读数（按域名排序）。还没建完、元数据读不出来的 VM 不进表。
func buildIngress(l layout, settings IngressSettings) (IngressTable, []IngressRouteView) {
	table := IngressTable{Listen: ingressListen(settings), TrustedProxies: append([]string{}, settings.TrustedProxies...), Routes: []IngressTarget{}}
	views := []IngressRouteView{}
	for _, id := range listVMIDs(l) {
		m, err := readMeta(l, id)
		if err != nil || m.ID != id || m.Creating || net.ParseIP(m.IP) == nil {
			continue
		}
		for _, r := range readRoutes(l, id) {
			table.Routes = append(table.Routes, IngressTarget{Host: r.Host, VM: id, Addr: net.JoinHostPort(m.IP, strconv.Itoa(r.Port))})
			views = append(views, IngressRouteView{Host: r.Host, VM: id, Port: r.Port})
		}
	}
	sort.Slice(table.Routes, func(i, j int) bool { return table.Routes[i].Host < table.Routes[j].Host })
	sort.Slice(views, func(i, j int) bool { return views[i].Host < views[j].Host })
	return table, views
}

// writeIngressTable 原子地写路由表：目录 root:IngressUID、0750，文件 root:IngressUID、0640（入口进程只读得到它）。
func writeIngressTable(sys System, t IngressTable) error {
	dir := rootPath(sys, IngressDir)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o750); err != nil {
		return err
	}
	if err := sys.Chown(dir, 0, IngressUID); err != nil {
		return err
	}
	raw, _ := json.MarshalIndent(t, "", "  ")
	path := filepath.Join(dir, filepath.Base(IngressTableFile))
	if err := writeFileAtomic(path, append(raw, '\n'), 0o640); err != nil {
		return err
	}
	return sys.Chown(path, 0, IngressUID)
}

// ingressUnitPath 是入口单元文件的位置（同 unitPaths：缺省配置目录下用系统 unit 路径）。
func ingressUnitPath(configDir string) string {
	_, _, ingress := unitPaths(configDir)
	return ingress
}

// ---- 同步 ----

// syncIngress 重写路由表并让入口单元跟上（restart 为真时重启单元：监听地址变了）。
func (s *Server) syncIngress(ctx context.Context, restart bool) error {
	s.ingMu.Lock()
	defer s.ingMu.Unlock()
	return s.syncIngressLocked(ctx, restart)
}

func (s *Server) syncIngressLocked(ctx context.Context, restart bool) error {
	cfg := s.config()
	table, _ := buildIngress(newLayout(s.sys, cfg.StateDir), cfg.Ingress)
	var err error
	if werr := writeIngressTable(s.sys, table); werr != nil {
		err = sysErr("写入口路由表", werr)
	} else {
		err = s.applyIngressUnit(ctx, len(table.Routes) > 0, restart)
	}
	s.mu.Lock()
	s.ingErr = ""
	if err != nil {
		s.ingErr = err.Error()
	}
	s.mu.Unlock()
	return err
}

// applyIngressUnit 有路由时启用并（重载 / 重启）入口单元，没有时 disable --now。单元文件或入口账号不在（旧版本装的
// vmd）而又有路由即报错，请管理员重装 vmd——没有账号时 systemd 只报「control process exited」，原因要翻节点日志。
func (s *Server) applyIngressUnit(ctx context.Context, want, restart bool) error {
	if _, err := os.Stat(rootPath(s.sys, ingressUnitPath(s.configDir))); err != nil {
		if !want {
			return nil
		}
		return newErr(CodeSystem, "节点上没有 HTTP 入口单元 "+IngressUnitName+"：请在节点页重新安装 vmd")
	}
	if !want {
		if err := systemctl(ctx, s.sys, "disable", "--now", IngressUnitName); err != nil {
			return sysErr("停止 HTTP 入口", err)
		}
		return nil
	}
	if err := checkIngressUser(s.sys); err != nil {
		return newErr(CodeSystem, err.Error()+"：请在节点页重新安装 vmd")
	}
	if err := systemctl(ctx, s.sys, "enable", IngressUnitName); err != nil {
		return sysErr("启用 HTTP 入口", err)
	}
	verb := "reload-or-restart"
	if restart {
		verb = "restart"
	}
	if err := systemctl(ctx, s.sys, verb, IngressUnitName); err != nil {
		return sysErr("启动 HTTP 入口", err)
	}
	return nil
}

// ingressActive 读入口单元的 ActiveState。
func (s *Server) ingressActive(ctx context.Context) string {
	if _, err := os.Stat(rootPath(s.sys, ingressUnitPath(s.configDir))); err != nil {
		return IngressNotInstalled
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	raw, err := s.sys.Run(ctx, nil, "systemctl", "show", "--property=ActiveState", IngressUnitName)
	if err != nil {
		return IngressUnknown
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "ActiveState="); ok && v != "" {
			return v
		}
	}
	return IngressUnknown
}

// ingressState 是入口的读数。
func (s *Server) ingressState(ctx context.Context) IngressState {
	cfg := s.config()
	_, views := buildIngress(newLayout(s.sys, cfg.StateDir), cfg.Ingress)
	settings := cfg.Ingress
	if settings.TrustedProxies == nil {
		settings.TrustedProxies = []string{}
	}
	st := IngressState{Settings: settings, Listen: ingressListen(cfg.Ingress), Routes: views}
	st.Active = s.ingressActive(ctx)
	if st.Active != "active" && st.Active != "reloading" {
		if _, port, err := net.SplitHostPort(st.Listen); err == nil {
			if n, err := strconv.Atoi(port); err == nil {
				st.PortBusy = portListening(s.sys, n)
			}
		}
	}
	s.mu.Lock()
	st.LastError = s.ingErr
	s.mu.Unlock()
	return st
}

// portListening 报告节点上有程序在 port 上监听 TCP（读 /proc/net/tcp 与 tcp6 里状态为 0A = LISTEN 的行）。
func portListening(sys System, port int) bool {
	want := fmt.Sprintf("%04X", port)
	for _, name := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		raw, err := os.ReadFile(rootPath(sys, name))
		if err != nil {
			continue
		}
		for i, line := range strings.Split(string(raw), "\n") {
			f := strings.Fields(line)
			if i == 0 || len(f) < 4 {
				continue
			}
			if _, p, ok := strings.Cut(f[1], ":"); ok && strings.EqualFold(p, want) && f[3] == "0A" {
				return true
			}
		}
	}
	return false
}

// ---- 动作 ----

// setHTTPRoutes 整份替换一台 VM 的路由（与本节点别的 VM 撞了域名即 http_route_conflict），再让入口跟上。入口没起来
// （端口被占、单元缺失）不算失败：路由已存下，原因在回执的 Ingress.LastError。
func (s *Server) setHTTPRoutes(ctx context.Context, id string, req HTTPRoutesRequest) (*HTTPRoutesResponse, error) {
	if !vmIDRE.MatchString(id) {
		return nil, newErr(CodeInvalid, "VM id 须是 8 位小写字母与数字")
	}
	routes, err := NormalizeRoutes(req.Routes)
	if err != nil {
		return nil, newErr(CodeInvalid, err.Error())
	}
	s.ingMu.Lock()
	l := s.layout()
	m, err := readMeta(l, id)
	if err != nil {
		s.ingMu.Unlock()
		return nil, err
	}
	if m.Creating {
		s.ingMu.Unlock()
		return nil, newErr(CodeStateConflict, "这台 VM 没建完，只能删除")
	}
	taken := map[string]string{}
	for _, other := range listVMIDs(l) {
		if other == id {
			continue
		}
		for _, r := range readRoutes(l, other) {
			taken[r.Host] = other
		}
	}
	for _, r := range routes {
		if other, ok := taken[r.Host]; ok {
			s.ingMu.Unlock()
			return nil, newErr(CodeRouteConflict, fmt.Sprintf("域名 %s 已发布到本节点的 VM %s", r.Host, other))
		}
	}
	if err := writeRoutes(l, id, routes); err != nil {
		s.ingMu.Unlock()
		return nil, sysErr("写 VM 的 HTTP 路由", err)
	}
	if err := s.syncIngressLocked(ctx, false); err != nil {
		s.log.Warn("HTTP 入口没能生效", "vm", id, "error", oneLine(err.Error(), 200))
	}
	s.ingMu.Unlock()
	s.log.Info("vm 的 HTTP 路由已改", "vm", id, "routes", len(routes))
	return &HTTPRoutesResponse{VM: s.view(l, m, s.unitStateView(ctx, id)), Ingress: s.ingressState(ctx)}, nil
}

// updateIngress 改入口设置：落配置、重写路由表；监听地址变了即重启入口单元。入口没起来同 setHTTPRoutes，原因在
// 读数的 LastError。
func (s *Server) updateIngress(ctx context.Context, req IngressSettings) (*IngressState, error) {
	norm, err := NormalizeIngressSettings(req)
	if err != nil {
		return nil, newErr(CodeInvalid, err.Error())
	}
	s.ingMu.Lock()
	s.mu.Lock()
	old := s.cfg.Ingress
	s.cfg.Ingress = norm
	if err := writeConfig(s.sys, s.configDir, s.cfg); err != nil {
		s.cfg.Ingress = old
		s.mu.Unlock()
		s.ingMu.Unlock()
		return nil, sysErr("写配置", err)
	}
	s.mu.Unlock()
	if err := s.syncIngressLocked(ctx, ingressListen(old) != ingressListen(norm)); err != nil {
		s.log.Warn("HTTP 入口没能生效", "error", oneLine(err.Error(), 200))
	}
	s.ingMu.Unlock()
	s.log.Info("HTTP 入口设置已改", "listen", ingressListen(norm), "trusted_proxies", len(norm.TrustedProxies))
	st := s.ingressState(ctx)
	return &st, nil
}
