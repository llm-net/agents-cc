// Git 面板点开的单个文件的 diff，显示在预览栏：统一格式，左两列是旧 / 新行号，增删行着色，文件头只留模式与改名
// 这类有用的几行。工作区的改动对暂存区比、暂存的改动对 HEAD 比，未跟踪的新文件整份当新增。图片（位图与 SVG）
// 对照显示变更前 / 后两版（预览栏缺省的宽度上下排，拉宽了并排；可点开看大图），SVG 可切回文本 diff：工作区那一版
// 经 devd 的原字节端点，HEAD 与暂存区里的那一版经 devd 的 git/show（旧版 devd 没有，那一边提示更新 devd）。只读；
// reloadKey 变了（Git 动作、对话里改了文件）重取一次，取的时候旧内容留着不闪。

import { FileText, LoaderCircle, RefreshCw, X } from "lucide-react";
import { useEffect, useMemo, useRef, useState } from "react";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import * as api from "@/lib/api";
import { cn } from "@/lib/cn";
import { t } from "@/lib/i18n";

import { FileKindIcon, baseName, dirName, isRasterImage, isSvg } from "./file-kind";
import { ImagePreviewDialog, type PreviewImage } from "./image-preview";
import { ImageStage, type ViewMode, ViewModeToggle } from "./media-preview";

/** 一次最多画这么多行；更长的 diff 只画前面一段。 */
const MAX_LINES = 5000;

interface DiffLine {
  kind: "meta" | "hunk" | "ctx" | "add" | "del" | "note";
  text: string;
  old?: number;
  new?: number;
}

interface ParsedDiff {
  lines: DiffLine[];
  binary: boolean;
  adds: number;
  dels: number;
}

const HUNK_RE = /^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/;

function parseDiff(text: string): ParsedDiff {
  const out: ParsedDiff = { lines: [], binary: false, adds: 0, dels: 0 };
  let inHunk = false;
  let oldNo = 0;
  let newNo = 0;
  const raw = text.split("\n");
  if (raw[raw.length - 1] === "") raw.pop();
  for (const line of raw) {
    if (line.startsWith("diff --git ")) {
      inHunk = false;
      continue;
    }
    const m = HUNK_RE.exec(line);
    if (m !== null) {
      inHunk = true;
      oldNo = Number(m[1]);
      newNo = Number(m[2]);
      out.lines.push({ kind: "hunk", text: line });
      continue;
    }
    if (!inHunk) {
      if (line.startsWith("Binary files ")) {
        out.binary = true;
        out.lines.push({ kind: "note", text: line });
      } else if (!line.startsWith("index ") && !line.startsWith("--- ") && !line.startsWith("+++ ")) {
        out.lines.push({ kind: "meta", text: line });
      }
      continue;
    }
    switch (line[0]) {
      case "+":
        out.adds++;
        out.lines.push({ kind: "add", text: line.slice(1), new: newNo++ });
        break;
      case "-":
        out.dels++;
        out.lines.push({ kind: "del", text: line.slice(1), old: oldNo++ });
        break;
      case "\\":
        out.lines.push({ kind: "note", text: line });
        break;
      default:
        out.lines.push({ kind: "ctx", text: line.slice(1), old: oldNo++, new: newNo++ });
    }
  }
  return out;
}

interface ImageSide {
  /** 原字节地址；null 是这一边没有这个文件。 */
  src: string | null;
  /** 这一版在哪：HEAD、暂存区或工作区。 */
  where: string;
}

/**
 * 图片改动的变更前 / 后两版各从哪里取，与 diff 的比法一致：工作区的改动是暂存区对工作区，暂存的改动是 HEAD 对
 * 暂存区（改名的变更前取原路径），合并冲突是 HEAD 对工作区。
 */
function imageSides(con: api.DevConsole, repo: string, entry: api.GitStatusEntry, staged: boolean): [ImageSide, ImageSide] {
  const work = { src: entry.worktree === "D" ? null : con.rawURL(`${repo.replace(/\/+$/, "")}/${entry.path}`), where: t("工作区") };
  if (staged) {
    return [
      { src: entry.index === "A" ? null : con.gitShowURL(repo, entry.orig_path ?? entry.path, "HEAD"), where: "HEAD" },
      { src: entry.index === "D" ? null : con.gitShowURL(repo, entry.path, "index"), where: t("暂存区") },
    ];
  }
  if (entry.conflict) return [{ src: con.gitShowURL(repo, entry.path, "HEAD"), where: "HEAD" }, work];
  return [{ src: entry.untracked ? null : con.gitShowURL(repo, entry.path, "index"), where: t("暂存区") }, work];
}

function ImagePane({
  label,
  side,
  missing,
  name,
  vector,
  onOpen,
}: {
  label: string;
  side: ImageSide;
  /** 这一边没有文件时的说法。 */
  missing: string;
  name: string;
  vector: boolean;
  onOpen: (image: PreviewImage) => void;
}): React.ReactElement {
  const [size, setSize] = useState<string | null>(null);
  const { src } = side;
  return (
    <figure className="flex min-w-0 flex-col gap-1">
      <figcaption className="text-muted-foreground flex items-baseline gap-1.5 text-[11px]">
        <span className="text-foreground font-medium">{label}</span>
        <span>{side.where}</span>
        {src === null || size === null ? null : <span className="ml-auto tabular-nums">{size}</span>}
      </figcaption>
      <div className="relative h-64 overflow-hidden rounded-md border">
        {src === null ? (
          <p className="text-muted-foreground absolute inset-0 flex items-center justify-center text-xs">{missing}</p>
        ) : (
          <ImageStage src={src} name={name} vector={vector} onSize={setSize} onOpen={() => onOpen({ src, name: `${name} · ${label}`, detail: size ?? undefined })} />
        )}
      </div>
    </figure>
  );
}

export function DiffView({
  console: con,
  repo,
  entry,
  staged,
  reloadKey,
  onOpenFile,
  onClose,
}: {
  console: api.DevConsole;
  /** 仓库顶层（entry.path 相对它）。 */
  repo: string;
  entry: api.GitStatusEntry;
  staged: boolean;
  reloadKey: number;
  /** 打开工作区里的这个文件（绝对路径）。 */
  onOpenFile: (path: string) => void;
  onClose: () => void;
}): React.ReactElement {
  const [diff, setDiff] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const [nonce, setNonce] = useState(0);
  const [mode, setMode] = useState<ViewMode>("preview");
  const [enlarged, setEnlarged] = useState<PreviewImage | null>(null);
  const identity = `${repo}\u0000${entry.path}\u0000${staged ? "1" : "0"}`;
  const shown = useRef<string | null>(null);

  useEffect(() => {
    if (shown.current !== identity) {
      shown.current = identity;
      setDiff(null);
      setError(null);
      setMode("preview");
    }
    let cancelled = false;
    setLoading(true);
    con.gitDiff(repo, entry.path, staged).then(
      (r) => {
        if (cancelled) return;
        setDiff(r.diff);
        setError(null);
        setLoading(false);
      },
      (err: unknown) => {
        if (cancelled) return;
        setError(api.errorMessage(err));
        setLoading(false);
      },
    );
    return () => {
      cancelled = true;
    };
    // identity 已涵盖 repo / entry.path / staged。
  }, [con, identity, reloadKey, nonce]); // eslint-disable-line react-hooks/exhaustive-deps

  const parsed = useMemo(() => (diff === null ? null : parseDiff(diff)), [diff]);
  const deleted = staged ? entry.index === "D" : entry.worktree === "D";
  const name = baseName(entry.path);
  const dir = dirName(entry.path);
  const vector = isSvg(entry.path);
  const image = vector || isRasterImage(entry.path);

  let body: React.ReactNode;
  if (image && (!vector || mode === "preview")) {
    // 两版都按 reloadKey / 刷新重取：工作区那一版随时在变，暂存区随暂存变。
    const fresh = (side: ImageSide): ImageSide => (side.src === null ? side : { ...side, src: `${side.src}&n=${reloadKey + nonce}` });
    const [before, after] = imageSides(con, repo, entry, staged);
    body = (
      <div className="bg-background min-h-0 flex-1 overflow-auto p-3">
        <div className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,14rem),1fr))] gap-3">
          <ImagePane key={`before:${identity}`} label={t("变更前")} side={fresh(before)} missing={t("新文件，没有变更前的版本")} name={name} vector={vector} onOpen={setEnlarged} />
          <ImagePane key={`after:${identity}`} label={t("变更后")} side={fresh(after)} missing={t("已删除")} name={name} vector={vector} onOpen={setEnlarged} />
        </div>
      </div>
    );
  } else if (error !== null && parsed === null) {
    body = <p role="alert" className="text-destructive p-4 text-xs break-all">{error}</p>;
  } else if (parsed === null) {
    body = (
      <div className="text-muted-foreground flex flex-1 items-center justify-center p-6">
        <LoaderCircle className="size-4 animate-spin" />
      </div>
    );
  } else if (parsed.lines.length === 0) {
    body = <p className="text-muted-foreground p-4 text-xs">{t("（无差异）")}</p>;
  } else {
    const lines = parsed.lines.length > MAX_LINES ? parsed.lines.slice(0, MAX_LINES) : parsed.lines;
    body = (
      <div className="bg-background min-h-0 flex-1 overflow-auto font-mono text-xs leading-5">
        <div className="inline-block min-w-full py-1">
          {lines.map((l, i) => (
            <div
              key={i}
              className={cn(
                "flex",
                l.kind === "add" && "bg-signal-ok/12",
                l.kind === "del" && "bg-signal-danger/12",
                l.kind === "hunk" && "bg-muted text-muted-foreground",
                (l.kind === "meta" || l.kind === "note") && "text-muted-foreground italic",
              )}
            >
              <span className="text-muted-foreground/70 w-10 shrink-0 pr-1.5 text-right tabular-nums select-none">{l.old ?? ""}</span>
              <span className="text-muted-foreground/70 w-10 shrink-0 border-r pr-1.5 text-right tabular-nums select-none">{l.new ?? ""}</span>
              <span className={cn("w-5 shrink-0 text-center select-none", l.kind === "add" && "text-signal-ok", l.kind === "del" && "text-signal-danger")}>
                {l.kind === "add" ? "+" : l.kind === "del" ? "−" : ""}
              </span>
              <span className="pr-4 whitespace-pre">{l.text === "" ? " " : l.text}</span>
            </div>
          ))}
          {parsed.lines.length > MAX_LINES ? (
            <p className="text-muted-foreground px-3 py-2 font-sans">{t("diff 太长，只显示前 {n} 行。", { n: MAX_LINES })}</p>
          ) : null}
        </div>
      </div>
    );
  }

  return (
    <div className="flex h-full min-h-0 flex-col">
      <div className="flex items-center gap-1.5 border-b py-1 pr-1 pl-3 text-xs">
        <FileKindIcon name={name} className="text-muted-foreground size-3.5" />
        <span className="flex min-w-0 flex-1 items-baseline gap-1.5" title={entry.orig_path === undefined ? entry.path : `${entry.orig_path} → ${entry.path}`}>
          <span className={cn("truncate font-medium", deleted && "line-through")}>{name}</span>
          {dir === "" ? null : <span className="text-muted-foreground min-w-0 truncate font-mono text-[11px]">{dir}</span>}
        </span>
        <Badge variant="outline" className="shrink-0">{staged ? t("已暂存") : t("工作区")}</Badge>
        {parsed === null || parsed.binary ? null : (
          <span className="shrink-0 font-mono text-[11px] tabular-nums">
            <span className="text-signal-ok">+{parsed.adds}</span> <span className="text-signal-danger">−{parsed.dels}</span>
          </span>
        )}
        {vector ? <ViewModeToggle mode={mode} onChange={setMode} /> : null}
        <Button size="icon-xs" variant="ghost" className="text-muted-foreground" title={t("打开文件")} aria-label={t("打开文件")} disabled={deleted} onClick={() => onOpenFile(`${repo.replace(/\/+$/, "")}/${entry.path}`)}>
          <FileText />
        </Button>
        <Button size="icon-xs" variant="ghost" className="text-muted-foreground" title={t("刷新")} aria-label={t("刷新")} onClick={() => setNonce((n) => n + 1)}>
          <RefreshCw className={cn(loading && "animate-spin")} />
        </Button>
        <Button size="icon-xs" variant="ghost" className="text-muted-foreground" title={t("关闭")} aria-label={t("关闭")} onClick={onClose}>
          <X />
        </Button>
      </div>
      {body}
      <ImagePreviewDialog image={enlarged} onClose={() => setEnlarged(null)} />
    </div>
  );
}
