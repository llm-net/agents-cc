// 开发工具徽标：终端标签与「活动终端」栏共用。工具短名按运行态（守护进程随会话清单带回的 state）换色并带
// 图标——执行中转圈（主题色）、等待确认（停在审批或选择提示上）是提醒色加感叹号、空闲（等输入）是淡色；
// 旧版守护进程不报运行态时只有工具名（主题色）。

import { CircleAlertIcon, Loader2Icon } from "lucide-react";

import * as api from "@/lib/api";
import { cn } from "@/lib/cn";
import { t } from "@/lib/i18n";

/** 运行态的界面名。 */
export function toolStateLabel(state: api.DevToolState): string {
  switch (state) {
    case "busy":
      return t("执行中");
    case "waiting":
      return t("等待确认");
    case "idle":
      return t("空闲");
  }
}

/** 运行态的字色：徽标与「活动终端」栏里的运行态文字同色。 */
export const TOOL_STATE_TEXT: Record<api.DevToolState, string> = {
  busy: "text-primary",
  waiting: "text-signal-alert",
  idle: "text-muted-foreground",
};

const TONE: Record<api.DevToolState, string> = {
  busy: "bg-primary/15",
  waiting: "bg-signal-alert/15",
  idle: "bg-muted",
};

/** 运行态图标：执行中转圈、等待确认是感叹号，空闲与不知道的不画。 */
export function ToolStateIcon({ state, className }: { state: api.DevToolState | undefined; className?: string | undefined }): React.ReactElement | null {
  if (state === "busy") return <Loader2Icon className={cn("size-2.5 shrink-0 animate-spin", className)} aria-hidden />;
  if (state === "waiting") return <CircleAlertIcon className={cn("size-2.5 shrink-0", className)} aria-hidden />;
  return null;
}

/** 徽标的说明（读屏与悬停提示）：「正在运行 Codex · 执行中」；不知道运行态时只说在运行。 */
export function toolStatusText(tool: api.DevTool, state: api.DevToolState | undefined): string {
  const label = api.devToolLabel(tool);
  return state === undefined ? t("正在运行 {tool}", { tool: label }) : t("正在运行 {tool} · {state}", { tool: label, state: toolStateLabel(state) });
}

export function ToolBadge({ tool, state, className }: {
  tool: api.DevTool;
  state?: api.DevToolState | undefined;
  className?: string | undefined;
}): React.ReactElement {
  return (
    <span
      className={cn("inline-flex shrink-0 items-center gap-0.5 rounded px-1 text-[10px] leading-4", state === undefined ? "bg-primary/15 text-primary" : [TONE[state], TOOL_STATE_TEXT[state]], className)}
      aria-label={toolStatusText(tool, state)}
    >
      <ToolStateIcon state={state} />
      {tool}
    </span>
  );
}
