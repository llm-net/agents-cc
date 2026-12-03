// 开发 / 项目工作空间对话的时间线：把 devchat 事件按种类排成一列——指令右侧气泡（附图在气泡上方，点开看大图）、
// 助手正文走 Markdown（悬停可复制原文）、推理与命令可折叠、文件改动与工具调用各一行、一轮结局作分隔线、
// CLI 进程的起停居中小字；运行中在末尾实时显示这一轮尚未写完的正文（state.partial）。占满标签的整个宽度。
// 主 / 编排对话收件箱里的系统项（notice：决策包、任务通知）取走时落成一张系统卡片，需决定的用告警色、通知用
// 灰底，带任务 #seq。
// 自动滚到底，使用者往上翻时不强拉，右下角给「回到最新」；附图加载完成、输入框长高时贴着底的照样贴底。

import { ArrowDownIcon, BellIcon, CheckIcon, ChevronDownIcon, ChevronRightIcon, CircleAlertIcon, CopyIcon, FileMinusIcon, FilePenIcon, ImageIcon, KeyboardIcon, LoaderCircleIcon, WrenchIcon } from "lucide-react";
import { memo, useCallback, useLayoutEffect, useRef, useState } from "react";

import { Button } from "@/components/ui/button";
import { Markdown } from "@/features/agentchat/markdown";
import * as api from "@/lib/api";
import { cn } from "@/lib/cn";
import { copyText } from "@/lib/clipboard";
import { fmtTime, fmtTimeShort } from "@/lib/format";
import { t, tx } from "@/lib/i18n";

import { fmtBytes } from "./chat-images";
import { noticeKindLabel } from "./devtask-labels";
import type { PreviewImage } from "./image-preview";

/** 离底部多近（px）还算「贴着底」：贴着底才跟着新内容往下滚。 */
const STICK_PX = 48;

function metaNumber(meta: Record<string, unknown> | null, key: string): number | undefined {
  const v = meta?.[key];
  return typeof v === "number" && Number.isFinite(v) ? v : undefined;
}

function fmtDuration(ms: number): string {
  if (ms < 1000) return t("{n} 毫秒", { n: Math.round(ms) });
  if (ms < 60_000) return t("{n} 秒", { n: (ms / 1000).toFixed(1) });
  const s = Math.round(ms / 1000);
  return t("{m} 分 {s} 秒", { m: Math.floor(s / 60), s: s % 60 });
}

function Fold({ summary, children, className }: { summary: React.ReactNode; children: React.ReactNode; className?: string }): React.ReactElement {
  const [open, setOpen] = useState(false);
  return (
    <div className={className}>
      <button type="button" className="text-muted-foreground hover:text-foreground flex w-full min-w-0 items-center gap-1 text-left text-xs" aria-expanded={open} onClick={() => setOpen((v) => !v)}>
        {open ? <ChevronDownIcon className="size-3 shrink-0" /> : <ChevronRightIcon className="size-3 shrink-0" />}
        {summary}
      </button>
      {open ? children : null}
    </div>
  );
}

function CommandEvent({ ev }: { ev: api.DevChatEvent }): React.ReactElement {
  const exit = metaNumber(ev.meta, "exit_code");
  const dur = metaNumber(ev.meta, "duration_ms");
  const truncated = ev.meta?.truncated === true;
  return (
    <Fold
      summary={
        <>
          <span className="text-foreground min-w-0 truncate font-mono" title={ev.title}>$ {ev.title}</span>
          {exit === undefined ? null : (
            <span className={cn("shrink-0 rounded px-1 font-mono text-[10px] leading-4", exit === 0 ? "bg-muted" : "bg-destructive/15 text-destructive")}>
              {t("退出码 {code}", { code: exit })}
            </span>
          )}
          {dur === undefined ? null : <span className="shrink-0">{fmtDuration(dur)}</span>}
        </>
      }
    >
      {ev.body === "" ? (
        <p className="text-muted-foreground mt-1 pl-4 text-xs">{t("没有输出。")}</p>
      ) : (
        <div className="mt-1 pl-4">
          {truncated ? <p className="text-muted-foreground mb-1 text-[11px]">{t("输出过长，只保留末尾")}</p> : null}
          <pre className="bg-muted/60 max-w-full overflow-x-auto rounded-md p-2 font-mono text-xs whitespace-pre-wrap break-words">{ev.body}</pre>
        </div>
      )}
    </Fold>
  );
}

function TurnEvent({ ev }: { ev: api.DevChatEvent }): React.ReactElement {
  const dur = metaNumber(ev.meta, "duration_ms");
  const input = metaNumber(ev.meta, "input_tokens");
  const output = metaNumber(ev.meta, "output_tokens");
  const failed = ev.title === "failed";
  const outcome = ev.title === "completed" ? t("本轮完成") : ev.title === "interrupted" ? t("已中止") : failed ? t("本轮失败") : ev.title;
  const parts = [outcome];
  if (dur !== undefined) parts.push(fmtDuration(dur));
  if (input !== undefined) parts.push(t("输入 {n} tokens", { n: input.toLocaleString() }));
  if (output !== undefined) parts.push(t("输出 {n} tokens", { n: output.toLocaleString() }));
  return (
    <div className="py-1">
      <div className={cn("flex items-center gap-2 text-[11px]", failed ? "text-destructive" : ev.title === "interrupted" ? "text-signal-alert" : "text-muted-foreground")}>
        <span className="bg-border h-px flex-1" />
        <span className="shrink-0">{parts.join(" · ")}</span>
        <span className="bg-border h-px flex-1" />
      </div>
      {failed && ev.body !== "" ? <p className="text-destructive mt-1 text-center text-xs break-words whitespace-pre-wrap">{ev.body}</p> : null}
    </div>
  );
}

/** CLI 进程起止与换模型 / 思考强度的说明文字；没列的原样显示。 */
const SESSION_LABELS: Record<string, () => string> = {
  started: () => t("已启动"),
  resumed: () => t("已续接节点上的会话"),
  closed: () => t("进程已关闭"),
  resume_failed: () => t("续接失败"),
  start_failed: () => t("启动失败"),
  model: () => t("已换模型"),
  model_failed: () => t("所选模型未生效"),
  effort: () => t("已换思考强度"),
  effort_failed: () => t("所选思考强度未生效"),
  reopened: () => t("已重开会话：之后开新的原生会话"),
};

function SessionEvent({ ev }: { ev: api.DevChatEvent }): React.ReactElement {
  const label = SESSION_LABELS[ev.title]?.() ?? ev.title;
  const tone = ev.title === "start_failed" ? "text-destructive" : ev.title === "resume_failed" || ev.title === "model_failed" || ev.title === "effort_failed" ? "text-signal-alert" : "text-muted-foreground";
  return (
    <p className={cn("text-center text-[11px] break-words", tone)}>
      {label}
      {ev.body === "" ? null : ` · ${ev.body}`}
    </p>
  );
}

/** 收件箱里的系统项（决策包、任务通知）被对话取走时的卡片。 */
function NoticeEvent({ ev }: { ev: api.DevChatEvent }): React.ReactElement {
  const decision = ev.meta?.category === "decision";
  const seq = metaNumber(ev.meta, "task_seq");
  const Icon = decision ? CircleAlertIcon : BellIcon;
  return (
    <div className={cn("min-w-0 rounded-lg border px-3 py-2 text-xs", decision ? "border-signal-alert/40 bg-signal-alert/5" : "bg-muted/40")} title={fmtTime(ev.at)}>
      <div className="flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-0.5">
        <Icon className={cn("size-3.5 shrink-0", decision ? "text-signal-alert" : "text-muted-foreground")} />
        <span className="text-foreground font-medium">{noticeKindLabel(ev.title)}</span>
        {seq === undefined ? null : <span className="text-muted-foreground font-mono">#{seq}</span>}
        <span className={cn("rounded px-1 text-[10px] leading-4", decision ? "bg-signal-alert/10 text-signal-alert" : "bg-muted text-muted-foreground")}>
          {decision ? t("需决定") : t("通知")}
        </span>
        <span className="text-muted-foreground ml-auto shrink-0 text-[11px]">{fmtTimeShort(ev.at)}</span>
      </div>
      {ev.body === "" ? null : <p className="text-muted-foreground mt-1 break-words whitespace-pre-wrap">{ev.body}</p>}
    </div>
  );
}

/** 附图缩略图的最大显示尺寸（px）；尺寸已知时按比例先占好位，加载前后版面不跳。 */
const THUMB_W = 240;
const THUMB_H = 180;

function thumbBox(ref: api.DevChatImageRef): React.CSSProperties | undefined {
  if (ref.width === undefined || ref.height === undefined || ref.width <= 0 || ref.height <= 0) return undefined;
  const scale = Math.min(1, THUMB_W / ref.width, THUMB_H / ref.height);
  return { width: Math.max(24, Math.round(ref.width * scale)), height: Math.max(24, Math.round(ref.height * scale)) };
}

function UserEvent({ ev, imageURL, onPreview, onMediaLoad }: {
  ev: api.DevChatEvent;
  imageURL: (id: number) => string;
  onPreview: (p: PreviewImage) => void;
  onMediaLoad: () => void;
}): React.ReactElement {
  const images = api.devChatEventImages(ev);
  return (
    <div className="flex flex-col items-end gap-1.5 pl-[10%]" title={fmtTime(ev.at)}>
      {images.length === 0 ? null : (
        <div className="flex flex-wrap justify-end gap-1.5">
          {images.map((ref, i) => {
            const src = imageURL(ref.id);
            const name = t("图片 {n}", { n: i + 1 });
            const detail = `${ref.width !== undefined && ref.height !== undefined ? `${ref.width} × ${ref.height} · ` : ""}${fmtBytes(ref.bytes)}`;
            return (
              <button
                key={ref.id}
                type="button"
                className="bg-muted/40 overflow-hidden rounded-lg border focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
                style={thumbBox(ref)}
                title={`${name} · ${detail}`}
                onClick={() => onPreview({ src, name, detail })}
              >
                <img src={src} alt={name} loading="lazy" className={cn("block size-full object-cover", thumbBox(ref) === undefined && "h-36 w-auto max-w-60")} onLoad={onMediaLoad} />
              </button>
            );
          })}
        </div>
      )}
      {ev.body === "" ? (
        images.length === 0 ? null : (
          <span className="text-muted-foreground flex items-center gap-1 text-[11px]">
            <ImageIcon className="size-3" />
            {t("只发了图片")}
          </span>
        )
      ) : (
        <div className="bg-primary text-primary-foreground max-w-full rounded-2xl rounded-br-md px-3.5 py-2 text-sm break-words whitespace-pre-wrap">{ev.body}</div>
      )}
    </div>
  );
}

function AssistantEvent({ ev }: { ev: api.DevChatEvent }): React.ReactElement {
  const [copied, setCopied] = useState(false);
  return (
    <div className="group/msg relative min-w-0">
      <Markdown text={ev.body} className="text-sm" />
      <div className="text-muted-foreground mt-0.5 flex h-5 items-center gap-2 text-[11px] opacity-0 transition-opacity group-hover/msg:opacity-100 focus-within:opacity-100">
        <button
          type="button"
          className="hover:text-foreground flex items-center gap-1"
          aria-label={t("复制这段回复")}
          onClick={() => {
            void copyText(ev.body).then((ok) => {
              if (!ok) return;
              setCopied(true);
              window.setTimeout(() => setCopied(false), 1500);
            });
          }}
        >
          {copied ? <CheckIcon className="size-3" /> : <CopyIcon className="size-3" />}
          {copied ? t("已复制") : t("复制")}
        </button>
        <span title={fmtTime(ev.at)}>{fmtTimeShort(ev.at)}</span>
      </div>
    </div>
  );
}

// 流式输出时 partial 每秒变几次：行按事件对象记忆，已落定的事件（尤其是要解析 Markdown 的回复）不跟着重渲染。
// 调用方传进来的回调须是稳定的。
const EventRow = memo(function EventRow({ ev, imageURL, onPreview, onMediaLoad }: {
  ev: api.DevChatEvent;
  imageURL: (id: number) => string;
  onPreview: (p: PreviewImage) => void;
  onMediaLoad: () => void;
}): React.ReactElement | null {
  switch (ev.kind) {
    case "user":
      return <UserEvent ev={ev} imageURL={imageURL} onPreview={onPreview} onMediaLoad={onMediaLoad} />;
    case "assistant":
      return <AssistantEvent ev={ev} />;
    case "reasoning":
      return (
        <Fold summary={<span className="min-w-0 truncate italic">{t("推理")}{ev.body === "" ? "" : ` · ${ev.body.split("\n")[0] ?? ""}`}</span>}>
          <p className="text-muted-foreground mt-1 border-l-2 pl-3 text-xs break-words whitespace-pre-wrap italic">{ev.body}</p>
        </Fold>
      );
    case "command":
      return <CommandEvent ev={ev} />;
    case "file": {
      const del = ev.meta?.action === "delete";
      const Icon = del ? FileMinusIcon : FilePenIcon;
      return (
        <p className="text-muted-foreground flex min-w-0 items-center gap-1.5 text-xs">
          <Icon className="size-3.5 shrink-0" />
          <span className="shrink-0">{del ? t("删除") : t("写入")}</span>
          <span className="text-foreground min-w-0 truncate font-mono" title={ev.title}>{ev.title}</span>
        </p>
      );
    }
    case "tool":
      return (
        <p className="text-muted-foreground flex min-w-0 items-center gap-1.5 text-xs">
          <WrenchIcon className="size-3.5 shrink-0" />
          <span className="text-foreground shrink-0 font-mono">{ev.title}</span>
          {ev.body === "" ? null : <span className="min-w-0 truncate font-mono" title={ev.body}>{ev.body}</span>}
        </p>
      );
    case "turn":
      return <TurnEvent ev={ev} />;
    case "session":
      return <SessionEvent ev={ev} />;
    case "notice":
      return <NoticeEvent ev={ev} />;
    default:
      return null;
  }
});

/** 时间线空着时的标题与说明；缺省是普通对话的那段。 */
export interface TimelineIntro {
  title: string;
  body: string;
}

function EmptyState({ toolLabel, intro }: { toolLabel: string; intro: TimelineIntro | undefined }): React.ReactElement {
  return (
    <div className="text-muted-foreground flex flex-1 flex-col items-center justify-center gap-3 py-10 text-center text-sm">
      <p className="text-foreground text-base font-medium">{intro?.title ?? t("和 {tool} 开始对话", { tool: toolLabel })}</p>
      <p className="max-w-md">{intro?.body ?? t("指令在工作节点的工作空间目录里执行，与终端里运行同一个工具、同一份配置与登录；文件与 Git 面板随改动刷新。")}</p>
      <ul className="flex flex-col gap-1 text-xs">
        <li className="flex items-center justify-center gap-1.5">
          <KeyboardIcon className="size-3.5" />
          {tx("<k>Enter</k> 发送，<k>Shift+Enter</k> 换行", { k: (s) => <kbd className="bg-muted rounded border px-1 font-mono text-[10px]">{s}</kbd> })}
        </li>
        <li className="flex items-center justify-center gap-1.5">
          <ImageIcon className="size-3.5" />
          {t("截图可以直接粘贴，图片也可以拖进来")}
        </li>
      </ul>
    </div>
  );
}

export function ChatTimeline({ events, state, active, toolLabel, intro, imageURL, onPreview }: {
  events: api.DevChatEvent[];
  state: api.DevChatState | null;
  /** 标签从后台切回前台时，贴着底的照样贴底（隐藏期间量不出高度）。 */
  active: boolean;
  toolLabel: string;
  /** 时间线空着时的说明（角色对话各有一段）；缺省是普通对话的。 */
  intro?: TimelineIntro | undefined;
  /** 附图的地址（稳定的回调）。 */
  imageURL: (id: number) => string;
  /** 稳定的回调。 */
  onPreview: (p: PreviewImage) => void;
}): React.ReactElement {
  const boxRef = useRef<HTMLDivElement>(null);
  const stickRef = useRef(true);
  /** 上一次滚动事件时的 scrollTop：据它分辨往上翻还是往下滚。 */
  const lastTopRef = useRef(0);
  const [atBottom, setAtBottom] = useState(true);
  const busy = state !== null && state.status !== "idle";
  const partial = busy ? (state?.partial ?? "") : "";

  const toBottom = useCallback((smooth: boolean) => {
    const box = boxRef.current;
    if (box === null) return;
    box.scrollTo({ top: box.scrollHeight, behavior: smooth ? "smooth" : "auto" });
  }, []);

  // 新内容到了（或标签切回来）：贴着底就滚到底。
  useLayoutEffect(() => {
    if (!active || !stickRef.current) return;
    toBottom(false);
  }, [events, partial, busy, active, toBottom]);

  // 附图加载完才知道高度（尺寸未知的那些）：贴着底就再贴一次。
  const onMediaLoad = useCallback(() => {
    if (stickRef.current) toBottom(false);
  }, [toBottom]);

  // 可视高度变了（输入框长高、附图进盒子、展开输入框、拖动分隔条）：贴着底的照样贴底。改变高度不触发
  // scroll 事件，贴底与否按变之前的判定。
  useLayoutEffect(() => {
    const box = boxRef.current;
    if (box === null) return;
    let last = box.clientHeight;
    const ro = new ResizeObserver(() => {
      const h = box.clientHeight;
      if (h === last || h === 0) return;
      last = h;
      if (stickRef.current) box.scrollTop = box.scrollHeight;
    });
    ro.observe(box);
    return () => ro.disconnect();
  }, []);

  return (
    <div className="relative flex min-h-0 flex-1 flex-col">
      <div
        ref={boxRef}
        className="flex min-h-0 flex-1 flex-col overflow-y-auto px-3 py-4 sm:px-5"
        onScroll={(e) => {
          // 只有往上翻（scrollTop 变小）才算离开底部：贴底自己触发的滚动、平滑滚回底部途中的滚动都是往下的，
          // 其间可视高度又变小时离底部会暂时超过阈值，那时补贴一次，不当成使用者翻走了。
          const box = e.currentTarget;
          const gap = box.scrollHeight - box.scrollTop - box.clientHeight;
          let stick = stickRef.current;
          if (gap < STICK_PX) stick = true;
          else if (box.scrollTop < lastTopRef.current - 1) stick = false;
          lastTopRef.current = box.scrollTop;
          if (stick && gap >= STICK_PX) box.scrollTop = box.scrollHeight;
          stickRef.current = stick;
          setAtBottom(stick);
        }}
      >
        {events.length === 0 && !busy ? (
          <EmptyState toolLabel={toolLabel} intro={intro} />
        ) : (
          <div className="flex w-full min-w-0 flex-col gap-3">
            {events.map((ev) => (
              <EventRow key={ev.id} ev={ev} imageURL={imageURL} onPreview={onPreview} onMediaLoad={onMediaLoad} />
            ))}
            {busy ? (
              partial !== "" ? (
                <div className="opacity-90">
                  <Markdown text={partial} className="text-sm" />
                  <LoaderCircleIcon className="text-muted-foreground mt-1 size-3.5 animate-spin" />
                </div>
              ) : (
                <p className="text-muted-foreground flex items-center gap-1.5 text-xs">
                  <LoaderCircleIcon className="size-3.5 animate-spin" />
                  {state?.status === "starting" ? t("正在节点上启动…") : t("执行中…")}
                </p>
              )
            ) : null}
          </div>
        )}
      </div>
      {atBottom ? null : (
        <Button
          size="xs"
          variant="outline"
          className="bg-background/95 absolute right-4 bottom-3 z-10 rounded-full shadow-md"
          onClick={() => {
            stickRef.current = true;
            setAtBottom(true);
            toBottom(true);
          }}
        >
          <ArrowDownIcon />
          {busy ? t("回到最新（正在输出）") : t("回到最新")}
        </Button>
      )}
    </div>
  );
}
