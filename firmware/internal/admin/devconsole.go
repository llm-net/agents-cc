package admin

// 智能体——主机管理里主机上的守护进程与透传（internal/devhost）。守护进程按主机类型二选一：工作节点
// 是 devd（llmgate-devd），模型服务节点是 modeld（llmgate-modeld）；端点路径沿用 /devd：
//
//	POST   /admin/v1/agent-hosts/{id}/devd/install         经免密 SSH 安装 / 重装守护进程            （LAN）
//	POST   /admin/v1/agent-hosts/{id}/devd/check           经 SSH 连一次守护进程刷新自述            （LAN）
//	DELETE /admin/v1/agent-hosts/{id}/devd                 卸载守护进程                            （LAN）
//	*      /admin/v1/agent-hosts/{id}/console/{path...}    devd 透传：经 SSH 转给守护进程 /v1/{path}   （LAN）
//	POST   /admin/v1/agent-hosts/{id}/console/fs/upload    文件树上传：裸二进制体流式转给 PUT /v1/fs/raw （LAN）
//	GET    /admin/v1/agent-hosts/{id}/console/fs/raw       文件原字节（音视频、diff 图片、大文件下载、问大小）：流式转 GET /v1/fs/raw （LAN）
//	GET    /admin/v1/agent-hosts/{id}/console/git/show     HEAD / 暂存区里的一版文件：流式转 GET /v1/git/show   （LAN）
//	GET    /admin/v1/agent-hosts/{id}/terminal             工作空间终端：WebSocket ↔ 守护进程帧流     （LAN）
//	GET    /admin/v1/agent-hosts/{id}/console/fs/watch     文件监视：WebSocket ↔ 守护进程 /v1/fs/watch （LAN）
//
// 读数没有单独端点：守护进程的状态是主机行的一部分（`GET /admin/v1/agent-hosts` 每行的
// `devd`）。守护进程没有自己的证书或端口——设备凭访问证书登录主机、经 SSH 转发通道连到
// 它的本机 socket。全部端点恒 LANOnly：它们要么带着 sudo 口令，要么是另一台机器上的
// 文件、Git 与终端——这类能力不经公网 Tunnel 到达。
//
// §15.1：口令只在请求体里出现一次，交给 internal/devhost 用掉即弃；不入库、不进日志、
// 不进审计 detail、不回响应。透传的文件内容、终端字节不记日志（访问日志只有
// 长度与哈希前缀，与其余管理面一致）。

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/devd"
	"github.com/llm-net/llm-gate/firmware/internal/devd/wire"
	"github.com/llm-net/llm-gate/firmware/internal/devhost"
	"github.com/llm-net/llm-gate/firmware/internal/i18n"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/wsock"
)

// 审计事件名。
const (
	EventDevdInstall   = "agent_host.devd_install"
	EventDevdUninstall = "agent_host.devd_uninstall"
	EventDevdPush      = "agent_host.devd_push"
	EventDevdAcceptID  = "agent_host.devd_accept_identity"
	EventDevdTerminal  = "agent_host.devd_terminal"
	EventDevCertRotate = "agent_host.dev_certificate_rotate"
)

// SetDevHosts 注入devd 管理器（gatewayd 装配期调用一次）。
func (s *Server) SetDevHosts(m *devhost.Manager) {
	s.devHosts = m
	if m != nil {
		m.SetDevToolHook(s.auditDevToolJob)
	}
}

func (s *Server) requireDevHosts(w http.ResponseWriter) bool {
	if !s.requireAgentHosts(w) {
		return false
	}
	if s.devHosts == nil {
		writeError(w, http.StatusServiceUnavailable, "dev_hosts_unavailable", "本进程未接入 devd 管理器")
		return false
	}
	return true
}

// agentHostDevdJSON 是一台主机上守护进程的读数；主机行没装守护进程时整个字段缺席。
type agentHostDevdJSON struct {
	Status        string `json:"status"`
	Version       string `json:"version,omitempty"`
	Home          string `json:"home,omitempty"`
	Tmux          bool   `json:"tmux"`
	LastError     string `json:"last_error,omitempty" i18n:"text"`
	LastCheckedAt string `json:"last_checked_at,omitempty"`
}

func devdJSON(d store.AgentHostDevd) *agentHostDevdJSON {
	if !d.Installed() {
		return nil
	}
	j := &agentHostDevdJSON{Status: d.Status, Version: d.Version, Home: d.Home, Tmux: d.Tmux, LastError: d.LastError}
	if !d.CheckedAt.IsZero() {
		j.LastCheckedAt = fmtRFC3339(d.CheckedAt)
	}
	return j
}

// devdRequest 是安装 / 卸载守护进程的入参。Password 只在该用户没有免密 sudo 时需要，用完即弃。
type devdRequest struct {
	Password string `json:"password"`
}

func (s *Server) handleDevdInstall(w http.ResponseWriter, r *http.Request) {
	if !s.requireDevHosts(w) {
		return
	}
	id, ok := agentHostID(w, r)
	if !ok {
		return
	}
	var req devdRequest
	if !decodeJSONOptional(w, r, &req) {
		return
	}
	host, err := s.devHosts.Install(r.Context(), devhost.InstallRequest{ID: id, Password: req.Password})
	if err != nil {
		s.writeDevHostError(w, r, err)
		return
	}
	s.audit(r.Context(), store.AuditEvent{
		Event: EventDevdInstall, Entity: agentHostEntity(host.ID),
		Detail:   fmt.Sprintf("经 %s@%s:%d 安装守护进程 %s（版本 %s）", host.Username, host.Address, host.Port, host.DaemonName(), host.Devd.Version),
		RemoteIP: remoteIP(r),
	})
	s.writeAgentHost(w, r, host)
}

func (s *Server) handleDevdUninstall(w http.ResponseWriter, r *http.Request) {
	if !s.requireDevHosts(w) {
		return
	}
	id, ok := agentHostID(w, r)
	if !ok {
		return
	}
	var req devdRequest
	if !decodeJSONOptional(w, r, &req) {
		return
	}
	host, err := s.devHosts.Uninstall(r.Context(), devhost.UninstallRequest{ID: id, Password: req.Password})
	if err != nil {
		s.writeDevHostError(w, r, err)
		return
	}
	s.audit(r.Context(), store.AuditEvent{
		Event: EventDevdUninstall, Entity: agentHostEntity(host.ID),
		Detail: fmt.Sprintf("从 %s@%s:%d 卸载守护进程 %s", host.Username, host.Address, host.Port, host.DaemonName()), RemoteIP: remoteIP(r),
	})
	s.writeAgentHost(w, r, host)
}

func (s *Server) handleDevdCheck(w http.ResponseWriter, r *http.Request) {
	if !s.requireDevHosts(w) {
		return
	}
	id, ok := agentHostID(w, r)
	if !ok {
		return
	}
	host, err := s.devHosts.Check(r.Context(), id)
	if err != nil {
		s.writeDevHostError(w, r, err)
		return
	}
	s.writeAgentHost(w, r, host)
}

// consoleBodyMax 是转给守护进程的请求体上限（写文件封顶 8 MiB）。
const consoleBodyMax = 8<<20 + 64<<10

// handleDevConsole 把界面请求原样转给守护进程：方法、路径、查询串、JSON 体都透传，
// 响应状态与体原样带回（守护进程的错误体与管理面同形，界面直接展示）。
func (s *Server) handleDevConsole(w http.ResponseWriter, r *http.Request) {
	if !s.requireDevHosts(w) {
		return
	}
	id, ok := agentHostID(w, r)
	if !ok {
		return
	}
	path := r.PathValue("path")
	if path == "" || strings.Contains(path, "..") || path == "trust" {
		writeError(w, http.StatusNotFound, "not_found", "路径不存在")
		return
	}
	// Firecracker 节点上的 vmd 只经节点页与工作空间的类型化端点（它们校验入参、记着 VM 行与主机行）；通用透传不通往
	// vmd，免得绕过这些直接建删 VM。
	if host, err := s.st.GetAgentHost(r.Context(), id); err == nil && host.IsVMNode() {
		writeError(w, http.StatusConflict, "host_kind_not_allowed", "Firecracker 节点没有文件与终端透传：VM 在节点页与工作空间页管理。")
		return
	}
	var body io.Reader
	ct := ""
	if r.Method != http.MethodGet {
		body = io.LimitReader(r.Body, consoleBodyMax)
		ct = "application/json"
	}
	resp, err := s.devHosts.Proxy(r.Context(), id, r.Method, path, r.URL.Query(), body, ct)
	if err != nil {
		s.writeDevHostError(w, r, err)
		return
	}
	// 守护进程的错误体 message 是中文源文本：按本次请求的语言本地化后再交给界面。
	if resp.Status/100 != 2 {
		if code, msg, ok := parseErrorBody(resp.Body); ok {
			writeError(w, resp.Status, code, msg)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.Status)
	w.Write(resp.Body)
}

// consoleUploadMax 是文件树上传一个文件的上限，与守护进程按原字节写文件的上限（devd maxRawWrite）一致。
const consoleUploadMax = 1 << 30

// handleDevConsoleUpload 把文件树上传的一个文件（裸二进制体，?path= 是主机上的目标文件）流式转给守护进程的
// PUT /v1/fs/raw：设备不落盘、不整份进内存；守护进程先写同目录临时文件再 rename，中途断了不留半成品，同名
// 文件直接覆盖（界面先确认）。通用透传只带 JSON 体、到 consoleBodyMax 就截断，二进制上传不能走它。要求
// Content-Length，超限在转发之前就答 413。与透传里的写文件一样不记审计。
func (s *Server) handleDevConsoleUpload(w http.ResponseWriter, r *http.Request) {
	if !s.requireDevHosts(w) {
		return
	}
	id, ok := agentHostID(w, r)
	if !ok {
		return
	}
	if host, err := s.st.GetAgentHost(r.Context(), id); err == nil && host.IsVMNode() {
		writeError(w, http.StatusConflict, "host_kind_not_allowed", "Firecracker 节点没有文件与终端透传：VM 在节点页与工作空间页管理。")
		return
	}
	p := strings.TrimSpace(r.URL.Query().Get("path"))
	switch {
	case p == "":
		writeError(w, http.StatusBadRequest, "invalid_request", "缺少目标路径")
		return
	case r.ContentLength < 0:
		writeError(w, http.StatusLengthRequired, "length_required", "上传须带 Content-Length")
		return
	case r.ContentLength > consoleUploadMax:
		writeError(w, http.StatusRequestEntityTooLarge, "file_too_large", "文件超过 1 GiB，不能在这里上传")
		return
	}
	resp, err := s.devHosts.ProxyStream(r.Context(), id, http.MethodPut, "fs/raw", url.Values{"path": {p}}, r.Body, "application/octet-stream", nil)
	if err != nil {
		s.writeDevHostError(w, r, err)
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		if code, msg, ok := parseErrorBody(raw); ok {
			writeError(w, resp.StatusCode, code, msg)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	w.Write(raw)
}

// devConsoleMediaTypes 是 console/fs/raw 与 console/git/show 在图片（hostFileImageTypes）之外按扩展名给真实类型、
// inline 返回的文件：浏览器能直接播放的音视频（界面 features/devconsole/file-kind.tsx 的 mediaKind 与它一致）。
// 其余一律 application/octet-stream 附件。
var devConsoleMediaTypes = map[string]string{
	".mp3": "audio/mpeg", ".wav": "audio/wav", ".ogg": "audio/ogg", ".oga": "audio/ogg", ".opus": "audio/ogg",
	".m4a": "audio/mp4", ".aac": "audio/aac", ".flac": "audio/flac", ".weba": "audio/webm",
	".mp4": "video/mp4", ".m4v": "video/mp4", ".webm": "video/webm", ".ogv": "video/ogg", ".mov": "video/quicktime",
}

// handleDevConsoleRaw 把工作树里一个文件（?path= 是主机上的文件）的原字节流给界面——预览栏里的音视频、diff 里
// 变更后的图片、超过 agent/files/raw 整份上限的下载、打开前只取第一个字节问大小——转给守护进程 GET /v1/fs/raw；handleDevConsoleGitShow 给的是仓库里一个文件在 HEAD 或暂存区的那一版
// （?path= 仓库、file= 相对仓库顶层、rev= HEAD | index；diff 里变更前的图片），转给 GET /v1/git/show。
func (s *Server) handleDevConsoleRaw(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	s.streamDevFile(w, r, "fs/raw", url.Values{"path": {p}}, path.Base(p))
}

func (s *Server) handleDevConsoleGitShow(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.streamDevFile(w, r, "git/show", url.Values{"path": {q.Get("path")}, "file": {q.Get("file")}, "rev": {q.Get("rev")}}, path.Base(q.Get("file")))
}

// streamDevFile 是上面两条的共同部分。通用透传整份进内存、只回 JSON，这里流式转发：Range 原样带上去（视频可
// 拖动），响应体边收边写、设备不落盘。给浏览器的类型只按 name 的扩展名查表（图片与音视频 inline，其余附件），
// 不信守护进程按主机 mime 表给的类型；头与 agent/files/raw 同一套（setRawFileHeaders）。与透传里的读文件一样
// 不记审计。
func (s *Server) streamDevFile(w http.ResponseWriter, r *http.Request, op string, query url.Values, name string) {
	if !s.requireDevHosts(w) {
		return
	}
	id, ok := agentHostID(w, r)
	if !ok {
		return
	}
	if host, err := s.st.GetAgentHost(r.Context(), id); err == nil && host.IsVMNode() {
		writeError(w, http.StatusConflict, "host_kind_not_allowed", "Firecracker 节点没有文件与终端透传：VM 在节点页与工作空间页管理。")
		return
	}
	var headers http.Header
	if rg := r.Header.Get("Range"); rg != "" {
		headers = http.Header{"Range": {rg}}
	}
	resp, err := s.devHosts.ProxyStream(r.Context(), id, http.MethodGet, op, query, nil, "", headers)
	if err != nil {
		s.writeDevHostError(w, r, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		code, msg, ok := parseErrorBody(raw)
		switch {
		case devFileOutdated(op, resp.StatusCode, code):
			writeError(w, http.StatusConflict, "devd_outdated", "主机上的 devd 版本较旧，读不了 Git 里的旧版本：在工作空间的工具配置里更新 devd 后再看。")
		case ok:
			writeError(w, resp.StatusCode, code, msg)
		default:
			writeError(w, http.StatusBadGateway, "devd_bad_response", "守护进程的响应无法识别")
		}
		return
	}
	ctype, inline := hostFileImageTypes[strings.ToLower(path.Ext(name))]
	if !inline {
		ctype, inline = devConsoleMediaTypes[strings.ToLower(path.Ext(name))]
	}
	if !inline {
		ctype = "application/octet-stream"
	}
	h := w.Header()
	setRawFileHeaders(h, name, ctype, inline)
	for _, k := range []string{"Content-Length", "Content-Range", "Accept-Ranges", "Last-Modified"} {
		if v := resp.Header.Get(k); v != "" {
			h.Set(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// devFileOutdated 报告 console/git/show 的这个失败是不是旧版守护进程没有 git/show：它的兜底路由答 404 not_found，
// 新版的 git/show 不用这个码（见 devd.gitShow）。
func devFileOutdated(op string, status int, code string) bool {
	return op == "git/show" && status == http.StatusNotFound && code == devd.CodeNotFound
}

// terminalPingInterval 是终端 WebSocket 的 ping 间隔：终端长时间没有输入输出时，中间的反向
// 代理与 NAT 会按空闲掐掉连接（常见缺省 60 秒），设备按这个间隔发 ping 保住它。
const terminalPingInterval = 30 * time.Second

// handleDevTerminal 把浏览器的 WebSocket 与守护进程的终端帧流对接：一条 WebSocket
// 二进制消息 = 一帧 wire 帧，设备只搬运不解释。先完成 WebSocket 握手再连守护进程，
// 连不上时以 Exit 帧把原因交给界面（握手前的 HTTP 错误浏览器拿不到内容）。接通之后
// 按 terminalPingInterval 发 ping 保活；断了由界面重连（tmux 会话留在主机上）。
func (s *Server) handleDevTerminal(w http.ResponseWriter, r *http.Request) {
	if !s.requireDevHosts(w) {
		return
	}
	id, ok := agentHostID(w, r)
	if !ok {
		return
	}
	if host, err := s.st.GetAgentHost(r.Context(), id); err == nil && host.IsVMNode() {
		writeError(w, http.StatusConflict, "host_kind_not_allowed", "Firecracker 节点没有文件与终端透传：VM 在节点页与工作空间页管理。")
		return
	}
	q := r.URL.Query()
	name := q.Get("name")
	if name == "" {
		name = "main"
	}
	cols, _ := strconv.Atoi(q.Get("cols"))
	rows, _ := strconv.Atoi(q.Get("rows"))
	ws, err := wsock.Accept(w, r)
	if err != nil {
		return
	}
	defer ws.Close(wsock.CloseNormal, "")
	conn, err := s.devHosts.Attach(r.Context(), id, name, q.Get("dir"), cols, rows)
	if err != nil {
		msg := err.Error()
		if _, _, ok := devhost.StatusFromError(err); !ok {
			msg = "连接守护进程失败"
		}
		ws.WriteMessage(wsock.OpBinary, wire.Encode(wire.Exit, []byte(localizeText(r, msg))))
		return
	}
	defer conn.Close()
	defer ws.KeepAlive(terminalPingInterval)()
	s.audit(r.Context(), store.AuditEvent{
		Event: EventDevdTerminal, Entity: agentHostEntity(id),
		Detail: "打开终端会话 " + name, RemoteIP: remoteIP(r),
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		fr := wire.NewReader(conn)
		for {
			f, err := fr.Next()
			if err != nil {
				return
			}
			if err := ws.WriteMessage(wsock.OpBinary, wire.Encode(f.Type, f.Payload)); err != nil {
				return
			}
			if f.Type == wire.Exit {
				return
			}
		}
	}()
	for {
		op, msg, err := ws.ReadMessage()
		if err != nil {
			break
		}
		if op != wsock.OpBinary {
			continue
		}
		if _, err := wire.Decode(msg); err != nil {
			break
		}
		if _, err := conn.Write(msg); err != nil {
			break
		}
	}
	conn.Close()
	<-done
}

// devWatchMessage 是文件监视 WebSocket 上设备发给界面的一条：守护进程的一行改动，或连不上 / 中断时的
// error 与 code（界面据 code 决定还要不要自动重连）。
type devWatchMessage struct {
	devd.WatchEvent
	Code string `json:"code,omitempty"`
}

// 订阅里一条路径的字节上限与整份订阅的路径预算（守护进程一行至多 devd.MaxWatchLine）。
const (
	watchPathMax   = 4096
	watchDirBudget = devd.MaxWatchLine / 2
)

// handleDevConsoleWatch 把浏览器的 WebSocket 与守护进程的文件监视流（devd watch.go）对接：浏览器的一条文本
// 消息是一份订阅，设备校验后改写成一行转给守护进程；守护进程的每一行改动转成一条文本消息。先握手再连
// 守护进程，连不上时以一条 {"error","code"} 把原因交给界面；接通之后按 terminalPingInterval 发 ping 保活，
// 守护进程那头断了就关掉 WebSocket，由界面重连。只读、不记审计。
func (s *Server) handleDevConsoleWatch(w http.ResponseWriter, r *http.Request) {
	if !s.requireDevHosts(w) {
		return
	}
	id, ok := agentHostID(w, r)
	if !ok {
		return
	}
	if host, err := s.st.GetAgentHost(r.Context(), id); err == nil && host.IsVMNode() {
		writeError(w, http.StatusConflict, "host_kind_not_allowed", "Firecracker 节点没有文件与终端透传：VM 在节点页与工作空间页管理。")
		return
	}
	ws, err := wsock.Accept(w, r)
	if err != nil {
		return
	}
	defer ws.Close(wsock.CloseNormal, "")
	conn, err := s.devHosts.Watch(r.Context(), id)
	if err != nil {
		code, msg := watchFailure(err)
		b, _ := json.Marshal(devWatchMessage{WatchEvent: devd.WatchEvent{Error: localizeText(r, msg)}, Code: code})
		ws.WriteMessage(wsock.OpText, b)
		return
	}
	defer conn.Close()
	defer ws.KeepAlive(terminalPingInterval)()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer ws.Close(wsock.CloseGoingAway, "")
		br := bufio.NewReaderSize(conn, 64<<10)
		for {
			line, err := readWatchLine(br)
			if err != nil {
				return
			}
			var ev devd.WatchEvent
			if json.Unmarshal(line, &ev) != nil {
				return
			}
			msg := devWatchMessage{WatchEvent: ev}
			if ev.Error != "" {
				msg.Error, msg.Code = localizeText(r, ev.Error), "watch_failed"
			}
			b, _ := json.Marshal(msg)
			if ws.WriteMessage(wsock.OpText, b) != nil {
				return
			}
		}
	}()
	for {
		op, msg, err := ws.ReadMessage()
		if err != nil {
			break
		}
		if op != wsock.OpText {
			continue
		}
		line, ok := watchRequestLine(msg)
		if !ok {
			break
		}
		if _, err := conn.Write(line); err != nil {
			break
		}
	}
	conn.Close()
	<-done
}

// watchRequestLine 把界面发来的一份订阅校验后改写成给守护进程的一行：路径必须是绝对路径、不含 NUL、
// 不超过 watchPathMax；目录按界面给的顺序（树根在前）收到路径预算用完为止。形状不对答 false。
func watchRequestLine(msg []byte) ([]byte, bool) {
	var req devd.WatchRequest
	if json.Unmarshal(msg, &req) != nil {
		return nil, false
	}
	valid := func(p string) bool {
		return strings.HasPrefix(p, "/") && len(p) <= watchPathMax && !strings.ContainsRune(p, 0)
	}
	if req.Repo != "" && !valid(req.Repo) {
		return nil, false
	}
	out := devd.WatchRequest{Dirs: []string{}, Repo: req.Repo}
	budget := watchDirBudget
	for _, d := range req.Dirs {
		if !valid(d) {
			return nil, false
		}
		if budget -= len(d) + 8; budget < 0 {
			break
		}
		out.Dirs = append(out.Dirs, d)
	}
	b, _ := json.Marshal(out)
	return append(b, '\n'), true
}

// readWatchLine 读守护进程的一行，超过 devd.MaxWatchLine 报错。
func readWatchLine(br *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := br.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > devd.MaxWatchLine {
			return nil, errors.New("文件监视的一行太长")
		}
		if err == nil {
			return line, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
	}
}

// watchFailure 把连不上文件监视的原因折成 code 与中文文案。旧版守护进程没有这个端点（答 404 not_found）：
// 说成要更新 devd。
func watchFailure(err error) (code, msg string) {
	var de *devhost.Error
	if errors.As(err, &de) && de.Status == http.StatusNotFound && de.Code == devd.CodeNotFound {
		return "devd_outdated", "主机上的 devd 版本较旧，不支持文件监视：在工作空间的工具配置里更新 devd 后，文件树会自动刷新。"
	}
	if errors.Is(err, store.ErrNotFound) {
		return "host_not_found", "主机不存在"
	}
	if code, _, ok := devhost.StatusFromError(err); ok {
		return code, err.Error()
	}
	return "watch_failed", "连接守护进程失败"
}

// writeDevHostError 把本域错误映射成统一错误体。连接类失败是「那台主机的事」，
// 带可读原因回 4xx/502，不落 ERROR 日志。
func (s *Server) writeDevHostError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "host_not_found", "主机不存在")
		return
	}
	code, status, ok := devhost.StatusFromError(err)
	if !ok {
		s.internalError(w, r, err)
		return
	}
	writeError(w, status, code, err.Error())
}

// parseErrorBody 解守护进程的错误体 {"error":{"code","message"}}。
func parseErrorBody(raw []byte) (code, message string, ok bool) {
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || body.Error.Code == "" {
		return "", "", false
	}
	return body.Error.Code, body.Error.Message, true
}

// localizeText 按本次请求的语言本地化一句中文文案（给 WebSocket 里的 Exit 帧用：
// 那条路不经 writeError）。
func localizeText(r *http.Request, msg string) string {
	return i18n.T(i18n.Negotiate(r.Header.Get("Accept-Language")), msg)
}
