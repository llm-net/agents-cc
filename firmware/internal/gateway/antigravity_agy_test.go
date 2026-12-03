package gateway_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestAntigravityAgyEndToEnd 用真实的官方 agy 可执行文件打进进程内的设备网关（上游是
// 假 Code Assist），验收 agy 能认设备剥过信封的 SSE、自定义型号与 Google 形错误体。
// 缺省 skip：LLMGATE_AGY_BIN 指向 agy（官方包里的 antigravity 可执行文件）才跑。
// 只在本机回环通信，agy 的状态目录在临时目录，不碰使用者 HOME。
func TestAntigravityAgyEndToEnd(t *testing.T) {
	bin := os.Getenv("LLMGATE_AGY_BIN")
	if bin == "" {
		t.Skip("LLMGATE_AGY_BIN 未设置")
	}
	e, stub, _ := newAgEnv(t, func(w http.ResponseWriter, r *http.Request, call agCall) {
		model, _ := call.body["model"].(string)
		w.Header().Set("Content-Type", "text/event-stream")
		frame := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"pong-` + model + `"}]},"finishReason":"STOP"}],` +
			`"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":3,"thoughtsTokenCount":2}},"traceId":"t"}`
		fmt.Fprintf(w, "data: %s\r\n\r\n", frame)
	})
	srv := httptest.NewServer(e.h)
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	settings := map[string]any{
		"modelProvider": "gemini",
		"customModelsConfig": map[string]any{"customModels": map[string]any{
			"claude-sonnet-4-6": map[string]any{"modelName": "claude-sonnet-4-6", "label": "Claude Sonnet 4.6", "apiProvider": "gemini"},
		}},
	}
	b, _ := json.Marshal(settings)
	if err := os.MkdirAll(filepath.Join(dir, "antigravity-cli"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "antigravity-cli", "settings.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(key string, args ...string) map[string]any {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, append([]string{"--gemini_dir=" + dir, "-p", "ping", "--output-format", "json"}, args...)...)
		// 超时发 SIGTERM：agy 收到后才会刷出已得的 JSON 结果，SIGKILL 什么都拿不到。
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
		cmd.WaitDelay = 15 * time.Second
		cmd.Env = []string{"HOME=" + filepath.Join(dir, "home"), "PATH=/usr/bin:/bin",
			"GEMINI_API_KEY=" + key, "GOOGLE_GEMINI_BASE_URL=" + srv.URL + "/agents/antigravity"}
		out, _ := cmd.CombinedOutput()
		line := string(out)
		if i := strings.LastIndex(line, "{\"conversation_id\""); i >= 0 {
			line = line[i:]
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &got); err != nil {
			t.Fatalf("agy output not JSON: %s\nupstream calls: %v", out, stub.paths())
		}
		return got
	}

	got := run(testKey, "--model", "gemini-3.8-flash-medium")
	if got["status"] != "SUCCESS" || !strings.Contains(fmt.Sprint(got["response"]), "pong-gemini-3.8-flash-medium") {
		t.Fatalf("builtin model: %v", got)
	}
	got = run(testKey, "--model", "claude-sonnet-4-6")
	if got["status"] != "SUCCESS" || !strings.Contains(fmt.Sprint(got["response"]), "pong-claude-sonnet-4-6") {
		t.Fatalf("custom model: %v", got)
	}
	if last := stub.last("/v1internal:streamGenerateContent"); last.body["project"] != agProject {
		t.Fatalf("envelope=%v", last.body)
	}
	got = run("sk_wrong_key_for_e2e", "--model", "gemini-3.8-flash-medium")
	if got["status"] == "SUCCESS" || !strings.Contains(fmt.Sprint(got), "Invalid API key") {
		t.Fatalf("a rejected key must surface the device's Google-form error: %v", got)
	}
}
