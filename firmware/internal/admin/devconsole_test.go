package admin_test

// 主机上的守护进程 devd端点验收：路由暴露档位、没接管理器时的 503，以及一条从纳管主机
// 到安装 / 检查 / devd 透传 / 轮换证书 / 卸载 / 解除纳管的完整路径（假主机在进程内跑真
// SSH 与真守护进程，不出网），外加终端 WebSocket 对接。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/llm-net/llm-gate/firmware/internal/admin"
	"github.com/llm-net/llm-gate/firmware/internal/agenthost"
	"github.com/llm-net/llm-gate/firmware/internal/agenthost/agenthosttest"
	"github.com/llm-net/llm-gate/firmware/internal/devd/wire"
	"github.com/llm-net/llm-gate/firmware/internal/devhost"
	"github.com/llm-net/llm-gate/firmware/internal/devhost/devhosttest"
	"github.com/llm-net/llm-gate/firmware/internal/tunnelctx"
	"github.com/llm-net/llm-gate/firmware/internal/wsock"
)

const devPassword = "n0t-a-real-dev-password"

type devdBody struct {
	Status    string `json:"status"`
	Version   string `json:"version"`
	Home      string `json:"home"`
	Tmux      bool   `json:"tmux"`
	LastError string `json:"last_error"`
}

type devdHostBody struct {
	ID           int64     `json:"id"`
	Status       string    `json:"status"`
	SudoNoPasswd bool      `json:"sudo_nopasswd"`
	Devd         *devdBody `json:"devd"`
}

type devdHostsBody struct {
	Hosts         []devdHostBody `json:"hosts"`
	DaemonVersion string         `json:"daemon_version"`
}

// withDevHosts 给这套环境接上纳管管理器与守护进程管理器，两者都指向同一台假主机。
func withDevHosts(t *testing.T, e *env, opt devhosttest.Options) *devhosttest.Host {
	t.Helper()
	if opt.Password == "" {
		opt.Password = devPassword
	}
	host := devhosttest.New(t, opt)
	hosts := agenthost.New(agenthost.Options{Store: e.st, Dial: host.SSH.Dial})
	e.srv.SetAgentHosts(hosts)
	e.srv.SetDevHosts(devhost.New(devhost.Options{Store: e.st, Hosts: hosts, Binaries: devhosttest.FakeBinaries{}}))
	return host
}

// enrollDevHost 生成访问证书并按 kind 纳管假主机，回主机 id。
func enrollDevHost(t *testing.T, e *env, root string, host *devhosttest.Host, kind, username string, sudo bool) string {
	t.Helper()
	response := e.do("POST", "/admin/v1/agent-hosts/certificate", root, `{}`)
	wantStatus(t, response, http.StatusOK)
	addr, port := host.Addr()
	body := `{"name":"工作站","kind":"` + kind + `","address":"` + addr + `","port":` + strconv.Itoa(port) + `,"username":"` + username + `","password":"` + devPassword + `","configure_sudo":` + strconv.FormatBool(sudo) + `}`
	response = e.do("POST", "/admin/v1/agent-hosts", root, body)
	wantStatus(t, response, http.StatusOK)
	var one struct {
		Host devdHostBody `json:"host"`
	}
	decodeInto(t, response, &one)
	if one.Host.Status != "ready" || one.Host.Devd != nil {
		t.Fatalf("纳管后 = %+v", one.Host)
	}
	return strconv.FormatInt(one.Host.ID, 10)
}

func TestDevdUnavailableWithoutManager(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	withAgentHosts(t, e, agenthosttest.Options{Username: "admin"})
	response := e.do("POST", "/admin/v1/agent-hosts/1/devd/install", root, `{}`)
	wantStatus(t, response, http.StatusServiceUnavailable)
	if code := errCode(t, response); code != "dev_hosts_unavailable" {
		t.Fatalf("错误码 = %q", code)
	}
	// 读数照常，只是没有守护进程那部分。
	response = e.do("GET", "/admin/v1/agent-hosts", root, "")
	wantStatus(t, response, http.StatusOK)
	var snapshot devdHostsBody
	decodeInto(t, response, &snapshot)
	if snapshot.DaemonVersion != "" {
		t.Fatalf("没接管理器的读数 = %+v", snapshot)
	}
}

func TestDevdExposure(t *testing.T) {
	e := newEnv(t)
	lister, ok := e.h.(tunnelctx.RouteLister)
	if !ok {
		t.Fatal("管理面 handler 不暴露路由表")
	}
	tiers := map[string]tunnelctx.Exposure{}
	for _, r := range lister.TunnelRoutes() {
		tiers[r.Pattern] = r.Exposure
	}
	for _, pattern := range []string{
		"POST /admin/v1/agent-hosts/{id}/devd/install", "POST /admin/v1/agent-hosts/{id}/devd/check",
		"DELETE /admin/v1/agent-hosts/{id}/devd",
		"GET /admin/v1/agent-hosts/{id}/terminal",
		"GET /admin/v1/agent-hosts/{id}/console/{path...}", "POST /admin/v1/agent-hosts/{id}/console/{path...}",
		"PUT /admin/v1/agent-hosts/{id}/console/{path...}", "DELETE /admin/v1/agent-hosts/{id}/console/{path...}",
		"POST /admin/v1/agent-hosts/{id}/console/fs/upload", "GET /admin/v1/agent-hosts/{id}/console/fs/watch",
		"GET /admin/v1/agent-hosts/{id}/console/fs/raw", "GET /admin/v1/agent-hosts/{id}/console/git/show",
	} {
		tier, found := tiers[pattern]
		if !found {
			t.Fatalf("路由 %s 没注册", pattern)
		}
		if tier != tunnelctx.LANOnly {
			t.Fatalf("%s 应是 LANOnly：%v", pattern, tier)
		}
	}
	for _, gone := range []string{"GET /admin/v1/dev-hosts", "POST /admin/v1/dev-hosts", "GET /admin/v1/dev-daemon/{platform}",
		"POST /admin/v1/agent-hosts/dev-certificate/rotate", "POST /admin/v1/agent-hosts/{id}/devd/push"} {
		if _, found := tiers[gone]; found {
			t.Fatalf("旧路由 %s 不该再注册", gone)
		}
	}
}

func TestDevdLifecycle(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	host := withDevHosts(t, e, devhosttest.Options{Username: "dev"})
	id := enrollDevHost(t, e, root, host, "worker", "dev", true)

	var snapshot devdHostsBody
	response := e.do("GET", "/admin/v1/agent-hosts", root, "")
	wantStatus(t, response, http.StatusOK)
	decodeInto(t, response, &snapshot)
	if snapshot.DaemonVersion != "test" || len(snapshot.Hosts) != 1 || snapshot.Hosts[0].Devd != nil || !snapshot.Hosts[0].SudoNoPasswd {
		t.Fatalf("安装前读数 = %+v", snapshot)
	}
	// 没装就检查 / 透传 / 卸载：409 devd_not_installed。
	for _, call := range [][2]string{{"POST", "/devd/check"}, {"GET", "/console/fs/list"}, {"DELETE", "/devd"}} {
		response = e.do(call[0], "/admin/v1/agent-hosts/"+id+call[1], root, "")
		wantStatus(t, response, http.StatusConflict)
		if code := errCode(t, response); code != devhost.CodeNotInstalled {
			t.Fatalf("%s %s 错误码 = %q", call[0], call[1], code)
		}
	}
	// 安装（免密 sudo，不要口令）。
	response = e.do("POST", "/admin/v1/agent-hosts/"+id+"/devd/install", root, `{}`)
	wantStatus(t, response, http.StatusOK)
	var one struct {
		Host devdHostBody `json:"host"`
	}
	decodeInto(t, response, &one)
	d := one.Host.Devd
	if d == nil || d.Status != "ready" || d.Version != "fake" || d.Home == "" {
		t.Fatalf("安装后 = %+v", one.Host)
	}
	// 重装幂等、检查、devd 透传。
	response = e.do("POST", "/admin/v1/agent-hosts/"+id+"/devd/install", root, `{}`)
	wantStatus(t, response, http.StatusOK)
	response = e.do("POST", "/admin/v1/agent-hosts/"+id+"/devd/check", root, `{}`)
	wantStatus(t, response, http.StatusOK)
	response = e.do("GET", "/admin/v1/agent-hosts/"+id+"/console/fs/list", root, "")
	wantStatus(t, response, http.StatusOK)
	var listing struct {
		Path    string `json:"path"`
		Entries []any  `json:"entries"`
	}
	decodeInto(t, response, &listing)
	if listing.Path != one.Host.Devd.Home {
		t.Fatalf("listing = %+v", listing)
	}
	response = e.do("PUT", "/admin/v1/agent-hosts/"+id+"/console/fs/write", root, `{"path":"hello.txt","content":"hi\n"}`)
	wantStatus(t, response, http.StatusOK)
	response = e.do("GET", "/admin/v1/agent-hosts/"+id+"/console/fs/read?path=hello.txt", root, "")
	wantStatus(t, response, http.StatusOK)
	var file struct {
		Content string `json:"content"`
	}
	decodeInto(t, response, &file)
	if file.Content != "hi\n" {
		t.Fatalf("content = %q", file.Content)
	}
	// 文件树上传：裸二进制体原样落到主机上（非 UTF-8 字节不走样），同名覆盖。
	upload := func(path, ctype string, body []byte) *http.Response {
		r := e.req("POST", "/admin/v1/agent-hosts/"+id+"/console/fs/upload?path="+url.QueryEscape(path), root, "")
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		r.Header.Set("Content-Type", ctype)
		return e.send(r)
	}
	blob := []byte{0x00, 0xff, 0xfe, 'a', '\n', 0x80}
	for _, content := range [][]byte{[]byte("old"), blob} {
		response = upload("bin.dat", "application/octet-stream", content)
		wantStatus(t, response, http.StatusOK)
	}
	var put struct {
		Path string `json:"path"`
		Size int64  `json:"size"`
	}
	decodeInto(t, response, &put)
	if got, err := os.ReadFile(filepath.Join(host.Home(), "bin.dat")); err != nil || !bytes.Equal(got, blob) || put.Size != int64(len(blob)) || put.Path != filepath.Join(host.Home(), "bin.dat") {
		t.Fatalf("上传后 = %q %v，响应 %+v", got, err, put)
	}
	// 空文件照样能传。
	response = upload("empty.txt", "application/octet-stream", nil)
	wantStatus(t, response, http.StatusOK)
	if info, err := os.Stat(filepath.Join(host.Home(), "empty.txt")); err != nil || info.Size() != 0 {
		t.Fatalf("空文件 = %v %v", info, err)
	}
	// 只收裸二进制体；守护进程的错误体原样带回（目标是目录）；超过上限在转发前 413、主机上不留东西。
	response = upload("json.dat", "application/json", blob)
	wantStatus(t, response, http.StatusUnsupportedMediaType)
	if err := os.Mkdir(filepath.Join(host.Home(), "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	response = upload("sub", "application/octet-stream", blob)
	wantStatus(t, response, http.StatusBadRequest)
	big := e.req("POST", "/admin/v1/agent-hosts/"+id+"/console/fs/upload?path=big.dat", root, "")
	big.Body = io.NopCloser(bytes.NewReader(blob))
	big.ContentLength = 1<<30 + 1
	big.Header.Set("Content-Type", "application/octet-stream")
	response = e.send(big)
	wantStatus(t, response, http.StatusRequestEntityTooLarge)
	if code := errCode(t, response); code != "file_too_large" {
		t.Fatalf("超限错误码 = %q", code)
	}
	if _, err := os.Stat(filepath.Join(host.Home(), "big.dat")); !os.IsNotExist(err) {
		t.Fatalf("超限不该落文件：%v", err)
	}
	// 守护进程的错误体原样带回（状态与 code 保持）。
	response = e.do("GET", "/admin/v1/agent-hosts/"+id+"/console/fs/read?path=missing", root, "")
	wantStatus(t, response, http.StatusNotFound)
	if code := errCode(t, response); code != "not_found" {
		t.Fatalf("透传错误码 = %q", code)
	}
	// 守护进程掉线：检查 502、行记原因、devd 不可用。
	host.MarkUninstalled()
	response = e.do("POST", "/admin/v1/agent-hosts/"+id+"/devd/check", root, `{}`)
	wantStatus(t, response, http.StatusBadGateway)
	if code := errCode(t, response); code != devhost.CodeUnreachable {
		t.Fatalf("掉线错误码 = %q", code)
	}
	response = e.do("GET", "/admin/v1/agent-hosts", root, "")
	decodeInto(t, response, &snapshot)
	if snapshot.Hosts[0].Devd == nil || snapshot.Hosts[0].Devd.Status != "error" || snapshot.Hosts[0].Devd.LastError == "" {
		t.Fatalf("掉线后读数 = %+v", snapshot.Hosts[0])
	}
	host.MarkInstalled()

	// 卸载：主机上收走、行里没了守护进程、主机本身还在。
	response = e.do("DELETE", "/admin/v1/agent-hosts/"+id+"/devd", root, `{}`)
	wantStatus(t, response, http.StatusOK)
	var after struct {
		Host devdHostBody `json:"host"`
	}
	decodeInto(t, response, &after)
	if after.Host.Devd != nil || after.Host.Status != "ready" || host.Installed() {
		t.Fatalf("卸载后 = %+v installed=%v", after.Host, host.Installed())
	}
	// 再装上，然后整台解除纳管：守护进程与公钥一起收走。
	response = e.do("POST", "/admin/v1/agent-hosts/"+id+"/devd/install", root, `{}`)
	wantStatus(t, response, http.StatusOK)
	response = e.do("DELETE", "/admin/v1/agent-hosts/"+id, root, `{}`)
	wantStatus(t, response, http.StatusOK)
	var removed struct {
		KeyRemoved  bool `json:"key_removed"`
		DevdRemoved bool `json:"devd_removed"`
	}
	decodeInto(t, response, &removed)
	if !removed.KeyRemoved || !removed.DevdRemoved || host.Installed() {
		t.Fatalf("解除纳管 = %+v installed=%v", removed, host.Installed())
	}
	response = e.do("GET", "/admin/v1/agent-hosts", root, "")
	decodeInto(t, response, &snapshot)
	if len(snapshot.Hosts) != 0 {
		t.Fatalf("删除后仍有主机 = %+v", snapshot.Hosts)
	}

	// §15.1：口令与私钥不进日志。
	if strings.Contains(e.buf.String(), devPassword) {
		t.Fatal("主机口令写进了日志")
	}
}

// TestDevdConsoleFiles：预览用的两条原字节端点——工作树里的文件（console/fs/raw）与 HEAD / 暂存区里的一版
// （console/git/show）。图片与音视频按扩展名给真实类型、inline，其余是附件，不看守护进程给的类型；恒带沙箱
// CSP 与 nosniff；Range 原样转上去；守护进程的错误码原样带回。
func TestDevdConsoleFiles(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	host := withDevHosts(t, e, devhosttest.Options{Username: "dev"})
	id := enrollDevHost(t, e, root, host, "worker", "dev", true)
	wantStatus(t, e.do("POST", "/admin/v1/agent-hosts/"+id+"/devd/install", root, `{}`), http.StatusOK)
	base := "/admin/v1/agent-hosts/" + id + "/console/"
	get := func(path, rangeHeader string) *http.Response {
		t.Helper()
		r := e.req("GET", path, root, "")
		if rangeHeader != "" {
			r.Header.Set("Range", rangeHeader)
		}
		return e.send(r)
	}
	wantHeaders := func(resp *http.Response, ctype, disposition string) {
		t.Helper()
		if resp.Header.Get("Content-Type") != ctype || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), disposition) ||
			!strings.Contains(resp.Header.Get("Content-Security-Policy"), "sandbox") || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("头 = %v，要 %s / %s", resp.Header, ctype, disposition)
		}
	}

	clip := []byte("\x00\x00\x00\x18ftypmp42 not really a video")
	page := []byte("<script>alert(1)</script>")
	for name, data := range map[string][]byte{"clip.mp4": clip, "page.html": page} {
		if err := os.WriteFile(filepath.Join(host.Home(), name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw := func(name string) string {
		return base + "fs/raw?path=" + url.QueryEscape(filepath.Join(host.Home(), name))
	}
	resp := get(raw("clip.mp4"), "")
	wantStatus(t, resp, http.StatusOK)
	wantHeaders(resp, "video/mp4", "inline")
	if resp.Header.Get("Accept-Ranges") != "bytes" || readAll(t, resp) != string(clip) {
		t.Fatalf("视频 = %v", resp.Header)
	}
	resp = get(raw("clip.mp4"), "bytes=4-7")
	wantStatus(t, resp, http.StatusPartialContent)
	if got := readAll(t, resp); got != "ftyp" || resp.Header.Get("Content-Range") != fmt.Sprintf("bytes 4-7/%d", len(clip)) {
		t.Fatalf("Range = %q %v", got, resp.Header)
	}
	// 守护进程按扩展名会说 text/html：设备只给附件。
	resp = get(raw("page.html"), "")
	wantStatus(t, resp, http.StatusOK)
	wantHeaders(resp, "application/octet-stream", "attachment")
	resp = get(raw("missing.mp4"), "")
	wantStatus(t, resp, http.StatusNotFound)
	if code := errCode(t, resp); code != "not_found" {
		t.Fatalf("缺失文件错误码 = %q", code)
	}

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("本机没有 git")
	}
	repo := filepath.Join(host.Home(), "repo")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@x")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	v1, v2 := []byte("<svg xmlns=\"http://www.w3.org/2000/svg\"/>\n"), []byte("<svg xmlns=\"http://www.w3.org/2000/svg\"><circle r=\"1\"/></svg>\n")
	git("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "icon.svg"), v1, 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "icon.svg")
	git("commit", "-q", "-m", "first")
	if err := os.WriteFile(filepath.Join(repo, "icon.svg"), v2, 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "icon.svg")
	show := func(file, rev string) *http.Response {
		t.Helper()
		return get(base+"git/show?"+url.Values{"path": {repo}, "file": {file}, "rev": {rev}}.Encode(), "")
	}
	for rev, want := range map[string][]byte{"HEAD": v1, "index": v2} {
		resp = show("icon.svg", rev)
		wantStatus(t, resp, http.StatusOK)
		wantHeaders(resp, "image/svg+xml", "inline")
		if got := readAll(t, resp); got != string(want) {
			t.Fatalf("icon.svg@%s = %q", rev, got)
		}
	}
	resp = show("other.svg", "HEAD")
	wantStatus(t, resp, http.StatusNotFound)
	if code := errCode(t, resp); code != "not_in_revision" {
		t.Fatalf("这一版里没有的错误码 = %q", code)
	}
}

func TestDevdInstallNeedsSudoPassword(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	host := withDevHosts(t, e, devhosttest.Options{Username: "dev"})
	id := enrollDevHost(t, e, root, host, "worker", "dev", false)
	// 没免密 sudo 又没口令：sudo_failed，行不动。
	response := e.do("POST", "/admin/v1/agent-hosts/"+id+"/devd/install", root, `{}`)
	wantStatus(t, response, http.StatusBadGateway)
	if code := errCode(t, response); code != devhost.CodeSudoFailed {
		t.Fatalf("错误码 = %q", code)
	}
	var snapshot devdHostsBody
	response = e.do("GET", "/admin/v1/agent-hosts", root, "")
	decodeInto(t, response, &snapshot)
	if snapshot.Hosts[0].Devd != nil {
		t.Fatalf("预检失败不该留下守护进程状态 = %+v", snapshot.Hosts[0])
	}
	// 带口令：经 sudo -S 装上。
	response = e.do("POST", "/admin/v1/agent-hosts/"+id+"/devd/install", root, `{"password":"`+devPassword+`"}`)
	wantStatus(t, response, http.StatusOK)
	var one struct {
		Host devdHostBody `json:"host"`
	}
	decodeInto(t, response, &one)
	if one.Host.Devd == nil || one.Host.Devd.Status != "ready" {
		t.Fatalf("带口令安装 = %+v", one.Host)
	}
	// 卸载同样要口令；解除纳管时不给口令就只删本地、守护进程留在主机上。
	response = e.do("DELETE", "/admin/v1/agent-hosts/"+id+"/devd", root, `{}`)
	wantStatus(t, response, http.StatusBadGateway)
	response = e.do("DELETE", "/admin/v1/agent-hosts/"+id, root, `{}`)
	wantStatus(t, response, http.StatusOK)
	var removed struct {
		KeyRemoved  bool `json:"key_removed"`
		DevdRemoved bool `json:"devd_removed"`
	}
	decodeInto(t, response, &removed)
	if !removed.KeyRemoved || removed.DevdRemoved || !host.Installed() {
		t.Fatalf("解除纳管 = %+v installed=%v", removed, host.Installed())
	}
	if strings.Contains(e.buf.String(), devPassword) {
		t.Fatal("主机口令写进了日志")
	}
}

// 受控纳管的主机：安装 devd 答 409 host_kind_not_allowed，不碰主机；重新纳管沿用类型、
// 请求体里的 kind 不能改它。
func TestDevdInstallRefusedForManagedHost(t *testing.T) {
	e := newEnv(t)
	root := e.rootSession()
	host := withDevHosts(t, e, devhosttest.Options{Username: "dev"})
	id := enrollDevHost(t, e, root, host, "managed", "dev", true)
	response := e.do("POST", "/admin/v1/agent-hosts/"+id+"/devd/install", root, `{}`)
	wantStatus(t, response, http.StatusConflict)
	if code := errCode(t, response); code != devhost.CodeKindNotAllowed {
		t.Fatalf("错误码 = %q", code)
	}
	if host.Installed() {
		t.Fatal("主机上不该装上守护进程")
	}
	response = e.do("POST", "/admin/v1/agent-hosts/"+id+"/enroll", root, `{"kind":"worker","password":"`+devPassword+`","configure_sudo":true}`)
	wantStatus(t, response, http.StatusOK)
	var snapshot struct {
		Hosts []struct {
			Kind string    `json:"kind"`
			Devd *devdBody `json:"devd"`
		} `json:"hosts"`
	}
	response = e.do("GET", "/admin/v1/agent-hosts", root, "")
	decodeInto(t, response, &snapshot)
	if len(snapshot.Hosts) != 1 || snapshot.Hosts[0].Kind != "managed" || snapshot.Hosts[0].Devd != nil {
		t.Fatalf("重新纳管后 = %+v", snapshot.Hosts)
	}
	response = e.do("POST", "/admin/v1/agent-hosts/"+id+"/devd/install", root, `{}`)
	wantStatus(t, response, http.StatusConflict)
}

// 文件监视：WebSocket 上一条文本消息是一份订阅，设备校验后转给主机上的 devd；改动以文本消息回来。
func TestDevdFSWatch(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("文件监视只在 Linux 上")
	}
	e := newEnv(t)
	root := e.rootSession()
	host := withDevHosts(t, e, devhosttest.Options{Username: "dev"})
	id := enrollDevHost(t, e, root, host, "worker", "dev", true)
	response := e.do("POST", "/admin/v1/agent-hosts/"+id+"/devd/install", root, `{}`)
	wantStatus(t, response, http.StatusOK)

	ts := httptest.NewServer(e.h)
	defer ts.Close()
	wsURL := "ws://" + strings.TrimPrefix(ts.URL, "http://") + "/admin/v1/agent-hosts/" + id + "/console/fs/watch"
	c, _, err := wsock.Dial(wsURL, http.Header{"Cookie": {admin.SessionCookieName + "=" + root}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	next := func(what string) map[string]any {
		t.Helper()
		op, msg, err := c.ReadMessage()
		if err != nil || op != wsock.OpText {
			t.Fatalf("等 %s：op=%d err=%v", what, op, err)
		}
		var m map[string]any
		if err := json.Unmarshal(msg, &m); err != nil {
			t.Fatal(err)
		}
		if m["error"] != nil {
			t.Fatalf("等 %s 时收到错误：%v", what, m)
		}
		return m
	}
	dir := filepath.Join(host.Home(), "proj")
	os.MkdirAll(dir, 0o755)
	if err := c.WriteMessage(wsock.OpText, []byte(`{"dirs":["`+dir+`"]}`)); err != nil {
		t.Fatal(err)
	}
	if m := next("ready"); m["ready"] != true {
		t.Fatalf("ready = %v", m)
	}
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("1"), 0o644)
	if m := next("改动"); fmt.Sprint(m["dirs"]) != "["+dir+"]" {
		t.Fatalf("改动 = %v", m)
	}
	// 形状不对的订阅（相对路径）：设备关掉连接，不转给守护进程。
	c.WriteMessage(wsock.OpText, []byte(`{"dirs":["proj"]}`))
	closed := false
	for range 10 {
		if _, _, err := c.ReadMessage(); err != nil {
			closed = true
			break
		}
	}
	if !closed {
		t.Fatal("相对路径的订阅应断开")
	}
	// 没登录的 WebSocket 被 401 挡在握手前。
	if _, resp, err := wsock.Dial(wsURL, nil); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("未登录文件监视 = %v %v", resp, err)
	}
}

func TestDevdTerminal(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("本机没有 tmux")
	}
	// tmux 服务器隔离到临时目录：attach 会 source 守护进程内嵌的 tmux.conf。
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	e := newEnv(t)
	root := e.rootSession()
	host := withDevHosts(t, e, devhosttest.Options{Username: "dev"})
	id := enrollDevHost(t, e, root, host, "worker", "dev", true)
	response := e.do("POST", "/admin/v1/agent-hosts/"+id+"/devd/install", root, `{}`)
	wantStatus(t, response, http.StatusOK)

	ts := httptest.NewServer(e.h)
	defer ts.Close()
	name := "llmgate-admin-test-" + id
	t.Cleanup(func() { exec.Command("tmux", "kill-session", "-t", "="+name).Run() })
	hdr := http.Header{"Cookie": {admin.SessionCookieName + "=" + root}}
	c, _, err := wsock.Dial("ws://"+strings.TrimPrefix(ts.URL, "http://")+"/admin/v1/agent-hosts/"+id+"/terminal?name="+name+"&cols=80&rows=24", hdr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.WriteMessage(wsock.OpBinary, wire.Encode(wire.Data, []byte("echo llmgate-ws-ok\n"))); err != nil {
		t.Fatal(err)
	}
	var seen strings.Builder
	for i := 0; i < 200; i++ {
		op, msg, err := c.ReadMessage()
		if err != nil {
			t.Fatalf("读终端帧：%v；已收 %q", err, seen.String())
		}
		if op != wsock.OpBinary {
			continue
		}
		f, err := wire.Decode(msg)
		if err != nil {
			t.Fatal(err)
		}
		if f.Type == wire.Exit {
			t.Fatalf("终端提前结束：%s；已收 %q", f.Payload, seen.String())
		}
		seen.Write(f.Payload)
		if strings.Count(seen.String(), "llmgate-ws-ok") >= 2 {
			break
		}
	}
	if strings.Count(seen.String(), "llmgate-ws-ok") < 2 {
		t.Fatalf("终端没有回显：%q", seen.String())
	}
	// 没登录的 WebSocket 被 401 挡在握手前。
	if _, resp, err := wsock.Dial("ws://"+strings.TrimPrefix(ts.URL, "http://")+"/admin/v1/agent-hosts/"+id+"/terminal", nil); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("未登录终端 = %v %v", resp, err)
	}
}
