package devhost

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestToolJobSecretRedactsValueAndPointer(t *testing.T) {
	secret := toolJobSecret{base: "https://private.example", key: "fake-client-key", password: "fake-sudo-password"}
	for _, value := range []any{secret, &secret} {
		outputs := []string{fmt.Sprintf("%v", value), fmt.Sprintf("%+v", value), fmt.Sprintf("%#v", value)}
		b, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		outputs = append(outputs, string(b))
		var log bytes.Buffer
		slog.New(slog.NewJSONHandler(&log, nil)).Info("test", "secret", value)
		outputs = append(outputs, log.String())
		for _, output := range outputs {
			for _, forbidden := range []string{secret.base, secret.key, secret.password} {
				if strings.Contains(output, forbidden) {
					t.Fatal("secret exposed")
				}
			}
		}
	}
}

func TestCancelledStudioJobDropsPasswordAndAudits(t *testing.T) {
	m := New(Options{})
	q := m.queueFor(1)
	q.jobs = []*DevToolJob{{ID: 1, HostID: 1, Tool: "studio/fonts-cjk", Action: DevToolInstall, Status: DevToolJobQueued}}
	q.secrets[1] = toolJobSecret{password: "fake-password"}
	var notified DevToolJob
	m.SetDevToolHook(func(job DevToolJob, _ *Tools) { notified = job })
	st, err := m.CancelDevToolJob(1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.secrets) != 0 || st.Jobs[0].Status != DevToolJobCancelled || notified.Status != DevToolJobCancelled {
		t.Fatal("cancel must remove secret and publish a completion event")
	}
}

// 行观察器把远端输出按 \n / \r 切成行，半截行留到下一段；空行不报。
func TestLineObserverSplitsOnNewlineAndCarriageReturn(t *testing.T) {
	var got []string
	o := &lineObserver{emit: func(line string) { got = append(got, line) }}
	o.Write([]byte("  codex  1.0 MB / 4.0 MB  25%\r  codex  2.0 MB / 4.0 MB  50%\n"))
	o.Write([]byte("half"))
	o.Write([]byte(" line\n\n  codex  4.0 MB 取回完成，用时 3 秒\n"))
	want := []string{"codex  1.0 MB / 4.0 MB  25%", "codex  2.0 MB / 4.0 MB  50%", "half line", "codex  4.0 MB 取回完成，用时 3 秒"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("行 = %q，想要 %q", got, want)
	}
}

// 失败尾段先看 stderr：stdout 末尾官方安装器的成功提示不能把 gate 的报错挤掉。
func TestFailureLinesPrefersStderr(t *testing.T) {
	stdout := "  ✔ Claude Code successfully installed!\n    Version: 2.1.290\n    Location: ~/.local/bin/claude\n    Next: Run claude --help to get started\n"
	stderr := "gate: 官方安装程序执行后 /root/.local/bin/claude 的版本为 \"2.1.282\"，期望 2.1.290\n"
	if got := failureLines(stdout, stderr, 6); got != strings.TrimSpace(stderr) {
		t.Fatalf("尾段 = %q", got)
	}
	if got := failureLines(stdout, " \n", 2); got != "Location: ~/.local/bin/claude\nNext: Run claude --help to get started" {
		t.Fatalf("stderr 为空时应取 stdout：%q", got)
	}
}

// 进度百分比只认独立的 `NN%` 记号。
func TestPercentRE(t *testing.T) {
	for line, want := range map[string]string{
		"  codex  1.0 MB / 4.0 MB  25%  1.0 MB/s": "25",
		"  cursor  120.0 MB / 120.0 MB  100%":     "100",
		"downloading 5%":                          "5",
		"no percent here":                         "",
		"ratio 12.5%ish":                          "",
		"  codex  4.0 MB 取回完成，用时 3 秒":             "",
	} {
		m := percentRE.FindStringSubmatch(line)
		got := ""
		if m != nil {
			got = m[2]
		}
		if got != want {
			t.Errorf("%q → %q，想要 %q", line, got, want)
		}
	}
}
