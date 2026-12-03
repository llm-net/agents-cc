package devchat

// 指令附图：页面以 data URI 提交，设备解码、按内容嗅探类型、限量，再以各 CLI 协议自带的图片块内联
// 交给它（Claude stream-json 的 image 块、Codex app-server 的 image 输入、Grok ACP 的 image 内容块），
// 与在终端里往输入框贴图同效；节点上不落文件。设备另把图片存进 devchat_images，时间线的指令气泡按
// id 引用它显示。

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"image"
	_ "image/gif" // DecodeConfig 认 GIF
	_ "image/jpeg"
	_ "image/png"
	"net/http"
	"strings"
)

const (
	// MaxImages 是一条指令最多附的图片数。
	MaxImages = 8
	// MaxImageBytes 是单张图片解码后的上限：base64 之后正好 5 MiB，Anthropic 单张 5 MB 的上限按原始字节
	// 还是 base64 长度算都不会超；页面在附图时就把大图缩到这以内。
	MaxImageBytes = 5 << 20 * 3 / 4
	// MaxPromptImageBytes 是一条指令全部图片解码后的合计上限。
	MaxPromptImageBytes = 16 << 20
	// MaxTextBytes 是指令正文的上限。
	MaxTextBytes = 1 << 20
)

// imageTypes 是三种 CLI 都认的图片类型（按内容嗅探）。
var imageTypes = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}

// DecodeImages 把页面提交的 data URI 解成图片：类型按内容嗅探（声明的类型不作数），只收 PNG、JPEG、
// GIF、WebP；张数、单张与合计大小超限都答 invalid_input。
func DecodeImages(uris []string) ([]Image, error) {
	if len(uris) > MaxImages {
		return nil, &Error{Code: CodeInvalidInput, Msg: fmt.Sprintf("一条指令最多附 %d 张图片", MaxImages)}
	}
	out := make([]Image, 0, len(uris))
	total := 0
	for i, uri := range uris {
		head, payload, ok := strings.Cut(uri, ",")
		if !ok || !strings.HasPrefix(head, "data:") || !strings.HasSuffix(head, ";base64") {
			return nil, &Error{Code: CodeInvalidInput, Msg: fmt.Sprintf("第 %d 张图片不是 base64 的 data URI", i+1)}
		}
		if base64.StdEncoding.DecodedLen(len(payload)) > MaxImageBytes+3 {
			return nil, imageTooLarge(i)
		}
		data, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			return nil, &Error{Code: CodeInvalidInput, Msg: fmt.Sprintf("第 %d 张图片的 base64 无法解码", i+1)}
		}
		if len(data) > MaxImageBytes {
			return nil, imageTooLarge(i)
		}
		if total += len(data); total > MaxPromptImageBytes {
			return nil, &Error{Code: CodeInvalidInput, Msg: fmt.Sprintf("一条指令的图片合计不能超过 %d MiB", MaxPromptImageBytes>>20)}
		}
		mime := http.DetectContentType(data)
		if !imageTypes[mime] {
			return nil, &Error{Code: CodeInvalidInput, Msg: fmt.Sprintf("第 %d 张图片不是 PNG、JPEG、GIF 或 WebP", i+1)}
		}
		w, h := imageSize(mime, data)
		out = append(out, Image{MIME: mime, Data: data, Width: w, Height: h})
	}
	return out, nil
}

func imageTooLarge(i int) error {
	return &Error{Code: CodeInvalidInput, Msg: fmt.Sprintf("第 %d 张图片超过 %.2f MiB", i+1, float64(MaxImageBytes)/(1<<20))}
}

// imageSize 读像素尺寸；读不出时为 0。WebP 标准库不认，按容器头自己读。
func imageSize(mime string, data []byte) (int, int) {
	if mime == "image/webp" {
		return webpSize(data)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0
	}
	return cfg.Width, cfg.Height
}

// webpSize 从 RIFF 头读 WebP 的画布尺寸：VP8X（扩展）、VP8L（无损）或 VP8（有损）三种首块。
func webpSize(b []byte) (int, int) {
	if len(b) < 30 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WEBP" {
		return 0, 0
	}
	d := b[20:]
	switch string(b[12:16]) {
	case "VP8X":
		w := int(d[4]) | int(d[5])<<8 | int(d[6])<<16
		h := int(d[7]) | int(d[8])<<8 | int(d[9])<<16
		return w + 1, h + 1
	case "VP8L":
		if d[0] != 0x2f {
			return 0, 0
		}
		bits := binary.LittleEndian.Uint32(d[1:5])
		return int(bits&0x3fff) + 1, int(bits>>14&0x3fff) + 1
	case "VP8 ":
		if d[3] != 0x9d || d[4] != 0x01 || d[5] != 0x2a {
			return 0, 0
		}
		return int(binary.LittleEndian.Uint16(d[6:8]) & 0x3fff), int(binary.LittleEndian.Uint16(d[8:10]) & 0x3fff)
	}
	return 0, 0
}

// dataURI 是图片的 data URI（Codex 的 image 输入要 URL）。
func (img Image) dataURI() string {
	return "data:" + img.MIME + ";base64," + base64.StdEncoding.EncodeToString(img.Data)
}

// base64Data 是图片的 base64 正文（Claude、Grok 的图片块）。
func (img Image) base64Data() string { return base64.StdEncoding.EncodeToString(img.Data) }
