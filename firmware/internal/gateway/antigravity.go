package gateway

// Antigravity 订阅接入面（docs/firmware/dev-tools.md#antigravity）：只转接官方 Antigravity
// CLI（agy）。agy 在 modelProvider=gemini 下把 GOOGLE_GEMINI_BASE_URL 指到
// <设备>/agents/antigravity，按 Gemini API 形发 generateContent / streamGenerateContent；
// 设备把请求还原成 Antigravity 型号、包进 Code Assist 信封，用封存的订阅令牌发往
// Code Assist，再把响应的信封剥掉交还 agy。
//
// 这里刻意只有两条端点（模型发现 + 生成），不做 OpenAI / Anthropic 协议翻译，也不
// 开放原生 v1internal 直达口：把订阅包装成通用 API 正是 Google 条款点名禁止的形态。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/llm-net/llm-gate/firmware/internal/antigravityauth"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/usage"
)

// antigravityReadLimit 是生成请求的读体上限：agy 每轮带完整会话历史与工具结果
// （含截图），与 Agent 面 Responses 的读体上限同量级。
const antigravityReadLimit = agentsResponsesReadLimit

// googleAPIKeyHeader 是 agy（google-genai SDK）放 API 密钥的请求头。
const googleAPIKeyHeader = "X-Goog-Api-Key"

// withAntigravityAuth 在共享鉴权之前把 X-Goog-Api-Key 认作客户端 API 密钥
// （只在这个子树；URL 里的 ?key= 刻意不认，免得 Key 进访问日志）。
func (s *Server) withAntigravityAuth(next http.Handler) http.Handler {
	auth := s.withAuth(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if clientKey(r) == "" {
			if key := strings.TrimSpace(r.Header.Get(googleAPIKeyHeader)); key != "" {
				r = r.Clone(r.Context())
				r.Header.Set("x-api-key", key)
			}
		}
		r.Header.Del(googleAPIKeyHeader)
		auth.ServeHTTP(w, r)
	})
}

// googleErrorStyle 是 /agents/antigravity/ 子树的 errorStyle：Google API 的错误形
// {"error":{"code","message","status"}}，agy 把 message 原样显示给成员。调用方的机读
// code 不外显（Google 错误形没有这个位置），status 由 HTTP 状态映射。
func googleErrorStyle(w http.ResponseWriter, status int, code, message string) {
	if rec, ok := w.(*responseRecorder); ok && rec.statusCode != 0 {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"code":    status,
		"message": message,
		"status":  googleStatus(status),
	}})
}

func googleStatus(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "INVALID_ARGUMENT"
	case http.StatusUnauthorized:
		return "UNAUTHENTICATED"
	case http.StatusForbidden:
		return "PERMISSION_DENIED"
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusConflict:
		return "FAILED_PRECONDITION"
	case http.StatusRequestEntityTooLarge:
		return "INVALID_ARGUMENT"
	case http.StatusTooManyRequests:
		return "RESOURCE_EXHAUSTED"
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return "UNAVAILABLE"
	default:
		return "INTERNAL"
	}
}

// SetAntigravityEndpoints 把 Google 授权与 Code Assist 端点指向测试桩（只给离线测试）。
func (s *Server) SetAntigravityEndpoints(base string) {
	s.agentMu.Lock()
	defer s.agentMu.Unlock()
	s.antigravityBase = strings.TrimRight(base, "/")
	s.antigravityAuth = nil
	s.agentSessions = nil
}

// antigravityClientLocked 取（必要时建）与 Google 之间的 OAuth / Code Assist 客户端；
// 调用方持 agentMu。
func (s *Server) antigravityClientLocked() *antigravityauth.Client {
	if s.antigravityAuth == nil {
		oauth := s.cfg.AntigravityOAuth
		opts := []antigravityauth.Option{
			antigravityauth.WithEgress(s.egress),
			antigravityauth.WithOAuthClient(oauth.ClientID, oauth.ClientSecret),
		}
		if s.antigravityBase != "" {
			opts = append(opts, antigravityauth.WithEndpoints(s.antigravityBase))
		}
		s.antigravityAuth = antigravityauth.NewClient(opts...)
	}
	return s.antigravityAuth
}

func (s *Server) antigravityClient() *antigravityauth.Client {
	s.agentMu.Lock()
	defer s.agentMu.Unlock()
	return s.antigravityClientLocked()
}

// antigravityProject 取会话当前世代句柄里的 Code Assist 项目。
func antigravityProject(sess *agentSession) string {
	if auth, ok := sess.tokens.Snapshot().(*antigravityauth.Auth); ok && auth != nil {
		return auth.ProjectID()
	}
	return ""
}

// antigravityModelJSON 是 GET /agents/antigravity/v1/models 的一行。
type antigravityModelJSON struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	// CLIBuiltin 表示 agy 自带这个型号；其余由 gate 写进派生设置的 customModelsConfig。
	CLIBuiltin bool   `json:"cli_builtin"`
	QuotaGroup string `json:"quota_group,omitempty"`
}

// handleAntigravityModels 现查这把 Key 钉定账号的可选型号（fetchAvailableModels 的选择
// 清单），供 gate 启动前生成 agy 的派生设置。不缓存、不猜价格；只是发现口，旁边没有
// 通用生成端点。
func (s *Server) handleAntigravityModels(w http.ResponseWriter, r *http.Request) {
	info := infoFrom(r.Context())
	sess, _, ok := s.agentCredential(w, r, store.AgentProviderAntigravity)
	if !ok {
		return
	}
	models, err := s.fetchAntigravityModels(r.Context(), sess)
	if err != nil {
		var rejected *antigravityListRejected
		switch {
		case r.Context().Err() != nil:
		case errors.Is(err, errAntigravityToken):
			s.writeAgentTokenError(w, r, sess.provider, err)
		case errors.As(err, &rejected):
			s.log.Warn("Antigravity 拒绝模型清单查询", "request_id", info.id, "status", rejected.status)
			googleErrorStyle(w, http.StatusBadGateway, "upstream_error",
				fmt.Sprintf("Antigravity rejected the model list request (HTTP %d).", rejected.status))
		case errors.Is(err, errAntigravityListShape):
			s.log.Warn("Antigravity 模型清单无法识别", "request_id", info.id, "err", err.Error())
			googleErrorStyle(w, http.StatusBadGateway, "upstream_invalid_response", "Antigravity returned an unrecognized model list.")
		default:
			s.log.Warn("读取 Antigravity 模型清单失败", "request_id", info.id, "err", err.Error())
			googleErrorStyle(w, http.StatusBadGateway, "upstream_unreachable", "The gateway failed to reach Antigravity to list models.")
		}
		return
	}
	out := make([]antigravityModelJSON, 0, len(models))
	for _, m := range models {
		out = append(out, antigravityModelJSON{ID: m.ID, DisplayName: m.DisplayName, CLIBuiltin: antigravityCLIBuiltin(m.ID), QuotaGroup: m.QuotaGroup})
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": out})
}

var (
	// errAntigravityToken 与取令牌的原始错误一起包装，errors.Is 仍能认出 ErrAuthExpired。
	errAntigravityToken     = errors.New("antigravity token")
	errAntigravityListShape = errors.New("antigravity model list shape")
)

type antigravityListRejected struct{ status int }

func (e *antigravityListRejected) Error() string {
	return fmt.Sprintf("Antigravity 拒绝模型清单查询（HTTP %d）", e.status)
}

// fetchAntigravityModels 用会话令牌现查一次选择清单；401 作废令牌、续期后重查一次。
// 发现口与 API 调测共用，都不缓存。
func (s *Server) fetchAntigravityModels(ctx context.Context, sess *agentSession) ([]antigravityauth.Model, error) {
	client := s.antigravityClient()
	for attempt := 1; ; attempt++ {
		token, err := sess.tokens.Current(ctx)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errAntigravityToken, err)
		}
		body, status, err := antigravityauth.FetchAvailableModels(ctx, s.client, client.QuotaBase(), token, antigravityProject(sess))
		if err != nil {
			return nil, err
		}
		if status == http.StatusUnauthorized && attempt == 1 {
			sess.tokens.Invalidate(token)
			continue
		}
		if status != http.StatusOK {
			return nil, &antigravityListRejected{status: status}
		}
		models, err := antigravityauth.ParseAvailableModels(body)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errAntigravityListShape, err)
		}
		return models, nil
	}
}

// antigravityCLIEncodings 是 agy 1.2.11（modelProvider=gemini）把内置型号拆成「基础名 +
// thinkingBudget」的实测编码：键是 agy 发出的基础名，值把 thinkingBudget 映射回
// Antigravity 型号 ID（agy 的内置型号 ID 与 Antigravity 型号 ID 同名）。这是 wire
// 事实，不是模型能力表：本表与 antigravityCLIAliases 只按 agy 实测抓包改；未知预算值
// 一律拒绝，不猜档位。
var antigravityCLIEncodings = map[string]map[int64]string{
	"gemini-3.8-flash":       {-1: "gemini-3.8-flash-high", 4000: "gemini-3.8-flash-medium", 1000: "gemini-3.8-flash-low"},
	"gemini-3.7-flash":       {10000: "gemini-3.7-flash-high", 4000: "gemini-3.7-flash-medium", 1000: "gemini-3.7-flash-low"},
	"gemini-3.6-flash":       {10000: "gemini-3.6-flash-high", 4000: "gemini-3.6-flash-medium", 1000: "gemini-3.6-flash-low"},
	"gemini-3.1-pro-preview": {-1: "gemini-3.1-pro-high", 1024: "gemini-3.1-pro-low"},
}

// antigravityCLIAliases 是 agy 后台请求（会话标题等）用到、不带档位的内置名。
var antigravityCLIAliases = map[string]string{
	"gemini-3.1-flash-lite-preview": "gemini-3.1-flash-lite",
}

// antigravityCLIBuiltin 报告某个 Antigravity 型号 ID 是否是 agy 自带的内置型号。
func antigravityCLIBuiltin(id string) bool {
	for _, variants := range antigravityCLIEncodings {
		for _, v := range variants {
			if v == id {
				return true
			}
		}
	}
	return false
}

// resolveAntigravityModel 把 agy 发来的模型名与思考参数还原成 Antigravity 型号 ID，并删掉
// 已被消费的 thinkingBudget / thinkingLevel。自定义条目（Claude、GPT-OSS 等）原样作为
// 型号 ID，思考参数不动。
func resolveAntigravityModel(name string, request map[string]any) (string, error) {
	if alias, ok := antigravityCLIAliases[name]; ok {
		return alias, nil
	}
	variants, builtin := antigravityCLIEncodings[name]
	if !builtin {
		return name, nil
	}
	config, _ := request["generationConfig"].(map[string]any)
	thinking, _ := config["thinkingConfig"].(map[string]any)
	raw, exists := thinking["thinkingBudget"]
	if !exists {
		return "", fmt.Errorf("model %s needs a thinking effort; select it with agy --model or /model", name)
	}
	n, ok := raw.(json.Number)
	budget, err := n.Int64()
	if !ok || err != nil {
		return "", errors.New("invalid thinkingBudget")
	}
	id, ok := variants[budget]
	if !ok {
		return "", fmt.Errorf("unsupported thinkingBudget %d for model %s; select an effort offered by agy", budget, name)
	}
	delete(thinking, "thinkingBudget")
	delete(thinking, "thinkingLevel")
	return id, nil
}

// normalizeAntigravityRequest 做 Code Assist 需要、agy 不会自己做的两处调整：
//   - 函数声明的 parametersJsonSchema 改名 parameters 并去掉 $schema（Code Assist 的
//     Claude 适配器只收 parameters，Gemini 两者都收）；
//   - Claude 型号去掉 agy 统一附带的 maxOutputTokens=65536（Code Assist 的 Claude 流式
//     入口拒绝这个值），其余显式上限保留。
//
// 其余字段、工具调用与 thoughtSignature 一律原样。
func normalizeAntigravityRequest(request map[string]any, model string) error {
	for _, tool := range jsonArray(request["tools"]) {
		obj, _ := tool.(map[string]any)
		for _, decl := range jsonArray(obj["functionDeclarations"]) {
			fn, _ := decl.(map[string]any)
			schema, exists := fn["parametersJsonSchema"]
			if !exists {
				continue
			}
			if _, conflict := fn["parameters"]; conflict {
				return errors.New("a function declaration carries both parameters and parametersJsonSchema")
			}
			schemaObj, ok := schema.(map[string]any)
			if !ok {
				return errors.New("function parameters must be an object schema")
			}
			delete(schemaObj, "$schema")
			fn["parameters"] = schemaObj
			delete(fn, "parametersJsonSchema")
		}
	}
	if strings.HasPrefix(model, "claude-") {
		if config, ok := request["generationConfig"].(map[string]any); ok {
			if n, ok := config["maxOutputTokens"].(json.Number); ok && n.String() == "65536" {
				delete(config, "maxOutputTokens")
			}
		}
	}
	return nil
}

// antigravitySessionID 给没有 sessionId 的请求补一个稳定值：同一段会话（第一条内容
// 相同）落在同一个会话上，Code Assist 的前缀缓存才接得上。只是摘要，不含内容。
func antigravitySessionID(request map[string]any) string {
	first, _ := encodeJSON(firstOf(jsonArray(request["contents"])))
	sum := sha256.Sum256(first)
	return "-" + strconv.FormatUint(binary.BigEndian.Uint64(sum[:8])&(1<<63-1), 10)
}

// newUUID 生成一个随机 UUIDv4（Code Assist 的 requestId 形态，与官方客户端一致）。
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func firstOf(a []any) any {
	if len(a) == 0 {
		return nil
	}
	return a[0]
}

// handleAntigravityGenerate 是 POST /agents/antigravity/v1beta/models/{模型}:{动作}。
func (s *Server) handleAntigravityGenerate(w http.ResponseWriter, r *http.Request) {
	name, action, ok := strings.Cut(r.PathValue("action"), ":")
	if !ok || name == "" || (action != "generateContent" && action != "streamGenerateContent") {
		googleErrorStyle(w, http.StatusNotFound, "not_found", "Only generateContent and streamGenerateContent are supported.")
		return
	}
	stream := action == "streamGenerateContent"
	if stream && r.URL.Query().Get("alt") != "sse" {
		googleErrorStyle(w, http.StatusBadRequest, "unsupported_stream", "Streaming requires alt=sse.")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, antigravityReadLimit)
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	var request map[string]any
	if err := dec.Decode(&request); err != nil || request == nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeBodyTooLarge(w, googleErrorStyle, antigravityReadLimit)
			return
		}
		googleErrorStyle(w, http.StatusBadRequest, "invalid_request", "The request body must be a Gemini GenerateContentRequest JSON object.")
		return
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		googleErrorStyle(w, http.StatusBadRequest, "invalid_request", "The request body must contain exactly one JSON object.")
		return
	}
	model, err := resolveAntigravityModel(name, request)
	if err != nil {
		googleErrorStyle(w, http.StatusBadRequest, "invalid_model", err.Error())
		return
	}
	if err := normalizeAntigravityRequest(request, model); err != nil {
		googleErrorStyle(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if _, ok := s.subscriptionPermitted(w, r, store.AgentProviderAntigravity, false); !ok {
		return
	}
	info := beginEntry(r, usage.EntryAntigravity, model)
	info.bill.estimateInput = func() int64 { return estimateGeminiInput(request) }
	if !s.admit(w, r, googleErrorStyle) {
		return
	}
	s.applyAgentModelPricing(r, info, model)
	sess, _, ok := s.agentCredential(w, r, store.AgentProviderAntigravity)
	if !ok {
		return
	}
	project := antigravityProject(sess)
	if project == "" {
		writeAgentAuthExpired(w, store.AgentProviderAntigravity)
		return
	}
	if _, exists := request["sessionId"]; !exists {
		request["sessionId"] = antigravitySessionID(request)
	}
	body, err := encodeJSON(map[string]any{
		"project":     project,
		"model":       model,
		"userAgent":   "antigravity",
		"requestType": "agent",
		"requestId":   "agent-" + newUUID(),
		"request":     request,
	})
	if err != nil {
		s.log.Error("序列化 Antigravity 请求失败", "request_id", info.id, "err", err.Error())
		googleErrorStyle(w, http.StatusInternalServerError, "internal_error", internalErrorMessage)
		return
	}
	target := s.antigravityClient().GenerateBase() + "/v1internal:" + action
	if stream {
		target += "?alt=sse"
	}
	s.forwardAgent(w, r, sess, "", http.MethodPost, target, body, respRewrite{
		model:     model,
		expectSSE: stream,
		rewrite:   unwrapCodeAssistResponse,
		observe:   s.antigravityObserver(info),
	})
}

// unwrapCodeAssistResponse 把 Code Assist 的 {"response":{…},"traceId":…} 信封剥成 Gemini
// 响应本体（非流式与每个 SSE 帧同形）。候选、函数调用与 thoughtSignature 原样。
func unwrapCodeAssistResponse(payload map[string]any, _ string) bool {
	inner, ok := payload["response"].(map[string]any)
	if !ok {
		return false
	}
	clear(payload)
	for k, v := range inner {
		payload[k] = v
	}
	return true
}

// antigravityObserver 旁路读 usageMetadata 与产出文本（在剥信封之前调用，两种形态都认）。
// 流式每帧的 usageMetadata 是累计值，逐帧覆盖即得终值。
func (s *Server) antigravityObserver(info *reqInfo) func(map[string]any) {
	return func(m map[string]any) {
		rsp, ok := m["response"].(map[string]any)
		if !ok {
			rsp = m
		}
		if u, ok := rsp["usageMetadata"].(map[string]any); ok {
			info.bill.mergeGeminiUsage(u)
		}
		for _, c := range jsonArray(rsp["candidates"]) {
			cand, _ := c.(map[string]any)
			content, _ := cand["content"].(map[string]any)
			for _, p := range jsonArray(content["parts"]) {
				part, _ := p.(map[string]any)
				info.bill.text.Add(jsonString(part["text"]))
				if call, ok := part["functionCall"]; ok {
					if b, err := encodeJSON(call); err == nil {
						info.bill.text.AddBytes(b)
					}
				}
			}
		}
		s.tickProvisional(info)
	}
}

// mergeGeminiUsage 合并 Gemini usageMetadata：
//
//	promptTokenCount        → Prompt（已含缓存命中，同 OpenAI 形口径）
//	cachedContentTokenCount → CacheRead
//	candidatesTokenCount + thoughtsTokenCount → Completion（思考按输出计）
func (b *billState) mergeGeminiUsage(u map[string]any) {
	seen := setNonZero(&b.tokens.Prompt, u["promptTokenCount"])
	seen = setNonZero(&b.tokens.CacheRead, u["cachedContentTokenCount"]) || seen
	var candidates, thoughts int64
	hasCandidates := setNonZero(&candidates, u["candidatesTokenCount"])
	hasThoughts := setNonZero(&thoughts, u["thoughtsTokenCount"])
	if hasCandidates || hasThoughts {
		b.tokens.Completion = candidates + thoughts
		seen = true
	}
	b.usageSeen = b.usageSeen || seen
}

// estimateGeminiInput 只在上游一个 usage 字段都没给时（流被截断）估算输入量。
func estimateGeminiInput(request map[string]any) int64 {
	var counter usage.TextCounter
	add := func(content any) {
		obj, _ := content.(map[string]any)
		for _, p := range jsonArray(obj["parts"]) {
			part, _ := p.(map[string]any)
			counter.Add(jsonString(part["text"]))
			for _, field := range []string{"functionCall", "functionResponse"} {
				if v, ok := part[field]; ok {
					if b, err := encodeJSON(v); err == nil {
						counter.AddBytes(b)
					}
				}
			}
		}
	}
	for _, c := range jsonArray(request["contents"]) {
		add(c)
	}
	add(request["systemInstruction"])
	return counter.Tokens()
}

// antigravityQuotaToken 给额度同步取令牌与项目（与数据面共用同一个刷新者）。
func (s *Server) antigravityQuotaToken(ctx context.Context, sess *agentSession) (string, string, error) {
	token, err := sess.tokens.Current(ctx)
	if err != nil {
		return "", "", err
	}
	return token, antigravityProject(sess), nil
}
