package updated

// 组件部署前提补齐（deploy.go）的可执行验收：安装组件时建专用用户 / 组、把网关服务用户加进要求的
// 组、落位与固件内嵌逐字节一致的 unit 等文件，网关进程缺组时应答后重启它一次；再装一遍什么都不
// 动；文件走样即重写；起服务前只对齐文件；制品没过校验不碰系统；没装配时拒「补齐部署」。
// 账号读写与网关进程的组全是假实现，文件落在临时目录，不碰真系统。

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/llm-net/llm-gate/firmware/deploy"
)

// fakeAccounts 模拟 /etc/passwd 与 /etc/group：用户只有主组（与用户同名）加附加组。
type fakeAccounts struct {
	mu      sync.Mutex
	groups  map[string]int
	users   map[string]bool
	members map[string][]string // 用户 → 附加组名
	nextGID int
	calls   []string
	failAdd string // AddUser 对这个名字报错
}

func newFakeAccounts() *fakeAccounts {
	return &fakeAccounts{
		groups:  map[string]int{DefaultGatewaydUser: 990},
		users:   map[string]bool{DefaultGatewaydUser: true},
		members: map[string][]string{},
		nextGID: 900,
	}
}

func (f *fakeAccounts) GroupID(name string) (int, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	gid, ok := f.groups[name]
	return gid, ok, nil
}

func (f *fakeAccounts) UserExists(name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.users[name], nil
}

func (f *fakeAccounts) UserGroupIDs(name string) ([]int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.users[name] {
		return nil, errors.New("没有这个用户")
	}
	out := []int{f.groups[name]}
	for _, g := range f.members[name] {
		out = append(out, f.groups[g])
	}
	return out, nil
}

func (f *fakeAccounts) AddGroup(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "groupadd "+name)
	f.groups[name] = f.nextGID
	f.nextGID++
	return nil
}

func (f *fakeAccounts) AddUser(_ context.Context, name, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "useradd "+name)
	if name == f.failAdd {
		return errors.New("useradd: exit status 9")
	}
	if _, ok := f.groups[name]; !ok {
		return errors.New("主组不存在")
	}
	f.users[name] = true
	return nil
}

func (f *fakeAccounts) AddToGroup(_ context.Context, user, group string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "usermod "+user+" "+group)
	f.members[user] = append(f.members[user], group)
	return nil
}

func (f *fakeAccounts) callLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeAccounts) gid(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.groups[name]
}

// deployEnv 在组件测试环境上装配部署补齐：落位根是临时目录，网关进程的组由 procGIDs 决定。
type deployEnv struct {
	*compEnv
	acc  *fakeAccounts
	root string

	mu       sync.Mutex
	procGIDs []int
}

func newDeployEnv(t *testing.T) *deployEnv {
	t.Helper()
	env := &deployEnv{compEnv: newCompEnv(t), acc: newFakeAccounts(), root: t.TempDir(), procGIDs: []int{990}}
	env.e.opt.StartDelay = time.Millisecond
	env.e.opt.Deploy = &DeployOptions{
		Root:         env.root,
		Accounts:     env.acc,
		GatewaydUser: DefaultGatewaydUser,
		GatewaydGroups: func(context.Context) ([]int, error) {
			env.mu.Lock()
			defer env.mu.Unlock()
			return append([]int(nil), env.procGIDs...), nil
		},
	}
	return env
}

// restartGateway 模拟网关重启后带上了 gatewayd 用户此刻的全部组。
func (env *deployEnv) restartGateway() {
	gids, _ := env.acc.UserGroupIDs(DefaultGatewaydUser)
	env.mu.Lock()
	env.procGIDs = gids
	env.mu.Unlock()
}

func (env *deployEnv) file(rel string) []byte {
	env.t.Helper()
	raw, err := os.ReadFile(filepath.Join(env.root, rel))
	if err != nil {
		env.t.Fatalf("读 %s: %v", rel, err)
	}
	return raw
}

// waitCalls 等 systemctl 调用里出现 n 次以 prefix 开头的记录（重启网关是应答后异步做的）。
func (env *deployEnv) waitCalls(prefix string, n int) {
	env.t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for env.unit.saw(prefix) < n {
		if time.Now().After(deadline) {
			env.t.Fatalf("等不到第 %d 次 %q；systemctl 调用：%v", n, prefix, env.unit.calls)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

const gatewayRestartCall = "try-restart --no-block " + DefaultGatewaydUnit

func TestComponentInstallDeploysCloudflaredAndMihomo(t *testing.T) {
	env := newDeployEnv(t)
	ctx := context.Background()
	st, err := env.e.ComponentInstall(ctx, ComponentCloudflared, env.artifact("2026.8.2"))
	if err != nil || !st.GatewayRestart {
		t.Fatalf("cloudflared 首次安装应报会重启网关: %+v %v", st, err)
	}
	want := []string{"groupadd llmgate-tunnel", "useradd llmgate-tunnel", "usermod llmgate llmgate-tunnel"}
	if got := env.acc.callLog(); !slices.Equal(got, want) {
		t.Fatalf("cloudflared 账号动作不对: %v", got)
	}
	for rel, name := range map[string]string{
		filepath.Join(deployUnitDir, DefaultTunnelUnit): deploy.CloudflaredUnit,
		"etc/llmgate/cloudflared-resolv.conf":           deploy.CloudflaredResolv,
		"etc/nftables.d/llmgate-cloudflared.nft":        deploy.CloudflaredNft,
	} {
		if !bytes.Equal(env.file(rel), deploy.File(name)) {
			t.Fatalf("%s 与固件内嵌版本不一致", rel)
		}
	}
	if info, _ := os.Stat(filepath.Join(env.root, deployUnitDir, DefaultTunnelUnit)); info.Mode().Perm() != 0o644 {
		t.Fatalf("unit 权限应是 0644: %v", info.Mode())
	}
	if env.unit.saw("daemon-reload") != 1 {
		t.Fatalf("unit 落位后应 daemon-reload 一次: %v", env.unit.calls)
	}
	env.waitCalls(gatewayRestartCall, 1)

	// 网关重启后带上了组：再装一个版本，账号、文件、daemon-reload 与网关都不再动。
	env.restartGateway()
	st, err = env.e.ComponentInstall(ctx, ComponentCloudflared, env.artifact("2026.8.3"))
	if err != nil || st.GatewayRestart {
		t.Fatalf("再装不该重启网关: %+v %v", st, err)
	}
	if got := env.acc.callLog(); !slices.Equal(got, want) {
		t.Fatalf("再装不该动账号: %v", got)
	}
	time.Sleep(20 * time.Millisecond)
	if env.unit.saw("daemon-reload") != 1 || env.unit.saw(gatewayRestartCall) != 1 {
		t.Fatalf("再装不该 reload 或重启网关: %v", env.unit.calls)
	}

	// Mihomo 只要专用用户与 unit，网关不用入组、不用重启。
	st, err = env.e.ComponentInstall(ctx, ComponentMihomo, env.artifact("1.19.14"))
	if err != nil || st.GatewayRestart {
		t.Fatalf("Mihomo 安装不该重启网关: %+v %v", st, err)
	}
	want = append(want, "groupadd llmgate-proxy", "useradd llmgate-proxy")
	if got := env.acc.callLog(); !slices.Equal(got, want) {
		t.Fatalf("Mihomo 账号动作不对: %v", got)
	}
	if !bytes.Equal(env.file(filepath.Join(deployUnitDir, DefaultProxyUnit)), deploy.File(deploy.MihomoUnit)) {
		t.Fatal("Mihomo unit 与固件内嵌版本不一致")
	}
	time.Sleep(20 * time.Millisecond)
	if env.unit.saw(gatewayRestartCall) != 1 {
		t.Fatalf("Mihomo 安装不该重启网关: %v", env.unit.calls)
	}
}

// 走样的 unit 在安装时重写；起 connector 前只对齐文件（删掉的 unit 补回来），不动账号。
func TestDeployRewritesDriftedFilesAndSyncsBeforeStart(t *testing.T) {
	env := newDeployEnv(t)
	ctx := context.Background()
	unit := filepath.Join(env.root, deployUnitDir, DefaultTunnelUnit)
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("[Service]\nExecStart=/bin/false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := env.e.ComponentInstall(ctx, ComponentCloudflared, env.artifact("2026.8.2")); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(env.file(filepath.Join(deployUnitDir, DefaultTunnelUnit)), deploy.File(deploy.CloudflaredUnit)) {
		t.Fatal("走样的 unit 应被重写")
	}
	accountCalls := len(env.acc.callLog())
	reloads := env.unit.saw("daemon-reload")

	if err := os.Remove(unit); err != nil {
		t.Fatal(err)
	}
	if _, err := env.e.TunnelStart(ctx, "eyJ.x"); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(env.file(filepath.Join(deployUnitDir, DefaultTunnelUnit)), deploy.File(deploy.CloudflaredUnit)) {
		t.Fatal("起 connector 前应补回 unit")
	}
	if env.unit.saw("daemon-reload") != reloads+1 {
		t.Fatalf("补回 unit 后应 daemon-reload: %v", env.unit.calls)
	}
	if len(env.acc.callLog()) != accountCalls {
		t.Fatalf("起服务不该动账号: %v", env.acc.callLog())
	}
	// 文件已对齐：再起一次不 reload。
	if _, err := env.e.TunnelStart(ctx, "eyJ.y"); err != nil {
		t.Fatal(err)
	}
	if env.unit.saw("daemon-reload") != reloads+1 {
		t.Fatalf("文件没变不该 reload: %v", env.unit.calls)
	}
}

// 制品没过校验不碰系统；补齐失败则整个安装失败、不落槽位。
func TestComponentInstallDeployOrderAndFailure(t *testing.T) {
	env := newDeployEnv(t)
	ctx := context.Background()
	req := env.artifact("2026.8.2")
	req.SHA256 = strings.Repeat("0", 64)
	if _, err := env.e.ComponentInstall(ctx, ComponentCloudflared, req); err == nil {
		t.Fatal("摘要不符应拒")
	}
	if got := env.acc.callLog(); len(got) != 0 {
		t.Fatalf("制品没过校验不该动账号: %v", got)
	}
	if _, err := os.Stat(filepath.Join(env.root, deployUnitDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("制品没过校验不该落位文件: %v", err)
	}

	env.acc.failAdd = DefaultTunnelUser
	_, err := env.e.ComponentInstall(ctx, ComponentCloudflared, env.artifact("2026.8.2"))
	if err == nil || !strings.Contains(err.Error(), "补齐组件部署失败") || !strings.Contains(err.Error(), "llmgate-tunnel") {
		t.Fatalf("建用户失败应报补齐部署失败: %v", err)
	}
	if st, _ := env.e.ComponentStatus(ComponentCloudflared); st.Installed {
		t.Fatal("补齐失败不该落槽位")
	}
}

func TestComponentDeploy(t *testing.T) {
	env := newDeployEnv(t)
	ctx := context.Background()
	res, err := env.e.ComponentDeploy(ctx, ComponentCloudflared)
	if err != nil || !res.GatewayRestart {
		t.Fatalf("补齐部署应报会重启网关: %+v %v", res, err)
	}
	if st, _ := env.e.ComponentStatus(ComponentCloudflared); st.Installed {
		t.Fatal("补齐部署不该动槽位")
	}
	env.waitCalls(gatewayRestartCall, 1)
	env.restartGateway()
	if res, err := env.e.ComponentDeploy(ctx, ComponentCloudflared); err != nil || res.GatewayRestart {
		t.Fatalf("已补齐再点不该重启网关: %+v %v", res, err)
	}
	if _, err := env.e.ComponentDeploy(ctx, "bogus"); !errors.Is(err, ErrUnknownComponent) {
		t.Fatalf("未知组件: %v", err)
	}
	// Codex App Server 没有部署前提：什么都不动。
	before := len(env.acc.callLog())
	if res, err := env.e.ComponentDeploy(ctx, ComponentCodexAppServer); err != nil || res.GatewayRestart || len(env.acc.callLog()) != before {
		t.Fatalf("Codex App Server 不该有部署动作: %+v %v", res, err)
	}

	// 没装配（非 root 的 dev 进程）：安装照常，「补齐部署」经 UDS 答 409。
	plain := newCompEnv(t)
	if _, err := plain.e.ComponentDeploy(ctx, ComponentCloudflared); !errors.Is(err, ErrDeployUnavailable) {
		t.Fatalf("没装配应拒: %v", err)
	}
	sock := filepath.Join(t.TempDir(), "u.sock")
	srv := NewServer(plain.e, nil)
	ln, err := srv.Listen(sock, "")
	if err != nil {
		t.Fatal(err)
	}
	sctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = srv.Serve(sctx, ln); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	var ee *EngineError
	if _, err := NewClient(sock).ComponentDeploy(ctx, ComponentCloudflared); !errors.As(err, &ee) || ee.Status != 409 {
		t.Fatalf("没装配经 UDS 应是 409: %v", err)
	}
}

func TestComponentDeployOverUDS(t *testing.T) {
	env := newDeployEnv(t)
	sock := filepath.Join(t.TempDir(), "u.sock")
	srv := NewServer(env.e, nil)
	ln, err := srv.Listen(sock, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx, ln); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	c := NewClient(sock)
	res, err := c.ComponentDeploy(ctx, ComponentCloudflared)
	if err != nil || !res.GatewayRestart {
		t.Fatalf("经 UDS 补齐部署: %+v %v", res, err)
	}
	st, err := c.ComponentInstall(ctx, ComponentCloudflared, env.artifact("2026.8.2"))
	if err != nil || !st.GatewayRestart {
		// 网关还没重启、进程仍缺组：安装应答照样带上 gateway_restart。
		t.Fatalf("经 UDS 安装应带回 gateway_restart: %+v %v", st, err)
	}
}

// 固件升级在飞时不另外重启网关（那条序列自己会重启它）；已经安排了的不重复安排。
func TestGatewaydRestartScheduling(t *testing.T) {
	env := newDeployEnv(t)
	env.e.opt.StartDelay = 30 * time.Millisecond
	env.e.scheduleGatewaydRestart()
	env.e.scheduleGatewaydRestart()
	env.waitCalls(gatewayRestartCall, 1)
	time.Sleep(60 * time.Millisecond)
	if n := env.unit.saw(gatewayRestartCall); n != 1 {
		t.Fatalf("重复安排应只重启一次，实际 %d", n)
	}

	env.e.mu.Lock()
	env.e.busy = true
	env.e.mu.Unlock()
	env.e.scheduleGatewaydRestart()
	time.Sleep(80 * time.Millisecond)
	if n := env.unit.saw(gatewayRestartCall); n != 1 {
		t.Fatalf("固件升级在飞时不该重启网关，实际 %d", n)
	}
}

func TestGatewaydNeedsRestart(t *testing.T) {
	env := newDeployEnv(t)
	ctx := context.Background()
	env.e.opt.Deploy.GatewaydGroups = func(context.Context) ([]int, error) { return nil, nil }
	if env.e.gatewaydNeedsRestart(ctx, []int{5}) {
		t.Fatal("网关没在跑不用重启")
	}
	env.e.opt.Deploy.GatewaydGroups = func(context.Context) ([]int, error) { return nil, errors.New("读不到") }
	if !env.e.gatewaydNeedsRestart(ctx, []int{5}) {
		t.Fatal("读不到进程的组按需要重启处理")
	}
	env.e.opt.Deploy.GatewaydGroups = func(context.Context) ([]int, error) { return []int{990, 5}, nil }
	if env.e.gatewaydNeedsRestart(ctx, []int{5}) {
		t.Fatal("已在组里不用重启")
	}
}

func TestParseProcGroups(t *testing.T) {
	status := "Name:\tllmgate\nUmask:\t0022\nUid:\t995\t995\t995\t995\nGid:\t990\t991\t990\t990\nNgid:\t0\nGroups:\t989 988 \n"
	got, err := parseProcGroups([]byte(status))
	if err != nil || !slices.Equal(got, []int{991, 989, 988}) {
		t.Fatalf("有效 gid 与附加组: %v %v", got, err)
	}
	got, err = parseProcGroups([]byte("Gid:\t990\t990\t990\t990\nGroups:\t\n"))
	if err != nil || !slices.Equal(got, []int{990}) {
		t.Fatalf("没有附加组: %v %v", got, err)
	}
	for _, bad := range []string{"Name:\tx\n", "Gid:\t990\n", "Gid:\t990\t990\nGroups:\tx\n"} {
		if _, err := parseProcGroups([]byte(bad)); err == nil {
			t.Fatalf("应拒 %q", bad)
		}
	}
}

// 真实 /proc 与 /etc/group 的只读核对：本进程的 status 解析得出自己的有效 gid 与附加组；root 组与
// root 用户在任何 Linux 上都在，不存在的名字答 found=false 而不是报错。不写任何系统文件。
func TestProcAndAccountsReadOnly(t *testing.T) {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Skipf("没有 /proc：%v", err)
	}
	gids, err := parseProcGroups(raw)
	if err != nil || !slices.Contains(gids, os.Getegid()) {
		t.Fatalf("本进程的组 %v 应含有效 gid %d：%v", gids, os.Getegid(), err)
	}
	sup, _ := os.Getgroups()
	for _, g := range sup {
		if !slices.Contains(gids, g) {
			t.Fatalf("本进程的组 %v 应含附加组 %d", gids, g)
		}
	}

	var a SystemAccounts
	if gid, found, err := a.GroupID("root"); err != nil || !found || gid != 0 {
		t.Fatalf("root 组：%d %v %v", gid, found, err)
	}
	if _, found, err := a.GroupID("llmgate-no-such-group"); err != nil || found {
		t.Fatalf("不存在的组应答 found=false：%v %v", found, err)
	}
	if ok, err := a.UserExists("root"); err != nil || !ok {
		t.Fatalf("root 用户：%v %v", ok, err)
	}
	if ok, err := a.UserExists("llmgate-no-such-user"); err != nil || ok {
		t.Fatalf("不存在的用户应答 false：%v %v", ok, err)
	}
	if ids, err := a.UserGroupIDs("root"); err != nil || !slices.Contains(ids, 0) {
		t.Fatalf("root 用户的组：%v %v", ids, err)
	}
}
