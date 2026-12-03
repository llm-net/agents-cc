// 工作空间 Git 面板：对齐 VS Code 源代码管理。顶上是仓库选择（文件树里发现了不止一个仓库时出现）与分支
// 工具栏（切换 / 新建分支、领先落后、更多里的抓取 / 拉取 / 推送与全部暂存），下面是提交说明（Ctrl/⌘+Enter
// 提交；没有暂存时确认后全部暂存再提交）、有上游且领先或落后时的「同步更改」、合并冲突 / 暂存的更改 / 更改
// 三组（行上悬停给出打开文件、放弃、暂存 / 取消暂存，点行在预览栏看 diff）与最近提交。全部经守护进程调用
// 主机上的 git；推拉用主机自己的凭据，要交互就直接失败并把 git 的原话显示出来。
//
// 仓库状态由页面经 useGitStatus 取（文件树的着色也用它，左栏不在 Git 页签时照样要）；分支与最近提交只在面板
// 可见时随仓库、刷新与动作重取。

import { ArrowDownUp, Check, ChevronDown, ChevronRight, Download, EllipsisVertical, FileText, FolderGit2, GitBranch, History, LoaderCircle, Minus, Plus, RefreshCw, Undo2, Upload, X } from "lucide-react";
import { useCallback, useEffect, useRef, useState } from "react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from "@/components/ui/dropdown-menu";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectSeparator, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Textarea } from "@/components/ui/textarea";
import * as api from "@/lib/api";
import { cn } from "@/lib/cn";
import { useConfirm } from "@/lib/confirm";
import { fmtTime, fmtTimeShort } from "@/lib/format";
import { t } from "@/lib/i18n";

import { FileKindIcon, baseName, dirName, displayPath } from "./file-kind";
import { type GitGroup, groupLetter, inChanges, inStaged, letterTitle, letterTone } from "./git-status";

export interface GitStatusState {
  status: api.GitStatus | null;
  error: string | null;
  loading: boolean;
  reload: () => void;
}

/**
 * 一个仓库的状态读数：换仓库清空重取，tick 变了重取；在取时再来的合成一次尾随，换仓库之后迟到的旧读数丢弃。
 * repo 为 null（不在仓库里）时没有读数。
 */
export function useGitStatus(con: api.DevConsole, repo: string | null, tick: number): GitStatusState {
  const [status, setStatus] = useState<api.GitStatus | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const target = useRef({ con, repo });
  target.current = { con, repo };
  const busy = useRef(false);
  const again = useRef(false);

  const load = useCallback((): void => {
    if (busy.current) {
      again.current = true;
      return;
    }
    const { con: c, repo: r } = target.current;
    if (r === null) return;
    const current = (): boolean => target.current.con === c && target.current.repo === r;
    busy.current = true;
    setLoading(true);
    c.gitStatus(r)
      .then(
        (st) => {
          if (!current()) return;
          setStatus(st);
          setError(null);
        },
        (err: unknown) => {
          if (current()) setError(api.errorMessage(err));
        },
      )
      .finally(() => {
        busy.current = false;
        setLoading(false);
        if (again.current || !current()) {
          again.current = false;
          load();
        }
      });
  }, []);

  useEffect(() => {
    setStatus(null);
    setError(null);
    load();
  }, [con, repo, load]);

  useEffect(() => {
    if (tick > 0) load();
  }, [tick, load]);

  return { status, error, loading, reload: load };
}

const NEW_BRANCH = "\u0000new";
const DETACHED = "\u0000detached";

interface RunOptions {
  after?: (result: unknown) => void;
  /** 动作改了工作树（放弃、切分支、拉取）：页面要连目录与打开的文件一起重取。 */
  touchesTree?: boolean;
}

export function GitPanel({
  console: con,
  repos,
  repo,
  onRepoChange,
  home,
  git,
  active,
  refresh,
  viewing,
  onOpenDiff,
  onOpenFile,
  onChanged,
}: {
  console: api.DevConsole;
  /** 文件树里发现的仓库顶层（绝对路径）。 */
  repos: string[];
  /** 选中的仓库；null = 没有仓库可选。 */
  repo: string | null;
  onRepoChange: (repo: string) => void;
  /** 家目录（仓库名折成 ~ 显示）。 */
  home: string | undefined;
  git: GitStatusState;
  /** 面板可见：可见才取分支与最近提交。 */
  active: boolean;
  /** 变了就在可见时重取分支与最近提交。 */
  refresh: number;
  /** 预览栏里正在看的 diff（高亮那一行）。 */
  viewing: { path: string; staged: boolean } | null;
  onOpenDiff: (entry: api.GitStatusEntry, staged: boolean) => void;
  /** 打开工作区里的文件（绝对路径）。 */
  onOpenFile: (path: string) => void;
  /** 动作之后：页面重取状态（touchesTree 时连目录与打开的文件一起）。 */
  onChanged: (touchesTree: boolean) => void;
}): React.ReactElement {
  const [log, setLog] = useState<api.GitCommit[]>([]);
  const [branches, setBranches] = useState<api.GitBranch[]>([]);
  const [busy, setBusy] = useState<string | null>(null);
  const [message, setMessage] = useState("");
  const [output, setOutput] = useState<string | null>(null);
  const [newBranch, setNewBranch] = useState<string | null>(null);
  const [collapsed, setCollapsed] = useState<Record<string, boolean>>({});
  const busyRef = useRef(busy);
  busyRef.current = busy;
  const confirm = useConfirm();
  const { status } = git;

  // 分支与最近提交：可见才取；换仓库先清掉上一个仓库的。
  const seq = useRef(0);
  useEffect(() => {
    setLog([]);
    setBranches([]);
    setNewBranch(null);
    setOutput(null);
  }, [con, repo]);
  useEffect(() => {
    if (!active || repo === null) return;
    const mine = ++seq.current;
    Promise.all([con.gitLog(repo, 30), con.gitBranches(repo)]).then(
      ([lg, br]) => {
        if (mine !== seq.current) return;
        setLog(lg.commits);
        setBranches(br.branches);
      },
      () => {
        // 状态读数那边会报错；这里不重复提示。
      },
    );
  }, [con, repo, active, refresh]);

  function run(name: string, fn: () => Promise<unknown>, opts: RunOptions = {}): void {
    if (busyRef.current !== null) return;
    busyRef.current = name;
    setBusy(name);
    fn().then(
      (result) => {
        busyRef.current = null;
        setBusy(null);
        opts.after?.(result);
        onChanged(opts.touchesTree === true);
      },
      (err: unknown) => {
        busyRef.current = null;
        setBusy(null);
        toast.error(api.errorMessage(err));
        onChanged(opts.touchesTree === true);
      },
    );
  }

  if (repo === null) {
    return <p className="text-muted-foreground p-4 text-xs leading-5">{t("文件树里还没有发现 Git 仓库。展开或换到仓库所在的目录，这里就能选它。")}</p>;
  }
  if (status === null) {
    return git.error !== null ? (
      <div className="flex flex-col items-start gap-2 p-4 text-xs">
        <p role="alert" className="text-destructive break-all">{git.error}</p>
        <Button size="xs" variant="outline" onClick={git.reload}>{t("重试")}</Button>
      </div>
    ) : (
      <p className="text-muted-foreground flex items-center gap-1.5 p-4 text-xs">
        <LoaderCircle className="size-3.5 animate-spin" />
        {t("读取仓库状态…")}
      </p>
    );
  }

  const root = repo;
  const conflicts = status.entries.filter((e) => e.conflict);
  const staged = status.entries.filter(inStaged);
  const changes = status.entries.filter(inChanges);
  const current = branches.find((b) => b.current)?.name ?? status.branch;
  const hasRemote = status.upstream !== undefined;
  const absPath = (p: string): string => `${status.root.replace(/\/+$/, "")}/${p}`;

  function remote(action: "fetch" | "pull" | "push"): void {
    run(action, () => con.gitRemote(root, action), {
      touchesTree: action === "pull",
      after: (r) => {
        setOutput((r as api.GitResult).output);
        toast(action === "pull" ? t("已拉取") : action === "push" ? t("已推送") : t("已抓取"));
      },
    });
  }

  function sync(): void {
    run(
      "sync",
      () => con.gitRemote(root, "pull").then((a) => con.gitRemote(root, "push").then((b) => [a.output, b.output].filter((s) => s !== "").join("\n"))),
      {
        touchesTree: true,
        after: (out) => {
          setOutput(out as string);
          toast(t("已同步"));
        },
      },
    );
  }

  function commit(): void {
    const msg = message.trim();
    if (msg === "" || busyRef.current !== null) return;
    const done = (): void => {
      setMessage("");
      toast(t("已提交"));
    };
    if (staged.length > 0) {
      run("commit", () => con.gitCommit(root, msg), { after: done });
      return;
    }
    if (changes.length === 0) return;
    // VS Code 的智能提交：没有暂存时问一句，全部暂存再提交。
    void confirm({
      title: t("没有暂存的更改"),
      body: <p>{t("暂存全部 {n} 项更改并直接提交？", { n: changes.length })}</p>,
      confirmText: t("全部暂存并提交"),
    }).then((ok) => {
      if (ok) run("commit", () => con.gitStage(root, [], false).then(() => con.gitCommit(root, msg)), { after: done });
    });
  }

  function discard(targets: api.GitStatusEntry[]): void {
    if (targets.length === 0) return;
    const one = targets.length === 1 ? targets[0] : undefined;
    void confirm({
      title: one === undefined ? t("放弃 {n} 个文件的改动？", { n: targets.length }) : t("放弃 {name} 的改动？", { name: baseName(one.path) }),
      body: (
        <p>
          {one === undefined
            ? t("已跟踪的文件恢复到最近一次提交，未跟踪的新文件会被删除，不可恢复。")
            : one.untracked
              ? t("这是未跟踪的新文件，放弃即删除，不可恢复。")
              : t("文件恢复到最近一次提交（已暂存的部分一并放弃），不可恢复。")}
        </p>
      ),
      confirmText: t("放弃改动"),
      danger: true,
    }).then((ok) => {
      if (ok) run("discard", () => con.gitDiscard(root, targets.map((e) => e.path)), { touchesTree: true });
    });
  }

  function stage(paths: string[], unstage: boolean): void {
    run(unstage ? "unstage" : "stage", () => con.gitStage(root, paths, unstage));
  }

  function checkout(value: string): void {
    if (value === NEW_BRANCH) {
      setNewBranch("");
      return;
    }
    if (value === current || value === DETACHED) return;
    run("checkout", () => con.gitCheckout(root, value, false), { touchesTree: true, after: () => toast(t("已切换到 {name}", { name: value })) });
  }

  const iconButton = (label: string, Icon: React.ComponentType<{ className?: string }>, onClick: () => void, disabled = false): React.ReactElement => (
    <button
      type="button"
      title={label}
      aria-label={label}
      disabled={disabled || busy !== null}
      className="text-muted-foreground hover:bg-accent hover:text-accent-foreground flex size-5 shrink-0 items-center justify-center rounded disabled:opacity-40"
      onClick={(e) => {
        e.stopPropagation();
        onClick();
      }}
    >
      <Icon className="size-3.5" />
    </button>
  );

  function fileRow(e: api.GitStatusEntry, group: GitGroup): React.ReactElement {
    const letter = groupLetter(e, group);
    const dir = dirName(e.path);
    const isStaged = group === "staged";
    const isViewing = viewing !== null && viewing.path === e.path && viewing.staged === isStaged;
    const deleted = letter === "D";
    return (
      <div
        key={`${group}:${e.path}`}
        role="button"
        tabIndex={0}
        title={`${e.orig_path === undefined ? e.path : `${e.orig_path} → ${e.path}`} · ${letterTitle(letter)}`}
        className={cn(
          "group/row flex h-[22px] cursor-pointer items-center gap-1 pr-1 pl-5 outline-none focus-visible:ring-1 focus-visible:ring-ring focus-visible:ring-inset",
          isViewing ? "bg-primary/15" : "hover:bg-muted",
        )}
        onClick={() => onOpenDiff(e, isStaged)}
        onKeyDown={(ev) => {
          if (ev.key === "Enter" || ev.key === " ") {
            ev.preventDefault();
            onOpenDiff(e, isStaged);
          }
        }}
      >
        <FileKindIcon name={baseName(e.path)} className="text-muted-foreground size-3.5" />
        <span className={cn("shrink-0 truncate", letterTone(letter), deleted && "line-through")}>{baseName(e.path)}</span>
        <span className="text-muted-foreground min-w-0 flex-1 truncate text-[11px]">{dir}</span>
        <span className="hidden shrink-0 items-center group-focus-within/row:flex group-hover/row:flex">
          {iconButton(t("打开文件"), FileText, () => onOpenFile(absPath(e.path)), deleted)}
          {group === "changes" ? iconButton(t("放弃改动"), Undo2, () => discard([e])) : null}
          {group === "changes" ? iconButton(t("暂存"), Plus, () => stage([e.path], false)) : null}
          {group === "staged" ? iconButton(t("取消暂存"), Minus, () => stage([e.path], true)) : null}
          {group === "conflict" ? iconButton(t("标记为已解决（暂存）"), Plus, () => stage([e.path], false)) : null}
        </span>
        <span className={cn("w-4 shrink-0 text-center font-mono text-[11px] font-semibold", letterTone(letter))}>{letter}</span>
      </div>
    );
  }

  function section(key: string, title: string, count: number, actions: React.ReactNode, body: React.ReactNode, icon?: React.ReactNode): React.ReactElement {
    const open = collapsed[key] !== true;
    return (
      <div>
        <div
          role="button"
          tabIndex={0}
          aria-expanded={open}
          className="group/sec hover:bg-muted flex h-[22px] cursor-pointer items-center gap-1 pr-1 pl-1 outline-none select-none focus-visible:ring-1 focus-visible:ring-ring focus-visible:ring-inset"
          onClick={() => setCollapsed((prev) => ({ ...prev, [key]: open }))}
          onKeyDown={(ev) => {
            if (ev.key === "Enter" || ev.key === " ") {
              ev.preventDefault();
              setCollapsed((prev) => ({ ...prev, [key]: open }));
            }
          }}
        >
          {open ? <ChevronDown className="size-3.5 shrink-0" /> : <ChevronRight className="size-3.5 shrink-0" />}
          {icon}
          <span className="text-[11px] font-semibold">{title}</span>
          <span className="ml-auto hidden items-center group-focus-within/sec:flex group-hover/sec:flex">{actions}</span>
          <span className="bg-muted text-muted-foreground ml-auto rounded-full px-1.5 text-[10px] leading-4 tabular-nums group-focus-within/sec:ml-0 group-hover/sec:ml-0">{count}</span>
        </div>
        {open ? body : null}
      </div>
    );
  }

  const aheadBehind = hasRemote && (status.ahead > 0 || status.behind > 0);

  return (
    <div className="flex h-full min-h-0 flex-col text-[13px]">
      {repos.length > 1 ? (
        <div className="flex items-center gap-1 border-b px-2 py-1">
          <FolderGit2 className="text-muted-foreground size-3.5 shrink-0" />
          <Select value={repo} disabled={busy !== null} onValueChange={onRepoChange}>
            <SelectTrigger size="sm" aria-label={t("仓库")} className="hover:bg-muted h-6 min-w-0 flex-1 border-none bg-transparent px-1.5 font-mono text-xs shadow-none dark:bg-transparent">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {repos.map((r) => (
                <SelectItem key={r} value={r} className="font-mono text-xs">{displayPath(r, undefined, home)}</SelectItem>
              ))}
            </SelectContent>
          </Select>
          <span className="text-muted-foreground shrink-0 text-[10px]">{t("{n} 个仓库", { n: repos.length })}</span>
        </div>
      ) : null}

      <div className="flex items-center gap-1 border-b px-2 py-1">
        <GitBranch className="text-muted-foreground size-3.5 shrink-0" />
        <Select value={status.detached ? DETACHED : current} disabled={busy !== null} onValueChange={checkout}>
          <SelectTrigger size="sm" aria-label={t("分支")} title={status.upstream ?? undefined} className="hover:bg-muted h-6 min-w-0 flex-1 border-none bg-transparent px-1.5 font-mono text-xs shadow-none dark:bg-transparent">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {status.detached ? <SelectItem value={DETACHED} disabled className="text-xs">{t("游离 HEAD")}</SelectItem> : null}
            {branches.map((b) => (
              <SelectItem key={b.name} value={b.name} className="font-mono text-xs">{b.name}</SelectItem>
            ))}
            {!status.detached && !branches.some((b) => b.name === current) ? <SelectItem value={current} className="font-mono text-xs">{current}</SelectItem> : null}
            <SelectSeparator />
            <SelectItem value={NEW_BRANCH} className="text-xs">{t("新建分支…")}</SelectItem>
          </SelectContent>
        </Select>
        {aheadBehind ? (
          <span className="text-muted-foreground shrink-0 font-mono text-[10px] tabular-nums" title={t("相对 {upstream}：领先 {ahead}，落后 {behind}", { upstream: status.upstream ?? "", ahead: status.ahead, behind: status.behind })}>
            {status.behind > 0 ? `↓${status.behind}` : ""}
            {status.ahead > 0 ? `↑${status.ahead}` : ""}
          </span>
        ) : null}
        <Button size="icon-xs" variant="ghost" className="text-muted-foreground" title={t("刷新")} aria-label={t("刷新")} onClick={() => onChanged(false)}>
          <RefreshCw className={cn(git.loading && "animate-spin")} />
        </Button>
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button size="icon-xs" variant="ghost" className="text-muted-foreground" title={t("更多操作")} aria-label={t("更多操作")} disabled={busy !== null}>
              <EllipsisVertical />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" className="min-w-40">
            <DropdownMenuItem onSelect={() => remote("fetch")}><RefreshCw />{t("抓取")}</DropdownMenuItem>
            <DropdownMenuItem onSelect={() => remote("pull")}><Download />{t("拉取")}</DropdownMenuItem>
            <DropdownMenuItem onSelect={() => remote("push")}><Upload />{t("推送")}</DropdownMenuItem>
            <DropdownMenuItem disabled={!hasRemote} onSelect={sync}><ArrowDownUp />{t("同步（拉取再推送）")}</DropdownMenuItem>
            <DropdownMenuSeparator />
            <DropdownMenuItem disabled={changes.length === 0} onSelect={() => stage([], false)}><Plus />{t("全部暂存")}</DropdownMenuItem>
            <DropdownMenuItem disabled={staged.length === 0} onSelect={() => stage([], true)}><Minus />{t("全部取消暂存")}</DropdownMenuItem>
            <DropdownMenuItem variant="destructive" disabled={changes.length === 0} onSelect={() => discard(changes)}><Undo2 />{t("放弃全部改动")}</DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      </div>

      {newBranch === null ? null : (
        <form
          className="flex items-center gap-1 border-b px-2 py-1"
          onSubmit={(ev) => {
            ev.preventDefault();
            const name = newBranch.trim();
            if (name === "") return;
            run("branch", () => con.gitCheckout(root, name, true), {
              touchesTree: true,
              after: () => {
                setNewBranch(null);
                toast(t("已创建并切换到 {name}", { name }));
              },
            });
          }}
        >
          <Input
            autoFocus
            value={newBranch}
            placeholder={t("新分支名（从当前分支创建）")}
            aria-label={t("新分支名")}
            className="h-7 min-w-0 flex-1 font-mono text-xs"
            spellCheck={false}
            autoComplete="off"
            onChange={(e) => setNewBranch(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Escape") setNewBranch(null);
            }}
          />
          <Button type="submit" size="xs" disabled={busy !== null || newBranch.trim() === ""}>
            {busy === "branch" ? <LoaderCircle className="animate-spin" /> : null}
            {t("创建")}
          </Button>
          <Button type="button" size="icon-xs" variant="ghost" title={t("取消")} aria-label={t("取消")} onClick={() => setNewBranch(null)}>
            <X />
          </Button>
        </form>
      )}

      <div className="min-h-0 flex-1 overflow-y-auto pb-2">
        <div className="flex flex-col gap-1.5 p-2">
          <Textarea
            value={message}
            rows={2}
            spellCheck={false}
            placeholder={t("提交说明（Ctrl+Enter 提交到 {branch}）", { branch: status.detached ? "HEAD" : current })}
            aria-label={t("提交说明")}
            className="min-h-0 resize-y px-2 py-1.5 text-xs"
            onChange={(e) => setMessage(e.target.value)}
            onKeyDown={(e) => {
              if ((e.ctrlKey || e.metaKey) && e.key === "Enter") {
                e.preventDefault();
                commit();
              }
            }}
          />
          <Button
            size="sm"
            className="h-7 w-full"
            disabled={busy !== null || message.trim() === "" || (staged.length === 0 && changes.length === 0)}
            title={staged.length === 0 && changes.length > 0 ? t("没有暂存的更改：提交前会问是否全部暂存") : undefined}
            onClick={commit}
          >
            {busy === "commit" ? <LoaderCircle className="animate-spin" /> : <Check />}
            {staged.length > 0 ? t("提交已暂存") : t("提交")}
          </Button>
          {aheadBehind ? (
            <Button size="sm" variant="outline" className="h-7 w-full" disabled={busy !== null} onClick={sync}>
              {busy === "sync" ? <LoaderCircle className="animate-spin" /> : <ArrowDownUp />}
              {t("同步更改")}
              <span className="font-mono text-xs tabular-nums">
                {status.behind > 0 ? `↓${status.behind}` : ""}
                {status.ahead > 0 ? ` ↑${status.ahead}` : ""}
              </span>
            </Button>
          ) : null}
          {busy !== null && busy !== "commit" && busy !== "sync" ? (
            <p className="text-muted-foreground flex items-center gap-1.5 text-xs">
              <LoaderCircle className="size-3 animate-spin" />
              {t("git 正在执行…")}
            </p>
          ) : null}
          {output === null ? null : (
            <div className="bg-muted/60 rounded-md border">
              <div className="flex items-center px-2 py-0.5 text-[11px]">
                <span className="font-medium">{t("git 输出")}</span>
                <button type="button" title={t("关闭")} aria-label={t("关闭")} className="text-muted-foreground hover:text-foreground ml-auto" onClick={() => setOutput(null)}>
                  <X className="size-3.5" />
                </button>
              </div>
              <pre className="max-h-32 overflow-auto px-2 pb-1.5 font-mono text-[11px] whitespace-pre-wrap">{output === "" ? t("（无输出）") : output}</pre>
            </div>
          )}
          {git.error === null ? null : <p role="alert" className="text-destructive text-xs break-all">{git.error}</p>}
        </div>

        {conflicts.length === 0
          ? null
          : section("conflict", t("合并冲突"), conflicts.length, iconButton(t("全部标记为已解决"), Plus, () => stage(conflicts.map((e) => e.path), false)), conflicts.map((e) => fileRow(e, "conflict")))}
        {staged.length === 0
          ? null
          : section("staged", t("暂存的更改"), staged.length, iconButton(t("全部取消暂存"), Minus, () => stage([], true)), staged.map((e) => fileRow(e, "staged")))}
        {section(
          "changes",
          t("更改"),
          changes.length,
          <>
            {iconButton(t("放弃全部改动"), Undo2, () => discard(changes), changes.length === 0)}
            {iconButton(t("全部暂存"), Plus, () => stage([], false), changes.length === 0)}
          </>,
          changes.length === 0 ? <p className="text-muted-foreground py-0.5 pl-5 text-xs">{t("工作树干净")}</p> : changes.map((e) => fileRow(e, "changes")),
        )}
        {section(
          "history",
          t("最近提交"),
          log.length,
          null,
          log.length === 0 ? (
            <p className="text-muted-foreground py-0.5 pl-5 text-xs">{t("还没有提交")}</p>
          ) : (
            log.map((c) => (
              <div key={c.hash} className="hover:bg-muted flex h-[22px] items-center gap-2 pr-2 pl-5 text-xs" title={`${c.hash}\n${c.author} · ${fmtTime(c.date)}\n\n${c.subject}`}>
                <code className="text-muted-foreground shrink-0 font-mono text-[11px]">{c.short}</code>
                <span className="min-w-0 flex-1 truncate">{c.subject}</span>
                <span className="text-muted-foreground shrink-0 text-[10px] tabular-nums">{fmtTimeShort(c.date)}</span>
              </div>
            ))
          ),
          <History className="text-muted-foreground size-3.5 shrink-0" />,
        )}
      </div>
    </div>
  );
}
