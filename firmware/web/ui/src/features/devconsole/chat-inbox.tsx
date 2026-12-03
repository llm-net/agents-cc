// 主对话与编排对话输入盒上方的「排队中」列表：收件箱里还没被对话取走的项，按到达顺序。对话空闲时一轮取走
// 全部（用户消息攒 2 秒合并连发），执行期间新来的继续排。用户消息可以撤回、就地改写（附图不变）；系统项
// （编排内核投来的决策包与任务通知）只显示种类、类别与正文预览。已被取走的项再撤回、改写时设备答 409，
// 这里提示后重取一次收件箱。列表的真值是对话面板的 inbox（陪等与各动作的回包都会刷新它）。
//
// 列表太长时在自己的区域里滚动（最高约 10rem），不挤掉时间线（对话标签不是对话框，允许内部滚动）。

import { CheckIcon, CircleAlertIcon, ClockIcon, ImageIcon, PencilIcon, Undo2Icon, XIcon } from "lucide-react";
import { useState } from "react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { Textarea } from "@/components/ui/textarea";
import * as api from "@/lib/api";
import { cn } from "@/lib/cn";
import { fmtTime, fmtTimeShort } from "@/lib/format";
import { t } from "@/lib/i18n";

import { noticeKindLabel } from "./devtask-labels";

function metaNumber(meta: Record<string, unknown> | null, key: string): number | undefined {
  const v = meta?.[key];
  return typeof v === "number" && Number.isFinite(v) ? v : undefined;
}

function imageCount(meta: Record<string, unknown> | null): number {
  const raw = meta?.images;
  return Array.isArray(raw) ? raw.length : 0;
}

function UserItem({ item, wsId, chatId, onInbox }: {
  item: api.DevChatInboxItem;
  wsId: string;
  chatId: string;
  onInbox: (inbox: api.DevChatInboxItem[]) => void;
}): React.ReactElement {
  const [editing, setEditing] = useState(false);
  const [text, setText] = useState(item.body);
  const [busy, setBusy] = useState(false);
  const images = imageCount(item.meta);

  // 已被取走（409 inbox_item_gone）：提示后重取一次收件箱。
  function failed(err: unknown): void {
    setBusy(false);
    toast.error(api.errorMessage(err));
    if (err instanceof api.ApiError && err.code === "inbox_item_gone") {
      setEditing(false);
      api.devChatInbox(wsId, chatId).then((r) => onInbox(r.inbox), () => undefined);
    }
  }

  function withdraw(): void {
    setBusy(true);
    api.devChatInboxWithdraw(wsId, chatId, item.id).then((r) => {
      setBusy(false);
      onInbox(r.inbox);
    }, failed);
  }

  function save(): void {
    const next = text.trim();
    if (next === item.body.trim()) {
      setEditing(false);
      return;
    }
    setBusy(true);
    api.devChatInboxRewrite(wsId, chatId, item.id, next).then((r) => {
      setBusy(false);
      setEditing(false);
      onInbox(r.inbox);
    }, failed);
  }

  if (editing) {
    return (
      <li className="bg-background flex flex-col gap-1.5 rounded-md border p-1.5">
        <Textarea
          value={text}
          rows={3}
          autoFocus
          disabled={busy}
          aria-label={t("改写排队中的消息")}
          className="min-h-16 text-sm"
          onChange={(e) => setText(e.target.value)}
          onKeyDown={(e) => {
            if (e.nativeEvent.isComposing || e.keyCode === 229) return;
            if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
              e.preventDefault();
              save();
            } else if (e.key === "Escape") {
              e.preventDefault();
              setEditing(false);
              setText(item.body);
            }
          }}
        />
        <div className="flex items-center justify-end gap-1.5">
          {images === 0 ? null : <span className="text-muted-foreground mr-auto text-[11px]">{t("附图不变（{n} 张）", { n: images })}</span>}
          <Button size="xs" variant="ghost" disabled={busy} onClick={() => {
            setEditing(false);
            setText(item.body);
          }}>
            <XIcon />
            {t("取消")}
          </Button>
          <Button size="xs" disabled={busy} title={t("保存改写（Ctrl+Enter）")} onClick={save}>
            <CheckIcon />
            {t("保存")}
          </Button>
        </div>
      </li>
    );
  }

  return (
    <li className="bg-background flex min-w-0 items-start gap-2 rounded-md border px-2 py-1.5" title={fmtTime(item.created_at)}>
      <div className="min-w-0 flex-1">
        <p className="line-clamp-2 text-xs break-words whitespace-pre-wrap">{item.body === "" ? <span className="text-muted-foreground">{t("（只有图片）")}</span> : item.body}</p>
        <p className="text-muted-foreground mt-0.5 flex items-center gap-1.5 text-[11px]">
          <span>{t("你")} · {fmtTimeShort(item.created_at)}</span>
          {images === 0 ? null : (
            <span className="flex items-center gap-0.5">
              <ImageIcon className="size-3" />
              {images}
            </span>
          )}
        </p>
      </div>
      <div className="flex shrink-0 items-center gap-0.5">
        <Button size="icon-xs" variant="ghost" aria-label={t("改写")} title={t("改写（还没被取走前）")} disabled={busy} onClick={() => {
          setText(item.body);
          setEditing(true);
        }}>
          <PencilIcon />
        </Button>
        <Button size="icon-xs" variant="ghost" aria-label={t("撤回")} title={t("撤回（还没被取走前）")} disabled={busy} onClick={withdraw}>
          <Undo2Icon />
        </Button>
      </div>
    </li>
  );
}

function SystemItem({ item }: { item: api.DevChatInboxItem }): React.ReactElement {
  const decision = item.category === "decision";
  const seq = metaNumber(item.meta, "task_seq");
  return (
    <li className={cn("flex min-w-0 flex-col gap-0.5 rounded-md border px-2 py-1.5 text-xs", decision ? "border-signal-alert/40 bg-signal-alert/5" : "bg-muted/40")} title={`${fmtTime(item.created_at)}\n${item.body}`}>
      <div className="flex min-w-0 flex-wrap items-center gap-x-1.5">
        <CircleAlertIcon className={cn("size-3 shrink-0", decision ? "text-signal-alert" : "text-muted-foreground")} />
        <span className="font-medium">{noticeKindLabel(item.kind)}</span>
        {seq === undefined ? null : <span className="text-muted-foreground font-mono">#{seq}</span>}
        <span className={cn("rounded px-1 text-[10px] leading-4", decision ? "bg-signal-alert/10 text-signal-alert" : "bg-muted text-muted-foreground")}>{decision ? t("需决定") : t("通知")}</span>
        <span className="text-muted-foreground ml-auto text-[11px]">{fmtTimeShort(item.created_at)}</span>
      </div>
      {item.body === "" ? null : <p className="text-muted-foreground line-clamp-2 break-words whitespace-pre-wrap">{item.body}</p>}
    </li>
  );
}

export function ChatInboxQueue({ items, wsId, chatId, busy, onInbox }: {
  /** 收件箱里待处理的项；null 或空时不显示。 */
  items: api.DevChatInboxItem[] | null;
  wsId: string;
  chatId: string;
  /** 对话正在执行：说明「这一轮结束后取走」。 */
  busy: boolean;
  onInbox: (inbox: api.DevChatInboxItem[]) => void;
}): React.ReactElement | null {
  if (items === null || items.length === 0) return null;
  const hasUser = items.some((x) => x.source === "user");
  return (
    <div className="bg-card border-t px-2 pt-1.5 sm:px-3">
      <p className="text-muted-foreground flex items-center gap-1 pb-1 text-[11px]">
        <ClockIcon className="size-3" />
        {busy ? t("排队中 {n} 条：这一轮结束后一起取走", { n: items.length }) : t("排队中 {n} 条：对话空闲时一起取走", { n: items.length })}
        {hasUser ? <span className="hidden @lg:inline">· {t("你的消息取走前可以改写或撤回")}</span> : null}
      </p>
      <ul className="flex max-h-40 min-h-0 flex-col gap-1 overflow-y-auto pb-0.5">
        {items.map((item) =>
          item.source === "user" ? <UserItem key={item.id} item={item} wsId={wsId} chatId={chatId} onInbox={onInbox} /> : <SystemItem key={item.id} item={item} />,
        )}
      </ul>
    </div>
  );
}
