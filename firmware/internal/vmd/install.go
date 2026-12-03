package vmd

// 安装布局（`llmgate-vmd install` 落下的东西，`uninstall` 收走；状态目录默认保留）：
//
//	/usr/local/bin/llmgate-vmd                 二进制（由调用方先放好），兼作每台 VM 的运行包装 run-vm
//	/etc/llmgate-vmd/config.json               Config（root、0600）
//	/etc/systemd/system/llmgate-vmd.service    守护进程：root、Restart=always；RuntimeDirectory 给出 socket 目录
//	/etc/systemd/system/llmgate-vm@.service    每台 VM 一个实例，属 llmgate-vm.slice；每台的资源上限在
//	                                           llmgate-vm@<id>.service.d/50-llmgate-limits.conf
//	/etc/systemd/system/llmgate-vm-ingress.service  HTTP 入口：以 IngressUID 运行、只有 CAP_NET_BIND_SERVICE；
//	                                           有路由时才由 vmd 启用（routes.go）
//	/etc/sysusers.d/llmgate-vm-ingress.conf    入口的系统账号 IngressUser（uid / gid = IngressUID），systemd-sysusers 建
//	/var/lib/llmgate-vmd/                      状态目录（见 config.go 的 layout）
//	/var/lib/llmgate-vm-ingress/               入口路由表（root:IngressUID、0750；表 0640）
//
// vmd 以 root 运行——KVM、tap、nftables、jailer 与 cgroup 都要——这是与 devd / modeld（以 SSH 登录用户运行）不同的
// 有意例外；socket 建好后 chown 给纳管用的 SSH 用户、0600，设备照旧经 SSH 的 direct-streamlocal 到达，守护进程
// 不另做鉴权。HTTP 入口是节点上唯一的 TCP 监听，面对局域网里不可信的请求，所以不在 vmd 里、不以 root 运行。

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// VM 实例单元的退出码约定（run-vm 包装 ↔ 模板单元的 Restart 策略）。
const (
	// ExitStopped：guest 关机或管理员停止，systemd 不再拉起。
	ExitStopped = 0
	// ExitFailure：包装自己出了意外，按 on-failure 拉起（受 StartLimitBurst 约束）。
	ExitFailure = 1
	// ExitRestart（EX_TEMPFAIL）：guest 重启（reboot=k 让 Firecracker 退出）、Firecracker 崩溃或被看门狗杀掉，
	// 需要 systemd 重新拉起。
	ExitRestart = 75
	// ExitConfig（EX_CONFIG）：VM 不存在、盘缺失、Firecracker 没装之类拉起也没用的错，RestartPreventExitStatus 拦住。
	ExitConfig = 78
)

// vmMemoryOverheadMiB 是每台 VM 的 MemoryMax 在 guest 内存之外的固定余量（Firecracker 进程、页表、包装）。
const vmMemoryOverheadMiB = 512

// run-vm 收到 SIGTERM（systemctl stop、节点关机——这时 vmd 未必在）后的停机时限：先经 API 发 SendCtrlAltDel，
// 等 guest 自己落盘关掉 vmStopGrace；没停下再 SIGTERM，等 vmKillWait，还在就 SIGKILL。实例单元的 TimeoutStopSec
// 盖住这两段并留 vmStopSlack 的余量（收日志、删 tap 与 chroot）。
const (
	vmStopGrace = 45 * time.Second
	vmKillWait  = 10 * time.Second
	vmStopSlack = 20 * time.Second
)

// InstallOptions 是 Install 的入参。
type InstallOptions struct {
	ConfigDir string
	BinPath   string
	// User 是纳管用的 SSH 用户（必填，须已存在）：socket 属它、0600。
	User     string
	Socket   string
	StateDir string
	// NoSystemd 为真时只落文件，不调用 systemctl。
	NoSystemd bool
}

// InstallResult 是安装落下的事实（节点路径）。
type InstallResult struct {
	UnitPath        string
	VMUnitPath      string
	IngressUnitPath string
	Socket          string
	StateDir        string
	// BootConfig 是这次写下的 GRUB drop-in（KVM 客户机关异步缺页，kvmapf.go；没写为空），节点重启后生效；
	// BootConfigError 是写它失败的原因（不让安装失败）。
	BootConfig      string
	BootConfigError string
}

// Install 落配置、三个 unit、入口账号的 sysusers.d 声明、状态目录骨架与入口路由表目录，记下 IPv4 转发的原值，再
// （除非 NoSystemd）建出入口账号、启用并起守护进程（它启动时按路由表启停入口单元），入口单元在跑就重启它换上新
// 二进制。缺省配置目录且不是 NoSystemd 时，节点是 KVM 客户机就写 GRUB drop-in 关掉异步缺页（kvmapf.go，不重启）。
// 幂等：重复执行只更新配置与 unit，保留节点设置、入口设置、在用网段、入口账号与第一次记下的转发原值。
func Install(ctx context.Context, sys System, o InstallOptions) (*InstallResult, error) {
	if o.ConfigDir == "" {
		o.ConfigDir = DefaultConfigDir
	}
	if o.BinPath == "" {
		o.BinPath = DefaultBinPath
	}
	if o.Socket == "" {
		o.Socket = DefaultSocket
	}
	if o.StateDir == "" {
		o.StateDir = DefaultStateDir
	}
	if o.User == "" {
		return nil, errors.New("须指定纳管用的 SSH 用户（--user）")
	}
	if _, _, _, err := sys.LookupUser(o.User); err != nil {
		return nil, fmt.Errorf("用户 %s 不存在", o.User)
	}
	cfg, err := ReadConfig(sys, o.ConfigDir)
	if err != nil {
		return nil, err
	}
	cfg.Socket, cfg.User, cfg.StateDir, cfg.Bridge = o.Socket, o.User, o.StateDir, BridgeName
	if cfg.OrigIPForward == "" {
		cfg.OrigIPForward = readTrim(rootPath(sys, ipForwardPath))
	}
	if err := writeConfig(sys, o.ConfigDir, cfg); err != nil {
		return nil, err
	}
	unitPath, vmUnitPath, ingressPath := unitPaths(o.ConfigDir)
	units := map[string]string{
		unitPath:    UnitFile(o.BinPath, o.ConfigDir, o.StateDir),
		vmUnitPath:  VMUnitFile(o.BinPath, o.ConfigDir),
		ingressPath: IngressUnitFile(o.BinPath),
		// 入口账号的声明跟着 unit 一起落；不随配置目录换位置（入口路由表目录也一样）。
		IngressSysusersPath: IngressSysusers(),
	}
	for path, text := range units {
		p := rootPath(sys, path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return nil, err
		}
		if err := writeFileAtomic(p, []byte(text), 0o644); err != nil {
			return nil, err
		}
	}
	if !o.NoSystemd {
		// 账号要在启用守护进程之前就在：vmd 一起来就按路由表拉起入口单元。
		if _, err := sys.Run(ctx, nil, "systemd-sysusers", rootPath(sys, IngressSysusersPath)); err != nil {
			return nil, fmt.Errorf("建 HTTP 入口的系统账号 %s 失败：%w", IngressUser, err)
		}
		if err := checkIngressUser(sys); err != nil {
			return nil, fmt.Errorf("跑过 systemd-sysusers 之后：%w", err)
		}
	}
	if err := newLayout(sys, o.StateDir).ensure(); err != nil {
		return nil, err
	}
	ingressDir := rootPath(sys, IngressDir)
	if err := os.MkdirAll(ingressDir, 0o750); err != nil {
		return nil, err
	}
	if err := sys.Chown(ingressDir, 0, IngressUID); err != nil {
		return nil, err
	}
	res := &InstallResult{UnitPath: unitPath, VMUnitPath: vmUnitPath, IngressUnitPath: ingressPath, Socket: o.Socket, StateDir: o.StateDir}
	if o.ConfigDir == DefaultConfigDir && !o.NoSystemd {
		if res.BootConfig, err = ensureKVMAsyncPFOff(ctx, sys); err != nil {
			res.BootConfigError = oneLine(err.Error(), 300)
		}
	}
	if !o.NoSystemd {
		for _, args := range [][]string{
			{"daemon-reload"},
			{"enable", "--now", UnitName},
			{"restart", UnitName},
			{"try-restart", IngressUnitName},
		} {
			if _, err := sys.Run(ctx, nil, "systemctl", args...); err != nil {
				return nil, err
			}
		}
	}
	return res, nil
}

// unitPaths 是三个 unit 文件的位置：缺省配置目录下用系统 unit 路径；别的目录（本机试跑）把 unit 放进配置目录里，
// 不碰 /etc/systemd/system。
func unitPaths(configDir string) (unit, vmUnit, ingress string) {
	if configDir == "" || configDir == DefaultConfigDir {
		return UnitPath, VMUnitPath, IngressUnitPath
	}
	return filepath.Join(configDir, UnitName), filepath.Join(configDir, VMUnitTemplate), filepath.Join(configDir, IngressUnitName)
}

// UninstallOptions 是 Uninstall 的入参。
type UninstallOptions struct {
	ConfigDir string
	NoSystemd bool
}

// ErrHasVMs 是还有 VM 时卸载被拒（消息里带着 CodeHasVMs，设备据此认出来）。
type ErrHasVMs struct{ N int }

func (e *ErrHasVMs) Error() string {
	return fmt.Sprintf("%s: 节点上还有 %d 台 VM，先删除它们（删除对应的工作空间）再卸载 vmd", CodeHasVMs, e.N)
}

// Uninstall 在还有 VM 时拒绝（*ErrHasVMs）；否则停守护进程与 HTTP 入口、收走网桥与 nftables 表、恢复 IPv4 转发原值、
// 删三个 unit、入口账号（uid 是 IngressUID 才删）与它的 sysusers.d 声明、入口路由表目录、安装时写的 GRUB drop-in
// （kvmapf.go）与配置目录。状态目录（Firecracker 槽位、镜像）保留。
func Uninstall(ctx context.Context, sys System, o UninstallOptions) error {
	if o.ConfigDir == "" {
		o.ConfigDir = DefaultConfigDir
	}
	cfg, err := ReadConfig(sys, o.ConfigDir)
	if err != nil {
		return err
	}
	lay := newLayout(sys, cfg.StateDir)
	if ids := listVMIDs(lay); len(ids) > 0 {
		return &ErrHasVMs{N: len(ids)}
	}
	unitPath, vmUnitPath, ingressPath := unitPaths(o.ConfigDir)
	if !o.NoSystemd {
		sys.Run(ctx, nil, "systemctl", "disable", "--now", UnitName)
		if _, err := os.Stat(rootPath(sys, ingressPath)); err == nil {
			sys.Run(ctx, nil, "systemctl", "disable", "--now", IngressUnitName)
		}
	}
	teardownNetwork(ctx, sys, cfg)
	if !o.NoSystemd && checkIngressUser(sys) == nil {
		// userdel 通常连同名的用户组一起删掉，groupdel 兜底；都是尽力而为。
		sys.Run(ctx, nil, "userdel", IngressUser)
		sys.Run(ctx, nil, "groupdel", IngressUser)
	}
	for _, p := range []string{unitPath, vmUnitPath, ingressPath, IngressSysusersPath} {
		if err := os.Remove(rootPath(sys, p)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.RemoveAll(rootPath(sys, IngressDir)); err != nil {
		return err
	}
	// 没有 VM 时本不该有实例 drop-in；有残留（中途失败的删除）一并收走。
	if matches, _ := filepath.Glob(rootPath(sys, "/etc/systemd/system/llmgate-vm@*.service.d")); len(matches) > 0 {
		for _, m := range matches {
			os.RemoveAll(m)
		}
	}
	if !o.NoSystemd {
		sys.Run(ctx, nil, "systemctl", "daemon-reload")
	}
	if o.ConfigDir == DefaultConfigDir && !o.NoSystemd {
		if err := removeKVMAsyncPFDropIn(ctx, sys); err != nil {
			return err
		}
	}
	return os.RemoveAll(rootPath(sys, o.ConfigDir))
}

// UnitFile 是守护进程的 unit：root 运行（不写 User=）、Restart=always；RuntimeDirectory 给出 socket 目录（0711：
// SSH 用户要能穿过它找到属于自己的 socket）；缺省状态目录由 StateDirectory 建出。VM 各有自己的实例单元与
// cgroup，vmd 重启不影响它们。
func UnitFile(binPath, configDir, stateDir string) string {
	lines := []string{
		"[Unit]",
		"Description=llmgate-vmd — Agents Gate Firecracker node daemon",
		"After=network-online.target",
		"Wants=network-online.target",
		"",
		"[Service]",
		"Type=simple",
		"ExecStart=" + binPath + " serve --config-dir " + configDir,
		"Restart=always",
		"RestartSec=2",
		"RuntimeDirectory=" + filepath.Base(RuntimeDir),
		"RuntimeDirectoryMode=0711",
	}
	if stateDir == DefaultStateDir {
		lines = append(lines, "StateDirectory="+filepath.Base(DefaultStateDir), "StateDirectoryMode=0700")
	}
	lines = append(lines,
		"KillMode=mixed",
		"LimitNOFILE=65536",
		"",
		"[Install]",
		"WantedBy=multi-user.target",
		"",
	)
	return strings.Join(lines, "\n")
}

// VMUnitFile 是每台 VM 的模板单元。退出码：0 = guest 关机 / 管理员停止，不再拉起；75 = 需要重启（guest 重启、
// Firecracker 崩溃或被看门狗杀掉），按 on-failure 拉起；78 = 拉起也没用的配置错，RestartPreventExitStatus 拦住。
// StartLimit 挡住 guest 内核 panic=1 的死循环。停止时 SIGTERM 只给包装（KillMode=mixed），由它先让 guest 自己关、
// 再收拾 Firecracker；TimeoutStopSec 盖住这段（vmStopGrace + vmKillWait + vmStopSlack）。
func VMUnitFile(binPath, configDir string) string {
	return strings.Join([]string{
		"[Unit]",
		"Description=Agents Gate VM %i",
		"After=network-online.target " + UnitName,
		"Wants=network-online.target",
		"StartLimitIntervalSec=300",
		"StartLimitBurst=10",
		"",
		"[Service]",
		"Type=simple",
		"Slice=" + VMSlice,
		"ExecStart=" + binPath + " run-vm --config-dir " + configDir + " %i",
		"Restart=on-failure",
		"RestartSec=1",
		"RestartPreventExitStatus=" + strconv.Itoa(ExitConfig),
		"KillMode=mixed",
		"TimeoutStopSec=" + strconv.Itoa(int((vmStopGrace+vmKillWait+vmStopSlack)/time.Second)),
		"",
		"[Install]",
		"WantedBy=multi-user.target",
		"",
	}, "\n")
}

// IngressSysusers 是入口账号的 sysusers.d 声明：组与用户同名、id 都是 IngressUID，家目录 /、不能登录。账号已在时
// systemd-sysusers 不动它（同名而 uid 不对由 checkIngressUser 报出）。
func IngressSysusers() string {
	id := strconv.Itoa(IngressUID)
	return strings.Join([]string{
		"# llmgate-vmd install 写入：HTTP 入口（" + IngressUnitName + "）的系统账号，uninstall 收走。",
		"g " + IngressUser + " " + id,
		"u " + IngressUser + " " + id + ":" + id + ` "Agents Gate VM HTTP ingress" / /usr/sbin/nologin`,
		"",
	}, "\n")
}

// checkIngressUser 确认入口账号在、uid 是 IngressUID（入口单元按数字 uid 运行，systemd 要能把它解析成账号）。
func checkIngressUser(sys System) error {
	uid, _, _, err := sys.LookupUser(IngressUser)
	if err != nil {
		return fmt.Errorf("节点上没有 HTTP 入口的系统账号 %s", IngressUser)
	}
	if uid != IngressUID {
		return fmt.Errorf("节点上的账号 %s 的 uid 是 %d，HTTP 入口要的是 %d，须先删掉或改名这个账号", IngressUser, uid, IngressUID)
	}
	return nil
}

// IngressUnitFile 是 HTTP 入口的 unit：以 IngressUID（账号 IngressUser，安装时建）运行，只给 CAP_NET_BIND_SERVICE（绑
// 1024 以下的端口），文件系统只读、不碰家目录与设备；Type=notify：开始监听后才算起来，端口被占时 systemctl start
// 即失败，vmd 据此报出；之后按 on-failure 每 5 秒重试，端口空出来即自行恢复。reload 发 SIGHUP 重读路由表。
func IngressUnitFile(binPath string) string {
	uid := strconv.Itoa(IngressUID)
	return strings.Join([]string{
		"[Unit]",
		"Description=llmgate-vm-ingress — Agents Gate Firecracker node HTTP ingress",
		"After=network-online.target",
		"Wants=network-online.target",
		"",
		"[Service]",
		"Type=notify",
		"ExecStart=" + binPath + " ingress --table " + IngressTableFile,
		"ExecReload=/bin/kill -HUP $MAINPID",
		"Restart=on-failure",
		"RestartSec=5",
		"User=" + uid,
		"Group=" + uid,
		"AmbientCapabilities=CAP_NET_BIND_SERVICE",
		"CapabilityBoundingSet=CAP_NET_BIND_SERVICE",
		"NoNewPrivileges=yes",
		"ProtectSystem=strict",
		"ProtectHome=yes",
		"PrivateTmp=yes",
		"PrivateDevices=yes",
		"ProtectKernelTunables=yes",
		"ProtectKernelModules=yes",
		"ProtectKernelLogs=yes",
		"ProtectControlGroups=yes",
		"ProtectClock=yes",
		"ProtectHostname=yes",
		"RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX",
		"RestrictNamespaces=yes",
		"RestrictRealtime=yes",
		"RestrictSUIDSGID=yes",
		"LockPersonality=yes",
		"MemoryDenyWriteExecute=yes",
		"SystemCallArchitectures=native",
		"LimitNOFILE=65536",
		"MemoryMax=512M",
		"TasksMax=256",
		"",
		"[Install]",
		"WantedBy=multi-user.target",
		"",
	}, "\n")
}

// vmUnit 是一台 VM 的实例单元名。
func vmUnit(id string) string { return "llmgate-vm@" + id + ".service" }

// limitsDropInDir 是一台 VM 的实例 drop-in 目录（节点路径）。
func limitsDropInDir(id string) string { return "/etc/systemd/system/" + vmUnit(id) + ".d" }

// LimitsDropIn 是一台 VM 的资源上限：MemoryMax = guest 内存 + 固定余量（内存不超卖，不让 VM 用 swap）；
// CPUWeight 按 vCPU 数成比例（CPU 允许超分，争用时按规格分）；TasksMax 给 Firecracker 的 vCPU 线程、VMM 线程
// 与包装留足。jailer 不再建 cgroup，资源限制全由这里给。
func LimitsDropIn(vcpus, memoryMiB int) string {
	weight := 100 * vcpus
	if weight > 10000 {
		weight = 10000
	}
	return strings.Join([]string{
		"[Service]",
		"MemoryMax=" + strconv.Itoa(memoryMiB+vmMemoryOverheadMiB) + "M",
		"MemorySwapMax=0",
		"CPUWeight=" + strconv.Itoa(weight),
		"TasksMax=" + strconv.Itoa(96+vcpus),
		"",
	}, "\n")
}

// systemctl 跑一条 systemctl（带一个上限，免得 systemd 卡住时把请求拖死）。
func systemctl(ctx context.Context, sys System, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	_, err := sys.Run(ctx, nil, "systemctl", args...)
	return err
}
