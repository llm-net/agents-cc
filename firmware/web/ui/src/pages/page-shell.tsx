// 迁过来的管理页共用的排版件。承接管理台 style.css 的 `.container` / `.page-head`
// / `.page-note` 三层，只是换成 Tailwind。
//
// 外壳（features/layout/app-shell.tsx）已经给了 `min-h-0 flex-1 overflow-y-auto`
// 的滚动区，页面自己**不要**再套 overflow——那就是内部二次滚动。

import { ChevronRightIcon, RefreshCw } from "lucide-react";
import { Fragment, useEffect, useRef, useState } from "react";

import { Button } from "@/components/ui/button";
import { navPlace } from "@/features/layout/nav";
import { cn } from "@/lib/cn";
import { t } from "@/lib/i18n";
import { useLocationPath } from "@/lib/router";
import type { Resource } from "@/lib/use-resource";

/**
 * 页面内容区。标题栏恒铺满可用宽度；普通正文钉在 max-w-5xl 上，让表单与清单保持
 * 舒服的行长上限。
 *
 * `wide` 解除上限、把内容区撑满：给那些正文本来就是双栏、栏里还摆着整段可复制
 * 命令的页面用（限宽只会把长命令挤成横滚条）。别顺手给普通表单页加。
 */
export function PageContainer({
  children,
  wide = false,
  compact = false,
}: {
  children: React.ReactNode;
  wide?: boolean;
  compact?: boolean;
}): React.ReactElement {
  return (
    <div
      data-slot="page-container"
      className={cn(
        // 内边距经 `--page-pad` 给出：标题栏（PageHeader）读同一个变量吃掉它，贯通主区整幅。
        "page-container flex w-full flex-col p-[var(--page-pad)]",
        compact ? "gap-2 [--page-pad:0.75rem] sm:[--page-pad:1rem]" : "gap-4 [--page-pad:1rem] sm:[--page-pad:1.5rem]",
        wide && "page-container-wide",
      )}
    >
      {children}
    </div>
  );
}

/** 标题栏读数的状态灯：与顶栏、主机卡片同一套 LED 语义；颜色从不单独承担语义。 */
export type HeaderTone = "ok" | "warn" | "alert" | "idle";

/**
 * 标题栏里的一项读数（「可达 ● 3」），与顶栏读数同一个语法：标签在前、灯居中、值在后。
 * 带灯的项为 0 时不显示；不带灯的（总数）恒显示。
 */
export interface HeaderStat {
  key: string;
  label: string;
  value: number | string;
  tone?: HeaderTone;
  title?: string;
}

const TONE_BG: Record<HeaderTone, string> = {
  ok: "bg-signal-ok",
  warn: "bg-signal-alert",
  alert: "bg-signal-danger",
  idle: "bg-muted-foreground/40",
};

/** 要显示的读数：带灯的项为 0 时不显示。 */
export function visibleStats(stats: HeaderStat[] | undefined): HeaderStat[] {
  return (stats ?? []).filter((s) => s.tone === undefined || (s.value !== 0 && s.value !== "0"));
}

export function StatInline({ stat }: { stat: HeaderStat }): React.ReactElement {
  return (
    <span className="inline-flex items-center gap-1.5 whitespace-nowrap" title={stat.title}>
      <span className="text-muted-foreground">{stat.label}</span>
      {stat.tone === undefined ? null : <span aria-hidden="true" className={cn("size-1.5 shrink-0 rounded-full", TONE_BG[stat.tone])} />}
      <span className="text-foreground font-medium tabular-nums">{stat.value}</span>
    </span>
  );
}

/**
 * 页面标题栏（吸顶单行）。全站每一页都用它，不自造页头、不给它套卡片。
 *
 * - 无框，贯通主区整幅：负外边距吃掉所在容器的 `--page-pad`（PageContainer 给出；
 *   自己排版的全高页在外层 div 上设同名变量），底色与下沿细线横贯主区。
 * - 吸在主区顶端：半透明磨砂底，滚动时正文从它下面滑过，动作钮始终够得着。
 * - 一行放下：[返回 | 页面图标] 分组 › 上级 › 标题 │ 读数 · 说明 …… 动作 │ 刷新。
 *   页面图标与分组、上级取自侧栏（features/layout/nav.tsx 的 navPlace），各页不再自报；
 *   有 `leading`（返回钮）时它顶替图标。窄屏收起面包屑，读数与说明折到第二行。
 * - 打开一个对象的详情页（工作空间页）可以 `crumbs={false}` 去掉分组与上级、`packed` 让整行靠左（说明不撑满、
 *   动作紧跟其后）：返回钮已经说明去处，类型、名称与动作连着看。别的页照常。
 * - 说明只占一行（窄屏两行），截断处悬停看全文；要长篇解释的放进正文，别塞标题栏。
 * - 刷新是最右的图标钮，与业务动作之间一道竖线：看数据与做动作分开。
 */
export function PageHeader({
  title,
  note,
  leading,
  actions,
  refreshing = false,
  onRefresh,
  stats,
  crumbs = true,
  packed = false,
}: {
  title: string;
  note?: React.ReactNode;
  /** 标题左侧的东西（如「返回」按钮），顶替页面图标。 */
  leading?: React.ReactNode;
  actions?: React.ReactNode;
  refreshing?: boolean;
  onRefresh?: () => void;
  stats?: HeaderStat[] | undefined;
  /** false：不显示分组与上级。 */
  crumbs?: boolean;
  /** 整行靠左：说明不撑满，动作紧跟其后。 */
  packed?: boolean;
}): React.ReactElement {
  const place = navPlace(useLocationPath());
  const PageIcon = leading === undefined ? place?.icon : undefined;
  const trail = place === undefined || !crumbs ? [] : place.parent === undefined ? [place.group] : [place.group, place.parent];
  const shown = visibleStats(stats);
  // 窄屏把读数与说明折到最后一行；packed 时说明照原顺序跟在标题后面，免得排到动作下面。
  const secondary = cn("min-w-0 sm:border-l sm:pl-4", !packed && "order-last w-full sm:order-none sm:w-auto");
  return (
    <header
      data-slot="page-header"
      className={cn(
        "bg-background/80 sticky top-0 z-10 flex min-h-14 flex-wrap items-center gap-x-4 gap-y-1.5 border-b py-2 backdrop-blur-md",
        "mx-[calc(var(--page-pad,0px)*-1)] mt-[calc(var(--page-pad,0px)*-1)] px-[max(var(--page-pad,0px),0.75rem)]",
      )}
    >
      <div className="flex min-w-0 items-center gap-2">
        {leading}
        {PageIcon === undefined ? null : <PageIcon aria-hidden="true" className="text-primary size-[18px] shrink-0" />}
        {trail.map((c) => (
          <Fragment key={c}>
            <span className="text-muted-foreground text-sm whitespace-nowrap max-sm:hidden">{c}</span>
            <ChevronRightIcon aria-hidden="true" className="text-muted-foreground/60 size-3.5 shrink-0 max-sm:hidden" />
          </Fragment>
        ))}
        <h1 className="truncate text-lg leading-7 font-semibold tracking-tight">{title}</h1>
      </div>
      {shown.length === 0 ? null : (
        <p className={cn("flex flex-wrap items-center gap-x-4 gap-y-1 text-[13px] leading-5", secondary)}>
          {shown.map((s) => <StatInline key={s.key} stat={s} />)}
        </p>
      )}
      {note === undefined ? null : (
        <div
          title={typeof note === "string" ? note : undefined}
          className={cn("text-muted-foreground line-clamp-2 text-xs leading-5 sm:line-clamp-1", !packed && "sm:flex-1", secondary)}
        >
          {note}
        </div>
      )}
      {actions === undefined && onRefresh === undefined ? null : (
        <div className={cn("flex shrink-0 items-center gap-2", !packed && "ml-auto")}>
          {actions}
          {actions !== undefined && onRefresh !== undefined ? <span aria-hidden="true" className="bg-border mx-0.5 h-5 w-px" /> : null}
          {onRefresh === undefined ? null : <RefreshButton refreshing={refreshing} onRefresh={onRefresh} />}
        </div>
      )}
    </header>
  );
}

// 板上请求通常几十毫秒就返回，只跟随真实 loading 旋转会短到看不清。点击后至少保留
// 500ms 的「刷新中」反馈；它只延长按钮动效，不延迟数据渲染，也不引入轮询。
const MIN_REFRESH_FEEDBACK_MS = 500;

/** 刷新图标钮：文字只在 title 与 aria-label 里。标题栏之外，只给自带读数的弹框标题行用（如工具配置）。 */
export function RefreshButton({
  refreshing,
  onRefresh,
}: {
  refreshing: boolean;
  onRefresh: () => void;
}): React.ReactElement {
  const [acknowledging, setAcknowledging] = useState(false);
  const clickedAt = useRef(0);

  useEffect(() => {
    if (!acknowledging || refreshing) return;
    const elapsed = Date.now() - clickedAt.current;
    const timer = window.setTimeout(
      () => setAcknowledging(false),
      Math.max(0, MIN_REFRESH_FEEDBACK_MS - elapsed),
    );
    return () => window.clearTimeout(timer);
  }, [acknowledging, refreshing]);

  const busy = refreshing || acknowledging;
  return (
    <Button
      type="button"
      size="icon-sm"
      variant="ghost"
      disabled={busy}
      aria-busy={busy}
      title={t("刷新")}
      aria-label={busy ? t("刷新中") : t("刷新")}
      className="text-muted-foreground hover:text-foreground"
      onClick={() => {
        clickedAt.current = Date.now();
        setAcknowledging(true);
        onRefresh();
      }}
    >
      <RefreshCw className={cn(busy && "animate-spin motion-reduce:animate-none")} aria-hidden="true" />
    </Button>
  );
}

/**
 * 分区小标题。一页里摆多个并列分区时用它分段（「网络与代理」「设备更新」两页都是
 * 这个形状）：标题一行、下面一行灰色小字说清这个分区在管什么。
 */
export function SectionHead({ title, desc }: { title: string; desc: string }): React.ReactElement {
  return (
    <div className="mt-2 flex flex-col gap-1">
      <h2 className="font-semibold">{title}</h2>
      <p className="text-muted-foreground text-xs">{desc}</p>
    </div>
  );
}

/**
 * 「加载中…」压后 200ms 再出。板上是内网直连，绝大多数页 40～60ms 就拿到数据，
 * 立刻渲染那行字只会得到两三帧的一闪：内容区先塌到一行高，随即又被撑回整页。
 * 压后之后这类快请求全程不显示加载态，慢的（实测「网络与代理」约 400ms）才显示，
 * 那时它是真的在等，值得给个交代。
 */
function useDelayedFlag(active: boolean, ms = 200): boolean {
  const [shown, setShown] = useState(false);
  useEffect(() => {
    if (!active) {
      setShown(false);
      return;
    }
    const timer = setTimeout(() => setShown(true), ms);
    return () => clearTimeout(timer);
  }, [active, ms]);
  return shown;
}

/**
 * ResourceGate 把「加载中 / 出错 / 有数据」三态收成一处，省得每页各写一遍。
 * 错误文案来自服务端，已是 zh-CN，直接展示。
 */
export function ResourceGate<T>({
  resource,
  children,
}: {
  resource: Resource<T>;
  children: (data: T) => React.ReactNode;
}): React.ReactElement {
  const showLoading = useDelayedFlag(resource.data === null && resource.error === null);
  if (resource.error !== null) {
    return (
      <p role="alert" className="text-destructive text-sm">
        {resource.error}
      </p>
    );
  }
  if (resource.data === null) {
    return showLoading ? <p className="text-muted-foreground text-sm">{t("加载中…")}</p> : <></>;
  }
  return <>{children(resource.data)}</>;
}
