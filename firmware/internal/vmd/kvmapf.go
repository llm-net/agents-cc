package vmd

// KVM 异步缺页（async PF）：节点本身是 KVM 客户机时，宿主暂时给不出某页内存（换出、回收中）会先让客户机里的任务
// 挂起、页就绪后再发通知唤醒它。客户机里再跑 Firecracker（嵌套虚拟化）时这个就绪通知可能丢失，任务就永久卡在
// kvm_async_pf_task_wait_schedule（D 状态）：日志服务往往先卡住，随后整个节点假死。内核参数 no-kvmapf 关掉这个
// 机制，缺页改由宿主同步处理（vCPU 原地等页），不再依赖就绪通知。
//
// 安装时节点是 KVM 客户机、内核命令行还没有 no-kvmapf、有 /etc/default/grub 与 update-grub（Debian / Ubuntu），
// 就写一份带标记的 GRUB drop-in 并重新生成 grub.cfg；不重启，节点下次重启才生效，在那之前节点检查 CheckKVMAsyncPF
// 给警告。卸载只收走带标记的 drop-in。别的引导方式不动，节点检查照样提示。

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	kvmAsyncPFParam = "no-kvmapf"
	// KVMAsyncPFDropIn 是安装时写的 GRUB drop-in（排在 cloud-init 等的 50-* 之后，追加而不覆盖已有参数）。
	KVMAsyncPFDropIn  = "/etc/default/grub.d/90-llmgate-no-kvmapf.cfg"
	kvmAsyncPFMarker  = "# llmgate-vmd: no-kvmapf"
	kvmClockSources   = "/sys/devices/system/clocksource/clocksource0/available_clocksource"
	grubDefaults      = "/etc/default/grub"
	updateGrubTimeout = 3 * time.Minute
)

// KVMAsyncPFDropInText 是 drop-in 的全文。
const KVMAsyncPFDropInText = kvmAsyncPFMarker + `
# Agents Gate Firecracker 节点：本机是 KVM 客户机，关闭 KVM 异步缺页，免得嵌套运行 VM 时任务卡死在
# kvm_async_pf_task_wait_schedule。卸载 llmgate-vmd 时删除。
GRUB_CMDLINE_LINUX="${GRUB_CMDLINE_LINUX:+$GRUB_CMDLINE_LINUX }` + kvmAsyncPFParam + `"
`

// kvmGuest 报告节点是不是 KVM 客户机（可选时钟源里有 kvm-clock）。
func kvmGuest(sys System) bool {
	for _, f := range strings.Fields(readTrim(rootPath(sys, kvmClockSources))) {
		if f == "kvm-clock" {
			return true
		}
	}
	return false
}

// kvmAsyncPFOff 报告当前内核命令行是否带着 no-kvmapf。
func kvmAsyncPFOff(sys System) bool {
	for _, f := range strings.Fields(readTrim(rootPath(sys, "/proc/cmdline"))) {
		if f == kvmAsyncPFParam {
			return true
		}
	}
	return false
}

// ownDropIn 报告 drop-in 在不在、是不是安装时写的那份（带标记）。
func ownDropIn(sys System) (exists, own bool) {
	raw, err := os.ReadFile(rootPath(sys, KVMAsyncPFDropIn))
	if err != nil {
		return false, false
	}
	return true, strings.HasPrefix(string(raw), kvmAsyncPFMarker+"\n")
}

// kvmAsyncPFCheck 是警告项 CheckKVMAsyncPF。
func kvmAsyncPFCheck(sys System) Check {
	c := Check{ID: CheckKVMAsyncPF, Level: CheckWarning}
	switch exists, _ := ownDropIn(sys); {
	case !kvmGuest(sys):
		c.OK, c.Detail = true, "不是 KVM 客户机"
	case kvmAsyncPFOff(sys):
		c.OK, c.Detail = true, kvmAsyncPFParam+" 已生效"
	case exists:
		c.Detail = "已写入 " + KVMAsyncPFDropIn + "，待节点重启"
	default:
		c.Detail = "内核命令行没有 " + kvmAsyncPFParam
	}
	return c
}

// ensureKVMAsyncPFOff 在需要时写 drop-in 并跑 update-grub，回写入的路径（没动回 ""）。update-grub 失败就收回
// drop-in 并回错，免得留下没进 grub.cfg 的配置；调用方不因此让安装失败，节点检查会照实提示。
func ensureKVMAsyncPFOff(ctx context.Context, sys System) (string, error) {
	if !kvmGuest(sys) || kvmAsyncPFOff(sys) {
		return "", nil
	}
	if exists, _ := ownDropIn(sys); exists {
		return "", nil
	}
	if _, err := os.Stat(rootPath(sys, grubDefaults)); err != nil {
		return "", nil
	}
	bin, err := sys.LookPath("update-grub")
	if err != nil {
		return "", nil
	}
	p := rootPath(sys, KVMAsyncPFDropIn)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	if err := writeFileAtomic(p, []byte(KVMAsyncPFDropInText), 0o644); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, updateGrubTimeout)
	defer cancel()
	if _, err := sys.Run(ctx, nil, bin); err != nil {
		os.Remove(p)
		return "", err
	}
	return KVMAsyncPFDropIn, nil
}

// removeKVMAsyncPFDropIn 收走安装时写的 drop-in 并重新生成 grub.cfg；别人写的同名文件不动。
func removeKVMAsyncPFDropIn(ctx context.Context, sys System) error {
	if _, own := ownDropIn(sys); !own {
		return nil
	}
	if err := os.Remove(rootPath(sys, KVMAsyncPFDropIn)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	bin, err := sys.LookPath("update-grub")
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, updateGrubTimeout)
	defer cancel()
	_, err = sys.Run(ctx, nil, bin)
	return err
}
