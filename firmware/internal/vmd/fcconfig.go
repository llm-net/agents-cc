package vmd

// Firecracker 配置文件（--config-file，4.3）：路径全是 jailer chroot 里的相对位置（run-vm 把内核与两块盘硬链接
// 进 chroot）。只用 GA 能力：两块盘都是 Writeback 缓存 + 同步 I/O，一张网卡，vsock，logger 写 FIFO；不配 MMDS、
// balloon、metrics。is_root_device 的盘由 Firecracker 自己在内核命令行上补 root=/dev/vda rw；开了 --enable-pci
// 它就不再补 pci=off，所以命令行里不写这两样。

import (
	"encoding/json"
	"strings"
)

// chroot 里的固定位置。
const (
	chrootKernel    = "/vmlinux"
	chrootSystem    = "/system.ext4"
	chrootData      = "/data.ext4"
	chrootConfig    = "/config.json"
	chrootLogFIFO   = "/firecracker.log"
	chrootVsock     = "/v.sock"
	chrootAPISocket = "/run/firecracker.socket"
)

type fcBootSource struct {
	KernelImagePath string `json:"kernel_image_path"`
	BootArgs        string `json:"boot_args"`
}

type fcDrive struct {
	DriveID      string `json:"drive_id"`
	PathOnHost   string `json:"path_on_host"`
	IsRootDevice bool   `json:"is_root_device"`
	IsReadOnly   bool   `json:"is_read_only"`
	CacheType    string `json:"cache_type"`
	IOEngine     string `json:"io_engine"`
}

type fcMachine struct {
	VCPUCount  int  `json:"vcpu_count"`
	MemSizeMiB int  `json:"mem_size_mib"`
	SMT        bool `json:"smt"`
}

type fcNetIface struct {
	IfaceID     string `json:"iface_id"`
	GuestMAC    string `json:"guest_mac"`
	HostDevName string `json:"host_dev_name"`
}

type fcVsock struct {
	GuestCID int    `json:"guest_cid"`
	UDSPath  string `json:"uds_path"`
}

type fcLogger struct {
	LogPath       string `json:"log_path"`
	Level         string `json:"level"`
	ShowLevel     bool   `json:"show_level"`
	ShowLogOrigin bool   `json:"show_log_origin"`
}

type fcConfig struct {
	BootSource        fcBootSource `json:"boot-source"`
	Drives            []fcDrive    `json:"drives"`
	MachineConfig     fcMachine    `json:"machine-config"`
	NetworkInterfaces []fcNetIface `json:"network-interfaces"`
	Vsock             fcVsock      `json:"vsock"`
	Logger            fcLogger     `json:"logger"`
}

// BootArgs 是 guest 内核命令行：reboot=k 让 guest 重启时 Firecracker 退出（包装据此重新拉起）；panic=1；串口关闭；
// 网络经内核 ip= 静态配置（ip=<VM IP>::<网关>:<掩码>:<主机名>:eth0:off:<DNS1>:<DNS2>）。
func BootArgs(ip, gateway, mask, hostname string, dns []string) string {
	ipArg := "ip=" + ip + "::" + gateway + ":" + mask + ":" + hostname + ":eth0:off"
	for i, d := range dns {
		if i == 2 {
			break
		}
		ipArg += ":" + d
	}
	return strings.Join([]string{"reboot=k", "panic=1", "8250.nr_uarts=0", "quiet", "net.ifnames=0", ipArg}, " ")
}

// FirecrackerConfig 渲染一台 VM 的配置文件。
func FirecrackerConfig(id, hostname string, vcpus, memoryMiB int, ip, mac, gateway, mask string, dns []string) []byte {
	drive := func(id, path string, root bool) fcDrive {
		return fcDrive{DriveID: id, PathOnHost: path, IsRootDevice: root, CacheType: "Writeback", IOEngine: "Sync"}
	}
	cfg := fcConfig{
		BootSource:        fcBootSource{KernelImagePath: chrootKernel, BootArgs: BootArgs(ip, gateway, mask, hostname, dns)},
		Drives:            []fcDrive{drive("system", chrootSystem, true), drive("data", chrootData, false)},
		MachineConfig:     fcMachine{VCPUCount: vcpus, MemSizeMiB: memoryMiB, SMT: false},
		NetworkInterfaces: []fcNetIface{{IfaceID: "eth0", GuestMAC: mac, HostDevName: tapName(id)}},
		Vsock:             fcVsock{GuestCID: VsockGuestCID, UDSPath: chrootVsock},
		Logger:            fcLogger{LogPath: chrootLogFIFO, Level: "Info", ShowLevel: true},
	}
	raw, _ := json.MarshalIndent(cfg, "", "  ")
	return append(raw, '\n')
}

// JailerArgs 是 run-vm 起 jailer 的参数：每台 VM 独立 uid / gid 与 chroot，cgroup v2 且不建 cgroup（资源限制由
// systemd 实例单元给）；不 --daemonize、不 --new-pid-ns（jailer exec 成 Firecracker，包装留在前台等它）。
//
// jailer v1.17.0 的 --parent-cgroup：cgroup v2 且没有 --cgroup 时它不建 cgroup，只在 <cgroup2 挂载点>/<parent_cgroup>
// 存在时把自己挪进去（不存在就原地不动）；路径必须是相对 cgroup2 根的相对路径（不能以 / 开头、不能含 . 或 ..）。
// 缺省值是 exec 文件名 firecracker——节点上若恰好有 /sys/fs/cgroup/firecracker 就会逃出单元的 MemoryMax。所以
// parentCgroup 传 run-vm 自己所在的 cgroup（unitCgroup 从 /proc/self/cgroup 读出，即本实例单元的 cgroup，形如
// llmgate.slice/llmgate-vm.slice/llmgate-vm@<id>.service——带连字符的 slice 名会嵌套），挪动即原地不动。
// -- 之后是给 Firecracker 的参数。
func JailerArgs(id, execFile string, uid int, chrootBase, parentCgroup string) []string {
	return []string{
		"--id", id,
		"--exec-file", execFile,
		"--uid", itoa(uid), "--gid", itoa(uid),
		"--chroot-base-dir", chrootBase,
		"--cgroup-version", "2",
		"--parent-cgroup", parentCgroup,
		"--",
		"--enable-pci",
		"--config-file", chrootConfig,
		"--api-sock", chrootAPISocket,
	}
}
