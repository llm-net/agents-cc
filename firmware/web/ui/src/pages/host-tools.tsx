// 智能体 · 工具配置：一台主机上的工具——守护进程 devd、git、tmux、开发工具引导器 gate 与它管的开发工具、
// 创作工具——的状态与安装 / 卸载。一个工作空间独占一台主机（直连的工作节点或 Firecracker 节点上的 VM），所以
// 工具配置挂在工作空间下，是一个弹框（WorkspaceToolsDialog），没有单独的页：「工作空间管理」里那张卡片的「工具配置」、
// 打开的工作空间页（标题栏的「工具配置」按钮、devd 不可用时的提示）与创作空间「新建对话」里的「去安装」都打开它；
// 主机管理页没有入口。算力节点页（pages/host-model.tsx）嵌入同一块面板（HostToolsPanel），只列 gate 与引擎要的开发
// 工具。受控 / Firecracker 节点的工具端点都答 409。
//
// 版面是一份工具目录（版面件在 features/agent-hosts/tool-board.tsx）：
//   - 标题栏读数：已就绪 / 需处理 / 未安装 / 进行中的条数。
//   - 筛选条：按名称搜索、按状态筛选；队列里有记录时下面是整条队列的进度条（执行中的动作、排队数、
//     失败数、「清除记录」）。
//   - 至多三组卡片网格，按依赖顺序：基础环境（devd、git、tmux）→ 开发工具（横贯整行的 gate 与它
//     管的 DEV_TOOLS）→ 创作工具（FFmpeg、CJK 字体、可选 ImageMagick，只给创作工作空间）。每项工具一张同形卡片：
//     状态色条、图标与名称、版本、读数、提示、这项工具最近一条队列记录、底部动作行（动作平铺，
//     卸载类靠右）。组级批量动作（基础环境的「安装 / 升级全部」，开发工具的「升级已安装」「安装全部」分开排，创作工具的「安装全部」）
//     与组级提示在组标题行。基础环境的批量是同步端点依次执行（BaseBatchDialog），不进队列。展示哪几组、
//     列哪些开发工具由调用处的 ToolScope 决定。
//
// 目录（catalog）是纯读数：每项工具的分组、名称、徽标与搜索词，标题栏读数与筛选都只看它；渲染时
// 再按种类配读数与动作（toolView）。新增工具在目录里加一条、在 toolView 里配一种渲染即可。
//
// 各项的读数与动作：
//   - devd：读数在主机行里（安装 / 检查 / 卸载走 /devd 端点）；建立工作空间时由建立任务装上。
//   - git / tmux：每次进页经 SSH 探一次；用主机上的包管理器装，要 root（同 devd 的 sudo 口令规则）。
//     tmux 是工作空间终端持久会话的前提，装完设备顺手刷新主机行里 devd 的 tmux 读数。
//   - 创作工具：FFmpeg、CJK 字体与可选 ImageMagick，同一次探测；安装共用主机队列与 sudo 规则。
//   - gate：同样现探；安装 / 升级以 SSH 用户身份跑设备自己的安装脚本，主机要有 curl 并能按选定
//     的地址访问设备——地址只能从设备自己公布的接入地址里选（内网 IP / 公网地址，
//     与「使用指南」同一份推导 features/access/access.tsx），不能手填；首次安装须选一把密钥（设备解封明文经 SSH 交给主机，会短暂出现在主机上
//     gate 的 argv 里——对话框里说明）。按下「安装 gate」只是把安装排进这台主机的动作队列（202）：
//     对话框立刻关闭，gate 卡片里出现这条动作的进度（排队 / 连接 / 探测 / 安装中的脉动进度条与
//     主机最近一行输出 / 结果），与开发工具的动作同一条队列、同一套陪等——切走页面照跑、回来
//     照样显示；失败的记录带原因与「重试」（重新打开安装对话框）。已装之后「升级 gate」跑 gate update，不动地址与密钥；
//     「设置 gate」重新选地址与密钥（gate bootstrap，验证通过才保存），不重装。
//     卸载跑 gate uninstall --yes。
//   - 开发工具（DEV_TOOLS）：每个一张卡，状态徽标（gate 安装 / 外部安装 / PATH 中检测到 / 未安装）、
//     版本与路径，动作是「安装」（PATH 上已有同名程序时叫「关联」；要 gate 已装且有密钥）、「升级」
//     （只对 gate 受管的安装与官方位置的工具）、「解除关联」「卸载」（卸载只对受管安装）——全部是
//     主机上 gate 自己的生命周期子命令，经 SSH 跑，不经手密钥；安装物由 gate 凭已保存的 Key 从设备
//     取得，可能要等几分钟。开发 / 项目工作空间的工具配置里，每张开发工具卡片另有「启动方式」：勾选经 gate、直接启动
//     （可以都勾、至少一种，没设过的两种都勾；PUT /admin/v1/workspaces/{id}/launch-modes，勾了即存），工作空间页
//     「新建终端或对话」只给勾了的方式（直连主机与 VM 工作空间一样）。算力节点页没有这一项。
//
// 开发工具与创作工具的动作、安装 gate 不在请求里同步等完：它们排进设备上这台主机的队列（POST
// …/tools/dev/{tool}/{action} 与批量的 …/tools/jobs 都答 202），由设备后台逐个执行；页面用 GET
// …/tools/jobs/wait 陪等（revision 变化或 30 秒回一帧），每帧带着队列（排队 / 执行中 / 最近结束）与
// 最近一次动作结束时复核到的整份读数。关掉弹框（或离开算力节点页）只是不再陪等，队列照跑；再打开先读一次快照
// 再接着陪等——所以升级不会被关弹框或切页打断，也能恢复显示。
//
// 零轮询：读数只在打开 / 刷新 / 动作之后重取一次；队列陪等是与媒体生成同类的人发起陪等例外。

import {
  CheckIcon,
  CircleDashedIcon,
  CircleMinusIcon,
  CircleXIcon,
  ClapperboardIcon,
  GitBranchIcon,
  ImageIcon,
  LanguagesIcon,
  Loader2Icon,
  PlayIcon,
  SearchXIcon,
  ServerCogIcon,
  SquareTerminalIcon,
  XIcon,
} from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { toast } from "sonner";

import logoUrl from "@/assets/logo.svg";
import { DevToolIcon } from "@/components/brand-icon";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import { Checkbox } from "@/components/ui/checkbox";
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { DevdDialog, type DevdMode, type Tone, devdBadge, needsSudoPassword, staleDaemon } from "@/features/agent-hosts/devd";
import { GateAddressSelect, useGateAddresses } from "@/features/agent-hosts/gate-address";
import {
  type FilterOption,
  GlyphIcon,
  type ToolFilter,
  ToolFilterBar,
  type ToolNote,
  ToolSection,
  type ToolState,
  ToolTile,
  type ToolView,
  toolState,
} from "@/features/agent-hosts/tool-board";
import { vmStateBadge } from "@/features/workspaces/vm-state";
import * as api from "@/lib/api";
import { useConfirm } from "@/lib/confirm";
import { fmtTime, fmtTimeSeconds } from "@/lib/format";
import { t } from "@/lib/i18n";
import { useResource } from "@/lib/use-resource";

import { type HeaderStat, RefreshButton, ResourceGate, StatInline, visibleStats } from "./page-shell";

type Run = (name: string, fn: () => Promise<unknown>) => void;

// ---- 只要一个 sudo 口令的动作（装 git / tmux / 创作工具）----

function SudoDialog({
  title,
  host,
  action,
  onClose,
  onDone,
}: {
  title: string;
  host: api.AgentHost;
  action: (password: string) => Promise<unknown>;
  onClose: () => void;
  onDone: () => void;
}): React.ReactElement {
  const [password, setPassword] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  return (
    <Dialog open onOpenChange={(open) => { if (!open && !busy) onClose(); }}>
      <DialogContent>
        <form
          className="flex flex-col gap-4"
          onSubmit={(event) => {
            event.preventDefault();
            setBusy(true);
            setError(null);
            action(password).then(
              () => {
                onDone();
                onClose();
              },
              (err: unknown) => {
                setBusy(false);
                setError(api.errorMessage(err));
              },
            );
          }}
        >
          <DialogHeader>
            <DialogTitle>{title}</DialogTitle>
          </DialogHeader>
          <code className="text-muted-foreground font-mono text-xs">{`${host.username}@${host.address}:${host.port}`}</code>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="tool-sudo-password">{t("sudo 口令")}</Label>
            <Input id="tool-sudo-password" type="password" value={password} required disabled={busy} autoComplete="new-password" onChange={(e) => setPassword(e.target.value)} />
          </div>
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
              {busy ? t("连接中…") : t("连接并安装")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

// ---- 基础环境「安装 / 升级全部」：守护进程、git、tmux 依次同步执行 ----

/** 基础环境批量里的一步：守护进程安装 / 重装，或经包管理器装 git / tmux。 */
interface BaseStep {
  key: "daemon" | api.HostPackage;
  label: string;
}

/**
 * 要做的步骤：没装的守护进程装上、版本不一致或异常的重装，没装的 git / tmux 装上（要有包管理器）。
 * 守护进程排在最前：装 tmux 时设备会顺手问一次守护进程、刷新它的 tmux 读数。
 */
function basePlan(tools: api.HostTools): BaseStep[] {
  const host = tools.host;
  const daemon = api.daemonName(host.kind) || "devd";
  const out: BaseStep[] = [];
  const canInstall = tools.daemon_version !== undefined && tools.daemon_version !== "" && host.status === "ready";
  if (canInstall && host.devd === undefined) out.push({ key: "daemon", label: t("安装 {name}", { name: daemon }) });
  else if (canInstall && devdBadge(host.devd, tools.daemon_version).tone !== "ok") out.push({ key: "daemon", label: t("重新安装 {name}", { name: daemon }) });
  if (tools.package_manager !== undefined) {
    if (!tools.git.installed) out.push({ key: "git", label: t("安装 git") });
    if (!tools.tmux.installed) out.push({ key: "tmux", label: t("安装 tmux") });
  }
  return out;
}

type StepState = "pending" | "running" | "done" | "failed" | "skipped";

function StepIcon({ state }: { state: StepState }): React.ReactElement {
  switch (state) {
    case "running":
      return <Loader2Icon className="text-signal-ok size-4 shrink-0 animate-spin" />;
    case "done":
      return <CheckIcon className="text-signal-ok size-4 shrink-0" />;
    case "failed":
      return <CircleXIcon className="text-signal-danger size-4 shrink-0" />;
    case "skipped":
      return <CircleMinusIcon className="text-muted-foreground size-4 shrink-0" />;
    default:
      return <CircleDashedIcon className="text-muted-foreground size-4 shrink-0" />;
  }
}

function stepStateLabel(state: StepState): string {
  switch (state) {
    case "running":
      return t("执行中…");
    case "done":
      return t("完成");
    case "failed":
      return t("失败");
    case "skipped":
      return t("未执行");
    default:
      return t("等待");
  }
}

/**
 * 依次执行基础环境的步骤：每一步都是同步端点、都要 root，sudo 口令（要的话）只填一次、各步共用。
 * 某一步失败即停下，后面的标「未执行」；再按一次只重跑没完成的步骤。每步之后都重取一次读数。
 */
function BaseBatchDialog({
  host,
  steps,
  onClose,
  onStep,
}: {
  host: api.AgentHost;
  steps: BaseStep[];
  onClose: () => void;
  /** 一步结束（成败都算）：页面重取读数。 */
  onStep: () => void;
}): React.ReactElement {
  const askPassword = needsSudoPassword(host);
  const [password, setPassword] = useState("");
  const [states, setStates] = useState<StepState[]>(() => steps.map(() => "pending"));
  const [error, setError] = useState<string | null>(null);
  const [running, setRunning] = useState(false);
  const allDone = states.every((s) => s === "done");
  const retry = states.some((s) => s === "failed");

  async function start(event: React.FormEvent): Promise<void> {
    event.preventDefault();
    setRunning(true);
    setError(null);
    const next = states.map((s): StepState => (s === "done" ? "done" : "pending"));
    for (const [i, step] of steps.entries()) {
      if (next[i] === "done") continue;
      next[i] = "running";
      setStates([...next]);
      try {
        await (step.key === "daemon" ? api.installDevd(host.id, { password }) : api.installHostPackage(host.id, step.key, password));
        next[i] = "done";
        setStates([...next]);
        onStep();
      } catch (err) {
        next[i] = "failed";
        for (let j = i + 1; j < steps.length; j++) next[j] = "skipped";
        setStates([...next]);
        setError(`${step.label}：${api.errorMessage(err)}`);
        setRunning(false);
        onStep();
        return;
      }
    }
    setRunning(false);
    toast(t("基础环境已全部就绪"));
  }

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !running) onClose(); }}>
      <DialogContent>
        <form className="flex flex-col gap-4" onSubmit={(event) => void start(event)}>
          <DialogHeader>
            <DialogTitle>{t("安装 / 升级基础环境")}</DialogTitle>
          </DialogHeader>
          <code className="text-muted-foreground font-mono text-xs">{`${host.username}@${host.address}:${host.port}`}</code>
          <p className="text-muted-foreground text-xs leading-5">
            {t("按顺序在主机上执行，每一步都要 root；某一步失败即停下，再按一次只重跑没完成的步骤。")}
          </p>
          <ol className="divide-y rounded-md border">
            {steps.map((step, i) => {
              const state = states[i] ?? "pending";
              return (
                <li key={step.key} className="flex items-center gap-2.5 px-3 py-2 text-sm">
                  <StepIcon state={state} />
                  <span className={state === "skipped" ? "text-muted-foreground" : ""}>{step.label}</span>
                  <span className={`ml-auto text-xs ${state === "failed" ? "text-signal-danger" : "text-muted-foreground"}`}>{stepStateLabel(state)}</span>
                </li>
              );
            })}
          </ol>
          {askPassword && !allDone ? (
            <div className="flex flex-col gap-1.5">
              <Label htmlFor="base-sudo-password">{t("sudo 口令")}</Label>
              <Input id="base-sudo-password" type="password" value={password} required disabled={running} autoComplete="new-password" onChange={(e) => setPassword(e.target.value)} />
            </div>
          ) : null}
          {error === null ? null : (
            <p role="alert" className="text-destructive text-sm break-words">
              {error}
            </p>
          )}
          <DialogFooter>
            {allDone ? (
              <Button type="button" onClick={onClose}>{t("完成")}</Button>
            ) : (
              <>
                <Button type="button" variant="outline" disabled={running} onClick={onClose}>
                  {t("取消")}
                </Button>
                <Button type="submit" disabled={running}>
                  {running ? <Loader2Icon className="animate-spin" /> : null}
                  {running ? t("执行中…") : retry ? t("重试未完成的步骤") : t("开始（{n} 步）", { n: steps.length })}
                </Button>
              </>
            )}
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

// ---- 安装 gate / 设置 gate：选地址与 API 密钥 ----

/** install = 首次安装（跑设备的安装脚本）；config = 已装之后重新选地址与密钥（gate bootstrap）。 */
type GateDialogMode = "install" | "config";

function GateDialog({
  mode,
  tools,
  onClose,
  onDone,
  onQueued,
}: {
  mode: GateDialogMode;
  tools: api.HostTools;
  onClose: () => void;
  /** 设置 gate 完成：整份新读数。 */
  onDone: (next: api.HostTools) => void;
  /** 安装 gate 已排进队列：那一帧队列快照（对话框随即关闭，进度在 gate 卡片里）。 */
  onQueued: (frame: api.HostDevToolJobs) => void;
}): React.ReactElement {
  const saved = tools.gate.base_url ?? "";
  const addresses = useGateAddresses(saved);
  const options = addresses.options;
  const [base, setBase] = useState("");
  const [keys, setKeys] = useState<api.ApiKey[] | null>(null);
  const [keyID, setKeyID] = useState<string>(tools.gate.configured ? "keep" : "");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const needKey = !tools.gate.configured;

  useEffect(() => {
    api.listKeys().then(
      (r) => setKeys(r.keys.filter((k) => k.plaintext_available && !k.disabled)),
      (err: unknown) => setError(api.errorMessage(err)),
    );
  }, []);
  // 地址清单到达时按缺省规则填初值（之后由管理员改）。
  const [seeded, setSeeded] = useState(false);
  if (!seeded && options !== null) {
    setSeeded(true);
    setBase(addresses.initial);
    if (addresses.error !== null) setError(addresses.error);
  }

  function submit(event: React.FormEvent): void {
    event.preventDefault();
    if (base === "") {
      setError(t("请选一个主机访问本设备的地址"));
      return;
    }
    if (keyID === "") {
      setError(t("请选一把密钥"));
      return;
    }
    setBusy(true);
    setError(null);
    const input = { base_url: base, ...(keyID === "keep" ? {} : { key_id: Number(keyID) }) };
    const failed = (err: unknown): void => {
      setBusy(false);
      setError(api.errorMessage(err));
    };
    if (mode === "install") {
      // 只是入队：设备答 202 就关对话框，之后的进度在 gate 卡片里、由页面陪等。
      api.installHostGate(tools.host.id, input).then(
        (frame) => {
          toast(t("安装 gate 已排进队列，进度显示在 gate 卡片里"));
          onQueued(frame);
          onClose();
        },
        failed,
      );
      return;
    }
    api.configureHostGate(tools.host.id, input).then(
      (next) => {
        toast(t("gate 设置已保存"));
        onDone(next);
        onClose();
      },
      failed,
    );
  }

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !busy) onClose(); }}>
      <DialogContent>
        <form className="flex flex-col gap-4" onSubmit={submit}>
          <DialogHeader>
            <DialogTitle>{mode === "install" ? t("安装 gate") : t("设置 gate")}</DialogTitle>
          </DialogHeader>
          <code className="text-muted-foreground font-mono text-xs">{`${tools.host.username}@${tools.host.address}:${tools.host.port}`}</code>
          {mode === "config" ? (
            <p className="text-muted-foreground text-xs">
              {t("gate 先用新地址与密钥访问设备，验证通过才保存，失败保留原设置。主机上 gate 之后启动的开发工具都用这组设置，用量记在所选密钥名下；正在运行的工具不受影响。")}
            </p>
          ) : null}
          <GateAddressSelect
            value={base}
            onChange={setBase}
            options={options}
            error={addresses.error}
            disabled={busy}
            fallbackHint={mode === "install" ? t("主机上的 curl 会从这个地址取安装脚本与压缩包，gate 之后也用它访问设备。") : t("gate 之后用这个地址访问设备、升级自己。")}
          />
          <div className="flex flex-col gap-1.5">
            <Label>{t("API密钥")}</Label>
            <Select value={keyID} disabled={busy || keys === null} onValueChange={setKeyID}>
              <SelectTrigger className="w-full">
                <SelectValue placeholder={t("未选择")} />
              </SelectTrigger>
              <SelectContent>
                {needKey ? null : <SelectItem value="keep">{t("沿用主机上已保存的密钥")}</SelectItem>}
                {(keys ?? []).map((k) => (
                  <SelectItem key={k.id} value={String(k.id)}>
                    {k.label === "" ? `${k.display_prefix}…${k.display_last4}` : `${k.label} · ${k.display_prefix}…${k.display_last4}`}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <p className="text-muted-foreground text-xs">
              {t("密钥明文由设备解封后经 SSH 交给主机、写进主机上 gate 的配置；写入过程中会短暂出现在主机上 gate 的命令行参数里。")}
            </p>
          </div>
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
              {mode === "install" ? (busy ? t("排队中…") : t("安装 gate")) : busy ? t("保存中…") : t("保存设置")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

// ---- gate 管的开发工具与动作队列 ----

function devToolLabel(name: api.HostDevToolJob["tool"]): string {
  if (name === "studio/ffmpeg") return "FFmpeg";
  if (name === "studio/fonts-cjk") return t("CJK 字体");
  if (name === "studio/imagemagick") return "ImageMagick";
  return api.DEV_TOOLS.find((d) => d.id === name)?.label ?? name;
}

function devToolBadge(dev: api.HostDevTool): { label: string; tone: Tone } {
  if (dev.linked) return dev.origin === "external" ? { label: t("外部安装"), tone: "ok" } : { label: t("gate 安装"), tone: "ok" };
  if (dev.found !== undefined && dev.found !== "") return { label: t("PATH 中检测到"), tone: "warn" };
  return { label: t("未安装"), tone: "none" };
}

function actionLabel(action: api.HostDevToolAction, dev: api.HostDevTool | undefined): string {
  switch (action) {
    case "install":
      return dev !== undefined && !dev.linked && dev.found !== undefined && dev.found !== "" ? t("关联") : t("安装");
    case "update":
      return t("升级");
    case "disconnect":
      return t("解除关联");
    case "uninstall":
      return t("卸载");
  }
}

function stageLabel(job: api.HostDevToolJob): string {
  switch (job.stage) {
    case "connecting":
      return t("连接主机…");
    case "probing":
      if (job.tool.startsWith("studio/")) return t("探测主机上的创作工具…");
      return job.tool === api.GATE_JOB_TOOL ? t("探测主机上的 curl 与已有的 gate…") : t("探测主机上的 gate…");
    case "verifying":
      return t("复核读数…");
    default:
      if (job.tool.startsWith("studio/")) return t("主机正在通过包管理器安装，可能要几分钟…");
      if (job.tool === api.GATE_JOB_TOOL) return t("主机正在从设备取安装脚本与压缩包、校验并安装 gate，随后验证地址与密钥…");
      return job.action === "install" || job.action === "update" ? t("gate 正在取官方安装物并安装（先官方源，不可达再经设备），可能要几分钟…") : t("gate 执行中…");
  }
}

function isActive(job: api.HostDevToolJob): boolean {
  return job.status === "queued" || job.status === "running";
}

/** 已用时长（按帧到达时刻算，不起定时器：每条进度行都会带来一帧）。 */
function elapsed(job: api.HostDevToolJob): string {
  if (job.started_at === undefined) return "";
  const s = Math.max(0, Math.round((Date.now() - Date.parse(job.started_at)) / 1000));
  return s < 60 ? t("{n} 秒", { n: s }) : t("{m} 分 {s} 秒", { m: Math.floor(s / 60), s: s % 60 });
}

/** 一条进度条：percent 缺席即不定长（脉动）。 */
function ProgressBar({ percent, label }: { percent: number | undefined; label: string }): React.ReactElement {
  return (
    <div role="progressbar" aria-label={label} aria-valuemin={0} aria-valuemax={100} {...(percent === undefined ? {} : { "aria-valuenow": Math.min(100, percent) })}
      className="bg-muted h-1.5 w-full overflow-hidden rounded-full">
      {percent === undefined ? (
        <div className="bg-primary/60 h-full w-full animate-pulse" />
      ) : (
        <div className="bg-primary h-full transition-[width] duration-500" style={{ width: `${Math.min(100, percent)}%` }} />
      )}
    </div>
  );
}

/** 一项工具卡片里的队列记录：排队 / 执行中（进度条）/ 成功 / 失败 / 已取消。 */
function JobStatus({
  job,
  position,
  dev,
  onCancel,
  onRetry,
}: {
  job: api.HostDevToolJob;
  /** 排队中的位次（1 起）。 */
  position: number;
  dev: api.HostDevTool | undefined;
  onCancel: () => void;
  onRetry: () => void;
}): React.ReactElement {
  const action = actionLabel(job.action, dev);
  const label = `${devToolLabel(job.tool)} · ${action}`;
  const dismiss = (
    <Button size="icon-xs" variant="ghost" className="shrink-0" aria-label={isActive(job) ? t("取消") : t("清除")} title={isActive(job) ? t("取消") : t("清除")} onClick={onCancel}>
      <XIcon />
    </Button>
  );
  const finishedAt = job.finished_at === undefined ? null : <span className="text-muted-foreground whitespace-nowrap tabular-nums">{fmtTimeSeconds(job.finished_at)}</span>;
  switch (job.status) {
    case "queued":
      return (
        <div className="flex flex-col gap-1 text-xs">
          <div className="flex items-center gap-2">
            <Badge variant="secondary" className="shrink-0">{t("排队中 · 第 {n} 位", { n: position })}</Badge>
            <span className="flex-1" />
            {dismiss}
          </div>
          <p className="text-muted-foreground leading-4">{t("等待前面的动作完成后自动开始")}</p>
        </div>
      );
    case "running":
      return (
        <div className="flex min-w-0 flex-col gap-1.5 text-xs">
          <div className="flex items-center gap-2">
            <Loader2Icon className="text-signal-ok size-3.5 shrink-0 animate-spin" />
            <span className="font-medium">{action}</span>
            {job.percent === undefined ? null : <span className="tabular-nums">{job.percent}%</span>}
            <span className="text-muted-foreground ml-auto tabular-nums">{elapsed(job)}</span>
            {dismiss}
          </div>
          <ProgressBar percent={job.percent} label={label} />
          <p className="text-muted-foreground leading-4">{stageLabel(job)}</p>
          {job.line === undefined || job.line === "" ? null : (
            <code className="text-muted-foreground truncate font-mono text-[11px]" title={job.output}>{job.line}</code>
          )}
        </div>
      );
    case "succeeded":
      return (
        <div className="flex min-w-0 flex-col gap-1 text-xs">
          <div className="flex items-center gap-2">
            <CheckIcon className="text-signal-ok size-3.5 shrink-0" />
            <span className="text-signal-ok whitespace-nowrap">{t("{action}完成", { action })}</span>
            {finishedAt}
            <span className="flex-1" />
            {dismiss}
          </div>
          {job.output === undefined || job.output === "" ? null : (
            <code className="text-muted-foreground truncate font-mono text-[11px]" title={job.output}>{job.output.split("\n").pop()}</code>
          )}
        </div>
      );
    case "cancelled":
      return (
        <div className="text-muted-foreground flex items-center gap-2 text-xs">
          <span>{t("{action}已取消", { action })}</span>
          {finishedAt}
          <span className="flex-1" />
          <Button size="xs" variant="ghost" onClick={onRetry}>{t("重试")}</Button>
          {dismiss}
        </div>
      );
    default:
      return (
        <div className="flex min-w-0 flex-col gap-1 text-xs">
          <div className="flex items-center gap-2">
            <CircleXIcon className="text-signal-danger size-3.5 shrink-0" />
            <span className="text-signal-danger whitespace-nowrap">{t("{action}失败", { action })}</span>
            {finishedAt}
            <span className="flex-1" />
            <Button size="xs" variant="ghost" onClick={onRetry}>{t("重试")}</Button>
            {dismiss}
          </div>
          {job.error === undefined || job.error === "" ? null : <p className="text-signal-danger leading-4 break-words whitespace-pre-wrap">{job.error}</p>}
        </div>
      );
  }
}

/** 整条队列的进度：执行中的那一项、排队数、失败数与这一轮已结束 / 全部。 */
function QueueStrip({ jobs, onClear }: { jobs: api.HostDevToolJob[]; onClear: () => void }): React.ReactElement {
  const active = jobs.filter(isActive);
  const running = jobs.find((j) => j.status === "running");
  const waiting = jobs.filter((j) => j.status === "queued").length;
  const failed = jobs.filter((j) => j.status === "failed").length;
  const done = jobs.length - active.length;
  return (
    <div aria-live="polite" className="bg-card flex flex-wrap items-center gap-x-3 gap-y-1.5 rounded-lg border px-3 py-2 text-xs shadow-xs">
      {active.length > 0 ? <Loader2Icon className="text-signal-ok size-3.5 shrink-0 animate-spin" /> : <CheckIcon className="text-signal-ok size-3.5 shrink-0" />}
      <span className="font-medium">{t("动作队列")}</span>
      {running !== undefined ? (
        <span className="min-w-0 truncate">{`${devToolLabel(running.tool)} · ${actionLabel(running.action, undefined)}`}</span>
      ) : active.length === 0 ? (
        <span className="text-muted-foreground">{t("全部动作已结束")}</span>
      ) : null}
      {waiting === 0 ? null : <span className="text-muted-foreground">{t("另有 {n} 项排队", { n: waiting })}</span>}
      {failed === 0 ? null : <span className="text-signal-danger">{t("{n} 项失败", { n: failed })}</span>}
      <div className="flex min-w-32 flex-1 items-center gap-2">
        <ProgressBar percent={jobs.length === 0 ? 0 : Math.round((done * 100) / jobs.length)} label={t("队列进度")} />
        <span className="text-muted-foreground whitespace-nowrap tabular-nums">{t("队列 {done} / {total}", { done, total: jobs.length })}</span>
      </div>
      {done === 0 ? null : <Button size="xs" variant="ghost" onClick={onClear}>{t("清除记录")}</Button>}
    </div>
  );
}

/**
 * 程序装在官方位置的工具：Claude Code、Codex 与 Grok Build 一台主机只有一份，gate 的升级与
 * 工具自己的 update 效果相同（外部安装交给它自己的 update），任何卸载都不删除它。
 */
const OFFICIAL_LOCATION_TOOLS: readonly string[] = ["claude", "codex", "grok"];

/** gate 能不能升级这个已关联的工具：受管安装都能；官方位置的工具不论来源都能。 */
function updatable(dev: api.HostDevTool): boolean {
  return dev.linked && (dev.origin !== "external" || OFFICIAL_LOCATION_TOOLS.includes(dev.name));
}

/** gate 能不能卸载这个工具的程序：官方位置的工具 gate 不删除。 */
function removable(dev: api.HostDevTool): boolean {
  return dev.linked && dev.origin !== "external" && !OFFICIAL_LOCATION_TOOLS.includes(dev.name);
}

/**
 * 开发工具组的批量动作要排的项，两种分开：「安装全部」只装没关联的（PATH 上有就是关联），已装的不动；「升级已安装」
 * 只升级能升级的已关联工具，不装新的。不能升级的外部安装两者都不动。
 */
function batchPlan(tools: api.HostTools, scope: ToolScope, action: "install" | "update"): { tool: api.DevTool; action: api.HostDevToolAction }[] {
  return tools.dev_tools
    .filter((dev) => inScope(scope, dev.name) && (action === "install" ? !dev.linked : updatable(dev)))
    .map((dev) => ({ tool: dev.name, action }));
}

// ---- 目录：每项工具的分组、名称、徽标与搜索词 ----

type SectionID = "base" | "dev" | "studio";

/**
 * 一处要展示的工具范围：工作空间的工具配置是基础环境 + 开发工具（创作工作空间再加创作工具）；算力节点页只要
 * 开发工具一组、只列引擎用得到的那几个，组名叫「引擎工具」（它的守护进程 modeld 在自己那张卡上管）。
 */
export interface ToolScope {
  sections: readonly SectionID[];
  /** 开发工具卡片上的「启动方式」（只有开发 / 项目工作空间的工具配置给）。 */
  launch?: LaunchSetting | undefined;
  /** 只列这些开发工具；缺省全部。 */
  devTools?: readonly api.DevTool[] | undefined;
  /** 开发工具一组的标题与说明；缺省「开发工具」。 */
  devTitle?: string | undefined;
  devDescription?: string | undefined;
}

/** 工作空间里每个开发工具的启动方式：读数、保存中的工具与改动回调由工具配置弹框持有。 */
interface LaunchSetting {
  modes: api.LaunchModes;
  /** 正在保存的那个工具；保存期间全部勾选禁用。 */
  saving: api.DevTool | null;
  onChange: (tool: api.DevTool, modes: api.LaunchMode[]) => void;
}

function inScope(scope: ToolScope, tool: api.DevTool): boolean {
  return scope.devTools === undefined || scope.devTools.includes(tool);
}

interface StudioRow {
  name: api.StudioTool;
  label: string;
  installed: boolean;
  ready: boolean;
  version: string | undefined;
  required: boolean;
}

function studioRows(tools: api.HostTools): StudioRow[] {
  const st = tools.studio;
  const ffReady = st.ffmpeg.installed && st.ffmpeg.ffprobe && st.ffmpeg.h264 && st.ffmpeg.aac && st.ffmpeg.subtitles;
  return [
    { name: "ffmpeg", label: "FFmpeg", installed: st.ffmpeg.installed, ready: ffReady, version: st.ffmpeg.version, required: true },
    { name: "fonts-cjk", label: t("CJK 字体"), installed: st.fonts_cjk.count > 0, ready: st.fonts_cjk.count > 0, version: st.fonts_cjk.family, required: true },
    { name: "imagemagick", label: "ImageMagick", installed: st.imagemagick.installed, ready: st.imagemagick.installed, version: st.imagemagick.version, required: false },
  ];
}

function versionBadge(installed: boolean, version: string | undefined, embedded: string | undefined): { label: string; tone: Tone } {
  if (!installed) return { label: t("未安装"), tone: "none" };
  if (embedded !== undefined && embedded !== "" && version !== undefined && version !== "" && version !== embedded) {
    return { label: t("版本不一致"), tone: "warn" };
  }
  return { label: t("已安装"), tone: "ok" };
}

function packageBadge(reading: api.HostToolPackage): { label: string; tone: Tone } {
  return reading.installed ? { label: t("已安装"), tone: "ok" } : { label: t("未安装"), tone: "none" };
}

function studioBadge(row: StudioRow): { label: string; tone: Tone } {
  if (row.ready) return { label: t("就绪"), tone: "ok" };
  return row.installed ? { label: t("部分就绪"), tone: "warn" } : { label: t("未安装"), tone: "none" };
}

type ToolItem =
  | { kind: "daemon" }
  | { kind: "package"; name: api.HostPackage }
  | { kind: "gate" }
  | { kind: "dev"; dev: api.HostDevTool }
  | { kind: "studio"; row: StudioRow };

interface CatalogEntry {
  key: string;
  section: SectionID;
  name: string;
  badge: { label: string; tone: Tone };
  /** 这项工具在队列记录里的 tool 值；同步动作的工具（守护进程、git、tmux）没有。 */
  jobTool?: api.HostDevToolJob["tool"];
  /** 同步动作进行中时页面 busy 的取值。 */
  busyNames: string[];
  /** 小写的搜索词：名称、标识与程序名。 */
  keywords: string;
  item: ToolItem;
}

function catalog(tools: api.HostTools, scope: ToolScope): CatalogEntry[] {
  const daemon = api.daemonName(tools.host.kind) || "devd";
  const entry = (e: Omit<CatalogEntry, "keywords">, extra = ""): CatalogEntry => ({ ...e, keywords: `${e.name} ${e.key} ${extra}`.toLowerCase() });
  const all = [
    entry({ key: "daemon", section: "base", name: daemon, badge: devdBadge(tools.host.devd, tools.daemon_version), busyNames: ["devd-check"], item: { kind: "daemon" } }),
    entry({ key: "git", section: "base", name: "git", badge: packageBadge(tools.git), busyNames: ["git"], item: { kind: "package", name: "git" } }),
    entry({ key: "tmux", section: "base", name: "tmux", badge: packageBadge(tools.tmux), busyNames: ["tmux"], item: { kind: "package", name: "tmux" } }),
    entry({
      key: "gate",
      section: "dev",
      name: "gate",
      badge: versionBadge(tools.gate.installed, tools.gate.version, tools.gate_version),
      jobTool: api.GATE_JOB_TOOL,
      busyNames: ["gate-update", "gate-uninstall"],
      item: { kind: "gate" },
    }),
    ...tools.dev_tools.map((dev) =>
      entry(
        { key: `dev:${dev.name}`, section: "dev", name: devToolLabel(dev.name), badge: devToolBadge(dev), jobTool: dev.name, busyNames: [], item: { kind: "dev", dev } },
        devToolProgram(dev.name),
      ),
    ),
    ...studioRows(tools).map((row) =>
      entry({ key: `studio:${row.name}`, section: "studio", name: row.label, badge: studioBadge(row), jobTool: `studio/${row.name}`, busyNames: [], item: { kind: "studio", row } }),
    ),
  ];
  return all.filter((e) => scope.sections.includes(e.section) && (e.item.kind !== "dev" || inScope(scope, e.item.dev.name)));
}

function devToolProgram(name: api.DevTool): string {
  return api.DEV_TOOLS.find((d) => d.id === name)?.program ?? name;
}

function entryActive(e: CatalogEntry, jobs: api.HostDevToolJob[], busy: string | null): boolean {
  if (busy !== null && e.busyNames.includes(busy)) return true;
  return e.jobTool !== undefined && jobs.some((j) => j.tool === e.jobTool && isActive(j));
}

/** 标题栏读数：与筛选同一口径。 */
function headerStats(tools: api.HostTools, jobs: api.HostDevToolJob[], scope: ToolScope): HeaderStat[] {
  const states = catalog(tools, scope).map((e) => toolState(e.badge.tone));
  const count = (s: ToolState): number => states.filter((x) => x === s).length;
  return [
    { key: "ready", label: t("已就绪"), value: count("ready"), tone: "ok" },
    { key: "attention", label: t("需处理"), value: count("attention"), tone: "warn" },
    { key: "missing", label: t("未安装"), value: count("missing"), tone: "idle" },
    { key: "active", label: t("进行中"), value: jobs.filter(isActive).length, tone: "ok" },
  ];
}

// ---- 渲染：按种类配读数与动作 ----

interface BoardContext {
  tools: api.HostTools;
  jobs: api.HostDevToolJob[];
  busy: string | null;
  run: Run;
  replace: (next: api.HostTools) => void;
  confirm: ReturnType<typeof useConfirm>;
  onDevd: (mode: DevdMode) => void;
  onPackage: (name: api.HostPackage) => void;
  onBaseBatch: (steps: BaseStep[]) => void;
  onStudioInstall: (names: api.StudioTool[], batch?: boolean) => void;
  onGateInstall: () => void;
  onGateConfig: () => void;
  onEnqueue: (specs: { tool: api.DevTool; action: api.HostDevToolAction }[]) => void;
  onCancelJob: (job: api.HostDevToolJob) => void;
  launch?: LaunchSetting | undefined;
}

const dash = (v: string | undefined): string => (v === undefined || v === "" ? "—" : v);

/** 名称下那一行的版本：长串截断，悬停看全文。 */
function versionLine(v: string | undefined): React.ReactNode {
  return v === undefined || v === "" ? undefined : <span title={v}>{v}</span>;
}

/** 这项工具最近一条队列记录：进行中的那条，否则最近结束的（清除之前一直留着）。 */
function latestJob(jobs: api.HostDevToolJob[], tool: api.HostDevToolJob["tool"]): api.HostDevToolJob | undefined {
  const mine = jobs.filter((j) => j.tool === tool);
  return mine.find(isActive) ?? mine[mine.length - 1];
}

function jobView(ctx: BoardContext, job: api.HostDevToolJob | undefined, dev: api.HostDevTool | undefined, onRetry: () => void): React.ReactNode {
  if (job === undefined) return undefined;
  const position = ctx.jobs.filter((j) => j.status === "queued").findIndex((j) => j.id === job.id) + 1;
  return <JobStatus job={job} position={position} dev={dev} onCancel={() => ctx.onCancelJob(job)} onRetry={onRetry} />;
}

const DANGER_BUTTON = "text-destructive hover:text-destructive";

function daemonView(ctx: BoardContext, base: Pick<ToolView, "key" | "name" | "badge">): ToolView {
  const { busy, run } = ctx;
  const host = ctx.tools.host;
  const daemonVersion = ctx.tools.daemon_version;
  const devd = host.devd;
  const daemon = base.name;
  const canInstall = daemonVersion !== undefined && daemonVersion !== "";
  const notes: ToolNote[] = [];
  if (staleDaemon(devd, daemonVersion)) notes.push({ tone: "warn", text: t("本固件内嵌 {version}，请重新安装 {name}", { version: daemonVersion ?? "", name: daemon }) });
  if (devd?.last_error !== undefined && devd.last_error !== "") notes.push({ tone: "alert", text: devd.last_error });
  const primary = devd === undefined || base.badge.tone !== "ok";
  return {
    ...base,
    icon: <GlyphIcon><ServerCogIcon /></GlyphIcon>,
    subtitle: versionLine(devd?.version),
    description: t("工作空间的守护进程：终端、文件与 git 都经它到达这台主机。"),
    facts: [
      { label: t("固件内嵌"), value: <code className="font-mono">{canInstall ? daemonVersion : "—"}</code> },
      { label: t("终端持久会话"), value: devd === undefined ? "—" : devd.tmux ? t("可用（tmux）") : <span className="text-muted-foreground">{t("不可用")}</span> },
      { label: t("最近检查"), value: devd?.last_checked_at === undefined || devd.last_checked_at === "" ? "—" : fmtTime(devd.last_checked_at), wide: true },
    ],
    notes,
    actions: (
      <>
        <Button size="sm" variant={primary ? "default" : "outline"} disabled={busy !== null || !canInstall || host.status !== "ready"} onClick={() => ctx.onDevd("install")}>
          {devd === undefined ? t("安装 {name}", { name: daemon }) : t("重新安装 {name}", { name: daemon })}
        </Button>
        {devd === undefined ? null : (
          <>
            <Button size="sm" variant="outline" disabled={busy !== null}
              onClick={() => run("devd-check", () => api.checkDevd(host.id).then((r) => {
                toast(r.host.devd?.status === "ready" ? t("{name} 连接正常", { name: daemon }) : t("{name} 检查未通过", { name: daemon }));
                return r;
              }))}>
              {busy === "devd-check" ? <Loader2Icon className="animate-spin" /> : null}
              {t("检查")}
            </Button>
            <Button size="sm" variant="ghost" className={`ml-auto ${DANGER_BUTTON}`} disabled={busy !== null} onClick={() => ctx.onDevd("uninstall")}>
              {t("卸载")}
            </Button>
          </>
        )}
      </>
    ),
  };
}

function packageView(ctx: BoardContext, base: Pick<ToolView, "key" | "name" | "badge">, name: api.HostPackage): ToolView {
  const { tools, busy } = ctx;
  const reading = name === "git" ? tools.git : tools.tmux;
  const notes: ToolNote[] = [];
  if (!reading.installed && name === "tmux") notes.push({ tone: "muted", text: t("没有 tmux 时，工作空间的终端退化为普通登录 shell：断开即结束，会话不能保留。") });
  if (!reading.installed && tools.package_manager === undefined) {
    notes.push({ tone: "warn", text: name === "git" ? t("主机上没有认得的包管理器，请手工安装 git。") : t("主机上没有认得的包管理器，请手工安装 tmux。") });
  }
  return {
    ...base,
    icon: <GlyphIcon>{name === "git" ? <GitBranchIcon /> : <SquareTerminalIcon />}</GlyphIcon>,
    subtitle: versionLine(reading.version),
    description: name === "git" ? t("工作空间的版本管理；多数开发工具也要用到它。") : t("工作空间终端的持久会话：浏览器断开后会话仍在，回来接着用。"),
    facts: [{ label: t("包管理器"), value: <code className="font-mono">{dash(tools.package_manager)}</code> }],
    notes,
    actions: reading.installed ? undefined : (
      <Button size="sm" disabled={busy !== null || tools.package_manager === undefined} onClick={() => ctx.onPackage(name)}>
        {busy === name ? <Loader2Icon className="animate-spin" /> : null}
        {name === "git" ? t("安装 git") : t("安装 tmux")}
      </Button>
    ),
  };
}

function gateView(ctx: BoardContext, base: Pick<ToolView, "key" | "name" | "badge">): ToolView {
  const { tools, busy, run, jobs, confirm } = ctx;
  const host = tools.host;
  const gate = tools.gate;
  const canInstall = tools.curl && tools.gate_version !== undefined && tools.gate_version !== "";
  // 队列里有动作在跑时不动 gate 本身（升级 / 设置 / 卸载会跟它抢 config.json；安装 gate 也在
  // 这条队列里）。
  const jobsActive = jobs.some(isActive);
  const noAddress = gate.base_url === undefined || gate.base_url === "";
  const queueBusy = jobsActive ? t("队列里还有动作在排队或执行，结束后才能动 gate 本身。") : undefined;
  const notes: ToolNote[] = [];
  if (!tools.curl) notes.push({ tone: "warn", text: t("主机上没有 curl：安装 gate 要用它从设备取安装脚本与压缩包，请先安装 curl。") });
  if (gate.installed && !gate.configured) notes.push({ tone: "warn", text: t("主机上的 gate 还没有 API 密钥：用「设置 gate」选一把，开发工具才能安装与使用。") });
  if (tools.output !== undefined && tools.output !== "") {
    notes.push({ tone: "muted", text: <span className="block font-mono text-[11px] whitespace-pre-wrap">{tools.output}</span> });
  }
  return {
    ...base,
    wide: true,
    icon: <img src={logoUrl} alt="" aria-hidden="true" className="size-8 shrink-0 rounded-lg" />,
    subtitle: gate.installed ? versionLine(gate.path) : undefined,
    description: t("开发工具引导器：保存设备地址与 API 密钥，负责安装、关联、升级与启动下面的开发工具。"),
    facts: [
      { label: t("版本"), value: <code className="font-mono">{dash(gate.version)}</code> },
      { label: t("固件内嵌"), value: <code className="font-mono">{dash(tools.gate_version)}</code> },
      { label: t("设备地址"), value: <code className="font-mono">{gate.installed ? dash(gate.base_url) : "—"}</code>, title: gate.base_url },
      {
        label: t("API密钥"),
        value: !gate.installed ? "—" : !gate.configured ? (
          <span className="text-signal-alert">{t("未写入")}</span>
        ) : gate.access?.key_unknown === true ? (
          <span className="text-signal-alert" title={t("主机上 gate 保存的密钥不是这台设备上现有的密钥（可能已归档或删除），经 gate 启动会被拒绝：用「设置 gate」换一把。")}>{t("已写入（认不出）")}</span>
        ) : gate.access?.key_label !== undefined ? (
          <span className={gate.access.key_disabled === true ? "text-signal-alert" : undefined}>
            {gate.access.key_disabled === true ? t("{label}（已停用）", { label: gate.access.key_label }) : gate.access.key_label}
          </span>
        ) : t("已写入"),
      },
    ],
    notes,
    job: jobView(ctx, latestJob(jobs, api.GATE_JOB_TOOL), undefined, ctx.onGateInstall),
    actions: gate.installed ? (
      <>
        <Button size="sm" variant={base.badge.tone === "warn" ? "default" : "outline"} disabled={busy !== null || jobsActive || noAddress}
          title={noAddress ? t("主机上 gate 没有设备地址：请先设置 gate。") : queueBusy}
          onClick={() => run("gate-update", () => api.updateHostGate(host.id).then((next) => {
            toast(next.gate.version !== undefined && next.gate.version !== "" && next.gate.version !== gate.version
              ? t("gate 已升级到 {version}", { version: next.gate.version })
              : t("gate 已是最新版本"));
            ctx.replace(next);
            return next;
          }))}>
          {busy === "gate-update" ? <Loader2Icon className="animate-spin" /> : null}
          {t("升级 gate")}
        </Button>
        <Button size="sm" variant={gate.configured ? "outline" : "default"} disabled={busy !== null || jobsActive} title={queueBusy} onClick={ctx.onGateConfig}>
          {t("设置 gate")}
        </Button>
        <Button size="sm" variant="ghost" className={`ml-auto ${DANGER_BUTTON}`} disabled={busy !== null || jobsActive} title={queueBusy}
          onClick={() => {
            void confirm({
              title: t("卸载 gate？"),
              body: <p>{t("删除主机上的 gate 程序、全部工具接入以及保存的设备地址与密钥；工具程序与会话保留。")}</p>,
              confirmText: t("卸载 gate"),
              danger: true,
            }).then((ok) => {
              if (!ok) return;
              run("gate-uninstall", () => api.uninstallHostGate(host.id).then((next) => {
                toast(t("gate 已卸载"));
                ctx.replace(next);
                return next;
              }));
            });
          }}>
          {busy === "gate-uninstall" ? <Loader2Icon className="animate-spin" /> : null}
          {t("卸载 gate")}
        </Button>
      </>
    ) : (
      <Button size="sm" disabled={busy !== null || jobsActive || !canInstall} onClick={ctx.onGateInstall}>
        {t("安装 gate")}
      </Button>
    ),
  };
}

/**
 * 开发工具卡片上的「启动方式」：勾选「经 gate」「直接启动」（至少留一种），勾了即存。gateReason
 * 是 gate 保存的那把密钥不能经 gate 启动这个工具的原因（勾了经 gate 时提示，安装与直接启动不受影响）。
 */
function LaunchModeChecks({ setting, tool, label, gateReason }: { setting: LaunchSetting; tool: api.DevTool; label: string; gateReason: string | undefined }): React.ReactElement {
  const enabled = api.launchModesOf(setting.modes, tool);
  const toggle = (mode: api.LaunchMode, on: boolean): void => {
    const next = (["gate", "direct"] as const).filter((m) => (m === mode ? on : enabled.includes(m)));
    if (next.length > 0) setting.onChange(tool, next);
  };
  return (
    <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs" role="group" aria-label={t("{tool} 的启动方式", { tool: label })}>
      <span className="text-muted-foreground">{t("启动方式")}</span>
      {(["gate", "direct"] as const).map((mode) => {
        const checked = enabled.includes(mode);
        const last = checked && enabled.length === 1;
        return (
          <label
            key={mode}
            className="flex items-center gap-1.5"
            title={
              last
                ? t("至少要留一种启动方式")
                : mode === "gate"
                  ? t("用主机上 gate 保存的设备地址与密钥启动")
                  : t("直接运行工具自己的程序，用工具自己的配置与登录")
            }
          >
            <Checkbox checked={checked} disabled={setting.saving !== null || last} onCheckedChange={(v) => toggle(mode, v === true)} />
            {mode === "gate" ? t("经 gate") : t("直接启动")}
          </label>
        );
      })}
      {setting.saving === tool ? <Loader2Icon className="text-muted-foreground size-3.5 animate-spin" /> : null}
      {gateReason !== undefined && enabled.includes("gate") ? (
        <p className="text-signal-alert w-full leading-5">
          {t("经 gate 现在不能启动：{reason}。在「API密钥」里给这把密钥开通后即可；安装与直接启动不受影响。", { reason: gateReason })}
        </p>
      ) : null}
    </div>
  );
}

function devView(ctx: BoardContext, base: Pick<ToolView, "key" | "name" | "badge">, dev: api.HostDevTool): ToolView {
  const { tools, jobs, busy, confirm } = ctx;
  const label = base.name;
  const gateReady = tools.gate.installed && tools.gate.configured;
  const job = latestJob(jobs, dev.name);
  const current = job !== undefined && isActive(job) ? job : undefined;
  const rowLocked = busy !== null || !gateReady || current !== undefined;
  const act = (action: api.HostDevToolAction): void => ctx.onEnqueue([{ tool: dev.name, action }]);
  const found = dev.found !== undefined && dev.found !== "" ? dev.found : undefined;
  const facts = dev.linked
    ? [{ label: t("路径"), value: <code className="font-mono">{dash(dev.path)}</code>, title: dev.path, wide: true }]
    : found !== undefined
      ? [{ label: t("PATH 中的程序"), value: <code className="font-mono">{found}</code>, title: found, wide: true }]
      : [];
  const disconnectable = dev.linked;
  const uninstallable = removable(dev);
  return {
    ...base,
    icon: <DevToolIcon tool={dev.name} label={label} size="list" />,
    subtitle: dev.linked && dev.version !== undefined && dev.version !== "" ? versionLine(dev.version) : devToolProgram(dev.name),
    facts,
    extra: ctx.launch === undefined ? undefined : (
      <LaunchModeChecks setting={ctx.launch} tool={dev.name} label={label} gateReason={api.gateDeniedTools(tools.gate.access).get(dev.name)} />
    ),
    job: jobView(ctx, job, dev, () => act(job?.action ?? "install")),
    actions: (
      <>
        {dev.linked ? null : (
          <Button size="sm" variant="outline" disabled={rowLocked} title={gateReady ? undefined : t("要先在这台主机上安装 gate 并配置密钥。")} onClick={() => act("install")}>
            {actionLabel("install", dev)}
          </Button>
        )}
        {updatable(dev) ? (
          <Button size="sm" variant="outline" disabled={rowLocked} onClick={() => act("update")}>
            {t("升级")}
          </Button>
        ) : null}
        {disconnectable ? (
          <Button size="sm" variant="ghost" className="ml-auto" disabled={busy !== null || current !== undefined}
            onClick={() => {
              void confirm({
                title: t("解除 {tool} 与 gate 的关联？", { tool: label }),
                body: <p>{t("撤销 gate 写给它的接入配置与密钥副本；程序、会话与使用者原配置保留。")}</p>,
                confirmText: t("解除关联"),
              }).then((ok) => { if (ok) act("disconnect"); });
            }}>
            {t("解除关联")}
          </Button>
        ) : null}
        {uninstallable ? (
          <Button size="sm" variant="ghost" className={DANGER_BUTTON} disabled={busy !== null || current !== undefined}
            onClick={() => {
              void confirm({
                title: t("卸载 {tool}？", { tool: label }),
                body: <p>{t("删除 gate 在这台主机上安装的 {tool} 程序并撤销接入；会话与偏好保留。", { tool: label })}</p>,
                confirmText: t("卸载"),
                danger: true,
              }).then((ok) => { if (ok) act("uninstall"); });
            }}>
            {t("卸载")}
          </Button>
        ) : null}
      </>
    ),
  };
}

const STUDIO_ICON: Record<api.StudioTool, React.ReactNode> = {
  ffmpeg: <ClapperboardIcon />,
  "fonts-cjk": <LanguagesIcon />,
  imagemagick: <ImageIcon />,
};

function studioView(ctx: BoardContext, base: Pick<ToolView, "key" | "name" | "badge">, row: StudioRow): ToolView {
  const { tools, jobs, busy } = ctx;
  const st = tools.studio;
  const job = latestJob(jobs, `studio/${row.name}`);
  const current = job !== undefined && isActive(job) ? job : undefined;
  const locked = busy !== null || !tools.package_manager || current !== undefined;
  const notes: ToolNote[] = [];
  if (row.name === "ffmpeg" && st.ffmpeg.installed && !row.ready) {
    notes.push({ tone: "warn", text: t("FFmpeg 能力不完整；安装后仍缺失时，请检查发行版软件仓库与 FFmpeg 构建。") });
  }
  return {
    ...base,
    icon: <GlyphIcon>{STUDIO_ICON[row.name]}</GlyphIcon>,
    tags: <Badge variant="secondary" className="font-normal">{row.required ? t("必备") : t("可选")}</Badge>,
    subtitle: versionLine(row.version),
    description:
      row.name === "ffmpeg" ? t("音视频剪辑、转码与字幕烧录，附带 ffprobe 读取媒体信息。")
        : row.name === "fonts-cjk" ? t("字幕与图像里的中日韩文字渲染。")
          : t("图像格式转换、缩放与批量处理。"),
    facts: row.name === "fonts-cjk" ? [{ label: t("字体族"), value: t("{n} 个字体族", { n: st.fonts_cjk.count }) }] : undefined,
    extra: row.name === "ffmpeg" && st.ffmpeg.installed ? (
      <div className="flex flex-wrap gap-1">
        {[{ label: "ffprobe", ok: st.ffmpeg.ffprobe }, { label: "H.264", ok: st.ffmpeg.h264 }, { label: "AAC", ok: st.ffmpeg.aac }, { label: "subtitles", ok: st.ffmpeg.subtitles }].map((cap) => (
          <Badge key={cap.label} variant="outline" className="gap-1 font-normal">
            {cap.ok ? <CheckIcon className="text-signal-ok" /> : <XIcon className="text-signal-alert" />}
            <span className={cap.ok ? "" : "text-muted-foreground line-through"}>{cap.label}</span>
          </Badge>
        ))}
      </div>
    ) : undefined,
    notes,
    job: jobView(ctx, job, undefined, () => ctx.onStudioInstall([row.name])),
    actions: row.ready ? undefined : (
      <Button size="sm" variant="outline" disabled={locked} onClick={() => ctx.onStudioInstall([row.name])}>
        {row.installed ? t("重新安装") : t("安装")}
      </Button>
    ),
  };
}

function toolView(ctx: BoardContext, e: CatalogEntry): ToolView {
  const base = { key: e.key, name: e.name, badge: e.badge };
  switch (e.item.kind) {
    case "daemon":
      return daemonView(ctx, base);
    case "package":
      return packageView(ctx, base, e.item.name);
    case "gate":
      return gateView(ctx, base);
    case "dev":
      return devView(ctx, base, e.item.dev);
    case "studio":
      return studioView(ctx, base, e.item.row);
  }
}

// ---- 版面 ----

function matches(e: CatalogEntry, filter: ToolFilter, query: string, jobs: api.HostDevToolJob[], busy: string | null): boolean {
  if (query !== "" && !e.keywords.includes(query)) return false;
  if (filter === "all") return true;
  if (filter === "active") return entryActive(e, jobs, busy);
  return toolState(e.badge.tone) === filter;
}

function ToolsBoard({
  tools,
  jobs,
  busy,
  run,
  replace,
  onDevd,
  onPackage,
  onBaseBatch,
  onStudioInstall,
  onGateInstall,
  onGateConfig,
  onEnqueue,
  onCancelJob,
  onClearJobs,
  scope,
  filterBar,
}: Omit<BoardContext, "confirm"> & { onClearJobs: () => void; scope: ToolScope; filterBar: boolean }): React.ReactElement {
  const confirm = useConfirm();
  const [query, setQuery] = useState("");
  const [filter, setFilter] = useState<ToolFilter>("all");
  const ctx: BoardContext = { tools, jobs, busy, run, replace, confirm, onDevd, onPackage, onBaseBatch, onStudioInstall, onGateInstall, onGateConfig, onEnqueue, onCancelJob, launch: scope.launch };
  const entries = catalog(tools, scope);
  const q = query.trim().toLowerCase();
  const count = (f: ToolFilter): number => entries.filter((e) => matches(e, f, "", jobs, busy)).length;
  const activeCount = count("active");
  const options: FilterOption[] = [
    { value: "all", label: t("全部"), count: entries.length },
    { value: "ready", label: t("已就绪"), count: count("ready"), tone: "ok" },
    { value: "attention", label: t("需处理"), count: count("attention"), tone: "warn" },
    { value: "missing", label: t("未安装"), count: count("missing"), tone: "none" },
    ...(activeCount > 0 || filter === "active" ? [{ value: "active" as const, label: t("进行中"), count: activeCount }] : []),
  ];

  // 组级批量动作与提示。
  const basePlanSteps = basePlan(tools);
  const gateReady = tools.gate.installed && tools.gate.configured;
  const devJobsActive = jobs.filter((j) => isActive(j) && api.DEV_TOOLS.some((d) => d.id === j.tool));
  const notQueued = (p: { tool: api.DevTool; action: api.HostDevToolAction }): boolean => !devJobsActive.some((j) => j.tool === p.tool && j.action === p.action);
  const devInstallPlan = batchPlan(tools, scope, "install").filter(notQueued);
  const devUpdatePlan = batchPlan(tools, scope, "update").filter(notQueued);
  const studioActive = jobs.filter((j) => isActive(j) && j.tool.startsWith("studio/"));
  // 「安装全部」只排缺席的必备项；缺编码器的 FFmpeg 留给单项重装。
  const studioPlan = studioRows(tools).filter((row) => row.required && !row.installed && !studioActive.some((j) => j.tool === `studio/${row.name}`)).map((row) => row.name);
  const st = tools.studio;

  const allSections: { id: SectionID; title: string; description: string; actions?: React.ReactNode; notice?: React.ReactNode }[] = [
    {
      id: "base",
      title: t("基础环境"),
      description: t("守护进程、版本管理与终端会话：工作空间的文件、Git 与终端都靠它们。"),
      actions: (
        <Button size="sm" variant={basePlanSteps.length > 0 ? "default" : "outline"} disabled={busy !== null || basePlanSteps.length === 0}
          title={basePlanSteps.length === 0 ? t("没有要安装或升级的项") : undefined}
          onClick={() => onBaseBatch(basePlanSteps)}>
          {t("安装 / 升级全部")}
          {basePlanSteps.length === 0 ? null : <span className="tabular-nums opacity-70">({basePlanSteps.length})</span>}
        </Button>
      ),
    },
    {
      id: "dev",
      title: scope.devTitle ?? t("开发工具"),
      description: scope.devDescription ?? t("由主机上的 gate 安装、关联与升级：gate 凭已保存的设备地址与 API 密钥取得官方安装物，可能要几分钟。"),
      actions: (
        <>
          <Button size="sm" variant="outline" disabled={busy !== null || !gateReady || devUpdatePlan.length === 0}
            title={!gateReady ? t("要先在这台主机上安装 gate 并配置密钥。") : devUpdatePlan.length === 0 ? t("没有能升级的已安装工具") : t("只升级已安装的开发工具，不安装新的")}
            onClick={() => onEnqueue(devUpdatePlan)}>
            {t("升级已安装")}
            {devUpdatePlan.length === 0 ? null : <span className="tabular-nums opacity-70">({devUpdatePlan.length})</span>}
          </Button>
          <Button size="sm" variant={devInstallPlan.length > 0 && gateReady ? "default" : "outline"} disabled={busy !== null || !gateReady || devInstallPlan.length === 0}
            title={!gateReady ? t("要先在这台主机上安装 gate 并配置密钥。") : devInstallPlan.length === 0 ? t("开发工具都已安装") : t("安装还没装的开发工具（PATH 上已有的就关联），已安装的不动")}
            onClick={() => onEnqueue(devInstallPlan)}>
            {t("安装全部")}
            {devInstallPlan.length === 0 ? null : <span className="tabular-nums opacity-70">({devInstallPlan.length})</span>}
          </Button>
        </>
      ),
      notice: gateReady ? undefined : (
        <p className="bg-signal-alert/10 border-signal-alert/30 rounded-md border px-3 py-2 text-xs leading-5">
          {t("安装或升级开发工具由主机上的 gate 经设备取得官方安装物：要先安装 gate 并配置密钥。")}
        </p>
      ),
    },
    {
      id: "studio",
      title: t("创作工具"),
      description: t("在这台主机上处理创作工作空间的音视频、字幕与图像；经主机的包管理器安装。"),
      actions: (
        <Button size="sm" variant="outline" disabled={busy !== null || !tools.package_manager || studioPlan.length === 0} onClick={() => onStudioInstall(studioPlan, true)}>
          {t("安装全部")}
          {studioPlan.length === 0 ? null : <span className="tabular-nums opacity-70">({studioPlan.length})</span>}
        </Button>
      ),
      notice: (() => {
        const lines: string[] = [];
        if (!tools.package_manager) lines.push(t("主机上没有认得的包管理器，请手工安装创作工具。"));
        if (!(st.ffmpeg.subtitles && st.fonts_cjk.count > 0)) lines.push(t("缺少 subtitles 滤镜或 CJK 字体，字幕烧录不可用。"));
        if (lines.length === 0) return undefined;
        return (
          <div className="bg-signal-alert/10 border-signal-alert/30 flex flex-col gap-0.5 rounded-md border px-3 py-2 text-xs leading-5">
            {lines.map((line) => <p key={line}>{line}</p>)}
          </div>
        );
      })(),
    },
  ];
  const sections = allSections.filter((s) => scope.sections.includes(s.id));

  const visible = entries.filter((e) => matches(e, filter, q, jobs, busy));
  const filtered = filter !== "all" || q !== "";
  return (
    <>
      {filterBar ? <ToolFilterBar query={query} onQuery={setQuery} filter={filter} onFilter={setFilter} options={options} /> : null}
      {jobs.length === 0 ? null : <QueueStrip jobs={jobs} onClear={onClearJobs} />}
      {visible.length === 0 ? (
        <Card className="items-center gap-2 border-dashed px-6 py-10 text-center shadow-none">
          <span className="bg-muted text-muted-foreground flex size-10 items-center justify-center rounded-xl [&>svg]:size-5">
            <SearchXIcon />
          </span>
          <p className="text-sm font-medium">{t("没有符合条件的工具")}</p>
          <Button size="sm" variant="outline" className="mt-1" onClick={() => { setQuery(""); setFilter("all"); }}>
            {t("清除筛选")}
          </Button>
        </Card>
      ) : null}
      <div className="flex flex-col gap-6 pt-1">
        {sections.map((s) => {
          const all = entries.filter((e) => e.section === s.id);
          const shown = visible.filter((e) => e.section === s.id);
          if (shown.length === 0 && filtered) return null;
          return (
            <ToolSection key={s.id} id={s.id} title={s.title} description={s.description} shown={shown.length} total={all.length} actions={s.actions} notice={s.notice}>
              {shown.map((e) => <ToolTile key={e.key} view={toolView(ctx, e)} />)}
            </ToolSection>
          );
        })}
      </div>
    </>
  );
}

// ---- 面板：读数、队列陪等与对话框 ----

function packageInstalled(name: api.HostPackage): string {
  return name === "git" ? t("git 已安装") : t("tmux 已安装");
}

/** 面板交给调用处画标题栏的东西：工作空间的工具配置弹框用它画弹框标题，嵌入算力节点页时不画。 */
export interface ToolsHeaderProps {
  host: api.AgentHost | undefined;
  stats: HeaderStat[] | undefined;
  refreshing: boolean;
  onRefresh: () => void;
}

/**
 * 一台主机的工具面板：挂上时经 SSH 探一次读数、读一次队列快照再陪等，动作之后换读数。reloadKey 变了即重探一次
 * （嵌入处的页头刷新）；onToolsChanged 在队列帧带来新的复核读数时通知嵌入处（算力节点页据此重读引擎是否就绪）。
 */
export function HostToolsPanel({
  hostId,
  scope,
  filterBar = true,
  reloadKey = 0,
  onToolsChanged,
  header,
  children,
}: {
  hostId: number;
  scope: ToolScope;
  filterBar?: boolean;
  reloadKey?: number;
  onToolsChanged?: () => void;
  header?: (p: ToolsHeaderProps) => React.ReactNode;
  /** 标题栏与工具目录之间的提示。 */
  children?: React.ReactNode;
}): React.ReactElement {
  const id = hostId;
  const res = useResource(() => api.getHostTools(id), [id, reloadKey]);
  const [override, setOverride] = useState<api.HostTools | null>(null);
  const [busy, setBusy] = useState<string | null>(null);
  const [devdAction, setDevdAction] = useState<DevdMode | null>(null);
  const [pkgDialog, setPkgDialog] = useState<api.HostPackage | null>(null);
  const [baseDialog, setBaseDialog] = useState<BaseStep[] | null>(null);
  const [studioDialog, setStudioDialog] = useState<{ names: api.StudioTool[]; batch: boolean } | null>(null);
  const [gateDialog, setGateDialog] = useState<GateDialogMode | null>(null);
  const [jobs, setJobs] = useState<api.HostDevToolJob[]>([]);
  // 队列帧里的复核读数只在比页面手里的更新时才采用：进页 / 刷新那次探测之前结束的动作留下的
  // 读数已经过时。revision 交给陪等循环，帧到了就换。
  const appliedAt = useRef("");
  const revisionRef = useRef(0);

  // 动作端点都回整份读数：直接换掉，省一次探测；刷新 / 进页仍以 res 为准。
  const data = override ?? res.data;
  const reload = (): void => {
    appliedAt.current = new Date().toISOString();
    setOverride(null);
    res.reload();
  };
  // 嵌入处刷新（reloadKey 变了）：丢掉动作留下的读数，以这一次探测为准。
  useEffect(() => {
    appliedAt.current = new Date().toISOString();
    setOverride(null);
  }, [reloadKey]);
  const run: Run = (name, fn) => {
    setBusy(name);
    fn().then(
      () => setBusy(null),
      (err: unknown) => {
        setBusy(null);
        toast.error(api.errorMessage(err));
        reload();
      },
    );
  };
  const host = data?.host;

  // 采用一帧：换队列，并在复核读数比手里的新时换读数。陪等循环经 ref 取最新的这个。
  const applyFrame = (frame: api.HostDevToolJobs): void => {
    revisionRef.current = frame.revision;
    setJobs(frame.jobs);
    if (frame.tools !== undefined && frame.tools_at !== undefined && Date.parse(frame.tools_at) >= Date.parse(appliedAt.current)) {
      appliedAt.current = frame.tools_at;
      setOverride(frame.tools);
      onToolsChanged?.();
    }
  };
  const applyRef = useRef(applyFrame);
  applyRef.current = applyFrame;

  // 挂上先读一次队列快照，然后陪等；卸下即中止陪等（队列在设备上照跑）。
  useEffect(() => {
    setJobs([]);
    revisionRef.current = 0;
    appliedAt.current = new Date().toISOString();
    if (!Number.isInteger(id) || id <= 0) return;
    const ctrl = new AbortController();
    let alive = true;
    const loop = async (): Promise<void> => {
      while (alive) {
        try {
          const frame = await api.waitHostDevToolJobs(id, revisionRef.current, ctrl.signal);
          if (!alive) return;
          applyRef.current(frame);
        } catch (err) {
          if (!alive || (err instanceof DOMException && err.name === "AbortError")) return;
          // 主机没了 / 类型不对：不再陪等；其余（网络抖动）歇两秒再来。
          if (err instanceof api.ApiError && (err.status === 404 || err.status === 409)) return;
          await new Promise((resolve) => setTimeout(resolve, 2000));
        }
      }
    };
    api.getHostDevToolJobs(id).then(
      (frame) => {
        if (!alive) return;
        applyRef.current(frame);
        void loop();
      },
      () => {
        // 快照读不到（多半是主机行的问题）：读数那条会把错误摆出来，这里不重复。
      },
    );
    return () => {
      alive = false;
      ctrl.abort();
    };
  }, [id]);

  const enqueue = (specs: { tool: api.DevTool; action: api.HostDevToolAction }[]): void => {
    if (specs.length === 0) return;
    api.enqueueHostDevTools(id, specs).then(applyFrame, (err: unknown) => toast.error(api.errorMessage(err)));
  };
  const installStudio = async (names: api.StudioTool[], password = "", batch = false): Promise<void> => {
    const frame = names.length === 1 && !batch ? await api.installHostStudioTool(id, names[0]!, password)
      : await api.enqueueHostDevTools(id, names.map((name) => ({ tool: `studio/${name}` as api.StudioJobTool, action: "install" })), password);
    applyFrame(frame);
  };
  const cancelJob = (job: api.HostDevToolJob): void => {
    api.cancelHostDevToolJob(id, job.id).then(applyFrame, (err: unknown) => toast.error(api.errorMessage(err)));
  };
  // 清掉队列里全部已结束的记录（排队 / 执行中的不动）。
  const clearJobs = (): void => {
    void Promise.all(jobs.filter((job) => !isActive(job))
      .map((job) => api.cancelHostDevToolJob(id, job.id).then(applyFrame)))
      .catch((err: unknown) => toast.error(api.errorMessage(err)));
  };

  return (
    <>
      {header?.({ host, stats: data === null ? undefined : headerStats(data, jobs, scope), refreshing: res.loading, onRefresh: reload })}
      {children}
      <ResourceGate resource={res}>
        {(loaded) => (
          <ToolsBoard
            tools={override ?? loaded}
            jobs={jobs}
            busy={busy}
            run={run}
            replace={setOverride}
            scope={scope}
            filterBar={filterBar}
            onDevd={setDevdAction}
            onBaseBatch={setBaseDialog}
            onPackage={(name) => {
              const cur = override ?? loaded;
              if (needsSudoPassword(cur.host)) {
                setPkgDialog(name);
                return;
              }
              run(name, () => api.installHostPackage(cur.host.id, name).then((next) => {
                toast(packageInstalled(name));
                setOverride(next);
                return next;
              }));
            }}
            onStudioInstall={(names, batch = false) => {
              if (needsSudoPassword((override ?? loaded).host)) { setStudioDialog({ names, batch }); return; }
              run("studio", () => installStudio(names, "", batch));
            }}
            onGateInstall={() => setGateDialog("install")}
            onGateConfig={() => setGateDialog("config")}
            onEnqueue={enqueue}
            onCancelJob={cancelJob}
            onClearJobs={clearJobs}
          />
        )}
      </ResourceGate>
      {devdAction === null || host === undefined ? null : (
        <DevdDialog mode={devdAction} host={host} onClose={() => setDevdAction(null)} onDone={reload} />
      )}
      {baseDialog === null || host === undefined ? null : (
        <BaseBatchDialog host={host} steps={baseDialog} onClose={() => setBaseDialog(null)} onStep={reload} />
      )}
      {pkgDialog === null || host === undefined ? null : (
        <SudoDialog
          title={pkgDialog === "git" ? t("安装 git") : t("安装 tmux")}
          host={host}
          action={(password) => api.installHostPackage(host.id, pkgDialog, password).then((next) => {
            toast(packageInstalled(pkgDialog));
            setOverride(next);
          })}
          onClose={() => setPkgDialog(null)}
          onDone={() => undefined}
        />
      )}
      {studioDialog === null || host === undefined ? null : (
        <SudoDialog title={t("安装创作工具")} host={host} action={(password) => installStudio(studioDialog.names, password, studioDialog.batch)}
          onClose={() => setStudioDialog(null)} onDone={() => undefined} />
      )}
      {gateDialog === null || data === null ? null : (
        <GateDialog mode={gateDialog} tools={data} onClose={() => setGateDialog(null)} onDone={setOverride} onQueued={applyFrame} />
      )}
    </>
  );
}

// ---- 工作空间的工具配置弹框 ----

/** 工作空间要看的工具：基础环境与开发工具；创作工作空间另有创作工具。开发 / 项目工作空间的开发工具卡片带启动方式。 */
function workspaceScope(ws: api.Workspace, launch: LaunchSetting | undefined): ToolScope {
  return ws.kind === "studio" ? { sections: ["base", "dev", "studio"] } : { sections: ["base", "dev"], launch };
}

function hostNote(host: api.AgentHost): string {
  const via = host.via_host_id === undefined || host.via_host_id === 0
    ? ""
    : ` · ${t("经节点 {name}", { name: host.via_host_name === undefined || host.via_host_name === "" ? `#${host.via_host_id}` : host.via_host_name })}`;
  return `${host.username}@${host.address}:${host.port}${via}${host.system === undefined ? "" : ` · ${host.system}`}`;
}

/** 弹框标题：标题与刷新一行（右上角让给关闭钮），主机与读数在下一行。 */
function ToolsDialogHeader({ title, note, stats, refreshing, onRefresh }: {
  title: string;
  note?: string | undefined;
  stats?: HeaderStat[] | undefined;
  refreshing: boolean;
  onRefresh: () => void;
}): React.ReactElement {
  const shown = visibleStats(stats);
  return (
    <DialogHeader className="gap-1.5 pr-8">
      <div className="flex min-w-0 items-center gap-2">
        <DialogTitle className="min-w-0 truncate">{title}</DialogTitle>
        <RefreshButton refreshing={refreshing} onRefresh={onRefresh} />
      </div>
      {note === undefined && shown.length === 0 ? null : (
        <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-[13px] leading-5">
          {shown.map((s) => <StatInline key={s.key} stat={s} />)}
          {note === undefined ? null : <span className="text-muted-foreground min-w-0 truncate text-xs" title={note}>{note}</span>}
        </div>
      )}
    </DialogHeader>
  );
}

/**
 * 工作空间的「工具配置」弹框：先读一次工作空间（只读库，VM 状态以这一次为准）认出它独占的那台主机，再挂那台主机的
 * 工具面板。设备上的存量创作空间没有主机；VM 没在跑时连不上主机，先给「启动 VM」，不自动启动。弹框里有安装、升级等
 * 动作，点遮罩不关；关掉即卸下面板、不再陪等（队列在设备上照跑），onClose 之后由调用处重取一次自己的读数
 * （devd、VM 状态可能变了）。
 */
export function WorkspaceToolsDialog({ ws: initial, onClose }: { ws: api.Workspace; onClose: () => void }): React.ReactElement {
  const id = initial.id;
  const res = useResource(() => api.getWorkspace(id).then((r) => r.workspace), [id]);
  const [starting, setStarting] = useState(false);
  const ws = res.data;
  const title = t("工具配置 · {name}", { name: ws?.name ?? initial.name });
  // 启动方式：保存成功后以响应为准，之前用读到的那份。
  const [modes, setModes] = useState<api.LaunchModes | null>(null);
  const [savingMode, setSavingMode] = useState<api.DevTool | null>(null);
  const launchModes = modes ?? ws?.launch_modes ?? {};
  const changeMode = (tool: api.DevTool, next: api.LaunchMode[]): void => {
    setSavingMode(tool);
    api.setWorkspaceLaunchModes(id, { ...launchModes, [tool]: next }).then(
      (r) => {
        setSavingMode(null);
        setModes(r.workspace.launch_modes);
      },
      (err: unknown) => {
        setSavingMode(null);
        toast.error(api.errorMessage(err));
      },
    );
  };
  const start = (): void => {
    setStarting(true);
    api.workspaceVMAction(id, "start").then(
      () => {
        setStarting(false);
        toast(t("VM 已启动"));
        res.reload();
      },
      (err: unknown) => {
        setStarting(false);
        toast.error(api.errorMessage(err));
        res.reload();
      },
    );
  };
  const ready = ws !== null && ws.host_id !== 0 && (ws.vm === undefined || ws.vm.state === "running");

  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent className="gap-3 sm:max-w-5xl">
        {ready ? (
          <HostToolsPanel
            hostId={ws.host_id}
            scope={workspaceScope(ws, { modes: launchModes, saving: savingMode, onChange: changeMode })}
            header={(p) => (
              <ToolsDialogHeader title={title} note={p.host === undefined ? undefined : hostNote(p.host)} stats={p.stats} refreshing={p.refreshing} onRefresh={p.onRefresh} />
            )}
          >
            {ws.legacy ? (
              <p className="bg-muted/40 text-muted-foreground rounded-md border px-3 py-2 text-xs leading-5">
                {t("旧式工作空间：同一台主机上的其他旧式工作空间共用这些工具。")}
              </p>
            ) : null}
          </HostToolsPanel>
        ) : (
          <>
            <ToolsDialogHeader title={title} refreshing={res.loading} onRefresh={res.reload} />
            <ResourceGate resource={res}>
              {(w) => w.host_id === 0 ? (
                <p className="text-muted-foreground text-sm">{t("这个创作空间在设备上，没有主机，也就没有要配置的工具。")}</p>
              ) : (
                <div className="bg-muted/40 flex flex-wrap items-center gap-3 rounded-md border px-4 py-3">
                  <span className="text-sm">{t("VM 当前{state}：启动之后才能读取与安装工具。", { state: vmStateBadge(w.vm?.state ?? "").label })}</span>
                  <Button size="sm" className="ml-auto" disabled={starting} onClick={start}>
                    {starting ? <Loader2Icon className="animate-spin" /> : <PlayIcon />}
                    {t("启动 VM")}
                  </Button>
                </div>
              )}
            </ResourceGate>
          </>
        )}
      </DialogContent>
    </Dialog>
  );
}
