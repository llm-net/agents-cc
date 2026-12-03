package devtask

// 任务书与机械检查用的纯函数：六节任务书的渲染、「范围」「禁区」条目的路径匹配、任务分支名。

import (
	"fmt"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Spec 是 task_create 交来的六节任务书。
type Spec struct {
	Background  string   `json:"background"`
	Goal        string   `json:"goal"`
	Acceptance  []string `json:"acceptance"`
	Scope       []string `json:"scope"`
	Forbidden   []string `json:"forbidden"`
	Assumptions []string `json:"assumptions"`
}

// 任务书的上限。
const (
	specFieldMax = 16 << 10
	specItemsMax = 50
	titleMax     = 80
)

// normalize 去掉空白条目、校验上限。
func (s *Spec) normalize() error {
	s.Background, s.Goal = strings.TrimSpace(s.Background), strings.TrimSpace(s.Goal)
	clean := func(items []string) []string {
		out := []string{}
		for _, it := range items {
			if it = strings.TrimSpace(it); it != "" {
				out = append(out, it)
			}
		}
		return out
	}
	s.Acceptance, s.Scope, s.Forbidden, s.Assumptions = clean(s.Acceptance), clean(s.Scope), clean(s.Forbidden), clean(s.Assumptions)
	switch {
	case s.Goal == "":
		return &Error{Code: CodeInvalid, Msg: "任务书缺「目标」"}
	case len(s.Acceptance) == 0:
		return &Error{Code: CodeInvalid, Msg: "任务书缺「验收标准」（可核对的条目）"}
	case len(s.Background) > specFieldMax || len(s.Goal) > specFieldMax:
		return &Error{Code: CodeInvalid, Msg: "背景或目标过长"}
	}
	for _, list := range [][]string{s.Acceptance, s.Scope, s.Forbidden, s.Assumptions} {
		if len(list) > specItemsMax {
			return &Error{Code: CodeInvalid, Msg: fmt.Sprintf("每一节至多 %d 条", specItemsMax)}
		}
		for _, it := range list {
			if len(it) > 2000 {
				return &Error{Code: CodeInvalid, Msg: "单条过长"}
			}
		}
	}
	return nil
}

// Markdown 渲染成固定六节的任务书。
func (s Spec) Markdown() string {
	var b strings.Builder
	section := func(title, body string) {
		b.WriteString("## " + title + "\n\n")
		if strings.TrimSpace(body) == "" {
			b.WriteString("（无）\n\n")
			return
		}
		b.WriteString(strings.TrimSpace(body) + "\n\n")
	}
	list := func(items []string) string {
		var l strings.Builder
		for _, it := range items {
			l.WriteString("- " + it + "\n")
		}
		return l.String()
	}
	section("背景", s.Background)
	section("目标", s.Goal)
	section("验收标准", list(s.Acceptance))
	section("范围", list(s.Scope))
	section("禁区", list(s.Forbidden))
	section("已知假设", list(s.Assumptions))
	return strings.TrimSpace(b.String()) + "\n"
}

// pathEntryRE 是能当路径规则的条目：不含空白与中文，形如 internal/devtask/、web/ui/src/**/*.tsx、go.mod。
// 其余条目（「不抬版本」之类的自由文字）只给审查者看，不做机械检查。
var pathEntryRE = regexp.MustCompile(`^[A-Za-z0-9_.*/@+-][A-Za-z0-9_.*/@+-]*$`)

// codeSpanRE 取条目里反引号括起的片段（`internal/devtask/`）。
var codeSpanRE = regexp.MustCompile("`([^`\\s]+)`")

// pathRules 从条目里挑出能机械匹配的路径规则：整条就是路径，或条目里反引号括起的路径。
func pathRules(items []string) []string {
	var out []string
	for _, it := range items {
		it = strings.TrimSpace(it)
		if pathEntryRE.MatchString(it) && strings.ContainsAny(it, "/.*") {
			out = append(out, strings.TrimPrefix(it, "./"))
			continue
		}
		for _, m := range codeSpanRE.FindAllStringSubmatch(it, -1) {
			if p := strings.TrimPrefix(m[1], "./"); pathEntryRE.MatchString(p) && strings.ContainsAny(p, "/.*") {
				out = append(out, p)
			}
		}
	}
	return out
}

// matchRule 报告仓库内相对路径 p 是否落在规则 rule 里：以 / 结尾或不带通配的规则按目录前缀（或整路径）
// 匹配；带通配的按 glob 匹配（* 不跨目录，** 跨目录）。
func matchRule(rule, p string) bool {
	rule = strings.TrimPrefix(rule, "/")
	if rule == "" {
		return false
	}
	if !strings.ContainsAny(rule, "*?[") {
		dir := strings.TrimSuffix(rule, "/")
		return p == dir || strings.HasPrefix(p, dir+"/")
	}
	if strings.HasSuffix(rule, "/") {
		rule += "**"
	}
	return globRE(rule).MatchString(p)
}

// globRE 把 glob 规则翻成正则：** 跨目录，* 与 ? 不跨。
func globRE(rule string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(rule); i++ {
		c := rule[i]
		switch {
		case c == '*' && i+1 < len(rule) && rule[i+1] == '*':
			i++
			if i+1 < len(rule) && rule[i+1] == '/' {
				i++
				b.WriteString("(?:.*/)?")
			} else {
				b.WriteString(".*")
			}
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return regexp.MustCompile(`^\b$`)
	}
	return re
}

// fixedForbidden 是无论任务书怎么写都不许改的路径：Git 内部与凭证类文件。
var fixedForbidden = []string{
	".git/**", "**/.git/**",
	"**/.env", "**/.env.*", "**/*.pem", "**/*.key", "**/id_rsa*", "**/id_ed25519*", "**/.netrc", "**/.git-credentials",
	"**/.dev.vars", "**/.dev.vars.*", "**/*.local.yaml", "**/.cf-token", "**/.github-token", "**/.component-signing-key",
}

// scopeViolations 检查改动的文件：outOfScope 是不在「范围」里的（范围里没有路径规则时不查），forbidden 是
// 碰了「禁区」或固定禁改清单的。
func scopeViolations(files, scope, forbidden []string) (outOfScope, hit []string) {
	scopeRules := pathRules(scope)
	forbidRules := append(pathRules(forbidden), fixedForbidden...)
	for _, f := range files {
		f = path.Clean(f)
		if len(scopeRules) > 0 {
			in := false
			for _, r := range scopeRules {
				if matchRule(r, f) {
					in = true
					break
				}
			}
			if !in {
				outOfScope = append(outOfScope, f)
			}
		}
		for _, r := range forbidRules {
			if matchRule(r, f) {
				hit = append(hit, f)
				break
			}
		}
	}
	return outOfScope, hit
}

// branchName 是任务分支名：llmgate/t<seq>-<slug>，slug 取标题里的 ASCII 字母数字（没有就是 task）。
func branchName(seq int64, title string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(title) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case b.Len() > 0 && !dash:
			b.WriteByte('-')
			dash = true
		}
		if b.Len() >= 30 {
			break
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		slug = "task"
	}
	return fmt.Sprintf("llmgate/t%d-%s", seq, slug)
}

// clip 按字截断（给决策包与通知用的摘要）。
func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}

// tail 取字节尾段（在 UTF-8 边界上切）。
func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := len(s) - n
	for cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut++
	}
	return s[cut:]
}
