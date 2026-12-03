// 图片的大图预览：对话里输入框待发的附图、时间线上已发的附图，与预览栏、diff 里点开的图片共用。按对话框契约，
// 图片按宽度自然撑高、整张卡片随遮罩层滚动，卡片内不设高度上限。

import { ExternalLinkIcon } from "lucide-react";

import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { t } from "@/lib/i18n";

export interface PreviewImage {
  src: string;
  name: string;
  /** 尺寸与大小等读数，显示在标题下。 */
  detail?: string | undefined;
  /**
   * 「在新标签页打开原图」的地址：缺省同 src；null 不给这个链接。SVG 只能给带沙箱 CSP 的原字节端点——data: 地址
   * 浏览器不让在新标签页打开，同源的 blob: 地址打开后 SVG 里的脚本会跑起来。
   */
  href?: string | null | undefined;
}

export function ImagePreviewDialog({ image, onClose }: { image: PreviewImage | null; onClose: () => void }): React.ReactElement {
  return (
    <Dialog open={image !== null} onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent closeOnOutsideClick className="gap-3 p-3 sm:max-w-[min(96vw,1600px)]">
        <DialogHeader className="pr-8">
          <DialogTitle className="truncate text-sm">{image?.name ?? t("图片")}</DialogTitle>
          <DialogDescription className="flex flex-wrap items-center gap-x-3 text-xs">
            {image?.detail === undefined ? null : <span>{image.detail}</span>}
            {image === null || image.href === null ? null : (
              <a href={image.href ?? image.src} target="_blank" rel="noopener noreferrer" className="text-primary inline-flex items-center gap-1 underline-offset-2 hover:underline">
                <ExternalLinkIcon className="size-3" />
                {t("在新标签页打开原图")}
              </a>
            )}
          </DialogDescription>
        </DialogHeader>
        {image === null ? null : <img src={image.src} alt={image.name} className="bg-muted/40 mx-auto h-auto max-w-full rounded-md" />}
      </DialogContent>
    </Dialog>
  );
}
