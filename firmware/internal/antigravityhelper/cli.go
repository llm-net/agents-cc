// Package antigravityhelper 把官方 Antigravity CLI（agy）的公开安装物白名单透传到本设备。
//
// 受限现场的电脑够不着 Google 的更新服务与 GCS，但盒子出网。gate antigravity install / update
// 先直连官方源，失败再经盒子取同一份字节：
//
//	GET /antigravity-helper/cli/manifests/<平台>.json
//	GET /antigravity-helper/cli/releases/<版本目录>/<平台目录>/<文件>
//
// 前者按同一相对路径去拉官方更新服务（官方 install.sh 的 DOWNLOAD_BASE_URL），后者对应
// storage.googleapis.com/antigravity-public/antigravity-cli/ 下的同一路径。映射与 gate 的
// cmd/gate/source.go 逐条对应。设备不内嵌、不落盘、不改字节，也不是开放代理——路径对不上
// 白名单的请求根本不出站。
//
// 无会话公共 GET|HEAD：转的是全体设备同一份的公开安装物，不含用户数据与上游凭据。§15.1：
// 响应正文不进日志；上游失败只在成功↔失败翻转时各记一条。
package antigravityhelper

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/egress"
)

const (
	// DefaultCLIManifestBase 是官方安装脚本读取平台清单的更新服务。
	DefaultCLIManifestBase = "https://antigravity-cli-auto-updater-974169037036.us-central1.run.app"
	// DefaultCLIStorageBase 是清单里包地址的固定前缀。
	DefaultCLIStorageBase = "https://storage.googleapis.com/antigravity-public/antigravity-cli"

	cliConnectTimeout      = 10 * time.Second
	cliTLSHandshakeTimeout = 10 * time.Second
	cliHeaderTimeout       = 30 * time.Second
	// cliBodyTimeout 覆盖整次出站。官方 linux-x64 包约 60 MiB，板子 Wi-Fi 出网按分钟计。
	cliBodyTimeout = 60 * time.Minute
	// cliMaxBytes 与 gate 侧上限一致；超了按坏件掐掉，避免把盒子当任意大文件跳板。
	cliMaxBytes    = 512 << 20
	cliMaxInflight = 4
)

// cliPlatforms 是官方清单的平台键（官方 install.sh 的 linux_<arch>[_musl] 与 <os>_<arch>）。
var cliPlatforms = map[string]struct{}{
	"linux_amd64": {}, "linux_amd64_musl": {}, "linux_arm64": {}, "linux_arm64_musl": {},
	"darwin_amd64": {}, "darwin_arm64": {}, "windows_amd64": {}, "windows_arm64": {},
}

// cliAssets 是 GCS 上「平台目录/文件」的固定集合，与 gate 的 antigravityAssets 逐条对应。
var cliAssets = map[string]struct{}{
	"linux-x64/cli_linux_x64.tar.gz":             {},
	"linux-x64-musl/cli_linux_x64_musl.tar.gz":   {},
	"linux-arm/cli_linux_arm64.tar.gz":           {},
	"linux-arm-musl/cli_linux_arm64_musl.tar.gz": {},
	"darwin-x64/cli_mac_x64.tar.gz":              {},
	"darwin-arm/cli_mac_arm64.tar.gz":            {},
	"windows-x64/cli_windows_x64.exe":            {},
	"windows-arm/cli_windows_arm64.exe":          {},
}

// cliReleaseDirRE 是版本目录：<X.Y.Z>[-<构建号>]（官方形如 1.2.11-6016716732497920）。
var cliReleaseDirRE = regexp.MustCompile(`^[0-9]{1,6}\.[0-9]{1,6}\.[0-9]{1,6}(?:-[0-9]{1,24})?$`)

// ValidCLIPath 报告 path 是否是允许出站的平台清单或 CLI 包。
func ValidCLIPath(path string) bool {
	if path == "" || len(path) > 160 {
		return false
	}
	if name, ok := strings.CutPrefix(path, "manifests/"); ok {
		platform, ok := strings.CutSuffix(name, ".json")
		if !ok {
			return false
		}
		_, known := cliPlatforms[platform]
		return known
	}
	rest, ok := strings.CutPrefix(path, "releases/")
	if !ok {
		return false
	}
	dir, asset, ok := strings.Cut(rest, "/")
	if !ok || !cliReleaseDirRE.MatchString(dir) {
		return false
	}
	_, known := cliAssets[asset]
	return known
}

var cliForwardedRespHeaders = [...]string{
	"Content-Type", "Content-Length", "Accept-Ranges", "Content-Range",
	"ETag", "Last-Modified", "Cache-Control",
}

// CLIProxy 是 /antigravity-helper/cli/{path...} 的透传 handler。零值不可用。
type CLIProxy struct {
	log       *slog.Logger
	hc        *http.Client
	manifests string
	storage   string
	sem       chan struct{}

	mu     sync.Mutex
	failed bool
}

// Option 调整装配。
type Option func(*egress.Router)

// WithEgress 接入出站策略（internal/egress，cli_artifacts 分类）；nil 恒直连。
func WithEgress(r egress.Router) Option { return func(dst *egress.Router) { *dst = r } }

func NewCLIProxy(logger *slog.Logger, opts ...Option) *CLIProxy {
	if logger == nil {
		logger = slog.Default()
	}
	p := &CLIProxy{
		log: logger, manifests: DefaultCLIManifestBase,
		storage: DefaultCLIStorageBase, sem: make(chan struct{}, cliMaxInflight),
	}
	var router egress.Router
	for _, o := range opts {
		o(&router)
	}
	p.hc = newCLIHTTPClient(router)
	return p
}

// SetBases 换掉两处官方来源（测试用）。
func (p *CLIProxy) SetBases(manifests, storage string) {
	p.manifests = strings.TrimRight(strings.TrimSpace(manifests), "/")
	p.storage = strings.TrimRight(strings.TrimSpace(storage), "/")
}

// newCLIHTTPClient 不跟任何 3xx：两处官方来源都直接答正文。
func newCLIHTTPClient(router egress.Router) *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: egress.TransportFor(router, egress.ScopeCLIArtifacts, &http.Transport{
			Proxy:                 nil,
			DialContext:           (&net.Dialer{Timeout: cliConnectTimeout, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   cliTLSHandshakeTimeout,
			ResponseHeaderTimeout: cliHeaderTimeout,
			ForceAttemptHTTP2:     true,
			DisableCompression:    true,
			MaxIdleConns:          4,
			MaxIdleConnsPerHost:   2,
			IdleConnTimeout:       90 * time.Second,
		}),
	}
}

func (p *CLIProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	path := r.PathValue("path")
	if !ValidCLIPath(path) {
		http.NotFound(w, r)
		return
	}

	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	case <-r.Context().Done():
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), cliBodyTimeout)
	defer cancel()
	resp, err := p.open(ctx, r.Method, path, r.Header.Get("Range"))
	if err != nil {
		p.note(fmt.Errorf("拉官方 Antigravity CLI %s: %w", path, err))
		status := http.StatusBadGateway
		if cliIsTimeout(err) {
			status = http.StatusGatewayTimeout
		}
		http.Error(w, "暂时无法从官方源取回 Antigravity CLI", status)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		p.note(fmt.Errorf("官方 Antigravity CLI %s 答 HTTP %d", path, resp.StatusCode))
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(resp.StatusCode)
		return
	}
	if resp.ContentLength > cliMaxBytes {
		p.note(fmt.Errorf("官方 Antigravity CLI %s 超过 %d 字节", path, cliMaxBytes))
		http.Error(w, "官方 Antigravity CLI 超出本设备允许的大小", http.StatusBadGateway)
		return
	}

	p.note(nil)
	for _, key := range cliForwardedRespHeaders {
		if value := resp.Header.Get(key); value != "" {
			w.Header().Set(key, value)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		return
	}
	n, _ := io.Copy(&cliFlushWriter{w: w}, io.LimitReader(resp.Body, cliMaxBytes+1))
	if n > cliMaxBytes {
		panic(http.ErrAbortHandler)
	}
}

// open 按白名单路径拼官方地址：manifests/* 挂更新服务，releases/<rest> 挂 GCS 前缀下的 <rest>。
func (p *CLIProxy) open(ctx context.Context, method, path, byteRange string) (*http.Response, error) {
	var target string
	if rest, ok := strings.CutPrefix(path, "releases/"); ok {
		if p.storage != "" {
			target = p.storage + "/" + rest
		}
	} else if p.manifests != "" {
		target = p.manifests + "/" + path
	}
	if target == "" {
		return nil, errors.New("未配置官方 CLI 来源")
	}
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return nil, err
	}
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	return p.hc.Do(req)
}

type cliFlushWriter struct {
	w http.ResponseWriter
	n int
}

func (f *cliFlushWriter) Write(body []byte) (int, error) {
	n, err := f.w.Write(body)
	f.n += n
	if f.n >= 1<<20 {
		_ = http.NewResponseController(f.w).Flush()
		f.n = 0
	}
	return n, err
}

func cliIsTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// note 只记失败状态翻转；安装物正文从不进日志。
func (p *CLIProxy) note(err error) {
	p.mu.Lock()
	flip := p.failed != (err != nil)
	p.failed = err != nil
	p.mu.Unlock()
	if !flip {
		return
	}
	if err != nil {
		p.log.Warn("官方 Antigravity CLI 透传失败", "err", err.Error())
		return
	}
	p.log.Info("官方 Antigravity CLI 透传已恢复")
}
