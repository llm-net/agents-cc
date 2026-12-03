// antigravity_test.go：Antigravity 接入面（只转接官方 agy）——agy 1.2.11 Gemini 形请求的
// 型号还原、Code Assist 信封、令牌注入与 401 续期、响应剥信封、计量与错误形。夹具全是
// 假凭据，Google 与 Code Assist 由一个 httptest 桩扮演。
package gateway_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/antigravityauth"
	"github.com/llm-net/llm-gate/firmware/internal/config"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/usage"
)

const (
	agAccess1  = "ag-access-token-1"
	agAccess2  = "ag-access-token-2"
	agRefresh1 = "ag-refresh-token-1"
	agProject  = "fake-project-123"
)

type agCall struct {
	path   string
	header http.Header
	body   map[string]any
	form   url.Values
}

type agStub struct {
	url   string
	mu    sync.Mutex
	calls []agCall
}

func (s *agStub) paths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []string{}
	for _, c := range s.calls {
		out = append(out, c.path)
	}
	return out
}

func (s *agStub) last(path string) agCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.calls) - 1; i >= 0; i-- {
		if s.calls[i].path == path {
			return s.calls[i]
		}
	}
	return agCall{}
}

// newAgStub 扮演 Google 令牌端点与 Code Assist；reply 按路径作答。
func newAgStub(t *testing.T, reply func(w http.ResponseWriter, r *http.Request, call agCall)) *agStub {
	t.Helper()
	s := &agStub{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := agCall{path: r.URL.Path, header: r.Header.Clone()}
		if r.URL.Path == "/token" {
			_ = r.ParseForm()
			call.form = r.PostForm
		} else {
			dec := json.NewDecoder(r.Body)
			dec.UseNumber()
			_ = dec.Decode(&call.body)
		}
		s.mu.Lock()
		s.calls = append(s.calls, call)
		s.mu.Unlock()
		reply(w, r, call)
	}))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

func agAuthJSON(access string) string {
	return fmt.Sprintf(`{"access_token":%q,"refresh_token":%q,"expires_at":%q,"user_id":"g-1","email":"admin@example.invalid","project_id":%q,"tier":"g1-pro-tier"}`,
		access, agRefresh1, time.Now().Add(time.Hour).UTC().Format(time.RFC3339), agProject)
}

func newAgEnv(t *testing.T, reply func(w http.ResponseWriter, r *http.Request, call agCall)) (*routeEnv, *agStub, *fakeMeter) {
	t.Helper()
	e := newRouteEnv(t)
	stub := newAgStub(t, reply)
	e.srv.SetAntigravityEndpoints(stub.url)
	m := &fakeMeter{}
	e.srv.EnableMetering(m)
	connectAgent(t, e.st, store.NewAgentAccount{
		Provider: store.AgentProviderAntigravity, Label: "AG", AccountID: "admin@example.invalid",
		AuthJSON: agAuthJSON(agAccess1),
	})
	return e, stub, m
}

var agClientHeaders = map[string]string{
	"X-Goog-Api-Key":    testKey,
	"Content-Type":      "application/json",
	"User-Agent":        "google-genai-sdk/1.71.0 gl-go/test",
	"X-Goog-Api-Client": "google-genai-sdk/1.71.0 gl-go/test",
}

// agyRequest 是 agy 1.2.11 Gemini 模式的请求形态（实测抓包的结构，内容是假的）。
func agyRequest(budget string, maxOut string) string {
	gen := `"thinkingConfig":{"includeThoughts":true,"thinkingBudget":` + budget + `}`
	if maxOut != "" {
		gen = `"maxOutputTokens":` + maxOut + `,` + gen
	}
	return `{"contents":[{"role":"user","parts":[{"text":"写个快排"}]}],` +
		`"systemInstruction":{"role":"user","parts":[{"text":"You are a coding agent."}]},` +
		`"tools":[{"functionDeclarations":[{"name":"view_file","description":"d","parametersJsonSchema":` +
		`{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","properties":{"AbsolutePath":{"type":"string"}}}}]}],` +
		`"generationConfig":{` + gen + `}}`
}

const agSSEFrame1 = `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"好","thoughtSignature":"sig-1"}]}}],` +
	`"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":20,"candidatesTokenCount":1},"modelVersion":"gemini-3.8-flash"},"traceId":"t1"}`
const agSSEFrame2 = `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"的"}]},"finishReason":"STOP"}],` +
	`"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":20,"candidatesTokenCount":30,"thoughtsTokenCount":5},"modelVersion":"gemini-3.8-flash"},"traceId":"t1"}`

func agReply(t *testing.T) func(http.ResponseWriter, *http.Request, agCall) {
	return func(w http.ResponseWriter, r *http.Request, call agCall) {
		switch call.path {
		case "/v1internal:streamGenerateContent":
			if r.URL.Query().Get("alt") != "sse" {
				t.Errorf("stream request without alt=sse: %s", r.URL.RawQuery)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			// 带上 Content-Length：剥信封后长度变了，设备不能原样抄回。
			frames := fmt.Sprintf("data: %s\r\n\r\ndata: %s\r\n\r\n", agSSEFrame1, agSSEFrame2)
			w.Header().Set("Content-Length", fmt.Sprint(len(frames)))
			fmt.Fprint(w, frames)
		case "/v1internal:generateContent":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, agSSEFrame2)
		default:
			t.Errorf("unexpected upstream path %s", call.path)
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func TestAntigravityStreamFullPath(t *testing.T) {
	e, stub, m := newAgEnv(t, agReply(t))
	w := do(e.h, "POST", "/agents/antigravity/v1beta/models/gemini-3.8-flash:streamGenerateContent?alt=sse", agClientHeaders, agyRequest("4000", "65536"))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	up := stub.last("/v1internal:streamGenerateContent")
	if got := up.header.Get("Authorization"); got != "Bearer "+agAccess1 {
		t.Errorf("upstream Authorization=%q", got)
	}
	if got := up.header.Get("User-Agent"); got != antigravityauth.UserAgent {
		t.Errorf("upstream User-Agent=%q", got)
	}
	for _, h := range []string{"X-Goog-Api-Key", "X-Goog-Api-Client", "X-Api-Key"} {
		if up.header.Get(h) != "" {
			t.Errorf("client header %s leaked upstream", h)
		}
	}
	if up.body["project"] != agProject || up.body["model"] != "gemini-3.8-flash-medium" ||
		up.body["requestType"] != "agent" || up.body["userAgent"] != "antigravity" ||
		!strings.HasPrefix(fmt.Sprint(up.body["requestId"]), "agent-") {
		t.Fatalf("envelope=%v", up.body)
	}
	req, _ := up.body["request"].(map[string]any)
	gen, _ := req["generationConfig"].(map[string]any)
	thinking, _ := gen["thinkingConfig"].(map[string]any)
	if _, ok := thinking["thinkingBudget"]; ok || thinking["includeThoughts"] != true {
		t.Errorf("thinkingConfig=%v, want budget consumed and includeThoughts kept", thinking)
	}
	if fmt.Sprint(gen["maxOutputTokens"]) != "65536" {
		t.Errorf("Gemini maxOutputTokens must be kept: %v", gen)
	}
	decl := req["tools"].([]any)[0].(map[string]any)["functionDeclarations"].([]any)[0].(map[string]any)
	params, _ := decl["parameters"].(map[string]any)
	if _, ok := decl["parametersJsonSchema"]; ok || params == nil || params["$schema"] != nil || params["type"] != "object" {
		t.Errorf("function declaration not normalized: %v", decl)
	}
	if sid, _ := req["sessionId"].(string); !strings.HasPrefix(sid, "-") {
		t.Errorf("sessionId=%v", req["sessionId"])
	}
	if cl := w.Header().Get("Content-Length"); cl != "" {
		t.Errorf("rewritten SSE must not carry the upstream Content-Length %s", cl)
	}
	body := w.Body.String()
	if strings.Contains(body, `"response"`) || strings.Contains(body, "traceId") || !strings.Contains(body, `"thoughtSignature":"sig-1"`) {
		t.Fatalf("SSE not unwrapped verbatim: %s", body)
	}
	if strings.Count(body, "data: ") != 2 {
		t.Fatalf("SSE frames=%s", body)
	}
	s := m.only(t)
	if s.Entry != usage.EntryAntigravity || s.ModelName != "gemini-3.8-flash-medium" || s.Status != 200 {
		t.Fatalf("sample=%+v", s)
	}
	if s.Tokens != (usage.Tokens{Prompt: 100, CacheRead: 20, Completion: 35}) || s.Estimated {
		t.Fatalf("tokens=%+v estimated=%v", s.Tokens, s.Estimated)
	}
	if !strings.HasPrefix(s.UpstreamName, "Antigravity 订阅") {
		t.Errorf("upstream name=%q", s.UpstreamName)
	}
}

func TestAntigravityNonStreamAndBuiltinEncodings(t *testing.T) {
	cases := []struct{ name, budget, want string }{
		{"gemini-3.8-flash", "-1", "gemini-3.8-flash-high"},
		{"gemini-3.8-flash", "1000", "gemini-3.8-flash-low"},
		{"gemini-3.7-flash", "10000", "gemini-3.7-flash-high"},
		{"gemini-3.6-flash", "4000", "gemini-3.6-flash-medium"},
		{"gemini-3.1-pro-preview", "-1", "gemini-3.1-pro-high"},
		{"gemini-3.1-pro-preview", "1024", "gemini-3.1-pro-low"},
		{"gemini-3.1-flash-lite-preview", "-1", "gemini-3.1-flash-lite"},
	}
	e, stub, _ := newAgEnv(t, agReply(t))
	for _, c := range cases {
		w := do(e.h, "POST", "/agents/antigravity/v1beta/models/"+c.name+":generateContent", agClientHeaders, agyRequest(c.budget, ""))
		if w.Code != http.StatusOK {
			t.Fatalf("%s/%s status=%d body=%s", c.name, c.budget, w.Code, w.Body.String())
		}
		if got := stub.last("/v1internal:generateContent").body["model"]; got != c.want {
			t.Errorf("%s budget %s → %v, want %s", c.name, c.budget, got, c.want)
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out["candidates"] == nil || out["response"] != nil {
			t.Fatalf("non-stream body not unwrapped: %s", w.Body.String())
		}
	}
}

func TestAntigravityCustomModelsPassThrough(t *testing.T) {
	e, stub, _ := newAgEnv(t, agReply(t))
	w := do(e.h, "POST", "/agents/antigravity/v1beta/models/claude-sonnet-4-6:streamGenerateContent?alt=sse", agClientHeaders, agyRequest("-1", "65536"))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	up := stub.last("/v1internal:streamGenerateContent")
	gen := up.body["request"].(map[string]any)["generationConfig"].(map[string]any)
	if up.body["model"] != "claude-sonnet-4-6" {
		t.Fatalf("model=%v", up.body["model"])
	}
	if _, ok := gen["maxOutputTokens"]; ok {
		t.Errorf("Claude default maxOutputTokens 65536 must be dropped: %v", gen)
	}
	if fmt.Sprint(gen["thinkingConfig"].(map[string]any)["thinkingBudget"]) != "-1" {
		t.Errorf("custom model thinking config must pass through: %v", gen)
	}
}

func TestAntigravityRejectsUnknownBudgetAndPaths(t *testing.T) {
	e, stub, _ := newAgEnv(t, agReply(t))
	w := do(e.h, "POST", "/agents/antigravity/v1beta/models/gemini-3.8-flash:generateContent", agClientHeaders, agyRequest("2048", ""))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"status":"INVALID_ARGUMENT"`) {
		t.Fatalf("unknown budget: %d %s", w.Code, w.Body.String())
	}
	for _, path := range []string{
		"/agents/antigravity/v1beta/models/gemini-3.8-flash:countTokens",
		"/agents/antigravity/v1internal:generateContent",
		"/agents/antigravity/v1/chat/completions",
	} {
		w := do(e.h, "POST", path, agClientHeaders, `{}`)
		if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), `"status":"NOT_FOUND"`) {
			t.Errorf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	w = do(e.h, "POST", "/agents/antigravity/v1beta/models/gemini-3.8-flash:streamGenerateContent", agClientHeaders, agyRequest("-1", ""))
	if w.Code != http.StatusBadRequest {
		t.Errorf("stream without alt=sse: %d", w.Code)
	}
	if n := len(stub.paths()); n != 0 {
		t.Fatalf("rejected requests reached upstream: %v", stub.paths())
	}
}

func TestAntigravityRequiresPinnedSubscription(t *testing.T) {
	e := newRouteEnv(t)
	w := do(e.h, "POST", "/agents/antigravity/v1beta/models/gemini-3.8-flash:generateContent", agClientHeaders, agyRequest("-1", ""))
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"status":"PERMISSION_DENIED"`) {
		t.Fatalf("unpinned key: %d %s", w.Code, w.Body.String())
	}
	h := map[string]string{"X-Goog-Api-Key": "sk_wrong"}
	if w := do(e.h, "GET", "/agents/antigravity/v1/models", h, ""); w.Code != http.StatusUnauthorized ||
		!strings.Contains(w.Body.String(), `"status":"UNAUTHENTICATED"`) {
		t.Fatalf("bad key: %d %s", w.Code, w.Body.String())
	}
}

func TestAntigravityRefreshesOn401(t *testing.T) {
	var mu sync.Mutex
	generates := 0
	e, stub, _ := newAgEnv(t, func(w http.ResponseWriter, r *http.Request, call agCall) {
		switch call.path {
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"access_token":%q,"token_type":"Bearer","expires_in":3600}`, agAccess2)
		case "/v1internal:generateContent":
			mu.Lock()
			generates++
			n := generates
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(w, `{"error":{"code":401,"message":"expired","status":"UNAUTHENTICATED"}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, agSSEFrame2)
		}
	})
	e.cfg.AntigravityOAuth = config.AntigravityOAuth{ClientID: "test-client-id", ClientSecret: "test-client-secret"}
	w := do(e.h, "POST", "/agents/antigravity/v1beta/models/gemini-3.8-flash:generateContent", agClientHeaders, agyRequest("-1", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	tok := stub.last("/token")
	if tok.form.Get("grant_type") != "refresh_token" || tok.form.Get("refresh_token") != agRefresh1 ||
		tok.form.Get("client_id") != e.cfg.AntigravityOAuth.ClientID || tok.form.Get("client_secret") != e.cfg.AntigravityOAuth.ClientSecret {
		t.Fatalf("refresh form=%v", redactForm(tok.form))
	}
	if got := stub.last("/v1internal:generateContent").header.Get("Authorization"); got != "Bearer "+agAccess2 {
		t.Fatalf("retry Authorization=%q", got)
	}
	// 新一代凭据落库，refresh token 沿用旧值（Google 没回新的）。
	_, blob, err := e.st.GetAgentCredential(t.Context(), mustAgAccount(t, e.st).ID)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := antigravityauth.ParseAuthJSON(blob)
	if err != nil || auth.AccessToken() != agAccess2 || auth.ProjectID() != agProject {
		t.Fatalf("persisted auth=%v err=%v", auth, err)
	}
}

func redactForm(v url.Values) url.Values {
	out := url.Values{}
	for k := range v {
		out.Set(k, "<set>")
	}
	return out
}

func mustAgAccount(t *testing.T, st *store.Store) store.AgentAccount {
	t.Helper()
	accts, err := st.ListAgentAccounts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range accts {
		if a.Provider == store.AgentProviderAntigravity {
			return a
		}
	}
	t.Fatal("no antigravity account")
	return store.AgentAccount{}
}

const agModelsBody = `{"models":{` +
	`"gemini-3.8-flash-high":{"displayName":"Gemini 3.8 Flash (High)","quotaInfo":{"remainingFraction":0.75,"resetTime":"2026-09-26T05:00:00Z"}},` +
	`"claude-sonnet-4-6":{"displayName":"Claude Sonnet 4.6 (Thinking)","quotaInfo":{"remainingFraction":1,"resetTime":"2026-09-26T06:00:00Z"}},` +
	`"tab_flash_lite_preview":{"displayName":"Tab"},` +
	`"gpt-oss-120b-medium":{"displayName":"GPT-OSS 120B (Medium)"}},` +
	`"agentModelSorts":[{"groups":[{"modelIds":["gemini-3.8-flash-high","claude-sonnet-4-6","missing-model"]},{"modelIds":["gpt-oss-120b-medium"]}]}]}`

func TestAntigravityModelDiscovery(t *testing.T) {
	e, stub, m := newAgEnv(t, func(w http.ResponseWriter, r *http.Request, call agCall) {
		if call.path != "/v1internal:fetchAvailableModels" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, agModelsBody)
	})
	w := do(e.h, "GET", "/agents/antigravity/v1/models", map[string]string{"Authorization": "Bearer " + testKey}, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if got := stub.last("/v1internal:fetchAvailableModels").body["project"]; got != agProject {
		t.Errorf("fetchAvailableModels project=%v", got)
	}
	var out struct {
		Data []struct {
			ID         string `json:"id"`
			Display    string `json:"display_name"`
			CLIBuiltin bool   `json:"cli_builtin"`
			QuotaGroup string `json:"quota_group"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	got := fmt.Sprintf("%+v", out.Data)
	want := "[{ID:gemini-3.8-flash-high Display:Gemini 3.8 Flash (High) CLIBuiltin:true QuotaGroup:gemini} " +
		"{ID:claude-sonnet-4-6 Display:Claude Sonnet 4.6 (Thinking) CLIBuiltin:false QuotaGroup:claude_gpt} " +
		"{ID:gpt-oss-120b-medium Display:GPT-OSS 120B (Medium) CLIBuiltin:false QuotaGroup:claude_gpt}]"
	if got != want {
		t.Fatalf("models=%s\nwant  =%s", got, want)
	}
	if len(m.samples) != 0 {
		t.Fatalf("model discovery must not be metered: %+v", m.samples)
	}
}
