// 开发 / 项目工作空间对话的一个标签，占满终端面板的整块区域：顶部一行读数（工具 · 启动方式 · 状态、续接命令、
// 审批说明、关闭进程），中间时间线（chat-timeline.tsx）铺满宽度，底部输入盒（chat-composer.tsx：附图、
// 随内容长高的文本框、模型与思考强度选择、发送 / 中止）。设备经 SSH 在工作节点上以与终端相同的方式拉起
// 开发工具的无头协议模式，会话原生落在节点上，终端里用续接命令可以接着同一个会话聊。
//
// 模型：可选模型由 CLI 拉起后自己报（与终端里 /model 同一份，经 gate 是 gate 下发的模型），所以新对话
// 一建好终端面板就请设备预先拉起（start），这期间可以先打字，发出的第一条指令排在拉起之后。换模型
// 在两轮之间，进程开着时当场生效，没开着就记下、下次拉起后生效；本次开机还没拉起过时选择器只给
// 「读取可选模型」。
//
// 思考强度：可选档位随模型由 CLI 一并报来（与终端里给模型选档位同一份），当前模型没有可选档位时不显示；
// 与模型一样在两轮之间换、记在对话上，换模型时新模型没有所选档位就回到缺省。
//
// 附图：输入盒的按钮、粘贴、往整个标签里拖文件都能附图（PNG / JPEG / GIF / WebP，大图先在浏览器里缩小），
// 随指令以 data URI 交给设备，设备内联交给 CLI 并存一份显示副本，时间线上按 id 取回。只有图片也能发。
//
// 草稿：每个对话的文本草稿记在 sessionStorage（刷新不丢，附图不记）；发出成功才清空，失败原样留着。
//
// 陪等：只有激活的那个标签在陪等——激活时先 GET 一次时间线，再按 state.revision 与最后一条事件
// id 连续 wait（后端最多挂 25 秒）；出错退避几秒重试；失活或卸载即中止。收到文件改动或命令事件时
// 经 onWorkspaceChanged 通知页面重取目录与 Git（节流约 1 秒）。
//
// 任务编排的角色（chat.role，docs/firmware/devtask.md#角色与分工）：
//   - 主对话 / 编排对话：顶部标出角色并给「重开会话」（清空原生会话 id，时间线保留）；模型与思考强度只读，
//     在「任务编排设置」的配置里改。消息进收件箱排队，执行中也能发；输入盒上方列出排队中的项
//     （chat-inbox.tsx，陪等与动作回包都带收件箱）。时间线上的系统项是 notice 卡片。
//   - 执行对话：由编排内核驱动，只读；任务被「接管」（paused）后才能输入、换模型、中止、关进程。顶部给
//     任务 #seq 与状态（取自任务面板的陪等）。
//   - 审查对话：只读。

import { BoxIcon, BrainIcon, ChevronDownIcon, CopyIcon, ImagePlusIcon, LoaderCircleIcon, LockIcon, PowerIcon, RotateCcwIcon, Settings2Icon, ShieldCheckIcon, TriangleAlertIcon } from "lucide-react";
import { useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { DropdownMenu, DropdownMenuContent, DropdownMenuLabel, DropdownMenuRadioGroup, DropdownMenuRadioItem, DropdownMenuTrigger } from "@/components/ui/dropdown-menu";
import * as api from "@/lib/api";
import { cn } from "@/lib/cn";
import { copyText } from "@/lib/clipboard";
import { useConfirm } from "@/lib/confirm";
import { t } from "@/lib/i18n";

import { ChatComposer, useAttachments } from "./chat-composer";
import { filesOf, readDataURL } from "./chat-images";
import { ChatInboxQueue } from "./chat-inbox";
import { ChatTimeline, type TimelineIntro } from "./chat-timeline";
import { chatRoleLabel, taskStatusText, taskStatusTone } from "./devtask-labels";
import { ImagePreviewDialog, type PreviewImage } from "./image-preview";

/** 工作空间改动通知的节流间隔。 */
const CHANGED_THROTTLE_MS = 1000;

function sleep(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    const id = window.setTimeout(resolve, ms);
    signal.addEventListener("abort", () => {
      window.clearTimeout(id);
      resolve();
    }, { once: true });
  });
}

function draftKey(chatId: string): string {
  return `llmgate.devchat.draft.${chatId}`;
}

function readDraft(chatId: string): string {
  try {
    return window.sessionStorage.getItem(draftKey(chatId)) ?? "";
  } catch {
    return "";
  }
}

function writeDraft(chatId: string, text: string): void {
  try {
    if (text === "") window.sessionStorage.removeItem(draftKey(chatId));
    else window.sessionStorage.setItem(draftKey(chatId), text);
  } catch {
    // 私密窗口等拿不到 sessionStorage：不记就是了。
  }
}

/** 拖进来的是不是文件（拖文字、链接不接）。 */
function dragHasFiles(e: React.DragEvent): boolean {
  return Array.from(e.dataTransfer.types).includes("Files");
}

function mergeEvents(cur: api.DevChatEvent[], incoming: api.DevChatEvent[]): api.DevChatEvent[] {
  const last = cur[cur.length - 1]?.id ?? 0;
  const fresh = incoming.filter((e) => e.id > last);
  return fresh.length === 0 ? cur : [...cur, ...fresh];
}

/** 模型的界面名：清单里有就用 CLI 给的名字，空 id 是「缺省模型」。 */
function modelLabel(models: api.DevChatModel[] | null, id: string): string {
  if (id === "") return t("缺省模型");
  return models?.find((m) => m.id === id)?.label ?? id;
}

/** 输入框下方的模型选择。 */
function ModelPicker({ models, current, readOnly, starting, locked, switching, onStart, onPick }: {
  models: api.DevChatModel[] | null;
  /** 当前模型 id；空 = CLI 的缺省。 */
  current: string;
  /** 已归档 / 已删除：只显示。 */
  readOnly: boolean;
  /** 节点上正在拉起 CLI。 */
  starting: boolean;
  /** 正在执行一轮：不能换。 */
  locked: boolean;
  switching: boolean;
  onStart: () => void;
  onPick: (id: string) => void;
}): React.ReactElement {
  const label = modelLabel(models, current);
  if (readOnly) {
    return <span className="text-muted-foreground min-w-0 truncate">{t("模型：{model}", { model: label })}</span>;
  }
  if (models === null) {
    if (starting) {
      return (
        <span className="text-muted-foreground flex min-w-0 items-center gap-1.5">
          <LoaderCircleIcon className="size-3.5 shrink-0 animate-spin" />
          <span className="truncate">{t("正在节点上拉起 CLI，读取可选模型…")}</span>
        </span>
      );
    }
    return (
      <Button size="xs" variant="ghost" className="text-muted-foreground max-w-72 min-w-0" title={t("在节点上拉起 CLI，读出可选模型（与终端里 /model 同一份）")} onClick={onStart}>
        <BoxIcon />
        <span className="truncate">{label}</span>
        <span className="text-foreground">· {t("读取可选模型")}</span>
      </Button>
    );
  }
  if (models.length === 0) {
    return <span className="text-muted-foreground min-w-0 truncate">{t("模型：{model}（CLI 没有报可选模型）", { model: label })}</span>;
  }
  const disabledReason = switching ? t("正在切换模型…") : starting ? t("正在节点上启动…") : locked ? t("这一轮结束后再换模型") : null;
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button size="xs" variant="ghost" className="max-w-64 min-w-0" disabled={disabledReason !== null} title={disabledReason ?? t("选择模型（与终端里 /model 同一份）")}>
          {switching ? <LoaderCircleIcon className="animate-spin" /> : <BoxIcon />}
          <span className="truncate">{label}</span>
          <ChevronDownIcon />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="start" className="max-h-80 w-72 overflow-y-auto">
        <DropdownMenuLabel className="text-muted-foreground text-xs font-normal">{t("之后的指令用这个模型；进程关掉后续接仍用它。")}</DropdownMenuLabel>
        <DropdownMenuRadioGroup value={current} onValueChange={onPick}>
          {models.map((m) => (
            <DropdownMenuRadioItem key={m.id} value={m.id} className="items-start">
              <span className="min-w-0">
                <span className="block truncate">{m.label}</span>
                {m.description === undefined || m.description === "" ? null : <span className="text-muted-foreground block text-xs">{m.description}</span>}
              </span>
            </DropdownMenuRadioItem>
          ))}
        </DropdownMenuRadioGroup>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

/** 输入框下方、模型右边的思考强度选择；当前模型没有可选档位时只显示记下的档位（没有就不显示）。 */
function EffortPicker({ model, current, readOnly, starting, locked, switching, onPick }: {
  /** 当前模型（CLI 报的清单里的那项）；还不知道时为 undefined。 */
  model: api.DevChatModel | undefined;
  /** 当前档位；空 = 模型的缺省档位。 */
  current: string;
  readOnly: boolean;
  starting: boolean;
  locked: boolean;
  switching: boolean;
  onPick: (id: string) => void;
}): React.ReactElement | null {
  const efforts = model?.efforts ?? [];
  const fallback = model?.default_effort ?? "";
  const nameOf = (id: string): string => efforts.find((e) => e.id === id)?.label ?? id;
  if (efforts.length === 0 || readOnly) {
    if (current === "") return null;
    return <span className="text-muted-foreground min-w-0 truncate">{t("思考强度：{effort}", { effort: nameOf(current) })}</span>;
  }
  const label = current !== "" ? nameOf(current) : fallback !== "" ? t("缺省（{effort}）", { effort: nameOf(fallback) }) : t("缺省思考强度");
  const disabledReason = switching ? t("正在切换…") : starting ? t("正在节点上启动…") : locked ? t("这一轮结束后再换思考强度") : null;
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button size="xs" variant="ghost" className="max-w-40 min-w-0 shrink-0" disabled={disabledReason !== null} title={disabledReason ?? t("选择思考强度（与终端里给模型选的档位同一份）")}>
          {switching ? <LoaderCircleIcon className="animate-spin" /> : <BrainIcon />}
          <span className="truncate">{label}</span>
          <ChevronDownIcon />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="start" className="w-64">
        <DropdownMenuLabel className="text-muted-foreground text-xs font-normal">{t("之后的指令用这个思考强度；换模型时新模型没有这一档就回到缺省。")}</DropdownMenuLabel>
        <DropdownMenuRadioGroup value={current} onValueChange={onPick}>
          {efforts.map((e) => (
            <DropdownMenuRadioItem key={e.id} value={e.id} className="items-start">
              <span className="min-w-0">
                <span className="block truncate">{e.id === fallback ? t("{effort}（缺省）", { effort: e.label }) : e.label}</span>
                {e.description === undefined || e.description === "" ? null : <span className="text-muted-foreground block text-xs">{e.description}</span>}
              </span>
            </DropdownMenuRadioItem>
          ))}
        </DropdownMenuRadioGroup>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

export function devChatStatusLabel(status: api.DevChatStatus, engine: boolean): string {
  if (status === "starting") return t("正在启动");
  if (status === "running") return t("执行中");
  return engine ? t("进程运行中") : t("进程未运行");
}

/** 角色对话时间线空着时的说明。 */
function roleIntro(role: api.DevChatRole): TimelineIntro | undefined {
  switch (role) {
    case "main":
      return {
        title: t("主对话"),
        body: t("在这里提需求、问进展：主对话在仓库里调研、追问、把需求归进需求池、写任务书交给编排对话，并转达进展与待确认的推送。它不改文件。"),
      };
    case "orchestrator":
      return {
        title: t("编排对话"),
        body: t("编排对话按执行配置派任务、看检查与审查结论决定通过 / 返修 / 阻塞，决策包由编排内核投进来。在这里可以直接下调度类指令（如「先做 #12」）；需求请到主对话里提。"),
      };
    case "executor":
      return { title: t("执行对话"), body: t("由编排内核按任务书驱动，在任务自己的 worktree 里干活。") };
    case "reviewer":
      return { title: t("审查对话"), body: t("对照任务书审 diff 与报告，出结论即归档。") };
    default:
      return undefined;
  }
}

export function ChatPanel({ wsId, chat, active, task, profileMissing = false, onChat, onWorkspaceChanged, onOpenSettings }: {
  wsId: string;
  chat: api.DevChat;
  /** 只有激活的标签陪等。 */
  active: boolean;
  /** 执行 / 审查对话所属的任务（任务面板的陪等读数）；还没读到时为 undefined。 */
  task?: api.DevTask | undefined;
  /** 主 / 编排对话的配置已被删掉：拉不起来，顶部提示去设置里补。 */
  profileMissing?: boolean;
  /** 对话读数的真值在标签栏；读到新读数（状态、标题、session_id）时回报上去。 */
  onChat: (chat: api.DevChat) => void;
  /** 收到文件改动或命令事件（节流后）。 */
  onWorkspaceChanged?: (() => void) | undefined;
  /** 打开「任务编排设置」。 */
  onOpenSettings?: (() => void) | undefined;
}): React.ReactElement {
  const chatId = chat.id;
  const [state, setState] = useState<api.DevChatState | null>(null);
  const [events, setEvents] = useState<api.DevChatEvent[]>([]);
  // 主 / 编排对话收件箱里待处理的项（别的对话恒为 null）。
  const [inbox, setInbox] = useState<api.DevChatInboxItem[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [gone, setGone] = useState(false);
  const [draft, setDraftState] = useState(() => readDraft(chat.id));
  const [sending, setSending] = useState(false);
  const [switching, setSwitching] = useState(false);
  const attachments = useAttachments();
  const [preview, setPreview] = useState<PreviewImage | null>(null);
  const [dragging, setDragging] = useState(false);
  const dragDepth = useRef(0);
  const rootRef = useRef<HTMLDivElement>(null);
  const [panelHeight, setPanelHeight] = useState(0);
  const confirm = useConfirm();

  const imageURL = useCallback((id: number) => api.devChatImageURL(wsId, chatId, id), [wsId, chatId]);

  const setDraft = useCallback((text: string) => {
    setDraftState(text);
    writeDraft(chatId, text);
  }, [chatId]);

  // 标签高度决定输入框能长多高；隐藏的标签量出 0，不更新。
  useLayoutEffect(() => {
    const el = rootRef.current;
    if (el === null) return;
    const measure = (): void => {
      if (el.clientHeight > 0) setPanelHeight(el.clientHeight);
    };
    measure();
    const ro = new ResizeObserver(measure);
    ro.observe(el);
    return () => ro.disconnect();
  }, []);

  const onChatRef = useRef(onChat);
  onChatRef.current = onChat;
  const changedRef = useRef(onWorkspaceChanged);
  changedRef.current = onWorkspaceChanged;

  // 对话读数的真值在标签栏（chat 属性）：陪等读到的新读数回报上去，再随属性回来。
  const applyChat = useCallback((c: api.DevChat, st: api.DevChatState) => {
    onChatRef.current({ ...c, status: st.status, engine: st.engine });
  }, []);

  // 工作空间改动通知：前沿立即发，窗口内再来的并成一次尾随。
  const lastChangedRef = useRef(0);
  const changedTimerRef = useRef<number | null>(null);
  const workspaceChanged = useCallback(() => {
    const wait = CHANGED_THROTTLE_MS - (Date.now() - lastChangedRef.current);
    if (wait <= 0) {
      lastChangedRef.current = Date.now();
      changedRef.current?.();
      return;
    }
    if (changedTimerRef.current !== null) return;
    changedTimerRef.current = window.setTimeout(() => {
      changedTimerRef.current = null;
      lastChangedRef.current = Date.now();
      changedRef.current?.();
    }, wait);
  }, []);
  useEffect(() => () => {
    if (changedTimerRef.current !== null) window.clearTimeout(changedTimerRef.current);
  }, []);

  // 陪等：激活时先取一次时间线，再按 revision 连续 wait；失活 / 卸载即中止。
  useEffect(() => {
    if (!active) return;
    const ctrl = new AbortController();
    let alive = true;
    const run = async (): Promise<void> => {
      let loaded = false;
      let revision = 0;
      let after = 0;
      let failures = 0;
      while (alive) {
        try {
          if (!loaded) {
            const p = await api.devChatGet(wsId, chatId, ctrl.signal);
            if (!alive) return;
            setEvents(p.events);
            setState(p.state);
            setInbox(p.inbox ?? null);
            applyChat(p.chat, p.state);
            revision = p.state.revision;
            after = p.events[p.events.length - 1]?.id ?? 0;
            loaded = true;
          } else {
            const started = Date.now();
            const p = await api.devChatWait(wsId, chatId, revision, after, ctrl.signal);
            if (!alive) return;
            const changed = p.state.revision !== revision || p.events.length > 0;
            revision = p.state.revision;
            setState(p.state);
            if (changed) setInbox(p.inbox ?? null);
            applyChat(p.chat, p.state);
            if (p.events.length > 0) {
              after = p.events[p.events.length - 1]?.id ?? after;
              setEvents((cur) => mergeEvents(cur, p.events));
              if (p.events.some((e) => e.kind === "file" || e.kind === "command")) workspaceChanged();
            }
            // 防御：服务端没变化却立刻返回时别空转。
            if (!changed && Date.now() - started < 1000) await sleep(1000, ctrl.signal);
          }
          failures = 0;
          setError(null);
        } catch (err) {
          if (!alive || (err instanceof DOMException && err.name === "AbortError")) return;
          if (err instanceof api.ApiError && err.status === 404) {
            setGone(true);
            setError(t("这个对话已不存在。"));
            return;
          }
          if (err instanceof api.ApiError && err.status === 401 && err.code === "unauthorized") return;
          failures += 1;
          setError(api.errorMessage(err));
          await sleep(Math.min(2000 * failures, 10_000), ctrl.signal);
        }
      }
    };
    void run();
    return () => {
      alive = false;
      ctrl.abort();
    };
  }, [wsId, chatId, active, applyChat, workspaceChanged]);

  const status = state?.status ?? chat.status;
  const engine = state?.engine ?? chat.engine;
  // 预先拉起期间不算忙：可以发一条，排在拉起之后。
  const warm = state?.warm ?? false;
  const busy = status !== "idle" && !warm;
  const archived = chat.archived_at !== null;
  const role = chat.role;
  // 主 / 编排对话：消息进收件箱排队，执行中也能发；模型与思考强度随配置。
  const queued = api.devChatHasInbox(role);
  // 执行对话只有任务被接管时归用户操作；审查对话恒只读。
  const locked = role === "reviewer" || (role === "executor" && task?.status !== "paused");
  const resume = api.devChatResumeCommand(chat);
  const models = state?.models ?? null;
  const currentModel = state === null || state.model === "" ? chat.model : state.model;
  const currentEffort = state === null || state.effort === "" ? chat.effort : state.effort;

  function afterState(st: api.DevChatState, c: api.DevChat = chat): void {
    setState((cur) => (cur !== null && cur.revision > st.revision ? cur : st));
    onChatRef.current({ ...c, status: st.status, engine: st.engine });
  }

  function startEngine(): void {
    api.devChatStart(wsId, chatId).then(
      (r) => afterState(r.state),
      (err: unknown) => toast.error(api.errorMessage(err)),
    );
  }

  function pickModel(id: string): void {
    if (id === currentModel || switching) return;
    setSwitching(true);
    api.devChatSetModel(wsId, chatId, id).then(
      (r) => {
        setSwitching(false);
        afterState(r.state, r.chat);
      },
      (err: unknown) => {
        setSwitching(false);
        toast.error(api.errorMessage(err));
      },
    );
  }

  function pickEffort(id: string): void {
    if (id === currentEffort || switching) return;
    setSwitching(true);
    api.devChatSetEffort(wsId, chatId, id).then(
      (r) => {
        setSwitching(false);
        afterState(r.state, r.chat);
      },
      (err: unknown) => {
        setSwitching(false);
        toast.error(api.errorMessage(err));
      },
    );
  }

  function send(): void {
    const text = draft.trim();
    const ready = attachments.list.flatMap((a) => (a.image === null ? [] : [a.image]));
    if ((text === "" && ready.length === 0) || attachments.pending > 0 || sending || (busy && !queued) || archived || gone || locked) return;
    setSending(true);
    Promise.all(ready.map((img) => readDataURL(img.blob)))
      .then((images) => api.devChatSend(wsId, chatId, text, images))
      .then(
        (r) => {
          setSending(false);
          setDraft("");
          attachments.clear();
          // 主 / 编排对话回的是对话此刻的行、运行态与收件箱：新消息立刻显示为排队中。
          if (r.inbox !== undefined) setInbox(r.inbox);
          afterState(r.state, r.chat ?? chat);
        },
        (err: unknown) => {
          setSending(false);
          toast.error(err instanceof Error && !(err instanceof api.ApiError) ? err.message : api.errorMessage(err));
        },
      );
  }

  /** 空着的输入框按 ↑：取最近一条带正文的指令。 */
  function recall(): string | null {
    for (let i = events.length - 1; i >= 0; i -= 1) {
      const ev = events[i];
      if (ev?.kind === "user" && ev.body !== "") return ev.body;
    }
    return null;
  }

  function interrupt(): void {
    api.devChatInterrupt(wsId, chatId).then(
      (r) => afterState(r.state),
      (err: unknown) => toast.error(api.errorMessage(err)),
    );
  }

  function stop(): void {
    const go = (): void => {
      api.devChatStop(wsId, chatId).then(
        (r) => afterState(r.state),
        (err: unknown) => toast.error(api.errorMessage(err)),
      );
    };
    if (!busy) {
      go();
      return;
    }
    void confirm({ title: t("关闭节点上的进程？"), body: <p>{t("正在执行的这一轮会被结束。会话仍在节点上，下一条指令自动续接。")}</p>, confirmText: t("关闭进程") }).then((ok) => {
      if (ok) go();
    });
  }

  // 重开会话：关进程、清空原生会话 id，时间线保留；事实以需求池与任务表为准，新会话照样接得上。
  function reopen(): void {
    void confirm({
      title: role === "main" ? t("重开主对话的会话？") : t("重开编排对话的会话？"),
      body: [
        <p key="a">{t("节点上的 CLI 进程会关闭，原生会话 id 清空，下一轮开一个新会话；这里的时间线保留。")}</p>,
        <p key="b">{t("需求、任务与进展都记在需求池与任务表里，新会话从那里接着干，不依赖原会话的上下文。正在执行的这一轮会被结束。")}</p>,
      ],
      confirmText: t("重开会话"),
    }).then((ok) => {
      if (!ok) return;
      api.devChatReopen(wsId, chatId).then(
        (r) => {
          afterState(r.state, r.chat);
          toast.success(t("已重开会话"));
        },
        (err: unknown) => toast.error(api.errorMessage(err)),
      );
    });
  }

  function copyResume(): void {
    if (resume === null) return;
    void copyText(resume).then((ok) => {
      if (ok) toast.success(t("已复制续接命令"));
      else toast.error(t("复制失败，请手动选中复制"));
    });
  }

  const toolLabel = api.devToolLabel(chat.tool);
  const readOnly = archived || gone || locked;
  const dot = busy ? "bg-signal-alert" : engine ? "bg-signal-ok" : "bg-muted-foreground";
  const lockedPlaceholder =
    role === "reviewer"
      ? t("审查对话只读：由编排内核驱动，出结论即归档。")
      : task !== undefined && api.devTaskTerminal(task.status)
        ? t("任务已结束：执行对话只读。")
        : t("执行对话由编排内核驱动：在任务面板「接管」后才能输入");
  const placeholder = archived
    ? role === "free"
      ? t("对话已归档：恢复后才能继续。")
      : t("对话已归档，只读。")
    : gone
      ? t("这个对话已不存在。")
      : locked
        ? lockedPlaceholder
        : queued
          ? busy
            ? t("执行中也可以发：消息排进收件箱，这一轮结束后一起交给 {tool}", { tool: toolLabel })
            : t("给 {tool} 下指令，可附图片；连发的消息攒 2 秒合成一轮", { tool: toolLabel })
          : t("给 {tool} 下指令，可附图片", { tool: toolLabel });
  const fixedHint = t("主对话与编排对话的模型与思考强度在「任务编排设置」的配置里改");
  return (
    <div
      ref={rootRef}
      className="bg-card @container absolute inset-0 flex min-h-0 flex-col"
      onDragEnter={(e) => {
        if (!dragHasFiles(e)) return;
        e.preventDefault();
        dragDepth.current += 1;
        setDragging(true);
      }}
      onDragOver={(e) => {
        if (!dragHasFiles(e)) return;
        e.preventDefault();
        e.dataTransfer.dropEffect = readOnly ? "none" : "copy";
      }}
      onDragLeave={(e) => {
        if (!dragHasFiles(e)) return;
        dragDepth.current = Math.max(0, dragDepth.current - 1);
        if (dragDepth.current === 0) setDragging(false);
      }}
      onDrop={(e) => {
        if (!dragHasFiles(e)) return;
        e.preventDefault();
        dragDepth.current = 0;
        setDragging(false);
        if (readOnly) return;
        const files = filesOf(e.dataTransfer);
        const images = files.filter((f) => f.type === "" || f.type.startsWith("image/"));
        if (images.length < files.length) toast.error(t("只能附加图片"));
        attachments.add(images);
      }}
    >
      <div className="flex min-h-9 min-w-0 flex-wrap items-center gap-x-2 gap-y-1 border-b px-3 py-1 text-xs">
        {role === "free" ? null : (
          <span className="bg-primary/10 text-primary shrink-0 rounded px-1.5 leading-5 font-medium">{chatRoleLabel(role)}</span>
        )}
        {task === undefined || (role !== "executor" && role !== "reviewer") ? null : (
          <span className={cn("flex shrink-0 items-center gap-1 rounded border px-1.5 leading-5", taskStatusTone(task.status))} title={task.title}>
            <span className="font-mono">#{task.seq}</span>
            {taskStatusText(task)}
          </span>
        )}
        <span className="flex shrink-0 items-center gap-1.5 font-medium">
          <span className={cn("inline-block size-2 rounded-full", dot, busy && "animate-pulse")} />
          {toolLabel}
        </span>
        <span className="bg-muted text-muted-foreground shrink-0 rounded px-1.5 leading-5">{chat.via_gate ? t("经 gate") : t("直接启动")}</span>
        <span className="text-muted-foreground shrink-0">{devChatStatusLabel(status, engine)}</span>
        {resume === null ? null : (
          <span className="flex min-w-0 items-center gap-0.5" title={t("在终端里执行可接着这个会话聊；两边不要同时写同一个会话")}>
            <code className="bg-muted min-w-0 truncate rounded px-1 font-mono text-[11px]">{resume}</code>
            <Button size="icon-xs" variant="ghost" aria-label={t("复制续接命令")} title={t("复制续接命令（在终端里执行可接着这个会话聊；两边不要同时写同一个会话）")} onClick={copyResume}>
              <CopyIcon />
            </Button>
          </span>
        )}
        <div className="ml-auto flex shrink-0 items-center gap-2">
          {locked && !archived ? (
            <span className="text-muted-foreground flex items-center gap-1" title={lockedPlaceholder}>
              <LockIcon className="size-3.5" />
              <span className="hidden @xl:inline">{t("只读")}</span>
            </span>
          ) : null}
          <span className="text-muted-foreground flex items-center gap-1" title={t("工具审批一律放行，开对话即信任该工作空间目录。")}>
            <ShieldCheckIcon className="size-3.5" />
            <span className="hidden @xl:inline">{t("审批自动放行")}</span>
          </span>
          {queued ? (
            <Button size="xs" variant="outline" title={t("关掉进程并清空原生会话，下一轮开新会话；时间线保留")} onClick={reopen}>
              <RotateCcwIcon />
              <span className="hidden @md:inline">{t("重开会话")}</span>
            </Button>
          ) : null}
          {engine && !locked ? (
            <Button size="xs" variant="outline" title={t("关掉节点上的 CLI 进程；会话仍在节点上，下一条指令自动续接")} onClick={stop}>
              <PowerIcon />
              <span className="hidden @md:inline">{t("关闭进程")}</span>
            </Button>
          ) : null}
        </div>
      </div>
      {error !== null ? <p role="alert" className="text-signal-danger bg-destructive/5 border-b px-3 py-1 text-[11px]">{error}</p> : null}
      {queued && profileMissing ? (
        <div className="text-signal-alert bg-signal-alert/5 flex flex-wrap items-center gap-2 border-b px-3 py-1 text-[11px]">
          <TriangleAlertIcon className="size-3.5 shrink-0" />
          <span className="min-w-0 flex-1">{role === "main" ? t("主对话配置已被删除：补上配置前这个对话拉不起来，排队的消息会一直等着。") : t("编排对话配置已被删除：补上配置前这个对话拉不起来，排队的消息会一直等着。")}</span>
          {onOpenSettings === undefined ? null : (
            <Button size="xs" variant="outline" onClick={onOpenSettings}>
              <Settings2Icon />
              {t("任务编排设置")}
            </Button>
          )}
        </div>
      ) : null}
      <ChatTimeline
        events={events}
        state={state}
        active={active}
        toolLabel={toolLabel}
        intro={roleIntro(role)}
        imageURL={imageURL}
        onPreview={setPreview}
      />
      {queued ? <ChatInboxQueue items={inbox} wsId={wsId} chatId={chatId} busy={busy} onInbox={setInbox} /> : null}
      <ChatComposer
        draft={draft}
        onDraftChange={setDraft}
        attachments={attachments}
        readOnly={readOnly}
        busy={locked ? false : busy}
        sending={sending}
        sendTitle={queued ? t("放进收件箱排队") : warm ? t("发送（CLI 启动后执行）") : t("发送")}
        panelHeight={panelHeight}
        placeholder={placeholder}
        queueWhileBusy={queued}
        onSend={send}
        onInterrupt={interrupt}
        onRecall={recall}
        pickers={
          locked ? null : queued ? (
            <span className="flex min-w-0 items-center gap-1" title={fixedHint}>
              <ModelPicker
                models={models}
                current={currentModel}
                readOnly
                starting={false}
                locked
                switching={false}
                onStart={startEngine}
                onPick={pickModel}
              />
              <EffortPicker
                model={models?.find((m) => m.id === currentModel)}
                current={currentEffort}
                readOnly
                starting={false}
                locked
                switching={false}
                onPick={pickEffort}
              />
              {onOpenSettings === undefined ? null : (
                <Button size="icon-xs" variant="ghost" className="text-muted-foreground shrink-0" aria-label={t("任务编排设置")} title={fixedHint} onClick={onOpenSettings}>
                  <Settings2Icon />
                </Button>
              )}
            </span>
          ) : (
            <>
              <ModelPicker
                models={models}
                current={currentModel}
                readOnly={readOnly}
                starting={status === "starting"}
                locked={status === "running"}
                switching={switching}
                onStart={startEngine}
                onPick={pickModel}
              />
              <EffortPicker
                model={models?.find((m) => m.id === currentModel)}
                current={currentEffort}
                readOnly={readOnly}
                starting={status === "starting"}
                locked={status === "running"}
                switching={switching}
                onPick={pickEffort}
              />
            </>
          )
        }
      />
      {dragging && !readOnly ? (
        <div className="border-primary bg-background/85 text-primary pointer-events-none absolute inset-2 z-20 flex flex-col items-center justify-center gap-2 rounded-xl border-2 border-dashed text-sm font-medium">
          <ImagePlusIcon className="size-8" />
          {t("松开即可附加图片（最多 {n} 张）", { n: api.DEV_CHAT_MAX_IMAGES })}
        </div>
      ) : null}
      <ImagePreviewDialog image={preview} onClose={() => setPreview(null)} />
    </div>
  );
}
