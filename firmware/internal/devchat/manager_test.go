package devchat

// Manager 的端到端离线验收：假工作节点（agenthosttest，真跑 SSH 协议）把拉起命令交给本机 /bin/sh，
// 登录 shell 是本机 bash，HOME 是临时目录——~/.bash_profile 往 stdout 打噪音、只在这里把假程序目录
// 加进 PATH（模拟 gate 装在 ~/.local/bin、PATH 只在 rc 文件里设置）。「节点上的 claude / gate」是本测试
// 二进制按 helper-process 分身的假 CLI（stream-json）。验证：
//   - 登录交互 shell 拿到 rc 里的 PATH，rc 的 stdout 噪音不进协议流；cwd 是工作空间；
//   - 经 gate 与直接启动各走 `gate claude …` / `claude …`；
//   - 一轮的回复、命令、文件、用量落成事件；原生会话 id 记进对话行；
//   - 关掉进程后下一条指令带 --resume 原生续接；撞上 gate 操作锁会重试；程序不在时说清原因；
//   - 预先拉起读出可选模型、拉起期间提交的指令排在其后；换模型当场生效、续接后重新套用、CLI 拒绝时报错。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/agenthost"
	"github.com/llm-net/llm-gate/firmware/internal/agenthost/agenthosttest"
	"github.com/llm-net/llm-gate/firmware/internal/store"
)

const testPassword = "pw-devchat"

// TestDevChatHelperProcess 是节点上「claude」的分身（GO_WANT_DEVCHAT_HELPER=1 时生效）。
func TestDevChatHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_DEVCHAT_HELPER") != "1" {
		return
	}
	args := os.Args
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	fakeClaude(args)
	os.Exit(0)
}

func fakeClaude(args []string) {
	resume := ""
	for i, a := range args {
		if a == "--resume" && i+1 < len(args) {
			resume = args[i+1]
		}
	}
	sid := resume
	if sid == "" {
		sid = "sess-1"
	}
	model, effort := "default", "medium"
	cwd, _ := os.Getwd()
	out := json.NewEncoder(os.Stdout)
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 64<<10), 16<<20)
	next := func() map[string]any {
		if !in.Scan() {
			os.Exit(0)
		}
		var m map[string]any
		_ = json.Unmarshal(in.Bytes(), &m)
		return m
	}
	for {
		m := next()
		switch m["type"] {
		case "control_request":
			req, _ := m["request"].(map[string]any)
			resp := map[string]any{"subtype": "success", "request_id": m["request_id"], "response": map[string]any{}}
			switch req["subtype"] {
			case "initialize":
				resp["response"] = map[string]any{"models": fakeClaudeModels}
			case "set_model":
				if want, _ := req["model"].(string); want == "restricted" {
					resp = map[string]any{"subtype": "error", "request_id": m["request_id"], "error": "restricted by your organization"}
				} else {
					model = want
				}
			case "apply_flag_settings":
				// max 被环境变量盖过：答 success 却不采用（与真 CLI 相同）。
				if want, _ := req["settings"].(map[string]any)["effortLevel"].(string); want != "max" {
					effort = want
				}
			case "get_settings":
				applied := any(effort)
				if model == "restricted" {
					applied = nil
				}
				resp["response"] = map[string]any{"applied": map[string]any{"effort": applied}}
			}
			out.Encode(map[string]any{"type": "control_response", "response": resp})
		case "user":
			out.Encode(m) // --replay-user-messages：先回显这条指令
			images := 0
			text := ""
			content, _ := m["message"].(map[string]any)["content"].([]any)
			for _, b := range content {
				switch blk, _ := b.(map[string]any); blk["type"] {
				case "image":
					images++
				case "text":
					text += blk["text"].(string)
				}
			}
			// 收到的指令正文记进 $HOME/prompts.log（角色对话的用例核对角色说明只加在每个进程第一条前面）。
			if f, err := os.OpenFile(filepath.Join(os.Getenv("HOME"), "prompts.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
				fmt.Fprintf(f, "%s\n=====\n", text)
				f.Close()
			}
			reply := fmt.Sprintf("cwd=%s resume=%s gate=%s model=%s effort=%s images=%d args=%s", cwd, resume, os.Getenv("FAKE_VIA_GATE"), model, effort, images, strings.Join(args, " "))
			out.Encode(map[string]any{"type": "system", "subtype": "init", "session_id": sid})
			out.Encode(map[string]any{"type": "stream_event", "event": map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "text_delta", "text": "cwd="}}})
			out.Encode(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": reply}}}})
			out.Encode(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "id": "t1", "name": "Bash", "input": map[string]any{"command": "ls"}}}}})
			out.Encode(map[string]any{"type": "control_request", "request_id": "perm-1", "request": map[string]any{"subtype": "can_use_tool", "tool_name": "Bash", "input": map[string]any{"command": "ls"}}})
			if r := next(); r["type"] != "control_response" {
				os.Exit(3)
			}
			out.Encode(map[string]any{"type": "user", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": "file-a"}}}})
			out.Encode(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "id": "t2", "name": "Write", "input": map[string]any{"file_path": cwd + "/new.txt"}}}}})
			out.Encode(map[string]any{"type": "user", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "t2", "content": "ok"}}}})
			out.Encode(map[string]any{"type": "result", "subtype": "success", "is_error": false, "session_id": sid, "usage": map[string]any{"input_tokens": 10, "output_tokens": 5}})
		}
	}
}

// fakeClaudeModels 是假 CLI 在 initialize 应答里报的可选模型；set_model 拒绝 restricted。思考强度缺省是
// medium（每个进程重新开始，与真 CLI 不设档位时一样）；apply_flag_settings 不采用 max。
var fakeClaudeModels = []any{
	map[string]any{"value": "default", "displayName": "Default (recommended)", "supportsEffort": true, "supportedEffortLevels": []any{"low", "medium", "high", "max"}},
	map[string]any{"value": "sonnet", "displayName": "Sonnet", "supportsEffort": true, "supportedEffortLevels": []any{"low", "medium"}},
	map[string]any{"value": "restricted", "displayName": "Restricted"},
}

type devEnv struct {
	t     *testing.T
	home  string
	ws    string
	st    *store.Store
	m     *Manager
	wsRow *store.Workspace
}

func newDevEnv(t *testing.T) *devEnv {
	t.Helper()
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skip("本机没有 bash")
	}
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	ws := filepath.Join(home, "workspaces", "demo")
	bin := filepath.Join(home, ".local", "bin")
	for _, d := range []string{ws, bin, filepath.Join(dir, "data")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	write := func(path, body string, mode os.FileMode) {
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(bin, "claude"), "#!/bin/sh\nGO_WANT_DEVCHAT_HELPER=1 exec '"+self+"' -test.run='^TestDevChatHelperProcess$' -- \"$@\"\n", 0o755)
	write(filepath.Join(bin, "gate"), `#!/bin/sh
if [ -f "$HOME/busy-once" ]; then rm -f "$HOME/busy-once"; echo "gate 正在安装、更新或运行工具（PID 1 gate）；请退出对应工具或结束该进程后重试" >&2; exit 1; fi
tool="$1"; shift
FAKE_VIA_GATE=1 exec "$tool" "$@"
`, 0o755)
	// 登录交互 shell 才会读到这里：PATH 只在 rc 里设置，且往 stdout 打噪音。
	write(filepath.Join(home, ".bash_profile"), "echo NOISE-FROM-RC\nexport PATH=\""+bin+":$PATH\"\ncd \"$HOME\"\n", 0o644)

	env := []string{"HOME=" + home, "PATH=/usr/bin:/bin", "SHELL=/bin/bash", "LANG=C.UTF-8"}
	shell := func(command string, stdin io.Reader, stdout, stderr io.Writer) int {
		cmd := exec.Command("/bin/sh", "-c", command)
		cmd.Env, cmd.Dir = env, home
		cmd.Stdout, cmd.Stderr = stdout, stderr
		w, err := cmd.StdinPipe()
		if err != nil {
			return 127
		}
		go func() {
			io.Copy(w, stdin)
			w.Close()
		}()
		err = cmd.Run()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		if err != nil {
			return 127
		}
		return 0
	}
	fake := agenthosttest.New(t, agenthosttest.Options{Password: testPassword, Username: "dev",
		CommandStderr: func(command, stdin string) (string, string, int, bool) {
			if command != "/bin/sh -s" {
				return "", "", 0, false
			}
			var out, errOut strings.Builder
			code := shell(command, strings.NewReader(stdin), &out, &errOut)
			return out.String(), errOut.String(), code, true
		},
		Stream: func(command string, stdin io.Reader, stdout, stderr io.Writer) (int, bool) {
			if !strings.HasPrefix(command, "/bin/sh -c ") {
				return 0, false
			}
			return shell(command, stdin, stdout, stderr), true
		},
	})
	st, err := store.Open(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	hosts := agenthost.New(agenthost.Options{Store: st, Dial: fake.Dial})
	ctx := context.Background()
	if _, err := hosts.GenerateCertificate(ctx); err != nil {
		t.Fatal(err)
	}
	addr, port := fake.Addr()
	host, err := hosts.Enroll(ctx, agenthost.EnrollRequest{Name: "node", Kind: store.AgentHostKindWorker, Address: addr, Port: port, Username: "dev", Password: testPassword})
	if err != nil {
		t.Fatalf("enroll: %v", err)
	}
	wsRow, err := st.CreateWorkspace(ctx, store.NewWorkspace{HostID: host.ID, Name: "demo", Path: ws})
	if err != nil {
		t.Fatal(err)
	}
	missing := Claude
	missing.Name, missing.Label = "nothere", "Nothere"
	m := New(Options{Store: st, Hosts: hosts, Tools: []Tool{Claude, missing}, Version: "test"})
	t.Cleanup(func() { m.Shutdown(context.Background()) })
	return &devEnv{t: t, home: home, ws: ws, st: st, m: m, wsRow: wsRow}
}

// submit 提交一条指令并等这一轮结束，返回本轮新增的事件。
func (e *devEnv) submit(chat *store.DevChat, text string) []store.DevChatEvent {
	e.t.Helper()
	ctx := context.Background()
	before, _ := e.st.ListDevChatEvents(ctx, chat.ID, 0, 10000)
	var after int64
	if len(before) > 0 {
		after = before[len(before)-1].ID
	}
	row, err := e.st.GetDevChat(ctx, chat.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.m.Submit(ctx, e.wsRow, row, Prompt{Text: text}); err != nil {
		e.t.Fatalf("Submit: %v", err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		st := e.m.Snapshot(chat.ID)
		if st.Status == StatusIdle {
			break
		}
		if time.Now().After(deadline) {
			e.t.Fatal("等一轮结束超时")
		}
		e.m.Wait(ctx, chat.ID, st.Revision)
	}
	evs, _ := e.st.ListDevChatEvents(ctx, chat.ID, after, 1000)
	return evs
}

// waitIdle 等对话回到空闲。
func (e *devEnv) waitIdle(chatID string) State {
	e.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		st := e.m.Snapshot(chatID)
		if st.Status == StatusIdle {
			return st
		}
		if time.Now().After(deadline) {
			e.t.Fatal("等回到空闲超时")
		}
		e.m.Wait(context.Background(), chatID, st.Revision)
	}
}

// row 取对话行的最新读数。
func (e *devEnv) row(chatID string) *store.DevChat {
	e.t.Helper()
	row, err := e.st.GetDevChat(context.Background(), chatID)
	if err != nil {
		e.t.Fatal(err)
	}
	return row
}

// lastClosed 返回最近一条进程关闭事件的原因。
func (e *devEnv) lastClosed(chatID string) string {
	e.t.Helper()
	evs, _ := e.st.ListDevChatEvents(context.Background(), chatID, 0, 10000)
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind == store.DevChatEventSession && evs[i].Title == "closed" {
			return evs[i].Body
		}
	}
	e.t.Fatalf("没有关闭事件：%s", dump(evs))
	return ""
}

func find(evs []store.DevChatEvent, kind string) *store.DevChatEvent {
	for i := range evs {
		if evs[i].Kind == kind {
			return &evs[i]
		}
	}
	return nil
}

func dump(evs []store.DevChatEvent) string {
	var b strings.Builder
	for _, ev := range evs {
		fmt.Fprintf(&b, "\n  %s | %s | %s | %s", ev.Kind, ev.Title, ev.Body, ev.Meta)
	}
	return b.String()
}

func TestDevChatViaGateAndResume(t *testing.T) {
	e := newDevEnv(t)
	ctx := context.Background()
	chat, err := e.st.CreateDevChat(ctx, e.wsRow.ID, "claude", true)
	if err != nil {
		t.Fatal(err)
	}
	evs := e.submit(chat, "看看目录\n第二行")
	a := find(evs, store.DevChatEventAssistant)
	if a == nil || !strings.Contains(a.Body, "cwd="+e.ws+" ") || !strings.Contains(a.Body, "gate=1") || !strings.Contains(a.Body, "resume= ") {
		t.Fatalf("回复不对：%s", dump(evs))
	}
	for _, bad := range []string{"--bare", "--setting-sources", "--settings", "--no-session-persistence"} {
		if strings.Contains(a.Body, bad) {
			t.Fatalf("参数里不该有 %s：%s", bad, a.Body)
		}
	}
	if !strings.Contains(a.Body, "--permission-prompt-tool stdio") {
		t.Fatalf("参数缺无头协议：%s", a.Body)
	}
	if c := find(evs, store.DevChatEventCommand); c == nil || c.Title != "ls" || c.Body != "file-a" {
		t.Fatalf("命令事件不对：%s", dump(evs))
	}
	if f := find(evs, store.DevChatEventFile); f == nil || f.Title != "new.txt" || !strings.Contains(f.Meta, `"write"`) {
		t.Fatalf("文件事件不对：%s", dump(evs))
	}
	turn := find(evs, store.DevChatEventTurn)
	if turn == nil || turn.Title != OutcomeCompleted || !strings.Contains(turn.Meta, `"input_tokens":10`) {
		t.Fatalf("结局不对：%s", dump(evs))
	}
	if s := find(evs, store.DevChatEventSession); s == nil || s.Title != "started" {
		t.Fatalf("会话事件不对：%s", dump(evs))
	}
	row, _ := e.st.GetDevChat(ctx, chat.ID)
	if row.SessionID != "sess-1" || row.Title != "看看目录" {
		t.Fatalf("对话行 = %+v", row)
	}
	if st := e.m.Snapshot(chat.ID); !st.Engine || st.Partial != "" {
		t.Fatalf("一轮后运行态 = %+v", st)
	}

	// 进程开着时第二轮复用同一个进程。
	evs = e.submit(chat, "再来")
	if find(evs, store.DevChatEventSession) != nil {
		t.Fatalf("不该重启进程：%s", dump(evs))
	}

	// 关掉进程后，下一条指令原生续接。
	e.m.Stop(ctx, chat.ID)
	if st := e.m.Snapshot(chat.ID); st.Engine {
		t.Fatal("Stop 后进程仍开着")
	}
	if c := e.lastClosed(chat.ID); !strings.HasPrefix(c, "已手动关闭") {
		t.Fatalf("手动关闭的原因 = %q", c)
	}
	evs = e.submit(chat, "接着")
	if s := find(evs, store.DevChatEventSession); s == nil || s.Title != "resumed" {
		t.Fatalf("没有续接：%s", dump(evs))
	}
	if a := find(evs, store.DevChatEventAssistant); a == nil || !strings.Contains(a.Body, "resume=sess-1") || !strings.Contains(a.Body, "--resume sess-1") {
		t.Fatalf("续接参数不对：%s", dump(evs))
	}

	// 固件停机关掉的进程不算手动关闭。
	e.m.Shutdown(ctx)
	if c := e.lastClosed(chat.ID); !strings.HasPrefix(c, "固件重启") {
		t.Fatalf("停机关闭的原因 = %q", c)
	}
}

func TestDevChatDirectAndErrors(t *testing.T) {
	e := newDevEnv(t)
	ctx := context.Background()
	chat, _ := e.st.CreateDevChat(ctx, e.wsRow.ID, "claude", false)
	evs := e.submit(chat, "hi")
	if a := find(evs, store.DevChatEventAssistant); a == nil || !strings.Contains(a.Body, "gate= ") {
		t.Fatalf("直接启动不该经 gate：%s", dump(evs))
	}
	row, _ := e.st.GetDevChat(ctx, chat.ID)
	if err := e.m.Submit(ctx, e.wsRow, row, Prompt{Text: "  "}); err == nil {
		t.Fatal("空指令应被拒")
	}

	// 程序不在节点上：说清原因。
	missing, _ := e.st.CreateDevChat(ctx, e.wsRow.ID, "nothere", false)
	evs = e.submit(missing, "hi")
	if turn := find(evs, store.DevChatEventTurn); turn == nil || turn.Title != OutcomeFailed || !strings.Contains(turn.Body, "找不到程序") {
		t.Fatalf("程序不在时的结局：%s", dump(evs))
	}

	// 已归档不能提交。
	if err := e.st.ArchiveDevChat(ctx, chat.ID, true); err != nil {
		t.Fatal(err)
	}
	row, _ = e.st.GetDevChat(ctx, chat.ID)
	var de *Error
	if err := e.m.Submit(ctx, e.wsRow, row, Prompt{Text: "hi"}); !errors.As(err, &de) || de.Code != CodeChatArchived {
		t.Fatalf("归档后提交 = %v", err)
	}
}

// 附图随指令内联交给 CLI（经 SSH 的 stdin），设备另存一份显示副本，user 事件的 meta.images 按 id 引用。
func TestDevChatSubmitImages(t *testing.T) {
	e := newDevEnv(t)
	ctx := context.Background()
	chat, _ := e.st.CreateDevChat(ctx, e.wsRow.ID, "claude", false)
	pngData := encodePNG(e.t, 4, 3)
	images, err := DecodeImages([]string{dataURI("image/png", pngData), dataURI("image/png", pngData)})
	if err != nil {
		t.Fatal(err)
	}
	row := e.row(chat.ID)
	if err := e.m.Submit(ctx, e.wsRow, row, Prompt{Images: images}); err != nil {
		t.Fatalf("只有图片的指令：%v", err)
	}
	e.waitIdle(chat.ID)
	evs, _ := e.st.ListDevChatEvents(ctx, chat.ID, 0, 1000)
	user := find(evs, store.DevChatEventUser)
	if user == nil || user.Body != "" {
		t.Fatalf("user 事件：%s", dump(evs))
	}
	var meta struct {
		Images []store.DevChatImageRef `json:"images"`
	}
	if err := json.Unmarshal([]byte(user.Meta), &meta); err != nil || len(meta.Images) != 2 {
		t.Fatalf("user 事件 meta：%q %v", user.Meta, err)
	}
	for _, ref := range meta.Images {
		if ref.MIME != "image/png" || ref.Width != 4 || ref.Height != 3 || ref.Bytes != len(pngData) {
			t.Fatalf("图片引用：%+v", ref)
		}
		img, err := e.st.GetDevChatImage(ctx, chat.ID, ref.ID)
		if err != nil || !bytes.Equal(img.Data, pngData) || img.MIME != "image/png" {
			t.Fatalf("取回图片：%v", err)
		}
	}
	if a := find(evs, store.DevChatEventAssistant); a == nil || !strings.Contains(a.Body, "images=2") {
		t.Fatalf("CLI 应收到两张图：%s", dump(evs))
	}
	if turn := find(evs, store.DevChatEventTurn); turn == nil || turn.Title != OutcomeCompleted {
		t.Fatalf("这一轮的结局：%s", dump(evs))
	}
	if e.row(chat.ID).Title != "" {
		t.Fatal("只有图片时不自动取标题")
	}

	// 正文与附图都没有、附图超量：拒绝，不落事件。
	var de *Error
	if err := e.m.Submit(ctx, e.wsRow, row, Prompt{Text: " \n "}); !errors.As(err, &de) || de.Code != CodeInvalidInput {
		t.Fatalf("空指令 = %v", err)
	}
	many := make([]Image, MaxImages+1)
	if err := e.m.Submit(ctx, e.wsRow, row, Prompt{Text: "x", Images: many}); !errors.As(err, &de) || de.Code != CodeInvalidInput {
		t.Fatalf("超量附图 = %v", err)
	}
	if err := e.m.Submit(ctx, e.wsRow, row, Prompt{Text: strings.Repeat("x", MaxTextBytes+1)}); !errors.As(err, &de) || de.Code != CodeInvalidInput {
		t.Fatalf("超长正文 = %v", err)
	}
	if after, _ := e.st.ListDevChatEvents(ctx, chat.ID, 0, 1000); len(after) != len(evs) {
		t.Fatalf("被拒的指令不该落事件：%s", dump(after))
	}

	// 删对话连带删图。
	if err := e.st.DeleteDevChat(ctx, chat.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.GetDevChatImage(ctx, chat.ID, meta.Images[0].ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("删对话后图片应随之删除：%v", err)
	}
}

func TestDevChatGateBusyRetry(t *testing.T) {
	old := gateBusyDelay
	gateBusyDelay = 100 * time.Millisecond
	t.Cleanup(func() { gateBusyDelay = old })
	e := newDevEnv(t)
	if err := os.WriteFile(filepath.Join(e.home, "busy-once"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	chat, _ := e.st.CreateDevChat(context.Background(), e.wsRow.ID, "claude", true)
	evs := e.submit(chat, "hi")
	if turn := find(evs, store.DevChatEventTurn); turn == nil || turn.Title != OutcomeCompleted {
		t.Fatalf("撞锁后应重试成功：%s", dump(evs))
	}
	if _, err := os.Stat(filepath.Join(e.home, "busy-once")); !os.IsNotExist(err) {
		t.Fatal("假 gate 没有被调用到")
	}
}

func TestLaunchCommandQuoting(t *testing.T) {
	tool := Tool{Name: "grok", Args: func(LaunchArgs) []string { return []string{"agent", "stdio"} },
		Env: map[string]string{"B": "2", "A": "it's"}}
	cmd := launchCommand(tool, true, LaunchArgs{Dir: "/home/u/work's"}, nil)
	if !strings.HasPrefix(cmd, "/bin/sh -c '") {
		t.Fatalf("外层 = %s", cmd)
	}
	out, err := exec.Command("/bin/sh", "-c", "printf %s "+shellQuote(cmd)).Output()
	if err != nil || !strings.Contains(string(out), "work") {
		t.Fatalf("引号不闭合：%v %s", err, out)
	}
	if strings.Index(cmd, "A=") > strings.Index(cmd, "B=") {
		t.Fatal("环境变量没有按名字排序")
	}
}

func TestDevChatStartAndModel(t *testing.T) {
	e := newDevEnv(t)
	ctx := context.Background()
	chat, _ := e.st.CreateDevChat(ctx, e.wsRow.ID, "claude", true)
	var de *Error

	// 还没拉起过：不知道可选模型，不能换。
	if err := e.m.SetModel(ctx, chat, "sonnet"); !errors.As(err, &de) || de.Code != CodeInvalidInput {
		t.Fatalf("没拉起过就换模型 = %v", err)
	}

	// 预先拉起：进程开着、读出可选模型，不跑指令。
	if err := e.m.Start(e.wsRow, chat); err != nil {
		t.Fatal(err)
	}
	st := e.waitIdle(chat.ID)
	if !st.Engine || st.Warm || st.Model != "default" || len(st.Models) != 3 || st.Models[1].Label != "Sonnet" {
		t.Fatalf("预先拉起后 = %+v", st)
	}
	evs, _ := e.st.ListDevChatEvents(ctx, chat.ID, 0, 100)
	if len(evs) != 1 || evs[0].Title != "started" || !strings.Contains(evs[0].Body, "Default (recommended)") {
		t.Fatalf("预先拉起的事件：%s", dump(evs))
	}
	// 进程已开着：再 Start 什么也不做。
	if err := e.m.Start(e.wsRow, chat); err != nil || e.m.Snapshot(chat.ID).Status != StatusIdle {
		t.Fatalf("重复 Start = %v", err)
	}

	// 进程开着时换模型：当场生效，记进对话行，时间线上留一条。
	if err := e.m.SetModel(ctx, chat, "sonnet"); err != nil {
		t.Fatal(err)
	}
	if row := e.row(chat.ID); row.Model != "sonnet" || e.m.Snapshot(chat.ID).Model != "sonnet" {
		t.Fatalf("换模型后 行 = %+v，运行态 = %+v", row, e.m.Snapshot(chat.ID))
	}
	evs = e.submit(chat, "hi")
	if a := find(evs, store.DevChatEventAssistant); a == nil || !strings.Contains(a.Body, "model=sonnet ") {
		t.Fatalf("换模型没生效：%s", dump(evs))
	}
	if err := e.m.SetModel(ctx, chat, "nope"); !errors.As(err, &de) || de.Code != CodeInvalidInput {
		t.Fatalf("不在清单里的模型 = %v", err)
	}
	// CLI 拒绝：报错，对话行不变。
	if err := e.m.SetModel(ctx, chat, "restricted"); !errors.As(err, &de) || de.Code != CodeModelFailed || !strings.Contains(de.Msg, "restricted") {
		t.Fatalf("CLI 拒绝的模型 = %v", err)
	}
	if row := e.row(chat.ID); row.Model != "sonnet" || e.m.Snapshot(chat.ID).Model != "sonnet" {
		t.Fatalf("拒绝后 行 = %+v", row)
	}

	// 关掉进程后续接：重新套用所选模型；可选模型保留，换模型只记下。
	e.m.Stop(ctx, chat.ID)
	if st := e.m.Snapshot(chat.ID); st.Engine || len(st.Models) != 3 || st.Model != "sonnet" {
		t.Fatalf("关进程后 = %+v", st)
	}
	evs = e.submit(chat, "接着")
	if s := find(evs, store.DevChatEventSession); s == nil || s.Title != "resumed" || !strings.Contains(s.Body, "Sonnet") {
		t.Fatalf("续接事件：%s", dump(evs))
	}
	if a := find(evs, store.DevChatEventAssistant); a == nil || !strings.Contains(a.Body, "model=sonnet ") {
		t.Fatalf("续接后没套用所选模型：%s", dump(evs))
	}
	e.m.Stop(ctx, chat.ID)
	if err := e.m.SetModel(ctx, chat, "default"); err != nil {
		t.Fatal(err)
	}
	if row := e.row(chat.ID); row.Model != "default" {
		t.Fatalf("进程没开时换模型：行 = %+v", row)
	}
	evs = e.submit(chat, "再来")
	if a := find(evs, store.DevChatEventAssistant); a == nil || !strings.Contains(a.Body, "model=default ") {
		t.Fatalf("下次拉起没按新选的模型：%s", dump(evs))
	}

	// 选的模型已不在清单里：沿用 CLI 的当前模型，时间线上说明。
	e.m.Stop(ctx, chat.ID)
	if err := e.st.SetDevChatModel(ctx, chat.ID, "gone", ""); err != nil {
		t.Fatal(err)
	}
	evs = e.submit(chat, "还在吗")
	if n := find(evs, store.DevChatEventSession); n == nil {
		t.Fatalf("没有会话事件：%s", dump(evs))
	}
	var note *store.DevChatEvent
	for i := range evs {
		if evs[i].Title == "model_failed" {
			note = &evs[i]
		}
	}
	if note == nil || !strings.Contains(note.Body, "gone") {
		t.Fatalf("没说明所选模型不可用：%s", dump(evs))
	}
	if turn := find(evs, store.DevChatEventTurn); turn == nil || turn.Title != OutcomeCompleted {
		t.Fatalf("模型不可用不该让这一轮失败：%s", dump(evs))
	}

	// 已归档：不能拉起、不能换模型。
	if err := e.st.ArchiveDevChat(ctx, chat.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Start(e.wsRow, e.row(chat.ID)); !errors.As(err, &de) || de.Code != CodeChatArchived {
		t.Fatalf("归档后 Start = %v", err)
	}
	if err := e.m.SetModel(ctx, e.row(chat.ID), "sonnet"); !errors.As(err, &de) || de.Code != CodeChatArchived {
		t.Fatalf("归档后换模型 = %v", err)
	}
}

func TestDevChatEffort(t *testing.T) {
	e := newDevEnv(t)
	ctx := context.Background()
	chat, _ := e.st.CreateDevChat(ctx, e.wsRow.ID, "claude", true)
	var de *Error

	// 还没拉起过：不知道可选档位，不能换。
	if err := e.m.SetEffort(ctx, chat, "high"); !errors.As(err, &de) || de.Code != CodeInvalidInput {
		t.Fatalf("没拉起过就换思考强度 = %v", err)
	}
	if err := e.m.Start(e.wsRow, chat); err != nil {
		t.Fatal(err)
	}
	st := e.waitIdle(chat.ID)
	if st.Effort != "medium" || len(st.Models[0].Efforts) != 4 || st.Models[0].Efforts[2].Label != "高" {
		t.Fatalf("预先拉起后 = %+v", st)
	}
	evs, _ := e.st.ListDevChatEvents(ctx, chat.ID, 0, 100)
	if len(evs) != 1 || !strings.Contains(evs[0].Body, "思考强度 中") {
		t.Fatalf("启动事件没写思考强度：%s", dump(evs))
	}

	// 进程开着时换：当场生效，记进对话行，时间线上留一条。
	if err := e.m.SetEffort(ctx, chat, "high"); err != nil {
		t.Fatal(err)
	}
	if row := e.row(chat.ID); row.Effort != "high" || e.m.Snapshot(chat.ID).Effort != "high" {
		t.Fatalf("换思考强度后 行 = %+v，运行态 = %+v", row, e.m.Snapshot(chat.ID))
	}
	evs = e.submit(chat, "hi")
	if a := find(evs, store.DevChatEventAssistant); a == nil || !strings.Contains(a.Body, "effort=high ") {
		t.Fatalf("换思考强度没生效：%s", dump(evs))
	}
	if err := e.m.SetEffort(ctx, chat, "xhigh"); !errors.As(err, &de) || de.Code != CodeInvalidInput {
		t.Fatalf("当前模型没有的档位 = %v", err)
	}
	// CLI 没采用：报错，对话行不变，运行态是 CLI 实际的档位。
	if err := e.m.SetEffort(ctx, chat, "max"); !errors.As(err, &de) || de.Code != CodeEffortFailed {
		t.Fatalf("CLI 没采用的档位 = %v", err)
	}
	if row := e.row(chat.ID); row.Effort != "high" || e.m.Snapshot(chat.ID).Effort != "high" {
		t.Fatalf("没采用后 行 = %+v，运行态 = %+v", row, e.m.Snapshot(chat.ID))
	}

	// 关掉进程后续接：CLI 回到缺省档位，拉起后重新套用所选档位。
	e.m.Stop(ctx, chat.ID)
	evs = e.submit(chat, "接着")
	if s := find(evs, store.DevChatEventSession); s == nil || s.Title != "resumed" || !strings.Contains(s.Body, "思考强度 高") {
		t.Fatalf("续接事件：%s", dump(evs))
	}
	if a := find(evs, store.DevChatEventAssistant); a == nil || !strings.Contains(a.Body, "effort=high ") {
		t.Fatalf("续接后没套用所选档位：%s", dump(evs))
	}

	// 换到没有这一档的模型：所选档位清空，时间线上说明；有这一档的模型保留。
	if err := e.m.SetModel(ctx, e.row(chat.ID), "sonnet"); err != nil {
		t.Fatal(err)
	}
	if row := e.row(chat.ID); row.Model != "sonnet" || row.Effort != "" {
		t.Fatalf("换到没有这一档的模型后 行 = %+v", row)
	}
	evs, _ = e.st.ListDevChatEvents(ctx, chat.ID, 0, 100)
	if last := evs[len(evs)-1]; last.Title != "model" || !strings.Contains(last.Body, "回到缺省档位") {
		t.Fatalf("换模型的事件：%s", dump(evs))
	}
	if err := e.m.SetEffort(ctx, e.row(chat.ID), "low"); err != nil {
		t.Fatal(err)
	}
	if err := e.m.SetModel(ctx, e.row(chat.ID), "default"); err != nil {
		t.Fatal(err)
	}
	if row := e.row(chat.ID); row.Effort != "low" || e.m.Snapshot(chat.ID).Effort != "low" {
		t.Fatalf("换到有这一档的模型后 行 = %+v，运行态 = %+v", row, e.m.Snapshot(chat.ID))
	}
	// 进程没开时换到没有档位的模型：所选档位清空，不能再换思考强度。
	e.m.Stop(ctx, chat.ID)
	if err := e.m.SetModel(ctx, e.row(chat.ID), "restricted"); err != nil {
		t.Fatal(err)
	}
	if row, st := e.row(chat.ID), e.m.Snapshot(chat.ID); row.Effort != "" || st.Effort != "" {
		t.Fatalf("换到没有档位的模型后 行 = %+v，运行态 = %+v", row, st)
	}
	if err := e.m.SetEffort(ctx, e.row(chat.ID), "low"); !errors.As(err, &de) || de.Code != CodeInvalidInput || !strings.Contains(de.Msg, "没有可选的思考强度") {
		t.Fatalf("没有档位的模型换思考强度 = %v", err)
	}

	// 已归档：不能换。
	if err := e.st.ArchiveDevChat(ctx, chat.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := e.m.SetEffort(ctx, e.row(chat.ID), "low"); !errors.As(err, &de) || de.Code != CodeChatArchived {
		t.Fatalf("归档后换思考强度 = %v", err)
	}
}

// 预先拉起期间提交的指令排在拉起之后执行：指令事件在这一轮的事实之前，进程只拉起一次。
func TestDevChatSubmitDuringStart(t *testing.T) {
	e := newDevEnv(t)
	ctx := context.Background()
	chat, _ := e.st.CreateDevChat(ctx, e.wsRow.ID, "claude", true)
	if err := e.m.Start(e.wsRow, chat); err != nil {
		t.Fatal(err)
	}
	if st := e.m.Snapshot(chat.ID); st.Status != StatusStarting || !st.Warm {
		t.Fatalf("Start 之后 = %+v", st)
	}
	var de *Error
	if err := e.m.SetModel(ctx, chat, "sonnet"); !errors.As(err, &de) || de.Code != CodeChatBusy {
		t.Fatalf("启动中换模型 = %v", err)
	}
	if err := e.m.Submit(ctx, e.wsRow, chat, Prompt{Text: "排队的指令"}); err != nil {
		t.Fatalf("拉起期间提交 = %v", err)
	}
	if err := e.m.Submit(ctx, e.wsRow, chat, Prompt{Text: "第二条"}); !errors.As(err, &de) || de.Code != CodeChatBusy {
		t.Fatalf("排着一条时再提交 = %v", err)
	}
	e.waitIdle(chat.ID)
	evs, _ := e.st.ListDevChatEvents(ctx, chat.ID, 0, 100)
	started, user, assistant := 0, -1, -1
	for i, ev := range evs {
		switch {
		case ev.Kind == store.DevChatEventSession && ev.Title == "started":
			started++
		case ev.Kind == store.DevChatEventUser:
			user = i
		case ev.Kind == store.DevChatEventAssistant && assistant < 0:
			assistant = i
		}
	}
	if started != 1 || user < 0 || assistant < user {
		t.Fatalf("事件顺序不对：%s", dump(evs))
	}
	if turn := find(evs, store.DevChatEventTurn); turn == nil || turn.Title != OutcomeCompleted {
		t.Fatalf("排队的一轮没完成：%s", dump(evs))
	}
}

// 预先拉起失败：没有指令排队时落一条 start_failed；排着指令时由那一轮以失败收尾，不再拉第二次。
func TestDevChatStartFailure(t *testing.T) {
	e := newDevEnv(t)
	ctx := context.Background()
	chat, _ := e.st.CreateDevChat(ctx, e.wsRow.ID, "nothere", false)
	if err := e.m.Start(e.wsRow, chat); err != nil {
		t.Fatal(err)
	}
	e.waitIdle(chat.ID)
	evs, _ := e.st.ListDevChatEvents(ctx, chat.ID, 0, 100)
	if len(evs) != 1 || evs[0].Title != "start_failed" || !strings.Contains(evs[0].Body, "找不到程序") {
		t.Fatalf("拉起失败的事件：%s", dump(evs))
	}

	queued, _ := e.st.CreateDevChat(ctx, e.wsRow.ID, "nothere", false)
	if err := e.m.Start(e.wsRow, queued); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Submit(ctx, e.wsRow, queued, Prompt{Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	e.waitIdle(queued.ID)
	evs, _ = e.st.ListDevChatEvents(ctx, queued.ID, 0, 100)
	turns := 0
	for _, ev := range evs {
		if ev.Title == "start_failed" {
			t.Fatalf("排着指令时不该另落 start_failed：%s", dump(evs))
		}
		if ev.Kind == store.DevChatEventTurn {
			turns++
			if ev.Title != OutcomeFailed || !strings.Contains(ev.Body, "找不到程序") {
				t.Fatalf("排队的一轮结局：%s", dump(evs))
			}
		}
	}
	if turns != 1 {
		t.Fatalf("结局条数 = %d：%s", turns, dump(evs))
	}
}
