// 终端面板右上角「历史对话」打开的弹框：已归档的对话全列，点标题即恢复并打开，行尾删除、底部
// 「删除全部」（都只删设备上的记录）。恢复、删除都回调给终端面板。弹框整体随遮罩滚动，条数再多
// 也不设内部滚动区（firmware/AGENTS.md「管理台所有对话框」）。列表那段是 DialogContent 网格的
// 子项、自己又是网格，两层网格项都要 min-w-0：截断标题的最小内容宽仍是整行文字宽，少哪层都会把
// 那层的列撑得比卡片宽。
//
// 任务编排的执行对话在任务结束时由编排内核归档，也列在这里（标「执行」）；恢复后是只读的执行对话标签。
// 审查对话出结论即归档，不列在这里，从任务详情里打开查看；主 / 编排对话不能归档。

import { Trash2Icon } from "lucide-react";

import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import * as api from "@/lib/api";
import { fmtTimeShort } from "@/lib/format";
import { t } from "@/lib/i18n";

import { chatRoleLabel } from "./devtask-labels";

export function chatTitle(chat: api.DevChat): string {
  return chat.title === "" ? t("新对话") : chat.title;
}

/** 对话清单里已归档的普通对话与执行对话，保持清单原有顺序。 */
export function archivedChats(list: api.DevChatList | null): api.DevChat[] {
  return (list?.chats ?? []).filter((c) => c.archived_at !== null && (c.role === "free" || c.role === "executor"));
}

export function ChatHistoryDialog({
  open,
  onOpenChange,
  chatList,
  chatError,
  onRestore,
  onDelete,
  onDeleteAll,
  deletingAll,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  chatList: api.DevChatList | null;
  chatError: string | null;
  onRestore: (chat: api.DevChat) => void;
  onDelete: (chat: api.DevChat) => void;
  onDeleteAll: (chats: api.DevChat[]) => void;
  deletingAll: boolean;
}): React.ReactElement {
  const archived = archivedChats(chatList);

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent closeOnOutsideClick className="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>
            {t("历史对话")}
            {archived.length === 0 ? null : <span className="text-muted-foreground ml-1.5 text-sm font-normal tabular-nums">{archived.length}</span>}
          </DialogTitle>
          <DialogDescription>{t("关闭对话标签即归档；恢复后回到标签栏，节点上的会话照常续接。")}</DialogDescription>
        </DialogHeader>

        <section className="grid min-w-0 gap-2">
          {chatList === null ? (
            <p className="text-muted-foreground rounded-md border border-dashed px-3 py-4 text-center text-xs">{chatError ?? t("正在读取对话…")}</p>
          ) : archived.length === 0 ? (
            <p className="text-muted-foreground rounded-md border border-dashed px-3 py-4 text-center text-xs">{t("还没有归档的对话。")}</p>
          ) : (
            <ul className="min-w-0 divide-y rounded-md border">
              {archived.map((c) => (
                <li key={c.id} className="flex min-w-0 items-center gap-2 py-1 pr-1 pl-3">
                  <button
                    type="button"
                    className="flex min-w-0 flex-1 items-center gap-2 py-1 text-left text-sm hover:underline"
                    title={t("恢复并打开")}
                    onClick={() => {
                      onOpenChange(false);
                      onRestore(c);
                    }}
                  >
                    <span className="bg-muted shrink-0 rounded px-1 font-mono text-[10px] leading-4">{c.tool}</span>
                    {c.role === "free" ? null : <span className="bg-primary/10 text-primary shrink-0 rounded px-1 text-[10px] leading-4">{chatRoleLabel(c.role)}</span>}
                    <span className="min-w-0 truncate">{chatTitle(c)}</span>
                  </button>
                  <span className="text-muted-foreground shrink-0 text-xs tabular-nums">{fmtTimeShort(c.updated_at)}</span>
                  <Button size="icon-xs" variant="ghost" aria-label={t("删除对话 {title}", { title: chatTitle(c) })} title={t("删除对话")} onClick={() => onDelete(c)}>
                    <Trash2Icon />
                  </Button>
                </li>
              ))}
            </ul>
          )}
          {chatError !== null && chatList !== null ? <p className="text-signal-danger text-xs">{chatError}</p> : null}
        </section>

        {archived.length === 0 ? null : (
          <DialogFooter>
            <Button size="sm" variant="outline" disabled={deletingAll} onClick={() => onDeleteAll(archived)}>
              <Trash2Icon />
              {deletingAll ? t("正在删除…") : t("删除全部")}
            </Button>
          </DialogFooter>
        )}
      </DialogContent>
    </Dialog>
  );
}
