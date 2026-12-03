// Firecracker 节点 HTTP 入口的读数解读（节点页的入口卡片与工作空间的「HTTP 入口」对话框共用）：节点上的入口进程按
// Host 把明文 HTTP 转给 VM 的端口，有路由才运行；HTTPS 与证书由节点前面的代理负责。

import type { Tone } from "@/features/agent-hosts/devd";
import type * as api from "@/lib/api";
import { t } from "@/lib/i18n";

/** 入口单元在跑（重载中也算）。 */
export function ingressUp(ing: api.VMNodeIngress): boolean {
  return ing.active === "active" || ing.active === "reloading";
}

/** 有路由时入口为什么没起来；没毛病（或没有路由、本该停着）回 null。 */
export function ingressProblem(ing: api.VMNodeIngress): string | null {
  const routes = ing.routes?.length ?? 0;
  if (ing.active === "not_installed") {
    return routes === 0 ? null : t("节点上的 vmd 是旧版本，没有 HTTP 入口：请在节点页重新安装 vmd。");
  }
  if (routes === 0 || ingressUp(ing)) return null;
  if (ing.port_busy) return t("节点上 {listen} 已被别的程序占用，HTTP 入口起不来：请让出这个端口，或在节点页改监听地址。", { listen: ing.listen });
  if (ing.last_error !== undefined && ing.last_error !== "") return ing.last_error;
  return t("HTTP 入口当前没在运行（{state}）：请在节点页查看。", { state: ing.active });
}

/** 入口的状态徽标。 */
export function ingressBadge(ing: api.VMNodeIngress): { label: string; tone: Tone } {
  const routes = ing.routes?.length ?? 0;
  if (ing.active === "not_installed") return { label: t("要重新安装 vmd"), tone: "warn" };
  if (ingressUp(ing)) return { label: t("运行中"), tone: "ok" };
  if (routes === 0) return { label: t("未启用"), tone: "none" };
  if (ing.active === "activating") return { label: t("起不来，重试中"), tone: "alert" };
  return { label: t("没在运行"), tone: "alert" };
}
