// 工作空间终端面板：tmux 会话标签页（xterm.js ↔ WebSocket ↔ 设备 ↔ 守护进程）。只列本工作
// 空间的会话（prefix 前缀）；不自动开终端，没有会话时空着并给出「新建终端」与「启动开发工具」。
//
// 会话名：第一个叫 main（tmux 会话 <prefix>-main），之后按 t1、t2、t3 顺序取最小的空号
// （<prefix>-t<n>），主机清单与已开标签里已占用的都算，不重名；标签上只显示 main / t<n>。
// 启动开发工具的会话同样按这个顺序取名，工具本身由探测标出。
//
// 启动开发工具有两种：经 gate（`gate <tool>`，用主机上 gate 保存的设备地址与密钥）与直接启动
// （工具自己的程序、自己的配置与登录）。「+」弹框（launch-dialog.tsx）只列主机上已安装的工具
// （会话清单的 launch），gate 没装或没配密钥时经 gate 只给原因。
//
// 会话清单每 5 秒重取一次（页面可见时）：守护进程沿每个 pane 的子进程树认出会话里正在
// 跑的开发工具（gate 拉起的，或直接运行的工具），并按工具那一屏的字样与最后输出时刻报出
// 运行态（执行中 / 等待确认 / 空闲），标签上以短徽标标出（tool-badge.tsx，按运行态换色、
// 执行中转圈），弹框里也标出该工具已在哪个标签里跑；已安装的工具也随之刷新。这是管理台
// 零轮询纪律的例外，只在本面板挂载期间生效；终端连接是唯一的长连接。
//
// 终端断开后由 terminal.tsx 自动重连（会话留在主机上）；标签上的红点表示断开且没在重连，
// 点一下标签即重连。
//
// 对话标签（chat-panel.tsx）与 tmux 标签并排：每个未归档的开发空间对话一个标签（MessageSquare
// 图标 + 工具短名 + 标题），在工作节点上以与终端相同的方式拉起开发工具的无头协议模式。对话清单
// 挂载时取一次，之后只在本页动作（新建、归档、恢复、删除）后重取，不轮询；标签上的状态由激活的
// 那个对话的陪等回报。「+」弹框里每个工具一行，「对话」按钮只给 devchat 支持的工具，经 gate 的
// 判据同终端；新对话建好即请设备预先拉起 CLI，好在输入框下方选模型（chat-panel.tsx）。标签栏最右的
// 「历史对话」另开弹框（chat-history-dialog.tsx）列已归档的对话，点击即恢复并打开，每项可删除，
// 也可一次删除全部（只删设备上的记录）。关对话标签 = 归档（要确认）。标签栏最右一组都是图标加文字的按钮：
// 「操作说明」弹框讲终端里的滚动、复制与粘贴，「刷新」重取会话与对话清单，再是「历史对话」。
// 激活标签记在同一个 sessionStorage 键里，对话标签记作 chat:<id>。
//
// 项目工作空间的任务编排（devtask，use-devtask.ts 的读数，docs/firmware/devtask.md#界面；开发工作空间不传
// devtask，没有下面这些）：标签栏最前面是两个固定标签
// 「主对话」「编排」（键 role:main / role:orchestrator），不能关，没有 tmux 会话时也在；角色对话还没建（缺
// 配置）时标签里给引导与「任务编排设置」按钮，配置被删了则在对话顶部提示。固定标签上的小数字是收件箱里
// 排队中的条数。普通对话标签不含主 / 编排 / 审查对话；每个未归档的执行对话一个标签（锤子图标，标题是
// 「#seq 标题」），任务没结束时不能关。任务面板「打开执行对话」经 focus 请求激活对应标签：已归档的执行
// 对话、审查对话作只读的临时标签打开，关掉只是收起标签。执行对话由编排内核在节点上建、任务结束时归档，
// 任务读数（陪等）里出现清单还没有的对话、或结束任务的执行对话仍未归档时重取一次对话清单。

import { CircleHelpIcon, HammerIcon, HistoryIcon, MessageSquareIcon, MessagesSquareIcon, PanelRightCloseIcon, PlusIcon, RefreshCwIcon, SearchCheckIcon, Settings2Icon, SquareTerminalIcon, WorkflowIcon, XIcon } from "lucide-react";
import { Suspense, lazy, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import * as api from "@/lib/api";
import { cn } from "@/lib/cn";
import { useConfirm } from "@/lib/confirm";
import { t } from "@/lib/i18n";

import { ChatPanel, devChatStatusLabel } from "./chat-panel";
import { ChatHistoryDialog, archivedChats, chatTitle } from "./chat-history-dialog";
import { taskStatusText } from "./devtask-labels";
import { LaunchDialog } from "./launch-dialog";
import type { TerminalState } from "./terminal";
import { ToolBadge, toolStatusText } from "./tool-badge";
import { type DevTaskHub, devTaskErrorText } from "./use-devtask";

// xterm.js 只有终端用：按需加载，别让每次进管理台都下载它。
const TerminalView = lazy(() => import("./terminal").then((m) => ({ default: m.TerminalView })));

/** 会话清单（含工具探测）的重取间隔。 */
const POLL_MS = 5000;

interface OpenTab {
  name: string;
  /** 是否是主机上的 tmux 会话（true）还是没有 tmux 时的非持久 shell（false）。 */
  tmux: boolean;
  /** 标签被激活过才建终端连接：进页时会话全部列出，但只连人点到的那个。 */
  attached: boolean;
  state: TerminalState;
  /** 点断开的标签要求重连的计数（TerminalView 的 retry）。 */
  retry: number;
  /** 探测到会话里正在跑的开发工具。 */
  tool?: api.DevTool | undefined;
  /** 那个工具的运行态（旧版守护进程不报）。 */
  toolState?: api.DevToolState | undefined;
}

/** 会话名在标签上的显示名：去掉 <prefix>- 前缀；不带这个前缀的（旧会话）原样显示。 */
export function sessionLabel(prefix: string, name: string): string {
  return name.startsWith(`${prefix}-`) ? name.slice(prefix.length + 1) : name;
}

/** 本工作空间的会话：<prefix> 本身或 <prefix>-…。 */
export function sessionInScope(prefix: string, name: string): boolean {
  return name === prefix || name.startsWith(`${prefix}-`);
}

/** 下一个会话名：main 空着就用 main，否则 t1、t2… 里最小的空号。taken 是主机清单与已开标签里的名字。 */
export function nextSessionName(prefix: string, taken: Set<string>): string {
  const main = `${prefix}-main`;
  if (!taken.has(main)) return main;
  for (let n = 1; ; n += 1) {
    const candidate = `${prefix}-t${n}`;
    if (!taken.has(candidate)) return candidate;
  }
}

/** 标签排序：main 最前，t<n> 按数字，其余按名字。 */
function sessionOrder(prefix: string, a: string, b: string): number {
  const rank = (name: string): [number, number, string] => {
    const label = sessionLabel(prefix, name);
    if (label === "main") return [0, 0, label];
    const m = /^t(\d+)$/.exec(label);
    if (m !== null) return [1, Number(m[1]), label];
    return [2, 0, label];
  };
  const [ga, na, la] = rank(a);
  const [gb, nb, lb] = rank(b);
  if (ga !== gb) return ga - gb;
  if (na !== nb) return na - nb;
  return la < lb ? -1 : la > lb ? 1 : 0;
}

// 终端标签列表镜像主机上本工作空间的 tmux 会话：进页、刷新、切页回来与每次周期重取都把
// 会话对上，会话本身一直在主机后台跑；关标签 = 结束会话（要确认）。当前激活的标签名记在
// sessionStorage 里（storageKey），回来时接着看同一个。
function readActive(key: string): string | null {
  try {
    return window.sessionStorage.getItem(key);
  } catch {
    return null;
  }
}

function writeActive(key: string, name: string | null): void {
  try {
    if (name === null) window.sessionStorage.removeItem(key);
    else window.sessionStorage.setItem(key, name);
  } catch {
    // 私密窗口等拿不到 sessionStorage：不记就是了。
  }
}

// 对话标签的键：chat:<id>。tmux 会话名都以 ws- 打头，两类键不会撞。
const CHAT_KEY = "chat:";

function chatKey(id: string): string {
  return `${CHAT_KEY}${id}`;
}

function isChatKey(key: string | null): key is string {
  return key !== null && key.startsWith(CHAT_KEY);
}

// 固定标签（主对话、编排）的键：role:<role>，与 tmux 会话名、对话键都不撞。
const ROLE_KEY = "role:";

type FixedRole = "main" | "orchestrator";
const FIXED_ROLES: readonly FixedRole[] = ["main", "orchestrator"];

function roleKey(role: FixedRole): string {
  return `${ROLE_KEY}${role}`;
}

function isRoleKey(key: string | null): key is string {
  return key !== null && key.startsWith(ROLE_KEY);
}

function byCreated(a: api.DevChat, b: api.DevChat): number {
  return a.created_at < b.created_at ? -1 : a.created_at > b.created_at ? 1 : 0;
}

/**
 * 标签栏里的对话（固定标签之外）：未归档的普通对话，再是未归档的执行对话，各按创建先后排，免得标签随活动跳位；
 * 最后是任务面板打开的临时标签（已归档的执行对话、审查对话）。主 / 编排对话在固定标签里。
 */
function tabChats(list: api.DevChatList | null, peek: ReadonlySet<string>): api.DevChat[] {
  if (list === null) return [];
  const open = list.chats.filter((c) => c.archived_at === null && (c.role === "free" || c.role === "executor"));
  const free = open.filter((c) => c.role === "free").sort(byCreated);
  const exec = open.filter((c) => c.role === "executor").sort(byCreated);
  const shown = new Set(open.map((c) => c.id));
  const extra = list.chats.filter((c) => peek.has(c.id) && !shown.has(c.id) && c.role !== "main" && c.role !== "orchestrator").sort(byCreated);
  return [...free, ...exec, ...extra];
}

/** 标签栏一枚标签的配色：选中的用主题色描边加底（同文件树、Git 面板的选中行），未选中的淡字、悬停才提亮。 */
function tabTone(on: boolean): string {
  return on ? "border-primary/60 bg-primary/15 text-foreground" : "text-muted-foreground hover:bg-muted hover:text-foreground";
}

/** 固定标签的角色对话还没建（缺配置）时的引导。 */
function RoleGuide({ role, hub, profileExists, chatListLoaded, onOpenSettings }: {
  role: FixedRole;
  hub: DevTaskHub;
  /** 配置已有（对话马上会建好，只是清单还没取到）。 */
  profileExists: boolean;
  chatListLoaded: boolean;
  onOpenSettings?: (() => void) | undefined;
}): React.ReactElement {
  const Icon = role === "main" ? MessagesSquareIcon : WorkflowIcon;
  const error = devTaskErrorText(hub) ?? hub.overviewError;
  const missing = hub.overview?.readiness.missing ?? [];
  let body: React.ReactNode;
  if (hub.overview === null && error === null) {
    body = <p>{t("正在读取任务编排…")}</p>;
  } else if (hub.overview === null || hub.unavailable) {
    body = <p className="text-signal-danger">{error}</p>;
  } else if (profileExists || !chatListLoaded) {
    body = <p>{t("正在读取对话…")}</p>;
  } else {
    body = (
      <>
        <p className="text-foreground text-base font-medium">{role === "main" ? t("主对话还没有配置") : t("编排对话还没有配置")}</p>
        <p className="max-w-md">
          {role === "main"
            ? t("主对话收你的需求、追问、把需求归进需求池并写任务书，再把进展与待确认的推送转告你。它用哪个工具、什么模型，在「任务编排设置」里配。")
            : t("编排对话按执行配置派任务、看检查与审查结论决定通过 / 返修 / 阻塞。它用哪个工具、什么模型，在「任务编排设置」里配。")}
        </p>
        {missing.length === 0 ? null : <p className="text-signal-alert text-xs">{t("还缺：{items}", { items: missing.join(" · ") })}</p>}
        {onOpenSettings === undefined ? null : (
          <Button size="sm" variant="secondary" onClick={onOpenSettings}>
            <Settings2Icon />
            {t("任务编排设置")}
          </Button>
        )}
      </>
    );
  }
  return (
    <div className="bg-card text-muted-foreground absolute inset-0 flex flex-col items-center justify-center gap-3 p-6 text-center text-sm">
      <Icon className="size-8 opacity-60" />
      {body}
    </div>
  );
}

/** 标签栏「操作说明」打开的弹框：终端里的滚动、复制与粘贴。 */
function TerminalHelpDialog({ open, onOpenChange }: { open: boolean; onOpenChange: (open: boolean) => void }): React.ReactElement {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent closeOnOutsideClick className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{t("终端操作说明")}</DialogTitle>
          <DialogDescription asChild>
            <ul className="list-disc space-y-2 pl-5 leading-relaxed">
              <li>{t("滚轮翻看历史。")}</li>
              <li>{t("拖选即复制，选区保留高亮，单击取消。")}</li>
              <li>{t("按住 Shift（macOS 为 Option）拖选走浏览器选区，Ctrl+Shift+C 或带选区时的 Ctrl+C 复制（macOS 为 ⌘C）。")}</li>
              <li>{t("右键用浏览器菜单粘贴。")}</li>
            </ul>
          </DialogDescription>
        </DialogHeader>
        <DialogFooter showCloseButton />
      </DialogContent>
    </Dialog>
  );
}

/** 任务面板请终端面板打开某个对话（nonce 每次不同，同一个对话可以反复请求）。 */
export interface ChatFocusRequest {
  chat: api.DevChat;
  nonce: number;
}

export function TerminalPanel({
  console: con,
  storageKey,
  dir,
  prefix,
  wsId,
  onWorkspaceChanged,
  devtask,
  focus,
  onOpenSettings,
  launchModes,
  gateDenied,
  onOpenTools,
  onSessions,
  collapsed = false,
  onCollapse,
}: {
  console: api.DevConsole;
  /** sessionStorage 里记「上次激活的标签」的键。 */
  storageKey: string;
  /** 新会话的起始目录。 */
  dir: string;
  /** 本工作空间的会话名前缀（api.workspaceSessionPrefix）：只列它名下的会话，新会话按 main / t<n> 取名。 */
  prefix: string;
  /** 开发 / 项目工作空间 id：对话标签按它取清单、建对话。 */
  wsId: string;
  /** 对话里改了文件或跑了命令（已节流）：页面据此重取目录与 Git。 */
  onWorkspaceChanged?: (() => void) | undefined;
  /** 任务编排读数：给了就有「主对话」「编排」两个固定标签与执行对话标签。 */
  devtask?: DevTaskHub | undefined;
  /** 从任务面板来的「打开这个对话」请求。 */
  focus?: ChatFocusRequest | null | undefined;
  /** 打开「任务编排设置」。 */
  onOpenSettings?: (() => void) | undefined;
  /** 工具配置里每个开发工具勾选的启动方式：「新建」弹框只给勾了的。 */
  launchModes?: api.LaunchModes | undefined;
  /** gate 保存的那把密钥不能经 gate 启动的工具 → 原因。 */
  gateDenied?: ReadonlyMap<api.DevTool, string> | undefined;
  /** 打开这个工作空间的「工具配置」。 */
  onOpenTools?: (() => void) | undefined;
  /** 每次取到会话清单（进页、动作后与每 5 秒）：页面右栏「活动终端」里当前工作空间那一行用它。 */
  onSessions?: ((list: api.TmuxList) => void) | undefined;
  /** 这一栏收起着（页面只隐藏、不卸载）：终端按没激活算，展开时走激活的路子重新适配尺寸、取回焦点。 */
  collapsed?: boolean | undefined;
  /** 收起这一栏；给了才有收起按钮（页面只在有预览栏接手宽度时给）。 */
  onCollapse?: (() => void) | undefined;
}): React.ReactElement {
  const fixedOn = devtask !== undefined;
  const [sessions, setSessions] = useState<api.TmuxList | null>(null);
  const [listError, setListError] = useState<string | null>(null);
  const [listLoading, setListLoading] = useState(true);
  const [tabs, setTabs] = useState<OpenTab[]>([]);
  const [active, setActiveState] = useState<string | null>(null);
  const confirm = useConfirm();
  // 对话清单（含已归档的）：挂载时取一次，之后只在本页动作后重取。
  const [chatList, setChatList] = useState<api.DevChatList | null>(null);
  const [chatError, setChatError] = useState<string | null>(null);
  // 激活过的对话才挂面板；切走后留着（草稿与滚动位置不丢），只有激活的那个陪等。
  const [visited, setVisited] = useState<ReadonlySet<string>>(() => new Set());
  const [launchOpen, setLaunchOpen] = useState(false);
  const [historyOpen, setHistoryOpen] = useState(false);
  const [helpOpen, setHelpOpen] = useState(false);
  const [deletingAll, setDeletingAll] = useState(false);
  // 任务面板打开的临时标签（已归档的执行对话、审查对话）：只读，关掉只是收起。
  const [peek, setPeek] = useState<ReadonlySet<string>>(() => new Set());

  // 最新的 tabs / active 镜像：对账与关标签要读它们，又不想让 effect 依赖它们自激。
  const tabsRef = useRef(tabs);
  tabsRef.current = tabs;
  const activeRef = useRef(active);
  activeRef.current = active;
  const sessionsRef = useRef(sessions);
  sessionsRef.current = sessions;
  const chatListRef = useRef(chatList);
  chatListRef.current = chatList;
  const peekRef = useRef(peek);
  peekRef.current = peek;
  const fixedOnRef = useRef(fixedOn);
  fixedOnRef.current = fixedOn;
  const chatSeqRef = useRef(0);
  const onSessionsRef = useRef(onSessions);
  onSessionsRef.current = onSessions;
  // 只认最后一次发起的清单请求（切主机或手动刷新时旧结果不能盖新的）。
  const seqRef = useRef(0);

  // 取一次会话清单。manual 为真时转刷新图标；周期重取静默，不闪。
  const load = useCallback((manual: boolean) => {
    const mine = ++seqRef.current;
    if (manual) setListLoading(true);
    con.tmuxList().then(
      (data) => {
        if (mine !== seqRef.current) return;
        setSessions(data);
        setListError(null);
        setListLoading(false);
        onSessionsRef.current?.(data);
      },
      (err: unknown) => {
        if (mine !== seqRef.current) return;
        setListLoading(false);
        if (err instanceof api.ApiError && err.status === 401 && err.code === "unauthorized") return;
        setListError(api.errorMessage(err));
      },
    );
  }, [con]);

  // 进页取一次，之后页面可见时每 POLL_MS 重取一次（工具探测靠它）；切回前台立刻补一次。
  useEffect(() => {
    load(true);
    const tick = (): void => {
      if (document.visibilityState === "visible") load(false);
    };
    const id = window.setInterval(tick, POLL_MS);
    document.addEventListener("visibilitychange", tick);
    return () => {
      window.clearInterval(id);
      document.removeEventListener("visibilitychange", tick);
      seqRef.current += 1;
    };
  }, [load]);

  const setActive = useCallback((name: string | null) => {
    setActiveState(name);
    writeActive(storageKey, name);
    if (name !== null) setTabs((prev) => prev.map((x) => (x.name === name && !x.attached ? { ...x, attached: true } : x)));
  }, [storageKey]);

  // 取一次对话清单（挂载时与本页动作后）；只认最后一次发起的。
  const loadChats = useCallback(() => {
    const mine = ++chatSeqRef.current;
    api.devChatList(wsId).then(
      (data) => {
        if (mine !== chatSeqRef.current) return;
        setChatList(data);
        setChatError(null);
      },
      (err: unknown) => {
        if (mine !== chatSeqRef.current) return;
        if (err instanceof api.ApiError && err.status === 401 && err.code === "unauthorized") return;
        setChatList((cur) => cur ?? { tools: [], chats: [] });
        setChatError(api.errorMessage(err));
      },
    );
  }, [wsId]);

  useEffect(() => {
    loadChats();
    return () => {
      chatSeqRef.current += 1;
    };
  }, [loadChats]);

  // 把一个对话的新读数并进清单（新建、归档、恢复，或激活标签的陪等回报）。
  const updateChat = useCallback((chat: api.DevChat) => {
    setChatList((cur) => {
      if (cur === null) return cur;
      const has = cur.chats.some((c) => c.id === chat.id);
      return { ...cur, chats: has ? cur.chats.map((c) => (c.id === chat.id ? chat : c)) : [chat, ...cur.chats] };
    });
  }, []);

  // 激活过的对话（含固定标签）记下来，面板从此一直挂着。
  useEffect(() => {
    if (isChatKey(active) || isRoleKey(active)) setVisited((prev) => (prev.has(active) ? prev : new Set(prev).add(active)));
  }, [active]);

  // 对话清单到了（或变了）：激活的对话标签已不在（归档、删除）就换一个；还没有激活标签时，
  // 上次看的是对话（或固定标签）就回到它。上次看的是终端而会话清单还没到时交给下面的会话对账。
  // 正看着的执行 / 审查对话被编排内核归档（任务结束）时不跳走，留作只读的临时标签。
  useEffect(() => {
    if (chatList === null) return;
    const open = tabChats(chatList, peekRef.current).map((c) => chatKey(c.id));
    const cur = activeRef.current;
    if (cur !== null && (isRoleKey(cur) ? fixedOn : !isChatKey(cur) || open.includes(cur))) return;
    if (isChatKey(cur)) {
      const id = cur.slice(CHAT_KEY.length);
      const gone = chatList.chats.find((c) => c.id === id);
      if (gone !== undefined && (gone.role === "executor" || gone.role === "reviewer")) {
        setPeek((prev) => (prev.has(id) ? prev : new Set(prev).add(id)));
        return;
      }
    }
    const remembered = readActive(storageKey);
    if (remembered !== null && (open.includes(remembered) || (fixedOn && isRoleKey(remembered)))) {
      setActive(remembered);
      return;
    }
    if (cur === null && sessionsRef.current === null) return;
    const next = fixedOn ? roleKey("main") : (tabsRef.current[0]?.name ?? open[0] ?? null);
    if (next !== cur) setActive(next);
  }, [chatList, storageKey, setActive, fixedOn]);

  // 任务读数里出现了清单还没有的角色 / 执行对话（编排内核在节点上新建的），或结束了的任务的执行对话在清单里
  // 仍未归档：重取一次对话清单。同一组差异只重取一次，免得对不上时反复取。
  const staleSigRef = useRef("");
  const readiness = devtask?.overview?.readiness;
  const devTasks = devtask?.tasks ?? null;
  useEffect(() => {
    if (chatList === null || (readiness === undefined && devTasks === null)) return;
    const known = new Map(chatList.chats.map((c) => [c.id, c] as const));
    const stale: string[] = [];
    for (const id of [readiness?.main_chat_id ?? "", readiness?.orchestrator_chat_id ?? ""]) {
      if (id !== "" && !known.has(id)) stale.push(id);
    }
    for (const task of devTasks ?? []) {
      if (task.executor_chat_id === "") continue;
      const terminal = api.devTaskTerminal(task.status);
      const c = known.get(task.executor_chat_id);
      if (c === undefined ? !terminal : terminal && c.archived_at === null) stale.push(`${task.executor_chat_id}:${terminal ? 1 : 0}`);
    }
    const sig = stale.join("|");
    if (sig === "" || sig === staleSigRef.current) return;
    staleSigRef.current = sig;
    loadChats();
  }, [chatList, readiness, devTasks, loadChats]);

  // 任务面板请打开一个对话：主 / 编排对话切到固定标签；未归档的普通 / 执行对话切到它的标签；其余（已归档、
  // 审查对话）作临时标签打开。
  useEffect(() => {
    if (focus === null || focus === undefined) return;
    const c = focus.chat;
    if (c.role === "main" || c.role === "orchestrator") {
      if (fixedOnRef.current) setActive(roleKey(c.role));
      return;
    }
    setChatList((cur) => (cur === null || cur.chats.some((x) => x.id === c.id) ? cur : { ...cur, chats: [c, ...cur.chats] }));
    const cur = chatListRef.current?.chats.find((x) => x.id === c.id) ?? c;
    const tabbed = cur.archived_at === null && (cur.role === "free" || cur.role === "executor");
    if (!tabbed) setPeek((prev) => (prev.has(c.id) ? prev : new Set(prev).add(c.id)));
    setActive(chatKey(c.id));
  }, [focus, setActive]);

  // 每次拿到会话清单就把标签列表对上：主机上有而列表里没有的补进来，主机上已经没了的
  // 拿掉（非持久 shell 不在清单里，留着），探测到的工具与运行态写到标签上。没有激活标签时优先回到
  // 上次看的那个。一个会话都没有就空着，不替人开。
  useEffect(() => {
    const data = sessions;
    if (data === null) return;
    const visible = data.sessions.filter((s) => sessionInScope(prefix, s.name)).sort((a, b) => sessionOrder(prefix, a.name, b.name));
    const names = new Set(visible.map((s) => s.name));
    const byName = new Map(visible.map((s) => [s.name, s] as const));
    const cur = activeRef.current;
    const curTab = tabsRef.current.find((x) => x.name === cur);
    // 对话标签归对话清单的对账管；清单还没到时先信上次记下的对话。
    const chats = tabChats(chatListRef.current, peekRef.current);
    const chatOk = (key: string | null): boolean =>
      (isRoleKey(key) && fixedOnRef.current) || (isChatKey(key) && (chatListRef.current === null || chats.some((c) => chatKey(c.id) === key)));
    let next = cur;
    if (cur === null || !(names.has(cur) || (curTab !== undefined && !curTab.tmux) || chatOk(cur))) {
      const remembered = readActive(storageKey);
      const firstChat = chats[0] === undefined ? null : chatKey(chats[0].id);
      // 有固定标签时缺省看主对话（标签栏第一个）。
      next = remembered !== null && (names.has(remembered) || chatOk(remembered)) ? remembered : fixedOnRef.current ? roleKey("main") : (visible[0]?.name ?? firstChat);
    }
    setTabs((prev) => {
      const kept = prev.filter((x) => !x.tmux || names.has(x.name)).map((x) => {
        const s = byName.get(x.name);
        return x.tmux && (x.tool !== s?.tool || x.toolState !== s?.state) ? { ...x, tool: s?.tool, toolState: s?.state } : x;
      });
      const have = new Set(kept.map((x) => x.name));
      const added = visible.filter((s) => !have.has(s.name)).map((s): OpenTab => ({ name: s.name, tmux: true, attached: false, state: "idle", retry: 0, tool: s.tool, toolState: s.state }));
      const all = [...kept, ...added].sort((a, b) => sessionOrder(prefix, a.name, b.name));
      return all.map((x) => (x.name === next && !x.attached ? { ...x, attached: true } : x));
    });
    if (next !== cur) {
      setActiveState(next);
      writeActive(storageKey, next);
    }
  }, [sessions, storageKey, prefix]);

  function open(name: string, tmux: boolean): void {
    const tab: OpenTab = { name, tmux, attached: true, state: "connecting", retry: 0 };
    setTabs((prev) => (prev.some((x) => x.name === name) ? prev : [...prev, tab].sort((a, b) => sessionOrder(prefix, a.name, b.name))));
    setActive(name);
  }

  function remove(name: string): void {
    const rest = tabsRef.current.filter((x) => x.name !== name);
    setTabs((prev) => prev.filter((x) => x.name !== name));
    const firstChat = tabChats(chatListRef.current, peekRef.current)[0];
    if (activeRef.current === name) setActive(rest[0]?.name ?? (firstChat === undefined ? (fixedOnRef.current ? roleKey("main") : null) : chatKey(firstChat.id)));
  }

  function close(tab: OpenTab): void {
    if (!tab.tmux) {
      remove(tab.name);
      return;
    }
    const label = sessionLabel(prefix, tab.name);
    void confirm({ title: t("结束终端 {name}？", { name: label }), body: <p>{t("会话里正在运行的程序都会被结束。")}</p>, confirmText: t("结束会话"), danger: true }).then((ok) => {
      if (!ok) return;
      con.tmuxKill(tab.name).then(
        () => {
          remove(tab.name);
          load(false);
        },
        (err: unknown) => {
          if (err instanceof api.ApiError && err.code === "not_found") {
            // 会话已经在主机上结束（比如在里面敲了 exit）：直接收掉标签。
            remove(tab.name);
            load(false);
            return;
          }
          toast.error(api.errorMessage(err));
        },
      );
    });
  }

  // 纯终端：建一个会话。带 tool：守护进程先确认主机上 gate 可用，会话建好后直接敲入
  // `gate <tool>`；direct 时不经 gate，敲入工具自己的程序。主机没有 gate / 没配密钥 / 没装
  // 工具 / 没有 tmux 都原样报错，不退化成裸 shell。名字按 main / t<n> 顺序取，主机清单与
  // 已开标签（含非持久 shell）里的都算已占用。
  function create(tool?: api.DevTool, direct = false): void {
    const taken = new Set((sessions?.sessions ?? []).map((s) => s.name).concat(tabsRef.current.map((x) => x.name)));
    const name = nextSessionName(prefix, taken);
    con.tmuxNew(name, dir, tool, direct).then(
      () => {
        open(name, true);
        load(false);
      },
      (err: unknown) => {
        if (tool === undefined && err instanceof api.ApiError && err.code === "tmux_missing") {
          // 没有 tmux 也能开一个非持久的 shell：守护进程会退化成直接起 shell。
          toast(t("主机上没有 tmux，改为直接打开 shell（关闭标签即结束）"));
          open(name, false);
          return;
        }
        toast.error(api.errorMessage(err));
      },
    );
  }

  // 新对话：设备记下对话，第一条指令时才在节点上拉起工具。建好即激活它的标签。
  // 新对话建好就请设备预先拉起 CLI：可选模型要 CLI 自己报，拉起期间可以先打字、选模型等它就绪。
  function createChat(tool: api.DevTool, viaGate: boolean): void {
    api.devChatCreate(wsId, tool, viaGate).then(
      (r) => {
        updateChat(r.chat);
        setActive(chatKey(r.chat.id));
        loadChats();
        // 拉起的进展由对话面板的陪等读到。
        api.devChatStart(wsId, r.chat.id).catch((err: unknown) => toast.error(api.errorMessage(err)));
      },
      (err: unknown) => toast.error(api.errorMessage(err)),
    );
  }

  // 关对话标签 = 归档（先关节点上的进程）；记录与节点上的会话都留着，可从「历史对话」恢复。
  function closeChat(chat: api.DevChat): void {
    void confirm({
      title: t("归档对话「{title}」？", { title: chatTitle(chat) }),
      body: <p>{t("节点上的 CLI 进程会先关闭；对话记录与节点上的会话都会保留，可在「历史对话」里恢复。")}</p>,
      confirmText: t("归档"),
    }).then((ok) => {
      if (!ok) return;
      api.devChatArchive(wsId, chat.id, true).then(
        (r) => {
          const key = chatKey(chat.id);
          setVisited((prev) => {
            if (!prev.has(key)) return prev;
            const next = new Set(prev);
            next.delete(key);
            return next;
          });
          // 先切走：否则归档后的执行对话会被当成「内核归档了正看着的对话」而留作临时标签。
          if (activeRef.current === key) {
            const rest = tabChats(chatListRef.current, peekRef.current).filter((c) => c.id !== chat.id);
            setActive(fixedOnRef.current ? roleKey("main") : (tabsRef.current[0]?.name ?? (rest[0] === undefined ? null : chatKey(rest[0].id))));
          }
          updateChat(r.chat);
          loadChats();
        },
        (err: unknown) => toast.error(api.errorMessage(err)),
      );
    });
  }

  // 收起任务面板打开的临时标签（不动对话本身）。
  function closePeek(chat: api.DevChat): void {
    const key = chatKey(chat.id);
    setPeek((prev) => {
      if (!prev.has(chat.id)) return prev;
      const next = new Set(prev);
      next.delete(chat.id);
      return next;
    });
    setVisited((prev) => {
      if (!prev.has(key)) return prev;
      const next = new Set(prev);
      next.delete(key);
      return next;
    });
    if (activeRef.current === key) setActive(fixedOnRef.current ? roleKey("main") : (tabsRef.current[0]?.name ?? null));
  }

  function restoreChat(chat: api.DevChat): void {
    api.devChatArchive(wsId, chat.id, false).then(
      (r) => {
        updateChat(r.chat);
        setActive(chatKey(r.chat.id));
        loadChats();
      },
      (err: unknown) => toast.error(api.errorMessage(err)),
    );
  }

  function deleteChat(chat: api.DevChat): void {
    void confirm({
      title: t("删除对话「{title}」？", { title: chatTitle(chat) }),
      body: <p>{t("只删除设备上的对话记录，不可恢复；节点上的会话不动，仍可在终端里续接。")}</p>,
      confirmText: t("删除"),
      danger: true,
    }).then((ok) => {
      if (!ok) return;
      api.devChatDelete(wsId, chat.id).then(
        () => {
          setChatList((cur) => (cur === null ? cur : { ...cur, chats: cur.chats.filter((c) => c.id !== chat.id) }));
          loadChats();
        },
        (err: unknown) => toast.error(api.errorMessage(err)),
      );
    });
  }

  // 历史对话「删除全部」：逐条走单删接口，一条失败不拦后面的；删掉的先从清单里摘掉，最后重取一次。
  function deleteArchivedChats(archived: api.DevChat[]): void {
    void confirm({
      title: t("删除全部 {n} 个历史对话？", { n: archived.length }),
      body: <p>{t("只删除设备上的对话记录，不可恢复；节点上的会话不动，仍可在终端里续接。")}</p>,
      confirmText: t("全部删除"),
      danger: true,
    }).then(async (ok) => {
      if (!ok) return;
      setDeletingAll(true);
      let failed = 0;
      let firstError: unknown = null;
      for (const chat of archived) {
        try {
          await api.devChatDelete(wsId, chat.id);
          setChatList((cur) => (cur === null ? cur : { ...cur, chats: cur.chats.filter((c) => c.id !== chat.id) }));
        } catch (err: unknown) {
          failed++;
          firstError ??= err;
        }
      }
      setDeletingAll(false);
      loadChats();
      if (failed > 0) toast.error(t("{n} 个对话没能删除：{error}", { n: failed, error: api.errorMessage(firstError) }));
    });
  }

  const tmuxMissing = sessions !== null && !sessions.available;
  const nextLabel = sessionLabel(prefix, nextSessionName(prefix, new Set((sessions?.sessions ?? []).map((s) => s.name).concat(tabs.map((x) => x.name)))));
  // 每个开发工具正在哪些标签里跑（弹框里标出来，免得重复开）。
  const runningIn = new Map<api.DevTool, string[]>();
  for (const tab of tabs) {
    if (tab.tool === undefined) continue;
    runningIn.set(tab.tool, [...(runningIn.get(tab.tool) ?? []), sessionLabel(prefix, tab.name)]);
  }
  const chats = useMemo(() => tabChats(chatList, peek), [chatList, peek]);
  const archivedCount = archivedChats(chatList).length;
  // 标签栏里的是不是临时标签（任务面板打开的已归档 / 审查对话）。
  const peeked = (chat: api.DevChat): boolean => !(chat.archived_at === null && (chat.role === "free" || chat.role === "executor"));
  const taskOf = (chat: api.DevChat): api.DevTask | undefined => (chat.task_id === "" ? undefined : devtask?.taskById(chat.task_id));
  // 主 / 编排对话：优先按就绪情况给的 id 认，没有就按角色认。
  const roleChat = (role: FixedRole): api.DevChat | undefined => {
    const id = role === "main" ? readiness?.main_chat_id : readiness?.orchestrator_chat_id;
    return chatList?.chats.find((c) => (id !== undefined && id !== "" ? c.id === id : c.role === role));
  };
  // 配置还在不在（概览还没到时当作在，不误报）。
  const hasProfile = (role: FixedRole): boolean => devtask?.overview?.profiles.some((p) => p.role === role) ?? true;
  const nothing = tabs.length === 0 && chats.length === 0 && !fixedOn;

  return (
    <div className="flex h-full min-h-0 flex-col">
      <div className="flex items-center border-b">
        <div className="flex min-w-0 flex-1 items-center gap-1 overflow-x-auto px-2 py-1">
          {fixedOn
            ? FIXED_ROLES.map((role) => {
                const key = roleKey(role);
                const listed = roleChat(role);
                // 没激活的固定标签：状态点按陪等带来的运行态（对话清单里的读数只在激活时更新）。
                const live = devtask.roleChats[role];
                const chat = listed !== undefined && live !== undefined && live.id === listed.id && active !== key ? { ...listed, status: live.status, engine: live.engine } : listed;
                const pending = devtask.inbox[role];
                const Icon = role === "main" ? MessagesSquareIcon : WorkflowIcon;
                const name = role === "main" ? t("主对话") : t("编排");
                const detail =
                  chat === undefined
                    ? t("还没有配置：在「任务编排设置」里配好后出现")
                    : `${api.devToolLabel(chat.tool)} · ${chat.via_gate ? t("经 gate") : t("直接启动")} · ${devChatStatusLabel(chat.status, chat.engine)}`;
                return (
                  <div key={key} className={cn("flex shrink-0 items-center gap-1 rounded-md border px-2 py-0.5 text-xs", tabTone(active === key))}>
                    <button
                      type="button"
                      className="flex items-center gap-1"
                      title={`${name}\n${detail}${pending > 0 ? `\n${t("排队中 {n} 条", { n: pending })}` : ""}`}
                      onClick={() => setActive(key)}
                    >
                      <span className={cn("inline-block size-1.5 shrink-0 rounded-full", chat === undefined ? "bg-signal-alert" : chat.status !== "idle" ? "bg-signal-alert" : chat.engine ? "bg-signal-ok" : "bg-muted-foreground")} />
                      <Icon className="size-3 shrink-0" />
                      <span className="font-medium">{name}</span>
                      {pending > 0 ? (
                        <span className="bg-primary text-primary-foreground rounded-full px-1.5 text-[10px] leading-4 tabular-nums" aria-label={t("排队中 {n} 条", { n: pending })}>
                          {pending}
                        </span>
                      ) : null}
                    </button>
                  </div>
                );
              })
            : null}
          {fixedOn ? <span className="bg-border mx-0.5 h-4 w-px shrink-0" aria-hidden /> : null}
          {tabs.map((tab) => {
            const label = sessionLabel(prefix, tab.name);
            return (
              <div key={tab.name} className={cn("flex items-center gap-1 rounded-md border px-2 py-0.5 text-xs", tabTone(active === tab.name))}>
                <button
                  type="button"
                  className="flex items-center font-mono"
                  title={`${tab.tmux ? t("tmux 会话 {name}", { name: tab.name }) : t("非持久 shell {name}", { name: tab.name })}${tab.tool === undefined ? "" : ` · ${toolStatusText(tab.tool, tab.toolState)}`}${tab.state === "closed" ? ` · ${t("已断开，点击重新连接")}` : ""}`}
                  onClick={() => {
                    if (tab.state === "closed") setTabs((prev) => prev.map((x) => (x.name === tab.name ? { ...x, retry: x.retry + 1 } : x)));
                    setActive(tab.name);
                  }}
                >
                  <span className={cn("mr-1 inline-block size-1.5 rounded-full", tab.state === "open" ? "bg-signal-ok" : tab.state === "closed" ? "bg-signal-danger" : tab.state === "connecting" ? "bg-signal-alert" : "bg-muted-foreground")} />
                  {label}
                  {tab.tool === undefined ? null : <ToolBadge tool={tab.tool} state={tab.toolState} className="ml-1" />}
                </button>
                <button type="button" aria-label={tab.tmux ? t("结束终端 {name}", { name: label }) : t("关闭标签 {name}", { name: label })} className="hover:bg-background rounded p-0.5" onClick={() => close(tab)}>
                  <XIcon className="size-3" />
                </button>
              </div>
            );
          })}
          {chats.map((chat) => {
            const key = chatKey(chat.id);
            const title = chatTitle(chat);
            const temp = peeked(chat);
            const task = taskOf(chat);
            const Icon = chat.role === "executor" ? HammerIcon : chat.role === "reviewer" ? SearchCheckIcon : MessageSquareIcon;
            // 执行对话在任务结束前归编排内核管，不能关（归档）。
            const closable = temp || chat.role === "free" || (task === undefined ? devtask?.tasks != null : api.devTaskTerminal(task.status));
            const taskLine = task === undefined ? "" : `\n${t("任务 #{seq} · {status}", { seq: task.seq, status: taskStatusText(task) })}`;
            return (
              <div key={key} className={cn("flex shrink-0 items-center gap-1 rounded-md border px-2 py-0.5 text-xs", tabTone(active === key), temp && "border-dashed")}>
                <button
                  type="button"
                  className="flex min-w-0 items-center gap-1"
                  title={`${title}\n${api.devToolLabel(chat.tool)} · ${chat.via_gate ? t("经 gate") : t("直接启动")} · ${devChatStatusLabel(chat.status, chat.engine)}${taskLine}${temp ? `\n${t("只读查看")}` : ""}`}
                  onClick={() => setActive(key)}
                >
                  <span className={cn("inline-block size-1.5 shrink-0 rounded-full", chat.status !== "idle" ? "bg-signal-alert" : chat.engine ? "bg-signal-ok" : "bg-muted-foreground")} />
                  <Icon className="size-3 shrink-0" />
                  <span className="shrink-0 font-mono">{chat.tool}</span>
                  <span className="max-w-32 truncate">{title}</span>
                </button>
                {!closable ? null : temp ? (
                  <button type="button" aria-label={t("收起标签 {title}", { title })} title={t("收起标签")} className="hover:bg-background rounded p-0.5" onClick={() => closePeek(chat)}>
                    <XIcon className="size-3" />
                  </button>
                ) : (
                  <button type="button" aria-label={t("归档对话 {title}", { title })} title={t("归档对话")} className="hover:bg-background rounded p-0.5" onClick={() => closeChat(chat)}>
                    <XIcon className="size-3" />
                  </button>
                )}
              </div>
            );
          })}
          <Button size="icon-xs" variant="ghost" aria-label={t("新终端、开发工具或对话")} title={t("新终端、开发工具或对话")} onClick={() => setLaunchOpen(true)}>
            <PlusIcon />
          </Button>
          <div className="ml-auto flex shrink-0 items-center gap-2 text-xs">
            {tmuxMissing ? <span className="text-signal-alert">{t("主机上没有 tmux：终端不持久")}</span> : null}
            {listError !== null ? <span className="text-signal-danger">{listError}</span> : null}
            {chatError !== null ? <span className="text-signal-danger" title={chatError}>{t("对话清单读取失败")}</span> : null}
            <Button size="xs" variant="ghost" title={t("终端操作说明")} onClick={() => setHelpOpen(true)}>
              <CircleHelpIcon />
              {t("操作说明")}
            </Button>
            <Button
              size="xs"
              variant="ghost"
              title={t("重新读取会话与对话清单")}
              disabled={listLoading}
              onClick={() => {
                load(true);
                loadChats();
              }}
            >
              <RefreshCwIcon className={cn(listLoading && "animate-spin")} />
              {t("刷新")}
            </Button>
            <Button size="xs" variant="ghost" title={t("已归档的对话：恢复或删除")} onClick={() => setHistoryOpen(true)}>
              <HistoryIcon />
              {t("历史对话")}
              {archivedCount === 0 ? null : <span className="text-muted-foreground font-normal tabular-nums">{archivedCount}</span>}
            </Button>
          </div>
        </div>
        {/* 标签多了这一行会横向滚动，收起按钮放在滚动区外：终端窄的时候正是要用它的时候。 */}
        {onCollapse === undefined ? null : (
          <Button size="icon-xs" variant="ghost" className="text-muted-foreground mr-1 shrink-0" aria-label={t("收起终端栏")} title={t("收起终端栏，把宽度让给预览")} onClick={onCollapse}>
            <PanelRightCloseIcon />
          </Button>
        )}
      </div>
      <div className="relative min-h-0 flex-1 bg-[#181818]">
        {/* 有固定标签时「什么都没有」的引导不出现，会话清单还没到、又没有激活标签时在这里给读取中。 */}
        {fixedOn && active === null && sessions === null ? (
          <p className="text-muted-foreground absolute inset-0 flex items-center justify-center text-sm">{listError ?? t("正在读取主机上的 tmux 会话…")}</p>
        ) : null}
        {nothing ? (
          sessions === null ? (
            <p className="text-muted-foreground absolute inset-0 flex items-center justify-center text-sm">{listError ?? t("正在读取主机上的 tmux 会话…")}</p>
          ) : (
            <div className="text-muted-foreground absolute inset-0 flex flex-col items-center justify-center gap-3 p-6 text-center text-sm">
              <SquareTerminalIcon className="size-8 opacity-60" />
              <p>{t("还没有打开终端或对话。")}</p>
              <div className="flex flex-wrap items-center justify-center gap-2">
                <Button size="sm" variant="secondary" onClick={() => create()}>
                  <PlusIcon />
                  {t("新建终端")}
                </Button>
                <Button size="sm" variant="outline" onClick={() => setLaunchOpen(true)}>
                  <MessageSquareIcon />
                  {t("启动开发工具或对话")}
                </Button>
              </div>
            </div>
          )
        ) : null}
        {fixedOn
          ? FIXED_ROLES.filter((role) => active === roleKey(role) || visited.has(roleKey(role))).map((role) => {
              const key = roleKey(role);
              const chat = roleChat(role);
              return (
                <div key={key} className={cn("absolute inset-0", active === key ? "block" : "hidden")}>
                  {chat !== undefined ? (
                    <ChatPanel
                      key={chat.id}
                      wsId={wsId}
                      chat={chat}
                      active={active === key}
                      profileMissing={!hasProfile(role)}
                      onChat={updateChat}
                      onWorkspaceChanged={onWorkspaceChanged}
                      onOpenSettings={onOpenSettings}
                    />
                  ) : (
                    <RoleGuide role={role} hub={devtask} profileExists={hasProfile(role) && devtask.overview !== null} chatListLoaded={chatList !== null} onOpenSettings={onOpenSettings} />
                  )}
                </div>
              );
            })
          : null}
        {chats.filter((chat) => active === chatKey(chat.id) || visited.has(chatKey(chat.id))).map((chat) => (
          <div key={chatKey(chat.id)} className={cn("absolute inset-0", active === chatKey(chat.id) ? "block" : "hidden")}>
            <ChatPanel wsId={wsId} chat={chat} active={active === chatKey(chat.id)} task={taskOf(chat)} onChat={updateChat} onWorkspaceChanged={onWorkspaceChanged} onOpenSettings={onOpenSettings} />
          </div>
        ))}
        {tabs.filter((tab) => tab.attached).map((tab) => (
          <div key={tab.name} className={cn("absolute inset-0", active === tab.name ? "block" : "hidden")}>
            <Suspense fallback={<p className="text-muted-foreground p-3 text-xs">{t("加载终端…")}</p>}>
              <TerminalView
                url={(cols, rows) => con.terminalURL(tab.name, dir, cols, rows)}
                active={active === tab.name && !collapsed}
                persistent={tab.tmux}
                retry={tab.retry}
                onState={(state) => setTabs((prev) => prev.map((x) => (x.name === tab.name ? { ...x, state } : x)))}
              />
            </Suspense>
          </div>
        ))}
      </div>
      <LaunchDialog
        open={launchOpen}
        onOpenChange={setLaunchOpen}
        dir={dir}
        nextLabel={nextLabel}
        tmuxMissing={tmuxMissing}
        launch={sessions?.launch}
        runningIn={runningIn}
        chatList={chatList}
        chatError={chatError}
        modes={launchModes}
        gateDenied={gateDenied}
        onOpenTools={onOpenTools}
        onTerminal={create}
        onChat={createChat}
      />
      <TerminalHelpDialog open={helpOpen} onOpenChange={setHelpOpen} />
      <ChatHistoryDialog
        open={historyOpen}
        onOpenChange={setHistoryOpen}
        chatList={chatList}
        chatError={chatError}
        onRestore={restoreChat}
        onDelete={deleteChat}
        onDeleteAll={deleteArchivedChats}
        deletingAll={deletingAll}
      />
    </div>
  );
}
