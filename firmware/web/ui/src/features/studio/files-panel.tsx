// 创作工作空间的素材库：三个子目录各一页——media/（媒体：管理员上传的素材与智能体生成的图像 /
// 视频 / 音频）、docs/（创作文档：智能体交付的脚本、分镜、文案）、agent/（智能体文档：项目说明与
// 它自己的记录）。顶部是子目录切换、搜索（文件名 / 提示词 / 模型）与上传（按钮或拖进来；文本文件
// 进当前的文档目录、其余进 media/，与固件的落位规则同源；与已有文件同名时先问覆盖还是另存新名）。
// 正文最新的在前：media/ 是自适应列数的缩略图网格（图像 / 视频画缩略图，其余按种类画图标；角标标
// 来源：上传 / 生成 / 智能体），文档目录是一行一个文件的列表。网格里的格子可以直接拖进输入框（填入
// 路径）。点开看大图 / 播视频 / 读文档（Markdown 按排版显示）与生成信息（提示词、订阅 / 模型、参数、
// 生成时用到的首帧 / 参考图——点它跳到那个文件），←/→ 在当前这一页里前后翻，可下载、改名 / 挪目录、
// 删除、「引用到指令」（把路径填进输入框，智能体按路径取素材）。设备解不开的图像与视频由页面顺序补
// 预览图；列表始终只读缩略图。

import { ChevronLeftIcon, ChevronRightIcon, CopyIcon, ExternalLinkIcon, FileIcon, FileTextIcon, FilmIcon, ImageIcon, Loader2Icon, Music2Icon, SearchIcon, UploadIcon } from "lucide-react";
import { memo, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { SegTabs } from "@/features/access/access";
import { Markdown } from "@/features/agentchat/shared";
import { captureImagePreview, captureVideoPreview } from "@/features/studio/preview-image";
import * as api from "@/lib/api";
import { cn } from "@/lib/cn";
import { copyText } from "@/lib/clipboard";
import { type ConfirmOptions, useConfirm } from "@/lib/confirm";
import { fmtTime } from "@/lib/format";
import { t } from "@/lib/i18n";

/** 拖素材格子时带的数据类型：输入框据它把路径填进去（文本拖放另带 text/plain 兜底）。 */
export const STUDIO_PATH_MIME = "application/x-llmgate-studio-path";

/** 智能体读写文本的上限（固件 studio.MaxTextBytes）：更大的文本页面也不整份拉来预览。 */
const MAX_TEXT_PREVIEW = 256 << 10;

export function fmtBytes(n: number): string {
  if (n >= 1 << 30) return `${(n / (1 << 30)).toFixed(1)} GiB`;
  if (n >= 1 << 20) return `${(n / (1 << 20)).toFixed(1)} MiB`;
  if (n >= 1 << 10) return `${(n / (1 << 10)).toFixed(0)} KiB`;
  return `${n} B`;
}

/** 子目录的显示名。 */
export function dirLabel(dir: api.StudioDir): string {
  switch (dir) {
    case "media":
      return t("媒体");
    case "docs":
      return t("创作文档");
    default:
      return t("智能体文档");
  }
}

export function originLabel(origin: api.StudioFileOrigin): string {
  switch (origin) {
    case "upload":
      return t("上传");
    case "generated":
      return t("生成");
    case "agent":
      return t("智能体写入");
    default:
      return t("未知来源");
  }
}

/** 生成输入的角色名（固件 studio.inputRoles 的顺序）。 */
function inputRoleLabel(role: string): string {
  switch (role) {
    case "first_frame":
      return t("首帧");
    case "last_frame":
      return t("尾帧");
    case "reference_images":
      return t("参考图");
    case "source_video":
      return t("源视频");
    default:
      return role;
  }
}

const INPUT_ROLES = ["first_frame", "last_frame", "reference_images", "source_video"];

/** 附注里的参数快照（固件 studio.paramsJSON）：生成参数与按角色用到的输入文件。解析失败即原样当一段文本。 */
function parseParams(raw: string | undefined): { params: [string, string][]; inputs: { role: string; paths: string[] }[]; text: string | null } {
  const empty = { params: [], inputs: [], text: null };
  if (raw === undefined || raw === "") return empty;
  let obj: unknown;
  try {
    obj = JSON.parse(raw);
  } catch {
    return { ...empty, text: raw };
  }
  if (obj === null || typeof obj !== "object" || Array.isArray(obj)) return { ...empty, text: raw };
  const params: [string, string][] = [];
  const inputs: { role: string; paths: string[] }[] = [];
  for (const [k, v] of Object.entries(obj as Record<string, unknown>)) {
    if (k !== "inputs") {
      params.push([k, typeof v === "string" ? v : JSON.stringify(v)]);
      continue;
    }
    if (v === null || typeof v !== "object") continue;
    const roles = v as Record<string, unknown>;
    for (const role of [...INPUT_ROLES, ...Object.keys(roles).filter((r) => !INPUT_ROLES.includes(r))]) {
      const p = roles[role];
      const paths = typeof p === "string" ? [p] : Array.isArray(p) ? p.filter((x): x is string => typeof x === "string") : [];
      if (paths.length > 0) inputs.push({ role, paths });
    }
  }
  return { params, inputs, text: null };
}

export function KindIcon({ kind, className }: { kind: api.StudioFileKind; className?: string }): React.ReactElement {
  switch (kind) {
    case "image":
      return <ImageIcon className={className} />;
    case "video":
      return <FilmIcon className={className} />;
    case "audio":
      return <Music2Icon className={className} />;
    case "text":
      return <FileTextIcon className={className} />;
    default:
      return <FileIcon className={className} />;
  }
}

function originTone(origin: api.StudioFileOrigin): string {
  return origin === "generated" ? "bg-primary/80" : origin === "upload" ? "bg-white/25" : "bg-black/40";
}

/** 拖起一个文件：带上路径，放进输入框即引用。 */
function dragPath(e: React.DragEvent, name: string): void {
  e.dataTransfer.setData(STUDIO_PATH_MIME, name);
  e.dataTransfer.setData("text/plain", name);
  e.dataTransfer.effectAllowed = "copy";
}

const Tile = memo(function Tile({ wsId, file, onOpen }: { wsId: string; file: api.StudioFile; onOpen: (name: string) => void }): React.ReactElement {
  const visual = file.kind === "image" || file.kind === "video";
  const [failedSrc, setFailedSrc] = useState<string | null>(null);
  const { base } = api.studioSplitPath(file.name);
  const src = file.has_thumb ? api.studioThumbURL(wsId, file) : null;
  useEffect(() => { setFailedSrc(null); }, [src]);
  // 外层 div 负责拖：Firefox 不从 <button> 上起拖。
  return (
    <div draggable onDragStart={(e) => dragPath(e, file.name)} className="aspect-square">
      <button
        type="button"
        onClick={() => onOpen(file.name)}
        title={file.prompt !== undefined && file.prompt !== "" ? `${file.name}\n${file.prompt}` : file.name}
        className="group bg-muted/40 hover:border-ring focus-visible:border-ring focus-visible:ring-ring/50 relative flex size-full flex-col overflow-hidden rounded-lg border text-left outline-none transition-colors focus-visible:ring-[3px]"
      >
        {visual && src !== null && failedSrc !== src ? (
          <img src={src} alt={base} loading="lazy" draggable={false} className="size-full object-contain" onError={() => setFailedSrc(src)} />
        ) : (
          <span className="text-muted-foreground flex size-full items-center justify-center">
            <KindIcon kind={file.kind} className="size-8" />
          </span>
        )}
        {file.kind === "video" ? <FilmIcon className="absolute top-1.5 right-1.5 size-4 text-white drop-shadow" aria-hidden="true" /> : null}
        <span className="absolute inset-x-0 bottom-0 flex items-center gap-1 bg-gradient-to-t from-black/70 to-transparent px-1.5 pt-4 pb-1">
          <span className="min-w-0 flex-1 truncate text-[11px] text-white">{base}</span>
          <span className={cn("shrink-0 rounded px-1 text-[9px] text-white", originTone(file.origin))}>{originLabel(file.origin)}</span>
        </span>
      </button>
    </div>
  );
});

/** 文档目录的一行：图标、文件名、大小与时间、来源。 */
const Row = memo(function Row({ file, onOpen }: { file: api.StudioFile; onOpen: (name: string) => void }): React.ReactElement {
  const { base } = api.studioSplitPath(file.name);
  return (
    <li draggable onDragStart={(e) => dragPath(e, file.name)}>
      <button type="button" onClick={() => onOpen(file.name)} title={file.name} className="hover:bg-muted/60 focus-visible:ring-ring/50 flex w-full items-center gap-2 rounded-md px-2 py-1.5 text-left outline-none focus-visible:ring-[3px]">
        <KindIcon kind={file.kind} className="text-muted-foreground size-4 shrink-0" />
        <span className="min-w-0 flex-1">
          <span className="block truncate text-xs">{base}</span>
          <span className="text-muted-foreground block text-[10px] tabular-nums">{fmtBytes(file.bytes)} · {fmtTime(file.updated_at)}</span>
        </span>
        <Badge variant="outline" className="shrink-0 text-[10px]">{originLabel(file.origin)}</Badge>
      </button>
    </li>
  );
});

function Lightbox({ wsId, file, siblings, exists, onNavigate, onClose, onChanged, onCite }: {
  wsId: string;
  file: api.StudioFile;
  /** 当前这一页（同一子目录、同一搜索）按显示顺序的文件：←/→ 在其中前后翻。 */
  siblings: api.StudioFile[];
  exists: (name: string) => boolean;
  onNavigate: (name: string) => void;
  onClose: () => void;
  onChanged: () => Promise<void> | void;
  onCite: ((name: string) => void) | undefined;
}): React.ReactElement {
  const confirm = useConfirm();
  const { dir, base } = api.studioSplitPath(file.name);
  const [renaming, setRenaming] = useState(false);
  const [newName, setNewName] = useState(base);
  const [busy, setBusy] = useState(false);
  const [text, setText] = useState<{ src: string; body: string } | null>(null);
  const src = api.studioFileURL(wsId, file);
  const meta = useMemo(() => parseParams(file.params), [file.params]);
  const index = siblings.findIndex((f) => f.name === file.name);
  const prev = index > 0 ? siblings[index - 1] : undefined;
  const next = index >= 0 && index < siblings.length - 1 ? siblings[index + 1] : undefined;
  const textTooLarge = file.kind === "text" && file.bytes > MAX_TEXT_PREVIEW;
  const markdown = /\.md$/i.test(file.name);

  // 翻到另一个文件：改名框收起、名字换成它的。
  useEffect(() => {
    setRenaming(false);
    setNewName(base);
  }, [base, file.name]);

  useEffect(() => {
    if (file.kind !== "text" || textTooLarge) return;
    const ctrl = new AbortController();
    fetch(src, { credentials: "same-origin", signal: ctrl.signal })
      .then((r) => (r.ok ? r.text() : Promise.reject(new Error(String(r.status)))))
      .then((body) => setText({ src, body }), () => { if (!ctrl.signal.aborted) setText(null); });
    return () => ctrl.abort();
  }, [file.kind, textTooLarge, src]);

  // ←/→ 翻页；输入框里（改名）不接。
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (busy || e.altKey || e.ctrlKey || e.metaKey) return;
      // 上面还压着确认框（删除确认）时不翻。
      if (document.querySelector('[role="alertdialog"]') !== null) return;
      const el = e.target as HTMLElement | null;
      if (el !== null && (el.tagName === "INPUT" || el.tagName === "TEXTAREA" || el.isContentEditable)) return;
      if (e.key === "ArrowLeft" && prev !== undefined) {
        e.preventDefault();
        onNavigate(prev.name);
      } else if (e.key === "ArrowRight" && next !== undefined) {
        e.preventDefault();
        onNavigate(next.name);
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [busy, prev, next, onNavigate]);

  function remove(): void {
    void confirm({ title: t("删除文件 {name}？", { name: file.name }), body: t("从工作空间里删除这个文件，不可恢复。"), confirmText: t("删除"), danger: true }).then((ok) => {
      if (!ok) return;
      setBusy(true);
      api.deleteStudioFile(wsId, file.name).then(
        () => {
          toast(t("文件已删除"));
          // 清单换新之后再翻：删完停在同一页的下一个（没有就上一个），连着清理候选不用反复开关。
          const after = next ?? prev;
          void Promise.resolve(onChanged()).then(() => {
            setBusy(false);
            if (after !== undefined) onNavigate(after.name);
            else onClose();
          });
        },
        (err: unknown) => {
          setBusy(false);
          toast.error(api.errorMessage(err));
        },
      );
    });
  }

  function rename(): void {
    // 只填文件名即在原子目录里改名；填「子目录/文件名」即挪到那个子目录（文本只能在 docs/ 与 agent/ 之间）。
    const typed = newName.trim();
    const target = typed.includes("/") ? typed : `${dir}/${typed}`;
    if (typed === "" || target === file.name) {
      setRenaming(false);
      return;
    }
    setBusy(true);
    api.renameStudioFile(wsId, file.name, target).then(
      () => {
        toast(t("已改名"));
        // 清单换新之后再跳到新名字，大图不闪一下。
        void Promise.resolve(onChanged()).then(() => {
          setBusy(false);
          onNavigate(target);
        });
      },
      (err: unknown) => {
        setBusy(false);
        toast.error(api.errorMessage(err));
      },
    );
  }

  const openInput = (path: string) => {
    if (exists(path)) onNavigate(path);
    else toast(t("文件 {name} 已不在素材库里", { name: path }));
  };

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !busy) onClose(); }}>
      <DialogContent closeOnOutsideClick={!renaming} className="gap-3 sm:max-w-[min(96vw,1200px)]">
        <DialogHeader className="pr-8">
          <DialogTitle className="text-sm break-all">{file.name}</DialogTitle>
          <DialogDescription className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs">
            {dir !== "" ? <Badge variant="outline">{dirLabel(dir)}</Badge> : null}
            <Badge variant="outline">{originLabel(file.origin)}</Badge>
            <span>{fmtBytes(file.bytes)}</span>
            {file.width !== undefined && file.width > 0 ? <span>{file.width}×{file.height}</span> : null}
            {file.provider !== undefined && file.provider !== "" ? <span className="font-mono">{file.provider} / {file.model}</span> : null}
            <span>{fmtTime(file.created_at)}</span>
            <a href={src} target="_blank" rel="noopener noreferrer" className="text-primary inline-flex items-center gap-1 underline-offset-2 hover:underline">
              <ExternalLinkIcon className="size-3" />
              {t("在新标签页打开")}
            </a>
          </DialogDescription>
        </DialogHeader>
        <div className="relative">
          {/* 按对话框契约：内容按宽度自然撑高，整张卡片随遮罩层滚动，卡片内不设高度上限。 */}
          <div className="bg-muted/40 flex min-h-32 items-center justify-center rounded-lg border">
            {file.kind === "image" ? (
              <img key={src} src={src} alt={base} className="h-auto max-w-full" />
            ) : file.kind === "video" ? (
              <video key={src} src={src} controls playsInline className="w-full" />
            ) : file.kind === "audio" ? (
              <audio key={src} src={src} controls className="w-full p-4" />
            ) : file.kind === "text" && text !== null && text.src === src ? (
              markdown ? (
                <Markdown text={text.body} className="w-full p-4" />
              ) : (
                <pre className="w-full overflow-x-auto p-3 font-mono text-xs whitespace-pre-wrap">{text.body}</pre>
              )
            ) : (
              <span className="text-muted-foreground flex items-center gap-2 p-8 text-sm">
                <KindIcon kind={file.kind} className="size-6" />
                {textTooLarge ? t("文本超过 {n} KiB，请下载查看", { n: MAX_TEXT_PREVIEW >> 10 }) : file.kind === "text" ? t("加载中…") : t("无法预览，请下载查看")}
              </span>
            )}
          </div>
          {prev !== undefined ? (
            <Button type="button" size="icon-sm" variant="secondary" className="absolute top-1/2 left-2 -translate-y-1/2 rounded-full opacity-80 hover:opacity-100" title={t("上一个（←）")} aria-label={t("上一个")} onClick={() => onNavigate(prev.name)}>
              <ChevronLeftIcon />
            </Button>
          ) : null}
          {next !== undefined ? (
            <Button type="button" size="icon-sm" variant="secondary" className="absolute top-1/2 right-2 -translate-y-1/2 rounded-full opacity-80 hover:opacity-100" title={t("下一个（→）")} aria-label={t("下一个")} onClick={() => onNavigate(next.name)}>
              <ChevronRightIcon />
            </Button>
          ) : null}
        </div>
        {index >= 0 && siblings.length > 1 ? <p className="text-muted-foreground -mt-1 text-center text-[11px] tabular-nums">{index + 1} / {siblings.length}</p> : null}
        {file.prompt !== undefined && file.prompt !== "" ? (
          <div className="flex flex-col gap-1.5 rounded-md border px-3 py-2">
            <div className="flex items-center gap-2">
              <p className="text-muted-foreground text-[11px]">{t("生成提示词")}</p>
              <Button
                type="button"
                size="icon-sm"
                variant="ghost"
                className="text-muted-foreground ml-auto size-6"
                title={t("复制提示词")}
                aria-label={t("复制提示词")}
                onClick={() => void copyText(file.prompt ?? "").then((ok) => (ok ? toast(t("已复制")) : toast.error(t("复制失败"))))}
              >
                <CopyIcon className="size-3.5" />
              </Button>
            </div>
            <p className="text-sm whitespace-pre-wrap">{file.prompt}</p>
            {meta.inputs.length > 0 ? (
              <div className="flex flex-wrap items-center gap-x-2 gap-y-1 text-xs">
                {meta.inputs.map((inp) => (
                  <span key={inp.role} className="flex flex-wrap items-center gap-1">
                    <span className="text-muted-foreground">{inputRoleLabel(inp.role)}</span>
                    {inp.paths.map((p) => (
                      <button key={p} type="button" className="font-mono break-all underline-offset-2 hover:underline" onClick={() => openInput(p)}>
                        {p}
                      </button>
                    ))}
                  </span>
                ))}
              </div>
            ) : null}
            {meta.params.length > 0 ? (
              <div className="flex flex-wrap gap-1">
                {meta.params.map(([k, v]) => (
                  <Badge key={k} variant="outline" className="font-mono text-[10px] font-normal">{k}: {v}</Badge>
                ))}
              </div>
            ) : null}
            {meta.text !== null ? <p className="text-muted-foreground font-mono text-[11px] break-all">{meta.text}</p> : null}
          </div>
        ) : null}
        {renaming ? (
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="studio-rename">{t("新文件名")}</Label>
            <Input id="studio-rename" value={newName} disabled={busy} autoComplete="off" spellCheck={false} autoFocus onChange={(e) => setNewName(e.target.value)} onKeyDown={(e) => { if (e.key === "Enter") { e.preventDefault(); rename(); } }} />
            <p className="text-muted-foreground text-[11px]">
              {file.kind === "text" ? t("只填文件名即在 {dir}/ 里改名；填 docs/… 或 agent/… 可挪到另一个文档目录。", { dir }) : t("媒体文件只能留在 media/ 里改名。")}
            </p>
          </div>
        ) : null}
        <DialogFooter className="flex-wrap">
          {onCite !== undefined ? (
            <Button type="button" variant="outline" disabled={busy} onClick={() => { onCite(file.name); onClose(); }}>
              {t("引用到指令")}
            </Button>
          ) : null}
          <Button type="button" variant="outline" disabled={busy} asChild>
            <a href={api.studioDownloadURL(wsId, file.name)} download={base}>{t("下载")}</a>
          </Button>
          {renaming ? (
            <Button type="button" disabled={busy} onClick={rename}>
              {busy ? <Loader2Icon className="animate-spin" /> : null}
              {t("确认改名")}
            </Button>
          ) : (
            <Button type="button" variant="outline" disabled={busy} onClick={() => setRenaming(true)}>
              {t("改名")}
            </Button>
          )}
          <Button type="button" variant="destructive" disabled={busy} onClick={remove}>
            {t("删除")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/** 在已有路径之外给 dir/name 找一个空位：name.ext、name-2.ext、name-3.ext…（与固件生成结果的去重同形）。 */
function freePath(dir: api.StudioDir, name: string, taken: Set<string>): string {
  const dot = name.lastIndexOf(".");
  const stem = dot > 0 ? name.slice(0, dot) : name;
  const ext = dot > 0 ? name.slice(dot) : "";
  for (let i = 2; ; i++) {
    const p = `${dir}/${stem}-${i}${ext}`;
    if (!taken.has(p)) return p;
  }
}

/**
 * 上传一批文件（输入框贴图与素材库共用）：种类允许就进 preferred 子目录，否则文本进 docs/、其余进
 * media/。与已有文件同名时先问：覆盖，或（缺省，取消 / Esc 也是它）另存为 name-2.ext。逐个上传，
 * onProgress 报进度；回成功落下的路径。
 */
export async function uploadStudioFiles(wsId: string, list: File[], preferred: api.StudioDir, existing: readonly api.StudioFile[], confirm: (o: ConfirmOptions) => Promise<boolean>, onProgress?: (done: number, total: number, name: string) => void): Promise<string[]> {
  if (list.length === 0) return [];
  const taken = new Set(existing.map((f) => f.name));
  const plans = list.map((f) => {
    const dir: api.StudioDir = api.studioDirAllows(preferred, f.name) ? preferred : api.studioIsTextName(f.name) ? "docs" : "media";
    return { file: f, dir, path: `${dir}/${f.name}` };
  });
  const clashes = plans.filter((p) => taken.has(p.path));
  if (clashes.length > 0) {
    const overwrite = await confirm({
      title: t("{n} 个文件与素材库里已有的同名", { n: clashes.length }),
      body: [clashes.slice(0, 5).map((p) => p.path).join("、") + (clashes.length > 5 ? " …" : ""), t("覆盖会替换原文件（生成文件的提示词与参数随之丢失）；另存则自动加序号。")],
      confirmText: t("覆盖"),
      cancelText: t("另存为新名"),
      danger: true,
    });
    if (!overwrite) {
      for (const p of clashes) {
        p.path = freePath(p.dir, p.file.name, taken);
        taken.add(p.path);
      }
    }
  }
  const done: string[] = [];
  let redirected = 0;
  for (const [i, p] of plans.entries()) {
    if (p.dir !== preferred) redirected++;
    onProgress?.(i, plans.length, p.file.name);
    try {
      await api.uploadStudioFile(wsId, p.path, p.file);
      done.push(p.path);
    } catch (err) {
      toast.error(`${p.file.name}: ${api.errorMessage(err)}`);
    }
  }
  if (done.length > 0) toast(t("已上传 {n} 个文件", { n: done.length }));
  if (redirected > 0) toast(t("{n} 个文件按种类放进了其它子目录（文本进 docs/，媒体进 media/）。", { n: redirected }));
  return done;
}

/** 拖进来的是不是文件（素材格子、文字不接）。 */
export function dragHasFiles(e: React.DragEvent): boolean {
  return Array.from(e.dataTransfer.types).includes("Files");
}

/** 两次刷新清单之间，只补图的这段时间把补好的文件标成有缩略图，不整份重取（主机上一次清单是三条 SSH）。 */
type ThumbReady = (name: string) => void;

/**
 * 素材库面板：三个子目录各一页，缺省停在 media/。openName / onOpenChange 可选：给了就由外面控制打开
 * 哪个文件（时间线里点生成结果，路径带子目录），不给就自己管。onCite 缺省即没有「引用到指令」。
 */
export const FilesPanel = memo(function FilesPanel({ wsId, files, loading, error, onChanged, onThumbReady, onCite, openName, onOpenChange }: {
  wsId: string;
  files: api.StudioFile[];
  loading: boolean;
  /** 最近一次没读到目录的原因（工作节点暂时连不上等）：清单上方提示，可重取。 */
  error?: string | null | undefined;
  /** 重取清单；回 Promise 的在新清单落进状态后兑现（改名 / 删除后据它再翻页）。 */
  onChanged: () => Promise<void> | void;
  onThumbReady?: ThumbReady | undefined;
  onCite?: ((name: string) => void) | undefined;
  openName?: string | null | undefined;
  onOpenChange?: ((name: string | null) => void) | undefined;
}): React.ReactElement {
  const confirm = useConfirm();
  const [ownOpen, setOwnOpen] = useState<string | null>(null);
  const openedName = openName === undefined ? ownOpen : openName;
  const setOpen = useCallback(
    (name: string | null) => {
      setOwnOpen(name);
      onOpenChange?.(name);
    },
    [onOpenChange],
  );
  const [dir, setDir] = useState<api.StudioDir>("media");
  const [query, setQuery] = useState("");
  const [uploading, setUploading] = useState<{ done: number; total: number; name: string } | null>(null);
  const [dragging, setDragging] = useState(false);
  const dragDepth = useRef(0);
  const inputRef = useRef<HTMLInputElement>(null);
  const captured = useRef(new Set<string>());
  const onChangedRef = useRef(onChanged);
  const thumbReadyRef = useRef(onThumbReady);
  const filesRef = useRef(files);
  useEffect(() => {
    onChangedRef.current = onChanged;
    thumbReadyRef.current = onThumbReady;
    filesRef.current = files;
  }, [onChanged, onThumbReady, files]);

  const upload = useCallback(
    (list: FileList | File[]) => {
      const items = Array.from(list);
      if (items.length === 0) return;
      void (async () => {
        await uploadStudioFiles(wsId, items, dir, filesRef.current, confirm, (done, total, name) => setUploading({ done, total, name }));
        setUploading(null);
        void onChanged();
      })();
    },
    [wsId, dir, confirm, onChanged],
  );

  // 还缺预览图的图像 / 视频（按文件版本）。只在这份集合变了时重排补图队列：清单因别的原因刷新
  //（智能体跑了条命令）不打断正在抓帧的那个视频。
  const pendingKey = useMemo(
    () => files.filter((f) => !f.has_thumb && (f.kind === "image" || f.kind === "video")).map((f) => api.studioFileURL(wsId, f)).join("\n"),
    [files, wsId],
  );

  // 一次只处理一个原件，按文件版本去重，同名覆盖会重新补图；离开空间即取消。图像先让设备按需补
  // 缩略图，只有 404 才尝试浏览器解码，避免把可由设备处理的大图拉到页面。补好一张就地标记，不重取清单。
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    const live = new Set(pendingKey === "" ? [] : pendingKey.split("\n"));
    for (const key of captured.current) if (!live.has(key)) captured.current.delete(key);
    const ready = (name: string) => {
      if (thumbReadyRef.current !== undefined) thumbReadyRef.current(name);
      else onChangedRef.current();
    };
    // 正在处理的那个：中途被取消（清单里待补的集合变了、离开空间）时不算试过，下一轮接着试；
    // 试过而失败的留在已试集合里，同一文件版本不反复下载。
    let inflight: string | null = null;
    void (async () => {
      for (const file of filesRef.current) {
        if (signal.aborted) break;
        const src = api.studioFileURL(wsId, file);
        if (!live.has(src) || captured.current.has(src)) continue;
        captured.current.add(src);
        inflight = src;
        try {
          if (file.kind === "image") {
            const response = await fetch(api.studioThumbURL(wsId, file), { credentials: "same-origin", signal });
            if (response.ok) {
              await response.arrayBuffer();
              if (signal.aborted) break;
              ready(file.name);
              continue;
            }
            if (response.status !== 404) continue;
          }
          const blob = await (file.kind === "image" ? captureImagePreview(src, signal) : captureVideoPreview(src, signal));
          if (signal.aborted) break;
          if (blob !== null) {
            await api.uploadStudioThumb(wsId, file.name, blob, file.source_revision, signal);
            if (signal.aborted) break;
            ready(file.name);
          }
        } catch {
          // 抓不到就留文件图标；原件照样能打开。
        }
        if (signal.aborted) break;
        inflight = null;
      }
    })();
    return () => {
      controller.abort();
      if (inflight !== null) captured.current.delete(inflight);
    };
  }, [pendingKey, wsId]);

  // 网格里的文件对象随清单刷新：打开的那个跟着换。
  const byName = useMemo(() => new Map(files.map((f) => [f.name, f])), [files]);
  const current = openedName === null ? null : (byName.get(openedName) ?? null);
  const counts = useMemo(() => {
    const out: Record<api.StudioDir, number> = { agent: 0, docs: 0, media: 0 };
    for (const f of files) {
      const d = api.studioSplitPath(f.name).dir;
      if (d !== "") out[d]++;
    }
    return out;
  }, [files]);
  // 最新的在前（清单按创建时刻升序）；搜索只在当前子目录里按文件名、提示词、模型找。
  const needle = query.trim().toLowerCase();
  const shown = useMemo(() => {
    const out = files.filter((f) => {
      if (api.studioSplitPath(f.name).dir !== dir) return false;
      if (needle === "") return true;
      return [f.name, f.prompt ?? "", f.model ?? ""].some((s) => s.toLowerCase().includes(needle));
    });
    return out.reverse();
  }, [files, dir, needle]);
  // 打开的文件在别的子目录（时间线里点的）：翻页按它所在的那一页。
  const siblings = useMemo(() => {
    if (current === null) return shown;
    const d = api.studioSplitPath(current.name).dir;
    return d === dir && shown.some((f) => f.name === current.name) ? shown : files.filter((f) => api.studioSplitPath(f.name).dir === d).reverse();
  }, [current, shown, files, dir]);
  const exists = useCallback((name: string) => byName.has(name), [byName]);
  const openTile = useCallback((name: string) => setOpen(name), [setOpen]);

  return (
    <div
      className={cn("flex min-h-0 flex-1 flex-col gap-2", dragging && "ring-ring/50 rounded-lg ring-[3px]")}
      onDragEnter={(e) => {
        if (!dragHasFiles(e)) return;
        e.preventDefault();
        dragDepth.current += 1;
        setDragging(true);
      }}
      onDragOver={(e) => {
        if (!dragHasFiles(e)) return;
        e.preventDefault();
        e.dataTransfer.dropEffect = "copy";
      }}
      onDragLeave={(e) => {
        if (!dragHasFiles(e)) return;
        dragDepth.current = Math.max(0, dragDepth.current - 1);
        if (dragDepth.current === 0) setDragging(false);
      }}
      onDrop={(e) => {
        if (!dragHasFiles(e)) return;
        e.preventDefault();
        e.stopPropagation();
        dragDepth.current = 0;
        setDragging(false);
        upload(e.dataTransfer.files);
      }}
    >
      <div className="flex flex-wrap items-center gap-2">
        <span className="text-xs font-medium">{t("素材库")}</span>
        {loading ? <Loader2Icon className="text-muted-foreground size-3 animate-spin" /> : null}
        <input ref={inputRef} type="file" multiple hidden onChange={(e) => { if (e.target.files) upload(e.target.files); e.target.value = ""; }} />
        <Button size="sm" variant="outline" className="ml-auto max-w-full min-w-0" disabled={uploading !== null} onClick={() => inputRef.current?.click()}>
          {uploading !== null ? <Loader2Icon className="animate-spin" /> : <UploadIcon />}
          <span className="truncate">
            {uploading !== null
              ? uploading.total > 1
                ? t("上传中 {done}/{total} {name}", { done: uploading.done + 1, total: uploading.total, name: uploading.name })
                : t("上传中 {name}", { name: uploading.name })
              : dir === "media"
                ? t("上传素材")
                : t("上传文档")}
          </span>
        </Button>
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <SegTabs
          size="sm"
          items={(["media", "docs", "agent"] as const).map((d) => ({ key: d, label: dirLabel(d), count: counts[d] }))}
          active={dir}
          onSelect={(k) => setDir(k as api.StudioDir)}
        />
        {counts[dir] > 0 ? (
          <div className="relative min-w-28 flex-1">
            <SearchIcon className="text-muted-foreground pointer-events-none absolute top-1/2 left-2 size-3.5 -translate-y-1/2" />
            <Input value={query} className="h-8 pl-7 text-xs" placeholder={t("搜索文件名或提示词")} aria-label={t("搜索素材")} onChange={(e) => setQuery(e.target.value)} />
          </div>
        ) : null}
      </div>
      {error !== undefined && error !== null ? (
        <div role="alert" className="border-signal-alert/40 text-signal-alert flex flex-wrap items-center gap-2 rounded-md border px-2 py-1.5 text-xs">
          <span className="min-w-0 flex-1 break-words">{error}</span>
          <Button size="sm" variant="outline" className="h-6 px-2 text-[11px]" disabled={loading} onClick={() => void onChanged()}>
            {t("重试")}
          </Button>
        </div>
      ) : null}
      <div className="min-h-0 flex-1 overflow-y-auto">
        {shown.length === 0 ? (
          <div className="text-muted-foreground flex h-full min-h-32 flex-col items-center justify-center gap-1 rounded-lg border border-dashed p-4 text-center text-xs">
            {needle !== "" && counts[dir] > 0 ? (
              <p>{t("没有匹配「{q}」的文件。", { q: query.trim() })}</p>
            ) : error !== undefined && error !== null && files.length === 0 ? (
              <p>{t("素材库暂时读不到，原因见上方。")}</p>
            ) : (
              <>
                <UploadIcon className="size-5" />
                {dir === "media" ? (
                  <>
                    <p>{t("media/ 还没有文件：上传参考图、产品图或视频素材，或直接让智能体生成。")}</p>
                    <p>{t("可以把文件拖到这里。")}</p>
                  </>
                ) : dir === "docs" ? (
                  <p>{t("docs/ 还没有文件：智能体交付的脚本、分镜、文案会放在这里，也可以上传文本文件。")}</p>
                ) : (
                  <p>{t("agent/ 还没有文件：智能体在这里维护项目说明 agent/PROJECT.md 与自己的记录。")}</p>
                )}
              </>
            )}
          </div>
        ) : dir === "media" ? (
          <div className="grid grid-cols-[repeat(auto-fill,minmax(7rem,1fr))] gap-2">
            {shown.map((f) => (
              <Tile key={f.name} wsId={wsId} file={f} onOpen={openTile} />
            ))}
          </div>
        ) : (
          <ul className="flex flex-col gap-0.5">
            {shown.map((f) => (
              <Row key={f.name} file={f} onOpen={openTile} />
            ))}
          </ul>
        )}
      </div>
      {current !== null ? <Lightbox wsId={wsId} file={current} siblings={siblings} exists={exists} onNavigate={openTile} onClose={() => setOpen(null)} onChanged={onChanged} onCite={onCite} /> : null}
    </div>
  );
});

/** 时间线使用素材库的缩略图状态：有缩略图画缩略图，还没有（视频待补封面、设备解不开的图）画种类图标；文件删除后隐藏。 */
export const GeneratedThumb = memo(function GeneratedThumb({ wsId, name, file, onOpen }: { wsId: string; name: string; file: api.StudioFile | undefined; onOpen: (name: string) => void }): React.ReactElement | null {
  const [failedSrc, setFailedSrc] = useState<string | null>(null);
  const src = file?.has_thumb === true ? api.studioThumbURL(wsId, file) : null;
  useEffect(() => { setFailedSrc(null); }, [src]);
  if (file === undefined) return null;
  return (
    <button type="button" draggable onDragStart={(e) => dragPath(e, name)} className="hover:border-ring bg-muted/40 relative overflow-hidden rounded-md border" title={name} onClick={() => onOpen(name)}>
      {src !== null && failedSrc !== src ? (
        <img src={src} alt={name} loading="lazy" draggable={false} className="h-24 w-auto max-w-48 object-contain" onError={() => setFailedSrc(src)} />
      ) : (
        <span className="text-muted-foreground flex h-24 w-24 items-center justify-center">
          <KindIcon kind={file.kind} className="size-6" />
        </span>
      )}
      {file.kind === "video" ? <FilmIcon className="absolute top-1 right-1 size-3.5 text-white drop-shadow" aria-hidden="true" /> : null}
    </button>
  );
});
