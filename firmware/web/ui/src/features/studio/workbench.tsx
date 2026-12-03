// 创作工作空间的工作台（/workspace?id=<id>，kind = studio）：
//   - 左列对话列表（一个工作空间可开多个对话；新建时选引擎（工作节点上的 Codex / Claude Code / Grok）、
//     API 密钥、模型、推理档位，之后不改，new-chat.tsx，缺省沿用最近一个对话的选择；对话框里标出这个
//     空间启用的生成模型里这把密钥能用的那些）。对话可归档：会话结束，之后只能查看、不能再下指令，收在
//     列表末尾的「已归档」一组里。设备上的存量空间不能对话（读数 chats_enabled），只能管理文件；
//   - 中列对话：时间线（指令、回复、推理摘要、工具调用、生成记录（同一条指令里连着出的候选收成一组，
//     带结果缩略图）、文件变更、工作节点上跑过的命令、会话边界）+ 队列 + 底部输入框。输入框的草稿按
//     对话分开记在 sessionStorage；贴图、附件按钮与拖到对话里的文件都先上传进素材库（图像 / 视频 / 音频
//     进 media/，文本进 docs/），再把路径填进草稿——智能体按路径看图、拿它当参考图或首帧；素材库里的
//     「引用到指令」与把格子拖进对话同样填路径；
//   - 右列素材库（features/studio/files-panel.tsx）：按 media/ docs/ agent/ 三个子目录分页，上传
//     素材、看生成结果与文档。窄屏（< lg）时对话与素材库用顶部的切换条二选一。
// 读数：进页取一次整份（工作空间、能否对话、对话列表、目录），切到某个对话再取它的时间线，之后
// 按会话 revision 陪等（零轮询例外）；陪等带回生成 / 文件 / 命令事件时重取目录（节流约 1 秒，智能体连跑
// 命令时不至于每条都对账一次）；页面补好的预览图就地标记，不重取。对话 id 在查询串 `?chat=`。与
// Agent远控页一样不走 PageContainer 的整页滚动：三列各自滚动。流式回复每来一段都会刷新读数，所以时间线
// 的每行、素材库都是 memo 组件，只有变了的那部分重画。

import { ArrowDownIcon, CheckIcon, CopyIcon, LoaderCircle, Plus, SquareIcon } from "lucide-react";
import { memo, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import { SegTabs } from "@/features/access/access";
import { ChatList, Collapsible, Composer, Markdown, OutputBlock, chatTitle, exitTone, mergeEvents, parseMeta, runStatusLabel, sessionLabel } from "@/features/agentchat/shared";
import { FilesPanel, GeneratedThumb, STUDIO_PATH_MIME, dragHasFiles, fmtBytes, uploadStudioFiles } from "@/features/studio/files-panel";
import { StudioNewChatDialog } from "@/features/studio/new-chat";
import * as api from "@/lib/api";
import { copyText } from "@/lib/clipboard";
import { cn } from "@/lib/cn";
import { useConfirm } from "@/lib/confirm";
import { fmtTime, fmtTimeSeconds } from "@/lib/format";
import { t } from "@/lib/i18n";
import { Link, navigate } from "@/lib/router";

// ---- 草稿：按对话记在 sessionStorage（刷新不丢，切对话不串） ----

function draftKey(chatId: string): string {
  return `llmgate.studio.draft.${chatId}`;
}

function readDraft(chatId: string): string {
  try {
    return window.sessionStorage.getItem(draftKey(chatId)) ?? "";
  } catch {
    return "";
  }
}

function writeDraft(chatId: string, text: string): void {
  try {
    if (text === "") window.sessionStorage.removeItem(draftKey(chatId));
    else window.sessionStorage.setItem(draftKey(chatId), text);
  } catch {
    // 私密窗口等拿不到 sessionStorage：不记就是了。
  }
}

/** 把一个路径接到草稿末尾（前后各留一个空格）。 */
function appendPath(draft: string, path: string): string {
  if (draft === "") return path + " ";
  return (/\s$/.test(draft) ? draft : draft + " ") + path + " ";
}

// ---- 时间线 ----

/** 耗时：一分钟以内按秒（十秒以内带一位小数），以上按「分 秒」。 */
function fmtDur(ms: number): string {
  const s = ms / 1000;
  if (s < 10) return `${s.toFixed(1)}s`;
  if (s < 60) return `${Math.round(s)}s`;
  const m = Math.floor(s / 60);
  return `${m}m${String(Math.round(s - m * 60)).padStart(2, "0")}s`;
}

function toolLabel(name: string): string {
  switch (name) {
    case "view_image":
      return t("查看图像");
    case "read_text":
      return t("读取文本");
    case "list_files":
      return t("列目录");
    case "Read":
      return t("读取文件");
    case "Glob":
      return t("查找文件");
    case "Grep":
      return t("搜索内容");
    default:
      return name;
  }
}

function fileActionLabel(action: unknown): string {
  switch (action) {
    case "write":
      return t("写入文件");
    case "delete":
      return t("删除文件");
    case "rename":
      return t("改名");
    default:
      return t("文件变更");
  }
}

function AssistantEvent({ ev, time }: { ev: api.StudioEvent; time: React.ReactNode }): React.ReactElement {
  const [copied, setCopied] = useState(false);
  return (
    <div className="group/msg max-w-[92%]">
      <Markdown text={ev.body ?? ""} />
      <div className="mt-0.5 flex h-5 items-center gap-2">
        {time}
        <button
          type="button"
          className="text-muted-foreground hover:text-foreground flex items-center gap-1 text-[10px] opacity-0 transition-opacity group-hover/msg:opacity-100 focus:opacity-100 pointer-coarse:opacity-100"
          aria-label={t("复制这段回复")}
          onClick={() => {
            void copyText(ev.body ?? "").then((ok) => {
              if (!ok) return;
              setCopied(true);
              window.setTimeout(() => setCopied(false), 1500);
            });
          }}
        >
          {copied ? <CheckIcon className="size-3" /> : <CopyIcon className="size-3" />}
          {copied ? t("已复制") : t("复制")}
        </button>
      </div>
    </div>
  );
}

/** 长提示词收成三行，点开看全文。 */
function PromptText({ text }: { text: string }): React.ReactElement {
  const [open, setOpen] = useState(false);
  const long = text.length > 240 || text.split("\n").length > 3;
  return (
    <div className="mt-1">
      <p className={cn("text-muted-foreground text-xs whitespace-pre-wrap", long && !open && "line-clamp-3")}>{text}</p>
      {long ? (
        <button type="button" className="text-muted-foreground hover:text-foreground text-[10px] underline-offset-2 hover:underline" onClick={() => setOpen((v) => !v)}>
          {open ? t("收起") : t("展开全文")}
        </button>
      ) : null}
    </div>
  );
}

/**
 * 生成记录：一条指令里连着落成的同一提示词的几个结果（count > 1 的候选）收成一张卡片，提示词只写一次，
 * 结果并排；失败的逐个写原因。
 */
const GenerateGroup = memo(function GenerateGroup({ wsId, events, files, onOpenFile }: { wsId: string; events: api.StudioEvent[]; files: Map<string, api.StudioFile>; onOpenFile: (name: string) => void }): React.ReactElement {
  const first = events[0];
  const meta = parseMeta(first?.meta);
  const provider = typeof meta["provider"] === "string" ? (meta["provider"] as string) : "";
  const model = typeof meta["model"] === "string" ? (meta["model"] as string) : "";
  const kindLabel = meta["kind"] === "video" ? t("生成视频") : t("生成图像");
  const items = events.map((ev) => {
    const m = parseMeta(ev.meta);
    return { ev, failed: m["status"] !== "succeeded", error: typeof m["error"] === "string" ? (m["error"] as string) : "", bytes: typeof m["bytes"] === "number" ? (m["bytes"] as number) : 0 };
  });
  const failed = items.filter((it) => it.failed).length;
  const allFailed = failed === items.length;
  const duration = Math.max(0, ...events.map((ev) => ev.duration_ms ?? 0));
  const last = events[events.length - 1];
  return (
    <div className={cn("max-w-[92%] rounded-md border px-3 py-2", allFailed && "border-signal-alert/50")}>
      <div className="flex flex-wrap items-center gap-2 text-xs">
        <Badge variant="outline" className={allFailed ? "text-signal-alert" : "text-signal-ok"}>
          {allFailed ? t("{kind}失败", { kind: kindLabel }) : items.length > 1 ? t("{kind} × {n}", { kind: kindLabel, n: items.length - failed }) : kindLabel}
        </Badge>
        {failed > 0 && !allFailed ? <Badge variant="outline" className="text-signal-alert">{t("{n} 个失败", { n: failed })}</Badge> : null}
        {provider !== "" ? <span className="text-muted-foreground font-mono">{provider} / {model}</span> : null}
        {duration > 0 ? <span className="text-muted-foreground text-[10px]">{fmtDur(duration)}</span> : null}
        {last !== undefined ? <span className="text-muted-foreground shrink-0 text-[10px] tabular-nums">{fmtTimeSeconds(last.at)}</span> : null}
      </div>
      {first?.body !== undefined && first.body !== "" ? <PromptText text={first.body} /> : null}
      <div className="mt-2 flex flex-wrap gap-2">
        {items.map(({ ev, failed: bad, error, bytes }) =>
          bad ? (
            <p key={ev.id} className="text-signal-alert w-full text-xs">{error !== "" ? error : t("生成失败")}</p>
          ) : (
            <div key={ev.id} className="flex max-w-48 flex-col gap-1">
              <GeneratedThumb wsId={wsId} name={ev.title ?? ""} file={files.get(ev.title ?? "")} onOpen={onOpenFile} />
              <button type="button" className="truncate text-left font-mono text-[11px] underline-offset-2 hover:underline" title={ev.title} onClick={() => onOpenFile(ev.title ?? "")}>
                {ev.title}
              </button>
              {bytes > 0 ? <span className="text-muted-foreground -mt-1 text-[10px]">{fmtBytes(bytes)}</span> : null}
            </div>
          ),
        )}
      </div>
    </div>
  );
});

const EventRow = memo(function EventRow({ ev, onOpenFile }: { ev: api.StudioEvent; onOpenFile: (name: string) => void }): React.ReactElement | null {
  const meta = parseMeta(ev.meta);
  const time = <span className="text-muted-foreground shrink-0 text-[10px] tabular-nums">{fmtTimeSeconds(ev.at)}</span>;
  switch (ev.kind) {
    case "user": {
      const images = typeof meta["images"] === "number" ? (meta["images"] as number) : 0;
      return (
        <div className="flex justify-end">
          <div className="bg-primary/10 max-w-[85%] rounded-2xl rounded-br-sm px-3 py-2">
            <p className="text-sm break-words whitespace-pre-wrap">{ev.body}</p>
            <div className="mt-1 flex items-center justify-end gap-2">
              {images > 0 ? <span className="text-muted-foreground text-[10px]">{t("{n} 张图片", { n: images })}</span> : null}
              {time}
            </div>
          </div>
        </div>
      );
    }
    case "assistant":
      return <AssistantEvent ev={ev} time={time} />;
    case "reasoning":
      return (
        <div className="max-w-[92%]">
          <Collapsible summary={t("推理摘要")}>
            <p className="text-muted-foreground mt-1 text-xs whitespace-pre-wrap">{ev.body}</p>
          </Collapsible>
        </div>
      );
    case "tool":
      return (
        <div className="text-muted-foreground flex flex-wrap items-center gap-2 text-xs">
          <Badge variant="outline">{toolLabel(ev.title ?? "")}</Badge>
          {ev.body !== undefined && ev.body !== "" ? (
            <button type="button" className="hover:text-foreground font-mono break-all underline-offset-2 hover:underline" onClick={() => onOpenFile(ev.body ?? "")}>
              {ev.body}
            </button>
          ) : null}
          {time}
        </div>
      );
    case "file": {
      const bytes = typeof meta["bytes"] === "number" ? (meta["bytes"] as number) : 0;
      const from = typeof meta["from"] === "string" ? (meta["from"] as string) : "";
      return (
        <div className="max-w-[92%] rounded-md border border-dashed px-3 py-2">
          <div className="flex flex-wrap items-center gap-2 text-xs">
            <span>{fileActionLabel(meta["action"])}</span>
            {from !== "" ? <code className="text-muted-foreground font-mono break-all">{from} →</code> : null}
            <button type="button" className="font-mono break-all underline-offset-2 hover:underline" onClick={() => onOpenFile(ev.title ?? "")}>
              {ev.title}
            </button>
            {bytes > 0 ? <span className="text-muted-foreground text-[10px]">{fmtBytes(bytes)}</span> : null}
            {meta["append"] === true ? <Badge variant="outline">{t("追加")}</Badge> : null}
            {time}
          </div>
          {ev.body !== undefined && ev.body !== "" ? (
            <Collapsible summary={t("内容")}>
              <OutputBlock text={ev.body} />
            </Collapsible>
          ) : null}
        </div>
      );
    }
    case "command": {
      const truncated = meta["truncated"] === true;
      const failed = meta["error"] === true;
      const exit = typeof meta["exit_code"] === "number" ? (meta["exit_code"] as number) : undefined;
      return (
        <div className="max-w-[92%] rounded-md border px-3 py-2">
          <div className="flex flex-wrap items-center gap-2">
            <code className="font-mono text-xs break-all">$ {ev.title}</code>
            {failed ? (
              <Badge variant="outline" className="text-signal-alert">{t("未能执行")}</Badge>
            ) : (
              <Badge variant="outline" className={exitTone(exit)}>exit {exit ?? "?"}</Badge>
            )}
            {ev.duration_ms !== undefined && ev.duration_ms > 0 ? <span className="text-muted-foreground text-[10px]">{fmtDur(ev.duration_ms)}</span> : null}
            {time}
          </div>
          {ev.body !== undefined && ev.body !== "" ? (
            <Collapsible summary={truncated ? t("输出（已截断）") : t("输出")} defaultOpen={failed || (exit !== undefined && exit !== 0)}>
              <OutputBlock text={ev.body} />
            </Collapsible>
          ) : (
            <p className="text-muted-foreground mt-1 text-[10px]">{t("（无输出）")}</p>
          )}
        </div>
      );
    }
    case "run":
      return (
        <div className="flex items-center gap-2 text-xs">
          <Badge variant="outline" className={ev.title === "failed" ? "text-signal-alert" : ""}>
            {ev.title === "failed" ? t("指令失败") : ev.title === "cancelled" ? t("指令已取消") : runStatusLabel(ev.title as api.AgentRunStatus)}
          </Badge>
          <span className="text-muted-foreground">{ev.reason ?? ev.body}</span>
          {time}
        </div>
      );
    case "session":
      return (
        <div className="text-muted-foreground flex items-center gap-2 text-[11px]">
          <span className="bg-border h-px flex-1" />
          <span>
            {ev.title === "started"
              ? t("会话开始 · {engine}", { engine: ev.body ?? "" })
              : ev.title === "media_updated"
                ? t("媒体生成能力有变化，已告知智能体")
                : t("会话结束 · {reason}", { reason: ev.reason ?? ev.body ?? "" })}
          </span>
          {time}
          <span className="bg-border h-px flex-1" />
        </div>
      );
    case "error":
      return <p className="text-signal-alert text-xs">{ev.reason ?? ev.body}</p>;
    default:
      return null;
  }
});

type TimelineItem = { key: number; ev: api.StudioEvent } | { key: number; group: api.StudioEvent[] };

/** 同一条指令里连着的、同一提示词的生成记录收成一组（count > 1 的候选一张卡片）。 */
function timelineItems(events: api.StudioEvent[]): TimelineItem[] {
  const out: TimelineItem[] = [];
  for (const ev of events) {
    const last = out[out.length - 1];
    if (ev.kind === "generate" && last !== undefined && "group" in last) {
      const head = last.group[0];
      if (head !== undefined && head.run_id === ev.run_id && head.body === ev.body) {
        last.group = [...last.group, ev];
        continue;
      }
    }
    out.push(ev.kind === "generate" ? { key: ev.id, group: [ev] } : { key: ev.id, ev });
  }
  return out;
}

/** 执行中的那条：流式回复、此刻在做什么与已用时（本地每秒走一下，不另发请求）。 */
function LiveStatus({ state }: { state: api.StudioSessionState }): React.ReactElement {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const id = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(id);
  }, []);
  const started = state.current?.started_at;
  const elapsed = started !== undefined ? now - new Date(started).getTime() : 0;
  return (
    <div className="max-w-[92%] space-y-1">
      {state.live !== undefined && state.live.text !== "" ? <Markdown text={state.live.text} /> : null}
      <p className="text-muted-foreground flex items-center gap-2 text-xs">
        <LoaderCircle className="size-3 shrink-0 animate-spin" />
        <span className="min-w-0 truncate">
          {state.status === "waiting"
            ? t("等待设备上其它任务让出执行槽…")
            : state.status === "starting"
              ? t("正在启动引擎会话…")
              : state.live?.activity !== undefined && state.live.activity !== ""
                ? state.live.activity
                : t("智能体正在处理…")}
        </span>
        {elapsed >= 1000 ? <span className="shrink-0 text-[10px] tabular-nums">{fmtDur(elapsed)}</span> : null}
      </p>
    </div>
  );
}

// ---- 工作台 ----

const FILE_EVENT_KINDS: api.StudioEventKind[] = ["generate", "file", "command"];
/** 事件带出的目录重取的节流间隔。 */
const RELOAD_THROTTLE_MS = 1000;

export function StudioWorkbench({ ws, chatParam }: { ws: api.Workspace; chatParam: string | null }): React.ReactElement {
  const wsId = ws.id;
  const confirm = useConfirm();
  const [page, setPage] = useState<api.StudioPage | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [files, setFiles] = useState<api.StudioFile[]>([]);
  const [filesLoading, setFilesLoading] = useState(false);
  const [filesError, setFilesError] = useState<string | null>(null);
  const [chat, setChat] = useState<api.StudioChat | null>(null);
  const [chatError, setChatError] = useState<string | null>(null);
  const [events, setEvents] = useState<api.StudioEvent[]>([]);
  const [state, setState] = useState<api.StudioSessionState | null>(null);
  const [exhausted, setExhausted] = useState(false);
  const [creating, setCreating] = useState(false);
  const [drafts, setDrafts] = useState<Record<string, string>>({});
  const [openFile, setOpenFile] = useState<string | null>(null);
  const [atBottom, setAtBottom] = useState(true);
  const [uploading, setUploading] = useState<string | null>(null);
  const [pane, setPane] = useState<"chat" | "files">("chat");
  const [chatDragging, setChatDragging] = useState(false);
  const scrollRef = useRef<HTMLDivElement>(null);
  const contentRef = useRef<HTMLDivElement>(null);
  const textareaRef = useRef<HTMLTextAreaElement>(null);
  const stickRef = useRef(true);
  const filesRequest = useRef(0);
  const reloadTimer = useRef<number | null>(null);
  const olderBusy = useRef(false);
  const chatDragDepth = useRef(0);
  const filesRef = useRef(files);
  const draftsRef = useRef(drafts);
  const activeRef = useRef<string | null>(null);
  useEffect(() => {
    filesRef.current = files;
    draftsRef.current = drafts;
  }, [files, drafts]);

  useEffect(
    () => () => {
      filesRequest.current++;
      if (reloadTimer.current !== null) window.clearTimeout(reloadTimer.current);
      reloadTimer.current = null;
    },
    [wsId],
  );

  const selectChat = useCallback(
    (id: string | null) => {
      navigate("/workspace", { search: id === null ? `?id=${wsId}` : `?id=${wsId}&chat=${id}` });
    },
    [wsId],
  );

  // 立即重取目录（管理员的上传 / 改名 / 删除之后）；回的 Promise 在新清单落进状态后兑现。
  const reloadFiles = useCallback((): Promise<void> => {
    const request = ++filesRequest.current;
    setFilesLoading(true);
    return api.listStudioFiles(wsId).then(
      (r) => {
        if (request !== filesRequest.current) return;
        setFiles(r.files);
        setFilesError(null);
        setFilesLoading(false);
      },
      (err: unknown) => {
        if (request !== filesRequest.current) return;
        setFilesLoading(false);
        setFilesError(api.errorMessage(err));
      },
    );
  }, [wsId]);

  // 事件带出的重取：节流，一秒内连着来的只取一次（主机上一次对账是三条 SSH）。
  const reloadFilesSoon = useCallback(() => {
    if (reloadTimer.current !== null) return;
    reloadTimer.current = window.setTimeout(() => {
      reloadTimer.current = null;
      void reloadFiles();
    }, RELOAD_THROTTLE_MS);
  }, [reloadFiles]);

  // 页面补好了一张预览图：就地标上，不重取清单。
  const markThumb = useCallback((name: string) => {
    setFiles((cur) => cur.map((f) => (f.name === name && !f.has_thumb ? { ...f, has_thumb: true } : f)));
  }, []);

  // 进页读一次整份。
  useEffect(() => {
    let alive = true;
    setPage(null);
    setError(null);
    api.getStudio(wsId).then(
      (p) => {
        if (!alive) return;
        setPage(p);
        setFiles(p.files);
        setFilesError(p.files_error ?? null);
      },
      (err: unknown) => {
        if (alive) setError(api.errorMessage(err));
      },
    );
    return () => {
      alive = false;
    };
  }, [wsId]);

  // 没点名对话时落在最近活动的那个进行中的对话上；全都归档了才落到归档的。
  const activeChatId = chatParam !== null && chatParam !== "" ? chatParam : ((page?.chats.find((c) => c.archived_at === undefined) ?? page?.chats[0])?.id ?? null);
  useEffect(() => {
    activeRef.current = activeChatId;
  }, [activeChatId]);

  // 切到某个对话：取它的时间线，然后陪等。
  useEffect(() => {
    setChat(null);
    setChatError(null);
    setEvents([]);
    setState(null);
    setExhausted(false);
    setAtBottom(true);
    if (activeChatId === null) return;
    const chatId = activeChatId;
    const ctrl = new AbortController();
    let alive = true;
    api.getStudioChat(wsId, chatId).then(
      (p) => {
        if (!alive) return;
        setChat(p.chat);
        setEvents(p.events);
        setState(p.state);
        setExhausted(p.events.length < 200);
        stickRef.current = true;
        let revision = p.state.revision;
        let after = p.events.length > 0 ? (p.events[p.events.length - 1]?.id ?? 0) : 0;
        const loop = async () => {
          while (alive) {
            try {
              const r = await api.waitStudio(wsId, chatId, revision, after, ctrl.signal);
              if (!alive) return;
              revision = r.state.revision;
              setState(r.state);
              if (r.events.length > 0) {
                after = r.events[r.events.length - 1]?.id ?? after;
                setEvents((cur) => mergeEvents(cur, r.events));
                if (r.events.some((e) => FILE_EVENT_KINDS.includes(e.kind))) reloadFilesSoon();
                const firstUser = r.events.find((e) => e.kind === "user");
                if (firstUser !== undefined) {
                  setPage((cur) =>
                    cur === null
                      ? cur
                      : { ...cur, chats: cur.chats.map((c) => (c.id === chatId && c.title === "" ? { ...c, title: (firstUser.body ?? "").split("\n")[0]?.trim().slice(0, 40) ?? "" } : c)) },
                  );
                }
              }
            } catch (err) {
              if (!alive || (err instanceof DOMException && err.name === "AbortError")) return;
              if (err instanceof api.ApiError && err.status === 404) {
                setChatError(t("这个对话已不存在。"));
                return;
              }
              await new Promise((res) => setTimeout(res, 2000));
            }
          }
        };
        void loop();
      },
      (err: unknown) => {
        if (alive) setChatError(api.errorMessage(err));
      },
    );
    return () => {
      alive = false;
      ctrl.abort();
    };
  }, [wsId, activeChatId, reloadFilesSoon]);

  // 会话读数同步到对话头与列表里的状态（只在状态真变了时改，流式片段不牵动列表）。
  const liveStatus = state?.status;
  const liveBusy = state !== null && (state.current !== undefined || state.queue.length > 0);
  const liveChatId = state?.chat_id;
  useEffect(() => {
    if (liveChatId === undefined || liveStatus === undefined) return;
    setChat((cur) => (cur === null || cur.id !== liveChatId || (cur.status === liveStatus && cur.busy === liveBusy) ? cur : { ...cur, status: liveStatus, busy: liveBusy }));
    setPage((cur) => {
      if (cur === null) return cur;
      const row = cur.chats.find((c) => c.id === liveChatId);
      if (row === undefined || (row.status === liveStatus && row.busy === liveBusy)) return cur;
      return { ...cur, chats: cur.chats.map((c) => (c.id === liveChatId ? { ...c, status: liveStatus, busy: liveBusy } : c)) };
    });
  }, [liveChatId, liveStatus, liveBusy]);

  // 打开着的文件被删了（智能体删的、改名挪走的）：收起大图，免得同名文件再出现时自己弹出来。
  const prevNames = useRef<Set<string>>(new Set());
  useEffect(() => {
    const names = new Set(files.map((f) => f.name));
    if (openFile !== null && prevNames.current.has(openFile) && !names.has(openFile)) setOpenFile(null);
    prevNames.current = names;
  }, [files, openFile]);

  // 贴底：新事件、流式片段与图片加载撑高内容时保持在最新处；往上翻过就不动，出一个「回到最新」。
  useEffect(() => {
    const el = scrollRef.current;
    if (el !== null && stickRef.current) el.scrollTop = el.scrollHeight;
  }, [events, state?.live?.text, state?.live?.activity, state?.status]);
  useEffect(() => {
    const content = contentRef.current;
    const el = scrollRef.current;
    if (content === null || el === null || typeof ResizeObserver === "undefined") return;
    const ro = new ResizeObserver(() => {
      if (stickRef.current) el.scrollTop = el.scrollHeight;
    });
    ro.observe(content);
    return () => ro.disconnect();
  }, [chat?.id]);

  const loadOlder = useCallback(async () => {
    const chatId = activeChatId;
    if (events.length === 0 || chatId === null || olderBusy.current) return;
    olderBusy.current = true;
    try {
      const r = await api.getStudioChatEvents(wsId, chatId, { before: events[0]?.id ?? 0, limit: 200 });
      if (activeRef.current !== chatId) return;
      if (r.events.length < 200) setExhausted(true);
      setEvents((cur) => mergeEvents(cur, r.events));
    } catch (err) {
      toast.error(api.errorMessage(err));
    } finally {
      olderBusy.current = false;
    }
  }, [events, wsId, activeChatId]);

  const deleteChat = useCallback(
    (target: api.StudioChat) => {
      void confirm({
        title: t("删除对话「{title}」？", { title: chatTitle(target) }),
        body: t("正在执行的指令会被中止，排队中的全部取消，引擎进程关闭；对话里的指令与回复删除。素材库里的文件保留。"),
        confirmText: t("删除"),
        danger: true,
      }).then((ok) => {
        if (!ok) return;
        api.deleteStudioChat(wsId, target.id).then(
          () => {
            toast(t("对话已删除"));
            writeDraft(target.id, "");
            setPage((cur) => (cur === null ? cur : { ...cur, chats: cur.chats.filter((c) => c.id !== target.id) }));
            if (target.id === activeChatId) selectChat(null);
          },
          (err: unknown) => toast.error(api.errorMessage(err)),
        );
      });
    },
    [confirm, wsId, activeChatId, selectChat],
  );

  const archiveChat = useCallback(
    (target: api.StudioChat) => {
      void confirm({
        title: t("归档对话「{title}」？", { title: chatTitle(target) }),
        body: t("归档后这个对话只能查看，不能再下指令，也不能恢复。正在执行的指令会被中止，排队中的全部取消，引擎进程关闭；对话记录与素材库里的文件保留。"),
        confirmText: t("归档"),
      }).then((ok) => {
        if (!ok) return;
        api.archiveStudioChat(wsId, target.id).then(
          (r) => {
            toast(t("对话已归档"));
            writeDraft(target.id, "");
            setPage((cur) => (cur === null ? cur : { ...cur, chats: cur.chats.map((c) => (c.id === target.id ? r.chat : c)) }));
            if (target.id === activeChatId) {
              setChat(r.chat);
              setState(r.state);
            }
          },
          (err: unknown) => toast.error(api.errorMessage(err)),
        );
      });
    },
    [confirm, wsId, activeChatId],
  );

  const changeDraft = useCallback((chatId: string, text: string) => {
    // 引用素材会在同一拍里连着接好几个路径：ref 立刻跟上，后一个接在前一个之后而不是互相覆盖。
    draftsRef.current = { ...draftsRef.current, [chatId]: text };
    setDrafts((cur) => (cur[chatId] === text ? cur : { ...cur, [chatId]: text }));
    writeDraft(chatId, text);
  }, []);

  // 素材库的「引用到指令」、拖进对话的格子、上传完的附件：把「子目录/文件名」的路径接到当前对话的草稿末尾。
  const cite = useCallback(
    (name: string) => {
      const chatId = activeRef.current;
      if (chatId === null) return;
      changeDraft(chatId, appendPath(draftsRef.current[chatId] ?? readDraft(chatId), name));
      setPane("chat");
      window.setTimeout(() => {
        const el = textareaRef.current;
        if (el === null) return;
        el.focus();
        el.setSelectionRange(el.value.length, el.value.length);
      }, 0);
    },
    [changeDraft],
  );

  // 输入框贴的图、附件按钮选的、拖进对话的文件：先进素材库，再把路径填进草稿。
  const attachFiles = useCallback(
    (list: File[]) => {
      void (async () => {
        const paths = await uploadStudioFiles(wsId, list, "media", filesRef.current, confirm, (done, total, name) =>
          setUploading(total > 1 ? t("正在上传到素材库 {done}/{total} {name}", { done: done + 1, total, name }) : t("正在上传到素材库 {name}", { name })),
        );
        setUploading(null);
        for (const p of paths) cite(p);
        void reloadFiles();
      })();
    },
    [wsId, confirm, cite, reloadFiles],
  );

  const stopSession = useCallback(() => {
    const chatId = activeRef.current;
    if (chatId === null) return;
    void confirm({
      title: t("结束这个对话的引擎会话？"),
      body: t("正在执行的指令会被中止，排队中的全部取消，工作节点上的引擎进程关闭；对话记录保留，下一条指令会重新起会话（带上先前的记录）。"),
      confirmText: t("结束会话"),
    }).then((ok) => {
      if (!ok) return;
      api.stopStudio(wsId, chatId).then(
        (r) => setState(r.state),
        (err: unknown) => toast.error(api.errorMessage(err)),
      );
    });
  }, [confirm, wsId]);

  const fileMap = useMemo(() => new Map(files.map((f) => [f.name, f])), [files]);
  const fileMapRef = useRef(fileMap);
  useEffect(() => {
    fileMapRef.current = fileMap;
  }, [fileMap]);
  const openFromTimeline = useCallback((name: string) => {
    if (fileMapRef.current.has(name)) setOpenFile(name);
    else toast(t("文件 {name} 已不在素材库里", { name }));
  }, []);
  const items = useMemo(() => timelineItems(events), [events]);

  if (error !== null) {
    return <Card className="text-signal-alert p-5 text-sm">{error}</Card>;
  }
  if (page === null) {
    return <p className="text-muted-foreground flex h-full items-center justify-center text-sm">{t("加载中…")}</p>;
  }
  const chatsReason = page.chats_reason ?? t("这个工作空间不能对话");
  const status = state === null ? null : sessionLabel(state.status);
  const busy = state !== null && state.current !== undefined;
  const archived = chat !== null && chat.archived_at !== undefined;
  const composerLive = chat !== null && !archived && page.chats_enabled;
  const composerDisabled = chat === null || !page.chats_enabled;
  const disabledReason = !page.chats_enabled ? chatsReason : chat === null ? t("先选择或新建一个对话") : undefined;

  return (
    <div className="flex min-h-0 flex-1 flex-col gap-2">
      {page.chats_enabled ? null : (
        <Card className="flex flex-wrap items-center gap-2 p-3 text-sm">
          <span className="text-signal-alert">{chatsReason}</span>
          <Link to="/workspaces" className="ml-auto text-xs underline">{t("去「工作空间管理」新建")}</Link>
        </Card>
      )}
      <div className="grid min-h-0 flex-1 grid-rows-[auto_auto_minmax(0,1fr)] gap-2 lg:grid-cols-[12rem_minmax(0,3fr)_minmax(18rem,2fr)] lg:grid-rows-1">
        <ChatList chats={page.chats} activeId={activeChatId} onSelect={(id) => selectChat(id)} onCreate={() => (page.chats_enabled ? setCreating(true) : toast.error(chatsReason))} onDelete={deleteChat} onArchive={archiveChat} />
        <div className="lg:hidden">
          <SegTabs
            size="sm"
            items={[
              { key: "chat", label: t("对话") },
              { key: "files", label: t("素材库"), count: files.length },
            ]}
            active={pane}
            onSelect={(k) => setPane(k as "chat" | "files")}
          />
        </div>
        <Card
          className={cn("min-h-0 flex-col gap-0 overflow-hidden p-0", pane === "chat" ? "flex" : "hidden lg:flex", chatDragging && "ring-ring/50 ring-[3px]")}
          onDragEnter={(e) => {
            if (!dragHasFiles(e)) return;
            e.preventDefault();
            chatDragDepth.current += 1;
            setChatDragging(true);
          }}
          onDragOver={(e) => {
            const types = Array.from(e.dataTransfer.types);
            if (!types.includes("Files") && !types.includes(STUDIO_PATH_MIME)) return;
            e.preventDefault();
            e.dataTransfer.dropEffect = composerLive ? "copy" : "none";
          }}
          onDragLeave={(e) => {
            if (!dragHasFiles(e)) return;
            chatDragDepth.current = Math.max(0, chatDragDepth.current - 1);
            if (chatDragDepth.current === 0) setChatDragging(false);
          }}
          onDrop={(e) => {
            const path = e.dataTransfer.getData(STUDIO_PATH_MIME);
            if (path === "" && !dragHasFiles(e)) return;
            // 拦下浏览器的缺省动作：文件会把整页导航走，格子的路径会原样插进文本框。
            e.preventDefault();
            chatDragDepth.current = 0;
            setChatDragging(false);
            if (!composerLive) {
              toast.error(disabledReason ?? t("这个对话已归档，不能再下指令"));
              return;
            }
            if (path !== "") cite(path);
            else attachFiles(Array.from(e.dataTransfer.files));
          }}
        >
          {chat !== null ? (
            <div className="text-muted-foreground flex min-h-9 flex-wrap items-center gap-x-3 gap-y-1 border-b px-4 py-1.5 text-xs">
              <span className="min-w-0 truncate" title={t("对话新建时钉死，不能修改")}>
                {api.studioEngineLabel(chat.engine)} · {chat.model}{chat.effort !== "" ? ` · ${chat.effort}` : ""}{chat.key_display !== "" ? ` · ${chat.key_display}` : ""}
              </span>
              {archived ? <Badge variant="outline">{t("已归档")}</Badge> : status === null ? null : <Badge variant="outline" className={status.tone}>{status.label}</Badge>}
              {state?.engine_started_at !== undefined ? <span className="text-[11px]">{t("会话始于 {time}", { time: fmtTime(state.engine_started_at) })}</span> : null}
              {!archived && state?.engine_started_at !== undefined ? (
                <Button size="sm" variant="ghost" className="text-muted-foreground ml-auto h-6 px-2 text-[11px]" title={t("关掉工作节点上的引擎进程；下一条指令会重新起会话")} onClick={stopSession}>
                  <SquareIcon className="size-3" />
                  {t("结束会话")}
                </Button>
              ) : null}
            </div>
          ) : null}
          {activeChatId === null ? (
            <div className="text-muted-foreground flex h-full flex-col items-center justify-center gap-3 p-4 text-sm">
              <p className="text-center">{page.chats_enabled ? t("新建一个对话开始：选好引擎、API 密钥、模型与推理档位，智能体会带着素材库与项目说明开工。") : chatsReason}</p>
              <Button size="sm" disabled={!page.chats_enabled} onClick={() => setCreating(true)}>
                <Plus />
                {t("新建对话")}
              </Button>
            </div>
          ) : chatError !== null ? (
            <div className="text-signal-alert flex h-full items-center justify-center p-4 text-sm">{chatError}</div>
          ) : chat === null || state === null ? (
            <p className="text-muted-foreground flex h-full items-center justify-center text-sm">{t("加载中…")}</p>
          ) : (
            <>
              <div className="relative min-h-0 flex-1">
                <div
                  ref={scrollRef}
                  className="absolute inset-0 overflow-y-auto px-4 py-3"
                  onScroll={(e) => {
                    const el = e.currentTarget;
                    const bottom = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
                    stickRef.current = bottom;
                    if (bottom !== atBottom) setAtBottom(bottom);
                  }}
                >
                  <div ref={contentRef} className="space-y-3">
                    {exhausted ? null : (
                      <div className="flex justify-center">
                        <Button size="sm" variant="ghost" onClick={() => void loadOlder()}>
                          {t("加载更早的记录")}
                        </Button>
                      </div>
                    )}
                    {events.length === 0 && !busy && archived ? (
                      <p className="text-muted-foreground py-12 text-center text-sm">{t("这个对话没有记录。")}</p>
                    ) : events.length === 0 && !busy ? (
                      <div className="text-muted-foreground flex flex-col items-center justify-center gap-2 py-12 text-sm">
                        <p>{t("还没有对话。给智能体下一条指令，比如：")}</p>
                        <ul className="list-disc text-xs">
                          <li>{t("看看素材库里的参考图，给我三版春季海报的主视觉")}</li>
                          <li>{t("用 media/hero.png 做首帧，生成一段 6 秒的产品展示视频")}</li>
                          <li>{t("用 ffmpeg 把 media/clip.mp4 裁成 9:16 竖版并压到 10 MB 以内")}</li>
                          <li>{t("把分镜脚本写到 docs/，整理 media/ 里的成稿并更新项目说明")}</li>
                        </ul>
                        <p className="text-xs">{t("可以把图片贴进输入框或拖进来：先存进素材库，再按路径交给智能体。")}</p>
                      </div>
                    ) : null}
                    {items.map((it) =>
                      "group" in it ? (
                        <GenerateGroup key={it.key} wsId={wsId} events={it.group} files={fileMap} onOpenFile={openFromTimeline} />
                      ) : (
                        <EventRow key={it.key} ev={it.ev} onOpenFile={openFromTimeline} />
                      ),
                    )}
                    {busy && state.current !== undefined ? <LiveStatus state={state} /> : null}
                  </div>
                </div>
                {!atBottom ? (
                  <Button
                    type="button"
                    size="sm"
                    variant="secondary"
                    className="absolute bottom-2 left-1/2 h-7 -translate-x-1/2 rounded-full px-3 text-xs shadow"
                    onClick={() => {
                      const el = scrollRef.current;
                      if (el === null) return;
                      stickRef.current = true;
                      setAtBottom(true);
                      el.scrollTop = el.scrollHeight;
                    }}
                  >
                    <ArrowDownIcon />
                    {t("回到最新")}
                  </Button>
                ) : null}
              </div>
              {state.queue.length > 0 || (busy && state.current !== undefined) ? (
                <div className="border-t px-4 py-2">
                  <p className="text-muted-foreground mb-1 text-[11px]">{t("队列 · 一条做完才做下一条")}</p>
                  <ul className="space-y-1">
                    {busy && state.current !== undefined ? (
                      <li className="flex items-center gap-2 text-xs">
                        <Badge variant="outline" className="text-signal-ok shrink-0">{t("执行中")}</Badge>
                        <span className="min-w-0 flex-1 truncate">{state.current.text}</span>
                        <Button size="sm" variant="ghost" onClick={() => void api.cancelStudioRun(wsId, chat.id, state.current?.id ?? "").catch((err: unknown) => toast.error(api.errorMessage(err)))}>
                          {t("中止")}
                        </Button>
                      </li>
                    ) : null}
                    {state.queue.map((run, i) => (
                      <li key={run.id} className="flex items-center gap-2 text-xs">
                        <Badge variant="outline" className="shrink-0">{t("第 {n} 位", { n: i + 1 })}</Badge>
                        <span className="min-w-0 flex-1 truncate">{run.text}</span>
                        <Button size="sm" variant="ghost" onClick={() => void api.cancelStudioRun(wsId, chat.id, run.id).catch((err: unknown) => toast.error(api.errorMessage(err)))}>
                          {t("取消")}
                        </Button>
                      </li>
                    ))}
                  </ul>
                </div>
              ) : null}
              {archived ? (
                <p className="text-muted-foreground border-t px-4 py-3 text-center text-xs">
                  {t("对话已于 {time} 归档：只能查看，不能再下指令。", { time: fmtTime(chat.archived_at ?? "") })}
                </p>
              ) : (
                <Composer
                  key={chat.id}
                  draft={drafts[chat.id] ?? readDraft(chat.id)}
                  onDraftChange={(text) => changeDraft(chat.id, text)}
                  disabled={composerDisabled}
                  disabledReason={disabledReason}
                  busyLabel={uploading ?? (busy ? t("有指令正在执行：现在提交的会排在后面。") : undefined)}
                  onAttachFiles={attachFiles}
                  attachLabel={t("上传到素材库并引用（也可以直接粘贴或拖进来）")}
                  textareaRef={textareaRef}
                  onSubmit={(text, images) =>
                    api.submitStudioRun(wsId, chat.id, text, images).then(
                      (r) => {
                        setState(r.state);
                        stickRef.current = true;
                        setAtBottom(true);
                      },
                      (err: unknown) => {
                        toast.error(api.errorMessage(err));
                        throw err;
                      },
                    )
                  }
                />
              )}
            </>
          )}
        </Card>
        <Card className={cn("min-h-0 flex-col gap-2 p-3", pane === "files" ? "flex" : "hidden lg:flex")}>
          <FilesPanel wsId={wsId} files={files} loading={filesLoading} error={filesError} onChanged={reloadFiles} onThumbReady={markThumb} onCite={composerLive ? cite : undefined} openName={openFile} onOpenChange={setOpenFile} />
        </Card>
      </div>
      {creating ? (
        <StudioNewChatDialog
          ws={ws}
          last={page.chats[0]}
          onClose={() => setCreating(false)}
          onCreated={(created) => {
            setPage((cur) => (cur === null ? cur : { ...cur, chats: [created, ...cur.chats] }));
            selectChat(created.id);
          }}
        />
      ) : null}
    </div>
  );
}
