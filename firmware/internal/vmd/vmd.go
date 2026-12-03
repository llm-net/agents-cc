// Package vmd 是 Firecracker 节点（agent_hosts.kind = vm_node）上运行的守护进程 llmgate-vmd 的核心：为工作空间
// 起 microVM（docs/firmware/hosts.md#firecracker-节点）。它做五件事：
//
//   - 节点检查与容量（node.go）：KVM、cgroup v2、systemd、e2fsprogs / nftables / iproute2、剩余空间、到设备 gate
//     地址的可达性，以及嵌套虚拟化、官方测试矩阵、SMT / KSM / swap、Docker、IPv4 转发这些警告；内存不超卖。
//   - VM 私网（network.go）：网桥、tap、独占的 nftables 表、IPv4 转发。
//   - Firecracker 槽位与 VM 镜像（firecracker.go、images.go）：节点直连下载或设备按流上传，核对摘要与形状后入库。
//   - VM 生命周期（vms.go、seed.go、fcconfig.go）：建盘与身份种子、实例单元、启停、重建系统盘、改规格、删除。
//     每台 VM 是 systemd 的一个实例单元 llmgate-vm@<id>.service，单元里跑的是同一个二进制的 run-vm 包装
//     （runvm.go）：它准备 jailer chroot、建 tap、起 jailer，留在前台区分 guest 重启 / guest 关机 / 管理员停止。
//     单元归 systemd 管，vmd 自己重启不影响运行中的 VM。
//   - 看门狗（watchdog.go）：节点本地定期探各 VM 的 Firecracker API socket，无响应就 SIGKILL 交给 systemd 拉起。
//   - HTTP 入口（routes.go、ingress.go）：每台 VM 的 HTTP 路由与整份路由表；入口进程是同一个二进制的 ingress
//     子命令，以非 root 身份在独立单元里运行，按 Host 把节点上收到的明文 HTTP 转给 VM。
//
// 信任模型同 devd / modeld：只在本机 Unix socket 上说 HTTP/1.1 + JSON（契约在 api.go），socket 属纳管用的 SSH
// 用户、0600，设备凭访问证书经 SSH 的 direct-streamlocal 到达，守护进程不另做鉴权。不同的是 vmd **以 root 运行**
// （KVM、tap、nftables、jailer、cgroup 都要），与现有「免密 sudo 纳管」同一信任等级。
//
// 碰节点的一切都经 System（system.go），离线测试用 internal/vmd/vmdtest 的假实现跑完整生命周期。本包只依赖标准库：
// 二进制交叉编译后内嵌进固件、下发到节点。
//
// 日志纪律（§15.1）：只记 VM id、状态、耗时与大小；不记请求体、主机私钥、盘内容与串口输出。
package vmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Error 是本包对外的错误形态：Code 取 api.go 的错误码，Msg 是给人看的中文；VM 在 CodeExists / CodeBootTimeout 时
// 带着那台 VM。
type Error struct {
	Code string
	Msg  string
	VM   *VM
}

func (e *Error) Error() string { return e.Msg }

func newErr(code, msg string) *Error { return &Error{Code: code, Msg: msg} }

// sysErr 是节点上的系统操作失败（命令报错、写文件失败）。
func sysErr(what string, err error) *Error {
	return &Error{Code: CodeSystem, Msg: what + "失败：" + oneLine(err.Error(), 300)}
}

func statusFor(code string) int {
	switch code {
	case CodeInvalid, CodeDigestMismatch, CodeArtifactInvalid:
		return http.StatusBadRequest
	case CodeNotFound:
		return http.StatusNotFound
	case CodeExists, CodeNodeNotReady, CodeCapacity, CodeFirecrackerMissing, CodeImageMissing, CodeImageInUse,
		CodeStateConflict, CodeHasVMs, CodeRouteConflict:
		return http.StatusConflict
	case CodeDownloadFailed:
		return http.StatusBadGateway
	case CodeBootTimeout:
		return http.StatusGatewayTimeout
	}
	return http.StatusInternalServerError
}

// Options 是 New 的入参。
type Options struct {
	// Sys 是节点操作系统（nil = OSSystem）。
	Sys System
	// ConfigDir 是配置目录（节点路径；空 = DefaultConfigDir）。
	ConfigDir string
	// Version 是守护进程版本（GET /v1/info）。
	Version string
	Logger  *slog.Logger
	// BootTimeout 是建 / 启动 VM 后等它 22 端口可连的上限（0 = 90 s）。
	BootTimeout time.Duration
	// StopTimeout 是优雅停机（SendCtrlAltDel）等 VM 退出的上限，超时即 systemctl stop（0 = 45 s）。
	StopTimeout time.Duration
	// PollInterval 是等开机 / 等停机的探测间隔（0 = 1 s）。
	PollInterval time.Duration
	// WatchdogInterval 是看门狗的探测间隔（0 = 20 s；负数 = 不起看门狗）。
	WatchdogInterval time.Duration
	// WatchdogGrace 是 VM 拉起后看门狗先不管它的时长（0 = 30 s）。
	WatchdogGrace time.Duration
	// WatchdogFailures 是连续几次探不通才动手（0 = 6：缺省间隔下约两分钟，宿主盘一次 fsync 卡顿不至于杀掉好好的 VM）。
	WatchdogFailures int
	// WatchdogTimeout 是一次探测等 Firecracker API 应答的上限（0 = 10 s）。
	WatchdogTimeout time.Duration
	// UploadIdle 是上传请求体读停滞的上限：这么久一个字节都没来就放弃这次上传（0 = 2 min）。
	UploadIdle time.Duration
}

// Server 是守护进程本体。
type Server struct {
	sys       System
	configDir string
	version   string
	log       *slog.Logger
	opt       Options

	mu     sync.Mutex
	cfg    Config
	busy   map[string]string // VM id → 正在进行的过渡状态（creating / starting / stopping）
	locks  map[string]*sync.Mutex
	pins   map[string]int // 正被拷贝的镜像版本
	wdFail map[string]int // 看门狗连续失败次数
	netErr string         // 最近一次设网失败的原因
	ingErr string         // 最近一次让 HTTP 入口生效失败的原因

	fcMu  sync.Mutex
	imgMu sync.Mutex
	// ingMu 串行路由表的重写与入口单元的启停（routes.go）。
	ingMu sync.Mutex

	startedAt time.Time
	bg        context.Context
	bgStop    context.CancelFunc
	wg        sync.WaitGroup
	once      sync.Once
}

// New 读配置并装配 Server（不动节点：网络与看门狗在 Start 里）。
func New(o Options) (*Server, error) {
	if o.Sys == nil {
		o.Sys = OSSystem{}
	}
	if o.ConfigDir == "" {
		o.ConfigDir = DefaultConfigDir
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.BootTimeout <= 0 {
		o.BootTimeout = 90 * time.Second
	}
	if o.StopTimeout <= 0 {
		o.StopTimeout = 45 * time.Second
	}
	if o.PollInterval <= 0 {
		o.PollInterval = time.Second
	}
	if o.WatchdogInterval == 0 {
		o.WatchdogInterval = 20 * time.Second
	}
	if o.WatchdogGrace == 0 {
		o.WatchdogGrace = 30 * time.Second
	}
	if o.WatchdogFailures <= 0 {
		o.WatchdogFailures = 6
	}
	if o.WatchdogTimeout <= 0 {
		o.WatchdogTimeout = 10 * time.Second
	}
	if o.UploadIdle <= 0 {
		o.UploadIdle = downloadIdle
	}
	cfg, err := ReadConfig(o.Sys, o.ConfigDir)
	if err != nil {
		return nil, err
	}
	s := &Server{
		sys: o.Sys, configDir: o.ConfigDir, version: o.Version, log: o.Logger, opt: o, cfg: cfg,
		busy: map[string]string{}, locks: map[string]*sync.Mutex{}, pins: map[string]int{}, wdFail: map[string]int{},
		startedAt: o.Sys.Now().UTC(),
	}
	if err := s.layout().ensure(); err != nil {
		return nil, err
	}
	s.bg, s.bgStop = context.WithCancel(context.Background())
	return s, nil
}

// Start 清掉上一个进程留下的残局（purgeStale）、设好 VM 私网（失败只记下，节点检查与建 VM 时再试）、让 HTTP 入口
// 跟上路由表（失败只记下，读数里报出）并起看门狗。只生效一次。
func (s *Server) Start() {
	s.once.Do(func() {
		s.purgeStale()
		if _, err := s.ensureNetwork(s.bg); err != nil {
			s.log.Warn("设置 VM 私网失败", "error", err.Error())
		}
		if err := s.syncIngress(s.bg, false); err != nil {
			s.log.Warn("HTTP 入口没能生效", "error", oneLine(err.Error(), 200))
		}
		if s.opt.WatchdogInterval > 0 {
			s.wg.Add(1)
			go func() { defer s.wg.Done(); s.watchdogLoop(s.bg) }()
		}
	})
}

// purgeStale 清掉上一个 vmd 进程中途退出留下的东西（这时本进程还没有任何动作在做）：
//
//   - tmp/ 里的下载 / 上传临时文件、firecracker/ 下的 .staging-* 暂存目录与 current.new；
//   - 各台 VM 目录里没换上的 system.ext4.new，以及停止 / 看门狗标记（它们属于那个进程的动作，留着会让在跑的 VM
//     一直显示「停止中」、被看门狗跳过、下一次 guest 重启被当成停机）；
//   - 运行目录里的数据盘种子（含主机私钥，先覆写再删）。
func (s *Server) purgeStale() {
	l := s.layout()
	n := 0
	remove := func(p string) {
		if err := os.RemoveAll(p); err == nil {
			n++
		}
	}
	if entries, err := os.ReadDir(l.tmpDir()); err == nil {
		for _, e := range entries {
			remove(filepath.Join(l.tmpDir(), e.Name()))
		}
	}
	if entries, err := os.ReadDir(l.fcDir()); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".staging-") || e.Name() == "current.new" {
				remove(filepath.Join(l.fcDir(), e.Name()))
			}
		}
	}
	for _, id := range listVMIDs(l) {
		for _, name := range []string{vmSystemDisk + ".new", vmStoppingMark, vmWatchdogMark} {
			if _, err := os.Lstat(l.vmFile(id, name)); err == nil {
				remove(l.vmFile(id, name))
			}
		}
	}
	seedParent := rootPath(s.sys, RuntimeDir)
	if entries, err := os.ReadDir(seedParent); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "seed-") && e.IsDir() {
				wipeSeed(filepath.Join(seedParent, e.Name(), seedHome))
				remove(filepath.Join(seedParent, e.Name()))
			}
		}
	}
	if n > 0 {
		s.log.Info("已清理上次遗留的临时文件与标记", "count", n)
	}
}

// Stop 停掉后台工作。
func (s *Server) Stop() {
	s.bgStop()
	s.wg.Wait()
}

func (s *Server) config() Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

func (s *Server) layout() layout { return newLayout(s.sys, s.config().StateDir) }

func (s *Server) now() string { return s.sys.Now().UTC().Format(time.RFC3339) }

// ensureNetwork 落定网段（没设过就自动挑一段并写回配置）并重放网络设置。
func (s *Server) ensureNetwork(ctx context.Context) (netState, error) {
	s.mu.Lock()
	subnet := s.cfg.Settings.Subnet
	if subnet == "" {
		subnet = s.cfg.Subnet
	}
	if subnet == "" {
		chosen, err := chooseSubnet(s.sys)
		if err != nil {
			s.netErr = err.Error()
			s.mu.Unlock()
			return netState{}, newErr(CodeNodeNotReady, err.Error())
		}
		subnet = chosen
	}
	if n, _, err := parseSubnet(subnet); err == nil {
		subnet = n.String()
	}
	if s.cfg.Subnet != subnet {
		s.cfg.Subnet = subnet
		if err := writeConfig(s.sys, s.configDir, s.cfg); err != nil {
			s.mu.Unlock()
			return netState{}, sysErr("写配置", err)
		}
	}
	stateDir := s.cfg.StateDir
	s.mu.Unlock()
	ns, err := applyNetwork(ctx, s.sys, stateDir, subnet, false)
	s.mu.Lock()
	if err != nil {
		s.netErr = err.Error()
	} else {
		s.netErr = ""
	}
	s.mu.Unlock()
	if err != nil {
		return ns, newErr(CodeSystem, err.Error())
	}
	return ns, nil
}

// ---- 每台 VM 的互斥与过渡状态 ----

// lockVM 拿一台 VM 的操作锁；它正忙（别的动作还没完）即 vm_state_conflict。
func (s *Server) lockVM(id string) (func(), error) {
	s.mu.Lock()
	l := s.locks[id]
	if l == nil {
		l = &sync.Mutex{}
		s.locks[id] = l
	}
	busy := s.busy[id]
	s.mu.Unlock()
	if !l.TryLock() {
		what := "处理别的动作"
		if busy != "" {
			what = map[string]string{VMCreating: "创建", VMStarting: "启动", VMStopping: "停止"}[busy]
		}
		return nil, newErr(CodeStateConflict, "这台 VM 正在"+what+"，稍后再试")
	}
	return l.Unlock, nil
}

func (s *Server) setBusy(id, state string) {
	s.mu.Lock()
	if state == "" {
		delete(s.busy, id)
	} else {
		s.busy[id] = state
	}
	s.mu.Unlock()
}

func (s *Server) busyOf(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.busy[id]
}

func (s *Server) pin(version string) func() {
	s.mu.Lock()
	s.pins[version]++
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		if s.pins[version]--; s.pins[version] <= 0 {
			delete(s.pins, version)
		}
		s.mu.Unlock()
	}
}

func (s *Server) pinned(version string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pins[version] > 0
}

// ---- HTTP ----

// Handler 是 /v1/* 路由。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/info", s.handleInfo)
	mux.HandleFunc("GET /v1/node", s.handleNode)
	mux.HandleFunc("GET /v1/settings", s.handleSettingsGet)
	mux.HandleFunc("PUT /v1/settings", s.handleSettingsPut)
	mux.HandleFunc("GET /v1/firecracker", s.handleFirecrackerGet)
	mux.HandleFunc("POST /v1/firecracker/install", s.handleFirecrackerInstall)
	mux.HandleFunc("PUT /v1/firecracker/upload", s.handleFirecrackerUpload)
	mux.HandleFunc("GET /v1/images", s.handleImagesList)
	mux.HandleFunc("POST /v1/images/install", s.handleImageInstall)
	mux.HandleFunc("PUT /v1/images/upload", s.handleImageUpload)
	mux.HandleFunc("DELETE /v1/images/{version}", s.handleImageDelete)
	mux.HandleFunc("GET /v1/vms", s.handleVMList)
	mux.HandleFunc("POST /v1/vms", s.handleVMCreate)
	mux.HandleFunc("GET /v1/vms/{id}", s.handleVMGet)
	mux.HandleFunc("DELETE /v1/vms/{id}", s.handleVMDelete)
	mux.HandleFunc("POST /v1/vms/{id}/{action}", s.handleVMAction)
	mux.HandleFunc("PUT /v1/vms/{id}/autostart", s.handleVMAutostart)
	mux.HandleFunc("PUT /v1/vms/{id}/http-routes", s.handleVMRoutes)
	mux.HandleFunc("GET /v1/ingress", s.handleIngressGet)
	mux.HandleFunc("PUT /v1/ingress", s.handleIngressPut)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, newErr(CodeNotFound, "路径不存在"))
	})
	return s.withLog(mux)
}

// withLog 记访问日志：方法、路径（不含查询串）、状态与耗时，不记正文。
func (s *Server) withLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		s.log.Info("access", "method", r.Method, "path", r.URL.Path, "status", rec.code(), "duration_ms", time.Since(start).Milliseconds())
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusRecorder) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

// Unwrap 让 http.ResponseController 找到底下的连接（上传的读停滞看门狗要设读截止时间）。
func (w *statusRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusRecorder) code() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	var ve *Error
	if !errors.As(err, &ve) {
		ve = &Error{Code: CodeSystem, Msg: err.Error()}
	}
	var body ErrorBody
	body.Error.Code = ve.Code
	body.Error.Message = ve.Msg
	body.VM = ve.VM
	writeJSON(w, statusFor(ve.Code), body)
}

// decodeBody 解 JSON 请求体（上限 max），空体按空对象。解码失败的原因不回显（建 VM 的请求体里有私钥）。
func decodeBody(r *http.Request, v any, max int64) error {
	raw, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	if err != nil {
		return newErr(CodeInvalid, "读取请求体失败")
	}
	if int64(len(raw)) > max {
		return newErr(CodeInvalid, "请求体过大")
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return newErr(CodeInvalid, "请求体不是合法 JSON")
	}
	return nil
}

// detached 是改动节点的长动作用的上下文：设备那头断了（SSH 掉线）也把动作做完，设备重试时按幂等认领。
func detached(r *http.Request, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), timeout)
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.info())
}

func (s *Server) info() Info {
	host, _ := os.Hostname()
	cfg := s.config()
	_, _, home, _ := s.sys.LookupUser(cfg.User)
	return Info{
		Version: s.version, Hostname: host, System: systemDescription(s.sys), Arch: runtime.GOARCH,
		User: cfg.User, Home: home, Shell: "/bin/sh", StartedAt: s.startedAt.Format(time.RFC3339),
	}
}

func (s *Server) handleNode(w http.ResponseWriter, r *http.Request) {
	gate := strings.TrimSpace(r.URL.Query().Get("gate"))
	rep, err := s.nodeReport(r.Context(), gate)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

func (s *Server) handleSettingsGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.config().Settings)
}

func (s *Server) handleSettingsPut(w http.ResponseWriter, r *http.Request) {
	var req Settings
	if err := decodeBody(r, &req, 16<<10); err != nil {
		writeError(w, err)
		return
	}
	ctx, cancel := detached(r, 2*time.Minute)
	defer cancel()
	out, err := s.updateSettings(ctx, req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleFirecrackerGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, firecrackerState(s.layout()))
}

func (s *Server) handleFirecrackerInstall(w http.ResponseWriter, r *http.Request) {
	var a FirecrackerArtifact
	if err := decodeBody(r, &a, 64<<10); err != nil {
		writeError(w, err)
		return
	}
	st, err := s.installFirecracker(r.Context(), a, nil)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// uploadBody 给上传的请求体加读停滞看门狗：UploadIdle 这么久一个字节都没来，就把这条连接的读截止时间设到过去，
// 卡住的读立即出错——一条停住的上传流不会永远占着 fcMu / imgMu。连接不支持截止时间（测试里的记录器）时原样返回。
func (s *Server) uploadBody(w http.ResponseWriter, r *http.Request) (io.Reader, func()) {
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Time{}); err != nil {
		return r.Body, func() {}
	}
	idle := newIdleReader(r.Body, s.opt.UploadIdle, func() { rc.SetReadDeadline(time.Unix(1, 0)) })
	return idle, idle.stop
}

func (s *Server) handleFirecrackerUpload(w http.ResponseWriter, r *http.Request) {
	var a FirecrackerArtifact
	if err := decodeArtifactParam(r.URL.Query().Get("artifact"), &a); err != nil {
		writeError(w, err)
		return
	}
	body, stop := s.uploadBody(w, r)
	defer stop()
	st, err := s.installFirecracker(r.Context(), a, body)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleImagesList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, ImageList{Images: listImages(s.layout())})
}

func (s *Server) handleImageInstall(w http.ResponseWriter, r *http.Request) {
	var a ImageArtifact
	if err := decodeBody(r, &a, 64<<10); err != nil {
		writeError(w, err)
		return
	}
	im, err := s.installImage(r.Context(), a, "", nil)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, im)
}

func (s *Server) handleImageUpload(w http.ResponseWriter, r *http.Request) {
	var a ImageArtifact
	if err := decodeArtifactParam(r.URL.Query().Get("artifact"), &a); err != nil {
		writeError(w, err)
		return
	}
	body, stop := s.uploadBody(w, r)
	defer stop()
	im, err := s.installImage(r.Context(), a, r.URL.Query().Get("part"), body)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, im)
}

func (s *Server) handleImageDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.deleteImage(r.PathValue("version")); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleVMList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, VMList{VMs: s.listVMs(r.Context())})
}

func (s *Server) handleVMCreate(w http.ResponseWriter, r *http.Request) {
	var req CreateVMRequest
	if err := decodeBody(r, &req, 64<<10); err != nil {
		writeError(w, err)
		return
	}
	ctx, cancel := detached(r, s.opt.BootTimeout+15*time.Minute)
	defer cancel()
	vm, err := s.createVM(ctx, req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, vm)
}

func (s *Server) handleVMGet(w http.ResponseWriter, r *http.Request) {
	vm, err := s.getVM(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, vm)
}

func (s *Server) handleVMDelete(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := detached(r, 5*time.Minute)
	defer cancel()
	if err := s.deleteVM(ctx, r.PathValue("id")); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleVMAction(w http.ResponseWriter, r *http.Request) {
	id, action := r.PathValue("id"), r.PathValue("action")
	var (
		vm  *VM
		err error
	)
	switch action {
	case "start", "stop", "restart":
		ctx, cancel := detached(r, s.opt.StopTimeout+s.opt.BootTimeout+5*time.Minute)
		defer cancel()
		vm, err = s.lifecycle(ctx, id, action)
	case "rebuild":
		var req RebuildRequest
		if err := decodeBody(r, &req, 16<<10); err != nil {
			writeError(w, err)
			return
		}
		ctx, cancel := detached(r, s.opt.StopTimeout+s.opt.BootTimeout+15*time.Minute)
		defer cancel()
		vm, err = s.rebuildVM(ctx, id, req)
	case "resize":
		var req ResizeRequest
		if err := decodeBody(r, &req, 16<<10); err != nil {
			writeError(w, err)
			return
		}
		ctx, cancel := detached(r, 5*time.Minute)
		defer cancel()
		vm, err = s.resizeVM(ctx, id, req)
	default:
		err = newErr(CodeNotFound, "没有这个动作："+action)
	}
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, vm)
}

func (s *Server) handleVMAutostart(w http.ResponseWriter, r *http.Request) {
	var req AutostartRequest
	if err := decodeBody(r, &req, 16<<10); err != nil {
		writeError(w, err)
		return
	}
	ctx, cancel := detached(r, 2*time.Minute)
	defer cancel()
	vm, err := s.setAutostart(ctx, r.PathValue("id"), req.Autostart)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, vm)
}

func (s *Server) handleVMRoutes(w http.ResponseWriter, r *http.Request) {
	var req HTTPRoutesRequest
	if err := decodeBody(r, &req, 64<<10); err != nil {
		writeError(w, err)
		return
	}
	ctx, cancel := detached(r, 2*time.Minute)
	defer cancel()
	out, err := s.setHTTPRoutes(ctx, r.PathValue("id"), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleIngressGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.ingressState(r.Context()))
}

func (s *Server) handleIngressPut(w http.ResponseWriter, r *http.Request) {
	var req IngressSettings
	if err := decodeBody(r, &req, 16<<10); err != nil {
		writeError(w, err)
		return
	}
	ctx, cancel := detached(r, 2*time.Minute)
	defer cancel()
	out, err := s.updateIngress(ctx, req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- 监听 ----

// ListenAndServe 在 Unix socket 上服务（socket 属纳管用的 SSH 用户、0600；所在目录 0711），ctx 结束时收掉。
func (s *Server) ListenAndServe(ctx context.Context, socketPath string) error {
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o711); err != nil {
		return err
	}
	if err := os.Remove(socketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return err
	}
	if err := os.Chmod(socketPath, 0o600); err != nil {
		ln.Close()
		return err
	}
	if u := s.config().User; u != "" {
		uid, gid, _, err := s.sys.LookupUser(u)
		if err != nil {
			ln.Close()
			return fmt.Errorf("查用户 %s：%w", u, err)
		}
		if err := s.sys.Chown(socketPath, uid, gid); err != nil {
			ln.Close()
			return err
		}
	}
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 30 * time.Second}
	s.Start()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	select {
	case <-ctx.Done():
		s.Stop()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
		os.Remove(socketPath)
		return nil
	case err := <-errCh:
		s.Stop()
		os.Remove(socketPath)
		return err
	}
}

// ---- 小工具 ----

func itoa(n int) string { return strconv.Itoa(n) }

func systemDescription(sys System) string {
	if b, err := os.ReadFile(rootPath(sys, "/etc/os-release")); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "PRETTY_NAME=") {
				return strings.Trim(strings.TrimPrefix(line, "PRETTY_NAME="), `"`) + " " + runtime.GOARCH
			}
		}
	}
	return runtime.GOOS + " " + runtime.GOARCH
}

// sleepCtx 睡 d，ctx 先结束即回 false。
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
