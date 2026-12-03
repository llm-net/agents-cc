package devhost

// 一台主机上装哪个守护进程由它的类型决定：工作节点装 devd（llmgate-devd），模型服务节点装
// modeld（llmgate-modeld），Firecracker 节点装 vmd（llmgate-vmd）。三者的安装 / 卸载 / 检查 / 透传流程相同，
// 只有二进制、unit、配置目录与 socket 路径不同——这份规格把差异收在一处，Manager 的其余代码按规格走。
// vmd 另有两处不同：只为 x86-64 构建（节点必须是 x86-64），以及还有 VM 时拒绝卸载（Strict）。

import (
	"github.com/llm-net/llm-gate/firmware/internal/devd"
	"github.com/llm-net/llm-gate/firmware/internal/modeld"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/vmd"
)

// daemonSpec 是一种守护进程在主机上的布局。
type daemonSpec struct {
	// Name 是短名（devd / modeld / vmd），也是界面上的叫法与制品前缀的一部分。
	Name string
	// BinName 是二进制文件名（llmgate-devd / llmgate-modeld / llmgate-vmd），也是内嵌制品
	// assets/<BinName>-linux-<arch>.gz 的前缀。
	BinName   string
	BinPath   string
	UnitName  string
	ConfigDir string
	Socket    string
	// AMD64Only 为真时只有 linux/amd64 的制品（vmd：Firecracker 节点必须是 x86-64）。
	AMD64Only bool
	// StrictUninstall 为真时守护进程自己的 uninstall 失败就中止卸载脚本（vmd 在还有 VM 时拒绝卸载）。
	StrictUninstall bool
}

var (
	devdSpec = daemonSpec{Name: "devd", BinName: "llmgate-devd", BinPath: devd.DefaultBinPath, UnitName: devd.UnitName,
		ConfigDir: devd.DefaultConfigDir, Socket: devd.DefaultSocket}
	modeldSpec = daemonSpec{Name: "modeld", BinName: "llmgate-modeld", BinPath: modeld.DefaultBinPath, UnitName: modeld.UnitName,
		ConfigDir: modeld.DefaultConfigDir, Socket: modeld.DefaultSocket}
	vmdSpec = daemonSpec{Name: "vmd", BinName: "llmgate-vmd", BinPath: vmd.DefaultBinPath, UnitName: vmd.UnitName,
		ConfigDir: vmd.DefaultConfigDir, Socket: vmd.DefaultSocket, AMD64Only: true, StrictUninstall: true}
)

// specFor 是这台主机该装的守护进程；受控纳管没有守护进程时也给 devd 的规格（只用于文案）。
func specFor(host *store.AgentHost) daemonSpec {
	switch {
	case host != nil && host.IsModelService():
		return modeldSpec
	case host != nil && host.IsVMNode():
		return vmdSpec
	}
	return devdSpec
}

// DaemonSpecs 列出全部守护进程的短名与二进制名（Makefile 与测试对账用）。
func DaemonSpecs() [][2]string {
	return [][2]string{{devdSpec.Name, devdSpec.BinName}, {modeldSpec.Name, modeldSpec.BinName}, {vmdSpec.Name, vmdSpec.BinName}}
}
