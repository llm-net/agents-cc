// tts_test.go 是火山方舟 语音合成协议面（ark_tts）的验收：客户端 POST
// /ark/api/v3/tts/unidirectional 的假上游全链路——请求体一个字节不改、模型经
// X-Api-Resource-Id 改写为来源侧 ID、凭证换成上游 Key 的 X-Api-Key、补 usage 控制头；
// 分块流逐字节透传（含超过观测上限的长音频行）、响应头原样；按收尾帧 text_words
// 计量、200 流里的厂商错误按失败记、缺 usage 打估算标；非 2xx 保真透传；缺模型头 /
// 非法 JSON / 超限体的自产错误；kind 闸门双向；无厂商段 404；方舟按量来源不服务本面。
//
// 编排沿 images_test.go：httptest 假上游以真实类型 ark_plan + base_url 覆盖挂进目录，
// 断言"客户端看到什么"与"厂商收到什么"。
package gateway_test

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/llm-net/llm-gate/firmware/internal/config"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/usage"
)

const (
	ttsPath        = "/ark/api/v3/tts/unidirectional"
	ttsModel       = "seed-tts-2.0"
	ttsUpstreamID  = "seed-tts-2.0-src"
	ttsUpstreamKey = "ark-plan-tts-key-not-real"
	ttsPricing     = `{"ark_tts_char":3000000}`
	ttsBody        = `{"req_params":{"text":"你好，<世界>&朋友","speaker":"zh_female_vv_uranus_bigtts",` +
		`"audio_params":{"format":"mp3","sample_rate":24000}}}`
	ttsAudioLine = `{"code":0,"message":"","data":"SUQzBAAAAAAAI1RTU0UAAAAPAAADTGF2ZjU4Ljc2LjEwMAAAAAAAAAAAAAAA"}` + "\n"
	ttsDoneLine  = `{"code":20000000,"message":"ok","data":null,"usage":{"text_words":12}}` + "\n"
)

// ttsCall 是假上游记下的一次请求。
type ttsCall struct {
	method, path string
	header       http.Header
	body         []byte
}

// ttsUpstream 是记录每次请求（方法 + 路径 + 头 + 体）的假豆包语音上游。
type ttsUpstream struct {
	url   string
	mu    sync.Mutex
	calls []ttsCall
}

func newTTSUpstream(t *testing.T, respond http.HandlerFunc) *ttsUpstream {
	t.Helper()
	u := &ttsUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.calls = append(u.calls, ttsCall{r.Method, r.URL.Path, r.Header.Clone(), b})
		u.mu.Unlock()
		respond(w, r)
	}))
	t.Cleanup(srv.Close)
	// base_url 覆盖代替 https://openspeech.bytedance.com/api/v3/plan：网关应打 {base}/tts/unidirectional。
	u.url = srv.URL + "/api/v3/plan"
	return u
}

func (u *ttsUpstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.calls)
}

func (u *ttsUpstream) call(t *testing.T, i int) ttsCall {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if i >= len(u.calls) {
		t.Fatalf("上游只收到 %d 次请求，取不到第 %d 次", len(u.calls), i)
	}
	return u.calls[i]
}

// streamReply 按行分块写出并逐行 Flush（厂商的 chunked 逐行 JSON 形态）。
func streamReply(status int, lines ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Tt-Logid", "20260928TTSLOGID")
		w.WriteHeader(status)
		for _, l := range lines {
			io.WriteString(w, l)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
	}
}

// ttsAuth 是客户端照豆包语音写法的请求头：设备 Key 走 X-Api-Key，模型走 X-Api-Resource-Id。
func ttsAuth(model string) map[string]string {
	return map[string]string{
		"X-Api-Key":         testKey,
		"X-Api-Resource-Id": model,
		"Content-Type":      "application/json",
	}
}

// newTTSEnv 装配语音合成用例环境：一个 kind=audio 模型挂在 ark_plan 假上游上
// （来源侧 ID 与设备名不同，改写可证），目录价 3 元 / 万字符，接假计量出口。
func newTTSEnv(t *testing.T, respond http.HandlerFunc) (*routeEnv, *ttsUpstream, *fakeMeter) {
	t.Helper()
	e := newRouteEnv(t)
	up := newTTSUpstream(t, respond)
	upID := dbUpstream(t, e.st, "ark-plan-tts", config.UpstreamArkPlan, ttsUpstreamKey, up.url)
	modelID := dbKindModel(t, e.st, ttsModel, store.ModelKindAudio)
	if err := e.st.SetModelPricing(t.Context(), modelID, ttsPricing); err != nil {
		t.Fatalf("SetModelPricing: %v", err)
	}
	dbSource(t, e.st, modelID, upID, ttsUpstreamID, 100)
	fm := &fakeMeter{}
	e.srv.EnableMetering(fm)
	return e, up, fm
}

// ttsCost 按账本同一个换算点折算一笔语音合成样本的金额。
func ttsCost(t *testing.T, s usage.Sample) int64 {
	t.Helper()
	p, err := usage.ParsePricing(s.Pricing)
	if err != nil {
		t.Fatalf("ParsePricing(%q): %v", s.Pricing, err)
	}
	return usage.Cost(p, usage.Measure{Kind: s.Kind, Entry: s.Entry, UpstreamType: s.UpstreamType, TaskUsage: s.TaskUsage})
}

// TestTTSFullPath：请求体字节保真、模型头改写为来源侧 ID、凭证换成上游 X-Api-Key、
// 补 usage 控制头、其余业务头原样；上游路径是端点根 + /tts/unidirectional；
// 响应体与响应头原样到达客户端，上游身份不泄露。
func TestTTSFullPath(t *testing.T) {
	e, up, fm := newTTSEnv(t, streamReply(http.StatusOK, ttsAudioLine, ttsDoneLine))

	h := ttsAuth(ttsModel)
	h["X-Api-Request-Id"] = "req-uuid-1"
	w := do(e.h, "POST", ttsPath, h, ttsBody)
	if w.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200；body: %s", w.Code, w.Body.String())
	}
	if got, want := w.Body.String(), ttsAudioLine+ttsDoneLine; got != want {
		t.Errorf("响应体未逐字节透传：\n got %q\nwant %q", got, want)
	}
	if got := w.Header().Get("X-Tt-Logid"); got != "20260928TTSLOGID" {
		t.Errorf("X-Tt-Logid = %q，期望原样透传", got)
	}
	for _, leak := range []string{ttsUpstreamID, "ark-plan-tts", ttsUpstreamKey} {
		if strings.Contains(w.Body.String(), leak) {
			t.Errorf("响应泄露了上游侧信息 %q", leak)
		}
	}

	if up.count() != 1 {
		t.Fatalf("上游收到 %d 次请求，期望 1", up.count())
	}
	c := up.call(t, 0)
	if c.method != http.MethodPost || c.path != "/api/v3/plan/tts/unidirectional" {
		t.Errorf("上游请求 = %s %s，期望 POST /api/v3/plan/tts/unidirectional", c.method, c.path)
	}
	if string(c.body) != ttsBody {
		t.Errorf("上游请求体被改动：\n got %s\nwant %s", c.body, ttsBody)
	}
	if got := c.header.Get("X-Api-Key"); got != ttsUpstreamKey {
		t.Errorf("上游 X-Api-Key = %q，期望上游 Key", got)
	}
	if vs := c.header.Values("X-Api-Key"); len(vs) != 1 {
		t.Errorf("上游 X-Api-Key 有 %d 个取值（%q），客户端 Key 不得并排外传", len(vs), vs)
	}
	if got := c.header.Get("Authorization"); got != "" {
		t.Errorf("上游不该收到 Authorization，实际 %q", got)
	}
	if got := c.header.Get("X-Api-Resource-Id"); got != ttsUpstreamID {
		t.Errorf("上游 X-Api-Resource-Id = %q，期望改写为来源侧 ID %q", got, ttsUpstreamID)
	}
	if got := c.header.Get("X-Control-Require-Usage-Tokens-Return"); got != "text_words" {
		t.Errorf("上游 usage 控制头 = %q，期望补 text_words", got)
	}
	if got := c.header.Get("X-Api-Request-Id"); got != "req-uuid-1" {
		t.Errorf("业务头 X-Api-Request-Id = %q，期望原样透传", got)
	}

	s := fm.only(t)
	if s.Entry != usage.EntryTTS || s.Kind != store.ModelKindAudio || s.ModelName != ttsModel {
		t.Errorf("样本维度 entry=%q kind=%q model=%q，期望 tts/audio/%s", s.Entry, s.Kind, s.ModelName, ttsModel)
	}
	if s.Status != http.StatusOK || s.Estimated || s.TaskUsage.TextWords != 12 || s.Pricing != ttsPricing {
		t.Errorf("样本 = %+v，期望 200、非估算、text_words 12、目录价原文", s)
	}
	if got := ttsCost(t, s); got != 12*3000000/10000 {
		t.Errorf("金额 = %d 微元，期望 %d", got, 12*3000000/10000)
	}
}

// TestTTSUsageHeaderMerge：客户端自带的 usage 控制头已含 * 或 text_words 时一字不动，
// 否则只在末尾追加 text_words。
func TestTTSUsageHeaderMerge(t *testing.T) {
	for _, tc := range []struct{ client, want string }{
		{"*", "*"},
		{"text_words", "text_words"},
		{"foo", "foo,text_words"},
		{"foo, text_words", "foo, text_words"},
	} {
		t.Run(tc.client, func(t *testing.T) {
			e, up, _ := newTTSEnv(t, streamReply(http.StatusOK, ttsDoneLine))
			h := ttsAuth(ttsModel)
			h["X-Control-Require-Usage-Tokens-Return"] = tc.client
			if w := do(e.h, "POST", ttsPath, h, ttsBody); w.Code != http.StatusOK {
				t.Fatalf("状态码 = %d；body: %s", w.Code, w.Body.String())
			}
			c := up.call(t, 0)
			if got := c.header.Values("X-Control-Require-Usage-Tokens-Return"); len(got) != 1 || got[0] != tc.want {
				t.Errorf("上游 usage 控制头 = %q，期望恰好 [%q]", got, tc.want)
			}
		})
	}
}

// TestTTSStreamLongLines：超过观测上限（64 KiB）的长音频行既原样到达客户端，
// 也不妨碍其后收尾帧的 usage 被观测到。
func TestTTSStreamLongLines(t *testing.T) {
	long := `{"code":0,"message":"","data":"` + strings.Repeat("QUJD", 40<<10) + `"}` + "\n" // 160 KiB
	lines := []string{ttsAudioLine, long, `{"code":0,"message":"","data":null,"sentence":{"text":"你好"}}` + "\n", ttsDoneLine}
	e, _, fm := newTTSEnv(t, streamReply(http.StatusOK, lines...))

	w := do(e.h, "POST", ttsPath, ttsAuth(ttsModel), ttsBody)
	if w.Code != http.StatusOK {
		t.Fatalf("状态码 = %d；body 前 200 字节: %.200s", w.Code, w.Body.String())
	}
	if !bytes.Equal(w.Body.Bytes(), []byte(strings.Join(lines, ""))) {
		t.Errorf("长流未逐字节透传（got %d 字节，want %d）", w.Body.Len(), len(strings.Join(lines, "")))
	}
	s := fm.only(t)
	if s.TaskUsage.TextWords != 12 || s.Estimated {
		t.Errorf("样本 text_words=%d estimated=%v，期望 12 / false", s.TaskUsage.TextWords, s.Estimated)
	}
}

// TestTTSVendorErrorInStream：厂商在 200 流里报错（无 usage）——客户端照样拿到原字节与 200，
// 账本按失败记（502）、不打估算标、不计金额。
func TestTTSVendorErrorInStream(t *testing.T) {
	errLine := `{"code":45000000,"message":"quota exceeded for types: concurrency"}` + "\n"
	e, _, fm := newTTSEnv(t, streamReply(http.StatusOK, errLine))

	w := do(e.h, "POST", ttsPath, ttsAuth(ttsModel), ttsBody)
	if w.Code != http.StatusOK || w.Body.String() != errLine {
		t.Fatalf("客户端看到 %d %q，期望 200 + 原样错误行", w.Code, w.Body.String())
	}
	s := fm.only(t)
	if s.Status != http.StatusBadGateway || s.Estimated || s.TaskUsage.TextWords != 0 {
		t.Errorf("样本 status=%d estimated=%v text_words=%d，期望 502/false/0", s.Status, s.Estimated, s.TaskUsage.TextWords)
	}
	if got := ttsCost(t, s); got != 0 {
		t.Errorf("金额 = %d，期望 0", got)
	}
}

// TestTTSMissingUsage：流在音频块之后结束、没有收尾帧——记 0 元并打估算标。
func TestTTSMissingUsage(t *testing.T) {
	e, _, fm := newTTSEnv(t, streamReply(http.StatusOK, ttsAudioLine, ttsAudioLine))

	if w := do(e.h, "POST", ttsPath, ttsAuth(ttsModel), ttsBody); w.Code != http.StatusOK {
		t.Fatalf("状态码 = %d；body: %s", w.Code, w.Body.String())
	}
	s := fm.only(t)
	if s.Status != http.StatusOK || !s.Estimated || s.TaskUsage.TextWords != 0 {
		t.Errorf("样本 status=%d estimated=%v text_words=%d，期望 200/true/0", s.Status, s.Estimated, s.TaskUsage.TextWords)
	}
	if got := ttsCost(t, s); got != 0 {
		t.Errorf("金额 = %d，期望 0", got)
	}
}

// TestTTSUpstreamErrorPassthrough：上游非 2xx 的错误体与状态码原样透出，不改写。
func TestTTSUpstreamErrorPassthrough(t *testing.T) {
	const errBody = `{"header":{"reqid":"r-1","code":45000010,"message":"Invalid X-Api-Key"}}`
	e, _, fm := newTTSEnv(t, jsonReply(http.StatusUnauthorized, errBody))

	w := do(e.h, "POST", ttsPath, ttsAuth(ttsModel), ttsBody)
	if w.Code != http.StatusUnauthorized || w.Body.String() != errBody {
		t.Fatalf("客户端看到 %d %q，期望 401 + 原样错误体", w.Code, w.Body.String())
	}
	if s := fm.only(t); s.Status != http.StatusUnauthorized || s.Estimated {
		t.Errorf("样本 status=%d estimated=%v，期望 401 / false", s.Status, s.Estimated)
	}
}

// TestTTSEntryErrors：网关自产错误——缺模型头 400 missing_model、非法 JSON 400、
// 超过 1 MiB 413；全部一个字节不打上游。
func TestTTSEntryErrors(t *testing.T) {
	e, up, _ := newTTSEnv(t, streamReply(http.StatusOK, ttsDoneLine))

	noModel := ttsAuth(ttsModel)
	delete(noModel, "X-Api-Resource-Id")
	big := `{"req_params":{"text":"` + strings.Repeat("字", 400<<10) + `"}}` // > 1 MiB
	for _, tc := range []struct {
		name   string
		header map[string]string
		body   string
		status int
		code   string
	}{
		{"缺模型头", noModel, ttsBody, http.StatusBadRequest, "missing_model"},
		{"空模型头", ttsAuth("  "), ttsBody, http.StatusBadRequest, "missing_model"},
		{"非法 JSON", ttsAuth(ttsModel), `{"req_params":`, http.StatusBadRequest, "invalid_request_body"},
		{"超限体", ttsAuth(ttsModel), big, http.StatusRequestEntityTooLarge, "request_too_large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := do(e.h, "POST", ttsPath, tc.header, tc.body)
			if w.Code != tc.status {
				t.Fatalf("状态码 = %d，期望 %d；body: %s", w.Code, tc.status, w.Body.String())
			}
			if _, code, _ := decodeError(t, w); code != tc.code {
				t.Errorf("error.code = %q，期望 %q", code, tc.code)
			}
		})
	}
	if w := do(e.h, "POST", ttsPath, map[string]string{"X-Api-Resource-Id": ttsModel}, ttsBody); w.Code != http.StatusUnauthorized {
		t.Errorf("无凭证状态码 = %d，期望 401", w.Code)
	}
	if up.count() != 0 {
		t.Errorf("自产错误打了上游 %d 次", up.count())
	}
}

// TestTTSKindGate：kind 闸门双向——文本 / 未知模型进语音入口、语音模型进文本入口，
// 一律 404 model_not_found，且不拨上游。
func TestTTSKindGate(t *testing.T) {
	e, up, _ := newTTSEnv(t, streamReply(http.StatusOK, ttsDoneLine))
	upDead := dbUpstream(t, e.st, "text-up", config.UpstreamMock, "k-text", deadURL)
	dbSource(t, e.st, dbModel(t, e.st, "plain-text"), upDead, "", 100)

	for _, tc := range []struct {
		name, path, model, body string
		header                  map[string]string
	}{
		{"文本模型进语音入口", ttsPath, "plain-text", ttsBody, ttsAuth("plain-text")},
		{"未知模型进语音入口", ttsPath, "no-such", ttsBody, ttsAuth("no-such")},
		{"语音模型进 chat", "/v1/chat/completions", ttsModel,
			fmt.Sprintf(`{"model":%q,"messages":[]}`, ttsModel), chatAuth},
		{"语音模型进图像入口", "/ark/api/v3/images/generations", ttsModel,
			fmt.Sprintf(`{"model":%q,"prompt":"p"}`, ttsModel), chatAuth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := do(e.h, "POST", tc.path, tc.header, tc.body)
			if w.Code != http.StatusNotFound {
				t.Fatalf("状态码 = %d，期望 404；body: %s", w.Code, w.Body.String())
			}
			if _, code, _ := decodeError(t, w); code != "model_not_found" {
				t.Errorf("error.code = %q，期望 model_not_found", code)
			}
		})
	}
	if up.count() != 0 {
		t.Errorf("kind 闸门之外打了上游 %d 次", up.count())
	}
}

// TestTTSFaceSegmentRequired：无 /ark 段的官方路径不是入口——404 且厂商侧零请求。
func TestTTSFaceSegmentRequired(t *testing.T) {
	e, up, _ := newTTSEnv(t, streamReply(http.StatusOK, ttsDoneLine))
	for _, path := range []string{"/api/v3/tts/unidirectional", "/api/v3/plan/tts/unidirectional", "/ark/api/v3/plan/tts/unidirectional"} {
		if w := do(e.h, "POST", path, ttsAuth(ttsModel), ttsBody); w.Code != http.StatusNotFound {
			t.Errorf("POST %s 状态码 = %d，期望 404", path, w.Code)
		}
	}
	if up.count() != 0 {
		t.Errorf("无段 / 非入口路径打到了厂商 %d 次", up.count())
	}
}

// TestTTSArkPayAsYouGoNotServed：方舟按量（ark）没有语音合成端点，挂在它上面的来源
// 不进候选——只有这条来源时 404，且不拨号。
func TestTTSArkPayAsYouGoNotServed(t *testing.T) {
	e := newRouteEnv(t)
	up := newTTSUpstream(t, streamReply(http.StatusOK, ttsDoneLine))
	upID := dbUpstream(t, e.st, "ark-paygo", config.UpstreamArk, "ark-key-not-real", up.url)
	dbSource(t, e.st, dbKindModel(t, e.st, ttsModel, store.ModelKindAudio), upID, "", 100)

	w := do(e.h, "POST", ttsPath, ttsAuth(ttsModel), ttsBody)
	if w.Code != http.StatusNotFound {
		t.Fatalf("状态码 = %d，期望 404；body: %s", w.Code, w.Body.String())
	}
	if up.count() != 0 {
		t.Errorf("按量来源被拨号 %d 次", up.count())
	}
}
