// 工作空间文件树：VS Code 资源管理器式的懒加载目录树——子目录第一次展开时才取那一层（远端目录可能很大），
// 文件名按 Git 状态着色、行尾带状态字母，含改动的目录带同色圆点，被 Git 忽略的（devd 列目录时判）调暗。树根缺省是工作空间根；标题行的路径可以
// 往上换根，直到上界（新布局是家目录，存量布局就是工作空间本身），目录的菜单里也能「设为根目录」。
// 新建 / 重命名就地在树里输入；右键或行尾的「⋯」给出菜单，键盘上 ↑↓ 移动、→← 展开收起、F2 重命名、Delete 删除。
// 菜单跟着鼠标下的那一行走：落在文件 / 目录上就是它的菜单，菜单开着时那一行带选中描边；落在空白处是树根的菜单，不选中任何行。
// 目录的菜单（含树根的）能上传本地文件：按原字节传进那个目录，同名文件确认后覆盖，同名目录挡下。
// 读数在换根、展开、刷新与动作之后重取：刷新只重读根与当前看得见的已展开目录，刷新途中再来的合成一次尾随。
// 主机上的改动由页面的文件监视推来（fs-watch.ts）：树把看得见的目录经 onWatchDirs 报给页面订阅上，推来的
// changes 只重读其中此刻还看得见的那几个目录。监视没接通或只监视了一部分时，刷新按钮带一个提示点。

import { ChevronDown, ChevronRight, ChevronsDownUp, Copy, Download, EllipsisVertical, FilePlus, FolderInput, FolderPlus, LoaderCircle, Pencil, RefreshCw, Trash2, Upload } from "lucide-react";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from "@/components/ui/dropdown-menu";
import * as api from "@/lib/api";
import { copyText } from "@/lib/clipboard";
import { cn } from "@/lib/cn";
import { useConfirm } from "@/lib/confirm";
import { fmtTime } from "@/lib/format";
import { t } from "@/lib/i18n";
import { fmtBytes } from "@/lib/units";

import { FileKindIcon, baseName, dirName, displayPath, downloadURL, inside, joinPath } from "./file-kind";
import type { FsWatchState } from "./fs-watch";
import { type GitDecorations, letterTitle, letterTone } from "./git-status";

/** 每深一级的缩进（px）。 */
const INDENT = 10;

// 对齐 VS Code 缺省的 files.exclude：只藏 .git，其余点文件照常显示。
const HIDDEN = new Set([".git"]);

const collator = new Intl.Collator(undefined, { numeric: true, sensitivity: "base" });

function sortEntries(entries: api.DevEntry[]): api.DevEntry[] {
  return entries.filter((e) => !HIDDEN.has(e.name)).sort((a, b) => (a.dir !== b.dir ? (a.dir ? -1 : 1) : collator.compare(a.name, b.name)));
}

/** 从根往下走，收集看得见的已展开目录（祖先都展开了的那些）。 */
function visibleExpanded(root: string, expanded: Set<string>, children: Record<string, api.DevEntry[]>): string[] {
  const out: string[] = [];
  const walk = (dir: string): void => {
    for (const e of children[dir] ?? []) {
      if (e.dir && expanded.has(e.path)) {
        out.push(e.path);
        walk(e.path);
      }
    }
  };
  walk(root);
  return out;
}

type Editing = { mode: "create"; dir: string; isDir: boolean } | { mode: "rename"; entry: api.DevEntry };

type Row =
  | { kind: "entry"; entry: api.DevEntry; depth: number }
  | { kind: "edit"; depth: number; isDir: boolean; name: string }
  | { kind: "loading"; depth: number; dir: string };

interface MenuAt {
  x: number;
  y: number;
  /** null = 在空白处点的（根目录的菜单）。 */
  entry: api.DevEntry | null;
}

/** 把一个菜单钉在指定的点上（右键位置或「⋯」按钮下沿）：看不见的触发点做锚。 */
function PointMenu({ at, onClose, children }: { at: { x: number; y: number }; onClose: () => void; children: React.ReactNode }): React.ReactElement {
  return (
    <DropdownMenu open modal={false} onOpenChange={(open) => { if (!open) onClose(); }}>
      <DropdownMenuTrigger asChild>
        <span aria-hidden className="pointer-events-none fixed size-0" style={{ left: at.x, top: at.y }} />
      </DropdownMenuTrigger>
      <DropdownMenuContent align="start" sideOffset={2} className="min-w-44" onCloseAutoFocus={(e) => e.preventDefault()}>
        {children}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

function download(href: string, name: string): void {
  const a = document.createElement("a");
  a.href = href;
  a.download = name;
  a.style.display = "none";
  document.body.appendChild(a);
  a.click();
  a.remove();
}

export function FileTree({
  console: con,
  hostId,
  root,
  top,
  base,
  home,
  onRootChange,
  selected,
  decorations,
  refresh,
  changes,
  watch,
  onWatchDirs,
  onOpen,
  onGitRoot,
  onChanged,
  onPathMoved,
  onPathRemoved,
  onOpenFileReplaced,
}: {
  console: api.DevConsole;
  /** 下载 16 MB 以内的走主机文件的原字节端点（不经 devd），更大的经 devd 流式取（file-kind.downloadURL）。 */
  hostId: number;
  /** 树根（绝对路径）。 */
  root: string;
  /** 能换到的最上一层（含）；标题行的路径不越过它。 */
  top: string;
  /** 工作空间根：「复制相对路径」以它为基准。 */
  base: string;
  /** 家目录（显示时折成 ~）；不知道就不折。 */
  home: string | undefined;
  onRootChange: (root: string) => void;
  /** 预览栏里打开的文件（高亮）。 */
  selected: string | null;
  decorations: GitDecorations;
  /** 变了就重读根与看得见的已展开目录。 */
  refresh: number;
  /** 文件监视推来的改动：seq 变了就只重读 dirs 里此刻还看得见的目录。 */
  changes?: { seq: number; dirs: readonly string[] } | undefined;
  /** 文件监视的状态（刷新按钮上的提示点）。 */
  watch?: FsWatchState | undefined;
  /** 看得见的目录（树根与展开着的子目录）变了：页面据此更新文件监视的订阅。 */
  onWatchDirs?: ((dirs: string[]) => void) | undefined;
  onOpen: (entry: api.DevEntry) => void;
  /** 每读到一层目录，报告它所在仓库的顶层（Git 面板据此列出可选的仓库）。 */
  onGitRoot: (dir: string, gitRoot: string | undefined) => void;
  /** 新建、改名、删除之后（Git 读数要跟着变）。 */
  onChanged: () => void;
  /** 改名命中打开的文件（或它的上级目录）时同步预览栏。 */
  onPathMoved: (from: string, to: string) => void;
  /** 删除命中打开的文件（或它的上级目录）时关掉预览栏。 */
  onPathRemoved: (path: string) => void;
  /** 上传覆盖了预览栏里打开的那个文件（没有未保存改动时重读）。 */
  onOpenFileReplaced: () => void;
}): React.ReactElement {
  const [children, setChildren] = useState<Record<string, api.DevEntry[]>>({});
  const [expanded, setExpanded] = useState<Set<string>>(() => new Set());
  const [rootError, setRootError] = useState<string | null>(null);
  const [refreshing, setRefreshing] = useState(false);
  const [editing, setEditing] = useState<Editing | null>(null);
  const [editValue, setEditValue] = useState("");
  const [menu, setMenu] = useState<MenuAt | null>(null);
  // 键盘焦点所在的行（也决定工具栏「新建」落在哪个目录）；没有就是根目录。
  const [focusPath, setFocusPath] = useState<string | null>(null);
  const confirm = useConfirm();
  const treeRef = useRef<HTMLDivElement>(null);

  // 异步回调里取最新值；gen 在换主机时前进，旧主机的迟到读数一律丢弃。
  const rootRef = useRef(root);
  rootRef.current = root;
  const expandedRef = useRef(expanded);
  expandedRef.current = expanded;
  const childrenRef = useRef(children);
  childrenRef.current = children;
  const gitRootRef = useRef(onGitRoot);
  gitRootRef.current = onGitRoot;
  const gen = useRef(0);
  const inflight = useRef(new Set<string>());
  const busy = useRef(false);
  // 在跑时再来的重读：整树（pendingAll）吞掉只读几个目录（pendingDirs）。
  const pendingAll = useRef(false);
  const pendingDirs = useRef(new Set<string>());
  // 输入框的真值另放一份 ref：回车提交后输入框卸载时的 blur、提交途中又开了新的输入框，都按它判断，不重复提交、不误关新框。
  const editingRef = useRef(editing);
  editingRef.current = editing;
  const submitting = useRef(false);
  // 上传：隐藏的文件选择框由菜单项点开，选好之后传进记下的那个目录；打开的文件在上传结束时取最新值比对。
  const uploadInput = useRef<HTMLInputElement>(null);
  const uploadDir = useRef<string | null>(null);
  const selectedRef = useRef(selected);
  selectedRef.current = selected;

  /** 读一层目录：成功回读数，失败回原因。 */
  const list = useCallback(
    (dir: string): Promise<api.DevListing | string> =>
      con.list(dir).then(
        (l) => {
          gitRootRef.current(l.path, l.git_root);
          return l;
        },
        (err: unknown) => api.errorMessage(err),
      ),
    [con],
  );

  // 重读。不给 dirs 是整树：根与看得见的已展开目录，读数整份替换（看不见的缓存丢掉），读不到的子目录收起，根读不到
  // 就整树报错。给 dirs 只重读其中此刻还看得见的那些、并进读数；根读不到时升级成整树重读。在跑时再来的合成一次尾随。
  const reread = useCallback(async (dirs?: readonly string[]): Promise<void> => {
    if (dirs === undefined) pendingAll.current = true;
    else for (const d of dirs) pendingDirs.current.add(d);
    if (busy.current) return;
    busy.current = true;
    try {
      while (pendingAll.current || pendingDirs.current.size > 0) {
        const all = pendingAll.current;
        const only = new Set(pendingDirs.current);
        pendingAll.current = false;
        pendingDirs.current.clear();
        const g = gen.current;
        const r = rootRef.current;
        const shown = [r, ...visibleExpanded(r, expandedRef.current, childrenRef.current)];
        const targets = all ? shown : shown.filter((d) => only.has(d));
        if (targets.length === 0) continue;
        if (all) setRefreshing(true);
        const results = await Promise.all(targets.map(async (d) => [d, await list(d)] as const));
        if (g !== gen.current || r !== rootRef.current) {
          pendingAll.current = true;
          continue;
        }
        const rootResult = results.find(([d]) => d === r)?.[1];
        if (!all && typeof rootResult === "string") {
          pendingAll.current = true;
          continue;
        }
        setChildren((prev) => {
          const next: Record<string, api.DevEntry[]> = all ? {} : { ...prev };
          for (const [d, l] of results) if (typeof l !== "string") next[d] = l.entries;
          return next;
        });
        if (rootResult !== undefined) setRootError(typeof rootResult === "string" ? rootResult : null);
        const lost = results.filter(([d, l]) => d !== r && typeof l === "string").map(([d]) => d);
        if (lost.length > 0) {
          setExpanded((prev) => {
            const next = new Set(prev);
            for (const d of lost) next.delete(d);
            return next;
          });
        }
      }
    } finally {
      busy.current = false;
      setRefreshing(false);
    }
  }, [list]);
  const refreshAll = useCallback(() => reread(), [reread]);

  // 换主机：整棵树重来。换根：展开状态留着（路径是绝对的），根与看得见的目录重读一遍。
  const conRef = useRef(con);
  useEffect(() => {
    if (conRef.current !== con) {
      conRef.current = con;
      gen.current += 1;
      inflight.current.clear();
      setChildren({});
      setExpanded(new Set());
    }
    edit(null);
    setRootError(null);
    void refreshAll();
  }, [con, root, refreshAll]);

  useEffect(() => {
    if (refresh > 0) void refreshAll();
  }, [refresh, refreshAll]);

  const changeSeq = changes?.seq ?? 0;
  const changesRef = useRef(changes);
  changesRef.current = changes;
  useEffect(() => {
    const dirs = changesRef.current?.dirs;
    if (changeSeq > 0 && dirs !== undefined) void reread(dirs);
  }, [changeSeq, reread]);

  // 展开了、看得见但还没有读数的目录：补读一次（展开、换根之后、刷新丢掉了缓存的那些）。
  const visible = useMemo(() => visibleExpanded(root, expanded, children), [root, expanded, children]);
  // 看得见的目录（树根在前）报给页面订阅；按内容比，读数换了但目录没变时不报。
  const watchKey = [root, ...visible].join("\n");
  const watchDirsRef = useRef(onWatchDirs);
  watchDirsRef.current = onWatchDirs;
  useEffect(() => {
    watchDirsRef.current?.(watchKey.split("\n"));
  }, [watchKey]);
  useEffect(() => {
    for (const d of visible) {
      if (children[d] !== undefined || inflight.current.has(d)) continue;
      inflight.current.add(d);
      const g = gen.current;
      void list(d).then((l) => {
        inflight.current.delete(d);
        if (g !== gen.current) return;
        if (typeof l === "string") {
          toast.error(l);
          setExpanded((prev) => {
            const next = new Set(prev);
            next.delete(d);
            return next;
          });
          return;
        }
        setChildren((prev) => ({ ...prev, [d]: l.entries }));
      });
    }
  }, [visible, children, list]);

  function toggle(entry: api.DevEntry): void {
    setExpanded((prev) => {
      const next = new Set(prev);
      if (next.has(entry.path)) next.delete(entry.path);
      else next.add(entry.path);
      return next;
    });
  }

  function expand(dir: string): void {
    if (dir === root || expanded.has(dir)) return;
    setExpanded((prev) => new Set(prev).add(dir));
  }

  /** 工具栏「新建」落在哪个目录：焦点在目录上就是它，在文件上是它所在的目录，否则根目录。 */
  function targetDir(): string {
    if (focusPath === null || !inside(root, focusPath) || focusPath === root) return root;
    const entry = findEntry(focusPath);
    if (entry?.dir) return entry.path;
    const parent = dirName(focusPath);
    return inside(root, parent) ? parent : root;
  }

  function findEntry(path: string): api.DevEntry | undefined {
    return children[dirName(path)]?.find((e) => e.path === path);
  }

  function edit(next: Editing | null): void {
    editingRef.current = next;
    setEditing(next);
  }

  function startCreate(dir: string, isDir: boolean): void {
    expand(dir);
    setEditValue("");
    edit({ mode: "create", dir, isDir });
  }

  function startRename(entry: api.DevEntry): void {
    setEditValue(entry.name);
    edit({ mode: "rename", entry });
  }

  function submitEdit(): void {
    const job = editingRef.current;
    if (job === null || submitting.current) return;
    const name = editValue.trim();
    if (name === "" && job.mode === "create") {
      edit(null);
      return;
    }
    if (name === "" || name.includes("/")) {
      toast.error(t("名称不能为空，也不能包含 /"));
      return;
    }
    if (job.mode === "rename" && name === job.entry.name) {
      edit(null);
      return;
    }
    // 同名的已经在了：写文件、改名都会把它覆盖掉，先拦下（以树里现有的读数为准）。
    const dir = job.mode === "create" ? job.dir : dirName(job.entry.path);
    if (children[dir]?.some((e) => e.name === name) === true) {
      toast.error(t("这里已经有名为 {name} 的文件或目录", { name }));
      return;
    }
    submitting.current = true;
    let work: Promise<unknown>;
    if (job.mode === "create") {
      const path = joinPath(job.dir, name);
      work = job.isDir
        ? con.mkdir(path).then(() => expand(path))
        : con.write(path, "").then((f) => onOpen({ name, path: f.path, dir: false, size: f.size, mode: f.mode, mod_time: "" }));
    } else {
      const from = job.entry.path;
      const to = joinPath(dirName(from), name);
      work = con.rename(from, to).then(() => {
        onPathMoved(from, to);
        // 展开着的子目录跟着换前缀，改名后树形不塌。
        setExpanded((prev) => new Set([...prev].map((p) => (inside(from, p) ? to + p.slice(from.length) : p))));
        if (focusPath !== null && inside(from, focusPath)) setFocusPath(to + focusPath.slice(from.length));
      });
    }
    work.then(
      () => {
        submitting.current = false;
        if (editingRef.current === job) edit(null);
        void refreshAll();
        onChanged();
      },
      (err: unknown) => {
        // 留着输入框改名字重来。
        submitting.current = false;
        toast.error(api.errorMessage(err));
      },
    );
  }

  function remove(entry: api.DevEntry): void {
    void confirm({
      title: entry.dir ? t("删除目录 {name}？", { name: entry.name }) : t("删除文件 {name}？", { name: entry.name }),
      body: <p>{entry.dir ? t("目录及其中全部内容都会从主机上删除，不可恢复。") : t("文件会从主机上删除，不可恢复。")}</p>,
      confirmText: t("删除"),
      danger: true,
    }).then((ok) => {
      if (!ok) return;
      con.remove(entry.path, entry.dir).then(
        () => {
          toast(t("已删除"));
          onPathRemoved(entry.path);
          void refreshAll();
          onChanged();
        },
        (err: unknown) => toast.error(api.errorMessage(err)),
      );
    });
  }

  function pickUpload(dir: string): void {
    const input = uploadInput.current;
    if (input === null) return;
    uploadDir.current = dir;
    input.click();
  }

  async function upload(dir: string, files: File[]): Promise<void> {
    for (const f of files) if (f.size > api.DEV_UPLOAD_LIMIT) toast.error(t("{name} 超过 1 GiB，不能在这里上传", { name: f.name }));
    let todo = files.filter((f) => f.size <= api.DEV_UPLOAD_LIMIT);
    if (todo.length === 0) return;
    // 同名以主机上的现状为准（这一层可能还没展开过）：同名目录挡下，同名文件确认后覆盖。
    const listing = await list(dir);
    if (typeof listing === "string") {
      toast.error(listing);
      return;
    }
    const existing = new Map(listing.entries.map((e) => [e.name, e.dir]));
    for (const f of todo) if (existing.get(f.name) === true) toast.error(t("这里已经有名为 {name} 的目录", { name: f.name }));
    todo = todo.filter((f) => existing.get(f.name) !== true);
    const clash = todo.filter((f) => existing.has(f.name));
    if (clash.length > 0) {
      const ok = await confirm({
        title: clash.length === 1 ? t("覆盖文件 {name}？", { name: clash[0]?.name ?? "" }) : t("覆盖 {n} 个同名文件？", { n: clash.length }),
        body: (
          <>
            <p>{t("{dir} 里已经有同名文件，上传会覆盖它们，不可恢复：", { dir: displayPath(dir, undefined, home) })}</p>
            <ul className="mt-2 grid gap-0.5 font-mono text-xs break-all">
              {clash.map((f) => <li key={f.name}>{f.name}</li>)}
            </ul>
          </>
        ),
        confirmText: t("覆盖"),
        danger: true,
      });
      if (!ok) return;
    }
    if (todo.length === 0) return;
    expand(dir);
    const progress = (i: number): string => t("正在上传 {name}（{i}/{n}）", { name: todo[i]?.name ?? "", i: i + 1, n: todo.length });
    const id = toast.loading(progress(0));
    let done = 0;
    let replacedOpen = false;
    for (const [i, f] of todo.entries()) {
      if (i > 0) toast.loading(progress(i), { id });
      const path = joinPath(dir, f.name);
      try {
        await con.upload(path, f);
        done += 1;
        if (path === selectedRef.current) replacedOpen = true;
      } catch (err) {
        toast.error(t("{name} 上传失败：{reason}", { name: f.name, reason: api.errorMessage(err) }));
      }
    }
    if (done === 0) {
      toast.dismiss(id);
      return;
    }
    toast.success(t("已上传 {n} 个文件", { n: done }), { id });
    void refreshAll();
    onChanged();
    if (replacedOpen) onOpenFileReplaced();
  }

  function copy(text: string): void {
    void copyText(text).then((ok) => (ok ? toast(t("已复制")) : toast.error(t("复制失败，请手动选中复制"))));
  }

  const rows = useMemo((): Row[] => {
    const out: Row[] = [];
    const walk = (dir: string, depth: number): void => {
      if (editing?.mode === "create" && editing.dir === dir) out.push({ kind: "edit", depth, isDir: editing.isDir, name: "" });
      const entries = children[dir];
      if (entries === undefined) {
        out.push({ kind: "loading", depth, dir });
        return;
      }
      for (const entry of sortEntries(entries)) {
        if (editing?.mode === "rename" && editing.entry.path === entry.path) out.push({ kind: "edit", depth, isDir: entry.dir, name: entry.name });
        else out.push({ kind: "entry", entry, depth });
        if (entry.dir && expanded.has(entry.path)) walk(entry.path, depth + 1);
      }
    };
    if (children[root] !== undefined || editing !== null) walk(root, 0);
    return out;
  }, [children, expanded, editing, root]);

  const entryRows = rows.filter((r): r is Extract<Row, { kind: "entry" }> => r.kind === "entry");
  const tabStop = entryRows.some((r) => r.entry.path === focusPath) ? focusPath : (entryRows[0]?.entry.path ?? null);

  function focusRow(path: string): void {
    setFocusPath(path);
    treeRef.current?.querySelector<HTMLElement>(`[data-path="${CSS.escape(path)}"]`)?.focus();
  }

  function onRowKey(e: React.KeyboardEvent, entry: api.DevEntry, depth: number): void {
    // 行里的「⋯」按钮上按的键交给按钮自己。
    if (e.target !== e.currentTarget) return;
    const i = entryRows.findIndex((r) => r.entry.path === entry.path);
    switch (e.key) {
      case "ArrowDown": {
        const next = entryRows[i + 1];
        if (next !== undefined) focusRow(next.entry.path);
        break;
      }
      case "ArrowUp": {
        const prev = entryRows[i - 1];
        if (prev !== undefined) focusRow(prev.entry.path);
        break;
      }
      case "ArrowRight":
        if (entry.dir && !expanded.has(entry.path)) toggle(entry);
        else if (entry.dir) {
          const child = entryRows[i + 1];
          if (child !== undefined && child.depth > depth) focusRow(child.entry.path);
        }
        break;
      case "ArrowLeft":
        if (entry.dir && expanded.has(entry.path)) toggle(entry);
        else if (depth > 0) focusRow(dirName(entry.path));
        break;
      case "Enter":
      case " ":
        if (entry.dir) toggle(entry);
        else onOpen(entry);
        break;
      case "F2":
        startRename(entry);
        break;
      case "Delete":
        remove(entry);
        break;
      case "ContextMenu": {
        const rect = (e.currentTarget as HTMLElement).getBoundingClientRect();
        setMenu({ x: rect.left + 16, y: rect.bottom, entry });
        break;
      }
      default:
        if (e.key === "F10" && e.shiftKey) {
          const rect = (e.currentTarget as HTMLElement).getBoundingClientRect();
          setMenu({ x: rect.left + 16, y: rect.bottom, entry });
          break;
        }
        return;
    }
    e.preventDefault();
  }

  // 标题行：从上界到当前根的每一级，点哪级就以哪级为根。
  const crumbs = useMemo(() => {
    const out = [{ label: home !== undefined && top === home ? "~" : baseName(top) || "/", path: top }];
    if (root !== top && inside(top, root)) {
      let cur = top;
      for (const seg of root.slice(top.length).split("/").filter((s) => s !== "")) {
        cur = joinPath(cur, seg);
        out.push({ label: seg, path: cur });
      }
    }
    return out;
  }, [root, top, home]);

  const toolButton = (label: string, Icon: React.ComponentType<{ className?: string }>, onClick: () => void, spin = false, dot = false): React.ReactElement => (
    <Button size="icon-xs" variant="ghost" className="text-muted-foreground relative" title={label} aria-label={label} onClick={onClick}>
      <Icon className={cn(spin && "animate-spin")} />
      {dot ? <span aria-hidden className="bg-signal-alert absolute top-0.5 right-0.5 size-1.5 rounded-full" /> : null}
    </Button>
  );
  // 文件监视没接通或只监视了一部分：刷新按钮带提示点，说明哪些改动要手动刷新。
  const watchHint =
    watch === undefined
      ? null
      : watch.state === "off"
        ? (watch.note ?? t("文件监视没有接通，文件树不会自动刷新"))
        : watch.state === "live" && watch.partial
          ? t("这里的目录太多，只监视了一部分：有些改动要手动刷新")
          : null;

  function entryMenu(entry: api.DevEntry): React.ReactElement {
    return (
      <>
        {entry.dir ? (
          <>
            <DropdownMenuItem onSelect={() => startCreate(entry.path, false)}><FilePlus />{t("新建文件")}</DropdownMenuItem>
            <DropdownMenuItem onSelect={() => startCreate(entry.path, true)}><FolderPlus />{t("新建目录")}</DropdownMenuItem>
            <DropdownMenuItem onSelect={() => pickUpload(entry.path)}><Upload />{t("上传文件")}</DropdownMenuItem>
            {inside(top, entry.path) ? <DropdownMenuItem onSelect={() => onRootChange(entry.path)}><FolderInput />{t("设为根目录")}</DropdownMenuItem> : null}
          </>
        ) : (
          <DropdownMenuItem onSelect={() => download(downloadURL(con, hostId, entry.path, entry.size), entry.name)}>
            <Download />
            {t("下载")}
          </DropdownMenuItem>
        )}
        <DropdownMenuSeparator />
        <DropdownMenuItem onSelect={() => copy(entry.path)}><Copy />{t("复制路径")}</DropdownMenuItem>
        {inside(base, entry.path) ? <DropdownMenuItem onSelect={() => copy(displayPath(entry.path, base, undefined))}><Copy />{t("复制相对路径")}</DropdownMenuItem> : null}
        <DropdownMenuSeparator />
        <DropdownMenuItem onSelect={() => startRename(entry)}><Pencil />{t("重命名")}</DropdownMenuItem>
        <DropdownMenuItem variant="destructive" onSelect={() => remove(entry)}><Trash2 />{t("删除")}</DropdownMenuItem>
      </>
    );
  }

  const rootMenu = (
    <>
      <DropdownMenuItem onSelect={() => startCreate(root, false)}><FilePlus />{t("新建文件")}</DropdownMenuItem>
      <DropdownMenuItem onSelect={() => startCreate(root, true)}><FolderPlus />{t("新建目录")}</DropdownMenuItem>
      <DropdownMenuItem onSelect={() => pickUpload(root)}><Upload />{t("上传文件")}</DropdownMenuItem>
      <DropdownMenuSeparator />
      <DropdownMenuItem onSelect={() => copy(root)}><Copy />{t("复制路径")}</DropdownMenuItem>
      <DropdownMenuItem onSelect={() => void refreshAll()}><RefreshCw />{t("刷新")}</DropdownMenuItem>
      <DropdownMenuItem onSelect={() => setExpanded(new Set())}><ChevronsDownUp />{t("全部折叠")}</DropdownMenuItem>
    </>
  );

  const rootEntries = children[root];
  const empty = rootEntries !== undefined && sortEntries(rootEntries).length === 0 && editing === null;

  return (
    <div className="flex h-full min-h-0 flex-col">
      <div className="flex items-center gap-1 border-b py-1 pr-1 pl-2">
        <nav aria-label={t("文件树根目录")} className="flex min-w-0 flex-1 flex-wrap items-center gap-0.5 text-xs">
          {crumbs.map((c, i) => (
            <span key={c.path} className="flex min-w-0 items-center gap-0.5">
              {i === 0 ? null : <ChevronRight className="text-muted-foreground size-3 shrink-0" />}
              <button
                type="button"
                title={c.path}
                className={cn("hover:bg-muted truncate rounded px-1 py-0.5 font-mono", i === crumbs.length - 1 ? "font-semibold" : "text-muted-foreground")}
                onClick={() => { if (c.path !== root) onRootChange(c.path); }}
              >
                {c.label}
              </button>
            </span>
          ))}
        </nav>
        {toolButton(t("新建文件"), FilePlus, () => startCreate(targetDir(), false))}
        {toolButton(t("新建目录"), FolderPlus, () => startCreate(targetDir(), true))}
        {toolButton(watchHint === null ? t("刷新") : t("刷新（{hint}）", { hint: watchHint }), RefreshCw, () => void refreshAll(), refreshing, watchHint !== null)}
        {toolButton(t("全部折叠"), ChevronsDownUp, () => setExpanded(new Set()))}
      </div>
      <div
        ref={treeRef}
        role="tree"
        aria-label={t("文件")}
        className="min-h-0 flex-1 overflow-auto py-0.5 text-[13px]"
        onContextMenu={(e) => {
          e.preventDefault();
          setMenu({ x: e.clientX, y: e.clientY, entry: null });
        }}
      >
        {rootError !== null && rootEntries === undefined ? (
          <div className="flex flex-col items-start gap-2 p-3 text-xs">
            <p role="alert" className="text-destructive break-all">{rootError}</p>
            <Button size="xs" variant="outline" onClick={() => { setRootError(null); void refreshAll(); }}>{t("重试")}</Button>
          </div>
        ) : rootEntries === undefined && editing === null ? (
          <p className="text-muted-foreground flex items-center gap-1.5 p-3 text-xs">
            <LoaderCircle className="size-3.5 animate-spin" />
            {t("读取目录…")}
          </p>
        ) : empty ? (
          <p className="text-muted-foreground p-3 text-xs">{t("空目录：右键或用上方按钮新建文件")}</p>
        ) : (
          rows.map((row) => {
            const pad = row.depth * INDENT + 4;
            if (row.kind === "loading") {
              return (
                <p key={`loading:${row.dir}`} className="text-muted-foreground flex h-[22px] items-center gap-1.5 text-xs" style={{ paddingLeft: pad + 16 }}>
                  <LoaderCircle className="size-3 animate-spin" />
                  {t("读取目录…")}
                </p>
              );
            }
            if (row.kind === "edit") {
              return (
                <div key="edit" className="flex h-[22px] items-center pr-1" style={{ paddingLeft: pad }}>
                  <span className="w-4 shrink-0" />
                  <FileKindIcon name={editValue} dir={row.isDir} className="text-muted-foreground mr-1.5" />
                  <input
                    autoFocus
                    value={editValue}
                    aria-label={row.isDir ? t("目录名") : t("文件名")}
                    spellCheck={false}
                    autoComplete="off"
                    className="border-ring bg-background h-full min-w-0 flex-1 rounded-sm border px-1 font-mono text-xs outline-none"
                    onChange={(e) => setEditValue(e.target.value)}
                    onFocus={(e) => {
                      // 改名时先选中扩展名之前的部分（VS Code 同款）。
                      const dot = e.currentTarget.value.lastIndexOf(".");
                      if (!row.isDir && dot > 0) e.currentTarget.setSelectionRange(0, dot);
                      else e.currentTarget.select();
                    }}
                    onBlur={submitEdit}
                    // 输入框里右键是浏览器自己的剪贴板菜单，不算点在空白处。
                    onContextMenu={(e) => e.stopPropagation()}
                    onKeyDown={(e) => {
                      if (e.key === "Enter") {
                        e.preventDefault();
                        submitEdit();
                      } else if (e.key === "Escape") {
                        e.preventDefault();
                        edit(null);
                      }
                    }}
                  />
                </div>
              );
            }
            const { entry, depth } = row;
            const open = entry.dir && expanded.has(entry.path);
            const fileLetter = entry.dir ? undefined : decorations.files.get(entry.path);
            const dirLetter = entry.dir ? decorations.dirs.get(entry.path) : undefined;
            const letter = fileLetter ?? dirLetter;
            const ignored = entry.ignored === true;
            const isSelected = !entry.dir && selected === entry.path;
            // 菜单开在这一行上：鼠标移进菜单后也留着选中描边，看得出菜单作用在谁身上。
            const isMenuTarget = menu?.entry?.path === entry.path;
            return (
              <div
                key={entry.path}
                role="treeitem"
                aria-level={depth + 1}
                aria-expanded={entry.dir ? open : undefined}
                aria-selected={isSelected}
                data-path={entry.path}
                tabIndex={entry.path === tabStop ? 0 : -1}
                title={`${entry.path}${entry.dir ? "" : ` · ${fmtBytes(entry.size)}`}${entry.mod_time === "" ? "" : ` · ${fmtTime(entry.mod_time)}`}${letter === undefined ? "" : ` · ${letterTitle(letter)}`}${ignored ? ` · ${t("已被 Git 忽略")}` : ""}`}
                className={cn(
                  "group/row flex h-[22px] cursor-pointer items-center pr-1 outline-none select-none focus-visible:ring-1 focus-visible:ring-ring focus-visible:ring-inset",
                  isSelected ? "bg-primary/15" : isMenuTarget ? "bg-muted" : "hover:bg-muted",
                  isMenuTarget && "ring-ring ring-1 ring-inset",
                )}
                style={{ paddingLeft: pad }}
                onFocus={() => setFocusPath(entry.path)}
                onClick={() => {
                  setFocusPath(entry.path);
                  if (entry.dir) toggle(entry);
                  else onOpen(entry);
                }}
                onKeyDown={(e) => onRowKey(e, entry, depth)}
                onContextMenu={(e) => {
                  e.preventDefault();
                  e.stopPropagation();
                  setFocusPath(entry.path);
                  setMenu({ x: e.clientX, y: e.clientY, entry });
                }}
              >
                <span className="flex w-4 shrink-0 items-center justify-center">
                  {entry.dir ? open ? <ChevronDown className="size-3.5" /> : <ChevronRight className="size-3.5" /> : null}
                </span>
                <FileKindIcon name={entry.name} dir={entry.dir} open={open} symlink={entry.symlink === true} className={cn("mr-1.5", entry.dir ? "text-primary/80" : "text-muted-foreground", ignored && "opacity-50")} />
                <span className={cn("min-w-0 flex-1 truncate", letter !== undefined ? letterTone(letter) : ignored && "text-muted-foreground", fileLetter === "D" && "line-through")}>{entry.name}</span>
                <button
                  type="button"
                  tabIndex={-1}
                  aria-label={t("{name} 的更多操作", { name: entry.name })}
                  title={t("更多操作")}
                  className={cn(
                    "text-muted-foreground hover:bg-accent hover:text-accent-foreground flex size-5 shrink-0 items-center justify-center rounded",
                    isMenuTarget ? "visible" : "invisible group-hover/row:visible",
                  )}
                  onClick={(e) => {
                    e.stopPropagation();
                    const rect = e.currentTarget.getBoundingClientRect();
                    setFocusPath(entry.path);
                    setMenu({ x: rect.left, y: rect.bottom, entry });
                  }}
                >
                  <EllipsisVertical className="size-3.5" />
                </button>
                {fileLetter !== undefined ? (
                  <span className={cn("w-4 shrink-0 text-center font-mono text-[11px] font-semibold", letterTone(fileLetter))}>{fileLetter}</span>
                ) : dirLetter !== undefined ? (
                  <span aria-hidden className={cn("w-4 shrink-0 text-center text-[11px]", letterTone(dirLetter))}>●</span>
                ) : (
                  <span className="w-4 shrink-0" />
                )}
              </div>
            );
          })
        )}
      </div>
      <input
        ref={uploadInput}
        type="file"
        multiple
        hidden
        onChange={(e) => {
          const dir = uploadDir.current;
          const files = Array.from(e.target.files ?? []);
          e.target.value = "";
          uploadDir.current = null;
          if (dir !== null && files.length > 0) void upload(dir, files);
        }}
      />
      {menu === null ? null : (
        <PointMenu key={`${menu.x},${menu.y}`} at={menu} onClose={() => setMenu(null)}>
          {menu.entry === null ? rootMenu : entryMenu(menu.entry)}
        </PointMenu>
      )}
    </div>
  );
}
