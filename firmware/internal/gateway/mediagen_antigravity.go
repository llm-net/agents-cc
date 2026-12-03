package gateway

// mediagen_antigravity.go 是媒体生成的 antigravity 订阅后端：用封存的 Antigravity 订阅向 Code
// Assist 发一次 gemini-3.1-flash-image 的 generateContent（Gemini 形请求包进与 agy 转接同一个
// 信封），同步取回内联图像。只在进程内被媒体生成内核调用，不开对外 HTTP 面；/agents/antigravity/
// 仍只有 agy 的两条端点。
//
// 实测形态（Google AI Pro 账号，型号来自 fetchAvailableModels 的 imageGenerationModelIds）：
// requestType 与 agy 转接同为 agent；generationConfig.responseModalities=["IMAGE"]，
// imageConfig.aspectRatio / imageSize 生效（16:9 缺省 1K 出 1376x768，1:1 + 2K 出 2048x2048）；
// 参考图是提示词之后的 inlineData。响应 candidates[0].content.parts 里有一条 inlineData
// （image/jpeg）和可选的说明文本，同一 part 附带体积与图像相当的 thoughtSignature。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/mediagen"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/usage"
)

type antigravityMediaBackend struct{ s *Server }

func (antigravityMediaBackend) Name() string { return mediagen.BackendAntigravity }

// Validate：Gemini 的参考图只能内嵌（inlineData），设备不替调用方去拉网址。
func (antigravityMediaBackend) Validate(in mediagen.Request) error {
	for _, ref := range in.Inputs.ReferenceImages {
		if _, _, ok := splitImageDataURI(ref); !ok {
			return &mediagen.InvalidError{Msg: "该模型的参考图只收上传的图片，不收网址"}
		}
	}
	return nil
}

// Generate 走 agy 转接同一个 Code Assist 信封与令牌刷新者，同步出图。计量与 agy 转接同一个
// 入口（antigravity）与观察器，模型维度是生图型号本身。
func (b antigravityMediaBackend) Generate(ctx context.Context, in mediagen.Request) (mediagen.Result, error) {
	s := b.s
	acct, sess, err := s.mediaAgentSession(ctx, store.AgentProviderAntigravity, in.AccountID)
	if err != nil {
		return mediagen.Result{}, err
	}
	project := antigravityProject(sess)
	if project == "" {
		return mediagen.Result{}, fmt.Errorf("订阅凭据不可用")
	}
	request, err := antigravityImageRequest(in)
	if err != nil {
		return mediagen.Result{}, err
	}
	body, err := encodeJSON(map[string]any{
		"project":     project,
		"model":       in.Model.ID,
		"userAgent":   "antigravity",
		"requestType": "agent",
		"requestId":   "agent-" + newUUID(),
		"request":     request,
	})
	if err != nil {
		return mediagen.Result{}, fmt.Errorf("构造生成请求失败")
	}
	r := mediaRequest(ctx, http.MethodPost, "", in)
	info := infoFrom(r.Context())
	rec := &bufferedResponse{header: http.Header{}}
	started := time.Now()
	defer func() { s.recordUsage(info, rec.status(), time.Since(started)) }()
	result := mediagen.Result{AccountID: acct.ID, Status: store.MediaStatusSucceeded}
	// 不改写响应（keepModelField 保住原字节），观察器只读 usageMetadata。
	rw := respRewrite{model: in.Model.ID, rewrite: keepModelField}
	if entryInfo := s.beginMediaEntry(r, usage.EntryAntigravity, in.Model.ID); entryInfo != nil {
		entryInfo.bill.estimateInput = func() int64 { return estimateGeminiInput(request) }
		s.applyAgentModelPricing(r, entryInfo, in.Model.ID)
		rw.observe = s.antigravityObserver(entryInfo)
	}
	s.forwardAgent(rec, r, sess, "", http.MethodPost, s.antigravityClient().GenerateBase()+"/v1internal:generateContent", body, rw)
	if rec.status() >= 300 {
		result.Status = store.MediaStatusFailed
		result.Error = s.mediaUpstreamFailure(r, rec, in, "平台图像生成失败")
		return result, nil
	}
	uri, failure := antigravityImageResult(rec.body.Bytes())
	if uri == "" {
		result.Status = store.MediaStatusFailed
		result.Error = failure
		return result, nil
	}
	result.MediaURL, result.MediaType = uri, "image"
	return result, nil
}

func (antigravityMediaBackend) Refresh(context.Context, store.MediaJob) (mediagen.Result, error) {
	return mediagen.Result{}, fmt.Errorf("该任务不支持刷新")
}

// antigravityImageRequest 把一次生成翻成 Gemini GenerateContentRequest：提示词在前，参考图
// 依次作 inlineData；比例进 imageConfig.aspectRatio，分辨率（1k / 2k）进 imageSize。没带的参数
// 不带字段，由平台取缺省。
func antigravityImageRequest(in mediagen.Request) (map[string]any, error) {
	parts := []any{}
	if in.Prompt != "" {
		parts = append(parts, map[string]any{"text": in.Prompt})
	}
	for _, ref := range in.Inputs.ReferenceImages {
		mime, data, ok := splitImageDataURI(ref)
		if !ok {
			return nil, &mediagen.InvalidError{Msg: "该模型的参考图只收上传的图片，不收网址"}
		}
		parts = append(parts, map[string]any{"inlineData": map[string]any{"mimeType": mime, "data": data}})
	}
	imageConfig := map[string]any{}
	if v := in.Params.String("aspect_ratio"); v != "" {
		imageConfig["aspectRatio"] = v
	}
	if v := in.Params.String("resolution"); v != "" {
		imageConfig["imageSize"] = strings.ToUpper(v)
	}
	config := map[string]any{"responseModalities": []any{"IMAGE"}}
	if len(imageConfig) > 0 {
		config["imageConfig"] = imageConfig
	}
	return map[string]any{
		"contents":         []any{map[string]any{"role": "user", "parts": parts}},
		"generationConfig": config,
	}, nil
}

// splitImageDataURI 拆 data:image/<格式>;base64,<数据>；不是图像 data URI 时 ok 为假。
func splitImageDataURI(uri string) (mime, data string, ok bool) {
	rest, found := strings.CutPrefix(uri, "data:")
	if !found {
		return "", "", false
	}
	mime, data, found = strings.Cut(rest, ";base64,")
	if !found || !strings.HasPrefix(mime, "image/") || data == "" {
		return "", "", false
	}
	return mime, data, true
}

// antigravityImageResponse 只解出图需要的字段：thoughtSignature 与说明文本不进内存副本。
type antigravityImageResponse struct {
	Candidates []struct {
		FinishReason string `json:"finishReason"`
		Content      struct {
			Parts []struct {
				InlineData *struct {
					MimeType string `json:"mimeType"`
					Data     string `json:"data"`
				} `json:"inlineData"`
			} `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
	PromptFeedback struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
}

// antigravityImageResult 从 Code Assist 响应（{"response":{…}} 信封或 Gemini 本体）取第一张
// 内联图像，折成 data URI。没有图像时给出失败原因：只带平台的机读原因（blockReason /
// finishReason），模型的说明文本不进任务行。
func antigravityImageResult(body []byte) (string, string) {
	var env struct {
		Response *antigravityImageResponse `json:"response"`
	}
	if json.Unmarshal(body, &env) != nil {
		return "", "平台响应无法解析"
	}
	rsp := env.Response
	if rsp == nil {
		rsp = &antigravityImageResponse{}
		if json.Unmarshal(body, rsp) != nil {
			return "", "平台响应无法解析"
		}
	}
	reason := strings.TrimSpace(rsp.PromptFeedback.BlockReason)
	for _, c := range rsp.Candidates {
		for _, p := range c.Content.Parts {
			if d := p.InlineData; d != nil && d.Data != "" && strings.HasPrefix(d.MimeType, "image/") {
				return "data:" + d.MimeType + ";base64," + d.Data, ""
			}
		}
		if reason == "" {
			reason = strings.TrimSpace(c.FinishReason)
		}
	}
	if reason != "" {
		return "", formatMediaPlatformError(reason, "平台未返回图像", "平台未返回图像")
	}
	return "", "平台未返回图像"
}
