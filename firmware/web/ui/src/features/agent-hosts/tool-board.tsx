// 工具面板（pages/host-tools.tsx：工作空间的工具配置页与算力节点页的引擎工具）的版面件：筛选条、分组与工具卡片。
//
// 页面把主机上的每一项工具折成一条 ToolView（图标、徽标、读数、提示、队列记录、动作），这里只管
// 摆放：每组一个自适应网格，卡片同一副骨架（顶沿状态色条、图标与名称、读数网格、提示、进度、
// 底部动作行）。工具越加越多也只是网格多几格——新增工具只在页面的目录里多一条，不改版面。

import { SearchIcon, XIcon } from "lucide-react";

import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { cn } from "@/lib/cn";
import { t } from "@/lib/i18n";

import { DotBadge, type Tone, toneBg } from "./devd";

/** 筛选用的状态：就绪 / 需处理（版本不一致、部分就绪、异常、PATH 中检测到）/ 未安装。 */
export type ToolState = "ready" | "attention" | "missing";
export type ToolFilter = "all" | ToolState | "active";

export function toolState(tone: Tone): ToolState {
  return tone === "ok" ? "ready" : tone === "none" ? "missing" : "attention";
}

export interface ToolFact {
  label: string;
  value: React.ReactNode;
  /** 占满一行（路径、地址这类长值）。 */
  wide?: boolean | undefined;
  title?: string | undefined;
}

export interface ToolNote {
  tone: "warn" | "alert" | "muted";
  text: React.ReactNode;
}

/** 一张工具卡片的全部内容。 */
export interface ToolView {
  key: string;
  name: string;
  icon: React.ReactNode;
  badge: { label: string; tone: Tone };
  /** 名称右侧的小标签（必备 / 可选 …）。 */
  tags?: React.ReactNode | undefined;
  /** 名称下的一行等宽读数（版本、程序名）。 */
  subtitle?: React.ReactNode | undefined;
  description?: string | undefined;
  facts?: ToolFact[] | undefined;
  /** 读数网格之后的自由内容（能力小标签这类）。 */
  extra?: React.ReactNode | undefined;
  notes?: ToolNote[] | undefined;
  /** 这项工具最近一条队列记录。 */
  job?: React.ReactNode | undefined;
  actions?: React.ReactNode | undefined;
  /** 横贯整行（gate 这种读数多的枢纽）。 */
  wide?: boolean | undefined;
}

// ---- 图标 ----

/** 非品牌工具的图标底座：与开发工具品牌标同尺寸，主色浅底。 */
export function GlyphIcon({ children }: { children: React.ReactNode }): React.ReactElement {
  return (
    <span aria-hidden="true" className="bg-primary/10 text-primary flex size-8 shrink-0 items-center justify-center rounded-lg [&>svg]:size-4">
      {children}
    </span>
  );
}

// ---- 卡片 ----

const NOTE_CLASS: Record<ToolNote["tone"], string> = {
  warn: "bg-signal-alert/10 border-signal-alert/30",
  alert: "bg-signal-danger/8 border-signal-danger/25 text-signal-danger",
  muted: "bg-muted/40 text-muted-foreground",
};

export function ToolTile({ view }: { view: ToolView }): React.ReactElement {
  const { name, icon, badge, tags, subtitle, description, facts, extra, notes, job, actions, wide } = view;
  const hasFacts = facts !== undefined && facts.length > 0;
  const hasNotes = notes !== undefined && notes.length > 0;
  return (
    <Card role="group" aria-label={name} className={cn("relative min-w-0 gap-0 overflow-hidden p-0 transition-shadow hover:shadow-md", wide && "col-span-full")}>
      <span aria-hidden="true" className={cn("absolute inset-x-0 top-0 h-0.5", toneBg(badge.tone))} />
      <div className="flex items-start gap-3 px-4 pt-4">
        {icon}
        <div className="flex min-w-0 flex-1 flex-col gap-0.5">
          <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1">
            <span className="truncate text-sm leading-5 font-semibold">{name}</span>
            {tags}
          </div>
          {subtitle === undefined ? null : <div className="text-muted-foreground truncate font-mono text-xs leading-4">{subtitle}</div>}
        </div>
        <DotBadge tone={badge.tone} className="mt-0.5">{badge.label}</DotBadge>
      </div>
      <div className="flex min-w-0 flex-1 flex-col gap-3 px-4 pt-3 pb-4">
        {description === undefined ? null : <p className="text-muted-foreground text-xs leading-5">{description}</p>}
        {hasFacts ? (
          <dl className={cn("grid grid-cols-2 gap-x-4 gap-y-2.5", wide && "sm:grid-cols-4")}>
            {facts.map((f) => (
              <div key={f.label} className={cn("flex min-w-0 flex-col gap-0.5", f.wide && !wide && "col-span-2")}>
                <dt className="text-muted-foreground text-[11px] leading-4">{f.label}</dt>
                <dd className="min-w-0 truncate text-xs leading-4" title={f.title}>{f.value}</dd>
              </div>
            ))}
          </dl>
        ) : null}
        {extra}
        {hasNotes ? (
          <div className="flex flex-col gap-1.5">
            {notes.map((n, i) => (
              <p key={i} className={cn("rounded-md border px-2.5 py-1.5 text-xs leading-4 break-words", NOTE_CLASS[n.tone])}>{n.text}</p>
            ))}
          </div>
        ) : null}
        {job === undefined ? null : <div className="bg-muted/30 min-w-0 rounded-md border px-2.5 py-2">{job}</div>}
      </div>
      {actions === undefined ? null : (
        <div className="bg-muted/30 flex min-h-11 flex-wrap items-center gap-1.5 border-t px-3 py-2">{actions}</div>
      )}
    </Card>
  );
}

// ---- 分组 ----

export function ToolSection({
  id,
  title,
  description,
  shown,
  total,
  actions,
  notice,
  children,
}: {
  id: string;
  title: string;
  description: string;
  /** 筛选后显示的条数；与 total 不同时标「显示 / 全部」。 */
  shown: number;
  total: number;
  actions?: React.ReactNode;
  notice?: React.ReactNode;
  children: React.ReactNode;
}): React.ReactElement {
  const headingID = `tool-section-${id}`;
  return (
    <section aria-labelledby={headingID} className="flex min-w-0 flex-col gap-3">
      <div className="flex flex-wrap items-end gap-x-4 gap-y-2">
        <div className="flex min-w-0 flex-1 flex-col gap-0.5">
          <h2 id={headingID} className="flex items-center gap-2 text-sm font-semibold">
            {title}
            <span className="bg-muted text-muted-foreground rounded-full px-1.5 text-[11px] leading-4 font-medium tabular-nums">
              {shown === total ? total : `${shown} / ${total}`}
            </span>
          </h2>
          <p className="text-muted-foreground text-xs leading-5">{description}</p>
        </div>
        {actions === undefined ? null : <div className="flex flex-wrap items-center gap-1.5">{actions}</div>}
      </div>
      {notice}
      <div className="grid grid-cols-[repeat(auto-fill,minmax(min(100%,19rem),1fr))] gap-3">{children}</div>
    </section>
  );
}

// ---- 筛选条 ----

export interface FilterOption {
  value: ToolFilter;
  label: string;
  count: number;
  tone?: Tone;
}

export function ToolFilterBar({
  query,
  onQuery,
  filter,
  onFilter,
  options,
  trailing,
}: {
  query: string;
  onQuery: (q: string) => void;
  filter: ToolFilter;
  onFilter: (f: ToolFilter) => void;
  options: FilterOption[];
  trailing?: React.ReactNode;
}): React.ReactElement {
  return (
    <div className="flex flex-wrap items-center gap-2">
      <div className="relative w-full sm:w-64">
        <SearchIcon aria-hidden="true" className="text-muted-foreground pointer-events-none absolute top-1/2 left-2.5 size-4 -translate-y-1/2" />
        <Input
          type="search"
          value={query}
          placeholder={t("搜索工具")}
          aria-label={t("搜索工具")}
          className="h-8 pr-8 pl-8 [&::-webkit-search-cancel-button]:hidden"
          onChange={(e) => onQuery(e.target.value)}
          onKeyDown={(e) => { if (e.key === "Escape") onQuery(""); }}
        />
        {query === "" ? null : (
          <Button size="icon-xs" variant="ghost" className="absolute top-1/2 right-1 -translate-y-1/2" aria-label={t("清空搜索")} title={t("清空搜索")} onClick={() => onQuery("")}>
            <XIcon />
          </Button>
        )}
      </div>
      <div role="group" aria-label={t("按状态筛选")} className="bg-muted inline-flex max-w-full flex-wrap items-center gap-0.5 rounded-lg p-0.5">
        {options.map((o) => {
          const pressed = filter === o.value;
          return (
            <button
              key={o.value}
              type="button"
              aria-pressed={pressed}
              onClick={() => onFilter(o.value)}
              className={cn(
                "inline-flex h-7 items-center gap-1.5 rounded-md px-2.5 text-xs whitespace-nowrap transition-colors",
                pressed ? "bg-background text-foreground shadow-xs" : "text-muted-foreground hover:text-foreground",
              )}
            >
              {o.tone === undefined ? null : <span aria-hidden="true" className={cn("size-1.5 rounded-full", toneBg(o.tone))} />}
              {o.label}
              <span className={cn("tabular-nums", pressed ? "text-muted-foreground" : "opacity-70")}>{o.count}</span>
            </button>
          );
        })}
      </div>
      {trailing === undefined ? null : <div className="ml-auto flex flex-wrap items-center gap-2">{trailing}</div>}
    </div>
  );
}
