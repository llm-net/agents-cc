package vmd_test

// 节点检查：必需项（架构、KVM、cgroup v2、systemd、三组工具、剩余空间、gate 可达）与警告项（嵌套虚拟化、KVM 异步缺页、
// 测试矩阵、SMT / KSM / swap、Docker、别的防火墙的 FORWARD 丢弃策略、IPv4 转发原值、剩余空间比例），以及 run-vm 拉起前的
// 配置错与准备阶段被停止。

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/vmd"
	"github.com/llm-net/llm-gate/firmware/internal/vmd/vmdtest"
)

func checksOf(t *testing.T, h http.Handler, query string) (map[string]vmd.Check, vmd.NodeReport) {
	t.Helper()
	rec := vmdtest.Do(h, http.MethodGet, "/v1/node"+query, nil)
	if rec.Code != 200 {
		t.Fatalf("GET node = %d %s", rec.Code, rec.Body)
	}
	rep := decode[vmd.NodeReport](t, rec.Body.Bytes())
	out := map[string]vmd.Check{}
	for _, c := range rep.Checks {
		if _, dup := out[c.ID]; dup {
			t.Fatalf("检查项 %s 重复", c.ID)
		}
		out[c.ID] = c
	}
	return out, rep
}

func TestNodeChecksHealthy(t *testing.T) {
	srv, _ := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true, Node: vmdtest.Options{IPForward: "1"}})
	checks, rep := checksOf(t, srv.Handler(), "?gate=http://10.0.0.8")
	if !rep.Ready || rep.Arch != "x86_64" || rep.Kernel != "6.1.102" || !strings.Contains(rep.CPUModel, "Xeon") || rep.Info.Version != "fake" || rep.Info.User != "dev" {
		t.Fatalf("读数 = %+v", rep)
	}
	required := []string{vmd.CheckArch, vmd.CheckKVM, vmd.CheckCgroupV2, vmd.CheckSystemd, vmd.CheckE2fsprogs, vmd.CheckNftables, vmd.CheckIproute2, vmd.CheckDiskSpace, vmd.CheckGateReachable}
	warnings := []string{vmd.CheckNested, vmd.CheckKVMAsyncPF, vmd.CheckCPUTested, vmd.CheckKernelTested, vmd.CheckSMT, vmd.CheckKSM, vmd.CheckSwap, vmd.CheckDocker, vmd.CheckForwardPolicy, vmd.CheckIPForward, vmd.CheckDiskFree}
	for _, id := range required {
		if c, ok := checks[id]; !ok || c.Level != vmd.CheckRequired || !c.OK {
			t.Fatalf("必需项 %s = %+v", id, c)
		}
	}
	for _, id := range warnings {
		if c, ok := checks[id]; !ok || c.Level != vmd.CheckWarning || !c.OK {
			t.Fatalf("警告项 %s = %+v", id, c)
		}
	}
	if len(checks) != len(required)+len(warnings) {
		t.Fatalf("检查项 = %+v", rep.Checks)
	}
	// 没给 gate 就不查它。
	if checks, _ = checksOf(t, srv.Handler(), ""); checks[vmd.CheckGateReachable].ID != "" {
		t.Fatal("没给 gate 不该查可达性")
	}
}

func TestNodeChecksProblems(t *testing.T) {
	srv, _ := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true, Node: vmdtest.Options{
		NoKVM: true, CgroupV1: true, MissingTools: []string{"resize2fs", "bridge"}, DiskFree: 5 << 30, DiskTotal: 100 << 30,
		Hypervisor: true, KVMGuest: true, CPUVendor: "AuthenticAMD", CPUFamily: 0x17, CPUModel: 0x31, Kernel: "6.8.0-45-generic",
		SMT: true, KSM: true, Swap: true, Docker: true, IPForward: "0",
		GateReachable: func(string) bool { return false },
		// iptables-nft 的 FORWARD 丢弃、firewalld 的表、ufw 与 iptables-legacy 的转发策略；vmd 自己的表不算。
		NFTChains: "table ip filter {\n\tchain INPUT {\n\t\ttype filter hook input priority filter; policy accept;\n\t}\n" +
			"\tchain FORWARD {\n\t\ttype filter hook forward priority filter; policy drop;\n\t}\n\tchain DOCKER {\n\t}\n}\n" +
			"table inet firewalld {\n\tchain filter_FORWARD {\n\t\ttype filter hook forward priority filter + 10; policy accept;\n\t}\n}\n" +
			"table inet llmgate_vm {\n\tchain forward {\n\t\ttype filter hook forward priority filter; policy drop;\n\t}\n}\n",
		UFWForwardPolicy: "DROP", LegacyForwardPolicy: "DROP",
	}})
	checks, rep := checksOf(t, srv.Handler(), "?gate=https://gate.lan:8443/")
	if rep.Ready || rep.CanCreate() {
		t.Fatal("必需项没过却报就绪")
	}
	for _, id := range []string{vmd.CheckKVM, vmd.CheckCgroupV2, vmd.CheckE2fsprogs, vmd.CheckIproute2, vmd.CheckDiskSpace, vmd.CheckGateReachable,
		vmd.CheckNested, vmd.CheckKVMAsyncPF, vmd.CheckCPUTested, vmd.CheckKernelTested, vmd.CheckSMT, vmd.CheckKSM, vmd.CheckSwap, vmd.CheckDocker, vmd.CheckForwardPolicy, vmd.CheckIPForward, vmd.CheckDiskFree} {
		if checks[id].OK {
			t.Fatalf("%s 应不通过：%+v", id, checks[id])
		}
	}
	for _, id := range []string{vmd.CheckArch, vmd.CheckSystemd, vmd.CheckNftables} {
		if !checks[id].OK {
			t.Fatalf("%s 应通过：%+v", id, checks[id])
		}
	}
	if d := checks[vmd.CheckE2fsprogs].Detail; d != "缺 resize2fs" {
		t.Fatalf("e2fsprogs 细节 = %q", d)
	}
	if d := checks[vmd.CheckNested].Detail; !strings.Contains(d, "QEMU") {
		t.Fatalf("嵌套虚拟化细节 = %q", d)
	}
	if d := checks[vmd.CheckGateReachable].Detail; !strings.HasPrefix(d, "gate.lan:8443") {
		t.Fatalf("gate 细节 = %q", d)
	}
	if d := checks[vmd.CheckForwardPolicy].Detail; d != "ip filter FORWARD policy drop; firewalld; ufw DEFAULT_FORWARD_POLICY=DROP; iptables-legacy FORWARD policy DROP" {
		t.Fatalf("FORWARD 策略细节 = %q", d)
	}
	// gate 地址不是 http(s)。
	if checks, _ = checksOf(t, srv.Handler(), "?gate=ftp://x"); checks[vmd.CheckGateReachable].OK {
		t.Fatal("ftp 地址不该算可达")
	}
}

func TestRunVMConfigErrors(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true})
	h := srv.Handler()
	run := func(id string) int {
		return vmd.RunVM(context.Background(), vmd.RunOptions{Sys: f, ID: id, KillWait: time.Second})
	}
	if code := run("BAD"); code != vmd.ExitConfig {
		t.Fatalf("坏 id = %d", code)
	}
	if code := run("nothere1"); code != vmd.ExitConfig {
		t.Fatalf("不存在的 VM = %d", code)
	}
	vmdtest.Provision(t, h, fcVersion, imgV1)
	req := vmdtest.CreateRequest(t, "cfgerr01")
	create(t, h, req)
	action(t, h, req.ID, "stop", nil)
	// Firecracker 槽位没了：ExitConfig，原因写进运行事实。
	if err := os.RemoveAll(f.Path(vmd.DefaultStateDir + "/firecracker")); err != nil {
		t.Fatal(err)
	}
	if code := run(req.ID); code != vmd.ExitConfig {
		t.Fatalf("没装 Firecracker = %d", code)
	}
	if vm := getVM(t, h, req.ID); !strings.Contains(vm.LastError, "Firecracker") {
		t.Fatalf("最近错误 = %q", vm.LastError)
	}
}

// systemctl stop 落在准备阶段（ctx 已结束）：按停止处理（ExitStopped），不记错，不起 jailer。
func TestRunVMStoppedWhilePreparing(t *testing.T) {
	srv, f := vmdtest.NewServer(t, vmdtest.ServerOptions{NoWatchdog: true})
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)
	req := vmdtest.CreateRequest(t, "prep0001")
	create(t, h, req)
	action(t, h, req.ID, "stop", nil)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	run := func() int {
		return vmd.RunVM(canceled, vmd.RunOptions{Sys: f, ID: req.ID, KillWait: time.Second})
	}
	// 准备都做完了才发现被停止：不起 jailer。
	if code := run(); code != vmd.ExitStopped {
		t.Fatalf("准备完才被停止 = %d", code)
	}
	if _, running := f.Running(req.ID); running {
		t.Fatal("被停止了还起了 Firecracker")
	}
	// 准备中途的命令因为被停止而失败：同样不记错。
	f.FailCommand("nft -f -")
	code := run()
	f.ClearFailures()
	if code != vmd.ExitStopped {
		t.Fatalf("准备中途被停止 = %d", code)
	}
	if vm := getVM(t, h, req.ID); vm.LastError != "" || vm.State != vmd.VMStopped {
		t.Fatalf("被停止不该记错：%+v", vm)
	}
	// 没被停止时同样的失败照常记下。
	f.FailCommand("nft -f -")
	code = vmd.RunVM(context.Background(), vmd.RunOptions{Sys: f, ID: req.ID, KillWait: time.Second})
	f.ClearFailures()
	if code != vmd.ExitFailure || !strings.Contains(getVM(t, h, req.ID).LastError, "nftables") {
		t.Fatalf("设网失败 = %d %q", code, getVM(t, h, req.ID).LastError)
	}
}

// 日志纪律（§15.1）：建 VM 的全程日志里没有私钥、授权公钥与请求体。
func TestLogsCarryNoSecrets(t *testing.T) {
	f := vmdtest.New(t, vmdtest.Options{})
	if _, err := vmd.Install(context.Background(), f, vmd.InstallOptions{User: "dev"}); err != nil {
		t.Fatal(err)
	}
	var buf syncBuffer
	srv, err := vmd.New(vmd.Options{Sys: f, Version: "fake", Logger: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		BootTimeout: 3 * time.Second, PollInterval: 10 * time.Millisecond, WatchdogInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	t.Cleanup(func() { f.StopAll(); srv.Stop() })
	h := srv.Handler()
	vmdtest.Provision(t, h, fcVersion, imgV1)
	req := vmdtest.CreateRequest(t, "logs0001")
	create(t, h, req)
	bad := req
	bad.ID, bad.HostKeyPublic = "logs0002", vmdtest.NewIdentity(t).HostKeyPublic
	vmdtest.DoJSON(h, http.MethodPost, "/v1/vms", bad)
	out := buf.String()
	keyBody := strings.Split(strings.TrimSpace(req.HostKeyPrivate), "\n")[1]
	for _, secret := range []string{"PRIVATE KEY", keyBody, strings.Fields(req.AuthorizedKey)[1], "artifact="} {
		if strings.Contains(out, secret) {
			t.Fatalf("日志里出现了不该有的内容 %q：\n%s", secret, out)
		}
	}
	if !strings.Contains(out, "vm=logs0001") {
		t.Fatalf("日志里没有 VM id：\n%s", out)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
