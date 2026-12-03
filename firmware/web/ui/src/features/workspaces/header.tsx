// 工作空间页标题栏的两件读数：类型徽标与仓库地址。
//
// 类型徽标按开发 / 项目 / 创作各取一个固定色相（--kind-*，见 styles/globals.css：蓝、紫、粉，不随配色主题换色），
// 左边一格实色底的类型图标、右边浅色底的类型名，三种类型一眼分得开；图标与「工作空间管理」清单卡片的类型图标同一套。

import { BookMarkedIcon, FolderGit2Icon, FolderIcon, FolderKanbanIcon, SparklesIcon } from "lucide-react";

import type * as api from "@/lib/api";
import { cn } from "@/lib/cn";
import { t } from "@/lib/i18n";

const KIND_STYLE: Record<api.WorkspaceKind, { frame: string; tile: string }> = {
  dev: { frame: "border-kind-dev/30 bg-kind-dev/10 text-kind-dev", tile: "bg-kind-dev" },
  project: { frame: "border-kind-project/30 bg-kind-project/10 text-kind-project", tile: "bg-kind-project" },
  studio: { frame: "border-kind-studio/30 bg-kind-studio/10 text-kind-studio", tile: "bg-kind-studio" },
};

export function workspaceKindLabel(kind: api.WorkspaceKind): string {
  return kind === "studio" ? t("创作工作空间") : kind === "project" ? t("项目工作空间") : t("开发工作空间");
}

/** 类型徽标；悬停说明由页面给（所在主机与路径）。 */
export function WorkspaceKindBadge({ ws, title }: { ws: api.Workspace; title?: string }): React.ReactElement {
  const style = KIND_STYLE[ws.kind];
  const Icon = ws.kind === "studio" ? SparklesIcon : ws.kind === "project" ? FolderKanbanIcon : ws.repo_url !== undefined ? FolderGit2Icon : FolderIcon;
  return (
    <span title={title} className={cn("inline-flex h-8 shrink-0 items-stretch overflow-hidden rounded-md border text-xs leading-none font-semibold whitespace-nowrap", style.frame)}>
      <span aria-hidden="true" className={cn("text-background flex w-8 items-center justify-center", style.tile)}>
        <Icon className="size-3.5" />
      </span>
      <span className="flex items-center px-2">{workspaceKindLabel(ws.kind)}</span>
    </span>
  );
}

/**
 * 仓库地址折成显示文本与网页地址：https / http / ssh:// 与 scp 式（git@主机:路径）都折成「主机/路径」，去掉用户信息与
 * 结尾的 .git；网页地址沿用 http(s) 的协议，SSH 形式的一律 https。认不出的原样显示、不给链接。
 */
export function repoWeb(url: string): { text: string; href?: string } {
  const s = url.trim().replace(/\.git\/?$/, "").replace(/\/+$/, "");
  const scp = /^[^/@]+@([^:/]+):\/*(.+)$/.exec(s);
  const std = /^(https?|ssh|git):\/\/(?:[^@/]+@)?([^/:]+)(?::\d+)?\/+(.+)$/i.exec(s);
  const host = scp?.[1] ?? std?.[2];
  const path = scp?.[2] ?? std?.[3];
  if (host === undefined || path === undefined) return { text: url };
  const scheme = std?.[1]?.toLowerCase() === "http" ? "http" : "https";
  return { text: `${host}/${path}`, href: `${scheme}://${host}/${path}` };
}

/** 标题栏说明位里的仓库地址：能折成网页地址的是新窗口打开的链接；悬停看原地址与建立时的分支。 */
export function RepoAddress({ url, branch }: { url: string; branch?: string | undefined }): React.ReactElement {
  const repo = repoWeb(url);
  const title = branch === undefined ? url : `${url} @ ${branch}`;
  const body = (
    <>
      <BookMarkedIcon aria-hidden="true" className="mr-1.5 inline size-3.5 align-[-3px]" />
      {repo.text}
    </>
  );
  return repo.href === undefined ? (
    <span title={title} className="font-mono">{body}</span>
  ) : (
    <a href={repo.href} target="_blank" rel="noreferrer noopener" title={title} className="hover:text-foreground font-mono underline-offset-2 hover:underline">
      {body}
    </a>
  );
}
