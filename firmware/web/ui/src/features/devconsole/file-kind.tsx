// 工作空间里文件的「种类」：按扩展名给图标，决定预览方式（位图与 SVG 走图片预览、Markdown 可渲染、浏览器能播放的
// 音视频直接播放、认得出的二进制格式不读内容只给信息与下载），以及路径的显示（工作空间以内写相对路径，家目录以内
// 把前缀折成 ~）与下载地址。文件树、Git 面板与预览栏共用。

import { File, FileArchive, FileAudio, FileCode, FileCog, FileImage, FileJson, FileSpreadsheet, FileSymlink, FileTerminal, FileText, FileVideo, Folder, FolderOpen, FolderSymlink } from "lucide-react";

import * as api from "@/lib/api";
import { cn } from "@/lib/cn";

export function extOf(name: string): string {
  const i = name.lastIndexOf(".");
  return i <= 0 ? "" : name.slice(i + 1).toLowerCase();
}

export function baseName(path: string): string {
  return path.slice(path.lastIndexOf("/") + 1);
}

export function dirName(path: string): string {
  const i = path.lastIndexOf("/");
  return i <= 0 ? (i === 0 ? "/" : "") : path.slice(0, i);
}

export function joinPath(dir: string, name: string): string {
  return dir.endsWith("/") ? dir + name : `${dir}/${name}`;
}

/** 路径是否在 root 以内（含它自己）。 */
export function inside(root: string, path: string): boolean {
  return path === root || path.startsWith(root.endsWith("/") ? root : `${root}/`);
}

/** 显示用的路径：base 以内写相对路径（base 本身写 .），家目录以内把前缀折成 ~，其余照写绝对路径。 */
export function displayPath(path: string, base: string | undefined, home: string | undefined): string {
  if (base !== undefined && inside(base, path)) return path === base ? "." : path.slice(base.length + (base.endsWith("/") ? 0 : 1));
  if (home !== undefined && home !== "/" && inside(home, path)) return path === home ? "~" : `~/${path.slice(home.length + (home.endsWith("/") ? 0 : 1))}`;
  return path;
}

// 位图与 SVG：读原字节直接做 <img>（不经 fs/read——二进制在 JSON 里装不下，SVG 另有文本编辑）。
const RASTER_EXT = new Set(["png", "jpg", "jpeg", "gif", "webp", "bmp", "ico", "avif"]);

export function isRasterImage(name: string): boolean {
  return RASTER_EXT.has(extOf(name));
}

export function isSvg(name: string): boolean {
  return extOf(name) === "svg";
}

export function isMarkdown(name: string): boolean {
  const ext = extOf(name);
  return ext === "md" || ext === "markdown";
}

// 浏览器能直接播放的音视频：经 devd 的原字节端点（DevConsole.rawURL，支持 Range）做 <audio> / <video>。与设备
// internal/admin/devconsole.go 的 devConsoleMediaTypes 一致——那张表之外的设备只给附件，这里也就不试着播放。
const PLAYABLE_AUDIO_EXT = new Set(["mp3", "wav", "ogg", "oga", "opus", "m4a", "aac", "flac", "weba"]);
const PLAYABLE_VIDEO_EXT = new Set(["mp4", "m4v", "webm", "ogv", "mov"]);

export function mediaKind(name: string): "audio" | "video" | null {
  const ext = extOf(name);
  if (PLAYABLE_AUDIO_EXT.has(ext)) return "audio";
  return PLAYABLE_VIDEO_EXT.has(ext) ? "video" : null;
}

// 预览栏看不了的格式：单凭扩展名就能认定是二进制、浏览器又显示不了的。点开不读内容，只给文件信息与下载；不在表里
// 的照常按文本读，devd 判出是二进制（前 8 KiB 里有 NUL）时同样只给信息与下载。一名多义的扩展名（.ts 是
// TypeScript、.obj 可能是 Wavefront 文本、.key 可能是 PEM 私钥、.dat / .raw 什么都有）不进表，交给 devd 判。
const OPAQUE_EXT = new Set([
  // 压缩包与安装包
  "zip", "tar", "gz", "tgz", "bz2", "xz", "zst", "lz4", "7z", "rar", "deb", "rpm", "apk", "jar", "war", "whl", "msi", "cab",
  // 磁盘镜像
  "iso", "img", "dmg", "qcow2", "vmdk", "vdi", "vhd", "vhdx",
  // 可执行文件、库与字节码
  "exe", "dll", "so", "dylib", "o", "a", "lib", "bin", "wasm", "class", "pyc", "pyo",
  // 办公文档与 PDF（原字节端点给的是附件，浏览器不就地打开）
  "pdf", "doc", "docx", "xls", "xlsx", "ppt", "pptx", "odt", "ods", "odp", "epub",
  // 字体
  "ttf", "otf", "woff", "woff2", "eot",
  // 浏览器显示不了的图片
  "psd", "ai", "tif", "tiff", "heic", "heif", "cr2", "nef", "dng", "xcf",
  // 浏览器播放不了的音视频（能播放的见 mediaKind）
  "mkv", "avi", "wmv", "flv", "mpg", "mpeg", "3gp", "rmvb", "wma", "amr", "ape", "aiff", "mid", "midi",
  // 模型权重与数据文件
  "safetensors", "gguf", "ckpt", "pt", "pth", "onnx", "tflite", "h5", "npy", "npz", "pkl", "parquet", "arrow", "feather",
  // 数据库
  "db", "sqlite", "sqlite3", "mdb",
]);

/** 认得出的、预览栏看不了的二进制格式：点开只给文件信息与下载，不读内容。 */
export function isOpaqueFormat(name: string): boolean {
  return OPAQUE_EXT.has(extOf(name));
}

/**
 * 下载地址：16 MB 以内（或不知道多大）走主机文件的原字节端点（agent/files/raw，整份）；更大的走 devd 的原字节端点
 * （console/fs/raw，流式、没有整份上限）。都是同源地址，链接上带 download 属性，图片与音视频也按附件存下。
 */
export function downloadURL(con: api.DevConsole, hostId: number, path: string, size: number | undefined): string {
  return size !== undefined && size > api.HOST_FILE_RAW_LIMIT ? con.rawURL(path) : api.hostFileRawURL(hostId, path, true);
}

/**
 * 把文件里写的相对地址（Markdown 的图片等）解析成主机上的绝对路径：去掉 ?query 与 #fragment、解开 %xx，. 与 ..
 * 逐段折叠；相对 dir（这个文件所在的目录），以 / 开头的相对 root（工作空间根，对齐 GitHub 上以仓库根为根的写法）。
 * 带协议（http: 之类）或 // 开头的地址回 null。
 */
export function resolveLocalRef(ref: string, dir: string, root: string): string | null {
  if (/^[a-z][a-z0-9+.-]*:/i.test(ref) || ref.startsWith("//")) return null;
  let rel = ref.replace(/[?#].*$/s, "");
  if (rel === "") return null;
  try {
    rel = decodeURIComponent(rel);
  } catch {
    // 不成形的 %xx 照原样用。
  }
  const out: string[] = [];
  for (const seg of `${rel.startsWith("/") ? root : dir}/${rel}`.split("/")) {
    if (seg === "" || seg === ".") continue;
    if (seg === "..") out.pop();
    else out.push(seg);
  }
  return `/${out.join("/")}`;
}

const CODE_EXT = new Set([
  "ts", "tsx", "js", "jsx", "mjs", "cjs", "go", "py", "rb", "rs", "java", "kt", "kts", "swift", "c", "h", "cc", "cpp", "hpp", "cs",
  "php", "lua", "dart", "scala", "vue", "svelte", "html", "htm", "css", "scss", "less", "sql", "proto", "graphql", "zig", "ex", "exs",
]);
const SHELL_EXT = new Set(["sh", "bash", "zsh", "fish", "ps1", "bat", "cmd"]);
const CONFIG_EXT = new Set(["yaml", "yml", "toml", "ini", "conf", "cfg", "env", "properties", "xml", "lock", "mod", "sum"]);
const TEXT_EXT = new Set(["md", "markdown", "txt", "rst", "log", "adoc"]);
const ARCHIVE_EXT = new Set(["zip", "tar", "gz", "tgz", "bz2", "xz", "zst", "7z", "rar", "deb", "rpm"]);
const AUDIO_EXT = new Set(["mp3", "wav", "flac", "ogg", "oga", "m4a", "aac", "opus", "weba"]);
const VIDEO_EXT = new Set(["mp4", "m4v", "mov", "webm", "ogv", "mkv", "avi"]);
const SHEET_EXT = new Set(["csv", "tsv", "xls", "xlsx"]);
const CONFIG_NAMES = new Set(["dockerfile", "makefile", ".gitignore", ".gitattributes", ".editorconfig", ".npmrc", ".dockerignore"]);

/** 文件树行与标题栏的图标。 */
export function FileKindIcon({ name, dir = false, open = false, symlink = false, className }: { name: string; dir?: boolean; open?: boolean; symlink?: boolean; className?: string }): React.ReactElement {
  const cls = cn("size-4 shrink-0", className);
  if (dir) {
    if (symlink) return <FolderSymlink className={cls} />;
    return open ? <FolderOpen className={cls} /> : <Folder className={cls} />;
  }
  if (symlink) return <FileSymlink className={cls} />;
  const ext = extOf(name);
  if (RASTER_EXT.has(ext) || ext === "svg") return <FileImage className={cls} />;
  if (ext === "json" || ext === "jsonc" || ext === "json5") return <FileJson className={cls} />;
  if (CODE_EXT.has(ext)) return <FileCode className={cls} />;
  if (SHELL_EXT.has(ext)) return <FileTerminal className={cls} />;
  if (CONFIG_EXT.has(ext) || CONFIG_NAMES.has(name.toLowerCase())) return <FileCog className={cls} />;
  if (TEXT_EXT.has(ext)) return <FileText className={cls} />;
  if (ARCHIVE_EXT.has(ext)) return <FileArchive className={cls} />;
  if (AUDIO_EXT.has(ext)) return <FileAudio className={cls} />;
  if (VIDEO_EXT.has(ext)) return <FileVideo className={cls} />;
  if (SHEET_EXT.has(ext)) return <FileSpreadsheet className={cls} />;
  return <File className={cls} />;
}
