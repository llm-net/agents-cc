// Git 状态的展示语义，对齐 VS Code 源代码管理：守护进程回的是 porcelain v2 的两个状态字母（index / worktree，
// "." = 无变化）与 untracked / conflict 标记。Git 面板的分组与行尾字母、文件树的着色与徽标都从这里取，别各写一份。

import type * as api from "@/lib/api";
import { t } from "@/lib/i18n";

/** Git 面板的三个分组：合并冲突、暂存的更改、更改（工作区改动与未跟踪文件）。 */
export type GitGroup = "conflict" | "staged" | "changes";

export function inStaged(e: api.GitStatusEntry): boolean {
  return !e.conflict && !e.untracked && e.index !== ".";
}

export function inChanges(e: api.GitStatusEntry): boolean {
  return !e.conflict && (e.untracked || e.worktree !== ".");
}

/** 分组行尾的状态字母：暂存组取 index 位，更改组取 worktree 位（未跟踪写 U），冲突写 !。 */
export function groupLetter(e: api.GitStatusEntry, group: GitGroup): string {
  if (group === "conflict") return "!";
  if (group === "staged") return e.index;
  return e.untracked ? "U" : e.worktree;
}

/** 文件树装饰用的单个字母：冲突 !、未跟踪 U，否则取更「新」的一位（工作区有改动看工作区，否则看暂存区）。 */
export function decorationLetter(e: api.GitStatusEntry): string {
  if (e.conflict) return "!";
  if (e.untracked) return "U";
  return e.worktree !== "." ? e.worktree : e.index;
}

/** 字母的颜色（文字色 class）：修改黄、新增 / 未跟踪 / 改名绿、删除与冲突红。 */
export function letterTone(letter: string): string {
  switch (letter) {
    case "A":
    case "U":
    case "R":
    case "C":
      return "text-signal-ok";
    case "D":
    case "!":
      return "text-signal-danger";
    default:
      return "text-signal-alert";
  }
}

/** 字母的含义（悬停说明）。 */
export function letterTitle(letter: string): string {
  switch (letter) {
    case "M":
      return t("有修改");
    case "A":
      return t("新文件");
    case "U":
      return t("未跟踪");
    case "D":
      return t("已删除文件");
    case "R":
      return t("已重命名文件");
    case "C":
      return t("已复制文件");
    case "T":
      return t("类型变更");
    case "!":
      return t("冲突");
    default:
      return letter;
  }
}

// 目录的颜色跟随其后代改动；一个目录里并存多种改动时取最要紧的一种：冲突 > 删除 > 修改 > 改名 > 复制 > 新增 > 未跟踪。
const DIR_PRIORITY = ["!", "D", "M", "T", "R", "C", "A", "U"];

function rank(letter: string): number {
  const i = DIR_PRIORITY.indexOf(letter);
  return i === -1 ? DIR_PRIORITY.length : i;
}

export interface GitDecorations {
  /** 绝对路径 → 文件的装饰字母。 */
  files: Map<string, string>;
  /** 绝对路径 → 目录（直到仓库顶层的每一级祖先，含顶层）聚合后的装饰字母。 */
  dirs: Map<string, string>;
}

const NO_DECORATIONS: GitDecorations = { files: new Map(), dirs: new Map() };

/** 把一个仓库的状态换成按绝对路径查的装饰（状态里的路径相对仓库顶层）。 */
export function gitDecorations(status: api.GitStatus | null): GitDecorations {
  if (status === null || status.entries.length === 0) return NO_DECORATIONS;
  const root = status.root.replace(/\/+$/, "");
  const files = new Map<string, string>();
  const dirs = new Map<string, string>();
  for (const e of status.entries) {
    const letter = decorationLetter(e);
    const abs = `${root}/${e.path}`;
    files.set(abs, letter);
    for (let cur = abs, i = cur.lastIndexOf("/"); i >= root.length; i = cur.lastIndexOf("/")) {
      cur = cur.slice(0, i);
      const prev = dirs.get(cur);
      if (prev === undefined || rank(letter) < rank(prev)) dirs.set(cur, letter);
    }
  }
  return { files, dirs };
}
