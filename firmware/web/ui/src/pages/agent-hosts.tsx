// 智能体 · 主机管理：登记可被智能体远程管理的主机与 SoC 开发板。
//
// 两部分：
//   1. 访问证书——设备自己的一把 ed25519 SSH 密钥对，并进标题栏：一枚证书胶囊（指纹摘要，
//      点开是类型、完整指纹、生成时刻、公钥全文与下载 / 轮换）加一个复制公钥的图标按钮。
//      私钥留在设备上（封存，任何响应都不回显）；「轮换证书」重新生成并下发到全部已纳管
//      主机，当时不在线的那些留着旧公钥、列在「证书待更新」里。还没生成时胶囊换成
//      「未生成访问证书」与「生成证书」按钮，「添加主机」置灰。
//   2. 主机卡片——添加主机时选定类型、填一次用户名口令，设备用它把公钥写进
//      authorized_keys 并（可选）配好免密 sudo，之后就只用证书登录，口令不保存。类型
//      之后不能切换，共四种：仅受控只能用 Agent远控；工作节点直连承载一个工作空间；算力节点
//      安装守护进程 modeld，多一个节点页（/host-model?host=<id>）；Firecracker 节点安装守护进程
//      vmd（以 root 运行，必须免密 sudo），为每个工作空间新起一台 microVM，多一个节点页（/vm-node?host=<id>）。
//      主机管理只管节点自己的基础要求（连通、免密 sudo、守护进程、节点页里的 Firecracker 与 VM 镜像这类）；
//      一个工作空间独占一台主机或 VM，工作空间用的工具（devd、git、tmux、gate 与开发工具）在「工作空间管理」
//      里那个工作空间的「工具配置」查看与安装，这里没有工具配置入口。工作空间在 Firecracker 节点上新起的 VM
//      在后端也是一行工作节点（via_host_id 指向节点，连接经节点中转），但它随工作空间建立与删除，这里不列，
//      在 Firecracker 节点页的 VM 列表与那个工作空间里看。卡片底栏的「Agent远控」打开这台主机的智能体页
//      （/host-agent?host=<id>）：开对话、逐条下指令、看主机档案与操作日志。节点自己的守护进程（modeld / vmd）
//      的徽标在卡上，走同一把访问证书的 SSH 连接到达，主机上没有第二套证书；工作节点的 devd 随工作空间走，
//      卡上不显示也不管，只在解除纳管时一并卸掉。
//
// 卡片自上而下：类型图标 + 名称 + 连接串 + 连接检查与更多菜单；类型 / 连通 / 守护进程三枚徽标（仅受控与工作节点
// 没有守护进程那枚）；系统、免密 sudo、守护进程版本、最近检查四项读数；失败原因；底栏进入各子页。连接检查是
// 右上角「⋯」旁的图标按钮，底栏因此只剩导航（Agent远控与节点页）。顶边一道色条与
// 连通徽标的圆点同色（正常 / 证书待更新 / 不可用），一屏扫过去先看到哪台出了问题。不放
// 介绍段落或字段旁的问号提示，契约以 AGENTS.md「智能体：主机管理」为准。
//
// 零轮询：读数只在进页 / 刷新 / 动作之后重取一次。

import {
  BoxesIcon,
  BrainCircuitIcon,
  ChevronDownIcon,
  CopyIcon,
  DownloadIcon,
  KeyRoundIcon,
  Loader2Icon,
  PlugZapIcon,
  PlusIcon,
  RotateCwIcon,
  ServerIcon,
  ShieldCheckIcon,
  TriangleAlertIcon,
} from "lucide-react";
import { useState } from "react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import { Checkbox } from "@/components/ui/checkbox";
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group";
import { DevdDialog, type DevdMode, DotBadge, devdBadge, toneBg } from "@/features/agent-hosts/devd";
import { RowActionsMenu } from "@/features/upstreams/row-actions";
import * as api from "@/lib/api";
import { copyText } from "@/lib/clipboard";
import { cn } from "@/lib/cn";
import { useConfirm } from "@/lib/confirm";
import { fmtTime } from "@/lib/format";
import { t } from "@/lib/i18n";
import { navigate } from "@/lib/router";
import { useResource } from "@/lib/use-resource";

import { type HeaderStat, PageContainer, PageHeader, ResourceGate } from "./page-shell";

type Run = (name: string, fn: () => Promise<unknown>, after?: () => void) => void;

// ---- 访问证书（标题栏） ----

function copyPublicKey(cert: api.AgentCertificate): void {
  void copyText(cert.public_key).then((ok) => {
    if (ok) toast(t("公钥已复制"));
    else toast.error(t("复制失败，请手动选中复制"));
  });
}

/** 指纹摘要：`SHA256:` 之后留头尾各 6 位，完整值在悬停与菜单里。 */
function shortFingerprint(fp: string): string {
  const body = fp.startsWith("SHA256:") ? fp.slice(7) : fp;
  return body.length <= 14 ? body : `${body.slice(0, 6)}…${body.slice(-6)}`;
}

function CertificateControl({
  cert,
  busy,
  run,
  onRotated,
}: {
  cert: api.AgentCertificate | undefined;
  busy: string | null;
  run: Run;
  onRotated: (r: api.AgentCertificateRotation) => void;
}): React.ReactElement {
  const confirm = useConfirm();
  if (cert === undefined) {
    return (
      <div className="flex items-center gap-2">
        <span className="text-signal-alert flex items-center gap-1 text-xs font-medium">
          <TriangleAlertIcon className="size-3.5" />
          {t("未生成访问证书")}
        </span>
        <Button size="sm" disabled={busy !== null} onClick={() => run("generate", () => api.generateAgentCertificate().then((r) => {
          toast(t("访问证书已生成"));
          return r;
        }))}>
          {busy === "generate" ? <Loader2Icon className="animate-spin" /> : <KeyRoundIcon />}
          {t("生成证书")}
        </Button>
      </div>
    );
  }
  const rotate = (): void => {
    void confirm({
      title: t("轮换证书？"),
      body: <p>{t("重新生成密钥对并下发到全部已纳管主机；连不上的主机转为「证书待更新」。")}</p>,
      confirmText: t("轮换证书"),
    }).then((ok) => {
      if (!ok) return;
      run("rotate", () =>
        api.rotateAgentCertificate().then((r) => {
          const failed = r.results.filter((x) => !x.ok).length;
          if (failed === 0) toast(t("证书已轮换，{n} 台主机已同步", { n: r.results.length }));
          else toast.error(t("证书已轮换，但有 {n} 台主机未同步", { n: failed }));
          onRotated(r);
          return r;
        }),
      );
    });
  };
  // 胶囊 + 复制按钮拼成一组：高频的「复制公钥」一键可达，其余收进胶囊的下拉。
  return (
    <div className="flex items-center rounded-md shadow-xs">
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <Button size="sm" variant="outline" className="rounded-r-none border-r-0 shadow-none" title={cert.fingerprint} aria-label={t("访问证书")}>
            {busy === "rotate" ? (
              <Loader2Icon className="animate-spin" />
            ) : (
              <span className="bg-signal-ok/15 text-signal-ok -ml-1 flex size-5 items-center justify-center rounded-sm">
                <KeyRoundIcon className="size-3" />
              </span>
            )}
            <span className="hidden sm:inline">{t("访问证书")}</span>
            <code className="text-muted-foreground hidden font-mono text-xs font-normal lg:inline">{shortFingerprint(cert.fingerprint)}</code>
            <ChevronDownIcon className="text-muted-foreground" />
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" className="w-[min(26rem,calc(100vw-2rem))]">
          <DropdownMenuLabel className="flex flex-col gap-2 font-normal">
            <span className="flex items-center gap-2">
              <span className="text-sm font-medium">{t("访问证书")}</span>
              <Badge variant="secondary" className="font-mono">{cert.key_type}</Badge>
              <span className="text-muted-foreground ml-auto text-xs">{fmtTime(cert.created_at)}</span>
            </span>
            <code className="font-mono text-[11px] break-all">{cert.fingerprint}</code>
            <code className="bg-muted/60 text-muted-foreground line-clamp-3 rounded-md border px-2 py-1 font-mono text-[10px] leading-4 break-all">
              {cert.public_key}
            </code>
          </DropdownMenuLabel>
          <DropdownMenuSeparator />
          <DropdownMenuItem onSelect={() => copyPublicKey(cert)}>
            <CopyIcon />
            {t("复制公钥")}
          </DropdownMenuItem>
          <DropdownMenuItem onSelect={() => api.downloadAgentPublicKey(cert)}>
            <DownloadIcon />
            {t("下载公钥文件")}
          </DropdownMenuItem>
          <DropdownMenuSeparator />
          <DropdownMenuItem disabled={busy !== null} onSelect={rotate}>
            <RotateCwIcon />
            {t("轮换证书")}
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
      <Button size="icon-sm" variant="outline" className="rounded-l-none shadow-none" title={t("复制公钥")} aria-label={t("复制公钥")} onClick={() => copyPublicKey(cert)}>
        <CopyIcon />
      </Button>
    </div>
  );
}

// ---- 纳管对话框 ----

/** 主机类型：纳管时选定、之后不改。仅受控只能用 Agent远控，工作节点直连承载一个工作空间，算力节点装 modeld，Firecracker 节点装 vmd。 */
const HOST_KINDS: { id: api.AgentHostKind; label: () => string; hint: () => string }[] = [
  { id: "managed", label: () => t("仅受控"), hint: () => t("只能使用 Agent远控，不安装任何守护进程") },
  { id: "worker", label: () => t("工作节点"), hint: () => t("整台主机直连承载一个工作空间：建立工作空间时自动安装 devd，工具在工作空间管理里查看与安装") },
  { id: "model_service", label: () => t("算力节点"), hint: () => t("安装 modeld：管理算力服务器、任务队列与模型缓存，对外提供 API，直接运行 Codex / Claude Code") },
  {
    id: "vm_node",
    label: () => t("Firecracker 节点"),
    hint: () => t("安装 vmd（以 root 运行），为每个工作空间新起一台 microVM；必须免密 sudo，Firecracker 与 VM 镜像在节点页管理"),
  },
];

function kindLabel(kind: api.AgentHostKind): string {
  return kind === "managed" ? t("仅受控") : kind === "model_service" ? t("算力节点") : kind === "vm_node" ? t("Firecracker 节点") : t("工作节点");
}

function isKind(v: string): v is api.AgentHostKind {
  return v === "managed" || v === "worker" || v === "model_service" || v === "vm_node";
}

/** 这台主机是 Firecracker 节点上为工作空间新起的 VM（随工作空间建立与删除，主机管理不列）。 */
function isVMHost(host: api.AgentHost): boolean {
  return host.via_host_id !== undefined && host.via_host_id !== 0;
}

interface EnrollTarget {
  /** 已有主机 = 重新纳管（连接三元组不可改）；undefined = 添加新主机。 */
  host?: api.AgentHost;
}

function EnrollDialog({
  target,
  onClose,
  onDone,
}: {
  target: EnrollTarget;
  onClose: () => void;
  onDone: () => void;
}): React.ReactElement {
  const existing = target.host;
  const [name, setName] = useState(existing?.name ?? "");
  const [kind, setKind] = useState<api.AgentHostKind>("managed");
  const [address, setAddress] = useState(existing?.address ?? "");
  const [port, setPort] = useState(String(existing?.port ?? 22));
  const [username, setUsername] = useState(existing?.username ?? "");
  const [password, setPassword] = useState("");
  const [sudo, setSudo] = useState(true);
  const [acceptHostKey, setAcceptHostKey] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  // Firecracker 节点必须免密 sudo：添加时恒勾上；重新纳管沿用行里的类型。
  const vmNode = (existing?.kind ?? kind) === "vm_node";

  function submit(event: React.FormEvent): void {
    event.preventDefault();
    const parsedPort = Number(port);
    if (existing === undefined && (!Number.isInteger(parsedPort) || parsedPort < 1 || parsedPort > 65535)) {
      setError(t("SSH 端口须是 1–65535 的整数"));
      return;
    }
    setBusy(true);
    setError(null);
    const input: api.AgentHostEnrollInput = {
      password,
      configure_sudo: sudo || vmNode,
      accept_new_host_key: acceptHostKey,
    };
    const call =
      existing === undefined
        ? api.addAgentHost({ ...input, name: name.trim(), kind, address: address.trim(), port: parsedPort, username: username.trim() })
        : api.enrollAgentHost(existing.id, input);
    call.then(
      () => {
        toast(existing === undefined ? t("主机已纳管") : t("主机已重新纳管"));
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
            <DialogTitle>{existing === undefined ? t("添加主机") : t("重新纳管主机")}</DialogTitle>
          </DialogHeader>
          {existing === undefined ? (
            <>
              <div className="flex flex-col gap-1.5">
                <Label htmlFor="host-name">{t("名称")}</Label>
                <Input id="host-name" value={name} disabled={busy} autoComplete="off" placeholder={t("留空即用地址")}
                  onChange={(e) => setName(e.target.value)} />
              </div>
              {/* 类型纳管后不能切换，所以只在添加时出现；两项各带一句能力说明。 */}
              <div className="flex flex-col gap-1.5">
                <Label>{t("类型")}</Label>
                <RadioGroup value={kind} disabled={busy} className="gap-2" onValueChange={(v) => setKind(isKind(v) ? v : "managed")}>
                  {HOST_KINDS.map((k) => (
                    <label key={k.id} className="flex items-start gap-2 text-sm">
                      <RadioGroupItem value={k.id} className="mt-0.5" />
                      <span className="flex flex-col">
                        <span>{k.label()}</span>
                        <span className="text-muted-foreground text-xs">{k.hint()}</span>
                      </span>
                    </label>
                  ))}
                </RadioGroup>
                <p className="text-muted-foreground text-xs">{t("类型纳管后不能切换")}</p>
              </div>
              <div className="flex gap-3">
                <div className="flex flex-1 flex-col gap-1.5">
                  <Label htmlFor="host-address">{t("地址")}</Label>
                  <Input id="host-address" value={address} required disabled={busy} autoComplete="off" spellCheck={false}
                    placeholder="192.168.1.10" onChange={(e) => setAddress(e.target.value)} />
                </div>
                <div className="flex w-28 flex-col gap-1.5">
                  <Label htmlFor="host-port">{t("SSH 端口")}</Label>
                  <Input id="host-port" value={port} required disabled={busy} inputMode="numeric"
                    onChange={(e) => setPort(e.target.value)} />
                </div>
              </div>
              <div className="flex flex-col gap-1.5">
                <Label htmlFor="host-user">{t("用户名")}</Label>
                <Input id="host-user" value={username} required disabled={busy} autoComplete="off" spellCheck={false}
                  placeholder="admin" onChange={(e) => setUsername(e.target.value)} />
              </div>
            </>
          ) : (
            <code className="text-muted-foreground font-mono text-xs">{`${existing.username}@${existing.address}:${existing.port}`}</code>
          )}
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="host-password">{t("登录口令")}</Label>
            <Input id="host-password" type="password" value={password} required disabled={busy} autoComplete="new-password"
              onChange={(e) => setPassword(e.target.value)} />
          </div>
          <label className="flex items-center gap-2 text-sm">
            <Checkbox checked={sudo || vmNode} disabled={busy || vmNode} onCheckedChange={(c) => setSudo(c === true)} />
            <span>{t("同时配置免密 sudo")}</span>
          </label>
          {vmNode ? (
            <p className="text-muted-foreground -mt-2 text-xs">{t("Firecracker 节点必须免密 sudo：vmd 以 root 安装与运行（KVM、网桥、nftables、jailer 都要 root）。")}</p>
          ) : null}
          {existing === undefined ? null : (
            <label className="flex items-center gap-2 text-sm">
              <Checkbox checked={acceptHostKey} disabled={busy}
                onCheckedChange={(c) => setAcceptHostKey(c === true)} />
              <span>{t("接受新的主机公钥（仅限主机重装过系统）")}</span>
            </label>
          )}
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
              {busy ? t("连接中…") : t("连接并安装公钥")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

function RenameDialog({
  host,
  onClose,
  onDone,
}: {
  host: api.AgentHost;
  onClose: () => void;
  onDone: () => void;
}): React.ReactElement {
  const [name, setName] = useState(host.name);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  return (
    <Dialog open onOpenChange={(open) => { if (!open && !busy) onClose(); }}>
      <DialogContent>
        <form
          className="flex flex-col gap-4"
          onSubmit={(event) => {
            event.preventDefault();
            setBusy(true);
            setError(null);
            api.renameAgentHost(host.id, name.trim()).then(
              () => {
                toast(t("名称已修改"));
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
            <DialogTitle>{t("修改名称")}</DialogTitle>
          </DialogHeader>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="rename-host">{t("名称")}</Label>
            <Input id="rename-host" value={name} disabled={busy} autoFocus maxLength={32} onChange={(e) => setName(e.target.value)} />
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
              {t("保存")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

// ---- 主机卡片 ----

function statusBadge(host: api.AgentHost): { label: string; tone: "ok" | "warn" | "alert" } {
  if (host.status !== "ready") return { label: t("不可用"), tone: "alert" };
  if (!host.cert_current) return { label: t("证书待更新"), tone: "warn" };
  return { label: t("免密可达"), tone: "ok" };
}

/** 状态圆点与卡片顶边色条：正常绿、待处理琥珀、故障红；没装守护进程不点灯。 */
const KIND_ICON: Record<api.AgentHostKind, typeof ServerIcon> = {
  managed: ShieldCheckIcon,
  worker: ServerIcon,
  model_service: BrainCircuitIcon,
  vm_node: BoxesIcon,
};

/** 读数一项：标签在上、值在下，两列网格排开，英 / 日下标签变长也不挤值。 */
function Fact({ label, children, wide = false }: { label: string; children: React.ReactNode; wide?: boolean }): React.ReactElement {
  return (
    <div className={cn("flex min-w-0 flex-col gap-0.5", wide && "col-span-2")}>
      <dt className="text-muted-foreground text-[11px] leading-4">{label}</dt>
      <dd className="min-w-0 truncate text-xs leading-4">{children}</dd>
    </div>
  );
}

const GRID = "grid grid-cols-[repeat(auto-fill,minmax(min(100%,26rem),1fr))] gap-3";

function HostCard({
  host,
  daemonVersion,
  busy,
  run,
  onEnroll,
  onRename,
  onDevd,
}: {
  host: api.AgentHost;
  daemonVersion: string | undefined;
  busy: string | null;
  run: Run;
  onEnroll: (host: api.AgentHost) => void;
  onRename: (host: api.AgentHost) => void;
  onDevd: (mode: DevdMode, host: api.AgentHost) => void;
}): React.ReactElement {
  const confirm = useConfirm();
  const badge = statusBadge(host);
  const devd = devdBadge(host.devd, daemonVersion);
  // 卡上只显示节点自己的守护进程：modeld（算力节点）或 vmd（Firecracker 节点）。仅受控没有守护进程；工作节点的
  // devd 随工作空间走，只在那个工作空间的「工具配置」里管，卡上不显示也不管。
  const daemon = host.kind === "worker" ? "" : api.daemonName(host.kind);
  const allowsDevd = daemon !== "";
  const installed = allowsDevd && host.devd !== undefined;
  // 解除纳管时主机上装着守护进程（含工作节点的 devd）就走守护进程对话框，一并卸掉。
  const removeDaemon = api.daemonName(host.kind) !== "" && host.devd !== undefined;
  const title = host.name === "" ? host.address : host.name;
  const KindIcon = KIND_ICON[host.kind];
  const checking = busy === `check-${host.id}`;
  const hostError = host.last_error === undefined || host.last_error === "" ? null : host.last_error;
  const daemonError = !installed || host.devd?.last_error === undefined || host.devd.last_error === "" ? null : host.devd.last_error;
  const stale = allowsDevd && devd.tone === "warn";
  return (
    <Card className="relative gap-0 overflow-hidden p-0 transition-shadow hover:shadow-md">
      <span aria-hidden="true" className={cn("absolute inset-x-0 top-0 h-0.5", toneBg(badge.tone))} />
      <div className="flex items-start gap-3 px-4 pt-4">
        <span
          className={cn(
            "flex size-10 shrink-0 items-center justify-center rounded-lg [&>svg]:size-5",
            host.kind === "managed" ? "bg-muted text-muted-foreground" : "bg-primary/10 text-primary",
          )}
        >
          <KindIcon />
        </span>
        <div className="flex min-w-0 flex-1 flex-col gap-0.5">
          <span className="truncate text-sm leading-5 font-semibold" title={title}>
            {title}
          </span>
          <code className="text-muted-foreground truncate font-mono text-xs leading-4" title={`${host.username}@${host.address}:${host.port}`}>
            {host.username}@{host.address}:{host.port}
          </code>
        </div>
        <Button size="icon-sm" variant="outline" title={t("连接检查")} aria-label={t("连接检查")} disabled={busy !== null}
          onClick={() => run(`check-${host.id}`, () => api.checkAgentHost(host.id).then((r) => {
            toast(r.host.status === "ready" ? t("连接正常") : t("连接检查未通过"));
            return r;
          }))}>
          {checking ? <Loader2Icon className="animate-spin" /> : <PlugZapIcon />}
        </Button>
        <RowActionsMenu
          size="icon-sm"
          label={t("主机 {name} 的更多操作", { name: title })}
          info={[
            { label: t("主机公钥指纹"), value: <code className="font-mono text-[10px]">{host.host_key_fingerprint ?? "—"}</code> },
          ]}
          actions={[
            {
              label: t("补发证书"),
              onSelect: () => run(`push-${host.id}`, () => api.pushAgentHost(host.id).then((r) => {
                toast(t("当前证书已下发"));
                return r;
              })),
            },
            { label: t("重新纳管（用口令）"), onSelect: () => onEnroll(host) },
            { label: t("修改名称"), onSelect: () => onRename(host) },
            {
              label: t("解除纳管"),
              destructive: true,
              onSelect: () => {
                if (removeDaemon) {
                  onDevd("remove", host);
                  return;
                }
                void confirm({
                  title: t("解除纳管？"),
                  body: <p>{t("摘掉设备公钥与免密 sudo 条目后删除这一行；主机不可达也照删。")}</p>,
                  confirmText: t("解除纳管"),
                  danger: true,
                }).then((ok) => {
                  if (!ok) return;
                  run(`remove-${host.id}`, () =>
                    api.removeAgentHost(host.id, true).then((r) => {
                      toast(r.key_removed ? t("已解除纳管，公钥已从主机上移除") : t("已解除纳管；主机不可达，公钥需在主机上手工清理"));
                      return r;
                    }),
                  );
                });
              },
            },
          ]}
        />
      </div>

      <div className="flex flex-wrap items-center gap-1.5 px-4 pt-3">
        <Badge variant="secondary">{kindLabel(host.kind)}</Badge>
        <DotBadge tone={badge.tone}>{badge.label}</DotBadge>
        {/* 徽标带上守护进程名前缀：modeld 与 vmd 两种都可能出现，得自己说清是哪一个。 */}
        {allowsDevd ? (
          <DotBadge tone={devd.tone}>
            <span className="font-mono">{daemon}</span>
            <span className="text-muted-foreground">·</span>
            {devd.label}
          </DotBadge>
        ) : null}
      </div>

      <dl className="grid grid-cols-2 gap-x-4 gap-y-2.5 px-4 pt-3.5 pb-3">
        <Fact label={t("系统")} wide>
          <span title={host.system}>{host.system ?? "—"}</span>
        </Fact>
        <Fact label={t("免密 sudo")}>
          <span className={host.sudo_nopasswd ? "" : "text-muted-foreground"}>{host.sudo_nopasswd ? t("已配置") : t("未配置")}</span>
        </Fact>
        <Fact label={t("最近检查")}>
          {host.last_checked_at === undefined || host.last_checked_at === "" ? "—" : fmtTime(host.last_checked_at)}
        </Fact>
        {!installed || host.devd === undefined ? null : (
          <Fact label={t("{name} 版本", { name: daemon })} wide>
            <code className="font-mono">{host.devd.version === undefined || host.devd.version === "" ? "—" : host.devd.version}</code>
            {host.devd.tmux ? <span className="text-muted-foreground ml-1.5">· tmux</span> : null}
          </Fact>
        )}
      </dl>

      {stale || hostError !== null || daemonError !== null ? (
        <div className="flex flex-col gap-1.5 px-4 pb-3">
          {stale ? (
            <p className="bg-signal-alert/10 border-signal-alert/30 rounded-md border px-2.5 py-1.5 text-xs leading-4">
              {t("本固件内嵌 {version}，请在节点页重新安装 {name}", { version: daemonVersion ?? "", name: daemon })}
            </p>
          ) : null}
          {hostError === null ? null : (
            <p className="bg-signal-danger/8 border-signal-danger/25 text-signal-danger rounded-md border px-2.5 py-1.5 text-xs leading-4 break-words">
              {hostError}
            </p>
          )}
          {daemonError === null ? null : (
            <p className="bg-signal-danger/8 border-signal-danger/25 text-signal-danger rounded-md border px-2.5 py-1.5 text-xs leading-4 break-words">
              <span className="mr-1 font-mono font-medium">{daemon}</span>
              {daemonError}
            </p>
          )}
        </div>
      ) : null}

      <div className="bg-muted/30 mt-auto flex flex-wrap items-center gap-1.5 border-t px-3 py-2">
        <Button size="sm" onClick={() => navigate("/host-agent", { search: `?host=${host.id}` })}>
          {t("Agent远控")}
        </Button>
        {/* 节点只管非工作空间的基础要求：算力节点与 Firecracker 节点各有节点页；工作节点的工具随工作空间走，卡上没有入口。 */}
        {host.kind === "model_service" || host.kind === "vm_node" ? (
          <Button size="sm" variant="outline" onClick={() => navigate(host.kind === "vm_node" ? "/vm-node" : "/host-model", { search: `?host=${host.id}` })}>
            {t("节点")}
          </Button>
        ) : null}
      </div>
    </Card>
  );
}

function EmptyHosts({ hasCert, onAdd }: { hasCert: boolean; onAdd: () => void }): React.ReactElement {
  return (
    <Card className="items-center gap-2 border-dashed px-6 py-12 text-center shadow-none">
      <span className="bg-primary/10 text-primary flex size-11 items-center justify-center rounded-xl [&>svg]:size-5">
        {hasCert ? <ServerIcon /> : <KeyRoundIcon />}
      </span>
      <p className="text-sm font-medium">{hasCert ? t("还没有纳管任何主机") : t("先生成访问证书")}</p>
      {hasCert ? (
        <Button size="sm" className="mt-1" onClick={onAdd}>
          <PlusIcon />
          {t("添加主机")}
        </Button>
      ) : null}
    </Card>
  );
}

/** 标题栏读数：总数恒列，三档状态各一格（为 0 的档标题栏不显示）。 */
function hostStats(hosts: api.AgentHost[]): HeaderStat[] {
  const counts = { ok: 0, warn: 0, alert: 0 };
  for (const h of hosts) counts[statusBadge(h).tone] += 1;
  return [
    { key: "all", label: t("主机"), value: hosts.length },
    { key: "ok", label: t("免密可达"), value: counts.ok, tone: "ok" },
    { key: "warn", label: t("证书待更新"), value: counts.warn, tone: "warn" },
    { key: "alert", label: t("不可用"), value: counts.alert, tone: "alert" },
  ];
}

// ---- 页面 ----

export function AgentHostsPage(): React.ReactElement {
  const res = useResource(() => api.getAgentHosts(), []);
  const [busy, setBusy] = useState<string | null>(null);
  const [enrolling, setEnrolling] = useState<EnrollTarget | null>(null);
  const [renaming, setRenaming] = useState<api.AgentHost | null>(null);
  const [devdAction, setDevdAction] = useState<{ mode: DevdMode; host: api.AgentHost } | null>(null);
  const [rotation, setRotation] = useState<api.AgentCertificateRotation | null>(null);

  const run: Run = (name, fn, after) => {
    setBusy(name);
    fn().then(
      () => {
        setBusy(null);
        after?.();
        res.reload();
      },
      (err: unknown) => {
        setBusy(null);
        toast.error(api.errorMessage(err));
        res.reload();
      },
    );
  };

  const failures = rotation === null ? [] : rotation.results.filter((r) => !r.ok);
  const data = res.data;
  const hasCert = data?.certificate !== undefined;
  // 工作空间的 VM 随工作空间建立与删除，不在主机管理里列，也不进标题栏计数。
  const hosts = data === null ? [] : data.hosts.filter((h) => !isVMHost(h));

  // 证书与计数都在标题栏：数据没到之前标题栏只有标题与刷新，版面不跳。
  return (
    <PageContainer wide compact>
      <PageHeader
        title={t("主机管理")}
        stats={data === null ? undefined : hostStats(hosts)}
        actions={
          data === null ? undefined : (
            <>
              <CertificateControl cert={data.certificate} busy={busy} run={run} onRotated={setRotation} />
              <Button size="sm" disabled={!hasCert || busy !== null} title={hasCert ? t("添加主机") : t("先生成访问证书")} aria-label={t("添加主机")} onClick={() => setEnrolling({})}>
                <PlusIcon />
                <span className="hidden sm:inline">{t("添加主机")}</span>
              </Button>
            </>
          )
        }
        refreshing={res.loading}
        onRefresh={res.reload}
      />
      <ResourceGate resource={res}>
        {(snap) => (
          <>
            {failures.length === 0 ? null : (
              <Card className="border-signal-alert/40 bg-signal-alert/5 gap-1 px-4 py-2 shadow-none">
                <div className="flex flex-wrap items-center gap-2">
                  <TriangleAlertIcon className="text-signal-alert size-4" />
                  <span className="text-sm font-medium">{t("这些主机没收到新证书")}</span>
                  <Button size="sm" variant="outline" className="ml-auto" onClick={() => setRotation(null)}>
                    {t("知道了")}
                  </Button>
                </div>
                <ul className="flex flex-col gap-0.5 text-xs">
                  {failures.map((f) => (
                    <li key={f.id}>
                      <code className="font-mono">{f.address}</code>
                      <span className="text-muted-foreground ml-2">{f.error}</span>
                    </li>
                  ))}
                </ul>
              </Card>
            )}
            {hosts.length === 0 ? (
              <EmptyHosts hasCert={snap.certificate !== undefined} onAdd={() => setEnrolling({})} />
            ) : (
              <div className={GRID}>
                {hosts.map((host) => (
                  <HostCard
                    key={host.id}
                    host={host}
                    daemonVersion={api.embeddedDaemonVersion(snap, host.kind)}
                    busy={busy}
                    run={run}
                    onEnroll={(h) => setEnrolling({ host: h })}
                    onRename={setRenaming}
                    onDevd={(mode, h) => setDevdAction({ mode, host: h })}
                  />
                ))}
              </div>
            )}
          </>
        )}
      </ResourceGate>
      {enrolling === null ? null : (
        <EnrollDialog target={enrolling} onClose={() => setEnrolling(null)} onDone={res.reload} />
      )}
      {renaming === null ? null : (
        <RenameDialog host={renaming} onClose={() => setRenaming(null)} onDone={res.reload} />
      )}
      {devdAction === null ? null : (
        <DevdDialog mode={devdAction.mode} host={devdAction.host} onClose={() => setDevdAction(null)} onDone={res.reload} />
      )}
    </PageContainer>
  );
}
