// 工作空间的文件预览 / 编辑：预览栏只在打开了文件或 diff 时出现，关掉就收起、宽度还给终端。
//
// 文本文件是带行号的等宽编辑区（不折行），Ctrl/⌘+S 保存；Markdown 与 SVG 多一个「预览 / 源码」切换，打开即预览
// （预览渲染的是编辑区里的内容，没保存的改动也看得到；Markdown 里相对路径的图片按这个文件所在的目录解析、经主机
// 文件的原字节端点显示，带协议的外部地址仍只给链接）；位图图片经主机文件的原字节端点直接显示（不经 fs/read——
// 二进制在 JSON 里装不下），SVG 的预览以 <img> 渲染、不执行其中的脚本，图片都可点开看大图；浏览器能播放的音视频经
// devd 的原字节端点（DevConsole.rawURL：流式、支持 Range，可拖动进度）直接播放；超过 2 MB 的文本只读前面一段，
// 不能保存（SVG 的预览这时改取整份原字节）。
//
// 打开前先过一道关口（Gate）：认得出的二进制格式（isOpaqueFormat）、超过 16 MB 的位图不读内容，只给文件信息（路径、
// 大小、修改时间）与下载，按扩展名认不出、读了才由 devd 判出是二进制的也这样显示；16 MB 以内的位图直接预览，显示不了
// 的由图片舞台给出原因、标题栏照样能下载；超过 5 MB 的文本先给大小与提醒，点「继续预览」才读，确认过的文件在预览栏
// 关掉或换成 diff 之前再点开不再问；音视频流式按需取，不设关口。不知道大小的（从 Git 面板或 diff 打开）先经 rawStat
// 问一次大小再定。
//
// 未保存的改动经 onDirtyChange 报给页面（换文件、关闭前先确认），刷新或关标签页时浏览器也拦一下。reloadKey 变了
// （Git 动作改了工作树）在没有未保存改动时重读一次；对话里改了文件不跟着重读。

import { Download, LoaderCircle, RefreshCw, X } from "lucide-react";
import { Fragment, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Markdown } from "@/features/agentchat/shared";
import * as api from "@/lib/api";
import { cn } from "@/lib/cn";
import { useConfirm } from "@/lib/confirm";
import { fmtTime } from "@/lib/format";
import { t } from "@/lib/i18n";
import { fmtBytes } from "@/lib/units";

import { FileKindIcon, baseName, dirName, displayPath, downloadURL, isMarkdown, isOpaqueFormat, isRasterImage, isSvg, mediaKind, resolveLocalRef } from "./file-kind";
import { ImagePreviewDialog, type PreviewImage } from "./image-preview";
import { ImageStage, MediaPlayer, type ViewMode, ViewModeToggle } from "./media-preview";

/** 带行号的等宽编辑区：不折行，行号栏随编辑区滚动。Ctrl/⌘+S 由外层整栏接。 */
function CodeArea({ value, readOnly, onChange }: { value: string; readOnly: boolean; onChange: (v: string) => void }): React.ReactElement {
  const gutterRef = useRef<HTMLPreElement>(null);
  const lineCount = useMemo(() => {
    let n = 1;
    for (let i = value.indexOf("\n"); i !== -1; i = value.indexOf("\n", i + 1)) n++;
    return n;
  }, [value]);
  const numbers = useMemo(() => Array.from({ length: lineCount }, (_, i) => i + 1).join("\n"), [lineCount]);
  return (
    <div className="bg-background flex min-h-0 flex-1 overflow-hidden font-mono text-xs leading-5">
      <pre
        ref={gutterRef}
        aria-hidden
        className="text-muted-foreground/70 bg-muted/40 shrink-0 overflow-hidden border-r py-2 pr-2 pl-3 text-right tabular-nums select-none"
        style={{ minWidth: `${String(lineCount).length + 2.5}ch` }}
      >
        {numbers}
        {"\n\n"}
      </pre>
      <textarea
        className="min-h-0 min-w-0 flex-1 resize-none overflow-auto bg-transparent px-3 py-2 whitespace-pre outline-none"
        wrap="off"
        spellCheck={false}
        autoCapitalize="off"
        autoComplete="off"
        readOnly={readOnly}
        value={value}
        onScroll={(e) => {
          if (gutterRef.current !== null) gutterRef.current.scrollTop = e.currentTarget.scrollTop;
        }}
        onChange={(e) => onChange(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === "Tab" && !readOnly && !e.ctrlKey && !e.metaKey && !e.altKey) {
            e.preventDefault();
            const el = e.currentTarget;
            const { selectionStart, selectionEnd } = el;
            onChange(`${value.slice(0, selectionStart)}\t${value.slice(selectionEnd)}`);
            window.requestAnimationFrame(() => {
              el.selectionStart = selectionStart + 1;
              el.selectionEnd = selectionStart + 1;
            });
          }
        }}
      />
    </div>
  );
}

// 文本点开就预览的大小上限：超过的先给大小与提醒，点「继续预览」才读（devd 至多读 TEXT_READ_LIMIT，更长的只回
// 前面一段）。位图不确认：HOST_FILE_RAW_LIMIT 以内直接预览，更大的只给下载；音视频流式、按需取，不设。
const CONFIRM_TEXT_BYTES = 5 << 20;
/** devd 的 fs/read 至多读这么多（devd.maxReadSize），更长的只回前面一段。 */
const TEXT_READ_LIMIT = 2 << 20;

/** 打开前的关口：stat 在问大小，info 只给文件信息与下载，confirm 等用户确认，open 照常预览。 */
type Gate = "stat" | "info" | "confirm" | "open";

/** 不读内容时预览栏里的文件信息：图标、文件名，路径、大小与修改时间，下面是说明与按钮。 */
function FileInfo({
  name,
  location,
  size,
  modTime,
  note,
  warn = false,
  children,
}: {
  name: string;
  location: string;
  size: number | undefined;
  modTime: string | undefined;
  note: React.ReactNode;
  /** 说明用提醒色（大文件的二次确认）。 */
  warn?: boolean;
  children: React.ReactNode;
}): React.ReactElement {
  const rows: [string, string][] = [
    [t("路径"), location],
    [t("大小"), size === undefined ? "—" : fmtBytes(size)],
  ];
  if (modTime !== undefined && modTime !== "") rows.push([t("修改时间"), fmtTime(modTime)]);
  return (
    <div className="bg-background flex min-h-0 flex-1 flex-col items-center justify-center gap-3 overflow-auto p-6 text-center">
      <FileKindIcon name={name} className="text-muted-foreground size-10" />
      <p className="max-w-full text-sm font-medium break-all">{name}</p>
      <dl className="grid max-w-full grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-1 text-left text-xs">
        {rows.map(([k, v]) => (
          <Fragment key={k}>
            <dt className="text-muted-foreground">{k}</dt>
            <dd className="font-mono break-all">{v}</dd>
          </Fragment>
        ))}
      </dl>
      <p className={cn("max-w-sm text-xs", warn ? "text-signal-alert" : "text-muted-foreground")}>{note}</p>
      <div className="flex flex-wrap items-center justify-center gap-2">{children}</div>
    </div>
  );
}

export function FileViewer({
  console: con,
  hostId,
  path,
  size,
  modTime,
  movedFrom,
  base,
  home,
  reloadKey,
  onDirtyChange,
  onSaved,
  onClose,
}: {
  console: api.DevConsole;
  /** 图片与 16 MB 以内的下载走主机文件的原字节端点（不经 devd；音视频与更大的下载经 devd 的 console.rawURL）。 */
  hostId: number;
  path: string;
  /** 文件树给的大小（决定打开前的关口）；从 Git 面板打开时不知道，先问一次。 */
  size?: number | undefined;
  /** 文件树给的修改时间（文件信息里显示）。 */
  modTime?: string | undefined;
  /** 文件树刚把它从这个路径改名过来：编辑内容留着，不重读。 */
  movedFrom?: string | undefined;
  /** 工作空间根（标题栏写相对路径）。 */
  base: string;
  home: string | undefined;
  reloadKey: number;
  onDirtyChange: (dirty: boolean) => void;
  onSaved: () => void;
  onClose: () => void;
}): React.ReactElement {
  const raster = isRasterImage(path);
  const markdown = isMarkdown(path);
  const svg = isSvg(path);
  const media = mediaKind(path);
  const opaque = isOpaqueFormat(path);
  const [file, setFile] = useState<api.DevFile | null>(null);
  const [text, setText] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const [saved, setSaved] = useState(false);
  const [mode, setMode] = useState<ViewMode>(markdown || svg ? "preview" : "source");
  const [nonce, setNonce] = useState(0);
  const [imageSize, setImageSize] = useState<string | null>(null);
  const [enlarged, setEnlarged] = useState<PreviewImage | null>(null);
  // 问来的大小（只记最近一个文件）；确认过要预览的大文件（预览栏关掉或换成 diff 之前一直算数）。
  const [stat, setStat] = useState<{ path: string; size: number | undefined; modTime: string | undefined } | null>(null);
  const [confirmed, setConfirmed] = useState<ReadonlySet<string>>(() => new Set());
  const confirm = useConfirm();

  // 打开前的关口。刚从 movedFrom 改名过来的仍算同一个文件：问来的大小与确认跟着走。
  const sameFile = (p: string): boolean => p === path || (movedFrom !== undefined && p === movedFrom);
  const probed = stat !== null && sameFile(stat.path) ? stat : null;
  const metaSize = size ?? probed?.size;
  const needStat = size === undefined && media === null;
  let gate: Gate;
  if (opaque) gate = "info";
  else if (media !== null || confirmed.has(path) || (movedFrom !== undefined && confirmed.has(movedFrom))) gate = "open";
  else if (needStat && probed === null) gate = "stat";
  else if (raster && metaSize !== undefined && metaSize > api.HOST_FILE_RAW_LIMIT) gate = "info";
  else if (!raster && metaSize !== undefined && metaSize > CONFIRM_TEXT_BYTES) gate = "confirm";
  else gate = "open";
  // 走 fs/read 的（文本，含 Markdown 与 SVG）过了关口才读。
  const readable = gate === "open" && !raster && media === null;

  const dirty = file !== null && !file.binary && text !== file.content;
  const dirtyRef = useRef(dirty);
  dirtyRef.current = dirty;
  // 读数对应的路径：换了文件就整份重读；同一文件的后台重读在有未保存改动时跳过，手动重读（force）不跳过。
  const loadedPath = useRef<string | null>(null);
  const force = useRef(false);
  const savedTimer = useRef<number | undefined>(undefined);
  useEffect(() => () => window.clearTimeout(savedTimer.current), []);

  // 不知道大小的（从 Git 面板或 diff 打开）先问一次，问到了（或问不到）再定关口；问不到就照常往下读。
  useEffect(() => {
    if (!needStat) return;
    let cancelled = false;
    void api.rawStat(con.rawURL(path)).then((s) => {
      if (!cancelled) setStat({ path, size: s?.size, modTime: s?.modTime ?? undefined });
    });
    return () => {
      cancelled = true;
    };
  }, [con, path, needStat]);

  useEffect(() => {
    if (movedFrom !== undefined && loadedPath.current === movedFrom) {
      loadedPath.current = path;
      return;
    }
    const first = loadedPath.current !== path;
    if (first) {
      setFile(null);
      setText("");
      setError(null);
      setSaved(false);
      setImageSize(null);
      setMode(isMarkdown(path) || isSvg(path) ? "preview" : "source");
    }
    if (isRasterImage(path) || mediaKind(path) !== null) {
      loadedPath.current = path;
      return;
    }
    // 认得出的二进制格式、还在问大小或等确认的，不读。
    if (!readable) return;
    if (!first && dirtyRef.current && !force.current) return;
    force.current = false;
    let cancelled = false;
    setLoading(true);
    con.read(path).then(
      (f) => {
        if (cancelled) return;
        loadedPath.current = path;
        setFile(f);
        setText(f.content);
        setError(null);
        setLoading(false);
      },
      (err: unknown) => {
        if (cancelled) return;
        setLoading(false);
        if (first) setError(api.errorMessage(err));
        else toast.error(api.errorMessage(err));
      },
    );
    return () => {
      cancelled = true;
    };
  }, [con, path, movedFrom, reloadKey, nonce, readable]);

  useEffect(() => {
    onDirtyChange(dirty);
  }, [dirty, onDirtyChange]);
  useEffect(() => () => onDirtyChange(false), [onDirtyChange]);

  // 有未保存的改动时，刷新或关标签页先让浏览器问一句。
  useEffect(() => {
    if (!dirty) return;
    const handler = (e: BeforeUnloadEvent): void => {
      e.preventDefault();
    };
    window.addEventListener("beforeunload", handler);
    return () => window.removeEventListener("beforeunload", handler);
  }, [dirty]);

  const readOnly = file === null || file.binary || file.truncated;

  function save(): void {
    if (file === null || readOnly || saving || !dirty) return;
    const content = text;
    setSaving(true);
    con.write(path, content).then(
      (f) => {
        setSaving(false);
        // 保存途中又改了的部分仍算未保存：基线只换成这次写下去的内容。
        setFile({ ...f, content });
        setSaved(true);
        window.clearTimeout(savedTimer.current);
        savedTimer.current = window.setTimeout(() => setSaved(false), 2000);
        onSaved();
      },
      (err: unknown) => {
        setSaving(false);
        toast.error(api.errorMessage(err));
      },
    );
  }

  function reload(): void {
    const go = (): void => {
      force.current = true;
      setNonce((n) => n + 1);
    };
    if (!dirtyRef.current) {
      go();
      return;
    }
    void confirm({ title: t("放弃未保存的改动并重新读取？"), body: <p>{t("编辑区会换成主机上这个文件现在的内容。")}</p>, confirmText: t("重新读取"), danger: true }).then((ok) => {
      if (ok) go();
    });
  }

  const name = baseName(path);
  const dir = displayPath(dirName(path), base, home);
  const knownSize = file?.size ?? metaSize;
  const downloadHref = downloadURL(con, hostId, path, knownSize);
  const previewable = (markdown || svg) && file !== null && !file.binary;
  const rawSrc = `${api.hostFileRawURL(hostId, path)}&n=${nonce + reloadKey}`;
  // SVG 的预览取编辑区里的内容（没保存的改动也看得到）；只读了前面一段（超过 2 MB）时改取整份原字节。
  const svgSrc = useMemo(
    () => (!svg || mode !== "preview" ? "" : file?.truncated === true ? rawSrc : `data:image/svg+xml;charset=utf-8,${encodeURIComponent(text)}`),
    [svg, mode, file?.truncated, rawSrc, text],
  );
  // Markdown 预览里的图片：相对路径按这个文件所在的目录解析（以 / 开头的按工作空间根），只认图片扩展名。
  const resolveImage = useCallback(
    (src: string): string | null => {
      const p = resolveLocalRef(src, dirName(path), base);
      return p !== null && (isRasterImage(p) || isSvg(p)) ? api.hostFileRawURL(hostId, p) : null;
    },
    [hostId, path, base],
  );
  const detail = [imageSize, knownSize === undefined ? null : fmtBytes(knownSize)].filter((s) => s !== null).join(" · ");

  const spinner = (
    <div className="text-muted-foreground flex flex-1 items-center justify-center p-6">
      <LoaderCircle className="size-4 animate-spin" />
    </div>
  );
  // 不读内容时的文件信息：下载总在，二次确认时多一个「继续预览」。
  const info = (note: React.ReactNode, warn = false, proceed: React.ReactNode = null): React.ReactElement => (
    <FileInfo name={name} location={displayPath(path, base, home)} size={knownSize} modTime={modTime ?? probed?.modTime} note={note} warn={warn}>
      {proceed}
      <Button size="sm" variant="outline" asChild>
        <a href={downloadHref} download={name}>
          <Download />
          {t("下载")}
        </a>
      </Button>
    </FileInfo>
  );

  let body: React.ReactNode;
  if (gate === "stat") {
    body = spinner;
  } else if (gate === "info") {
    body = info(opaque ? t("这种格式不能在线查看，请下载后用本地应用打开。") : t("图片超过 {n} MB，不在这里预览，请下载查看。", { n: api.HOST_FILE_RAW_LIMIT >> 20 }));
  } else if (gate === "confirm") {
    body = info(
      <>
        {t("文件有 {size}，在线预览要先把内容传到浏览器，可能较慢、占用较多内存。确定要预览吗？", { size: fmtBytes(metaSize ?? 0) })}
        {(metaSize ?? 0) > TEXT_READ_LIMIT ? <> {t("超过 2 MB 只显示前面一段，不能在这里保存。")}</> : null}
      </>,
      true,
      <Button size="sm" onClick={() => setConfirmed((cur) => new Set(cur).add(path))}>
        {t("继续预览")}
      </Button>,
    );
  } else if (raster) {
    body = (
      <div className="relative min-h-0 flex-1">
        <ImageStage src={rawSrc} name={name} onSize={setImageSize} onOpen={() => setEnlarged({ src: rawSrc, name, detail })} />
      </div>
    );
  } else if (media !== null) {
    body = (
      <div className="relative min-h-0 flex-1">
        <MediaPlayer kind={media} src={`${con.rawURL(path)}&n=${nonce + reloadKey}`} onSize={setImageSize} />
      </div>
    );
  } else if (error !== null) {
    body = <p role="alert" className="text-destructive p-4 text-xs break-all">{error}</p>;
  } else if (file === null) {
    body = spinner;
  } else if (file.binary) {
    body = info(t("这是二进制文件，不能在线查看，请下载后用本地应用打开。"));
  } else {
    body = (
      <>
        <div className={cn("flex min-h-0 flex-1 flex-col", previewable && mode === "preview" && "hidden")}>
          <CodeArea value={text} readOnly={readOnly} onChange={setText} />
        </div>
        {!previewable || mode !== "preview" ? null : text.trim() === "" && !file.truncated ? (
          <div className="bg-background min-h-0 flex-1 overflow-auto">
            <p className="text-muted-foreground p-6 text-center text-xs">{t("（空文件）")}</p>
          </div>
        ) : markdown ? (
          <div className="bg-background min-h-0 flex-1 overflow-auto">
            <div className="mx-auto max-w-3xl px-5 py-4">
              <Markdown text={text} resolveImage={resolveImage} />
            </div>
          </div>
        ) : (
          <div className="relative min-h-0 flex-1">
            <ImageStage vector src={svgSrc} name={name} onSize={setImageSize} onOpen={() => setEnlarged({ src: svgSrc, name, detail, href: api.hostFileRawURL(hostId, path) })} />
          </div>
        )}
        {file.truncated ? <p className="text-muted-foreground border-t px-3 py-1 text-xs">{t("文件超过 2 MB，只显示前面一段，不能在这里保存。")}</p> : null}
      </>
    );
  }

  return (
    <div
      className="flex h-full min-h-0 flex-col"
      onKeyDown={(e) => {
        // 编辑区与预览态都在整栏上接 Ctrl/⌘+S（预览态没有编辑区）。
        if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "s") {
          e.preventDefault();
          save();
        }
      }}
    >
      <div className="flex items-center gap-1.5 border-b py-1 pr-1 pl-3 text-xs">
        <FileKindIcon name={name} className="text-muted-foreground size-3.5" />
        <span className="flex min-w-0 flex-1 items-baseline gap-1.5" title={[path, knownSize === undefined ? "" : fmtBytes(knownSize), imageSize ?? ""].filter((s) => s !== "").join(" · ")}>
          <span className="truncate font-medium">{name}</span>
          {dir === "." ? null : <span className="text-muted-foreground min-w-0 truncate font-mono text-[11px]">{dir}</span>}
          {dirty ? <span className="text-muted-foreground shrink-0" title={t("未保存")} aria-label={t("未保存")}>●</span> : null}
        </span>
        {file?.truncated ? <Badge variant="secondary">{t("已截断")}</Badge> : null}
        {previewable ? <ViewModeToggle mode={mode} onChange={setMode} /> : null}
        {saved ? <span className="text-muted-foreground shrink-0 text-[11px]">{t("已保存")}</span> : null}
        {gate !== "open" ? null : (
          <Button size="icon-xs" variant="ghost" className="text-muted-foreground" title={t("重新读取")} aria-label={t("重新读取")} onClick={reload}>
            <RefreshCw className={cn(loading && "animate-spin")} />
          </Button>
        )}
        <Button size="icon-xs" variant="ghost" className="text-muted-foreground" asChild title={t("下载")} aria-label={t("下载")}>
          <a href={downloadHref} download={name}>
            <Download />
          </a>
        </Button>
        {!readable || file?.binary === true ? null : (
          <Button size="xs" disabled={readOnly || !dirty || saving} title={t("保存（Ctrl+S）")} onClick={save}>
            {saving ? <LoaderCircle className="animate-spin" /> : null}
            {t("保存")}
          </Button>
        )}
        <Button size="icon-xs" variant="ghost" className="text-muted-foreground" aria-label={t("关闭文件")} title={t("关闭文件")} onClick={onClose}>
          <X />
        </Button>
      </div>
      {body}
      <ImagePreviewDialog image={enlarged} onClose={() => setEnlarged(null)} />
    </div>
  );
}
