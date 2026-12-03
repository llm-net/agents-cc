// 任务详情弹框（任务面板点一行打开）：任务书（Markdown）、范围与禁区、编排补充说明与返修反馈、执行者报告、
// 确定性检查（改动文件、越界 / 禁区文件、检查命令的退出码与输出尾段）、审查结论与发现、分支 / worktree / 提交、
// 事件时间线与这个任务的执行 / 审查对话。
//
// 动作（设备按状态机校验，非法时 409 带原因，toast 出来）：打开执行对话（切到终端面板里它的标签）、取消（要
// 确认：worktree 与未提交的改动随之丢弃）、批准推送（待确认推送时，要确认）、重派（执行失败 / 推送失败待决定，
// 或已阻塞；可换一份执行配置，推送失败时只是重试推送）、接管（执行中 / 返修中，接管后切到执行对话可直接输入）/
// 交还（已接管）。动作回来的任务读数直接替换弹框内容并并进任务清单。
//
// 弹框打开期间，任务面板的陪等每读到一次新 revision 就重取一次详情（任务、需求池、收件箱合一的 revision；
// 任务事件不一定改任务行，按 revision 重取才不漏）。弹框整体随遮罩滚动，内部不设竖向滚动区；检查输出这类
// 长行只允许横向滚动（firmware/AGENTS.md「管理台所有对话框」）。各段都是 DialogContent 网格的子项，一律 min-w-0。

import { ArrowRightLeftIcon, BanIcon, CheckCheckIcon, HandIcon, MessageSquareIcon, RotateCcwIcon, SearchCheckIcon, HammerIcon, Undo2Icon } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Markdown } from "@/features/agentchat/markdown";
import * as api from "@/lib/api";
import { cn } from "@/lib/cn";
import { useConfirm } from "@/lib/confirm";
import { fmtTime, fmtTimeShort } from "@/lib/format";
import { t } from "@/lib/i18n";

import { chatTitle } from "./chat-history-dialog";
import { actorLabel, chatRoleLabel, decisionLabel, shortCommit, taskEventLabel, taskKindLabel, taskStatusText, taskStatusTone, verdictLabel } from "./devtask-labels";

/** 重派时「沿用当前配置」的选项值。 */
const KEEP_PROFILE = "__keep__";

function Section({ title, extra, children }: { title: string; extra?: React.ReactNode; children: React.ReactNode }): React.ReactElement {
  return (
    <section className="grid min-w-0 gap-1.5">
      <h3 className="flex min-w-0 flex-wrap items-center gap-2 text-sm font-medium">
        {title}
        {extra}
      </h3>
      {children}
    </section>
  );
}

function Chip({ className, children, title }: { className?: string; children: React.ReactNode; title?: string }): React.ReactElement {
  return <span className={cn("inline-flex shrink-0 items-center rounded px-1.5 text-[11px] leading-5", className ?? "bg-muted text-muted-foreground")} title={title}>{children}</span>;
}

function PathList({ items, tone }: { items: string[]; tone?: string }): React.ReactElement {
  return (
    <ul className="flex min-w-0 flex-wrap gap-1">
      {items.map((p) => (
        <li key={p}>
          <code className={cn("rounded px-1 font-mono text-[11px] break-all", tone ?? "bg-muted")}>{p}</code>
        </li>
      ))}
    </ul>
  );
}

function fmtMs(ms: number): string {
  if (ms < 1000) return t("{n} 毫秒", { n: Math.round(ms) });
  if (ms < 60_000) return t("{n} 秒", { n: (ms / 1000).toFixed(1) });
  const s = Math.round(ms / 1000);
  return t("{m} 分 {s} 秒", { m: Math.floor(s / 60), s: s % 60 });
}

function ReportView({ report }: { report: api.DevTaskReport }): React.ReactElement {
  return (
    <div className="grid min-w-0 gap-2 rounded-md border p-3">
      <p className="text-muted-foreground flex flex-wrap items-center gap-2 text-xs">
        <span>{t("第 {n} 轮", { n: report.round })}</span>
        <span title={fmtTime(report.at)}>{fmtTimeShort(report.at)}</span>
        {report.inferred ? <Chip className="bg-signal-alert/10 text-signal-alert">{t("执行者没交报告，取末条回复代替")}</Chip> : null}
      </p>
      <Markdown text={report.summary} />
      {report.verification === undefined || report.verification === "" ? null : (
        <div className="grid min-w-0 gap-1">
          <p className="text-muted-foreground text-xs font-medium">{t("验证")}</p>
          <Markdown text={report.verification} />
        </div>
      )}
      {report.assumptions === undefined || report.assumptions === "" ? null : (
        <div className="grid min-w-0 gap-1">
          <p className="text-muted-foreground text-xs font-medium">{t("所做假设")}</p>
          <Markdown text={report.assumptions} />
        </div>
      )}
      {report.commit_message === undefined || report.commit_message === "" ? null : (
        <div className="grid min-w-0 gap-1">
          <p className="text-muted-foreground text-xs font-medium">{t("建议的提交说明")}</p>
          <pre className="bg-muted/60 overflow-x-auto rounded-md p-2 font-mono text-xs whitespace-pre">{report.commit_message}</pre>
        </div>
      )}
    </div>
  );
}

function ChecksView({ checks }: { checks: api.DevTaskChecks }): React.ReactElement {
  const files = checks.files ?? [];
  const cmd = checks.command;
  return (
    <div className="grid min-w-0 gap-2 rounded-md border p-3 text-xs">
      <p className="flex flex-wrap items-center gap-2">
        <Chip className={checks.passed ? "bg-signal-ok/15 text-signal-ok" : "bg-signal-danger/10 text-signal-danger"}>{checks.passed ? t("通过") : t("未通过")}</Chip>
        <span className="text-muted-foreground">{t("第 {n} 轮", { n: checks.round })}</span>
        {checks.skipped ? <Chip>{t("调研任务，没有改动可查")}</Chip> : null}
        {checks.empty ? <Chip className="bg-signal-danger/10 text-signal-danger">{t("没有改动")}</Chip> : null}
        {checks.rebased ? <Chip>{t("合入前 rebase 后重跑")}</Chip> : null}
        {checks.skipped ? null : (
          <span className="text-muted-foreground">
            {t("{n} 个文件", { n: files.length })} · <span className="text-signal-ok">+{checks.added}</span> <span className="text-signal-danger">−{checks.deleted}</span>
          </span>
        )}
      </p>
      {checks.error === undefined || checks.error === "" ? null : <p className="text-signal-danger break-words whitespace-pre-wrap">{checks.error}</p>}
      {checks.out_of_scope === undefined || checks.out_of_scope.length === 0 ? null : (
        <div className="grid min-w-0 gap-1">
          <p className="text-signal-danger font-medium">{t("超出任务范围的文件")}</p>
          <PathList items={checks.out_of_scope} tone="bg-signal-danger/10 text-signal-danger" />
        </div>
      )}
      {checks.forbidden === undefined || checks.forbidden.length === 0 ? null : (
        <div className="grid min-w-0 gap-1">
          <p className="text-signal-danger font-medium">{t("碰了禁区的文件")}</p>
          <PathList items={checks.forbidden} tone="bg-signal-danger/10 text-signal-danger" />
        </div>
      )}
      {files.length === 0 ? null : (
        <div className="grid min-w-0 gap-1">
          <p className="text-muted-foreground font-medium">{t("改动的文件")}</p>
          <PathList items={files} />
        </div>
      )}
      {cmd === undefined ? null : (
        <div className="grid min-w-0 gap-1">
          <p className="text-muted-foreground flex flex-wrap items-center gap-2 font-medium">
            {t("检查命令")}
            {!cmd.ran ? (
              <Chip>{t("没跑")}</Chip>
            ) : (
              <>
                <Chip className={cmd.exit_code === 0 && cmd.timed_out !== true ? "bg-muted text-muted-foreground" : "bg-signal-danger/10 text-signal-danger"}>{t("退出码 {code}", { code: cmd.exit_code })}</Chip>
                {cmd.timed_out ? <Chip className="bg-signal-danger/10 text-signal-danger">{t("超时")}</Chip> : null}
                <span className="font-normal">{fmtMs(cmd.duration_ms)}</span>
              </>
            )}
          </p>
          {cmd.error === undefined || cmd.error === "" ? null : <p className="text-signal-danger break-words whitespace-pre-wrap">{cmd.error}</p>}
          {cmd.output === undefined || cmd.output === "" ? null : (
            <>
              <p className="text-muted-foreground text-[11px]">{t("输出尾段")}</p>
              <pre className="bg-muted/60 overflow-x-auto rounded-md p-2 font-mono text-[11px] leading-4 whitespace-pre">{cmd.output}</pre>
            </>
          )}
        </div>
      )}
    </div>
  );
}

function severityTone(sev: string | undefined): string {
  if (sev === "blocker") return "bg-signal-danger/10 text-signal-danger";
  if (sev === "major") return "bg-signal-alert/10 text-signal-alert";
  return "bg-muted text-muted-foreground";
}

function severityLabel(sev: string | undefined): string {
  if (sev === "blocker") return t("阻断");
  if (sev === "major") return t("严重");
  if (sev === "minor") return t("轻微");
  return t("发现");
}

function ReviewView({ review }: { review: api.DevTaskReview }): React.ReactElement {
  const tone = review.verdict === "approve" ? "bg-signal-ok/15 text-signal-ok" : review.verdict === "reject" ? "bg-signal-danger/10 text-signal-danger" : "bg-muted text-muted-foreground";
  return (
    <div className="grid min-w-0 gap-2 rounded-md border p-3">
      <p className="flex flex-wrap items-center gap-2 text-xs">
        <Chip className={tone}>{verdictLabel(review.verdict)}</Chip>
        <span className="text-muted-foreground">{t("第 {n} 轮", { n: review.round })}</span>
        <span className="text-muted-foreground" title={fmtTime(review.at)}>{fmtTimeShort(review.at)}</span>
        {review.inferred ? <Chip className="bg-signal-alert/10 text-signal-alert">{t("审查者没给结论")}</Chip> : null}
      </p>
      {review.summary === "" ? null : <Markdown text={review.summary} />}
      {review.findings === undefined || review.findings.length === 0 ? null : (
        <ul className="grid min-w-0 gap-1.5 text-xs">
          {review.findings.map((f, i) => (
            <li key={i} className="flex min-w-0 flex-col gap-0.5 rounded-md border px-2 py-1.5">
              <span className="flex min-w-0 flex-wrap items-center gap-1.5">
                <Chip className={severityTone(f.severity)}>{severityLabel(f.severity)}</Chip>
                {f.file === undefined || f.file === "" ? null : (
                  <code className="font-mono text-[11px] break-all">{f.line === undefined || f.line === 0 ? f.file : `${f.file}:${f.line}`}</code>
                )}
              </span>
              <span className="break-words whitespace-pre-wrap">{f.issue}</span>
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

function Field({ label, children }: { label: string; children: React.ReactNode }): React.ReactElement {
  return (
    <>
      <dt className="text-muted-foreground whitespace-nowrap">{label}</dt>
      <dd className="min-w-0 break-all">{children}</dd>
    </>
  );
}

function Hash({ value }: { value: string }): React.ReactElement {
  return <code className="font-mono" title={value}>{shortCommit(value)}</code>;
}

export function TaskDetailDialog({ wsId, taskId, summary, revision, profiles, onClose, onOpenChat, onTask }: {
  wsId: string;
  /** 要看的任务；null = 弹框关着。 */
  taskId: string | null;
  /** 任务清单里的这一项（详情到之前先显示它）。 */
  summary: api.DevTask | undefined;
  /** 任务面板陪等读到的 revision：变了就重取详情。 */
  revision: number;
  /** 全部编排配置（重派时选执行配置）。 */
  profiles: api.DevTaskProfile[];
  onClose: () => void;
  onOpenChat: (chat: api.DevChat) => void;
  /** 动作回来的任务读数（并进任务清单）。 */
  onTask: (task: api.DevTask) => void;
}): React.ReactElement {
  const [detail, setDetail] = useState<api.DevTaskDetail | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [acting, setActing] = useState<string | null>(null);
  const [retryProfile, setRetryProfile] = useState(KEEP_PROFILE);
  const confirm = useConfirm();
  const seqRef = useRef(0);

  // 打开另一个任务：清掉上一个的读数（关弹框时留着，免得收起动画里内容先变空）。
  const [seenId, setSeenId] = useState(taskId);
  if (seenId !== taskId) {
    setSeenId(taskId);
    if (taskId !== null) {
      setDetail(null);
      setError(null);
      setRetryProfile(KEEP_PROFILE);
    }
  }

  // 打开、换任务、或陪等读到新 revision：重取详情（只认最后一次发起的）。
  useEffect(() => {
    if (taskId === null) return;
    const mine = ++seqRef.current;
    const ctrl = new AbortController();
    api.devTaskGet(wsId, taskId, ctrl.signal).then(
      (r) => {
        if (mine !== seqRef.current) return;
        setDetail(r.task);
        setError(null);
      },
      (err: unknown) => {
        if (mine !== seqRef.current || (err instanceof DOMException && err.name === "AbortError")) return;
        setError(api.errorMessage(err));
      },
    );
    return () => ctrl.abort();
  }, [wsId, taskId, revision]);

  const task: api.DevTask | undefined = detail ?? summary;

  function act(name: string, run: () => Promise<{ task: api.DevTaskDetail }>, after?: (task: api.DevTaskDetail) => void): void {
    if (taskId === null) return;
    setActing(name);
    // 动作期间陪等回来的旧读数不要盖掉动作的结果。
    seqRef.current += 1;
    run().then(
      (r) => {
        setActing(null);
        setDetail(r.task);
        onTask(r.task);
        after?.(r.task);
      },
      (err: unknown) => {
        setActing(null);
        toast.error(api.errorMessage(err));
      },
    );
  }

  const executorChat = detail?.chats.find((c) => c.id === detail.executor_chat_id);

  function openChat(chat: api.DevChat): void {
    onClose();
    onOpenChat(chat);
  }

  function cancel(): void {
    if (task === undefined) return;
    void confirm({
      title: t("取消任务 #{seq}？", { seq: task.seq }),
      body: [
        <p key="a">{t("执行对话会关闭，任务的 worktree 与分支随之删除，未提交、未合入的改动全部丢弃，不可恢复。")}</p>,
        <p key="b">{t("已经合入推送的提交不受影响。")}</p>,
      ],
      confirmText: t("取消任务"),
      cancelText: t("先不取消"),
      danger: true,
    }).then((ok) => {
      if (ok) act("cancel", () => api.devTaskCancel(wsId, task.id));
    });
  }

  function approve(): void {
    if (task === undefined) return;
    void confirm({
      title: t("批准合入并推送 #{seq}？", { seq: task.seq }),
      body: <p>{t("编排内核会把任务分支 rebase 到最新的 {branch}（基线变了就重跑检查），再推送上去；冲突或推送失败会交回编排对话决定。", { branch: task.base_branch === "" ? t("基线分支") : task.base_branch })}</p>,
      confirmText: t("批准推送"),
    }).then((ok) => {
      if (ok) act("approve", () => api.devTaskApprove(wsId, task.id));
    });
  }

  function retry(): void {
    if (task === undefined) return;
    act("retry", () => api.devTaskRetry(wsId, task.id, retryProfile === KEEP_PROFILE ? "" : retryProfile));
  }

  function takeover(): void {
    if (task === undefined) return;
    void confirm({
      title: t("接管任务 #{seq} 的执行对话？", { seq: task.seq }),
      body: [
        <p key="a">{t("接管后编排内核不再驱动这段执行对话，你可以直接在它的标签里输入、换模型或中止。")}</p>,
        <p key="b">{t("做完点「交还」：内核向执行者索要报告，报告到了重新检查与审查。")}</p>,
      ],
      confirmText: t("接管"),
    }).then((ok) => {
      if (!ok) return;
      act("takeover", () => api.devTaskTakeover(wsId, task.id), (r) => {
        const chat = r.chats.find((c) => c.id === r.executor_chat_id);
        if (chat !== undefined) openChat(chat);
      });
    });
  }

  function giveBack(): void {
    if (task === undefined) return;
    act("return", () => api.devTaskReturn(wsId, task.id));
  }

  const status = task?.status;
  const canRetry = task !== undefined && ((task.status === "deciding" && (task.decision === "task_failed" || task.decision === "push_failed")) || task.status === "blocked");
  // 推送失败的重试只是重推，不换执行配置。
  const retryPicksProfile = canRetry && !(task.status === "deciding" && task.decision === "push_failed");
  const executors = profiles.filter((p) => p.role === "executor" && p.enabled);
  const currentProfile = task === undefined ? undefined : profiles.find((p) => p.id === task.profile_id);
  const terminal = status !== undefined && api.devTaskTerminal(status);
  const busy = acting !== null;

  return (
    <Dialog open={taskId !== null} onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent closeOnOutsideClick className="sm:max-w-3xl">
        <DialogHeader className="min-w-0">
          <DialogTitle className="flex min-w-0 items-baseline gap-2 pr-6 leading-snug">
            {task === undefined ? t("任务") : (
              <>
                <span className="text-muted-foreground shrink-0 font-mono">#{task.seq}</span>
                <span className="min-w-0 break-words">{task.title}</span>
              </>
            )}
          </DialogTitle>
          <DialogDescription asChild>
            <div className="flex min-w-0 flex-wrap items-center gap-2 text-xs">
              {task === undefined ? (
                <span>{error ?? t("正在读取任务…")}</span>
              ) : (
                <>
                  <span className={cn("rounded border px-1.5 leading-5", taskStatusTone(task.status))}>{taskStatusText(task)}</span>
                  <span>{taskKindLabel(task.kind)}</span>
                  <span>{task.created_by === "user" ? t("你建的") : t("主对话建的")}</span>
                  {task.profile_name === "" ? null : <span>{t("执行配置：{name}", { name: task.profile_name })}</span>}
                  <span title={fmtTime(task.created_at)}>{t("建于 {at}", { at: fmtTimeShort(task.created_at) })}</span>
                  {task.finished_at === null ? null : <span title={fmtTime(task.finished_at)}>{t("结束于 {at}", { at: fmtTimeShort(task.finished_at) })}</span>}
                </>
              )}
            </div>
          </DialogDescription>
        </DialogHeader>

        {task !== undefined && task.reason !== "" ? (
          <p className={cn("min-w-0 rounded-md border px-3 py-2 text-xs break-words whitespace-pre-wrap", task.status === "cancelled" ? "text-muted-foreground" : "border-signal-alert/40 bg-signal-alert/5 text-signal-alert")}>
            {task.status === "deciding" && task.decision !== "" ? `${decisionLabel(task.decision)}：` : null}
            {task.reason}
          </p>
        ) : null}
        {error !== null && detail !== null ? <p className="text-signal-danger min-w-0 text-xs">{error}</p> : null}

        {task === undefined ? null : (
          <div className="flex min-w-0 flex-wrap items-center gap-2">
            {executorChat === undefined ? null : (
              <Button size="sm" variant="outline" onClick={() => openChat(executorChat)}>
                <MessageSquareIcon />
                {t("打开执行对话")}
              </Button>
            )}
            {status === "approving" ? (
              <Button size="sm" disabled={busy} onClick={approve}>
                <CheckCheckIcon />
                {t("批准推送")}
              </Button>
            ) : null}
            {status === "running" || status === "fixing" ? (
              <Button size="sm" variant="outline" disabled={busy} title={t("暂停编排内核对执行对话的驱动，由你直接输入")} onClick={takeover}>
                <HandIcon />
                {t("接管")}
              </Button>
            ) : null}
            {status === "paused" ? (
              <Button size="sm" disabled={busy} title={t("交还给编排内核：它会向执行者索要报告并重新验证")} onClick={giveBack}>
                <Undo2Icon />
                {t("交还")}
              </Button>
            ) : null}
            {canRetry ? (
              <span className="flex min-w-0 flex-wrap items-center gap-1.5">
                {retryPicksProfile ? (
                  <Select value={retryProfile} onValueChange={setRetryProfile} disabled={busy}>
                    <SelectTrigger size="sm" className="max-w-64 min-w-0" aria-label={t("重派用的执行配置")}>
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value={KEEP_PROFILE}>
                        {currentProfile === undefined ? t("沿用当前执行配置") : t("沿用「{name}」", { name: currentProfile.name })}
                      </SelectItem>
                      {executors
                        .filter((p) => p.id !== task.profile_id)
                        .map((p) => (
                          <SelectItem key={p.id} value={p.id}>
                            {t("改用「{name}」", { name: p.name })}
                          </SelectItem>
                        ))}
                    </SelectContent>
                  </Select>
                ) : null}
                <Button size="sm" variant="outline" disabled={busy} title={retryPicksProfile ? t("重新派给执行对话（可换一份执行配置）") : t("重试推送")} onClick={retry}>
                  {retryPicksProfile && retryProfile !== KEEP_PROFILE ? <ArrowRightLeftIcon /> : <RotateCcwIcon />}
                  {retryPicksProfile ? t("重派") : t("重试推送")}
                </Button>
              </span>
            ) : null}
            {terminal ? null : (
              <Button size="sm" variant="ghost" className="text-destructive ml-auto" disabled={busy} onClick={cancel}>
                <BanIcon />
                {t("取消任务")}
              </Button>
            )}
          </div>
        )}

        {detail === null ? null : (
          <>
            <Section title={t("分支与提交")}>
              <dl className="grid min-w-0 grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-1 text-xs">
                {detail.branch === "" ? null : (
                  <Field label={t("任务分支")}>
                    <code className="font-mono">{detail.branch}</code>
                    {detail.base_branch === "" ? null : <span className="text-muted-foreground"> → <code className="font-mono">{detail.base_branch}</code></span>}
                  </Field>
                )}
                {detail.worktree === "" ? null : (
                  <Field label="worktree">
                    <code className="font-mono">{detail.worktree}</code>
                  </Field>
                )}
                {detail.base_commit === "" ? null : (
                  <Field label={t("基线")}>
                    <Hash value={detail.base_commit} />
                  </Field>
                )}
                {detail.head_commit === "" ? null : (
                  <Field label={t("任务提交")}>
                    <Hash value={detail.head_commit} />
                  </Field>
                )}
                {detail.merge_commit === "" ? null : (
                  <Field label={t("合入提交")}>
                    <Hash value={detail.merge_commit} />
                  </Field>
                )}
                <Field label={t("返修轮次")}>{detail.rounds}</Field>
                <Field label={t("优先级")}>{detail.priority}</Field>
                {detail.depends_on.length === 0 ? null : <Field label={t("依赖")}>{detail.depends_on.map((n) => `#${n}`).join(" ")}</Field>}
                {detail.backlog_ids.length === 0 ? null : <Field label={t("需求")}>{detail.backlog_ids.map((n) => `#${n}`).join(" ")}</Field>}
              </dl>
              {detail.branch === "" && detail.kind === "research" ? <p className="text-muted-foreground text-xs">{t("调研任务不建分支，在工作空间目录里只读进行，报告即成果。")}</p> : null}
            </Section>

            <Section title={t("任务书")}>
              <div className="min-w-0 rounded-md border p-3">
                {detail.spec === "" ? <p className="text-muted-foreground text-xs">{t("（没有任务书）")}</p> : <Markdown text={detail.spec} />}
              </div>
              {detail.scope.length === 0 ? null : (
                <div className="grid min-w-0 gap-1 text-xs">
                  <p className="text-muted-foreground">{t("范围")}</p>
                  <PathList items={detail.scope} />
                </div>
              )}
              {detail.forbidden.length === 0 ? null : (
                <div className="grid min-w-0 gap-1 text-xs">
                  <p className="text-muted-foreground">{t("禁区")}</p>
                  <PathList items={detail.forbidden} />
                </div>
              )}
            </Section>

            {detail.extra === "" ? null : (
              <Section title={t("编排对话的补充说明")}>
                <div className="min-w-0 rounded-md border p-3">
                  <Markdown text={detail.extra} />
                </div>
              </Section>
            )}
            {detail.feedback === "" ? null : (
              <Section title={t("返修反馈")}>
                <div className="min-w-0 rounded-md border p-3">
                  <Markdown text={detail.feedback} />
                </div>
              </Section>
            )}

            <Section title={t("执行者报告")}>
              {detail.report === null ? <p className="text-muted-foreground text-xs">{t("还没有报告。")}</p> : <ReportView report={detail.report} />}
            </Section>

            <Section title={t("检查")}>
              {detail.checks === null ? <p className="text-muted-foreground text-xs">{t("还没有检查。")}</p> : <ChecksView checks={detail.checks} />}
            </Section>

            <Section title={t("审查")}>
              {detail.review === null ? <p className="text-muted-foreground text-xs">{t("还没有审查。")}</p> : <ReviewView review={detail.review} />}
            </Section>

            {detail.commit_message === "" ? null : (
              <Section title={t("提交说明")}>
                <pre className="bg-muted/60 overflow-x-auto rounded-md p-2 font-mono text-xs whitespace-pre">{detail.commit_message}</pre>
              </Section>
            )}

            {detail.chats.length === 0 ? null : (
              <Section title={t("相关对话")}>
                <ul className="min-w-0 divide-y rounded-md border">
                  {detail.chats.map((c) => {
                    const Icon = c.role === "reviewer" ? SearchCheckIcon : HammerIcon;
                    return (
                      <li key={c.id} className="flex min-w-0 items-center gap-2 py-1 pr-1 pl-3 text-xs">
                        <Icon className="text-muted-foreground size-3.5 shrink-0" />
                        <Chip>{chatRoleLabel(c.role)}</Chip>
                        <span className="bg-muted shrink-0 rounded px-1 font-mono text-[10px] leading-4">{c.tool}</span>
                        <span className="min-w-0 flex-1 truncate">{chatTitle(c)}</span>
                        {c.archived_at === null ? null : <span className="text-muted-foreground shrink-0">{t("已归档")}</span>}
                        <Button size="xs" variant="ghost" onClick={() => openChat(c)}>
                          {t("打开")}
                        </Button>
                      </li>
                    );
                  })}
                </ul>
              </Section>
            )}

            <Section title={t("事件")} extra={<span className="text-muted-foreground text-xs font-normal tabular-nums">{detail.events.length}</span>}>
              {detail.events.length === 0 ? (
                <p className="text-muted-foreground text-xs">{t("还没有事件。")}</p>
              ) : (
                <ol className="grid min-w-0 gap-1.5 border-l pl-3 text-xs">
                  {detail.events.map((ev) => (
                    <li key={ev.id} className="grid min-w-0 gap-0.5">
                      <span className="flex min-w-0 flex-wrap items-center gap-x-1.5">
                        <span className="text-muted-foreground tabular-nums" title={fmtTime(ev.at)}>{fmtTimeShort(ev.at)}</span>
                        <span className="font-medium">{taskEventLabel(ev.kind)}</span>
                        <span className="text-muted-foreground">· {actorLabel(ev.actor)}</span>
                      </span>
                      {ev.body === "" ? null : <span className="text-muted-foreground break-words whitespace-pre-wrap">{ev.body}</span>}
                    </li>
                  ))}
                </ol>
              )}
            </Section>
          </>
        )}
      </DialogContent>
    </Dialog>
  );
}
