package mediagen

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/llm-net/llm-gate/firmware/internal/store"
)

// 语音合成的能力基线：提示词就是文本且必填、没有媒体输入、音色必选，参数按表收成类型化值。
func TestArkTTSFamilyNormalize(t *testing.T) {
	m, ok := FamilyModel(BackendArkTTS, "seed-tts-2.0")
	if !ok || m.Kind != store.ModelKindAudio || m.Billing != BillingMetered {
		t.Fatalf("FamilyModel(ark_tts) = %+v / %v", m, ok)
	}
	base := Submission{Model: m.ID, Prompt: "你好"}

	_, _, err := Normalize(m, base)
	wantInvalid(t, err, "缺少参数 speaker")

	noText := base
	noText.Prompt, noText.Params = " ", map[string]any{"speaker": "zh_female_vv_uranus_bigtts"}
	_, _, err = Normalize(m, noText)
	wantInvalid(t, err, "提示词不能为空")

	withImage := base
	withImage.Params = map[string]any{"speaker": "zh_female_vv_uranus_bigtts"}
	withImage.Inputs = Inputs{ReferenceImages: []string{"https://example.com/a.png"}}
	_, _, err = Normalize(m, withImage)
	wantInvalid(t, err, "不接受参考图")

	good := base
	good.Params = map[string]any{"speaker": "ZH_FEMALE_VV_URANUS_BIGTTS", "format": "ogg_opus", "sample_rate": json.Number("24000"), "speech_rate": 20, "loudness_rate": -10}
	_, params, err := Normalize(m, good)
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if params.String("speaker") != "zh_female_vv_uranus_bigtts" || params.String("format") != "ogg_opus" {
		t.Fatalf("params = %+v", params)
	}
	if n, ok := params.Int("speech_rate"); !ok || n != 20 {
		t.Fatalf("speech_rate = %v / %v", n, ok)
	}
	if n, ok := params.Int("sample_rate"); !ok || n != 24000 {
		t.Fatalf("sample_rate = %v / %v", n, ok)
	}

	bad := base
	bad.Params = map[string]any{"speaker": "zh_female_vv_uranus_bigtts", "format": "pcm"}
	_, _, err = Normalize(m, bad)
	wantInvalid(t, err, "不支持取值 pcm")
}

func TestAudioMediaTypes(t *testing.T) {
	for _, c := range []struct{ ct, kind, want string }{
		{"audio/mpeg", store.ModelKindAudio, "mp3"},
		{"audio/ogg", store.ModelKindAudio, "ogg"},
		{"", store.ModelKindAudio, "mp3"},
		{"", store.ModelKindImage, "png"},
	} {
		if got := mediaExt(c.ct, c.kind); got != c.want {
			t.Errorf("mediaExt(%q, %s) = %s, want %s", c.ct, c.kind, got, c.want)
		}
	}
	for ext, prefix := range map[string]string{".mp3": "audio/", ".ogg": "audio/", ".mp4": "video/mp4", ".png": "image/png"} {
		if got := contentTypeByExt(ext); !strings.HasPrefix(got, prefix) {
			t.Errorf("contentTypeByExt(%s) = %s, want %s…", ext, got, prefix)
		}
	}
	if got := contentTypeByExt(".bin"); got != "application/octet-stream" {
		t.Errorf("contentTypeByExt(.bin) = %s", got)
	}
}
