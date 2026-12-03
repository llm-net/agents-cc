package antigravityauth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/agentauth"
)

const (
	testClientID     = "test-desktop-client"
	testClientSecret = "fake-client-secret"
)

// fakeGoogle 扮演令牌端点、userinfo 与 Code Assist。夹具全是假凭据。
type fakeGoogle struct {
	mu        sync.Mutex
	exchanges int
	onboards  int
	onboardOK bool // onboardUser 是否已完成
	project   string
	tokenCode int
	forms     []url.Values
}

func (f *fakeGoogle) serve(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			f.forms = append(f.forms, r.PostForm)
			if f.tokenCode != 0 {
				w.WriteHeader(f.tokenCode)
				fmt.Fprint(w, `{"error":"invalid_grant","error_description":"secret-detail"}`)
				return
			}
			if r.PostForm.Get("grant_type") == "authorization_code" {
				f.exchanges++
				fmt.Fprint(w, `{"access_token":"acc-1","refresh_token":"ref-1","token_type":"Bearer","expires_in":3600}`)
				return
			}
			fmt.Fprint(w, `{"access_token":"acc-2","token_type":"Bearer","expires_in":3600}`)
		case "/oauth2/v2/userinfo":
			if r.Header.Get("Authorization") != "Bearer acc-1" {
				w.WriteHeader(401)
				return
			}
			fmt.Fprint(w, `{"id":"g-42","email":"admin@example.invalid","verified_email":true}`)
		case "/v1internal:loadCodeAssist":
			if r.Header.Get("User-Agent") != UserAgent {
				t.Errorf("loadCodeAssist UA=%q", r.Header.Get("User-Agent"))
			}
			if f.project != "" {
				fmt.Fprintf(w, `{"cloudaicompanionProject":{"id":%q},"paidTier":{"id":"g1-pro-tier"},"currentTier":{"id":"free-tier"}}`, f.project)
				return
			}
			fmt.Fprint(w, `{"currentTier":{"id":"free-tier"},"allowedTiers":[{"id":"legacy-tier"},{"id":"free-tier","isDefault":true}]}`)
		case "/v1internal:onboardUser":
			f.onboards++
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["tier_id"] != "free-tier" {
				t.Errorf("onboard tier=%v", body["tier_id"])
			}
			if !f.onboardOK {
				fmt.Fprint(w, `{"done":false}`)
				return
			}
			fmt.Fprint(w, `{"done":true,"response":{"cloudaicompanionProject":{"id":"onboarded-project"}}}`)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func callbackFor(t *testing.T, login *Login, extra string) string {
	t.Helper()
	u, err := url.Parse(login.AuthorizeURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Has("client_secret") || strings.Contains(login.AuthorizeURL, testClientSecret) {
		t.Fatal("authorization URL contains client secret")
	}
	if q.Get("redirect_uri") != RedirectURI || q.Get("client_id") != testClientID || q.Get("code_challenge_method") != "S256" ||
		q.Get("access_type") != "offline" || q.Get("prompt") != "consent" || q.Get("scope") != Scopes || q.Get("code_challenge") == "" {
		t.Fatalf("authorize params=%v", q)
	}
	return RedirectURI + "?state=" + url.QueryEscape(q.Get("state")) + "&code=auth-code-1&scope=x" + extra
}

func TestLoginExchangeLoadsProject(t *testing.T) {
	g := &fakeGoogle{project: "proj-1"}
	c := NewClient(WithOAuthClient(testClientID, testClientSecret), WithEndpoints(g.serve(t).URL))
	login, err := c.NewLogin()
	if err != nil {
		t.Fatal(err)
	}
	auth, err := c.ExchangeAuthCode(context.Background(), login, "  "+callbackFor(t, login, "")+"  ")
	if err != nil {
		t.Fatal(err)
	}
	if auth.AccessToken() != "acc-1" || auth.ProjectID() != "proj-1" || auth.Email() != "admin@example.invalid" ||
		auth.UserID() != "g-42" || auth.Tier() != "g1-pro-tier" {
		t.Fatalf("auth=%+v", auth.data)
	}
	form := g.forms[0]
	if form.Get("code") != "auth-code-1" || form.Get("redirect_uri") != RedirectURI || form.Get("code_verifier") == "" ||
		form.Get("client_secret") != testClientSecret || form.Get("client_id") != testClientID {
		t.Fatal("exchange sent unexpected OAuth parameters")
	}
	blob, _ := auth.JSON()
	back, err := ParseAuthJSON(blob)
	if err != nil || back.ProjectID() != "proj-1" || back.AccessToken() != "acc-1" {
		t.Fatalf("round trip: %v %v", back, err)
	}
}

func TestLoginRejectsWrongCallback(t *testing.T) {
	g := &fakeGoogle{project: "p"}
	c := NewClient(WithOAuthClient(testClientID, testClientSecret), WithEndpoints(g.serve(t).URL))
	login, _ := c.NewLogin()
	good := callbackFor(t, login, "")
	for name, cb := range map[string]string{
		"wrong state": strings.Replace(good, "state=", "state=x", 1),
		"wrong host":  strings.Replace(good, "localhost:51121", "localhost:1455", 1),
		"wrong path":  strings.Replace(good, "/oauth-callback", "/callback", 1),
		"no code":     strings.Replace(good, "code=auth-code-1", "", 1),
		"error":       good + "&error=access_denied",
		"empty":       "",
	} {
		if _, err := c.ExchangeAuthCode(context.Background(), login, cb); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if g.exchanges != 0 {
		t.Fatalf("bad callbacks reached the token endpoint %d times", g.exchanges)
	}
	// 没有 scheme 的人手写法照样认。
	if _, err := c.ExchangeAuthCode(context.Background(), login, strings.TrimPrefix(good, "http://")); err != nil {
		t.Fatal(err)
	}
}

func TestOAuthClientConfigurationRequired(t *testing.T) {
	g := &fakeGoogle{}
	server := g.serve(t)
	configured := NewClient(WithOAuthClient(testClientID, testClientSecret))
	login, err := configured.NewLogin()
	if err != nil {
		t.Fatal(err)
	}
	callback := callbackFor(t, login, "")
	cur := &Auth{data: credential{Refresh: "test-refresh"}}
	for _, credentials := range [][2]string{{}, {testClientID, " "}, {"", testClientSecret}} {
		c := NewClient(WithEndpoints(server.URL), WithOAuthClient(credentials[0], credentials[1]))
		if session, err := c.NewLogin(); err != ErrOAuthClientNotConfigured || session != nil {
			t.Fatal("login must stop before generating an authorization URL")
		}
		if _, err := c.ExchangeAuthCode(context.Background(), login, callback); err != ErrOAuthClientNotConfigured {
			t.Fatal("exchange must report missing local OAuth configuration")
		}
		if _, _, err := c.RefreshHandle(context.Background(), cur); err != ErrOAuthClientNotConfigured {
			t.Fatal("refresh must report missing local OAuth configuration")
		}
	}
	if len(g.forms) != 0 {
		t.Fatal("missing credentials sent to token endpoint")
	}
}

func TestLoginPendingOnboardKeepsExchangedCredential(t *testing.T) {
	g := &fakeGoogle{}
	c := NewClient(WithOAuthClient(testClientID, testClientSecret), WithEndpoints(g.serve(t).URL))
	login, _ := c.NewLogin()
	cb := callbackFor(t, login, "")
	if _, err := c.ExchangeAuthCode(context.Background(), login, cb); err != ErrPending {
		t.Fatalf("err=%v, want ErrPending", err)
	}
	g.mu.Lock()
	g.onboardOK = true
	g.mu.Unlock()
	auth, err := c.ExchangeAuthCode(context.Background(), login, cb)
	if err != nil {
		t.Fatal(err)
	}
	if auth.ProjectID() != "onboarded-project" || auth.Tier() != "free-tier" {
		t.Fatalf("auth=%+v", auth.data)
	}
	if g.exchanges != 1 || g.onboards != 2 {
		t.Fatalf("exchanges=%d onboards=%d; the code must be redeemed once", g.exchanges, g.onboards)
	}
}

func TestLoginExpires(t *testing.T) {
	now := time.Now()
	c := NewClient(WithOAuthClient(testClientID, testClientSecret), WithEndpoints("http://127.0.0.1:1"), WithClock(func() time.Time { return now }))
	login, _ := c.NewLogin()
	now = now.Add(LoginTTL + time.Second)
	if _, err := c.ExchangeAuthCode(context.Background(), login, callbackFor(t, login, "")); err == nil {
		t.Fatal("expired login accepted")
	}
}

func TestRefreshKeepsRefreshTokenAndClassifiesRejection(t *testing.T) {
	g := &fakeGoogle{project: "p"}
	c := NewClient(WithOAuthClient(testClientID, testClientSecret), WithEndpoints(g.serve(t).URL))
	cur := &Auth{data: credential{Access: "acc-1", Refresh: "ref-1", ExpiresAt: time.Now(), UserID: "u", ProjectID: "p"}}
	next, ttl, err := c.RefreshHandle(context.Background(), cur)
	if err != nil {
		t.Fatal(err)
	}
	form := g.forms[0]
	if form.Get("client_id") != testClientID || form.Get("client_secret") != testClientSecret {
		t.Fatal("refresh sent unexpected OAuth client credentials")
	}
	n := next.(*Auth)
	if n.AccessToken() != "acc-2" || n.data.Refresh != "ref-1" || n.ProjectID() != "p" || ttl <= 0 {
		t.Fatalf("next=%+v ttl=%v", n.data, ttl)
	}
	g.tokenCode = http.StatusBadRequest
	_, _, err = c.RefreshHandle(context.Background(), cur)
	if !agentauth.Deterministic(err) {
		t.Fatalf("invalid_grant must be deterministic: %v", err)
	}
	if strings.Contains(err.Error(), "secret-detail") || strings.Contains(err.Error(), "ref-1") {
		t.Fatalf("error leaks upstream body or token: %v", err)
	}
}

func TestCredentialsAreRedacted(t *testing.T) {
	a := Auth{data: credential{Access: "SECRET-ACCESS", Refresh: "SECRET-REFRESH", UserID: "u", ProjectID: "p", Email: "e@x.invalid"}}
	login := Login{AuthorizeURL: "https://example.invalid", secret: &loginSecret{state: "s", verifier: "SECRET-VERIFIER", auth: &a}}
	c := NewClient(WithOAuthClient(testClientID, testClientSecret))
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	for _, v := range []any{a, &a, login, &login, c, *c} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
			buf.WriteString(fmt.Sprintf(verb, v))
		}
		logger.Info("x", "v", v)
		b, _ := json.Marshal(v)
		buf.Write(b)
	}
	for _, secret := range []string{"SECRET-ACCESS", "SECRET-REFRESH", "SECRET-VERIFIER", testClientSecret} {
		if strings.Contains(buf.String(), secret) {
			t.Fatalf("%s leaked: %s", secret, buf.String())
		}
	}
}

func TestParseAvailableModelsUsesSelectorOnly(t *testing.T) {
	raw := `{"models":{` +
		`"gemini-3.8-flash-high":{"displayName":"Gemini 3.8 Flash (High)","quotaInfo":{"remainingFraction":0.5,"resetTime":"2026-09-26T05:00:00Z"}},` +
		`"claude-opus-4-6-thinking":{"displayName":"Claude Opus 4.6 (Thinking)","quotaInfo":{"resetTime":"2026-09-26T05:00:00Z"}},` +
		`"tab_flash":{"displayName":"Tab"},"BAD ID":{"displayName":"x"}},` +
		`"agentModelSorts":[{"groups":[{"modelIds":["gemini-3.8-flash-high","claude-opus-4-6-thinking","BAD ID","gemini-3.8-flash-high"]}]}]}`
	models, err := ParseAvailableModels([]byte(raw))
	if err != nil || len(models) != 2 {
		t.Fatalf("models=%+v err=%v", models, err)
	}
	if models[0].QuotaGroup != QuotaGroupGemini || models[0].Remaining.RatString() != "1/2" {
		t.Fatalf("gemini=%+v", models[0])
	}
	// 只给 resetTime 不给比例 = 已用尽。
	if models[1].QuotaGroup != QuotaGroupClaudeGPT || models[1].Remaining == nil || models[1].Remaining.Sign() != 0 {
		t.Fatalf("claude=%+v", models[1])
	}
	if _, err := ParseAvailableModels([]byte(`{"models":{}}`)); err != ErrNoSelector {
		t.Fatalf("missing selector err=%v", err)
	}
}

func TestSplitEffort(t *testing.T) {
	for id, want := range map[string][2]string{
		"gemini-3.8-flash-high":      {"gemini-3.8-flash", "high"},
		"gemini-3.1-pro-low":         {"gemini-3.1-pro", "low"},
		"claude-sonnet-4-6-thinking": {"claude-sonnet-4-6", "thinking"},
		"gpt-oss-120b-medium":        {"gpt-oss-120b", "medium"},
		"gemini-3.1-flash-lite":      {"gemini-3.1-flash-lite", ""},
		"claude-sonnet-4-6":          {"claude-sonnet-4-6", ""},
		"high":                       {"high", ""},
	} {
		if b, e := SplitEffort(id); b != want[0] || e != want[1] {
			t.Errorf("SplitEffort(%q) = %q, %q", id, b, e)
		}
	}
	for label, want := range map[string]string{
		"Gemini 3.8 Flash (High)": "Gemini 3.8 Flash",
		"Claude Sonnet 4.6":       "Claude Sonnet 4.6",
		"(High)":                  "(High)",
	} {
		if got := BaseLabel(label); got != want {
			t.Errorf("BaseLabel(%q) = %q", label, got)
		}
	}
}
