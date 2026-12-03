package agentquota

import (
	"math/big"
	"slices"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/antigravityauth"
)

// parseAntigravity reads fetchAvailableModels. Google's usage UI groups the
// selectable models into two shared allowances (Gemini; Claude and GPT), and
// each model's quotaInfo carries only one remaining fraction and one reset time
// — there is no public way to tell the five-hour window from the weekly one.
// So each group yields at most one window, and only when every selectable model
// in the group agrees on both values: members are never summed, averaged or
// used to guess a period, and a disagreeing or incomplete group is omitted.
// The same selector list is kept as Models so the admin console can list what
// the account can call (the catalog has no Antigravity section to draw from),
// with each thinking level folded into its base model.
func parseAntigravity(raw []byte) (Data, error) {
	d := Data{Source: "api", Windows: []Window{}}
	models, err := antigravityauth.ParseAvailableModels(raw)
	if err != nil {
		return d, errShape
	}
	d.Models = foldEfforts(models)
	type group struct {
		remaining *big.Rat
		reset     *time.Time
		broken    bool
	}
	groups := map[string]*group{}
	for _, m := range models {
		if m.QuotaGroup == "" {
			continue
		}
		g := groups[m.QuotaGroup]
		if g == nil {
			g = &group{}
			groups[m.QuotaGroup] = g
		}
		if g.broken {
			continue
		}
		if m.Remaining == nil || m.ResetAt == nil {
			g.broken = true
			continue
		}
		if g.remaining == nil {
			g.remaining, g.reset = m.Remaining, m.ResetAt
			continue
		}
		if g.remaining.Cmp(m.Remaining) != 0 || !g.reset.Equal(*m.ResetAt) {
			g.broken = true
		}
	}
	for _, def := range []struct{ id, label string }{
		{antigravityauth.QuotaGroupGemini, "Gemini 模型"},
		{antigravityauth.QuotaGroupClaudeGPT, "Claude 与 GPT 模型"},
	} {
		g := groups[def.id]
		if g == nil || g.broken || g.remaining == nil {
			continue
		}
		used := new(big.Rat).Sub(big.NewRat(1, 1), g.remaining)
		used.Mul(used, big.NewRat(10000, 1))
		bps := new(big.Int).Quo(used.Num(), used.Denom()).Int64()
		reset := *g.reset
		d.Windows = append(d.Windows, Window{ID: def.id, Label: def.label, Period: "other", UsedBPS: &bps, ResetsAt: &reset})
	}
	return d, nil
}

// foldEfforts merges the per-effort model IDs into one entry per base name, in
// selector order; efforts are sorted weakest first, the bare ID leading.
func foldEfforts(models []antigravityauth.Model) []Model {
	out := []Model{}
	index := map[string]int{}
	for _, m := range models {
		base, effort := antigravityauth.SplitEffort(m.ID)
		i, ok := index[base]
		if !ok {
			i = len(out)
			index[base] = i
			label := m.DisplayName
			if effort != "" {
				label = antigravityauth.BaseLabel(label)
			}
			out = append(out, Model{ID: base, Label: label})
		}
		out[i].Efforts = append(out[i].Efforts, effort)
	}
	rank := func(e string) int { return slices.Index(antigravityauth.EffortLevels, e) }
	for i := range out {
		if len(out[i].Efforts) == 1 && out[i].Efforts[0] == "" {
			out[i].Efforts = nil
			continue
		}
		slices.SortStableFunc(out[i].Efforts, func(a, b string) int { return rank(a) - rank(b) })
	}
	return out
}
