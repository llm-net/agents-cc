// 开发 / 项目工作空间页的右栏「活动终端」：列出开着终端（tmux 会话）的开发 / 项目工作空间，每个工作空间下逐个列出
// 跑着开发工具的终端与工具的运行态（执行中 / 等待确认 / 空闲，devd 随会话清单报来），点一行切过去。
//
// 读数：工作台挂载时（每次切到别的工作空间都重挂）取一次工作空间清单，再对每台 devd 可用的主机取一次 tmux 会话清单
// （同一台主机上的存量工作空间共用一次），按会话名前缀 ws-<name> 归到工作空间——前缀互相包含时归最长的那个；之后
// 页面可见时每 15 秒静默重取一次（运行态会自己变，这是管理台零轮询纪律的例外，只在本栏挂载期间生效；上一次还没
// 回来就跳过这一拍），切回前台立刻补一次，点刷新也取一次。当前工作空间这一行改用终端面板每 5 秒重取的会话清单
// （live），主机上只有当前工作空间时不另取。创作工作空间没有终端，不列；devd 不可用（含 VM 没在跑）的主机不去读，
// 读失败的只计数。

import { Loader2Icon, PanelRightCloseIcon, PanelRightOpenIcon, RefreshCwIcon, SquareTerminalIcon } from "lucide-react";
import { useCallback, useEffect, useRef, useState } from "react";

import { Button } from "@/components/ui/button";
import { sessionInScope, sessionLabel } from "@/features/devconsole/terminal-panel";
import { TOOL_STATE_TEXT, ToolBadge, toolStateLabel } from "@/features/devconsole/tool-badge";
import * as api from "@/lib/api";
import { cn } from "@/lib/cn";
import { t } from "@/lib/i18n";

import { workspaceKindLabel } from "./header";

/** 其余工作空间的会话清单（工具与运行态）的重取间隔；当前工作空间那一行由终端面板每 5 秒报来。 */
const POLL_MS = 15000;

const KIND_DOT: Record<api.WorkspaceKind, string> = {
  dev: "bg-kind-dev",
  project: "bg-kind-project",
  studio: "bg-kind-studio",
};

interface SpaceSessions {
  ws: api.Workspace;
  sessions: api.TmuxSession[];
}

interface ActiveSnapshot {
  spaces: SpaceSessions[];
  /** 会话清单读失败的主机上的工作空间数。 */
  failed: number;
}

/** 跑着开发工具的会话。 */
type ToolSession = api.TmuxSession & { tool: api.DevTool };

/** 两份会话清单是否一样（名字、探测到的工具与运行态）：终端面板每 5 秒报一次，没变就不重渲染工作台。 */
export function sameSessions(a: readonly api.TmuxSession[], b: readonly api.TmuxSession[]): boolean {
  return a.length === b.length && a.every((s, i) => s.name === b[i]?.name && s.tool === b[i]?.tool && s.state === b[i]?.state);
}

/** 会话归哪个工作空间：前缀能认领它的里面最长的那个（存量布局同一台主机上 ws-a 与 ws-a-b 并存时不重复计）。 */
function owner(spaces: readonly api.Workspace[], name: string): api.Workspace | undefined {
  let best: api.Workspace | undefined;
  for (const ws of spaces) {
    const prefix = api.workspaceSessionPrefix(ws);
    if (sessionInScope(prefix, name) && (best === undefined || prefix.length > api.workspaceSessionPrefix(best).length)) best = ws;
  }
  return best;
}

async function loadActive(currentId: string): Promise<ActiveSnapshot> {
  const { workspaces } = await api.listWorkspaces();
  const byHost = new Map<number, api.Workspace[]>();
  for (const ws of workspaces) {
    if (ws.kind === "studio" || ws.host_id === 0 || !ws.host_ready) continue;
    byHost.set(ws.host_id, [...(byHost.get(ws.host_id) ?? []), ws]);
  }
  const perHost = await Promise.all(
    [...byHost].map(async ([hostId, spaces]) => {
      // 主机上只有当前工作空间：那一行用终端面板报来的会话清单，不另取。
      if (spaces.every((ws) => ws.id === currentId)) return spaces.map((ws): SpaceSessions => ({ ws, sessions: [] }));
      try {
        const list = await api.devConsole(hostId).tmuxList();
        return spaces.map((ws): SpaceSessions => ({ ws, sessions: list.sessions.filter((s) => owner(spaces, s.name) === ws) }));
      } catch {
        return spaces.length;
      }
    }),
  );
  const spaces: SpaceSessions[] = [];
  let failed = 0;
  for (const r of perHost) {
    if (typeof r === "number") failed += r;
    else spaces.push(...r);
  }
  spaces.sort((a, b) => a.ws.name.localeCompare(b.ws.name));
  return { spaces, failed };
}

/** 跑着开发工具的会话，按会话顺序。 */
function toolSessions(sessions: readonly api.TmuxSession[]): ToolSession[] {
  return sessions.filter((s): s is ToolSession => s.tool !== undefined);
}

export function ActiveTerminals({ currentId, live, collapsed, onCollapse, onExpand, onOpen }: {
  currentId: string;
  /** 当前工作空间的会话（终端面板报来的，已按前缀筛过）；还没报来是 null。 */
  live: readonly api.TmuxSession[] | null;
  collapsed: boolean;
  onCollapse: () => void;
  onExpand: () => void;
  /** 切到另一个工作空间。 */
  onOpen: (ws: api.Workspace) => void;
}): React.ReactElement {
  const [snap, setSnap] = useState<ActiveSnapshot | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  // 只认最后一次发起的读取（手动刷新与周期重取交错时旧结果不能盖新的）；inflight 是还没回来的那次的序号。
  const seqRef = useRef(0);
  const inflightRef = useRef(0);

  // 读一次。manual 为真时转刷新图标；周期重取静默、上一次还没回来就跳过，出错时留着上一份读数。
  const load = useCallback((manual: boolean) => {
    if (!manual && inflightRef.current !== 0) return;
    const mine = ++seqRef.current;
    inflightRef.current = mine;
    if (manual) setLoading(true);
    const settle = (): boolean => {
      if (inflightRef.current === mine) inflightRef.current = 0;
      return mine === seqRef.current;
    };
    loadActive(currentId).then(
      (data) => {
        if (!settle()) return;
        setSnap(data);
        setError(null);
        setLoading(false);
      },
      (err: unknown) => {
        if (!settle()) return;
        setLoading(false);
        if (err instanceof api.ApiError && err.status === 401 && err.code === "unauthorized") return;
        setError(api.errorMessage(err));
      },
    );
  }, [currentId]);

  // 挂载时读一次，之后页面可见时每 POLL_MS 重取一次；切回前台立刻补一次。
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

  const rows = (snap?.spaces ?? [])
    .map((x) => (x.ws.id === currentId && live !== null ? { ws: x.ws, sessions: [...live] } : x))
    .filter((x) => x.sessions.length > 0);
  const failed = snap?.failed ?? 0;
  const others = rows.filter((x) => x.ws.id !== currentId);
  // 别的工作空间里有开发工具停在审批或选择提示上：收起时的提示点换成提醒色。
  const othersWaiting = others.some((x) => x.sessions.some((s) => s.tool !== undefined && s.state === "waiting"));

  if (collapsed) {
    return (
      <div className="flex h-full flex-col items-center gap-1 py-1">
        <Button size="icon-sm" variant="ghost" aria-label={t("展开活动终端栏")} title={t("展开活动终端栏")} onClick={onExpand}>
          <PanelRightOpenIcon />
        </Button>
        <Button
          size="icon-sm"
          variant="ghost"
          className="text-muted-foreground relative"
          aria-label={t("活动终端")}
          title={othersWaiting ? t("{n} 个工作空间开着终端，有开发工具在等待确认", { n: rows.length }) : t("{n} 个工作空间开着终端", { n: rows.length })}
          onClick={onExpand}
        >
          <SquareTerminalIcon />
          {others.length > 0 ? <span className={cn("absolute top-1 right-1 size-1.5 rounded-full", othersWaiting ? "bg-signal-alert" : "bg-signal-ok")} aria-hidden /> : null}
        </Button>
      </div>
    );
  }

  return (
    <div className="flex h-full min-h-0 flex-col">
      <div className="flex h-11 shrink-0 items-center gap-1 border-b pr-1 pl-3">
        <span className="text-sm font-medium">{t("活动终端")}</span>
        {snap === null ? null : <span className="text-muted-foreground text-xs tabular-nums">{rows.length}</span>}
        <Button
          size="icon-xs"
          variant="ghost"
          className="text-muted-foreground ml-auto"
          aria-label={t("刷新")}
          title={t("重新读取各工作空间的终端")}
          disabled={loading}
          onClick={() => load(true)}
        >
          <RefreshCwIcon className={cn(loading && "animate-spin")} />
        </Button>
        <Button size="icon-xs" variant="ghost" className="text-muted-foreground" aria-label={t("收起活动终端栏")} title={t("收起活动终端栏，把宽度让给终端与对话")} onClick={onCollapse}>
          <PanelRightCloseIcon />
        </Button>
      </div>
      <div className="min-h-0 flex-1 overflow-y-auto p-1.5">
        {snap === null ? (
          error !== null ? (
            <p role="alert" className="text-destructive px-1.5 py-1 text-xs break-words">{error}</p>
          ) : (
            <p className="text-muted-foreground flex items-center gap-1.5 px-1.5 py-1 text-xs">
              <Loader2Icon className="size-3.5 animate-spin" />
              {t("正在读取…")}
            </p>
          )
        ) : rows.length === 0 ? (
          <p className="text-muted-foreground px-1.5 py-1 text-xs">{t("没有开着终端的工作空间。")}</p>
        ) : (
          <ul className="flex flex-col gap-1">
            {rows.map(({ ws, sessions }) => {
              const current = ws.id === currentId;
              const prefix = api.workspaceSessionPrefix(ws);
              const host = ws.host_name === "" ? ws.host_address : ws.host_name;
              const names = sessions
                .map((s) => {
                  if (s.tool === undefined) return sessionLabel(prefix, s.name);
                  const state = s.state === undefined ? "" : ` · ${toolStateLabel(s.state)}`;
                  return `${sessionLabel(prefix, s.name)} (${api.devToolLabel(s.tool)}${state})`;
                })
                .join(", ");
              const tools = toolSessions(sessions);
              const body = (
                <>
                  <span className="flex w-full items-center gap-1.5">
                    <span className={cn("size-2 shrink-0 rounded-full", KIND_DOT[ws.kind])} aria-hidden />
                    <span className="min-w-0 flex-1 truncate font-medium">{ws.name}</span>
                    <span className="text-muted-foreground flex shrink-0 items-center gap-0.5 tabular-nums">
                      <SquareTerminalIcon className="size-3" aria-hidden />
                      {sessions.length}
                    </span>
                  </span>
                  {tools.length === 0 ? null : (
                    <span className="flex w-full flex-col gap-0.5 pl-3.5">
                      {tools.map((s) => (
                        <span key={s.name} className="flex w-full items-center gap-1.5">
                          <ToolBadge tool={s.tool} state={s.state} />
                          <span className="text-muted-foreground min-w-0 flex-1 truncate font-mono text-[11px]">{sessionLabel(prefix, s.name)}</span>
                          {s.state === undefined ? null : <span className={cn("shrink-0 text-[11px]", TOOL_STATE_TEXT[s.state])}>{toolStateLabel(s.state)}</span>}
                        </span>
                      ))}
                    </span>
                  )}
                </>
              );
              const title = `${workspaceKindLabel(ws.kind)} · ${host}\n${t("终端：{names}", { names })}`;
              const row = "flex w-full flex-col items-start gap-0.5 rounded-md border px-2 py-1.5 text-left text-xs";
              return (
                <li key={ws.id}>
                  {current ? (
                    <div aria-current="page" title={title} className={cn(row, "border-primary/60 bg-primary/15")}>
                      {body}
                    </div>
                  ) : (
                    <button type="button" title={title} className={cn(row, "hover:bg-muted border-transparent")} onClick={() => onOpen(ws)}>
                      {body}
                    </button>
                  )}
                </li>
              );
            })}
          </ul>
        )}
        {snap !== null && error !== null ? <p role="alert" className="text-destructive mt-1 px-1.5 text-[11px] break-words">{error}</p> : null}
        {failed === 0 ? null : <p className="text-muted-foreground mt-1 px-1.5 text-[11px]">{t("{n} 个工作空间的主机读不到终端", { n: failed })}</p>}
      </div>
    </div>
  );
}
