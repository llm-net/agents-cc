package gateway_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/apidebug"
	"github.com/llm-net/llm-gate/firmware/internal/config"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/usage"
)

type debugAccess struct {
	keyID  int64
	models []apidebug.Model
}

func (d *debugAccess) KeyAccessSnapshot(*http.Request, int64) (any, error) { return nil, nil }
func (d *debugAccess) APIDebugModels(_ context.Context, keyID int64) ([]apidebug.Model, error) {
	d.keyID = keyID
	if d.models != nil {
		return d.models, nil
	}
	return []apidebug.Model{{Name: "debug-model", Protocols: []string{"openai_chat"}, FileTypes: map[string][]string{"openai_chat": {"image/png"}}}}, nil
}

func TestAPIDebugSubscriptions(t *testing.T) {
	for _, provider := range []string{"codex", "grok"} {
		for _, admin := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/admin=%t", provider, admin), func(t *testing.T) {
				var e *routeEnv
				var backend *stubUpstream
				var accountID int64
				model := codexModel
				if provider == "codex" {
					env := newAgentEnv(t, sseReply(codexStreamBody))
					e, backend, accountID = env.routeEnv, env.backend, env.acctID
				} else {
					env := newGrokEnv(t, jsonReply(200, grokNonStreamBody), issuerNever(t))
					e, backend, accountID, model = env.routeEnv, env.backend, env.acctID, grokModel
				}
				e.srv.SetAgentModels(&fakeAgentModels{owners: map[string]string{model: provider}})
				e.srv.SetKeyAccess(&debugAccess{models: []apidebug.Model{{Name: model, Provider: provider, Protocols: []string{"openai_responses"}}}})
				keyID := testKeyDevToolConfig(t, e.st).KeyID
				// API-model scope is independent of an explicitly assigned subscription.
				if _, _, err := e.st.ReplaceKeyAPIModelConfig(t.Context(), store.KeyAPIModelConfig{KeyID: keyID, Restricted: true}); err != nil {
					t.Fatal(err)
				}
				meter := &fakeMeter{}
				e.srv.EnableMetering(meter)
				body := fmt.Sprintf(`{"model":%q,"provider":%q,"protocol":"openai_responses","prompt":"private-subscription-debug"}`, model, provider)
				send := func() *httptest.ResponseRecorder {
					if !admin {
						return do(e.h, "POST", "/gate-helper/v1/api-debug", chatAuth, body)
					}
					r := httptest.NewRequest("POST", "/admin/v1/api-debug/1", strings.NewReader(body))
					r.Header.Set("Cookie", "fake-debug-session")
					r.Header.Set("X-LlmGate-CSRF", "1")
					w := httptest.NewRecorder()
					e.srv.DebugAPI(w, r, keyID)
					return w
				}
				w := send()
				if w.Code != 200 || backend.count() != 1 {
					t.Fatalf("subscription routing: %d %s calls=%d", w.Code, w.Body.String(), backend.count())
				}
				if provider == "codex" && !strings.Contains(w.Header().Get("Content-Type"), "text/event-stream") {
					t.Fatal("Codex stream lost")
				}
				var payload map[string]any
				if err := json.Unmarshal([]byte(backend.sentBody(0)), &payload); err != nil {
					t.Fatal(err)
				}
				if payload["model"] != model || payload["store"] != false || payload["stream"] != (provider == "codex") || len(payload["input"].([]any)) != 1 {
					t.Fatal("incorrect subscription request")
				}
				if sample := meter.only(t); sample.KeyID != keyID || sample.Entry != usage.EntryResponsesAgents {
					t.Fatalf("wrong billing identity or entry: %+v", sample)
				}
				if backend.sentHeaderValue(0, "Cookie") != "" || backend.sentHeaderValue(0, "X-LlmGate-CSRF") != "" || backend.sentAuth(0) == "Bearer "+testKey {
					t.Fatal("client credentials leaked upstream")
				}
				for _, secret := range []string{"private-subscription-debug", "fake-debug-session", testKey, codexAccess1, grokAccess1} {
					if strings.Contains(e.logBuf.String(), secret) {
						t.Fatal("subscription debug content or credentials logged")
					}
				}
				e.srv.EnableMetering(&fakeMeter{deny: &usage.Decision{Allowed: false}})
				if w := send(); w.Code != 429 || backend.count() != 1 {
					t.Fatalf("subscription admission bypass: %d calls=%d", w.Code, backend.count())
				}
				if err := e.st.SetAgentStatus(t.Context(), accountID, store.AgentStatusDisabled); err != nil {
					t.Fatal(err)
				}
				if w := send(); w.Code != 409 {
					t.Fatalf("disabled subscription accepted: %d", w.Code)
				}
				pinSubscription(t, e.st, provider, 0)
				if w := send(); w.Code != 403 || backend.count() != 1 {
					t.Fatalf("revoked subscription accepted: %d calls=%d", w.Code, backend.count())
				}
			})
		}
	}
}

func TestAPIDebugCodexCatalogCollision(t *testing.T) {
	e := newAgentEnv(t, sseReply(codexStreamBody))
	e.srv.SetKeyAccess(&debugAccess{models: []apidebug.Model{{Name: codexModel, Provider: "codex", Protocols: []string{"openai_responses"}}}})
	upstream := newStub(t, jsonReply(200, codexNonStreamBody))
	up := dbUpstream(t, e.st, "catalog", config.UpstreamDeepseek, "sk-fake-catalog", upstream.url)
	model := dbModel(t, e.st, codexModel)
	dbSource(t, e.st, model, up, "deepseek-v4-flash", 100)
	selectDevToolModels(t, e.st, model)
	body := fmt.Sprintf(`{"model":%q,"provider":"codex","protocol":"openai_responses","prompt":"test"}`, codexModel)
	w := do(e.h, "POST", "/gate-helper/v1/api-debug", chatAuth, body)
	if w.Code != 404 || upstream.count() != 0 || e.backend.count() != 0 {
		t.Fatalf("subscription silently redirected: status=%d catalog=%d subscription=%d", w.Code, upstream.count(), e.backend.count())
	}
}

const debugBody = `{"model":"debug-model","protocol":"openai_chat","prompt":"private-debug-prompt","max_tokens":123,"files":[{"name":"private-image.png","type":"image/png","data":"cHJpdmF0ZS1pbWFnZS1ieXRlcw=="}]}`

func TestAPIDebugRoutingAuthAndMetering(t *testing.T) {
	for _, admin := range []bool{false, true} {
		name := "holder"
		if admin {
			name = "admin"
		}
		t.Run(name, func(t *testing.T) {
			e := newRouteEnv(t)
			stub := newStub(t, jsonReply(200, `{"choices":[{"message":{"content":"private-debug-response"}}],"usage":{"prompt_tokens":7,"completion_tokens":3}}`))
			up := dbUpstream(t, e.st, "debug-up", config.UpstreamMock, "sk-fake-debug-upstream", stub.url)
			model := dbModel(t, e.st, "debug-model")
			dbSource(t, e.st, model, up, "upstream-model", 100)
			keys, _ := e.st.ListAPIKeys(t.Context())
			keyID := keys[0].ID
			access := &debugAccess{}
			e.srv.SetKeyAccess(access)
			meter := &fakeMeter{}
			e.srv.EnableMetering(meter)
			send := func(body string) *httptest.ResponseRecorder {
				if !admin {
					return do(e.h, "POST", "/gate-helper/v1/api-debug", chatAuth, body)
				}
				req := httptest.NewRequest("POST", "/admin/v1/api-debug/1", strings.NewReader(body))
				req.Header.Set("Cookie", "fake-session-sensitive")
				req.Header.Set("X-LlmGate-CSRF", "1")
				w := httptest.NewRecorder()
				e.srv.DebugAPI(w, req, keyID)
				return w
			}
			w := send(debugBody)
			if w.Code != 200 {
				t.Fatalf("status=%d %s", w.Code, w.Body.String())
			}
			if access.keyID != keyID || stub.count() != 1 {
				t.Fatal("wrong key or duplicate call")
			}
			sample := meter.only(t)
			if sample.KeyID != keyID || sample.Entry != usage.EntryChat {
				t.Fatalf("wrong billing identity: %+v", sample)
			}
			var payload map[string]any
			json.Unmarshal([]byte(stub.sentBody(0)), &payload)
			if payload["model"] != "upstream-model" || len(payload["messages"].([]any)) != 1 {
				t.Fatal("not routed single turn")
			}
			if stub.headers[0].Get("Cookie") != "" || stub.headers[0].Get("X-LlmGate-CSRF") != "" {
				t.Fatal("admin headers escaped")
			}
			for _, secret := range []string{"private-debug-prompt", "private-debug-response", "private-image.png", "cHJpdmF0ZS1pbWFnZS1ieXRlcw==", "sk-fake-debug-upstream", "fake-session-sensitive", testKey} {
				if strings.Contains(e.logBuf.String(), secret) {
					t.Fatalf("sensitive content logged: %q", secret)
				}
			}
			for _, body := range []string{strings.TrimSuffix(debugBody, "}") + `,"key_id":999}`, strings.TrimSuffix(debugBody, "}") + `,"messages":[]}`, debugBody + `{}`} {
				if got := send(body); got.Code != 400 {
					t.Fatalf("accepted identity/history/trailing JSON: %d", got.Code)
				}
			}
			if stub.count() != 1 {
				t.Fatal("invalid input reached upstream")
			}
			if _, _, err := e.st.ReplaceKeyAPIModelConfig(t.Context(), store.KeyAPIModelConfig{KeyID: keyID, Restricted: true}); err != nil {
				t.Fatal(err)
			}
			if got := send(debugBody); got.Code != 404 {
				t.Fatalf("scope bypass: %d %s", got.Code, got.Body.String())
			}
			if stub.count() != 1 {
				t.Fatal("restricted request reached upstream")
			}
			if err := e.st.SetAPIKeyDisabled(t.Context(), keyID, true); err != nil {
				t.Fatal(err)
			}
			if got := send(debugBody); got.Code != 401 {
				t.Fatalf("disabled key accepted: %d", got.Code)
			}
		})
	}
}

func TestAPIDebugAuthAndAdmission(t *testing.T) {
	e := newRouteEnv(t)
	e.srv.SetKeyAccess(&debugAccess{})
	for _, path := range []string{"/gate-helper/v1/api-debug", "/gate-helper/v1/api-debug/models"} {
		method := "POST"
		if strings.HasSuffix(path, "models") {
			method = "GET"
		}
		if w := do(e.h, method, path, nil, debugBody); w.Code != 401 {
			t.Fatalf("unauthenticated %s: %d", path, w.Code)
		}
	}
	e.srv.EnableMetering(&fakeMeter{deny: &usage.Decision{Allowed: false}})
	if w := do(e.h, "POST", "/gate-helper/v1/api-debug", chatAuth, debugBody); w.Code != 429 {
		t.Fatalf("admission bypass: %d %s", w.Code, w.Body.String())
	}
}

func TestAPIDebugCancellation(t *testing.T) {
	e := newRouteEnv(t)
	started, cancelled := make(chan struct{}), make(chan struct{})
	stub := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(cancelled)
	})
	up := dbUpstream(t, e.st, "cancel-up", config.UpstreamMock, "sk-fake-cancel", stub.url)
	model := dbModel(t, e.st, "debug-model")
	dbSource(t, e.st, model, up, "cancel-model", 100)
	e.srv.SetKeyAccess(&debugAccess{})
	meter := &fakeMeter{}
	e.srv.EnableMetering(meter)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequest("POST", "/gate-helper/v1/api-debug", strings.NewReader(debugBody)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+testKey)
	done := make(chan struct{})
	go func() { e.h.ServeHTTP(httptest.NewRecorder(), req); close(done) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream not started")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("request not cancelled")
	}
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream not cancelled")
	}
	if sample := meter.only(t); sample.Status != 499 {
		t.Fatalf("cancelled status=%d", sample.Status)
	}
}

func TestAPIDebugBodyLimit(t *testing.T) {
	e := newRouteEnv(t)
	body := `{"model":"debug-model","prompt":"` + strings.Repeat("x", apidebug.BodyLimit) + `"}`
	if w := do(e.h, "POST", "/gate-helper/v1/api-debug", chatAuth, body); w.Code != 413 {
		t.Fatalf("body limit: %d", w.Code)
	}
}

// Antigravity models are listed live from the pinned account; a debug submit is a
// single-turn agy-shaped stream through the ordinary Antigravity handler.
func TestAPIDebugAntigravity(t *testing.T) {
	var failList atomic.Bool
	e, stub, meter := newAgEnv(t, func(w http.ResponseWriter, r *http.Request, call agCall) {
		if call.path == "/v1internal:fetchAvailableModels" {
			if failList.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, agModelsBody)
			return
		}
		agReply(t)(w, r, call)
	})
	e.srv.SetKeyAccess(&debugAccess{models: []apidebug.Model{}})
	keyID := testKeyDevToolConfig(t, e.st).KeyID
	holderModels := func() []apidebug.Model {
		w := do(e.h, "GET", "/gate-helper/v1/api-debug/models", chatAuth, "")
		if w.Code != 200 {
			t.Fatalf("models: %d %s", w.Code, w.Body.String())
		}
		var out struct{ Models []apidebug.Model }
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Models
	}
	names := func(models []apidebug.Model) string {
		out := []string{}
		for _, m := range models {
			out = append(out, m.Provider+"/"+m.Name+"/"+strings.Join(m.Protocols, ","))
		}
		return strings.Join(out, " ")
	}
	want := "antigravity/gemini-3.8-flash-high/antigravity antigravity/claude-sonnet-4-6/antigravity antigravity/gpt-oss-120b-medium/antigravity"
	if got := names(holderModels()); got != want {
		t.Fatalf("holder models=%s", got)
	}
	admin, err := e.srv.DebugAPIModels(t.Context(), keyID)
	if err != nil || names(admin) != want {
		t.Fatalf("admin models=%s err=%v", names(admin), err)
	}

	body := func(model string) string {
		return fmt.Sprintf(`{"model":%q,"provider":"antigravity","protocol":"antigravity","prompt":"private-antigravity-debug","max_tokens":256}`, model)
	}
	for _, viaAdmin := range []bool{false, true} {
		send := func(b string) *httptest.ResponseRecorder {
			if !viaAdmin {
				return do(e.h, "POST", "/gate-helper/v1/api-debug", chatAuth, b)
			}
			r := httptest.NewRequest("POST", "/admin/v1/api-debug/1", strings.NewReader(b))
			r.Header.Set("Cookie", "fake-debug-session")
			r.Header.Set("X-LlmGate-CSRF", "1")
			w := httptest.NewRecorder()
			e.srv.DebugAPI(w, r, keyID)
			return w
		}
		meter.samples = nil
		w := send(body("claude-sonnet-4-6"))
		if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Type"), "text/event-stream") || strings.Contains(w.Body.String(), `"response"`) {
			t.Fatalf("admin=%t: %d %s", viaAdmin, w.Code, w.Body.String())
		}
		up := stub.last("/v1internal:streamGenerateContent")
		req, _ := up.body["request"].(map[string]any)
		gen, _ := req["generationConfig"].(map[string]any)
		if up.body["model"] != "claude-sonnet-4-6" || len(req["contents"].([]any)) != 1 || fmt.Sprint(gen["maxOutputTokens"]) != "256" {
			t.Fatalf("admin=%t: wrong upstream request %v", viaAdmin, up.body)
		}
		if up.header.Get("Cookie") != "" || up.header.Get("X-LlmGate-CSRF") != "" || up.header.Get("Authorization") != "Bearer "+agAccess1 {
			t.Fatalf("admin=%t: wrong upstream credentials", viaAdmin)
		}
		if s := meter.only(t); s.KeyID != keyID || s.Entry != usage.EntryAntigravity || s.ModelName != "claude-sonnet-4-6" {
			t.Fatalf("admin=%t: wrong billing %+v", viaAdmin, s)
		}
		generates := len(stub.paths())
		if w := send(body("gemini-hidden-model")); w.Code != 400 || len(stub.paths()) != generates+1 {
			t.Fatalf("admin=%t: unlisted model: %d calls=%v", viaAdmin, w.Code, stub.paths())
		}
	}
	for _, secret := range []string{"private-antigravity-debug", "fake-debug-session", testKey, agAccess1} {
		if strings.Contains(e.logBuf.String(), secret) {
			t.Fatal("antigravity debug content or credentials logged")
		}
	}

	// A failed live lookup only drops Antigravity from the list, and fails its submit.
	failList.Store(true)
	if got := holderModels(); len(got) != 0 {
		t.Fatalf("stale models after failed lookup: %s", names(got))
	}
	generates := strings.Count(strings.Join(stub.paths(), " "), "streamGenerateContent")
	if w := do(e.h, "POST", "/gate-helper/v1/api-debug", chatAuth, body("claude-sonnet-4-6")); w.Code != 502 ||
		strings.Count(strings.Join(stub.paths(), " "), "streamGenerateContent") != generates {
		t.Fatalf("failed lookup: %d %s", w.Code, w.Body.String())
	}

	// Unpinned: no models, no upstream lookup.
	failList.Store(false)
	pinSubscription(t, e.st, store.AgentProviderAntigravity, 0)
	calls := len(stub.paths())
	if got := holderModels(); len(got) != 0 || len(stub.paths()) != calls {
		t.Fatalf("unpinned key listed %s calls=%v", names(got), stub.paths())
	}
}
