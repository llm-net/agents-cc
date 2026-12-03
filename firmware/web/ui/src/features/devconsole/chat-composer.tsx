// 对话标签底部的输入盒：一个带边框的盒子里自上而下是待发附图、随内容长高的文本框、工具行（附图、
// 模型与思考强度选择、快捷键提示、展开 / 收起、发送或中止）。焦点环打在盒子上。
//
// 附图（useAttachments）：选文件、粘贴、拖进对话标签都走 prepareImage（chat-images.ts），先以占位缩略图
// 进盒子、处理完换成真图；张数与合计大小按设备的上限拦。文本框随内容长到面板高度的 45%，「展开」固定成
// 面板高度的 60% 写长指令；空着时按 ↑ 调出上一条指令。
//
// 主 / 编排对话（queueWhileBusy）的消息进收件箱排队：执行中也能发，中止键与发送键并排。

import { ArrowUpIcon, ImagePlusIcon, LoaderCircleIcon, Maximize2Icon, Minimize2Icon, SquareIcon, XIcon } from "lucide-react";
import { useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { Textarea } from "@/components/ui/textarea";
import * as api from "@/lib/api";
import { cn } from "@/lib/cn";
import { t } from "@/lib/i18n";

import { ImageError, type PreparedImage, fmtBytes, prepareImage } from "./chat-images";
import { ImagePreviewDialog, type PreviewImage } from "./image-preview";

export type Attachment = { key: string; name: string; image: PreparedImage | null };

let pendingSeq = 0;

export interface Attachments {
  list: Attachment[];
  /** 还在处理的张数。 */
  pending: number;
  add: (files: File[]) => void;
  remove: (key: string) => void;
  /** 清空（发出后）；object URL 一并释放。 */
  clear: () => void;
}

/** 待发附图。列表的真值在 ref 里，异步处理完成时据它核对张数与合计大小，再同步到 state。 */
export function useAttachments(): Attachments {
  const [list, setList] = useState<Attachment[]>([]);
  const ref = useRef<Attachment[]>([]);
  const commit = useCallback((next: Attachment[]) => {
    ref.current = next;
    setList(next);
  }, []);
  useEffect(() => () => {
    for (const a of ref.current) if (a.image !== null) URL.revokeObjectURL(a.image.url);
  }, []);

  const add = useCallback((files: File[]) => {
    if (files.length === 0) return;
    const room = api.DEV_CHAT_MAX_IMAGES - ref.current.length;
    if (files.length > room) toast.error(t("一条指令最多附 {n} 张图片", { n: api.DEV_CHAT_MAX_IMAGES }));
    const taken = files.slice(0, Math.max(0, room));
    const placeholders = taken.map((f): Attachment => ({ key: `pending-${++pendingSeq}`, name: f.name, image: null }));
    if (placeholders.length === 0) return;
    commit([...ref.current, ...placeholders]);
    taken.forEach((file, i) => {
      const key = placeholders[i]?.key ?? "";
      prepareImage(file).then(
        (image) => {
          if (!ref.current.some((a) => a.key === key)) {
            URL.revokeObjectURL(image.url); // 处理期间已被移除
            return;
          }
          const total = ref.current.reduce((n, a) => n + (a.image?.blob.size ?? 0), 0) + image.blob.size;
          if (total > api.DEV_CHAT_MAX_PROMPT_IMAGE_BYTES) {
            URL.revokeObjectURL(image.url);
            toast.error(t("一条指令的图片合计不能超过 {n} MB", { n: api.DEV_CHAT_MAX_PROMPT_IMAGE_BYTES >> 20 }));
            commit(ref.current.filter((a) => a.key !== key));
            return;
          }
          commit(ref.current.map((a) => (a.key === key ? { ...a, name: image.name, image } : a)));
        },
        (err: unknown) => {
          toast.error(err instanceof ImageError ? err.message : t("读取图片失败"));
          commit(ref.current.filter((a) => a.key !== key));
        },
      );
    });
  }, [commit]);

  const remove = useCallback((key: string) => {
    const gone = ref.current.find((a) => a.key === key);
    if (gone?.image != null) URL.revokeObjectURL(gone.image.url);
    commit(ref.current.filter((a) => a.key !== key));
  }, [commit]);

  const clear = useCallback(() => {
    for (const a of ref.current) if (a.image !== null) URL.revokeObjectURL(a.image.url);
    commit([]);
  }, [commit]);

  return { list, pending: list.filter((a) => a.image === null).length, add, remove, clear };
}

function previewOf(img: PreparedImage): PreviewImage {
  return { src: img.url, name: img.name, detail: `${img.width} × ${img.height} · ${fmtBytes(img.blob.size)}${img.converted ? ` · ${t("已缩放 / 转码")}` : ""}` };
}

/** 盒子上方的待发附图：缩略图、处理中的占位与移除按钮；点缩略图看大图。 */
function AttachmentStrip({ attachments, disabled, onPreview }: { attachments: Attachments; disabled: boolean; onPreview: (p: PreviewImage) => void }): React.ReactElement | null {
  if (attachments.list.length === 0) return null;
  return (
    <div className="flex flex-wrap gap-2 px-1 pt-1.5">
      {attachments.list.map((a) => (
        <div key={a.key} className="group relative">
          {a.image === null ? (
            <div className="bg-muted text-muted-foreground flex size-16 items-center justify-center rounded-md border" title={t("正在处理 {name}", { name: a.name })}>
              <LoaderCircleIcon className="size-4 animate-spin" />
            </div>
          ) : (
            <button
              type="button"
              className="block overflow-hidden rounded-md border focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
              title={`${a.image.name}\n${previewOf(a.image).detail ?? ""}`}
              onClick={() => { if (a.image !== null) onPreview(previewOf(a.image)); }}
            >
              <img src={a.image.url} alt={a.image.name} className="size-16 object-cover" />
            </button>
          )}
          <button
            type="button"
            aria-label={t("移除图片 {name}", { name: a.name })}
            disabled={disabled}
            className="bg-background hover:bg-muted absolute -top-1.5 -right-1.5 rounded-full border p-0.5 shadow-xs disabled:opacity-50"
            onClick={() => attachments.remove(a.key)}
          >
            <XIcon className="size-3" />
          </button>
        </div>
      ))}
    </div>
  );
}

export function ChatComposer({
  draft,
  onDraftChange,
  attachments,
  placeholder,
  readOnly,
  busy,
  sending,
  sendTitle,
  panelHeight,
  pickers,
  queueWhileBusy = false,
  onSend,
  onInterrupt,
  onRecall,
}: {
  draft: string;
  onDraftChange: (text: string) => void;
  attachments: Attachments;
  placeholder: string;
  /** 已归档 / 已删除：什么都不能做。 */
  readOnly: boolean;
  /** 正在启动或执行：发送键换成中止。 */
  busy: boolean;
  sending: boolean;
  sendTitle: string;
  /** 对话标签的高度（文本框按它定上限）。 */
  panelHeight: number;
  /** 工具行里的模型、思考强度选择。 */
  pickers: React.ReactNode;
  /** 执行中也能发（进收件箱排队）：发送键不让位给中止键，两个并排。 */
  queueWhileBusy?: boolean;
  onSend: () => void;
  onInterrupt: () => void;
  /** 文本框空着时按 ↑：返回上一条指令（没有为 null）。 */
  onRecall: () => string | null;
}): React.ReactElement {
  const taRef = useRef<HTMLTextAreaElement>(null);
  const fileRef = useRef<HTMLInputElement>(null);
  const [expanded, setExpanded] = useState(false);
  const [preview, setPreview] = useState<PreviewImage | null>(null);
  const maxHeight = Math.max(96, Math.round(panelHeight * 0.45));
  const expandedHeight = Math.max(160, Math.round(panelHeight * 0.6));

  // 高度跟着内容走（不依赖 field-sizing，Firefox 也一样）；展开时固定。
  useLayoutEffect(() => {
    const el = taRef.current;
    if (el === null) return;
    if (expanded) {
      el.style.height = `${expandedHeight}px`;
      return;
    }
    el.style.height = "auto";
    el.style.height = `${Math.min(el.scrollHeight + 2, maxHeight)}px`;
  }, [draft, expanded, maxHeight, expandedHeight]);

  const hasContent = draft.trim() !== "" || attachments.list.length > 0;
  const canSend = !readOnly && !sending && hasContent && attachments.pending === 0;

  return (
    <div className="bg-card border-t px-2 pt-2 pb-2 sm:px-3">
      <div
        className={cn(
          "bg-background dark:bg-input/30 border-input flex flex-col rounded-xl border px-2 pt-1 pb-1.5 shadow-xs transition-[color,box-shadow]",
          "focus-within:border-ring focus-within:ring-ring/50 focus-within:ring-[3px]",
          readOnly && "opacity-70",
        )}
      >
        <AttachmentStrip attachments={attachments} disabled={readOnly || sending} onPreview={setPreview} />
        <input
          ref={fileRef}
          type="file"
          accept="image/*"
          multiple
          hidden
          onChange={(e) => {
            if (e.target.files !== null) attachments.add(Array.from(e.target.files));
            e.target.value = "";
          }}
        />
        <Textarea
          ref={taRef}
          value={draft}
          rows={2}
          disabled={readOnly}
          placeholder={placeholder}
          aria-label={t("指令")}
          className="field-sizing-fixed min-h-12 resize-none rounded-none border-0 bg-transparent px-1.5 py-2 text-sm leading-5 shadow-none focus-visible:border-transparent focus-visible:ring-0 dark:bg-transparent"
          onChange={(e) => onDraftChange(e.target.value)}
          onPaste={(e) => {
            const files = Array.from(e.clipboardData.files).filter((f) => f.type.startsWith("image/"));
            if (files.length === 0) return;
            e.preventDefault();
            attachments.add(files);
          }}
          onKeyDown={(e) => {
            if (e.nativeEvent.isComposing || e.keyCode === 229) return;
            if (e.key === "Enter" && !e.shiftKey) {
              e.preventDefault();
              if (canSend && (!busy || queueWhileBusy)) onSend();
              return;
            }
            if (e.key === "Escape" && expanded) {
              e.preventDefault();
              setExpanded(false);
              return;
            }
            if (e.key === "ArrowUp" && draft === "" && attachments.list.length === 0) {
              const prev = onRecall();
              if (prev === null) return;
              e.preventDefault();
              onDraftChange(prev);
              requestAnimationFrame(() => taRef.current?.setSelectionRange(prev.length, prev.length));
            }
          }}
        />
        <div className="flex min-w-0 items-center gap-1 pt-0.5 text-xs">
          <Button
            type="button"
            size="icon-sm"
            variant="ghost"
            className="text-muted-foreground size-7"
            aria-label={t("附加图片")}
            title={t("附加图片（也可以粘贴，或拖进对话里；最多 {n} 张）", { n: api.DEV_CHAT_MAX_IMAGES })}
            disabled={readOnly || sending || attachments.list.length >= api.DEV_CHAT_MAX_IMAGES}
            onClick={() => fileRef.current?.click()}
          >
            <ImagePlusIcon />
          </Button>
          <div className="flex min-w-0 flex-1 items-center gap-1">{pickers}</div>
          <span className="text-muted-foreground hidden shrink-0 pr-1 text-[11px] @2xl:inline">{t("Enter 发送 · Shift+Enter 换行 · 空着时 ↑ 调出上一条")}</span>
          <Button
            type="button"
            size="icon-sm"
            variant="ghost"
            className="text-muted-foreground size-7"
            aria-label={expanded ? t("收起输入框") : t("展开输入框")}
            title={expanded ? t("收起输入框（Esc）") : t("展开输入框，写长指令")}
            aria-pressed={expanded}
            disabled={readOnly}
            onClick={() => {
              setExpanded((v) => !v);
              taRef.current?.focus();
            }}
          >
            {expanded ? <Minimize2Icon /> : <Maximize2Icon />}
          </Button>
          {busy ? (
            <Button type="button" size="icon-sm" variant="outline" className="size-8 rounded-full" aria-label={t("中止")} title={t("中止这一轮")} disabled={readOnly} onClick={onInterrupt}>
              <SquareIcon className="fill-current" />
            </Button>
          ) : null}
          {busy && !queueWhileBusy ? null : (
            <Button
              type="button"
              size="icon-sm"
              className="size-8 rounded-full"
              aria-label={t("发送")}
              title={attachments.pending > 0 ? t("图片还在处理…") : sendTitle}
              disabled={!canSend}
              onClick={onSend}
            >
              {sending ? <LoaderCircleIcon className="animate-spin" /> : <ArrowUpIcon />}
            </Button>
          )}
        </div>
      </div>
      <ImagePreviewDialog image={preview} onClose={() => setPreview(null)} />
    </div>
  );
}
