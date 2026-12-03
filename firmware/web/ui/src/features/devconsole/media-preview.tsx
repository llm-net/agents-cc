// 预览栏与 diff 里的图片、音视频：图片舞台铺透明底棋盘格、把图片缩进所在区域（位图只缩不放，SVG 是矢量、小图也
// 放大撑满），可点开看大图；音视频用浏览器自带的控件播放。地址都是同源的原字节端点（凭会话 Cookie）或 data: 地址；
// 加载失败时同源地址经 api.rawFailure 问一次原因（文件不存在、太大、devd 版本旧……），读得到却显示不了就是浏览器
// 不认这个格式。Markdown 与 SVG 的「预览 / 源码」切换也在这里，预览栏与 diff 共用。

import { Code, Eye } from "lucide-react";
import { useState } from "react";

import * as api from "@/lib/api";
import { cn } from "@/lib/cn";
import { t } from "@/lib/i18n";

const CHECKER: React.CSSProperties = { background: "repeating-conic-gradient(rgb(128 128 128 / 0.14) 0% 25%, transparent 0% 50%) 50% / 16px 16px" };

/**
 * src 加载失败后的说明：没失败是 undefined，在问原因是 null。换了 src 自动作废（按 src 记）。unsupported 是读得到
 * 却显示不了时的说法。
 */
function useLoadFailure(src: string, unsupported: string): [string | null | undefined, () => void] {
  const [state, setState] = useState<{ src: string; reason: string | null } | null>(null);
  const onError = (): void => {
    if (state?.src === src) return;
    if (!src.startsWith("/")) {
      setState({ src, reason: unsupported });
      return;
    }
    setState({ src, reason: null });
    void api.rawFailure(src).then((reason) => setState((cur) => (cur?.src === src ? { src, reason: reason ?? unsupported } : cur)));
  };
  return [state?.src === src ? state.reason : undefined, onError];
}

function FailureNote({ reason }: { reason: string | null }): React.ReactElement | null {
  return reason === null ? null : <p className="text-muted-foreground max-w-sm px-2 text-center text-xs break-words">{reason}</p>;
}

/**
 * 铺满所在区域的图片舞台（父级须 relative 且有高度）。onSize 报位图的原始尺寸（宽 × 高，读不出来或加载失败报
 * null；SVG 只写了 viewBox 时浏览器给的是缺省的 150 × 150 之类，不作数，一律报 null）；onOpen 给了时点图片看大图。
 */
export function ImageStage({
  src,
  name,
  vector = false,
  onSize,
  onOpen,
}: {
  src: string;
  name: string;
  /** SVG：小图也放大到撑满（矢量不失真）。 */
  vector?: boolean;
  onSize?: (size: string | null) => void;
  onOpen?: () => void;
}): React.ReactElement {
  const [failure, onError] = useLoadFailure(src, t("浏览器显示不了这张图片：可能不是图片，或格式不受支持。"));
  const img = (
    <img
      src={src}
      alt={name}
      draggable={false}
      className={cn("size-full", vector ? "object-contain" : "object-scale-down")}
      onLoad={(e) => {
        const { naturalWidth: w, naturalHeight: h } = e.currentTarget;
        onSize?.(!vector && w > 0 && h > 0 ? `${w} × ${h}` : null);
      }}
      onError={() => {
        onSize?.(null);
        onError();
      }}
    />
  );
  return (
    <div className="absolute inset-0 flex items-center justify-center p-4" style={CHECKER}>
      {failure !== undefined ? (
        <FailureNote reason={failure} />
      ) : onOpen === undefined ? (
        img
      ) : (
        <button type="button" className="size-full cursor-zoom-in" title={t("看大图")} aria-label={t("看大图")} onClick={onOpen}>
          {img}
        </button>
      )}
    </div>
  );
}

/** 浏览器自带控件的音视频播放器，在所在区域（父级须 relative 且有高度）里居中，视频缩进来。onSize 报视频画面尺寸。 */
export function MediaPlayer({ kind, src, onSize }: { kind: "audio" | "video"; src: string; onSize?: (size: string | null) => void }): React.ReactElement {
  const [failure, onError] = useLoadFailure(src, t("浏览器播放不了这个文件：可能是不受支持的编码，请下载后用本地播放器打开。"));
  let player: React.ReactNode;
  if (failure !== undefined) {
    player = <FailureNote reason={failure} />;
  } else if (kind === "video") {
    player = (
      <video
        src={src}
        controls
        playsInline
        preload="metadata"
        className="max-h-full max-w-full rounded-md bg-black"
        onLoadedMetadata={(e) => {
          const { videoWidth: w, videoHeight: h } = e.currentTarget;
          onSize?.(w > 0 && h > 0 ? `${w} × ${h}` : null);
        }}
        onError={onError}
      />
    );
  } else {
    player = <audio src={src} controls preload="metadata" className="w-full max-w-md" onError={onError} />;
  }
  return <div className="bg-muted/40 absolute inset-0 flex items-center justify-center p-4">{player}</div>;
}

export type ViewMode = "preview" | "source";

/** 「预览 / 源码」切换：预览栏里的 Markdown 与 SVG、diff 里的 SVG。 */
export function ViewModeToggle({ mode, onChange }: { mode: ViewMode; onChange: (mode: ViewMode) => void }): React.ReactElement {
  return (
    <div role="tablist" className="bg-muted inline-flex shrink-0 rounded-md p-0.5">
      {(
        [
          ["preview", t("预览"), Eye],
          ["source", t("源码"), Code],
        ] as const
      ).map(([key, label, Icon]) => (
        <button
          key={key}
          type="button"
          role="tab"
          aria-selected={mode === key}
          title={label}
          aria-label={label}
          className={cn("inline-flex size-5 items-center justify-center rounded-sm", mode === key ? "bg-background text-foreground shadow-sm" : "text-muted-foreground hover:text-foreground")}
          onClick={() => onChange(key)}
        >
          <Icon className="size-3.5" />
        </button>
      ))}
    </div>
  );
}
