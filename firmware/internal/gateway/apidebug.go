package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/llm-net/llm-gate/firmware/internal/apidebug"
	"github.com/llm-net/llm-gate/firmware/internal/i18n"
	"github.com/llm-net/llm-gate/firmware/internal/store"
)

type apiDebugModelAccess interface {
	APIDebugModels(context.Context, int64) ([]apidebug.Model, error)
}

// apiDebugModels is the Key's shared API models plus its Codex / Grok
// subscription models (both from KeyAccess). Antigravity's selector list is only
// known live, so it is queried once when requested and never cached.
func (s *Server) apiDebugModels(ctx context.Context, keyID int64, withAntigravity bool) ([]apidebug.Model, error) {
	access, ok := s.keyAccess.(apiDebugModelAccess)
	if !ok {
		return nil, errors.New("API 调测暂不可用")
	}
	models, err := access.APIDebugModels(ctx, keyID)
	if err != nil || !withAntigravity {
		return models, err
	}
	extra, err := s.antigravityDebugModels(ctx, keyID)
	if err != nil {
		return models, err
	}
	return append(models, extra...), nil
}

// DebugAPIModels is the admin page's model list: identical to the holder list.
// An Antigravity lookup failure only drops that subscription's models.
func (s *Server) DebugAPIModels(ctx context.Context, keyID int64) ([]apidebug.Model, error) {
	models, err := s.apiDebugModels(ctx, keyID, true)
	if errors.Is(err, errAntigravityDebug) {
		err = nil
	}
	return models, err
}

var errAntigravityDebug = errors.New("antigravity models unavailable")

// antigravityDebugModels lists the pinned Antigravity account's selectable
// model IDs. No pinned or usable account yields no models, not an error.
func (s *Server) antigravityDebugModels(ctx context.Context, keyID int64) ([]apidebug.Model, error) {
	acct, blob, snapshot, err := s.pinnedAgentCredential(ctx, keyID, store.AgentProviderAntigravity)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrAgentAuthUnreadable) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !snapshot.Subscription(store.AgentProviderAntigravity).Available {
		return nil, nil
	}
	sess, err := s.agentSessionFor(acct, blob)
	if err != nil {
		return nil, nil
	}
	models, err := s.fetchAntigravityModels(ctx, sess)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("API 调测读取 Antigravity 模型清单失败", "request_id", infoFrom(ctx).id, "key_id", keyID, "err", err.Error())
		}
		return nil, errAntigravityDebug
	}
	out := make([]apidebug.Model, 0, len(models))
	for _, m := range models {
		out = append(out, apidebug.Model{
			Name: m.ID, Provider: store.AgentProviderAntigravity,
			Protocols: []string{apidebug.ProtocolAntigravity},
			// The selector list does not declare file input capabilities.
			FileTypes: map[string][]string{apidebug.ProtocolAntigravity: {}},
		})
	}
	return out, nil
}

func (s *Server) handleAPIDebugModels(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	models, err := s.DebugAPIModels(r.Context(), infoFrom(r.Context()).keyID)
	if err != nil {
		openAIErrorStyle(w, 503, "unavailable", "API debugging unavailable.")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"models": models})
}

// DebugAPI is an in-process admin bridge, never an unauthenticated HTTP route.
// No client plaintext is unsealed. The live Key row provides the normal limits;
// the ordinary data-plane middleware records usage and cancellation exactly once.
func (s *Server) DebugAPI(w http.ResponseWriter, r *http.Request, keyID int64) {
	s.withRequestID(s.withAccessLog(s.withRecovery(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, err := s.store.LookupKeyAuthByID(r.Context(), keyID)
		if err != nil || auth.KeyDisabled {
			openAIErrorStyle(w, 401, "invalid_api_key", "Invalid API key provided.")
			return
		}
		info := infoFrom(r.Context())
		info.keyID, info.limits, info.bill.keyDisplay = auth.KeyID, *auth, auth.KeyDisplay
		s.handleAPIDebug(w, r)
	})))).ServeHTTP(w, r)
}

func (s *Server) handleAPIDebug(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	fail := func(status int, message string) {
		openAIErrorStyle(w, status, "debug_invalid", i18n.T(i18n.Negotiate(r.Header.Get("Accept-Language")), message))
	}
	var in apidebug.Request
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, apidebug.BodyLimit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		var large *http.MaxBytesError
		if errors.As(err, &large) {
			fail(413, "请求体过大")
			return
		}
		fail(400, "请求格式不正确")
		return
	}
	if dec.Decode(new(any)) != io.EOF {
		fail(400, "请求格式不正确")
		return
	}
	models, err := s.apiDebugModels(r.Context(), infoFrom(r.Context()).keyID, in.Provider == store.AgentProviderAntigravity)
	if errors.Is(err, errAntigravityDebug) {
		fail(502, "无法读取 Antigravity 可选模型，请稍后重试")
		return
	}
	if err != nil {
		fail(503, "API 调测暂不可用")
		return
	}
	path, body, err := apidebug.Build(in, models)
	if err != nil {
		fail(400, err.Error())
		return
	}
	// Only generated protocol bodies reach the production handlers. Forward no
	// admin cookies, CSRF headers, client credentials or user-selected destinations.
	req := r.Clone(r.Context())
	req.URL.Path, req.URL.RawQuery, req.URL.RawPath = path, "", ""
	req.RequestURI = path
	req.Header = http.Header{"Content-Type": []string{"application/json"}, "Anthropic-Version": []string{"2023-06-01"}}
	req.Body, req.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	if in.Provider == store.AgentProviderAntigravity {
		// The model was checked against the live selector list; the data-plane
		// handler repeats the subscription, admission and account checks.
		req.URL.RawQuery = "alt=sse"
		req.RequestURI = path + "?alt=sse"
		req.SetPathValue("action", in.Model+":streamGenerateContent")
		s.handleAntigravityGenerate(w, req)
		return
	}
	switch path {
	case "/v1/chat/completions":
		s.handleChatCompletions(w, req)
	case "/v1/responses":
		s.handleResponsesCatalog(w, req)
	case "/v1/messages":
		s.handleMessages(w, req)
	case "/agents/codex/v1/responses", "/agents/grok/v1/responses":
		snapshot, ok := s.subscriptionPermitted(w, req, in.Provider, true)
		if !ok {
			return
		}
		// Recheck the subscription selection on the data plane. A policy change
		// must not redirect a subscription test to a same-name catalog source.
		if !snapshot.HasModel(in.Provider, in.Model) || snapshot.IsCatalogModel(in.Provider, in.Model) {
			openAIErrorStyle(w, 404, "model_not_found", "The requested model is not available to this API key.")
			return
		}
		if in.Provider == "codex" {
			s.handleCodexResponses(w, req)
		} else {
			s.handleGrokResponses(w, req)
		}
	}
}
