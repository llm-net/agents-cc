// 项目工作空间左栏的「任务」页签（docs/firmware/devtask.md#界面）：任务编排的任务清单与需求池，读数全部来自
// use-devtask.ts 的陪等（任务、需求池、收件箱合一的 revision），本面板不自己取数。
//
// 任务清单：进行中的在前（按 #seq 倒序），已完成 / 已取消的收在可展开的一节里。每行 #seq、标题、状态徽标
// （待决定时带上在等哪种决定）、种类、执行配置名、返修轮次、分支、提交哈希（合入后是合入提交，之前是任务
// 分支的尖）、本轮检查与审查结论。点一行开任务详情弹框（task-detail-dialog.tsx）。需求池是同一页签里的一节：
// 种类、状态、标题，点开看正文与来源；已关闭的收起。
//
// 「任务编排设置」的入口在页面标题栏右端（pages/workspace.tsx）；缺主对话、编排对话或启用的执行配置时列表上方给
// 引导卡片，卡片里的按钮也打开它。

import { ChevronDownIcon, ChevronRightIcon, GitBranchIcon, GitCommitHorizontalIcon, Settings2Icon, TriangleAlertIcon } from "lucide-react";
import { useState } from "react";

import { Button } from "@/components/ui/button";
import * as api from "@/lib/api";
import { cn } from "@/lib/cn";
import { fmtTime, fmtTimeShort } from "@/lib/format";
import { t } from "@/lib/i18n";

import { backlogKindLabel, backlogStatusLabel, shortCommit, taskKindLabel, taskStatusText, taskStatusTone, verdictLabel } from "./devtask-labels";
import { TaskDetailDialog } from "./task-detail-dialog";
import { type DevTaskHub, devTaskErrorText } from "./use-devtask";

/** 要使用者本人处理的状态：待确认推送、已阻塞、已接管。 */
export function taskNeedsUser(task: api.DevTask): boolean {
  return task.status === "approving" || task.status === "blocked" || task.status === "paused";
}

function StatusBadge({ task }: { task: api.DevTask }): React.ReactElement {
  return <span className={cn("shrink-0 rounded border px-1.5 text-[11px] leading-5 whitespace-nowrap", taskStatusTone(task.status))}>{taskStatusText(task)}</span>;
}

function TaskRow({ task, onOpen }: { task: api.DevTask; onOpen: () => void }): React.ReactElement {
  const commit = task.merge_commit !== "" ? task.merge_commit : task.head_commit;
  return (
    <li>
      <button type="button" className="hover:bg-muted/50 flex w-full min-w-0 flex-col gap-1 px-3 py-2 text-left" onClick={onOpen}>
        <span className="flex w-full min-w-0 items-center gap-2">
          <span className="text-muted-foreground shrink-0 font-mono text-xs">#{task.seq}</span>
          <span className="min-w-0 flex-1 truncate text-sm" title={task.title}>{task.title}</span>
          <StatusBadge task={task} />
        </span>
        <span className="text-muted-foreground flex min-w-0 flex-wrap items-center gap-x-2 gap-y-0.5 text-[11px]">
          <span>{taskKindLabel(task.kind)}</span>
          {task.profile_name === "" ? null : <span className="max-w-40 truncate" title={task.profile_name}>{task.profile_name}</span>}
          {task.rounds > 0 ? <span>{t("返修 {n} 轮", { n: task.rounds })}</span> : null}
          {task.branch === "" ? null : (
            <span className="flex min-w-0 items-center gap-0.5" title={task.branch}>
              <GitBranchIcon className="size-3 shrink-0" />
              <code className="max-w-40 truncate font-mono">{task.branch}</code>
            </span>
          )}
          {commit === "" ? null : (
            <span className="flex items-center gap-0.5" title={task.merge_commit !== "" ? t("合入提交 {hash}", { hash: commit }) : t("任务分支 {hash}", { hash: commit })}>
              <GitCommitHorizontalIcon className="size-3 shrink-0" />
              <code className="font-mono">{shortCommit(commit)}</code>
            </span>
          )}
          {task.checks_passed === null ? null : (
            <span className={task.checks_passed ? "text-signal-ok" : "text-signal-danger"}>{task.checks_passed ? t("检查通过") : t("检查未过")}</span>
          )}
          {task.verdict === "" ? null : <span className={task.verdict === "reject" ? "text-signal-danger" : task.verdict === "approve" ? "text-signal-ok" : ""}>{verdictLabel(task.verdict)}</span>}
        </span>
        {task.reason !== "" && (task.status === "blocked" || task.status === "deciding") ? (
          <span className="text-signal-alert line-clamp-2 text-[11px] break-words">{task.reason}</span>
        ) : null}
      </button>
    </li>
  );
}

function BacklogRow({ item }: { item: api.DevTaskBacklog }): React.ReactElement {
  const [open, setOpen] = useState(false);
  const closed = item.status === "closed";
  return (
    <li className={cn(closed && "opacity-60")}>
      <button type="button" className="hover:bg-muted/50 flex w-full min-w-0 items-center gap-2 px-3 py-1.5 text-left" aria-expanded={open} onClick={() => setOpen((v) => !v)}>
        {open ? <ChevronDownIcon className="text-muted-foreground size-3 shrink-0" /> : <ChevronRightIcon className="text-muted-foreground size-3 shrink-0" />}
        <span className="bg-muted text-muted-foreground shrink-0 rounded px-1 text-[10px] leading-4">{backlogKindLabel(item.kind)}</span>
        <span className="min-w-0 flex-1 truncate text-xs" title={item.title}>{item.title}</span>
        <span className={cn("shrink-0 rounded px-1 text-[10px] leading-4", item.status === "ready" ? "bg-primary/10 text-primary" : "bg-muted text-muted-foreground")}>{backlogStatusLabel(item.status)}</span>
      </button>
      {open ? (
        <div className="text-muted-foreground flex flex-col gap-1 px-3 pb-2 pl-8 text-xs">
          {item.body === "" ? <p>{t("（没有正文）")}</p> : <p className="text-foreground break-words whitespace-pre-wrap">{item.body}</p>}
          {item.source === "" ? null : <p className="break-words whitespace-pre-wrap">{t("来源：{source}", { source: item.source })}</p>}
          <p title={fmtTime(item.created_at)}>{t("#{id} · 更新于 {at}", { id: item.id, at: fmtTimeShort(item.updated_at) })}</p>
        </div>
      ) : null}
    </li>
  );
}

function bySeqDesc(a: api.DevTask, b: api.DevTask): number {
  return b.seq - a.seq;
}

export function TaskPanel({ wsId, hub, onOpenSettings, onOpenChat }: {
  wsId: string;
  hub: DevTaskHub;
  onOpenSettings: () => void;
  /** 在终端面板里打开（切到）一个对话。 */
  onOpenChat: (chat: api.DevChat) => void;
}): React.ReactElement {
  const [detailId, setDetailId] = useState<string | null>(null);
  const [showClosed, setShowClosed] = useState(false);
  const [showClosedBacklog, setShowClosedBacklog] = useState(false);
  const tasks = hub.tasks ?? [];
  const open = tasks.filter((x) => !api.devTaskTerminal(x.status)).sort(bySeqDesc);
  const closed = tasks.filter((x) => api.devTaskTerminal(x.status)).sort(bySeqDesc);
  const backlog = hub.backlog ?? [];
  const backlogOpen = backlog.filter((b) => b.status !== "closed");
  const backlogClosed = backlog.filter((b) => b.status === "closed");
  const missing = hub.overview?.readiness.missing ?? [];
  const error = devTaskErrorText(hub);

  return (
    <div className="flex h-full min-h-0 flex-col text-sm">
      <div className="flex min-h-9 items-center gap-2 border-b px-3 py-1.5 text-xs">
        <span className="font-medium">{t("任务")}</span>
        {hub.tasks === null ? null : <span className="text-muted-foreground">{t("进行中 {n} · 已结束 {m}", { n: open.length, m: closed.length })}</span>}
        {error !== null && !hub.unavailable ? (
          <span className="text-signal-danger min-w-0 truncate" title={error}>{t("读数中断，正在重试")}</span>
        ) : null}
      </div>
      <div className="min-h-0 flex-1 overflow-auto">
        {hub.unavailable ? <p className="text-signal-danger p-3 text-xs">{error}</p> : null}
        {!hub.unavailable && hub.overview !== null && missing.length > 0 ? (
          <div className="border-signal-alert/40 bg-signal-alert/5 m-2 flex flex-col gap-1.5 rounded-md border p-3 text-xs">
            <p className="text-foreground flex items-center gap-1.5 font-medium">
              <TriangleAlertIcon className="text-signal-alert size-3.5 shrink-0" />
              {t("任务编排还没配好")}
            </p>
            <p className="text-muted-foreground">{t("还缺：{items}", { items: missing.join(" · ") })}</p>
            <p className="text-muted-foreground">{t("主对话收需求、写任务书，编排对话派任务、作决定，执行配置决定用哪个工具与模型干活。配好后在终端面板的「主对话」标签里提需求。")}</p>
            <Button size="xs" variant="secondary" className="self-start" onClick={onOpenSettings}>
              <Settings2Icon />
              {t("任务编排设置")}
            </Button>
          </div>
        ) : null}

        {hub.tasks === null ? (
          hub.unavailable ? null : <p className="text-muted-foreground p-3 text-xs">{error ?? t("正在读取任务…")}</p>
        ) : (
          <>
            {open.length === 0 ? (
              <p className="text-muted-foreground px-3 py-3 text-xs">{t("没有进行中的任务。在「主对话」里提需求，主对话写好任务书后任务出现在这里。")}</p>
            ) : (
              <ul className="divide-y border-b">
                {open.map((task) => (
                  <TaskRow key={task.id} task={task} onOpen={() => setDetailId(task.id)} />
                ))}
              </ul>
            )}
            {closed.length === 0 ? null : (
              <div className="border-b">
                <button type="button" className="text-muted-foreground hover:text-foreground flex w-full items-center gap-1 px-3 py-1.5 text-left text-xs" aria-expanded={showClosed} onClick={() => setShowClosed((v) => !v)}>
                  {showClosed ? <ChevronDownIcon className="size-3" /> : <ChevronRightIcon className="size-3" />}
                  {t("已结束 {n}", { n: closed.length })}
                </button>
                {showClosed ? (
                  <ul className="divide-y border-t opacity-80">
                    {closed.map((task) => (
                      <TaskRow key={task.id} task={task} onOpen={() => setDetailId(task.id)} />
                    ))}
                  </ul>
                ) : null}
              </div>
            )}
          </>
        )}

        {hub.backlog === null ? null : (
          <section className="pt-2">
            <h3 className="flex items-center gap-2 px-3 py-1 text-xs font-medium">
              {t("需求池")}
              <span className="text-muted-foreground font-normal tabular-nums">{backlogOpen.length}</span>
            </h3>
            {backlog.length === 0 ? (
              <p className="text-muted-foreground px-3 pb-3 text-xs">{t("需求池是空的：主对话把你提的需求归类记在这里。")}</p>
            ) : (
              <>
                {backlogOpen.length === 0 ? null : (
                  <ul className="divide-y border-y">
                    {backlogOpen.map((item) => (
                      <BacklogRow key={item.id} item={item} />
                    ))}
                  </ul>
                )}
                {backlogClosed.length === 0 ? null : (
                  <div>
                    <button type="button" className="text-muted-foreground hover:text-foreground flex w-full items-center gap-1 px-3 py-1.5 text-left text-xs" aria-expanded={showClosedBacklog} onClick={() => setShowClosedBacklog((v) => !v)}>
                      {showClosedBacklog ? <ChevronDownIcon className="size-3" /> : <ChevronRightIcon className="size-3" />}
                      {t("已关闭 {n}", { n: backlogClosed.length })}
                    </button>
                    {showClosedBacklog ? (
                      <ul className="divide-y border-y">
                        {backlogClosed.map((item) => (
                          <BacklogRow key={item.id} item={item} />
                        ))}
                      </ul>
                    ) : null}
                  </div>
                )}
              </>
            )}
          </section>
        )}
      </div>
      <TaskDetailDialog
        wsId={wsId}
        taskId={detailId}
        summary={detailId === null ? undefined : hub.taskById(detailId)}
        revision={hub.revision}
        profiles={hub.overview?.profiles ?? []}
        onClose={() => setDetailId(null)}
        onOpenChat={onOpenChat}
        onTask={hub.applyTask}
      />
    </div>
  );
}
