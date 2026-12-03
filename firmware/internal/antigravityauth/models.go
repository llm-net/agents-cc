package antigravityauth

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// 额度组。Google 的官方用量界面把型号分成两组共享额度：Gemini，以及 Claude 与 GPT。
const (
	QuotaGroupGemini    = "gemini"
	QuotaGroupClaudeGPT = "claude_gpt"
)

// Model 是账号可选的一个型号（来自 fetchAvailableModels 的选择清单）。
type Model struct {
	ID          string
	DisplayName string
	QuotaGroup  string
	// Remaining 是剩余比例（0..1）；nil = 上游没给或非法。Google 在额度用尽时可能只给
	// resetTime 不给 remainingFraction，那种情况按 0 处理。
	Remaining *big.Rat
	ResetAt   *time.Time
}

// QuotaGroupOf 按型号名归入额度组；认不出的不归组（不参与额度读数）。
func QuotaGroupOf(id string) string {
	switch {
	case strings.HasPrefix(id, "gemini-"):
		return QuotaGroupGemini
	case strings.HasPrefix(id, "claude-"), strings.HasPrefix(id, "gpt-"):
		return QuotaGroupClaudeGPT
	}
	return ""
}

var validModelID = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,119}$`)

// EffortLevels 是型号 ID 末尾可能出现的思考档位，按强弱排序。Antigravity 把同一模型的
// 每个思考强度发成独立的型号 ID（gemini-3.8-flash-high / -medium / -low、
// claude-sonnet-4-6-thinking），管理台展示时按基础名归并成一行。
var EffortLevels = []string{"minimal", "low", "medium", "high", "xhigh", "max", "thinking"}

// SplitEffort 把型号 ID 拆成基础名与思考档位；没有档位后缀时 effort 为空串。
func SplitEffort(id string) (base, effort string) {
	for _, e := range EffortLevels {
		if b, ok := strings.CutSuffix(id, "-"+e); ok && b != "" {
			return b, e
		}
	}
	return id, ""
}

// BaseLabel 去掉显示名末尾的档位括注（「Gemini 3.8 Flash (High)」→「Gemini 3.8 Flash」）。
func BaseLabel(label string) string {
	if strings.HasSuffix(label, ")") {
		if i := strings.LastIndex(label, " ("); i > 0 {
			return strings.TrimSpace(label[:i])
		}
	}
	return label
}

// ErrNoSelector 表示响应里没有用户可选的型号清单（agentModelSorts）。
var ErrNoSelector = errors.New("Antigravity 没有返回可选模型清单")

// ParseAvailableModels 解析 fetchAvailableModels 的响应，只取 agentModelSorts 里的用户可选
// 型号——响应的 models 表里还有 Tab 补全、命令、生图工具、内部实验等条目，不进清单。
// 显示名只收可打印字符，型号名按白名单校验；顺序按选择清单。
func ParseAvailableModels(raw []byte) ([]Model, error) {
	var resp struct {
		Models map[string]struct {
			DisplayName string `json:"displayName"`
			Quota       *struct {
				Fraction json.Number `json:"remainingFraction"`
				Reset    string      `json:"resetTime"`
			} `json:"quotaInfo"`
		} `json:"models"`
		Sorts []struct {
			Groups []struct {
				IDs []string `json:"modelIds"`
			} `json:"groups"`
		} `json:"agentModelSorts"`
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if dec.Decode(&resp) != nil {
		return nil, errors.New("Antigravity 模型清单无法解析")
	}
	if len(resp.Sorts) == 0 {
		return nil, ErrNoSelector
	}
	out := []Model{}
	seen := map[string]bool{}
	for _, sort := range resp.Sorts {
		for _, g := range sort.Groups {
			for _, id := range g.IDs {
				m, ok := resp.Models[id]
				if !ok || seen[id] || !validModelID.MatchString(id) {
					continue
				}
				seen[id] = true
				item := Model{ID: id, DisplayName: cleanLabel(m.DisplayName), QuotaGroup: QuotaGroupOf(id)}
				if item.DisplayName == "" {
					item.DisplayName = id
				}
				if q := m.Quota; q != nil {
					if t, err := time.Parse(time.RFC3339Nano, q.Reset); err == nil {
						t = t.UTC()
						item.ResetAt = &t
					}
					if q.Fraction == "" {
						if item.ResetAt != nil {
							item.Remaining = new(big.Rat)
						}
					} else if r, ok := new(big.Rat).SetString(string(q.Fraction)); ok && r.Sign() >= 0 && r.Cmp(big.NewRat(1, 1)) <= 0 {
						item.Remaining = r
					}
				}
				out = append(out, item)
			}
		}
	}
	return out, nil
}

func cleanLabel(s string) string {
	var b strings.Builder
	for _, r := range s {
		if b.Len() >= 120 {
			break
		}
		if r >= 0x20 && r != 0x7f {
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

// FetchAvailableModels 用一份有效的 access token 读账号的型号清单与额度（原始响应体，
// 由调用方解析）。token 由网关那唯一的刷新者给出，本函数不刷新。
func FetchAvailableModels(ctx context.Context, hc *http.Client, base, token, project string) ([]byte, int, error) {
	body, _ := json.Marshal(map[string]string{"project": project})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/v1internal:fetchAvailableModels", strings.NewReader(string(body)))
	if err != nil {
		return nil, 0, errors.New("构造 Antigravity 模型查询失败")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	resp, err := hc.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, bodyLimit+1))
	if err != nil || len(raw) > bodyLimit {
		return nil, resp.StatusCode, errors.New("Antigravity 模型清单无法读取")
	}
	return raw, resp.StatusCode, nil
}
