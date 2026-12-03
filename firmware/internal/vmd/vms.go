package vmd

// VM 生命周期（4.3、5、10）：vms/<id>/ 下的 vm.json 是 vmd 写的元数据（规格、IP / MAC / uid、镜像版本、自动启动、
// 管理员动作的最近错误），runtime.json 是 run-vm 包装写的运行事实（Firecracker 进程号、启动时用的 Firecracker 版本、
// 最近一次退出与它的错误——崩溃、看门狗）。runtime.json 只有包装写（vmd 只在管理员启动前清它的错误，那时包装不在），
// 看门狗要记的原因经看门狗标记交给包装。状态不另存：由实例单元的 systemd 状态、停止标记与本进程里正在进行的动作
// 推出来；systemctl 读不出状态时，读数报 unknown，改动类动作报 vm_system_error，不按「停着」处理。
//
// 分配：IP 从网段的网关之后依次取空闲的；MAC 由 IP 推出（network.go 的 guestMAC）；uid / gid 从固定区间
// [VMUIDBase, VMUIDBase+VMUIDCount) 取空闲的——不建系统用户，jailer 直接以这个数字身份运行 Firecracker。
// 区间选在 systemd 的容器 UID 段（524288–1879048191）之上、2^31 以下，避开常见的用户、subuid 与 systemd 动态段。

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// VM 的 uid / gid 区间。
const (
	VMUIDBase  = 1900000000
	VMUIDCount = 65536
)

const (
	vmMetaFile    = "vm.json"
	vmRuntimeFile = "runtime.json"
	vmConfigFile  = "firecracker.json"
	vmLogFile     = "firecracker.log"
	// vmStoppingMark 是 vmd 的停止标记（内容 graceful / force：force = vmd 已经等过 guest，run-vm 收到 SIGTERM 不必
	// 再等）；vmWatchdogMark 是看门狗 SIGKILL 前留给 run-vm 的原因标记。两者都只属于 run-vm 的这一轮。
	vmStoppingMark = "stopping"
	vmWatchdogMark = "watchdog"
	vmSystemDisk   = "system.ext4"
	// SystemDiskMinBytes 是系统盘文件的最小逻辑大小（稀疏文件，不占实际空间）。
	SystemDiskMinBytes = 16 << 30
	vmDataDisk         = "data.ext4"
	vmKernel           = "vmlinux"
)

var (
	vmIDRE     = regexp.MustCompile(`^[a-z0-9]{8}$`)
	hostnameRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
)

// vmMeta 是 vms/<id>/vm.json。
type vmMeta struct {
	ID           string `json:"id"`
	Hostname     string `json:"hostname"`
	VCPUs        int    `json:"vcpus"`
	MemoryMiB    int    `json:"memory_mib"`
	DiskGiB      int    `json:"disk_gib"`
	IP           string `json:"ip"`
	MAC          string `json:"mac"`
	UID          int    `json:"uid"`
	ImageVersion string `json:"image_version"`
	Autostart    bool   `json:"autostart"`
	CreatedAt    string `json:"created_at"`
	LastError    string `json:"last_error,omitempty"`
	// Creating 为真时盘还没建完：vmd 中途退出会留下这样的半截 VM（报 failed，设备删掉重建）。
	Creating bool `json:"creating,omitempty"`
}

// vmRuntime 是 vms/<id>/runtime.json（run-vm 包装写）。
type vmRuntime struct {
	PID                int    `json:"pid"`
	FirecrackerVersion string `json:"firecracker_version"`
	StartedAt          string `json:"started_at,omitempty"`
	LastError          string `json:"last_error,omitempty"`
	// LastExit 是上一次 Firecracker 结束的缘由：reboot / poweroff / stopped / crashed / watchdog。
	LastExit string `json:"last_exit,omitempty"`
}

func readMeta(l layout, id string) (*vmMeta, error) {
	var m vmMeta
	if err := readJSON(l.vmFile(id, vmMetaFile), &m); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, newErr(CodeNotFound, "节点上没有 VM "+id)
		}
		return nil, sysErr("读 VM 元数据", err)
	}
	return &m, nil
}

func writeMeta(l layout, m *vmMeta) error { return writeJSON0600(l.vmFile(m.ID, vmMetaFile), m) }

func readRuntime(l layout, id string) vmRuntime {
	var rt vmRuntime
	readJSON(l.vmFile(id, vmRuntimeFile), &rt)
	return rt
}

func writeRuntime(l layout, id string, rt vmRuntime) error {
	return writeJSON0600(l.vmFile(id, vmRuntimeFile), rt)
}

// listVMIDs 列出 vms/ 下的 VM id。
func listVMIDs(l layout) []string {
	entries, _ := os.ReadDir(l.vmsDir())
	var out []string
	for _, e := range entries {
		if e.IsDir() && vmIDRE.MatchString(e.Name()) {
			if _, err := os.Stat(filepath.Join(l.vmsDir(), e.Name(), vmMetaFile)); err == nil {
				out = append(out, e.Name())
			}
		}
	}
	sort.Strings(out)
	return out
}

// allMetas 读全部 VM 的元数据，读不出来的跳过（读数、容量展示用）。
func allMetas(l layout) []*vmMeta {
	var out []*vmMeta
	for _, id := range listVMIDs(l) {
		if m, err := readMeta(l, id); err == nil {
			out = append(out, m)
		}
	}
	return out
}

// allMetasStrict 读全部 VM 的元数据，有一份读不出来即报错：分配 IP / uid、核内存时漏掉一台会重复分配、超卖。
func allMetasStrict(l layout) ([]*vmMeta, error) {
	var out []*vmMeta
	for _, id := range listVMIDs(l) {
		m, err := readMeta(l, id)
		if err != nil {
			return nil, newErr(CodeSystem, "VM "+id+" 的元数据读不出来（"+oneLine(err.Error(), 200)+"），修好或删掉它再分配")
		}
		out = append(out, m)
	}
	return out, nil
}

// ---- systemd 单元状态 ----

// unitState 是 systemctl show 的几项。
type unitState struct {
	Active string
	Sub    string
	Result string
}

// activeUnknown 是读不出单元状态时读数用的占位（改动类动作遇到读不出来的状态直接报错，不拿它判断）。
const activeUnknown = "unknown"

// unitStates 一次问出多台 VM 的单元状态。systemctl 失败、或输出里缺了哪台，都报错——不能当成停着。
func (s *Server) unitStates(ctx context.Context, ids []string) (map[string]unitState, error) {
	out := map[string]unitState{}
	if len(ids) == 0 {
		return out, nil
	}
	args := []string{"show", "--property=Id,ActiveState,SubState,Result"}
	for _, id := range ids {
		args = append(args, vmUnit(id))
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	raw, err := s.sys.Run(ctx, nil, "systemctl", args...)
	if err != nil {
		return nil, err
	}
	for _, block := range strings.Split(strings.ReplaceAll(string(raw), "\r", ""), "\n\n") {
		var us unitState
		var unit string
		for _, line := range strings.Split(block, "\n") {
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			switch k {
			case "Id":
				unit = v
			case "ActiveState":
				us.Active = v
			case "SubState":
				us.Sub = v
			case "Result":
				us.Result = v
			}
		}
		if id, ok := strings.CutPrefix(unit, "llmgate-vm@"); ok && us.Active != "" {
			out[strings.TrimSuffix(id, ".service")] = us
		}
	}
	for _, id := range ids {
		if _, ok := out[id]; !ok {
			return nil, fmt.Errorf("systemctl show 没有报告 %s 的状态", vmUnit(id))
		}
	}
	return out, nil
}

func (s *Server) unitState(ctx context.Context, id string) (unitState, error) {
	states, err := s.unitStates(ctx, []string{id})
	if err != nil {
		return unitState{}, err
	}
	return states[id], nil
}

// unitStateView 是给读数用的单元状态：读不出来即 unknown。
func (s *Server) unitStateView(ctx context.Context, id string) unitState {
	us, err := s.unitState(ctx, id)
	if err != nil {
		s.log.Warn("读 VM 单元状态失败", "vm", id, "error", oneLine(err.Error(), 200))
		return unitState{Active: activeUnknown}
	}
	return us
}

// unitStateErr 是改动类动作读单元状态失败时的错误。
func unitStateErr(err error) error { return sysErr("读 VM 单元状态（systemctl show）", err) }

// running 报告单元占着一个 Firecracker（在跑、在拉起、或正等 systemd 重新拉起）。
func (us unitState) running() bool {
	switch us.Active {
	case "active", "activating", "deactivating", "reloading":
		return true
	}
	return false
}

func stoppingMarked(l layout, id string) bool {
	_, err := os.Stat(l.vmFile(id, vmStoppingMark))
	return err == nil
}

// 停止标记的内容。
const (
	stopGraceful = "graceful"
	stopForce    = "force"
)

// writeStopMark 写停止标记：kind 是 stopGraceful 或 stopForce。
func writeStopMark(l layout, id, kind string) error {
	return os.WriteFile(l.vmFile(id, vmStoppingMark), []byte(kind+"\n"), 0o600)
}

// stopForced 报告停止标记写着 force（vmd 已经等过 guest 或者要删这台 VM）：run-vm 收到 SIGTERM 直接结束 Firecracker。
func stopForced(l layout, id string) bool {
	return readTrim(l.vmFile(id, vmStoppingMark)) == stopForce
}

// view 把元数据、运行事实与单元状态合成对外的 VM 读数。
func (s *Server) view(l layout, m *vmMeta, us unitState) VM {
	rt := readRuntime(l, m.ID)
	vm := VM{
		ID: m.ID, Hostname: m.Hostname, VCPUs: m.VCPUs, MemoryMiB: m.MemoryMiB, DiskGiB: m.DiskGiB, IP: m.IP, MAC: m.MAC,
		ImageVersion: m.ImageVersion, FirecrackerVersion: rt.FirecrackerVersion, Autostart: m.Autostart, CreatedAt: m.CreatedAt,
		LastError: m.LastError, HTTPRoutes: readRoutes(l, m.ID),
	}
	if vm.LastError == "" {
		vm.LastError = rt.LastError
	}
	switch busy := s.busyOf(m.ID); {
	case busy != "":
		vm.State = busy
	case m.Creating:
		vm.State = VMFailed
		if vm.LastError == "" {
			vm.LastError = "创建中断（vmd 在建盘时退出），请删除后重建"
		}
	default:
		switch us.Active {
		case "active", "reloading":
			vm.State = VMRunning
			if stoppingMarked(l, m.ID) {
				vm.State = VMStopping
			}
		case "activating":
			vm.State = VMStarting
		case "deactivating":
			vm.State = VMStopping
		case "failed":
			vm.State = VMFailed
			if vm.LastError == "" {
				vm.LastError = "VM 进程异常退出（" + us.Result + "）"
			}
		case activeUnknown:
			vm.State = VMUnknown
		default:
			vm.State = VMStopped
		}
	}
	return vm
}

func (s *Server) listVMs(ctx context.Context) []VM {
	metas := allMetas(s.layout())
	ids := make([]string, len(metas))
	for i, m := range metas {
		ids[i] = m.ID
	}
	states, err := s.unitStates(ctx, ids)
	if err != nil {
		s.log.Warn("读 VM 单元状态失败", "error", oneLine(err.Error(), 200))
	}
	l := s.layout()
	out := make([]VM, 0, len(metas))
	for _, m := range metas {
		us, ok := states[m.ID]
		if !ok {
			us = unitState{Active: activeUnknown}
		}
		out = append(out, s.view(l, m, us))
	}
	return out
}

func (s *Server) getVM(ctx context.Context, id string) (*VM, error) {
	if !vmIDRE.MatchString(id) {
		return nil, newErr(CodeInvalid, "VM id 须是 8 位小写字母与数字")
	}
	l := s.layout()
	m, err := readMeta(l, id)
	if err != nil {
		return nil, err
	}
	vm := s.view(l, m, s.unitStateView(ctx, id))
	return &vm, nil
}

// ---- 建 ----

func normalizeCreate(req *CreateVMRequest) error {
	if !vmIDRE.MatchString(req.ID) {
		return newErr(CodeInvalid, "VM id 须是 8 位小写字母与数字")
	}
	if !hostnameRE.MatchString(req.Hostname) {
		return newErr(CodeInvalid, "主机名须是 1–63 位字母、数字与连字符，不以连字符开头或结尾")
	}
	if req.VCPUs == 0 {
		req.VCPUs = DefaultVCPUs
	}
	if req.MemoryMiB == 0 {
		req.MemoryMiB = DefaultMemoryMiB
	}
	if req.DiskGiB == 0 {
		req.DiskGiB = DefaultDiskGiB
	}
	if err := validateSpec(req.VCPUs, req.MemoryMiB, req.DiskGiB); err != nil {
		return err
	}
	if req.ImageVersion != "" && !imageVersionRE.MatchString(req.ImageVersion) {
		return newErr(CodeInvalid, "镜像版本须形如 YYMMDDHHMM-xxxx")
	}
	return validateIdentity(*req)
}

func validateSpec(vcpus, memoryMiB, diskGiB int) error {
	if vcpus < MinVCPUs || vcpus > MaxVCPUs {
		return newErr(CodeInvalid, fmt.Sprintf("vCPU 须在 %d–%d 之间", MinVCPUs, MaxVCPUs))
	}
	if memoryMiB < MinMemoryMiB || memoryMiB > MaxMemoryMiB {
		return newErr(CodeInvalid, fmt.Sprintf("内存须在 %d–%d GiB 之间", MinMemoryMiB>>10, MaxMemoryMiB>>10))
	}
	if diskGiB < MinDiskGiB || diskGiB > MaxDiskGiB {
		return newErr(CodeInvalid, fmt.Sprintf("数据盘须在 %d–%d GiB 之间", MinDiskGiB, MaxDiskGiB))
	}
	return nil
}

// createVM 建一台 VM：校验 → 分配 → 建盘与种子 → 写单元 → 启动 → 等 22 端口可连。同 id 已在即 vm_exists（带着
// 那台，设备重试时认领）；等开机超时即 vm_boot_timeout，VM 留着（设备可以重试或删除）。
func (s *Server) createVM(ctx context.Context, req CreateVMRequest) (*VM, error) {
	if err := normalizeCreate(&req); err != nil {
		return nil, err
	}
	unlock, err := s.lockVM(req.ID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	l := s.layout()
	if m, err := readMeta(l, req.ID); err == nil {
		vm := s.view(l, m, s.unitStateView(ctx, req.ID))
		return nil, &Error{Code: CodeExists, Msg: "节点上已有 VM " + req.ID, VM: &vm}
	}
	if failed := s.requiredFailures(ctx); len(failed) > 0 {
		return nil, newErr(CodeNodeNotReady, "节点必需项检查没过："+strings.Join(failed, "、"))
	}
	fcDir, _ := currentFirecracker(l)
	if fcDir == "" {
		return nil, newErr(CodeFirecrackerMissing, "节点上还没装 Firecracker")
	}
	image, unpin, err := s.pinImage(l, req.ImageVersion, "节点上还没有完整的 VM 镜像")
	if err != nil {
		return nil, err
	}
	defer unpin()
	ns, err := s.ensureNetwork(ctx)
	if err != nil {
		return nil, err
	}
	meta, err := s.allocate(ctx, req, image, ns)
	if err != nil {
		return nil, err
	}
	start := s.sys.Now()
	s.setBusy(req.ID, VMCreating)
	defer s.setBusy(req.ID, "")
	if err := s.buildDisks(ctx, l, meta, req); err != nil {
		os.RemoveAll(l.vmDir(req.ID))
		s.log.Error("vm 建盘失败", "vm", req.ID, "duration_ms", s.sys.Now().Sub(start).Milliseconds())
		return nil, err
	}
	meta.Creating = false
	if err := writeMeta(l, meta); err != nil {
		return nil, sysErr("写 VM 元数据", err)
	}
	if err := s.writeUnitLimits(ctx, meta); err != nil {
		return nil, err
	}
	if meta.Autostart {
		if err := systemctl(ctx, s.sys, "enable", vmUnit(meta.ID)); err != nil {
			return nil, sysErr("设置自动启动", err)
		}
	}
	s.log.Info("vm 已建盘", "vm", meta.ID, "vcpus", meta.VCPUs, "memory_mib", meta.MemoryMiB, "disk_gib", meta.DiskGiB,
		"image", meta.ImageVersion, "duration_ms", s.sys.Now().Sub(start).Milliseconds())
	return s.startAndWait(ctx, l, meta)
}

// pinImage 在 imgMu 下选定镜像版本（want 空 = 最新的完整版本）、核对它完整，并钉住它（删镜像与清理旧版本都在
// imgMu 下看钉子，所以核对与钉住之间不会被删掉）。missing 是没有任何完整镜像时的说法。
func (s *Server) pinImage(l layout, want, missing string) (string, func(), error) {
	s.imgMu.Lock()
	defer s.imgMu.Unlock()
	image := want
	if image == "" {
		if image = latestImage(l); image == "" {
			return "", nil, newErr(CodeImageMissing, missing)
		}
	}
	if m := readImageMeta(l, image); m == nil || !m.Complete {
		return "", nil, newErr(CodeImageMissing, "节点上没有完整的镜像版本 "+image)
	}
	return image, s.pin(image), nil
}

// allocate 核容量、分配 IP / MAC / uid，落下 creating 的元数据（占住分配）。整段持 s.mu：与改规格的核容量、改网段
// 互斥。ns 是调用方刚设好的网络；网段在这之间被改了（节点设置）即 vm_state_conflict，设备重试即可。
func (s *Server) allocate(ctx context.Context, req CreateVMRequest, image string, ns netState) (*vmMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ns.Subnet == nil || ns.Subnet.String() != s.cfg.Subnet {
		return nil, newErr(CodeStateConflict, "VM 网段刚被修改，请重试")
	}
	l := newLayout(s.sys, s.cfg.StateDir)
	metas, err := allMetasStrict(l)
	if err != nil {
		return nil, err
	}
	capa := s.capacityLocked(metas)
	if int64(req.MemoryMiB) > capa.AvailableMemoryMiB {
		return nil, newErr(CodeCapacity, fmt.Sprintf("节点内存放不下：这台要 %d MiB，还能分配 %d MiB（节点 %d MiB，预留 %d MiB，已分配 %d MiB）",
			req.MemoryMiB, max(capa.AvailableMemoryMiB, 0), capa.MemoryMiB, capa.ReserveMiB, capa.AllocatedMemoryMiB))
	}
	usedIP, usedUID := map[string]bool{}, map[int]bool{}
	for _, m := range metas {
		usedIP[m.IP] = true
		usedUID[m.UID] = true
	}
	var ip net.IP
	for k := uint32(2); k < hostCount(ns.Subnet)+2; k++ {
		if cand := hostIP(ns.Subnet, k); !usedIP[cand.String()] {
			ip = cand
			break
		}
	}
	if ip == nil {
		return nil, newErr(CodeCapacity, "VM 私网 "+ns.Subnet.String()+" 的地址用完了")
	}
	uid := -1
	for i := 0; i < VMUIDCount; i++ {
		if !usedUID[VMUIDBase+i] {
			uid = VMUIDBase + i
			break
		}
	}
	if uid < 0 {
		return nil, newErr(CodeCapacity, "VM 的 uid 区间用完了")
	}
	if err := os.MkdirAll(l.vmDir(req.ID), 0o700); err != nil {
		return nil, sysErr("建 VM 目录", err)
	}
	meta := &vmMeta{
		ID: req.ID, Hostname: req.Hostname, VCPUs: req.VCPUs, MemoryMiB: req.MemoryMiB, DiskGiB: req.DiskGiB,
		IP: ip.String(), MAC: guestMAC(ip), UID: uid, ImageVersion: image, Autostart: req.Autostart,
		CreatedAt: s.now(), Creating: true,
	}
	if err := writeMeta(l, meta); err != nil {
		os.RemoveAll(l.vmDir(req.ID))
		return nil, sysErr("写 VM 元数据", err)
	}
	return meta, nil
}

// buildDisks 建系统盘（镜像 rootfs 的一份拷贝）、链接内核、建数据盘（种子）。
func (s *Server) buildDisks(ctx context.Context, l layout, meta *vmMeta, req CreateVMRequest) error {
	if err := s.copySystemDisk(ctx, l, meta.ID, meta.ImageVersion); err != nil {
		return err
	}
	seedParent := rootPath(s.sys, RuntimeDir)
	if err := makeDataDisk(ctx, s.sys, seedParent, l.vmFile(meta.ID, vmDataDisk), meta.DiskGiB, req); err != nil {
		return sysErr("建数据盘", err)
	}
	return nil
}

// copySystemDisk 把镜像的 rootfs 拷成这台 VM 的系统盘（先拷到临时名，成了再换上），并硬链接镜像内核。
func (s *Server) copySystemDisk(ctx context.Context, l layout, id, image string) error {
	src := filepath.Join(l.imageDir(image), imageRootfsFile)
	tmp := l.vmFile(id, vmSystemDisk+".new")
	os.Remove(tmp)
	if _, err := s.sys.Run(ctx, nil, "cp", "--reflink=auto", "--sparse=always", src, tmp); err != nil {
		os.Remove(tmp)
		return sysErr("拷贝系统盘", err)
	}
	// 镜像的 rootfs 只留了很少的余量：拷贝把系统盘撑到 SystemDiskMinBytes（稀疏，不占实际空间），guest 每次启动
	// 在线 resize2fs，apt 装系统依赖（仓库的 .llmgate/setup.sh）才放得下。
	if fi, err := os.Stat(tmp); err == nil && fi.Size() < SystemDiskMinBytes {
		if err := os.Truncate(tmp, SystemDiskMinBytes); err != nil {
			os.Remove(tmp)
			return sysErr("扩大系统盘", err)
		}
	}
	if err := os.Rename(tmp, l.vmFile(id, vmSystemDisk)); err != nil {
		os.Remove(tmp)
		return sysErr("换上系统盘", err)
	}
	kernel := l.vmFile(id, vmKernel)
	os.Remove(kernel)
	if err := os.Link(filepath.Join(l.imageDir(image), imageKernelFile), kernel); err != nil {
		return sysErr("链接内核", err)
	}
	return nil
}

// writeUnitLimits 写一台 VM 的资源上限 drop-in 并 daemon-reload。
func (s *Server) writeUnitLimits(ctx context.Context, m *vmMeta) error {
	dir := rootPath(s.sys, limitsDropInDir(m.ID))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return sysErr("写单元上限", err)
	}
	if err := writeFileAtomic(filepath.Join(dir, "50-llmgate-limits.conf"), []byte(LimitsDropIn(m.VCPUs, m.MemoryMiB)), 0o644); err != nil {
		return sysErr("写单元上限", err)
	}
	if err := systemctl(ctx, s.sys, "daemon-reload"); err != nil {
		return sysErr("systemctl daemon-reload", err)
	}
	return nil
}

// ---- 启停 ----

// clearErrors 在一次新的启动前清掉上一轮的错误（成功即清空的约定：启动失败会重新写上）。
func (s *Server) clearErrors(l layout, m *vmMeta) {
	if m.LastError != "" {
		m.LastError = ""
		writeMeta(l, m)
	}
	if rt := readRuntime(l, m.ID); rt.LastError != "" {
		rt.LastError = ""
		writeRuntime(l, m.ID, rt)
	}
}

// startAndWait 起实例单元并等 22 端口可连。
func (s *Server) startAndWait(ctx context.Context, l layout, m *vmMeta) (*VM, error) {
	s.setBusy(m.ID, VMStarting)
	defer s.setBusy(m.ID, "")
	os.Remove(l.vmFile(m.ID, vmStoppingMark))
	os.Remove(l.vmFile(m.ID, vmWatchdogMark))
	s.clearErrors(l, m)
	start := s.sys.Now()
	systemctl(ctx, s.sys, "reset-failed", vmUnit(m.ID))
	if err := systemctl(ctx, s.sys, "start", vmUnit(m.ID)); err != nil {
		e := sysErr("启动 VM", err)
		s.recordError(l, m, e.Msg)
		return nil, e
	}
	err := s.waitBoot(ctx, l, m)
	s.setBusy(m.ID, "")
	vm := s.view(l, m, s.unitStateView(ctx, m.ID))
	if err != nil {
		var ve *Error
		if errors.As(err, &ve) {
			ve.VM = &vm
		}
		s.log.Warn("vm 启动未就绪", "vm", m.ID, "duration_ms", s.sys.Now().Sub(start).Milliseconds())
		return nil, err
	}
	s.log.Info("vm 已启动", "vm", m.ID, "duration_ms", s.sys.Now().Sub(start).Milliseconds())
	return &vm, nil
}

// waitBoot 等 VM 的 22 端口从节点连得上；单元先挂了即回它的错。
func (s *Server) waitBoot(ctx context.Context, l layout, m *vmMeta) error {
	deadline := s.sys.Now().Add(s.opt.BootTimeout)
	addr := net.JoinHostPort(m.IP, strconv.Itoa(GuestSSHPort))
	for {
		dctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := s.sys.DialTCP(dctx, addr)
		cancel()
		if err == nil {
			return nil
		}
		// 读不出单元状态（systemctl 一时失败）就接着等，由超时兜底。
		if us, err := s.unitState(ctx, m.ID); err == nil && (us.Active == "failed" || us.Active == "inactive") {
			e := newErr(CodeSystem, "VM 没有起来："+bootFailureReason(readRuntime(l, m.ID), us))
			s.recordError(l, m, e.Msg)
			return e
		}
		if s.sys.Now().After(deadline) {
			e := newErr(CodeBootTimeout, fmt.Sprintf("VM 起来了，但 %s 在 %d 秒内连不上", addr, int(s.opt.BootTimeout/time.Second)))
			s.recordError(l, m, e.Msg)
			return e
		}
		if !sleepCtx(ctx, s.opt.PollInterval) {
			return newErr(CodeBootTimeout, "等 VM 开机时请求被取消")
		}
	}
}

// bootFailureReason 说明单元为什么没起来：包装记下的错误优先。没有错误而上一轮是 guest 自己重启时（Firecracker 退出码 0，
// panic=1 reboot=k 下内核 panic 也是这样），单元是被一轮轮重启耗尽了启动频率上限，可能是系统盘损坏：根盘开机不跑 fsck，
// 再次启动只会再重启一轮，所以直接指向重建系统盘。
func bootFailureReason(rt vmRuntime, us unitState) string {
	if rt.LastError != "" {
		return rt.LastError
	}
	if rt.LastExit == "reboot" {
		return "guest 开机时反复重启，系统盘可能已损坏；再次启动没有用，可以重建系统盘（数据盘不受影响）"
	}
	return "VM 进程退出了（" + firstNonEmpty(us.Result, us.Active) + "）"
}

func (s *Server) recordError(l layout, m *vmMeta, msg string) {
	m.LastError = msg
	writeMeta(l, m)
}

// stopUnit 停一台 VM：先打停止标记；graceful 时经 Firecracker API 发 SendCtrlAltDel（guest 走重启流程、
// Firecracker 退出，包装看到标记后正常退出），等到 StopTimeout；还在就把标记改成 force（run-vm 不再重复等 guest）
// 再 systemctl stop。读不出单元状态即 vm_system_error，不当成已经停着。
func (s *Server) stopUnit(ctx context.Context, l layout, m *vmMeta, graceful bool) error {
	id := m.ID
	us, err := s.unitState(ctx, id)
	if err != nil {
		return unitStateErr(err)
	}
	if !us.running() {
		return nil
	}
	s.setBusy(id, VMStopping)
	defer s.setBusy(id, "")
	start := s.sys.Now()
	kind := stopForce
	if graceful && us.Active == "active" {
		kind = stopGraceful
	}
	if err := writeStopMark(l, id, kind); err != nil {
		return sysErr("写停止标记", err)
	}
	defer os.Remove(l.vmFile(id, vmStoppingMark))
	if kind == stopGraceful {
		if err := sendCtrlAltDel(ctx, s.sys, l.apiSocket(id), m.UID); err == nil {
			deadline := s.sys.Now().Add(s.opt.StopTimeout)
			for s.sys.Now().Before(deadline) {
				if us, err := s.unitState(ctx, id); err == nil && !us.running() {
					s.log.Info("vm 已停止", "vm", id, "graceful", true, "duration_ms", s.sys.Now().Sub(start).Milliseconds())
					return nil
				}
				if !sleepCtx(ctx, s.opt.PollInterval) {
					break
				}
			}
		}
		if err := writeStopMark(l, id, stopForce); err != nil {
			return sysErr("写停止标记", err)
		}
	}
	if err := systemctl(ctx, s.sys, "stop", vmUnit(id)); err != nil {
		return sysErr("停止 VM", err)
	}
	s.log.Info("vm 已停止", "vm", id, "graceful", false, "duration_ms", s.sys.Now().Sub(start).Milliseconds())
	return nil
}

// lifecycle 是 start / stop / restart。
func (s *Server) lifecycle(ctx context.Context, id, action string) (*VM, error) {
	if !vmIDRE.MatchString(id) {
		return nil, newErr(CodeInvalid, "VM id 须是 8 位小写字母与数字")
	}
	unlock, err := s.lockVM(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	l := s.layout()
	m, err := readMeta(l, id)
	if err != nil {
		return nil, err
	}
	if m.Creating {
		return nil, newErr(CodeStateConflict, "这台 VM 没建完，只能删除")
	}
	switch action {
	case "stop":
		if err := s.stopUnit(ctx, l, m, true); err != nil {
			return nil, err
		}
		vm := s.view(l, m, s.unitStateView(ctx, id))
		return &vm, nil
	case "restart":
		if err := s.stopUnit(ctx, l, m, true); err != nil {
			return nil, err
		}
	case "start":
		// 读不出状态也照常 systemctl start（对在跑的单元是空操作），由等开机兜底。
		if us, err := s.unitState(ctx, id); err == nil && us.Active == "active" && !stoppingMarked(l, id) {
			vm := s.view(l, m, us)
			return &vm, nil
		}
	}
	if _, err := s.ensureNetwork(ctx); err != nil {
		return nil, err
	}
	return s.startAndWait(ctx, l, m)
}

// rebuildVM 停机 → 系统盘换成当前（或指定）镜像的一份新拷贝 → 启动。数据盘（身份、家目录）不动。
func (s *Server) rebuildVM(ctx context.Context, id string, req RebuildRequest) (*VM, error) {
	if !vmIDRE.MatchString(id) {
		return nil, newErr(CodeInvalid, "VM id 须是 8 位小写字母与数字")
	}
	if req.ImageVersion != "" && !imageVersionRE.MatchString(req.ImageVersion) {
		return nil, newErr(CodeInvalid, "镜像版本须形如 YYMMDDHHMM-xxxx")
	}
	unlock, err := s.lockVM(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	l := s.layout()
	m, err := readMeta(l, id)
	if err != nil {
		return nil, err
	}
	if m.Creating {
		return nil, newErr(CodeStateConflict, "这台 VM 没建完，只能删除")
	}
	image, unpin, err := s.pinImage(l, req.ImageVersion, "节点上没有可用于重建的完整镜像")
	if err != nil {
		return nil, err
	}
	defer unpin()
	if err := s.stopUnit(ctx, l, m, true); err != nil {
		return nil, err
	}
	start := s.sys.Now()
	s.setBusy(id, VMCreating)
	err = s.copySystemDisk(ctx, l, id, image)
	s.setBusy(id, "")
	if err != nil {
		s.recordError(l, m, err.Error())
		return nil, err
	}
	m.ImageVersion = image
	if err := writeMeta(l, m); err != nil {
		return nil, sysErr("写 VM 元数据", err)
	}
	s.log.Info("vm 系统盘已重建", "vm", id, "image", image, "duration_ms", s.sys.Now().Sub(start).Milliseconds())
	if _, err := s.ensureNetwork(ctx); err != nil {
		return nil, err
	}
	return s.startAndWait(ctx, l, m)
}

// resizeVM 在停机状态下改规格：数据盘只增不减（guest 每次启动都 resize2fs）；vCPU / 内存改写单元上限，
// 配置在下次启动时由 run-vm 重新渲染。内存照样不超卖：核容量与写元数据在同一把 s.mu 里（与建 VM 的分配互斥），
// 扩数据盘失败再把元数据改回去。
func (s *Server) resizeVM(ctx context.Context, id string, req ResizeRequest) (*VM, error) {
	if !vmIDRE.MatchString(id) {
		return nil, newErr(CodeInvalid, "VM id 须是 8 位小写字母与数字")
	}
	unlock, err := s.lockVM(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	l := s.layout()
	m, err := readMeta(l, id)
	if err != nil {
		return nil, err
	}
	if m.Creating {
		return nil, newErr(CodeStateConflict, "这台 VM 没建完，只能删除")
	}
	if us, err := s.unitState(ctx, id); err != nil {
		return nil, unitStateErr(err)
	} else if us.running() {
		return nil, newErr(CodeStateConflict, "改规格要先停机")
	}
	vcpus, mem, disk := m.VCPUs, m.MemoryMiB, m.DiskGiB
	if req.VCPUs != 0 {
		vcpus = req.VCPUs
	}
	if req.MemoryMiB != 0 {
		mem = req.MemoryMiB
	}
	if req.DiskGiB != 0 {
		disk = req.DiskGiB
	}
	if err := validateSpec(vcpus, mem, disk); err != nil {
		return nil, err
	}
	if disk < m.DiskGiB {
		return nil, newErr(CodeInvalid, fmt.Sprintf("数据盘只能扩大（现在 %d GiB）", m.DiskGiB))
	}
	old := *m
	if err := s.reserveSpec(l, m, vcpus, mem, disk); err != nil {
		return nil, err
	}
	if disk > old.DiskGiB {
		if err := os.Truncate(l.vmFile(id, vmDataDisk), int64(disk)<<30); err != nil {
			s.mu.Lock()
			*m = old
			writeMeta(l, m)
			s.mu.Unlock()
			return nil, sysErr("扩大数据盘", err)
		}
	}
	if err := s.writeUnitLimits(ctx, m); err != nil {
		return nil, err
	}
	s.log.Info("vm 规格已改", "vm", id, "vcpus", vcpus, "memory_mib", mem, "disk_gib", disk)
	vm := s.view(l, m, s.unitStateView(ctx, id))
	return &vm, nil
}

// reserveSpec 在 s.mu 里核内存并把新规格写进元数据（与 allocate 互斥：两边看到的已分配内存都是对方写完之后的）。
func (s *Server) reserveSpec(l layout, m *vmMeta, vcpus, mem, disk int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	metas, err := allMetasStrict(l)
	if err != nil {
		return err
	}
	capa := s.capacityLocked(metas)
	if delta := int64(mem - m.MemoryMiB); delta > 0 && delta > capa.AvailableMemoryMiB {
		return newErr(CodeCapacity, fmt.Sprintf("节点内存放不下：要多 %d MiB，还能分配 %d MiB", delta, max(capa.AvailableMemoryMiB, 0)))
	}
	next := *m
	next.VCPUs, next.MemoryMiB, next.DiskGiB = vcpus, mem, disk
	if err := writeMeta(l, &next); err != nil {
		return sysErr("写 VM 元数据", err)
	}
	*m = next
	return nil
}

// setAutostart 开关节点重启后自动起这台 VM（systemctl enable / disable 实例单元）。
func (s *Server) setAutostart(ctx context.Context, id string, on bool) (*VM, error) {
	if !vmIDRE.MatchString(id) {
		return nil, newErr(CodeInvalid, "VM id 须是 8 位小写字母与数字")
	}
	unlock, err := s.lockVM(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	l := s.layout()
	m, err := readMeta(l, id)
	if err != nil {
		return nil, err
	}
	verb := "disable"
	if on {
		verb = "enable"
	}
	if err := systemctl(ctx, s.sys, verb, vmUnit(id)); err != nil {
		return nil, sysErr("设置自动启动", err)
	}
	m.Autostart = on
	if err := writeMeta(l, m); err != nil {
		return nil, sysErr("写 VM 元数据", err)
	}
	vm := s.view(l, m, s.unitStateView(ctx, id))
	return &vm, nil
}

// deleteVM 停机并删除单元、盘、chroot 与 tap；IP 与 uid 随元数据一起释放，HTTP 路由随目录一起删掉（有路由的话
// 重写一次入口路由表）。
func (s *Server) deleteVM(ctx context.Context, id string) error {
	if !vmIDRE.MatchString(id) {
		return newErr(CodeInvalid, "VM id 须是 8 位小写字母与数字")
	}
	unlock, err := s.lockVM(id)
	if err != nil {
		return err
	}
	defer unlock()
	l := s.layout()
	if _, err := os.Stat(l.vmDir(id)); err != nil {
		return newErr(CodeNotFound, "节点上没有 VM "+id)
	}
	// 元数据读不出来也照删（IP 只用来收永久邻居）。
	ip := ""
	if m, err := readMeta(l, id); err == nil {
		ip = m.IP
	}
	hadRoutes := len(readRoutes(l, id)) > 0
	s.setBusy(id, VMStopping)
	defer s.setBusy(id, "")
	unit := vmUnit(id)
	us, err := s.unitState(ctx, id)
	if err != nil {
		return unitStateErr(err)
	}
	if us.running() {
		// 要删的 VM 不必等 guest 落盘：force 让 run-vm 收到 SIGTERM 直接结束 Firecracker。
		writeStopMark(l, id, stopForce)
		if err := systemctl(ctx, s.sys, "stop", unit); err != nil {
			os.Remove(l.vmFile(id, vmStoppingMark))
			return sysErr("停止 VM", err)
		}
	}
	if err := systemctl(ctx, s.sys, "disable", unit); err != nil {
		return sysErr("取消自动启动（systemctl disable）", err)
	}
	systemctl(ctx, s.sys, "reset-failed", unit)
	if err := os.RemoveAll(rootPath(s.sys, limitsDropInDir(id))); err != nil {
		return sysErr("删除单元上限", err)
	}
	systemctl(ctx, s.sys, "daemon-reload")
	removeTap(ctx, s.sys, id, ip)
	if err := os.RemoveAll(l.jailDir(id)); err != nil {
		return sysErr("删除 chroot", err)
	}
	if err := os.RemoveAll(l.vmDir(id)); err != nil {
		return sysErr("删除 VM 目录", err)
	}
	s.mu.Lock()
	delete(s.wdFail, id)
	s.mu.Unlock()
	// 防伪造表里去掉这台（留着也无害：tap 已不在；失败只记下，下次设网时整表重放）。
	if err := applyGuestFilter(ctx, s.sys, s.config().StateDir); err != nil {
		s.log.Warn("删除 VM 后重放防伪造表失败", "vm", id, "error", oneLine(err.Error(), 200))
	}
	if hadRoutes {
		if err := s.syncIngress(ctx, false); err != nil {
			s.log.Warn("删除 VM 后 HTTP 入口没能生效", "vm", id, "error", oneLine(err.Error(), 200))
		}
	}
	s.log.Info("vm 已删除", "vm", id)
	return nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
