// 终端面板的「新建」弹框：取代原先把新终端、两种启动方式 × 终端 / 对话全塞进一个下拉菜单的
// 做法。布局两段：
//
//   - 空白终端：一个按钮，标出下一个会话名（main / t<n>）。
//   - 开发工具：每个已安装工具一块，按这个工作空间「工具配置」里勾选的启动方式（api.launchModesOf：没设过的两种
//     都给）每种一行——启动方式、终端里实际敲的命令（Claude Code / Codex / Grok 带审批放行参数 APPROVE_ARGS）、
//     「终端」「对话」两个按钮（对话只对 devchat 支持的工具给）。经 gate 要主机上 gate 就绪，且 gate 用的那把
//     密钥开了这个工具（gateDenied）；旧版守护进程不报已装工具时终端不能直接启动。
//
// Firecracker 节点上的 VM 工作空间与直连主机一样：经 gate 用 VM 里 gate 保存的地址与这个工作空间的专属 Key，直接启动用
// 工具在 VM 里自己的配置与登录。
//
// 已归档的对话不在这里，由终端面板右上角的「历史对话」另开弹框（chat-history-dialog.tsx）。
// 弹框只管摆放与选择，建会话、建对话都回调给终端面板。弹框整体随遮罩滚动，内部不设滚动区
// （firmware/AGENTS.md「管理台所有对话框」）。各段是 DialogContent 网格的子项，一律 min-w-0，
// 免得不换行的长内容把网格列撑得比卡片宽。

import { MessageSquareIcon, SquareTerminalIcon, WrenchIcon } from "lucide-react";

import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import * as api from "@/lib/api";
import { t } from "@/lib/i18n";

// 终端里启动时接在命令后的审批放行参数，与守护进程 internal/devd/tmux.go 的 toolApproveArgs 一致；
// 这里只做展示，实际命令由守护进程拼。
const APPROVE_ARGS: Partial<Record<api.DevTool, string>> = {
  claude: "--dangerously-skip-permissions",
  codex: "--dangerously-bypass-approvals-and-sandbox",
  grok: "--always-approve",
};

export function LaunchDialog({
  open,
  onOpenChange,
  dir,
  nextLabel,
  tmuxMissing,
  launch,
  runningIn,
  chatList,
  chatError,
  modes,
  gateDenied,
  onOpenTools,
  onTerminal,
  onChat,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  /** 新会话的起始目录，只做展示。 */
  dir: string;
  /** 下一个终端会话的显示名（main / t<n>）。 */
  nextLabel: string;
  tmuxMissing: boolean;
  /** 会话清单的 launch；旧版守护进程不带。 */
  launch: api.LaunchTools | undefined;
  /** 每个开发工具正在哪些标签里跑（标签显示名）。 */
  runningIn: ReadonlyMap<api.DevTool, string[]>;
  chatList: api.DevChatList | null;
  chatError: string | null;
  /** 工具配置里每个开发工具勾选的启动方式。 */
  modes: api.LaunchModes | undefined;
  /** gate 用的那把密钥没开的工具 → 原因（经 gate 的那一行不可用）；不知道就不给。 */
  gateDenied?: ReadonlyMap<api.DevTool, string> | undefined;
  /** 打开这个工作空间的「工具配置」（改启动方式）；不给就不显示入口。 */
  onOpenTools?: (() => void) | undefined;
  onTerminal: (tool?: api.DevTool, direct?: boolean) => void;
  onChat: (tool: api.DevTool, viaGate: boolean) => void;
}): React.ReactElement {
  // 经 gate 启动（终端与对话同一判据）不可用的原因；可用或旧版守护进程不报时为 null。
  const gateReason =
    launch === undefined || launch.gate === "ready"
      ? null
      : launch.gate === "gate_missing"
        ? t("主机上没有 gate：先在这个工作空间的「工具配置」里安装。")
        : t("主机上的 gate 还没有 API 密钥：先在这个工作空间的「工具配置」里设置 gate。");

  // 旧版守护进程不报已装工具：照列全 DEV_TOOLS。
  const installed = launch === undefined ? api.DEV_TOOLS : api.DEV_TOOLS.filter((tool) => launch.tools.includes(tool.id));
  const chatTools = new Set((chatList?.tools ?? []).map((tool) => tool.name));
  // 对话按钮不可用的原因（与启动方式无关的那部分）；单个工具不支持对话另算。
  const chatUnavailable = chatList === null ? t("正在读取对话…") : chatError !== null && chatList.tools.length === 0 ? chatError : null;
  const gateBlocked = gateReason !== null && installed.some((tool) => api.launchModesOf(modes, tool.id).includes("gate"));

  function run(action: () => void): void {
    onOpenChange(false);
    action();
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent closeOnOutsideClick className="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>{t("新建终端或对话")}</DialogTitle>
          <DialogDescription>
            {t("起始目录")} <code className="font-mono text-xs break-all">{dir}</code>
          </DialogDescription>
        </DialogHeader>

        <section className="grid min-w-0 gap-2">
          <button
            type="button"
            className="hover:bg-muted flex items-center gap-3 rounded-md border px-3 py-2.5 text-left transition-colors"
            onClick={() => run(() => onTerminal())}
          >
            <SquareTerminalIcon className="text-muted-foreground size-5 shrink-0" />
            <span className="min-w-0 flex-1">
              <span className="block text-sm font-medium">{t("空白终端")}</span>
              <span className="text-muted-foreground block text-xs">
                {tmuxMissing ? t("主机上没有 tmux：打开的是非持久 shell，关闭标签即结束。") : t("登录 shell，会话在主机后台保留，关页面不中断。")}
              </span>
            </span>
            <span className="bg-muted shrink-0 rounded px-1.5 font-mono text-xs leading-5">{nextLabel}</span>
          </button>
        </section>

        <section className="grid min-w-0 gap-2">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <h3 className="text-sm font-medium">{t("开发工具")}</h3>
            {onOpenTools === undefined ? null : (
              <Button size="xs" variant="ghost" className="text-muted-foreground" onClick={() => run(onOpenTools)}>
                <WrenchIcon />
                {t("设置启动方式")}
              </Button>
            )}
          </div>
          <p className="text-muted-foreground text-xs">
            {t("经 gate 用主机上 gate 保存的设备地址与密钥启动；直接启动运行工具自己的程序，用工具自己的配置与登录。每个工具给出哪几种在这个工作空间的「工具配置」里勾选。")}
          </p>
          {gateBlocked ? <p className="text-signal-alert rounded-md border border-dashed px-3 py-2 text-xs">{gateReason}</p> : null}
          {installed.length === 0 ? (
            <p className="text-muted-foreground rounded-md border border-dashed px-3 py-4 text-center text-xs">{t("主机上还没有安装开发工具。")}</p>
          ) : (
            <ul className="divide-y rounded-md border">
              {installed.map((tool) => {
                const where = runningIn.get(tool.id);
                const canChat = chatTools.has(tool.id);
                return (
                  <li key={tool.id} className="grid min-w-0 gap-1.5 px-3 py-2">
                    <div className="flex items-center gap-2 text-sm">
                      {tool.label}
                      {where === undefined ? null : (
                        <span className="bg-primary/15 text-primary rounded px-1 text-[10px] leading-4">{t("运行中：{tabs}", { tabs: where.join(", ") })}</span>
                      )}
                    </div>
                    {api.launchModesOf(modes, tool.id).map((mode) => {
                      const viaGate = mode === "gate";
                      // 经 gate 不可用的原因：主机上的 gate 没就绪，或 gate 用的那把密钥没开这个工具。
                      const blocked = viaGate ? (gateReason ?? gateDenied?.get(tool.id) ?? null) : null;
                      // 终端按钮不可用的原因；null 即可用。
                      const terminalBlocked = blocked ?? (!viaGate && launch === undefined ? t("升级主机上的 devd 后才能直接启动。") : null);
                      const chatBlocked = blocked ?? chatUnavailable;
                      return (
                        <div key={mode} className="flex flex-wrap items-center gap-x-3 gap-y-1">
                          <span className="text-muted-foreground w-16 shrink-0 text-xs">{viaGate ? t("经 gate") : t("直接启动")}</span>
                          <div className="min-w-0 flex-1">
                            <code className="text-muted-foreground font-mono text-xs break-all">
                              {[viaGate ? `gate ${tool.id}` : tool.program, APPROVE_ARGS[tool.id]].filter(Boolean).join(" ")}
                            </code>
                            {blocked !== null && blocked !== gateReason ? <p className="text-signal-alert text-xs">{blocked}</p> : null}
                          </div>
                          <div className="flex shrink-0 items-center gap-1.5">
                            <Button
                              size="xs"
                              variant="outline"
                              disabled={terminalBlocked !== null}
                              title={terminalBlocked ?? t("在新终端里启动 {tool}", { tool: tool.label })}
                              onClick={() => run(() => onTerminal(tool.id, !viaGate))}
                            >
                              <SquareTerminalIcon />
                              {t("终端")}
                            </Button>
                            <Button
                              size="xs"
                              variant="outline"
                              disabled={chatBlocked !== null || !canChat}
                              title={chatBlocked ?? (canChat ? t("用 {tool} 新建对话", { tool: tool.label }) : t("这个工具暂不支持对话"))}
                              onClick={() => run(() => onChat(tool.id, viaGate))}
                            >
                              <MessageSquareIcon />
                              {t("对话")}
                            </Button>
                          </div>
                        </div>
                      );
                    })}
                  </li>
                );
              })}
            </ul>
          )}
          {chatError !== null && chatList !== null && chatList.tools.length === 0 ? <p className="text-signal-danger text-xs">{chatError}</p> : null}
        </section>

        <p className="text-muted-foreground border-t pt-3 text-xs">{t("对话在工作节点上以与终端相同的方式拉起开发工具，会话落在节点上，终端里可以续接；模型在对话输入框下方选择，与终端里 /model 同一份。工具审批一律放行。")}</p>
      </DialogContent>
    </Dialog>
  );
}
