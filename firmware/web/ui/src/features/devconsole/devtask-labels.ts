// 任务编排的界面名与配色：任务状态、决策包、任务 / 需求种类、收件箱与时间线上的系统项种类、任务事件、角色。
// 终端面板、对话标签、任务面板、任务详情与设置弹框共用；没列的种类原样显示（设备加了新种类时不至于空白）。
// 都是函数：t 在调用时取当前语言。

import type * as api from "@/lib/api";
import { t } from "@/lib/i18n";

export function taskStatusLabel(status: api.DevTaskStatus | string): string {
  switch (status) {
    case "ready":
      return t("待派发");
    case "queued":
      return t("排队中");
    case "running":
      return t("执行中");
    case "verifying":
      return t("验证中");
    case "deciding":
      return t("待决定");
    case "fixing":
      return t("返修中");
    case "committing":
      return t("提交中");
    case "approving":
      return t("待确认推送");
    case "merging":
      return t("合入推送中");
    case "blocked":
      return t("已阻塞");
    case "paused":
      return t("已接管");
    case "done":
      return t("已完成");
    case "cancelled":
      return t("已取消");
    default:
      return status;
  }
}

/** 状态徽标的配色：要人看的（待决定、阻塞、待确认）用告警色，跑着的用主色，结束的灰。 */
export function taskStatusTone(status: api.DevTaskStatus): string {
  switch (status) {
    case "blocked":
      return "bg-signal-danger/10 text-signal-danger border-signal-danger/25";
    case "deciding":
    case "approving":
    case "paused":
      return "bg-signal-alert/10 text-signal-alert border-signal-alert/30";
    case "running":
    case "fixing":
    case "verifying":
    case "committing":
    case "merging":
      return "bg-primary/10 text-primary border-primary/25";
    case "done":
      return "bg-signal-ok/15 text-signal-ok border-transparent";
    default:
      return "bg-muted text-muted-foreground border-transparent";
  }
}

export function decisionLabel(decision: string): string {
  switch (decision) {
    case "task_verified":
      return t("验证完成");
    case "task_failed":
      return t("执行失败");
    case "merge_conflict":
      return t("合入冲突");
    case "push_failed":
      return t("推送失败");
    default:
      return decision;
  }
}

/** 列表与详情上的状态读数：deciding 带上在等哪种决定。 */
export function taskStatusText(task: Pick<api.DevTask, "status" | "decision">): string {
  if (task.status === "deciding" && task.decision !== "") return t("待决定 · {decision}", { decision: decisionLabel(task.decision) });
  return taskStatusLabel(task.status);
}

export function taskKindLabel(kind: api.DevTaskKind | string): string {
  switch (kind) {
    case "feature":
      return t("新功能");
    case "change":
      return t("改动");
    case "bugfix":
      return t("修缺陷");
    case "research":
      return t("调研");
    case "chore":
      return t("杂务");
    default:
      return kind;
  }
}

export function backlogKindLabel(kind: api.DevTaskBacklogKind | string): string {
  switch (kind) {
    case "feature":
      return t("新功能");
    case "change":
      return t("改动");
    case "bugfix":
      return t("修缺陷");
    case "question":
      return t("问题");
    case "chore":
      return t("杂务");
    default:
      return kind;
  }
}

export function backlogStatusLabel(status: api.DevTaskBacklogStatus | string): string {
  switch (status) {
    case "collecting":
      return t("收集中");
    case "ready":
      return t("可建任务");
    case "tasked":
      return t("已建任务");
    case "closed":
      return t("已关闭");
    default:
      return status;
  }
}

export function verdictLabel(verdict: string): string {
  switch (verdict) {
    case "approve":
      return t("审查通过");
    case "reject":
      return t("审查驳回");
    case "none":
      return t("审查未给结论");
    case "skipped":
      return t("未审查");
    default:
      return verdict;
  }
}

/** 收件箱系统项 / 时间线 notice 的种类。 */
export function noticeKindLabel(kind: string): string {
  switch (kind) {
    case "task_ready":
      return t("新任务待派发");
    case "task_verified":
      return t("验证完成，待决定");
    case "task_failed":
      return t("执行失败");
    case "merge_conflict":
      return t("合入冲突");
    case "push_failed":
      return t("推送失败");
    case "task_note":
      return t("任务注记");
    case "approval":
      return t("待确认推送");
    case "task_blocked":
      return t("任务阻塞");
    case "clarification":
      return t("编排对话请求澄清");
    case "dispatched":
      return t("已派发");
    case "merged":
      return t("已合入推送");
    case "cancelled":
      return t("已取消");
    case "taken_over":
      return t("用户接管了执行对话");
    case "takeover_returned":
      return t("用户交还了执行对话");
    case "task_updated":
      return t("任务已修改");
    case "done":
      return t("调研完成");
    default:
      return kind;
  }
}

/** 任务时间线上的事件种类。 */
export function taskEventLabel(kind: string): string {
  switch (kind) {
    case "created":
      return t("建任务");
    case "dispatched":
      return t("派发");
    case "started":
      return t("开工");
    case "report":
      return t("报告");
    case "checks":
      return t("检查");
    case "review":
      return t("审查");
    case "decision":
      return t("决定");
    case "fix_round":
      return t("返修");
    case "committed":
      return t("提交");
    case "approval_requested":
      return t("请求确认推送");
    case "approved":
      return t("批准推送");
    case "merged":
      return t("合入");
    case "pushed":
      return t("推送");
    case "conflict":
      return t("冲突");
    case "failed":
      return t("失败");
    case "blocked":
      return t("阻塞");
    case "cancelled":
      return t("取消");
    case "taken_over":
      return t("接管");
    case "returned":
      return t("交还");
    case "resumed":
      return t("续做");
    case "note":
      return t("注记");
    case "updated":
      return t("修改");
    default:
      return kind;
  }
}

export function actorLabel(actor: string): string {
  switch (actor) {
    case "main":
      return t("主对话");
    case "orchestrator":
      return t("编排对话");
    case "executor":
      return t("执行对话");
    case "reviewer":
      return t("审查对话");
    case "user":
      return t("用户");
    case "kernel":
      return t("编排内核");
    default:
      return actor;
  }
}

/** 对话角色的短名（标签、历史对话上的小标）。 */
export function chatRoleLabel(role: api.DevChatRole): string {
  switch (role) {
    case "main":
      return t("主对话");
    case "orchestrator":
      return t("编排");
    case "executor":
      return t("执行");
    case "reviewer":
      return t("审查");
    default:
      return t("对话");
  }
}

/** 配置角色的节名（设置弹框）。 */
export function profileRoleLabel(role: api.DevTaskProfileRole): string {
  switch (role) {
    case "main":
      return t("主对话配置");
    case "orchestrator":
      return t("编排对话配置");
    case "executor":
      return t("执行配置");
    case "reviewer":
      return t("审查配置");
    default:
      return role;
  }
}

/** 提交哈希的短读数。 */
export function shortCommit(hash: string): string {
  return hash.slice(0, 8);
}
