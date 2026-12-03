package admin_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/llm-net/llm-gate/firmware/internal/antigravityauth"
	"github.com/llm-net/llm-gate/firmware/internal/config"
	"github.com/llm-net/llm-gate/firmware/internal/store"
)

// agGoogle 扮演 Google 令牌端点、userinfo 与 Code Assist 账号初始化（假凭据）。
type agGoogle struct {
	mu        sync.Mutex
	exchanges int
	onboarded bool
}

func newAgGoogle(t *testing.T) (*agGoogle, string) {
	t.Helper()
	g := &agGoogle{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			g.exchanges++
			fmt.Fprint(w, `{"access_token":"ag-acc","refresh_token":"ag-ref","token_type":"Bearer","expires_in":3600}`)
		case "/oauth2/v2/userinfo":
			fmt.Fprint(w, `{"id":"g-1","email":"admin@example.invalid","verified_email":true}`)
		case "/v1internal:loadCodeAssist":
			fmt.Fprint(w, `{"allowedTiers":[{"id":"free-tier","isDefault":true}]}`)
		case "/v1internal:onboardUser":
			if !g.onboarded {
				fmt.Fprint(w, `{"done":false}`)
				return
			}
			fmt.Fprint(w, `{"done":true,"response":{"cloudaicompanionProject":"proj-ag"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return g, srv.URL
}

func TestAntigravityLoginWithoutOAuthClient(t *testing.T) {
	e := newEnv(t)
	resp := e.do("POST", "/admin/v1/agent-accounts/login/start", e.rootSession(), `{"provider":"antigravity"}`)
	wantStatus(t, resp, http.StatusServiceUnavailable)
	if code := errCode(t, resp); code != "antigravity_oauth_not_configured" {
		t.Fatalf("code=%q", code)
	}
}

func TestAntigravityLoginFlow(t *testing.T) {
	e := newEnvOpt(t, envOpt{antigravityOAuth: config.AntigravityOAuth{ClientID: "test-client-id", ClientSecret: "test-client-secret"}})
	cookie := e.rootSession()
	g, base := newAgGoogle(t)
	e.srv.SetAntigravityEndpoints(base)

	resp := e.do("POST", "/admin/v1/agent-accounts/login/start", cookie, `{"provider":"antigravity"}`)
	wantStatus(t, resp, http.StatusOK)
	var start struct {
		Provider     string `json:"provider"`
		AuthorizeURL string `json:"authorize_url"`
		RedirectURI  string `json:"redirect_uri"`
	}
	decodeInto(t, resp, &start)
	if start.Provider != "antigravity" || start.RedirectURI != antigravityauth.RedirectURI {
		t.Fatalf("start=%+v", start)
	}
	u, _ := url.Parse(start.AuthorizeURL)
	if u.Query().Get("client_id") != "test-client-id" || u.Query().Has("client_secret") {
		t.Fatal("授权链接应使用配置的客户端 ID")
	}
	callback := antigravityauth.RedirectURI + "?state=" + url.QueryEscape(u.Query().Get("state")) + "&code=c1"
	body := `{"provider":"antigravity","callback_url":` + jsonQuote(callback) + `,"label":"谷歌"}`

	// 初始化未完成：409 pending，会话保留，授权码只兑换一次。
	resp = e.do("POST", "/admin/v1/agent-accounts/login/callback", cookie, body)
	wantStatus(t, resp, http.StatusConflict)
	if code := errCode(t, resp); code != "agent_login_pending" {
		t.Fatalf("code=%q", code)
	}
	g.mu.Lock()
	g.onboarded = true
	g.mu.Unlock()
	resp = e.do("POST", "/admin/v1/agent-accounts/login/callback", cookie, body)
	wantStatus(t, resp, http.StatusOK)
	var out struct {
		Account agentDTO `json:"account"`
	}
	decodeInto(t, resp, &out)
	if out.Account.Provider != "antigravity" || out.Account.AccountID != "admin@example.invalid" ||
		out.Account.Label != "谷歌" || out.Account.DefaultModel != "" || out.Account.Status != store.AgentStatusActive {
		t.Fatalf("account=%+v", out.Account)
	}
	if g.exchanges != 1 {
		t.Fatalf("exchanges=%d", g.exchanges)
	}
	_, blob, err := e.st.GetAgentCredential(context.Background(), out.Account.ID)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := antigravityauth.ParseAuthJSON(blob)
	if err != nil || auth.ProjectID() != "proj-ag" || auth.AccessToken() != "ag-acc" {
		t.Fatalf("sealed auth=%v err=%v", auth, err)
	}
	// 响应里没有令牌。
	raw := e.do("GET", "/admin/v1/agent-accounts", cookie, "")
	if b := readAll(t, raw); strings.Contains(b, "ag-acc") || strings.Contains(b, "ag-ref") || strings.Contains(b, "proj-ag") {
		t.Fatalf("account list leaks credential material: %s", b)
	}

	// 不设默认模型，不接受粘贴凭据。
	resp = e.do("PATCH", fmt.Sprintf("/admin/v1/agent-accounts/%d", out.Account.ID), cookie, `{"default_model":"gemini-3.8-flash-high"}`)
	wantStatus(t, resp, http.StatusBadRequest)
	resp = e.do("POST", "/admin/v1/agent-accounts/import", cookie, `{"provider":"antigravity","auth_json":"{}"}`)
	wantStatus(t, resp, http.StatusBadRequest)
}

func TestAntigravityLoginRejectsForeignCallback(t *testing.T) {
	e := newEnvOpt(t, envOpt{antigravityOAuth: config.AntigravityOAuth{ClientID: "test-client-id", ClientSecret: "test-client-secret"}})
	cookie := e.rootSession()
	g, base := newAgGoogle(t)
	e.srv.SetAntigravityEndpoints(base)
	wantStatus(t, e.do("POST", "/admin/v1/agent-accounts/login/start", cookie, `{"provider":"antigravity"}`), http.StatusOK)
	for _, cb := range []string{
		antigravityauth.RedirectURI + "?state=forged&code=c1",
		"http://localhost:1455/auth/callback?state=x&code=c1",
	} {
		resp := e.do("POST", "/admin/v1/agent-accounts/login/callback", cookie, `{"provider":"antigravity","callback_url":`+jsonQuote(cb)+`}`)
		wantStatus(t, resp, http.StatusBadRequest)
	}
	if g.exchanges != 0 {
		t.Fatalf("foreign callbacks reached Google %d times", g.exchanges)
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
