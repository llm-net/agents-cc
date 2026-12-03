package devd

// 文件监视：GET /v1/fs/watch 带 Upgrade: llmgate-watch，101 之后两个方向都是一行一个 JSON（NDJSON）。
//
// 界面经设备发订阅（WatchRequest，每次整份替换）：dirs 是文件树此刻看得见的目录（树根与展开着的子目录，
// 每个只看这一层），repo 是 Git 面板选中的仓库（整棵工作树递归监视，不进 .git 与被 Git 忽略的目录，另看
// git 目录顶层与 refs 下的引用）。守护进程每应用一份订阅回一行 ready，之后把改动攒 watchBatchDelay 一批
// 发回（WatchEvent）：dirs 是列表变了的订阅目录，repo 是工作树里有改动（git status 可能变了），git 是暂存区、
// HEAD 或引用变了；partial 是有目录没监视上（到了 watch 上限）。内核事件队列溢出时三样全报。
//
// 对齐 code-server（VS Code）：它在服务端用 @parcel/watcher（Linux 上即 inotify）递归监视工作区、改动合并
// 75 ms 推给浏览器；这里同样由守护进程监视、经设备那条 WebSocket 推，界面再按资源管理器 500 ms、Git 1 秒的
// 节奏重取。会话随连接存亡：连接一断就关掉 inotify 实例，内核收走它的全部 watch。
//
// 递归监视的目录数有上限（watchLimit：主机 max_user_watches 的四分之一、至多 8192），免得一个大仓库把这个
// 用户的 inotify 额度吃光、连带使用者自己的开发服务器热重载失灵；到上限就停在那里并报 partial。同一台主机上
// 并发的监视会话至多 maxWatchSessions 个。
//
// 日志纪律（§15.1）：只记会话开始、结束与 watch 数。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// WatchProtocol 是文件监视的 Upgrade 头值：101 之后这条连接两个方向都是 NDJSON。
const WatchProtocol = "llmgate-watch"

const (
	maxWatchSessions = 8
	// maxWatchDirs 是一份订阅里监视的目录数上限，多出的不监视。
	maxWatchDirs = 512
	// MaxWatchLine 是一行订阅的字节上限（设备转发前按它截）。
	MaxWatchLine      = 1 << 20
	watchBatchDelay   = 100 * time.Millisecond
	watchWriteTimeout = 30 * time.Second
	// maxRefDirs 是 refs 下监视的目录数上限（分支名带 / 才有子目录）。
	maxRefDirs = 256
)

// WatchRequest 是一份订阅（整份替换上一份）。
type WatchRequest struct {
	Dirs []string `json:"dirs"`
	Repo string   `json:"repo,omitempty"`
}

// WatchEvent 是守护进程发回的一行：Ready 是订阅已生效，其余是一批改动；Error 之后连接即关。
type WatchEvent struct {
	Ready   bool     `json:"ready,omitempty"`
	Partial bool     `json:"partial,omitempty"`
	Dirs    []string `json:"dirs,omitempty"`
	Repo    bool     `json:"repo,omitempty"`
	Git     bool     `json:"git,omitempty"`
	Error   string   `json:"error,omitempty"`
}

var errWatchLimit = errors.New("inotify watch 已到上限")

// notifier 是平台的目录监视（watch_linux.go）：每个目录一个 watch、只看这一层。
type notifier interface {
	add(dir string) (wd int, err error)
	remove(wd int)
	// read 阻塞到有事件；close 之后返回错误。
	read(buf []byte) ([]rawEvent, error)
	close()
}

type watchOp uint8

const (
	opChange   watchOp = iota // 写完关闭、属性变了
	opCreate                  // 新建
	opDelete                  // 删除
	opMoveFrom                // 改名 / 挪走（旧名）
	opMoveTo                  // 改名 / 挪来（新名）
	opGone                    // 被监视的目录自己没了（删除、挪走、卸载）
	opOverflow                // 内核事件队列溢出，丢了事件
)

// rawEvent 是一条内核事件：wd 那个目录里名为 name 的一项（opGone 时 name 为空）。
type rawEvent struct {
	wd   int
	name string
	dir  bool
	op   watchOp
}

func (s *Server) acquireWatch() bool {
	s.watchMu.Lock()
	defer s.watchMu.Unlock()
	if s.watchN >= maxWatchSessions {
		return false
	}
	s.watchN++
	return true
}

func (s *Server) releaseWatch() {
	s.watchMu.Lock()
	s.watchN--
	s.watchMu.Unlock()
}

// handleFSWatch 把连接升级成监视会话，直到对端断开。
func (s *Server) handleFSWatch(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), WatchProtocol) {
		writeError(w, http.StatusUpgradeRequired, CodeBadRequest, "需要 Upgrade: "+WatchProtocol)
		return
	}
	if !s.acquireWatch() {
		writeError(w, http.StatusTooManyRequests, CodeWatchBusy, "这台主机上同时打开的文件监视太多：关掉几个工作空间页再试")
		return
	}
	defer s.releaseWatch()
	n, err := newNotifier()
	if err != nil {
		writeErr(w, err)
		return
	}
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		n.close()
		writeError(w, http.StatusInternalServerError, CodeIOError, "连接不支持升级")
		return
	}
	defer conn.Close()
	conn.SetDeadline(time.Time{})
	if _, err := io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: "+WatchProtocol+"\r\nConnection: Upgrade\r\n\r\n"); err != nil {
		n.close()
		return
	}
	ws := newWatchSession(s, n)
	s.log.Info("文件监视已开始")
	ws.run(conn, rw.Reader)
	s.log.Info("文件监视已结束", "peak_watches", ws.peak)
}

// watchSession 是一条连接上的监视状态；只在 run 的那个 goroutine 里读写。
type watchSession struct {
	s     *Server
	n     notifier
	limit int
	// wds / byWd：路径 ↔ watch。同一个目录经不同路径（符号链接）监视时内核给同一个 wd。
	wds  map[string]int
	byWd map[int]map[string]bool
	// visible 是订阅里的目录：解析后的路径 → 界面发来的原样（回报用原样）。
	visible     map[string]string
	visibleFull bool
	repo        *repoWatch
	peak        int

	changed     map[string]bool
	repoChanged bool
	gitChanged  bool
	// newDirs 是工作树里新出现、还没决定要不要监视的目录（攒到发批时一起判忽略）。
	newDirs []string
}

// repoWatch 是对一个仓库的递归监视。
type repoWatch struct {
	req       string // 订阅里的仓库路径（解析后）
	top       string
	refs      string
	dirs      map[string]bool // 监视着的工作树目录
	meta      map[string]bool // git 目录顶层与 refs 下的目录
	ignored   map[string]bool // 被 Git 忽略的目录（不进去）
	truncated bool
}

func newWatchSession(s *Server, n notifier) *watchSession {
	return &watchSession{
		s: s, n: n, limit: watchLimit(),
		wds: map[string]int{}, byWd: map[int]map[string]bool{},
		visible: map[string]string{}, changed: map[string]bool{},
	}
}

// watchLimit 是一个会话递归监视仓库时的 watch 上限。
func watchLimit() int {
	user := maxUserWatches()
	if user <= 0 {
		return 2048
	}
	return min(max(user/4, 256), 8192)
}

func (ws *watchSession) run(conn net.Conn, rd io.Reader) {
	stop := make(chan struct{})
	defer ws.n.close()
	defer close(stop)

	reqs := make(chan WatchRequest)
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		br := bufio.NewReaderSize(rd, 64<<10)
		for {
			line, err := readLine(br, MaxWatchLine)
			if err != nil {
				return
			}
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			var req WatchRequest
			if json.Unmarshal(line, &req) != nil {
				return
			}
			select {
			case reqs <- req:
			case <-stop:
				return
			}
		}
	}()
	events := make(chan []rawEvent)
	go func() {
		defer close(events)
		buf := make([]byte, 64<<10)
		for {
			batch, err := ws.n.read(buf)
			if err != nil {
				return
			}
			select {
			case events <- batch:
			case <-stop:
				return
			}
		}
	}()

	send := func(ev WatchEvent) bool {
		b, _ := json.Marshal(ev)
		conn.SetWriteDeadline(time.Now().Add(watchWriteTimeout))
		_, err := conn.Write(append(b, '\n'))
		return err == nil
	}
	var flush <-chan time.Time
	for {
		select {
		case <-gone:
			return
		case req := <-reqs:
			ws.subscribe(req)
			if !send(WatchEvent{Ready: true, Partial: ws.partial()}) {
				return
			}
		case batch, ok := <-events:
			if !ok {
				send(WatchEvent{Error: "文件监视意外中断"})
				return
			}
			for _, e := range batch {
				ws.handle(e)
			}
			if flush == nil && ws.dirty() {
				flush = time.After(watchBatchDelay)
			}
		case <-flush:
			flush = nil
			ws.growRepo()
			if ev, ok := ws.take(); ok && !send(ev) {
				return
			}
		}
	}
}

// readLine 读一行（含换行），超过 limit 字节报错。
func readLine(br *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := br.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > limit {
			return nil, errors.New("行太长")
		}
		if err == nil {
			return line, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
	}
}

// subscribe 应用一份订阅：先监视订阅目录，仓库换了才重新递归展开，最后收掉不再要的 watch。
func (ws *watchSession) subscribe(req WatchRequest) {
	visible := make(map[string]string, len(req.Dirs))
	for _, d := range req.Dirs {
		if len(visible) >= maxWatchDirs {
			break
		}
		if abs, err := ws.s.resolvePath(d); err == nil {
			visible[abs] = d
		}
	}
	ws.visible = visible
	repo := ""
	if strings.TrimSpace(req.Repo) != "" {
		if abs, err := ws.s.resolvePath(req.Repo); err == nil {
			repo = abs
		}
	}
	if ws.repo != nil && ws.repo.req != repo {
		ws.repo = nil
	}
	for p := range ws.wds {
		if !ws.wanted(p) {
			ws.unwatch(p)
		}
	}
	ws.visibleFull = false
	for abs := range visible {
		if err := ws.watch(abs); errors.Is(err, errWatchLimit) {
			ws.visibleFull = true
		}
	}
	if repo != "" && ws.repo == nil {
		ws.openRepo(repo)
	}
}

func (ws *watchSession) wanted(p string) bool {
	if _, ok := ws.visible[p]; ok {
		return true
	}
	return ws.repo != nil && (ws.repo.dirs[p] || ws.repo.meta[p])
}

func (ws *watchSession) partial() bool {
	return ws.visibleFull || (ws.repo != nil && ws.repo.truncated)
}

func (ws *watchSession) watch(p string) error {
	if _, ok := ws.wds[p]; ok {
		return nil
	}
	wd, err := ws.n.add(p)
	if err != nil {
		return err
	}
	ws.wds[p] = wd
	set := ws.byWd[wd]
	if set == nil {
		set = map[string]bool{}
		ws.byWd[wd] = set
	}
	set[p] = true
	ws.peak = max(ws.peak, len(ws.wds))
	return nil
}

func (ws *watchSession) unwatch(p string) {
	wd, ok := ws.wds[p]
	if !ok {
		return
	}
	delete(ws.wds, p)
	set := ws.byWd[wd]
	delete(set, p)
	if len(set) == 0 {
		delete(ws.byWd, wd)
		ws.n.remove(wd)
	}
}

// openRepo 递归监视 req 所在的仓库：git 目录顶层（暂存区、HEAD）、refs 与整棵工作树。不是仓库就不监视。
func (ws *watchSession) openRepo(req string) {
	out, _, code, err := runGit(context.Background(), req, gitTimeout, "rev-parse", "--show-toplevel", "--absolute-git-dir", "--git-common-dir")
	if err != nil || code != 0 {
		return
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) < 3 {
		return
	}
	top, gitDir, common := filepath.Clean(lines[0]), filepath.Clean(lines[1]), lines[2]
	if !filepath.IsAbs(common) {
		common = filepath.Join(req, common)
	}
	common = filepath.Clean(common)
	r := &repoWatch{
		req: req, top: top, refs: filepath.Join(common, "refs"),
		dirs: map[string]bool{}, meta: map[string]bool{}, ignored: ignoredDirs(top),
	}
	ws.repo = r
	for _, g := range []string{gitDir, common} {
		if !r.meta[g] && ws.watch(g) == nil {
			r.meta[g] = true
		}
	}
	ws.watchRefs(r.refs)
	ws.walkRepo(top)
}

// watchRefs 监视 refs 下从 start 起的目录（新分支、标签、远端引用都落在这里）。
func (ws *watchSession) watchRefs(start string) {
	r := ws.repo
	queue := []string{start}
	for len(queue) > 0 && len(r.meta) < maxRefDirs {
		d := queue[0]
		queue = queue[1:]
		if r.meta[d] || ws.watch(d) != nil {
			continue
		}
		r.meta[d] = true
		entries, _ := os.ReadDir(d)
		for _, e := range entries {
			if e.IsDir() {
				queue = append(queue, filepath.Join(d, e.Name()))
			}
		}
	}
}

// walkRepo 从 start 起按层监视工作树：不进 .git、被忽略的目录与符号链接，到上限就停下并记 truncated。
func (ws *watchSession) walkRepo(start string) {
	r := ws.repo
	queue := []string{start}
	for len(queue) > 0 {
		d := queue[0]
		queue = queue[1:]
		if r.dirs[d] {
			continue
		}
		if len(r.dirs)+len(r.meta) >= ws.limit {
			r.truncated = true
			return
		}
		if err := ws.watch(d); err != nil {
			if errors.Is(err, errWatchLimit) {
				r.truncated = true
				return
			}
			continue
		}
		r.dirs[d] = true
		entries, _ := os.ReadDir(d)
		for _, e := range entries {
			if !e.IsDir() || e.Name() == ".git" {
				continue
			}
			if p := filepath.Join(d, e.Name()); !r.ignored[p] {
				queue = append(queue, p)
			}
		}
	}
}

// dropTree 收掉工作树里 root 及其下的监视（目录被挪走或删掉了）。
func (ws *watchSession) dropTree(root string) {
	for p := range ws.repo.dirs {
		if within(root, p) {
			delete(ws.repo.dirs, p)
			if !ws.wanted(p) {
				ws.unwatch(p)
			}
		}
	}
}

func (ws *watchSession) handle(e rawEvent) {
	if e.op == opOverflow {
		for p := range ws.visible {
			ws.changed[p] = true
		}
		if ws.repo != nil {
			ws.repoChanged, ws.gitChanged = true, true
		}
		return
	}
	set := ws.byWd[e.wd]
	if len(set) == 0 {
		return
	}
	paths := make([]string, 0, len(set))
	for p := range set {
		paths = append(paths, p)
	}
	if e.op == opGone {
		delete(ws.byWd, e.wd)
		ws.n.remove(e.wd)
		for _, p := range paths {
			delete(ws.wds, p)
			if _, ok := ws.visible[p]; ok {
				ws.changed[p] = true
			}
			if ws.repo != nil {
				delete(ws.repo.dirs, p)
				delete(ws.repo.meta, p)
			}
		}
		return
	}
	for _, p := range paths {
		child := filepath.Join(p, e.name)
		if _, ok := ws.visible[p]; ok {
			ws.changed[p] = true
		}
		// 订阅里展开着的目录被删了又建回来（rm -rf build && mkdir build）：重新监视上。
		if _, ok := ws.visible[child]; ok && e.dir && (e.op == opCreate || e.op == opMoveTo) {
			if _, watched := ws.wds[child]; !watched && ws.watch(child) == nil {
				ws.changed[child] = true
			}
		}
		if ws.repo != nil {
			ws.repoEvent(p, child, e)
		}
	}
}

func (ws *watchSession) repoEvent(dir, child string, e rawEvent) {
	r := ws.repo
	switch {
	case r.meta[dir]:
		// 锁文件只是 git 写东西的中间态，落地时的改名另有一条。
		if strings.HasSuffix(e.name, ".lock") {
			return
		}
		ws.gitChanged = true
		if e.dir && (e.op == opCreate || e.op == opMoveTo) && within(r.refs, child) {
			ws.watchRefs(child)
		}
	case r.dirs[dir] || ws.coveredVisible(dir):
		if e.name == ".git" {
			return
		}
		ws.repoChanged = true
		if !e.dir {
			return
		}
		switch e.op {
		case opCreate, opMoveTo:
			if r.dirs[dir] {
				ws.newDirs = append(ws.newDirs, child)
			}
		case opMoveFrom, opDelete:
			ws.dropTree(child)
		}
	}
}

// coveredVisible 报告一个订阅目录是不是在仓库工作树里、没被忽略（到了上限没递归到的那些也算）。
func (ws *watchSession) coveredVisible(dir string) bool {
	r := ws.repo
	if _, ok := ws.visible[dir]; !ok || !within(r.top, dir) {
		return false
	}
	for p := dir; within(r.top, p); p = filepath.Dir(p) {
		if r.ignored[p] || filepath.Base(p) == ".git" {
			return false
		}
		if p == r.top {
			break
		}
	}
	return true
}

// growRepo 把这一批里工作树新出现的目录判一次忽略，没被忽略的递归监视上。
func (ws *watchSession) growRepo() {
	dirs := ws.newDirs
	ws.newDirs = nil
	if ws.repo == nil || len(dirs) == 0 {
		return
	}
	r := ws.repo
	ignored := checkIgnored(r.top, dirs)
	for _, d := range dirs {
		if ignored[d] {
			r.ignored[d] = true
			continue
		}
		ws.walkRepo(d)
	}
}

func (ws *watchSession) dirty() bool {
	return len(ws.changed) > 0 || ws.repoChanged || ws.gitChanged || len(ws.newDirs) > 0
}

// take 取走攒下的一批改动。
func (ws *watchSession) take() (WatchEvent, bool) {
	ev := WatchEvent{Repo: ws.repoChanged, Git: ws.gitChanged, Partial: ws.partial()}
	for p := range ws.changed {
		if orig, ok := ws.visible[p]; ok {
			ev.Dirs = append(ev.Dirs, orig)
		}
	}
	sort.Strings(ev.Dirs)
	clear(ws.changed)
	ws.repoChanged, ws.gitChanged = false, false
	return ev, len(ev.Dirs) > 0 || ev.Repo || ev.Git
}

// ignoredDirs 列出仓库里被 Git 忽略的目录（一条 git ls-files，整个被忽略的目录只报目录本身）。
func ignoredDirs(top string) map[string]bool {
	out := map[string]bool{}
	stdout, _, code, err := runGit(context.Background(), top, gitTimeout, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory")
	if err != nil || code != 0 {
		return out
	}
	for _, rel := range strings.Split(stdout, "\x00") {
		if strings.HasSuffix(rel, "/") {
			out[filepath.Join(top, rel)] = true
		}
	}
	return out
}

// checkIgnored 判 dirs 里哪些被 Git 忽略（一条 git check-ignore，路径经 stdin）。
func checkIgnored(top string, dirs []string) map[string]bool {
	var in bytes.Buffer
	for _, d := range dirs {
		if rel, err := filepath.Rel(top, d); err == nil {
			in.WriteString(rel)
			in.WriteByte(0)
		}
	}
	out, _, code, err := runGitInput(context.Background(), top, ignoreCheckTimeout, &in, "check-ignore", "-z", "--stdin")
	if err != nil || code != 0 {
		return nil
	}
	ignored := map[string]bool{}
	for _, rel := range strings.Split(out, "\x00") {
		if rel != "" {
			ignored[filepath.Join(top, rel)] = true
		}
	}
	return ignored
}

// within 报告 p 是不是 base 本身或在它下面。
func within(base, p string) bool {
	if base == "/" {
		return strings.HasPrefix(p, "/")
	}
	return p == base || strings.HasPrefix(p, base+"/")
}
