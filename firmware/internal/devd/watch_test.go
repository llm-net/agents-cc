package devd

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"
)

type watchConn struct {
	t      *testing.T
	conn   net.Conn
	events chan WatchEvent
}

func (e *testEnv) watch() *watchConn {
	e.t.Helper()
	if runtime.GOOS != "linux" {
		e.t.Skip("文件监视只在 Linux 上")
	}
	u, _ := url.Parse(e.ts.URL)
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { conn.Close() })
	fmt.Fprintf(conn, "GET /v1/fs/watch HTTP/1.1\r\nHost: %s\r\nUpgrade: %s\r\nConnection: Upgrade\r\n\r\n", u.Host, WatchProtocol)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		raw, _ := io.ReadAll(resp.Body)
		e.t.Fatalf("watch = %d %s", resp.StatusCode, raw)
	}
	w := &watchConn{t: e.t, conn: conn, events: make(chan WatchEvent, 64)}
	go func() {
		defer close(w.events)
		for {
			line, err := br.ReadBytes('\n')
			if err != nil {
				return
			}
			var ev WatchEvent
			if json.Unmarshal(line, &ev) == nil {
				w.events <- ev
			}
		}
	}()
	return w
}

// subscribe 发一份订阅并等到它的 ready（之前到的改动丢掉）。
func (w *watchConn) subscribe(req WatchRequest) WatchEvent {
	w.t.Helper()
	b, _ := json.Marshal(req)
	if _, err := w.conn.Write(append(b, '\n')); err != nil {
		w.t.Fatal(err)
	}
	return w.waitFor("ready", func(ev WatchEvent) bool { return ev.Ready })
}

func (w *watchConn) waitFor(what string, match func(WatchEvent) bool) WatchEvent {
	w.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-w.events:
			if !ok {
				w.t.Fatalf("等 %s 时连接断了", what)
			}
			if ev.Error != "" {
				w.t.Fatalf("等 %s 时收到错误：%s", what, ev.Error)
			}
			if match(ev) {
				return ev
			}
		case <-deadline:
			w.t.Fatalf("等 %s 超时", what)
		}
	}
}

// quiet 断言 d 之内没有改动送来。
func (w *watchConn) quiet(what string, d time.Duration) {
	w.t.Helper()
	select {
	case ev := <-w.events:
		w.t.Fatalf("%s 不该有改动：%+v", what, ev)
	case <-time.After(d):
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// 订阅目录：只报订阅里那一层的改动，回报用订阅里的原样路径；展开着的目录删了又建回来照样监视。
func TestWatchDirs(t *testing.T) {
	e := newEnv(t)
	a := filepath.Join(e.home, "a")
	sub := filepath.Join(a, "sub")
	other := filepath.Join(e.home, "other")
	for _, d := range []string{sub, other} {
		os.MkdirAll(d, 0o755)
	}
	w := e.watch()
	if ev := w.subscribe(WatchRequest{Dirs: []string{"a"}}); ev.Partial {
		t.Fatalf("ready = %+v", ev)
	}
	writeFile(t, filepath.Join(a, "x.txt"), "1")
	ev := w.waitFor("a 的改动", func(ev WatchEvent) bool { return len(ev.Dirs) > 0 })
	if !slices.Equal(ev.Dirs, []string{"a"}) || ev.Repo || ev.Git {
		t.Fatalf("改动 = %+v", ev)
	}
	writeFile(t, filepath.Join(sub, "deep.txt"), "1")
	writeFile(t, filepath.Join(other, "y.txt"), "1")
	w.quiet("没订阅的目录", 400*time.Millisecond)

	w.subscribe(WatchRequest{Dirs: []string{a, sub}})
	if err := os.RemoveAll(sub); err != nil {
		t.Fatal(err)
	}
	os.Mkdir(sub, 0o755)
	w.waitFor("sub 删了又建", func(ev WatchEvent) bool { return slices.Contains(ev.Dirs, sub) })
	time.Sleep(300 * time.Millisecond)
	writeFile(t, filepath.Join(sub, "again.txt"), "1")
	w.waitFor("重建的 sub 里的改动", func(ev WatchEvent) bool { return slices.Equal(ev.Dirs, []string{sub}) })

	// 收起：不再报。
	w.subscribe(WatchRequest{Dirs: []string{a}})
	writeFile(t, filepath.Join(sub, "later.txt"), "1")
	w.quiet("收起的目录", 400*time.Millisecond)
}

// 仓库：工作树里任何没被忽略的目录有改动都报 repo，暂存区变了报 git，新建的目录随即监视上，被忽略的目录不进去。
func TestWatchRepo(t *testing.T) {
	gitAvailable(t)
	e := newEnv(t)
	repo := filepath.Join(e.home, "repo")
	for _, d := range []string{"src/deep", "node_modules/pkg"} {
		os.MkdirAll(filepath.Join(repo, d), 0o755)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@x")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main")
	writeFile(t, filepath.Join(repo, ".gitignore"), "node_modules/\nbuild/\n")
	writeFile(t, filepath.Join(repo, "src/deep/a.txt"), "1")
	git("add", ".")
	git("commit", "-q", "-m", "first")

	w := e.watch()
	if ev := w.subscribe(WatchRequest{Dirs: []string{repo}, Repo: repo}); ev.Partial {
		t.Fatalf("ready = %+v", ev)
	}
	writeFile(t, filepath.Join(repo, "src/deep/a.txt"), "2")
	ev := w.waitFor("深处的改动", func(ev WatchEvent) bool { return ev.Repo })
	if len(ev.Dirs) != 0 {
		t.Fatalf("没展开的目录不该报 dirs：%+v", ev)
	}

	writeFile(t, filepath.Join(repo, "node_modules/pkg/x.js"), "1")
	w.quiet("被忽略的目录", 400*time.Millisecond)

	git("add", "src/deep/a.txt")
	w.waitFor("暂存区", func(ev WatchEvent) bool { return ev.Git })
	git("commit", "-q", "-m", "second")
	w.waitFor("提交", func(ev WatchEvent) bool { return ev.Git })

	// 新建的目录：先报一次，之后它里面的改动也报。
	os.Mkdir(filepath.Join(repo, "src/new"), 0o755)
	w.waitFor("新目录", func(ev WatchEvent) bool { return ev.Repo })
	time.Sleep(300 * time.Millisecond)
	writeFile(t, filepath.Join(repo, "src/new/y.txt"), "1")
	w.waitFor("新目录里的改动", func(ev WatchEvent) bool { return ev.Repo })

	// 新建的被忽略目录：建出来那一下在仓库顶层报，之后不进去。
	os.Mkdir(filepath.Join(repo, "build"), 0o755)
	ev = w.waitFor("顶层新目录", func(ev WatchEvent) bool { return ev.Repo })
	if !slices.Equal(ev.Dirs, []string{repo}) {
		t.Fatalf("顶层展开着，应报 dirs：%+v", ev)
	}
	time.Sleep(300 * time.Millisecond)
	writeFile(t, filepath.Join(repo, "build/out.bin"), "1")
	w.quiet("新建的被忽略目录", 400*time.Millisecond)

	// 挪走的目录不再报；换掉仓库后旧仓库不再报。
	if err := os.Rename(filepath.Join(repo, "src/new"), filepath.Join(e.home, "moved")); err != nil {
		t.Fatal(err)
	}
	w.waitFor("挪走", func(ev WatchEvent) bool { return ev.Repo })
	time.Sleep(300 * time.Millisecond)
	writeFile(t, filepath.Join(e.home, "moved/z.txt"), "1")
	w.quiet("挪出仓库的目录", 400*time.Millisecond)

	w.subscribe(WatchRequest{Dirs: []string{e.home}})
	writeFile(t, filepath.Join(repo, "src/deep/a.txt"), "3")
	w.quiet("换掉的仓库", 400*time.Millisecond)
}

func TestWatchRequiresUpgrade(t *testing.T) {
	e := newEnv(t)
	if status, _ := e.do("GET", "/v1/fs/watch", nil); status != http.StatusUpgradeRequired {
		t.Fatalf("没带 Upgrade = %d", status)
	}
}

// fakeNotifier 只记 watch，不出事件：用来验递归展开的上限。
type fakeNotifier struct {
	next  int
	limit int
	added map[string]int
}

func (f *fakeNotifier) add(dir string) (int, error) {
	if len(f.added) >= f.limit {
		return 0, errWatchLimit
	}
	f.next++
	f.added[dir] = f.next
	return f.next, nil
}

func (f *fakeNotifier) remove(wd int) {
	for p, w := range f.added {
		if w == wd {
			delete(f.added, p)
		}
	}
}

func (f *fakeNotifier) read([]byte) ([]rawEvent, error) { return nil, errors.New("fake") }
func (f *fakeNotifier) close()                          {}

// 递归展开到会话上限或内核上限都停下并报 partial；订阅目录先占位，不被仓库挤掉；换掉仓库即收回它的 watch。
func TestWatchLimit(t *testing.T) {
	gitAvailable(t)
	e := newEnv(t)
	repo := filepath.Join(e.home, "repo")
	for i := range 6 {
		os.MkdirAll(filepath.Join(repo, fmt.Sprintf("d%d", i)), 0o755)
	}
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}

	fn := &fakeNotifier{limit: 1 << 20, added: map[string]int{}}
	ws := newWatchSession(e.srv, fn)
	ws.limit = 4
	ws.subscribe(WatchRequest{Dirs: []string{e.home}, Repo: repo})
	if !ws.partial() || ws.repo == nil || len(ws.repo.dirs)+len(ws.repo.meta) != 4 {
		t.Fatalf("会话上限：partial=%v repo=%+v", ws.partial(), ws.repo)
	}
	if _, ok := fn.added[e.home]; !ok {
		t.Fatal("订阅目录没监视上")
	}
	ws.subscribe(WatchRequest{Dirs: []string{e.home}})
	if ws.partial() || len(fn.added) != 1 {
		t.Fatalf("换掉仓库后 partial=%v watches=%v", ws.partial(), fn.added)
	}

	fn = &fakeNotifier{limit: 3, added: map[string]int{}}
	ws = newWatchSession(e.srv, fn)
	ws.subscribe(WatchRequest{Dirs: []string{e.home}, Repo: repo})
	if !ws.partial() || len(fn.added) != 3 {
		t.Fatalf("内核上限：partial=%v watches=%v", ws.partial(), fn.added)
	}
}

func TestWithin(t *testing.T) {
	for _, c := range []struct {
		base, p string
		want    bool
	}{
		{"/a", "/a", true}, {"/a", "/a/b", true}, {"/a", "/ab", false}, {"/a/b", "/a", false}, {"/", "/x", true},
	} {
		if got := within(c.base, c.p); got != c.want {
			t.Fatalf("within(%q, %q) = %v", c.base, c.p, got)
		}
	}
}
