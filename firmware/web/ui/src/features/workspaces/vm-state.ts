// VM 状态的徽标（Firecracker 节点页的 VM 列表与工作空间卡片共用）：与 vmd 同一词汇表，设备另有 unknown。

import type { Tone } from "@/features/agent-hosts/devd";
import { t } from "@/lib/i18n";

export function vmStateBadge(state: string): { label: string; tone: Tone } {
  switch (state) {
    case "running":
      return { label: t("运行中"), tone: "ok" };
    case "stopped":
      return { label: t("已停止"), tone: "none" };
    case "creating":
      return { label: t("创建中"), tone: "warn" };
    case "starting":
      return { label: t("启动中"), tone: "warn" };
    case "stopping":
      return { label: t("停止中"), tone: "warn" };
    case "failed":
      return { label: t("失败"), tone: "alert" };
    default:
      return { label: t("状态未知"), tone: "warn" };
  }
}
