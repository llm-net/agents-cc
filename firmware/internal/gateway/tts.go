// tts.go 实现火山方舟 语音合成协议面（ark_tts）的入口：
//
//	POST /ark/api/v3/tts/unidirectional     合成并以分块流返回音频
//
// 首段 `/ark` 是火山方舟协议面的路径段，之后是豆包语音 V3 HTTP Chunked 单向流式的
// 官方路径尾段（按量站点 https://openspeech.bytedance.com/api/v3/tts/unidirectional）；
// 客户端把豆包语音 SDK 的 base_url 换成「设备地址 + /ark」即可。设备→厂商那一跳
// 按上游账户的端点根拼：方舟 Agent Plan 是 openspeech.bytedance.com/api/v3/plan
// （internal/upstream 的内置端点表）。这是 /ark 段里唯一不在方舟站点的协议。
//
// 与图像入口的差异都来自厂商报文形态：
//
//   - 模型不在报文里，在请求头 X-Api-Resource-Id（Agent Plan 的豆包语音合成 2.0
//     是 seed-tts-2.0）。设备按这个头选路、按来源改写成来源侧模型 ID——它就是
//     其他厂商面里「只改 model」的那个 model；缺头 400 missing_model；
//   - 请求体一个字节不改（没有 model 可改），只校验是合法 JSON；
//   - 鉴权：客户端照豆包语音的写法带 X-Api-Key（设备 Key），上游一跳换成账户
//     Key（Account.Authorize 按协议选 X-Api-Key）；
//   - 响应是 Transfer-Encoding: chunked 的逐行 JSON：音频块 {"code":0,"data":"<base64>"}、
//     句子时间戳 {"code":0,"sentence":…}，成功收尾 {"code":20000000,…,"usage":{"text_words":N}}，
//     其余 code>0 是厂商在 200 流里报的错。设备收到多少就立刻转多少（逐块 Flush），
//     响应头与字节原样，旁路逐行观测 code 与 usage；
//   - 计量要厂商的 text_words（计费字符数），而厂商只在请求头
//     X-Control-Require-Usage-Tokens-Return 声明了 text_words（或 *）时才在收尾帧
//     带 usage——设备在上游一跳**补上这个控制头**（客户端已带就只追加缺的那一项），
//     这是本面唯一代补的头：不补就没有计价量，每次合成都会以 0 元 + 估算入账。
//     客户端因此总会在收尾帧看到 usage 字段。
//
// §15.1：请求 / 响应体（文本、音频）不进日志、不进 reqInfo；观测只取 code 数字与
// usage 原文（纯数字对象），访问日志对 body 只记长度 / 哈希 / 类型。
package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/llm-net/llm-gate/firmware/internal/config"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/usage"
)

const (
	// arkTTSPath 是语音合成相对端点根的官方路径（端点根已含 /api/v3/plan）。
	arkTTSPath = "/tts/unidirectional"
	// ttsModelHeader 是豆包语音选模型的请求头（设备的 model）。
	ttsModelHeader = "X-Api-Resource-Id"
	// ttsUsageHeader 是豆包语音「收尾帧带用量」的控制头，ttsUsageTextWords 是其中的
	// 计费字符数标记。
	ttsUsageHeader    = "X-Control-Require-Usage-Tokens-Return"
	ttsUsageTextWords = "text_words"
	// ttsBodyLimit 是语音合成请求体上限：报文只有文本与参数，1 MiB 远超厂商的
	// 单次文本上限（超限厂商回 40402003），拦的是无界读内存。
	ttsBodyLimit = 1 << 20
	// ttsObserveLineLimit 是旁路观测解析的单行上限：音频块是长 base64 行，
	// 收尾帧与错误帧都是短行，超过它的行不解析、不缓存。
	ttsObserveLineLimit = 64 << 10
	// ttsCodeDone 是厂商「合成结束」的成功码；0 是中间帧，其余 > 0 是错误。
	ttsCodeDone = 20000000
)

// handleArkTTS 是 POST /ark/api/v3/tts/unidirectional 的入口（已过认证中间件）。
func (s *Server) handleArkTTS(w http.ResponseWriter, r *http.Request) {
	errStyle := entryErrorStyle(r)
	model := strings.TrimSpace(r.Header.Get(ttsModelHeader))
	if model == "" {
		errStyle(w, http.StatusBadRequest, "missing_model",
			"The X-Api-Resource-Id header is required and must name a model.")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, ttsBodyLimit))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeBodyTooLarge(w, errStyle, maxErr.Limit)
			return
		}
		errStyle(w, http.StatusBadRequest, "invalid_request_body", "Failed to read the request body.")
		return
	}
	if !json.Valid(body) {
		errStyle(w, http.StatusBadRequest, "invalid_request_body", "The request body is not valid JSON.")
		return
	}
	// 语音合成不估算：厂商 usage 拿不到就记 0 元 + estimated 标 + 告警（recordUsage）。
	info := beginEntry(r, usage.EntryTTS, model)
	if !s.admit(w, r, errStyle) {
		return
	}
	s.forwardArkTTS(w, r, info, body, model)
}

// forwardArkTTS 是过了准入闸之后的语音合成流程：选路、转发与用量观察。设备自己
// 发起的媒体生成（mediagen_vendor.go）在受理时已经过同一道闸，从这里进。
func (s *Server) forwardArkTTS(w http.ResponseWriter, r *http.Request, info *reqInfo, body []byte, model string) {
	errStyle := entryErrorStyle(r)
	cands, status := s.resolveRoute(r.Context(), model, store.ModelKindAudio, config.ProtocolArkTTS)
	switch status {
	case routeModelNotFound, routeProtocolMismatch:
		errStyle(w, http.StatusNotFound, "model_not_found",
			fmt.Sprintf("The model %q does not exist or you do not have access to it.", model))
		return
	case routeStoreError:
		errStyle(w, http.StatusInternalServerError, "internal_error", internalErrorMessage)
		return
	}
	s.forward(w, r, cands, forwardSpec{
		protocol: config.ProtocolArkTTS,
		path:     arkTTSPath,
		model:    model,
		body:     func(string) ([]byte, error) { return body, nil },
		header: func(h http.Header, c candidate) {
			h.Set(ttsModelHeader, c.modelID)
			h.Set(ttsUsageHeader, withTTSTextWords(h.Get(ttsUsageHeader)))
		},
		errStyle: errStyle,
		commit: func(w http.ResponseWriter, r *http.Request, resp *http.Response) {
			s.commitTTS(w, r, resp, info, model)
		},
	})
}

// withTTSTextWords 返回保证含 text_words 的用量控制头取值：空 → text_words；
// 已是 * 或已含 text_words → 原样；否则在末尾追加。
func withTTSTextWords(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ttsUsageTextWords
	}
	for _, part := range strings.Split(v, ",") {
		if p := strings.TrimSpace(part); p == "*" || p == ttsUsageTextWords {
			return v
		}
	}
	return v + "," + ttsUsageTextWords
}

// commitTTS 把选定来源的响应回写给客户端：状态码与响应头（除逐跳头）原样，响应体
// 逐块原样转发并即时 Flush。2xx 的流另经旁路观测器逐行取 code 与 usage；非 2xx
// 是厂商错误体，原样透传、不观测。进入本函数即视为已提交。
func (s *Server) commitTTS(w http.ResponseWriter, r *http.Request, resp *http.Response, info *reqInfo, model string) {
	defer resp.Body.Close()
	copyBackHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	var err error
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		obs := &ttsObserver{info: info}
		err = copyObserved(&flushWriter{w: w}, resp.Body, obs)
		obs.finish()
	} else {
		_, err = io.Copy(w, resp.Body)
	}
	if err != nil {
		if r.Context().Err() != nil {
			s.log.Info("客户端断开，转发终止（上游请求已取消）", "request_id", info.id, "model", model)
		} else {
			s.log.Warn("上游响应中途断流", "request_id", info.id, "model", model, "err", err.Error())
		}
	}
}

// copyObserved 把 src 逐块原样写到 dst，每块写出之后交给 obs 旁路观测。
func copyObserved(dst io.Writer, src io.Reader, obs *ttsObserver) error {
	buf := make([]byte, 32<<10)
	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr
			}
			obs.feed(buf[:n])
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

// ttsObserver 逐行观测语音合成的分块流。长行（音频块）既不解析也不缓存，
// 短行解析出 code 与 usage 记进 reqInfo：收尾帧的 usage 原文与厂商在流里报的
// 第一个错误码。
type ttsObserver struct {
	info *reqInfo
	line []byte
	skip bool // 当前行已超 ttsObserveLineLimit，丢到行尾
}

func (o *ttsObserver) feed(p []byte) {
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		chunk := p
		if i >= 0 {
			chunk = p[:i]
		}
		if !o.skip {
			if len(o.line)+len(chunk) > ttsObserveLineLimit {
				o.skip, o.line = true, o.line[:0]
			} else {
				o.line = append(o.line, chunk...)
			}
		}
		if i < 0 {
			return
		}
		o.endLine()
		p = p[i+1:]
	}
}

// finish 处理流末没有换行的最后一行。
func (o *ttsObserver) finish() { o.endLine() }

func (o *ttsObserver) endLine() {
	if !o.skip {
		o.parse(bytes.TrimSpace(o.line))
	}
	o.line, o.skip = o.line[:0], false
}

func (o *ttsObserver) parse(line []byte) {
	if len(line) == 0 || line[0] != '{' {
		return
	}
	var frame struct {
		Code  json.Number     `json:"code"`
		Usage json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(line, &frame) != nil {
		return
	}
	code, err := frame.Code.Int64()
	if err != nil {
		return
	}
	if code > 0 && code != ttsCodeDone && o.info.ttsFailCode == 0 {
		o.info.ttsFailCode = code
	}
	if len(frame.Usage) > 0 && frame.Usage[0] == '{' {
		o.info.ttsUsage = string(frame.Usage)
	}
}
