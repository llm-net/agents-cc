// 智能体 · Firecracker 节点：一台 Firecracker 节点（agent_hosts.kind = vm_node）上守护进程 vmd 管的东西——节点检查、
// 容量、VM 私网、Firecracker、VM 镜像与节点上的 VM。主机 id 在查询串 ?host=<id>，从「主机管理」页那台节点卡片的
// 「节点」进入；只有 Firecracker 节点有这一页（设备答 409）。节点只管非工作空间的基础要求：vmd、Firecracker 环境与
// VM 镜像的下载、升级都在这一页，VM 里工作空间用的工具在工作空间管理里。行为见
// docs/firmware/hosts.md#firecracker-节点。
//
// 版面自上而下：
//   - vmd 与节点信息两张卡：守护进程状态与安装 / 检查 / 卸载（走 /devd 端点，对话框与算力节点页同一套）、架构、
//     内核、CPU 型号与 vmd 自述版本。
//   - 节点检查：必需项（不满足就不能建 VM）与警告项（可以建，给提示），按检查 id 配中文说明，detail 只放事实；
//     「检查节点能否访问设备地址」从设备公布的接入地址里选一条，带 ?gate= 重读一次整页。
//   - 容量（docs/firmware/hosts.md#microvm）与网络：CPU 与已分配 vCPU（可超分，标倍数）、内存（总量 / 预留 / 已分配 / 可分配，不超卖）、
//     数据目录剩余空间（低于 20% 警告）；网桥、网段、网关、DNS 与 IPv4 转发，「节点设置」改网段与内存预留。
//   - Firecracker：当前版本、两个槽位、清单里的最新版本；安装 / 升级（先让节点直连下载，失败时经设备中转）、离线
//     上传官方整包；仍在旧版本上的 VM（下次启动才换）。
//   - VM 镜像：本地版本（大小、完整或只到了一部分、安装时刻），安装、离线上传（分 kernel / rootfs 两部分）、删除。
//   - 节点组件清单：Firecracker 与 VM 镜像两份签名清单的 revision、来路与最新版本；在线检查、离线导入清单与签名。
//   - VM 列表：vmd 的实时读数并上设备侧的工作空间归属；设备上没有记录的标「孤立」。
//
// 长动作（安装、上传）期间按钮置灰、对话框里转圈，做完读一次；零轮询：读数只在进页 / 刷新 / 动作之后重取一次。

import {
  ArrowLeftIcon,
  CheckIcon,
  CircleXIcon,
  Loader2Icon,
  RefreshCwIcon,
  SettingsIcon,
  TriangleAlertIcon,
  UploadIcon,
} from "lucide-react";
import { useState } from "react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Textarea } from "@/components/ui/textarea";
import { DevdDialog, type DevdMode, DotBadge, type Tone, devdBadge, staleDaemon, toneBg } from "@/features/agent-hosts/devd";
import { GateAddressSelect, useGateAddresses } from "@/features/agent-hosts/gate-address";
import { ingressBadge, ingressProblem } from "@/features/workspaces/ingress";
import { vmStateBadge } from "@/features/workspaces/vm-state";
import * as api from "@/lib/api";
import { cn } from "@/lib/cn";
import { useConfirm } from "@/lib/confirm";
import { fmtTime } from "@/lib/format";
import { t, tx } from "@/lib/i18n";
import { navigate, useLocationSearch } from "@/lib/router";
import { fmtBytes } from "@/lib/units";
import { useResource } from "@/lib/use-resource";

import { type HeaderStat, PageContainer, PageHeader, ResourceGate } from "./page-shell";

type Run = (name: string, fn: () => Promise<unknown>) => void;

const fmtMiB = (mib: number): string => fmtBytes(mib * 1024 * 1024);
const dash = (v: string | undefined | null): string => (v === undefined || v === null || v === "" ? "—" : v);

// ---- 排版件 ----

function NodeCard({
  title,
  badge,
  actions,
  className,
  children,
}: {
  title: string;
  badge?: { label: string; tone: Tone } | undefined;
  actions?: React.ReactNode;
  className?: string;
  children: React.ReactNode;
}): React.ReactElement {
  return (
    <Card className={cn("relative min-w-0 gap-3 overflow-hidden px-4 py-3.5", className)}>
      {badge === undefined ? null : <span aria-hidden="true" className={cn("absolute inset-x-0 top-0 h-0.5", toneBg(badge.tone))} />}
      <div className="flex flex-wrap items-center gap-x-2 gap-y-1.5">
        <h2 className="text-sm font-semibold">{title}</h2>
        {badge === undefined ? null : <DotBadge tone={badge.tone}>{badge.label}</DotBadge>}
        {actions === undefined ? null : <div className="ml-auto flex flex-wrap items-center gap-1.5">{actions}</div>}
      </div>
      {children}
    </Card>
  );
}

/** 读数一项：标签在上、值在下。 */
function Fact({ label, children, wide = false, title }: { label: string; children: React.ReactNode; wide?: boolean; title?: string | undefined }): React.ReactElement {
  return (
    <div className={cn("flex min-w-0 flex-col gap-0.5", wide && "col-span-2")}>
      <dt className="text-muted-foreground text-[11px] leading-4">{label}</dt>
      <dd className="min-w-0 truncate text-xs leading-5" title={title}>
        {children}
      </dd>
    </div>
  );
}

function Facts({ children }: { children: React.ReactNode }): React.ReactElement {
  return <dl className="grid grid-cols-2 gap-x-4 gap-y-2.5 sm:grid-cols-4">{children}</dl>;
}

function Note({ tone, children }: { tone: "warn" | "alert" | "muted"; children: React.ReactNode }): React.ReactElement {
  return (
    <p
      className={cn(
        "rounded-md border px-2.5 py-1.5 text-xs leading-5 break-words",
        tone === "warn" ? "bg-signal-alert/10 border-signal-alert/30" : tone === "alert" ? "bg-signal-danger/8 border-signal-danger/25 text-signal-danger" : "bg-muted/40 text-muted-foreground",
      )}
    >
      {children}
    </p>
  );
}

function ErrorLine({ error }: { error: string | null }): React.ReactElement | null {
  if (error === null) return null;
  return (
    <p role="alert" className="text-destructive text-sm">
      {error}
    </p>
  );
}

// ---- 节点检查 ----

/** 检查项的名称与不满足时的说明（按 id 配；vmd 只给事实）。 */
function checkText(id: string): { label: string; problem: string } {
  switch (id) {
    case "arch":
      return { label: t("x86-64 架构"), problem: t("Firecracker 节点目前只支持 x86-64 主机。") };
    case "kvm":
      return { label: t("/dev/kvm 可读写"), problem: t("需要硬件虚拟化：在 BIOS 里打开 VT-x / AMD-V；节点本身是虚拟机时，要在宿主上为它打开嵌套虚拟化。") };
    case "cgroup_v2":
      return { label: t("cgroup v2 统一层级"), problem: t("VM 的资源限制由 systemd 单元给出，要求 cgroup v2 统一层级（较新的发行版缺省即是）。") };
    case "systemd":
      return { label: "systemd", problem: t("vmd 与每台 VM 都由 systemd 托管，要求 systemd 是 PID 1。") };
    case "e2fsprogs":
      return { label: "e2fsprogs", problem: t("建数据盘与扩容要用 mke2fs、resize2fs、e2fsck：请在节点上安装 e2fsprogs。") };
    case "nftables":
      return { label: "nftables", problem: t("VM 私网的转发与隔离规则写在 vmd 独占的 nftables 表里：请在节点上安装 nftables。") };
    case "iproute2":
      return { label: "iproute2", problem: t("建网桥与 tap 要用 ip 与 bridge 命令：请在节点上安装 iproute2。") };
    case "disk_space":
      return { label: t("数据目录剩余空间"), problem: t("数据目录所在的文件系统放不下镜像与至少一台 VM：请腾出空间。") };
    case "gate_reachable":
      return { label: t("节点能访问设备地址"), problem: t("VM 装 gate、调模型都经节点访问设备：节点访问不到所选的设备地址，请换一个地址，或检查节点到设备的网络。") };
    case "disk_free":
      return { label: t("剩余空间不低于 20%"), problem: t("数据盘是稀疏文件，不按逻辑大小预留：剩余空间不多时 VM 写盘可能失败。") };
    case "nested_virt":
      return { label: t("不是嵌套虚拟化"), problem: t("节点本身是虚拟机：Firecracker 官方不测试嵌套虚拟化，性能与稳定性要自己验证。") };
    case "kvm_async_pf":
      return { label: t("KVM 异步缺页已关闭"), problem: t("节点是 KVM 虚拟机且没关异步缺页：在里面跑 VM 时，宿主机的缺页就绪通知可能丢失，节点会假死。安装 vmd 时已在用 GRUB 引导的 Debian / Ubuntu 上写入启动参数 no-kvmapf，重启节点后生效；其他引导方式请自行在内核命令行加上 no-kvmapf 后重启。") };
    case "cpu_tested":
      return { label: t("CPU 在官方测试范围内"), problem: t("这款 CPU 不在 Firecracker 官方测试范围内，可以使用，但要自己验证。") };
    case "kernel_tested":
      return { label: t("宿主内核在官方测试范围内"), problem: t("宿主内核版本不在 Firecracker 官方测试范围内，可以使用，但要自己验证。") };
    case "smt":
      return { label: t("SMT（超线程）关闭"), problem: t("SMT 开着：Firecracker 官方生产建议关闭，以减少 VM 之间的侧信道。") };
    case "ksm":
      return { label: t("KSM 关闭"), problem: t("内核同页合并（KSM）开着：Firecracker 官方生产建议关闭。") };
    case "swap":
      return { label: t("swap 关闭"), problem: t("swap 开着：VM 内存被换出会拖慢 guest，Firecracker 官方生产建议关闭。") };
    case "docker":
      return { label: t("没有运行 Docker"), problem: t("节点上跑着 Docker：它的 FORWARD 策略可能拦截 VM 流量，VM 连不上网时先查这里。") };
    case "forward_policy":
      return { label: t("转发链没有缺省丢弃"), problem: t("节点的防火墙（nftables、firewalld、ufw 或 iptables）把转发缺省设成丢弃：VM 可能连不上网，先在那里放行 VM 私网，或看详情里是哪一处。") };
    case "ip_forward":
      return { label: t("IPv4 转发"), problem: t("IPv4 转发原本关着：vmd 会打开它（节点级改动），卸载 vmd 时恢复原值。") };
    default:
      return { label: id, problem: "" };
  }
}

function CheckRow({ check }: { check: api.VMNodeCheck }): React.ReactElement {
  const text = checkText(check.id);
  const required = check.level === "required";
  const Icon = check.ok ? CheckIcon : required ? CircleXIcon : TriangleAlertIcon;
  return (
    <li className="flex min-w-0 items-start gap-2 py-1.5">
      <Icon className={cn("mt-0.5 size-4 shrink-0", check.ok ? "text-signal-ok" : required ? "text-signal-danger" : "text-signal-alert")} aria-hidden="true" />
      <div className="flex min-w-0 flex-1 flex-col gap-0.5">
        <div className="flex min-w-0 flex-wrap items-baseline gap-x-2">
          <span className="text-sm">{text.label}</span>
          <span className={cn("text-xs", check.ok ? "text-muted-foreground" : required ? "text-signal-danger" : "text-signal-alert")}>
            {check.ok ? (required ? t("满足") : t("正常")) : required ? t("不满足") : t("提示")}
          </span>
          {check.detail === undefined || check.detail === "" ? null : <code className="text-muted-foreground min-w-0 font-mono text-[11px] break-all">{check.detail}</code>}
        </div>
        {check.ok || text.problem === "" ? null : <p className="text-muted-foreground text-xs leading-5">{text.problem}</p>}
      </div>
    </li>
  );
}

function ChecksCard({ report, gate, busy, onGate }: { report: api.VMNodeReport; gate: string; busy: boolean; onGate: (base: string) => void }): React.ReactElement {
  const checks = report.checks ?? [];
  const required = checks.filter((c) => c.level === "required");
  const warnings = checks.filter((c) => c.level !== "required");
  const addresses = useGateAddresses();
  const [base, setBase] = useState(gate);
  const [seeded, setSeeded] = useState(gate !== "");
  if (!seeded && addresses.options !== null) {
    setSeeded(true);
    setBase(addresses.initial);
  }
  const gateCheck = checks.find((c) => c.id === "gate_reachable");
  const failedRequired = required.filter((c) => !c.ok).length;
  const failedWarnings = warnings.filter((c) => !c.ok).length;
  return (
    <NodeCard
      title={t("节点检查")}
      badge={report.ready ? { label: t("必需项全部满足"), tone: "ok" } : { label: t("{n} 项必需项不满足", { n: failedRequired }), tone: "alert" }}
      className="lg:col-span-2"
    >
      <p className="text-muted-foreground text-xs leading-5">
        {t("必需项不满足就不能建 VM；警告项可以建，但要留意。能建 VM 还要装好 Firecracker 与至少一个完整的 VM 镜像。")}
      </p>
      <div className="grid min-w-0 gap-4 md:grid-cols-2">
        <section className="min-w-0">
          <h3 className="text-muted-foreground text-xs font-medium">{t("必需项")}</h3>
          <ul className="divide-y">
            {required.map((c) => <CheckRow key={c.id} check={c} />)}
            {gateCheck === undefined ? (
              <li className="text-muted-foreground flex items-start gap-2 py-1.5 text-xs">
                <TriangleAlertIcon className="text-muted-foreground mt-0.5 size-4 shrink-0" aria-hidden="true" />
                {t("节点能否访问设备地址：还没检查。建 VM 时会按所选地址再查一次。")}
              </li>
            ) : null}
          </ul>
        </section>
        <section className="min-w-0">
          <h3 className="text-muted-foreground text-xs font-medium">
            {t("警告项")}
            {failedWarnings > 0 ? <span className="text-signal-alert ml-1.5">{t("{n} 项提示", { n: failedWarnings })}</span> : null}
          </h3>
          {warnings.length === 0 ? <p className="text-muted-foreground py-1.5 text-xs">{t("没有警告项")}</p> : <ul className="divide-y">{warnings.map((c) => <CheckRow key={c.id} check={c} />)}</ul>}
        </section>
      </div>
      <div className="flex min-w-0 flex-col gap-2 border-t pt-3">
        <h3 className="text-xs font-medium">{t("检查节点能否访问设备地址")}</h3>
        <GateAddressSelect
          value={base}
          onChange={setBase}
          options={addresses.options}
          error={addresses.error}
          disabled={busy}
          label={t("设备地址")}
          fallbackHint={t("VM 里的 gate 与开发工具经节点访问这个地址；建工作空间时选的也是它。")}
        />
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <Button size="sm" variant="outline" disabled={busy || base === ""} onClick={() => onGate(base)}>
            {busy ? <Loader2Icon className="animate-spin" /> : <RefreshCwIcon />}
            {t("检查")}
          </Button>
          {gate === "" ? null : <span className="text-muted-foreground min-w-0 text-xs break-all">{tx("本页读数已按 <c>{url}</c> 检查", { url: gate, c: (s) => <code className="font-mono">{s}</code> })}</span>}
        </div>
      </div>
    </NodeCard>
  );
}

// ---- 容量与网络 ----

function CapacityCard({ cap }: { cap: api.VMNodeCapacity }): React.ReactElement {
  const ratio = cap.cpus > 0 ? cap.allocated_vcpus / cap.cpus : 0;
  const freePct = cap.disk_total_bytes > 0 ? (cap.disk_free_bytes / cap.disk_total_bytes) * 100 : 0;
  const lowDisk = cap.disk_total_bytes > 0 && freePct < 20;
  const total = Math.max(cap.memory_mib, 1);
  const seg = (mib: number): string => `${Math.max(0, Math.min(100, (mib / total) * 100))}%`;
  return (
    <NodeCard title={t("容量")} badge={cap.available_memory_mib < 0 || lowDisk ? { label: t("需留意"), tone: "warn" } : { label: t("正常"), tone: "ok" }}>
      <Facts>
        <Fact label="CPU">{t("{n} 核", { n: cap.cpus })}</Fact>
        <Fact label={t("已分配 vCPU")}>
          {cap.allocated_vcpus}
          {cap.cpus > 0 && cap.allocated_vcpus > 0 ? (
            ratio > 1 ? <span className="text-signal-alert ml-1.5">{t("超分 ×{ratio}", { ratio: ratio.toFixed(2) })}</span> : <span className="text-muted-foreground ml-1.5">{`×${ratio.toFixed(2)}`}</span>
          ) : null}
        </Fact>
        <Fact label={t("VM 数")}>{cap.vms}</Fact>
        <Fact label={t("数据盘逻辑合计")}>{`${cap.disk_allocated_gib} GiB`}</Fact>
      </Facts>
      <div className="flex min-w-0 flex-col gap-1.5">
        <div className="flex flex-wrap items-baseline gap-x-3 gap-y-0.5 text-xs">
          <span className="font-medium">{t("内存")}</span>
          <span className="text-muted-foreground">{t("总量 {v}", { v: fmtMiB(cap.memory_mib) })}</span>
          <span className="text-muted-foreground">{t("预留 {v}", { v: fmtMiB(cap.reserve_mib) })}</span>
          <span className="text-muted-foreground">{t("已分配 {v}", { v: fmtMiB(cap.allocated_memory_mib) })}</span>
          <span className={cap.available_memory_mib < 0 ? "text-signal-danger" : "text-foreground"}>
            {t("可分配 {v}", { v: cap.available_memory_mib < 0 ? `−${fmtMiB(-cap.available_memory_mib)}` : fmtMiB(cap.available_memory_mib) })}
          </span>
        </div>
        <div className="bg-muted flex h-2 w-full overflow-hidden rounded-full" aria-hidden="true">
          <span className="bg-muted-foreground/40 h-full" style={{ width: seg(cap.reserve_mib) }} />
          <span className="bg-primary h-full" style={{ width: seg(cap.allocated_memory_mib) }} />
        </div>
        <p className="text-muted-foreground text-xs leading-5">{t("内存不超卖：关着的 VM 也占着它的份额，放不下就拒绝建立。CPU 允许超分。")}</p>
      </div>
      <div className="flex min-w-0 flex-col gap-1">
        <div className="flex flex-wrap items-baseline gap-x-3 gap-y-0.5 text-xs">
          <span className="font-medium">{t("数据目录")}</span>
          <code className="text-muted-foreground font-mono">{cap.data_dir}</code>
          <span className={lowDisk ? "text-signal-alert" : "text-muted-foreground"}>
            {t("剩余 {free} / {total}（{pct}）", { free: fmtBytes(cap.disk_free_bytes), total: fmtBytes(cap.disk_total_bytes), pct: `${freePct.toFixed(0)}%` })}
          </span>
        </div>
        {lowDisk ? <Note tone="warn">{t("剩余空间低于 20%：数据盘是稀疏文件，写满之前不占空间，剩余不多时 VM 写盘可能失败。")}</Note> : null}
      </div>
    </NodeCard>
  );
}

function NetworkCard({ report, busy, onSettings }: { report: api.VMNodeReport; busy: boolean; onSettings: () => void }): React.ReactElement {
  const net = report.network;
  const dns = net.dns ?? [];
  return (
    <NodeCard
      title={t("网络")}
      actions={
        <Button size="sm" variant="outline" disabled={busy} onClick={onSettings}>
          <SettingsIcon />
          {t("节点设置")}
        </Button>
      }
    >
      <Facts>
        <Fact label={t("网桥")}><code className="font-mono">{dash(net.bridge)}</code></Fact>
        <Fact label={t("网段")}>
          <code className="font-mono">{dash(net.subnet)}</code>
          {report.settings.subnet === "" ? <span className="text-muted-foreground ml-1.5">{t("自动")}</span> : null}
        </Fact>
        <Fact label={t("网关")}><code className="font-mono">{dash(net.gateway)}</code></Fact>
        <Fact label={t("IPv4 转发")}>{net.ip_forward ? t("已打开") : <span className="text-muted-foreground">{t("关闭")}</span>}</Fact>
        <Fact label="DNS" wide title={dns.join(", ")}>
          <code className="font-mono">{dns.length === 0 ? "—" : dns.join(", ")}</code>
        </Fact>
        <Fact label={t("内存预留")} wide>
          {report.settings.memory_reserve_mib === 0 ? t("缺省（max(2 GiB, 10%)），当前 {v}", { v: fmtMiB(report.capacity.reserve_mib) }) : fmtMiB(report.settings.memory_reserve_mib)}
        </Fact>
      </Facts>
      <p className="text-muted-foreground text-xs leading-5">
        {t("VM 只在节点私网里：VM 之间二层隔离，访问不到节点本机；出站经 NAT 放行。设备经节点 SSH 中转连到 VM。")}
      </p>
    </NodeCard>
  );
}

function SettingsDialog({ nodeId, settings, vmCount, onClose, onDone }: {
  nodeId: number;
  settings: api.VMNodeSettings;
  vmCount: number;
  onClose: () => void;
  onDone: () => void;
}): React.ReactElement {
  const [subnet, setSubnet] = useState(settings.subnet);
  const [reserve, setReserve] = useState(String(settings.memory_reserve_mib));
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  function submit(event: React.FormEvent): void {
    event.preventDefault();
    const mib = Number(reserve.trim() === "" ? "0" : reserve);
    if (!Number.isInteger(mib) || mib < 0) {
      setError(t("内存预留须是不小于 0 的整数（MiB）"));
      return;
    }
    setBusy(true);
    setError(null);
    api.putVMNodeSettings(nodeId, { subnet: subnet.trim(), memory_reserve_mib: mib }).then(
      () => {
        toast(t("节点设置已保存"));
        onDone();
        onClose();
      },
      (err: unknown) => {
        setBusy(false);
        setError(api.errorMessage(err));
      },
    );
  }

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !busy) onClose(); }}>
      <DialogContent>
        <form className="flex flex-col gap-4" onSubmit={submit}>
          <DialogHeader>
            <DialogTitle>{t("节点设置")}</DialogTitle>
          </DialogHeader>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="vm-node-subnet">{t("VM 私网网段")}</Label>
            <Input id="vm-node-subnet" value={subnet} disabled={busy} autoComplete="off" spellCheck={false} placeholder={t("留空即自动")} className="font-mono" onChange={(e) => setSubnet(e.target.value)} />
            <p className="text-muted-foreground text-xs">
              {t("IPv4 CIDR，前缀 16–28，例如 172.30.0.0/24；留空时 vmd 从一组候选私网段里挑一段与节点现有路由不冲突的。")}
            </p>
            {vmCount > 0 ? <p className="text-signal-alert text-xs">{t("节点上还有 {n} 台 VM：改网段要求节点上没有 VM。", { n: vmCount })}</p> : null}
          </div>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="vm-node-reserve">{t("给节点自己留的内存（MiB）")}</Label>
            <Input id="vm-node-reserve" value={reserve} disabled={busy} inputMode="numeric" onChange={(e) => setReserve(e.target.value)} />
            <p className="text-muted-foreground text-xs">{t("0 = 缺省 max(2 GiB, 10%)。建 VM 前核对「已分配 + 预留 ≤ 节点内存」，内存不超卖。")}</p>
          </div>
          <ErrorLine error={error} />
          <DialogFooter>
            <Button type="button" variant="outline" disabled={busy} onClick={onClose}>
              {t("取消")}
            </Button>
            <Button type="submit" disabled={busy}>
              {busy ? <Loader2Icon className="animate-spin" /> : null}
              {busy ? t("保存中…") : t("保存设置")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

// ---- HTTP 入口 ----

function IngressCard({ ingress, vms, busy, onSettings }: { ingress: api.VMNodeIngress; vms: api.VMNodeVM[]; busy: boolean; onSettings: () => void }): React.ReactElement {
  const routes = ingress.routes ?? [];
  const proxies = ingress.settings.trusted_proxies ?? [];
  const problem = ingressProblem(ingress);
  const byVM = new Map(vms.map((v) => [v.id, v]));
  return (
    <NodeCard
      title={t("HTTP 入口")}
      className="lg:col-span-2"
      badge={ingressBadge(ingress)}
      actions={
        <Button size="sm" variant="outline" disabled={busy} onClick={onSettings}>
          <SettingsIcon />
          {t("入口设置")}
        </Button>
      }
    >
      <Facts>
        <Fact label={t("监听地址")}>
          <code className="font-mono">{ingress.listen}</code>
          {ingress.settings.listen === "" ? <span className="text-muted-foreground ml-1.5">{t("缺省")}</span> : null}
        </Fact>
        <Fact label={t("已发布的域名")}>{t("{n} 个", { n: routes.length })}</Fact>
        <Fact label={t("前置代理")} wide title={proxies.join(", ")}>
          {proxies.length === 0 ? <span className="text-muted-foreground">{t("不限来源")}</span> : <code className="font-mono">{proxies.join(", ")}</code>}
        </Fact>
      </Facts>
      {problem === null ? null : <Note tone="alert">{problem}</Note>}
      {problem === null && routes.length === 0 && ingress.port_busy ? (
        <Note tone="warn">{t("节点上 {listen} 已被别的程序占用：发布域名之前请让出这个端口，或改监听地址。", { listen: ingress.listen })}</Note>
      ) : null}
      <p className="text-muted-foreground text-xs leading-5">
        {t("节点按 Host 把这个端口上的明文 HTTP 转给本节点 VM 里的端口；域名在工作空间卡片的「⋯ → HTTP 入口…」里发布，整台设备内不重名。没有发布任何域名时入口停着、不占端口。HTTPS 与证书由节点前面的代理负责，代理须保留原始 Host。")}
      </p>
      {routes.length === 0 ? null : (
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>{t("域名")}</TableHead>
              <TableHead>{t("工作空间")}</TableHead>
              <TableHead>VM</TableHead>
              <TableHead>{t("VM 里的端口")}</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {routes.map((r) => {
              const vm = byVM.get(r.vm);
              return (
                <TableRow key={r.host}>
                  <TableCell className="font-mono text-xs">{r.host}</TableCell>
                  <TableCell className="text-xs">
                    {vm?.workspace_name === undefined || vm.workspace_name === "" ? (
                      <span className="text-muted-foreground">—</span>
                    ) : (
                      <Button size="xs" variant="link" className="h-auto px-0" onClick={() => navigate("/workspace", { search: `?id=${vm.workspace_id ?? ""}` })}>
                        {vm.workspace_name}
                      </Button>
                    )}
                  </TableCell>
                  <TableCell className="font-mono text-xs">{r.vm}</TableCell>
                  <TableCell className="font-mono text-xs">{vm === undefined || vm.ip === "" ? String(r.port) : `${vm.ip}:${r.port}`}</TableCell>
                </TableRow>
              );
            })}
          </TableBody>
        </Table>
      )}
    </NodeCard>
  );
}

function IngressDialog({ nodeId, settings, onClose, onDone }: {
  nodeId: number;
  settings: api.VMNodeIngressSettings;
  onClose: () => void;
  onDone: () => void;
}): React.ReactElement {
  const [listen, setListen] = useState(settings.listen);
  const [proxies, setProxies] = useState((settings.trusted_proxies ?? []).join("\n"));
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  function submit(event: React.FormEvent): void {
    event.preventDefault();
    const list = proxies.split(/[\s,\uFF0C]+/).map((v) => v.trim()).filter((v) => v !== "");
    setBusy(true);
    setError(null);
    api.putVMNodeIngress(nodeId, { listen: listen.trim(), trusted_proxies: list }).then(
      (page) => {
        const problem = page.report?.ingress === undefined ? null : ingressProblem(page.report.ingress);
        if (problem === null) toast(t("入口设置已保存"));
        else toast.warning(t("入口设置已保存，但 HTTP 入口没起来"), { description: problem });
        onDone();
        onClose();
      },
      (err: unknown) => {
        setBusy(false);
        setError(api.errorMessage(err));
      },
    );
  }

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !busy) onClose(); }}>
      <DialogContent>
        <form className="flex flex-col gap-4" onSubmit={submit}>
          <DialogHeader>
            <DialogTitle>{t("HTTP 入口设置")}</DialogTitle>
          </DialogHeader>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="vm-node-ingress-listen">{t("监听地址")}</Label>
            <Input id="vm-node-ingress-listen" value={listen} disabled={busy} autoComplete="off" spellCheck={false} placeholder=":80" className="font-mono" onChange={(e) => setListen(e.target.value)} />
            <p className="text-muted-foreground text-xs">{t("形如 :80（节点的全部地址）或 10.0.0.5:80；留空即 :80。节点上已有程序占着 80 时可改用别的端口，让前置代理转到那里。")}</p>
          </div>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="vm-node-ingress-proxies">{t("前置代理")}</Label>
            <Textarea id="vm-node-ingress-proxies" value={proxies} disabled={busy} rows={3} spellCheck={false} placeholder={"10.0.0.5\n10.0.1.0/24"} className="font-mono" onChange={(e) => setProxies(e.target.value)} />
            <p className="text-muted-foreground text-xs">
              {t("前置代理（如 nginx）的 IP 或网段，每行一个。填了以后入口只接受来自它们的请求（其余答 403），并原样交给 VM 它们带来的 X-Forwarded-For / X-Forwarded-Proto / X-Real-IP，VM 里的应用据此知道外面是 HTTPS、拿到客户端地址。留空则不限来源，这些头一律丢掉、由入口重设。")}
            </p>
          </div>
          <ErrorLine error={error} />
          <DialogFooter>
            <Button type="button" variant="outline" disabled={busy} onClick={onClose}>
              {t("取消")}
            </Button>
            <Button type="submit" disabled={busy}>
              {busy ? <Loader2Icon className="animate-spin" /> : null}
              {busy ? t("保存中…") : t("保存设置")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

// ---- 节点组件：安装、上传、清单 ----

function viaText(via: api.NodeTransferVia): string {
  switch (via) {
    case "node":
      return t("节点直连官方地址下载");
    case "device":
      return t("节点直连不了官方地址，经设备中转");
    case "upload":
      return t("离线上传");
    default:
      return via;
  }
}

/** 按清单安装一个版本：Firecracker 或 VM 镜像。 */
function InstallDialog({
  title,
  versions,
  latest,
  note,
  install,
  onClose,
  onDone,
}: {
  title: string;
  versions: string[];
  latest: string | undefined;
  note: string;
  install: (version: string) => Promise<string>;
  onClose: () => void;
  onDone: () => void;
}): React.ReactElement {
  const [version, setVersion] = useState(latest ?? versions[0] ?? "");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  function submit(event: React.FormEvent): void {
    event.preventDefault();
    setBusy(true);
    setError(null);
    install(version === latest ? "" : version).then(
      (message) => {
        toast(message);
        onDone();
        onClose();
      },
      (err: unknown) => {
        setBusy(false);
        setError(api.errorMessage(err));
      },
    );
  }

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !busy) onClose(); }}>
      <DialogContent>
        <form className="flex flex-col gap-4" onSubmit={submit}>
          <DialogHeader>
            <DialogTitle>{title}</DialogTitle>
          </DialogHeader>
          <div className="flex flex-col gap-1.5">
            <Label>{t("版本")}</Label>
            <Select value={version} disabled={busy || versions.length === 0} onValueChange={setVersion}>
              <SelectTrigger className="w-full font-mono">
                <SelectValue placeholder={t("未选择")} />
              </SelectTrigger>
              <SelectContent>
                {versions.map((v) => (
                  <SelectItem key={v} value={v}>
                    <span className="font-mono">{v}</span>
                    {v === latest ? <span className="text-muted-foreground ml-2 text-xs">{t("最新")}</span> : null}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            {versions.length === 0 ? <p className="text-signal-alert text-xs">{t("还没有签名清单：先在「节点组件清单」里在线检查，或离线导入清单与签名。")}</p> : null}
          </div>
          <p className="text-muted-foreground text-xs leading-5">{note}</p>
          {busy ? (
            <p className="text-muted-foreground flex items-center gap-2 text-xs">
              <Loader2Icon className="size-3.5 animate-spin" />
              {t("正在安装：下载与核对可能要几分钟，关掉页面也会在设备上做完。")}
            </p>
          ) : null}
          <ErrorLine error={error} />
          <DialogFooter>
            <Button type="button" variant="outline" disabled={busy} onClick={onClose}>
              {t("取消")}
            </Button>
            <Button type="submit" disabled={busy || version === ""}>
              {busy ? <Loader2Icon className="animate-spin" /> : null}
              {busy ? t("安装中…") : t("安装")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

/** 离线上传：Firecracker 官方整包，或 VM 镜像的一部分（kernel / rootfs 的 gzip）。 */
function UploadDialog({
  kind,
  versions,
  latest,
  images,
  upload,
  onClose,
  onDone,
}: {
  kind: "firecracker" | "image";
  versions: string[];
  latest: string | undefined;
  /** 镜像：节点上已有的版本（只到了一部分的标出已到齐的部分）。 */
  images?: api.VMImage[];
  upload: (version: string, part: "kernel" | "rootfs", file: File) => Promise<string>;
  onClose: () => void;
  onDone: () => void;
}): React.ReactElement {
  const [version, setVersion] = useState(latest ?? versions[0] ?? "");
  const existing = images?.find((im) => im.version === version);
  const present = existing === undefined ? [] : existing.complete ? ["kernel", "rootfs"] : (existing.parts ?? []);
  const [part, setPart] = useState<"kernel" | "rootfs">("kernel");
  const [file, setFile] = useState<File | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  function submit(event: React.FormEvent): void {
    event.preventDefault();
    if (file === null) {
      setError(t("请选择要上传的文件"));
      return;
    }
    setBusy(true);
    setError(null);
    upload(version, part, file).then(
      (message) => {
        toast(message);
        onDone();
        onClose();
      },
      (err: unknown) => {
        setBusy(false);
        setError(api.errorMessage(err));
      },
    );
  }

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !busy) onClose(); }}>
      <DialogContent>
        <form className="flex flex-col gap-4" onSubmit={submit}>
          <DialogHeader>
            <DialogTitle>{kind === "firecracker" ? t("离线上传 Firecracker") : t("离线上传 VM 镜像")}</DialogTitle>
          </DialogHeader>
          <p className="text-muted-foreground text-xs leading-5">
            {kind === "firecracker"
              ? t("节点与设备都连不上外网时用：先在「节点组件清单」里离线导入 Firecracker 的清单与签名，再上传清单里那个版本的官方整包 firecracker-v<版本>-x86_64.tgz。设备边收边转给节点，不落盘；节点核对摘要、ELF 架构与自述版本后装进空闲槽位。")
              : t("节点与设备都连不上外网时用：先离线导入 VM 镜像的清单与签名，再把清单里那个版本的内核与 rootfs 两份 gzip 各上传一次。设备边收边转给节点，不落盘；两部分都到齐并核对通过才算装好。")}
          </p>
          <div className="flex flex-col gap-1.5">
            <Label>{t("版本")}</Label>
            <Select value={version} disabled={busy || versions.length === 0} onValueChange={setVersion}>
              <SelectTrigger className="w-full font-mono">
                <SelectValue placeholder={t("未选择")} />
              </SelectTrigger>
              <SelectContent>
                {versions.map((v) => (
                  <SelectItem key={v} value={v}>
                    <span className="font-mono">{v}</span>
                    {v === latest ? <span className="text-muted-foreground ml-2 text-xs">{t("最新")}</span> : null}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            {versions.length === 0 ? <p className="text-signal-alert text-xs">{t("还没有签名清单：先离线导入清单与签名。")}</p> : null}
          </div>
          {kind === "image" ? (
            <div className="flex flex-col gap-1.5">
              <Label>{t("上传哪一部分")}</Label>
              <RadioGroup value={part} disabled={busy} className="flex flex-wrap gap-4" onValueChange={(v) => setPart(v === "rootfs" ? "rootfs" : "kernel")}>
                {(["kernel", "rootfs"] as const).map((p) => (
                  <label key={p} className="flex items-center gap-2 text-sm">
                    <RadioGroupItem value={p} />
                    <span className="font-mono">{p}</span>
                    {present.includes(p) ? <Badge variant="outline" className="text-signal-ok">{t("已到齐")}</Badge> : null}
                  </label>
                ))}
              </RadioGroup>
              {existing !== undefined && !existing.complete ? (
                <p className="text-muted-foreground text-xs">
                  {t("这个版本只到了一部分：已到齐 {parts}，再上传另一部分即可。", { parts: present.length === 0 ? "—" : present.join(" / ") })}
                </p>
              ) : existing?.complete === true ? (
                <p className="text-muted-foreground text-xs">{t("这个版本已经完整安装在节点上。")}</p>
              ) : null}
            </div>
          ) : null}
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="vm-node-upload-file">{t("文件")}</Label>
            <Input id="vm-node-upload-file" type="file" disabled={busy} onChange={(e) => setFile(e.target.files?.[0] ?? null)} />
            {file === null ? null : <p className="text-muted-foreground text-xs">{`${file.name} · ${fmtBytes(file.size)}`}</p>}
          </div>
          {busy ? (
            <p className="text-muted-foreground flex items-center gap-2 text-xs">
              <Loader2Icon className="size-3.5 animate-spin" />
              {t("正在上传并转给节点：GB 级文件要几分钟，请不要关闭页面。")}
            </p>
          ) : null}
          <ErrorLine error={error} />
          <DialogFooter>
            <Button type="button" variant="outline" disabled={busy} onClick={onClose}>
              {t("取消")}
            </Button>
            <Button type="submit" disabled={busy || version === "" || file === null}>
              {busy ? <Loader2Icon className="animate-spin" /> : <UploadIcon />}
              {busy ? t("正在上传…") : t("上传")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

/** 离线导入节点组件的清单与签名。 */
function ImportManifestDialog({ nodeId, onClose, onDone }: { nodeId: number; onClose: () => void; onDone: () => void }): React.ReactElement {
  const [component, setComponent] = useState<api.NodeComponentName>("firecracker");
  const filename = component === "vm-image" ? "stable-v2.json" : "stable.json";
  const [manifest, setManifest] = useState<File | null>(null);
  const [signature, setSignature] = useState<File | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  function submit(event: React.FormEvent): void {
    event.preventDefault();
    if (manifest === null || signature === null) {
      setError(t("请选择清单与签名两个文件"));
      return;
    }
    setBusy(true);
    setError(null);
    Promise.all([manifest.text(), signature.text()])
      .then(([m, sig]) => api.importVMNodeManifest(nodeId, { component, manifest: m, signature: sig }))
      .then(
        () => {
          toast(component === "firecracker" ? t("Firecracker 清单已导入") : t("VM 镜像清单已导入"));
          onDone();
          onClose();
        },
        (err: unknown) => {
          setBusy(false);
          setError(api.errorMessage(err));
        },
      );
  }

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !busy) onClose(); }}>
      <DialogContent>
        <form className="flex flex-col gap-4" onSubmit={submit}>
          <DialogHeader>
            <DialogTitle>{t("离线导入节点组件清单")}</DialogTitle>
          </DialogHeader>
          <p className="text-muted-foreground text-xs leading-5">
            {t("从官网下载中心取所选组件的清单和签名，带进内网。设备会校验签名和清单修订号。")}
          </p>
          <div className="flex flex-col gap-1.5">
            <Label>{t("组件")}</Label>
            <RadioGroup value={component} disabled={busy} className="flex flex-wrap gap-4" onValueChange={(v) => setComponent(v === "vm-image" ? "vm-image" : "firecracker")}>
              <label className="flex items-center gap-2 text-sm">
                <RadioGroupItem value="firecracker" />
                Firecracker
              </label>
              <label className="flex items-center gap-2 text-sm">
                <RadioGroupItem value="vm-image" />
                {t("VM 镜像")}
              </label>
            </RadioGroup>
          </div>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="vm-node-manifest">{t("清单")} <code className="text-muted-foreground font-mono text-xs">{filename}</code></Label>
            <Input id="vm-node-manifest" type="file" accept=".json,application/json" disabled={busy} onChange={(e) => setManifest(e.target.files?.[0] ?? null)} />
          </div>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="vm-node-signature">{t("签名")} <code className="text-muted-foreground font-mono text-xs">{filename}.sig</code></Label>
            <Input id="vm-node-signature" type="file" accept=".sig" disabled={busy} onChange={(e) => setSignature(e.target.files?.[0] ?? null)} />
          </div>
          <ErrorLine error={error} />
          <DialogFooter>
            <Button type="button" variant="outline" disabled={busy} onClick={onClose}>
              {t("取消")}
            </Button>
            <Button type="submit" disabled={busy || manifest === null || signature === null}>
              {busy ? <Loader2Icon className="animate-spin" /> : null}
              {t("导入")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

function componentVersions(c: api.NodeComponent): string[] {
  return c.versions ?? [];
}

function FirecrackerCard({ fc, component, vms, busy, onInstall, onUpload }: {
  fc: api.FirecrackerState;
  component: api.NodeComponent;
  vms: api.VMNodeVM[];
  busy: boolean;
  onInstall: () => void;
  onUpload: () => void;
}): React.ReactElement {
  const slots = fc.slots ?? [];
  const latest = component.latest;
  const upToDate = fc.current !== "" && latest !== undefined && latest === fc.current;
  const stale = vms.filter((v) => v.stale_firecracker);
  const badge: { label: string; tone: Tone } = fc.current === "" ? { label: t("未安装"), tone: "alert" } : latest !== undefined && latest !== fc.current ? { label: t("有新版本"), tone: "warn" } : { label: t("已安装"), tone: "ok" };
  return (
    <NodeCard
      title="Firecracker"
      badge={badge}
      actions={
        <>
          <Button size="sm" variant={fc.current === "" || !upToDate ? "default" : "outline"} disabled={busy} onClick={onInstall}>
            {fc.current === "" ? t("安装…") : t("升级 / 换版本…")}
          </Button>
          <Button size="sm" variant="outline" disabled={busy} onClick={onUpload}>
            <UploadIcon />
            {t("离线上传")}
          </Button>
        </>
      }
    >
      <Facts>
        <Fact label={t("当前版本")}><code className="font-mono">{fc.current === "" ? "—" : fc.current}</code></Fact>
        <Fact label={t("清单最新")}><code className="font-mono">{dash(latest)}</code></Fact>
        {slots.map((s) => (
          <Fact key={s.name} label={t("槽位 {name}", { name: s.name })}>
            <code className="font-mono">{dash(s.version)}</code>
            {s.current ? <span className="text-signal-ok ml-1.5">{t("当前")}</span> : null}
          </Fact>
        ))}
      </Facts>
      <p className="text-muted-foreground text-xs leading-5">
        {t("只接受官方整包（Firecracker 与 jailer）：新版本装进空闲槽位后原子切换，运行中的 VM 不受影响，下次启动才用新版本。")}
      </p>
      {stale.length === 0 ? null : (
        <Note tone="warn">
          {t("这些 VM 还在旧版本上，下次启动才换：{list}", { list: stale.map((v) => `${v.workspace_name ?? v.hostname}（${v.firecracker_version}）`).join("、") })}
        </Note>
      )}
    </NodeCard>
  );
}

function ImagesCard({ images, component, busy, onInstall, onUpload, onDelete }: {
  images: api.VMImage[];
  component: api.NodeComponent;
  busy: string | null;
  onInstall: () => void;
  onUpload: () => void;
  onDelete: (im: api.VMImage) => void;
}): React.ReactElement {
  const complete = images.filter((im) => im.complete);
  const latest = component.latest;
  const hasLatest = latest !== undefined && complete.some((im) => im.version === latest);
  const badge: { label: string; tone: Tone } = complete.length === 0 ? { label: t("没有可用镜像"), tone: "alert" } : latest !== undefined && !hasLatest ? { label: t("有新版本"), tone: "warn" } : { label: t("可用"), tone: "ok" };
  return (
    <NodeCard
      title={t("VM 镜像")}
      badge={badge}
      className="lg:col-span-2"
      actions={
        <>
          <Button size="sm" variant={complete.length === 0 || !hasLatest ? "default" : "outline"} disabled={busy !== null} onClick={onInstall}>
            {t("安装…")}
          </Button>
          <Button size="sm" variant="outline" disabled={busy !== null} onClick={onUpload}>
            <UploadIcon />
            {t("离线上传")}
          </Button>
        </>
      }
    >
      <p className="text-muted-foreground text-xs leading-5">
        {t("guest 内核与 rootfs：新建 VM 用最新的完整镜像，已有 VM 在「重建系统盘」时切到最新。节点保留最近两个版本。清单最新：{v}", { v: dash(latest) })}
      </p>
      {images.length === 0 ? (
        <p className="text-muted-foreground rounded-md border border-dashed px-3 py-4 text-center text-xs">{t("节点上还没有 VM 镜像。")}</p>
      ) : (
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>{t("版本")}</TableHead>
              <TableHead>{t("状态")}</TableHead>
              <TableHead>{t("内核")}</TableHead>
              <TableHead>rootfs</TableHead>
              <TableHead>{t("安装于")}</TableHead>
              <TableHead className="w-0" />
            </TableRow>
          </TableHeader>
          <TableBody>
            {images.map((im) => (
              <TableRow key={im.version}>
                <TableCell className="font-mono text-xs">
                  {im.version}
                  {im.version === latest ? <span className="text-muted-foreground ml-1.5 font-sans">{t("最新")}</span> : null}
                </TableCell>
                <TableCell>
                  {im.complete ? (
                    <DotBadge tone="ok">{t("完整")}</DotBadge>
                  ) : (
                    <DotBadge tone="warn">{t("只到了 {parts}", { parts: (im.parts ?? []).length === 0 ? "—" : (im.parts ?? []).join(" / ") })}</DotBadge>
                  )}
                </TableCell>
                <TableCell className="text-xs tabular-nums">{im.kernel_bytes > 0 ? fmtBytes(im.kernel_bytes) : "—"}</TableCell>
                <TableCell className="text-xs tabular-nums">{im.rootfs_bytes > 0 ? fmtBytes(im.rootfs_bytes) : "—"}</TableCell>
                <TableCell className="text-xs whitespace-nowrap">{im.installed_at === undefined || im.installed_at === "" ? "—" : fmtTime(im.installed_at)}</TableCell>
                <TableCell>
                  <Button size="xs" variant="ghost" className="text-destructive hover:text-destructive" disabled={busy !== null} onClick={() => onDelete(im)}>
                    {busy === `image-delete-${im.version}` ? <Loader2Icon className="animate-spin" /> : null}
                    {t("删除")}
                  </Button>
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      )}
    </NodeCard>
  );
}

function sourceText(source: string | undefined): string {
  return source === "online" ? t("官网") : source === "offline" ? t("离线导入") : dash(source);
}

function ComponentsCard({ components, errors, busy, onCheck, onImport }: {
  components: api.NodeComponents;
  errors: { firecracker?: string | undefined; vm_image?: string | undefined } | null;
  busy: string | null;
  onCheck: () => void;
  onImport: () => void;
}): React.ReactElement {
  const rows: { key: "firecracker" | "vm_image"; name: string; c: api.NodeComponent; error: string | undefined }[] = [
    { key: "firecracker", name: "Firecracker", c: components.firecracker, error: errors?.firecracker },
    { key: "vm_image", name: t("VM 镜像"), c: components.vm_image, error: errors?.vm_image },
  ];
  return (
    <NodeCard
      title={t("节点组件清单")}
      className="lg:col-span-2"
      actions={
        <>
          <Button size="sm" variant="outline" disabled={busy !== null} onClick={onCheck}>
            {busy === "components-check" ? <Loader2Icon className="animate-spin" /> : <RefreshCwIcon />}
            {t("在线检查")}
          </Button>
          <Button size="sm" variant="outline" disabled={busy !== null} onClick={onImport}>
            <UploadIcon />
            {t("离线导入")}
          </Button>
        </>
      }
    >
      <p className="text-muted-foreground text-xs leading-5">
        {t("Firecracker 与 VM 镜像按官网的签名清单安装：设备验签名、防回退，只认清单里的精确制品与摘要。连不上官网时离线导入清单与签名，再离线上传制品。")}
      </p>
      <div className="grid min-w-0 gap-3 md:grid-cols-2">
        {rows.map((r) => (
          <div key={r.key} className="flex min-w-0 flex-col gap-2 rounded-md border px-3 py-2.5">
            <div className="flex items-center gap-2">
              <span className="text-sm font-medium">{r.name}</span>
              {r.c.revision === 0 ? <DotBadge tone="alert">{t("还没有清单")}</DotBadge> : <DotBadge tone="ok">{`revision ${r.c.revision}`}</DotBadge>}
            </div>
            <dl className="grid grid-cols-2 gap-x-4 gap-y-2">
              <Fact label={t("来路")}>{r.c.revision === 0 ? "—" : sourceText(r.c.source)}</Fact>
              <Fact label={t("接受于")}>{r.c.accepted_at === undefined || r.c.accepted_at === "" ? "—" : fmtTime(r.c.accepted_at)}</Fact>
              <Fact label={t("最新版本")}><code className="font-mono">{dash(r.c.latest)}</code></Fact>
              <Fact label={t("可装版本")} title={componentVersions(r.c).join(", ")}>{componentVersions(r.c).length}</Fact>
            </dl>
            {r.error === undefined || r.error === "" ? null : <Note tone="alert">{r.error}</Note>}
          </div>
        ))}
      </div>
    </NodeCard>
  );
}

// ---- VM 列表 ----

function VMsCard({ vms }: { vms: api.VMNodeVM[] }): React.ReactElement {
  return (
    <NodeCard title={t("VM")} className="lg:col-span-2" actions={<span className="text-muted-foreground text-xs">{t("共 {n} 台", { n: vms.length })}</span>}>
      <p className="text-muted-foreground text-xs leading-5">
        {t("每台 VM 属于一个工作空间，随工作空间建立与删除；启停、重建系统盘与改规格在工作空间管理页。设备上没有记录的标「孤立」，需要在节点上手工清理。")}
      </p>
      {vms.length === 0 ? (
        <p className="text-muted-foreground rounded-md border border-dashed px-3 py-4 text-center text-xs">{t("节点上还没有 VM。")}</p>
      ) : (
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>ID</TableHead>
              <TableHead>{t("主机名")}</TableHead>
              <TableHead>{t("工作空间")}</TableHead>
              <TableHead>{t("状态")}</TableHead>
              <TableHead>{t("规格")}</TableHead>
              <TableHead>IP</TableHead>
              <TableHead>{t("镜像")}</TableHead>
              <TableHead>Firecracker</TableHead>
              <TableHead>{t("自动启动")}</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {vms.map((vm) => {
              const state = vmStateBadge(vm.state);
              return (
                <TableRow key={vm.id}>
                  <TableCell className="font-mono text-xs">{vm.id}</TableCell>
                  <TableCell className="text-xs">{dash(vm.hostname)}</TableCell>
                  <TableCell className="text-xs">
                    {vm.orphan ? (
                      <DotBadge tone="warn">{t("孤立")}</DotBadge>
                    ) : vm.workspace_id === undefined || vm.workspace_id === "" ? (
                      "—"
                    ) : vm.workspace_name === undefined || vm.workspace_name === "" ? (
                      <span className="text-muted-foreground">{t("建立中")}</span>
                    ) : (
                      <Button size="xs" variant="link" className="h-auto px-0" onClick={() => navigate("/workspace", { search: `?id=${vm.workspace_id ?? ""}` })}>
                        {vm.workspace_name}
                      </Button>
                    )}
                  </TableCell>
                  <TableCell>
                    <DotBadge tone={state.tone} className={vm.last_error === undefined || vm.last_error === "" ? "" : "cursor-help"}>
                      <span title={vm.last_error}>{state.label}</span>
                    </DotBadge>
                  </TableCell>
                  <TableCell className="text-xs whitespace-nowrap">{`${vm.vcpus} vCPU · ${fmtMiB(vm.memory_mib)} · ${vm.disk_gib} GiB`}</TableCell>
                  <TableCell className="font-mono text-xs">{dash(vm.ip)}</TableCell>
                  <TableCell className="font-mono text-xs">{dash(vm.image_version)}</TableCell>
                  <TableCell className="font-mono text-xs whitespace-nowrap">
                    {dash(vm.firecracker_version)}
                    {vm.stale_firecracker ? <span className="text-signal-alert ml-1.5 font-sans">{t("旧版本")}</span> : null}
                  </TableCell>
                  <TableCell className="text-xs">{vm.autostart ? t("是") : t("否")}</TableCell>
                </TableRow>
              );
            })}
          </TableBody>
        </Table>
      )}
    </NodeCard>
  );
}

// ---- 页面 ----

type DialogState =
  | { kind: "settings" }
  | { kind: "ingress" }
  | { kind: "fc-install" }
  | { kind: "fc-upload" }
  | { kind: "image-install" }
  | { kind: "image-upload" }
  | { kind: "import" };

function headerStats(page: api.VMNodePage): HeaderStat[] {
  const running = page.vms.filter((v) => v.state === "running").length;
  const failed = page.vms.filter((v) => v.state === "failed").length;
  return [
    { key: "vms", label: "VM", value: page.vms.length },
    { key: "running", label: t("运行中"), value: running, tone: "ok" },
    { key: "failed", label: t("失败"), value: failed, tone: "alert" },
  ];
}

export function VMNodePage(): React.ReactElement {
  const search = useLocationSearch();
  const id = Number(search.get("host"));
  // 可达性检查用的设备地址：选定后带进每次重读（本页生命期内）。
  const [gate, setGate] = useState("");
  const res = useResource(() => api.getVMNode(id, gate), [id, gate]);
  const [busy, setBusy] = useState<string | null>(null);
  const [dialog, setDialog] = useState<DialogState | null>(null);
  const [componentErrors, setComponentErrors] = useState<{ firecracker?: string | undefined; vm_image?: string | undefined } | null>(null);
  const [daemonAction, setDaemonAction] = useState<DevdMode | null>(null);
  const confirm = useConfirm();

  const run: Run = (name, fn) => {
    setBusy(name);
    fn().then(
      () => {
        setBusy(null);
        res.reload();
      },
      (err: unknown) => {
        setBusy(null);
        toast.error(api.errorMessage(err));
        res.reload();
      },
    );
  };

  const page = res.data;
  const node = page?.node;
  const nodeName = node === undefined ? "" : node.name === "" ? node.address : node.name;
  const back = (
    <Button size="icon-sm" variant="outline" title={t("返回主机管理")} aria-label={t("返回主机管理")} onClick={() => navigate("/agent-hosts")}>
      <ArrowLeftIcon />
    </Button>
  );

  return (
    <PageContainer wide compact>
      <PageHeader
        leading={back}
        title={nodeName === "" ? t("Firecracker 节点") : t("Firecracker 节点 · {name}", { name: nodeName })}
        note={node === undefined ? undefined : `${node.username}@${node.address}:${node.port}${node.system === undefined ? "" : ` · ${node.system}`}`}
        stats={page === null ? undefined : headerStats(page)}
        refreshing={res.loading}
        onRefresh={res.reload}
      />
      <ResourceGate resource={res}>
        {(data) => {
          const h = data.node;
          const report = data.report;
          const daemon = devdBadge(h.devd, data.daemon_version);
          const images = report?.images ?? [];
          const fcVersions = componentVersions(data.components.firecracker);
          const imageVersions = componentVersions(data.components.vm_image);
          const vmCount = data.vms.length;
          return (
            <div className="grid min-w-0 gap-3 lg:grid-cols-2">
              <NodeCard
                title="vmd"
                badge={daemon}
                actions={
                  <>
                    <Button size="sm" variant={h.devd === undefined || daemon.tone !== "ok" ? "default" : "outline"}
                      disabled={busy !== null || data.daemon_version === undefined || data.daemon_version === "" || h.status !== "ready"}
                      onClick={() => setDaemonAction("install")}>
                      {h.devd === undefined ? t("安装 vmd") : t("重新安装 vmd")}
                    </Button>
                    {h.devd === undefined ? null : (
                      <>
                        <Button size="sm" variant="outline" disabled={busy !== null}
                          onClick={() => run("devd-check", () => api.checkDevd(h.id).then((r) => {
                            toast(r.host.devd?.status === "ready" ? t("{name} 连接正常", { name: "vmd" }) : t("{name} 检查未通过", { name: "vmd" }));
                            return r;
                          }))}>
                          {busy === "devd-check" ? <Loader2Icon className="animate-spin" /> : null}
                          {t("检查")}
                        </Button>
                        <Button size="sm" variant="outline" disabled={busy !== null || vmCount > 0}
                          title={vmCount > 0 ? t("节点上还有 VM：先删除对应的工作空间，才能卸载 vmd。") : undefined}
                          onClick={() => setDaemonAction("uninstall")}>
                          {t("卸载 vmd")}
                        </Button>
                      </>
                    )}
                  </>
                }
              >
                <Facts>
                  <Fact label={t("版本")}><code className="font-mono">{dash(h.devd?.version)}</code></Fact>
                  <Fact label={t("固件内嵌")}><code className="font-mono">{dash(data.daemon_version)}</code></Fact>
                  <Fact label={t("免密 sudo")}>{h.sudo_nopasswd || h.username === "root" ? t("已配置") : <span className="text-signal-alert">{t("未配置")}</span>}</Fact>
                  <Fact label={t("最近检查")}>{h.devd?.last_checked_at === undefined || h.devd.last_checked_at === "" ? "—" : fmtTime(h.devd.last_checked_at)}</Fact>
                </Facts>
                {h.devd === undefined ? <Note tone="muted">{t("先安装 vmd：节点检查、容量、Firecracker、VM 镜像与 VM 都经它读写。")}</Note> : null}
                {!h.sudo_nopasswd && h.username !== "root" ? <Note tone="warn">{t("Firecracker 节点必须免密 sudo：vmd 以 root 安装与运行。请在主机管理里用「重新纳管」配置免密 sudo。")}</Note> : null}
                {staleDaemon(h.devd, data.daemon_version) ? <Note tone="warn">{t("本固件内嵌 {version}，请重新安装 {name}", { version: data.daemon_version ?? "", name: "vmd" })}</Note> : null}
                {data.report_error === undefined ? null : <Note tone="alert">{data.report_error.message}</Note>}
              </NodeCard>

              <NodeCard title={t("节点信息")}>
                {report === undefined ? (
                  <p className="text-muted-foreground text-xs">{t("读不到 vmd，暂无节点信息。")}</p>
                ) : (
                  <Facts>
                    <Fact label={t("架构")}><code className="font-mono">{dash(report.arch)}</code></Fact>
                    <Fact label={t("内核")} title={report.kernel}><code className="font-mono">{dash(report.kernel)}</code></Fact>
                    <Fact label={t("主机名")}><code className="font-mono">{dash(report.info.hostname)}</code></Fact>
                    <Fact label={t("vmd 自述版本")}><code className="font-mono">{dash(report.info.version)}</code></Fact>
                    <Fact label={t("CPU 型号")} wide title={report.cpu_model}>{dash(report.cpu_model)}</Fact>
                    <Fact label={t("vmd 启动于")} wide>{report.info.started_at === "" ? "—" : fmtTime(report.info.started_at)}</Fact>
                  </Facts>
                )}
              </NodeCard>

              {report === undefined ? null : (
                <>
                  <ChecksCard report={report} gate={gate} busy={res.loading} onGate={(base) => (base === gate ? res.reload() : setGate(base))} />
                  <CapacityCard cap={report.capacity} />
                  <NetworkCard report={report} busy={busy !== null} onSettings={() => setDialog({ kind: "settings" })} />
                  <FirecrackerCard
                    fc={report.firecracker}
                    component={data.components.firecracker}
                    vms={data.vms}
                    busy={busy !== null}
                    onInstall={() => setDialog({ kind: "fc-install" })}
                    onUpload={() => setDialog({ kind: "fc-upload" })}
                  />
                  <NodeCard title={t("能不能建 VM")} badge={report.ready && report.firecracker.current !== "" && images.some((im) => im.complete) ? { label: t("可以建"), tone: "ok" } : { label: t("还不能建"), tone: "alert" }}>
                    <ul className="flex flex-col gap-1 text-xs">
                      <ReadyLine ok={report.ready} text={t("节点检查的必需项全部满足")} />
                      <ReadyLine ok={report.firecracker.current !== ""} text={t("装好了 Firecracker")} />
                      <ReadyLine ok={images.some((im) => im.complete)} text={t("至少有一个完整的 VM 镜像")} />
                      <ReadyLine ok={report.capacity.available_memory_mib >= 2048} text={t("还有至少 2 GiB 可分配内存（VM 最小规格）")} />
                    </ul>
                    <p className="text-muted-foreground text-xs leading-5">{t("在工作空间管理页新建工作空间时选「Firecracker 节点上新起一台 VM」，建立时还会按所选设备地址查一次节点的可达性。")}</p>
                  </NodeCard>
                  <ImagesCard
                    images={images}
                    component={data.components.vm_image}
                    busy={busy}
                    onInstall={() => setDialog({ kind: "image-install" })}
                    onUpload={() => setDialog({ kind: "image-upload" })}
                    onDelete={(im) => {
                      void confirm({
                        title: t("删除 VM 镜像 {version}？", { version: im.version }),
                        body: <p>{t("从节点上删掉这个版本的内核与 rootfs。已有 VM 的系统盘是各自的拷贝，不受影响；它是唯一可用的版本，或有 VM 正在从它重建时，节点会拒绝。")}</p>,
                        confirmText: t("删除"),
                        danger: true,
                      }).then((ok) => {
                        if (!ok) return;
                        run(`image-delete-${im.version}`, () => api.deleteVMNodeImage(h.id, im.version).then((r) => {
                          toast(t("VM 镜像 {version} 已删除", { version: im.version }));
                          return r;
                        }));
                      });
                    }}
                  />
                </>
              )}

              <ComponentsCard
                components={data.components}
                errors={componentErrors}
                busy={busy}
                onCheck={() => run("components-check", () => api.checkVMNodeComponents(h.id).then((r) => {
                  setComponentErrors({ firecracker: r.firecracker_error, vm_image: r.vm_image_error });
                  if ((r.firecracker_error ?? "") === "" && (r.vm_image_error ?? "") === "") toast(t("两份清单都是最新的"));
                  return r;
                }))}
                onImport={() => setDialog({ kind: "import" })}
              />
              {report?.ingress === undefined ? null : (
                <IngressCard ingress={report.ingress} vms={data.vms} busy={busy !== null} onSettings={() => setDialog({ kind: "ingress" })} />
              )}
              <VMsCard vms={data.vms} />

              {dialog?.kind === "settings" && report !== undefined ? (
                <SettingsDialog nodeId={h.id} settings={report.settings} vmCount={vmCount} onClose={() => setDialog(null)} onDone={res.reload} />
              ) : null}
              {dialog?.kind === "ingress" && report?.ingress !== undefined ? (
                <IngressDialog nodeId={h.id} settings={report.ingress.settings} onClose={() => setDialog(null)} onDone={res.reload} />
              ) : null}
              {dialog?.kind === "fc-install" ? (
                <InstallDialog
                  title={report?.firecracker.current === "" ? t("安装 Firecracker") : t("升级 Firecracker")}
                  versions={fcVersions}
                  latest={data.components.firecracker.latest}
                  note={t("先让节点直连官方地址下载，连不上时由设备下载、经 SSH 流给节点（设备不落盘）。节点核对整包摘要、ELF 架构与自述版本，装进空闲槽位后切换。")}
                  install={(version) => api.installVMNodeFirecracker(h.id, version).then((r) => t("Firecracker {version} 已装好（{via}）", { version: r.firecracker.current, via: viaText(r.via) }))}
                  onClose={() => setDialog(null)}
                  onDone={res.reload}
                />
              ) : null}
              {dialog?.kind === "fc-upload" ? (
                <UploadDialog
                  kind="firecracker"
                  versions={fcVersions}
                  latest={data.components.firecracker.latest}
                  upload={(version, _part, file) => api.uploadVMNodeFirecracker(h.id, version, file).then((r) => t("Firecracker {version} 已装好（{via}）", { version: r.firecracker.current, via: viaText(r.via) }))}
                  onClose={() => setDialog(null)}
                  onDone={res.reload}
                />
              ) : null}
              {dialog?.kind === "image-install" ? (
                <InstallDialog
                  title={t("安装 VM 镜像")}
                  versions={imageVersions}
                  latest={data.components.vm_image.latest}
                  note={t("内核与 rootfs 两部分（gzip）先让节点直连下载，连不上时由设备下载、经 SSH 流给节点（设备不落盘）。rootfs 接近 1 GiB，要等一会儿。")}
                  install={(version) => api.installVMNodeImage(h.id, version).then((r) => t("VM 镜像已装好（{via}）", { via: viaText(r.via) }))}
                  onClose={() => setDialog(null)}
                  onDone={res.reload}
                />
              ) : null}
              {dialog?.kind === "image-upload" ? (
                <UploadDialog
                  kind="image"
                  versions={imageVersions}
                  latest={data.components.vm_image.latest}
                  images={images}
                  upload={(version, part, file) => api.uploadVMNodeImage(h.id, version, part, file).then((r) => {
                    const im = (r.images ?? []).find((x) => x.version === version);
                    return im?.complete === true ? t("VM 镜像 {version} 已完整装好", { version }) : t("已上传 {version} 的 {part}，还差另一部分", { version, part });
                  })}
                  onClose={() => setDialog(null)}
                  onDone={res.reload}
                />
              ) : null}
              {dialog?.kind === "import" ? <ImportManifestDialog nodeId={h.id} onClose={() => setDialog(null)} onDone={res.reload} /> : null}
              {daemonAction === null ? null : <DevdDialog mode={daemonAction} host={h} onClose={() => setDaemonAction(null)} onDone={res.reload} />}
            </div>
          );
        }}
      </ResourceGate>
    </PageContainer>
  );
}

function ReadyLine({ ok, text }: { ok: boolean; text: string }): React.ReactElement {
  return (
    <li className="flex items-center gap-2">
      {ok ? <CheckIcon className="text-signal-ok size-3.5 shrink-0" aria-hidden="true" /> : <CircleXIcon className="text-signal-danger size-3.5 shrink-0" aria-hidden="true" />}
      <span className={ok ? "" : "text-muted-foreground"}>{text}</span>
    </li>
  );
}
