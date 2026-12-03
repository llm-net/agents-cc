package devhost

// Firecracker 节点上的 VM 首次启动时工作空间还没 clone：镜像里的 llmgate-vm-setup.service 在每块系统盘上只跑一次
// 仓库声明的 ~/workspace/.llmgate/setup.sh（以 dev 身份，Type=exec 在后台跑，日志有上限），所以建立任务在 clone
// 之后让它补跑一次；重建系统盘后的第一次启动由镜像自己再跑。脚本是仓库的内容，设备只触发、只取结果与日志尾段。
//
// 结果的唯一来源是系统盘上的标记 /var/lib/llmgate-vm/setup.done（镜像写，root、0644）：脚本跑完（不论成败）写
// rc=<退出码>、started=、finished= 三行，之后这块系统盘不再跑；仓库里没有 setup.sh 时不写。单元的
// ConditionPathExists 让已有标记时 systemctl start 什么都不做且返回 0，所以设备不看 systemctl 的退出码，而是等单元
// 不再 active 之后读标记。镜像一侧的说明见 github.com/llm-net/agents-cc 的 vm-image/docs/design.md「guest 契约」。

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/agenthost"
)

// vmSetupMarker 是脚本首行：假主机凭它认出这段脚本。
const vmSetupMarker = "# llmgate-vm-setup"

// VM 镜像里 setup 单元的名字、标记与日志（agents-cc 仓库 vm-image/rootfs/overlay/usr/lib/llmgate-vm/setup）。
const (
	vmSetupUnit     = "llmgate-vm-setup.service"
	vmSetupMarkPath = "/var/lib/llmgate-vm/setup.done"
	vmSetupLogPath  = "/var/log/llmgate-vm/setup.log"
)

const (
	// vmSetupRunTimeout 是整条命令的上限：agenthost.Conn.Run 能给的最大值（再大会被它悄悄截成这个）。
	vmSetupRunTimeout = agenthost.MaxRunTimeout
	// vmSetupWait 是脚本在 VM 里等单元跑完的时长，给建立 SSH 会话与收尾留 2 分钟。到点还在跑就报 running：单元不受
	// 影响，照常跑到结束（镜像给它的上限是 2 小时）。
	vmSetupWait = vmSetupRunTimeout - 2*time.Minute
)

// VMSetupResult.Status 的取值。
const (
	// VMSetupAbsent：没有标记，仓库里也没有 .llmgate/setup.sh（单元没跑）。
	VMSetupAbsent = "absent"
	// VMSetupOK：标记里退出码为 0。
	VMSetupOK = "ok"
	// VMSetupFailed：标记里退出码非零，或单元没把脚本跑起来。
	VMSetupFailed = "failed"
	// VMSetupRunning：等到 vmSetupWait 单元还在跑；结果之后看 VM 里的标记与日志。
	VMSetupRunning = "running"
)

// vmSetupScript 以登录用户（dev）身份跑：没有标记时，仓库里没有 setup.sh 即报 absent，否则触发单元（Type=exec，
// systemctl start 在脚本 exec 之后就返回）；然后每 2 秒看一次单元，不再 active 就按标记报 ok / failed，到 deadline
// 还在跑就报 running。输出第一行是 setup=<结果>，failed / running 其后是日志尾段（setup.log 最后 20 行；单元没把
// 脚本跑起来时是 systemctl 的报错与单元 journal 的最后 20 行）。脚本里没有单引号，整段放进 sh -c '…'。
var vmSetupScript = vmSetupMarker + `
unit=` + vmSetupUnit + `
mark=` + vmSetupMarkPath + `
log=` + vmSetupLogPath + `
script="$HOME/workspace/.llmgate/setup.sh"
deadline=$(( $(date +%s) + ` + strconv.Itoa(int(vmSetupWait/time.Second)) + ` ))
logtail() { if [ -r "$log" ]; then tail -n 20 "$log"; fi; }
unitlog() { sudo -n journalctl -u "$unit" -n 20 -o cat --no-pager 2>/dev/null; }
if [ ! -e "$mark" ]; then
	if [ ! -f "$script" ]; then echo "setup=absent"; exit 0; fi
	if ! err=$(sudo -n systemctl start "$unit" 2>&1); then
		echo "setup=failed"
		printf "%s\n" "$err"
		unitlog
		exit 0
	fi
fi
while :; do
	case $(systemctl is-active "$unit" 2>/dev/null) in
	inactive | failed) break ;;
	esac
	if [ "$(date +%s)" -ge "$deadline" ]; then echo "setup=running"; logtail; exit 0; fi
	sleep 2
done
if [ -e "$mark" ]; then
	if [ "$(sed -n "s/^rc=//p" "$mark" | head -n 1)" = 0 ]; then echo "setup=ok"; exit 0; fi
	echo "setup=failed"
	logtail
	exit 0
fi
if [ ! -f "$script" ]; then echo "setup=absent"; exit 0; fi
echo "setup=failed"
unitlog
exit 0
`

// VMSetupResult 是补跑 setup.sh 的结果。
type VMSetupResult struct {
	// Status 是 VMSetupAbsent、VMSetupOK、VMSetupFailed 或 VMSetupRunning。
	Status string
	// LogTail 是 failed / running 时的日志尾段（仓库脚本的输出或单元的 journal，不含设备凭据）。
	LogTail string
}

// RunVMSetup 在 VM 主机上补跑一次仓库的 .llmgate/setup.sh（经镜像里的 llmgate-vm-setup.service），至多等
// vmSetupWait。只对 Firecracker 节点上的 VM 有意义；脚本失败或还在跑都不是这个调用的错误，结果里说明。
func (m *Manager) RunVMSetup(ctx context.Context, hostID int64) (*VMSetupResult, error) {
	host, err := m.workspaceHost(ctx, hostID)
	if err != nil {
		return nil, err
	}
	if !host.IsVM() {
		return nil, &Error{Code: CodeKindNotAllowed, Msg: "只有 Firecracker 节点上的 VM 才有镜像里的 setup 单元。"}
	}
	ctx, cancel := context.WithTimeout(ctx, hostTimeout+vmSetupRunTimeout)
	defer cancel()
	c, err := m.hosts.Open(ctx, host.ID)
	if err != nil {
		return nil, fromAgent(err)
	}
	defer c.Close()
	out, stderr, code, err := m.run(ctx, c, "/bin/sh -c '"+vmSetupScript+"'", "", vmSetupRunTimeout)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, &Error{Code: CodeCommandFailed, Msg: fmt.Sprintf("在 VM 上触发 setup 失败（退出码 %d）%s", code, tail(stderr))}
	}
	return parseVMSetup(out, stderr)
}

// parseVMSetup 解设备脚本的输出：第一行 setup=<结果>（之前的行不算），failed / running 时其后的非空行是日志尾段。
func parseVMSetup(out, stderr string) (*VMSetupResult, error) {
	res := &VMSetupResult{}
	var logLines []string
	for _, line := range strings.Split(out, "\n") {
		if res.Status == "" {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "setup="); ok {
				res.Status = v
			}
			continue
		}
		if strings.TrimSpace(line) != "" {
			logLines = append(logLines, line)
		}
	}
	switch res.Status {
	case VMSetupAbsent, VMSetupOK:
	case VMSetupFailed, VMSetupRunning:
		res.LogTail = strings.Join(logLines, "\n")
	case "":
		return nil, &Error{Code: CodeCommandFailed, Msg: "VM 上的 setup 脚本没有报出结果" + tail(stderr)}
	default:
		return nil, &Error{Code: CodeCommandFailed, Msg: fmt.Sprintf("VM 上的 setup 脚本报了认不出的结果 %q", res.Status)}
	}
	return res, nil
}
