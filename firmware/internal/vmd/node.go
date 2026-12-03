package vmd

// 节点检查与容量（docs/firmware/hosts.md#节点检查、#microvm）。必需项不满足就不能建 VM；警告项可以建，界面按检查 id 配说明。Detail 只放事实
// （型号、版本、剩余空间……），结论由界面说。
//
// Firecracker 官方测试矩阵（x86-64，照 v1.17.0 README「Tested platforms」维护，升级 Firecracker 时同步）：
//
//   - 宿主内核：5.10、6.1；
//   - CPU：Intel Skylake / Cascade Lake（family 6 model 0x55）、Ice Lake（0x6a）、Sapphire Rapids（0x8f），
//     AMD Milan（family 0x19 model 0x01）、Genoa（0x11）。
//
// 矩阵之外（Ubuntu 的宿主内核、AMD Rome、嵌套虚拟化……）只是警告：可以用，但要自己验证（docs/firmware/hosts.md#节点检查）。

import (
	"bufio"
	"context"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

var testedHostKernels = []string{"5.10", "6.1"}

var testedCPUs = []struct {
	vendor        string
	family, model int
	name          string
}{
	{"GenuineIntel", 6, 0x55, "Intel Skylake / Cascade Lake"},
	{"GenuineIntel", 6, 0x6a, "Intel Ice Lake"},
	{"GenuineIntel", 6, 0x8f, "Intel Sapphire Rapids"},
	{"AuthenticAMD", 0x19, 0x01, "AMD Milan"},
	{"AuthenticAMD", 0x19, 0x11, "AMD Genoa"},
}

// minFreeBytes 是数据目录至少要有的剩余空间：放得下镜像与一台 VM 的系统盘（稀疏文件实际占用更小）。
const minFreeBytes = 10 << 30

// cpuInfo 是 /proc/cpuinfo 的摘要。
type cpuInfo struct {
	count          int
	vendor, model  string
	family, number int
	flags          map[string]bool
}

func readCPUInfo(sys System) cpuInfo {
	ci := cpuInfo{flags: map[string]bool{}}
	f, err := os.Open(rootPath(sys, "/proc/cpuinfo"))
	if err != nil {
		return ci
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	first := true
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if k == "processor" {
			ci.count++
			if ci.count > 1 {
				first = false
			}
			continue
		}
		if !first {
			continue
		}
		switch k {
		case "vendor_id":
			ci.vendor = v
		case "model name":
			ci.model = v
		case "cpu family":
			ci.family, _ = strconv.Atoi(v)
		case "model":
			ci.number, _ = strconv.Atoi(v)
		case "flags":
			for _, fl := range strings.Fields(v) {
				ci.flags[fl] = true
			}
		}
	}
	return ci
}

// memTotalMiB 读 /proc/meminfo 的 MemTotal。
func memTotalMiB(sys System) int64 {
	raw, err := os.ReadFile(rootPath(sys, "/proc/meminfo"))
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if rest, ok := strings.CutPrefix(line, "MemTotal:"); ok {
			f := strings.Fields(rest)
			if len(f) > 0 {
				kb, _ := strconv.ParseInt(f[0], 10, 64)
				return kb / 1024
			}
		}
	}
	return 0
}

func (s *Server) uname(ctx context.Context, flag string) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := s.sys.Run(ctx, nil, "uname", flag)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// requiredChecks 是必需项（不含 gate 可达性）。
func (s *Server) requiredChecks(ctx context.Context) (checks []Check, arch, kernel string) {
	arch, kernel = s.uname(ctx, "-m"), s.uname(ctx, "-r")
	add := func(id string, ok bool, detail string) {
		checks = append(checks, Check{ID: id, Level: CheckRequired, OK: ok, Detail: detail})
	}
	add(CheckArch, arch == nodeArch, arch)
	if f, err := os.OpenFile(rootPath(s.sys, "/dev/kvm"), os.O_RDWR, 0); err == nil {
		f.Close()
		add(CheckKVM, true, "/dev/kvm")
	} else {
		add(CheckKVM, false, oneLine(err.Error(), 120))
	}
	_, err := os.Stat(rootPath(s.sys, "/sys/fs/cgroup/cgroup.controllers"))
	add(CheckCgroupV2, err == nil, map[bool]string{true: "unified", false: "legacy / hybrid"}[err == nil])
	st, err := os.Stat(rootPath(s.sys, "/run/systemd/system"))
	add(CheckSystemd, err == nil && st.IsDir(), readTrim(rootPath(s.sys, "/proc/1/comm")))
	tools := func(id string, names ...string) {
		var missing []string
		for _, n := range names {
			if _, err := s.sys.LookPath(n); err != nil {
				missing = append(missing, n)
			}
		}
		if len(missing) > 0 {
			add(id, false, "缺 "+strings.Join(missing, " "))
		} else {
			add(id, true, strings.Join(names, " "))
		}
	}
	tools(CheckE2fsprogs, "mke2fs", "resize2fs", "e2fsck")
	tools(CheckNftables, "nft")
	tools(CheckIproute2, "ip", "bridge")
	total, free, err := s.sys.Statfs(s.layout().state)
	need := int64(minFreeBytes)
	if latest := latestImage(s.layout()); latest != "" {
		if m := readImageMeta(s.layout(), latest); m != nil && m.Artifact.Rootfs.Size+(2<<30) > need {
			need = m.Artifact.Rootfs.Size + 2<<30
		}
	}
	if err != nil {
		add(CheckDiskSpace, false, oneLine(err.Error(), 120))
	} else {
		add(CheckDiskSpace, free >= need, fmt.Sprintf("剩余 %s / 共 %s（至少 %s）", gib(free), gib(total), gib(need)))
	}
	return checks, arch, kernel
}

// requiredFailures 是没过的必需项 id（建 VM 前核对）。
func (s *Server) requiredFailures(ctx context.Context) []string {
	checks, _, _ := s.requiredChecks(ctx)
	var out []string
	for _, c := range checks {
		if !c.OK {
			out = append(out, c.ID)
		}
	}
	return out
}

func gib(b int64) string { return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30)) }

// gateCheck 探节点到设备 gate 地址的可达性（GET <gate>/healthz）。
func (s *Server) gateCheck(ctx context.Context, gate string) Check {
	c := Check{ID: CheckGateReachable, Level: CheckRequired}
	u, err := url.Parse(gate)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		c.Detail = "gate 地址不是 http(s) 地址"
		return c
	}
	target := strings.TrimRight(u.Scheme+"://"+u.Host+u.Path, "/") + "/healthz"
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	code, err := s.sys.ProbeHTTP(ctx, target)
	switch {
	case err != nil:
		c.Detail = u.Host + "：" + oneLine(err.Error(), 160)
	case code/100 != 2:
		c.Detail = fmt.Sprintf("%s：HTTP %d", u.Host, code)
	default:
		c.OK = true
		c.Detail = fmt.Sprintf("%s：HTTP %d", u.Host, code)
	}
	return c
}

// warningChecks 是警告项。
func (s *Server) warningChecks(ctx context.Context, kernel string, ci cpuInfo, capa Capacity) []Check {
	var checks []Check
	add := func(id string, ok bool, detail string) {
		checks = append(checks, Check{ID: id, Level: CheckWarning, OK: ok, Detail: detail})
	}
	dmi := strings.TrimSpace(readTrim(rootPath(s.sys, "/sys/class/dmi/id/sys_vendor")) + " " + readTrim(rootPath(s.sys, "/sys/class/dmi/id/product_name")))
	nested := ci.flags["hypervisor"]
	add(CheckNested, !nested, firstNonEmpty(dmi, map[bool]string{true: "hypervisor", false: "bare metal"}[nested]))
	checks = append(checks, kvmAsyncPFCheck(s.sys))
	cpuName := ""
	for _, t := range testedCPUs {
		if ci.vendor == t.vendor && ci.family == t.family && ci.number == t.model {
			cpuName = t.name
		}
	}
	add(CheckCPUTested, cpuName != "", firstNonEmpty(ci.model, ci.vendor)+fmt.Sprintf("（family %d model %#x）", ci.family, ci.number))
	kernelOK := false
	for _, k := range testedHostKernels {
		if kernel == k || strings.HasPrefix(kernel, k+".") || strings.HasPrefix(kernel, k+"-") {
			kernelOK = true
		}
	}
	add(CheckKernelTested, kernelOK, kernel)
	smt := readTrim(rootPath(s.sys, "/sys/devices/system/cpu/smt/active"))
	add(CheckSMT, smt != "1", firstNonEmpty(smt, "unknown"))
	ksm := readTrim(rootPath(s.sys, "/sys/kernel/mm/ksm/run"))
	add(CheckKSM, ksm != "1", firstNonEmpty(ksm, "unknown"))
	swaps := 0
	if raw, err := os.ReadFile(rootPath(s.sys, "/proc/swaps")); err == nil {
		for i, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if i > 0 && strings.TrimSpace(line) != "" {
				swaps++
			}
		}
	}
	add(CheckSwap, swaps == 0, fmt.Sprintf("%d 个 swap 设备", swaps))
	docker := ""
	for _, p := range []string{"/run/docker.sock", "/var/run/docker.sock", "/run/docker.pid"} {
		if _, err := os.Stat(rootPath(s.sys, p)); err == nil {
			docker = p
			break
		}
	}
	add(CheckDocker, docker == "", firstNonEmpty(docker, "none"))
	drops := s.forwardDrops(ctx)
	add(CheckForwardPolicy, len(drops) == 0, firstNonEmpty(strings.Join(drops, "; "), "none"))
	orig := s.config().OrigIPForward
	add(CheckIPForward, orig != "0", fmt.Sprintf("原值 %s，当前 %s", firstNonEmpty(orig, "?"), firstNonEmpty(readTrim(rootPath(s.sys, ipForwardPath)), "?")))
	if capa.DiskTotalBytes > 0 {
		pct := capa.DiskFreeBytes * 100 / capa.DiskTotalBytes
		add(CheckDiskFree, pct >= DiskFreeWarnPercent, fmt.Sprintf("剩余 %d%%", pct))
	}
	return checks
}

// forwardDrops 只读地找节点上别的防火墙把转发设成丢弃的地方（这些规则与 vmd 的 inet 表各管各的，任何一处丢弃
// 都拦得住 VM 流量）。每项是一条事实：
//
//   - nftables（含 iptables-nft，ufw / Docker / 手写 iptables 规则都落在这里）：`nft list chains` 里 hook forward、
//     policy drop 的基链（vmd 自己的表除外）；有 firewalld 的表另记一条（它对区域之外的转发默认 reject）；
//   - ufw：启用着且 DEFAULT_FORWARD_POLICY 是 DROP / REJECT；
//   - iptables-legacy：只在 filter 表已经加载时（/proc/net/ip_tables_names）才读 FORWARD 策略——没加载就去问会把
//     模块加载进来。
//
// 命令失败、文件不在都当没有，不猜。
func (s *Server) forwardDrops(ctx context.Context) []string {
	var out []string
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if raw, err := s.sys.Run(ctx, nil, "nft", "list", "chains"); err == nil {
		out = append(out, nftForwardDrops(string(raw))...)
	}
	ufwOn := false
	for _, line := range strings.Split(readTrim(rootPath(s.sys, "/etc/ufw/ufw.conf")), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && k == "ENABLED" && strings.EqualFold(strings.Trim(v, `"' `), "yes") {
			ufwOn = true
		}
	}
	if ufwOn {
		for _, line := range strings.Split(readTrim(rootPath(s.sys, "/etc/default/ufw")), "\n") {
			k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
			if v = strings.ToUpper(strings.Trim(v, `"' `)); ok && k == "DEFAULT_FORWARD_POLICY" && (v == "DROP" || v == "REJECT") {
				out = append(out, "ufw DEFAULT_FORWARD_POLICY="+v)
			}
		}
	}
	for _, name := range strings.Fields(readTrim(rootPath(s.sys, "/proc/net/ip_tables_names"))) {
		if name != "filter" {
			continue
		}
		bin := "iptables-legacy"
		if _, err := s.sys.LookPath(bin); err != nil {
			bin = "iptables"
		}
		if raw, err := s.sys.Run(ctx, nil, bin, "-S", "FORWARD"); err == nil {
			for _, line := range strings.Split(string(raw), "\n") {
				if f := strings.Fields(line); len(f) == 3 && f[0] == "-P" && f[1] == "FORWARD" && f[2] == "DROP" {
					out = append(out, bin+" FORWARD policy DROP")
				}
			}
		}
	}
	return out
}

// nftForwardDrops 从 `nft list chains` 的输出里找 hook forward、policy drop 的基链（vmd 自己的表除外），另报
// firewalld 的表。
func nftForwardDrops(listing string) []string {
	var out []string
	table, chain := "", ""
	firewalld := false
	for _, line := range strings.Split(listing, "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) >= 3 && f[0] == "table":
			table, chain = f[1]+" "+f[2], ""
			if f[2] == "firewalld" {
				firewalld = true
			}
		case len(f) >= 2 && f[0] == "chain":
			chain = f[1]
		case strings.Contains(line, "hook forward") && strings.Contains(line, "policy drop"):
			if table != "inet "+NFTTable && table != "bridge "+NFTTable {
				out = append(out, table+" "+chain+" policy drop")
			}
		}
	}
	if firewalld {
		out = append(out, "firewalld")
	}
	return out
}

// capacityLocked 算容量（调用方持 s.mu）。
func (s *Server) capacityLocked(metas []*vmMeta) Capacity {
	total := memTotalMiB(s.sys)
	reserve := s.cfg.Settings.MemoryReserveMiB
	if reserve <= 0 {
		reserve = max(int64(DefaultReserveFloorMiB), total*DefaultReservePercent/100)
	}
	c := Capacity{CPUs: readCPUInfo(s.sys).count, MemoryMiB: total, ReserveMiB: reserve, DataDir: s.cfg.StateDir, VMs: len(metas)}
	for _, m := range metas {
		c.AllocatedVCPUs += m.VCPUs
		c.AllocatedMemoryMiB += int64(m.MemoryMiB)
		c.DiskAllocatedGiB += int64(m.DiskGiB)
	}
	c.AvailableMemoryMiB = total - reserve - c.AllocatedMemoryMiB
	c.DiskTotalBytes, c.DiskFreeBytes, _ = s.sys.Statfs(newLayout(s.sys, s.cfg.StateDir).state)
	return c
}

func (s *Server) capacity() Capacity {
	metas := allMetas(s.layout())
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.capacityLocked(metas)
}

func (s *Server) networkView() Network {
	cfg := s.config()
	n := Network{Bridge: BridgeName, Subnet: cfg.Subnet, DNS: resolvers(s.sys), IPForward: readTrim(rootPath(s.sys, ipForwardPath)) == "1"}
	if n.DNS == nil {
		n.DNS = []string{}
	}
	if cfg.Subnet != "" {
		if _, gw, err := parseSubnet(cfg.Subnet); err == nil {
			n.Gateway = gw.String()
		}
	}
	return n
}

// nodeReport 是 GET /v1/node。gate 非空时另查节点到设备 gate 地址的可达性。
func (s *Server) nodeReport(ctx context.Context, gate string) (*NodeReport, error) {
	checks, arch, kernel := s.requiredChecks(ctx)
	if gate != "" {
		checks = append(checks, s.gateCheck(ctx, gate))
	}
	ready := true
	for _, c := range checks {
		ready = ready && c.OK
	}
	ci := readCPUInfo(s.sys)
	capa := s.capacity()
	checks = append(checks, s.warningChecks(ctx, kernel, ci, capa)...)
	return &NodeReport{
		Info: s.info(), Arch: arch, Kernel: kernel, CPUModel: ci.model, Checks: checks, Ready: ready,
		Settings: s.config().Settings, Network: s.networkView(), Capacity: capa, Firecracker: firecrackerState(s.layout()),
		Images: listImages(s.layout()), VMs: s.listVMs(ctx), Ingress: s.ingressState(ctx),
	}, nil
}

// updateSettings 改节点设置：内存预留随时可改；网段只有节点上没有 VM 时才能改（改完重放网络设置）。「没有 VM」的
// 核对与配置落盘在同一把 s.mu 里，与建 VM 的分配互斥：分配要么先落下元数据（这里就看得见、拒绝改网段），要么
// 看到的已是新网段（它先设的网络对不上即 vm_state_conflict，设备重试）。
func (s *Server) updateSettings(ctx context.Context, req Settings) (*Settings, error) {
	if req.MemoryReserveMiB < 0 {
		return nil, newErr(CodeInvalid, "内存预留不能为负")
	}
	if total := memTotalMiB(s.sys); total > 0 && req.MemoryReserveMiB >= total {
		return nil, newErr(CodeInvalid, "内存预留不能超过节点内存")
	}
	subnet := strings.TrimSpace(req.Subnet)
	if subnet != "" {
		n, _, err := parseSubnet(subnet)
		if err != nil {
			return nil, newErr(CodeInvalid, err.Error())
		}
		subnet = n.String()
	}
	s.mu.Lock()
	subnetChanged := subnet != s.cfg.Settings.Subnet
	var active string
	if subnetChanged {
		if n := len(listVMIDs(newLayout(s.sys, s.cfg.StateDir))); n > 0 {
			s.mu.Unlock()
			return nil, newErr(CodeHasVMs, fmt.Sprintf("节点上还有 %d 台 VM，删掉它们才能改网段", n))
		}
		if subnet != "" {
			if err := validateSettingsSubnet(s.sys, subnet); err != nil {
				s.mu.Unlock()
				return nil, newErr(CodeInvalid, err.Error())
			}
			active = subnet
		} else {
			chosen, err := chooseSubnet(s.sys)
			if err != nil {
				s.mu.Unlock()
				return nil, newErr(CodeInvalid, err.Error())
			}
			active = chosen
		}
	}
	s.cfg.Settings.MemoryReserveMiB = req.MemoryReserveMiB
	flush := false
	if subnetChanged {
		s.cfg.Settings.Subnet = subnet
		flush = s.cfg.Subnet != "" && s.cfg.Subnet != active
		s.cfg.Subnet = active
	}
	cfg := s.cfg
	err := writeConfig(s.sys, s.configDir, cfg)
	s.mu.Unlock()
	if err != nil {
		return nil, sysErr("写配置", err)
	}
	if subnetChanged {
		if _, err := applyNetwork(ctx, s.sys, cfg.StateDir, active, flush); err != nil {
			return nil, newErr(CodeSystem, err.Error())
		}
		s.log.Info("vm 网段已改", "subnet", active)
	}
	out := cfg.Settings
	return &out, nil
}
