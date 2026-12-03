package vmd_test

// VM 生命周期在假节点上的整套验收：假 systemd 按模板单元的重启策略真跑 run-vm 包装（vmd.RunVM），假 jailer 在
// chroot 里起 API socket、「开机」后让 22 端口可连。覆盖建（盘、种子、单元上限、幂等）、启停与重启、guest 重启 /
// 关机 / 崩溃三种退出、看门狗、改规格、重建系统盘、自动启动、删除，以及容量与开机超时；另有防伪造表与永久邻居、
// vmd 不在场时的优雅停机、遗留的停止标记、systemctl 读不出状态、错误在稳定运行后清掉、看门狗认准进程、元数据
// 损坏时拒绝分配、容量与网段的并发不变式、启动时清理残局、请求的自遮蔽。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/vmd"
	"github.com/llm-net/llm-gate/firmware/internal/vmd/vmdtest"
)

const (
	fcVersion = "1.17.0"
	imgV1     = "2609291200-ab12"
	imgV2     = "2609301200-cd34"
	imgV3     = "2610011200-ef56"
)

func decode[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("解码 %s: %v", raw, err)
	}
	return v
}

func errCode(t *testing.T, raw []byte) (string, *vmd.VM) {
	t.Helper()
	b := decode[vmd.ErrorBody](t, raw)
	return b.Error.Code, b.VM
}

func getVM(t *testing.T, h http.Handler, id string) vmd.VM {
	t.Helper()
	rec := vmdtest.Do(h, http.MethodGet, "/v1/vms/"+id, nil)
	if rec.Code != 200 {
		t.Fatalf("GET vm: %d %s", rec.Code, rec.Body)
	}
	return decode[vmd.VM](t, rec.Body.Bytes())
}

// waitState 等 VM 的读数到某个状态（guest 自己重启 / 关机是异步的）。
func waitState(t *testing.T, h http.Handler, id, state string) vmd.VM {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var vm vmd.VM
	for time.Now().Before(deadline) {
		vm = getVM(t, h, id)
		if vm.State == state {
			return vm
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("VM %s 状态 %s，等的是 %s（%s）", id, vm.State, state, vm.LastError)
	return vm
}

func create(t *testing.T, h http.Handler, req vmd.CreateVMRequest) vmd.VM {
	t.Helper()
	rec := vmdtest.DoJSON(h, http.MethodPost, "/v1/vms", req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("建 VM: %d %s", rec.Code, rec.Body)
	}
	return decode[vmd.VM](t, rec.Body.Bytes())
}

func action(t *testing.T, h http.Handler, id, act string, body any) vmd.VM {
	t.Helper()
	rec := vmdtest.DoJSON(h, http.MethodPost, "/v1/vms/"+id+"/"+act, body)
	if rec.Code != 200 {
		t.Fatalf("%s: %d %s", act, rec.Code, rec.Body)
	}
	return decode[vmd.VM](t, rec.Body.Bytes())
}

func TestVMLifecycle(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true})
	h := srv.Handler()
	req := vmdtest.CreateRequest(t, "abcd1234")

	// 还没装 Firecracker 与镜像：拒绝，不动节点。
	rec := vmdtest.DoJSON(h, http.MethodPost, "/v1/vms", req)
	if code, _ := errCode(t, rec.Body.Bytes()); rec.Code != 409 || code != vmd.CodeFirecrackerMissing {
		t.Fatalf("没装 Firecracker 时建 VM = %d %s", rec.Code, rec.Body)
	}
	vmdtest.Provision(t, h, fcVersion, imgV1)
	rep := decode[vmd.NodeReport](t, vmdtest.Do(h, http.MethodGet, "/v1/node", nil).Body.Bytes())
	if !rep.Ready || !rep.CanCreate() || rep.Firecracker.Current != fcVersion || len(rep.Images) != 1 {
		t.Fatalf("节点读数 = %+v", rep)
	}

	vm := create(t, h, req)
	if vm.State != vmd.VMRunning || vm.IP != "10.231.250.2" || vm.MAC != "06:00:0a:e7:fa:02" || vm.ImageVersion != imgV1 ||
		vm.FirecrackerVersion != fcVersion || vm.VCPUs != 2 || vm.MemoryMiB != 4096 || vm.DiskGiB != 32 || vm.LastError != "" {
		t.Fatalf("建好的 VM = %+v", vm)
	}
	if !f.Booted(req.ID) {
		t.Fatal("guest 没起来")
	}

	// 种子：身份在数据盘上，权限与属主按契约；种子目录用完即删。
	ident, ok := f.Identity(req.ID)
	if !ok || ident.HostKeyPrivate != req.HostKeyPrivate || ident.HostKeyPublic != req.HostKeyPublic ||
		ident.AuthorizedKeys != req.AuthorizedKey+"\n" || ident.Hostname != req.Hostname {
		t.Fatalf("种子身份 = %+v", ident)
	}
	want := map[string]vmdtest.SeedEntry{
		".":                                    {Dir: true, Mode: 0o755, UID: 0, GID: 0},
		".llmgate-vm":                          {Dir: true, Mode: 0o700, UID: 0, GID: 0},
		".llmgate-vm/ssh_host_ed25519_key":     {Mode: 0o600, UID: 0, GID: 0},
		".llmgate-vm/ssh_host_ed25519_key.pub": {Mode: 0o644, UID: 0, GID: 0},
		".llmgate-vm/hostname":                 {Mode: 0o644, UID: 0, GID: 0},
		"dev":                                  {Dir: true, Mode: 0o700, UID: 1000, GID: 1000},
		"dev/.ssh":                             {Dir: true, Mode: 0o700, UID: 1000, GID: 1000},
		"dev/.ssh/authorized_keys":             {Mode: 0o600, UID: 1000, GID: 1000},
	}
	if len(ident.Entries) != len(want) {
		t.Fatalf("种子条目 = %+v", ident.Entries)
	}
	for _, e := range ident.Entries {
		w, ok := want[e.Path]
		if !ok || e.Dir != w.Dir || e.Mode != w.Mode || e.UID != w.UID || e.GID != w.GID {
			t.Fatalf("种子条目 %s = %+v，要 %+v", e.Path, e, w)
		}
	}
	if left, _ := filepath.Glob(f.Path(vmd.RuntimeDir + "/seed-*")); len(left) != 0 {
		t.Fatalf("种子目录没删：%v", left)
	}
	// 种子外面包着一层只有 root（vmd 自己）进得去的目录：节点上恰好是 uid 1000 的账号走不到 dev/。
	if ident.SeedParentMode != 0o700 || ident.SeedParentUID != os.Geteuid() {
		t.Fatalf("种子外层目录 = %v uid %d", ident.SeedParentMode, ident.SeedParentUID)
	}
	for _, c := range f.Commands() {
		if strings.Contains(c, "PRIVATE KEY") {
			t.Fatalf("私钥进了命令行：%q", c)
		}
	}

	// 系统盘是镜像 rootfs 的拷贝，内核硬链接；单元上限按规格。
	vmDir := vmd.DefaultStateDir + "/vms/" + req.ID
	if !systemDiskIs(t, f.Path(vmDir+"/system.ext4"), vmdtest.Rootfs(imgV1)) {
		t.Fatal("系统盘不是镜像 rootfs 的拷贝")
	}
	if st, err := os.Stat(f.Path(vmDir + "/data.ext4")); err != nil || st.Size() != 32<<30 {
		t.Fatalf("数据盘 = %v %v", st, err)
	}
	if got := f.ReadFile("/etc/systemd/system/llmgate-vm@abcd1234.service.d/50-llmgate-limits.conf"); got != vmd.LimitsDropIn(2, 4096) {
		t.Fatalf("单元上限 = %q", got)
	}
	if uid, _, ok := f.Owner(vmDir + "/data.ext4"); !ok || uid != vmd.VMUIDBase {
		t.Fatalf("数据盘属主 = %d %v", uid, ok)
	}
	if active, enabled, _ := f.Unit(req.ID); active != "active" || enabled {
		t.Fatalf("单元 = %s enabled=%v", active, enabled)
	}
	if log := f.ReadFile(vmDir + "/firecracker.log"); !strings.Contains(log, "Running Firecracker for abcd1234") {
		t.Fatalf("Firecracker 日志没收进环形文件：%q", log)
	}

	// 同 id 再建：409 vm_exists，带着那台（设备重试时认领）。
	rec = vmdtest.DoJSON(h, http.MethodPost, "/v1/vms", req)
	if code, existing := errCode(t, rec.Body.Bytes()); rec.Code != 409 || code != vmd.CodeExists || existing == nil || existing.IP != vm.IP {
		t.Fatalf("重复建 = %d %s", rec.Code, rec.Body)
	}
	list := decode[vmd.VMList](t, vmdtest.Do(h, http.MethodGet, "/v1/vms", nil).Body.Bytes())
	if len(list.VMs) != 1 || list.VMs[0].ID != req.ID {
		t.Fatalf("列表 = %+v", list)
	}

	// 管理员停止：SendCtrlAltDel → Firecracker 退出 → 包装看到停止标记正常退出，systemd 不再拉起。
	_, _, starts := f.Unit(req.ID)
	vm = action(t, h, req.ID, "stop", nil)
	if vm.State != vmd.VMStopped {
		t.Fatalf("停止后 = %+v", vm)
	}
	if _, running := f.Running(req.ID); running {
		t.Fatal("Firecracker 还在跑")
	}
	if active, _, n := f.Unit(req.ID); active != "inactive" || n != starts {
		t.Fatalf("停止后单元 = %s（拉起 %d 次，之前 %d 次）", active, n, starts)
	}
	if _, err := os.Stat(f.Path(vmDir + "/stopping")); err == nil {
		t.Fatal("停止标记没收")
	}
	if _, err := os.Stat(f.Path(vmd.DefaultStateDir + "/jail/firecracker/" + req.ID)); err == nil {
		t.Fatal("chroot 没收")
	}
	if _, err := os.Stat(f.Path("/sys/class/net/lgvmabcd1234")); err == nil {
		t.Fatal("tap 没收")
	}
	// 停着的再停：幂等。
	if vm = action(t, h, req.ID, "stop", nil); vm.State != vmd.VMStopped {
		t.Fatalf("再停 = %+v", vm)
	}

	// 启动、重启。
	if vm = action(t, h, req.ID, "start", nil); vm.State != vmd.VMRunning {
		t.Fatalf("启动后 = %+v", vm)
	}
	pid, _ := f.Running(req.ID)
	if vm = action(t, h, req.ID, "restart", nil); vm.State != vmd.VMRunning {
		t.Fatalf("重启后 = %+v", vm)
	}
	if pid2, _ := f.Running(req.ID); pid2 == pid {
		t.Fatal("重启没换 Firecracker 进程")
	}

	// guest 重启：Firecracker 以 0 退出、没有停止标记 → 包装要求重启，systemd 重新拉起。
	_, _, starts = f.Unit(req.ID)
	pid, _ = f.Running(req.ID)
	f.Reboot(req.ID)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if p, ok := f.Running(req.ID); ok && p != pid && f.Booted(req.ID) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, _, n := f.Unit(req.ID); n != starts+1 {
		t.Fatalf("guest 重启后拉起次数 %d，之前 %d", n, starts)
	}
	vm = waitState(t, h, req.ID, vmd.VMRunning)
	if vm.LastError != "" {
		t.Fatalf("guest 重启不是错误：%q", vm.LastError)
	}

	// guest 关机：vsock 通知 → 包装结束 Firecracker 并正常退出，systemd 不再拉起。
	if err := f.Poweroff(req.ID); err != nil {
		t.Fatal(err)
	}
	f.WaitUnit(t, req.ID, "inactive")
	if vm = waitState(t, h, req.ID, vmd.VMStopped); vm.LastError != "" {
		t.Fatalf("关机后 = %+v", vm)
	}
	if _, running := f.Running(req.ID); running {
		t.Fatal("关机后 Firecracker 还在跑")
	}

	// 改规格：停机时才行，数据盘只增不减。
	vm = action(t, h, req.ID, "resize", vmd.ResizeRequest{VCPUs: 4, MemoryMiB: 8192, DiskGiB: 48})
	if vm.VCPUs != 4 || vm.MemoryMiB != 8192 || vm.DiskGiB != 48 {
		t.Fatalf("改规格后 = %+v", vm)
	}
	if st, _ := os.Stat(f.Path(vmDir + "/data.ext4")); st.Size() != 48<<30 {
		t.Fatalf("数据盘没扩：%d", st.Size())
	}
	if got := f.ReadFile("/etc/systemd/system/llmgate-vm@abcd1234.service.d/50-llmgate-limits.conf"); got != vmd.LimitsDropIn(4, 8192) {
		t.Fatalf("单元上限没改：%q", got)
	}
	rec = vmdtest.DoJSON(h, http.MethodPost, "/v1/vms/"+req.ID+"/resize", vmd.ResizeRequest{DiskGiB: 40})
	if code, _ := errCode(t, rec.Body.Bytes()); rec.Code != 400 || code != vmd.CodeInvalid {
		t.Fatalf("缩数据盘 = %d %s", rec.Code, rec.Body)
	}
	action(t, h, req.ID, "start", nil)
	cfg := f.ReadFile(vmDir + "/firecracker.json")
	if !strings.Contains(cfg, `"vcpu_count": 4`) || !strings.Contains(cfg, `"mem_size_mib": 8192`) {
		t.Fatalf("新规格没进 Firecracker 配置：%s", cfg)
	}
	rec = vmdtest.DoJSON(h, http.MethodPost, "/v1/vms/"+req.ID+"/resize", vmd.ResizeRequest{VCPUs: 2})
	if code, _ := errCode(t, rec.Body.Bytes()); rec.Code != 409 || code != vmd.CodeStateConflict {
		t.Fatalf("开着改规格 = %d %s", rec.Code, rec.Body)
	}

	// 重建系统盘：换成最新镜像，数据盘（身份）不动。
	vmdtest.Provision(t, h, fcVersion, imgV2)
	vm = action(t, h, req.ID, "rebuild", nil)
	if vm.State != vmd.VMRunning || vm.ImageVersion != imgV2 {
		t.Fatalf("重建后 = %+v", vm)
	}
	if !systemDiskIs(t, f.Path(vmDir+"/system.ext4"), vmdtest.Rootfs(imgV2)) {
		t.Fatal("系统盘没换成新镜像")
	}
	if again, _ := f.Identity(req.ID); again.HostKeyPrivate != req.HostKeyPrivate {
		t.Fatal("重建动了数据盘")
	}
	// 指定一个不存在的版本重建：image_missing。
	rec = vmdtest.DoJSON(h, http.MethodPost, "/v1/vms/"+req.ID+"/rebuild", vmd.RebuildRequest{ImageVersion: imgV3})
	if code, _ := errCode(t, rec.Body.Bytes()); rec.Code != 409 || code != vmd.CodeImageMissing {
		t.Fatalf("重建到不存在的版本 = %d %s", rec.Code, rec.Body)
	}

	// 自动启动。
	rec = vmdtest.DoJSON(h, http.MethodPut, "/v1/vms/"+req.ID+"/autostart", vmd.AutostartRequest{Autostart: true})
	if rec.Code != 200 || !decode[vmd.VM](t, rec.Body.Bytes()).Autostart {
		t.Fatalf("自动启动 = %d %s", rec.Code, rec.Body)
	}
	if _, enabled, _ := f.Unit(req.ID); !enabled {
		t.Fatal("单元没 enable")
	}

	// 删除：停机、收单元、盘、chroot、tap；IP 与 uid 释放给下一台。
	if rec = vmdtest.Do(h, http.MethodDelete, "/v1/vms/"+req.ID, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("删除 = %d %s", rec.Code, rec.Body)
	}
	if _, running := f.Running(req.ID); running {
		t.Fatal("删除后 Firecracker 还在跑")
	}
	for _, p := range []string{vmDir, vmd.DefaultStateDir + "/jail/firecracker/" + req.ID, "/etc/systemd/system/llmgate-vm@abcd1234.service.d", "/sys/class/net/lgvmabcd1234"} {
		if _, err := os.Stat(f.Path(p)); err == nil {
			t.Fatalf("删除后 %s 还在", p)
		}
	}
	if active, enabled, _ := f.Unit(req.ID); active != "inactive" || enabled {
		t.Fatalf("删除后单元 = %s enabled=%v", active, enabled)
	}
	if rec = vmdtest.Do(h, http.MethodGet, "/v1/vms/"+req.ID, nil); rec.Code != 404 {
		t.Fatalf("删除后再读 = %d", rec.Code)
	}
	next := create(t, h, vmdtest.CreateRequest(t, "efgh5678"))
	if next.IP != vm.IP || next.ImageVersion != imgV2 {
		t.Fatalf("地址没回收或没用最新镜像：%+v", next)
	}
}

func TestVMCrashAndWatchdog(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true})
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)
	req := vmdtest.CreateRequest(t, "crash001")
	create(t, h, req)

	// Firecracker 崩溃：非零退出 → 包装要求重启，最近错误记下原因。
	pid, _ := f.Running(req.ID)
	f.Crash(req.ID, 1)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if p, ok := f.Running(req.ID); ok && p != pid && f.Booted(req.ID) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	vm := waitState(t, h, req.ID, vmd.VMRunning)
	if !strings.Contains(vm.LastError, "Firecracker 异常退出（exit 1）") {
		t.Fatalf("崩溃后的最近错误 = %q", vm.LastError)
	}
	// 管理员启动成功即清空。
	action(t, h, req.ID, "stop", nil)
	if vm = action(t, h, req.ID, "start", nil); vm.LastError != "" {
		t.Fatalf("启动成功后最近错误没清：%q", vm.LastError)
	}

	// 看门狗：API 不应答，连续两拍后 SIGKILL，systemd 拉起。
	pid, _ = f.Running(req.ID)
	srv.WatchdogPass(t.Context())
	if p, _ := f.Running(req.ID); p != pid {
		t.Fatal("API 正常时看门狗不该动手")
	}
	f.Hang(req.ID)
	srv.WatchdogPass(t.Context())
	if p, _ := f.Running(req.ID); p != pid {
		t.Fatal("一次探不通不该动手")
	}
	srv.WatchdogPass(t.Context())
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if p, ok := f.Running(req.ID); ok && p != pid && f.Booted(req.ID) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if p, ok := f.Running(req.ID); !ok || p == pid {
		t.Fatal("看门狗没把卡死的 Firecracker 交给 systemd 拉起")
	}
	vm = waitState(t, h, req.ID, vmd.VMRunning)
	if !strings.Contains(vm.LastError, "看门狗") {
		t.Fatalf("看门狗动手后的最近错误 = %q", vm.LastError)
	}
}

func TestVMCapacityAndBootTimeout(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true, Node: vmdtest.Options{MemoryMiB: 16 << 10}})
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)
	a := vmdtest.CreateRequest(t, "cap00001")
	a.MemoryMiB = 8192
	create(t, h, a)
	// 16 GiB 节点、预留 max(2 GiB, 10%) = 2 GiB、已分配 8 GiB：再要 8 GiB 放不下（内存不超卖）。
	b := vmdtest.CreateRequest(t, "cap00002")
	b.MemoryMiB = 8192
	rec := vmdtest.DoJSON(h, http.MethodPost, "/v1/vms", b)
	if code, _ := errCode(t, rec.Body.Bytes()); rec.Code != 409 || code != vmd.CodeCapacity {
		t.Fatalf("超容量 = %d %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(f.Path(vmd.DefaultStateDir + "/vms/cap00002")); err == nil {
		t.Fatal("被拒的 VM 留下了目录")
	}
	capa := decode[vmd.NodeReport](t, vmdtest.Do(h, http.MethodGet, "/v1/node", nil).Body.Bytes()).Capacity
	if capa.MemoryMiB != 16384 || capa.ReserveMiB != 2048 || capa.AllocatedMemoryMiB != 8192 || capa.AvailableMemoryMiB != 6144 ||
		capa.AllocatedVCPUs != 2 || capa.CPUs != 16 || capa.VMs != 1 || capa.DiskAllocatedGiB != 32 {
		t.Fatalf("容量 = %+v", capa)
	}
	// 关着的 VM 同样占着内存份额。
	action(t, h, a.ID, "stop", nil)
	if rec = vmdtest.DoJSON(h, http.MethodPost, "/v1/vms", b); rec.Code != 409 {
		t.Fatalf("关着的 VM 不该让出内存：%d", rec.Code)
	}
	// 放得下的规格照常建；22 端口一直连不上 → vm_boot_timeout，VM 留着（带在错误体里）。
	b.MemoryMiB = 4096
	f.SetBoot(b.ID, false)
	rec = vmdtest.DoJSON(h, http.MethodPost, "/v1/vms", b)
	code, vm := errCode(t, rec.Body.Bytes())
	if rec.Code != http.StatusGatewayTimeout || code != vmd.CodeBootTimeout || vm == nil || vm.ID != b.ID {
		t.Fatalf("开机超时 = %d %s", rec.Code, rec.Body)
	}
	if got := getVM(t, h, b.ID); got.State != vmd.VMRunning || !strings.Contains(got.LastError, "连不上") {
		t.Fatalf("超时后的 VM = %+v", got)
	}
	// 重试删除即可。
	if rec = vmdtest.Do(h, http.MethodDelete, "/v1/vms/"+b.ID, nil); rec.Code != 204 {
		t.Fatalf("删除 = %d", rec.Code)
	}
}

func TestVMStartFailureSurfacesWrapperError(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true})
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)
	req := vmdtest.CreateRequest(t, "fail0001")
	create(t, h, req)
	action(t, h, req.ID, "stop", nil)
	// 盘丢了：包装以 ExitConfig 结束（不再拉起），vmd 把原因带回来。
	os.Remove(f.Path(vmd.DefaultStateDir + "/vms/" + req.ID + "/data.ext4"))
	rec := vmdtest.DoJSON(h, http.MethodPost, "/v1/vms/"+req.ID+"/start", nil)
	code, vm := errCode(t, rec.Body.Bytes())
	if rec.Code != 500 || code != vmd.CodeSystem || vm == nil || vm.State != vmd.VMFailed || !strings.Contains(vm.LastError, "data.ext4") {
		t.Fatalf("起不来 = %d %s", rec.Code, rec.Body)
	}
	if active, _, _ := f.Unit(req.ID); active != "failed" {
		t.Fatalf("单元 = %s", active)
	}
}

// 系统盘坏了的样子：guest 每一轮都自己重启（Firecracker 退出码 0），包装不记错误，单元耗尽启动频率上限后停下。
// 这时不能只说「进程退出了」：要指向重建系统盘，否则操作者只会反复点启动。
func TestVMStartFailureAfterGuestBootLoop(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true})
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)
	req := vmdtest.CreateRequest(t, "loop0001")
	create(t, h, req)
	action(t, h, req.ID, "stop", nil)
	f.SetBoot(req.ID, false)

	type result struct {
		code int
		body []byte
	}
	done := make(chan result, 1)
	go func() {
		rec := vmdtest.DoJSON(h, http.MethodPost, "/v1/vms/"+req.ID+"/start", nil)
		done <- result{rec.Code, rec.Body.Bytes()}
	}()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case got := <-done:
			code, vm := errCode(t, got.body)
			if got.code != 500 || code != vmd.CodeSystem || vm == nil || !strings.Contains(vm.LastError, "重建系统盘") {
				t.Fatalf("开机循环 = %d %s", got.code, got.body)
			}
			return
		case <-deadline:
			t.Fatal("启动没有返回")
		case <-time.After(5 * time.Millisecond):
			f.Reboot(req.ID)
		}
	}
}

func TestCreateValidation(t *testing.T) {
	srv, _ := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true})
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)
	other := vmdtest.NewIdentity(t)
	cases := map[string]func(r *vmd.CreateVMRequest){
		"id":       func(r *vmd.CreateVMRequest) { r.ID = "ABC" },
		"hostname": func(r *vmd.CreateVMRequest) { r.Hostname = "-bad" },
		"vcpus":    func(r *vmd.CreateVMRequest) { r.VCPUs = 17 },
		"memory":   func(r *vmd.CreateVMRequest) { r.MemoryMiB = 1024 },
		"disk":     func(r *vmd.CreateVMRequest) { r.DiskGiB = 1024 },
		"image":    func(r *vmd.CreateVMRequest) { r.ImageVersion = "../x" },
		"no key":   func(r *vmd.CreateVMRequest) { r.HostKeyPrivate = "" },
		"not pair": func(r *vmd.CreateVMRequest) { r.HostKeyPublic = other.HostKeyPublic },
		"pub note": func(r *vmd.CreateVMRequest) { r.HostKeyPublic += " comment" },
		"ak lines": func(r *vmd.CreateVMRequest) { r.AuthorizedKey += "\nssh-ed25519 AAAA evil" },
		"ak empty": func(r *vmd.CreateVMRequest) { r.AuthorizedKey = "" },
		"ak junk":  func(r *vmd.CreateVMRequest) { r.AuthorizedKey = "command=x y z" },
	}
	for name, mut := range cases {
		req := vmdtest.CreateRequest(t, "val00001")
		keyPart := req.HostKeyPrivate[40:80]
		mut(&req)
		rec := vmdtest.DoJSON(h, http.MethodPost, "/v1/vms", req)
		code, _ := errCode(t, rec.Body.Bytes())
		if rec.Code != 400 || code != vmd.CodeInvalid {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), "PRIVATE KEY") || bytes.Contains(rec.Body.Bytes(), []byte(keyPart)) {
			t.Fatalf("%s: 错误体回显了私钥", name)
		}
	}
	// 缺省规格。
	req := vmdtest.CreateRequest(t, "def00001")
	req.VCPUs, req.MemoryMiB, req.DiskGiB = 0, 0, 0
	vm := create(t, h, req)
	if vm.VCPUs != vmd.DefaultVCPUs || vm.MemoryMiB != vmd.DefaultMemoryMiB || vm.DiskGiB != vmd.DefaultDiskGiB {
		t.Fatalf("缺省规格 = %+v", vm)
	}
	// 自遮蔽。
	for _, s := range []string{req.String(), req.GoString()} {
		if strings.Contains(s, "PRIVATE") {
			t.Fatalf("CreateVMRequest 没遮蔽：%s", s)
		}
	}
}

func TestNodeNotReadyRefusesCreate(t *testing.T) {
	srv, _ := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true, Node: vmdtest.Options{NoKVM: true}})
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)
	rec := vmdtest.DoJSON(h, http.MethodPost, "/v1/vms", vmdtest.CreateRequest(t, "nokvm001"))
	if code, _ := errCode(t, rec.Body.Bytes()); rec.Code != 409 || code != vmd.CodeNodeNotReady || !strings.Contains(rec.Body.String(), "kvm") {
		t.Fatalf("没有 KVM 建 VM = %d %s", rec.Code, rec.Body)
	}
}

// systemDiskIs 核对系统盘是镜像 rootfs 的拷贝、撑到了 vmd.SystemDiskMinBytes：只读开头那一段与文件大小——系统盘是
// 16 GiB 的稀疏文件，整份读进内存会把测试进程撑爆。
func systemDiskIs(t *testing.T, path string, rootfs []byte) bool {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil || st.Size() != vmd.SystemDiskMinBytes {
		t.Logf("系统盘大小 = %v（err=%v），期望 %d", st, err, int64(vmd.SystemDiskMinBytes))
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	head := make([]byte, len(rootfs))
	if _, err := io.ReadFull(file, head); err != nil {
		return false
	}
	return bytes.Equal(head, rootfs)
}

// waitRelaunch 等 VM 换了一个 Firecracker（旧的是 pid）并且 guest 起来了。
func waitRelaunch(t *testing.T, f *vmdtest.FakeSystem, id string, pid int) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if p, ok := f.Running(id); ok && p != pid && f.Booted(id) {
			return p
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("VM %s 没有被重新拉起", id)
	return 0
}

// restartVMD 在同一个假节点上起一个新的 vmd（模拟 vmd 进程重启），测试结束时停掉。
func restartVMD(t *testing.T, f *vmdtest.FakeSystem) *vmd.Server {
	t.Helper()
	srv, err := vmd.New(vmd.Options{Sys: f, Version: "fake", Logger: slog.New(slog.DiscardHandler),
		BootTimeout: 3 * time.Second, StopTimeout: 2 * time.Second, PollInterval: 10 * time.Millisecond, WatchdogInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	t.Cleanup(srv.Stop)
	return srv
}

func TestCreateVMRequestRedacted(t *testing.T) {
	req := vmdtest.CreateRequest(t, "red00001")
	keyBody := strings.Split(strings.TrimSpace(req.HostKeyPrivate), "\n")[1]
	akBody := strings.Fields(req.AuthorizedKey)[1]
	leaks := func(s string) bool {
		return strings.Contains(s, "PRIVATE") || strings.Contains(s, keyBody) || strings.Contains(s, akBody)
	}
	for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
		for _, v := range []any{req, &req} {
			if out := fmt.Sprintf(format, v); leaks(out) || !strings.Contains(out, "red00001") {
				t.Fatalf("%s（%T）没遮蔽：%s", format, v, out)
			}
		}
	}
	var buf bytes.Buffer
	for _, h := range []slog.Handler{slog.NewTextHandler(&buf, nil), slog.NewJSONHandler(&buf, nil)} {
		l := slog.New(h)
		l.Info("建 VM", "req", req)
		l.Info("建 VM", "req", &req)
		l.Info("建 VM", slog.Any("req", req))
	}
	if out := buf.String(); leaks(out) || !strings.Contains(out, "red00001") || !strings.Contains(out, "REDACTED") {
		t.Fatalf("slog 没遮蔽：%s", out)
	}
	// JSON 是线上的请求体（只经 SSH 通道交给 vmd 一次）：私钥原样在里面，vmd 解得出来。
	raw, err := json.Marshal(&req)
	if err != nil {
		t.Fatal(err)
	}
	var back vmd.CreateVMRequest
	if err := json.Unmarshal(raw, &back); err != nil || back.HostKeyPrivate != req.HostKeyPrivate || back.AuthorizedKey != req.AuthorizedKey {
		t.Fatalf("线上请求体不完整：%v", err)
	}
}

// 防伪造：每台 VM 的 tap 只认自己的 MAC / IP（bridge 表整表由元数据生成），节点对它的 IP 钉永久邻居；停机收邻居、
// 删除收规则；元数据读不出来的 VM 不进表（它的 tap 由 lgvm* 兜底整个丢弃）。
func TestAntiSpoofing(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true})
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)
	a := create(t, h, vmdtest.CreateRequest(t, "spoof001"))
	b := create(t, h, vmdtest.CreateRequest(t, "spoof002"))
	guest := func(vm vmd.VM) vmd.NFTGuest { return vmd.NFTGuest{ID: vm.ID, IP: vm.IP, MAC: vm.MAC} }
	if got, want := f.NFTBridgeScript(), vmd.NFTBridgeScript([]vmd.NFTGuest{guest(a), guest(b)}); got != want {
		t.Fatalf("防伪造表 = %s\n要 %s", got, want)
	}
	neigh := func(vms ...vmd.VM) string {
		var out []string
		for _, vm := range vms {
			out = append(out, vm.IP+" lladdr "+vm.MAC+" nud permanent")
		}
		return strings.Join(out, ",")
	}
	if got := strings.Join(f.Neighbours(), ","); got != neigh(a, b) {
		t.Fatalf("永久邻居 = %s", got)
	}
	action(t, h, a.ID, "stop", nil)
	if got := strings.Join(f.Neighbours(), ","); got != neigh(b) {
		t.Fatalf("停机后永久邻居 = %s", got)
	}
	if !strings.Contains(f.NFTBridgeScript(), "guest_"+a.ID) {
		t.Fatal("停着的 VM 也该留在防伪造表里")
	}
	if rec := vmdtest.Do(h, http.MethodDelete, "/v1/vms/"+a.ID, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("删除 = %d %s", rec.Code, rec.Body)
	}
	if got, want := f.NFTBridgeScript(), vmd.NFTBridgeScript([]vmd.NFTGuest{guest(b)}); got != want {
		t.Fatalf("删除后的防伪造表 = %s", got)
	}
	if err := os.WriteFile(f.Path(vmd.DefaultStateDir+"/vms/"+b.ID+"/vm.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	restartVMD(t, f)
	if got := f.NFTBridgeScript(); got != vmd.NFTBridgeScript(nil) {
		t.Fatalf("元数据读不出来的 VM 不该放行：%s", got)
	}
}

// systemctl stop（节点关机、vmd 不在场）：run-vm 先经 API 发 SendCtrlAltDel 让 guest 自己关，等 StopGrace；guest 不理
// 才 SIGTERM。vmd 自己停机时它先等过一轮，停止标记写 force，run-vm 不再重复等。
func TestSystemdStopIsGraceful(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true})
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)
	req := vmdtest.CreateRequest(t, "grace001")
	create(t, h, req)
	unit := "llmgate-vm@" + req.ID + ".service"
	halts := func() string { return strings.Join(f.Halts(req.ID), ",") }

	if _, err := f.Run(t.Context(), nil, "systemctl", "stop", unit); err != nil {
		t.Fatal(err)
	}
	if got := halts(); got != "ctrl-alt-del" {
		t.Fatalf("systemctl stop 对 Firecracker 做的 = %s", got)
	}
	if vm := getVM(t, h, req.ID); vm.State != vmd.VMStopped || vm.LastError != "" {
		t.Fatalf("停机后 = %+v", vm)
	}

	// guest 不理 Ctrl+Alt+Del：等满 StopGrace 再 SIGTERM。
	f.SetRunTimings(200*time.Millisecond, 0)
	action(t, h, req.ID, "start", nil)
	f.IgnoreCtrlAltDel(req.ID, true)
	start := time.Now()
	if _, err := f.Run(t.Context(), nil, "systemctl", "stop", unit); err != nil {
		t.Fatal(err)
	}
	if got := halts(); got != "ctrl-alt-del,ctrl-alt-del,signal terminated" {
		t.Fatalf("guest 不理时 = %s", got)
	}
	if d := time.Since(start); d < 200*time.Millisecond {
		t.Fatalf("没等 StopGrace 就结束了（%v）", d)
	}

	// vmd 停机：它发一次 SendCtrlAltDel、等 StopTimeout，再 force 停；run-vm 的 StopGrace 再长也不重复等。
	f.SetRunTimings(time.Minute, 0)
	action(t, h, req.ID, "start", nil)
	start = time.Now()
	if vm := action(t, h, req.ID, "stop", nil); vm.State != vmd.VMStopped {
		t.Fatalf("vmd 停机后 = %+v", vm)
	}
	if got := halts(); got != "ctrl-alt-del,ctrl-alt-del,signal terminated,ctrl-alt-del,signal terminated" {
		t.Fatalf("vmd 停机时 = %s", got)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Fatalf("vmd 停机等了两轮（%v）", d)
	}
}

// 停止标记只属于 run-vm 的这一轮：vmd 中途退出留下的标记在 vmd 重启时清掉；停着的 VM 带着旧标记被 vmd 之外的
// systemctl start 拉起，run-vm 一上来就清掉它。两种情况下 VM 都显示在跑、guest 重启照常拉起而不是被当成停机。
func TestStaleStopMark(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true})
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)
	req := vmdtest.CreateRequest(t, "stale001")
	create(t, h, req)
	mark := f.Path(vmd.DefaultStateDir + "/vms/" + req.ID + "/stopping")
	rebootRelaunches := func(h http.Handler) {
		t.Helper()
		_, _, starts := f.Unit(req.ID)
		pid, _ := f.Running(req.ID)
		f.Reboot(req.ID)
		waitRelaunch(t, f, req.ID, pid)
		if _, _, n := f.Unit(req.ID); n != starts+1 {
			t.Fatalf("guest 重启后拉起次数 %d，之前 %d", n, starts)
		}
		waitState(t, h, req.ID, vmd.VMRunning)
	}

	if err := os.WriteFile(mark, []byte("graceful\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if vm := getVM(t, h, req.ID); vm.State != vmd.VMStopping {
		t.Fatalf("带着标记 = %+v", vm)
	}
	h2 := restartVMD(t, f).Handler()
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("vmd 重启没清掉遗留的停止标记")
	}
	if vm := getVM(t, h2, req.ID); vm.State != vmd.VMRunning {
		t.Fatalf("vmd 重启后 = %+v", vm)
	}
	rebootRelaunches(h2)

	action(t, h2, req.ID, "stop", nil)
	if err := os.WriteFile(mark, []byte("graceful\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Run(t.Context(), nil, "systemctl", "start", "llmgate-vm@"+req.ID+".service"); err != nil {
		t.Fatal(err)
	}
	waitState(t, h2, req.ID, vmd.VMRunning)
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("run-vm 没清掉上一轮的停止标记")
	}
	rebootRelaunches(h2)
}

// systemctl show 失败：读数报 unknown；停、改规格、重建、删除报 vm_system_error，不当成停着（不会在开着时扩盘或
// 删盘）；看门狗这一拍跳过。disable 失败时删除报错。
func TestUnitStateErrors(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true})
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)
	req := vmdtest.CreateRequest(t, "unkn0001")
	create(t, h, req)
	pid, _ := f.Running(req.ID)
	vmDir := vmd.DefaultStateDir + "/vms/" + req.ID

	f.FailCommand("systemctl show")
	if vm := getVM(t, h, req.ID); vm.State != vmd.VMUnknown {
		t.Fatalf("读不出状态时 = %+v", vm)
	}
	if list := decode[vmd.VMList](t, vmdtest.Do(h, http.MethodGet, "/v1/vms", nil).Body.Bytes()); len(list.VMs) != 1 || list.VMs[0].State != vmd.VMUnknown {
		t.Fatalf("列表 = %+v", list)
	}
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/v1/vms/" + req.ID + "/stop", nil},
		{http.MethodPost, "/v1/vms/" + req.ID + "/resize", vmd.ResizeRequest{DiskGiB: 48}},
		{http.MethodPost, "/v1/vms/" + req.ID + "/rebuild", nil},
		{http.MethodDelete, "/v1/vms/" + req.ID, nil},
	} {
		rec := vmdtest.DoJSON(h, c.method, c.path, c.body)
		if code, _ := errCode(t, rec.Body.Bytes()); rec.Code != 500 || code != vmd.CodeSystem {
			t.Fatalf("%s %s = %d %s", c.method, c.path, rec.Code, rec.Body)
		}
	}
	if p, ok := f.Running(req.ID); !ok || p != pid {
		t.Fatal("读不出状态时动了在跑的 VM")
	}
	if st, err := os.Stat(f.Path(vmDir + "/data.ext4")); err != nil || st.Size() != 32<<30 {
		t.Fatalf("读不出状态时动了数据盘：%v %v", st, err)
	}
	f.Hang(req.ID)
	for i := 0; i < 4; i++ {
		srv.WatchdogPass(t.Context())
	}
	if p, _ := f.Running(req.ID); p != pid {
		t.Fatal("读不出状态时看门狗动了手")
	}
	f.ClearFailures()

	f.FailCommand("systemctl disable")
	rec := vmdtest.Do(h, http.MethodDelete, "/v1/vms/"+req.ID, nil)
	if code, _ := errCode(t, rec.Body.Bytes()); rec.Code != 500 || code != vmd.CodeSystem {
		t.Fatalf("disable 失败时删除 = %d %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(f.Path(vmDir)); err != nil {
		t.Fatal("disable 失败却删了 VM 目录")
	}
	f.ClearFailures()
	if rec = vmdtest.Do(h, http.MethodDelete, "/v1/vms/"+req.ID, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("重试删除 = %d %s", rec.Code, rec.Body)
	}
}

// systemd 拉起后稳定跑过 ClearErrorAfter，上一轮的错误（崩溃、看门狗）清掉；看门狗的原因记在运行事实（run-vm 写），
// 不进元数据。
func TestErrorClearsAfterStableRestart(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true})
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)
	f.SetRunTimings(0, 300*time.Millisecond)
	req := vmdtest.CreateRequest(t, "clear001")
	create(t, h, req)
	vmDir := vmd.DefaultStateDir + "/vms/" + req.ID
	waitCleared := func() {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if getVM(t, h, req.ID).LastError == "" {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("稳定运行后错误没清：%q", getVM(t, h, req.ID).LastError)
	}

	pid, _ := f.Running(req.ID)
	f.Crash(req.ID, 1)
	pid = waitRelaunch(t, f, req.ID, pid)
	if vm := getVM(t, h, req.ID); !strings.Contains(vm.LastError, "异常退出") {
		t.Fatalf("崩溃后 = %q", vm.LastError)
	}
	waitCleared()

	f.Hang(req.ID)
	srv.WatchdogPass(t.Context())
	srv.WatchdogPass(t.Context())
	waitRelaunch(t, f, req.ID, pid)
	if vm := getVM(t, h, req.ID); !strings.Contains(vm.LastError, "看门狗") {
		t.Fatalf("看门狗动手后 = %q", vm.LastError)
	}
	if meta := f.ReadFile(vmDir + "/vm.json"); strings.Contains(meta, "last_error") {
		t.Fatalf("看门狗的原因不该进元数据：%s", meta)
	}
	if rt := f.ReadFile(vmDir + "/runtime.json"); !strings.Contains(rt, "看门狗") {
		t.Fatalf("看门狗的原因该在运行事实里：%s", rt)
	}
	waitCleared()
}

// 看门狗认准进程：在等 I/O（D 状态）不计失败；进程号被复用成别的 VM 的 Firecracker（comm 一样）不认；身份对上、
// 不在等 I/O 才连续计数、动手。
func TestWatchdogIdentityAndIOWait(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true})
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)
	a := create(t, h, vmdtest.CreateRequest(t, "wdog0001"))
	b := create(t, h, vmdtest.CreateRequest(t, "wdog0002"))
	pid, _ := f.Running(a.ID)
	passes := func(n int) {
		for i := 0; i < n; i++ {
			srv.WatchdogPass(t.Context())
		}
	}
	f.Hang(a.ID)
	f.SetProcState(a.ID, 'D')
	passes(5)
	if p, _ := f.Running(a.ID); p != pid {
		t.Fatal("在等 I/O 的 Firecracker 不该被杀")
	}
	f.SetProcState(a.ID, 'S')
	f.SetProcCgroup(a.ID, "0::/llmgate.slice/llmgate-vm.slice/llmgate-vm@"+b.ID+".service\n")
	passes(5)
	if p, _ := f.Running(a.ID); p != pid {
		t.Fatal("cgroup 不是这台 VM 的进程不该被杀")
	}
	if _, ok := f.Running(b.ID); !ok {
		t.Fatal("另一台 VM 被波及")
	}
	f.SetProcCgroup(a.ID, "0::/llmgate.slice/llmgate-vm.slice/llmgate-vm@"+a.ID+".service\n")
	passes(1)
	if p, _ := f.Running(a.ID); p != pid {
		t.Fatal("一次探不通不该动手")
	}
	passes(1)
	waitRelaunch(t, f, a.ID, pid)
}

// 元数据读不出来的 VM 不能被悄悄跳过：分配 IP / uid、核内存会重复分配、超卖，所以建 VM 与改规格都报错。
func TestCorruptMetaFailsAllocation(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true})
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)
	a := create(t, h, vmdtest.CreateRequest(t, "meta0001"))
	bad := f.Path(vmd.DefaultStateDir + "/vms/zzzz0001")
	if err := os.MkdirAll(bad, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad+"/vm.json", []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	b := vmdtest.CreateRequest(t, "meta0002")
	rec := vmdtest.DoJSON(h, http.MethodPost, "/v1/vms", b)
	if code, _ := errCode(t, rec.Body.Bytes()); rec.Code != 500 || code != vmd.CodeSystem || !strings.Contains(rec.Body.String(), "zzzz0001") {
		t.Fatalf("元数据损坏时建 VM = %d %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(f.Path(vmd.DefaultStateDir + "/vms/" + b.ID)); err == nil {
		t.Fatal("被拒的 VM 留下了目录")
	}
	action(t, h, a.ID, "stop", nil)
	rec = vmdtest.DoJSON(h, http.MethodPost, "/v1/vms/"+a.ID+"/resize", vmd.ResizeRequest{MemoryMiB: 8192})
	if code, _ := errCode(t, rec.Body.Bytes()); rec.Code != 500 || code != vmd.CodeSystem {
		t.Fatalf("元数据损坏时改规格 = %d %s", rec.Code, rec.Body)
	}
	os.RemoveAll(bad)
	if vm := create(t, h, b); vm.IP == a.IP {
		t.Fatalf("地址重复：%s", vm.IP)
	}
}

// 改规格的核内存与写元数据、建 VM 的分配在同一把锁里：并发时两者合起来也不超卖。
func TestConcurrentResizeAndCreateNeverOvercommit(t *testing.T) {
	srv, _ := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true, Node: vmdtest.Options{MemoryMiB: 16 << 10}})
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)
	a := vmdtest.CreateRequest(t, "ccap0001")
	a.MemoryMiB = 4096
	create(t, h, a)
	action(t, h, a.ID, "stop", nil)
	// 16 GiB 节点、预留 2 GiB：能分给 VM 的一共 14 GiB。A 扩到 10 GiB 与新建 8 GiB 的 B 最多成一个。
	for i := 0; i < 6; i++ {
		b := vmdtest.CreateRequest(t, fmt.Sprintf("ccap1%03d", i))
		b.MemoryMiB = 8192
		var wg sync.WaitGroup
		var resizeCode, createCode int
		wg.Add(2)
		go func() {
			defer wg.Done()
			resizeCode = vmdtest.DoJSON(h, http.MethodPost, "/v1/vms/"+a.ID+"/resize", vmd.ResizeRequest{MemoryMiB: 10240}).Code
		}()
		go func() { defer wg.Done(); createCode = vmdtest.DoJSON(h, http.MethodPost, "/v1/vms", b).Code }()
		wg.Wait()
		total := getVM(t, h, a.ID).MemoryMiB
		if createCode == http.StatusCreated {
			total += b.MemoryMiB
		}
		if total > 14336 || (resizeCode == 200) == (createCode == http.StatusCreated) {
			t.Fatalf("第 %d 轮：改规格 %d、建 VM %d，合计 %d MiB", i, resizeCode, createCode, total)
		}
		if createCode == http.StatusCreated {
			if rec := vmdtest.Do(h, http.MethodDelete, "/v1/vms/"+b.ID, nil); rec.Code != http.StatusNoContent {
				t.Fatalf("删除 = %d", rec.Code)
			}
		}
		action(t, h, a.ID, "resize", vmd.ResizeRequest{MemoryMiB: 4096})
	}
}

// 改网段与建 VM 互斥：建成的 VM 的地址一定落在最终的网段里。
func TestConcurrentSubnetChangeAndCreate(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true})
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)
	for i := 0; i < 6; i++ {
		subnet := []string{"10.77.0.0/24", "10.78.0.0/24"}[i%2]
		req := vmdtest.CreateRequest(t, fmt.Sprintf("csub0%03d", i))
		var wg sync.WaitGroup
		var settingsCode, createCode int
		var createBody []byte
		wg.Add(2)
		go func() {
			defer wg.Done()
			settingsCode = vmdtest.DoJSON(h, http.MethodPut, "/v1/settings", vmd.Settings{Subnet: subnet}).Code
		}()
		go func() {
			defer wg.Done()
			rec := vmdtest.DoJSON(h, http.MethodPost, "/v1/vms", req)
			createCode, createBody = rec.Code, rec.Body.Bytes()
		}()
		wg.Wait()
		cfg, err := vmd.ReadConfig(f, "")
		if err != nil {
			t.Fatal(err)
		}
		if createCode != http.StatusCreated {
			if code, _ := errCode(t, createBody); code != vmd.CodeStateConflict {
				t.Fatalf("第 %d 轮建 VM = %d %s", i, createCode, createBody)
			}
			continue
		}
		vm := decode[vmd.VM](t, createBody)
		_, n, _ := net.ParseCIDR(cfg.Subnet)
		if !n.Contains(net.ParseIP(vm.IP)) {
			t.Fatalf("第 %d 轮：VM 地址 %s 不在网段 %s 里（改网段 %d）", i, vm.IP, cfg.Subnet, settingsCode)
		}
		if rec := vmdtest.Do(h, http.MethodDelete, "/v1/vms/"+req.ID, nil); rec.Code != http.StatusNoContent {
			t.Fatalf("删除 = %d", rec.Code)
		}
	}
}

// vmd 启动时清掉上一个进程中途退出留下的临时文件、暂存目录、没换上的系统盘、标记与数据盘种子；在跑的 VM 不受影响。
func TestStartupPurgesLeftovers(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true})
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)
	req := vmdtest.CreateRequest(t, "purge001")
	create(t, h, req)
	pid, _ := f.Running(req.ID)
	state := vmd.DefaultStateDir
	leftovers := []string{
		state + "/tmp/fc-123.tgz",
		state + "/firecracker/.staging-abc/firecracker",
		state + "/vms/" + req.ID + "/system.ext4.new",
		state + "/vms/" + req.ID + "/watchdog",
		state + "/vms/" + req.ID + "/stopping",
		vmd.RuntimeDir + "/seed-old00001-42/home/.llmgate-vm/ssh_host_ed25519_key",
	}
	for _, p := range leftovers {
		if err := os.MkdirAll(filepath.Dir(f.Path(p)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.Path(p), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("a", f.Path(state+"/firecracker/current.new")); err != nil {
		t.Fatal(err)
	}
	restartVMD(t, f)
	for _, p := range append(leftovers, state+"/firecracker/.staging-abc", state+"/firecracker/current.new", vmd.RuntimeDir+"/seed-old00001-42") {
		if _, err := os.Lstat(f.Path(p)); err == nil {
			t.Fatalf("%s 没清掉", p)
		}
	}
	for _, p := range []string{state + "/firecracker/current", state + "/images/" + imgV1 + "/rootfs.ext4", state + "/vms/" + req.ID + "/system.ext4", state + "/tmp"} {
		if _, err := os.Lstat(f.Path(p)); err != nil {
			t.Fatalf("%s 不该被清掉：%v", p, err)
		}
	}
	if p, ok := f.Running(req.ID); !ok || p != pid {
		t.Fatal("清理动了在跑的 VM")
	}
}
