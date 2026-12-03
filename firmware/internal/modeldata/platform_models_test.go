package modeldata

import (
	"maps"
	"slices"
	"testing"

	"github.com/llm-net/llm-gate/firmware/internal/platformcatalog"
)

func TestBuildOpenCodeModelProtocols(t *testing.T) {
	for _, tc := range []struct {
		name       string
		interfaces []string
		want       []string
	}{
		{"Chat", []string{"openai_chat"}, []string{"openai_chat"}},
		{"多个协议面", []string{"openai_chat", "openai_responses", "anthropic_messages", "gemini_generate_content"}, []string{"openai_chat", "openai_responses", "anthropic_messages"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := fixture(t)
			in.Providers["opencode"] = Provider{
				ID: "opencode", Sources: []ProviderSource{{ID: "models", Purpose: "models", URL: "https://opencode.ai/docs/go/"}},
			}
			source := Catalog{ProviderID: "opencode", ID: "go", Kind: "api_subscription"}
			names := []string{"longcat-2.0", "mimo-v2.5", "mimo-v2.5-pro"}
			for _, name := range names {
				source.Models = append(source.Models, textModel(name, name, notApplicable, notApplicable, tc.interfaces...))
			}
			in.Catalogs = append(in.Catalogs, source)
			out, err := Build(in, Options{})
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range names {
				got := out.Doc.ModelProtocolsFor("opencode_go", "opencode_go", name, "")
				if !slices.Equal(got, tc.want) {
					t.Errorf("%s 上游协议 = %v，期望 %v", name, got, tc.want)
				}
			}
		})
	}
}

func TestBuildArkPlanCodexProfiles(t *testing.T) {
	in := fixture(t)
	models := []Model{
		textModel("glm-5-3", "glm-5.3", notApplicable, notApplicable, "openai_chat", "anthropic_messages"),
		textModel("kimi-k3", "kimi-k3", notApplicable, notApplicable, "openai_chat", "anthropic_messages"),
	}
	for _, offering := range []string{"agent-plan-cn", "coding-plan-cn"} {
		in.Catalogs = append(in.Catalogs, Catalog{ProviderID: "ark", ID: offering, Kind: "api_subscription", Models: models})
	}
	out, err := Build(in, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, platform := range []string{"ark_plan", "ark_coding_plan", "ark_coding_plan_anthropic"} {
		for _, tc := range []struct {
			name    string
			minimal string
			levels  []string
		}{
			{"glm-5.3", "low", []string{"low", "medium", "high", "xhigh", "max"}},
			{"kimi-k3", "minimal", []string{"minimal", "low", "medium", "high", "xhigh", "max"}},
		} {
			m, ok := out.Doc.PlatformModel(platform, "", tc.name, "text")
			if !ok {
				t.Fatalf("%s 缺少文本模型 %s", platform, tc.name)
			}
			chat, codex := m.Capabilities.ResponsesChat, m.Capabilities.Codex
			wantMap := map[string]string{
				"minimal": tc.minimal, "low": "low", "medium": "medium", "high": "high",
				"xhigh": "xhigh", "max": "max", "ultra": "max",
			}
			var levels []string
			for _, level := range codex.SupportedReasoningLevels {
				levels = append(levels, level.Effort)
			}
			if chat.Profile != platformcatalog.ResponsesProfileReasoningReplayV1 || chat.ThinkingType != "enabled" ||
				!maps.Equal(chat.EffortMap, wantMap) || codex.DefaultReasoningLevel != "high" || !slices.Equal(levels, tc.levels) {
				t.Errorf("%s/%s 的 Codex effort 能力不符：%+v", platform, tc.name, m.Capabilities)
			}
		}
	}
}
