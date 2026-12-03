package vmd

// 配置（/etc/llmgate-vmd/config.json，root、0600）与状态目录布局。配置由 `llmgate-vmd install` 写下，守护进程改
// 节点设置、落定自动挑出的网段时回写；run-vm 包装只读。节点路径（绝对路径）都经 System.Root 拼成真实路径。

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Config 是 config.json。
type Config struct {
	Socket   string `json:"socket"`
	User     string `json:"user"`
	StateDir string `json:"state_dir"`
	// Bridge 恒为 BridgeName（写出来只为让人看得懂）。
	Bridge   string   `json:"bridge"`
	Settings Settings `json:"settings"`
	// Subnet 是在用的 VM 私网（Settings.Subnet 为空时自动挑出的那段也落在这里，下次启动不再重挑）。
	Subnet string `json:"subnet,omitempty"`
	// OrigIPForward 是安装前 net.ipv4.ip_forward 的原值（"0" / "1"；空 = 没记下），卸载时恢复。
	OrigIPForward string `json:"orig_ip_forward,omitempty"`
	// Ingress 是 HTTP 入口的设置（routes.go）。
	Ingress IngressSettings `json:"ingress"`
}

func defaultConfig() Config {
	return Config{Socket: DefaultSocket, StateDir: DefaultStateDir, Bridge: BridgeName}
}

// rootPath 把节点绝对路径拼到根下。
func rootPath(sys System, p string) string {
	root := sys.Root()
	if root == "" || root == "/" {
		return p
	}
	return filepath.Join(root, p)
}

func configPath(sys System, configDir string) string {
	if configDir == "" {
		configDir = DefaultConfigDir
	}
	return rootPath(sys, filepath.Join(configDir, "config.json"))
}

// ReadConfig 读配置；不存在即缺省。
func ReadConfig(sys System, configDir string) (Config, error) {
	cfg := defaultConfig()
	path := configPath(sys, configDir)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("%s: %w", path, err)
	}
	if cfg.Socket == "" {
		cfg.Socket = DefaultSocket
	}
	if cfg.StateDir == "" {
		cfg.StateDir = DefaultStateDir
	}
	cfg.Bridge = BridgeName
	return cfg, nil
}

// writeConfig 原子地写配置（0600）。
func writeConfig(sys System, configDir string, cfg Config) error {
	path := configPath(sys, configDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, _ := json.MarshalIndent(cfg, "", "  ")
	return writeFileAtomic(path, append(raw, '\n'), 0o600)
}

// layout 是状态目录下各处的真实路径（已拼根）。
//
//	firecracker/{a,b}/{firecracker,jailer,release.json}   两个槽位；current → a | b
//	images/<版本>/{vmlinux,rootfs.ext4,image.json}         镜像（最近两个完整版本）
//	vms/<id>/{vm.json,runtime.json,http-routes.json,system.ext4,data.ext4,vmlinux,firecracker.json,firecracker.log,stopping,watchdog}
//	jail/firecracker/<id>/root/                            jailer 的 chroot（与 vms/ 同一文件系统，硬链接）
//	tmp/                                                   下载 / 上传的临时文件（同一文件系统，校验通过即改名入库）
type layout struct {
	state string
}

func newLayout(sys System, stateDir string) layout {
	return layout{state: rootPath(sys, stateDir)}
}

func (l layout) fcDir() string                 { return filepath.Join(l.state, "firecracker") }
func (l layout) fcSlot(name string) string     { return filepath.Join(l.fcDir(), name) }
func (l layout) fcCurrent() string             { return filepath.Join(l.fcDir(), "current") }
func (l layout) imagesDir() string             { return filepath.Join(l.state, "images") }
func (l layout) imageDir(v string) string      { return filepath.Join(l.imagesDir(), v) }
func (l layout) vmsDir() string                { return filepath.Join(l.state, "vms") }
func (l layout) vmDir(id string) string        { return filepath.Join(l.vmsDir(), id) }
func (l layout) vmFile(id, name string) string { return filepath.Join(l.vmDir(id), name) }
func (l layout) jailBase() string              { return filepath.Join(l.state, "jail") }
func (l layout) jailDir(id string) string      { return filepath.Join(l.jailBase(), "firecracker", id) }
func (l layout) chroot(id string) string       { return filepath.Join(l.jailDir(id), "root") }
func (l layout) apiSocket(id string) string    { return filepath.Join(l.chroot(id), chrootAPISocket) }
func (l layout) tmpDir() string                { return filepath.Join(l.state, "tmp") }
func (l layout) lockFile() string              { return filepath.Join(l.state, "net.lock") }

// ensure 建出状态目录骨架（root、0700；jail 的 chroot 由 run-vm 逐台建）。
func (l layout) ensure() error {
	for _, d := range []string{l.state, l.fcDir(), l.imagesDir(), l.vmsDir(), l.jailBase(), l.tmpDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// ---- 小工具 ----

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	return os.Rename(name, path)
}

func readJSON(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

func writeJSON0600(path string, v any) error {
	raw, _ := json.MarshalIndent(v, "", "  ")
	return writeFileAtomic(path, append(raw, '\n'), 0o600)
}

// readTrim 读一个小文件并去掉首尾空白（读不到为空串）。
func readTrim(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// fileLock 是跨进程的排他锁（守护进程与各台 VM 的 run-vm 包装一起改网桥与 nftables 时串行）。
type fileLock struct{ f *os.File }

func lockFile(path string) (*fileLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return &fileLock{f: f}, nil
}

func (l *fileLock) unlock() {
	syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	l.f.Close()
}
