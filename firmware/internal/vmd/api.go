package vmd

// 设备与 Firecracker 节点守护进程 vmd 之间的接口契约：路径、请求与响应的形状、错误码，以及 VM 镜像（guest）与节点
// 之间的约定。守护进程（本包其余文件）与设备（internal/devhost 的 vmnode.go）共用这些类型；两边与固件同版本一起改。
//
// 传输同 devd / modeld：vmd 只在节点本机的 Unix socket 上说 HTTP/1.1 + JSON，设备凭访问证书经 SSH 的
// direct-streamlocal 通道到达，vmd 不另做鉴权。错误体是 {"error":{"code","message"}}，message 是中文、给人看。
//
// 端点（全部相对 /v1）：
//
//	GET    /info                         守护进程自述（与 devd.Info 同形，设备安装 / 检查共用）→ Info
//	GET    /node[?gate=<站点根>]         节点检查、容量、网络、Firecracker 与镜像、VM 列表（gate 给了才检查节点到设备的可达性）→ NodeReport
//	GET    /settings                     节点设置 → Settings
//	PUT    /settings                     改节点设置（改网段要求节点上没有 VM）→ Settings
//	GET    /firecracker                  Firecracker 槽位 → FirecrackerState
//	POST   /firecracker/install          按 FirecrackerArtifact 从官方地址直连下载、核对、装进非活动槽位并切换 → FirecrackerState
//	PUT    /firecracker/upload?artifact= 请求体是官方整包 tgz（按流读写），核对同上；artifact 是 base64url(JSON FirecrackerArtifact) → FirecrackerState
//	GET    /images                       本地镜像 → ImageList
//	POST   /images/install               按 ImageArtifact 直连下载两部分（gzip）、解压核对、入库 → Image
//	PUT    /images/upload?artifact=&part= 请求体是一部分的 gzip 流；两部分都到齐并核对通过才算装好 → Image
//	DELETE /images/{version}             删一个镜像版本 → 204
//	GET    /vms                          VM 列表 → VMList
//	POST   /vms                          建 VM（CreateVMRequest）：建盘与种子、写单元、启动、等 22 端口可连 → 201 VM
//	GET    /vms/{id}                     一台 VM → VM
//	DELETE /vms/{id}                     停机并删除单元、盘、chroot，释放 IP 与 uid → 204
//	POST   /vms/{id}/start|stop|restart  生命周期（启动 / 重启等 22 端口可连）→ VM
//	POST   /vms/{id}/rebuild             停机 → 系统盘换成当前（或指定）镜像的一份拷贝 → 启动（RebuildRequest，可空）→ VM
//	POST   /vms/{id}/resize              停机状态下改规格（ResizeRequest），数据盘只增不减 → VM
//	PUT    /vms/{id}/autostart           {"autostart":bool} → VM
//	PUT    /vms/{id}/http-routes         整份替换这台 VM 的 HTTP 路由（HTTPRoutesRequest）→ HTTPRoutesResponse
//	GET    /ingress                      HTTP 入口：设置、单元状态、本节点全部路由 → IngressState
//	PUT    /ingress                      改 HTTP 入口设置（IngressSettings）→ IngressState
//
// 上传类接口按流读写：先写临时文件、边写边算摘要，摘要对上才改名入库，任何时刻都不把整份正文放进内存。
//
// HTTP 入口（ingress.go）：节点上另有一个以非 root 身份运行的入口进程（llmgate-vmd ingress，单元 IngressUnitName），
// 在 IngressSettings.Listen（缺省 :80）上收明文 HTTP，按 Host 精确匹配把请求转给本节点某台 VM 的某个端口。路由跟着
// VM 存在节点上（vms/<id>/http-routes.json），vmd 每次变动把整份路由表写进 IngressTableFile 再让入口进程重读；
// 有路由才启用入口单元，没有就停掉、不占端口。

import "log/slog"

// 节点上的布局。
const (
	DefaultConfigDir = "/etc/llmgate-vmd"
	DefaultBinPath   = "/usr/local/bin/llmgate-vmd"
	RuntimeDir       = "/run/llmgate-vmd"
	DefaultSocket    = RuntimeDir + "/vmd.sock"
	UnitName         = "llmgate-vmd.service"
	UnitPath         = "/etc/systemd/system/" + UnitName
	// VMUnitTemplate 是每台 VM 一个实例（llmgate-vm@<id>.service），属 VMSlice。
	VMUnitTemplate  = "llmgate-vm@.service"
	VMUnitPath      = "/etc/systemd/system/" + VMUnitTemplate
	VMSlice         = "llmgate-vm.slice"
	DefaultStateDir = "/var/lib/llmgate-vmd"
	// BridgeName 是 VM 私网的网桥；NFTTable 是 vmd 独占的 nftables 表名：inet 族的那张管转发、隔离与 NAT，bridge 族
	// 的同名表管每台 VM 的 tap 防伪造（源 MAC / IP、ARP 发送方）。两张都整表替换，不碰节点已有规则。
	BridgeName = "llmgate-vm0"
	NFTTable   = "llmgate_vm"
	// TapPrefix + VM id 是每台 VM 的 tap 名（lgvm + 8 位 id = 12 个字符，放得进 IFNAMSIZ）。
	TapPrefix = "lgvm"
	// IngressUnitName 是 HTTP 入口进程的单元；IngressDir 是 vmd 写给它的路由表所在目录（root:IngressUID、0750），
	// IngressTableFile 是路由表（root:IngressUID、0640）。
	IngressUnitName  = "llmgate-vm-ingress.service"
	IngressUnitPath  = "/etc/systemd/system/" + IngressUnitName
	IngressDir       = "/var/lib/llmgate-vm-ingress"
	IngressTableFile = IngressDir + "/table.json"
	// IngressUser 是入口进程的系统账号（uid / gid 均为 IngressUID），由 IngressSysusersPath 声明、安装时
	// systemd-sysusers 建出：systemd 拒绝拉起 User= 解析不出账号的单元（217/USER），数字身份也要有账号。
	IngressUser         = "llmgate-vm-ingress"
	IngressSysusersPath = "/etc/sysusers.d/" + IngressUser + ".conf"
	// DefaultIngressListen 是入口缺省的监听地址。
	DefaultIngressListen = ":80"
)

// HTTP 入口的上限。
const (
	MaxRoutesPerVM     = 32
	MaxTrustedProxies  = 32
	maxRouteHostLength = 253
)

// guest 与节点之间的约定（镜像配方 github.com/llm-net/agents-cc 的 vm-image/ 与 vmd 两边都照这里写）。
const (
	// GuestUser / GuestUID 是 VM 里的登录用户：设备纳管、终端与对话都以它运行，免密 sudo。
	GuestUser = "dev"
	GuestUID  = 1000
	// GuestSSHPort 是 VM 里 sshd 的端口（设备经节点 direct-tcpip 转发到 <VM IP>:22）。
	GuestSSHPort = 22
	// GuestStateDir 是数据盘根目录（VM 里的 /home）下的身份目录：root、0700，放主机私钥与主机名（setup.sh 的首启标记
	// 在系统盘上，重建系统盘后自然重跑）。
	GuestStateDir = ".llmgate-vm"
	// GuestHostKeyFile 是 GuestStateDir 里的 SSH 主机私钥文件名（OpenSSH 格式，root、0600），sshd 的 HostKey 指向它。
	GuestHostKeyFile = "ssh_host_ed25519_key"
	// GuestHostnameFile 是 GuestStateDir 里的主机名文件。
	GuestHostnameFile = "hostname"
	// VsockGuestCID 是 guest 的 vsock CID；VsockShutdownPort 是 guest 关机钩子通知节点的端口：guest 连 CID 2
	// （宿主）的这个端口，Firecracker 把它接到宿主上 <uds_path>_<port> 的 Unix socket，由 run-vm 包装监听。
	// 钩子写一行 ShutdownMessage 即关；reboot 不通知（Firecracker 以 reboot=k 退出，包装按「需要重启」处理）。
	VsockGuestCID     = 3
	VsockShutdownPort = 10240
	ShutdownMessage   = "poweroff"
	// ImageMarkerPrefix / ImageMarkerSuffix 包着镜像版本写进 rootfs 的 /etc/llmgate-vm-release（lgvm1{版本|}lgvm1），
	// 形状检查按字节扫描即可认出版本（仿固件的 lgfw1）。
	ImageMarkerPrefix = "lgvm1{"
	ImageMarkerSuffix = "|}lgvm1"
	// GuestSetupScript 是仓库声明系统依赖的脚本（相对工作空间根 ~/workspace）：系统盘首次启动与重建后第一次启动时
	// 以 dev 身份跑一遍。
	GuestSetupScript = ".llmgate/setup.sh"
)

// 规格范围与缺省值（docs/firmware/hosts.md#microvm）。改规格要求停机。
const (
	DefaultVCPUs     = 4
	DefaultMemoryMiB = 8 << 10
	DefaultDiskGiB   = 64
	MinVCPUs         = 1
	MaxVCPUs         = 16
	MinMemoryMiB     = 2 << 10
	MaxMemoryMiB     = 64 << 10
	MinDiskGiB       = 16
	MaxDiskGiB       = 512
	// DefaultReserveFloorMiB 与 DefaultReservePercent 给出节点内存预留的缺省值 max(2 GiB, 10%)。
	DefaultReserveFloorMiB = 2 << 10
	DefaultReservePercent  = 10
	// DiskFreeWarnPercent：数据目录剩余空间低于这个比例时警告（数据盘是稀疏文件，不按逻辑大小预留）。
	DiskFreeWarnPercent = 20
)

// 错误码（设备按它映射 HTTP 状态与界面提示）。
const (
	CodeInvalid            = "vm_invalid"               // 400：入参不合法（规格越界、id 形状不对、版本串不对……）
	CodeNotFound           = "vm_not_found"             // 404：VM / 镜像版本不存在
	CodeExists             = "vm_exists"                // 409：同 id 的 VM 已存在（响应体里另带 vm）
	CodeNodeNotReady       = "node_not_ready"           // 409：必需项检查没过（KVM、cgroup v2 ……）
	CodeCapacity           = "node_capacity"            // 409：内存放不下（不超卖）
	CodeFirecrackerMissing = "firecracker_missing"      // 409：还没装 Firecracker
	CodeImageMissing       = "image_missing"            // 409：没有可用镜像 / 指定版本不在
	CodeImageInUse         = "image_in_use"             // 409：要删的镜像是唯一可用版本，或有 VM 正在从它重建
	CodeStateConflict      = "vm_state_conflict"        // 409：当前状态不允许这个动作（改规格要停机……）
	CodeHasVMs             = "node_has_vms"             // 409：还有 VM 时改网段 / 卸载
	CodeDigestMismatch     = "artifact_digest_mismatch" // 400：长度或 SHA-256 对不上
	CodeArtifactInvalid    = "artifact_invalid"         // 400：包内路径越界、ELF 架构不对、自述版本不符、不是 ext4 ……
	CodeDownloadFailed     = "artifact_download_failed" // 502：节点直连下载失败（设备据此改走经设备中转）
	CodeBootTimeout        = "vm_boot_timeout"          // 504：VM 起来了但 22 端口在时限内连不上
	CodeSystem             = "vm_system_error"          // 500：节点上的系统操作失败（命令报错、写文件失败），message 带原因
	CodeRouteConflict      = "http_route_conflict"      // 409：域名已发布到本节点的另一台 VM
)

// Info 是 GET /v1/info：与 devd.Info 同形（设备的安装验收与检查按 devd.Info 解码）。
type Info struct {
	Version   string `json:"version"`
	Hostname  string `json:"hostname"`
	System    string `json:"system"`
	Arch      string `json:"arch"`
	User      string `json:"user"`
	Home      string `json:"home"`
	Shell     string `json:"shell"`
	Tmux      bool   `json:"tmux"`
	Git       bool   `json:"git"`
	StartedAt string `json:"started_at"`
}

// 节点检查项的等级。
const (
	CheckRequired = "required" // 不满足就不能建 VM
	CheckWarning  = "warning"  // 可以建，界面提示
)

// 节点检查项 id（界面按 id 配中文说明，Detail 只放事实）。
const (
	CheckArch          = "arch"           // 必需：x86-64
	CheckKVM           = "kvm"            // 必需：/dev/kvm 可读写
	CheckCgroupV2      = "cgroup_v2"      // 必需：cgroup v2 统一层级
	CheckSystemd       = "systemd"        // 必需：systemd 是 PID 1
	CheckE2fsprogs     = "e2fsprogs"      // 必需：mke2fs / resize2fs / e2fsck
	CheckNftables      = "nftables"       // 必需：nft
	CheckIproute2      = "iproute2"       // 必需：ip / bridge
	CheckDiskSpace     = "disk_space"     // 必需：数据目录所在文件系统剩余空间够放镜像与至少一台 VM；低于 20% 另报警告（CheckDiskFree）
	CheckDiskFree      = "disk_free"      // 警告：数据目录剩余空间低于 DiskFreeWarnPercent
	CheckGateReachable = "gate_reachable" // 必需：节点能访问设备的 gate 地址（给了 gate 才检查）
	CheckNested        = "nested_virt"    // 警告：节点本身是虚拟机
	CheckKVMAsyncPF    = "kvm_async_pf"   // 警告：节点是 KVM 客户机，内核命令行没有 no-kvmapf（kvmapf.go）
	CheckCPUTested     = "cpu_tested"     // 警告：CPU 不在 Firecracker 官方测试范围
	CheckKernelTested  = "kernel_tested"  // 警告：宿主内核不在官方测试范围
	CheckSMT           = "smt"            // 警告：SMT 开着
	CheckKSM           = "ksm"            // 警告：KSM 开着
	CheckSwap          = "swap"           // 警告：swap 开着
	CheckDocker        = "docker"         // 警告：节点上跑着 Docker（FORWARD 策略可能拦 VM 流量）
	CheckForwardPolicy = "forward_policy" // 警告：节点上别的防火墙（ufw、firewalld、iptables / nftables）的 FORWARD 策略是丢弃
	CheckIPForward     = "ip_forward"     // 警告：IPv4 转发原本关着（vmd 会打开，卸载时恢复）
)

// Check 是一项节点检查。
type Check struct {
	ID    string `json:"id"`
	Level string `json:"level"`
	OK    bool   `json:"ok"`
	// Detail 是事实（CPU 型号、内核版本、剩余空间……），不是结论句。
	Detail string `json:"detail,omitempty"`
}

// Settings 是节点设置（/etc/llmgate-vmd/config.json 里可改的那部分）。
type Settings struct {
	// Subnet 是 VM 私网（IPv4 CIDR，前缀 16–28）；空 = 自动从候选私网段里挑一段与节点现有路由不冲突的。
	Subnet string `json:"subnet"`
	// MemoryReserveMiB 是给节点自己留的内存；0 = 缺省 max(2 GiB, 10%)。
	MemoryReserveMiB int64 `json:"memory_reserve_mib"`
}

// Network 是 VM 私网的当前状态。
type Network struct {
	Bridge  string `json:"bridge"`
	Subnet  string `json:"subnet"`
	Gateway string `json:"gateway"`
	// DNS 是经内核命令行下发给 VM 的上游 DNS（取节点正在用的）。
	DNS []string `json:"dns"`
	// IPForward 报告节点 IPv4 转发当前开着。
	IPForward bool `json:"ip_forward"`
}

// Capacity 是节点容量与已分配的 VM 规格。
type Capacity struct {
	CPUs           int   `json:"cpus"`
	MemoryMiB      int64 `json:"memory_mib"`
	ReserveMiB     int64 `json:"reserve_mib"`
	AllocatedVCPUs int   `json:"allocated_vcpus"`
	// AllocatedMemoryMiB 是全部 VM（不论开关）的内存之和：内存不超卖，关着的 VM 也占着它的份额。
	AllocatedMemoryMiB int64 `json:"allocated_memory_mib"`
	// AvailableMemoryMiB = MemoryMiB − ReserveMiB − AllocatedMemoryMiB（可为负：改了预留之后）。
	AvailableMemoryMiB int64  `json:"available_memory_mib"`
	DataDir            string `json:"data_dir"`
	DiskTotalBytes     int64  `json:"disk_total_bytes"`
	DiskFreeBytes      int64  `json:"disk_free_bytes"`
	// DiskAllocatedGiB 是全部数据盘的逻辑大小之和（稀疏文件，只作展示）。
	DiskAllocatedGiB int64 `json:"disk_allocated_gib"`
	VMs              int   `json:"vms"`
}

// FirecrackerSlot 是 Firecracker 与 jailer 的一个槽位（a / b）。
type FirecrackerSlot struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Current bool   `json:"current"`
}

// FirecrackerState 是 GET /v1/firecracker 与安装 / 上传的响应。
type FirecrackerState struct {
	// Current 是当前槽位的版本（形如 1.17.0，不带 v）；空 = 还没装。
	Current string            `json:"current"`
	Slots   []FirecrackerSlot `json:"slots"`
}

// Image 是节点上的一个镜像版本。
type Image struct {
	Version     string `json:"version"`
	KernelBytes int64  `json:"kernel_bytes"`
	RootfsBytes int64  `json:"rootfs_bytes"`
	InstalledAt string `json:"installed_at,omitempty"`
	// Complete 为假时只到了一部分（离线上传的中间态），Parts 列出已到齐的部分（kernel / rootfs）。
	Complete bool     `json:"complete"`
	Parts    []string `json:"parts,omitempty"`
}

// NodeReport 是 GET /v1/node。
type NodeReport struct {
	Info     Info    `json:"info"`
	Arch     string  `json:"arch"`
	Kernel   string  `json:"kernel"`
	CPUModel string  `json:"cpu_model"`
	Checks   []Check `json:"checks"`
	// Ready 报告必需项全部满足（能建 VM 还要 Firecracker 与镜像在场，见 CanCreate）。
	Ready       bool             `json:"ready"`
	Settings    Settings         `json:"settings"`
	Network     Network          `json:"network"`
	Capacity    Capacity         `json:"capacity"`
	Firecracker FirecrackerState `json:"firecracker"`
	Images      []Image          `json:"images"`
	VMs         []VM             `json:"vms"`
	Ingress     IngressState     `json:"ingress"`
}

// CanCreate 报告这个节点现在能建 VM：必需项全过、Firecracker 装着、至少有一个完整镜像（容量另算）。
func (r NodeReport) CanCreate() bool {
	if !r.Ready || r.Firecracker.Current == "" {
		return false
	}
	for _, im := range r.Images {
		if im.Complete {
			return true
		}
	}
	return false
}

// FileDigest 是整包里一个文件的精确路径、长度与 SHA-256（小写十六进制）。
type FileDigest struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// FirecrackerArtifact 描述一个 Firecracker 官方整包（设备按签名清单填好交给 vmd）。只接受官方整包：
// https://github.com/firecracker-microvm/firecracker/releases/download/v<ver>/firecracker-v<ver>-<arch>.tgz，
// 包内 release-v<ver>-<arch>/firecracker-v<ver>-<arch> 与 jailer-v<ver>-<arch> 两个文件。
type FirecrackerArtifact struct {
	// Version 形如 1.17.0（不带 v）。
	Version string `json:"version"`
	// Arch 是 uname -m 形状的架构（x86_64）。
	Arch string `json:"arch"`
	// URL 是官方整包地址（install 用；upload 忽略）。
	URL    string `json:"url,omitempty"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	// Firecracker / Jailer 是包内两个文件。
	Firecracker FileDigest `json:"firecracker"`
	Jailer      FileDigest `json:"jailer"`
}

// ImagePart 是镜像的一部分（内核或 rootfs）：制品是 gzip，解压后的长度与摘要另记。
type ImagePart struct {
	URL      string `json:"url,omitempty"`
	GzSize   int64  `json:"gz_size"`
	GzSHA256 string `json:"gz_sha256"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
}

// 镜像的两部分。
const (
	ImagePartKernel = "kernel"
	ImagePartRootfs = "rootfs"
)

// ImageArtifact 描述一个 VM 镜像版本（设备按签名清单填好交给 vmd）。
type ImageArtifact struct {
	// Version 与固件同格式 YYMMDDHHMM-xxxx。
	Version string    `json:"version"`
	Arch    string    `json:"arch"`
	Kernel  ImagePart `json:"kernel"`
	Rootfs  ImagePart `json:"rootfs"`
}

// VM 状态（与设备 vm_instances.state 的词汇表一致）。
const (
	VMCreating = "creating"
	VMStarting = "starting"
	VMRunning  = "running"
	VMStopping = "stopping"
	VMStopped  = "stopped"
	VMFailed   = "failed"
	// VMUnknown：vmd 这一刻读不出实例单元的状态（systemctl 失败），不猜开关。
	VMUnknown = "unknown"
)

// VM 是一台 VM 的读数。
type VM struct {
	ID        string `json:"id"`
	Hostname  string `json:"hostname"`
	VCPUs     int    `json:"vcpus"`
	MemoryMiB int    `json:"memory_mib"`
	DiskGiB   int    `json:"disk_gib"`
	IP        string `json:"ip"`
	MAC       string `json:"mac"`
	// ImageVersion 是系统盘来自的镜像版本；FirecrackerVersion 是最近一次启动用的 Firecracker 版本（与当前槽位不同 =
	// 仍在旧版本上，下次启动才换）。
	ImageVersion       string `json:"image_version"`
	FirecrackerVersion string `json:"firecracker_version"`
	State              string `json:"state"`
	Autostart          bool   `json:"autostart"`
	// LastError 是最近一次失败的原因（启动失败、看门狗拉起……），成功即清空。
	LastError string `json:"last_error,omitempty"`
	CreatedAt string `json:"created_at"`
	// HTTPRoutes 是发布到这台 VM 的 HTTP 路由（按域名排序，没有为空数组）。
	HTTPRoutes []HTTPRoute `json:"http_routes"`
}

// HTTPRoute 是一条 HTTP 路由：节点入口收到 Host 为 Host 的请求，转给这台 VM 的 Port 端口。Host 是规范后的完整
// 域名（NormalizeRouteHost），不带端口、不收泛域名。
type HTTPRoute struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

// HTTPRoutesRequest 是 PUT /v1/vms/{id}/http-routes：整份替换，空数组 = 撤下这台 VM 的全部路由。
type HTTPRoutesRequest struct {
	Routes []HTTPRoute `json:"routes"`
}

// HTTPRoutesResponse 是改路由的响应：那台 VM 与改完之后的入口状态（入口没起来不算改路由失败，原因在
// Ingress.LastError，界面据此提示）。
type HTTPRoutesResponse struct {
	VM      VM           `json:"vm"`
	Ingress IngressState `json:"ingress"`
}

// IngressSettings 是 HTTP 入口的节点设置（/etc/llmgate-vmd/config.json 的 ingress）。
type IngressSettings struct {
	// Listen 是监听地址（[IP]:端口，IP 空 = 全部地址）；空 = DefaultIngressListen。
	Listen string `json:"listen"`
	// TrustedProxies 是前置代理的 IP 或网段（CIDR，规范成网段写回）。非空时入口只接受来自它们的请求，并原样保留它们
	// 带来的 X-Forwarded-For / X-Forwarded-Proto / X-Forwarded-Host / Forwarded / X-Real-IP；为空时接受任何来源，
	// 这些头一律丢掉、由入口重新设置。
	TrustedProxies []string `json:"trusted_proxies"`
}

// 入口单元的状态（IngressState.Active）：systemd 的 ActiveState，另加两个。
const (
	// IngressNotInstalled：节点上没有入口单元（vmd 是旧版本装的，重新安装 vmd 即补上）。
	IngressNotInstalled = "not_installed"
	// IngressUnknown：这一刻读不出单元状态（systemctl 失败）。
	IngressUnknown = "unknown"
)

// IngressRouteView 是本节点路由表里的一条：域名、VM 与 VM 里的端口。
type IngressRouteView struct {
	Host string `json:"host"`
	VM   string `json:"vm"`
	Port int    `json:"port"`
}

// IngressState 是 GET /v1/ingress，也随节点读数（NodeReport.Ingress）一起给出。
type IngressState struct {
	Settings IngressSettings `json:"settings"`
	// Listen 是生效的监听地址（设置为空时即缺省值）。
	Listen string `json:"listen"`
	// Active 是入口单元的 systemd 状态（active / inactive / failed / activating……），或 IngressNotInstalled /
	// IngressUnknown。没有路由时单元停着（inactive）是正常的。
	Active string `json:"active"`
	// PortBusy 报告入口没在跑、而监听端口已被节点上别的程序占着（读 /proc/net/tcp{,6} 的 LISTEN）。
	PortBusy bool `json:"port_busy"`
	// Routes 是本节点全部 VM 的路由（按域名排序）。
	Routes []IngressRouteView `json:"routes"`
	// LastError 是最近一次让入口生效（写路由表、启停 / 重载单元）失败的原因，成功即清空。
	LastError string `json:"last_error,omitempty"`
}

// IngressTable 是 vmd 写给入口进程的整份路由表（IngressTableFile）。
type IngressTable struct {
	Listen         string          `json:"listen"`
	TrustedProxies []string        `json:"trusted_proxies"`
	Routes         []IngressTarget `json:"routes"`
}

// IngressTarget 是路由表的一条：域名 → VM 与它的地址（<VM IP>:<端口>）。
type IngressTarget struct {
	Host string `json:"host"`
	VM   string `json:"vm"`
	Addr string `json:"addr"`
}

// CreateVMRequest 是 POST /v1/vms。主机私钥只随这一次请求交给 vmd、写进数据盘种子，vmd 不回显、不记日志。
type CreateVMRequest struct {
	// ID 是设备生成的 8 位小写字母数字。
	ID string `json:"id"`
	// Hostname 是 VM 的主机名（RFC 1123 label，≤ 63）。
	Hostname  string `json:"hostname"`
	VCPUs     int    `json:"vcpus"`
	MemoryMiB int    `json:"memory_mib"`
	DiskGiB   int    `json:"disk_gib"`
	// ImageVersion 空 = 节点上最新的完整镜像。
	ImageVersion string `json:"image_version,omitempty"`
	// HostKeyPrivate 是 OpenSSH 格式的 ed25519 主机私钥（PEM）；HostKeyPublic 是它的 authorized_keys 单行（不带注释）。
	HostKeyPrivate string `json:"host_key_private"`
	HostKeyPublic  string `json:"host_key_public"`
	// AuthorizedKey 是写进 dev 的 ~/.ssh/authorized_keys 的那一行，必须与设备证书公钥逐字相同（含 llmgate-agent 注释）。
	AuthorizedKey string `json:"authorized_key"`
	Autostart     bool   `json:"autostart"`
}

// String / GoString / LogValue 自遮蔽（值接收者，指针与值都生效）：请求里有主机私钥，一次顺手的 %v 或 slog 不能把它
// 印出来（§15.1）。JSON 不遮蔽——这就是线上的请求体，只经 SSH 通道交给 vmd 一次。
func (r CreateVMRequest) String() string {
	return "vmd.CreateVMRequest{id=" + r.ID + " hostname=" + r.Hostname + " host_key_private=[REDACTED]}"
}
func (r CreateVMRequest) GoString() string { return r.String() }

// LogValue 实现 slog.LogValuer：只给 id、主机名与规格。
func (r CreateVMRequest) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("id", r.ID), slog.String("hostname", r.Hostname),
		slog.Int("vcpus", r.VCPUs), slog.Int("memory_mib", r.MemoryMiB), slog.Int("disk_gib", r.DiskGiB),
		slog.String("host_key_private", "[REDACTED]"),
	)
}

// RebuildRequest 是 POST /v1/vms/{id}/rebuild（可空）：ImageVersion 空 = 节点上最新的完整镜像。
type RebuildRequest struct {
	ImageVersion string `json:"image_version,omitempty"`
}

// ResizeRequest 是 POST /v1/vms/{id}/resize：零值字段不改；数据盘只能扩大。
type ResizeRequest struct {
	VCPUs     int `json:"vcpus,omitempty"`
	MemoryMiB int `json:"memory_mib,omitempty"`
	DiskGiB   int `json:"disk_gib,omitempty"`
}

// AutostartRequest 是 PUT /v1/vms/{id}/autostart。
type AutostartRequest struct {
	Autostart bool `json:"autostart"`
}

// VMList 是 GET /v1/vms。
type VMList struct {
	VMs []VM `json:"vms"`
}

// ImageList 是 GET /v1/images。
type ImageList struct {
	Images []Image `json:"images"`
}

// ErrorBody 是错误响应体。CodeExists 时 VM 字段带着已存在的那台；CodeBootTimeout 时带着起来了但连不上的那台
// （VM 留在节点上，设备可以重试或删除）。
type ErrorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	VM *VM `json:"vm,omitempty"`
}
