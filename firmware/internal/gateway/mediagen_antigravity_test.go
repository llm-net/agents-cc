package gateway_test

// mediagen_antigravity_test.go 是媒体生成 antigravity 后端（mediagen_antigravity.go）的可执行
// 验收：Code Assist 信封与 Gemini 请求体形状（提示词、内嵌参考图、imageConfig）、结果折成 data
// URI、计量入口与密钥归属、没有图像与上游拒绝时的失败原因、参考图网址被拒。Code Assist 由
// antigravity_test.go 的桩扮演，凭据全是假的。

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/llm-net/llm-gate/firmware/internal/antigravityauth"
	"github.com/llm-net/llm-gate/firmware/internal/mediagen"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/usage"
)

const agImageModel = "gemini-3.1-flash-image"

// agImageReply 按实测形态作答：一条说明文本 + 一条带 thoughtSignature 的内联 JPEG。
func agImageReply(t *testing.T, body string) func(http.ResponseWriter, *http.Request, agCall) {
	return func(w http.ResponseWriter, r *http.Request, call agCall) {
		if call.path != "/v1internal:generateContent" {
			t.Errorf("unexpected upstream path %s", call.path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	}
}

const agImageBody = `{"response":{"candidates":[{"content":{"role":"model","parts":[` +
	`{"text":"Here is the fox."},` +
	`{"inlineData":{"mimeType":"image/jpeg","data":"SU1BR0U="},"thoughtSignature":"c2ln"}]},"finishReason":"STOP"}],` +
	`"usageMetadata":{"promptTokenCount":276,"candidatesTokenCount":2059,"totalTokenCount":2335},` +
	`"modelVersion":"gemini-3.1-flash-image"},"traceId":"t1","metadata":{}}`

func TestMediaAntigravityImageRequestAndResult(t *testing.T) {
	e, stub, fm := newAgEnv(t, agImageReply(t, agImageBody))
	acct := agAccount(t, e)
	res, err := mediaBackend(t, e.srv, mediagen.BackendAntigravity).Generate(t.Context(), mediagen.Request{
		Model: mediaPreset(t, agImageModel), Operation: store.MediaOpGenerate, Prompt: "一只小狐狸",
		Inputs:    mediagen.Inputs{ReferenceImages: []string{"data:image/png;base64,UE5H", "data:image/webp;base64,V0VCUA=="}},
		Params:    mediagen.Params{"aspect_ratio": "16:9", "resolution": "2k"},
		AccountID: acct, KeyID: 42, KeyDisplay: "sk_preview1…9999",
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if res.Status != store.MediaStatusSucceeded || res.MediaType != "image" || res.MediaURL != "data:image/jpeg;base64,SU1BR0U=" || res.AccountID != acct {
		t.Fatalf("结果 = %+v", res)
	}
	up := stub.last("/v1internal:generateContent")
	if got := up.header.Get("Authorization"); got != "Bearer "+agAccess1 {
		t.Errorf("upstream Authorization=%q", got)
	}
	if got := up.header.Get("User-Agent"); got != antigravityauth.UserAgent {
		t.Errorf("upstream User-Agent=%q", got)
	}
	if up.body["project"] != agProject || up.body["model"] != agImageModel ||
		up.body["requestType"] != "agent" || up.body["userAgent"] != "antigravity" ||
		!strings.HasPrefix(fmt.Sprint(up.body["requestId"]), "agent-") {
		t.Fatalf("envelope=%v", up.body)
	}
	req, _ := up.body["request"].(map[string]any)
	contents := jsonArrayAny(req["contents"])
	if len(contents) != 1 {
		t.Fatalf("contents=%v", req["contents"])
	}
	msg, _ := contents[0].(map[string]any)
	parts := jsonArrayAny(msg["parts"])
	if msg["role"] != "user" || len(parts) != 3 {
		t.Fatalf("message=%v", msg)
	}
	if text, _ := parts[0].(map[string]any); text["text"] != "一只小狐狸" {
		t.Errorf("提示词必须在参考图之前: %v", parts[0])
	}
	for i, want := range [][2]string{{"image/png", "UE5H"}, {"image/webp", "V0VCUA=="}} {
		part, _ := parts[i+1].(map[string]any)
		inline, _ := part["inlineData"].(map[string]any)
		if inline["mimeType"] != want[0] || inline["data"] != want[1] {
			t.Errorf("参考图 %d = %v，期望 %v", i, part, want)
		}
	}
	gen, _ := req["generationConfig"].(map[string]any)
	if mods := jsonArrayAny(gen["responseModalities"]); len(mods) != 1 || mods[0] != "IMAGE" {
		t.Errorf("responseModalities=%v", gen["responseModalities"])
	}
	img, _ := gen["imageConfig"].(map[string]any)
	if img["aspectRatio"] != "16:9" || img["imageSize"] != "2K" || len(img) != 2 {
		t.Errorf("imageConfig=%v", img)
	}
	sample := fm.only(t)
	if sample.Entry != usage.EntryAntigravity || sample.KeyID != 42 || sample.KeyDisplay != "sk_preview1…9999" ||
		sample.ModelName != agImageModel || sample.Status != http.StatusOK {
		t.Fatalf("记账 = %+v", sample)
	}
	if sample.Tokens.Prompt != 276 || sample.Tokens.Completion != 2059 || sample.Estimated {
		t.Fatalf("记账用量 = %+v，期望上游真值", sample.Tokens)
	}
}

// 没带参数时不带 imageConfig，没有参考图时只有提示词一段。
func TestMediaAntigravityImageOmitsUnsetFields(t *testing.T) {
	e, stub, _ := newAgEnv(t, agImageReply(t, agImageBody))
	if _, err := mediaBackend(t, e.srv, mediagen.BackendAntigravity).Generate(t.Context(), mediagen.Request{
		Model: mediaPreset(t, agImageModel), Operation: store.MediaOpGenerate, Prompt: "p",
	}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	req, _ := stub.last("/v1internal:generateContent").body["request"].(map[string]any)
	gen, _ := req["generationConfig"].(map[string]any)
	if _, ok := gen["imageConfig"]; ok {
		t.Errorf("没带参数不该有 imageConfig: %v", gen)
	}
	msg, _ := jsonArrayAny(req["contents"])[0].(map[string]any)
	if parts := jsonArrayAny(msg["parts"]); len(parts) != 1 {
		t.Errorf("parts=%v", parts)
	}
}

func TestMediaAntigravityValidateRejectsReferenceURL(t *testing.T) {
	e, stub, _ := newAgEnv(t, agImageReply(t, agImageBody))
	b := mediaBackend(t, e.srv, mediagen.BackendAntigravity)
	in := mediagen.Request{
		Model: mediaPreset(t, agImageModel), Operation: store.MediaOpGenerate, Prompt: "p",
		Inputs: mediagen.Inputs{ReferenceImages: []string{"https://example.invalid/a.png"}},
	}
	if _, ok := b.Validate(in).(*mediagen.InvalidError); !ok {
		t.Fatalf("Validate = %v，期望 InvalidError", b.Validate(in))
	}
	if _, err := b.Generate(t.Context(), in); err == nil || len(stub.paths()) != 0 {
		t.Fatalf("Generate err = %v，上游调用 %v；期望报错且不出门", err, stub.paths())
	}
	in.Inputs.ReferenceImages = []string{"data:image/png;base64,UE5H"}
	if err := b.Validate(in); err != nil {
		t.Fatalf("data URI 参考图应通过: %v", err)
	}
}

// 平台答 200 却没给图：任务失败，原因只带平台的机读原因，不带模型的说明文本。
func TestMediaAntigravityImageNoImage(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"finishReason": {`{"response":{"candidates":[{"content":{"parts":[{"text":"I can't draw that."}]},"finishReason":"IMAGE_SAFETY"}]}}`, "IMAGE_SAFETY"},
		"blockReason":  {`{"response":{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"}}}`, "PROHIBITED_CONTENT"},
		"空响应":          {`{"response":{}}`, "平台未返回图像"},
	} {
		t.Run(name, func(t *testing.T) {
			e, _, _ := newAgEnv(t, agImageReply(t, tc.body))
			res, err := mediaBackend(t, e.srv, mediagen.BackendAntigravity).Generate(t.Context(), mediagen.Request{
				Model: mediaPreset(t, agImageModel), Operation: store.MediaOpGenerate, Prompt: "p",
			})
			if err != nil || res.Status != store.MediaStatusFailed || !strings.Contains(res.Error, tc.want) {
				t.Fatalf("Generate = %+v / %v，期望 failed 且原因含 %q", res, err, tc.want)
			}
			if strings.Contains(res.Error, "can't draw") {
				t.Fatalf("模型说明文本不该进任务行: %q", res.Error)
			}
		})
	}
}

// Google 形错误体：文案与 status 透进任务行，不进日志。
func TestMediaAntigravityImageUpstreamRejection(t *testing.T) {
	e, _, fm := newAgEnv(t, func(w http.ResponseWriter, r *http.Request, call agCall) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`)
	})
	res, err := mediaBackend(t, e.srv, mediagen.BackendAntigravity).Generate(t.Context(), mediagen.Request{
		Model: mediaPreset(t, agImageModel), Operation: store.MediaOpGenerate, Prompt: "p", KeyID: 42,
	})
	if err != nil || res.Status != store.MediaStatusFailed ||
		!strings.Contains(res.Error, "Resource has been exhausted") || !strings.Contains(res.Error, "RESOURCE_EXHAUSTED") {
		t.Fatalf("Generate = %+v / %v", res, err)
	}
	if strings.Contains(e.logBuf.String(), "Resource has been exhausted") {
		t.Fatalf("日志不该带平台错误正文: %s", e.logBuf.String())
	}
	if sample := fm.only(t); sample.Entry != usage.EntryAntigravity || sample.Status != http.StatusTooManyRequests {
		t.Fatalf("记账 = %+v，期望记下这次调用的真实状态", sample)
	}
}

// agAccount 取 newAgEnv 连上的 Antigravity 账号行 id。
func agAccount(t *testing.T, e *routeEnv) int64 {
	t.Helper()
	accounts, err := e.st.ListAgentAccounts(t.Context())
	if err != nil {
		t.Fatalf("ListAgentAccounts: %v", err)
	}
	for _, a := range accounts {
		if a.Provider == store.AgentProviderAntigravity {
			return a.ID
		}
	}
	t.Fatal("没有 Antigravity 账号")
	return 0
}
