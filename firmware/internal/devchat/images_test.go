package devchat

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"reflect"
	"strings"
	"testing"
	"time"
)

func testImage(w, h int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{R: 220, G: 20, B: 60, A: 255})
		}
	}
	return img
}

func encodePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, testImage(w, h)); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func dataURI(mime string, data []byte) string {
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
}

// webpHeader 拼一个只有首块头的 WebP（尺寸解析与类型嗅探只看这些字节）。
func webpHeader(chunk string, payload []byte) []byte {
	b := []byte("RIFF\x00\x00\x00\x00WEBP" + chunk + "\x00\x00\x00\x00")
	return append(append(b, payload...), make([]byte, 16)...)
}

func TestDecodeImages(t *testing.T) {
	pngData := encodePNG(t, 3, 2)
	var jpg, gf bytes.Buffer
	if err := jpeg.Encode(&jpg, testImage(5, 4), nil); err != nil {
		t.Fatal(err)
	}
	if err := gif.Encode(&gf, testImage(7, 6), nil); err != nil {
		t.Fatal(err)
	}
	// VP8X：画布宽高各 24 位、存的是减一；VP8L：签名 0x2f 后 14 位宽减一、14 位高减一；VP8：起始码后 14 位宽、高。
	vp8x := webpHeader("VP8X", []byte{0, 0, 0, 0, 99, 0, 0, 49, 0, 0})
	vp8l := webpHeader("VP8L", []byte{0x2f, 0x09, 0x40, 0x06, 0x00})
	vp8 := webpHeader("VP8 ", []byte{0, 0, 0, 0x9d, 0x01, 0x2a, 0x40, 0x01, 0xf0, 0x00})

	// 声明的类型不作数：按内容嗅探。
	got, err := DecodeImages([]string{
		dataURI("image/png", pngData), dataURI("image/png", jpg.Bytes()), dataURI("image/gif", gf.Bytes()),
		dataURI("image/webp", vp8x), dataURI("image/webp", vp8l), dataURI("application/octet-stream", vp8),
	})
	if err != nil {
		t.Fatal(err)
	}
	type shape struct {
		mime string
		w, h int
	}
	var shapes []shape
	for _, img := range got {
		shapes = append(shapes, shape{img.MIME, img.Width, img.Height})
	}
	want := []shape{{"image/png", 3, 2}, {"image/jpeg", 5, 4}, {"image/gif", 7, 6}, {"image/webp", 100, 50}, {"image/webp", 10, 26}, {"image/webp", 320, 240}}
	if !reflect.DeepEqual(shapes, want) {
		t.Fatalf("解出 %+v，期望 %+v", shapes, want)
	}
	if !bytes.Equal(got[0].Data, pngData) {
		t.Fatal("图片字节应原样保留")
	}
	if imgs, err := DecodeImages(nil); err != nil || len(imgs) != 0 {
		t.Fatalf("没有图片：%v %v", imgs, err)
	}

	big := make([]byte, MaxImageBytes+1)
	copy(big, pngData)
	halfBig := make([]byte, MaxImageBytes)
	copy(halfBig, pngData)
	many := make([]string, MaxImages+1)
	for i := range many {
		many[i] = dataURI("image/png", pngData)
	}
	total := make([]string, MaxPromptImageBytes/MaxImageBytes+1)
	for i := range total {
		total[i] = dataURI("image/png", halfBig)
	}
	for name, c := range map[string]struct {
		uris []string
		msg  string
	}{
		"不是 data URI": {[]string{"https://example.com/a.png"}, "不是 base64 的 data URI"},
		"不是 base64":   {[]string{"data:image/png,abc"}, "不是 base64 的 data URI"},
		"base64 坏了":   {[]string{"data:image/png;base64,@@@@"}, "无法解码"},
		"不是图片":        {[]string{dataURI("image/png", []byte("<html><script>alert(1)</script>"))}, "不是 PNG、JPEG、GIF 或 WebP"},
		"SVG 不收":      {[]string{dataURI("image/svg+xml", []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`))}, "不是 PNG、JPEG、GIF 或 WebP"},
		"单张太大":        {[]string{dataURI("image/png", pngData), dataURI("image/png", big)}, "第 2 张图片超过 3.75 MiB"},
		"张数太多":        {many, "最多附 8 张图片"},
		"合计太大":        {total, "合计不能超过 16 MiB"},
	} {
		_, err := DecodeImages(c.uris)
		var de *Error
		if !errors.As(err, &de) || de.Code != CodeInvalidInput || !strings.Contains(de.Msg, c.msg) {
			t.Fatalf("%s：%v", name, err)
		}
	}
}

func TestClaudeTurnWithImages(t *testing.T) {
	p := newFakeProc()
	s := claudeStart(t, p, "")
	img := Image{MIME: "image/png", Data: encodePNG(t, 2, 2)}
	// 正文 + 两张图：正文块在前，图片按 base64 块随后。
	sink := &recSink{}
	res := make(chan claudeRunResult, 1)
	go func() {
		out, err := s.Run(context.Background(), Prompt{Text: "看看这张图", Images: []Image{img, img}}, sink)
		res <- claudeRunResult{out, err}
	}()
	m := p.Recv(t)
	msg, _ := m["message"].(map[string]any)
	content, _ := msg["content"].([]any)
	b64 := base64.StdEncoding.EncodeToString(img.Data)
	wantBlock := map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": b64}}
	if len(content) != 3 || !reflect.DeepEqual(content[0], map[string]any{"type": "text", "text": "看看这张图"}) ||
		!reflect.DeepEqual(content[1], wantBlock) || !reflect.DeepEqual(content[2], wantBlock) {
		t.Fatalf("content 块：%v", content)
	}
	// 正文相同、图片张数不同的回显不是这一轮的（比如上个进程留下的同名指令）。
	p.Send(t, map[string]any{"type": "user", "parent_tool_use_id": nil, "message": map[string]any{"role": "user", "content": []any{content[0]}}})
	p.Send(t, claudeAssistant(map[string]any{"type": "text", "text": "不属于这一轮"}))
	p.Send(t, map[string]any{"type": "user", "parent_tool_use_id": nil, "isReplay": true, "message": msg})
	p.Send(t, claudeAssistant(map[string]any{"type": "text", "text": "红色的方块。"}))
	p.Send(t, map[string]any{"type": "result", "subtype": "success", "is_error": false, "session_id": "sess-img"})
	r := claudeWait(t, res)
	if r.out.Status != OutcomeCompleted || !reflect.DeepEqual(sink.messages, []string{"红色的方块。"}) {
		t.Fatalf("结局 %+v，正文 %v", r.out, sink.messages)
	}

	// 只有图片：不发空正文块，回显按张数认。
	sink = &recSink{}
	go func() {
		out, err := s.Run(context.Background(), Prompt{Images: []Image{img}}, sink)
		res <- claudeRunResult{out, err}
	}()
	m = p.Recv(t)
	msg, _ = m["message"].(map[string]any)
	if content, _ = msg["content"].([]any); len(content) != 1 || !reflect.DeepEqual(content[0], wantBlock) {
		t.Fatalf("只有图片的 content 块：%v", content)
	}
	// 工具结果（正文也为空）不能当成回显。
	p.Send(t, claudeToolResult("t1", "x", false))
	p.Send(t, claudeAssistant(map[string]any{"type": "text", "text": "不属于这一轮"}))
	p.Send(t, map[string]any{"type": "user", "parent_tool_use_id": nil, "message": msg})
	p.Send(t, claudeAssistant(map[string]any{"type": "text", "text": "一张图。"}))
	p.Send(t, map[string]any{"type": "result", "subtype": "success", "is_error": false, "session_id": "sess-img"})
	if r = claudeWait(t, res); r.out.Status != OutcomeCompleted || !reflect.DeepEqual(sink.messages, []string{"一张图。"}) {
		t.Fatalf("结局 %+v，正文 %v", r.out, sink.messages)
	}
}

func TestCodexTurnWithImages(t *testing.T) {
	p, s, _ := codexStartTest(t, "")
	img := Image{MIME: "image/jpeg", Data: []byte{0xff, 0xd8, 0xff, 0xe0}}
	for _, c := range []struct {
		p    Prompt
		want []any
	}{
		{Prompt{Text: "照着改", Images: []Image{img}}, []any{
			map[string]any{"type": "text", "text": "照着改", "text_elements": []any{}},
			map[string]any{"type": "image", "url": "data:image/jpeg;base64,/9j/4A=="},
		}},
		{Prompt{Images: []Image{img}}, []any{map[string]any{"type": "image", "url": "data:image/jpeg;base64,/9j/4A=="}}},
	} {
		ch := make(chan codexRunResult, 1)
		go func() {
			out, err := s.Run(context.Background(), c.p, &recSink{})
			ch <- codexRunResult{out, err}
		}()
		m := p.Recv(t)
		if m["method"] != "turn/start" || !reflect.DeepEqual(m["params"].(map[string]any)["input"], c.want) {
			t.Fatalf("turn/start：%v", m)
		}
		p.Send(t, codexReply(m["id"], map[string]any{"turn": map[string]any{"id": "turn-1", "status": "inProgress", "items": []any{}}}))
		p.Send(t, codexNotif("turn/completed", map[string]any{"threadId": "th-1", "turn": map[string]any{"id": "turn-1", "status": "completed"}}))
		if out := codexWaitRun(t, ch); out.Status != OutcomeCompleted {
			t.Fatalf("结局 %+v", out)
		}
	}
}

func TestGrokTurnWithImages(t *testing.T) {
	p := newFakeProc()
	s := grokStart(t, p)
	img := Image{MIME: "image/webp", Data: []byte("RIFF")}
	for _, c := range []struct {
		p    Prompt
		want []any
	}{
		{Prompt{Text: "这是什么", Images: []Image{img}}, []any{
			map[string]any{"type": "text", "text": "这是什么"},
			map[string]any{"type": "image", "mimeType": "image/webp", "data": "UklGRg=="},
		}},
		{Prompt{Images: []Image{img}}, []any{map[string]any{"type": "image", "mimeType": "image/webp", "data": "UklGRg=="}}},
	} {
		ch := make(chan grokRunResult, 1)
		go func() {
			o, err := s.Run(context.Background(), c.p, &recSink{})
			ch <- grokRunResult{o, err}
		}()
		m := grokRecv(t, p, "session/prompt")
		if want := map[string]any{"sessionId": grokSID, "prompt": c.want}; !reflect.DeepEqual(grokParams(m), want) {
			t.Fatalf("session/prompt 参数 %v", grokParams(m))
		}
		grokReply(t, p, m, map[string]any{"stopReason": "end_turn"})
		select {
		case r := <-ch:
			if r.err != nil || r.o.Status != OutcomeCompleted {
				t.Fatalf("结局 %+v %v", r.o, r.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Run 未返回")
		}
	}
}
