// 智能体 · 工作空间：打开一个工作空间。id 在查询串 ?id=<id>，从「工作空间管理」清单的「打开」进入。
//
// 按类型分流：创作工作空间（kind = studio）是 features/studio/workbench.tsx（对话列表、智能体对话、
// 素材库，对话 id 在 ?chat=），标题栏多一个「配置媒体生成能力」（features/studio/media-config.tsx）；
// 开发工作空间（kind = dev）是下面的 Workbench；项目工作空间（kind = project）是 ProjectWorkbench——同一个
// Workbench 再挂上任务编排。
//
// 标题栏不带面包屑、整行靠左：返回、类型徽标（features/workspaces/header.tsx，开发 / 项目 / 创作各一个色相，悬停看
// 所在主机与路径）、空间名、仓库地址（新窗口打开仓库网页，悬停看原地址与分支），再是动作按钮。
//
// 进页收起左侧菜单。开发工作空间左边「文件 / Git」两个页签（都常驻挂载，切页签不丢展开的目录与提交说明）：
// 「文件」是懒加载的目录树（file-tree.tsx，树根缺省是工作空间根；标题行的路径能往上换根，存量布局 layout = dir
// 钉在工作空间以内，独占主机的新布局 layout = host 放开到家目录），文件按 Git 状态着色；「Git」是 VS Code
// 源代码管理式的面板（git-panel.tsx），仓库从文件树读到的目录里发现、缺省是工作空间根所在的仓库。仓库状态由
// 本页取一份，Git 面板与文件树的着色共用。右边 tmux 终端（只列本工作空间的会话 ws-<name>-main 与
// ws-<name>-t<n>，标签上显示 main / t<n>；不自动开终端，起始目录就是工作空间），最右是「活动终端」栏
// （features/workspaces/active-terminals.tsx：开着终端的开发 / 项目工作空间，点一行切过去，有未保存的改动先确认），
// 按 18%、68%、14% 分宽；打开文件或在 Git 面板点开一个改动时终端左边多出预览栏（18%、25%、43%、14%）：文件是
// 预览 / 编辑（editor.tsx），改动是 diff（diff-view.tsx）；关掉就收起、宽度还给终端，有未保存的改动时换内容或关闭
// 先确认。「文件 / Git」与「活动终端」两栏都可以收成一条窄栏（标题行里的按钮，或把分隔条拖到最窄），把宽度让给终端
// 与对话；窄栏上的按钮展开（「文件 / Git」并切到对应标签）。打开着预览栏时终端也能这样收成窄栏，把宽度让给预览：
// 终端面板常驻挂载（只隐藏，会话、对话与草稿不丢，接着的 tmux 尺寸不动），窄栏上的提示点标出开发工具在等待确认；关掉预览栏
// 时终端照常占满，再打开预览栏时回到收起的样子；从任务面板打开对话时自动展开。没有预览栏时没有东西接手宽度，不能收。
// 文件、Git 与终端都经这台主机的 devd 透传（features/devconsole/*），图片预览与下载经主机文件的原字节端点，
// 音视频播放与 diff 里变更前 / 后的图片经 devd 的原字节端点（console/fs/raw、console/git/show）；
// 主机的 devd 不可用时给出去处。终端面板里与 tmux 标签并排的是对话标签（chat-panel.tsx，经
// /admin/v1/workspaces/{id}/devchat 在工作节点上拉起开发工具的无头协议模式）。目录与 Git 读数在进页、展开与
// 换根、动作之后重取；主机上谁改的都算（终端、对话、任务编排、别的进程），由文件监视推来（fs-watch.ts：devd
// 用 inotify 监视文件树看得见的目录与 Git 面板选中的仓库），按 code-server 的节奏落地——变了的目录 500 ms 后重读、
// git status 与打开的 diff 1 秒后重取、暂存区或引用变了再重取最近提交与分支，期间再来的并进同一次。监视没接通
// （主机 devd 版本旧等）时退回对话里改了文件或跑了命令才重取（节流约 1 秒）。编辑区里打开的文件只在 Git 动作改了
// 工作树时重读；终端面板的会话清单每 5 秒重取一次以探测会话里的开发工具（见 terminal-panel.tsx）。
//
// 任务编排只在项目工作空间里（docs/firmware/devtask.md#界面）：ProjectWorkbench 挂一次 use-devtask.ts（概览进页
// 取一次，任务、需求池与收件箱待处理数按 revision 陪等，页面挂载期间生效），交给终端面板（「主对话」「编排」两个
// 固定标签、执行对话标签）与左栏第三个页签「任务」（task-panel.tsx：任务清单、任务详情、需求池）。「任务编排
// 设置」弹框（task-settings-dialog.tsx）挂在 ProjectWorkbench 里，标题栏的「任务编排设置」按钮（工作台挂着才有：
// ProjectWorkbench 挂载期间把打开弹框的入口交给页面）、任务页签的引导卡片与角色对话都能打开它；
// 任务详情里的「打开执行对话」经 focus 请求切到终端面板里对应的标签。开发工作空间不挂这些：左栏只有「文件 /
// Git」，终端面板只有 tmux 与普通对话标签。
//
// Firecracker 节点上的 VM 工作空间：进页向 vmd 读一次 VM 状态（GET …/vm），没在运行就给出「启动」按钮，不自动
// 启动；在跑才挂工作台。VM 里开发工具与直连主机一样可以经 gate 或直接启动。
//
// 标题栏的「工具配置」按钮打开这个工作空间的「工具配置」弹框（pages/host-tools.tsx 的 WorkspaceToolsDialog）：它独占的
// 那台主机上的 devd、git、tmux、gate 与开发工具都在那里查看与安装，每个开发工具经 gate 还是直接启动也在那里设（终端面板
// 「新建」弹框照它启动、弹框里的「设置启动方式」也打开它）；devd 不可用时的提示也打开它。关掉弹框后重取一次
// 工作空间（VM 工作空间另重读一次 VM 状态），devd 装好或 VM 在弹框里启动了就直接进工作台。

import { ArrowLeftIcon, BoxesIcon, FolderIcon, GitBranchIcon, ListTodoIcon, Loader2Icon, PanelLeftCloseIcon, PanelLeftOpenIcon, PanelRightOpenIcon, PlayIcon, RefreshCwIcon, Settings2Icon, TerminalIcon, WrenchIcon } from "lucide-react";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { usePanelRef } from "react-resizable-panels";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import { ResizableHandle, ResizablePanel, ResizablePanelGroup } from "@/components/ui/resizable";
import { useSidebar } from "@/components/ui/sidebar";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { DiffView } from "@/features/devconsole/diff-view";
import { FileViewer } from "@/features/devconsole/editor";
import { inside } from "@/features/devconsole/file-kind";
import { FileTree } from "@/features/devconsole/file-tree";
import { type FsChange, useFsWatch } from "@/features/devconsole/fs-watch";
import { GitPanel, useGitStatus } from "@/features/devconsole/git-panel";
import { gitDecorations } from "@/features/devconsole/git-status";
import { TaskPanel, taskNeedsUser } from "@/features/devconsole/task-panel";
import { TaskSettingsDialog } from "@/features/devconsole/task-settings-dialog";
import { type ChatFocusRequest, TerminalPanel, sessionInScope } from "@/features/devconsole/terminal-panel";
import { type DevTaskHub, useDevTask } from "@/features/devconsole/use-devtask";
import { MediaConfigButton } from "@/features/studio/media-config";
import { StudioWorkbench } from "@/features/studio/workbench";
import { ActiveTerminals, sameSessions } from "@/features/workspaces/active-terminals";
import { RepoAddress, WorkspaceKindBadge, workspaceKindLabel } from "@/features/workspaces/header";
import { vmStateBadge } from "@/features/workspaces/vm-state";
import * as api from "@/lib/api";
import { cn } from "@/lib/cn";
import { useConfirm } from "@/lib/confirm";
import { t } from "@/lib/i18n";
import { navigate, useLocationSearch } from "@/lib/router";
import { useResource } from "@/lib/use-resource";

import { WorkspaceToolsDialog } from "./host-tools";
import { PageHeader } from "./page-shell";

type LeftTab = "file" | "git" | "task";

/** 文件监视推来改动后多久重读目录、重取 Git：对齐 code-server 资源管理器的 500 ms 与 git 扩展的 1 秒。 */
const TREE_REACT_DELAY = 500;
const GIT_REACT_DELAY = 1000;

/** 终端栏展开时的宽度下限；为什么按视口算见 Workbench 里中间那一格的注释。 */
const TERMINAL_MIN_WIDTH = "20vw";

/** 左栏页签；「任务」只在项目工作空间里有。 */
function leftTab(v: string, withTask: boolean): LeftTab {
  return v === "git" ? "git" : v === "task" && withTask ? "task" : "file";
}

/** 项目工作空间的任务编排：读数、「打开这个对话」请求与打开「任务编排设置」。开发工作空间没有它。 */
interface Orchestration {
  hub: DevTaskHub;
  focus: ChatFocusRequest | null;
  openChat: (chat: api.DevChat) => void;
  openSettings: () => void;
}

/** 去掉末尾的 /（根目录 / 除外）。 */
function trimSlash(path: string): string {
  const p = path.replace(/\/{2,}/g, "/").replace(/\/+$/, "");
  return p === "" ? "/" : p;
}

/**
 * 文件树的上界：存量布局（dir）钉在工作空间目录以内；独占主机的新布局（host）放开到家目录——工作空间根固定是
 * ~/workspace，家目录就是路径去掉末尾的 /workspace（参考仓库 ~/repos、任务 worktree ~/.llmgate/worktrees 都在家目录里）。
 * 路径不是这个形状、或家目录会是 /（登录用户的家目录就是根）时退回工作空间根：文件树永远不放开到 /。
 */
function treeTop(ws: api.Workspace): string {
  const path = trimSlash(ws.path);
  if (ws.layout !== "host" || !path.endsWith("/workspace")) return path;
  const home = path.slice(0, -"/workspace".length);
  return home === "" || home === "/" ? path : home;
}

/** 预览栏里打开的东西：一个文件，或 Git 面板点开的一个文件的 diff。 */
type Viewer =
  | { kind: "file"; path: string; size?: number | undefined; modTime?: string | undefined; movedFrom?: string | undefined }
  | { kind: "diff"; repo: string; entry: api.GitStatusEntry; staged: boolean }
  | null;

function Workbench({ ws, orchestration, gateDenied, onOpenTools }: {
  ws: api.Workspace;
  orchestration?: Orchestration | undefined;
  /** gate 保存的那把密钥不能经 gate 启动的工具 → 原因（进页与关掉工具配置后各读一次）。 */
  gateDenied: ReadonlyMap<api.DevTool, string>;
  onOpenTools: () => void;
}): React.ReactElement {
  const con = useMemo(() => api.devConsole(ws.host_id), [ws.host_id]);
  // 工作空间根：终端与对话的 cwd、文件树缺省的根。文件树能往上换到的上界另见 treeTop。
  const root = trimSlash(ws.path);
  const top = treeTop(ws);
  // 上界是家目录时显示成 ~。
  const home = top !== root ? top : undefined;
  const [treeDir, setTreeDir] = useState(root);
  const [viewer, setViewer] = useState<Viewer>(null);
  const [tab, setTab] = useState<LeftTab>("file");
  const filesRef = usePanelRef();
  const [filesCollapsed, setFilesCollapsed] = useState(false);
  const spacesRef = usePanelRef();
  const [spacesCollapsed, setSpacesCollapsed] = useState(false);
  const terminalRef = usePanelRef();
  const [terminalCollapsed, setTerminalCollapsed] = useState(false);
  // 终端面板报来的本工作空间会话：右栏「活动终端」里当前这一行用它（没变就不更新，免得每 5 秒重渲染整个工作台）。
  const prefix = api.workspaceSessionPrefix(ws);
  const [liveSessions, setLiveSessions] = useState<api.TmuxSession[] | null>(null);
  const onSessions = useCallback(
    (list: api.TmuxList) => {
      const mine = list.sessions.filter((x) => sessionInScope(prefix, x.name));
      setLiveSessions((prev) => (prev !== null && sameSessions(prev, mine) ? prev : mine));
    },
    [prefix],
  );
  // 终端栏收着时窄栏上的提示：开发工具停在审批或选择提示上，人要回到终端才看得见。
  const sessionCount = liveSessions?.length ?? 0;
  const toolWaiting = liveSessions?.some((x) => x.tool !== undefined && x.state === "waiting") ?? false;
  // expand() 恢复的是收起前的百分比：中间这一格之后被拖窄的话，换算下来低于下限的吸附点，又弹回窄栏，这时按下限展开。
  const expandTerminal = useCallback(() => {
    const panel = terminalRef.current;
    panel?.expand();
    if (panel?.isCollapsed()) panel.resize(TERMINAL_MIN_WIDTH);
  }, [terminalRef]);
  // 任务面板请打开一个对话：对话在终端面板里，收着就先展开。
  const chatFocus = orchestration?.focus ?? null;
  useEffect(() => {
    if (chatFocus !== null) expandTerminal();
  }, [chatFocus, expandTerminal]);
  // 三种重取：目录（文件树看得见的部分）、Git 读数（状态、分支与最近提交、打开的 diff）、打开的文件。
  const [treeTick, setTreeTick] = useState(0);
  const [gitTick, setGitTick] = useState(0);
  const [fileTick, setFileTick] = useState(0);
  // 文件监视推来的改动：变了的目录（只重读它们）、工作树（git status 与打开的 diff）、暂存区与引用（另加最近提交与分支）。
  const [treeChanges, setTreeChanges] = useState<{ seq: number; dirs: string[] }>({ seq: 0, dirs: [] });
  const [liveTick, setLiveTick] = useState(0);
  const [refsTick, setRefsTick] = useState(0);
  const [watchDirs, setWatchDirs] = useState<string[]>([]);
  // 文件树读到的每层目录所在的仓库：Git 面板从中选仓库，缺省是工作空间根所在的那个。
  const [gitRoots, setGitRoots] = useState<Record<string, string>>({});
  const [pickedRepo, setPickedRepo] = useState<string | null>(null);
  const dirty = useRef(false);
  const confirm = useConfirm();
  // 项目工作空间：左栏多一个「任务」页签，标出没结束的任务数与等你处理的数。
  const openTasks = (orchestration?.hub.tasks ?? []).filter((x) => !api.devTaskTerminal(x.status));
  const needUser = openTasks.filter(taskNeedsUser).length;

  const onGitRoot = useCallback((dir: string, gitRoot: string | undefined) => {
    setGitRoots((prev) => {
      if (gitRoot === undefined) {
        if (!(dir in prev)) return prev;
        const { [dir]: _gone, ...rest } = prev;
        return rest;
      }
      return prev[dir] === gitRoot ? prev : { ...prev, [dir]: gitRoot };
    });
  }, []);
  const repos = useMemo(() => {
    const own = gitRoots[root];
    const rest = [...new Set(Object.values(gitRoots))].filter((r) => r !== own).sort();
    return own === undefined ? rest : [own, ...rest];
  }, [gitRoots, root]);
  const repo = pickedRepo !== null && repos.includes(pickedRepo) ? pickedRepo : (repos[0] ?? null);
  const git = useGitStatus(con, repo, gitTick + liveTick);
  const decorations = useMemo(() => gitDecorations(git.status), [git.status]);
  const changeCount = git.status?.entries.length ?? 0;

  /** 展开「文件 / Git（/ 任务）」一栏并切到 which。 */
  function expandFiles(which: LeftTab): void {
    setTab(which);
    filesRef.current?.expand();
  }

  const onDirtyChange = useCallback((d: boolean) => {
    dirty.current = d;
  }, []);

  /** 预览栏换内容前：有未保存的改动先问一句。 */
  function guard(fn: () => void, closing = false): void {
    if (!dirty.current) {
      fn();
      return;
    }
    void confirm({
      title: t("放弃未保存的改动？"),
      body: <p>{closing ? t("关闭后这个文件里没保存的改动会丢失。") : t("打开别的内容后，这个文件里没保存的改动会丢失。")}</p>,
      confirmText: closing ? t("放弃并关闭") : t("放弃并打开"),
      danger: true,
    }).then((ok) => {
      if (!ok) return;
      dirty.current = false;
      fn();
    });
  }

  /** 文件树给大小与修改时间（预览栏据此决定先不读、先确认还是直接预览）；Git 面板与 diff 不给，预览栏自己问。 */
  function openFile(path: string, size?: number, modTime?: string): void {
    if (viewer?.kind === "file" && viewer.path === path) return;
    guard(() => setViewer({ kind: "file", path, size, modTime: modTime === "" ? undefined : modTime }));
  }

  function openDiff(entry: api.GitStatusEntry, staged: boolean): void {
    if (repo === null) return;
    if (viewer?.kind === "diff" && viewer.repo === repo && viewer.entry.path === entry.path && viewer.staged === staged) return;
    guard(() => setViewer({ kind: "diff", repo, entry, staged }));
  }

  // 文件树改名 / 删除命中打开的文件（或它的上级目录）：跟着换路径（编辑内容留着）/ 关掉（文件已经没了）。
  const onPathMoved = useCallback((from: string, to: string) => {
    setViewer((v) => (v?.kind === "file" && inside(from, v.path) ? { ...v, path: to + v.path.slice(from.length), movedFrom: v.path } : v));
  }, []);
  const onPathRemoved = useCallback((path: string) => {
    setViewer((v) => {
      if (v?.kind !== "file" || !inside(path, v.path)) return v;
      dirty.current = false;
      return null;
    });
  }, []);

  // 重取看得见的目录与 Git 读数（打开的 diff 跟着刷新）；打开的文件不重读，已写的提交说明不受影响。
  const resync = useCallback(() => {
    setTreeTick((k) => k + 1);
    setGitTick((k) => k + 1);
  }, []);

  // 文件监视推来的改动按 code-server 的节奏落地：头一批到了才起计时，计时内再来的并进同一次。
  const pendingDirs = useRef(new Set<string>());
  const pendingRefs = useRef(false);
  const treeTimer = useRef<number | undefined>(undefined);
  const gitTimer = useRef<number | undefined>(undefined);
  const onWatchChange = useCallback((c: FsChange) => {
    if (c.dirs.length > 0) {
      for (const d of c.dirs) pendingDirs.current.add(d);
      treeTimer.current ??= window.setTimeout(() => {
        treeTimer.current = undefined;
        const dirs = [...pendingDirs.current];
        pendingDirs.current.clear();
        setTreeChanges((p) => ({ seq: p.seq + 1, dirs }));
      }, TREE_REACT_DELAY);
    }
    if (c.repo || c.git) {
      if (c.git) pendingRefs.current = true;
      gitTimer.current ??= window.setTimeout(() => {
        gitTimer.current = undefined;
        setLiveTick((k) => k + 1);
        if (pendingRefs.current) {
          pendingRefs.current = false;
          setRefsTick((k) => k + 1);
        }
      }, GIT_REACT_DELAY);
    }
  }, []);
  useEffect(
    () => () => {
      window.clearTimeout(treeTimer.current);
      window.clearTimeout(gitTimer.current);
    },
    [],
  );
  const watch = useFsWatch({ url: con.watchURL(), dirs: watchDirs, repo, onChange: onWatchChange, onResync: resync });

  // 对话里改了文件或跑了命令：文件监视整份接通时它已经报了，否则重取一次。
  function workspaceChanged(): void {
    if (watch.state === "live" && !watch.partial) return;
    resync();
  }

  const viewerOpen = viewer !== null;

  return (
    <ResizablePanelGroup orientation="horizontal" className="min-h-0 flex-1">
      <ResizablePanel
        id="files"
        defaultSize="18%"
        minSize="12%"
        collapsible
        collapsedSize="2.5rem"
        panelRef={filesRef}
        onResize={() => setFilesCollapsed(filesRef.current?.isCollapsed() ?? false)}
        className="bg-card border-r"
      >
        {filesCollapsed ? (
          <div className="flex h-full flex-col items-center gap-1 py-1">
            <Button size="icon-sm" variant="ghost" aria-label={t("展开文件与 Git 栏")} title={t("展开文件与 Git 栏")} onClick={() => expandFiles(tab)}>
              <PanelLeftOpenIcon />
            </Button>
            <Button size="icon-sm" variant="ghost" className="text-muted-foreground" aria-label={t("文件")} title={t("文件")} onClick={() => expandFiles("file")}>
              <FolderIcon />
            </Button>
            <Button size="icon-sm" variant="ghost" className="text-muted-foreground relative" aria-label="Git" title={changeCount > 0 ? t("Git：{n} 项改动", { n: changeCount }) : "Git"} onClick={() => expandFiles("git")}>
              <GitBranchIcon />
              {changeCount > 0 ? <span className="bg-signal-alert absolute top-1 right-1 size-1.5 rounded-full" aria-hidden /> : null}
            </Button>
            {orchestration === undefined ? null : (
              <Button size="icon-sm" variant="ghost" className="text-muted-foreground relative" aria-label={t("任务")} title={t("任务")} onClick={() => expandFiles("task")}>
                <ListTodoIcon />
                {needUser > 0 ? <span className="bg-signal-alert absolute top-1 right-1 size-1.5 rounded-full" aria-hidden /> : null}
              </Button>
            )}
          </div>
        ) : null}
        <Tabs value={tab} onValueChange={(v) => setTab(leftTab(v, orchestration !== undefined))} className={filesCollapsed ? "hidden" : "flex h-full min-h-0 flex-col gap-0"}>
          <div className="flex items-center gap-1 pr-1">
            <TabsList className="m-1 self-start">
              <TabsTrigger value="file">{t("文件")}</TabsTrigger>
              <TabsTrigger value="git" title={changeCount > 0 ? t("Git：{n} 项改动", { n: changeCount }) : undefined}>
                Git
                {changeCount === 0 ? null : <span className="text-muted-foreground rounded-full px-1 text-[10px] leading-4 tabular-nums">{changeCount}</span>}
              </TabsTrigger>
              {orchestration === undefined ? null : (
                <TabsTrigger value="task" title={needUser > 0 ? t("{n} 个任务等你处理", { n: needUser }) : t("任务编排的任务与需求池")}>
                  {t("任务")}
                  {openTasks.length === 0 ? null : (
                    <span className={cn("rounded-full px-1 text-[10px] leading-4 tabular-nums", needUser > 0 ? "bg-signal-alert/15 text-signal-alert" : "text-muted-foreground")}>{openTasks.length}</span>
                  )}
                </TabsTrigger>
              )}
            </TabsList>
            <Button
              size="icon-xs"
              variant="ghost"
              className="text-muted-foreground ml-auto"
              aria-label={t("收起文件与 Git 栏")}
              title={t("收起文件与 Git 栏，把宽度让给终端与对话")}
              onClick={() => filesRef.current?.collapse()}
            >
              <PanelLeftCloseIcon />
            </Button>
          </div>
          {/* 两个面板都常驻挂载（forceMount + hidden）：切页签不丢展开的目录、提交说明与折叠状态。 */}
          <TabsContent value="file" forceMount className="min-h-0 flex-1 border-t data-[state=inactive]:hidden">
            <FileTree
              console={con}
              hostId={ws.host_id}
              root={treeDir}
              top={top}
              base={root}
              home={home}
              onRootChange={setTreeDir}
              selected={viewer?.kind === "file" ? viewer.path : null}
              decorations={decorations}
              refresh={treeTick}
              changes={treeChanges}
              watch={watch}
              onWatchDirs={setWatchDirs}
              onOpen={(entry) => openFile(entry.path, entry.size, entry.mod_time)}
              onGitRoot={onGitRoot}
              onChanged={() => setGitTick((k) => k + 1)}
              onPathMoved={onPathMoved}
              onPathRemoved={onPathRemoved}
              onOpenFileReplaced={() => setFileTick((k) => k + 1)}
            />
          </TabsContent>
          <TabsContent value="git" forceMount className="min-h-0 flex-1 border-t data-[state=inactive]:hidden">
            <GitPanel
              console={con}
              repos={repos}
              repo={repo}
              onRepoChange={setPickedRepo}
              home={home}
              git={git}
              active={tab === "git" && !filesCollapsed}
              refresh={gitTick + refsTick}
              viewing={viewer?.kind === "diff" && viewer.repo === repo ? { path: viewer.entry.path, staged: viewer.staged } : null}
              onOpenDiff={openDiff}
              onOpenFile={(path) => openFile(path)}
              onChanged={(touchesTree) => {
                setGitTick((k) => k + 1);
                if (touchesTree) {
                  setTreeTick((k) => k + 1);
                  setFileTick((k) => k + 1);
                }
              }}
            />
          </TabsContent>
          {orchestration === undefined ? null : (
            <TabsContent value="task" className="min-h-0 flex-1 border-t">
              <TaskPanel wsId={ws.id} hub={orchestration.hub} onOpenSettings={orchestration.openSettings} onOpenChat={orchestration.openChat} />
            </TabsContent>
          )}
        </Tabs>
      </ResizablePanel>
      <ResizableHandle id="files-handle" withHandle />
      {/*
        预览栏与终端嵌在中间这一格的内层 Group 里：Panel 的 collapse() / expand() 只跟下一个面板挪宽度，终端若与
        「活动终端」同层，收起时宽度全给了最右栏、预览栏一点不变；在内层它是最后一个面板，挪的就是预览栏。
        内层的下限按视口写：百分比相对中间这一格，两侧栏拖宽时会跟着缩，终端能被压到几列。中间这一格的下限是内层
        下限之和再留 1vw 给分隔条，不随预览栏进出而变：预览栏挂上时内层先按旧宽度校验，放不下就把可收起的终端收掉。
      */}
      <ResizablePanel id="center" defaultSize="68%" minSize="36vw">
        <ResizablePanelGroup orientation="horizontal">
          {/* 预览栏只在打开了文件或 diff 时挂上；面板按 id 认，终端栏不因它进出而重建。 */}
          {viewerOpen ? (
            <>
              <ResizablePanel id="editor" defaultSize="37%" minSize="15vw" className="bg-card">
                {viewer.kind === "file" ? (
                  <FileViewer
                    console={con}
                    hostId={ws.host_id}
                    path={viewer.path}
                    size={viewer.size}
                    modTime={viewer.modTime}
                    movedFrom={viewer.movedFrom}
                    base={root}
                    home={home}
                    reloadKey={fileTick}
                    onDirtyChange={onDirtyChange}
                    onSaved={() => setGitTick((k) => k + 1)}
                    onClose={() => guard(() => setViewer(null), true)}
                  />
                ) : (
                  <DiffView
                    console={con}
                    repo={viewer.repo}
                    entry={viewer.entry}
                    staged={viewer.staged}
                    reloadKey={gitTick + liveTick}
                    onOpenFile={(path) => openFile(path)}
                    onClose={() => setViewer(null)}
                  />
                )}
              </ResizablePanel>
              <ResizableHandle id="terminal-handle" withHandle />
            </>
          ) : null}
          <ResizablePanel
            id="terminal"
            minSize={TERMINAL_MIN_WIDTH}
            collapsible
            collapsedSize="2.5rem"
            panelRef={terminalRef}
            onResize={() => setTerminalCollapsed(terminalRef.current?.isCollapsed() ?? false)}
            className="bg-card border-l"
          >
            {terminalCollapsed ? (
              <div className="flex h-full flex-col items-center gap-1 py-1">
                <Button size="icon-sm" variant="ghost" aria-label={t("展开终端栏")} title={t("展开终端栏")} onClick={expandTerminal}>
                  <PanelRightOpenIcon />
                </Button>
                <Button
                  size="icon-sm"
                  variant="ghost"
                  className="text-muted-foreground relative"
                  aria-label={t("终端")}
                  title={toolWaiting ? t("{n} 个终端，有开发工具在等待确认", { n: sessionCount }) : t("{n} 个终端", { n: sessionCount })}
                  onClick={expandTerminal}
                >
                  <TerminalIcon />
                  {sessionCount > 0 ? <span className={cn("absolute top-1 right-1 size-1.5 rounded-full", toolWaiting ? "bg-signal-alert" : "bg-signal-ok")} aria-hidden /> : null}
                </Button>
              </div>
            ) : null}
            {/* 收起时只隐藏、不卸载：终端连接、对话与草稿都留着。 */}
            <div className={terminalCollapsed ? "hidden" : "h-full"}>
              <TerminalPanel
                console={con}
                storageKey={`llmgate.workspace.${ws.id}.terminal`}
                dir={root}
                prefix={prefix}
                wsId={ws.id}
                onWorkspaceChanged={workspaceChanged}
                devtask={orchestration?.hub}
                focus={orchestration?.focus}
                onOpenSettings={orchestration?.openSettings}
                launchModes={ws.launch_modes}
                gateDenied={gateDenied}
                onOpenTools={onOpenTools}
                onSessions={onSessions}
                collapsed={terminalCollapsed}
                onCollapse={viewerOpen ? () => terminalRef.current?.collapse() : undefined}
              />
            </div>
          </ResizablePanel>
        </ResizablePanelGroup>
      </ResizablePanel>
      <ResizableHandle id="spaces-handle" withHandle />
      <ResizablePanel
        id="spaces"
        defaultSize="14%"
        minSize="10%"
        collapsible
        collapsedSize="2.5rem"
        panelRef={spacesRef}
        onResize={() => setSpacesCollapsed(spacesRef.current?.isCollapsed() ?? false)}
        className="bg-card border-l"
      >
        <ActiveTerminals
          currentId={ws.id}
          live={liveSessions}
          collapsed={spacesCollapsed}
          onCollapse={() => spacesRef.current?.collapse()}
          onExpand={() => spacesRef.current?.expand()}
          onOpen={(other) => guard(() => navigate("/workspace", { search: `?id=${other.id}` }), true)}
        />
      </ResizablePanel>
    </ResizablePanelGroup>
  );
}

/**
 * 项目工作空间：同一个 Workbench 挂上任务编排（读数、「任务编排设置」弹框、「打开这个对话」请求）。挂载期间经
 * onSettingsEntry 把打开弹框的入口交给页面（标题栏的「任务编排设置」按钮），卸载时收回。
 */
function ProjectWorkbench({ ws, gateDenied, onOpenTools, onSettingsEntry }: {
  ws: api.Workspace;
  gateDenied: ReadonlyMap<api.DevTool, string>;
  onOpenTools: () => void;
  onSettingsEntry: (open: (() => void) | null) => void;
}): React.ReactElement {
  const hub = useDevTask(ws.id);
  const [settingsOpen, setSettingsOpen] = useState(false);
  const [focus, setFocus] = useState<ChatFocusRequest | null>(null);
  const focusSeq = useRef(0);
  const openChat = useCallback((chat: api.DevChat) => {
    focusSeq.current += 1;
    setFocus({ chat, nonce: focusSeq.current });
  }, []);
  const openSettings = useCallback(() => setSettingsOpen(true), []);
  useEffect(() => {
    onSettingsEntry(openSettings);
    return () => onSettingsEntry(null);
  }, [onSettingsEntry, openSettings]);
  const orchestration = useMemo((): Orchestration => ({ hub, focus, openChat, openSettings }), [hub, focus, openChat, openSettings]);
  return (
    <>
      <Workbench ws={ws} orchestration={orchestration} gateDenied={gateDenied} onOpenTools={onOpenTools} />
      <TaskSettingsDialog open={settingsOpen} onOpenChange={setSettingsOpen} wsId={ws.id} hub={hub} />
    </>
  );
}

/**
 * VM 工作空间的门：进页向 vmd 读一次 VM 状态（不轮询）。在跑就交给 children（工作台）；没在跑给出状态与「启动」，
 * 不自动启动。读到 VM 在跑、而工作空间读数还说主机不可用时（库里的 VM 状态过时了，或 VM 停着那阵 devd 被标成连不上、
 * 之后没人再查），经 devd/check 连一次 VM 里的 devd 刷新它的状态，再重取一次工作空间；仍不可用就给出原因与「重新检查」。
 */
function VMGate({ ws, reloadKey, onReload, onTools, children }: {
  ws: api.Workspace;
  /** 变了即重读一次 VM 状态（工具配置弹框里可能启动了 VM）。 */
  reloadKey: number;
  onReload: () => void;
  onTools: () => void;
  children: React.ReactNode;
}): React.ReactElement {
  const res = useResource(() => api.getWorkspaceVM(ws.id), [ws.id, reloadKey]);
  const [starting, setStarting] = useState(false);
  const [checking, setChecking] = useState(false);
  const [checkError, setCheckError] = useState<string | null>(null);
  // 自动检查只做一次（每次进页、每次启动之后）；之后只有管理员点「重新检查」。
  const autoChecked = useRef(false);
  const vm = res.data?.vm;
  const running = vm?.state === "running";
  const hostID = ws.host_id;

  const checkDevd = useCallback((): void => {
    setChecking(true);
    setCheckError(null);
    api.checkDevd(hostID).then(
      () => {
        setChecking(false);
        onReload();
      },
      (err: unknown) => {
        setChecking(false);
        setCheckError(api.errorMessage(err));
        onReload();
      },
    );
  }, [hostID, onReload]);

  useEffect(() => {
    if (running && !ws.host_ready && !autoChecked.current) {
      autoChecked.current = true;
      checkDevd();
    }
  }, [running, ws.host_ready, checkDevd]);

  function start(): void {
    setStarting(true);
    api.workspaceVMAction(ws.id, "start").then(
      () => {
        setStarting(false);
        toast(t("VM 已启动"));
        autoChecked.current = false;
        setCheckError(null);
        res.reload();
        onReload();
      },
      (err: unknown) => {
        setStarting(false);
        toast.error(api.errorMessage(err));
        res.reload();
      },
    );
  }

  if (res.error !== null) {
    return <p role="alert" className="text-destructive text-sm">{res.error}</p>;
  }
  if (vm === undefined) {
    return (
      <p className="text-muted-foreground flex items-center gap-2 text-sm">
        <Loader2Icon className="size-4 animate-spin" />
        {t("正在读取 VM 状态…")}
      </p>
    );
  }
  if (running && ws.host_ready) return <>{children}</>;
  if (running) {
    // 自动检查还没发出（挂载后的第一帧）也算在查：不先闪一下「不可用」。
    const pending = checking || !autoChecked.current;
    return (
      <Card className="mx-auto mt-8 w-full max-w-lg items-center gap-3 px-6 py-8 text-center">
        <span className="bg-muted text-muted-foreground flex size-11 items-center justify-center rounded-xl [&>svg]:size-5">
          <BoxesIcon />
        </span>
        <p className="text-sm font-medium">{pending ? t("VM 在运行，正在检查它的 devd…") : t("VM 在运行，但这台 VM 的 devd 当前不可用")}</p>
        {pending ? null : <p className="text-muted-foreground text-xs">{t("VM 刚启动时 devd 可能还没起来，稍后点「重新检查」；一直不可用就到这个工作空间的「工具配置」检查或重新安装 devd。")}</p>}
        {checkError === null || pending ? null : <p className="text-signal-danger text-xs break-words">{checkError}</p>}
        <div className="flex flex-wrap justify-center gap-2">
          <Button size="sm" disabled={pending} onClick={checkDevd}>
            {pending ? <Loader2Icon className="animate-spin" /> : <RefreshCwIcon />}
            {t("重新检查")}
          </Button>
          <Button size="sm" variant="outline" onClick={onTools}>
            {t("工具配置")}
          </Button>
        </div>
      </Card>
    );
  }
  const state = vmStateBadge(vm.state);
  const busy = starting || vm.state === "starting" || vm.state === "stopping" || vm.state === "creating";
  return (
    <Card className="mx-auto mt-8 w-full max-w-lg items-center gap-3 px-6 py-8 text-center">
      <span className="bg-muted text-muted-foreground flex size-11 items-center justify-center rounded-xl [&>svg]:size-5">
        <BoxesIcon />
      </span>
      <p className="text-sm font-medium">{t("这个工作空间的 VM 没在运行")}</p>
      <p className="text-muted-foreground text-xs">
        {t("VM {id} 在 Firecracker 节点 {node} 上，当前状态：{state}。打开工作空间要先启动它。", { id: vm.id, node: vm.node_name, state: state.label })}
      </p>
      {vm.last_error === undefined || vm.last_error === "" ? null : <p className="text-signal-danger text-xs break-words">{vm.last_error}</p>}
      <div className="flex flex-wrap justify-center gap-2">
        <Button size="sm" disabled={busy} onClick={start}>
          {starting ? <Loader2Icon className="animate-spin" /> : <PlayIcon />}
          {starting ? t("正在启动…") : t("启动")}
        </Button>
        <Button size="sm" variant="outline" disabled={starting || res.loading} onClick={res.reload}>
          {t("重新读取")}
        </Button>
      </div>
    </Card>
  );
}

/** 进页收起左侧菜单，把宽度让给三栏；离页时若进页前是展开的就恢复。 */
function useCollapsedSidebar(): void {
  const { open, setOpen } = useSidebar();
  const setOpenRef = useRef(setOpen);
  setOpenRef.current = setOpen;
  const wasOpen = useRef(open);
  useEffect(() => {
    setOpenRef.current(false);
    return () => {
      if (wasOpen.current) setOpenRef.current(true);
    };
  }, []);
}

export function WorkspacePage(): React.ReactElement {
  useCollapsedSidebar();
  const search = useLocationSearch();
  const id = search.get("id") ?? "";
  const chatParam = search.get("chat");
  const res = useResource(() => (id === "" ? Promise.resolve(null) : api.getWorkspace(id)), [id]);
  const ws = res.data?.workspace;
  const [toolsOpen, setToolsOpen] = useState(false);
  const openTools = useCallback(() => setToolsOpen(true), []);
  // 工具配置弹框关过几次：交给 VMGate 重读 VM 状态。
  const [toolsClosed, setToolsClosed] = useState(0);
  const studio = ws?.kind === "studio";
  const project = ws?.kind === "project";
  // 项目工作台挂着时交来的「任务编排设置」入口：标题栏据此给出按钮（devd 不可用、VM 没在跑时工作台不挂，就没有）。
  const [openTaskSettings, setOpenTaskSettings] = useState<(() => void) | null>(null);
  const taskSettingsEntry = useCallback((open: (() => void) | null) => setOpenTaskSettings(() => open), []);
  // 主机上 gate 保存的那把密钥对各开发工具的授权：开发 / 项目工作空间进页与关掉工具配置后各读一次（一次 SSH 小探测），
  // 读不到就不判，经 gate 启动时由 gate 自己拒绝。
  const gateHost = ws !== undefined && !studio && ws.host_ready ? ws.host_id : 0;
  const gateRes = useResource(() => (gateHost === 0 ? Promise.resolve(null) : api.getHostGateAccess(gateHost).catch(() => null)), [gateHost, toolsClosed]);
  const gateDenied = useMemo(() => api.gateDeniedTools(gateRes.data?.access), [gateRes.data]);
  const body =
    ws === undefined ? null : studio && (ws.host_id === 0 || ws.host_ready) ? (
      <StudioWorkbench ws={ws} chatParam={chatParam} />
    ) : !ws.host_ready ? (
      <div className="flex flex-wrap items-center gap-2 text-sm">
        <span className="text-muted-foreground">{t("这台主机的 devd 当前不可用：请在「工具配置」里安装或检查。")}</span>
        <Button size="sm" variant="outline" onClick={() => setToolsOpen(true)}>
          {t("工具配置")}
        </Button>
      </div>
    ) : project ? (
      <ProjectWorkbench key={ws.id} ws={ws} gateDenied={gateDenied} onOpenTools={openTools} onSettingsEntry={taskSettingsEntry} />
    ) : (
      <Workbench key={ws.id} ws={ws} gateDenied={gateDenied} onOpenTools={openTools} />
    );

  return (
    <div className="flex h-full min-h-0 flex-col gap-2 p-[var(--page-pad)] [--page-pad:0.5rem] sm:[--page-pad:0.75rem]">
      <PageHeader
        crumbs={false}
        packed
        title={ws === undefined ? t("工作空间") : ws.name}
        note={ws?.repo_url === undefined ? undefined : <RepoAddress url={ws.repo_url} branch={ws.branch} />}
        leading={
          <>
            <Button size="sm" variant="outline" title={t("返回工作空间")} aria-label={t("返回工作空间")} onClick={() => navigate("/workspaces")}>
              <ArrowLeftIcon />
              {t("返回")}
            </Button>
            {ws === undefined ? null : (
              <WorkspaceKindBadge
                ws={ws}
                title={`${workspaceKindLabel(ws.kind)}${studio && ws.template_name !== undefined ? ` · ${ws.template_name}` : ""} · ${studio && ws.host_id === 0 ? t("本设备") : ws.host_name === "" ? ws.host_address : ws.host_name} · ${ws.path}`}
              />
            )}
          </>
        }
        actions={
          ws === undefined ? undefined : (
            <>
              {studio ? <MediaConfigButton wsId={ws.id} /> : null}
              {openTaskSettings === null ? null : (
                <Button size="sm" variant="outline" onClick={openTaskSettings}>
                  <Settings2Icon />
                  {t("任务编排设置")}
                </Button>
              )}
              {ws.host_id === 0 ? null : (
                <Button size="sm" variant="outline" onClick={() => setToolsOpen(true)}>
                  <WrenchIcon />
                  {t("工具配置")}
                </Button>
              )}
            </>
          )
        }
      />
      {res.error !== null ? (
        <p role="alert" className="text-destructive text-sm">{res.error}</p>
      ) : id === "" || (res.data !== null && ws === undefined) ? (
        <p className="text-muted-foreground text-sm">{t("没有这个工作空间：请从工作空间清单打开。")}</p>
      ) : ws === undefined ? null : ws.vm !== undefined ? (
        <VMGate ws={ws} reloadKey={toolsClosed} onReload={res.reload} onTools={() => setToolsOpen(true)}>{body}</VMGate>
      ) : (
        body
      )}
      {toolsOpen && ws !== undefined ? (
        <WorkspaceToolsDialog
          ws={ws}
          onClose={() => {
            setToolsOpen(false);
            setToolsClosed((n) => n + 1);
            res.reload();
          }}
        />
      ) : null}
    </div>
  );
}
