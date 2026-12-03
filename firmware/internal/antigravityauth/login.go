package antigravityauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/agentauth"
)

// LoginTTL 是一次登录会话的有效期：code_verifier 与换码后待初始化的凭据只活这么久。
const LoginTTL = 10 * time.Minute

// Login 是一次在飞的登录会话。含 code_verifier，换码成功后还暂存凭据（账号初始化
// 暂未完成时留给下一次「完成连接」），都是密钥物料：不落库、不进日志、不进 API 响应。
type Login struct {
	// AuthorizeURL 只含公开参数与 code_challenge，可以显示、可以复制。
	AuthorizeURL string
	CreatedAt    time.Time

	// secret 放在指针后面：值接收者的自遮蔽方法复制 Login 时不复制锁与密钥物料。
	secret *loginSecret
}

type loginSecret struct {
	mu       sync.Mutex
	state    string
	verifier string
	auth     *Auth
}

// Expired 报告会话是否已超时。
func (l *Login) Expired(now time.Time) bool { return now.Sub(l.CreatedAt) > LoginTTL }

// String 自遮蔽（§15.1）；值接收者，理由同 [Auth.String]。
func (l Login) String() string { return "antigravityauth.Login{verifier 与凭据已遮蔽}" }

// GoString 挡 %#v。
func (l Login) GoString() string { return l.String() }

// LogValue 让 slog 拿到的也是遮蔽后的值。
func (l Login) LogValue() slog.Value { return slog.StringValue(l.String()) }

// NewLogin 起一次登录会话：纯本地动作，不出网。
func (c *Client) NewLogin() (*Login, error) {
	if err := c.checkOAuthClient(); err != nil {
		return nil, err
	}
	state, err := randomURLSafe(24)
	if err != nil {
		return nil, err
	}
	verifier, err := randomURLSafe(32)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{}
	q.Set("client_id", c.clientID)
	q.Set("redirect_uri", RedirectURI)
	q.Set("response_type", "code")
	q.Set("scope", Scopes)
	q.Set("state", state)
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(sum[:]))
	q.Set("code_challenge_method", "S256")
	q.Set("access_type", "offline")
	q.Set("prompt", "consent")
	return &Login{AuthorizeURL: c.authorize + "?" + q.Encode(), CreatedAt: c.now(), secret: &loginSecret{state: state, verifier: verifier}}, nil
}

func randomURLSafe(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", errors.New("生成登录随机数失败")
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// ExchangeAuthCode 用管理员粘回来的整条回调地址换取句柄，并完成账号身份与 Code Assist
// 项目初始化。
//
// 换码只发生一次：成功后凭据暂存在会话里，之后的 userinfo / 项目初始化失败（含
// [ErrPending]）可以凭同一会话再试，不会拿同一个授权码去重复兑换。
func (c *Client) ExchangeAuthCode(ctx context.Context, login *Login, callback string) (*Auth, error) {
	if login == nil || login.secret == nil {
		return nil, errors.New("登录会话不存在或已过期，请重新发起连接")
	}
	sec := login.secret
	sec.mu.Lock()
	defer sec.mu.Unlock()
	if login.Expired(c.now()) {
		return nil, fmt.Errorf("登录会话已超过 %d 分钟，请重新发起连接", int(LoginTTL.Minutes()))
	}
	if sec.auth == nil {
		code, err := sec.codeFrom(callback)
		if err != nil {
			return nil, err
		}
		form := url.Values{}
		form.Set("grant_type", "authorization_code")
		form.Set("code", code)
		form.Set("redirect_uri", RedirectURI)
		form.Set("code_verifier", sec.verifier)
		auth, err := c.postToken(ctx, form, nil, "换取 Antigravity 凭据")
		if err != nil {
			return nil, err
		}
		sec.auth = auth
	}
	if sec.auth.data.UserID == "" || sec.auth.data.ProjectID == "" {
		next := *sec.auth
		if err := c.completeProfile(ctx, &next); err != nil {
			return nil, err
		}
		sec.auth = &next
	}
	return sec.auth, nil
}

// codeFrom 从回调地址取授权码并核对 state。收得宽（首尾空白、没有 scheme 的写法），
// 但 state 必须对上、只认本次会话发出的回调目的地。
func (l *loginSecret) codeFrom(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("请粘贴浏览器地址栏里的整条回调地址")
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	want, _ := url.Parse(RedirectURI)
	if err != nil || u.Host != want.Host || u.Path != want.Path || u.User != nil {
		return "", errors.New("这不是本次连接的回调地址：请粘贴浏览器停在 " + RedirectURI + "?… 的整条地址")
	}
	q := u.Query()
	if e := agentauth.SafeCode(q.Get("error")); e != "" {
		return "", fmt.Errorf("Google 没有完成这次授权（%s），请重新发起连接并同意授权", e)
	}
	if len(q["state"]) != 1 || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(l.state)) != 1 {
		return "", errors.New("回调地址与本次连接不匹配（state 不一致）：请粘贴刚才这次授权跳转到的地址，或重新发起连接")
	}
	if len(q["code"]) != 1 || q.Get("code") == "" {
		return "", errors.New("回调地址里没有授权码：请把浏览器地址栏里的整条 URL 粘贴进来")
	}
	return q.Get("code"), nil
}

// RefreshHandle 满足 agentauth.Refresher：用 refresh token 换一代 access token。
func (c *Client) RefreshHandle(ctx context.Context, cur agentauth.Handle) (agentauth.Handle, time.Duration, error) {
	auth, ok := cur.(*Auth)
	if !ok || auth == nil {
		return nil, 0, agentauth.ErrAuthExpired
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", auth.data.Refresh)
	next, err := c.postToken(ctx, form, auth, "刷新 Antigravity 凭据")
	if err != nil {
		return nil, 0, err
	}
	return next, next.Expiry().Sub(c.now()), nil
}

// postToken 打一次 Google 令牌端点。previous 非 nil 时沿用其身份与项目，Google 不回新
// refresh token 时保留旧值。错误只含阶段与状态码，不含表单内容（§15.1）。
func (c *Client) postToken(ctx context.Context, form url.Values, previous *Auth, phase string) (*Auth, error) {
	if err := c.checkOAuthClient(); err != nil {
		return nil, err
	}
	form.Set("client_id", c.clientID)
	form.Set("client_secret", c.clientSecret)
	req, err := newFormRequest(ctx, c.token, form)
	if err != nil {
		return nil, errors.New("构造 Google 令牌请求失败")
	}
	var tok struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Type    string `json:"token_type"`
		Expires int64  `json:"expires_in"`
	}
	if err := c.do(req, phase, &tok, true); err != nil {
		return nil, err
	}
	if !validToken(tok.Access) || !strings.EqualFold(tok.Type, "Bearer") || tok.Expires <= 0 || tok.Expires > 86400*365 {
		return nil, fmt.Errorf("%s失败：Google 返回的凭据不完整", phase)
	}
	next := &Auth{}
	if previous != nil {
		next.data = previous.data
	}
	next.data.Access = tok.Access
	if tok.Refresh != "" {
		next.data.Refresh = tok.Refresh
	}
	if !validToken(next.data.Refresh) {
		return nil, errors.New("Google 没有返回可续期的凭据（refresh_token），请重新发起连接并同意离线访问")
	}
	next.data.ExpiresAt = c.now().Add(time.Duration(tok.Expires) * time.Second)
	return next, nil
}
