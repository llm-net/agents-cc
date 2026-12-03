// 项目工作空间的「任务编排设置」弹框（docs/firmware/devtask.md#角色配置、#界面）：四种角色的配置与编排设置。
//
//   - 主对话配置、编排对话配置：各一份，决定主 / 编排对话用哪个工具、怎么启动、什么模型与思考强度。改了工具或
//     启动方式时原生会话接不上，设备关掉旧进程、下一轮开新会话；只改模型 / 档位当场切换。
//   - 执行配置：可以多份，编排对话按名称、模型与描述为每个任务挑一份；可停用、上下调整顺序（改 sort）。
//   - 审查配置：可不配，缺省沿用编排对话的配置。
//   - 编排设置：准备命令、检查命令与超时、推送策略、并发上限、返修轮次上限，一个「保存设置」按钮。
//
// 配置逐份保存（新建 / 改 / 删 / 启停 / 调序各自立即生效），同一时刻只展开一个编辑器。模型与思考强度取该工具
// CLI 报的可选项：编辑器里「读取可选模型」在工作节点上按工具与启动方式拉一次 CLI（10–60 秒），之后给下拉；
// 模型可以留空（CLI 的缺省）。每次改动后重取任务编排概览（use-devtask.ts 的 reload），弹框里的配置清单与
// 终端面板的固定标签随之更新。
//
// 弹框整体随遮罩滚动，内部不设竖向滚动区（firmware/AGENTS.md「管理台所有对话框」）；各段是 DialogContent 网格
// 的子项，一律 min-w-0。

import { ArrowDownIcon, ArrowUpIcon, LoaderCircleIcon, PencilIcon, PlusIcon, RefreshCwIcon, Trash2Icon } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { Textarea } from "@/components/ui/textarea";
import * as api from "@/lib/api";
import { cn } from "@/lib/cn";
import { useConfirm } from "@/lib/confirm";
import { t } from "@/lib/i18n";

import { profileRoleLabel } from "./devtask-labels";
import type { DevTaskHub } from "./use-devtask";

/** Select 不收空串：「缺省」用这个值代表。 */
const DEFAULT = "__default__";

type Editing = { mode: "new"; role: api.DevTaskProfileRole } | { mode: "edit"; id: string } | null;

function roleHint(role: api.DevTaskProfileRole): string {
  switch (role) {
    case "main":
      return t("收你的需求、追问、在仓库里调研、写任务书、转达进展、替你批准推送；只读，不改文件。每个工作空间一份。");
    case "orchestrator":
      return t("选执行配置派任务、看检查与审查结论决定通过 / 返修 / 阻塞、写提交说明；只读。每个工作空间一份。");
    case "executor":
      return t("在任务自己的 worktree 里按任务书干活，可以有多份：编排对话按名称、模型与描述为每个任务挑一份。");
    case "reviewer":
      return t("对照任务书审 diff 与报告，出结论即关。可以不配：缺省沿用编排对话的配置。");
    default:
      return "";
  }
}

function toolLabel(tools: api.DevChatTool[], tool: string): string {
  return tools.find((x) => x.name === tool)?.label ?? tool;
}

function inputOf(p: api.DevTaskProfile): api.DevTaskProfileInput {
  return { name: p.name, role: p.role, tool: p.tool, via_gate: p.via_gate, model: p.model, effort: p.effort, description: p.description, enabled: p.enabled, sort: p.sort };
}

/** 一份配置的编辑器：名称、工具、启动方式、模型与思考强度（读 CLI 的可选项）、描述、启用。 */
function ProfileEditor({ wsId, initial, tools, isNew, onSave, onCancel }: {
  wsId: string;
  initial: api.DevTaskProfileInput;
  tools: api.DevChatTool[];
  isNew: boolean;
  onSave: (input: api.DevTaskProfileInput) => Promise<void>;
  onCancel: () => void;
}): React.ReactElement {
  const [name, setName] = useState(initial.name);
  const [tool, setTool] = useState<api.DevTool>(initial.tool);
  const [viaGate, setViaGate] = useState(initial.via_gate);
  const [model, setModel] = useState(initial.model);
  const [effort, setEffort] = useState(initial.effort);
  const [description, setDescription] = useState(initial.description);
  const [enabled, setEnabled] = useState(initial.enabled);
  // CLI 报的可选模型：按「工具 + 启动方式」读一次；换了就作废。
  const [models, setModels] = useState<api.DevChatModel[] | null>(null);
  const [probing, setProbing] = useState(false);
  const [probeError, setProbeError] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const executor = initial.role === "executor";
  // 当前的「工具 + 启动方式」：读模型回来时据它判断结果是否还作数。
  const probeKey = `${tool}:${viaGate ? "gate" : "direct"}`;
  const probeKeyRef = useRef(probeKey);
  probeKeyRef.current = probeKey;

  function pickTool(next: string): void {
    const found = tools.find((x) => x.name === next);
    if (found === undefined || found.name === tool) return;
    setTool(found.name);
    // 模型 id 按工具各不相同：换工具就回到缺省。
    setModel("");
    setEffort("");
    setModels(null);
    setProbeError(null);
  }

  function pickVia(next: boolean): void {
    if (next === viaGate) return;
    setViaGate(next);
    setModels(null);
    setProbeError(null);
  }

  function probe(): void {
    setProbing(true);
    setProbeError(null);
    const want = probeKey;
    api.devTaskProbeModels(wsId, tool, viaGate).then(
      (r) => {
        setProbing(false);
        // 读的期间换了工具或启动方式：结果作废。
        if (want !== probeKeyRef.current) return;
        setModels(r.models);
      },
      (err: unknown) => {
        setProbing(false);
        setProbeError(api.errorMessage(err));
      },
    );
  }

  const chosen = models?.find((m) => m.id === model);
  const efforts = chosen?.efforts ?? [];

  function pickModel(value: string): void {
    const next = value === DEFAULT ? "" : value;
    setModel(next);
    const m = models?.find((x) => x.id === next);
    if (effort !== "" && !(m?.efforts ?? []).some((e) => e.id === effort)) setEffort("");
  }

  function save(): void {
    const trimmed = name.trim();
    if (trimmed === "") {
      setError(t("请填写名称"));
      return;
    }
    if ([...trimmed].length > api.DEV_TASK_PROFILE_NAME_MAX) {
      setError(t("名称不能超过 {n} 个字", { n: api.DEV_TASK_PROFILE_NAME_MAX }));
      return;
    }
    if ([...description].length > api.DEV_TASK_PROFILE_DESC_MAX) {
      setError(t("描述不能超过 {n} 个字", { n: api.DEV_TASK_PROFILE_DESC_MAX }));
      return;
    }
    setSaving(true);
    setError(null);
    onSave({ ...initial, name: trimmed, tool, via_gate: viaGate, model, effort, description: description.trim(), enabled: executor ? enabled : true }).then(
      () => setSaving(false),
      (err: unknown) => {
        setSaving(false);
        setError(api.errorMessage(err));
      },
    );
  }

  // 下拉里的模型：缺省 + CLI 报的；当前值不在清单里（还没读或 CLI 换了清单）也列出来，免得被悄悄换掉。
  const modelOptions = [...(models ?? [])];
  if (model !== "" && !modelOptions.some((m) => m.id === model)) modelOptions.unshift({ id: model, label: model });
  const effortOptions = [...efforts];
  if (effort !== "" && !effortOptions.some((e) => e.id === effort)) effortOptions.unshift({ id: effort, label: effort });
  const fallbackEffort = chosen?.default_effort ?? "";
  const toolName = toolLabel(tools, tool);

  return (
    <div className="bg-muted/30 grid min-w-0 gap-3 rounded-md border p-3">
      <div className="grid min-w-0 gap-3 sm:grid-cols-2">
        <div className="grid min-w-0 gap-1.5">
          <Label htmlFor="devtask-profile-name">{t("名称")}</Label>
          <Input
            id="devtask-profile-name"
            value={name}
            maxLength={api.DEV_TASK_PROFILE_NAME_MAX}
            placeholder={executor ? t("如 Codex · 高档") : t("如 Claude · 中档")}
            onChange={(e) => setName(e.target.value)}
          />
        </div>
        <div className="grid min-w-0 gap-1.5">
          <Label>{t("工具")}</Label>
          <Select value={tool} onValueChange={pickTool}>
            <SelectTrigger className="w-full min-w-0" aria-label={t("工具")}>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {tools.map((x) => (
                <SelectItem key={x.name} value={x.name}>
                  {x.label}
                </SelectItem>
              ))}
              {tools.some((x) => x.name === tool) ? null : <SelectItem value={tool}>{tool}</SelectItem>}
            </SelectContent>
          </Select>
        </div>
      </div>

      <div className="grid min-w-0 gap-1.5">
        <Label>{t("启动方式")}</Label>
        <div role="radiogroup" aria-label={t("启动方式")} className="bg-muted inline-flex self-start rounded-md p-0.5 text-xs">
          {(
            [
              [true, t("经 gate")],
              [false, t("直接启动")],
            ] as const
          ).map(([value, label]) => (
            <button
              key={String(value)}
              type="button"
              role="radio"
              aria-checked={viaGate === value}
              className={cn("rounded px-2.5 py-1 transition-colors", viaGate === value ? "bg-background font-medium shadow-xs" : "text-muted-foreground hover:text-foreground")}
              onClick={() => pickVia(value)}
            >
              {label}
            </button>
          ))}
        </div>
        <p className="text-muted-foreground text-xs">
          {viaGate ? t("用工作节点上 gate 保存的设备地址与密钥启动，与终端里 gate {tool} 相同。", { tool }) : t("直接运行工具自己的程序，用工具自己的配置与登录。")}
        </p>
      </div>

      <div className="grid min-w-0 gap-1.5">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <Label>{t("模型与思考强度")}</Label>
          <Button size="xs" variant="outline" disabled={probing} title={t("在工作节点上拉一次 {tool}，读出它报的可选模型（与对话里的模型选择同一份）", { tool: toolName })} onClick={probe}>
            {probing ? <LoaderCircleIcon className="animate-spin" /> : <RefreshCwIcon />}
            {models === null ? t("读取可选模型") : t("重新读取")}
          </Button>
        </div>
        {probing ? <p className="text-muted-foreground text-xs">{t("正在工作节点上拉起 {tool} 读取可选模型，约需 10–60 秒…", { tool: toolName })}</p> : null}
        {probeError !== null ? <p className="text-signal-danger text-xs break-words">{probeError}</p> : null}
        <div className="grid min-w-0 gap-2 sm:grid-cols-2">
          <Select value={model === "" ? DEFAULT : model} onValueChange={pickModel}>
            <SelectTrigger className="w-full min-w-0" aria-label={t("模型")}>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={DEFAULT}>{t("CLI 的缺省模型")}</SelectItem>
              {modelOptions.map((m) => (
                <SelectItem key={m.id} value={m.id}>
                  {m.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <Select value={effort === "" ? DEFAULT : effort} onValueChange={(v) => setEffort(v === DEFAULT ? "" : v)} disabled={effortOptions.length === 0}>
            <SelectTrigger className="w-full min-w-0" aria-label={t("思考强度")}>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={DEFAULT}>
                {fallbackEffort === "" ? t("模型的缺省思考强度") : t("缺省（{effort}）", { effort: efforts.find((e) => e.id === fallbackEffort)?.label ?? fallbackEffort })}
              </SelectItem>
              {effortOptions.map((e) => (
                <SelectItem key={e.id} value={e.id}>
                  {e.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
        <p className="text-muted-foreground text-xs">
          {models === null
            ? t("可选模型由 CLI 自己报：先「读取可选模型」。不选就用 CLI 的缺省模型。")
            : models.length === 0
              ? t("{tool} 没有报可选模型，只能用它的缺省模型。", { tool: toolName })
              : t("思考强度随模型给出；所选模型没有可选档位时用模型的缺省。")}
        </p>
      </div>

      {executor ? (
        <div className="grid min-w-0 gap-1.5">
          <Label htmlFor="devtask-profile-desc">{t("描述")}</Label>
          <Textarea
            id="devtask-profile-desc"
            value={description}
            rows={2}
            maxLength={api.DEV_TASK_PROFILE_DESC_MAX}
            placeholder={t("擅长什么、成本、何时用，如「跨包重构、并发问题；贵，只给难的任务」")}
            onChange={(e) => setDescription(e.target.value)}
          />
          <p className="text-muted-foreground text-xs">{t("编排对话读这段描述为任务挑执行配置，如「Codex · 高档：跨包重构、并发问题」「Claude · 中档：小修、文档、补测试」。")}</p>
        </div>
      ) : null}

      {executor ? (
        <label className="flex items-center gap-2 text-sm">
          <Switch checked={enabled} onCheckedChange={setEnabled} />
          {t("启用（停用的配置编排对话不会选）")}
        </label>
      ) : null}

      {error !== null ? <p className="text-signal-danger text-xs break-words">{error}</p> : null}
      <div className="flex flex-wrap items-center justify-end gap-2">
        <Button size="sm" variant="ghost" disabled={saving} onClick={onCancel}>
          {t("取消")}
        </Button>
        <Button size="sm" disabled={saving} onClick={save}>
          {saving ? <LoaderCircleIcon className="animate-spin" /> : null}
          {isNew ? t("新建配置") : t("保存配置")}
        </Button>
      </div>
    </div>
  );
}

/** 一份配置的摘要行。 */
function ProfileCard({ profile, tools, busy, onEdit, onDelete, onToggle, onUp, onDown }: {
  profile: api.DevTaskProfile;
  tools: api.DevChatTool[];
  busy: boolean;
  onEdit: () => void;
  onDelete: () => void;
  /** 执行配置才有：启用 / 停用、上下调整顺序。 */
  onToggle?: ((enabled: boolean) => void) | undefined;
  onUp?: (() => void) | undefined;
  onDown?: (() => void) | undefined;
}): React.ReactElement {
  const parts = [toolLabel(tools, profile.tool), profile.via_gate ? t("经 gate") : t("直接启动"), profile.model === "" ? t("缺省模型") : profile.model];
  if (profile.effort !== "") parts.push(profile.effort);
  return (
    <div className={cn("flex min-w-0 items-start gap-2 rounded-md border px-3 py-2", !profile.enabled && "opacity-60")}>
      <div className="min-w-0 flex-1">
        <p className="truncate text-sm font-medium" title={profile.name}>{profile.name}</p>
        <p className="text-muted-foreground truncate text-xs" title={parts.join(" · ")}>{parts.join(" · ")}</p>
        {profile.description === "" ? null : <p className="text-muted-foreground mt-0.5 text-xs break-words whitespace-pre-wrap">{profile.description}</p>}
      </div>
      <div className="flex shrink-0 items-center gap-0.5">
        {onToggle === undefined ? null : (
          <Switch className="mr-1" checked={profile.enabled} disabled={busy} aria-label={t("启用 {name}", { name: profile.name })} title={profile.enabled ? t("已启用") : t("已停用")} onCheckedChange={onToggle} />
        )}
        {onUp === undefined ? null : (
          <Button size="icon-xs" variant="ghost" aria-label={t("上移")} title={t("上移")} disabled={busy} onClick={onUp}>
            <ArrowUpIcon />
          </Button>
        )}
        {onDown === undefined ? null : (
          <Button size="icon-xs" variant="ghost" aria-label={t("下移")} title={t("下移")} disabled={busy} onClick={onDown}>
            <ArrowDownIcon />
          </Button>
        )}
        <Button size="icon-xs" variant="ghost" aria-label={t("编辑 {name}", { name: profile.name })} title={t("编辑")} disabled={busy} onClick={onEdit}>
          <PencilIcon />
        </Button>
        <Button size="icon-xs" variant="ghost" aria-label={t("删除 {name}", { name: profile.name })} title={t("删除")} disabled={busy} onClick={onDelete}>
          <Trash2Icon />
        </Button>
      </div>
    </div>
  );
}

/** 编排设置表单（字符串形态，数字在保存时校验）。 */
interface SettingsForm {
  prepare_cmd: string;
  check_cmd: string;
  check_timeout_sec: string;
  push_policy: api.DevTaskPushPolicy;
  max_running: string;
  max_fix_rounds: string;
}

function formOf(s: api.DevTaskSettings): SettingsForm {
  return {
    prepare_cmd: s.prepare_cmd,
    check_cmd: s.check_cmd,
    check_timeout_sec: String(s.check_timeout_sec),
    push_policy: s.push_policy,
    max_running: String(s.max_running),
    max_fix_rounds: String(s.max_fix_rounds),
  };
}

function SettingsSection({ wsId, settings, onSaved }: {
  wsId: string;
  settings: api.DevTaskSettings;
  onSaved: () => Promise<void>;
}): React.ReactElement {
  const [form, setForm] = useState<SettingsForm>(() => formOf(settings));
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  // 设备上的设置真的变了（保存后重取概览）才让表单跟上；改配置引起的重取不动没保存的输入。
  const [seenAt, setSeenAt] = useState(settings.updated_at);
  if (seenAt !== settings.updated_at) {
    setSeenAt(settings.updated_at);
    setForm(formOf(settings));
  }

  function set<K extends keyof SettingsForm>(key: K, value: SettingsForm[K]): void {
    setForm((cur) => ({ ...cur, [key]: value }));
  }

  function save(): void {
    const timeout = Number(form.check_timeout_sec);
    if (!Number.isInteger(timeout) || timeout < api.DEV_TASK_CHECK_TIMEOUT_MIN || timeout > api.DEV_TASK_CHECK_TIMEOUT_MAX) {
      setError(t("检查超时须是 {min}–{max} 之间的整数秒", { min: api.DEV_TASK_CHECK_TIMEOUT_MIN, max: api.DEV_TASK_CHECK_TIMEOUT_MAX }));
      return;
    }
    setSaving(true);
    setError(null);
    api
      .devTaskSaveSettings(wsId, {
        prepare_cmd: form.prepare_cmd.trim(),
        check_cmd: form.check_cmd.trim(),
        check_timeout_sec: timeout,
        push_policy: form.push_policy,
        max_running: Number(form.max_running),
        max_fix_rounds: Number(form.max_fix_rounds),
      })
      .then(
        async () => {
          await onSaved();
          setSaving(false);
          toast.success(t("已保存编排设置"));
        },
        (err: unknown) => {
          setSaving(false);
          setError(api.errorMessage(err));
        },
      );
  }

  const running = Array.from({ length: api.DEV_TASK_MAX_RUNNING }, (_, i) => String(i + 1));
  const rounds = Array.from({ length: api.DEV_TASK_MAX_FIX_ROUNDS + 1 }, (_, i) => String(i));

  return (
    <section className="grid min-w-0 gap-3 border-t pt-4">
      <h3 className="text-sm font-medium">{t("编排设置")}</h3>

      <div className="grid min-w-0 gap-1.5">
        <Label htmlFor="devtask-prepare">{t("准备命令")}</Label>
        <Textarea
          id="devtask-prepare"
          value={form.prepare_cmd}
          rows={1}
          spellCheck={false}
          className="min-h-9 font-mono text-xs"
          placeholder="npm ci"
          onChange={(e) => set("prepare_cmd", e.target.value)}
        />
        <p className="text-muted-foreground text-xs">{t("每个任务的 worktree 建好后在里面跑一次（如装依赖），空着就不跑。")}</p>
      </div>

      <div className="grid min-w-0 gap-3 sm:grid-cols-[minmax(0,1fr)_10rem]">
        <div className="grid min-w-0 gap-1.5">
          <Label htmlFor="devtask-check">{t("检查命令")}</Label>
          <Textarea
            id="devtask-check"
            value={form.check_cmd}
            rows={1}
            spellCheck={false}
            className="min-h-9 font-mono text-xs"
            placeholder="make test"
            onChange={(e) => set("check_cmd", e.target.value)}
          />
        </div>
        <div className="grid min-w-0 content-start gap-1.5">
          <Label htmlFor="devtask-timeout">{t("超时（秒）")}</Label>
          <Input
            id="devtask-timeout"
            type="number"
            inputMode="numeric"
            min={api.DEV_TASK_CHECK_TIMEOUT_MIN}
            max={api.DEV_TASK_CHECK_TIMEOUT_MAX}
            value={form.check_timeout_sec}
            onChange={(e) => set("check_timeout_sec", e.target.value)}
          />
        </div>
      </div>
      <p className="text-muted-foreground -mt-1 text-xs">{t("每轮报告后在 worktree 里经登录 shell 跑；退出码不为 0 或超时即检查不过。空着就只查改动范围与禁区。超时 {min}–{max} 秒。", { min: api.DEV_TASK_CHECK_TIMEOUT_MIN, max: api.DEV_TASK_CHECK_TIMEOUT_MAX })}</p>

      <div className="grid min-w-0 gap-1.5">
        <Label>{t("推送策略")}</Label>
        <div role="radiogroup" aria-label={t("推送策略")} className="bg-muted inline-flex flex-wrap self-start rounded-md p-0.5 text-xs">
          {(
            [
              ["confirm", t("合入推送前要你确认")],
              ["auto", t("通过即自动合入推送")],
            ] as const
          ).map(([value, label]) => (
            <button
              key={value}
              type="button"
              role="radio"
              aria-checked={form.push_policy === value}
              className={cn("rounded px-2.5 py-1 transition-colors", form.push_policy === value ? "bg-background font-medium shadow-xs" : "text-muted-foreground hover:text-foreground")}
              onClick={() => set("push_policy", value)}
            >
              {label}
            </button>
          ))}
        </div>
        <p className="text-muted-foreground text-xs">
          {form.push_policy === "confirm"
            ? t("编排对话通过后任务停在「待确认推送」，主对话转告你；在主对话里答应或在任务详情里点「批准推送」才合入推送。")
            : t("编排对话通过、提交后直接 rebase 到基线分支并推送，不再问你。")}
        </p>
      </div>

      <div className="grid min-w-0 gap-3 sm:grid-cols-2">
        <div className="grid min-w-0 content-start gap-1.5">
          <Label>{t("并发上限")}</Label>
          <Select value={form.max_running} onValueChange={(v) => set("max_running", v)}>
            <SelectTrigger className="w-full min-w-0" aria-label={t("并发上限")}>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {running.map((n) => (
                <SelectItem key={n} value={n}>
                  {t("同时 {n} 个任务", { n: Number(n) })}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <p className="text-muted-foreground text-xs">
            {t("每个进行中的任务是工作节点上一个 CLI 进程加设备到节点的一条 SSH 连接；8 个任务满载时节点上约 12 个 CLI 进程（连同主对话、编排对话与审查），各自还会起子代理，请按此给节点配内存。")}
          </p>
        </div>
        <div className="grid min-w-0 content-start gap-1.5">
          <Label>{t("返修轮次上限")}</Label>
          <Select value={form.max_fix_rounds} onValueChange={(v) => set("max_fix_rounds", v)}>
            <SelectTrigger className="w-full min-w-0" aria-label={t("返修轮次上限")}>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {rounds.map((n) => (
                <SelectItem key={n} value={n}>
                  {n === "0" ? t("不返修") : t("最多 {n} 轮", { n: Number(n) })}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <p className="text-muted-foreground text-xs">{t("到了上限仍不过，任务进「已阻塞」，主对话通知你来决定。")}</p>
        </div>
      </div>

      {error !== null ? <p className="text-signal-danger text-xs break-words">{error}</p> : null}
      <div className="flex justify-end">
        <Button size="sm" disabled={saving} onClick={save}>
          {saving ? <LoaderCircleIcon className="animate-spin" /> : null}
          {t("保存设置")}
        </Button>
      </div>
    </section>
  );
}

export function TaskSettingsDialog({ open, onOpenChange, wsId, hub }: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  wsId: string;
  hub: DevTaskHub;
}): React.ReactElement {
  const [editing, setEditing] = useState<Editing>(null);
  const [busyId, setBusyId] = useState<string | null>(null);
  const confirm = useConfirm();
  const overview = hub.overview;
  const profiles = overview?.profiles ?? [];
  const tools = overview?.tools ?? [];

  // 每次打开都从收起的编辑器开始，并重取一次概览（别处改过的也能看到）。
  const [seenOpen, setSeenOpen] = useState(open);
  if (open !== seenOpen) {
    setSeenOpen(open);
    if (open) setEditing(null);
  }
  const reload = hub.reload;
  useEffect(() => {
    if (open) void reload();
  }, [open, reload]);

  const executors = profiles.filter((p) => p.role === "executor").sort((a, b) => a.sort - b.sort);

  function blank(role: api.DevTaskProfileRole): api.DevTaskProfileInput {
    const tool = tools[0]?.name ?? "claude";
    const sort = role === "executor" ? executors.reduce((n, p) => Math.max(n, p.sort + 1), 0) : 0;
    const name = role === "main" ? t("主对话") : role === "orchestrator" ? t("编排对话") : role === "reviewer" ? t("审查") : "";
    return { name, role, tool, via_gate: true, model: "", effort: "", description: "", enabled: true, sort };
  }

  async function create(input: api.DevTaskProfileInput): Promise<void> {
    await api.devTaskCreateProfile(wsId, input);
    await reload();
    setEditing(null);
    toast.success(t("已新建配置「{name}」", { name: input.name }));
  }

  async function update(id: string, input: api.DevTaskProfileInput): Promise<void> {
    await api.devTaskUpdateProfile(wsId, id, input);
    await reload();
    setEditing(null);
    toast.success(t("已保存配置「{name}」", { name: input.name }));
  }

  function remove(p: api.DevTaskProfile): void {
    const body =
      p.role === "main" || p.role === "orchestrator"
        ? t("对话本身与时间线留着；补上新配置之前它拉不起来，任务编排随之停下。")
        : p.role === "reviewer"
          ? t("之后的审查沿用编排对话的配置。")
          : t("已经派出的任务不受影响；之后编排对话不会再选它。");
    void confirm({ title: t("删除配置「{name}」？", { name: p.name }), body: <p>{body}</p>, confirmText: t("删除"), danger: true }).then((ok) => {
      if (!ok) return;
      setBusyId(p.id);
      api.devTaskDeleteProfile(wsId, p.id).then(
        async () => {
          await reload();
          setBusyId(null);
          if (editing?.mode === "edit" && editing.id === p.id) setEditing(null);
        },
        (err: unknown) => {
          setBusyId(null);
          toast.error(api.errorMessage(err));
        },
      );
    });
  }

  function toggle(p: api.DevTaskProfile, enabled: boolean): void {
    setBusyId(p.id);
    api.devTaskUpdateProfile(wsId, p.id, { ...inputOf(p), enabled }).then(
      async () => {
        await reload();
        setBusyId(null);
      },
      (err: unknown) => {
        setBusyId(null);
        toast.error(api.errorMessage(err));
      },
    );
  }

  // 调序：按新顺序给每份执行配置重排 sort（0、1、2…），只改变了的那些。
  function move(index: number, delta: number): void {
    const target = index + delta;
    if (target < 0 || target >= executors.length) return;
    const order = [...executors];
    const [item] = order.splice(index, 1);
    if (item === undefined) return;
    order.splice(target, 0, item);
    const changed = order.flatMap((p, i) => (p.sort === i ? [] : [{ p, sort: i }]));
    if (changed.length === 0) return;
    setBusyId(item.id);
    Promise.all(changed.map(({ p, sort }) => api.devTaskUpdateProfile(wsId, p.id, { ...inputOf(p), sort }))).then(
      async () => {
        await reload();
        setBusyId(null);
      },
      async (err: unknown) => {
        await reload();
        setBusyId(null);
        toast.error(api.errorMessage(err));
      },
    );
  }

  /** 一段只有一份配置的角色（主对话、编排对话、审查）。 */
  function single(role: api.DevTaskProfileRole, optional: boolean): React.ReactElement {
    const p = profiles.find((x) => x.role === role);
    const editingThis = editing !== null && ((editing.mode === "edit" && p !== undefined && editing.id === p.id) || (editing.mode === "new" && editing.role === role));
    return (
      <section className="grid min-w-0 gap-2">
        <div className="grid min-w-0 gap-0.5">
          <h3 className="flex items-center gap-2 text-sm font-medium">
            {profileRoleLabel(role)}
            {optional ? <span className="text-muted-foreground text-xs font-normal">{t("可选")}</span> : null}
          </h3>
          <p className="text-muted-foreground text-xs">{roleHint(role)}</p>
        </div>
        {editingThis ? (
          <ProfileEditor
            key={p?.id ?? `new-${role}`}
            wsId={wsId}
            initial={p === undefined ? blank(role) : inputOf(p)}
            tools={tools}
            isNew={p === undefined}
            onSave={(input) => (p === undefined ? create(input) : update(p.id, input))}
            onCancel={() => setEditing(null)}
          />
        ) : p !== undefined ? (
          <ProfileCard profile={p} tools={tools} busy={busyId === p.id} onEdit={() => setEditing({ mode: "edit", id: p.id })} onDelete={() => remove(p)} />
        ) : (
          <div className={cn("flex min-w-0 flex-wrap items-center gap-2 rounded-md border border-dashed px-3 py-2 text-xs", optional ? "text-muted-foreground" : "text-signal-alert")}>
            <span className="min-w-0 flex-1">{optional ? t("没有单独的审查配置：审查沿用编排对话的配置。") : t("还没有配置：任务编排要它才能运转。")}</span>
            <Button size="xs" variant="outline" disabled={tools.length === 0} onClick={() => setEditing({ mode: "new", role })}>
              <PlusIcon />
              {t("新建")}
            </Button>
          </div>
        )}
        {(role === "main" || role === "orchestrator") && editingThis && p !== undefined ? (
          <p className="text-muted-foreground text-xs">{t("改了工具或启动方式时原会话接不上：设备关掉旧进程，下一轮开新会话；只改模型或思考强度当场切换。")}</p>
        ) : null}
      </section>
    );
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-3xl">
        <DialogHeader>
          <DialogTitle>{t("任务编排设置")}</DialogTitle>
          <DialogDescription>{t("主对话收需求、写任务书，编排对话派任务、作决定，执行对话在任务自己的 worktree 里干活，审查对话把关；提交、合入与推送由设备上的编排内核完成。配置逐份保存，立即生效。")}</DialogDescription>
        </DialogHeader>

        {overview === null ? (
          <p className="text-muted-foreground min-w-0 text-sm">{hub.overviewError ?? t("正在读取任务编排…")}</p>
        ) : (
          <>
            {overview.readiness.missing.length === 0 ? null : (
              <p className="border-signal-alert/40 bg-signal-alert/5 text-signal-alert min-w-0 rounded-md border px-3 py-2 text-xs">{t("还缺：{items}", { items: overview.readiness.missing.join(" · ") })}</p>
            )}
            {single("main", false)}
            {single("orchestrator", false)}

            <section className="grid min-w-0 gap-2">
              <div className="grid min-w-0 gap-0.5">
                <h3 className="flex items-center gap-2 text-sm font-medium">
                  {profileRoleLabel("executor")}
                  <span className="text-muted-foreground text-xs font-normal tabular-nums">{executors.length}</span>
                </h3>
                <p className="text-muted-foreground text-xs">{roleHint("executor")}</p>
              </div>
              {executors.length === 0 && !(editing?.mode === "new" && editing.role === "executor") ? (
                <p className="text-signal-alert rounded-md border border-dashed px-3 py-2 text-xs">{t("还没有执行配置：至少要一份启用的，编排对话才能派任务。")}</p>
              ) : null}
              {executors.map((p, i) =>
                editing?.mode === "edit" && editing.id === p.id ? (
                  <ProfileEditor key={p.id} wsId={wsId} initial={inputOf(p)} tools={tools} isNew={false} onSave={(input) => update(p.id, input)} onCancel={() => setEditing(null)} />
                ) : (
                  <ProfileCard
                    key={p.id}
                    profile={p}
                    tools={tools}
                    busy={busyId !== null}
                    onEdit={() => setEditing({ mode: "edit", id: p.id })}
                    onDelete={() => remove(p)}
                    onToggle={(enabled) => toggle(p, enabled)}
                    onUp={i === 0 ? undefined : () => move(i, -1)}
                    onDown={i === executors.length - 1 ? undefined : () => move(i, 1)}
                  />
                ),
              )}
              {editing?.mode === "new" && editing.role === "executor" ? (
                <ProfileEditor key="new-executor" wsId={wsId} initial={blank("executor")} tools={tools} isNew onSave={create} onCancel={() => setEditing(null)} />
              ) : (
                <Button size="sm" variant="outline" className="justify-self-start" disabled={tools.length === 0} onClick={() => setEditing({ mode: "new", role: "executor" })}>
                  <PlusIcon />
                  {t("新建执行配置")}
                </Button>
              )}
            </section>

            {single("reviewer", true)}

            <SettingsSection wsId={wsId} settings={overview.settings} onSaved={reload} />
          </>
        )}
      </DialogContent>
    </Dialog>
  );
}
