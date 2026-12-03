// 智能体 · 工作空间：一个工作空间独占一台主机（docs/firmware/workspaces.md）。开发工作空间可选从 git 仓库
// 克隆而来；项目工作空间与它同形，另有任务编排（主对话、编排、执行与审查对话）；创作工作空间是素材目录，智能体
// （主机上的 Codex / Claude Code / Grok）在里面生成与整理图像 / 视频。早先落在设备上的创作空间另列一节「本设备」，只能
// 管理文件、不能再新建。
//
// 创建时先选放置方式：在 Firecracker 节点上为它新起一台 VM（选节点与规格；选中节点时读一次节点页，给出容量与就绪
// 提示），或直连一台还没有工作空间的工作节点（已有工作空间的置灰）。工作空间根固定为 ~/workspace。仓库的 git 凭据：
// VM 用只对这个仓库有权限的 deploy key（SSH 地址的缺省）或单仓令牌，公开的 https 仓库不需要凭据；直连主机缺省沿用
// 主机自有凭据，也可选前两种。Key：VM 恒建一把专属 Key「工作空间 <名>」并为各开发工具选订阅账号；直连主机从 API 密钥
// 列表里选一把（未停用、留有明文）写进主机上的 gate，或新建专属 Key。另选要经 gate 装的开发工具与主机访问本设备的
// 地址。点「创建」后设备答 202 与建立任务：对话框关闭，任务卡出现在所属节点那一节的最前面。
//
// 建立任务卡：步骤时间线（建 VM → 预置纳管 → 安装 devd，直连主机换成「准备主机」补齐 devd、git 与 tmux → 生成 deploy
// key → 建专属 Key → 安装并配置 gate → 安装开发工具 → 克隆仓库 → 运行仓库的 setup.sh → 写入工作空间），执行中的一步带进度说明，失败的一步带原因与「重试」
// 「放弃并销毁」，装工具与克隆都还没成功时另有「改选开发工具」（改完即重试，如去掉装不上的工具）；deploy key 形态在
// clone 前停下，卡上给出公钥（可复制）与「已添加，继续」。设备重启后中断的任务
// 只能放弃。只有还会自己往前走的任务（running / aborting）按 revision 陪等 job/wait（README「零轮询例外」，出错
// 指数退避）；停在等确认或失败上的任务只读一次，等管理员点继续 / 重试 / 放弃后再接着陪等。任务结束后重取一次清单。
// 仓库的 .llmgate/setup.sh 失败不挡建立（setup 一步照样算完成，结果只在它的说明里）：卡上一直显示这条说明，建成时
// 提示一次，没跑成功的另留一张提醒卡，直到管理员点「知道了」。
//
// 版面：页头一行（标题、说明、搜索框、「创建工作空间」、刷新），正文**按主机分组**：VM 工作空间归在所属 Firecracker 节点
// 一节（节头是节点名、地址、vmd 状态与数量），直连主机的工作空间全部归「直连工作节点」一节（一台工作节点只有一个
// 工作空间，一台一节就是一节一张卡；节头是数量与空闲台数，有空闲的才给「创建空间」，卡片上带主机名）；建立中的任务卡
// 同样归在它要落到的那一节，单独一格较宽的网格排在这一节卡片网格的前面。卡片网格每列至少 20rem，同一行的卡片等高、
// 底栏贴底：页眉是类型图标、名称（存量布局标「旧式」）与类型，右上角「⋯」菜单；读数行先是状态（VM 状态，直连主机的
// 就绪或 devd 怎么了；devd 另有毛病时跟一枚），再是仓库短名与分支（或空目录）、VM 的 IP 与规格（vCPU、内存、磁盘）或
// 直连的主机名与地址、发布的域名（第一个加「+N」），有问题时末尾一行红字（VM 最近的错误、devd 异常的原因）；底栏左边
// 是「详情」（读数全集的对话框：主机或节点、VM 状态 / 规格 / IP / 镜像 / 自动启动 / HTTP 入口 / ssh -J、仓库、分支、
// git 凭据、devd、专属 Key、路径、创建时刻、最近错误，长值可复制），右边是 VM 停着时的「启动」与「打开」分段按钮（左段
// 当前窗口、右段新窗口，都是真链接）。鼠标点卡片空白处同样打开（devd 打不开的是详情对话框）；卡片上不弹悬停说明。
// 「⋯」菜单按用途分组：工具配置；复制 ssh -J 命令与 deploy key 公钥；VM（组标题带状态，启停只列这会儿能做的，再是
// 改规格、HTTP 入口、自动启动）；重建系统盘与删除。devd 读数是「版本不一致」时状态行的 devd 徽标可点：确认（对话框里
// 写明两边的版本）后就地重装 devd，主机上的 gate 也不是固件内嵌那一版时一并升级。一个工作空间独占一台主机，所以那台
// 主机上的工具（devd、git、tmux、gate 与开发工具）就在这里经「工具配置」弹框（pages/host-tools.tsx 的 WorkspaceToolsDialog，关掉
// 后重取一次清单）查看与安装，主机管理页没有工具配置。搜索框只在前端过滤已读到的清单（名称、类型、仓库与分支、主机 /
// 节点与地址、VM 的 IP 与状态、发布的域名，空白分开的几个词都要命中），内容留在地址栏 ?q=，没有命中的节整节不列，节头数量
// 写成命中 / 总数；按 / 聚焦、Esc 清空，新建工作空间后清空。删除对话框先做删除前检查（未提交改动、
// 未推送的分支与 stash），再按类型给选项。零轮询：读数只在进页 / 刷新 / 动作之后重取一次（任务陪等除外）。

import {
  ArrowRightIcon,
  BookMarkedIcon,
  BoxesIcon,
  CheckIcon,
  CircleDashedIcon,
  CircleXIcon,
  CopyIcon,
  CpuIcon,
  EllipsisIcon,
  ExternalLinkIcon,
  FolderGit2Icon,
  FolderIcon,
  FolderKanbanIcon,
  GitBranchIcon,
  GlobeIcon,
  HardDriveIcon,
  HourglassIcon,
  KeyRoundIcon,
  Loader2Icon,
  MemoryStickIcon,
  NetworkIcon,
  PlayIcon,
  PlusIcon,
  RefreshCwIcon,
  RotateCcwIcon,
  SearchIcon,
  ServerIcon,
  SparklesIcon,
  SquareIcon,
  TerminalIcon,
  Trash2Icon,
  TriangleAlertIcon,
  WrenchIcon,
  XIcon,
} from "lucide-react";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import { Checkbox } from "@/components/ui/checkbox";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import {
  DropdownMenu,
  DropdownMenuCheckboxItem,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { devdBadge, DotBadge, staleDaemon, toneBg, toneClass, type Tone } from "@/features/agent-hosts/devd";
import { GateAddressSelect, useGateAddresses } from "@/features/agent-hosts/gate-address";
import { accountName } from "@/features/upstreams/agent-status";
import { ingressProblem } from "@/features/workspaces/ingress";
import { vmStateBadge } from "@/features/workspaces/vm-state";
import * as api from "@/lib/api";
import { copyText } from "@/lib/clipboard";
import { cn } from "@/lib/cn";
import { useConfirm } from "@/lib/confirm";
import { fmtTime, keyDisplay } from "@/lib/format";
import { t, tx } from "@/lib/i18n";
import { navigate, toHref, useLocationSearch } from "@/lib/router";
import { fmtBytes } from "@/lib/units";
import { useResource } from "@/lib/use-resource";

import { WorkspaceToolsDialog } from "./host-tools";
import { PageContainer, PageHeader, ResourceGate } from "./page-shell";

/**
 * 仓库地址的短名：卡片一行放不下整条 URL，也没必要。取路径最后两段
 * （owner/repo），去掉尾部 .git；https 与 scp 形 `git@host:owner/repo.git` 都认；认不出
 * 就原样返回，全地址一律留在 title 里。
 */
function repoLabel(url: string): string {
  let path = url.trim().replace(/\.git\/?$/, "").replace(/\/+$/, "");
  const scp = /^[^/@]+@[^:/]+:(.+)$/.exec(path);
  if (scp?.[1] !== undefined) path = scp[1];
  else path = path.replace(/^[a-z][a-z0-9+.-]*:\/\/[^/]+\/?/i, "");
  const parts = path.split("/").filter((p) => p !== "");
  if (parts.length === 0) return url;
  return parts.slice(-2).join("/");
}

function hostTitle(h: { name: string; address: string }): string {
  return h.name === "" ? h.address : h.name;
}

/** 仓库地址是 SSH 形式（deploy key 只能走 SSH）：与设备的 isSSHRepo 同一判据。 */
function isSSHRepo(repo: string): boolean {
  return repo.startsWith("ssh://") || (!repo.includes("://") && repo.includes("@") && repo.includes(":"));
}

function copy(text: string, done: string): void {
  void copyText(text).then((ok) => {
    if (ok) toast(done);
    else toast.error(t("复制失败，请手动选中复制"));
  });
}

const fmtMiB = (mib: number): string => fmtBytes(mib * 1024 * 1024);

function gitAuthLabel(auth: api.WorkspaceGitAuth): string {
  return auth === "deploy_key" ? "deploy key" : auth === "token" ? t("仓库令牌") : t("沿用主机凭据");
}

const NONE = "__none__";

/** 五种订阅（与「可用订阅」同一张表）。 */
const SUBSCRIPTIONS: { provider: api.AgentProvider; label: string }[] = [
  { provider: "codex", label: "Codex" },
  { provider: "grok", label: "Grok Build" },
  { provider: "claude", label: "Claude Code" },
  { provider: "cursor", label: "Cursor" },
  { provider: "antigravity", label: "Antigravity" },
];

const NO_SUBSCRIPTIONS: api.DevToolSubscriptionChoices = { codex: null, grok: null, claude: null, cursor: null, antigravity: null };

/** VM 是全新的系统：缺省经 gate 装 Codex 与 Claude Code；直连主机缺省不动已装的工具。 */
const VM_DEFAULT_TOOLS: api.DevTool[] = ["codex", "claude"];

// ---- 创建 ----

/** git 凭据的选项：public = 公开的 https 仓库，不需要凭据（请求里仍是 host 形态、不带凭证）。 */
type GitChoice = "host" | "deploy_key" | "token" | "public";

interface CreatePreset {
  kind?: api.WorkspaceKind | undefined;
  placement?: "vm" | "host" | undefined;
  hostId?: number | undefined;
  nodeId?: number | undefined;
}

/** 选中的 Firecracker 节点的读数：容量与就绪提示（选中时读一次节点页）。 */
function NodeHints({ state, memoryMiB, vcpus }: { state: { page: api.VMNodePage | null; error: string | null } | null; memoryMiB: number; vcpus: number }): React.ReactElement | null {
  if (state === null) return null;
  if (state.error !== null) return <p className="text-signal-alert text-xs">{state.error}</p>;
  if (state.page === null) {
    return (
      <p className="text-muted-foreground flex items-center gap-1.5 text-xs">
        <Loader2Icon className="size-3 animate-spin" />
        {t("正在读取节点的容量与就绪状态…")}
      </p>
    );
  }
  const page = state.page;
  const report = page.report;
  const problems: string[] = [];
  if (report === undefined) {
    problems.push(page.report_error?.message ?? t("这台节点还没有装 vmd。"));
  } else {
    if (!report.ready) problems.push(t("节点检查的必需项没有全部满足。"));
    if (report.firecracker.current === "") problems.push(t("节点上还没有装 Firecracker。"));
    if (!(report.images ?? []).some((im) => im.complete)) problems.push(t("节点上还没有可用的 VM 镜像。"));
  }
  const cap = report?.capacity;
  const memShort = cap !== undefined && cap.available_memory_mib < memoryMiB;
  return (
    <div className="flex min-w-0 flex-col gap-1 rounded-md border px-2.5 py-2 text-xs">
      {cap === undefined ? null : (
        <p className="flex flex-wrap gap-x-3 gap-y-0.5">
          <span className={memShort ? "text-signal-danger" : ""}>{t("可分配内存 {avail}（这台 VM 要 {want}）", { avail: fmtMiB(Math.max(cap.available_memory_mib, 0)), want: fmtMiB(memoryMiB) })}</span>
          <span className="text-muted-foreground">{t("已分配 vCPU {used} / {cpus} 核（加上这台 {after}）", { used: cap.allocated_vcpus, cpus: cap.cpus, after: cap.allocated_vcpus + vcpus })}</span>
          <span className="text-muted-foreground">{t("VM {n} 台", { n: cap.vms })}</span>
        </p>
      )}
      {memShort ? <p className="text-signal-danger">{t("内存不超卖：放不下这台 VM，请调小内存或换一台节点。")}</p> : null}
      {problems.map((p) => <p key={p} className="text-signal-alert">{p}</p>)}
      {problems.length === 0 && !memShort ? <p className="text-signal-ok">{t("节点就绪，可以建 VM。")}</p> : null}
      {problems.length > 0 ? (
        <Button type="button" size="xs" variant="link" className="h-auto self-start px-0" onClick={() => navigate("/vm-node", { search: `?host=${page.node.id}` })}>
          {t("去节点页处理")}
          <ArrowRightIcon />
        </Button>
      ) : null}
    </div>
  );
}

function SpecInput({ id, label, value, onChange, min, max, unit, disabled }: {
  id: string;
  label: string;
  value: string;
  onChange: (v: string) => void;
  min: number;
  max: number;
  unit: string;
  disabled: boolean;
}): React.ReactElement {
  return (
    <div className="flex min-w-0 flex-col gap-1.5">
      <Label htmlFor={id}>{label}</Label>
      <div className="flex items-center gap-1.5">
        <Input id={id} type="number" inputMode="numeric" min={min} max={max} step={1} value={value} disabled={disabled} className="min-w-0" onChange={(e) => onChange(e.target.value)} />
        <span className="text-muted-foreground shrink-0 text-xs">{unit}</span>
      </div>
      <span className="text-muted-foreground text-[11px]">{`${min}–${max}`}</span>
    </div>
  );
}

function CreateDialog({
  data,
  preset,
  onClose,
  onCreated,
}: {
  data: api.WorkspacesSnapshot;
  preset: CreatePreset;
  onClose: () => void;
  onCreated: (job: api.WorkspaceJob) => void;
}): React.ReactElement {
  const freeHosts = data.hosts.filter((h) => !h.occupied);
  const [kind, setKind] = useState<api.WorkspaceKind>(preset.kind ?? "dev");
  const [placement, setPlacement] = useState<"vm" | "host">(preset.placement ?? (data.vm_nodes.length > 0 || freeHosts.length === 0 ? "vm" : "host"));
  const [nodeId, setNodeId] = useState<string>(String(preset.nodeId ?? data.vm_nodes[0]?.id ?? ""));
  const [hostId, setHostId] = useState<string>(String(preset.hostId ?? freeHosts[0]?.id ?? ""));
  const [vcpus, setVcpus] = useState(String(api.VM_SPEC.vcpus.def));
  const [memGiB, setMemGiB] = useState(String(api.VM_SPEC.memoryGiB.def));
  const [diskGiB, setDiskGiB] = useState(String(api.VM_SPEC.diskGiB.def));
  const [autostart, setAutostart] = useState(true);
  // 创作类型：创建时选定一次、之后不能改。
  const [template, setTemplate] = useState<string>(data.studio_templates[0]?.id ?? "");
  const [name, setName] = useState("");
  const [repo, setRepo] = useState("");
  const [branch, setBranch] = useState("");
  // null = 按放置方式与仓库地址取缺省。
  const [gitChoice, setGitChoice] = useState<GitChoice | null>(null);
  const [credential, setCredential] = useState<string>(NONE);
  // existing = 从 API 密钥列表里选一把写进主机上的 gate（只限直连主机，VM 恒新建）。
  const [keyMode, setKeyMode] = useState<"existing" | "new">("existing");
  const [keyID, setKeyID] = useState("");
  const [keys, setKeys] = useState<api.ApiKey[] | null>(null);
  const [subs, setSubs] = useState<api.DevToolSubscriptionChoices>(NO_SUBSCRIPTIONS);
  // null = 按放置方式取缺省（VM 装 Codex 与 Claude Code，直连主机不装）。
  const [tools, setTools] = useState<api.DevTool[] | null>(null);
  const [gateBase, setGateBase] = useState("");
  const addresses = useGateAddresses();
  const [seeded, setSeeded] = useState(false);
  if (!seeded && addresses.options !== null) {
    setSeeded(true);
    setGateBase(addresses.initial);
  }
  const [accounts, setAccounts] = useState<api.AgentAccount[] | null>(null);
  const [nodeState, setNodeState] = useState<{ id: string; page: api.VMNodePage | null; error: string | null } | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const vm = placement === "vm";
  const studio = kind === "studio";
  const repoURL = studio ? "" : repo.trim();
  const withRepo = repoURL !== "";
  const git: GitChoice = gitChoice ?? (vm ? (isSSHRepo(repoURL) ? "deploy_key" : "public") : "host");
  const newKey = vm || keyMode === "new";
  const chosenTools = tools ?? (vm ? VM_DEFAULT_TOOLS : []);

  // 直连主机选现有 Key 时读一次 API 密钥列表：只列未停用、留有封存明文的（能写进 gate 的）。
  useEffect(() => {
    if (newKey || keys !== null) return;
    let alive = true;
    api.listKeys().then(
      (r) => {
        if (alive) setKeys(r.keys.filter((k) => k.plaintext_available && !k.disabled));
      },
      (err: unknown) => {
        if (!alive) return;
        setKeys([]);
        setError(api.errorMessage(err));
      },
    );
    return () => {
      alive = false;
    };
  }, [newKey, keys]);

  // 需要专属 Key 时读一次订阅账号（给各工具的订阅选择）。
  useEffect(() => {
    if (!newKey || accounts !== null) return;
    let alive = true;
    api.listAgentAccounts().then(
      (r) => {
        if (alive) setAccounts(r.accounts);
      },
      () => {
        if (alive) setAccounts([]);
      },
    );
    return () => {
      alive = false;
    };
  }, [newKey, accounts]);

  // 选中一台 Firecracker 节点时读一次节点页（经 vmd 实时读），给出容量与就绪提示；换节点才重读。
  useEffect(() => {
    if (!vm || nodeId === "") return;
    let alive = true;
    setNodeState({ id: nodeId, page: null, error: null });
    api.getVMNode(Number(nodeId)).then(
      (page) => {
        if (alive) setNodeState({ id: nodeId, page, error: null });
      },
      (err: unknown) => {
        if (alive) setNodeState({ id: nodeId, page: null, error: api.errorMessage(err) });
      },
    );
    return () => {
      alive = false;
    };
  }, [vm, nodeId]);

  function pickPlacement(next: "vm" | "host"): void {
    if (next === placement) return;
    setPlacement(next);
    // 两种放置方式的 git 凭据与工具缺省不同：切换即回到缺省。
    setGitChoice(null);
    setCredential(NONE);
    setTools(null);
  }

  function toggleTool(tool: api.DevTool, on: boolean): void {
    const cur = new Set(chosenTools);
    if (on) cur.add(tool);
    else cur.delete(tool);
    setTools(api.DEV_TOOLS.map((d) => d.id).filter((id) => cur.has(id)));
  }

  function pickSubscription(provider: api.AgentProvider, value: string): void {
    const id = value === NONE ? null : Number(value);
    setSubs((cur) => ({ ...cur, [provider]: id }));
    // 为某个工具选了订阅账号：顺带勾上它（没装就用不上这份订阅）。
    if (id !== null && !chosenTools.includes(provider)) toggleTool(provider, true);
  }

  const specNumbers = {
    vcpus: Number(vcpus),
    memGiB: Number(memGiB),
    diskGiB: Number(diskGiB),
  };
  const memoryMiB = Number.isFinite(specNumbers.memGiB) ? specNumbers.memGiB * 1024 : 0;

  // 提交前能在本地说清的问题（设备另有同规校验）。
  function problem(): string | null {
    if (vm) {
      if (nodeId === "") return t("请选择一台 Firecracker 节点");
      const { vcpus: c, memGiB: m, diskGiB: d } = specNumbers;
      if (!Number.isInteger(c) || c < api.VM_SPEC.vcpus.min || c > api.VM_SPEC.vcpus.max) return t("vCPU 须在 {min}–{max} 之间", { min: api.VM_SPEC.vcpus.min, max: api.VM_SPEC.vcpus.max });
      if (!Number.isInteger(m) || m < api.VM_SPEC.memoryGiB.min || m > api.VM_SPEC.memoryGiB.max) return t("内存须在 {min}–{max} GiB 之间", { min: api.VM_SPEC.memoryGiB.min, max: api.VM_SPEC.memoryGiB.max });
      if (!Number.isInteger(d) || d < api.VM_SPEC.diskGiB.min || d > api.VM_SPEC.diskGiB.max) return t("数据盘须在 {min}–{max} GiB 之间", { min: api.VM_SPEC.diskGiB.min, max: api.VM_SPEC.diskGiB.max });
    } else if (hostId === "") {
      return t("请选择一台空闲的工作节点");
    }
    if (withRepo) {
      if (git === "public" && isSSHRepo(repoURL)) return t("SSH 形式的仓库地址要凭据才能克隆：请选 deploy key，或改用公开的 https 地址");
      if (git === "deploy_key" && !isSSHRepo(repoURL)) return t("deploy key 只能用于 SSH 形式的仓库地址（git@主机:路径 或 ssh://）");
      if (git === "token") {
        if (!repoURL.startsWith("https://")) return t("仓库令牌只能用于 https:// 形式的仓库地址");
        if (credential === NONE) return t("仓库令牌形态须选一份 git 凭证");
      }
    }
    if (!newKey && keyID === "") return t("请选择一把 API 密钥");
    if (gateBase === "") return t("请选择主机访问本设备的地址（装 gate、调模型都走它）");
    return null;
  }

  function submit(event: React.FormEvent): void {
    event.preventDefault();
    const bad = problem();
    if (bad !== null) {
      setError(bad);
      return;
    }
    const input: api.WorkspaceInput = { placement, name: name.trim() };
    if (kind !== "dev") input.kind = kind;
    if (vm) {
      input.vm = { node_id: Number(nodeId), vcpus: specNumbers.vcpus, memory_mib: specNumbers.memGiB * 1024, disk_gib: specNumbers.diskGiB, autostart };
    } else {
      input.host_id = Number(hostId);
    }
    if (studio && template !== "") input.template = template;
    if (withRepo) {
      input.repo_url = repoURL;
      if (branch.trim() !== "") input.branch = branch.trim();
      input.git_auth = git === "public" ? "host" : git;
      if ((git === "token" || git === "host") && credential !== NONE) input.credential_id = credential;
    }
    input.key = newKey ? { mode: "new", subscriptions: subs } : { mode: "existing", key_id: Number(keyID) };
    if (chosenTools.length > 0) input.tools = chosenTools;
    input.gate_base_url = gateBase;
    setBusy(true);
    setError(null);
    api.createWorkspace(input).then(
      (r) => {
        toast(t("已开始建立工作空间 {name}：进度见所属节点下的任务卡，离开页面不打断", { name: input.name }));
        onCreated(r.job);
        onClose();
      },
      (err: unknown) => {
        setBusy(false);
        setError(api.errorMessage(err));
      },
    );
  }

  const gitOptions: { key: GitChoice; label: string; note: string }[] = vm
    ? [
        { key: "deploy_key", label: "deploy key", note: t("在 VM 里生成一把只给这个仓库用的密钥，私钥不出 VM；建立时停下来请你把公钥加成仓库的 Deploy key。仓库地址须是 SSH 形式。") },
        { key: "token", label: t("仓库令牌"), note: t("把「凭证管理」里一份 git 令牌写进 VM（0600 文件），仓库地址须是 https。这把令牌应只授权这一个仓库。") },
        { key: "public", label: t("不需要凭据"), note: t("公开的 https 仓库：只读克隆，要推送再在 VM 里自己配置。") },
      ]
    : [
        { key: "host", label: t("沿用主机自有凭据"), note: t("克隆时可以用一份 git 凭证一次（不留在主机上），之后用主机上已有的凭据。") },
        { key: "deploy_key", label: "deploy key", note: t("在主机上生成一把只给这个仓库用的密钥，建立时停下来请你把公钥加成仓库的 Deploy key。仓库地址须是 SSH 形式。") },
        { key: "token", label: t("仓库令牌"), note: t("把「凭证管理」里一份 git 令牌写进主机上专用的 ~/.config/llmgate/git-credentials（0600，只给这个工作空间的仓库用），仓库地址须是 https。这把令牌应只授权这一个仓库。") },
      ];
  const bad = problem();

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !busy) onClose(); }}>
      <DialogContent className="sm:max-w-2xl">
        <form className="flex min-w-0 flex-col gap-4" onSubmit={submit}>
          <DialogHeader>
            <DialogTitle>{t("创建工作空间")}</DialogTitle>
          </DialogHeader>
          <RadioGroup value={kind} disabled={busy} onValueChange={(v) => setKind(v === "studio" ? "studio" : v === "project" ? "project" : "dev")} className="grid gap-2 sm:grid-cols-3">
            {(
              [
                { key: "dev", icon: <FolderGit2Icon />, label: t("开发工作空间"), note: t("项目目录：文件、Git、终端与开发工具。") },
                { key: "project", icon: <FolderKanbanIcon />, label: t("项目工作空间"), note: t("在开发工作空间之上多了主对话与任务编排：派发、验证、提交与推送。") },
                { key: "studio", icon: <SparklesIcon />, label: t("创作工作空间"), note: t("素材目录：智能体在主机上生成图像 / 视频并整理成果。") },
              ] as const
            ).map((opt) => (
              <label key={opt.key} className={cn("hover:border-ring flex cursor-pointer items-start gap-2 rounded-lg border p-3", kind === opt.key && "border-primary/50 bg-primary/5")}>
                <RadioGroupItem value={opt.key} className="mt-0.5" />
                <span className="flex min-w-0 flex-col gap-0.5">
                  <span className="flex items-center gap-1.5 text-sm font-medium [&>svg]:size-4">
                    {opt.icon}
                    {opt.label}
                  </span>
                  <span className="text-muted-foreground text-xs">{opt.note}</span>
                </span>
              </label>
            ))}
          </RadioGroup>

          <section className="flex min-w-0 flex-col gap-2">
            <Label>{t("放在哪台主机上")}</Label>
            <p className="text-muted-foreground -mt-1 text-xs">{t("一个工作空间独占一台主机，根目录固定为 ~/workspace。")}</p>
            <RadioGroup value={placement} disabled={busy} onValueChange={(v) => pickPlacement(v === "host" ? "host" : "vm")} className="grid gap-2">
              <label className={cn("hover:border-ring flex cursor-pointer items-start gap-2 rounded-lg border p-3", vm && "border-primary/50 bg-primary/5")}>
                <RadioGroupItem value="vm" className="mt-0.5" />
                <span className="flex min-w-0 flex-col gap-0.5">
                  <span className="flex items-center gap-1.5 text-sm font-medium">
                    <BoxesIcon className="size-4" />
                    {t("Firecracker 节点上新起一台 VM")}
                  </span>
                  <span className="text-muted-foreground text-xs">{t("主机级隔离、环境一致：VM 从同一个镜像起，自动装好 devd、gate 与所选开发工具；经 gate 启动开发工具用这个工作空间的专属 Key，也可以直接启动、用工具自己的登录。")}</span>
                </span>
              </label>
              <label className={cn("hover:border-ring flex cursor-pointer items-start gap-2 rounded-lg border p-3", !vm && "border-primary/50 bg-primary/5")}>
                <RadioGroupItem value="host" className="mt-0.5" />
                <span className="flex min-w-0 flex-col gap-0.5">
                  <span className="flex items-center gap-1.5 text-sm font-medium">
                    <ServerIcon className="size-4" />
                    {t("直连一台空闲的工作节点")}
                  </span>
                  <span className="text-muted-foreground text-xs">{t("整台工作节点给这个工作空间用：建立时补齐 devd、git 与 tmux，把所选 Key 写进主机上的 gate；git 缺省沿用主机自有凭据。")}</span>
                </span>
              </label>
            </RadioGroup>
            {vm ? (
              <div className="flex min-w-0 flex-col gap-3 rounded-lg border p-3">
                <div className="flex min-w-0 flex-col gap-1.5">
                  <Label>{t("Firecracker 节点")}</Label>
                  <Select value={nodeId} disabled={busy} onValueChange={setNodeId}>
                    <SelectTrigger className="w-full">
                      <SelectValue placeholder={t("未选择")} />
                    </SelectTrigger>
                    <SelectContent>
                      {data.vm_nodes.map((n) => (
                        <SelectItem key={n.id} value={String(n.id)}>
                          {hostTitle(n)} · {n.address}
                          {n.daemon_ready ? ` · ${t("{n} 台 VM", { n: n.vms })}` : ` · ${t("vmd 不可用")}`}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                  {data.vm_nodes.length === 0 ? (
                    <p className="text-signal-alert text-xs">{t("还没有 Firecracker 节点：请先在主机管理页面以「Firecracker 节点」类型纳管一台有 KVM 的主机并安装 vmd。")}</p>
                  ) : (
                    <NodeHints state={nodeState !== null && nodeState.id === nodeId ? nodeState : null} memoryMiB={memoryMiB} vcpus={Number.isFinite(specNumbers.vcpus) ? specNumbers.vcpus : 0} />
                  )}
                </div>
                <div className="grid grid-cols-3 gap-3">
                  <SpecInput id="ws-vcpus" label="vCPU" value={vcpus} onChange={setVcpus} min={api.VM_SPEC.vcpus.min} max={api.VM_SPEC.vcpus.max} unit={t("个")} disabled={busy} />
                  <SpecInput id="ws-mem" label={t("内存")} value={memGiB} onChange={setMemGiB} min={api.VM_SPEC.memoryGiB.min} max={api.VM_SPEC.memoryGiB.max} unit="GiB" disabled={busy} />
                  <SpecInput id="ws-disk" label={t("数据盘")} value={diskGiB} onChange={setDiskGiB} min={api.VM_SPEC.diskGiB.min} max={api.VM_SPEC.diskGiB.max} unit="GiB" disabled={busy} />
                </div>
                <p className="text-muted-foreground text-xs">{t("内存不超卖，放不下就拒绝；数据盘是稀疏文件，挂在 VM 的 /home，重建系统盘也不丢。改规格要先停机。")}</p>
                <label className="flex items-center gap-2 text-sm">
                  <Checkbox checked={autostart} disabled={busy} onCheckedChange={(c) => setAutostart(c === true)} />
                  <span>{t("节点重启后自动启动这台 VM")}</span>
                </label>
              </div>
            ) : (
              <div className="flex min-w-0 flex-col gap-1.5 rounded-lg border p-3">
                <Label>{t("工作节点")}</Label>
                <Select value={hostId} disabled={busy} onValueChange={setHostId}>
                  <SelectTrigger className="w-full">
                    <SelectValue placeholder={t("未选择")} />
                  </SelectTrigger>
                  <SelectContent>
                    {data.hosts.map((h) => (
                      <SelectItem key={h.id} value={String(h.id)} disabled={h.occupied}>
                        {hostTitle(h)} · {h.username}@{h.address}
                        {h.occupied ? ` · ${t("已有工作空间")}` : h.devd_ready ? "" : ` · ${t("建立时安装 devd")}`}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
                {data.hosts.length === 0 ? (
                  <p className="text-signal-alert text-xs">{t("还没有工作节点：请先在主机管理页面以「工作节点」类型纳管一台主机。")}</p>
                ) : freeHosts.length === 0 ? (
                  <p className="text-signal-alert text-xs">{t("每台工作节点上都已经有工作空间了：请纳管一台新的工作节点，或在 Firecracker 节点上新起一台 VM。")}</p>
                ) : (
                  <p className="text-muted-foreground text-xs">{t("工作空间落在这台主机的 ~/workspace（已存在就不能建，请先挪开）；缺 devd、git 或 tmux 时建立任务自动安装，要 root 或免密 sudo。")}</p>
                )}
              </div>
            )}
          </section>

          <div className="flex flex-col gap-1.5">
            <Label htmlFor="workspace-name">{t("名称")}</Label>
            <Input id="workspace-name" value={name} required disabled={busy} autoComplete="off" spellCheck={false} maxLength={24} pattern="[A-Za-z0-9][A-Za-z0-9._-]*" onChange={(e) => setName(e.target.value)} />
            <p className="text-muted-foreground text-xs">
              {vm ? t("字母或数字开头，只含字母、数字、点、下划线与连字符；VM 的主机名也由它而来。") : t("字母或数字开头，只含字母、数字、点、下划线与连字符。")}
            </p>
          </div>

          {studio && data.studio_templates.length > 0 ? (
            <div className="flex flex-col gap-1.5">
              <Label>{t("创作类型")}</Label>
              <Select value={template} disabled={busy} onValueChange={setTemplate}>
                <SelectTrigger className="w-full">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {data.studio_templates.map((tpl) => (
                    <SelectItem key={tpl.id} value={tpl.id}>
                      {tpl.name}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
              <p className="text-muted-foreground text-xs leading-relaxed">
                {data.studio_templates.find((tpl) => tpl.id === template)?.description ?? ""} {t("创作类型决定智能体的工作规程与项目说明的初始栏目，创建后不能更改。")}
              </p>
            </div>
          ) : null}
          {studio ? (
            <p className="text-muted-foreground text-xs leading-relaxed">
              {t("打开后上传参考图、产品图或视频素材，在对话里给智能体下指令：智能体（Codex 或 Claude Code，新建对话时选）在这台主机上运行，直接用主机上的 ffmpeg 等处理素材，并用对话选定的 API 密钥所授权的生成模型生成图像与视频，结果保存回同一个目录。")}
            </p>
          ) : null}
          {kind === "project" ? (
            <p className="text-muted-foreground text-xs leading-relaxed">
              {t("打开后左栏多一个「任务」页签，终端面板前两个固定标签是「主对话」「编排」：在主对话里提需求，编排内核为每个任务建分支与 worktree（在 ~/.llmgate/worktrees/）、拉起执行对话，检查与审查通过后提交并推送。任务编排要在 git 仓库里进行，建议从仓库克隆；各角色用哪个开发工具与模型，打开后在「任务编排设置」里配。")}
            </p>
          ) : null}

          {studio ? null : (
            <section className="flex min-w-0 flex-col gap-3">
              <div className="flex flex-col gap-1.5">
                <Label htmlFor="workspace-repo">{t("仓库地址（可选）")}</Label>
                <Input id="workspace-repo" value={repo} disabled={busy} autoComplete="off" spellCheck={false} placeholder={vm ? "git@github.com:org/repo.git" : "https://github.com/org/repo.git"} onChange={(e) => setRepo(e.target.value)} />
                <p className="text-muted-foreground text-xs">{t("一个工作空间一个主仓库，克隆到 ~/workspace；不填就是空目录。")}</p>
              </div>
              {withRepo ? (
                <>
                  <div className="flex flex-col gap-1.5">
                    <Label htmlFor="workspace-branch">{t("分支（可选）")}</Label>
                    <Input id="workspace-branch" value={branch} disabled={busy} autoComplete="off" spellCheck={false} placeholder="main" onChange={(e) => setBranch(e.target.value)} />
                  </div>
                  <div className="flex flex-col gap-1.5">
                    <Label>{t("git 凭据")}</Label>
                    <RadioGroup value={git} disabled={busy} onValueChange={(v) => setGitChoice(v === "deploy_key" || v === "token" || v === "public" ? v : "host")} className="grid gap-2">
                      {gitOptions.map((opt) => (
                        <label key={opt.key} className={cn("flex cursor-pointer items-start gap-2 rounded-md border px-3 py-2", git === opt.key && "border-primary/50 bg-primary/5")}>
                          <RadioGroupItem value={opt.key} className="mt-0.5" />
                          <span className="flex min-w-0 flex-col gap-0.5">
                            <span className="text-sm">{opt.label}</span>
                            <span className="text-muted-foreground text-xs">{opt.note}</span>
                          </span>
                        </label>
                      ))}
                    </RadioGroup>
                    {git === "deploy_key" && !isSSHRepo(repoURL) ? <p className="text-signal-alert text-xs">{t("deploy key 只能用于 SSH 形式的仓库地址（git@主机:路径 或 ssh://）")}</p> : null}
                    {git === "public" && isSSHRepo(repoURL) ? <p className="text-signal-alert text-xs">{t("SSH 形式的仓库地址要凭据才能克隆：请选 deploy key，或改用公开的 https 地址")}</p> : null}
                    {git === "token" && !repoURL.startsWith("https://") ? <p className="text-signal-alert text-xs">{t("仓库令牌只能用于 https:// 形式的仓库地址")}</p> : null}
                  </div>
                  {git === "token" || git === "host" ? (
                    <div className="flex flex-col gap-1.5">
                      <Label>{git === "token" ? t("git 凭证") : t("一次性凭证（可选）")}</Label>
                      <Select value={credential} disabled={busy} onValueChange={setCredential}>
                        <SelectTrigger className="w-full">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          <SelectItem value={NONE}>{git === "token" ? t("未选择") : t("不使用凭证")}</SelectItem>
                          {data.credentials.map((c) => (
                            <SelectItem key={c.id} value={c.id}>
                              {c.label}
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                      <p className="text-muted-foreground text-xs">
                        {git === "token"
                          ? t("「凭证管理」里的一份 git 凭证：设备解封后经 SSH 写进主机，不进命令行与日志。这把令牌应只授权这一个仓库。")
                          : t("私有仓库选一份「凭证管理」里的 git 凭证，只在克隆时用一次。")}
                      </p>
                    </div>
                  ) : null}
                </>
              ) : null}
            </section>
          )}

          <section className="flex min-w-0 flex-col gap-2">
            <Label>{t("API 密钥")}</Label>
            {vm ? (
              <p className="text-muted-foreground text-xs leading-5">
                {t("VM 工作空间恒建一把专属 Key「工作空间 {name}」，写进 VM 里的 gate；删除工作空间时归档它，用量历史保留。预算缺省不限，之后在 API密钥页调整。", { name: name.trim() === "" ? t("<名称>") : name.trim() })}
              </p>
            ) : (
              <RadioGroup value={keyMode} disabled={busy} onValueChange={(v) => setKeyMode(v === "new" ? "new" : "existing")} className="grid gap-2">
                <label className={cn("flex cursor-pointer items-start gap-2 rounded-md border px-3 py-2", keyMode === "existing" && "border-primary/50 bg-primary/5")}>
                  <RadioGroupItem value="existing" className="mt-0.5" />
                  <span className="flex min-w-0 flex-col gap-0.5">
                    <span className="text-sm">{t("从 API 密钥列表中选择")}</span>
                    <span className="text-muted-foreground text-xs">{t("把所选 Key 写进主机上的 gate（替换主机原来的 Key），主机上的开发工具用它调模型；它不归这个工作空间所有，删除工作空间时不会归档它。")}</span>
                  </span>
                </label>
                <label className={cn("flex cursor-pointer items-start gap-2 rounded-md border px-3 py-2", keyMode === "new" && "border-primary/50 bg-primary/5")}>
                  <RadioGroupItem value="new" className="mt-0.5" />
                  <span className="flex min-w-0 flex-col gap-0.5">
                    <span className="text-sm">{t("新建专属 Key")}</span>
                    <span className="text-muted-foreground text-xs">{t("建一把「工作空间 <名称>」写进主机上的 gate（替换主机原来的 Key），删除工作空间时可以归档它。")}</span>
                  </span>
                </label>
              </RadioGroup>
            )}
            {newKey ? null : (
              <div className="flex min-w-0 flex-col gap-1.5">
                <Select value={keyID} disabled={busy || keys === null || keys.length === 0} onValueChange={setKeyID}>
                  <SelectTrigger className="w-full">
                    <SelectValue placeholder={keys === null ? t("正在读取 API 密钥…") : keys.length === 0 ? t("没有可用的 API 密钥") : t("未选择")} />
                  </SelectTrigger>
                  <SelectContent>
                    {(keys ?? []).map((k) => (
                      <SelectItem key={k.id} value={String(k.id)}>
                        {k.label === "" ? keyDisplay(k) : `${k.label} · ${keyDisplay(k)}`}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
                <p className="text-muted-foreground text-xs">
                  {keys !== null && keys.length === 0
                    ? t("只列未停用、留有明文的 Key。没有可选的就新建专属 Key，或先到 API密钥页签发一把。")
                    : t("只列未停用、留有明文的 Key。明文由设备解封后经 SSH 交给主机、写进 gate 的配置。")}
                </p>
              </div>
            )}
            {newKey ? (
              <div className="flex min-w-0 flex-col gap-2 rounded-md border p-3">
                <span className="text-xs font-medium">{t("这把 Key 可用的订阅")}</span>
                {accounts === null ? (
                  <p className="text-muted-foreground text-xs">{t("正在读取订阅账号…")}</p>
                ) : (
                  <div className="grid min-w-0 gap-2 sm:grid-cols-2">
                    {SUBSCRIPTIONS.map(({ provider, label }) => {
                      const candidates = accounts.filter((a) => a.provider === provider);
                      const chosen = subs[provider];
                      return (
                        <div key={provider} className="flex min-w-0 flex-col gap-1">
                          <span className="text-muted-foreground text-xs">{label}</span>
                          <Select value={chosen === null ? NONE : String(chosen)} disabled={busy || candidates.length === 0} onValueChange={(v) => pickSubscription(provider, v)}>
                            <SelectTrigger className="w-full" size="sm">
                              <SelectValue />
                            </SelectTrigger>
                            <SelectContent>
                              <SelectItem value={NONE}>{candidates.length === 0 ? t("没有账号") : t("不使用")}</SelectItem>
                              {candidates.map((a) => (
                                <SelectItem key={a.id} value={String(a.id)}>
                                  {accountName(a)}
                                  {a.status === "active" ? "" : ` · ${a.status === "disabled" ? t("已停用") : t("需重新登录")}`}
                                </SelectItem>
                              ))}
                            </SelectContent>
                          </Select>
                        </div>
                      );
                    })}
                  </div>
                )}
                <p className="text-muted-foreground text-xs">{t("新 Key 缺省不开任何订阅；不开订阅时开发工具只能用 API 接入的模型。目录模型的授权之后在 API密钥页的「可用模型」里配。")}</p>
              </div>
            ) : null}
          </section>

          <section className="flex min-w-0 flex-col gap-2">
            <Label>{t("要装的开发工具")}</Label>
            <div className="grid grid-cols-2 gap-x-4 gap-y-1.5 sm:grid-cols-4">
              {api.DEV_TOOLS.map((tool) => (
                <label key={tool.id} className="flex items-center gap-2 text-sm">
                  <Checkbox checked={chosenTools.includes(tool.id)} disabled={busy} onCheckedChange={(c) => toggleTool(tool.id, c === true)} />
                  <span className="truncate">{tool.label}</span>
                </label>
              ))}
            </div>
            <p className="text-muted-foreground text-xs leading-5">
              {vm
                ? t("由 VM 里的 gate 用上面的 Key 从设备取得官方安装物，可能要几分钟。VM 是全新的系统，缺省装 Codex 与 Claude Code；为某个工具选了订阅账号时会顺带勾上它。之后还能在这个工作空间的「工具配置」里增减。")
                : t("由主机上的 gate 安装，可能要几分钟。缺省不动主机上已装的工具；已装的工具在这里勾上只会关联，不重装。之后还能在这个工作空间的「工具配置」里增减。")}
            </p>
          </section>

          <GateAddressSelect
            value={gateBase}
            onChange={setGateBase}
            options={addresses.options}
            error={addresses.error}
            disabled={busy}
            fallbackHint={vm ? t("VM 经节点访问这个地址：装 gate、调模型都走它。") : t("主机上的 gate 用这个地址访问设备。")}
          />

          {error === null ? null : (
            <p role="alert" className="text-destructive text-sm">
              {error}
            </p>
          )}
          <DialogFooter>
            <Button type="button" variant="outline" disabled={busy} onClick={onClose}>
              {t("取消")}
            </Button>
            <Button type="submit" disabled={busy || name.trim() === ""} title={bad ?? undefined}>
              {busy ? <Loader2Icon className="animate-spin" /> : null}
              {busy ? t("正在校验…") : t("创建")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

// ---- 建立任务 ----

function stepLabel(step: api.WorkspaceJobStep, job: api.WorkspaceJob): string {
  switch (step.name) {
    case "vm":
      return t("建 VM");
    case "provision":
      return t("预置纳管");
    case "base":
      return t("准备主机：devd、git、tmux");
    case "devd":
      return t("安装 devd");
    case "deploy_key":
      return t("生成 deploy key");
    case "key":
      return t("建专属 Key");
    case "gate":
      return t("安装并配置 gate");
    case "tools":
      return t("安装开发工具");
    case "clone":
      return job.repo_url === undefined || job.repo_url === "" ? t("建工作空间目录") : t("克隆仓库");
    case "setup":
      return t("运行仓库的 setup.sh");
    case "finish":
      return t("写入工作空间");
    default:
      return step.name;
  }
}

function jobBadge(job: api.WorkspaceJob): { label: string; tone: "ok" | "warn" | "alert" | "none" } {
  switch (job.status) {
    case "running":
      return { label: t("建立中"), tone: "warn" };
    case "waiting":
      return { label: t("等你确认"), tone: "warn" };
    case "failed":
      return { label: job.interrupted === true ? t("已中断") : t("失败"), tone: "alert" };
    case "aborting":
      return { label: t("正在放弃"), tone: "warn" };
    case "aborted":
      return { label: t("已放弃"), tone: "none" };
    case "succeeded":
      return { label: t("已建成"), tone: "ok" };
  }
}

function StepIcon({ status }: { status: api.WorkspaceJobStep["status"] }): React.ReactElement {
  switch (status) {
    case "succeeded":
      return <CheckIcon className="text-signal-ok size-4 shrink-0" aria-hidden="true" />;
    case "running":
      return <Loader2Icon className="text-primary size-4 shrink-0 animate-spin" aria-hidden="true" />;
    case "waiting":
      return <HourglassIcon className="text-signal-alert size-4 shrink-0" aria-hidden="true" />;
    case "failed":
      return <CircleXIcon className="text-signal-danger size-4 shrink-0" aria-hidden="true" />;
    default:
      return <CircleDashedIcon className="text-muted-foreground size-4 shrink-0" aria-hidden="true" />;
  }
}

/** 还会自己往前走的任务（执行中、正在放弃）：只有它们挂陪等。等确认与失败的任务要等管理员动作。 */
function jobLive(job: api.WorkspaceJob): boolean {
  return job.status === "running" || job.status === "aborting";
}

/**
 * setup 一步（仓库的 .llmgate/setup.sh）建成后的结果要不要管理员留意：设备标了 warning 就按它；没标时按说明的开头认
 * （说明经设备本地化，认不出就当没事——说明本身照样显示在卡上、建成时照样提示一次）。
 */
function setupNeedsAttention(step: api.WorkspaceJobStep): boolean {
  return step.warning ?? (step.detail ?? "").startsWith(".llmgate/setup.sh 运行失败"); // i18n-ignore
}

/** 陪等出错后的退避：2 秒起、每次翻倍、封顶 60 秒；收到一帧即复位。 */
const WAIT_RETRY_MIN = 2_000;
const WAIT_RETRY_MAX = 60_000;

function sleep(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    const id = window.setTimeout(resolve, ms);
    signal.addEventListener("abort", () => {
      window.clearTimeout(id);
      resolve();
    }, { once: true });
  });
}

/**
 * 一个建立任务的卡片。只有 running / aborting 的任务按 revision 陪等 job/wait（30 秒一帧或有变化即回，出错指数退避）；
 * 等确认（waiting）与失败（failed，含设备重启后中断的）的任务用手上这一帧（清单读的或动作回的），不挂长连接，
 * 管理员点「已添加，继续」「重试」「放弃」后按动作回来的那一帧再决定挂不挂。清单重取带来更新的一帧（别处动过）时
 * 换上它。任务结束（建成或已放弃）或被收走时回调 onFinished（带最后一帧，被收走时没有），由页面重取一次清单。
 */
function JobCard({ initial, onFinished }: { initial: api.WorkspaceJob; onFinished: (id: string, final?: api.WorkspaceJob) => void }): React.ReactElement {
  const [job, setJob] = useState(initial);
  const [busy, setBusy] = useState<string | null>(null);
  // 陪等出错的原因（退避重试中）；null = 正常。
  const [waitError, setWaitError] = useState<string | null>(null);
  // 每加一次就按手上的状态重新决定挂不挂陪等（动作回来、换上清单里更新的一帧之后）。
  const [arm, setArm] = useState(0);
  const confirm = useConfirm();
  const revision = useRef(initial.revision);
  // 收起在途的陪等：动作之前先收，免得在途的旧帧盖掉动作回来的新帧。
  const stopWait = useRef<(() => void) | null>(null);
  const finished = useRef(onFinished);
  finished.current = onFinished;
  const jobID = initial.id;
  const live = jobLive(job);

  // 收下一帧：结束了交给页面，否则按它的状态重新决定挂不挂陪等。
  const accept = useRef((next: api.WorkspaceJob): void => {
    revision.current = next.revision;
    setJob(next);
    if (api.workspaceJobDone(next)) finished.current(next.id, next);
    else setArm((n) => n + 1);
  });

  // 清单重取带来更新的一帧（别的页面点过继续 / 重试 / 放弃）：换上它。
  useEffect(() => {
    if (initial.revision <= revision.current) return;
    stopWait.current?.();
    accept.current(initial);
  }, [initial]);

  // 陪等：只挂在 running / aborting 上，按任务 id 与 arm 重挂；清单重取带来的新对象不重启它。
  useEffect(() => {
    if (!live) return;
    const ctrl = new AbortController();
    let alive = true;
    const stop = (): void => {
      alive = false;
      ctrl.abort();
    };
    stopWait.current = stop;
    const loop = async (): Promise<void> => {
      let delay = WAIT_RETRY_MIN;
      while (alive) {
        try {
          const frame = await api.waitWorkspaceJob(jobID, revision.current, ctrl.signal);
          if (!alive) return;
          delay = WAIT_RETRY_MIN;
          setWaitError(null);
          revision.current = frame.job.revision;
          setJob(frame.job);
          if (api.workspaceJobDone(frame.job)) {
            finished.current(frame.job.id, frame.job);
            return;
          }
          // 停在等确认或失败上：收起，等管理员动作（live 随之变假，effect 不再挂）。
          if (!jobLive(frame.job)) return;
        } catch (err) {
          if (!alive || (err instanceof DOMException && err.name === "AbortError")) return;
          // 会话失效：交给全局的跳登录，不再重试。
          if (err instanceof api.ApiError && err.status === 401 && err.code === "unauthorized") return;
          // 任务已收走（建成十分钟后，或设备重启）：交给清单重取。
          if (err instanceof api.ApiError && err.status === 404) {
            finished.current(jobID);
            return;
          }
          setWaitError(api.errorMessage(err));
          await sleep(delay, ctrl.signal);
          delay = Math.min(delay * 2, WAIT_RETRY_MAX);
        }
      }
    };
    void loop();
    return () => {
      stop();
      if (stopWait.current === stop) stopWait.current = null;
    };
  }, [jobID, live, arm]);

  function act(name: string, fn: () => Promise<{ job: api.WorkspaceJob }>, done: string): void {
    stopWait.current?.();
    setBusy(name);
    fn().then(
      (r) => {
        setBusy(null);
        setWaitError(null);
        accept.current(r.job);
        toast(done);
      },
      (err: unknown) => {
        setBusy(null);
        toast.error(api.errorMessage(err));
        // 动作被拒多半是任务状态已经变了：重读一次，按读到的状态决定挂不挂陪等。
        api.getWorkspaceJob(jobID).then(
          (r) => accept.current(r.job),
          (readErr: unknown) => {
            if (readErr instanceof api.ApiError && readErr.status === 404) finished.current(jobID);
            else setArm((n) => n + 1);
          },
        );
      },
    );
  }

  const badge = jobBadge(job);
  const vm = job.placement === "vm";
  const cloneWaiting = job.status === "waiting" && job.steps.some((s) => s.name === "clone" && s.status === "waiting");
  // deploy key 一生成就给出来：可以趁装工具的时候先加进仓库、先确认，到克隆那一步就不再停下。
  const showDeployKey =
    job.git_auth === "deploy_key" && job.deploy_key !== undefined && job.deploy_key !== "" && !job.confirmed && !api.workspaceJobDone(job) && job.status !== "aborting" && job.abort_requested !== true;
  const canAbort = !api.workspaceJobDone(job) && job.status !== "aborting";
  // 放弃过的任务（放弃中途失败）只能再放弃，不能重试或继续。
  const canRetry = job.status === "failed" && job.interrupted !== true && job.abort_requested !== true;
  // 装工具与克隆都还没成功时可以改选开发工具（改完即重试）。
  const canEditTools = canRetry && !job.steps.some((s) => (s.name === "tools" || s.name === "clone") && s.status === "succeeded");
  const [editingTools, setEditingTools] = useState(false);
  // 任务级的错误（如「放弃未完成：…」）与失败那一步的原因不同时单独给出；已经含在某一步的原因里就不重复。
  const jobError = job.status === "failed" && job.error !== undefined && job.error !== "" ? job.error : null;
  const showJobError = jobError !== null && !job.steps.some((s) => s.status === "failed" && (s.error ?? "").includes(jobError));

  function abort(): void {
    void confirm({
      title: t("放弃建立 {name}？", { name: job.name }),
      body: vm
        ? <p>{t("停下任务，销毁已经建好的 VM 与它的盘，删除 VM 的主机行，归档已经建好的专属 Key。")}</p>
        : <p>{t("停下任务，归档已经建好的专属 Key；主机上已装的 gate 与开发工具保留。")}</p>,
      confirmText: vm ? t("放弃并销毁") : t("放弃"),
      danger: true,
    }).then((ok) => {
      if (ok) act("abort", () => api.abortWorkspaceJob(job.id), t("正在放弃建立 {name}", { name: job.name }));
    });
  }

  return (
    <Card className="relative gap-3 overflow-hidden px-5 py-4">
      <span aria-hidden="true" className={cn("absolute inset-x-0 top-0 h-0.5", toneBg(badge.tone))} />
      <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
        {vm ? <BoxesIcon className="text-muted-foreground size-4" /> : <ServerIcon className="text-muted-foreground size-4" />}
        <span className="text-sm font-semibold">{job.name}</span>
        {job.vm !== undefined ? (
          <span className="text-muted-foreground text-xs">{`${job.vm.vcpus} vCPU · ${fmtMiB(job.vm.memory_mib)} · ${job.vm.disk_gib} GiB`}</span>
        ) : vm || job.host_name === undefined || job.host_name === "" ? null : (
          <span className="text-muted-foreground text-xs">{job.host_name}</span>
        )}
        <DotBadge tone={badge.tone}>{badge.label}</DotBadge>
        <div className="ml-auto flex flex-wrap items-center gap-1.5">
          {canEditTools ? (
            <Button size="sm" variant="ghost" disabled={busy !== null} onClick={() => setEditingTools(true)}>
              <WrenchIcon />
              {t("改选开发工具")}
            </Button>
          ) : null}
          {canRetry ? (
            <Button size="sm" variant="outline" disabled={busy !== null} onClick={() => act("retry", () => api.retryWorkspaceJob(job.id), t("正在重试失败的那一步"))}>
              {busy === "retry" ? <Loader2Icon className="animate-spin" /> : null}
              {t("重试")}
            </Button>
          ) : null}
          {canAbort ? (
            <Button size="sm" variant="ghost" className="text-destructive hover:text-destructive" disabled={busy !== null} onClick={abort}>
              {busy === "abort" ? <Loader2Icon className="animate-spin" /> : null}
              {vm ? t("放弃并销毁") : t("放弃")}
            </Button>
          ) : null}
        </div>
      </div>
      <ol className="flex min-w-0 flex-col gap-1.5">
        {job.steps.map((step) => {
          const detail = step.detail !== undefined && step.detail !== "" ? step.detail : null;
          // 执行中的一步给进度说明；setup 一步完成后说明就是它的结果（脚本失败不挡建立），一直留着；其余完成了却标了
          // warning 的一步（直连主机没装上 tmux）同样留着说明。
          const setupDone = step.name === "setup" && step.status === "succeeded";
          const warned = step.name !== "setup" && step.status === "succeeded" && step.warning === true;
          const showDetail = detail !== null && (step.status === "running" || setupDone || warned);
          const alert = (setupDone && setupNeedsAttention(step)) || warned;
          return (
            <li key={step.name} className="flex min-w-0 items-start gap-2">
              <StepIcon status={step.status} />
              <div className="flex min-w-0 flex-1 flex-col gap-0.5">
                <span className={cn("text-sm leading-4", step.status === "pending" && "text-muted-foreground")}>{stepLabel(step, job)}</span>
                {showDetail ? <span className={cn("text-xs break-words", alert ? "text-signal-alert" : "text-muted-foreground")}>{detail}</span> : null}
                {step.status === "failed" && step.error !== undefined && step.error !== "" ? <span className="text-signal-danger text-xs break-words">{step.error}</span> : null}
              </div>
            </li>
          );
        })}
      </ol>
      {showDeployKey ? (
        <div className={cn("flex min-w-0 flex-col gap-2 rounded-md border px-3 py-2.5", cloneWaiting ? "bg-signal-alert/10 border-signal-alert/30" : "bg-muted/40")}>
          <p className="text-sm">{t("把这把公钥加成仓库的 Deploy key（要推送就勾写权限），然后点「已添加，继续」。")}</p>
          {cloneWaiting ? null : <p className="text-muted-foreground text-xs">{t("现在就可以加：先确认的话，到了克隆这一步就直接继续。")}</p>}
          {job.repo_url === undefined ? null : <code className="text-muted-foreground font-mono text-xs break-all">{job.repo_url}</code>}
          <code className="bg-background rounded-md border px-2 py-1.5 font-mono text-[11px] leading-4 break-all">{job.deploy_key}</code>
          <div className="flex flex-wrap items-center gap-2">
            <Button size="sm" variant="outline" onClick={() => copy(job.deploy_key ?? "", t("公钥已复制"))}>
              <CopyIcon />
              {t("复制公钥")}
            </Button>
            <Button size="sm" disabled={busy !== null} onClick={() => act("continue", () => api.continueWorkspaceJob(job.id), t("继续克隆仓库"))}>
              {busy === "continue" ? <Loader2Icon className="animate-spin" /> : null}
              {t("已添加，继续")}
            </Button>
          </div>
        </div>
      ) : null}
      {showJobError ? <p className="text-signal-danger text-xs break-words">{jobError}</p> : null}
      {job.interrupted === true ? (
        <p className="text-muted-foreground text-xs">{t("设备重启，建立任务已中断：只能放弃并销毁这台 VM，再重新建立。")}</p>
      ) : null}
      {waitError === null ? null : <p className="text-muted-foreground text-xs break-words">{t("暂时读不到任务进度，稍后自动重试：{error}", { error: waitError })}</p>}
      {editingTools ? (
        <JobToolsDialog
          job={job}
          onClose={() => setEditingTools(false)}
          onSave={(tools) => {
            setEditingTools(false);
            act("retry", () => api.retryWorkspaceJob(job.id, tools), tools.length === 0 ? t("已去掉全部开发工具，正在重试") : t("已改选开发工具，正在重试"));
          }}
        />
      ) : null}
    </Card>
  );
}

/** 失败的建立任务改选要经 gate 装的开发工具：保存即重试，已装好的工具留在主机上。 */
function JobToolsDialog({ job, onClose, onSave }: { job: api.WorkspaceJob; onClose: () => void; onSave: (tools: api.DevTool[]) => void }): React.ReactElement {
  const [chosen, setChosen] = useState<Set<string>>(() => new Set(job.tools));
  function toggle(tool: api.DevTool, on: boolean): void {
    setChosen((cur) => {
      const next = new Set(cur);
      if (on) next.add(tool);
      else next.delete(tool);
      return next;
    });
  }
  function submit(event: React.FormEvent): void {
    event.preventDefault();
    onSave(api.DEV_TOOLS.map((d) => d.id).filter((id) => chosen.has(id)));
  }
  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent>
        <form className="flex flex-col gap-4" onSubmit={submit}>
          <DialogHeader>
            <DialogTitle>{t("改选开发工具：{name}", { name: job.name })}</DialogTitle>
          </DialogHeader>
          <div className="grid grid-cols-2 gap-x-4 gap-y-1.5 sm:grid-cols-4">
            {api.DEV_TOOLS.map((tool) => (
              <label key={tool.id} className="flex items-center gap-2 text-sm">
                <Checkbox checked={chosen.has(tool.id)} onCheckedChange={(c) => toggle(tool.id, c === true)} />
                <span className="truncate">{tool.label}</span>
              </label>
            ))}
          </div>
          <p className="text-muted-foreground text-xs leading-5">
            {t("保存后从失败的那一步重试。去掉的工具不再由这个任务安装，主机上已经装好或自行安装的照旧可用；之后还能在这个工作空间的「工具配置」里增减。")}
          </p>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose}>
              {t("取消")}
            </Button>
            <Button type="submit">{t("保存并重试")}</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

/** 建成时仓库的 .llmgate/setup.sh 没跑成功：提醒卡，留到管理员点「知道了」（setup 一步照样算完成，不挡建立）。 */
interface SetupNotice {
  id: string;
  name: string;
  detail: string;
}

function SetupNoticeCard({ notice, onDismiss }: { notice: SetupNotice; onDismiss: () => void }): React.ReactElement {
  return (
    <Card className="relative gap-2 overflow-hidden px-5 py-4">
      <span aria-hidden="true" className={cn("absolute inset-x-0 top-0 h-0.5", toneBg("alert"))} />
      <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
        <BoxesIcon className="text-muted-foreground size-4" />
        <span className="text-sm font-semibold">{notice.name}</span>
        <DotBadge tone="ok">{t("已建成")}</DotBadge>
        <div className="ml-auto flex flex-wrap items-center gap-1.5">
          <Button size="sm" variant="outline" onClick={() => navigate("/workspace", { search: `?id=${notice.id}` })}>
            {t("打开")}
            <ArrowRightIcon />
          </Button>
          <Button size="sm" variant="ghost" onClick={onDismiss}>
            {t("知道了")}
          </Button>
        </div>
      </div>
      <p className="text-sm">{t("工作空间已建成，但仓库的 .llmgate/setup.sh 没有跑成功：项目要的系统依赖可能没装上。")}</p>
      <p className="text-signal-alert text-xs break-words">{notice.detail}</p>
      <p className="text-muted-foreground text-xs">
        {tx("修好仓库里的脚本后，在 VM 里运行 <c>sudo rm /var/lib/llmgate-vm/setup.done && sudo systemctl start llmgate-vm-setup.service</c> 重跑。", { c: (s) => <code className="font-mono">{s}</code> })}
      </p>
    </Card>
  );
}

// ---- 删除 ----

function RepoCheckList({ check }: { check: api.WorkspaceDeleteCheck }): React.ReactElement {
  if (!check.exists) return <p className="text-muted-foreground text-xs">{t("主机上已经没有工作空间目录。")}</p>;
  const dirty = check.repos.filter((r) => r.dirty > 0 || (r.unpushed ?? []).length > 0 || r.stashes > 0);
  if (check.repos.length === 0) return <p className="text-muted-foreground text-xs">{t("工作空间目录不是 git 仓库。")}</p>;
  if (dirty.length === 0) return <p className="text-signal-ok text-xs">{t("没有未提交的改动、未推送的分支或 stash。")}</p>;
  return (
    <ul className="flex min-w-0 flex-col gap-1.5">
      {dirty.map((r) => (
        <li key={r.path} className="bg-signal-alert/10 border-signal-alert/30 flex min-w-0 flex-col gap-0.5 rounded-md border px-2.5 py-1.5 text-xs">
          <span className="flex min-w-0 items-center gap-1.5">
            <code className="min-w-0 font-mono break-all">{r.path}</code>
            {r.worktree ? <Badge variant="outline" className="shrink-0">worktree</Badge> : null}
          </span>
          <span className="flex flex-wrap gap-x-3">
            {r.dirty > 0 ? <span>{t("{n} 处未提交的改动", { n: r.dirty })}</span> : null}
            {r.stashes > 0 ? <span>{t("{n} 个 stash", { n: r.stashes })}</span> : null}
            {(r.unpushed ?? []).length > 0 ? <span>{tx("未推送：<c>{branches}</c>", { branches: (r.unpushed ?? []).join(", "), c: (s) => <code className="font-mono">{s}</code> })}</span> : null}
          </span>
        </li>
      ))}
    </ul>
  );
}

function DeleteDialog({ ws, onClose, onDone }: { ws: api.Workspace; onClose: () => void; onDone: () => void }): React.ReactElement {
  const onDevice = ws.kind === "studio" && ws.host_id === 0;
  const vm = ws.vm !== undefined;
  // 「同时删除主机上的目录」的缺省：创作空间与没有仓库的开发空间，目录里只有设备落成的内容，缺省勾上——
  // 留下的目录会挡住同名重建；克隆了仓库的可能有未提交的改动，缺省不勾。
  const [removeDir, setRemoveDir] = useState(ws.kind === "studio" || ws.repo_url === undefined);
  const hasKey = ws.key_id !== undefined && ws.key_id !== 0;
  const [archiveKey, setArchiveKey] = useState(true);
  const [check, setCheck] = useState<{ check: api.WorkspaceDeleteCheck | null; error: string | null } | null>(onDevice ? null : { check: null, error: null });
  // VM 节点够不着时：给「仍然删除」（只删设备侧记录，节点上的 VM 由管理员手工清理）。
  const [unreachable, setUnreachable] = useState(false);
  // 防误删：输入框里逐字打出这句短语，删除键才可点（回车也才生效）；短语随界面语言走同一个 t()。
  const phrase = t("确认删除");
  const [typed, setTyped] = useState("");
  const armed = typed.trim() === phrase;
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  // 删除前检查：打开时读一次。
  useEffect(() => {
    if (onDevice) return;
    let alive = true;
    api.workspaceDeleteCheck(ws.id).then(
      (r) => {
        if (alive) setCheck({ check: r.check, error: null });
      },
      (err: unknown) => {
        if (alive) setCheck({ check: null, error: api.errorMessage(err) });
      },
    );
    return () => {
      alive = false;
    };
  }, [ws.id, onDevice]);

  function remove(force: boolean): void {
    setBusy(true);
    setError(null);
    api.deleteWorkspace(ws.id, { remove_dir: vm ? false : removeDir, archive_key: vm || (hasKey && archiveKey), force }).then(
      () => {
        toast(t("工作空间已删除"));
        onDone();
        onClose();
      },
      (err: unknown) => {
        setBusy(false);
        setError(api.errorMessage(err));
        if (vm && err instanceof api.ApiError && (err.code === "host_unreachable" || err.status === 502 || err.status === 503 || err.status === 504)) setUnreachable(true);
      },
    );
  }

  function submit(event: React.FormEvent): void {
    event.preventDefault();
    if (!armed || busy) return;
    remove(false);
  }

  const dirLabel = ws.path;
  return (
    <Dialog open onOpenChange={(open) => { if (!open && !busy) onClose(); }}>
      <DialogContent>
        <form className="flex min-w-0 flex-col gap-4" onSubmit={submit}>
          <DialogHeader>
            <DialogTitle>{t("删除工作空间 {name}？", { name: ws.name })}</DialogTitle>
          </DialogHeader>
          {check === null ? null : (
            <section className="flex min-w-0 flex-col gap-1.5">
              <span className="text-xs font-medium">{t("删除前检查")}</span>
              {check.error !== null ? (
                <p className="text-signal-alert text-xs">{check.error}</p>
              ) : check.check === null ? (
                <p className="text-muted-foreground flex items-center gap-1.5 text-xs">
                  <Loader2Icon className="size-3 animate-spin" />
                  {t("正在检查未提交的改动、未推送的分支与 stash…")}
                </p>
              ) : (
                <RepoCheckList check={check.check} />
              )}
            </section>
          )}
          {onDevice ? (
            <p className="text-sm">{t("删除这个创作工作空间的全部对话，并删除设备上的目录 {path} 及其中的素材与生成结果（不可恢复）。", { path: ws.path })}</p>
          ) : vm ? (
            <>
              <p className="text-sm">
                {t("停下并销毁 Firecracker 节点 {node} 上的 VM {vm} 及它的系统盘与数据盘：~/workspace、登录与配置一并删除，不可恢复。", { node: ws.vm?.node_name ?? "", vm: ws.vm?.id ?? "" })}
              </p>
              {hasKey ? <p className="text-muted-foreground text-sm">{t("专属 Key「{label}」随之归档：凭据作废，用量历史保留。", { label: ws.key_label ?? String(ws.key_id ?? "") })}</p> : null}
              {ws.kind === "project" ? <p className="text-muted-foreground text-sm">{t("任务编排随之结束：主对话、编排与执行对话的进程关闭，任务、需求池与编排设置一并删除。")}</p> : null}
              {ws.kind === "studio" ? <p className="text-muted-foreground text-sm">{t("创作工作空间的全部对话与设备上的缩略图缓存一并删除。")}</p> : null}
            </>
          ) : ws.kind === "studio" ? (
            <>
              <p className="text-sm">{t("删除这个创作工作空间的全部对话与设备上的缩略图缓存。不删主机上的目录时，要等目录清掉才能在这台主机上再建。")}</p>
              <label className="flex items-center gap-2 text-sm">
                <Checkbox checked={removeDir} disabled={busy} onCheckedChange={(c) => setRemoveDir(c === true)} />
                <span>{t("同时删除主机上的目录 {path}（不可恢复）", { path: dirLabel })}</span>
              </label>
            </>
          ) : (
            <>
              <p className="text-sm">{ws.repo_url === undefined ? t("从设备上删除这条记录。不删主机上的目录时，要等目录清掉才能在这台主机上再建。") : t("从设备上删除这条记录；克隆的仓库缺省保留在主机上，勾选下面一项才会连目录一起删。")}</p>
              {ws.kind === "project" ? (
                <p className="text-muted-foreground text-sm">{t("任务编排随之结束：主对话、编排与执行对话的进程关闭，任务、需求池与编排设置一并删除，并尽力删掉任务在主机上建的 worktree 与分支。")}</p>
              ) : null}
              <label className="flex items-center gap-2 text-sm">
                <Checkbox checked={removeDir} disabled={busy} onCheckedChange={(c) => setRemoveDir(c === true)} />
                <span>{ws.legacy ? t("同时删除主机上的目录 {path}（不可恢复）", { path: dirLabel }) : t("同时删除主机上的 ~/workspace 与任务 worktree（不可恢复）")}</span>
              </label>
            </>
          )}
          {!vm && !onDevice && hasKey ? (
            <label className="flex items-center gap-2 text-sm">
              <Checkbox checked={archiveKey} disabled={busy} onCheckedChange={(c) => setArchiveKey(c === true)} />
              <span>{t("归档专属 Key「{label}」（凭据作废，主机上的 gate 随之不能再用它）", { label: ws.key_label ?? String(ws.key_id ?? "") })}</span>
            </label>
          ) : null}
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="workspace-delete-confirm">{tx("为防误操作，请输入 {phrase}", { phrase: <strong className="font-semibold">{phrase}</strong> })}</Label>
            <Input id="workspace-delete-confirm" value={typed} disabled={busy} autoFocus autoComplete="off" spellCheck={false} onChange={(e) => setTyped(e.target.value)} />
          </div>
          {error === null ? null : (
            <p role="alert" className="text-destructive text-sm">
              {error}
            </p>
          )}
          {unreachable ? (
            <p className="text-muted-foreground text-xs">{t("节点够不着时可以只删设备上的记录：节点上的 VM、单元与盘要你之后在节点上手工清理。")}</p>
          ) : null}
          <DialogFooter>
            <Button type="button" variant="outline" disabled={busy} onClick={onClose}>
              {t("取消")}
            </Button>
            {unreachable ? (
              <Button type="button" variant="destructive" disabled={busy || !armed} onClick={() => remove(true)}>
                {t("仍然删除（节点上的 VM 需手工清理）")}
              </Button>
            ) : null}
            <Button type="submit" variant="destructive" disabled={busy || !armed}>
              {busy ? <Loader2Icon className="animate-spin" /> : null}
              {t("删除")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

// ---- VM：改规格 ----

/**
 * VM 的单元在跑或正在起停：改规格要先停机。已停止、失败与状态未知都放行，交给设备判断（vmd 只要单元没在跑就收）。
 */
function vmUp(state: string): boolean {
  return state === "running" || state === "starting" || state === "stopping";
}

function ResizeDialog({ ws, onClose, onDone }: { ws: api.Workspace; onClose: () => void; onDone: () => void }): React.ReactElement {
  const cur = ws.vm;
  const [vcpus, setVcpus] = useState(String(cur?.vcpus ?? api.VM_SPEC.vcpus.def));
  const [memGiB, setMemGiB] = useState(String(Math.round((cur?.memory_mib ?? api.VM_SPEC.memoryGiB.def * 1024) / 1024)));
  const [diskGiB, setDiskGiB] = useState(String(cur?.disk_gib ?? api.VM_SPEC.diskGiB.def));
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const up = cur !== undefined && vmUp(cur.state);

  function submit(event: React.FormEvent): void {
    event.preventDefault();
    if (cur === undefined) return;
    const c = Number(vcpus);
    const m = Number(memGiB) * 1024;
    const d = Number(diskGiB);
    if (!Number.isInteger(c) || !Number.isInteger(Number(memGiB)) || !Number.isInteger(d)) {
      setError(t("规格须是整数"));
      return;
    }
    if (d < cur.disk_gib) {
      setError(t("数据盘只能扩大，不能缩小"));
      return;
    }
    const body: { vcpus?: number; memory_mib?: number; disk_gib?: number } = {};
    if (c !== cur.vcpus) body.vcpus = c;
    if (m !== cur.memory_mib) body.memory_mib = m;
    if (d !== cur.disk_gib) body.disk_gib = d;
    if (Object.keys(body).length === 0) {
      onClose();
      return;
    }
    setBusy(true);
    setError(null);
    api.workspaceVMAction(ws.id, "resize", body).then(
      () => {
        toast(t("规格已修改，下次启动生效"));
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
        <form className="flex min-w-0 flex-col gap-4" onSubmit={submit}>
          <DialogHeader>
            <DialogTitle>{t("改规格 · {name}", { name: ws.name })}</DialogTitle>
          </DialogHeader>
          {up ? <p className="text-signal-alert text-sm">{t("改规格要先停机：请先停止这台 VM。")}</p> : null}
          <div className="grid grid-cols-3 gap-3">
            <SpecInput id="resize-vcpus" label="vCPU" value={vcpus} onChange={setVcpus} min={api.VM_SPEC.vcpus.min} max={api.VM_SPEC.vcpus.max} unit={t("个")} disabled={busy} />
            <SpecInput id="resize-mem" label={t("内存")} value={memGiB} onChange={setMemGiB} min={api.VM_SPEC.memoryGiB.min} max={api.VM_SPEC.memoryGiB.max} unit="GiB" disabled={busy} />
            <SpecInput id="resize-disk" label={t("数据盘")} value={diskGiB} onChange={setDiskGiB} min={cur?.disk_gib ?? api.VM_SPEC.diskGiB.min} max={api.VM_SPEC.diskGiB.max} unit="GiB" disabled={busy} />
          </div>
          <p className="text-muted-foreground text-xs">{t("数据盘只能扩大，启动时自动扩容文件系统；内存不超卖，节点放不下会拒绝。")}</p>
          {error === null ? null : (
            <p role="alert" className="text-destructive text-sm">
              {error}
            </p>
          )}
          <DialogFooter>
            <Button type="button" variant="outline" disabled={busy} onClick={onClose}>
              {t("取消")}
            </Button>
            <Button type="submit" disabled={busy || up}>
              {busy ? <Loader2Icon className="animate-spin" /> : null}
              {t("保存")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

/** 一行待存的路由（端口先按输入框里的文字留着，提交时再校验）。 */
interface RouteDraft {
  key: number;
  host: string;
  port: string;
}

/**
 * VM 工作空间的「HTTP 入口」：发布到这台 VM 的域名。节点上的 HTTP 入口按 Host 把收到的明文 HTTP 转给 VM 里的端口；
 * 域名解析或前置代理把这些域名指到节点，HTTPS 与证书由前置代理负责。整份保存，域名在整台设备内不能重复。
 */
function HTTPRoutesDialog({ ws, onClose, onDone }: { ws: api.Workspace; onClose: () => void; onDone: () => void }): React.ReactElement {
  const vm = ws.vm;
  const nextKey = useRef(0);
  const draft = (host: string, port: string): RouteDraft => ({ key: nextKey.current++, host, port });
  const [rows, setRows] = useState<RouteDraft[]>(() => {
    const cur = vm?.http_routes ?? [];
    return cur.length === 0 ? [draft("", "")] : cur.map((r) => draft(r.host, String(r.port)));
  });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const node = vm === undefined ? "" : vm.node_name === "" ? vm.node_address : vm.node_name;

  function update(key: number, patch: Partial<RouteDraft>): void {
    setRows((cur) => cur.map((r) => (r.key === key ? { ...r, ...patch } : r)));
  }

  function submit(event: React.FormEvent): void {
    event.preventDefault();
    const routes: api.HTTPRoute[] = [];
    for (const r of rows) {
      const host = r.host.trim();
      if (host === "" && r.port.trim() === "") continue;
      const port = Number(r.port);
      if (host === "") {
        setError(t("请填写域名"));
        return;
      }
      if (!Number.isInteger(port) || port < 1 || port > 65535) {
        setError(t("{host} 的端口须是 1–65535 之间的整数", { host }));
        return;
      }
      routes.push({ host, port });
    }
    setBusy(true);
    setError(null);
    api.putWorkspaceHTTPRoutes(ws.id, routes).then(
      (res) => {
        const problem = routes.length === 0 ? null : ingressProblem(res.ingress);
        if (problem === null) toast(routes.length === 0 ? t("已撤下全部域名") : t("域名已发布"));
        else toast.warning(t("域名已保存，但节点的 HTTP 入口没起来"), { description: problem });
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
        <form className="flex min-w-0 flex-col gap-4" onSubmit={submit}>
          <DialogHeader>
            <DialogTitle>{t("HTTP 入口 · {name}", { name: ws.name })}</DialogTitle>
          </DialogHeader>
          <p className="text-muted-foreground text-sm">
            {tx("节点 <b>{node}</b> 的 HTTP 入口按域名把请求转给这台 VM 里的端口。请把这些域名经 DNS 或前置代理指到节点 <c>{address}</c>（前置代理须保留原始 Host）；HTTPS 与证书由前置代理负责。", {
              node,
              address: vm?.node_address ?? "",
              b: (v) => <span className="text-foreground font-medium">{v}</span>,
              c: (v) => <code className="text-foreground font-mono">{v}</code>,
            })}
          </p>
          <div className="flex min-w-0 flex-col gap-2">
            <div className="text-muted-foreground grid grid-cols-[minmax(0,1fr)_6.5rem_2rem] gap-2 text-xs">
              <span>{t("域名")}</span>
              <span>{t("VM 里的端口")}</span>
              <span />
            </div>
            {rows.map((r, i) => (
              <div key={r.key} className="grid grid-cols-[minmax(0,1fr)_6.5rem_2rem] items-center gap-2">
                <Input
                  value={r.host}
                  disabled={busy}
                  autoComplete="off"
                  spellCheck={false}
                  placeholder="app.example.com"
                  aria-label={t("第 {n} 个域名", { n: i + 1 })}
                  className="min-w-0 font-mono"
                  onChange={(e) => update(r.key, { host: e.target.value })}
                />
                <Input
                  value={r.port}
                  disabled={busy}
                  inputMode="numeric"
                  placeholder="3000"
                  aria-label={t("第 {n} 个域名的端口", { n: i + 1 })}
                  className="font-mono"
                  onChange={(e) => update(r.key, { port: e.target.value })}
                />
                <Button
                  type="button"
                  size="icon-sm"
                  variant="ghost"
                  disabled={busy}
                  aria-label={t("删除第 {n} 个域名", { n: i + 1 })}
                  onClick={() => setRows((cur) => cur.filter((x) => x.key !== r.key))}
                >
                  <Trash2Icon />
                </Button>
              </div>
            ))}
            <div>
              <Button type="button" size="sm" variant="outline" disabled={busy || rows.length >= api.MAX_ROUTES_PER_VM} onClick={() => setRows((cur) => [...cur, draft("", "")])}>
                <PlusIcon />
                {t("添加域名")}
              </Button>
            </div>
          </div>
          <p className="text-muted-foreground text-xs">
            {t("只填完整域名（不带协议与端口，不支持泛域名），一台 VM 至多 {n} 个；端口是 VM 里开发服务器监听的端口，不能是 22。没有发布任何域名的节点不占 80 端口。", { n: api.MAX_ROUTES_PER_VM })}
          </p>
          {error === null ? null : (
            <p role="alert" className="text-destructive text-sm">
              {error}
            </p>
          )}
          <DialogFooter>
            <Button type="button" variant="outline" disabled={busy} onClick={onClose}>
              {t("取消")}
            </Button>
            <Button type="submit" disabled={busy}>
              {busy ? <Loader2Icon className="animate-spin" /> : null}
              {t("保存")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

// ---- 卡片 ----

// 工作空间会很多，卡片仍要一眼读出要紧的事：每列至少 20rem（主区 1200px 上三列），一张卡是页眉、几行带图标的读数与
// 底栏；读数全集在悬停详情与详情对话框里。
const GRID = "grid grid-cols-[repeat(auto-fill,minmax(min(100%,20rem),1fr))] gap-4";

/** 建立任务卡带步骤时间线，比工作空间卡片宽：单独一格网格，排在节内最前面。 */
const JOB_GRID = "grid grid-cols-[repeat(auto-fill,minmax(min(100%,22rem),1fr))] gap-4";

type VMRun = (ws: api.Workspace, action: api.WorkspaceVMAction, body?: { autostart?: boolean }) => void;

/** 卡片名称下面的类型：创作空间带上创作类型；有没有仓库看下面的读数行。 */
function kindTitle(ws: api.Workspace): string {
  if (ws.kind === "studio") return ws.template_name === undefined ? t("创作工作空间") : t("创作工作空间 · {type}", { type: ws.template_name });
  return ws.kind === "project" ? t("项目工作空间") : t("开发工作空间");
}

function kindLabel(ws: api.Workspace): string {
  const hasRepo = ws.repo_url !== undefined;
  if (ws.kind === "studio") return kindTitle(ws);
  if (ws.kind === "project") return hasRepo ? t("项目工作空间 · Git 仓库") : t("项目工作空间 · 空目录");
  return hasRepo ? t("开发工作空间 · Git 仓库") : t("开发工作空间 · 空目录");
}

/** 能不能打开：设备上的存量创作空间、devd 可用的主机，以及 VM（没在跑时打开页给「启动」按钮，不自动启动）。 */
function canOpenWorkspace(ws: api.Workspace): boolean {
  return (ws.kind === "studio" && ws.host_id === 0) || ws.host_ready || ws.vm !== undefined;
}

/** 打开工作空间（当前窗口，站内跳转）。 */
function openWorkspace(ws: api.Workspace): void {
  navigate("/workspace", { search: `?id=${ws.id}` });
}

/** 指向工作空间页的链接被点：左键单击走站内跳转，中键、右键与带修饰键的点击交回浏览器（新标签页等），与 lib/router.tsx 的 Link 同一判据。 */
function followWorkspaceLink(e: React.MouseEvent<HTMLAnchorElement>, ws: api.Workspace): void {
  if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
  e.preventDefault();
  openWorkspace(ws);
}

function gitAuthText(ws: api.Workspace): string {
  if (ws.git_auth === "host" && ws.credential_label !== undefined) return ws.credential_label;
  if (ws.git_auth === "token" && ws.credential_label !== undefined) return `${gitAuthLabel(ws.git_auth)} · ${ws.credential_label}`;
  return gitAuthLabel(ws.git_auth);
}

/**
 * 卡片上的 devd 读数：沿用主机卡片的判定（未安装 / 异常 / 版本不一致 / 已安装）；VM 没在跑时连不上 devd，行里的
 * 状态只是上一次的读数，直接说 VM 未运行。stale = 徽标是「版本不一致」，点它确认后就地更新（DevdUpdateBadge）。
 */
function devdFact(ws: api.Workspace, daemonVersion: string | undefined): { label: string; tone: Tone; title: string | undefined; stale: boolean } {
  const devd = ws.devd;
  if (ws.vm !== undefined && ws.vm.state !== "running") return { label: t("VM 未运行"), tone: "none", title: devd?.version, stale: false };
  const badge = devdBadge(devd, daemonVersion);
  const stale = devd !== undefined && devd.status === "ready" && staleDaemon(devd, daemonVersion);
  const title =
    devd === undefined
      ? t("这台主机上还没有 devd：请在「工具配置」里安装。")
      : devd.status !== "ready"
        ? devd.last_error
        : devd.version;
  return { ...badge, title, stale };
}

/**
 * 「版本不一致」的 devd 徽标做成按钮：徽标上是读数与刷新图标，不弹悬停说明；点它先确认（对话框里写明两边的版本与会
 * 做什么），再就地更新 devd（与主机上的 gate）；更新中转圈。
 */
function DevdUpdateBadge({ ws, label, daemonVersion, busy, onUpdate }: {
  ws: api.Workspace;
  label: string;
  daemonVersion: string | undefined;
  busy: boolean;
  onUpdate: () => void;
}): React.ReactElement {
  const confirm = useConfirm();
  function ask(): void {
    void confirm({
      title: t("更新 {name} 的 devd？", { name: ws.name }),
      body: t("主机上是 {have}，本固件内嵌 {want}，两边对不上时工作空间可能打不开。会就地重装 devd；主机上装了 gate 且版本不一致的，一并升级。", {
        have: ws.devd?.version ?? "",
        want: daemonVersion ?? "",
      }),
      confirmText: t("更新 devd"),
    }).then((ok) => {
      if (ok) onUpdate();
    });
  }
  return (
    <button
      type="button"
      disabled={busy}
      onClick={ask}
      aria-label={busy ? t("更新中…") : label}
      className="min-w-0 rounded-full outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50 disabled:cursor-progress"
    >
      <DotBadge tone="warn" className={cn("bg-background max-w-full cursor-pointer px-2 py-0 text-[11px] leading-5", !busy && "hover:bg-accent hover:text-accent-foreground")}>
        <span className="truncate">{busy ? t("更新中…") : label}</span>
        {busy ? <Loader2Icon className="animate-spin" /> : <RefreshCwIcon />}
      </DotBadge>
    </button>
  );
}

/** 状态读数：一枚状态灯加文字（不套徽标框）。 */
function StatusDot({ tone, children, className }: { tone: Tone; children: React.ReactNode; className?: string }): React.ReactElement {
  return (
    <span className={cn("inline-flex min-w-0 items-center gap-1.5", className)}>
      <span aria-hidden="true" className={cn("size-1.5 shrink-0 rounded-full", toneBg(tone))} />
      <span className="truncate">{children}</span>
    </span>
  );
}

/** 卡片里的一行读数：前面一枚图标，后面的文字各自截断（全文在悬停详情里）。 */
function CardFact({ icon, children }: { icon: React.ReactElement; children: React.ReactNode }): React.ReactElement {
  return (
    <div className="flex min-w-0 items-center gap-2 text-xs leading-5">
      <span aria-hidden="true" className="text-muted-foreground flex shrink-0 [&>svg]:size-3.5">
        {icon}
      </span>
      {children}
    </div>
  );
}

/** VM 规格的一项：图标代替「内存」「磁盘」这类标签，三项排一行。 */
function SpecItem({ icon, children }: { icon: React.ReactElement; children: React.ReactNode }): React.ReactElement {
  return (
    <span className="inline-flex shrink-0 items-center gap-1">
      <span aria-hidden="true" className="text-muted-foreground flex [&>svg]:size-3.5">
        {icon}
      </span>
      {children}
    </span>
  );
}

/** 详情里的一行读数：标签一列、值一列（长值折行、不截断）；给了 copyValue 就在值后面放复制按钮（只在详情对话框里）。 */
function FactRow({ label, children, copyValue, mono = false }: { label: string; children: React.ReactNode; copyValue?: string | undefined; mono?: boolean }): React.ReactElement {
  return (
    <>
      <dt className="text-muted-foreground whitespace-nowrap">{label}</dt>
      <dd className={cn("min-w-0", mono ? "font-mono break-all" : "break-words")}>
        {children}
        {copyValue === undefined || copyValue === "" ? null : (
          <Button
            size="icon-xs"
            variant="ghost"
            className="text-muted-foreground hover:text-foreground -my-1 ml-1 align-middle"
            title={t("复制")}
            aria-label={t("复制{label}", { label })}
            onClick={() => copy(copyValue, t("已复制"))}
          >
            <CopyIcon />
          </Button>
        )}
      </dd>
    </>
  );
}

/** 一个工作空间的全部读数（详情对话框）：长值旁放复制按钮。 */
function WorkspaceFacts({ ws, daemonVersion, className }: { ws: api.Workspace; daemonVersion: string | undefined; className?: string }): React.ReactElement {
  const vm = ws.vm;
  const state = vm === undefined ? null : vmStateBadge(vm.state);
  const devd = ws.host_id === 0 ? null : devdFact(ws, daemonVersion);
  const routes = vm?.http_routes ?? [];
  // devd 的补充说明：没装、异常的原因，或版本不一致时固件内嵌的是哪一版；VM 没在跑时读数是旧的，不说。
  const devdNote =
    devd === null || (vm !== undefined && vm.state !== "running")
      ? undefined
      : ws.devd === undefined || ws.devd.status !== "ready"
        ? devd.title
        : devd.stale
          ? t("本固件内嵌 {want}", { want: daemonVersion ?? "" })
          : undefined;
  return (
    <dl className={cn("grid grid-cols-[auto_minmax(0,1fr)] items-baseline gap-x-3 gap-y-1.5", className)}>
      {vm !== undefined ? (
        <FactRow label={t("节点")}>
          {hostTitle({ name: vm.node_name, address: vm.node_address })}
          {vm.node_name === "" ? null : <span className="text-muted-foreground ml-1.5 font-mono">{vm.node_address}</span>}
        </FactRow>
      ) : ws.host_id === 0 ? (
        <FactRow label={t("位置")}>{t("本设备")}</FactRow>
      ) : (
        <FactRow label={t("主机")}>
          {hostTitle({ name: ws.host_name, address: ws.host_address })}
          {ws.host_name === "" ? null : <span className="text-muted-foreground ml-1.5 font-mono">{ws.host_address}</span>}
        </FactRow>
      )}
      {vm === undefined || state === null ? null : (
        <>
          <FactRow label={t("VM 状态")}>
            <StatusDot tone={state.tone}>{state.label}</StatusDot>
          </FactRow>
          <FactRow label={t("规格")}>{`${vm.vcpus} vCPU · ${fmtMiB(vm.memory_mib)} · ${vm.disk_gib} GiB`}</FactRow>
          <FactRow label="IP" mono copyValue={vm.ip}>
            {vm.ip === "" ? "—" : vm.ip}
          </FactRow>
          <FactRow label={t("镜像")} mono>
            {vm.image_version ?? "—"}
          </FactRow>
          <FactRow label={t("自动启动")}>{vm.autostart ? t("节点重启后自动启动") : t("不自动启动")}</FactRow>
          {routes.length === 0 ? null : (
            <FactRow label={t("HTTP 入口")} mono>
              {routes.map((r) => (
                <span key={r.host} className="block">{`${r.host} → ${r.port}`}</span>
              ))}
            </FactRow>
          )}
          {vm.ssh_jump === undefined || vm.ssh_jump === "" ? null : (
            <FactRow label={t("SSH 登录")} mono copyValue={vm.ssh_jump}>
              {vm.ssh_jump}
            </FactRow>
          )}
        </>
      )}
      {ws.repo_url === undefined ? null : (
        <>
          <FactRow label={t("仓库")} mono copyValue={ws.repo_url}>
            {ws.repo_url}
          </FactRow>
          <FactRow label={t("分支")}>{ws.branch === undefined ? <span className="text-muted-foreground">{t("默认分支")}</span> : <span className="font-mono">{ws.branch}</span>}</FactRow>
          <FactRow label={t("git 凭据")}>
            {gitAuthText(ws)}
            {ws.git_deploy_pub === undefined || ws.git_deploy_pub === "" ? null : (
              <Button
                size="icon-xs"
                variant="ghost"
                className="text-muted-foreground hover:text-foreground -my-1 ml-1 align-middle"
                title={t("复制 deploy key 公钥")}
                aria-label={t("复制 deploy key 公钥")}
                onClick={() => copy(ws.git_deploy_pub ?? "", t("公钥已复制"))}
              >
                <CopyIcon />
              </Button>
            )}
          </FactRow>
        </>
      )}
      {devd === null ? null : (
        <FactRow label="devd">
          <StatusDot tone={devd.tone}>{devd.label}</StatusDot>
          {ws.devd?.version === undefined || ws.devd.version === "" ? null : <span className="text-muted-foreground ml-1.5 font-mono">{ws.devd.version}</span>}
          {devdNote === undefined || devdNote === "" ? null : <span className={cn("block", devd.tone === "alert" ? "text-signal-danger" : "text-muted-foreground")}>{devdNote}</span>}
        </FactRow>
      )}
      {ws.key_id === undefined || ws.key_id === 0 ? null : <FactRow label={t("专属 Key")}>{ws.key_label ?? `#${ws.key_id}`}</FactRow>}
      <FactRow label={t("路径")} mono copyValue={ws.path}>
        {ws.path}
      </FactRow>
      <FactRow label={t("创建于")}>{fmtTime(ws.created_at)}</FactRow>
      {ws.legacy ? <FactRow label={t("旧式")}>{t("存量布局：落在 ~/workspaces/<名称>，同一台主机上可以有多个；照常可用，不再新建")}</FactRow> : null}
      {vm?.last_error === undefined || vm.last_error === "" ? null : (
        <FactRow label={t("最近错误")}>
          <span className="text-signal-danger">{vm.last_error}</span>
        </FactRow>
      )}
      {canOpenWorkspace(ws) ? null : (
        <FactRow label={t("打开")}>
          <span className="text-signal-alert">{t("这台主机的 devd 当前不可用：请在「工具配置」里安装或检查。")}</span>
        </FactRow>
      )}
    </dl>
  );
}

/** 详情对话框（卡片底栏的「详情」，打不开的卡片点卡片空白处也是它）：全部读数，长值可复制；纯查看，点遮罩即关。 */
function DetailsDialog({ ws, daemonVersion, onClose, onTools }: { ws: api.Workspace; daemonVersion: string | undefined; onClose: () => void; onTools: () => void }): React.ReactElement {
  const canOpen = canOpenWorkspace(ws);
  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent closeOnOutsideClick className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle className="flex min-w-0 items-center gap-2">
            <span className="truncate">{ws.name}</span>
            {ws.legacy ? <Badge variant="outline" className="shrink-0 font-normal">{t("旧式")}</Badge> : null}
          </DialogTitle>
          <DialogDescription>{kindLabel(ws)}</DialogDescription>
        </DialogHeader>
        <WorkspaceFacts ws={ws} daemonVersion={daemonVersion} className="text-sm" />
        <DialogFooter>
          {ws.host_id === 0 ? null : (
            <Button variant="outline" onClick={onTools}>
              <WrenchIcon />
              {t("工具配置")}
            </Button>
          )}
          <Button disabled={!canOpen} onClick={() => openWorkspace(ws)}>
            {t("打开")}
            <ArrowRightIcon />
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/**
 * 卡片右上角的「⋯」菜单，按用途分组：工具配置；复制（ssh -J 登录命令、deploy key 公钥）；VM（组标题右侧是当前状态，
 * 启停只列这会儿能做的——在跑的是停止与重启，停着的是启动——再是改规格、HTTP 入口与自动启动，有动作在跑时整组置灰）；
 * 最后是会丢东西的重建系统盘与删除。打开、新窗口打开与详情在卡片底栏，菜单里不重复。
 */
function WorkspaceMenu({ ws, busy, onTools, onVMAction, onResize, onRoutes, onDelete }: {
  ws: api.Workspace;
  /** 这台 VM 有动作在跑：VM 一组全部置灰。 */
  busy: boolean;
  onTools: () => void;
  onVMAction: VMRun;
  onResize: () => void;
  onRoutes: () => void;
  onDelete: () => void;
}): React.ReactElement {
  const confirm = useConfirm();
  const vm = ws.vm;
  const running = vm?.state === "running";
  // 创建 / 启动 / 停止中的 VM 等它自己走完，不给启动。
  const settling = vm !== undefined && (vm.state === "creating" || vm.state === "starting" || vm.state === "stopping");
  const hasHost = ws.host_id !== 0;
  const sshJump = vm?.ssh_jump ?? "";
  const deployPub = ws.git_deploy_pub ?? "";
  const canCopy = sshJump !== "" || deployPub !== "";
  const state = vm === undefined ? null : vmStateBadge(vm.state);
  function rebuild(): void {
    void confirm({
      title: t("重建 {name} 的系统盘？", { name: ws.name }),
      body: (
        <>
          <p>{t("停机后把系统盘换成节点上最新的 VM 镜像，再启动。数据盘（/home：~/workspace、CLI 登录与配置、缓存）不动，SSH 主机公钥不变。")}</p>
          <p>{t("系统盘上用 apt 装的东西会丢：项目需要的系统依赖请写进仓库的 .llmgate/setup.sh，重建后第一次启动时会以 dev 身份重跑一遍。")}</p>
        </>
      ),
      confirmText: t("重建系统盘"),
      danger: true,
    }).then((ok) => {
      if (ok) onAction("rebuild");
    });
  }
  const onAction = (action: api.WorkspaceVMAction, body?: { autostart?: boolean }): void => onVMAction(ws, action, body);
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button size="icon-sm" variant="ghost" className="text-muted-foreground hover:text-foreground data-[state=open]:bg-accent data-[state=open]:text-foreground" aria-label={t("工作空间 {name} 的更多操作", { name: ws.name })}>
          <EllipsisIcon />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="w-60">
        {hasHost ? (
          <DropdownMenuItem onSelect={onTools}>
            <WrenchIcon />
            {t("工具配置…")}
          </DropdownMenuItem>
        ) : null}
        {canCopy ? (
          <>
            {hasHost ? <DropdownMenuSeparator /> : null}
            {sshJump === "" ? null : (
              <DropdownMenuItem onSelect={() => copy(sshJump, t("登录命令已复制"))}>
                <TerminalIcon />
                {t("复制 ssh -J 登录命令")}
              </DropdownMenuItem>
            )}
            {deployPub === "" ? null : (
              <DropdownMenuItem onSelect={() => copy(deployPub, t("公钥已复制"))}>
                <KeyRoundIcon />
                {t("复制 deploy key 公钥")}
              </DropdownMenuItem>
            )}
          </>
        ) : null}
        {vm === undefined || state === null ? null : (
          <>
            <DropdownMenuSeparator />
            <DropdownMenuLabel className="text-muted-foreground flex items-center justify-between gap-2 py-1 text-xs font-normal">
              VM
              <StatusDot tone={state.tone}>{state.label}</StatusDot>
            </DropdownMenuLabel>
            {running ? (
              <>
                <DropdownMenuItem disabled={busy} onSelect={() => onAction("stop")}>
                  <SquareIcon />
                  {t("停止")}
                </DropdownMenuItem>
                <DropdownMenuItem disabled={busy} onSelect={() => onAction("restart")}>
                  <RotateCcwIcon />
                  {t("重启")}
                </DropdownMenuItem>
              </>
            ) : (
              <DropdownMenuItem disabled={busy || settling} onSelect={() => onAction("start")}>
                <PlayIcon />
                {t("启动")}
              </DropdownMenuItem>
            )}
            <DropdownMenuItem disabled={busy} onSelect={onResize}>
              <CpuIcon />
              {vmUp(vm.state) ? t("改规格…（要先停机）") : t("改规格…")}
            </DropdownMenuItem>
            <DropdownMenuItem disabled={busy} onSelect={onRoutes}>
              <GlobeIcon />
              {t("HTTP 入口…")}
            </DropdownMenuItem>
            <DropdownMenuCheckboxItem disabled={busy} checked={vm.autostart} onCheckedChange={(on) => onAction("autostart", { autostart: on })}>
              {t("节点重启后自动启动")}
            </DropdownMenuCheckboxItem>
          </>
        )}
        {hasHost || canCopy ? <DropdownMenuSeparator /> : null}
        {vm === undefined ? null : (
          <DropdownMenuItem disabled={busy} onSelect={rebuild}>
            <HardDriveIcon />
            {t("重建系统盘…")}
          </DropdownMenuItem>
        )}
        <DropdownMenuItem variant="destructive" onSelect={onDelete}>
          <Trash2Icon />
          {t("删除工作空间…")}
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

/** 正在执行 VM 动作的工作空间 id（各卡片各自转圈，互不牵连）。 */
type BusySet = ReadonlySet<string>;

const NO_BUSY: BusySet = new Set();

/**
 * 盖满卡片的透明点击层：鼠标点卡片空白处与点「打开」一样（打不开的点它是详情）。键盘与读屏走底栏的按钮，它不进 Tab
 * 顺序、对读屏隐藏。
 */
const COVER = "absolute inset-0 cursor-pointer rounded-xl outline-none";

/** 页眉的类型图标：有仓库 / 空目录 / 项目 / 创作各一枚，空目录用灰底。 */
function KindIcon({ ws }: { ws: api.Workspace }): React.ReactElement {
  const studio = ws.kind === "studio";
  const project = ws.kind === "project";
  const hasRepo = ws.repo_url !== undefined;
  return (
    <span
      aria-hidden="true"
      className={cn(
        "flex size-10 shrink-0 items-center justify-center rounded-lg [&>svg]:size-5",
        hasRepo || studio || project ? "bg-primary/10 text-primary" : "bg-muted text-muted-foreground",
      )}
    >
      {studio ? <SparklesIcon /> : project ? <FolderKanbanIcon /> : hasRepo ? <FolderGit2Icon /> : <FolderIcon />}
    </span>
  );
}

/**
 * 底栏的「打开」分段按钮：左段在当前窗口打开，右段（外链图标）在新窗口打开，共用同一个登录会话。两段都是真链接，中键
 * / Ctrl 点击照常交给浏览器。打不开（devd 不可用）时两段都置灰，原因在详情里。
 */
function OpenButtons({ ws, canOpen }: { ws: api.Workspace; canOpen: boolean }): React.ReactElement {
  const href = toHref("/workspace") + `?id=${ws.id}`;
  // 描边两段拼成一枚：右段左移 1px 叠掉中缝的双线；满屏卡片时不用实心主色，免得一片绿块。
  const main = "h-7 rounded-r-none px-2.5 has-[>svg]:px-2.5";
  const side = "-ml-px size-7 rounded-l-none";
  if (!canOpen) {
    return (
      <div className="flex shrink-0">
        <Button size="sm" variant="outline" disabled className={main}>
          {t("打开")}
          <ArrowRightIcon />
        </Button>
        <Button size="icon-sm" variant="outline" disabled className={side} aria-label={t("新窗口打开")}>
          <ExternalLinkIcon />
        </Button>
      </div>
    );
  }
  return (
    <div className="pointer-events-auto flex shrink-0">
      <Button asChild size="sm" variant="outline" className={main}>
        <a href={href} aria-label={t("打开工作空间 {name}", { name: ws.name })} onClick={(e) => followWorkspaceLink(e, ws)}>
          {t("打开")}
          <ArrowRightIcon />
        </a>
      </Button>
      <Button asChild size="icon-sm" variant="outline" className={cn(side, "text-muted-foreground hover:text-foreground")}>
        <a href={href} target="_blank" rel="noopener" aria-label={t("新窗口打开")}>
          <ExternalLinkIcon />
        </a>
      </Button>
    </div>
  );
}

/**
 * 一张工作空间卡片，三段：
 * - 页眉：类型图标、名称（存量布局标「旧式」）与类型，右上角「⋯」菜单；
 * - 读数行：先是状态（VM 状态，直连主机的就绪或 devd 怎么了，设备上的存量创作空间是仅文件；devd 另有毛病时跟一枚，
 *   「版本不一致」可点，确认后就地更新），再是仓库短名与分支（没有仓库的写空目录）、VM 的 IP 与规格（vCPU、内存、
 *   磁盘）、直连的主机或设备上的路径、发布的域名（第一个加「+N」），最后是要处理的问题（VM 最近的错误、devd 异常的
 *   原因，红字至多两行）；
 * - 底栏：左边「详情」（读数全集的对话框，长值可复制），右边是 VM 停着时的「启动」（动作进行中换成转圈）与「打开」
 *   分段按钮（当前窗口 / 新窗口）。
 * 鼠标点卡片空白处同样打开（打不开的是详情）；卡片上不弹悬停说明。同一行的卡片等高，底栏贴底对齐。
 */
function WorkspaceCard({ ws, daemonVersion, vmBusy, toolsBusy, onDetails, onDelete, onVMAction, onUpdateTools, onTools, onResize, onRoutes }: {
  ws: api.Workspace;
  /** 固件内嵌的 devd 版本（标出版本不一致）。 */
  daemonVersion?: string | undefined;
  vmBusy: BusySet;
  /** 正在更新 devd / gate 的工作空间 id。 */
  toolsBusy: BusySet;
  onDetails: () => void;
  onDelete: () => void;
  onVMAction: VMRun;
  onUpdateTools: () => void;
  onTools: () => void;
  onResize: () => void;
  onRoutes: () => void;
}): React.ReactElement {
  const vm = ws.vm;
  const canOpen = canOpenWorkspace(ws);
  // 设备上的存量创作空间没有主机，也就没有 devd 与工具配置。
  const hasHost = ws.host_id !== 0;
  const state = vm === undefined ? null : vmStateBadge(vm.state);
  const busy = vmBusy.has(ws.id);
  const running = vm?.state === "running";
  // 停着、失败或状态不明的 VM 在底栏给「启动」；创建 / 启动 / 停止中的等它自己走完。
  const startable = vm !== undefined && !running && vm.state !== "creating" && vm.state !== "starting" && vm.state !== "stopping";
  const warn = vm !== undefined ? state?.tone === "alert" : !canOpen;
  const devd = hasHost ? devdFact(ws, daemonVersion) : null;
  // devd 的毛病；VM 没在跑时状态已经说了，不算。
  const devdIssue = devd !== null && devd.tone !== "ok" && (vm === undefined || running) ? devd : null;
  // 状态行的主读数：VM 状态；直连主机能打开就是就绪，打不开时说 devd 怎么了。
  const status: { label: string; tone: Tone } = !hasHost
    ? { label: t("仅文件"), tone: "none" }
    : state !== null
      ? state
      : canOpen
        ? { label: t("就绪"), tone: "ok" }
        : devdIssue !== null && !devdIssue.stale
          ? { label: `devd ${devdIssue.label}`, tone: devdIssue.tone }
          : { label: t("devd 不可用"), tone: "alert" };
  // 主读数之外 devd 的毛病另跟一枚（直连主机打不开时主读数已经说了）。
  const devdExtra = devdIssue !== null && (devdIssue.stale || state !== null || canOpen) ? devdIssue : null;
  const routes = vm?.http_routes ?? [];
  const firstRoute = routes[0];
  const problem = vm?.last_error !== undefined && vm.last_error !== "" ? vm.last_error : devdIssue?.tone === "alert" ? devdIssue.title : undefined;
  const cover = canOpen ? (
    <a href={toHref("/workspace") + `?id=${ws.id}`} tabIndex={-1} aria-hidden="true" className={COVER} onClick={(e) => followWorkspaceLink(e, ws)} />
  ) : (
    <button type="button" tabIndex={-1} aria-hidden="true" className={COVER} onClick={onDetails} />
  );
  return (
    <Card className="relative gap-0 overflow-hidden py-0 transition-[border-color,box-shadow] hover:border-foreground/20 hover:shadow-md">
      {cover}
      {warn ? <span aria-hidden="true" className={cn("pointer-events-none absolute inset-x-0 top-0 h-0.5", toneBg("alert"))} /> : null}
      <div className="pointer-events-none relative flex min-w-0 flex-1 flex-col gap-3 p-4">
        <div className="flex min-w-0 items-start gap-3">
          <KindIcon ws={ws} />
          <div className="flex min-w-0 flex-1 flex-col">
            <div className="flex min-w-0 items-center gap-1.5">
              <h3 className="truncate text-[15px] leading-6 font-semibold">{ws.name}</h3>
              {ws.legacy ? (
                <Badge variant="outline" className="h-4 shrink-0 px-1 text-[10px] leading-none font-normal">
                  {t("旧式")}
                </Badge>
              ) : null}
            </div>
            <p className="text-muted-foreground truncate text-xs leading-5">{kindTitle(ws)}</p>
          </div>
          <div className="pointer-events-auto -mt-1 -mr-2 shrink-0">
            <WorkspaceMenu ws={ws} busy={busy} onTools={onTools} onVMAction={onVMAction} onResize={onResize} onRoutes={onRoutes} onDelete={onDelete} />
          </div>
        </div>
        <div className="flex min-w-0 flex-col gap-1">
          <div className="flex min-h-6 min-w-0 items-center gap-2 text-xs whitespace-nowrap">
            <span aria-hidden="true" className="flex w-3.5 shrink-0 justify-center">
              <span className={cn("size-2 rounded-full", toneBg(status.tone))} />
            </span>
            <span className="shrink-0 font-medium">{status.label}</span>
            {devdExtra === null ? null : devdExtra.stale ? (
              <span className="pointer-events-auto flex min-w-0">
                <DevdUpdateBadge ws={ws} label={`devd ${devdExtra.label}`} daemonVersion={daemonVersion} busy={toolsBusy.has(ws.id)} onUpdate={onUpdateTools} />
              </span>
            ) : (
              <StatusDot tone={devdExtra.tone} className="text-muted-foreground">{`devd ${devdExtra.label}`}</StatusDot>
            )}
          </div>
          {ws.repo_url !== undefined ? (
            <CardFact icon={<BookMarkedIcon />}>
              <span className="min-w-0 truncate font-medium">{repoLabel(ws.repo_url)}</span>
              {ws.branch === undefined ? null : (
                <span className="bg-muted text-muted-foreground inline-flex max-w-[50%] min-w-0 shrink-0 items-center gap-1 rounded px-1.5 font-mono text-[11px] leading-[18px]">
                  <GitBranchIcon className="size-3 shrink-0" />
                  <span className="truncate">{ws.branch}</span>
                </span>
              )}
            </CardFact>
          ) : ws.kind === "studio" ? null : (
            <CardFact icon={<FolderIcon />}>
              <span className="text-muted-foreground truncate">{t("空目录")}</span>
            </CardFact>
          )}
          {vm !== undefined ? (
            <>
              <CardFact icon={<NetworkIcon />}>
                {vm.ip === "" ? <span className="text-muted-foreground">—</span> : <span className="truncate font-mono">{vm.ip}</span>}
              </CardFact>
              <div className="flex min-w-0 items-center gap-x-3 overflow-hidden text-xs leading-5 whitespace-nowrap">
                <SpecItem icon={<CpuIcon />}>{`${vm.vcpus} vCPU`}</SpecItem>
                <SpecItem icon={<MemoryStickIcon />}>{fmtMiB(vm.memory_mib)}</SpecItem>
                <SpecItem icon={<HardDriveIcon />}>{`${vm.disk_gib} GiB`}</SpecItem>
              </div>
            </>
          ) : hasHost ? (
            <CardFact icon={<ServerIcon />}>
              <span className="min-w-0 truncate">{hostTitle({ name: ws.host_name, address: ws.host_address })}</span>
              {ws.host_name === "" ? null : <span className="text-muted-foreground min-w-0 shrink-[2] truncate font-mono">{ws.host_address}</span>}
            </CardFact>
          ) : (
            <CardFact icon={<HardDriveIcon />}>
              <span className="truncate font-mono">{ws.path}</span>
            </CardFact>
          )}
          {firstRoute === undefined ? null : (
            <CardFact icon={<GlobeIcon />}>
              <span className="min-w-0 truncate font-mono">{firstRoute.host}</span>
              {routes.length > 1 ? <span className="text-muted-foreground shrink-0">{`+${routes.length - 1}`}</span> : null}
            </CardFact>
          )}
          {problem === undefined || problem === "" ? null : (
            <div className="text-signal-danger flex min-w-0 items-start gap-2 text-xs leading-5">
              <TriangleAlertIcon aria-hidden="true" className="mt-[3px] size-3.5 shrink-0" />
              <span className="line-clamp-2 min-w-0 break-words">{problem}</span>
            </div>
          )}
        </div>
      </div>
      <div className="bg-muted/40 pointer-events-none relative flex min-w-0 items-center gap-2 border-t px-3 py-2">
        <Button
          size="sm"
          variant="ghost"
          className="text-muted-foreground hover:text-foreground pointer-events-auto -ml-1 h-7 px-2"
          aria-label={t("工作空间 {name} 的详情", { name: ws.name })}
          onClick={onDetails}
        >
          {t("详情")}
        </Button>
        <div className="ml-auto flex min-w-0 items-center gap-2">
          {busy ? (
            <span className="text-muted-foreground inline-flex items-center gap-1.5 text-xs whitespace-nowrap">
              <Loader2Icon aria-hidden="true" className="size-3.5 animate-spin" />
              {t("处理中…")}
            </span>
          ) : startable ? (
            <Button size="sm" variant="outline" className="pointer-events-auto h-7 px-2.5 has-[>svg]:px-2.5" aria-label={t("启动工作空间 {name} 的 VM", { name: ws.name })} onClick={() => onVMAction(ws, "start")}>
              <PlayIcon />
              {t("启动")}
            </Button>
          ) : null}
          <OpenButtons ws={ws} canOpen={canOpen} />
        </div>
      </div>
    </Card>
  );
}

/** 节头右端的小按钮：在这一节里创建。 */
function CreateInSection({ onClick }: { onClick: () => void }): React.ReactElement {
  return (
    <Button size="sm" variant="ghost" className="text-muted-foreground hover:text-foreground h-6 gap-1 px-2 text-xs" onClick={onClick}>
      <PlusIcon />
      {t("创建空间")}
    </Button>
  );
}

interface Group {
  /** node = 一台 Firecracker 节点；hosts = 全部直连的工作节点合成一节（一台只有一个工作空间，分节就是一节一张卡）。 */
  kind: "node" | "hosts";
  /** Firecracker 节点的 id；直连一节为 0。 */
  id: number;
  title: string;
  address: string;
  /** Firecracker 节点：vmd 可用。直连一节不用它：devd 归工作空间，读数在卡片上。 */
  ready: boolean;
  /** 直连一节：还没有工作空间、也没有在建任务的工作节点（可以在这一节里建）。 */
  free: { id: number; title: string }[];
  workspaces: api.Workspace[];
  /** 这一节的工作空间总数（搜索过滤之前）。 */
  total: number;
  /** 要落到这台节点（或任一直连主机）上、还没结束的建立任务。 */
  jobs: api.WorkspaceJob[];
}

/**
 * 分组：VM 工作空间与要建 VM 的任务归在所属 Firecracker 节点一节（先列快照里的每台节点，含还没有工作空间的，再补
 * 上行或任务里指向已不在名单里的节点）；直连主机的工作空间与任务都归「直连工作节点」一节，有工作节点或直连工作空间时
 * 才列，排在最后。
 */
function groupWorkspaces(data: api.WorkspacesSnapshot, jobs: api.WorkspaceJob[]): Group[] {
  const nodes = new Map<number, Group>();
  for (const n of data.vm_nodes) {
    nodes.set(n.id, { kind: "node", id: n.id, title: hostTitle(n), address: n.address, ready: n.daemon_ready, free: [], workspaces: [], total: 0, jobs: [] });
  }
  const nodeGroup = (id: number, title: string, address: string): Group => {
    let g = nodes.get(id);
    if (g === undefined) {
      g = { kind: "node", id, title, address, ready: false, free: [], workspaces: [], total: 0, jobs: [] };
      nodes.set(id, g);
    }
    return g;
  };
  const hosts: Group = { kind: "hosts", id: 0, title: t("直连工作节点"), address: "", ready: false, free: [], workspaces: [], total: 0, jobs: [] };
  for (const ws of data.workspaces) {
    if (ws.kind === "studio" && ws.host_id === 0) continue;
    if (ws.vm !== undefined) nodeGroup(ws.vm.node_id, hostTitle({ name: ws.vm.node_name, address: ws.vm.node_address }), ws.vm.node_address).workspaces.push(ws);
    else hosts.workspaces.push(ws);
  }
  // 任务只带节点的 id 与名称：补节时没有地址。
  for (const job of jobs) {
    if (job.placement === "vm") {
      const id = job.node_id ?? 0;
      nodeGroup(id, hostTitle({ name: job.node_name ?? "", address: `#${id}` }), "").jobs.push(job);
    } else {
      hosts.jobs.push(job);
    }
  }
  const building = new Set(hosts.jobs.map((j) => j.host_id));
  hosts.free = data.hosts.filter((h) => !h.occupied && !building.has(h.id)).map((h) => ({ id: h.id, title: hostTitle(h) }));
  const all = [...nodes.values()];
  if (data.hosts.length > 0 || hosts.workspaces.length > 0 || hosts.jobs.length > 0) all.push(hosts);
  for (const g of all) {
    g.workspaces.sort((a, b) => a.name.localeCompare(b.name));
    g.total = g.workspaces.length;
  }
  return all;
}

// ---- 搜索 ----

/** 搜索词：按空白切开、不分大小写，几个词都要命中。 */
function searchTerms(query: string): string[] {
  return query.toLowerCase().split(/\s+/).filter((w) => w !== "");
}

function hits(fields: (string | undefined)[], terms: string[]): boolean {
  const hay = fields.filter((f) => f !== undefined && f !== "").join("\n").toLowerCase();
  return terms.every((w) => hay.includes(w));
}

/** 工作空间命中：卡片与悬停详情里看得到的名称、类型、仓库与分支、主机 / 节点与地址、VM 的 IP 与状态、发布的域名。 */
function workspaceHits(ws: api.Workspace, terms: string[]): boolean {
  const vm = ws.vm;
  return hits(
    [
      ws.name,
      kindLabel(ws),
      ws.repo_url,
      ws.branch,
      ws.host_name,
      ws.host_address,
      vm?.node_name,
      vm?.node_address,
      vm?.ip,
      vm === undefined ? undefined : vmStateBadge(vm.state).label,
      ...(vm?.http_routes ?? []).map((r) => r.host),
    ],
    terms,
  );
}

function jobHits(job: api.WorkspaceJob, terms: string[]): boolean {
  return hits([job.name, job.host_name, job.node_name, job.repo_url, job.branch], terms);
}

/**
 * 页头的搜索框：在已读到的清单里过滤卡片，不发请求。内容留在地址栏 ?q=（替换当前历史项），从工作空间页返回时还在；
 * 不在输入框里时按 / 聚焦，Esc 清空。
 */
function WorkspaceSearch({ value, onChange }: { value: string; onChange: (value: string) => void }): React.ReactElement {
  const input = useRef<HTMLInputElement>(null);
  useEffect(() => {
    const onKey = (e: KeyboardEvent): void => {
      if (e.key !== "/" || e.ctrlKey || e.metaKey || e.altKey || e.isComposing) return;
      const target = e.target instanceof Element ? e.target : null;
      if (target?.closest("input, textarea, select, [contenteditable], [role='dialog'], [role='alertdialog'], [role='menu']")) return;
      e.preventDefault();
      input.current?.focus();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);
  const label = t("搜索名称、仓库、主机或 IP");
  return (
    <div className="relative w-40 sm:w-64">
      <SearchIcon aria-hidden="true" className="text-muted-foreground pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2" />
      <Input
        ref={input}
        type="search"
        value={value}
        placeholder={label}
        aria-label={label}
        title={t("按 / 聚焦，Esc 清空")}
        className="peer h-8 pr-8 pl-8 text-xs md:text-xs [&::-webkit-search-cancel-button]:appearance-none"
        onChange={(e) => onChange(e.target.value)}
        onKeyDown={(e) => {
          if (e.key !== "Escape") return;
          if (value === "") {
            e.currentTarget.blur();
          } else {
            e.preventDefault();
            onChange("");
          }
        }}
      />
      {value === "" ? (
        <kbd aria-hidden="true" className="text-muted-foreground pointer-events-none absolute top-1/2 right-2 -translate-y-1/2 rounded border px-1 font-mono text-[10px] leading-4 peer-focus:hidden max-sm:hidden">
          /
        </kbd>
      ) : (
        <Button
          type="button"
          size="icon-xs"
          variant="ghost"
          className="text-muted-foreground hover:text-foreground absolute top-1/2 right-1 -translate-y-1/2"
          aria-label={t("清除搜索")}
          onClick={() => {
            onChange("");
            input.current?.focus();
          }}
        >
          <XIcon aria-hidden="true" />
        </Button>
      )}
    </div>
  );
}

/** 节头的数量：搜索时是「命中 / 总数」。 */
function countText(shown: number, total: number, filtering: boolean): string {
  return filtering ? t("匹配 {m} / {n} 个", { m: shown, n: total }) : t("共 {n} 个", { n: total });
}

interface CardActions {
  daemonVersion: string | undefined;
  vmBusy: BusySet;
  toolsBusy: BusySet;
  onDetails: (ws: api.Workspace) => void;
  onDelete: (ws: api.Workspace) => void;
  onVMAction: VMRun;
  onUpdateTools: (ws: api.Workspace) => void;
  onTools: (ws: api.Workspace) => void;
  onResize: (ws: api.Workspace) => void;
  onRoutes: (ws: api.Workspace) => void;
}

function CardGrid({ workspaces, actions }: { workspaces: api.Workspace[]; actions: CardActions }): React.ReactElement {
  return (
    <div className={GRID}>
      {workspaces.map((ws) => (
        <WorkspaceCard
          key={ws.id}
          ws={ws}
          daemonVersion={actions.daemonVersion}
          vmBusy={actions.vmBusy}
          toolsBusy={actions.toolsBusy}
          onDetails={() => actions.onDetails(ws)}
          onDelete={() => actions.onDelete(ws)}
          onVMAction={actions.onVMAction}
          onUpdateTools={() => actions.onUpdateTools(ws)}
          onTools={() => actions.onTools(ws)}
          onResize={() => actions.onResize(ws)}
          onRoutes={() => actions.onRoutes(ws)}
        />
      ))}
    </div>
  );
}

function GroupSection({ group, filtering, actions, onCreate, onJobFinished }: {
  group: Group;
  /** 搜索中：节头数量写成命中 / 总数。 */
  filtering: boolean;
  actions: CardActions;
  onCreate: () => void;
  onJobFinished: (id: string, final?: api.WorkspaceJob) => void;
}): React.ReactElement {
  const node = group.kind === "node";
  const building = group.jobs.length > 0;
  return (
    <section className="flex min-w-0 flex-col gap-3">
      <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
        {node ? <BoxesIcon className="text-muted-foreground size-4 shrink-0" /> : <ServerIcon className="text-muted-foreground size-4 shrink-0" />}
        <h2 className="text-sm font-semibold">{group.title}</h2>
        {group.address === "" ? null : <code className="text-muted-foreground font-mono text-xs">{group.address}</code>}
        {node ? (
          <>
            <Badge variant="secondary" className="font-normal">{t("Firecracker 节点")}</Badge>
            <Badge variant="outline" className={toneClass(group.ready ? "ok" : "alert")}>
              {group.ready ? t("vmd 可用") : t("vmd 不可用")}
            </Badge>
          </>
        ) : null}
        <span className="text-muted-foreground text-xs">{countText(group.workspaces.length, group.total, filtering)}</span>
        {building ? <span className="text-muted-foreground text-xs">{t("{n} 个正在建立", { n: group.jobs.length })}</span> : null}
        {node ? (
          <>
            <Button size="sm" variant="ghost" className="text-muted-foreground hover:text-foreground h-6 px-2 text-xs" onClick={() => navigate("/vm-node", { search: `?host=${group.id}` })}>
              {t("节点页")}
            </Button>
            <CreateInSection onClick={onCreate} />
          </>
        ) : group.free.length === 0 ? null : (
          <>
            <span className="text-muted-foreground text-xs" title={group.free.map((h) => h.title).join("、")}>
              {t("{n} 台空闲", { n: group.free.length })}
            </span>
            <CreateInSection onClick={onCreate} />
          </>
        )}
      </div>
      {building ? (
        <div className={JOB_GRID}>
          {group.jobs.map((job) => <JobCard key={job.id} initial={job} onFinished={onJobFinished} />)}
        </div>
      ) : null}
      {group.workspaces.length > 0 ? (
        <CardGrid workspaces={group.workspaces} actions={actions} />
      ) : building ? null : (
        <p className="text-muted-foreground text-xs">{node ? t("这台节点上还没有工作空间的 VM。") : t("直连的工作节点上还没有工作空间。")}</p>
      )}
    </section>
  );
}

function NoHostsCard(): React.ReactElement {
  return (
    <Card className="items-center gap-2 px-6 py-10 text-center">
      <span className="bg-muted text-muted-foreground flex size-10 items-center justify-center rounded-lg [&>svg]:size-5">
        <ServerIcon />
      </span>
      <p className="text-sm font-medium">{t("还没有能放工作空间的主机")}</p>
      <p className="text-muted-foreground max-w-md text-xs">{t("工作空间独占一台主机：请先在主机管理页面纳管一台「Firecracker 节点」（为每个工作空间新起 VM），或一台「工作节点」（直连整台主机），再回到这里创建。")}</p>
      <Button size="sm" variant="outline" className="mt-2" onClick={() => navigate("/agent-hosts")}>
        {t("前往主机管理")}
      </Button>
    </Card>
  );
}

/** 「本设备」一节：早先落在设备数据目录下的创作工作空间（只能管理文件，不能再新建或对话）。 */
function StudioSection({ workspaces, total, filtering, actions }: { workspaces: api.Workspace[]; total: number; filtering: boolean; actions: CardActions }): React.ReactElement {
  return (
    <section className="flex min-w-0 flex-col gap-3">
      <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
        <SparklesIcon className="text-muted-foreground size-4 shrink-0" />
        <h2 className="text-sm font-semibold">{t("本设备")}</h2>
        <span className="text-muted-foreground text-xs">{t("早先建在设备上的创作工作空间：可以查看、下载与整理文件，不能再对话；新的创作空间请建在主机上")}</span>
        <span className="text-muted-foreground text-xs">{countText(workspaces.length, total, filtering)}</span>
      </div>
      <CardGrid workspaces={workspaces} actions={{ ...actions, vmBusy: NO_BUSY, toolsBusy: NO_BUSY }} />
    </section>
  );
}

/** 建立中的任务：清单里的与刚建的合在一起（同一任务取 revision 大的那份）。 */
function mergeJobs(listed: api.WorkspaceJob[], local: api.WorkspaceJob[]): api.WorkspaceJob[] {
  const byID = new Map<string, api.WorkspaceJob>();
  for (const j of [...listed, ...local]) {
    const cur = byID.get(j.id);
    if (cur === undefined || j.revision > cur.revision) byID.set(j.id, j);
  }
  return [...byID.values()].sort((a, b) => a.id.localeCompare(b.id));
}

export function WorkspacesPage(): React.ReactElement {
  const res = useResource(() => api.listWorkspaces(), []);
  const [dialog, setDialog] = useState<
    | { kind: "create"; preset: CreatePreset }
    | { kind: "delete"; ws: api.Workspace }
    | { kind: "resize"; ws: api.Workspace }
    | { kind: "routes"; ws: api.Workspace }
    | { kind: "tools"; ws: api.Workspace }
    | { kind: "details"; ws: api.Workspace }
    | null
  >(null);
  // 刚建的任务（清单重取之前先显示）；结束了的从这里与显示里都拿掉。
  const [localJobs, setLocalJobs] = useState<api.WorkspaceJob[]>([]);
  const [finishedJobs, setFinishedJobs] = useState<Set<string>>(() => new Set());
  const [vmBusy, setVMBusy] = useState<BusySet>(NO_BUSY);
  const [toolsBusy, setToolsBusy] = useState<BusySet>(NO_BUSY);
  // 建成时仓库的 .llmgate/setup.sh 没跑成功的提醒卡（留到管理员点「知道了」）。
  const [notices, setNotices] = useState<SetupNotice[]>([]);
  const data = res.data;
  const jobs = useMemo(() => mergeJobs(data?.jobs ?? [], localJobs).filter((j) => !finishedJobs.has(j.id) && !api.workspaceJobDone(j)), [data, localJobs, finishedJobs]);
  const groups = useMemo(() => (data === null ? [] : groupWorkspaces(data, jobs)), [data, jobs]);
  const studios = useMemo(() => (data === null ? [] : data.workspaces.filter((ws) => ws.kind === "studio" && ws.host_id === 0).sort((a, b) => a.name.localeCompare(b.name))), [data]);
  // 搜索：内容在地址栏 ?q=，过滤只在前端做；搜索时没有命中的节整节不列。
  const params = useLocationSearch();
  const query = params.get("q") ?? "";
  const setQuery = (q: string): void => {
    const next = new URLSearchParams(window.location.search);
    if (q === "") next.delete("q");
    else next.set("q", q);
    const search = next.toString();
    navigate("/workspaces", { replace: true, search: search === "" ? "" : `?${search}` });
  };
  const terms = useMemo(() => searchTerms(query), [query]);
  const filtering = terms.length > 0;
  const shownGroups = useMemo(
    () =>
      !filtering
        ? groups
        : groups
            .map((g) => ({ ...g, workspaces: g.workspaces.filter((ws) => workspaceHits(ws, terms)), jobs: g.jobs.filter((j) => jobHits(j, terms)) }))
            .filter((g) => g.workspaces.length > 0 || g.jobs.length > 0),
    [groups, terms, filtering],
  );
  const shownStudios = useMemo(() => (filtering ? studios.filter((ws) => workspaceHits(ws, terms)) : studios), [studios, terms, filtering]);
  // VM 工作空间的实时读数：进页（拿到第一份清单之后）与点刷新时向各节点读一次 VM 现状、补查在跑的 VM 里标着连不上的
  // devd，再重取一次清单——节点断过又恢复后，库里的读数停在断开那阵。不轮询；读不成（节点够不着、经 Tunnel 访问）就照
  // 库里的读数显示。
  const [syncing, setSyncing] = useState(false);
  const synced = useRef(false);
  const { reload } = res;
  const syncLive = useCallback((): void => {
    setSyncing(true);
    const done = (): void => {
      setSyncing(false);
      reload();
    };
    api.refreshWorkspaces().then(done, done);
  }, [reload]);
  const hasVM = data?.workspaces.some((ws) => ws.vm !== undefined) ?? false;
  useEffect(() => {
    if (data === null || synced.current) return;
    synced.current = true;
    if (hasVM) syncLive();
  }, [data, hasVM, syncLive]);

  function jobFinished(id: string, final?: api.WorkspaceJob): void {
    setFinishedJobs((cur) => new Set(cur).add(id));
    setLocalJobs((cur) => cur.filter((j) => j.id !== id));
    // 建成时 setup 一步的结果只在它的说明里（脚本失败不挡建立）：任务卡随即收起，这里提示一次；没跑成功的留提醒卡。
    const setup = final?.status === "succeeded" ? final.steps.find((s) => s.name === "setup" && s.status === "succeeded") : undefined;
    if (final !== undefined && setup?.detail !== undefined && setup.detail !== "") {
      const detail = setup.detail;
      if (setupNeedsAttention(setup)) {
        toast.warning(t("工作空间 {name} 已建成，但仓库的 .llmgate/setup.sh 没有跑成功", { name: final.name }));
        setNotices((cur) => [...cur.filter((n) => n.id !== final.id), { id: final.id, name: final.name, detail }]);
      } else {
        toast(t("工作空间 {name} 已建成：{detail}", { name: final.name, detail }));
      }
    }
    res.reload();
  }

  const vmAction: VMRun = (ws, action, body) => {
    setVMBusy((cur) => new Set(cur).add(ws.id));
    const done = (): void =>
      setVMBusy((cur) => {
        const next = new Set(cur);
        next.delete(ws.id);
        return next;
      });
    const label =
      action === "start" ? t("VM 已启动") : action === "stop" ? t("VM 已停止") : action === "restart" ? t("VM 已重启") : action === "rebuild" ? t("系统盘已重建，VM 已启动") : t("已保存");
    api.workspaceVMAction(ws.id, action, body ?? {}).then(
      () => {
        done();
        toast(label);
        res.reload();
      },
      (err: unknown) => {
        // 节点忙（409 node_busy）、状态冲突等都照设备给的说明提示。
        done();
        toast.error(api.errorMessage(err));
        res.reload();
      },
    );
  };

  // 卡片上点「版本不一致」的 devd 徽标：重装 devd（与「工具配置」同一端点，不带 sudo 口令），再探一次主机上的 gate，
  // 装了且与固件内嵌的不是同一版就一并升级（gate update，不动地址与 Key）。gate 没有设备地址、或主机的工具队列里还有
  // 动作在跑（会跟升级抢 gate 配置）时不动 gate，提示去「工具配置」。要 sudo 口令的主机装不上 devd，同样指去那里。
  const updateTools = (ws: api.Workspace): void => {
    const id = ws.host_id;
    const toTools = { label: t("工具配置"), onClick: () => setDialog({ kind: "tools", ws }) };
    setToolsBusy((cur) => new Set(cur).add(ws.id));
    const done = (): void => {
      setToolsBusy((cur) => {
        const next = new Set(cur);
        next.delete(ws.id);
        return next;
      });
      res.reload();
    };
    const run = async (): Promise<void> => {
      try {
        await api.installDevd(id, {});
      } catch (err) {
        toast.error(t("devd 没能更新：{reason}", { reason: api.errorMessage(err) }), { action: toTools });
        return;
      }
      try {
        const [tools, queue] = await Promise.all([api.getHostTools(id), api.getHostDevToolJobs(id)]);
        const gate = tools.gate;
        const want = tools.gate_version ?? "";
        const have = gate.version ?? "";
        if (!gate.installed || want === "" || have === "" || have === want) {
          toast(t("{name} 的 devd 已更新", { name: ws.name }));
        } else if (gate.base_url === undefined || gate.base_url === "") {
          toast.warning(t("devd 已更新；主机上的 gate 没有设备地址，没有升级：请在「工具配置」里设置 gate 后再升级。"), { action: toTools });
        } else if (queue.jobs.some((j) => j.status === "queued" || j.status === "running")) {
          toast.warning(t("devd 已更新；主机的工具队列里还有动作，gate 没有升级：等它们结束后在「工具配置」里升级。"), { action: toTools });
        } else {
          await api.updateHostGate(id);
          toast(t("{name} 的 devd 与 gate 已更新", { name: ws.name }));
        }
      } catch (err) {
        toast.error(t("devd 已更新，gate 没能升级：{reason}", { reason: api.errorMessage(err) }), { action: toTools });
      }
    };
    void run().finally(done);
  };

  const cardActions: CardActions = {
    daemonVersion: data?.daemon_version,
    vmBusy,
    toolsBusy,
    onDetails: (ws) => setDialog({ kind: "details", ws }),
    onDelete: (ws) => setDialog({ kind: "delete", ws }),
    onVMAction: vmAction,
    onUpdateTools: updateTools,
    onTools: (ws) => setDialog({ kind: "tools", ws }),
    onResize: (ws) => setDialog({ kind: "resize", ws }),
    onRoutes: (ws) => setDialog({ kind: "routes", ws }),
  };

  return (
    <PageContainer wide compact>
      <PageHeader
        title={t("工作空间管理")}
        note={t("一个工作空间独占一台主机：Firecracker 节点上新起的 VM，或一台直连的工作节点，根目录固定为 ~/workspace。开发工作空间是项目目录（文件、Git、终端）；项目工作空间在此之上多了主对话与任务编排；创作工作空间是素材目录，智能体在主机上生成与整理图像 / 视频。")}
        actions={
          <>
            {data === null ? null : <WorkspaceSearch value={query} onChange={setQuery} />}
            <Button size="sm" disabled={data === null} title={t("创建工作空间")} onClick={() => setDialog({ kind: "create", preset: {} })}>
              <PlusIcon />
              <span className="hidden sm:inline">{t("创建工作空间")}</span>
            </Button>
          </>
        }
        refreshing={res.loading || syncing}
        onRefresh={hasVM ? syncLive : res.reload}
      />
      <ResourceGate resource={res}>
        {(snap) => (
          <div className="flex flex-col gap-6">
            {notices.length === 0 ? null : (
              <div className="grid grid-cols-[repeat(auto-fill,minmax(min(100%,28rem),1fr))] gap-4">
                {notices.map((n) => (
                  <SetupNoticeCard key={n.id} notice={n} onDismiss={() => setNotices((cur) => cur.filter((x) => x.id !== n.id))} />
                ))}
              </div>
            )}
            {shownStudios.length > 0 ? (
              <StudioSection workspaces={shownStudios} total={studios.length} filtering={filtering} actions={{ ...cardActions, daemonVersion: snap.daemon_version }} />
            ) : null}
            {groups.length === 0 ? (
              <NoHostsCard />
            ) : (
              shownGroups.map((g) => (
                <GroupSection
                  key={`${g.kind}-${g.id}`}
                  group={g}
                  filtering={filtering}
                  actions={{ ...cardActions, daemonVersion: snap.daemon_version }}
                  onCreate={() => setDialog({ kind: "create", preset: g.kind === "node" ? { placement: "vm", nodeId: g.id } : { placement: "host", hostId: g.free.length === 1 ? g.free[0]?.id : undefined } })}
                  onJobFinished={jobFinished}
                />
              ))
            )}
            {snap.workspaces.length === 0 && jobs.length === 0 && groups.length > 0 ? (
              <p className="text-muted-foreground text-xs">{t("还没有工作空间：点右上角「创建工作空间」。")}</p>
            ) : filtering && groups.length > 0 && shownGroups.length === 0 && shownStudios.length === 0 ? (
              <p className="text-muted-foreground flex flex-wrap items-center gap-x-2 text-xs">
                {t("没有匹配「{q}」的工作空间。", { q: query.trim() })}
                <Button size="xs" variant="link" className="h-auto px-0 text-xs" onClick={() => setQuery("")}>
                  {t("清除搜索")}
                </Button>
              </p>
            ) : null}
          </div>
        )}
      </ResourceGate>
      {dialog === null || data === null ? null : dialog.kind === "create" ? (
        <CreateDialog
          data={data}
          preset={dialog.preset}
          onClose={() => setDialog(null)}
          onCreated={(job) => {
            setLocalJobs((cur) => [...cur.filter((j) => j.id !== job.id), job]);
            // 新任务卡不一定命中当前的搜索：清掉搜索，免得刚建的任务看不见。
            setQuery("");
            res.reload();
          }}
        />
      ) : dialog.kind === "delete" ? (
        <DeleteDialog ws={dialog.ws} onClose={() => setDialog(null)} onDone={res.reload} />
      ) : dialog.kind === "routes" ? (
        <HTTPRoutesDialog ws={dialog.ws} onClose={() => setDialog(null)} onDone={res.reload} />
      ) : dialog.kind === "details" ? (
        <DetailsDialog
          // 清单重取后换上同一工作空间的新读数。
          ws={data.workspaces.find((w) => w.id === dialog.ws.id) ?? dialog.ws}
          daemonVersion={data.daemon_version}
          onClose={() => setDialog(null)}
          onTools={() => setDialog({ kind: "tools", ws: dialog.ws })}
        />
      ) : dialog.kind === "tools" ? (
        <WorkspaceToolsDialog
          ws={dialog.ws}
          onClose={() => {
            setDialog(null);
            res.reload();
          }}
        />
      ) : (
        <ResizeDialog ws={dialog.ws} onClose={() => setDialog(null)} onDone={res.reload} />
      )}
    </PageContainer>
  );
}
