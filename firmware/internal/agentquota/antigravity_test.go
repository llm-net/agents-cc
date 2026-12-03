package agentquota

import (
	"reflect"
	"testing"
	"time"
)

func TestParseAntigravityGroups(t *testing.T) {
	raw := `{"models":{` +
		`"gemini-3.8-flash-high":{"quotaInfo":{"remainingFraction":0.75,"resetTime":"2026-09-26T05:00:00Z"}},` +
		`"gemini-3.1-pro-low":{"quotaInfo":{"remainingFraction":0.75,"resetTime":"2026-09-26T05:00:00Z"}},` +
		`"claude-sonnet-4-6":{"quotaInfo":{"resetTime":"2026-09-27T00:00:00Z"}},` +
		`"gpt-oss-120b-medium":{"quotaInfo":{"resetTime":"2026-09-27T00:00:00Z"}},` +
		`"tab_flash":{"quotaInfo":{"remainingFraction":0.1,"resetTime":"2026-09-26T01:00:00Z"}}},` +
		`"agentModelSorts":[{"groups":[{"modelIds":["gemini-3.8-flash-high","gemini-3.1-pro-low","claude-sonnet-4-6","gpt-oss-120b-medium"]}]}]}`
	d, err := Parse("antigravity", []byte(raw))
	if err != nil || len(d.Windows) != 2 {
		t.Fatalf("data=%+v err=%v", d, err)
	}
	g, c := d.Windows[0], d.Windows[1]
	if g.ID != "gemini" || *g.UsedBPS != 2500 || !g.ResetsAt.Equal(time.Date(2026, 9, 26, 5, 0, 0, 0, time.UTC)) || g.Period != "other" {
		t.Fatalf("gemini=%+v", g)
	}
	// 只给 resetTime：额度用尽。
	if c.ID != "claude_gpt" || *c.UsedBPS != 10000 {
		t.Fatalf("claude_gpt=%+v", c)
	}
	// 型号清单按选择清单顺序，不含 Tab 补全等非选单条目。
	want := []string{"gemini-3.8-flash", "gemini-3.1-pro", "claude-sonnet-4-6", "gpt-oss-120b"}
	if len(d.Models) != len(want) {
		t.Fatalf("models=%+v", d.Models)
	}
	for i, id := range want {
		if d.Models[i].ID != id {
			t.Fatalf("models[%d]=%+v", i, d.Models[i])
		}
	}
}

func TestParseAntigravityFoldsEfforts(t *testing.T) {
	raw := `{"models":{` +
		`"gemini-3.8-flash-low":{"displayName":"Gemini 3.8 Flash (Low)"},` +
		`"gemini-3.8-flash-high":{"displayName":"Gemini 3.8 Flash (High)"},` +
		`"gemini-3.8-flash-medium":{"displayName":"Gemini 3.8 Flash (Medium)"},` +
		`"claude-sonnet-4-6-thinking":{"displayName":"Claude Sonnet 4.6 (Thinking)"},` +
		`"claude-sonnet-4-6":{"displayName":"Claude Sonnet 4.6"},` +
		`"gemini-3.1-flash-lite":{}},` +
		`"agentModelSorts":[{"groups":[{"modelIds":["gemini-3.8-flash-low","gemini-3.8-flash-high","claude-sonnet-4-6-thinking"]},` +
		`{"modelIds":["gemini-3.8-flash-medium","claude-sonnet-4-6","gemini-3.1-flash-lite"]}]}]}`
	d, err := Parse("antigravity", []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	want := []Model{
		{ID: "gemini-3.8-flash", Label: "Gemini 3.8 Flash", Efforts: []string{"low", "medium", "high"}},
		{ID: "claude-sonnet-4-6", Label: "Claude Sonnet 4.6", Efforts: []string{"", "thinking"}},
		{ID: "gemini-3.1-flash-lite", Label: "gemini-3.1-flash-lite"},
	}
	if !reflect.DeepEqual(d.Models, want) {
		t.Fatalf("models=%+v", d.Models)
	}
}

func TestParseAntigravityOmitsInconsistentGroup(t *testing.T) {
	raw := `{"models":{` +
		`"gemini-3.8-flash-high":{"quotaInfo":{"remainingFraction":0.75,"resetTime":"2026-09-26T05:00:00Z"}},` +
		`"gemini-3.1-pro-low":{"quotaInfo":{"remainingFraction":0.5,"resetTime":"2026-09-26T05:00:00Z"}},` +
		`"claude-sonnet-4-6":{}},` +
		`"agentModelSorts":[{"groups":[{"modelIds":["gemini-3.8-flash-high","gemini-3.1-pro-low","claude-sonnet-4-6"]}]}]}`
	d, err := Parse("antigravity", []byte(raw))
	if err != nil || len(d.Windows) != 0 {
		t.Fatalf("inconsistent or incomplete groups must be omitted: %+v %v", d, err)
	}
	if _, err := Parse("antigravity", []byte(`{"models":{}}`)); err == nil {
		t.Fatal("a response without the selector must be rejected")
	}
}
