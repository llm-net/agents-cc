package admin

// 工作空间的建立任务：新布局的工作空间（独占一台主机，根固定为 ~/workspace）不在一条 HTTP 请求里建完，而是排成一个
// 后台任务、页面按 revision 陪等进度（docs/firmware/workspaces.md#建立任务）。
//
//	POST /admin/v1/workspaces                         校验放置方式等入参后建任务，答 202 与任务快照      （LAN）
//	GET  /admin/v1/workspaces/{id}/job                任务快照（id 是任务先占下的工作空间 id）
//	GET  /admin/v1/workspaces/{id}/job/wait?revision= 陪等：revision 变化或 30 秒回一帧（README「零轮询例外」）
//	POST /admin/v1/workspaces/{id}/job/continue       deploy key 已加进仓库，继续 clone                  （LAN）
//	POST /admin/v1/workspaces/{id}/job/retry          重试失败的那一步，可带 tools 先改选开发工具          （LAN）
//	POST /admin/v1/workspaces/{id}/job/abort          放弃：停下任务，销毁已建的 VM、主机行，归档专属 Key （LAN）
//
// 两种放置方式：
//   - vm：在一台 Firecracker 节点上为这个工作空间新起一台 microVM。步骤：建 VM（设备生成主机密钥，私钥随请求交给
//     vmd 一次）→ 预置纳管（经节点中转、主机公钥事先钉死）→ 装 devd → 生成 deploy key（git_auth = deploy_key）→
//     建专属 Key → 装 gate 并配置 → 装所选开发工具 → clone（deploy key 形态先等管理员确认）→ 写工作空间行。
//   - host：直连一台已纳管、还没有任何工作空间的工作节点。工具随工作空间走、主机管理没有工具配置，第一步由任务自己
//     补齐基础环境（base）：devd 没装或与本固件内嵌的版本不同就（重新）安装，装着却不就绪先检查一次、仍不就绪才重装，没有 git 用主机的包管理器装（没有包管理器
//     即失败，请管理员手工装好再重试），没有 tmux 试着装、装不上只标 warning（终端不持久）；要装东西须 root 或免密
//     sudo（没有就失败，口令不经建立任务）。之后走后半段：deploy key → 专属 Key（可选）→ gate（选了现有 Key、新建专属
//     Key 或要装工具时）→ 开发工具 → clone → 写工作空间行。
//
// 任务只在内存里（进程重启即清空）；已成功的步骤不重跑，失败的那一步可以重试，放弃会把已建的东西收掉。进程重启时
// 还在建立中的 VM（vm_instances 里有行、工作空间行还没写）列成「已中断」的任务，只能放弃。同一台节点上的 vmd
// 动作串行（acquireNode，可取消的信号量）。
//
// §15.1：VM 主机私钥只在「建 VM」那一步的内存里、经 SSH 交给 vmd 一次；专属 Key 或所选现有 Key 的明文在装 gate 那一步经
// revealKeyPlaintext 解封（记 key.reveal），只进队列的 secrets 表；git 令牌在 clone 那一步解封、经 SSH stdin 交给
// 主机。任务快照、审计 detail 与日志里都没有它们。

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/agenthost"
	"github.com/llm-net/llm-gate/firmware/internal/devd"
	"github.com/llm-net/llm-gate/firmware/internal/devhost"
	"github.com/llm-net/llm-gate/firmware/internal/gatehelper"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/studio"
	"github.com/llm-net/llm-gate/firmware/internal/vmd"
)

// 审计事件名（VM 的生命周期只记 id、节点与规格）。
const (
	EventVMCreate    = "vm.create"
	EventVMStart     = "vm.start"
	EventVMStop      = "vm.stop"
	EventVMRestart   = "vm.restart"
	EventVMRebuild   = "vm.rebuild"
	EventVMResize    = "vm.resize"
	EventVMAutostart = "vm.autostart"
	EventVMDelete    = "vm.delete"
	EventWSJobAbort  = "workspace.job_abort"
)

// 放置方式。
const (
	placementVM   = "vm"
	placementHost = "host"
)

// 建立任务的步骤名（界面按它配文案）。
const (
	// stepBase 是直连主机的第一步：把 devd、git、tmux 这些工作空间的基础环境补齐（VM 走 vm → provision → devd）。
	stepBase      = "base"
	stepVM        = "vm"
	stepProvision = "provision"
	stepDevd      = "devd"
	stepDeployKey = "deploy_key"
	stepKey       = "key"
	stepGate      = "gate"
	stepTools     = "tools"
	stepClone     = "clone"
	stepSetup     = "setup"
	stepFinish    = "finish"
)

// 步骤与任务的状态。
const (
	wsStepPending   = "pending"
	wsStepRunning   = "running"
	wsStepWaiting   = "waiting"
	wsStepSucceeded = "succeeded"
	wsStepFailed    = "failed"

	wsJobRunning   = "running"
	wsJobWaiting   = "waiting"
	wsJobFailed    = "failed"
	wsJobSucceeded = "succeeded"
	wsJobAborting  = "aborting"
	wsJobAborted   = "aborted"
)

const (
	// wsJobWaitFor 是陪等一帧的上限。
	wsJobWaitFor = 30 * time.Second
	// wsJobKeep 是已结束（成功 / 已放弃）的任务在内存里留多久：陪等的页面读得到最后一帧。
	wsJobKeep = 10 * time.Minute
	// wsGuestUser 是 VM 里的登录用户（镜像里预置，免密 sudo）。
	wsGuestUser = vmd.GuestUser
)

// wsJobStepState 是一个步骤的进度。
type wsJobStepState struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	// Warning 报告这一步虽然完成了但结果要管理员留意（直连主机上 tmux 没装上；仓库的 .llmgate/setup.sh 失败或还在跑）。
	Warning    bool   `json:"warning,omitempty"`
	Detail     string `json:"detail,omitempty" i18n:"text"`
	Error      string `json:"error,omitempty" i18n:"text"`
	ErrorCode  string `json:"error_code,omitempty"`
	StartedAt  string `json:"started_at,omitempty"`
	FinishedAt string `json:"finished_at,omitempty"`
}

// wsJobSpec 是建立任务的入参（已校验）。
type wsJobSpec struct {
	Kind      string
	Name      string
	Placement string
	// HostID 是直连放置的主机；NodeID 与规格是 VM 放置的节点。
	HostID    int64
	NodeID    int64
	VCPUs     int
	MemoryMiB int
	DiskGiB   int
	Autostart bool
	RepoURL   string
	Branch    string
	GitAuth   string
	// CredentialID 是 token 形态写进主机的 git 凭证，或 host 形态 clone 时一次性用的凭证。
	CredentialID string
	Template     string
	// NewKey 为真时建一把专属 Key（VM 恒真）。Subscriptions 是这把 Key 要打开的订阅。
	NewKey        bool
	Subscriptions store.DevToolConfig
	// KeyID 是直连主机选的一把现有 Key，只写进主机上的 gate：它不是专属 Key，不记进工作空间行，放弃、删除都不归档。
	KeyID       int64
	Tools       []string
	GateBaseURL string
	RemoteIP    string
}

// wsJob 是一个建立任务。字段只在 Server.wsJobs.mu 下读写。
type wsJob struct {
	ID        string
	spec      wsJobSpec
	steps     []*wsJobStepState
	status    string
	errMsg    string
	errCode   string
	revision  int64
	notify    chan struct{}
	cancel    context.CancelFunc
	running   bool
	confirmed bool
	// abortRequested 一经放弃就不再回头：放弃中途失败（节点够不着……）时任务标回失败，但只能再放弃，不能重试或继续。
	abortRequested bool
	// interrupted 为真是进程重启后从孤立的 VM 行拼出来的任务：只能放弃。
	interrupted bool

	vmID       string
	hostKeyPub string
	vmIP       string
	hostID     int64
	keyID      int64
	keyLabel   string
	deployPub  string
	path       string

	createdAt  time.Time
	finishedAt time.Time
}

// wsJobRegistry 是全部建立任务与节点锁。零值可用。
type wsJobRegistry struct {
	mu    sync.Mutex
	jobs  map[string]*wsJob
	nodes map[int64]chan struct{}
}

// nodeBusyWait 是界面上的即时动作（启停、改规格、删 VM……）等节点锁的上限：节点正在装 GB 级镜像时不让请求挂几个小时。
const nodeBusyWait = 20 * time.Second

// acquireNode 取一台 Firecracker 节点上 vmd 动作的串行锁（容量为 1 的信号量，可取消）：wait 为 0 时一直等到 ctx 结束
// （建立任务、组件安装），否则最多等 wait，等不到答 409 node_busy。返回的 release 必须调用一次。
func (s *Server) acquireNode(ctx context.Context, nodeID int64, wait time.Duration) (func(), error) {
	s.wsJobs.mu.Lock()
	if s.wsJobs.nodes == nil {
		s.wsJobs.nodes = map[int64]chan struct{}{}
	}
	sem, ok := s.wsJobs.nodes[nodeID]
	if !ok {
		sem = make(chan struct{}, 1)
		s.wsJobs.nodes[nodeID] = sem
	}
	s.wsJobs.mu.Unlock()
	var timeout <-chan time.Time
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		timeout = t.C
	}
	select {
	case sem <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-sem }) }, nil
	case <-timeout:
		return nil, &wsCreateError{status: http.StatusConflict, code: "node_busy", msg: "这台 Firecracker 节点正在执行别的动作（建 VM、安装 Firecracker 或镜像……），请稍后再试。"}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// wsJobJSON 是任务快照。
type wsJobJSON struct {
	ID          string           `json:"id"`
	Kind        string           `json:"kind"`
	Name        string           `json:"name"`
	Placement   string           `json:"placement"`
	HostID      int64            `json:"host_id,omitempty"`
	HostName    string           `json:"host_name,omitempty"`
	NodeID      int64            `json:"node_id,omitempty"`
	NodeName    string           `json:"node_name,omitempty"`
	Status      string           `json:"status"`
	Error       string           `json:"error,omitempty" i18n:"text"`
	ErrorCode   string           `json:"error_code,omitempty"`
	Revision    int64            `json:"revision"`
	Steps       []wsJobStepState `json:"steps"`
	RepoURL     string           `json:"repo_url,omitempty"`
	Branch      string           `json:"branch,omitempty"`
	GitAuth     string           `json:"git_auth"`
	DeployKey   string           `json:"deploy_key,omitempty"`
	Confirmed   bool             `json:"confirmed"`
	KeyID       int64            `json:"key_id,omitempty"`
	KeyLabel    string           `json:"key_label,omitempty"`
	Tools       []string         `json:"tools"`
	VM          *wsJobVMJSON     `json:"vm,omitempty"`
	Interrupted bool             `json:"interrupted,omitempty"`
	// AbortRequested 报告已经放弃过（放弃中途失败时只能再放弃）。
	AbortRequested bool   `json:"abort_requested,omitempty"`
	CreatedAt      string `json:"created_at"`
}

type wsJobVMJSON struct {
	ID        string `json:"id"`
	IP        string `json:"ip,omitempty"`
	VCPUs     int    `json:"vcpus"`
	MemoryMiB int    `json:"memory_mib"`
	DiskGiB   int    `json:"disk_gib"`
}

type wsJobOneJSON struct {
	Job wsJobJSON `json:"job"`
}

// snapshotLocked 拼一帧快照（调用方持 s.wsJobs.mu）。主机 / 节点名由调用方另补。
func (j *wsJob) snapshotLocked() wsJobJSON {
	out := wsJobJSON{
		ID: j.ID, Kind: j.spec.Kind, Name: j.spec.Name, Placement: j.spec.Placement,
		HostID: j.hostID, NodeID: j.spec.NodeID, Status: j.status, Error: j.errMsg, ErrorCode: j.errCode,
		Revision: j.revision, Steps: make([]wsJobStepState, 0, len(j.steps)), RepoURL: j.spec.RepoURL, Branch: j.spec.Branch,
		GitAuth: j.spec.GitAuth, DeployKey: j.deployPub, Confirmed: j.confirmed, KeyID: j.keyID, KeyLabel: j.keyLabel,
		Tools: append([]string{}, j.spec.Tools...), Interrupted: j.interrupted, AbortRequested: j.abortRequested, CreatedAt: fmtRFC3339(j.createdAt),
	}
	if out.HostID == 0 {
		out.HostID = j.spec.HostID
	}
	for _, st := range j.steps {
		out.Steps = append(out.Steps, *st)
	}
	if j.spec.Placement == placementVM {
		out.VM = &wsJobVMJSON{ID: j.vmID, IP: j.vmIP, VCPUs: j.spec.VCPUs, MemoryMiB: j.spec.MemoryMiB, DiskGiB: j.spec.DiskGiB}
	}
	return out
}

func (j *wsJob) bumpLocked() {
	j.revision++
	close(j.notify)
	j.notify = make(chan struct{})
}

func (j *wsJob) step(name string) *wsJobStepState {
	for _, st := range j.steps {
		if st.Name == name {
			return st
		}
	}
	return nil
}

// needsGate 报告建立时要动主机上的 gate：VM、选了现有 Key 或新建专属 Key、要装开发工具。
func (spec wsJobSpec) needsGate() bool {
	return spec.Placement == placementVM || spec.NewKey || spec.KeyID != 0 || len(spec.Tools) > 0
}

// replanSteps 按改过的入参重排步骤，同名步骤沿用原来的进度。
func replanSteps(spec wsJobSpec, old []*wsJobStepState) []*wsJobStepState {
	steps := planSteps(spec)
	for i, st := range steps {
		for _, o := range old {
			if o.Name == st.Name {
				steps[i] = o
				break
			}
		}
	}
	return steps
}

// done 报告任务已结束（成功或已放弃）；失败的任务还能重试或放弃，不算结束。
func (j *wsJob) done() bool { return j.status == wsJobSucceeded || j.status == wsJobAborted }

// planSteps 按放置方式与选项排出步骤。
func planSteps(spec wsJobSpec) []*wsJobStepState {
	var names []string
	switch spec.Placement {
	case placementVM:
		names = append(names, stepVM, stepProvision, stepDevd)
	case placementHost:
		names = append(names, stepBase)
	}
	if spec.GitAuth == store.GitAuthDeployKey {
		names = append(names, stepDeployKey)
	}
	if spec.NewKey {
		names = append(names, stepKey)
	}
	if spec.needsGate() {
		names = append(names, stepGate)
	}
	if len(spec.Tools) > 0 {
		names = append(names, stepTools)
	}
	names = append(names, stepClone)
	// VM 首次启动时仓库还没 clone：clone 之后补跑一次仓库声明的 .llmgate/setup.sh（镜像里的 setup 单元）。
	if spec.Placement == placementVM && spec.RepoURL != "" {
		names = append(names, stepSetup)
	}
	names = append(names, stepFinish)
	out := make([]*wsJobStepState, 0, len(names))
	for _, n := range names {
		out = append(out, &wsJobStepState{Name: n, Status: wsStepPending})
	}
	return out
}

// ---- 入参 ----

// workspaceVMRequest 是 VM 放置的规格。零值取缺省（4 vCPU、8 GiB、64 GiB）；Autostart 缺省开。
type workspaceVMRequest struct {
	NodeID    int64 `json:"node_id"`
	VCPUs     int   `json:"vcpus"`
	MemoryMiB int   `json:"memory_mib"`
	DiskGiB   int   `json:"disk_gib"`
	Autostart *bool `json:"autostart"`
}

// workspaceKeyRequest 是 Key 的选项：mode = new 建一把专属 Key（VM 恒为 new），existing 把 KeyID 这把现有 Key 写进
// 主机上的 gate（只限直连主机），none 不动主机上 gate 已保存的。Subscriptions 是新 Key 要打开的订阅（与「可用订阅」
// 端点同形；新 Key 缺省全关）。
type workspaceKeyRequest struct {
	Mode          string                   `json:"mode"`
	KeyID         int64                    `json:"key_id"`
	Subscriptions devToolSubscriptionsJSON `json:"subscriptions"`
}

var vmHostnameBad = regexp.MustCompile(`[^a-z0-9-]+`)

// vmHostname 把空间名折成 RFC 1123 主机名（小写字母、数字、连字符，首尾是字母或数字）。
func vmHostname(name string) string {
	h := strings.Trim(vmHostnameBad.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if h == "" {
		h = "workspace"
	}
	if len(h) > 63 {
		h = strings.TrimRight(h[:63], "-")
	}
	return h
}

// newVMID 生成 8 位小写字母数字的 VM id。
func newVMID() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	var b [8]byte
	rand.Read(b[:])
	out := make([]byte, 8)
	for i, c := range b {
		out[i] = alphabet[int(c)%len(alphabet)]
	}
	return string(out)
}

// isSSHRepo 报告仓库地址是 SSH 形式（deploy key 只能走 SSH）。
func isSSHRepo(repo string) bool {
	return strings.HasPrefix(repo, "ssh://") || (!strings.Contains(repo, "://") && strings.Contains(repo, "@") && strings.Contains(repo, ":"))
}

// wsCreateError 是建立任务入参校验的失败（HTTP 状态、错误码、原因）。
type wsCreateError struct {
	status int
	code   string
	msg    string
}

func (e *wsCreateError) Error() string { return e.msg }

func badWorkspace(msg string) error {
	return &wsCreateError{status: http.StatusBadRequest, code: "invalid_workspace", msg: msg}
}

// buildJobSpec 校验建立任务的入参并收成 wsJobSpec；连节点问一次 vmd（就绪、Firecracker、镜像与容量）。
func (s *Server) buildJobSpec(ctx context.Context, req workspaceRequest, ip string) (wsJobSpec, error) {
	spec := wsJobSpec{Kind: req.Kind, RemoteIP: ip}
	if spec.Kind == "" {
		spec.Kind = store.WorkspaceKindDev
	}
	if !store.ValidWorkspaceKind(spec.Kind) {
		return spec, badWorkspace("未知的工作空间类型")
	}
	name, err := store.NormalizeWorkspaceName(req.Name)
	if err != nil {
		return spec, badWorkspace(err.Error())
	}
	spec.Name = name
	repo, err := store.NormalizeRepoURL(req.RepoURL)
	if err != nil {
		return spec, badWorkspace(err.Error())
	}
	branch, err := store.NormalizeBranch(req.Branch)
	if err != nil {
		return spec, badWorkspace(err.Error())
	}
	spec.RepoURL, spec.Branch = repo, branch
	if spec.Kind == store.WorkspaceKindStudio {
		if repo != "" || branch != "" || req.CredentialID != "" {
			return spec, badWorkspace("创作工作空间不能指定仓库、分支或凭证")
		}
		tpl, ok := studio.TemplateByID(strings.TrimSpace(req.Template))
		if !ok {
			return spec, badWorkspace("未知的创作类型")
		}
		spec.Template = tpl.ID
	} else if strings.TrimSpace(req.Template) != "" {
		return spec, badWorkspace("开发 / 项目工作空间没有创作类型")
	}
	if repo == "" && (branch != "" || req.CredentialID != "") {
		return spec, badWorkspace("没有仓库地址时不能指定分支或凭证")
	}

	spec.Placement = req.Placement
	if spec.Placement == "" && req.HostID > 0 {
		spec.Placement = placementHost
	}
	switch spec.Placement {
	case placementHost:
		spec.HostID = req.HostID
	case placementVM:
		if req.VM == nil || req.VM.NodeID <= 0 {
			return spec, badWorkspace("请选择一台 Firecracker 节点")
		}
		spec.NodeID = req.VM.NodeID
		spec.VCPUs, spec.MemoryMiB, spec.DiskGiB = req.VM.VCPUs, req.VM.MemoryMiB, req.VM.DiskGiB
		if spec.VCPUs == 0 {
			spec.VCPUs = vmd.DefaultVCPUs
		}
		if spec.MemoryMiB == 0 {
			spec.MemoryMiB = vmd.DefaultMemoryMiB
		}
		if spec.DiskGiB == 0 {
			spec.DiskGiB = vmd.DefaultDiskGiB
		}
		spec.Autostart = req.VM.Autostart == nil || *req.VM.Autostart
		if err := checkVMSpec(spec.VCPUs, spec.MemoryMiB, spec.DiskGiB); err != nil {
			return spec, err
		}
	default:
		return spec, badWorkspace("请选择放置方式：Firecracker 节点上新起一台 VM，或直连一台空闲的工作节点")
	}

	// git 凭据的形态：VM 缺省 deploy key（SSH 地址）或令牌（选了凭证），直连主机缺省沿用主机自有凭据。
	spec.GitAuth = req.GitAuth
	if spec.GitAuth == "" {
		spec.GitAuth = store.GitAuthHost
		if spec.Placement == placementVM && repo != "" {
			switch {
			case isSSHRepo(repo):
				spec.GitAuth = store.GitAuthDeployKey
			case req.CredentialID != "":
				spec.GitAuth = store.GitAuthToken
			}
		}
	}
	if !store.ValidGitAuth(spec.GitAuth) {
		return spec, badWorkspace("未知的 git 凭据形态")
	}
	switch spec.GitAuth {
	case store.GitAuthDeployKey:
		if repo == "" {
			return spec, badWorkspace("没有仓库地址时不需要 deploy key")
		}
		if !isSSHRepo(repo) {
			return spec, badWorkspace("deploy key 只能用于 SSH 形式的仓库地址（git@主机:路径 或 ssh://）")
		}
		if req.CredentialID != "" {
			return spec, badWorkspace("deploy key 形态不用 git 凭证")
		}
	case store.GitAuthToken:
		if repo == "" || req.CredentialID == "" {
			return spec, badWorkspace("仓库令牌形态须有仓库地址并选一份 git 凭证")
		}
		if !strings.HasPrefix(repo, "https://") {
			return spec, badWorkspace("仓库令牌只能用于 https:// 形式的仓库地址")
		}
	}
	if req.CredentialID != "" {
		secret, err := s.st.GetCredentialSecret(ctx, req.CredentialID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return spec, &wsCreateError{status: http.StatusNotFound, code: "credential_not_found", msg: "凭证不存在"}
			}
			return spec, &wsCreateError{status: http.StatusConflict, code: "credential_unreadable", msg: err.Error()}
		}
		if secret.Kind != store.CredentialKindGit {
			return spec, badWorkspace("只能选 git 凭证")
		}
		spec.CredentialID = req.CredentialID
	}

	// Key：VM 恒建一把专属 Key；直连主机选一把现有 Key 或新建专属 Key。
	keyMode := "none"
	if req.Key != nil && req.Key.Mode != "" {
		keyMode = req.Key.Mode
	}
	if spec.Placement == placementVM {
		keyMode = "new"
	}
	switch keyMode {
	case "new":
		spec.NewKey = true
		if req.Key != nil {
			for _, chosen := range []*int64{req.Key.Subscriptions.Codex, req.Key.Subscriptions.Grok, req.Key.Subscriptions.Claude, req.Key.Subscriptions.Cursor, req.Key.Subscriptions.Antigravity} {
				if chosen != nil && *chosen <= 0 {
					return spec, &wsCreateError{status: http.StatusBadRequest, code: "agent_account_invalid", msg: "订阅账号 id 须为正整数或 null"}
				}
			}
			spec.Subscriptions = store.DevToolConfig{
				CodexAccountID: derefID(req.Key.Subscriptions.Codex), GrokAccountID: derefID(req.Key.Subscriptions.Grok),
				ClaudeAccountID: derefID(req.Key.Subscriptions.Claude), CursorAccountID: derefID(req.Key.Subscriptions.Cursor),
				AntigravityAccountID: derefID(req.Key.Subscriptions.Antigravity),
			}
			// 建任务之前就核对账号：任务的入参定下就不改，到了建 Key 那一步才发现账号不对只能放弃重来。
			for _, provider := range store.AgentProviders {
				id := spec.Subscriptions.SubscriptionAccount(provider)
				if id == 0 {
					continue
				}
				acct, err := s.st.GetAgentAccount(ctx, id)
				if err != nil || acct.Provider != provider {
					return spec, &wsCreateError{status: http.StatusBadRequest, code: "agent_account_invalid", msg: "所选订阅账号不存在，或不是该工具的订阅"}
				}
			}
		}
	case "existing":
		if err := s.checkGateKey(ctx, req.Key.KeyID); err != nil {
			return spec, err
		}
		spec.KeyID = req.Key.KeyID
	case "none":
	default:
		return spec, badWorkspace("未知的 Key 选项")
	}
	if spec.Tools, err = normalizeWSTools(req.Tools); err != nil {
		return spec, err
	}
	if spec.needsGate() {
		base := strings.TrimRight(strings.TrimSpace(req.GateBaseURL), "/")
		if base == "" {
			return spec, badWorkspace("请选择主机访问本设备的地址（装 gate、调模型都走它）")
		}
		if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
			return spec, badWorkspace("设备地址只认 http:// 或 https:// 的站点根")
		}
		spec.GateBaseURL = base
	}

	switch spec.Placement {
	case placementHost:
		if err := s.checkHostPlacement(ctx, spec.HostID); err != nil {
			return spec, err
		}
	case placementVM:
		if err := s.checkVMPlacement(ctx, spec); err != nil {
			return spec, err
		}
	}
	return spec, nil
}

// normalizeWSTools 校验要经 gate 装的开发工具并去重（保持原顺序）。
func normalizeWSTools(in []string) ([]string, error) {
	var out []string
	for _, tool := range in {
		if err := devd.ValidTool(tool); err != nil {
			return nil, badWorkspace("不认识的开发工具：" + tool)
		}
		if !slices.Contains(out, tool) {
			out = append(out, tool)
		}
	}
	return out, nil
}

// checkGateKey 在建任务之前核对直连主机选的现有 Key 能写进 gate（不解封明文，解封在 gate 那一步）：不存在 404
// key_not_found，已归档、停用、没留明文按 revealKeyPlaintext 的错误码答 409。
func (s *Server) checkGateKey(ctx context.Context, keyID int64) error {
	if keyID <= 0 {
		return badWorkspace("请选择一把 API 密钥")
	}
	k, err := s.st.GetAPIKeyByID(ctx, keyID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return &wsCreateError{status: http.StatusNotFound, code: "key_not_found", msg: "所选 API 密钥不存在"}
		}
		return err
	}
	if re := gateKeyProblem(k); re != nil {
		return &wsCreateError{status: re.status, code: re.code, msg: re.msg}
	}
	return nil
}

func checkVMSpec(vcpus, memMiB, diskGiB int) error {
	if vcpus < vmd.MinVCPUs || vcpus > vmd.MaxVCPUs {
		return badWorkspace(fmt.Sprintf("vCPU 须在 %d–%d 之间", vmd.MinVCPUs, vmd.MaxVCPUs))
	}
	if memMiB < vmd.MinMemoryMiB || memMiB > vmd.MaxMemoryMiB {
		return badWorkspace(fmt.Sprintf("内存须在 %d–%d GiB 之间", vmd.MinMemoryMiB>>10, vmd.MaxMemoryMiB>>10))
	}
	if diskGiB < vmd.MinDiskGiB || diskGiB > vmd.MaxDiskGiB {
		return badWorkspace(fmt.Sprintf("数据盘须在 %d–%d GiB 之间", vmd.MinDiskGiB, vmd.MaxDiskGiB))
	}
	return nil
}

// checkHostPlacement：直连放置的主机须是已纳管的工作节点（不是 VM）、没有任何工作空间、也没有别的建立任务占着；
// 基础环境那一步一定要（重新）装 devd 时还须 root 或免密 sudo。只看主机行，不连主机（git / tmux 缺不缺、装着的 devd
// 是否只是上次没连上，到那一步探了才知道）。
func (s *Server) checkHostPlacement(ctx context.Context, hostID int64) error {
	host, err := s.st.GetAgentHost(ctx, hostID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return &wsCreateError{status: http.StatusNotFound, code: "host_not_found", msg: "主机不存在"}
		}
		return err
	}
	if !host.AllowsWorkspaces() {
		return &wsCreateError{status: http.StatusConflict, code: "host_kind_not_allowed", msg: "只有工作节点才能开工作空间。"}
	}
	if host.IsVM() {
		return &wsCreateError{status: http.StatusConflict, code: "host_kind_not_allowed", msg: "Firecracker 节点上的 VM 随工作空间建立与删除，不能直接选它。"}
	}
	if err := s.hostFree(ctx, hostID); err != nil {
		return err
	}
	if s.devdNeedsInstall(host) && !hostHasRoot(host) {
		return baseNeedsRoot(host, []string{"devd"}, false)
	}
	return nil
}

// hostHasRoot 报告设备能以 root 在这台主机上装东西：SSH 用户就是 root，或最近一次检查时有免密 sudo。
func hostHasRoot(host *store.AgentHost) bool { return host.Username == "root" || host.SudoNoPasswd }

// devdNeedsInstall 报告直连主机上的 devd 一定要（重新）安装：没装，或与本固件内嵌的版本不同（内嵌版本未知时不比）。
// 装着、版本也对、只是最近一次检查不就绪的，由基础环境那一步先检查一次再定。
func (s *Server) devdNeedsInstall(host *store.AgentHost) bool {
	if !host.Devd.Installed() {
		return true
	}
	embedded := s.devHosts.DaemonVersionFor(host)
	return embedded != "" && host.Devd.Version != embedded
}

// baseNeedsRoot 是基础环境要装东西、而 SSH 用户没有 root 也没有免密 sudo 时的错误：建立任务不收 sudo 口令，
// 请管理员先用口令重新纳管并配好免密 sudo。retry 为真时是任务里那一步（重试这一步），否则是建任务之前的校验。
func baseNeedsRoot(host *store.AgentHost, missing []string, retry bool) error {
	what := strings.Join(missing, "、")
	msg := fmt.Sprintf("这台主机还缺 %s，建立工作空间要自动安装，需要 root 或免密 sudo（%s 没有）：请在主机管理里「重新纳管（用口令）」并勾选「同时配置免密 sudo」，再建立工作空间。", what, host.Username)
	if retry {
		msg = fmt.Sprintf("这台主机还缺 %s，建立工作空间要自动安装，需要 root 或免密 sudo（%s 没有）：请在主机管理里「重新纳管（用口令）」并勾选「同时配置免密 sudo」，再重试这一步。", what, host.Username)
	}
	return &wsCreateError{status: http.StatusConflict, code: devhost.CodeSudoFailed, msg: msg}
}

// hostFree 判一台主机上没有工作空间、也没有进行中的建立任务。
func (s *Server) hostFree(ctx context.Context, hostID int64) error {
	n, err := s.st.CountHostWorkspaces(ctx, hostID)
	if err != nil {
		return err
	}
	if n > 0 {
		return &wsCreateError{status: http.StatusConflict, code: "host_has_workspace", msg: "这台主机上已经有工作空间：一个工作空间独占一台主机，请另选一台空闲的工作节点，或在 Firecracker 节点上新起一台 VM。"}
	}
	s.wsJobs.mu.Lock()
	defer s.wsJobs.mu.Unlock()
	for _, j := range s.wsJobs.jobs {
		if !j.done() && j.spec.Placement == placementHost && j.spec.HostID == hostID {
			return &wsCreateError{status: http.StatusConflict, code: "host_has_workspace", msg: "这台主机上正有一个工作空间在建立中。"}
		}
	}
	return nil
}

// hostHasJob 报告有没有还没结束的建立任务正用着这台主机（直连放置的主机，或 VM 放置的节点）：解除纳管要先等它
// 结束或放弃。
func (s *Server) hostHasJob(hostID int64) error {
	s.wsJobs.mu.Lock()
	defer s.wsJobs.mu.Unlock()
	for _, j := range s.wsJobs.jobs {
		if j.done() {
			continue
		}
		if (j.spec.Placement == placementHost && j.spec.HostID == hostID) || (j.spec.Placement == placementVM && j.spec.NodeID == hostID) {
			return &wsCreateError{status: http.StatusConflict, code: "host_has_workspace_job", msg: "这台主机上有一个还没结束的工作空间建立任务：先等它完成，或在工作空间页放弃它。"}
		}
	}
	return nil
}

// checkVMPlacement 问一次节点上的 vmd：必需项、Firecracker、镜像与内存容量（进行中的建立任务占着的份额一并算上）。
func (s *Server) checkVMPlacement(ctx context.Context, spec wsJobSpec) error {
	node, err := s.st.GetAgentHost(ctx, spec.NodeID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return &wsCreateError{status: http.StatusNotFound, code: "host_not_found", msg: "Firecracker 节点不存在"}
		}
		return err
	}
	if !node.IsVMNode() {
		return &wsCreateError{status: http.StatusConflict, code: "host_kind_not_allowed", msg: "所选主机不是 Firecracker 节点。"}
	}
	if s.devHosts == nil {
		return &wsCreateError{status: http.StatusServiceUnavailable, code: "dev_hosts_unavailable", msg: "本进程未接入守护进程管理器"}
	}
	report, err := s.devHosts.VMNodeReport(ctx, node.ID, spec.GateBaseURL)
	if err != nil {
		return err
	}
	if !report.Ready {
		return &wsCreateError{status: http.StatusConflict, code: vmd.CodeNodeNotReady, msg: "节点检查的必需项没有全部满足，请先在节点页处理。"}
	}
	for _, c := range report.Checks {
		if c.ID == vmd.CheckGateReachable && !c.OK {
			return &wsCreateError{status: http.StatusConflict, code: vmd.CodeNodeNotReady, msg: "节点访问不到所选的设备地址 " + spec.GateBaseURL + "：VM 装 gate、调模型都走它，请换一个节点访问得到的地址。"}
		}
	}
	if report.Firecracker.Current == "" {
		return &wsCreateError{status: http.StatusConflict, code: vmd.CodeFirecrackerMissing, msg: "节点上还没有装 Firecracker，请先在节点页安装。"}
	}
	hasImage := false
	for _, im := range report.Images {
		if im.Complete {
			hasImage = true
		}
	}
	if !hasImage {
		return &wsCreateError{status: http.StatusConflict, code: vmd.CodeImageMissing, msg: "节点上还没有可用的 VM 镜像，请先在节点页安装。"}
	}
	// 还没在节点上建出来的 VM（建 VM 那一步排队中或进行中）vmd 还没算进已分配，这里先替它们占着；已经建出来的
	// （含启动超时的）vmd 自己算，失败了没建出来的不占。
	pending := int64(0)
	s.wsJobs.mu.Lock()
	for _, j := range s.wsJobs.jobs {
		if j.done() || j.spec.Placement != placementVM || j.spec.NodeID != node.ID || j.vmIP != "" {
			continue
		}
		if st := j.step(stepVM); st != nil && (st.Status == wsStepPending || st.Status == wsStepRunning) {
			pending += int64(j.spec.MemoryMiB)
		}
	}
	s.wsJobs.mu.Unlock()
	if report.Capacity.AvailableMemoryMiB-pending < int64(spec.MemoryMiB) {
		return &wsCreateError{status: http.StatusConflict, code: vmd.CodeCapacity, msg: fmt.Sprintf(
			"节点内存放不下：可分配 %d MiB（已扣除节点预留与其他 VM），这台 VM 要 %d MiB。内存不超卖，请调小规格或换一台节点。",
			max(report.Capacity.AvailableMemoryMiB-pending, 0), spec.MemoryMiB)}
	}
	return nil
}

// ---- 端点 ----

// createWorkspaceJob 建任务并起执行循环，答 202 与快照。
func (s *Server) createWorkspaceJob(w http.ResponseWriter, r *http.Request, req workspaceRequest) {
	if !s.requireDevHosts(w) || !s.requireAgentHosts(w) {
		return
	}
	spec, err := s.buildJobSpec(r.Context(), req, remoteIP(r))
	if err != nil {
		s.writeWSJobError(w, r, err)
		return
	}
	now := time.Now()
	j := &wsJob{ID: store.NewULID(now), spec: spec, steps: planSteps(spec), status: wsJobRunning, notify: make(chan struct{}), createdAt: now}
	if spec.Placement == placementHost {
		j.hostID = spec.HostID
	}
	s.wsJobs.mu.Lock()
	if s.wsJobs.jobs == nil {
		s.wsJobs.jobs = map[string]*wsJob{}
	}
	// 并发的两次请求抢同一台主机：在锁里再判一次。
	if spec.Placement == placementHost {
		for _, other := range s.wsJobs.jobs {
			if !other.done() && other.spec.Placement == placementHost && other.spec.HostID == spec.HostID {
				s.wsJobs.mu.Unlock()
				writeError(w, http.StatusConflict, "host_has_workspace", "这台主机上正有一个工作空间在建立中。")
				return
			}
		}
	}
	s.wsJobs.jobs[j.ID] = j
	s.startJobLocked(j)
	snap := j.snapshotLocked()
	s.wsJobs.mu.Unlock()
	writeJSON(w, http.StatusAccepted, wsJobOneJSON{Job: s.decorateJob(r.Context(), snap)})
}

// startJobLocked 起执行循环（调用方持锁）。
func (s *Server) startJobLocked(j *wsJob) {
	if j.running {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	j.cancel = cancel
	j.running = true
	j.status = wsJobRunning
	j.errMsg, j.errCode = "", ""
	j.bumpLocked()
	go s.runWSJob(ctx, j)
}

// errWSWaiting 表示任务停在「等管理员确认」上（不是失败）。
var errWSWaiting = errors.New("waiting for confirmation")

// runWSJob 依次执行还没成功的步骤。退出时在同一段临界区里定下最终状态并清掉 running：continue / retry 要么看到
// 执行循环还在（不重起），要么看到它已停（可以重起），不会落在两者之间。
func (s *Server) runWSJob(ctx context.Context, j *wsJob) {
	stopLocked := func() {
		j.running = false
		j.cancel = nil
		j.bumpLocked()
		s.wsJobs.mu.Unlock()
	}
	for {
		s.wsJobs.mu.Lock()
		if j.status == wsJobAborting || ctx.Err() != nil {
			stopLocked()
			return
		}
		var next *wsJobStepState
		for _, st := range j.steps {
			if st.Status != wsStepSucceeded {
				next = st
				break
			}
		}
		if next == nil {
			j.status = wsJobSucceeded
			j.finishedAt = time.Now()
			stopLocked()
			return
		}
		next.Status = wsStepRunning
		next.Error, next.ErrorCode = "", ""
		next.StartedAt, next.FinishedAt = fmtRFC3339(time.Now()), ""
		j.status = wsJobRunning
		j.bumpLocked()
		name := next.Name
		s.wsJobs.mu.Unlock()

		err := s.runWSStep(ctx, j, name)

		s.wsJobs.mu.Lock()
		// 放弃优先：放弃已经开始时，这一步的结果（等确认、失败乃至成功）都不再推进任务。
		if j.status == wsJobAborting || ctx.Err() != nil {
			if err != nil {
				next.Status = wsStepFailed
				next.Error = "已中止"
			} else {
				next.Status = wsStepSucceeded
				next.FinishedAt = fmtRFC3339(time.Now())
			}
			stopLocked()
			return
		}
		switch {
		case errors.Is(err, errWSWaiting):
			next.Status = wsStepWaiting
			j.status = wsJobWaiting
			stopLocked()
			return
		case err != nil:
			code, msg := wsErrorCode(err)
			next.Status = wsStepFailed
			next.Error, next.ErrorCode = msg, code
			next.FinishedAt = fmtRFC3339(time.Now())
			j.status = wsJobFailed
			j.errMsg, j.errCode = msg, code
			stopLocked()
			s.log.Warn("工作空间建立任务的一步失败", "job", j.ID, "step", name, "code", code)
			return
		default:
			next.Status = wsStepSucceeded
			next.FinishedAt = fmtRFC3339(time.Now())
			j.bumpLocked()
			s.wsJobs.mu.Unlock()
		}
	}
}

// wsErrorCode 把一步的错误折成错误码与可读原因。
func wsErrorCode(err error) (code, msg string) {
	var (
		de *devhost.Error
		he *agenthost.Error
		ce *wsCreateError
		re *keyRevealError
	)
	switch {
	case errors.As(err, &de):
		return de.Code, de.Msg
	case errors.As(err, &he):
		return he.Code, he.Msg
	case errors.As(err, &ce):
		return ce.code, ce.msg
	case errors.As(err, &re):
		return re.code, re.msg
	}
	return "workspace_job_failed", err.Error()
}

// setWarning 标记一步完成但要管理员留意。
func (s *Server) setWarning(j *wsJob, name string) {
	s.wsJobs.mu.Lock()
	defer s.wsJobs.mu.Unlock()
	if st := j.step(name); st != nil && !st.Warning {
		st.Warning = true
		j.bumpLocked()
	}
}

// setDetail 更新一步的进度说明（执行循环之外的 goroutine 也会调，持锁写）。
func (s *Server) setDetail(j *wsJob, name, detail string) {
	s.wsJobs.mu.Lock()
	defer s.wsJobs.mu.Unlock()
	if st := j.step(name); st != nil && st.Detail != detail {
		st.Detail = detail
		j.bumpLocked()
	}
}

// runWSStep 执行一步。
func (s *Server) runWSStep(ctx context.Context, j *wsJob, name string) error {
	switch name {
	case stepBase:
		return s.wsStepBase(ctx, j)
	case stepVM:
		return s.wsStepVM(ctx, j)
	case stepProvision:
		return s.wsStepProvision(ctx, j)
	case stepDevd:
		s.wsJobs.mu.Lock()
		hostID := j.hostID
		s.wsJobs.mu.Unlock()
		_, err := s.devHosts.Install(ctx, devhost.InstallRequest{ID: hostID})
		return err
	case stepDeployKey:
		s.wsJobs.mu.Lock()
		hostID := j.hostID
		s.wsJobs.mu.Unlock()
		pub, err := s.devHosts.EnsureDeployKey(ctx, hostID)
		if err != nil {
			return err
		}
		s.wsJobs.mu.Lock()
		j.deployPub = strings.TrimSpace(pub)
		s.wsJobs.mu.Unlock()
		return nil
	case stepKey:
		return s.wsStepKey(ctx, j)
	case stepGate:
		return s.wsStepGate(ctx, j)
	case stepTools:
		return s.wsStepTools(ctx, j)
	case stepClone:
		return s.wsStepClone(ctx, j)
	case stepSetup:
		return s.wsStepSetup(ctx, j)
	case stepFinish:
		return s.wsStepFinish(ctx, j)
	}
	return fmt.Errorf("未知的步骤 %s", name)
}

// tmuxMissingNote 是直连主机上 tmux 没装上时这一步的说明后半句（这一步照样完成，标 warning）。
const tmuxMissingNote = "工作空间的终端会退化成不持久的登录 shell（关掉页面会话即结束）；在主机上装好 tmux 即可恢复持久会话。"

// wsStepBase 让直连的工作节点具备开工作空间的基础环境（主机管理没有工具配置，由建立任务替管理员装）：
//   - devd：没装或与本固件内嵌的版本不同时（重新）安装；装着却不就绪先检查一次，仍不就绪才重装；
//   - git：建工作空间的脚本与 clone 都要它，没有就用主机上的包管理器装；没有认得的包管理器即失败，请管理员手工装好；
//   - tmux：工作空间终端持久会话的前提，没有就试着装；装不上（没有包管理器、没有 root、安装失败）不挡建立，只标 warning。
//
// 已就绪的项跳过，重试时照样只补缺的。devd 或 git 要装而 SSH 用户没有 root 也没有免密 sudo 时，先说清楚、不去连主机
// 装（口令不经建立任务）。
func (s *Server) wsStepBase(ctx context.Context, j *wsJob) error {
	s.wsJobs.mu.Lock()
	hostID := j.hostID
	s.wsJobs.mu.Unlock()
	s.setDetail(j, stepBase, "正在检查主机基础环境")
	host, err := s.st.GetAgentHost(ctx, hostID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return &wsCreateError{status: http.StatusConflict, code: "host_not_found", msg: "建立过程中这台主机被解除纳管了：请放弃这个任务。"}
		}
		return err
	}
	tools, err := s.devHosts.Tools(ctx, hostID)
	if err != nil {
		return err
	}
	needDevd, needGit := s.devdNeedsInstall(host), !tools.Git.Installed
	if !needDevd && host.Devd.Status != store.DevdStatusReady {
		// 装着、版本也对：多半只是上次没连上，先检查一次，仍不就绪才重装。
		s.setDetail(j, stepBase, "正在检查 devd")
		checked, err := s.devHosts.Check(ctx, hostID)
		if err != nil && ctx.Err() != nil {
			return err
		}
		needDevd = err != nil || checked == nil || checked.Devd.Status != store.DevdStatusReady
	}
	if needGit && tools.PackageManager == "" {
		return &wsCreateError{status: http.StatusConflict, code: devhost.CodeToolMissing, msg: "主机上没有 git，也没有认得的包管理器（apt-get / dnf / yum / apk / pacman / zypper）可以自动安装：建工作空间与 clone 仓库都要用 git，请先在主机上手工装好 git，再重试这一步。"}
	}
	var missing []string
	if needDevd {
		missing = append(missing, "devd")
	}
	if needGit {
		missing = append(missing, "git")
	}
	root := hostHasRoot(host)
	if len(missing) > 0 && !root {
		return baseNeedsRoot(host, missing, true)
	}
	var installed []string
	if needDevd {
		s.setDetail(j, stepBase, "正在安装 devd")
		if _, err := s.devHosts.Install(ctx, devhost.InstallRequest{ID: hostID}); err != nil {
			return err
		}
		installed = append(installed, "devd")
	}
	if needGit {
		s.setDetail(j, stepBase, "正在安装 git")
		if _, err := s.devHosts.InstallPackage(ctx, devhost.PackageInstallRequest{ID: hostID, Name: "git"}); err != nil {
			return err
		}
		installed = append(installed, "git")
	}
	tmuxNote := ""
	if !tools.Tmux.Installed {
		switch {
		case tools.PackageManager == "":
			tmuxNote = fmt.Sprintf("主机上没有 tmux，也没有认得的包管理器可以自动安装：%s", tmuxMissingNote)
		case !root:
			tmuxNote = fmt.Sprintf("主机上没有 tmux，而 %s 没有 root 或免密 sudo、不能自动安装：%s", host.Username, tmuxMissingNote)
		default:
			s.setDetail(j, stepBase, "正在安装 tmux")
			if _, err := s.devHosts.InstallPackage(ctx, devhost.PackageInstallRequest{ID: hostID, Name: "tmux"}); err != nil {
				if ctx.Err() != nil {
					return err
				}
				_, msg := wsErrorCode(err)
				tmuxNote = fmt.Sprintf("tmux 没有装上（%s）：%s", msg, tmuxMissingNote)
			} else {
				installed = append(installed, "tmux")
			}
		}
	}
	switch {
	case tmuxNote != "":
		s.setDetail(j, stepBase, tmuxNote)
		s.setWarning(j, stepBase)
	case len(installed) > 0:
		s.setDetail(j, stepBase, "已安装 "+strings.Join(installed, "、"))
	default:
		s.setDetail(j, stepBase, "主机基础环境已就绪")
	}
	return nil
}

// wsStepVM 在节点上建 VM 并等它起来。重试时先问 vmd：VM 已在就沿用（主机公钥是上一次交出去的那把），不在才
// 生成新的主机密钥重建。
func (s *Server) wsStepVM(ctx context.Context, j *wsJob) error {
	release, err := s.acquireNode(ctx, j.spec.NodeID, 0)
	if err != nil {
		return err
	}
	defer release()
	s.wsJobs.mu.Lock()
	vmID, pub := j.vmID, j.hostKeyPub
	s.wsJobs.mu.Unlock()
	if vmID == "" {
		vmID = newVMID()
		if _, err := s.st.CreateVMInstance(ctx, store.NewVMInstance{ID: vmID, NodeID: j.spec.NodeID, WorkspaceID: j.ID, Name: vmHostname(j.spec.Name),
			VCPUs: j.spec.VCPUs, MemoryMiB: j.spec.MemoryMiB, DiskGiB: j.spec.DiskGiB, Autostart: j.spec.Autostart}); err != nil {
			return err
		}
		s.wsJobs.mu.Lock()
		j.vmID = vmID
		s.wsJobs.mu.Unlock()
	}
	var vm *vmd.VM
	if pub != "" {
		existing, err := s.devHosts.GetVM(ctx, j.spec.NodeID, vmID)
		switch {
		case err == nil:
			vm = existing
		case devhostCode(err) != vmd.CodeNotFound:
			return err
		}
	}
	if vm == nil {
		cert, err := s.hosts.CurrentCertificate(ctx)
		if err != nil {
			return err
		}
		if cert == nil {
			return &agenthost.Error{Code: agenthost.CodeCertificateMissing, Msg: "设备还没有访问证书：请先在主机管理页生成证书。"}
		}
		priv, newPub, err := agenthost.NewHostKey()
		if err != nil {
			return err
		}
		s.wsJobs.mu.Lock()
		j.hostKeyPub = newPub
		s.wsJobs.mu.Unlock()
		s.setDetail(j, stepVM, "正在建盘并启动 VM")
		created, err := s.devHosts.CreateVM(ctx, j.spec.NodeID, vmd.CreateVMRequest{
			ID: vmID, Hostname: vmHostname(j.spec.Name), VCPUs: j.spec.VCPUs, MemoryMiB: j.spec.MemoryMiB, DiskGiB: j.spec.DiskGiB,
			HostKeyPrivate: priv, HostKeyPublic: newPub, AuthorizedKey: cert.PublicKey, Autostart: j.spec.Autostart,
		})
		priv = ""
		// vm_exists 在这里只可能是 id 撞上了别人的 VM（重试走上面的 GetVM）：不认领，按失败回。
		if err != nil {
			// 启动超时时 VM 已经建出来了（vmd 连同错误一起回了它）：记下地址与读数，重试与放弃都用得上。
			if created != nil && devhostCode(err) == vmd.CodeBootTimeout {
				s.observeVM(ctx, created)
				s.wsJobs.mu.Lock()
				j.vmIP = created.IP
				s.wsJobs.mu.Unlock()
			}
			s.observeVMError(ctx, vmID, err)
			return err
		}
		vm = created
		node, _ := s.st.GetAgentHost(ctx, j.spec.NodeID)
		nodeName := ""
		if node != nil {
			nodeName = node.Name
		}
		s.audit(ctx, store.AuditEvent{Event: EventVMCreate, Entity: vmEntity(vmID), RemoteIP: j.spec.RemoteIP,
			Detail: fmt.Sprintf("在节点 %s（%d）上建 VM %s：%d vCPU、%d MiB 内存、%d GiB 数据盘", nodeName, j.spec.NodeID, vmID, j.spec.VCPUs, j.spec.MemoryMiB, j.spec.DiskGiB)})
	}
	// 重试时 VM 在但没在跑（上一次启动超时后停住、节点重启过……）：先拉起来，预置纳管才连得上。
	if vm.State == vmd.VMStopped || vm.State == vmd.VMFailed {
		s.setDetail(j, stepVM, "正在启动 VM")
		started, err := s.devHosts.VMAction(ctx, j.spec.NodeID, vmID, "start")
		if err != nil {
			s.observeVMError(ctx, vmID, err)
			return err
		}
		if started != nil {
			vm = started
		}
	}
	s.observeVM(ctx, vm)
	if vm.IP == "" {
		return &devhost.Error{Code: vmd.CodeSystem, Msg: "vmd 没有报出 VM 的私网地址"}
	}
	s.wsJobs.mu.Lock()
	j.vmIP = vm.IP
	s.wsJobs.mu.Unlock()
	s.setDetail(j, stepVM, "VM 已启动："+vm.IP)
	return nil
}

// observeVM 把 vmd 的一份读数写回 vm_instances。
func (s *Server) observeVM(ctx context.Context, vm *vmd.VM) *store.VMInstance {
	if vm == nil {
		return nil
	}
	state := vm.State
	if !store.ValidVMState(state) {
		state = store.VMStateUnknown
	}
	row, err := s.st.ObserveVMInstance(context.WithoutCancel(ctx), store.VMObservation{ID: vm.ID, IP: vm.IP, MAC: vm.MAC,
		ImageVersion: vm.ImageVersion, FirecrackerVersion: vm.FirecrackerVersion, State: state, LastError: vm.LastError,
		VCPUs: vm.VCPUs, MemoryMiB: vm.MemoryMiB, DiskGiB: vm.DiskGiB})
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.Warn("写回 VM 读数失败", "vm", vm.ID, "error", err.Error())
	}
	return row
}

// observeVMError 把一次失败记进 vm_instances 的 last_error（状态保持）。
func (s *Server) observeVMError(ctx context.Context, vmID string, cause error) {
	row, err := s.st.GetVMInstance(context.WithoutCancel(ctx), vmID)
	if err != nil {
		return
	}
	_, code := wsErrorCode(cause)
	_, _ = s.st.ObserveVMInstance(context.WithoutCancel(ctx), store.VMObservation{ID: vmID, State: row.State, LastError: code})
}

func devhostCode(err error) string {
	var de *devhost.Error
	if errors.As(err, &de) {
		return de.Code
	}
	return ""
}

// wsStepProvision 把 VM 登记成一行工作节点（经节点中转、主机公钥事先钉死）。
func (s *Server) wsStepProvision(ctx context.Context, j *wsJob) error {
	s.wsJobs.mu.Lock()
	ip, pub, vmID := j.vmIP, j.hostKeyPub, j.vmID
	s.wsJobs.mu.Unlock()
	host, err := s.hosts.Provision(ctx, agenthost.ProvisionRequest{
		NodeID: j.spec.NodeID, Name: j.spec.Name, Address: ip, Port: vmd.GuestSSHPort, Username: wsGuestUser, HostKey: pub,
	})
	if err != nil {
		// Provision 先建行再连接：连接失败时行已经在了。记下它，放弃时一并删掉，否则它会一直挡着节点解除纳管、
		// 也挡着下一台拿到同一个私网 IP 的 VM。
		if row := s.vmHostRow(ctx, j.spec.NodeID, ip); row != nil {
			s.wsJobs.mu.Lock()
			j.hostID = row.ID
			s.wsJobs.mu.Unlock()
		}
		return err
	}
	if err := s.st.SetVMInstanceHost(ctx, vmID, host.ID); err != nil {
		return err
	}
	s.wsJobs.mu.Lock()
	j.hostID = host.ID
	s.wsJobs.mu.Unlock()
	return nil
}

// vmHostRow 找节点下地址为 ip 的 VM 主机行（用户固定 dev、端口 22）；没有返回 nil。
func (s *Server) vmHostRow(ctx context.Context, nodeID int64, ip string) *store.AgentHost {
	if ip == "" {
		return nil
	}
	hosts, err := s.st.ListAgentHosts(ctx)
	if err != nil {
		return nil
	}
	for i := range hosts {
		h := &hosts[i]
		if h.ViaHostID == nodeID && h.Address == ip && h.Username == wsGuestUser && h.Port == vmd.GuestSSHPort {
			return h
		}
	}
	return nil
}

// wsStepKey 建专属 Key 并打开所选订阅。重试时 Key 已建就只补订阅。
func (s *Server) wsStepKey(ctx context.Context, j *wsJob) error {
	s.wsJobs.mu.Lock()
	keyID := j.keyID
	s.wsJobs.mu.Unlock()
	if keyID == 0 {
		label := "工作空间 " + j.spec.Name
		k, _, err := s.issueKey(ctx, label, j.spec.RemoteIP)
		if err != nil {
			return err
		}
		s.wsJobs.mu.Lock()
		j.keyID, j.keyLabel = k.ID, k.Label
		vmID := j.vmID
		s.wsJobs.mu.Unlock()
		keyID = k.ID
		if vmID != "" {
			// 记进 VM 行：设备重启后这个任务只剩 VM 行，放弃时靠它找到要归档的 Key。
			if err := s.st.SetVMInstanceKey(ctx, vmID, keyID); err != nil {
				return err
			}
		}
	}
	cfg := j.spec.Subscriptions
	cfg.KeyID = keyID
	next, changed, err := s.st.ReplaceDevToolConfig(ctx, cfg)
	if err != nil {
		if errors.Is(err, store.ErrDevToolAccountInvalid) {
			return &wsCreateError{status: http.StatusBadRequest, code: "agent_account_invalid", msg: "所选订阅账号不存在，或不是该工具的订阅"}
		}
		return err
	}
	if changed {
		s.audit(ctx, store.AuditEvent{Event: EventKeyDevToolsUpdate, Entity: entityKey(keyID), RemoteIP: j.spec.RemoteIP, Detail: devToolsAuditDetail(next)})
	}
	return nil
}

// wsStepGate 让主机上的 gate 用上设备地址与 Key：没装就经这台主机的动作队列安装（与工作空间工具配置页同一条队列，一台主机
// 一次一个 gate 动作），装着就 gate bootstrap 重新设置，版本与固件内嵌的不同再 gate update。VM 恒用专属 Key；直连主机用新建的专属 Key 或所选的现有 Key，
// 都没有（API 的 none）时沿用主机上已保存的。
func (s *Server) wsStepGate(ctx context.Context, j *wsJob) error {
	s.wsJobs.mu.Lock()
	hostID, keyID := j.hostID, j.keyID
	s.wsJobs.mu.Unlock()
	if keyID == 0 {
		keyID = j.spec.KeyID
	}
	// 主机上已有一个 gate 动作在排队或执行（工具配置页发起的）：入队会被当成同一个而跳过，它装进去的是别的地址与
	// Key。不去抢，说清楚让管理员等它结束再重试这一步。
	for _, dj := range s.devHosts.DevToolJobs(hostID).Jobs {
		if !dj.Done() && dj.Tool == devhost.GateJobTool {
			return &wsCreateError{status: http.StatusConflict, code: "gate_busy", msg: "这台主机上正有一个 gate 动作在排队或执行（工具配置页发起的）：等它结束后重试这一步。"}
		}
	}
	tools, err := s.devHosts.Tools(ctx, hostID)
	if err != nil {
		return err
	}
	plaintext, label := "", ""
	if keyID != 0 {
		k, p, err := s.revealKeyPlaintext(ctx, keyID, hostID, "配置工作空间 "+j.spec.Name+" 的 gate", j.spec.RemoteIP)
		if err != nil {
			return err
		}
		plaintext, label = p, k.Label
	}
	if tools.Gate.Installed {
		if plaintext != "" || tools.Gate.BaseURL != j.spec.GateBaseURL || !tools.Gate.Configured {
			s.setDetail(j, stepGate, "正在设置 gate")
			if _, err := s.devHosts.ConfigureGate(ctx, devhost.GateConfigRequest{ID: hostID, BaseURL: j.spec.GateBaseURL, Key: plaintext}); err != nil {
				return err
			}
		}
		// 同「准备主机」对 devd：主机上的 gate 与本固件内嵌的版本不同就 gate update 一次（从刚设置的地址取；已是
		// 最新也算成功），之后装开发工具按与设备同版的 gate 的规则来。
		if embedded := gatehelper.Version(); embedded != "" && tools.Gate.Version != embedded {
			s.setDetail(j, stepGate, "正在升级 gate")
			if _, err := s.devHosts.UpdateGate(ctx, hostID); err != nil {
				return err
			}
		}
		return nil
	}
	if plaintext == "" && !tools.Gate.Configured {
		return &wsCreateError{status: http.StatusConflict, code: "tool_missing", msg: "主机上没有 gate，而这个工作空间没有指定 Key：请放弃这个任务，重新建立时选一把 API 密钥或新建专属 Key；或先不选开发工具，建好后到工作空间的「工具配置」页安装 gate。"}
	}
	s.setDetail(j, stepGate, "正在安装 gate")
	st, err := s.devHosts.EnqueueGateInstall(ctx, hostID, devhost.GateInstallSpec{BaseURL: j.spec.GateBaseURL, Key: plaintext, KeyLabel: label, RemoteIP: j.spec.RemoteIP})
	plaintext = ""
	if err != nil {
		return err
	}
	var jobID int64
	for _, dj := range st.Jobs {
		if !dj.Done() && dj.Tool == devhost.GateJobTool && dj.Action == devhost.DevToolInstall {
			jobID = dj.ID
		}
	}
	return s.waitDevToolJobs(ctx, j, stepGate, hostID, []int64{jobID})
}

// wsStepTools 把所选开发工具的安装排进主机的动作队列并等它们跑完。
func (s *Server) wsStepTools(ctx context.Context, j *wsJob) error {
	s.wsJobs.mu.Lock()
	hostID := j.hostID
	s.wsJobs.mu.Unlock()
	specs := make([]devhost.DevToolSpec, 0, len(j.spec.Tools))
	for _, tool := range j.spec.Tools {
		specs = append(specs, devhost.DevToolSpec{Tool: tool, Action: devhost.DevToolInstall, RemoteIP: j.spec.RemoteIP})
	}
	st, err := s.devHosts.EnqueueDevTools(ctx, hostID, specs)
	if err != nil {
		return err
	}
	var ids []int64
	for _, dj := range st.Jobs {
		if !dj.Done() && dj.Action == devhost.DevToolInstall && slices.Contains(j.spec.Tools, dj.Tool) {
			ids = append(ids, dj.ID)
		}
	}
	return s.waitDevToolJobs(ctx, j, stepTools, hostID, ids)
}

// waitDevToolJobs 陪等主机队列里的这几条动作跑完：任一失败即这一步失败（带那条记录的原因）。
func (s *Server) waitDevToolJobs(ctx context.Context, j *wsJob, step string, hostID int64, ids []int64) error {
	if len(ids) == 0 || (len(ids) == 1 && ids[0] == 0) {
		return nil
	}
	rev := int64(-1)
	for {
		st, err := s.devHosts.WaitDevToolJobs(ctx, hostID, rev)
		if err != nil {
			return err
		}
		rev = st.Revision
		done, total := 0, 0
		var failed []devhost.DevToolJob
		var line string
		for _, dj := range st.Jobs {
			if !slices.Contains(ids, dj.ID) {
				continue
			}
			total++
			if dj.Done() {
				done++
				if dj.Status != devhost.DevToolJobSucceeded {
					failed = append(failed, dj)
				}
			} else if dj.Line != "" {
				line = dj.Tool + "：" + dj.Line
			}
		}
		if total == 0 {
			// 记录已被收走（历史满了）：按跑完算，之后的 clone / 页面复探会说明真实状态。
			return nil
		}
		detail := fmt.Sprintf("%d / %d", done, total)
		if line != "" {
			detail += " · " + line
		}
		s.setDetail(j, step, detail)
		if done == total {
			if len(failed) > 0 {
				f := failed[0]
				msg := f.Error
				if msg == "" {
					msg = "已取消"
				}
				code := f.ErrorCode
				if code == "" {
					code = "host_command_failed"
				}
				return &devhost.Error{Code: code, Msg: f.Tool + "：" + msg}
			}
			return nil
		}
	}
}

// wsStepClone 把主仓库 clone 到 ~/workspace（没有仓库就是空目录）。deploy key 形态先等管理员确认已把公钥加进仓库。
func (s *Server) wsStepClone(ctx context.Context, j *wsJob) error {
	s.wsJobs.mu.Lock()
	hostID, confirmed := j.hostID, j.confirmed
	s.wsJobs.mu.Unlock()
	if j.spec.GitAuth == store.GitAuthDeployKey && !confirmed {
		return errWSWaiting
	}
	req := devhost.WorkspaceRequest{HostID: hostID, Name: j.spec.Name, RepoURL: j.spec.RepoURL, Branch: j.spec.Branch,
		Layout: store.WorkspaceLayoutHost, GitAuth: j.spec.GitAuth}
	if j.spec.CredentialID != "" {
		secret, err := s.st.GetCredentialSecret(ctx, j.spec.CredentialID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return &wsCreateError{status: http.StatusNotFound, code: "credential_not_found", msg: "所选 git 凭证已被删除"}
			}
			return err
		}
		req.Credential = &secret
	}
	if j.spec.RepoURL != "" {
		s.setDetail(j, stepClone, "正在 clone "+j.spec.RepoURL)
	}
	res, err := s.devHosts.CreateWorkspace(ctx, req)
	req.Credential = nil
	if err != nil {
		return err
	}
	s.wsJobs.mu.Lock()
	j.path = res.Path
	s.wsJobs.mu.Unlock()
	return nil
}

// wsStepSetup 在 VM 里补跑一次仓库的 .llmgate/setup.sh。脚本是仓库的事：它失败或还在跑都不挡建立（这一步照样算
// 完成，标 warning、说明里带日志尾段）；管理员修好脚本后在 VM 里删掉系统盘上的标记 /var/lib/llmgate-vm/setup.done
// 再 sudo systemctl start llmgate-vm-setup.service 重跑。
func (s *Server) wsStepSetup(ctx context.Context, j *wsJob) error {
	s.wsJobs.mu.Lock()
	hostID := j.hostID
	s.wsJobs.mu.Unlock()
	s.setDetail(j, stepSetup, "正在运行仓库的 .llmgate/setup.sh")
	res, err := s.devHosts.RunVMSetup(ctx, hostID)
	if err != nil {
		return err
	}
	switch res.Status {
	case devhost.VMSetupAbsent:
		s.setDetail(j, stepSetup, "仓库里没有 .llmgate/setup.sh，跳过")
	case devhost.VMSetupOK:
		s.setDetail(j, stepSetup, ".llmgate/setup.sh 已运行")
	case devhost.VMSetupRunning:
		s.setDetail(j, stepSetup, ".llmgate/setup.sh 还在 VM 里运行，完成后结果记在 VM 的 /var/log/llmgate-vm/setup.log")
		s.setWarning(j, stepSetup)
	default:
		detail := ".llmgate/setup.sh 运行失败（日志在 VM 的 /var/log/llmgate-vm/setup.log）"
		if res.LogTail != "" {
			detail += "：" + lastLines(res.LogTail, 3)
		}
		s.setDetail(j, stepSetup, detail)
		s.setWarning(j, stepSetup)
	}
	return nil
}

// lastLines 取末尾 n 行（给步骤说明用）。
func lastLines(text string, n int) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " / ")
}

// wsStepFinish 写工作空间行（id 就是任务 id）。
func (s *Server) wsStepFinish(ctx context.Context, j *wsJob) error {
	s.wsJobs.mu.Lock()
	hostID, path, keyID, deployPub := j.hostID, j.path, j.keyID, j.deployPub
	s.wsJobs.mu.Unlock()
	if _, err := s.st.GetAgentHost(ctx, hostID); errors.Is(err, store.ErrNotFound) {
		return &wsCreateError{status: http.StatusConflict, code: "host_not_found", msg: "建立过程中这台主机被解除纳管了：请放弃这个任务。"}
	}
	ws, err := s.st.CreateWorkspace(ctx, store.NewWorkspace{
		ID: j.ID, Kind: j.spec.Kind, HostID: hostID, Name: j.spec.Name, Path: path, RepoURL: j.spec.RepoURL, Branch: j.spec.Branch,
		CredentialID: j.spec.CredentialID, Template: j.spec.Template, Layout: store.WorkspaceLayoutHost, GitAuth: j.spec.GitAuth,
		GitDeployPub: deployPub, KeyID: keyID,
	})
	if err != nil {
		if errors.Is(err, store.ErrHostHasWorkspace) {
			return &wsCreateError{status: http.StatusConflict, code: "host_has_workspace", msg: "这台主机上已经有工作空间了。"}
		}
		return err
	}
	if ws.IsStudio() && s.studio != nil {
		if err := s.studio.EnsureBrief(ctx, ws); err != nil {
			s.log.Warn("未能在主机上预置项目说明", "workspace_id", ws.ID, "error", err.Error())
		}
	}
	host, _ := s.st.GetAgentHost(ctx, hostID)
	where := fmt.Sprintf("主机 %d", hostID)
	if host != nil {
		where = fmt.Sprintf("%s@%s:%d", host.Username, host.Address, host.Port)
		if host.IsVM() {
			s.wsJobs.mu.Lock()
			vmID := j.vmID
			s.wsJobs.mu.Unlock()
			where = fmt.Sprintf("VM %s（节点 %d）", vmID, host.ViaHostID)
		}
	}
	detail := fmt.Sprintf("在 %s 创建工作空间 %s（%s，%s）", where, ws.Name, ws.Kind, ws.Path)
	if ws.RepoURL != "" {
		detail += "，克隆 " + ws.RepoURL
		if ws.Branch != "" {
			detail += " 分支 " + ws.Branch
		}
		detail += "，git 凭据 " + ws.GitAuth
	}
	if keyID != 0 {
		detail += fmt.Sprintf("，专属 Key %d", keyID)
	}
	s.audit(ctx, store.AuditEvent{Event: EventWorkspaceCreate, Entity: workspaceEntity(ws.ID), Detail: detail, RemoteIP: j.spec.RemoteIP})
	return nil
}

// jobFor 按工作空间 id 取任务：内存里的，或进程重启后从孤立的 VM 行拼出来的。
func (s *Server) jobFor(ctx context.Context, id string) (*wsJob, bool) {
	s.purgeJobs()
	s.wsJobs.mu.Lock()
	j, ok := s.wsJobs.jobs[id]
	s.wsJobs.mu.Unlock()
	if ok {
		return j, true
	}
	vm, err := s.st.GetVMInstanceByWorkspace(ctx, id)
	if err != nil || vm.WorkspaceID == "" {
		return nil, false
	}
	if _, err := s.st.GetWorkspace(ctx, id); err == nil {
		return nil, false
	}
	return s.adoptOrphan(ctx, *vm), true
}

// adoptOrphan 把一台没有工作空间行、也没有任务的 VM 登记成「已中断」的任务（只能放弃）。
func (s *Server) adoptOrphan(ctx context.Context, vm store.VMInstance) *wsJob {
	// 预置纳管建了行却没连上（行没记进 VM 行）：按节点与地址找出来，放弃时一并删掉。
	hostID := vm.HostID
	if hostID == 0 {
		if row := s.vmHostRow(ctx, vm.NodeID, vm.IP); row != nil {
			hostID = row.ID
		}
	}
	s.wsJobs.mu.Lock()
	defer s.wsJobs.mu.Unlock()
	if j, ok := s.wsJobs.jobs[vm.WorkspaceID]; ok {
		return j
	}
	if s.wsJobs.jobs == nil {
		s.wsJobs.jobs = map[string]*wsJob{}
	}
	j := &wsJob{ID: vm.WorkspaceID, spec: wsJobSpec{Kind: store.WorkspaceKindDev, Name: vm.Name, Placement: placementVM, NodeID: vm.NodeID,
		VCPUs: vm.VCPUs, MemoryMiB: vm.MemoryMiB, DiskGiB: vm.DiskGiB, GitAuth: store.GitAuthHost},
		steps:  []*wsJobStepState{{Name: stepVM, Status: wsStepFailed, Error: "设备重启，建立任务已中断：只能放弃并销毁这台 VM，再重新建立。", ErrorCode: "workspace_job_interrupted"}},
		status: wsJobFailed, errMsg: "设备重启，建立任务已中断", errCode: "workspace_job_interrupted", notify: make(chan struct{}),
		interrupted: true, vmID: vm.ID, vmIP: vm.IP, hostID: hostID, keyID: vm.KeyID, createdAt: vm.CreatedAt}
	s.wsJobs.jobs[j.ID] = j
	return j
}

// purgeJobs 收走结束超过 wsJobKeep 的任务。
func (s *Server) purgeJobs() {
	s.wsJobs.mu.Lock()
	defer s.wsJobs.mu.Unlock()
	for id, j := range s.wsJobs.jobs {
		if j.done() && !j.finishedAt.IsZero() && time.Since(j.finishedAt) > wsJobKeep {
			delete(s.wsJobs.jobs, id)
		}
	}
}

// pendingJobs 列出还没结束的任务（含失败待处理的、孤立 VM 拼出来的），给清单页。
func (s *Server) pendingJobs(ctx context.Context) []wsJobJSON {
	s.purgeJobs()
	if vms, err := s.st.ListVMInstances(ctx, 0); err == nil {
		for _, vm := range vms {
			if vm.WorkspaceID == "" {
				continue
			}
			if _, err := s.st.GetWorkspace(ctx, vm.WorkspaceID); err == nil {
				continue
			}
			s.adoptOrphan(ctx, vm)
		}
	}
	s.wsJobs.mu.Lock()
	var snaps []wsJobJSON
	for _, j := range s.wsJobs.jobs {
		if !j.done() {
			snaps = append(snaps, j.snapshotLocked())
		}
	}
	s.wsJobs.mu.Unlock()
	slices.SortFunc(snaps, func(a, b wsJobJSON) int { return strings.Compare(a.ID, b.ID) })
	out := make([]wsJobJSON, 0, len(snaps))
	for _, snap := range snaps {
		out = append(out, s.decorateJob(ctx, snap))
	}
	return out
}

// decorateJob 补主机与节点的展示名。
func (s *Server) decorateJob(ctx context.Context, snap wsJobJSON) wsJobJSON {
	if snap.HostID != 0 {
		if h, err := s.st.GetAgentHost(ctx, snap.HostID); err == nil {
			snap.HostName = h.Name
		}
	}
	if snap.NodeID != 0 {
		if h, err := s.st.GetAgentHost(ctx, snap.NodeID); err == nil {
			snap.NodeName = h.Name
		}
	}
	return snap
}

func (s *Server) handleWorkspaceJob(w http.ResponseWriter, r *http.Request) {
	j, ok := s.jobFor(r.Context(), r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "workspace_job_not_found", "没有这个建立任务（可能已完成并收走）")
		return
	}
	s.wsJobs.mu.Lock()
	snap := j.snapshotLocked()
	s.wsJobs.mu.Unlock()
	writeJSON(w, http.StatusOK, wsJobOneJSON{Job: s.decorateJob(r.Context(), snap)})
}

func (s *Server) handleWorkspaceJobWait(w http.ResponseWriter, r *http.Request) {
	j, ok := s.jobFor(r.Context(), r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "workspace_job_not_found", "没有这个建立任务（可能已完成并收走）")
		return
	}
	var since int64 = -1
	if v := r.URL.Query().Get("revision"); v != "" {
		fmt.Sscan(v, &since)
	}
	timer := time.NewTimer(wsJobWaitFor)
	defer timer.Stop()
	for {
		s.wsJobs.mu.Lock()
		if j.revision != since {
			snap := j.snapshotLocked()
			s.wsJobs.mu.Unlock()
			writeJSON(w, http.StatusOK, wsJobOneJSON{Job: s.decorateJob(r.Context(), snap)})
			return
		}
		ch := j.notify
		s.wsJobs.mu.Unlock()
		select {
		case <-ch:
		case <-timer.C:
			s.wsJobs.mu.Lock()
			snap := j.snapshotLocked()
			s.wsJobs.mu.Unlock()
			writeJSON(w, http.StatusOK, wsJobOneJSON{Job: s.decorateJob(r.Context(), snap)})
			return
		case <-r.Context().Done():
			return
		}
	}
}

// handleWorkspaceJobContinue：管理员确认 deploy key 已加进仓库，继续 clone。
func (s *Server) handleWorkspaceJobContinue(w http.ResponseWriter, r *http.Request) {
	j, ok := s.jobFor(r.Context(), r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "workspace_job_not_found", "没有这个建立任务")
		return
	}
	s.wsJobs.mu.Lock()
	if j.spec.GitAuth != store.GitAuthDeployKey || j.done() || j.status == wsJobAborting || j.abortRequested {
		s.wsJobs.mu.Unlock()
		writeError(w, http.StatusConflict, "workspace_job_state", "这个任务不在等 deploy key 确认")
		return
	}
	j.confirmed = true
	if st := j.step(stepClone); st != nil && st.Status == wsStepWaiting {
		st.Status = wsStepPending
		s.startJobLocked(j)
	} else {
		j.bumpLocked()
	}
	snap := j.snapshotLocked()
	s.wsJobs.mu.Unlock()
	writeJSON(w, http.StatusOK, wsJobOneJSON{Job: s.decorateJob(r.Context(), snap)})
}

// wsJobRetryRequest 是重试的可选入参：Tools 非 nil 时先把要装的开发工具改成这份清单（空清单 = 不装），再重来。
type wsJobRetryRequest struct {
	Tools *[]string `json:"tools"`
}

// handleWorkspaceJobRetry：从失败的那一步重来；带 tools 时先改选开发工具（装工具那一步与 clone 都还没成功时才能改，
// 已成功的步骤不重跑）。
func (s *Server) handleWorkspaceJobRetry(w http.ResponseWriter, r *http.Request) {
	var req wsJobRetryRequest
	if !decodeJSONOptional(w, r, &req) {
		return
	}
	var tools []string
	if req.Tools != nil {
		var err error
		if tools, err = normalizeWSTools(*req.Tools); err != nil {
			s.writeWSJobError(w, r, err)
			return
		}
	}
	j, ok := s.jobFor(r.Context(), r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "workspace_job_not_found", "没有这个建立任务")
		return
	}
	s.wsJobs.mu.Lock()
	if j.interrupted {
		s.wsJobs.mu.Unlock()
		writeError(w, http.StatusConflict, "workspace_job_interrupted", "设备重启后中断的任务不能重试：请放弃并重新建立。")
		return
	}
	if j.status != wsJobFailed || j.running || j.abortRequested {
		s.wsJobs.mu.Unlock()
		writeError(w, http.StatusConflict, "workspace_job_state", "只有失败（且没有放弃过）的任务能重试")
		return
	}
	if req.Tools != nil {
		for _, name := range []string{stepTools, stepClone} {
			if st := j.step(name); st != nil && st.Status == wsStepSucceeded {
				s.wsJobs.mu.Unlock()
				writeError(w, http.StatusConflict, "workspace_job_state", "开发工具已经装好或仓库已经克隆，不能再改选开发工具")
				return
			}
		}
		spec := j.spec
		spec.Tools = tools
		if spec.needsGate() && spec.GateBaseURL == "" {
			s.wsJobs.mu.Unlock()
			writeError(w, http.StatusBadRequest, "invalid_workspace", "这个任务建立时没有选主机访问本设备的地址，不能再加开发工具：请放弃后重新建立")
			return
		}
		// 只换 Tools 一个字段：执行循环此刻没在跑，别处在锁外只读其余字段。
		j.spec.Tools = tools
		j.steps = replanSteps(j.spec, j.steps)
	}
	for _, st := range j.steps {
		if st.Status == wsStepFailed {
			st.Status = wsStepPending
		}
	}
	s.startJobLocked(j)
	snap := j.snapshotLocked()
	s.wsJobs.mu.Unlock()
	writeJSON(w, http.StatusOK, wsJobOneJSON{Job: s.decorateJob(r.Context(), snap)})
}

// handleWorkspaceJobAbort：停下任务并收掉已建的东西（VM、VM 主机行、专属 Key）。直连主机上 clone 失败时脚本已收回
// 目录，其余不动主机（基础环境那一步装上的 devd / git / tmux 留着）。
func (s *Server) handleWorkspaceJobAbort(w http.ResponseWriter, r *http.Request) {
	j, ok := s.jobFor(r.Context(), r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "workspace_job_not_found", "没有这个建立任务")
		return
	}
	s.wsJobs.mu.Lock()
	if j.done() || j.status == wsJobAborting {
		s.wsJobs.mu.Unlock()
		writeError(w, http.StatusConflict, "workspace_job_state", "任务已结束或正在放弃")
		return
	}
	if st := j.step(stepFinish); st != nil && (st.Status == wsStepSucceeded || st.Status == wsStepRunning) {
		s.wsJobs.mu.Unlock()
		writeError(w, http.StatusConflict, "workspace_job_state", "工作空间正在写入或已经建好：请等它完成后直接删除工作空间")
		return
	}
	j.status = wsJobAborting
	j.abortRequested = true
	if j.cancel != nil {
		j.cancel()
	}
	j.bumpLocked()
	snap := j.snapshotLocked()
	s.wsJobs.mu.Unlock()
	ip := remoteIP(r)
	go s.abortJob(j, ip)
	writeJSON(w, http.StatusAccepted, wsJobOneJSON{Job: s.decorateJob(r.Context(), snap)})
}

// abortJob 等执行循环停下，再依次收掉 VM、主机行、VM 行与专属 Key。某一样收不掉就把任务标回失败并说明原因
// （管理员可再放弃一次，不能再重试）。
func (s *Server) abortJob(j *wsJob, ip string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	fail := func(err error) {
		code, msg := wsErrorCode(err)
		s.wsJobs.mu.Lock()
		j.status = wsJobFailed
		j.errMsg, j.errCode = "放弃未完成："+msg, code
		j.bumpLocked()
		s.wsJobs.mu.Unlock()
	}
	for {
		s.wsJobs.mu.Lock()
		running := j.running
		s.wsJobs.mu.Unlock()
		if !running {
			break
		}
		select {
		case <-ctx.Done():
			fail(&wsCreateError{status: http.StatusConflict, code: "workspace_job_state", msg: "正在执行的一步没能在时限内停下，请稍后再放弃一次"})
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
	// 写工作空间行那一步恰好在放弃之前落了库：它已经是一个建好的工作空间，不再拆，交给删除。
	if _, err := s.st.GetWorkspace(ctx, j.ID); err == nil {
		s.wsJobs.mu.Lock()
		if st := j.step(stepFinish); st != nil {
			st.Status = wsStepSucceeded
		}
		j.status = wsJobSucceeded
		j.errMsg, j.errCode = "", ""
		j.finishedAt = time.Now()
		j.bumpLocked()
		s.wsJobs.mu.Unlock()
		return
	}
	s.wsJobs.mu.Lock()
	vmID, vmIP, hostID, keyID := j.vmID, j.vmIP, j.hostID, j.keyID
	gateDone := false
	if st := j.step(stepGate); st != nil && st.Status == wsStepSucceeded {
		gateDone = true
	}
	s.wsJobs.mu.Unlock()
	keyNote := ""
	if j.spec.Placement == placementVM {
		if vmID != "" {
			if err := s.destroyVM(ctx, j.spec.NodeID, vmID, ip); err != nil {
				fail(err)
				return
			}
		}
		// 预置纳管建了行却没记进任务（连接失败）时，按节点与地址找出来一并删掉。
		if hostID == 0 {
			if row := s.vmHostRow(ctx, j.spec.NodeID, vmIP); row != nil {
				hostID = row.ID
			}
		}
		if hostID != 0 {
			if s.hostAgent != nil {
				s.hostAgent.HostRemoved(ctx, hostID)
			}
			if err := s.st.DeleteAgentHost(ctx, hostID); err != nil && !errors.Is(err, store.ErrNotFound) {
				fail(err)
				return
			}
		}
		if vmID != "" {
			if err := s.st.DeleteVMInstance(ctx, vmID); err != nil && !errors.Is(err, store.ErrNotFound) {
				fail(err)
				return
			}
		}
	}
	switch {
	case keyID == 0:
	case j.spec.Placement == placementHost && gateDone:
		// 直连主机上的 gate 已经换成这把 Key（原来的设置找不回来）：归档它会让这台主机的 gate 立刻失效，所以留着、
		// 在审计里说明；这台主机上再建工作空间、在工作空间的工具配置页重新设置 gate 之后，可到 Key 页归档它。
		keyNote = fmt.Sprintf("，专属 Key %d 仍被主机上的 gate 使用，未归档", keyID)
	default:
		if err := s.st.ArchiveAPIKey(ctx, keyID); err != nil && !errors.Is(err, store.ErrKeyArchived) && !errors.Is(err, store.ErrNotFound) {
			fail(err)
			return
		}
		s.audit(ctx, store.AuditEvent{Event: EventKeyArchive, Entity: entityKey(keyID), RemoteIP: ip, Detail: "放弃建立工作空间 " + j.spec.Name})
	}
	s.audit(ctx, store.AuditEvent{Event: EventWSJobAbort, Entity: workspaceEntity(j.ID), RemoteIP: ip,
		Detail: fmt.Sprintf("放弃建立工作空间 %s（%s）%s", j.spec.Name, j.spec.Placement, keyNote)})
	s.wsJobs.mu.Lock()
	j.status = wsJobAborted
	j.finishedAt = time.Now()
	j.bumpLocked()
	s.wsJobs.mu.Unlock()
}

// destroyVM 在节点上删一台 VM（不在也算成功），节点动作串行。
func (s *Server) destroyVM(ctx context.Context, nodeID int64, vmID, ip string) error {
	release, err := s.acquireNode(ctx, nodeID, nodeBusyWait)
	if err != nil {
		return err
	}
	defer release()
	if err := s.devHosts.DeleteVM(ctx, nodeID, vmID); err != nil && devhostCode(err) != vmd.CodeNotFound {
		return err
	}
	s.audit(ctx, store.AuditEvent{Event: EventVMDelete, Entity: vmEntity(vmID), RemoteIP: ip, Detail: fmt.Sprintf("删除节点 %d 上的 VM %s", nodeID, vmID)})
	return nil
}

func vmEntity(id string) string { return "vm:" + id }

// writeWSJobError 把建立任务入参校验与各层的错误折成统一错误体。
func (s *Server) writeWSJobError(w http.ResponseWriter, r *http.Request, err error) {
	var ce *wsCreateError
	if errors.As(err, &ce) {
		writeError(w, ce.status, ce.code, ce.msg)
		return
	}
	s.writeDevHostError(w, r, err)
}
