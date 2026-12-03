// 项目工作空间的任务编排读数（docs/firmware/devtask.md#界面）：工作空间页（pages/workspace.tsx 的 ProjectWorkbench）挂一次，
// 交给终端面板（主对话 / 编排两个固定标签、执行对话标签的锁定）与左栏「任务」页签共用。
//
// 概览（就绪情况、设置、配置、可选工具）进页取一次（GET /devtask，设备顺手按配置建好主 / 编排对话），之后只在
// 设置弹框改动后 reload()。任务清单、需求池与两个收件箱的待处理数走同一个陪等：先以 revision = -1 取一次全量
// （设备的 revision 从 0 起只增，-1 必然不同、立即回），再按回来的 revision 连续 wait（设备最多挂 25 秒）；出错退避
// 几秒重试，卸载即中止。这是登记过的零轮询例外，只在工作空间页挂载期间生效。

import { useCallback, useEffect, useMemo, useRef, useState } from "react";

import * as api from "@/lib/api";
import { t } from "@/lib/i18n";

export interface DevTaskHub {
  /** 概览；首次取到之前为 null。 */
  overview: api.DevTaskOverview | null;
  overviewError: string | null;
  /** 陪等最近一次读到的空间 revision（任务、需求池、收件箱合一）；首次回来之前为 -1。任务详情据它重取。 */
  revision: number;
  /** 任务清单；陪等首次回来之前为 null。 */
  tasks: api.DevTask[] | null;
  backlog: api.DevTaskBacklog[] | null;
  /** 主 / 编排对话收件箱里待处理的条数。 */
  inbox: { main: number; orchestrator: number };
  /** 主 / 编排对话最近读到的运行态（没激活的固定标签靠它显示状态点）；对话还没建时缺省。 */
  roleChats: { main?: api.DevTaskRoleChatState; orchestrator?: api.DevTaskRoleChatState };
  /** 陪等的最近一次错误（重试中）；null 表示正常。 */
  error: string | null;
  /** 任务编排在这台设备上不可用（503）：固定标签与任务页签只给原因。 */
  unavailable: boolean;
  /** 重取概览（设置、配置改动后）。 */
  reload: () => Promise<void>;
  /** 把动作回来的任务读数先并进清单（陪等随后也会带来）。 */
  applyTask: (task: api.DevTask) => void;
  /** 按 id 取任务。 */
  taskById: (id: string) => api.DevTask | undefined;
}

function sleep(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    const id = window.setTimeout(resolve, ms);
    signal.addEventListener("abort", () => {
      window.clearTimeout(id);
      resolve();
    }, { once: true });
  });
}

/** 任务读数里给列表用的那部分（详情的多余字段不进清单）。 */
function summaryOf(task: api.DevTask): api.DevTask {
  const { id, seq, kind, title, status, decision, priority, depends_on, backlog_ids, profile_id, profile_name, executor_chat_id, reviewer_chat_id, base_branch, branch, worktree, base_commit, head_commit, merge_commit, rounds, approved, reason, created_by, created_at, updated_at, started_at, finished_at, checks_passed, verdict } = task;
  return { id, seq, kind, title, status, decision, priority, depends_on, backlog_ids, profile_id, profile_name, executor_chat_id, reviewer_chat_id, base_branch, branch, worktree, base_commit, head_commit, merge_commit, rounds, approved, reason, created_by, created_at, updated_at, started_at, finished_at, checks_passed, verdict };
}

export function useDevTask(wsId: string): DevTaskHub {
  const [overview, setOverview] = useState<api.DevTaskOverview | null>(null);
  const [overviewError, setOverviewError] = useState<string | null>(null);
  const [revisionSeen, setRevisionSeen] = useState(-1);
  const [tasks, setTasks] = useState<api.DevTask[] | null>(null);
  const [backlog, setBacklog] = useState<api.DevTaskBacklog[] | null>(null);
  const [inbox, setInbox] = useState({ main: 0, orchestrator: 0 });
  const [roleChats, setRoleChats] = useState<DevTaskHub["roleChats"]>({});
  const [error, setError] = useState<string | null>(null);
  const [unavailable, setUnavailable] = useState(false);
  const overviewSeq = useRef(0);

  // 概览：只认最后一次发起的。
  const reload = useCallback((): Promise<void> => {
    const mine = ++overviewSeq.current;
    return api.devTaskOverview(wsId).then(
      (o) => {
        if (mine !== overviewSeq.current) return;
        setOverview(o);
        setOverviewError(null);
      },
      (err: unknown) => {
        if (mine !== overviewSeq.current) return;
        if (err instanceof api.ApiError && err.status === 401 && err.code === "unauthorized") return;
        if (err instanceof api.ApiError && err.status === 503) setUnavailable(true);
        setOverviewError(api.errorMessage(err));
      },
    );
  }, [wsId]);

  useEffect(() => {
    void reload();
    return () => {
      overviewSeq.current += 1;
    };
  }, [reload]);

  // 陪等：先取一次全量，再按 revision 连续 wait；卸载即中止。
  useEffect(() => {
    const ctrl = new AbortController();
    let alive = true;
    const run = async (): Promise<void> => {
      let revision = -1;
      let failures = 0;
      while (alive) {
        try {
          const started = Date.now();
          const p = await api.devTaskWait(wsId, revision, ctrl.signal);
          if (!alive) return;
          const changed = p.revision !== revision;
          revision = p.revision;
          if (changed) {
            setRevisionSeen(p.revision);
            setTasks(p.tasks);
            setBacklog(p.backlog);
            setInbox({ main: p.inbox.main ?? 0, orchestrator: p.inbox.orchestrator ?? 0 });
            setRoleChats(p.chats ?? {});
          }
          failures = 0;
          setError(null);
          // 防御：服务端没变化却立刻返回时别空转。
          if (!changed && Date.now() - started < 1000) await sleep(1000, ctrl.signal);
        } catch (err) {
          if (!alive || (err instanceof DOMException && err.name === "AbortError")) return;
          if (err instanceof api.ApiError && err.status === 401 && err.code === "unauthorized") return;
          if (err instanceof api.ApiError && (err.status === 503 || err.status === 404)) {
            // 本进程没接任务编排，或工作空间已不在：不再重试。
            if (err.status === 503) setUnavailable(true);
            setError(api.errorMessage(err));
            setTasks((cur) => cur ?? []);
            setBacklog((cur) => cur ?? []);
            return;
          }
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
  }, [wsId]);

  const applyTask = useCallback((task: api.DevTask) => {
    const summary = summaryOf(task);
    setTasks((cur) => {
      if (cur === null) return cur;
      const has = cur.some((x) => x.id === summary.id);
      // 陪等可能已经带来了更新的读数：旧的不盖新的。
      return has ? cur.map((x) => (x.id === summary.id && Date.parse(x.updated_at) <= Date.parse(summary.updated_at) ? summary : x)) : [...cur, summary];
    });
  }, []);

  const byId = useMemo(() => new Map((tasks ?? []).map((x) => [x.id, x] as const)), [tasks]);
  const taskById = useCallback((id: string) => byId.get(id), [byId]);

  return { overview, overviewError, revision: revisionSeen, tasks, backlog, inbox, roleChats, error, unavailable, reload, applyTask, taskById };
}

/** 陪等出错时给任务页签的一句话。 */
export function devTaskErrorText(hub: DevTaskHub): string | null {
  if (hub.unavailable) return hub.overviewError ?? hub.error ?? t("本进程未接入任务编排");
  return hub.error;
}
