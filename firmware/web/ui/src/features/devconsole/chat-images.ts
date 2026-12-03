// 对话附图的准备：把选的、粘贴的、拖进来的文件变成设备照收的图片（PNG / JPEG / GIF / WebP，单张不超过
// api.DEV_CHAT_MAX_IMAGE_BYTES）。已合要求、长边不超过 MAX_EDGE 的原样保留（截图里的字不糊、GIF 不丢帧）；
// 其余在浏览器里解码后等比缩到长边 MAX_EDGE 以内再编码——PNG 源优先仍出 PNG，放不下再出 JPEG（透明处垫白），
// 仍超限就继续缩。浏览器解不了的格式（HEIC 等）报错。图片只在本页内存里，发出后由设备存显示副本。

import * as api from "@/lib/api";
import { t } from "@/lib/i18n";

/** 长边上限：各模型都会把更大的图缩下来，多传只是白占带宽与上下文。 */
const MAX_EDGE = 2048;
/** 转 JPEG 的质量。 */
const JPEG_QUALITY = 0.9;

export interface PreparedImage {
  /** 本页内的键。 */
  key: string;
  name: string;
  blob: Blob;
  /** 预览用的 object URL；移除或发出后 revoke。 */
  url: string;
  mime: string;
  width: number;
  height: number;
  /** 缩放或转码过。 */
  converted: boolean;
}

let seq = 0;

export class ImageError extends Error {}

function toBlob(canvas: HTMLCanvasElement, type: string, quality?: number): Promise<Blob> {
  return new Promise((resolve, reject) => {
    canvas.toBlob((b) => (b === null ? reject(new ImageError(t("图片编码失败"))) : resolve(b)), type, quality);
  });
}

async function encode(bitmap: ImageBitmap, width: number, height: number, png: boolean): Promise<Blob> {
  const canvas = document.createElement("canvas");
  canvas.width = width;
  canvas.height = height;
  const ctx = canvas.getContext("2d");
  if (ctx === null) throw new ImageError(t("图片编码失败"));
  if (!png) {
    ctx.fillStyle = "#ffffff";
    ctx.fillRect(0, 0, width, height);
  }
  ctx.imageSmoothingQuality = "high";
  ctx.drawImage(bitmap, 0, 0, width, height);
  return toBlob(canvas, png ? "image/png" : "image/jpeg", png ? undefined : JPEG_QUALITY);
}

/** 把一个文件准备成可发送的图片；不是图片、解不了或缩不下来时抛 ImageError（文案可直接展示）。 */
export async function prepareImage(file: File): Promise<PreparedImage> {
  const name = file.name === "" ? t("粘贴的图片") : file.name;
  if (file.type !== "" && !file.type.startsWith("image/")) throw new ImageError(t("「{name}」不是图片", { name }));
  let bitmap: ImageBitmap;
  try {
    bitmap = await createImageBitmap(file);
  } catch {
    throw new ImageError(t("浏览器读不出「{name}」：请换成 PNG、JPEG、GIF 或 WebP", { name }));
  }
  try {
    const { width, height } = bitmap;
    const make = (blob: Blob, w: number, h: number, converted: boolean): PreparedImage => ({
      key: `img-${++seq}`,
      name,
      blob,
      url: URL.createObjectURL(blob),
      mime: blob.type,
      width: w,
      height: h,
      converted,
    });
    if (api.DEV_CHAT_IMAGE_TYPES.includes(file.type) && file.size <= api.DEV_CHAT_MAX_IMAGE_BYTES && Math.max(width, height) <= MAX_EDGE) {
      return make(file, width, height, false);
    }
    let scale = Math.min(1, MAX_EDGE / Math.max(width, height));
    let png = file.type === "image/png";
    for (let i = 0; i < 8; i += 1) {
      const w = Math.max(1, Math.round(width * scale));
      const h = Math.max(1, Math.round(height * scale));
      const blob = await encode(bitmap, w, h, png);
      if (blob.size <= api.DEV_CHAT_MAX_IMAGE_BYTES) return make(blob, w, h, true);
      if (png) png = false; // 先换 JPEG，再缩尺寸
      else scale *= 0.75;
    }
    throw new ImageError(t("「{name}」压缩后仍然太大", { name }));
  } finally {
    bitmap.close();
  }
}

/** 读成 data URI（提交给设备的形式）。 */
export function readDataURL(blob: Blob): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => resolve(String(reader.result));
    reader.onerror = () => reject(new ImageError(t("读取图片失败")));
    reader.readAsDataURL(blob);
  });
}

/** 字节数的简短读数。 */
export function fmtBytes(n: number): string {
  if (n < 1024) return `${n} B`;
  if (n < 1 << 20) return `${(n / 1024).toFixed(0)} KB`;
  return `${(n / (1 << 20)).toFixed(1)} MB`;
}

/** 从拖放 / 粘贴的数据里挑出文件。 */
export function filesOf(data: DataTransfer | null): File[] {
  if (data === null) return [];
  const out: File[] = [];
  for (const item of Array.from(data.items)) {
    if (item.kind !== "file") continue;
    const f = item.getAsFile();
    if (f !== null) out.push(f);
  }
  return out;
}
