package admin

// Antigravity 订阅的连接（docs/firmware/dev-tools.md#接入方式）：与 codex 同一条「生成授权
// 链接 → 管理员在浏览器授权 → 粘回 localhost 回调地址」的路，区别只在换码之后还要读
// Google 账号身份并初始化 Code Assist 项目。初始化可能要 Google 花几秒：那时回 409
// agent_login_pending、会话与已换到的凭据都留着，管理员再点一次即可（设备不轮询）。

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/agentauth"
	"github.com/llm-net/llm-gate/firmware/internal/antigravityauth"
	"github.com/llm-net/llm-gate/firmware/internal/store"
)

// SetAntigravityEndpoints 把 Google 授权与 Code Assist 端点指向测试桩（只给离线测试）。
// 调用会丢掉在飞的登录会话与已构造的客户端。
func (s *Server) SetAntigravityEndpoints(base string) {
	s.agents.mu.Lock()
	defer s.agents.mu.Unlock()
	s.agents.antigravityBase, s.agents.antigravityClient, s.agents.antigravityLogin = base, nil, nil
}

func (a *agentLoginState) antigravityOAuthClient() *antigravityauth.Client {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.antigravityClient == nil {
		opts := []antigravityauth.Option{
			antigravityauth.WithEgress(a.egress),
			antigravityauth.WithOAuthClient(a.antigravityOAuth.ClientID, a.antigravityOAuth.ClientSecret),
		}
		if a.antigravityBase != "" {
			opts = append(opts, antigravityauth.WithEndpoints(a.antigravityBase))
		}
		a.antigravityClient = antigravityauth.NewClient(opts...)
	}
	return a.antigravityClient
}

// 单件 + 到点自毁，与 codex 那组同一纪律（会话里是密钥物料）。
func (a *agentLoginState) startAntigravityLogin(login *antigravityauth.Login) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.antigravityLogin = login
	time.AfterFunc(antigravityauth.LoginTTL, func() { a.finishAntigravityLogin(login) })
}

func (a *agentLoginState) currentAntigravityLogin() *antigravityauth.Login {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.antigravityLogin
}

func (a *agentLoginState) finishAntigravityLogin(login *antigravityauth.Login) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.antigravityLogin == login {
		a.antigravityLogin = nil
	}
}

// startAntigravityLogin 生成授权链接（纯本地动作，出网发生在管理员的浏览器里）。
func (s *Server) startAntigravityLogin(w http.ResponseWriter, r *http.Request) {
	login, err := s.agents.antigravityOAuthClient().NewLogin()
	if errors.Is(err, antigravityauth.ErrOAuthClientNotConfigured) {
		writeError(w, http.StatusServiceUnavailable, "antigravity_oauth_not_configured", err.Error())
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	s.agents.startAntigravityLogin(login)
	writeJSON(w, http.StatusOK, agentLoginStartResponse{
		Provider:     store.AgentProviderAntigravity,
		AuthorizeURL: login.AuthorizeURL,
		ExpiresIn:    int(antigravityauth.LoginTTL.Seconds()),
		RedirectURI:  antigravityauth.RedirectURI,
	})
}

// finishAntigravityLogin 换码、读身份、初始化项目、封存落库。失败不消费会话（改一处再
// 粘、或稍后再点即可）；只有 Google 明确拒绝这次授权时才清掉会话、要求重新发起。
func (s *Server) finishAntigravityLogin(w http.ResponseWriter, r *http.Request, callback, label string, rowID int64) {
	login := s.agents.currentAntigravityLogin()
	if login == nil {
		writeError(w, http.StatusConflict, "agent_login_not_started",
			"尚未发起连接，或设备重启过。请先点「开始连接」拿到授权链接。")
		return
	}
	if login.Expired(time.Now()) {
		s.agents.finishAntigravityLogin(login)
		writeError(w, http.StatusConflict, "agent_login_expired",
			fmt.Sprintf("连接会话已超过 %d 分钟，请重新发起连接。", int(antigravityauth.LoginTTL.Minutes())))
		return
	}
	auth, err := s.agents.antigravityOAuthClient().ExchangeAuthCode(r.Context(), login, callback)
	switch {
	case err == nil:
	case errors.Is(err, antigravityauth.ErrPending):
		writeError(w, http.StatusConflict, "agent_login_pending", err.Error())
		return
	case agentauth.Deterministic(err):
		s.agents.finishAntigravityLogin(login)
		s.log.Warn("Antigravity 授权被 Google 拒绝", "request_id", infoFrom(r.Context()).id, "err", err.Error())
		writeError(w, http.StatusBadRequest, "agent_login_rejected",
			err.Error()+"。授权码只能用一次、有效期也很短，请重新发起连接。")
		return
	default:
		s.log.Warn("Antigravity 连接未完成", "request_id", infoFrom(r.Context()).id, "err", err.Error())
		writeError(w, http.StatusBadRequest, "agent_login_failed", err.Error())
		return
	}
	s.agents.finishAntigravityLogin(login)
	blob, err := auth.JSON()
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	s.connectAgentAccount(w, r, rowID, store.AgentProviderAntigravity, auth.Email(), blob, label, "", "login")
}
