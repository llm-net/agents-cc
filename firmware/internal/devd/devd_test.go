package devd

// 守护进程验收：文件目录、Git 与 tmux 三样能力在临时家目录里走一遍（Git 需要本机
// git，tmux 部分没有 tmux 即 skip），外加 Unix socket 监听与安装布局。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/devd/wire"
)

type testEnv struct {
	t      *testing.T
	srv    *Server
	ts     *httptest.Server
	client *http.Client
	home   string
}

func newEnv(t *testing.T) *testEnv {
	t.Helper()
	home := t.TempDir()
	// tmux 服务器隔离到临时目录：attach 会 source 内嵌的 tmux.conf，不能碰开发者自己的 tmux。
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	srv := New(Options{Home: home, User: "tester", Shell: "/bin/sh", Version: "test", StateDir: t.TempDir()})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &testEnv{t: t, srv: srv, ts: ts, home: home, client: ts.Client()}
}

func (e *testEnv) do(method, path string, body any) (int, map[string]any) {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	var out map[string]any
	raw, _ := io.ReadAll(resp.Body)
	json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func TestInfo(t *testing.T) {
	e := newEnv(t)
	status, body := e.do("GET", "/v1/info", nil)
	if status != 200 || body["version"] != "test" || body["home"] != e.home || body["user"] != "tester" {
		t.Fatalf("info = %d %v", status, body)
	}
	if status, _ := e.do("GET", "/v1/nope", nil); status != 404 {
		t.Fatalf("未知路径 = %d", status)
	}
}

// TestUnixSocket 验 ListenAndServe：socket 文件 0600、残留文件被清、ctx 结束即停。
func TestUnixSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "devd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "devd.sock")
	if err := os.WriteFile(sock, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := New(Options{Home: t.TempDir(), User: "tester", Shell: "/bin/sh", Version: "test"})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.ListenAndServe(ctx, sock) }()
	var st os.FileInfo
	for i := 0; i < 100; i++ {
		if st, err = os.Stat(sock); err == nil && st.Mode()&os.ModeSocket != 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st == nil || st.Mode()&os.ModeSocket == 0 {
		t.Fatalf("socket 没起来：%v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("socket 权限 = %o", st.Mode().Perm())
	}
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	}}}
	resp, err := client.Get("http://devd/v1/info")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("info over socket = %d", resp.StatusCode)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ctx 结束后没有停机")
	}
}

func TestFilesystem(t *testing.T) {
	e := newEnv(t)
	status, body := e.do("POST", "/v1/fs/mkdir", map[string]string{"path": "proj/src"})
	if status != 200 || body["path"] != filepath.Join(e.home, "proj/src") {
		t.Fatalf("mkdir = %d %v", status, body)
	}
	status, body = e.do("PUT", "/v1/fs/write", map[string]string{"path": "proj/src/main.go", "content": "package main\n"})
	if status != 200 || body["content"] != "package main\n" || body["binary"] != false {
		t.Fatalf("write = %d %v", status, body)
	}
	status, body = e.do("GET", "/v1/fs/list?path="+url.QueryEscape("~/proj"), nil)
	if status != 200 {
		t.Fatalf("list = %d %v", status, body)
	}
	entries := body["entries"].([]any)
	if len(entries) != 1 || entries[0].(map[string]any)["name"] != "src" || entries[0].(map[string]any)["dir"] != true {
		t.Fatalf("entries = %v", entries)
	}
	if body["parent"] != e.home || body["git_root"] != nil {
		t.Fatalf("list 元数据 = %v", body)
	}
	// 二进制文件不回内容。
	os.WriteFile(filepath.Join(e.home, "blob.bin"), []byte("abc\x00def"), 0o644)
	status, body = e.do("GET", "/v1/fs/read?path=blob.bin", nil)
	if status != 200 || body["binary"] != true || body["content"] != "" {
		t.Fatalf("read binary = %d %v", status, body)
	}
	status, body = e.do("POST", "/v1/fs/rename", map[string]string{"from": "blob.bin", "to": "blob2.bin"})
	if status != 200 {
		t.Fatalf("rename = %d %v", status, body)
	}
	status, body = e.do("POST", "/v1/fs/delete", map[string]any{"path": "proj"})
	if status != 400 {
		t.Fatalf("非空目录不带 recursive 应拒绝：%d %v", status, body)
	}
	status, _ = e.do("POST", "/v1/fs/delete", map[string]any{"path": "proj", "recursive": true})
	if status != 200 {
		t.Fatalf("recursive delete = %d", status)
	}
	if _, err := os.Stat(filepath.Join(e.home, "proj")); !os.IsNotExist(err) {
		t.Fatal("目录应已删除")
	}
	status, body = e.do("GET", "/v1/fs/read?path=missing.txt", nil)
	if status != 404 || body["error"].(map[string]any)["code"] != CodeNotFound {
		t.Fatalf("missing = %d %v", status, body)
	}
	status, body = e.do("POST", "/v1/fs/delete", map[string]any{"path": "", "recursive": true})
	if status != 400 {
		t.Fatalf("删家目录应拒绝：%d %v", status, body)
	}
}

func gitAvailable(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("本机没有 git")
	}
}

// 列目录给被 Git 忽略的项打标：目录型与通配的规则、被忽略目录里的项都算，已跟踪的文件与仓库外的目录不标。
func TestListIgnored(t *testing.T) {
	gitAvailable(t)
	e := newEnv(t)
	repo := filepath.Join(e.home, "repo")
	for _, d := range []string{"node_modules/pkg", "src", "-dash"} {
		os.MkdirAll(filepath.Join(repo, d), 0o755)
	}
	for name, body := range map[string]string{
		".gitignore": "node_modules/\n*.log\ntracked.tmp\n-dash\n", "a.log": "", "keep.txt": "", "tracked.tmp": "", "*": "",
	} {
		os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-f", "tracked.tmp"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	ignoredOf := func(path string) map[string]bool {
		t.Helper()
		status, body := e.do("GET", "/v1/fs/list?path="+url.QueryEscape(path), nil)
		if status != 200 {
			t.Fatalf("list %s = %d %v", path, status, body)
		}
		out := map[string]bool{}
		for _, raw := range body["entries"].([]any) {
			entry := raw.(map[string]any)
			out[entry["name"].(string)] = entry["ignored"] == true
		}
		return out
	}
	want := map[string]bool{".gitignore": false, "a.log": true, "keep.txt": false, "tracked.tmp": false, "*": false, "-dash": true, "node_modules": true, "src": false}
	if got := ignoredOf("repo"); len(got) != len(want)+1 || !got["node_modules"] {
		t.Fatalf("仓库根 = %v", got)
	} else {
		for name, w := range want {
			if got[name] != w {
				t.Fatalf("%s ignored = %v，应为 %v（全部 %v）", name, got[name], w, got)
			}
		}
	}
	if got := ignoredOf("repo/node_modules"); !got["pkg"] {
		t.Fatalf("被忽略目录里的项 = %v", got)
	}
	if got := ignoredOf("~"); got["repo"] {
		t.Fatalf("仓库外不该打标 = %v", got)
	}
}

func TestGit(t *testing.T) {
	gitAvailable(t)
	e := newEnv(t)
	repo := filepath.Join(e.home, "repo")
	os.MkdirAll(repo, 0o755)
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@x")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	run("config", "user.name", "t")
	run("config", "user.email", "t@x")
	os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\n"), 0o644)
	run("add", "a.txt")
	run("commit", "-q", "-m", "first")

	status, body := e.do("GET", "/v1/fs/list?path=repo", nil)
	if status != 200 || body["git_root"] != repo {
		t.Fatalf("list git_root = %d %v", status, body)
	}
	os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\ntwo\n"), 0o644)
	os.WriteFile(filepath.Join(repo, "b.txt"), []byte("new\n"), 0o644)
	status, body = e.do("GET", "/v1/git/status?path=repo", nil)
	if status != 200 || body["branch"] != "main" {
		t.Fatalf("status = %d %v", status, body)
	}
	entries := body["entries"].([]any)
	if len(entries) != 2 {
		t.Fatalf("entries = %v", entries)
	}
	status, body = e.do("GET", "/v1/git/diff?path=repo&file=a.txt", nil)
	if status != 200 || !strings.Contains(body["diff"].(string), "+two") {
		t.Fatalf("diff = %d %v", status, body)
	}
	status, body = e.do("GET", "/v1/git/diff?path=repo&file=b.txt", nil)
	if status != 200 || !strings.Contains(body["diff"].(string), "+new") {
		t.Fatalf("untracked diff = %d %v", status, body)
	}
	if status, body = e.do("POST", "/v1/git/stage", map[string]any{"path": "repo", "files": []string{"a.txt", "b.txt"}}); status != 200 {
		t.Fatalf("stage = %d %v", status, body)
	}
	if status, body = e.do("POST", "/v1/git/stage", map[string]any{"path": "repo", "files": []string{"b.txt"}, "unstage": true}); status != 200 {
		t.Fatalf("unstage = %d %v", status, body)
	}
	status, body = e.do("GET", "/v1/git/status?path=repo", nil)
	var staged, untracked int
	for _, raw := range body["entries"].([]any) {
		en := raw.(map[string]any)
		if en["index"] == "M" {
			staged++
		}
		if en["untracked"] == true {
			untracked++
		}
	}
	if staged != 1 || untracked != 1 {
		t.Fatalf("staged=%d untracked=%d body=%v", staged, untracked, body)
	}
	if status, body = e.do("POST", "/v1/git/commit", map[string]string{"path": "repo", "message": "second"}); status != 200 {
		t.Fatalf("commit = %d %v", status, body)
	}
	status, body = e.do("GET", "/v1/git/log?path=repo&n=10", nil)
	commits := body["commits"].([]any)
	if status != 200 || len(commits) != 2 || commits[0].(map[string]any)["subject"] != "second" {
		t.Fatalf("log = %d %v", status, body)
	}
	status, body = e.do("POST", "/v1/git/checkout", map[string]any{"path": "repo", "branch": "feature", "create": true})
	if status != 200 {
		t.Fatalf("checkout = %d %v", status, body)
	}
	status, body = e.do("GET", "/v1/git/branches?path=repo", nil)
	branches := body["branches"].([]any)
	if status != 200 || len(branches) != 2 {
		t.Fatalf("branches = %d %v", status, body)
	}
	if status, body = e.do("POST", "/v1/git/discard", map[string]any{"path": "repo", "files": []string{"b.txt"}}); status != 200 {
		t.Fatalf("discard = %d %v", status, body)
	}
	if _, err := os.Stat(filepath.Join(repo, "b.txt")); !os.IsNotExist(err) {
		t.Fatal("未跟踪文件放弃后应被删除")
	}
	status, body = e.do("GET", "/v1/git/status?path="+url.QueryEscape(e.home), nil)
	if status != 404 || body["error"].(map[string]any)["code"] != CodeNotRepo {
		t.Fatalf("非仓库 = %d %v", status, body)
	}
	if status, _ = e.do("POST", "/v1/git/checkout", map[string]any{"path": "repo", "branch": "--evil"}); status != 400 {
		t.Fatalf("非法分支名 = %d", status)
	}
}

// TestGitShow：按原字节读 HEAD 与暂存区里的一版文件（diff 里的变更前 / 后图片）——两版各自对得上、Range 可用，
// 这一版里没有、是目录、超限、参数不对各有各的码；不是仓库与仓库目录不存在都不用 not_found（留给旧版兜底 404）。
func TestGitShow(t *testing.T) {
	gitAvailable(t)
	e := newEnv(t)
	repo := filepath.Join(e.home, "repo")
	os.MkdirAll(filepath.Join(repo, "sub"), 0o755)
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@x")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	show := func(file, rev string, header ...string) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, e.ts.URL+"/v1/git/show?"+url.Values{"path": {"repo"}, "file": {file}, "rev": {rev}}.Encode(), nil)
		if len(header) == 2 {
			req.Header.Set(header[0], header[1])
		}
		resp, err := e.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp, body
	}
	wantCode := func(file, rev string, status int, code string) {
		t.Helper()
		resp, body := show(file, rev)
		var out struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		json.Unmarshal(body, &out)
		if resp.StatusCode != status || out.Error.Code != code {
			t.Fatalf("%s@%s = %d %s，要 %d %s", file, rev, resp.StatusCode, body, status, code)
		}
	}
	run("init", "-q", "-b", "main")
	// 暂存区里没有 stage 0、HEAD 还没生出来：都当这一版里没有。
	wantCode("a.svg", "HEAD", http.StatusNotFound, CodeNotInRevision)
	v1 := []byte("<svg xmlns=\"http://www.w3.org/2000/svg\"><rect width=\"1\" height=\"1\"/></svg>\n")
	pic := []byte{0x89, 'P', 'N', 'G', 0x00, 0xff, '\n', 0x80}
	write("a.svg", v1)
	write("my pic.png", pic)
	write("sub/x.txt", []byte("x\n"))
	run("add", "-A")
	run("commit", "-q", "-m", "first")
	v2 := []byte("<svg xmlns=\"http://www.w3.org/2000/svg\"><circle r=\"1\"/></svg>\n")
	write("a.svg", v2)
	write("new.png", pic)
	run("add", "new.png")

	// 工作区改了还没暂存：HEAD 与暂存区都是旧版；暂存之后暂存区换成新版、HEAD 不变。
	for _, rev := range []string{"HEAD", "index"} {
		resp, body := show("a.svg", rev)
		if resp.StatusCode != 200 || !bytes.Equal(body, v1) || resp.Header.Get("Content-Type") != "application/octet-stream" {
			t.Fatalf("a.svg@%s = %d %q %q", rev, resp.StatusCode, body, resp.Header.Get("Content-Type"))
		}
	}
	run("add", "a.svg")
	if resp, body := show("a.svg", "index"); resp.StatusCode != 200 || !bytes.Equal(body, v2) {
		t.Fatalf("暂存后 a.svg@index = %d %q", resp.StatusCode, body)
	}
	if resp, body := show("a.svg", "HEAD"); resp.StatusCode != 200 || !bytes.Equal(body, v1) {
		t.Fatalf("暂存后 a.svg@HEAD = %d %q", resp.StatusCode, body)
	}
	// 二进制原样、名字带空格；Range 只取一段。
	if resp, body := show("my pic.png", "HEAD"); resp.StatusCode != 200 || !bytes.Equal(body, pic) {
		t.Fatalf("my pic.png = %d %q", resp.StatusCode, body)
	}
	if resp, body := show("my pic.png", "HEAD", "Range", "bytes=1-3"); resp.StatusCode != 206 || string(body) != "PNG" || resp.Header.Get("Content-Range") != "bytes 1-3/8" {
		t.Fatalf("Range = %d %q %q", resp.StatusCode, body, resp.Header.Get("Content-Range"))
	}
	// 新暂存的文件：暂存区里有、HEAD 里没有；目录不是文件。
	if resp, body := show("new.png", "index"); resp.StatusCode != 200 || !bytes.Equal(body, pic) {
		t.Fatalf("new.png@index = %d %q", resp.StatusCode, body)
	}
	wantCode("new.png", "HEAD", http.StatusNotFound, CodeNotInRevision)
	wantCode("sub", "HEAD", http.StatusBadRequest, CodeInvalidPath)
	// 超过上限不读内容。
	write("big.bin", make([]byte, gitShowMax+1))
	run("add", "big.bin")
	wantCode("big.bin", "index", http.StatusRequestEntityTooLarge, CodeTooLarge)
	// 参数不对。
	wantCode("a.svg", "worktree", http.StatusBadRequest, CodeBadRequest)
	for _, bad := range []string{"", "/etc/passwd", "../a.svg", "sub/../a.svg", "./a.svg", "a\nb"} {
		wantCode(bad, "HEAD", http.StatusBadRequest, CodeInvalidPath)
	}
	// 不是仓库、仓库目录不存在：都是 not_a_repository。
	for _, p := range []string{e.home, filepath.Join(e.home, "gone")} {
		status, body := e.do("GET", "/v1/git/show?"+url.Values{"path": {p}, "file": {"a.svg"}, "rev": {"HEAD"}}.Encode(), nil)
		if status != 404 || body["error"].(map[string]any)["code"] != CodeNotRepo {
			t.Fatalf("%s = %d %v", p, status, body)
		}
	}
}

// attach 走一遍 Upgrade 握手，回 wire 帧流。
func (e *testEnv) attach(name string) net.Conn {
	e.t.Helper()
	u, _ := url.Parse(e.ts.URL)
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		e.t.Fatal(err)
	}
	fmt.Fprintf(conn, "GET /v1/tmux/attach?name=%s&cols=80&rows=24 HTTP/1.1\r\nHost: %s\r\nUpgrade: %s\r\nConnection: Upgrade\r\n\r\n", name, u.Host, UpgradeProtocol)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		e.t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		raw, _ := io.ReadAll(resp.Body)
		e.t.Fatalf("attach = %d %s", resp.StatusCode, raw)
	}
	return conn
}

func TestTerminalAttach(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("本机没有 tmux")
	}
	if _, err := openPTY(); err != nil {
		t.Skipf("本机没有伪终端：%v", err)
	}
	e := newEnv(t)
	name := fmt.Sprintf("llmgate-test-%d", os.Getpid())
	t.Cleanup(func() { exec.Command("tmux", "kill-session", "-t", "="+name).Run() })

	conn := e.attach(name)
	defer conn.Close()
	marker := "llmgate-marker-ok"
	if err := wire.Write(conn, wire.Data, []byte("echo "+marker+"\n")); err != nil {
		t.Fatal(err)
	}
	if err := wire.Write(conn, wire.Resize, wire.ResizePayload(100, 30)); err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	fr := wire.NewReader(conn)
	var seen bytes.Buffer
	for {
		f, err := fr.Next()
		if err != nil {
			t.Fatalf("终端输出里没等到标记：%v；已收：%q", err, seen.String())
		}
		if f.Type == wire.Data {
			seen.Write(f.Payload)
		}
		// 回显一次 + 输出一次：出现两次才说明命令真的跑了。
		if strings.Count(seen.String(), marker) >= 2 {
			break
		}
	}
	status, body := e.do("GET", "/v1/tmux/sessions", nil)
	if status != 200 || body["available"] != true {
		t.Fatalf("sessions = %d %v", status, body)
	}
	found := false
	for _, raw := range body["sessions"].([]any) {
		if raw.(map[string]any)["name"] == name {
			found = true
		}
	}
	if !found {
		t.Fatalf("会话清单里没有 %s：%v", name, body)
	}
	// attach 顺手 source 了内嵌的 tmux.conf：文件落在 StateDir，鼠标模式与拖选绑定已生效。
	if raw, err := os.ReadFile(filepath.Join(e.srv.stateDir, tmuxConfName)); err != nil || !bytes.Equal(raw, tmuxConf) {
		t.Fatalf("StateDir 里的 tmux.conf 不对：%v", err)
	}
	for _, c := range [][]string{{"show", "-gv", "mouse"}, {"show", "-sv", "set-clipboard"}, {"show", "-gwv", "mode-keys"}} {
		cmd := exec.Command("tmux", c...)
		cmd.Env = e.srv.childEnv()
		out, err := cmd.Output()
		want := map[string]string{"mouse": "on", "set-clipboard": "on", "mode-keys": "vi"}[c[2]]
		if got := strings.TrimSpace(string(out)); err != nil || got != want {
			t.Fatalf("tmux %s = %q %v，想要 %q", c[2], got, err, want)
		}
	}
	keys := exec.Command("tmux", "list-keys", "-T", "copy-mode-vi", "MouseDragEnd1Pane")
	keys.Env = e.srv.childEnv()
	if out, err := keys.Output(); err != nil || !strings.Contains(string(out), "copy-selection-no-clear") {
		t.Fatalf("拖选绑定 = %q %v", out, err)
	}
	root := exec.Command("tmux", "list-keys", "-T", "root")
	root.Env = e.srv.childEnv()
	if out, _ := root.Output(); strings.Contains(string(out), "MouseDown3") {
		t.Fatalf("右键菜单仍绑定：%s", out)
	}
	conn.Close()
	if status, body = e.do("DELETE", "/v1/tmux/sessions/"+name, nil); status != 200 {
		t.Fatalf("kill = %d %v", status, body)
	}
	if status, body = e.do("DELETE", "/v1/tmux/sessions/"+name, nil); status != 404 {
		t.Fatalf("重复 kill = %d %v", status, body)
	}
	if status, _ = e.do("POST", "/v1/tmux/sessions", map[string]string{"name": "bad name"}); status != 400 {
		t.Fatalf("非法会话名 = %d", status)
	}
}

func TestInstallLayout(t *testing.T) {
	u, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	dir := filepath.Join(t.TempDir(), "etc")
	res, err := Install(InstallOptions{ConfigDir: dir, BinPath: "/opt/llmgate-devd", User: u.Username})
	if err != nil {
		t.Fatal(err)
	}
	if res.Socket != DefaultSocket {
		t.Fatalf("res = %+v", res)
	}
	lay := LayoutIn(dir)
	for _, p := range []string{lay.Config, res.UnitPath} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("缺文件 %s: %v", p, err)
		}
	}
	unit, _ := os.ReadFile(res.UnitPath)
	for _, want := range []string{"User=" + u.Username, "ExecStart=/opt/llmgate-devd serve --config-dir " + dir, "RuntimeDirectory=llmgate-devd", "RuntimeDirectoryMode=0700"} {
		if !strings.Contains(string(unit), want) {
			t.Fatalf("unit 缺 %q：%s", want, unit)
		}
	}
	if strings.Contains(string(unit), "network") {
		t.Fatalf("守护进程不依赖网络：%s", unit)
	}
	cfg, err := ReadConfig(lay.Config)
	if err != nil || cfg.Socket != DefaultSocket || cfg.User != u.Username {
		t.Fatalf("config = %+v %v", cfg, err)
	}
	// 重装换 socket 路径：幂等。
	res2, err := Install(InstallOptions{ConfigDir: dir, User: u.Username, Socket: "/tmp/x.sock"})
	if err != nil || res2.Socket != "/tmp/x.sock" {
		t.Fatalf("重装 = %+v %v", res2, err)
	}
	if cfg, _ = ReadConfig(lay.Config); cfg.Socket != "/tmp/x.sock" {
		t.Fatalf("重装后 config = %+v", cfg)
	}
	if _, err := Install(InstallOptions{ConfigDir: dir, User: "no-such-user-llmgate"}); err == nil {
		t.Fatal("不存在的用户应拒绝安装")
	}
	if err := Uninstall(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("卸载后目录应删除")
	}
	// 没有任何证书或密钥文件落下。
	if _, err := os.Stat(filepath.Join(dir, "trusted.pem")); !os.IsNotExist(err) {
		t.Fatal("不该再有 trusted.pem")
	}
}

// 新终端直接启动开发工具：工具名封闭；主机没有 gate → gate_missing、gate 没配 Key →
// gate_unconfigured，都不建会话；齐全时会话建好并把 `gate <tool>` 敲进去（这里的假 gate
// 只把参数写到文件里，证明命令真的在会话里跑了）。
func TestTmuxNewWithTool(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("本机没有 tmux")
	}
	e := newEnv(t)
	name := fmt.Sprintf("llmgate-tool-%d", os.Getpid())
	t.Cleanup(func() { exec.Command("tmux", "kill-session", "-t", "="+name).Run() })
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(e.home, ".config"))

	listed := func() bool {
		_, body := e.do("GET", "/v1/tmux/sessions", nil)
		for _, raw := range body["sessions"].([]any) {
			if raw.(map[string]any)["name"] == name {
				return true
			}
		}
		return false
	}
	code := func(body map[string]any) string {
		return body["error"].(map[string]any)["code"].(string)
	}

	if status, _ := e.do("POST", "/v1/tmux/sessions", map[string]string{"name": name, "tool": "vim"}); status != 400 {
		t.Fatalf("不认识的工具 = %d", status)
	}
	status, body := e.do("POST", "/v1/tmux/sessions", map[string]string{"name": name, "tool": "codex"})
	if status != 409 || code(body) != CodeGateMissing {
		t.Fatalf("没有 gate = %d %v", status, body)
	}
	if listed() {
		t.Fatal("没有 gate 时不该建会话")
	}
	// 假 gate：把收到的参数写进家目录的 gate-args，然后像真 gate 一样留在前台等「工具」
	// （这里是 sleep）——会话清单要靠这棵进程树认出正在跑的工具。
	bin := filepath.Join(e.home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(e.home, "gate-args")
	if err := os.WriteFile(filepath.Join(bin, "gate"), []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" > '"+argsFile+"'\nsleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	status, body = e.do("POST", "/v1/tmux/sessions", map[string]string{"name": name, "tool": "codex"})
	if status != 409 || code(body) != CodeGateUnconfigured {
		t.Fatalf("gate 没配 Key = %d %v", status, body)
	}
	cfgDir := filepath.Join(e.home, ".config", "gate")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{"base_url":"http://192.168.1.10","api_key":"sk_example_only"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// 会话里的登录 shell 要找得到假 gate：把 ~/.local/bin 放进守护进程的 PATH（真机上由
	// 安装脚本写进 shell 启动文件）。
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	status, body = e.do("POST", "/v1/tmux/sessions", map[string]string{"name": name, "dir": e.home, "tool": "codex"})
	if status != 200 {
		t.Fatalf("带工具建会话 = %d %v", status, body)
	}
	if !listed() {
		t.Fatal("会话清单里没有新会话")
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		if raw, err := os.ReadFile(argsFile); err == nil {
			if got := strings.TrimSpace(string(raw)); got != "codex --dangerously-bypass-approvals-and-sandbox" {
				t.Fatalf("gate 收到的参数 = %q", got)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("会话里没等到 gate codex 跑起来")
		}
		time.Sleep(100 * time.Millisecond)
	}
	// 清单认出会话里在跑 codex：从 pane 的 shell 沿子进程树找到 `sh …/gate codex`。
	for {
		_, body := e.do("GET", "/v1/tmux/sessions", nil)
		tool, state := "", ""
		for _, raw := range body["sessions"].([]any) {
			if m := raw.(map[string]any); m["name"] == name {
				tool, _ = m["tool"].(string)
				state, _ = m["state"].(string)
			}
		}
		if tool == "codex" {
			// 假 gate 什么界面都不画，屏幕上只有敲进去的命令：空闲。
			if state != ToolIdle {
				t.Fatalf("会话里的工具运行态 = %q，想要 %q", state, ToolIdle)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("会话清单没标出正在跑的工具：tool=%q", tool)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if status, _ := e.do("DELETE", "/v1/tmux/sessions/"+name, nil); status != 200 {
		t.Fatalf("kill = %d", status)
	}
}

// 会话清单带回工具的运行态：假工具（脚本名就是 codex）在 tmux 会话里画执行中的状态行并一直刷新、
// 停在审批提示上、或只留一个输入提示，清单分别标 busy / waiting / idle；没跑工具的会话不标。
func TestTmuxToolState(t *testing.T) {
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("本机没有 tmux")
	}
	e := newEnv(t)
	tool := filepath.Join(t.TempDir(), "codex")
	script := `#!/bin/sh
case "$1" in
busy) i=0; while :; do printf '\r* Working (%ss - esc to interrupt)' "$i"; i=$((i+1)); sleep 0.2; done ;;
waiting) printf 'Would you like to run the following command?\n\n  $ npm test\n\n> 1. Yes, proceed (y)\n  3. No, and tell Codex what to do differently (esc)\n' ;;
*) printf '> Ask Codex to do anything\n' ;;
esac
sleep 60
`
	if err := os.WriteFile(tool, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	for _, mode := range []string{"busy", "waiting", "idle", "shell"} {
		name := fmt.Sprintf("llmgate-state-%s-%d", mode, os.Getpid())
		args := []string{"new-session", "-d", "-s", name, "-x", "100", "-y", "30"}
		if mode == "shell" {
			args = append(args, "sleep 60")
			want[name] = ""
		} else {
			args = append(args, tool, mode)
			want[name] = mode
		}
		if out, err := exec.Command(tmux, args...).CombinedOutput(); err != nil {
			t.Fatalf("tmux new-session %s：%v %s", mode, err, out)
		}
		t.Cleanup(func() { exec.Command(tmux, "kill-session", "-t", "="+name).Run() })
	}
	// 本机 tmux 的 list-panes 认得 paneFormat：每个 pane 都读得出 pane id 与刚才的最后输出时刻
	// （读不出来时运行态只凭字样判，下面执行中的那条就测不出静默门槛）。
	raw, err := exec.Command(tmux, "list-panes", "-a", "-F", paneFormat).Output()
	if err != nil {
		t.Fatal(err)
	}
	panes := parsePanes(string(raw))
	for name := range want {
		ps := panes[name]
		if len(ps) != 1 || !strings.HasPrefix(ps[0].id, "%") || time.Since(ps[0].activity) > time.Minute || time.Until(ps[0].activity) > time.Minute {
			t.Fatalf("%s 的 pane 读数 = %+v（原文 %q）", name, ps, raw)
		}
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		_, body := e.do("GET", "/v1/tmux/sessions", nil)
		got := map[string]string{}
		for _, raw := range body["sessions"].([]any) {
			m := raw.(map[string]any)
			name, _ := m["name"].(string)
			if _, ok := want[name]; !ok {
				continue
			}
			tool, _ := m["tool"].(string)
			state, _ := m["state"].(string)
			if state != "" && tool != "codex" {
				t.Fatalf("%s：没认出工具却标了运行态 %q（tool=%q）", name, state, tool)
			}
			got[name] = state
		}
		done := len(got) == len(want)
		for name, w := range want {
			done = done && got[name] == w
		}
		if done {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("会话的工具运行态 = %v，想要 %v", got, want)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// 新终端直接启动开发工具（不经 gate）：会话清单的 launch 报出 gate 状态与已装的工具（PATH、
// gate 关联表里的程序都算）；没装的答 tool_missing、不建会话；装了的在会话里敲它自己的程序
// ——PATH 上的只敲名字，关联表里的敲引起来的绝对路径（这里特意带空格）；有审批放行参数的
// 工具（grok）接在程序后面，没有的（opencode、cursor）不带参数。
func TestTmuxNewDirect(t *testing.T) {
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("本机没有 tmux")
	}
	e := newEnv(t)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(e.home, ".config"))
	names := []string{fmt.Sprintf("llmgate-direct-%d-a", os.Getpid()), fmt.Sprintf("llmgate-direct-%d-b", os.Getpid()), fmt.Sprintf("llmgate-direct-%d-c", os.Getpid())}
	t.Cleanup(func() {
		for _, name := range names {
			exec.Command("tmux", "kill-session", "-t", "="+name).Run()
		}
	})
	// PATH 只留一个临时目录与系统目录，别让开发机上真装的工具混进来。
	bin := t.TempDir()
	t.Setenv("PATH", strings.Join([]string{bin, filepath.Dir(tmux), "/usr/bin", "/bin"}, string(os.PathListSeparator)))
	fake := func(path, marker string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf 'ran %s\\n' \"$*\" > '"+marker+"'\nsleep 60\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	openMarker := filepath.Join(e.home, "opencode-ran")
	fake(filepath.Join(bin, "opencode"), openMarker)
	// grok 也走关联表的绝对路径：开发机上可能真装了 grok，会话里的登录 shell 按自己的 PATH
	// 找名字会找到它。
	grokMarker := filepath.Join(e.home, "grok-ran")
	grokPath := filepath.Join(e.home, "grok build", "grok")
	fake(grokPath, grokMarker)
	cursorMarker := filepath.Join(e.home, "cursor-ran")
	cursorPath := filepath.Join(e.home, "cursor agent", "cursor-agent")
	fake(cursorPath, cursorMarker)
	// Antigravity CLI 的官方安装落 ~/.local/bin/agy（不在 PATH 上也认）。
	fake(filepath.Join(e.home, ".local", "bin", "agy"), filepath.Join(e.home, "agy-ran"))
	cfgDir := filepath.Join(e.home, ".config", "gate")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg, _ := json.Marshal(map[string]any{"base_url": "http://192.168.1.10", "tools": map[string]any{"cursor": map[string]string{"binary_path": cursorPath}, "grok": map[string]string{"binary_path": grokPath}}})
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}

	_, body := e.do("GET", "/v1/tmux/sessions", nil)
	launch := body["launch"].(map[string]any)
	if launch["gate"] != CodeGateMissing {
		t.Fatalf("launch.gate = %v", launch["gate"])
	}
	var tools []string
	for _, v := range launch["tools"].([]any) {
		tools = append(tools, v.(string))
	}
	if strings.Join(tools, ",") != "grok,cursor,antigravity,opencode" {
		t.Fatalf("launch.tools = %v", tools)
	}

	status, body := e.do("POST", "/v1/tmux/sessions", map[string]any{"name": names[0], "tool": "mcode", "direct": true})
	if status != 409 || body["error"].(map[string]any)["code"] != CodeToolMissing {
		t.Fatalf("没装的工具 = %d %v", status, body)
	}
	// 不经 gate：主机没有 gate 也照样能起。
	for i, tool := range []string{"opencode", "cursor", "grok"} {
		if status, body := e.do("POST", "/v1/tmux/sessions", map[string]any{"name": names[i], "dir": e.home, "tool": tool, "direct": true}); status != 200 {
			t.Fatalf("直接启动 %s = %d %v", tool, status, body)
		}
	}
	deadline := time.Now().Add(15 * time.Second)
	for marker, want := range map[string]string{openMarker: "ran", cursorMarker: "ran", grokMarker: "ran --always-approve"} {
		for {
			if raw, err := os.ReadFile(marker); err == nil && len(raw) > 0 {
				if got := strings.TrimSpace(string(raw)); got != want {
					t.Fatalf("%s 收到 %q，想要 %q", filepath.Base(marker), got, want)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("会话里没等到 %s", filepath.Base(marker))
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
}

func TestToolBinary(t *testing.T) {
	for tool, want := range map[string]string{"cursor": "cursor-agent", "antigravity": "agy", "codex": "codex", "mcode": "mcode"} {
		if got := toolBinary(tool); got != want {
			t.Errorf("toolBinary(%q) = %q，想要 %q", tool, got, want)
		}
	}
	if err := ValidTool("antigravity"); err != nil {
		t.Fatal(err)
	}
}

func TestWithApproveArgs(t *testing.T) {
	for _, c := range []struct{ command, tool, want string }{
		{"gate claude", "claude", "gate claude --dangerously-skip-permissions"},
		{"gate codex", "codex", "gate codex --dangerously-bypass-approvals-and-sandbox"},
		{"'/home/a b/grok'", "grok", "'/home/a b/grok' --always-approve"},
		{"claude", "claude", "claude --dangerously-skip-permissions"},
		{"cursor-agent", "cursor", "cursor-agent"},
		{"gate opencode", "opencode", "gate opencode"},
	} {
		if got := withApproveArgs(c.command, c.tool); got != c.want {
			t.Errorf("withApproveArgs(%q, %q) = %q，想要 %q", c.command, c.tool, got, c.want)
		}
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"/usr/local/bin/codex":   "/usr/local/bin/codex",
		"/home/a b/cursor-agent": "'/home/a b/cursor-agent'",
		"/tmp/it's":              `'/tmp/it'\''s'`,
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q，想要 %q", in, got, want)
		}
	}
}

// 从 argv 认工具：`gate <tool>` 优先且不认表外的工具名；可执行名或解释器后的脚本名命中
// 表里的也认；子进程树里 gate 的读数盖过直接运行的工具名。
func TestDevToolDetect(t *testing.T) {
	cases := []struct {
		argv    []string
		tool    string
		viaGate bool
	}{
		{[]string{"gate", "codex"}, "codex", true},
		{[]string{"/home/dev/.local/bin/gate", "cursor", "--foo"}, "cursor", true},
		{[]string{"/bin/sh", "/home/dev/.local/bin/gate", "grok"}, "grok", true},
		{[]string{"gate", "vim"}, "", false},
		{[]string{"gate"}, "", false},
		{[]string{"/usr/local/bin/claude", "--settings", "x"}, "claude", false},
		{[]string{"node", "/usr/local/bin/claude"}, "claude", false},
		{[]string{"/home/dev/.local/bin/cursor-agent"}, "cursor", false},
		{[]string{"opencode"}, "opencode", false},
		{[]string{"gate", "antigravity", "-p", "hi"}, "antigravity", true},
		{[]string{"/home/dev/.local/bin/agy", "--gemini_dir=/x"}, "antigravity", false},
		{[]string{"/opt/antigravity/antigravity"}, "antigravity", false},
		{[]string{"bash", "-l"}, "", false},
		{nil, "", false},
	}
	for _, c := range cases {
		tool, viaGate := devToolOf(c.argv)
		if tool != c.tool || viaGate != c.viaGate {
			t.Errorf("devToolOf(%q) = %q %v，想要 %q %v", c.argv, tool, viaGate, c.tool, c.viaGate)
		}
	}
	tbl := &procTable{procs: map[int]procInfo{
		10: {ppid: 1, argv: []string{"bash", "-l"}},
		11: {ppid: 10, argv: []string{"gate", "claude"}},
		12: {ppid: 11, argv: []string{"/opt/claude/claude"}},
		20: {ppid: 1, argv: []string{"zsh"}},
		21: {ppid: 20, argv: []string{"vim"}},
		30: {ppid: 1, argv: []string{"bash"}},
		31: {ppid: 30, argv: []string{"opencode"}},
	}, children: map[int][]int{1: {10, 20, 30}, 10: {11}, 11: {12}, 20: {21}, 30: {31}}}
	for pid, want := range map[int]string{10: "claude", 20: "", 30: "opencode", 99: ""} {
		if got := tbl.toolOf(pid); got != want {
			t.Errorf("toolOf(%d) = %q，想要 %q", pid, got, want)
		}
	}
	if got := (*procTable)(nil).toolOf(10); got != "" {
		t.Errorf("nil 进程表 = %q", got)
	}
	// 真 /proc：本测试进程自己一定在表里，且父进程对得上。
	if runtime.GOOS == "linux" {
		snap := snapshotProcs()
		if snap == nil {
			t.Fatal("读不到 /proc")
		}
		if p, ok := snap.procs[os.Getpid()]; !ok || p.ppid != os.Getppid() {
			t.Fatalf("/proc 快照里的本进程 = %+v %v", p, ok)
		}
	}
}

// 按一屏字样与静默时长判运行态：各工具执行中的状态行、审批与选择提示（含 Claude Code 在框里
// 折了行的选项）、空闲的输入框；只有字样没有输出（旧字样）、只有输出没有字样（打字）、审批字样
// 离屏幕底部太远都不算。
func TestToolScreenState(t *testing.T) {
	const fresh, stale = time.Second, 30 * time.Second
	claudeIdle := `⏺ 已经改好了，测试全部通过。

────────────────────────────────────────────────────────────
>
────────────────────────────────────────────────────────────
  ? for shortcuts`
	claudeBusy := `> 帮我看看这个仓库

⏺ Bash(ls -la)
  ⎿  total 48
     drwxr-xr-x  8 dev dev 4096 .

✻ Pondering… (12s · ↓ 1.2k tokens · esc to interrupt)

────────────────────────────────────────────────────────────
>
────────────────────────────────────────────────────────────
  ⏵⏵ bypass permissions on (shift+tab to cycle)`
	claudeApproval := `╭──────────────────────────────────────╮
│ Bash command                         │
│                                      │
│   npm test                           │
│   Run the test suite                 │
│                                      │
│ Do you want to proceed?              │
│ ❯ 1. Yes                             │
│   2. Yes, and don't ask again for    │
│   npm test commands in /home/dev/app │
│   3. No, and tell Claude what to do  │
│   differently (esc)                  │
╰──────────────────────────────────────╯`
	claudePlan := ` Claude has written up a plan and is ready to execute. Would you like to proceed?

 ❯ 1. Yes, and auto-accept edits
   2. Yes, and manually approve edits
   3. No, keep planning

 shift+tab to approve with this feedback`
	claudeQuestion := ` ☐ 部署方式

 要部署到哪台板子？

 ❯ 1. 开发板
   2. 测试板
   3. Type something.

 Enter to select · ↑/↓ to navigate · Esc to cancel`
	codexBusy := `› 修一下登录页的样式

• Explored
  └ Read login.tsx

• Working (8s • esc to interrupt)

› Ask Codex to do anything

  100% context left · ? for shortcuts`
	codexApproval := `  Would you like to run the following command?

  Reason: 需要跑测试确认改动

  $ npm test

› 1. Yes, proceed (y)
  2. Yes, and don't ask again for this command (p)
  3. No, and tell Codex what to do differently (esc)

  Press enter to confirm or esc to cancel`
	// 回复里提到审批选项，但离屏幕底部超过 waitingLines 行：只是空闲。
	codexIdleQuoted := "• 不对时选 No, and tell Codex what to do differently 即可。\n" + strings.Repeat("  - 一行说明\n", waitingLines) + "\n› Ask Codex to do anything\n\n  100% context left"
	cursorBusy := `  ⬢ Generating.

 ┌──────────────────────────────────────────────┐
 │ → Add a follow-up              ctrl+c to stop │
 └──────────────────────────────────────────────┘`
	cursorApproval := ` Run this command?
 npm test
 → Run (y)   Skip (esc or n)`
	agyBusy := `⠏ Thinking about the plan (esc to cancel, 3s)`

	cases := []struct {
		name   string
		screen string
		quiet  time.Duration
		want   string
	}{
		{"claude 空闲", claudeIdle, stale, ToolIdle},
		{"claude 空闲时打字", claudeIdle, 0, ToolIdle},
		{"claude 执行中", claudeBusy, fresh, ToolBusy},
		{"claude 旧的状态行", claudeBusy, stale, ToolIdle},
		{"claude 审批（框里折行）", claudeApproval, stale, ToolWaiting},
		{"claude 计划确认", claudePlan, stale, ToolWaiting},
		{"claude 选择题（正在挑选项）", claudeQuestion, fresh, ToolWaiting},
		{"codex 执行中", codexBusy, fresh, ToolBusy},
		{"codex 审批", codexApproval, fresh, ToolWaiting},
		{"codex 回复里提到审批字样", codexIdleQuoted, stale, ToolIdle},
		{"cursor 执行中", cursorBusy, fresh, ToolBusy},
		{"cursor 审批", cursorApproval, stale, ToolWaiting},
		{"antigravity 执行中", agyBusy, fresh, ToolBusy},
		{"空屏", "", 0, ToolIdle},
	}
	for _, c := range cases {
		if got := screenState([]byte(c.screen), c.quiet); got != c.want {
			t.Errorf("%s：screenState = %q，想要 %q", c.name, got, c.want)
		}
	}
}

// list-panes 的行：按会话归组，pid 读不出来的行不要；pane id 与最后输出时刻缺了或读不出来照留。
func TestParsePanes(t *testing.T) {
	raw := "ws-a-main\t101\t%0\t1793123547\nws-a-main\t102\t%1\t\nws-b\tx\t%2\t1793123547\nold\t103\nbad\t104\tnope\t-5\n\n"
	got := parsePanes(raw)
	want := map[string][]tmuxPane{
		"ws-a-main": {{pid: 101, id: "%0", activity: time.Unix(1793123547, 0)}, {pid: 102, id: "%1"}},
		"old":       {{pid: 103}},
		"bad":       {{pid: 104}},
	}
	if len(got) != len(want) {
		t.Fatalf("parsePanes = %+v", got)
	}
	for name, panes := range want {
		if len(got[name]) != len(panes) {
			t.Fatalf("%s = %+v，想要 %+v", name, got[name], panes)
		}
		for i, p := range panes {
			if g := got[name][i]; g.pid != p.pid || g.id != p.id || !g.activity.Equal(p.activity) {
				t.Errorf("%s[%d] = %+v，想要 %+v", name, i, g, p)
			}
		}
	}
}

// TestFSRaw：按原字节读写——PUT 流式落盘（临时文件 + rename）、GET 带 Content-Type 与 Range、
// 目录 / 缺失 / 超限的拒绝。
func TestFSRaw(t *testing.T) {
	e := newEnv(t)
	payload := bytes.Repeat([]byte("0123456789"), 1000)
	put := func(path string, body []byte) (int, map[string]any) {
		req, _ := http.NewRequest(http.MethodPut, e.ts.URL+"/v1/fs/raw?path="+path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/octet-stream")
		resp, err := e.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		raw, _ := io.ReadAll(resp.Body)
		json.Unmarshal(raw, &out)
		return resp.StatusCode, out
	}
	if err := os.Mkdir(filepath.Join(e.home, "media"), 0o755); err != nil {
		t.Fatal(err)
	}
	status, body := put("media/clip.bin", payload)
	if status != 200 || body["size"] != float64(len(payload)) || body["path"] != filepath.Join(e.home, "media/clip.bin") {
		t.Fatalf("PUT raw = %d %v", status, body)
	}
	if data, err := os.ReadFile(filepath.Join(e.home, "media/clip.bin")); err != nil || !bytes.Equal(data, payload) {
		t.Fatalf("落盘内容不符: %v", err)
	}
	entries, _ := os.ReadDir(filepath.Join(e.home, "media"))
	if len(entries) != 1 {
		t.Fatalf("目录里留下了临时文件: %d 项", len(entries))
	}
	// 目录不能当文件写；父目录不存在报错。
	if status, _ := put("media", []byte("x")); status != 400 {
		t.Fatalf("PUT 到目录 = %d", status)
	}
	if status, _ := put("nope/x.bin", []byte("x")); status/100 == 2 {
		t.Fatalf("父目录不存在应失败，得到 %d", status)
	}
	// GET：整份、Range、缺失。
	resp, err := e.client.Get(e.ts.URL + "/v1/fs/raw?path=media/clip.bin")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Equal(got, payload) || resp.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("GET raw = %d，%d 字节，Accept-Ranges=%q", resp.StatusCode, len(got), resp.Header.Get("Accept-Ranges"))
	}
	req, _ := http.NewRequest(http.MethodGet, e.ts.URL+"/v1/fs/raw?path=media/clip.bin", nil)
	req.Header.Set("Range", "bytes=10-19")
	resp, err = e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 206 || string(got) != "0123456789" || resp.Header.Get("Content-Range") != "bytes 10-19/10000" {
		t.Fatalf("Range = %d %q %q", resp.StatusCode, got, resp.Header.Get("Content-Range"))
	}
	if status, body := e.do("GET", "/v1/fs/raw?path=media/missing.bin", nil); status != 404 || body["error"] == nil {
		t.Fatalf("缺失文件 = %d %v", status, body)
	}
	if status, _ := e.do("GET", "/v1/fs/raw?path=media", nil); status != 400 {
		t.Fatalf("读目录 = %d", status)
	}
	// 按扩展名给 Content-Type。
	put("media/a.png", []byte("not really png"))
	resp, _ = e.client.Get(e.ts.URL + "/v1/fs/raw?path=media/a.png")
	resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "image/png" {
		t.Fatalf("Content-Type = %q", ct)
	}
}
