import { RefreshCw } from "lucide-react";
import { useState } from "react";
import { toast } from "sonner";
import { Button } from "@/components/ui/button";
import * as api from "@/lib/api";
import { cn } from "@/lib/cn";
import { fmtTime, fmtTimeShort } from "@/lib/format";
import { t } from "@/lib/i18n";

function periodLabel(period: string): string {
  switch (period) {
    case "session": return t("Session 额度");
    case "week": return t("周额度");
    case "month": return t("月额度");
    default: return t("其他周期额度");
  }
}

function issue(code?: string): string {
  switch (code) {
    case "authorization_expired": return t("额度授权已失效，请重新进行浏览器授权。setup-token 模型调用不受影响。");
    case "permission_required": return t("当前凭据无权查询完整额度。");
    case "unauthorized": return t("额度接口未接受当前凭据，请检查订阅登录状态。");
    case "rate_limited": return t("额度查询被限流，设备将延后重试。");
    case "unsupported": return t("上游未开放此额度查询接口。");
    case "invalid_response": return t("上游未返回可识别的额度，设备将稍后重试。");
    default: return t("额度同步暂时失败，设备将稍后重试。");
  }
}

// 用量档位：条与百分比同色——够用是主色，快见底（≥75%）是琥珀，基本用尽（≥90%）是红。
// 颜色从不单独承担语义：百分比数字恒在条旁。
function usageTone(bps: number): { bar: string; text: string } {
  if (bps >= 9000) return { bar: "bg-destructive", text: "text-destructive" };
  if (bps >= 7500) return { bar: "bg-signal-alert", text: "text-signal-alert" };
  return { bar: "bg-primary", text: "" };
}

// 百分比最多一位小数，去掉无意义的零（34.12 → 34.1，100.00 → 100）。
function percent(bps: number): string {
  return String(Math.round(bps / 10) / 10);
}

// 额度区：标题行（同步时刻 + 图标式同步按钮）下每个窗口两行——名称、重置时刻与已用
// 百分比一行，满宽进度条一行（各条等宽，一眼可比）。订阅不可用时整块收成一行说明，不摆点不动的按钮。
export function AgentQuotaPanel({ account, reload }: { account: api.AgentAccount; reload: () => void }): React.ReactElement {
  const [busy, setBusy] = useState(false);
  const q = account.quota;
  const syncedAt = q?.last_success_at;
  const windows = q?.windows ?? [];
  const additional = account.provider === "codex" ? windows.filter((w) => w.id.startsWith("additional_")) : [];
  const main = account.provider === "codex" ? windows.filter((w) => !w.id.startsWith("additional_")) : windows;
  const enabled = account.status === "active" || account.provider === "claude" && account.status === "auth_expired";
  async function sync(): Promise<void> {
    setBusy(true);
    try { await api.syncAgentQuota(account.id); reload(); }
    catch (err) { toast.error(api.errorMessage(err)); }
    finally { setBusy(false); }
  }
  if (!enabled) {
    return <p className="text-muted-foreground border-t px-4 py-2.5 text-xs">{t("订阅不可用，额度同步已暂停。")}</p>;
  }
  return (
    <div className="space-y-2.5 border-t px-4 pt-2.5 pb-3 text-xs">
      <div className="flex min-h-6 items-center gap-2">
        <span className="shrink-0 font-medium">{t("上游订阅额度")}</span>
        {syncedAt && <time dateTime={syncedAt} title={t("同步于 {time}", { time: fmtTime(syncedAt) })} className="text-muted-foreground ml-auto truncate whitespace-nowrap tabular-nums">
          {t("同步于 {time}", { time: fmtTimeShort(syncedAt) })}
        </time>}
        <Button className={syncedAt ? "shrink-0" : "ml-auto shrink-0"} size="icon-xs" variant="ghost" disabled={busy} aria-label={t("同步额度")} title={t("同步额度")} onClick={() => void sync()}>
          <RefreshCw className={busy ? "animate-spin" : undefined} />
        </Button>
      </div>
      {(!q || q.status === "pending") && <p className="text-muted-foreground">{t("等待设备同步额度")}</p>}
      {q?.error_code && <p className="text-signal-alert" role="status">{issue(q.error_code)}</p>}
      {q?.stale && q.last_success_at && <p className="text-signal-alert">{t("以下为旧读数，不能据此判断当前剩余额度。")}</p>}
      {main.map((w) => <QuotaWindow key={w.id} window={w} />)}
      {additional.length > 0 && <details>
        <summary className="text-muted-foreground hover:text-foreground cursor-pointer">{t("其他模型额度（{count} 项）", { count: additional.length })}</summary>
        <div className="mt-2.5 space-y-2.5">
          <p className="text-muted-foreground">{t("以下为其他模型的独立额度，按各自窗口统计。")}</p>
          {additional.map((w) => <QuotaWindow key={w.id} window={w} />)}
        </div>
      </details>}
    </div>
  );
}

function QuotaWindow({ window: w }: { window: api.AgentQuota["windows"][number] }): React.ReactElement {
  const name = `${periodLabel(w.period)} · ${w.label}`;
  const used = w.used_bps === null ? null : Math.min(10000, Math.max(0, w.used_bps));
  const tone = used === null ? null : usageTone(used);
  return (
    <div className="space-y-1.5">
      <div className="flex items-baseline gap-3">
        <span className="min-w-0 flex-1 truncate" title={name}>{name}</span>
        <span className="text-muted-foreground shrink-0 text-[11px] tabular-nums" title={w.resets_at ? t("重置时间：{time}", { time: fmtTime(w.resets_at) }) : undefined}>
          {w.resets_at ? t("{time} 重置", { time: fmtTimeShort(w.resets_at) }) : t("重置时间未知")}
        </span>
        <span className={cn("shrink-0 font-medium tabular-nums", tone?.text)}>
          {used === null ? t("未知") : t("已用 {percent}%", { percent: percent(used) })}
        </span>
      </div>
      {used !== null && tone !== null && <div role="progressbar" aria-label={name} aria-valuenow={used / 100} aria-valuemin={0} aria-valuemax={100} className="bg-muted h-1.5 overflow-hidden rounded-full">
        <div className={cn("h-full rounded-full", tone.bar)} style={{ width: `${used / 100}%` }} />
      </div>}
    </div>
  );
}
