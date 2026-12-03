package devtask

import (
	"encoding/base64"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/llm-net/llm-gate/firmware/internal/store"
)

func TestSpecMarkdownAndNormalize(t *testing.T) {
	s := Spec{Background: " 背景 ", Goal: "目标", Acceptance: []string{"a", " ", "b"}, Scope: []string{"`internal/devtask/`"}}
	if err := s.normalize(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(s.Acceptance, []string{"a", "b"}) || s.Background != "背景" || len(s.Forbidden) != 0 {
		t.Fatalf("normalize = %+v", s)
	}
	md := s.Markdown()
	for _, want := range []string{"## 背景\n\n背景", "## 目标\n\n目标", "## 验收标准\n\n- a\n- b", "## 范围\n\n- `internal/devtask/`", "## 禁区\n\n（无）", "## 已知假设\n\n（无）"} {
		if !strings.Contains(md, want) {
			t.Fatalf("任务书里没有 %q：\n%s", want, md)
		}
	}
	if err := (&Spec{Acceptance: []string{"x"}}).normalize(); err == nil {
		t.Fatal("缺目标应报错")
	}
	if err := (&Spec{Goal: "x"}).normalize(); err == nil {
		t.Fatal("缺验收标准应报错")
	}
}

func TestPathRulesAndMatch(t *testing.T) {
	rules := pathRules([]string{"internal/devtask/", "改 `web/ui/src/features/devconsole/` 下的面板", "不抬版本号", "go.mod", "./docs-dev/*.md", "README"})
	want := []string{"internal/devtask/", "web/ui/src/features/devconsole/", "go.mod", "docs-dev/*.md"}
	if !reflect.DeepEqual(rules, want) {
		t.Fatalf("pathRules = %q，应为 %q", rules, want)
	}
	cases := []struct {
		rule, path string
		ok         bool
	}{
		{"internal/devtask/", "internal/devtask/spec.go", true},
		{"internal/devtask", "internal/devtask/spec.go", true},
		{"internal/devtask", "internal/devtaskx/a.go", false},
		{"go.mod", "go.mod", true},
		{"go.mod", "sub/go.mod", false},
		{"docs-dev/*.md", "docs-dev/a.md", true},
		{"docs-dev/*.md", "docs-dev/x/a.md", false},
		{"web/**/*.tsx", "web/ui/src/a.tsx", true},
		{"web/**/*.tsx", "web/a.tsx", true},
		{"**/*.pem", "a/b/c.pem", true},
		{"**/*.pem", "c.pem", true},
		{".git/**", ".git/config", true},
		{"src/", "src/x/y.go", true},
	}
	for _, c := range cases {
		if got := matchRule(c.rule, c.path); got != c.ok {
			t.Errorf("matchRule(%q, %q) = %v，应为 %v", c.rule, c.path, got, c.ok)
		}
	}
}

func TestScopeViolations(t *testing.T) {
	files := []string{"internal/devtask/a.go", "internal/store/b.go", "configs/x.local.yaml", ".env", "web/i18n/en.json"}
	out, hit := scopeViolations(files, []string{"internal/", "configs/"}, []string{"`web/i18n/`", "不改译文"})
	if !reflect.DeepEqual(out, []string{".env", "web/i18n/en.json"}) {
		t.Fatalf("越出范围 = %q", out)
	}
	if !reflect.DeepEqual(hit, []string{"configs/x.local.yaml", ".env", "web/i18n/en.json"}) {
		t.Fatalf("碰了禁区 = %q", hit)
	}
	// 范围里没有路径规则：不查范围，固定禁改清单照查。
	out, hit = scopeViolations([]string{"a.go", "keys/id_ed25519"}, []string{"整个仓库都可以"}, nil)
	if len(out) != 0 || !reflect.DeepEqual(hit, []string{"keys/id_ed25519"}) {
		t.Fatalf("没有范围规则时 = %q %q", out, hit)
	}
}

func TestBranchNameAndWorktree(t *testing.T) {
	for title, want := range map[string]string{
		"Fix login page":                               "llmgate/t12-fix-login-page",
		"修复登录页":                                        "llmgate/t12-task",
		"改 API 调测 · 支持 SSE（v2）":                        "llmgate/t12-api-sse-v2",
		"a very long title that goes on and on and on": "llmgate/t12-a-very-long-title-that-goes-on",
	} {
		got := branchName(12, title)
		if got != want {
			t.Errorf("branchName(%q) = %q，应为 %q", title, got, want)
		}
		if !branchRE.MatchString(got) {
			t.Errorf("分支名 %q 不过白名单", got)
		}
	}
	ws := store.Workspace{Name: "demo", Path: "/home/u/workspaces/demo"}
	if wt, err := worktreePath(ws, 7); err != nil || wt != "/home/u/workspaces/.llmgate/demo/t7" {
		t.Fatalf("worktreePath = %q（err=%v）", wt, err)
	}
	for _, bad := range []store.Workspace{{Name: "demo", Path: "/home/u/other/demo"}, {Name: "demo", Path: "/home/u/work spaces/workspaces/demo"}, {Name: "demo", Path: "/home/u/../workspaces/demo"}} {
		if _, err := worktreePath(bad, 1); err == nil {
			t.Errorf("路径 %q 应被拒绝", bad.Path)
		}
	}
}

func TestParseOutput(t *testing.T) {
	out, vals := parseOutput("bash: cannot set terminal process group (1): Inappropriate ioctl for device\nhello\n" + marker + "head=abc\n" +
		marker + "num=1\t2\ta b.go\n" + marker + "num=-\t-\tbin.dat\nbye\n")
	if out != "hello\nbye" || vals["head"] != "abc" || vals["num"] != "1\t2\ta b.go\n-\t-\tbin.dat\n" {
		t.Fatalf("parseOutput = %q %q", out, vals)
	}
}

// TestB64Line 核对嵌进脚本的任意文本在 sh 里原样解码（引号、$、反引号、换行都不被解释）。
func TestB64Line(t *testing.T) {
	if _, err := exec.LookPath("base64"); err != nil {
		t.Skip("本机没有 base64")
	}
	text := "it's $HOME `id` \"q\" \\ 中文\nsecond line"
	out, err := exec.Command("/bin/sh", "-c", b64("V", text)+"\nprintf '%s' \"$V\"").Output()
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != text {
		t.Fatalf("解码 = %q，应为 %q", out, text)
	}
	if strings.Contains(b64("V", text), "$HOME") || !strings.Contains(b64("V", text), base64.StdEncoding.EncodeToString([]byte(text))) {
		t.Fatal("文本应只以 base64 出现在脚本里")
	}
}
