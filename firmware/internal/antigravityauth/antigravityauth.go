// Package antigravityauth 管 Google Antigravity 订阅的设备端凭据：浏览器授权码 +
// PKCE 登录、令牌续期、账号身份与 Code Assist 项目初始化。
//
// 形态与 codexauth 同一路：管理员在自己的浏览器里完成 Google 授权，浏览器最后停在
// 一条打不开的 localhost 回调地址上，管理员把整条地址粘回管理台，设备核对 state 后
// 一次性换码。设备不监听任何 localhost 端口，也不收 Google 账号口令。
//
// 管理员在设备上配置 Google OAuth 桌面客户端的 ID 和密钥，授权范围与回环地址见下方常量。
//
// §15.1：access / refresh token、授权码与 code_verifier 不进日志、错误、API 响应；
// [Auth] 与 [Login] 用值接收者实现自遮蔽的 String / GoString / LogValue。
package antigravityauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/agentauth"
	"github.com/llm-net/llm-gate/firmware/internal/egress"
)

const (
	// RedirectURI 是官方客户端的回环回调地址。桌面类型客户端的回环地址由 Google
	// 按规则放行，设备不监听它：浏览器停在这条打不开的地址上，管理员整条粘回。
	RedirectURI = "http://localhost:51121/oauth-callback"
	Scopes      = "https://www.googleapis.com/auth/cloud-platform https://www.googleapis.com/auth/userinfo.email " +
		"https://www.googleapis.com/auth/userinfo.profile https://www.googleapis.com/auth/cclog " +
		"https://www.googleapis.com/auth/experimentsandconfigs"
)

// Google 与 Code Assist 的固定 HTTPS 端点。生产不可配置，测试经 [WithEndpoints] 替换。
const (
	AuthorizeURL = "https://accounts.google.com/o/oauth2/v2/auth"
	TokenURL     = "https://oauth2.googleapis.com/token"
	UserInfoURL  = "https://www.googleapis.com/oauth2/v2/userinfo"
	// ProdBase 承载账号初始化与额度查询；DailyBase 是官方客户端生成请求走的端点。
	ProdBase  = "https://cloudcode-pa.googleapis.com"
	DailyBase = "https://daily-cloudcode-pa.googleapis.com"
)

// ClientVersion 是设备对 Code Assist 自报的 Antigravity 客户端版本。Code Assist 对
// 过旧的客户端版本不开放新模型，官方桌面端发版后按需抬这一个常量。
const ClientVersion = "2.17.0"

// UserAgent 是设备访问 Code Assist 时的客户端标识。
const UserAgent = "antigravity/hub/" + ClientVersion + " darwin/arm64"

const (
	dialTimeout    = 10 * time.Second
	requestTimeout = 30 * time.Second
	bodyLimit      = 1 << 20
)

// ErrPending 表示 Google 正在初始化这个账号的 Code Assist 项目：换码已完成、凭据留在
// 登录会话里，管理员稍后再点一次「完成连接」即可，不会重复兑换授权码。
var ErrPending = errors.New("Google 正在初始化 Antigravity 账号，请稍候几秒再点一次「完成连接」")

// ErrOAuthClientNotConfigured 表示设备尚未配齐 OAuth 客户端 ID 与密钥。
var ErrOAuthClientNotConfigured = errors.New("请先在设备上配置 Antigravity OAuth 客户端 ID 和密钥")

// Client 是本包与 Google 之间的 HTTP 出口。零值不可用，经 [NewClient] 构造；构造后
// 字段只读，可并发使用。
type Client struct {
	hc                         *http.Client
	clientID, clientSecret     string
	authorize, token, userInfo string
	prod, daily                string
	now                        func() time.Time
}

// String、GoString、LogValue 同时遮蔽值与指针里的 OAuth 客户端凭据。
func (Client) String() string         { return "antigravityauth.Client{OAuth 客户端凭据已遮蔽}" }
func (c Client) GoString() string     { return c.String() }
func (c Client) LogValue() slog.Value { return slog.StringValue(c.String()) }

// Option 调整 Client 装配。
type Option func(*Client)

// WithOAuthClient 配置用于浏览器授权、换码和续期的本地 OAuth 客户端。
func WithOAuthClient(id, secret string) Option {
	return func(c *Client) {
		c.clientID = strings.TrimSpace(id)
		c.clientSecret = strings.TrimSpace(secret)
	}
}

func (c *Client) checkOAuthClient() error {
	if c.clientID == "" || c.clientSecret == "" {
		return ErrOAuthClientNotConfigured
	}
	return nil
}

// WithEgress 接入出站策略（agent_auth 分类）：登录、换码、续期、账号初始化按设备级
// 出口选路。nil 恒直连。
func WithEgress(r egress.Router) Option {
	return func(c *Client) { c.hc = newHTTPClient(r) }
}

// WithEndpoints 把全部 Google 端点指向一个测试桩（只给离线测试用）。
func WithEndpoints(base string) Option {
	return func(c *Client) {
		base = strings.TrimRight(base, "/")
		c.authorize, c.token, c.userInfo = base+"/o/oauth2/v2/auth", base+"/token", base+"/oauth2/v2/userinfo"
		c.prod, c.daily = base, base
	}
}

// WithClock 替换时钟（测试用）。
func WithClock(now func() time.Time) Option {
	return func(c *Client) { c.now = now }
}

// NewClient 构造客户端。
func NewClient(opts ...Option) *Client {
	c := &Client{
		hc:        newHTTPClient(nil),
		authorize: AuthorizeURL, token: TokenURL, userInfo: UserInfoURL,
		prod: ProdBase, daily: DailyBase,
		now: time.Now,
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// newHTTPClient 同 codexauth：不认代理环境变量、不跟随重定向（令牌端点回 3xx 就是
// 出事了，跟过去只会把凭据发到别处）。
func newHTTPClient(router egress.Router) *http.Client {
	base := &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   dialTimeout,
		ResponseHeaderTimeout: requestTimeout,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          2,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       90 * time.Second,
	}
	return &http.Client{
		Timeout:       requestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport:     egress.TransportFor(router, egress.ScopeAgentAuth, base),
	}
}

// Now 满足 agentauth.Refresher。
func (c *Client) Now() time.Time { return c.now() }

// GenerateBase 是生成请求的 Code Assist 根地址（官方客户端走 daily）。
func (c *Client) GenerateBase() string { return c.daily }

// QuotaBase 是额度与模型清单查询的 Code Assist 根地址。
func (c *Client) QuotaBase() string { return c.prod }

// upstreamError 是非 OAuth 端点的失败：只记阶段与状态码，不留响应体或 URL 错误
// （都可能带凭据物料）。
type upstreamError struct {
	phase  string
	status int
}

func (e *upstreamError) Error() string {
	if e.status == 0 {
		return e.phase + "失败：无法连接 Google，请检查设备出网"
	}
	return fmt.Sprintf("%s失败：Google 返回 HTTP %d", e.phase, e.status)
}

// do 发一次请求并把 2xx 体解码进 out。oauth=true 时非 2xx 翻成 agentauth.OAuthError，
// 以便 invalid_grant 之类的确定性拒绝把账号锁进 auth_expired。
func (c *Client) do(req *http.Request, phase string, out any, oauth bool) error {
	resp, err := c.hc.Do(req)
	if err != nil {
		return &upstreamError{phase: phase}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, bodyLimit+1))
	if err != nil || len(b) > bodyLimit {
		return fmt.Errorf("%s失败：Google 响应无法读取", phase)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if oauth {
			return &agentauth.OAuthError{Phase: phase, Origin: "Google", Status: resp.StatusCode, Code: agentauth.ErrorCode(b)}
		}
		return &upstreamError{phase: phase, status: resp.StatusCode}
	}
	if json.Unmarshal(b, out) != nil {
		return fmt.Errorf("%s失败：Google 响应格式不正确", phase)
	}
	return nil
}

// codeAssist 调一次 Code Assist 的 v1internal 动作（账号初始化用）。
func (c *Client) codeAssist(ctx context.Context, base, token, action string, body any, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return errors.New("构造 Antigravity 账号请求失败")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1internal:"+action, strings.NewReader(string(b)))
	if err != nil {
		return errors.New("构造 Antigravity 账号请求失败")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	return c.do(req, "读取 Antigravity 账号", out, false)
}
