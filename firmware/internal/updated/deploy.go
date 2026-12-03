package updated

// 组件的部署前提：专用系统用户 / 组、gatewayd 服务用户的附加组、unit 与配置文件。它们在首次安装
// （install.sh / 部署文档）时落位，但在线升级只换二进制——在引入某个组件之前装的设备升上来就缺。
// 引擎以 root 在两个时机幂等补齐：安装组件（含自动更新），与管理员点「补齐部署」：
//
//   - 用户 / 组缺了就建（groupadd / useradd --system，nologin、无家目录）；
//   - gatewayd 的服务用户不在组件要求的附加组里就 usermod -aG；
//   - unit 与配置文件缺了或与固件内嵌版本（firmware/deploy）不同就原子重写，unit 有变化时
//     daemon-reload；
//   - gatewayd 进程此刻不在要求的附加组里（附加组只在进程启动时生效）就在应答发出后重启
//     gatewayd 一次，应答里带 gateway_restart 让界面提示。
//
// 起组件服务（connector、代理内核）之前只对齐文件，不动账号：账号变了要重启网关，
// 那只在管理员的动作里发生。
//
// 用户、组与路径全是固件常量或启动参数，不拼接调用方输入；日志只记这些名字与路径。

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/llm-net/llm-gate/firmware/deploy"
)

const (
	// DefaultGatewaydUser 是 gatewayd 的服务用户：组件要求的附加组加在它身上。
	DefaultGatewaydUser = "llmgate"

	deployUnitDir      = "etc/systemd/system"
	accountToolTimeout = 30 * time.Second
)

// ErrDeployUnavailable：引擎没有装配部署补齐（非 root 的 dev 进程）。
var ErrDeployUnavailable = errors.New("升级引擎不能补齐部署（未以 root 运行）")

// Accounts 是补齐系统账号的依赖：生产 SystemAccounts，测试注入假实现。
type Accounts interface {
	// GroupID 返回组的 gid；组不存在时 found 为 false。
	GroupID(name string) (gid int, found bool, err error)
	// UserExists 报告系统用户在不在。
	UserExists(name string) (bool, error)
	// UserGroupIDs 返回用户所在的全部组（主组与附加组）。
	UserGroupIDs(name string) ([]int, error)
	AddGroup(ctx context.Context, name string) error
	// AddUser 建一个主组同名的系统用户（主组须已存在）。
	AddUser(ctx context.Context, name, comment string) error
	AddToGroup(ctx context.Context, user, group string) error
}

// DeployOptions 装配部署补齐。零值字段取缺省。
type DeployOptions struct {
	// Root 是落位文件的根目录：生产 "/"，测试指到临时目录。
	Root string
	// Accounts 读写系统账号（缺省 SystemAccounts）。
	Accounts Accounts
	// GatewaydUser 是 gatewayd 的服务用户（缺省 DefaultGatewaydUser）。
	GatewaydUser string
	// GatewaydGroups 读 gatewayd 进程此刻的全部 gid；进程不在跑返回空。缺省读 systemd 的
	// MainPID 与 /proc/<pid>/status。
	GatewaydGroups func(ctx context.Context) ([]int, error)
}

// DeployResult 是「补齐部署」的应答。
type DeployResult struct {
	// GatewayRestart：gatewayd 要重启才能带上新的附加组，引擎已安排在应答后重启它。
	GatewayRestart bool `json:"gateway_restart"`
}

type deployUser struct {
	name    string
	comment string
}

type deployFile struct {
	rel  string // 相对 DeployOptions.Root
	data []byte
	unit bool
}

// deploySpec 是一个组件的部署前提。
type deploySpec struct {
	// users 是组件的专用系统用户（主组同名）。
	users []deployUser
	// gatewayGroups 是 gatewayd 服务用户必须在的附加组。
	gatewayGroups []string
	files         []deployFile
}

func (e *Engine) deploySpec(name string) deploySpec {
	switch name {
	case ComponentCloudflared:
		return deploySpec{
			users: []deployUser{{e.opt.TunnelUser, "llmgate cloudflared connector"}},
			// gatewayd 要把 origin socket 的属组改成 connector 的组。
			gatewayGroups: []string{e.opt.TunnelUser},
			files: []deployFile{
				{rel: filepath.Join(deployUnitDir, e.opt.TunnelUnit), data: deploy.File(deploy.CloudflaredUnit), unit: true},
				{rel: "etc/llmgate/" + deploy.CloudflaredResolv, data: deploy.File(deploy.CloudflaredResolv)},
				// 只落位不加载：能否加载看内核（deploy/README.md「Cloudflare Tunnel」）。
				{rel: "etc/nftables.d/" + deploy.CloudflaredNft, data: deploy.File(deploy.CloudflaredNft)},
			},
		}
	case ComponentMihomo:
		return deploySpec{
			users: []deployUser{{e.opt.ProxyUser, "llmgate mihomo proxy core"}},
			files: []deployFile{
				{rel: filepath.Join(deployUnitDir, e.opt.ProxyUnit), data: deploy.File(deploy.MihomoUnit), unit: true},
			},
		}
	}
	return deploySpec{}
}

// ComponentDeploy 是管理员的「补齐部署」：只补部署前提、不动槽位；gatewayd 要重启时在应答后安排。
func (e *Engine) ComponentDeploy(ctx context.Context, name string) (*DeployResult, error) {
	if err := checkComponentName(name); err != nil {
		return nil, err
	}
	if e.opt.Deploy == nil {
		return nil, ErrDeployUnavailable
	}
	e.compMu.Lock()
	defer e.compMu.Unlock()
	restart, err := e.ensureDeploy(ctx, name)
	if err != nil {
		return nil, err
	}
	if restart {
		e.scheduleGatewaydRestart()
	}
	return &DeployResult{GatewayRestart: restart}, nil
}

// ensureDeploy 幂等补齐 name 组件的部署前提，返回 gatewayd 是否要重启才能带上附加组。没有装配
// 部署补齐（dev / 测试）时什么都不做。
func (e *Engine) ensureDeploy(ctx context.Context, name string) (bool, error) {
	d := e.opt.Deploy
	if d == nil {
		return false, nil
	}
	spec := e.deploySpec(name)
	e.deployMu.Lock()
	defer e.deployMu.Unlock()
	for _, u := range spec.users {
		if err := e.ensureGroup(ctx, u.name); err != nil {
			return false, err
		}
		ok, err := d.Accounts.UserExists(u.name)
		if err != nil {
			return false, fmt.Errorf("读取系统用户 %s 失败: %w", u.name, err)
		}
		if !ok {
			if err := d.Accounts.AddUser(ctx, u.name, u.comment); err != nil {
				return false, fmt.Errorf("创建系统用户 %s 失败: %w", u.name, err)
			}
			e.logger.Info("已创建组件专用用户", "component", name, "user", u.name)
		}
	}
	want := make([]int, 0, len(spec.gatewayGroups))
	for _, g := range spec.gatewayGroups {
		gid, found, err := d.Accounts.GroupID(g)
		if err != nil {
			return false, fmt.Errorf("读取系统组 %s 失败: %w", g, err)
		}
		if !found {
			return false, fmt.Errorf("系统里没有 %s 组", g)
		}
		have, err := d.Accounts.UserGroupIDs(d.GatewaydUser)
		if err != nil {
			return false, fmt.Errorf("读取 %s 用户的组失败: %w", d.GatewaydUser, err)
		}
		if !slices.Contains(have, gid) {
			if err := d.Accounts.AddToGroup(ctx, d.GatewaydUser, g); err != nil {
				return false, fmt.Errorf("把 %s 加入 %s 组失败: %w", d.GatewaydUser, g, err)
			}
			e.logger.Info("已把网关服务用户加入组件要求的组", "component", name, "user", d.GatewaydUser, "group", g)
		}
		want = append(want, gid)
	}
	if err := e.writeDeployFilesLocked(ctx, spec.files); err != nil {
		return false, err
	}
	if len(want) == 0 {
		return false, nil
	}
	return e.gatewaydNeedsRestart(ctx, want), nil
}

func (e *Engine) ensureGroup(ctx context.Context, name string) error {
	a := e.opt.Deploy.Accounts
	_, found, err := a.GroupID(name)
	if err != nil {
		return fmt.Errorf("读取系统组 %s 失败: %w", name, err)
	}
	if found {
		return nil
	}
	if err := a.AddGroup(ctx, name); err != nil {
		return fmt.Errorf("创建系统组 %s 失败: %w", name, err)
	}
	e.logger.Info("已创建组件要求的系统组", "group", name)
	return nil
}

// syncDeployFiles 在起组件服务前把该组件的部署文件对齐到固件内嵌版本（不动账号）。失败只记日志：
// 旧文件多半还在，缺了的话紧接着的 systemctl 会把原因报出来。
func (e *Engine) syncDeployFiles(ctx context.Context, name string) {
	if e.opt.Deploy == nil {
		return
	}
	e.deployMu.Lock()
	defer e.deployMu.Unlock()
	if err := e.writeDeployFilesLocked(ctx, e.deploySpec(name).files); err != nil {
		e.logger.Warn("对齐组件部署文件失败", "component", name, "err", err.Error())
	}
}

// writeDeployFilesLocked 把缺了或内容不同的文件原子重写成 0644 root:root，unit 有变化时
// daemon-reload 一次。调用方持 deployMu。
func (e *Engine) writeDeployFilesLocked(ctx context.Context, files []deployFile) error {
	reload := false
	for _, f := range files {
		path := filepath.Join(e.opt.Deploy.Root, f.rel)
		if cur, err := os.ReadFile(path); err == nil && bytes.Equal(cur, f.data) {
			continue
		}
		if err := writeRootFile(path, f.data); err != nil {
			return fmt.Errorf("落位 %s 失败: %w", path, err)
		}
		e.logger.Info("已落位组件部署文件", "path", path)
		reload = reload || f.unit
	}
	if reload {
		if err := e.sysRun(ctx, "daemon-reload"); err != nil {
			return err
		}
	}
	return nil
}

// writeRootFile 同目录临时文件写入 → 0644 root:root → rename。引擎以 Group=llmgate 运行，新建的
// 文件与目录不显式 chown 就会落成 llmgate 属组。
func writeRootFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if os.Geteuid() == 0 {
			_ = os.Chown(dir, 0, 0)
		}
	}
	tmp := path + ".next"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		os.Remove(tmp)
		return err
	}
	if os.Geteuid() == 0 {
		if err := os.Chown(tmp, 0, 0); err != nil {
			os.Remove(tmp)
			return err
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// gatewaydNeedsRestart 报告 gatewayd 进程此刻是否缺 want 里的某个组。读不到进程的组时按缺处理：
// 多重启一次网关，好过组件装好了却连不上。进程不在跑不用重启（下次启动自然带上）。
func (e *Engine) gatewaydNeedsRestart(ctx context.Context, want []int) bool {
	have, err := e.opt.Deploy.GatewaydGroups(ctx)
	if err != nil {
		e.logger.Warn("读取网关进程的组失败，按需要重启处理", "err", err.Error())
		return true
	}
	if have == nil {
		return false
	}
	for _, gid := range want {
		if !slices.Contains(have, gid) {
			return true
		}
	}
	return false
}

// scheduleGatewaydRestart 在应答发出后重启 gatewayd 一次，让它带上新的附加组；已经安排了的不重复。
// 固件升级在飞时不动——那条序列自己会重启网关。
func (e *Engine) scheduleGatewaydRestart() {
	if !e.gwRestartPending.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer e.gwRestartPending.Store(false)
		time.Sleep(e.opt.StartDelay)
		e.mu.Lock()
		busy := e.busy
		e.mu.Unlock()
		if busy {
			return
		}
		if err := e.sysRun(context.Background(), "try-restart", "--no-block", e.opt.GatewaydUnit); err != nil {
			e.logger.Warn("重启网关失败（组件要求的组要等网关下次启动才生效）", "err", err.Error())
			return
		}
		e.logger.Info("已重启网关，让它带上组件要求的组")
	}()
}

// gatewaydGroupsFromProc 是 DeployOptions.GatewaydGroups 的缺省实现：systemd 的 MainPID →
// /proc/<pid>/status 里的有效 gid 与附加组。
func (e *Engine) gatewaydGroupsFromProc(ctx context.Context) ([]int, error) {
	props, err := e.sysShow(ctx, e.opt.GatewaydUnit, "MainPID")
	if err != nil {
		return nil, err
	}
	pid, err := strconv.Atoi(props["MainPID"])
	if err != nil {
		return nil, errors.New("网关 MainPID 不可读")
	}
	if pid <= 0 {
		return nil, nil
	}
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "status"))
	if err != nil {
		return nil, err
	}
	return parseProcGroups(raw)
}

// parseProcGroups 从 /proc/<pid>/status 取有效 gid（Gid 行第二列）与附加组（Groups 行）。
func parseProcGroups(raw []byte) ([]int, error) {
	var gids []int
	sawGid := false
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		key, val, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		fields := strings.Fields(val)
		switch key {
		case "Gid":
			if len(fields) < 2 {
				return nil, errors.New("进程状态的 Gid 行不完整")
			}
			n, err := strconv.Atoi(fields[1])
			if err != nil {
				return nil, errors.New("进程状态的 Gid 行不可读")
			}
			gids = append(gids, n)
			sawGid = true
		case "Groups":
			for _, f := range fields {
				n, err := strconv.Atoi(f)
				if err != nil {
					return nil, errors.New("进程状态的 Groups 行不可读")
				}
				gids = append(gids, n)
			}
		}
	}
	if !sawGid {
		return nil, errors.New("进程状态里没有 Gid 行")
	}
	return gids, nil
}

// ---- 生产的系统账号读写 ----

// SystemAccounts 是生产的 Accounts：读走 os/user（静态构建下直接解析 /etc/passwd、/etc/group），
// 写调 shadow 工具。
type SystemAccounts struct{}

func (SystemAccounts) GroupID(name string) (int, bool, error) {
	g, err := user.LookupGroup(name)
	if err != nil {
		var unknown user.UnknownGroupError
		if errors.As(err, &unknown) {
			return 0, false, nil
		}
		return 0, false, err
	}
	gid, err := strconv.Atoi(g.Gid)
	if err != nil {
		return 0, false, fmt.Errorf("%s 组的 gid 不可读", name)
	}
	return gid, true, nil
}

func (SystemAccounts) UserExists(name string) (bool, error) {
	if _, err := user.Lookup(name); err != nil {
		var unknown user.UnknownUserError
		if errors.As(err, &unknown) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (SystemAccounts) UserGroupIDs(name string) ([]int, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return nil, err
	}
	ids, err := u.GroupIds()
	if err != nil {
		return nil, err
	}
	out := make([]int, 0, len(ids))
	for _, id := range ids {
		n, err := strconv.Atoi(id)
		if err != nil {
			return nil, fmt.Errorf("%s 用户的组 id 不可读", name)
		}
		out = append(out, n)
	}
	return out, nil
}

func (SystemAccounts) AddGroup(ctx context.Context, name string) error {
	return runAccountTool(ctx, "groupadd", "--system", name)
}

func (SystemAccounts) AddUser(ctx context.Context, name, comment string) error {
	return runAccountTool(ctx, "useradd", "--system", "--gid", name, "--no-create-home",
		"--home-dir", "/nonexistent", "--shell", "/usr/sbin/nologin", "--comment", comment, name)
}

func (SystemAccounts) AddToGroup(ctx context.Context, user, group string) error {
	return runAccountTool(ctx, "usermod", "-aG", group, user)
}

// runAccountTool 在固定的系统目录里找 shadow 工具并以最小环境执行；输出只有用户 / 组名，可入错误串。
func runAccountTool(ctx context.Context, tool string, args ...string) error {
	path := ""
	for _, dir := range []string{"/usr/sbin", "/sbin", "/usr/bin", "/bin"} {
		if st, err := os.Stat(filepath.Join(dir, tool)); err == nil && st.Mode().IsRegular() {
			path = filepath.Join(dir, tool)
			break
		}
	}
	if path == "" {
		return fmt.Errorf("系统里没有 %s 命令", tool)
	}
	ctx, cancel := context.WithTimeout(ctx, accountToolTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %v（%s）", tool, err, strings.TrimSpace(string(out)))
	}
	return nil
}
