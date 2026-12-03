package vmd_test

// 安装 / 卸载、unit 文本与网络设置（对照 testdata/ 下的黄金文件；改了生成逻辑用 -update 重写黄金文件并逐行审）。

import (
	"errors"
	"flag"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/llm-net/llm-gate/firmware/internal/vmd"
	"github.com/llm-net/llm-gate/firmware/internal/vmd/vmdtest"
)

var update = flag.Bool("update", false, "重写 testdata 下的黄金文件")

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读黄金文件 %s: %v（首次生成用 go test -update）", path, err)
	}
	if string(want) != got {
		t.Fatalf("%s 与黄金文件不符：\n--- 得到\n%s\n--- 期望\n%s", name, got, want)
	}
}

func TestUnitFilesGolden(t *testing.T) {
	golden(t, "llmgate-vmd.service", vmd.UnitFile(vmd.DefaultBinPath, vmd.DefaultConfigDir, vmd.DefaultStateDir))
	golden(t, "llmgate-vm@.service", vmd.VMUnitFile(vmd.DefaultBinPath, vmd.DefaultConfigDir))
	golden(t, "llmgate-vm-ingress.service", vmd.IngressUnitFile(vmd.DefaultBinPath))
	golden(t, "llmgate-vm-ingress.sysusers.conf", vmd.IngressSysusers())
	golden(t, "50-llmgate-limits.conf", vmd.LimitsDropIn(4, 8192))
	if got := vmd.LimitsDropIn(200, 2048); !strings.Contains(got, "CPUWeight=10000\n") {
		t.Fatalf("CPUWeight 没封顶：%s", got)
	}
}

func TestInstallAndUninstall(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true, Node: vmdtest.Options{IPForward: "0"}})
	h := srv.Handler()
	// 安装落下的：三个 unit、配置（记下转发原值）、状态目录骨架、入口路由表目录；守护进程被启用并重启；还没有路由，
	// 入口单元停着。
	if got := f.ReadFile(vmd.UnitPath); got != vmd.UnitFile(vmd.DefaultBinPath, vmd.DefaultConfigDir, vmd.DefaultStateDir) {
		t.Fatalf("守护进程 unit = %q", got)
	}
	if got := f.ReadFile(vmd.VMUnitPath); got != vmd.VMUnitFile(vmd.DefaultBinPath, vmd.DefaultConfigDir) {
		t.Fatalf("VM 模板 unit = %q", got)
	}
	if got := f.ReadFile(vmd.IngressUnitPath); got != vmd.IngressUnitFile(vmd.DefaultBinPath) {
		t.Fatalf("入口 unit = %q", got)
	}
	if st, err := os.Stat(f.Path(vmd.IngressDir)); err != nil || !st.IsDir() || st.Mode().Perm() != 0o750 {
		t.Fatalf("入口路由表目录 = %v %v", st, err)
	}
	if uid, gid, ok := f.Owner(vmd.IngressDir); !ok || uid != 0 || gid != vmd.IngressUID {
		t.Fatalf("入口路由表目录属主 = %d:%d %v", uid, gid, ok)
	}
	// 入口单元按数字 uid 运行，systemd 要能把它解析成账号：安装按 sysusers.d 声明建出 IngressUser。
	if got := f.ReadFile(vmd.IngressSysusersPath); got != vmd.IngressSysusers() {
		t.Fatalf("入口账号声明 = %q", got)
	}
	if uid, gid, _, err := f.LookupUser(vmd.IngressUser); err != nil || uid != vmd.IngressUID || gid != vmd.IngressUID {
		t.Fatalf("入口账号 = %d:%d %v", uid, gid, err)
	}
	if u := f.Ingress(); u.Enabled || u.Active != "inactive" {
		t.Fatalf("装好后的入口单元 = %+v", u)
	}
	cfg, err := vmd.ReadConfig(f, "")
	if err != nil || cfg.User != "dev" || cfg.OrigIPForward != "0" || cfg.Socket != vmd.DefaultSocket || cfg.Subnet != "10.231.250.0/24" {
		t.Fatalf("配置 = %+v %v", cfg, err)
	}
	if st, err := os.Stat(f.Path(vmd.DefaultConfigDir + "/config.json")); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("配置权限 = %v %v", st, err)
	}
	for _, d := range []string{"vms", "images", "firecracker", "jail", "tmp"} {
		if st, err := os.Stat(f.Path(vmd.DefaultStateDir + "/" + d)); err != nil || !st.IsDir() {
			t.Fatalf("状态目录 %s 没建", d)
		}
	}
	if f.DaemonUnit() != "restart" {
		t.Fatalf("守护进程单元 = %s", f.DaemonUnit())
	}
	// 服务起来后转发已打开；重装不覆盖第一次记下的原值。
	if strings.TrimSpace(f.ReadFile("/proc/sys/net/ipv4/ip_forward")) != "1" {
		t.Fatal("IPv4 转发没打开")
	}
	if _, err := vmd.Install(t.Context(), f, vmd.InstallOptions{User: "dev"}); err != nil {
		t.Fatal(err)
	}
	if cfg, _ = vmd.ReadConfig(f, ""); cfg.OrigIPForward != "0" || cfg.Subnet != "10.231.250.0/24" {
		t.Fatalf("重装后配置 = %+v", cfg)
	}
	if _, err := vmd.Install(t.Context(), f, vmd.InstallOptions{User: "missing"}); err == nil {
		t.Fatal("不存在的用户应被拒")
	}

	// 还有 VM：拒绝卸载，什么都不动。
	vmdtest.Provision(t, h, fcVersion, imgV1)
	req := vmdtest.CreateRequest(t, "unin0001")
	create(t, h, req)
	err = vmd.Uninstall(t.Context(), f, vmd.UninstallOptions{})
	var has *vmd.ErrHasVMs
	if !errors.As(err, &has) || has.N != 1 || !strings.Contains(err.Error(), vmd.CodeHasVMs) {
		t.Fatalf("有 VM 时卸载 = %v", err)
	}
	if _, err := os.Stat(f.Path(vmd.UnitPath)); err != nil {
		t.Fatal("被拒的卸载删了 unit")
	}
	if rec := vmdtest.Do(h, http.MethodDelete, "/v1/vms/"+req.ID, nil); rec.Code != 204 {
		t.Fatalf("删除 = %d", rec.Code)
	}

	// 没有 VM：收走单元、网桥、nftables 表，恢复转发原值；状态目录（Firecracker、镜像）保留。
	f.ResetCommands()
	if err := vmd.Uninstall(t.Context(), f, vmd.UninstallOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{vmd.UnitPath, vmd.VMUnitPath, vmd.IngressUnitPath, vmd.IngressSysusersPath, vmd.IngressDir, vmd.DefaultConfigDir, "/sys/class/net/" + vmd.BridgeName} {
		if _, err := os.Stat(f.Path(p)); err == nil {
			t.Fatalf("卸载后 %s 还在", p)
		}
	}
	if _, _, _, err := f.LookupUser(vmd.IngressUser); err == nil {
		t.Fatal("卸载后入口账号还在")
	}
	if strings.TrimSpace(f.ReadFile("/proc/sys/net/ipv4/ip_forward")) != "0" {
		t.Fatal("IPv4 转发没恢复原值")
	}
	golden(t, "uninstall-commands.txt", strings.Join(f.Commands(), "\n")+"\n")
	if _, err := os.Stat(f.Path(vmd.DefaultStateDir + "/images/" + imgV1 + "/rootfs.ext4")); err != nil {
		t.Fatal("卸载删了镜像")
	}
}

// 节点上已有同名而 uid 不对的账号：systemd-sysusers 不动它，入口单元的数字 uid 照样解析不出来。安装如实报错、不起
// 守护进程；卸载也不删这个不是自己建的账号。
func TestInstallIngressUserConflict(t *testing.T) {
	f := vmdtest.New(t, vmdtest.Options{IngressUserUID: 1234})
	_, err := vmd.Install(t.Context(), f, vmd.InstallOptions{User: "dev"})
	if err == nil || !strings.Contains(err.Error(), vmd.IngressUser) || !strings.Contains(err.Error(), "1234") {
		t.Fatalf("入口账号 uid 不对时安装 = %v", err)
	}
	if f.DaemonUnit() != "" {
		t.Fatalf("安装失败还动了守护进程：%s", f.DaemonUnit())
	}
	f.ResetCommands()
	if err := vmd.Uninstall(t.Context(), f, vmd.UninstallOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.Commands() {
		if strings.Contains(c, "userdel") || strings.Contains(c, "groupdel") {
			t.Fatalf("卸载删了不是自己建的账号：%v", f.Commands())
		}
	}
	if uid, _, _, err := f.LookupUser(vmd.IngressUser); err != nil || uid != 1234 {
		t.Fatalf("卸载后别人的账号 = %d %v", uid, err)
	}
}

// ranUpdateGrub 报告命令记录里有没有 update-grub。
func ranUpdateGrub(f *vmdtest.FakeSystem) bool {
	for _, c := range f.Commands() {
		if strings.HasSuffix(c, "/update-grub") {
			return true
		}
	}
	return false
}

// KVM 客户机：安装写 GRUB drop-in 关异步缺页并跑 update-grub（不重启），检查项重启前提示、重启后通过；重装不重复写；
// 卸载收走自己的 drop-in。不是 KVM 客户机、没有 GRUB 时不动；update-grub 失败收回 drop-in、安装照样成功；别人写的
// 同名文件不覆盖也不删。
func TestKVMAsyncPFBootConfig(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true, Node: vmdtest.Options{KVMGuest: true, Grub: true}})
	h := srv.Handler()
	if got := f.ReadFile(vmd.KVMAsyncPFDropIn); got != vmd.KVMAsyncPFDropInText || !strings.Contains(got, `GRUB_CMDLINE_LINUX="${GRUB_CMDLINE_LINUX:+$GRUB_CMDLINE_LINUX }no-kvmapf"`) {
		t.Fatalf("drop-in = %q", got)
	}
	if !ranUpdateGrub(f) {
		t.Fatalf("安装没跑 update-grub：%v", f.Commands())
	}
	for _, c := range f.Commands() {
		if strings.Contains(c, "reboot") {
			t.Fatalf("安装不该重启节点：%s", c)
		}
	}
	checks, _ := checksOf(t, h, "")
	if c := checks[vmd.CheckKVMAsyncPF]; c.OK || c.Level != vmd.CheckWarning || c.Detail != "已写入 "+vmd.KVMAsyncPFDropIn+"，待节点重启" {
		t.Fatalf("重启前的检查 = %+v", c)
	}

	// 重装：drop-in 已在，不再跑 update-grub。
	f.ResetCommands()
	res, err := vmd.Install(t.Context(), f, vmd.InstallOptions{User: "dev"})
	if err != nil || res.BootConfig != "" || res.BootConfigError != "" || ranUpdateGrub(f) {
		t.Fatalf("重装 = %+v %v %v", res, err, f.Commands())
	}

	// 重启后命令行带上参数：检查通过。
	if err := os.WriteFile(f.Path("/proc/cmdline"), []byte("BOOT_IMAGE=/vmlinuz ro no-kvmapf\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if checks, _ = checksOf(t, h, ""); !checks[vmd.CheckKVMAsyncPF].OK || checks[vmd.CheckKVMAsyncPF].Detail != "no-kvmapf 已生效" {
		t.Fatalf("重启后的检查 = %+v", checks[vmd.CheckKVMAsyncPF])
	}

	// 卸载收走 drop-in 并重新生成 grub.cfg。
	f.ResetCommands()
	if err := vmd.Uninstall(t.Context(), f, vmd.UninstallOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.Path(vmd.KVMAsyncPFDropIn)); !errors.Is(err, os.ErrNotExist) || !ranUpdateGrub(f) {
		t.Fatalf("卸载后 drop-in = %v，命令 %v", err, f.Commands())
	}

	// update-grub 失败：收回 drop-in，安装照样成功并带回原因。
	f.FailCommand("update-grub")
	if err := os.WriteFile(f.Path("/proc/cmdline"), []byte("BOOT_IMAGE=/vmlinuz ro\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = vmd.Install(t.Context(), f, vmd.InstallOptions{User: "dev"})
	if err != nil || res.BootConfig != "" || res.BootConfigError == "" {
		t.Fatalf("update-grub 失败时安装 = %+v %v", res, err)
	}
	if _, err := os.Stat(f.Path(vmd.KVMAsyncPFDropIn)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("update-grub 失败后 drop-in 还在")
	}
	if checks, _ = checksOf(t, h, ""); checks[vmd.CheckKVMAsyncPF].OK || checks[vmd.CheckKVMAsyncPF].Detail != "内核命令行没有 no-kvmapf" {
		t.Fatalf("没写成时的检查 = %+v", checks[vmd.CheckKVMAsyncPF])
	}

	// 别人写的同名文件：安装不覆盖，卸载不删。
	foreign := "GRUB_CMDLINE_LINUX=\"no-kvmapf\"\n"
	if err := os.WriteFile(f.Path(vmd.KVMAsyncPFDropIn), []byte(foreign), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := vmd.Install(t.Context(), f, vmd.InstallOptions{User: "dev"}); err != nil {
		t.Fatal(err)
	}
	if err := vmd.Uninstall(t.Context(), f, vmd.UninstallOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := f.ReadFile(vmd.KVMAsyncPFDropIn); got != foreign {
		t.Fatalf("别人写的 drop-in = %q", got)
	}

	// 不是 KVM 客户机，或没有 GRUB：什么都不写。
	for _, o := range []vmdtest.Options{{Grub: true, Hypervisor: true}, {KVMGuest: true}} {
		_, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true, Node: o})
		if _, err := os.Stat(f.Path(vmd.KVMAsyncPFDropIn)); !errors.Is(err, os.ErrNotExist) || ranUpdateGrub(f) {
			t.Fatalf("%+v：drop-in = %v，命令 %v", o, err, f.Commands())
		}
	}
}

func TestNetworkSetupGolden(t *testing.T) {
	_, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true, Node: vmdtest.Options{Routes: []string{"10.231.0.0/16", "192.168.1.0/24"}}})
	// 10.231.250.0/24 与节点路由 10.231.0.0/16 重叠：挑下一段候选。
	cfg, _ := vmd.ReadConfig(f, "")
	if cfg.Subnet != "172.30.250.0/24" {
		t.Fatalf("自动挑的网段 = %s", cfg.Subnet)
	}
	golden(t, "network-commands.txt", strings.Join(f.Commands(), "\n")+"\n")
	golden(t, "nft.txt", f.NFTScript())
	if got := vmd.NFTScript("172.30.250.0/24"); got != f.NFTScript() {
		t.Fatal("加载的规则集不是 NFTScript 的输出")
	}
	// 防伪造表：还没有 VM 时只有「lgvm 前缀的 tap 一律丢弃」。
	if got := f.NFTBridgeScript(); got != vmd.NFTBridgeScript(nil) || strings.Contains(got, "vmap") || !strings.Contains(got, `iifname "lgvm*" drop`) {
		t.Fatalf("没有 VM 时的防伪造表 = %q", got)
	}
	golden(t, "nft-bridge.txt", vmd.NFTBridgeScript([]vmd.NFTGuest{
		{ID: "abcd1234", IP: "10.231.250.2", MAC: "06:00:0a:e7:fa:02"},
		{ID: "efgh5678", IP: "10.231.250.3", MAC: "06:00:0a:e7:fa:03"},
	}))
}

func TestSettings(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true, Node: vmdtest.Options{Routes: []string{"192.168.1.0/24"}}})
	h := srv.Handler()
	put := func(s vmd.Settings) (int, string) {
		rec := vmdtest.DoJSON(h, http.MethodPut, "/v1/settings", s)
		if rec.Code != 200 {
			code, _ := errCode(t, rec.Body.Bytes())
			return rec.Code, code
		}
		return 200, ""
	}
	for name, s := range map[string]vmd.Settings{
		"不是 CIDR":  {Subnet: "10.9.0.0"},
		"前缀太大":     {Subnet: "10.0.0.0/8"},
		"前缀太小":     {Subnet: "10.9.9.0/30"},
		"公网段":      {Subnet: "8.8.8.0/24"},
		"与路由重叠":    {Subnet: "192.168.1.0/25"},
		"预留为负":     {MemoryReserveMiB: -1},
		"预留超过节点内存": {MemoryReserveMiB: 1 << 20},
	} {
		if code, ec := put(s); code != 400 || ec != vmd.CodeInvalid {
			t.Fatalf("%s: %d %s", name, code, ec)
		}
	}
	f.ResetCommands()
	if code, ec := put(vmd.Settings{Subnet: "10.77.0.0/20", MemoryReserveMiB: 4096}); code != 200 {
		t.Fatalf("改网段 = %d %s", code, ec)
	}
	cmds := strings.Join(f.Commands(), "\n")
	if !strings.Contains(cmds, "ip -4 addr flush dev llmgate-vm0") || !strings.Contains(cmds, "ip addr replace 10.77.0.1/20 dev llmgate-vm0") {
		t.Fatalf("改网段的命令 = %s", cmds)
	}
	got := decode[vmd.Settings](t, vmdtest.Do(h, http.MethodGet, "/v1/settings", nil).Body.Bytes())
	if got.Subnet != "10.77.0.0/20" || got.MemoryReserveMiB != 4096 {
		t.Fatalf("设置 = %+v", got)
	}
	rep := decode[vmd.NodeReport](t, vmdtest.Do(h, http.MethodGet, "/v1/node", nil).Body.Bytes())
	if rep.Network.Subnet != "10.77.0.0/20" || rep.Network.Gateway != "10.77.0.1" || rep.Capacity.ReserveMiB != 4096 ||
		strings.Join(rep.Network.DNS, ",") != "10.0.0.53,1.1.1.1" || !rep.Network.IPForward {
		t.Fatalf("网络读数 = %+v 容量 %+v", rep.Network, rep.Capacity)
	}

	// 有 VM 时不能改网段，只能改预留。
	vmdtest.Provision(t, h, fcVersion, imgV1)
	vm := create(t, h, vmdtest.CreateRequest(t, "set00001"))
	if vm.IP != "10.77.0.2" {
		t.Fatalf("VM 地址不在新网段：%s", vm.IP)
	}
	if code, ec := put(vmd.Settings{Subnet: "10.78.0.0/24", MemoryReserveMiB: 4096}); code != 409 || ec != vmd.CodeHasVMs {
		t.Fatalf("有 VM 改网段 = %d %s", code, ec)
	}
	if code, _ := put(vmd.Settings{Subnet: "10.77.0.0/20", MemoryReserveMiB: 2048}); code != 200 {
		t.Fatalf("有 VM 改预留 = %d", code)
	}
	// 引导参数里是新网段的网关、掩码与节点的上游 DNS。
	cfgJSON := f.ReadFile(vmd.DefaultStateDir + "/vms/set00001/firecracker.json")
	if !strings.Contains(cfgJSON, "ip=10.77.0.2::10.77.0.1:255.255.240.0:ws-set00001:eth0:off:10.0.0.53:1.1.1.1") {
		t.Fatalf("Firecracker 配置 = %s", cfgJSON)
	}
}

func TestFirecrackerConfigGolden(t *testing.T) {
	cfg := vmd.FirecrackerConfig("abcd1234", "ws-demo", 4, 8192, "10.231.250.2", "06:00:0a:e7:fa:02", "10.231.250.1", "255.255.255.0", []string{"10.0.0.53", "1.1.1.1"})
	golden(t, "firecracker.json", string(cfg))
	// --parent-cgroup 是 run-vm 自己所在的 cgroup（相对 cgroup2 根）：带连字符的 slice 名在 systemd 里会嵌套。
	golden(t, "jailer-args.txt", strings.Join(vmd.JailerArgs("abcd1234", "/var/lib/llmgate-vmd/firecracker/a/firecracker", vmd.VMUIDBase,
		"/var/lib/llmgate-vmd/jail", "llmgate.slice/llmgate-vm.slice/llmgate-vm@abcd1234.service"), "\n")+"\n")
	if got := vmd.BootArgs("10.0.0.2", "10.0.0.1", "255.255.255.0", "h", nil); got != "reboot=k panic=1 8250.nr_uarts=0 quiet net.ifnames=0 ip=10.0.0.2::10.0.0.1:255.255.255.0:h:eth0:off" {
		t.Fatalf("没有 DNS 的引导参数 = %s", got)
	}
	if got := vmd.BootArgs("10.0.0.2", "10.0.0.1", "255.255.255.0", "h", []string{"a", "b", "c"}); !strings.HasSuffix(got, ":eth0:off:a:b") {
		t.Fatalf("DNS 最多两个：%s", got)
	}
}

// 建一台 VM 时节点上跑的命令（去掉轮询的 systemctl show、uname 与随机的种子目录名）：拷系统盘、mke2fs、单元
// 上限、启动；run-vm 包装重放网络设置、建 tap（属 VM 的 uid、接网桥、端口隔离）。
func TestCreateCommandsGolden(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true})
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)
	f.ResetCommands()
	req := vmdtest.CreateRequest(t, "gold0001")
	req.Autostart = true
	create(t, h, req)
	action(t, h, req.ID, "stop", nil)
	seed := regexp.MustCompile(`seed-gold0001-[0-9]+`)
	var out []string
	for _, c := range f.Commands() {
		if strings.HasPrefix(c, "systemctl show") || strings.HasPrefix(c, "uname") {
			continue
		}
		out = append(out, seed.ReplaceAllString(c, "seed-gold0001-N"))
	}
	golden(t, "create-commands.txt", strings.Join(out, "\n")+"\n")
}
