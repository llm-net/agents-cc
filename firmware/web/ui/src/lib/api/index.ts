// /admin/v1 API 客户端：与 internal/admin 的端点一一对应。整体照搬自管理台
// web/admin/src/api.ts（那棵树是手写 DOM、这棵是 React，但这一层不碰 DOM，
// 所以是搬不是重写）。
//
// 分三个文件而不是按「类型/函数」切：本文件按业务域组织，每域的类型、端点与
// 标签函数写在一起、注释也是按域写的，拆开会让注释和它解释的东西分家。真正
// 独立出去的只有两样——传输层 client.ts 与金额换算 money.ts，它们与业务域无关。

import { t } from "@/lib/i18n";

import { keyRequest, keyRequestBlob, request, requestBinary } from "./client";

export { ApiError, errorMessage, rawFailure, rawStat, setSessionExpiredHandler } from "./client";
export type { RawStat } from "./client";
export * from "./money";

// ApiKey 对应服务端 keyJSON；永不含明文与摘要——明文只走创建响应与复制端点
// （revealKey）两条通道。
export interface ApiKey {
  id: number;
  label: string;
  display_prefix: string;
  display_last4: string;
  disabled: boolean;
  // 库里封存有明文、可自助复制；false = 签发于旧版本固件，明文物理上
  // 不可恢复，界面不给复制按钮，出路是重签一把。
  plaintext_available: boolean;
  // 密钥级限额（整数微元 / 次每分钟，null = 不限，0 = 零额度）。
  budget_day_micro: number | null;
  budget_week_micro: number | null;
  budget_month_micro: number | null;
  rpm_limit: number | null;
  // 预算耗尽后继续使用的一次性按量额度即时剩余（整数微元）。
  metered_allowance_micro: number;
  created_at: string;
  last_used_at?: string; // 缺省 = 从未使用
  // 已归档（不可逆）：凭据作废、行与标签只为用量历史留名；archived_at 是归档
  // 时刻，在用的行缺省。缺省列表不列已归档的，listKeys(true) 才带。
  archived: boolean;
  archived_at?: string;
  spend?: KeySpend; // 列表与 PATCH 响应填充（计量未装配时整块缺席）
}

// KeySpend 是这把密钥**当前**自然日 / 自然周 / 自然月的已消费额（整数微元）。
// 与上面三条预算成对读：一个是花了多少，一个是能花多少。
//
// **整块字段缺席 = 计量未装配**，不是「没花钱」：那种情况下界面只显示额度，
// 绝不把缺席当 0 画进仪表（服务端 keySpendJSON 的注释是同一条口径）。
export interface KeySpend {
  day_micro: number;
  week_micro: number;
  month_micro: number;
}

// UpstreamType 是内置端点表认识的上游类型（建后不可改）。qwen_plan 是阿里云
// 百炼的通义千问 Token Plan 订阅套餐（2026-08-09，文本三个协议面）；opencode_go 是
// OpenCode Go 包月套餐（同一把 sk- Key，文本三个协议面同一端点根）。openai_compat 是
// 通用 OpenAI 适配：无内置端点、地址自填，以 Chat 上游承载 Chat 与 Responses 协议面，
// 排在特化平台之后作兜底。
export type UpstreamType =
  | "deepseek"
  | "ark"
  | "ark_plan"
  | "qwen_plan"
  | "opencode_go"
  | "minimax"
  | "openai_compat"
  | "anthropic_compat"
  | "systemone"
  | "generic"
  | "mock";

// Protocol 是协议面标识，与来源的 protocols 字段同域。文本三个协议面之外是
// 按「厂商 × 模态」各一个的厂商协议面：协议按「所属模型的 kind」圈定（服务端
// kindProtocols），一个 AIGC 模型的全部来源必须同一协议面。与文本三个协议面
// 不同，**厂商协议面就是客户端契约**——客户端得按那家厂商的官方文档构造请求，
// 路径是 `/<厂商段>` + 厂商站点根之后的原样那一段（minimax_video →
// /minimax/v2/…，ark_video / ark_image / ark_tts → /ark/api/v3/…；厂商段见 ProtocolFace）。
// 方舟按量与套餐是同一协议面的两种上游；ark_tts 只有 Agent Plan 服务。
export type Protocol =
  | "openai_chat"
  | "openai_responses"
  | "anthropic_messages"
  | "ark_video"
  | "ark_image"
  | "ark_tts"
  | "minimax_video"
  | "systemone";

// ProtocolFace 是厂商协议面的路径首段（服务端 config.ProtocolFace*）：设备只有一个
// 主机名，厂商面按 URL 第一段分开，首段之后就是厂商官方路径。
export type ProtocolFace = "ark" | "minimax" | "typesafe";

// protocolFaceOf 是协议面 → 厂商段的唯一映射；文本三面没有厂商段。
export function protocolFaceOf(p: Protocol): ProtocolFace | null {
  switch (p) {
    case "systemone":
      return "typesafe";
    case "ark_video":
    case "ark_image":
    case "ark_tts":
      return "ark";
    case "minimax_video":
      return "minimax";
    default:
      return null;
  }
}

// vendorSurfaceSubmitPaths 是各厂商协议面对客户端开放的**提交**路径（与服务端
// server.go 的路由表同表；查询 / 取消等后续路径在「可用模型」卡的教程里逐条写）。
// 文本三面走 TextProtocolSurfaces。
export function vendorSurfaceSubmitPaths(p: Protocol): string[] {
  switch (p) {
    case "systemone":
      return ["POST /typesafe/v1/systemone"];
    case "minimax_video":
      return ["POST /minimax/v2/video_generation", "POST /minimax/v2/h3_context_ir"];
    case "ark_video":
      return ["POST /ark/api/v3/contents/generations/tasks"];
    case "ark_image":
      return ["POST /ark/api/v3/images/generations"];
    case "ark_tts":
      return ["POST /ark/api/v3/tts/unidirectional"];
    default:
      return [];
  }
}

// ModelKind 是模型种类（建后不可改，改 kind 等于换模型）：它决定模型走哪组
// 入口——text 走三个对话协议面，video 走异步任务面，image 走同步出图入口，
// audio 走语音合成入口。
export type ModelKind = "text" | "video" | "image" | "audio" | "systemone";

// MiniMax 的国内/国际双站点（服务端 upstream.MinimaxSiteCN/Intl 同值）：
// minimax 上游的 base_url 只在这两个值里选，空串 = 国内缺省。两个站点的
// 账号与 Key 互相独立、余额不互通。
export const MinimaxSiteCN = "https://api.minimaxi.com";
export const MinimaxSiteIntl = "https://api.minimax.io";

// Upstream 对应服务端 upstreamJSON。凭证永不回显：只有末 4 位；
// api_key_last4 为空表示「无凭证的 mock」或「密文解不开，需重新录入」。
// balance_supported 表示该类型支持平台余额查询（服务端是唯一权威，界面只按
// 它显隐入口，不自维护类型表）。
export type ProtocolURLs = Partial<Record<Protocol, string>>;

export interface Upstream {
  protocol_urls?: ProtocolURLs;
  id: number;
  name: string;
  type: UpstreamType;
  catalog_id: string;
  platform_label: string;
  billing_mode: BillingMode | "none";
  api_key_last4: string;
  base_url: string;
  disabled: boolean;
  // egress_mode 是该账号的出站方式覆盖：inherit 跟随「网络与代理」页「模型与订阅接口」
  // 的出口，direct / proxy 强制（见 EgressStatus）。
  egress_mode: EgressMode;
  balance_supported: boolean;
  created_at: string;
  updated_at: string;
}

// ModelSource 对应服务端 sourceJSON：一条「模型 → 上游」的来源。
// upstream_model_id 空串表示与模型名相同；protocols 是这条来源运行时能服务
// 的入口（服务端按内置端点表算好，UI 不再自行推导）。
export interface ModelSource {
  id: number;
  model_id: number;
  upstream_id: number;
  upstream_name: string;
  upstream_type: UpstreamType;
  upstream_catalog_id: string;
  upstream_platform_label: string;
  upstream_billing_mode: BillingMode | "none";
  upstream_disabled: boolean;
  // upstream_egress_mode 是该来源所在账号的出站方式覆盖；同一模型的来源出口不一致时
  // 界面提示「切换来源的重试可能经不同出口」。
  upstream_egress_mode: EgressMode;
  upstream_model_id: string;
  priority: number;
  disabled: boolean;
  protocols: Protocol[];
}

// Pricing 是模型目录价：「价格字段名 → 整数微元」的扁平表（服务端
// usage.Pricing 同形）。null / 空对象 = 未定价——照常转发、金额记 0、界面挂
// 「未定价」警示徽章；显式写 0 的字段是"定价为免费"，与未定价是两回事。
export type Pricing = Record<string, number>;

// Model 对应服务端 modelJSON：name 就是客户端可见的原始模型名。
// entry_openai / entry_responses / entry_anthropic 是协议面开关（仅 text 有语义，默认全开，
// 至少留一个；AIGC 模型恒为 true 且界面不渲染开关）——数据面对关掉的入口
// 直接 404，契约见 docs/firmware/gateway.md#按模型的协议开关。
export interface Model {
  id: number;
  name: string;
  kind: ModelKind;
  // family 是 AIGC 模型声明的协议面（协议标识，如 ark_video；0014，建后不可改；text 恒空串）。
  // 空串的 video 行 = 存量未声明（迁移回填不到的无来源行），由首条上游懒钉。
  family: "" | Protocol;
  // protocol_face 是 family 所属厂商的路径首段（服务端派生、只读）；text 与未声明行为空串。
  protocol_face: "" | ProtocolFace;
  // agent 非空 = 官方价文件把这个名字标为该订阅的主力文本模型，本行因此是
  // 订阅流量的计价行（数据面按名取价记名义金额）。服务端逐次按已存文件注记、
  // 仅 text 行会带；无上游的这类行归「开发工具订阅」页（features/upstreams/domain.ts
  // 的 agentPricingModel），挂了上游照旧按 API 模型渲染。
  agent: "" | AgentProvider;
  disabled: boolean;
  entry_openai: boolean;
  entry_responses: boolean;
  entry_anthropic: boolean;
  pricing: Pricing | null;
  sources: ModelSource[];
}

// PricingField 是一个价格字段的录入规格。name 与服务端 usage.FieldsFor(kind)
// 的字段名逐字一致（服务端拒绝未知字段，写错即 400）；unit 是这个价格的计价
// 单位——录入一律是「元 / 该单位」，落到线上换算成「微元 / 该单位」。
export interface PricingField {
  name: string;
  group: string; // 表单分节：按厂商计费形态分组
  label: string;
  unit: string;
  hint?: string;
}

// 价格字段名（与服务端 internal/usage/pricing.go 的常量同值）。字段名带厂商
// 前缀是有意的：video 种类下两家的价签字段共用一份 kind 词汇表（服务端
// usage.FieldsFor 按 kind 圈定），前缀使两家价签互不覆盖——模型自身恒单一
// 协议面（0014 起建时声明）。
// 按 token 计价的单位。它是目录价里的**缺省单位**：读数处（PricingItems）只在单位不是
// 它时才写出来，「秒 / 张」这类必须写、「百万 token」不写——录价表单仍逐项标明单位。
export const UnitTokens = t("百万 token");

// pricingFieldsByKind 是各 kind 的价格字段集与排列顺序，镜像服务端的
// usage.FieldsFor(kind)——那边是唯一裁决方，这里加一档价必须同步。
const pricingFieldsByKind: Record<ModelKind, PricingField[]> = {
  systemone: [
    { name: "in", group: "System One", label: t("输入价"), unit: UnitTokens },
    { name: "out", group: "System One", label: t("输出价"), unit: UnitTokens },
  ],
  text: [
    { name: "in", group: t("文本对话"), label: t("输入价"), unit: UnitTokens },
    { name: "out", group: t("文本对话"), label: t("输出价"), unit: UnitTokens },
    {
      name: "cache_read",
      group: t("文本对话"),
      label: t("缓存命中价"),
      unit: UnitTokens,
      hint: t("留空表示按输入价计"),
    },
    { name: "cache_write", group: t("文本对话"), label: t("缓存写入价"), unit: UnitTokens, hint: t("留空表示按输入价计") },
  ],
  video: [
    { name: "ark_video_token", group: t("火山方舟 Seedance（视频）"), label: t("无参考视频"), unit: UnitTokens },
    { name: "ark_video_token_ref", group: t("火山方舟 Seedance（视频）"), label: t("含参考视频"), unit: UnitTokens },
    { name: "minimax_video_sec_768p", group: t("MiniMax H3（视频）"), label: t("768P 秒价"), unit: t("秒") },
    {
      name: "minimax_video_sec_2k",
      group: t("MiniMax H3（视频）"),
      label: t("2K 秒价"),
      unit: t("秒"),
      hint: t("只配一档时未知分辨率按已配的最高档计"),
    },
    {
      name: "minimax_video_image_extra",
      group: t("MiniMax H3（视频）"),
      label: t("超额参考图"),
      unit: t("张"),
      hint: t("只对超出 5 张免费额度的部分计费"),
    },
    { name: "minimax_context_ir_in", group: t("MiniMax H3（提示词增强）"), label: t("输入价"), unit: UnitTokens },
    { name: "minimax_context_ir_out", group: t("MiniMax H3（提示词增强）"), label: t("输出价"), unit: UnitTokens },
  ],
  image: [
    { name: "ark_image_each", group: t("火山方舟 Seedream（图像）"), label: t("按张计价"), unit: t("张") },
    {
      name: "ark_image_token",
      group: t("火山方舟 Seedream（图像）"),
      label: t("按 token 计价"),
      unit: UnitTokens,
      hint: t("与张价是相加关系，按上游价签只配其一"),
    },
  ],
  audio: [
    {
      name: "ark_tts_char",
      group: t("火山方舟 语音合成"),
      label: t("按字符计价"),
      unit: t("万字符"),
      hint: t("按厂商计费字符数计价"),
    },
  ],
};

// pricingFieldsFor 返回某 kind 的价格字段规格（副本，调用方改不动内部表）。
export function pricingFieldsFor(kind: ModelKind): PricingField[] {
  return pricingFieldsByKind[kind].map((f) => ({ ...f }));
}

// PricingPairs 是「要么都填、要么都不填」的字段组，与服务端 pricingPairs 同表。
// 只填一半是静默错账（缺的那一档会被按 0 元或按邻档计，而模型仍显示为已定价），
// 服务端因此直接 400——表单必须自己先拦下来，别把这条校验暴露成一句莫名其妙
// 的报错。表外的字段是**有意可选**的（cache_read 缺省按 in、两档秒价互为回退、
// 超额图像附加费、图像张价/token 价二选一），别顺手补进来。
export const PricingPairs: [string, string][] = [
  ["in", "out"],
  ["ark_video_token", "ark_video_token_ref"],
  ["minimax_context_ir_in", "minimax_context_ir_out"],
];

// 与 internal/auth 对齐的输入约束（服务端仍会校验，这里只做提示与预拦截）。
export const PasswordMinLen = 8;
export const PasswordMaxLen = 128;
export const LabelMaxLen = 128;

// 与 internal/admin 的目录校验对齐（catalogNameMaxRunes / apiKey*Runes /
// defaultSourcePriority）。
export const CatalogNameMaxLen = 128;
export const UpstreamKeyMinLen = 8;
export const UpstreamKeyMaxLen = 512;
export const DefaultSourcePriority = 100;

// 计费模式的默认优先级（数小者先）：订阅是已付费套餐先用满 → 100；
// 用量按 token 计费作溢出兜底 → 200。这是挂来源时的默认值，可手动改；
// 数值相同时服务端还有订阅先行的裁决位（store.billingRankSQL）。
export const SubscriptionSourcePriority = 100;
export const UsageSourcePriority = 200;

// ---- 数据升级（仅 admin）----

// ModelCatalogStatus 是模型目录数据（平台、模型、价格合一的一份文件）的状态读数。
// 设备恒有固件内嵌的基线，所以 supported=false 只说「此刻更新不了」，不说「没得选」；
// origin 是当前生效的那份，builtin = 内嵌基线，synced = 同步来的更新版本（比版本号，
// 不比时间）；data_tag 是它合成自数据仓库的哪个正式发布；priced 是带价的型号数。
// synced_at 是上次落库时刻（存着但没生效时也报）。
export interface ModelCatalogStatus {
  supported: boolean;
  url?: string;
  origin: "builtin" | "synced";
  version: number;
  updated_at?: string;
  data_tag?: string;
  builtin_version: number;
  platforms: number;
  models: number;
  priced: number;
  agents: number;
  synced_at?: string;
}

// CatalogAutoStatus 是每小时数据升级的读数。enabled = 已接入模型数据仓库。
//
// 两点别读错：
//   interval_seconds 是自动检查周期。
//   两个时刻都是本进程内的读数，重启即空。已落库目录的 synced_at 随文件持久化。
export interface CatalogAutoStatus {
  enabled: boolean;
  interval_seconds: number;
  last_checked_at?: string;
  last_updated_at?: string;
}

export interface DataStatus {
  model_catalog: ModelCatalogStatus;
  automatic: CatalogAutoStatus;
}

export function getDataStatus(): Promise<DataStatus> {
  return request("GET", "/admin/v1/system/data");
}

// ---- 固件升级（仅 admin，docs/firmware/updates.md#固件升级）----

// FirmwareRelease 是官网发布目录的一行。
export interface FirmwareRelease {
  version: string;
  channel: string;
  artifactUrl: string;
  artifactSha256: string;
  sizeBytes: number;
  releaseNotes: string;
  minVersion: string;
  publishedAt?: string;
}

// FirmwareAdvisory 是最近一次升级情报：latest 是现在就能装的那个（可能是
// 垫脚石中间版本），newest 是官网索引里最新的那个；source 当前恒为 website。
export interface FirmwareAdvisory {
  latest?: FirmwareRelease | null;
  newest?: FirmwareRelease | null;
  upgrade_available: boolean;
  checked_at: string;
  source: string;
}

export interface FirmwareStaged {
  version: string;
  sha256: string;
  size_bytes: number;
  source: string; // website | upload
  staged_at: string;
}

export interface FirmwareResult {
  kind: string; // install | rollback
  from_version: string;
  to_version: string;
  outcome: string; // success | rolled_back | failed
  reason?: string;
  finished_at: string;
}

// FirmwareEngine 是升级引擎（llmgate-updated）读数；available=false = socket
// 不可达（未部署引擎的老板子 / 开发机），此时安装与回退不可用、其余照常。
export interface FirmwareEngine {
  available: boolean;
  busy?: boolean;
  phase?: string;
  installed_version?: string;
  prev_version?: string;
  last_result?: FirmwareResult | null;
}

export interface FirmwareStatus {
  // 固件唯一的版本名称（形如 26082217-2d81）。产品里没有第二个版本号。
  current_version: string;
  advisory?: FirmwareAdvisory | null;
  downloading: boolean;
  download_error?: string;
  staged?: FirmwareStaged | null;
  engine: FirmwareEngine;
}

export function getFirmwareStatus(): Promise<FirmwareStatus> {
  return request("GET", "/admin/v1/system/firmware");
}

export function firmwareCheck(): Promise<FirmwareStatus> {
  return request("POST", "/admin/v1/system/firmware/check");
}

// firmwareDownload 服务端同步陪等最多 60s：小包一次返回就绪，大包/慢链路
// 返回「下载中」快照，结果落在状态里、刷新可见（零轮询）。
export function firmwareDownload(): Promise<FirmwareStatus> {
  return request("POST", "/admin/v1/system/firmware/download");
}

export function firmwareInstall(): Promise<FirmwareStatus> {
  return request("POST", "/admin/v1/system/firmware/install");
}

export function firmwareRollback(): Promise<FirmwareStatus> {
  return request("POST", "/admin/v1/system/firmware/rollback");
}

export function firmwareDiscardStaged(): Promise<FirmwareStatus> {
  return request("DELETE", "/admin/v1/system/firmware/staged");
}

// firmwareUpload 上传固件包：全管理台唯一的非 JSON 变更请求——裸二进制体
// （application/octet-stream），CSRF 头照旧。走 client.ts 的 requestBinary，
// 与 request 同一套错误解码与 401 回调。
export function firmwareUpload(file: File): Promise<FirmwareStatus> {
  return requestBinary<FirmwareStatus>("/admin/v1/system/firmware/upload", file);
}

// ---- 会话 ----
//
// 设备只有一个登录口令（出厂 llm-gate），登录因此没有用户名这一项。
// login 是唯一的无会话管理 API。

export function login(password: string): Promise<void> {
  return request("POST", "/admin/v1/login", { password });
}

export function logout(): Promise<void> {
  return request("POST", "/admin/v1/logout");
}

// session 是 boot 探针：有会话 204，没有则 401（客户端据此送去登录页）。
// 它刻意不回 body——设备没有「当前用户」这种东西可答。
export function session(): Promise<void> {
  return request("GET", "/admin/v1/session");
}

// firmwareVersion 取登录页规格铭牌的两项公开事实：固件唯一版本名称与服务端
// 按 boardinfo 识别的本机型号。**免会话**，因为登录页在会话之前。登录后的
// 顶栏不走这条——两项都搭 getEndpoints 那趟车回来，仍只发一个请求。
export function firmwareVersion(): Promise<{ version: string; hardware_model: string }> {
  return request("GET", "/admin/v1/version");
}

// changePassword 改登录口令（验旧口令）：成功后服务端清空全部旧会话并为当前
// 浏览器经 Set-Cookie 轮换新会话，无需重新登录。
export function changePassword(oldPassword: string, newPassword: string): Promise<void> {
  return request("POST", "/admin/v1/password", {
    old_password: oldPassword,
    new_password: newPassword,
  });
}

// ---- 接入读数（使用API页用） ----

// AccessAddress 是设备的一个对外 IPv4 地址；primary 表示本页这条连接就落在
// 它上面，对当前浏览器一定可达（服务端已把它排在最前）。
export interface AccessAddress {
  host: string;
  interface: string;
  primary: boolean;
}

// DeviceEndpoints 是「怎么连到这台设备」的地址读数。浏览器只知道自己走的
// 那一条——从域名打开管理台的看不到内网 IP，设备有两块网卡时也只看得到一块，
// 端口更是只对当前这条路径成立，所以端口也由设备给。
export interface DeviceEndpoints {
  addresses: AccessAddress[];
  // http_port 是设备的明文监听端口；内网 IP 直连恒走它。缺省（0/undefined）
  // 表示服务端没能给出，界面退回浏览器当前端口。
  http_port?: number;
  // 当前生效的公网接入基址：外网映射登记的地址，或 Cloudflare Tunnel 启用后的
  // https://<hostname>（两者二选一，见 ExternalAccess）。设备只公布地址；外网
  // 映射的链路由管理员维护，Tunnel 由设备自己连出。
  external_url?: string;
}

// ServableModel 是客户端现在就能调用的一个模型：名字直接填进请求的 model
// 字段。protocols 为空数组说明它列得出但三个协议面都不可用（来源的上游类型
// 不服务任何入口），界面照实标出来。
export interface ServableModel {
  name: string;
  protocols: Protocol[];
}

// AIGCModel 是一个视频/图像模型的最小读数。模型固定一个厂商协议面（源头厂商
// 官方接口），api 字段就是它的协议标识（如 minimax_video）、protocol_face 是厂商段
// （如 minimax）——它们是客户端契约的一部分（客户端要按该厂商官方文档构造请求、
// 打「接入地址 + /<厂商段>」），所以对 member 可见；使用API页据此渲染正确的官方
// 路径与示例。available 为假 = 名字列得出但来源全挂在不服务该种类协议面的上游上，
// 提交一律 404。
export interface AIGCModel {
  name: string;
  kind: "video" | "image" | "audio";
  api?: string;
  protocol_face?: ProtocolFace;
  available: boolean;
}

// AgentsAccess 是「这台设备现在能不能当某种 agent 后端用」的读数（迭代 11；
// 2026-08-12 起每个 provider 一项）。available=false 时「使用Agent」页对应分节
// 不渲染启动命令，只说该找谁开通——账号的名称、账号标识、状态与凭据都不在
// 这里，那些是管理员视角（「模型接入 → 开发工具订阅」页，仅 admin）。
export interface AgentsAccess {
  /** 这一项说的是哪一种 agent（codex | grok | claude | cursor | antigravity）；每种恒在场。 */
  provider: AgentProvider;
  /** 存在一份已连接、启用且可用的订阅（需重新登录的那种算不可用）。 */
  available: boolean;
  /** 管理员设的默认模型，写进对应 CLI 的配置；空 = 未设或当前不可用。 */
  default_model: string;
}

export interface APIModelCount {
  systemone?: number;
  text: number;
  aigc: number;
}

// AccessSnapshot 是使用API页要的全部读数，一次请求取齐。
export interface AccessSnapshot {
  endpoints: DeviceEndpoints;
  models: ServableModel[];
  // aigc_models 是视频/图像模型清单；没有这类模型时字段缺省。
  aigc_models?: AIGCModel[];
  systemone_models?: { name: string; api: "systemone"; protocol_face: "typesafe" }[];
  // 管理顶栏按可用来源的计费模式分别去重；同一模型可在两组各计一次。
  // Key 接入页复用的快照与降级快照不含这项管理读数。
  api_model_counts?: Record<BillingMode, APIModelCount>;
  // agents 是各订阅代理的可用性数组（服务端恒在场、恒含全部 provider；
  // 可选只为容纳降级快照——读不到读数时整段缺省）。
  agents?: AgentsAccess[];
  // firmware_version 是固件唯一的版本名称（形如 26082217-2d81）。它搭这趟车
  // 是为了守住外壳顶栏「挂载时只发一个请求」那条纪律（topbar.tsx 开头）。
  firmware_version: string;
  // hardware_model 是服务端按本机 boardinfo 型号档案识别出的技术型号代号。
  // 空串表示平台无法识别，界面不显示该格。
  hardware_model: string;
  // 本地管理显示名；Key 接入页和公开铭牌不含此项。
  device_name?: string;
}

// AgentProvider 是受支持的 agent 订阅类型。用户可见文案里 codex 说
// 「Codex」、grok 说「Grok Build」、claude 说「Claude Code」、cursor 说「Cursor」、
// antigravity 说「Antigravity」。
export type AgentProvider = "codex" | "grok" | "claude" | "cursor" | "antigravity";
// OAuthAgentProvider 使用通用登录端点（login/start + login/callback）；Claude 使用专用
// 手动授权码端点，Cursor 使用 API Key 粘贴端点。
export type OAuthAgentProvider = Exclude<AgentProvider, "claude" | "cursor">;
// ImportAgentProvider 另有「粘贴 auth.json」导入入口；Antigravity 只能走浏览器登录。
export type ImportAgentProvider = Exclude<OAuthAgentProvider, "antigravity">;
export type DevToolName = AgentProvider | "opencode" | "mcode";

// devToolLabels 是用户可见名字的完整查表：新 provider 忘了登记会被类型检查
// 拦下，而不是悄悄顶成别家的名字。
const devToolLabels: Record<DevToolName, string> = {
  codex: "Codex",
  grok: "Grok Build",
  claude: "Claude Code",
  cursor: "Cursor",
  antigravity: "Antigravity",
  opencode: "OpenCode",
  mcode: "MiniMax Code",
};

// agentProviderLabel 是用户可见的 provider 名。入参保持宽类型（Model.agent
// 这类服务端串）；查不到的值原样透出，不顶成别家的名字。
export function agentProviderLabel(provider: string): string {
  return devToolLabels[provider as DevToolName] ?? provider;
}

export function devToolLabel(tool: DevToolName): string {
  return devToolLabels[tool];
}

// getEndpoints 取接入读数：页面加载读一次（无轮询），服务端只做一次网卡
// 枚举、一次外网映射点查与必要的模型、订阅读取，不给设备添负担。
export function getEndpoints(): Promise<AccessSnapshot> {
  return request("GET", "/admin/v1/endpoints");
}

export function setDeviceName(name: string): Promise<{ name: string }> {
  return request("PUT", "/admin/v1/system/device-name", { name });
}

// ---- 凭 API 密钥自证的只读读数（「接入方法」页 /ui/connect，无会话） ----
//
// 两条端点都在数据面、都只认 Bearer Key（keyRequest）：
// - /gate-helper/v1/endpoints 是 getEndpoints 那份读数的按 Key 版本——地址与铭牌
//   同一份，模型清单按这把 Key 的「可用模型」范围裁剪，**没有 agents**；
// - /gate-helper/v1/config 是 gate 每次启动前读的同一份开发工具策略：各种订阅对这把
//   Key 可不可用、每个工具能看见哪些模型。页面据它拼出 AgentsAccess 交给
//   DevToolGuide，并把各工具的可见模型列给使用者看。

export interface KeyAccessSnapshot {
  endpoints: DeviceEndpoints;
  models: ServableModel[];
  aigc_models?: AIGCModel[];
  systemone_models?: { name: string; api: "systemone"; protocol_face: "typesafe" }[];
  firmware_version: string;
  hardware_model: string;
}

export interface DevToolPolicySubscription {
  provider: AgentProvider;
  /** 管理员为这把 Key 勾了该订阅。 */
  configured: boolean;
  /** 勾了、且设备上该订阅已连接可用。 */
  available: boolean;
  default_model: string;
}

export interface DevToolPolicyModel {
  name: string;
  source: "subscription" | "catalog";
}

export interface DevToolPolicyTool {
  default_model: string;
  models: DevToolPolicyModel[];
}

export interface DevToolPolicy {
  schema_version: number;
  revision: number;
  subscriptions: DevToolPolicySubscription[];
  tools: Partial<Record<DevToolName, DevToolPolicyTool>>;
}

export function keyEndpoints(key: string): Promise<KeyAccessSnapshot> {
  return keyRequest("/gate-helper/v1/endpoints", key);
}

export function keyDevToolConfig(key: string): Promise<DevToolPolicy> {
  return keyRequest("/gate-helper/v1/config", key);
}

// ---- 公网接入方式（网络与代理页，仅 admin） ----

// ExternalMode 是公网接入方式三态：none 不开放、manual 外网映射、cloudflare
// Cloudflare Tunnel。两种设置分别保留，切换时不要求重填；Tunnel 启用中不能切走
// （服务端 409 cloudflare_tunnel_active）。
export type ExternalMode = "none" | "manual" | "cloudflare";

export interface ExternalAccess {
  mode: ExternalMode;
  manual_url: string;
  // external_url 是按 mode 派生的当前生效基址；none 或 Tunnel 未启用时缺席。
  external_url?: string;
  cloudflare_enabled: boolean;
}

export function getExternal(): Promise<{ external: ExternalAccess }> {
  return request("GET", "/admin/v1/system/external");
}

// setExternal 选择方式并保存外网映射地址（manual 模式必须非空；其余模式下也会
// 保存，空串即清除）。
export function setExternal(mode: ExternalMode, manualURL: string): Promise<{ external: ExternalAccess }> {
  return request("PUT", "/admin/v1/system/external", { mode, manual_url: manualURL });
}

// ---- 出站代理（网络与代理页，仅 admin；docs/firmware/egress.md#配置与管理接口） ----

// EgressProvider：""（不使用代理）| socks5 | clash（连接已有 Clash / Mihomo 的 SOCKS 端口）|
// mihomo（Clash 订阅：设备内置内核，地址由固件管理，见 ProxyCoreStatus）。前两种都只经标准
// SOCKS5 CONNECT 通信，区别只在界面引导。
export type EgressProvider = "" | "socks5" | "clash" | "mihomo";
// EgressScope 是六类互联网出口；每类各自选 direct / proxy，缺省全部 direct。
export type EgressScope = "model_api" | "agent_auth" | "official_site" | "cli_artifacts" | "component_artifacts" | "proxy_subscription";
export type EgressRoute = "direct" | "proxy";
// EgressMode 是单个上游账号对 model_api 出口的覆盖。
export type EgressMode = "inherit" | "direct" | "proxy";

export interface EgressTestStage {
  name: "proxy_tcp" | "socks5" | "tls" | "https" | string;
  ok: boolean;
  latency_ms: number;
  detail?: string;
}

export interface EgressTestResult {
  ok: boolean;
  at: string;
  target: string;
  stages: EgressTestStage[];
  category?: string;
  message?: string;
}

export interface EgressPassiveError {
  category: string;
  message: string;
  at: string;
}

export interface EgressStatus {
  provider: EgressProvider;
  address: string;
  username_set: boolean;
  password_set: boolean;
  // configured：已声明代理端点；available：凭据可用（解封成功）。不可用时选了代理的流量失败关闭。
  configured: boolean;
  available: boolean;
  unavailable_reason?: string;
  routes: Record<EgressScope, EgressRoute>;
  last_test?: EgressTestResult;
  last_errors?: Partial<Record<EgressScope, EgressPassiveError>>;
  providers: { id: EgressProvider; label: string }[];
  scopes: { id: EgressScope; label: string; route: EgressRoute }[];
  overrides: { upstream_id: number; name: string; egress_mode: EgressMode; disabled: boolean }[];
}

// EgressPatch：字段全部可选；username / password 省略即保留、空串即清除；provider 传 ""
// 清除整个端点（仍有分类或账号经代理时服务端拒绝）。routes 只覆盖给出的分类。
export interface EgressPatch {
  provider?: EgressProvider;
  address?: string;
  username?: string;
  password?: string;
  routes?: Partial<Record<EgressScope, EgressRoute>>;
}

type EgressReply = { egress: EgressStatus };

export function getEgress(): Promise<EgressReply> {
  return request("GET", "/admin/v1/system/egress");
}

export function updateEgress(patch: EgressPatch): Promise<EgressReply> {
  return request("PATCH", "/admin/v1/system/egress", patch);
}

// testEgress 对固定 HTTPS 目标做四层诊断；结果随读数的 last_test 返回。
export function testEgress(): Promise<EgressReply> {
  return request("POST", "/admin/v1/system/egress/test", {});
}

// ---- Clash 订阅 / 设备内置内核（出站代理分区，仅 admin；docs/firmware/egress.md#内置-mihomo-内核） ----

// ProxyCoreComponent 是 Mihomo 组件层读数：与 cloudflared 同一形状（ComponentStatus），
// 清单条目多两个 gzip 字段（ComponentRelease.unpacked*）。
export type ProxyCoreComponent = ComponentStatus;

// ProxyCoreCore 是内核 unit 读数。state：stopped / starting / running / failed / unknown。
export interface ProxyCoreCore {
  engine_available: boolean;
  state: string;
  unit_state?: string;
  restarts: number;
  ready: boolean;
}

export interface ProxyCoreUserInfo {
  upload: number;
  download: number;
  total: number;
  expire: number;
}

// ProxyCoreSubscription 是订阅读数：只有站点主机名、节点数与用量，不含地址与节点凭据。
export interface ProxyCoreSubscription {
  set: boolean;
  host?: string;
  fetched_at?: string;
  node_count: number;
  dropped: number;
  user_info?: ProxyCoreUserInfo | null;
  last_error?: string;
}

// ProxyCoreNode 的 latency_ms 是最近一轮测试直连节点服务器的 TCP 连接耗时（毫秒，成功至少 1）；
// latency_failed 表示那轮没连上。两者都缺席 = 还没测过。
export interface ProxyCoreNode {
  name: string;
  type: string;
  latency_ms?: number;
  latency_failed?: boolean;
}

export interface ProxyCoreStatus {
  enabled: boolean;
  license_accepted: boolean;
  port: number;
  // address 是内核起来后出站代理指向的本机地址（127.0.0.1:<port>）。
  address: string;
  platform: string;
  component: ProxyCoreComponent;
  core: ProxyCoreCore;
  subscription: ProxyCoreSubscription;
  nodes: ProxyCoreNode[];
  // selected 是选定节点名；空 = 自动选择。
  selected: string;
  // latency_tested_at 是最近一轮节点延迟测试的时刻（没测过则缺席）。
  latency_tested_at?: string;
  last_error?: string;
}

type ProxyCoreReply = { proxy_core: ProxyCoreStatus };

export function getProxyCore(): Promise<ProxyCoreReply> {
  return request("GET", "/admin/v1/system/proxy-core");
}

// setProxyCoreSubscription 保存订阅地址（服务端密封）并立即拉取；地址只在这次请求体里出现。
export function setProxyCoreSubscription(url: string): Promise<ProxyCoreReply> {
  return request("PUT", "/admin/v1/system/proxy-core/subscription", { url });
}

export function refreshProxyCoreSubscription(): Promise<ProxyCoreReply> {
  return request("POST", "/admin/v1/system/proxy-core/subscription/refresh", {});
}

export function clearProxyCoreSubscription(): Promise<ProxyCoreReply> {
  return request("DELETE", "/admin/v1/system/proxy-core/subscription");
}

export function selectProxyCoreNode(name: string): Promise<ProxyCoreReply> {
  return request("PUT", "/admin/v1/system/proxy-core/node", { name });
}

// testProxyCoreLatency 让设备直连各节点服务器测一轮 TCP 连接延迟；结果随读数的 nodes 返回。
export function testProxyCoreLatency(): Promise<ProxyCoreReply> {
  return request("POST", "/admin/v1/system/proxy-core/latency", {});
}

export function enableProxyCore(acceptLicense: boolean): Promise<ProxyCoreReply> {
  return request("POST", "/admin/v1/system/proxy-core/enable", { accept_license: acceptLicense });
}

export function disableProxyCore(): Promise<ProxyCoreReply> {
  return request("POST", "/admin/v1/system/proxy-core/disable", {});
}

type MihomoComponentReply = { component: ProxyCoreComponent };

export function mihomoCheck(): Promise<MihomoComponentReply> {
  return request("POST", "/admin/v1/system/components/mihomo/check", {});
}

export function mihomoImportManifest(index: string, signature: string): Promise<MihomoComponentReply> {
  return request("POST", "/admin/v1/system/components/mihomo/manifest", { index, signature });
}

export function mihomoDownload(): Promise<MihomoComponentReply> {
  return request("POST", "/admin/v1/system/components/mihomo/download", {});
}

export function mihomoUpload(file: File): Promise<MihomoComponentReply> {
  return requestBinary<MihomoComponentReply>("/admin/v1/system/components/mihomo/upload", file);
}

export function mihomoInstall(): Promise<MihomoComponentReply & { gateway_restart?: boolean }> {
  return request("POST", "/admin/v1/system/components/mihomo/install", {});
}

export function mihomoRollback(): Promise<MihomoComponentReply> {
  return request("POST", "/admin/v1/system/components/mihomo/rollback", {});
}

export function mihomoDiscard(): Promise<MihomoComponentReply> {
  return request("DELETE", "/admin/v1/system/components/mihomo/staged");
}

// mihomoRemove 卸载 Mihomo 内核组件（整个 A/B 槽位目录）；内核启用中服务端答 409
// component_in_use，订阅与节点选择保留。只限 LAN。
export function mihomoRemove(): Promise<MihomoComponentReply> {
  return request("DELETE", "/admin/v1/system/components/mihomo");
}

// ---- Codex App Server 组件（「组件管理」页，仅 admin） ----
//
// 只有槽位安装 / 升级 / 回退 / 卸载，没有启停：组件没有常驻 unit，也没有使用它的功能开关，
// 卸载不设 component_in_use 守卫。制品是 OpenAI 官方 release 的 tar.gz（解包出唯一成员）。

type CodexAppServerComponentReply = { component: ComponentStatus };

export function getCodexAppServer(): Promise<CodexAppServerComponentReply> {
  return request("GET", "/admin/v1/system/components/codex-app-server");
}

export function codexAppServerCheck(): Promise<CodexAppServerComponentReply> {
  return request("POST", "/admin/v1/system/components/codex-app-server/check", {});
}

export function codexAppServerImportManifest(index: string, signature: string): Promise<CodexAppServerComponentReply> {
  return request("POST", "/admin/v1/system/components/codex-app-server/manifest", { index, signature });
}

export function codexAppServerDownload(): Promise<CodexAppServerComponentReply> {
  return request("POST", "/admin/v1/system/components/codex-app-server/download", {});
}

export function codexAppServerUpload(file: File): Promise<CodexAppServerComponentReply> {
  return requestBinary<CodexAppServerComponentReply>("/admin/v1/system/components/codex-app-server/upload", file);
}

export function codexAppServerInstall(): Promise<CodexAppServerComponentReply> {
  return request("POST", "/admin/v1/system/components/codex-app-server/install", {});
}

export function codexAppServerRollback(): Promise<CodexAppServerComponentReply> {
  return request("POST", "/admin/v1/system/components/codex-app-server/rollback", {});
}

export function codexAppServerDiscard(): Promise<CodexAppServerComponentReply> {
  return request("DELETE", "/admin/v1/system/components/codex-app-server/staged");
}

export function codexAppServerRemove(): Promise<CodexAppServerComponentReply> {
  return request("DELETE", "/admin/v1/system/components/codex-app-server");
}

// ---- Cloudflare Tunnel（仅 admin，docs/firmware/network.md#cloudflare-tunnel） ----

export type CloudflareExposure = "api_only" | "api_and_admin";

export interface CloudflareConfig {
  hostname: string;
  exposure: CloudflareExposure;
  auto_update: boolean;
}

// ComponentRelease 是签名组件清单里的一个精确版本条目。
export interface ComponentRelease {
  version: string;
  platform: string;
  artifactUrl: string;
  artifactSha256: string;
  sizeBytes: number;
  // 打包发布的组件（Mihomo 为 gzip、Codex App Server 为 tar.gz）另带解包后长度/摘要与许可证链接。
  packaging?: string;
  unpackedSha256?: string;
  unpackedSizeBytes?: number;
  licenseUrl?: string;
  license: string;
  sourceUrl?: string;
  minComponentManager: number;
  allowInstall: boolean;
  allowUpdate: boolean;
  blocked: boolean;
  note?: string;
  publishedAt?: string;
}

// ComponentAdvisory 是按本机平台与已装版本筛出的安装建议：latest 是现在就能装的，
// newest 是清单里最新的（可能因阻断或许可不可装）。
export interface ComponentAdvisory {
  revision: number;
  source: string; // website | upload | stored
  checked_at?: string;
  latest?: ComponentRelease | null;
  newest?: ComponentRelease | null;
  installed_blocked: boolean;
  needs_firmware?: boolean;
}

export interface ComponentStaged {
  version: string;
  sha256: string;
  size_bytes: number;
  source: string; // website | upload
  staged_at: string;
}

// ComponentStatus 是第三方组件（cloudflared、Mihomo 内核、Codex App Server）共用的组件层读数，「组件管理」页
// 与各功能页的先决条件卡都只认它。state：engine_unavailable / downloading / blocked / staged /
// not_installed / update_available / installed。
export interface ComponentStatus {
  engine_available: boolean;
  state: string;
  installed: boolean;
  version?: string;
  slot?: string;
  previous_version?: string;
  staged?: ComponentStaged | null;
  advisory?: ComponentAdvisory | null;
  downloading: boolean;
  download_error?: string;
  website_enabled: boolean;
}

export type CloudflareComponent = ComponentStatus;

// CloudflareConnector 是 connector 层读数。state：stopped / connecting /
// connected / degraded / unknown。
export interface CloudflareConnector {
  engine_available: boolean;
  state: string;
  unit_state?: string;
  restarts: number;
  ready_connections: number;
}

// CloudflareOrigin 是 origin 层读数。state：not_listening / listening / admin_gated。
export interface CloudflareOrigin {
  state: string;
  listening: boolean;
  admin_gate_ok: boolean;
  hostname?: string;
  exposure?: string;
  socket_exists: boolean;
}

export interface CloudflareTestCheck {
  layer: "component" | "connector" | "origin" | "public" | string;
  ok: boolean;
  detail: string;
}

export interface CloudflareTestReport {
  at: string;
  public: boolean;
  ok: boolean;
  checks: CloudflareTestCheck[];
}

// CloudflareStatus 是四层状态 + 配置（不含 token）。credential.state：unset /
// sealed / unreadable。service_url 是要逐字填进 Cloudflare Published application
// 的 Service URL。
export interface CloudflareStatus {
  config: CloudflareConfig;
  enabled: boolean;
  external_url?: string;
  socket: string;
  platform: string;
  credential: { state: "unset" | "sealed" | "unreadable" | string };
  component: CloudflareComponent;
  connector: CloudflareConnector;
  origin: CloudflareOrigin;
  last_test?: CloudflareTestReport | null;
  last_error?: string;
  mode: ExternalMode;
  service_url: string;
}

export function getCloudflareTunnel(): Promise<{ tunnel: CloudflareStatus }> {
  return request("GET", "/admin/v1/system/cloudflare-tunnel");
}

// CloudflarePatch 三态：字段缺席 = 不改；token 缺席 = 保留已密封的那把，
// clear_token 才销毁。token 只走这一次请求，任何响应都不回显。
export interface CloudflarePatch {
  hostname?: string;
  exposure?: CloudflareExposure;
  auto_update?: boolean;
  token?: string;
  clear_token?: boolean;
}

export function updateCloudflareTunnel(patch: CloudflarePatch): Promise<{ tunnel: CloudflareStatus }> {
  return request("PUT", "/admin/v1/system/cloudflare-tunnel", patch);
}

// enableCloudflareTunnel 要带两道确认：接受 Cloudflare 的第三方数据路径与组件
// 许可证；exposure 为 api_and_admin 时再确认把管理面暴露到公网。
export function enableCloudflareTunnel(
  acceptThirdParty: boolean,
  confirmAdminExposure: boolean,
): Promise<{ tunnel: CloudflareStatus }> {
  return request("POST", "/admin/v1/system/cloudflare-tunnel/enable", {
    accept_third_party: acceptThirdParty,
    confirm_admin_exposure: confirmAdminExposure,
  });
}

export function disableCloudflareTunnel(keepToken: boolean): Promise<{ tunnel: CloudflareStatus }> {
  return request("POST", "/admin/v1/system/cloudflare-tunnel/disable", { keep_token: keepToken });
}

// testCloudflareTunnel 本地分层自检；publicProbe 为真时设备再对 https://<hostname>/healthz
// 探一次。服务端不设长等待，但公网探测可能要十几秒。
export function testCloudflareTunnel(
  publicProbe: boolean,
): Promise<{ report: CloudflareTestReport; tunnel: CloudflareStatus }> {
  return request("POST", "/admin/v1/system/cloudflare-tunnel/test", { public: publicProbe });
}

export function deleteCloudflareTunnel(removeComponent: boolean): Promise<{ tunnel: CloudflareStatus }> {
  return request("POST", "/admin/v1/system/cloudflare-tunnel/delete", { remove_component: removeComponent });
}

export function getCloudflaredComponent(): Promise<{ component: CloudflareComponent }> {
  return request("GET", "/admin/v1/system/components/cloudflared");
}

export function cloudflaredCheck(): Promise<{ component: CloudflareComponent }> {
  return request("POST", "/admin/v1/system/components/cloudflared/check");
}

// cloudflaredImportManifest 离线导入官网发布的签名清单（stable.json 与 stable.json.sig
// 的原文），走与在线检查同一套验签与防回退。
export function cloudflaredImportManifest(
  index: string,
  signature: string,
): Promise<{ component: CloudflareComponent }> {
  return request("POST", "/admin/v1/system/components/cloudflared/manifest", { index, signature });
}

// cloudflaredDownload 服务端同步陪等最多 60s；大包/慢链路返回「拉取中」快照，
// 结果落在状态里、刷新可见（零轮询）。**不能加请求超时**。
export function cloudflaredDownload(): Promise<{ component: CloudflareComponent }> {
  return request("POST", "/admin/v1/system/components/cloudflared/download");
}

// cloudflaredUpload 上传管理员在电脑上从官方 release 下载的制品：裸二进制体，
// 摘要必须命中清单条目。
export function cloudflaredUpload(file: File): Promise<{ component: CloudflareComponent }> {
  return requestBinary<{ component: CloudflareComponent }>("/admin/v1/system/components/cloudflared/upload", file);
}

// 安装应答里的 gateway_restart：升级引擎补齐了组件的部署（专用用户 / 组、unit），网关要加入新的
// 系统组，引擎会在应答后重启它一次——界面据此提示并稍后整页刷新。
export function cloudflaredInstall(): Promise<{ component: CloudflareComponent; gateway_restart?: boolean }> {
  return request("POST", "/admin/v1/system/components/cloudflared/install");
}

export function cloudflaredRollback(): Promise<{ component: CloudflareComponent }> {
  return request("POST", "/admin/v1/system/components/cloudflared/rollback");
}

export function cloudflaredDiscard(): Promise<{ component: CloudflareComponent }> {
  return request("DELETE", "/admin/v1/system/components/cloudflared/staged");
}

// cloudflaredRemove 卸载 cloudflared 组件（整个 A/B 槽位目录）；Tunnel 启用中服务端答 409
// component_in_use，本机 Tunnel 设置与密封 token 保留。只限 LAN。
export function cloudflaredRemove(): Promise<{ component: CloudflareComponent }> {
  return request("DELETE", "/admin/v1/system/components/cloudflared");
}

// ---- API密钥 ----

export function listKeys(includeArchived = false): Promise<{ keys: ApiKey[] }> {
  return request("GET", includeArchived ? "/admin/v1/keys?include_archived=1" : "/admin/v1/keys");
}

// createKey 签发一把 Key。响应带 plaintext 供当场复制；此后随时可经 revealKey
// 重新取回（明文封存入库）。
export function createKey(label: string): Promise<{ key: ApiKey; plaintext: string }> {
  return request("POST", "/admin/v1/keys", { label });
}

// revealKey 解封 Key 明文（自助复制）。签发于旧版本固件的 Key 无封存明文，
// 409 plaintext_unavailable（列表的 plaintext_available 已预告，正常路径不会
// 走到）。
export function revealKey(id: number): Promise<{ plaintext: string }> {
  return request("POST", `/admin/v1/keys/${id}/plaintext`);
}

// KeyPatch 只列可写字段。label 空串 = 清除标签；限额四字段是**三态**：
// 不传 = 本次不改，null = 清除限额（不限），数字 = 设成这个值（0 是合法额度，
// 一律拒绝，与 null 泾渭分明）。服务端 internal/admin/limits.go 是同一套语义。
export interface KeyPatch {
  label?: string;
  disabled?: boolean;
  budget_day_micro?: number | null;
  budget_week_micro?: number | null;
  budget_month_micro?: number | null;
  rpm_limit?: number | null;
}

export function updateKey(id: number, patch: KeyPatch): Promise<{ key: ApiKey }> {
  return request("PATCH", `/admin/v1/keys/${id}`, patch);
}

export function setKeyDisabled(id: number, disabled: boolean): Promise<{ key: ApiKey }> {
  return updateKey(id, { disabled });
}

// adjustKeyMeteredAllowance 增量调整按量额度：正数增加、负数扣减。不能用 PATCH
// 设置绝对值，否则会覆盖同一时刻计量器正在落库的消费扣减。
export function adjustKeyMeteredAllowance(id: number, deltaMicro: number): Promise<{ key: ApiKey }> {
  return request("POST", `/admin/v1/keys/${id}/metered-allowance`, { delta_micro: deltaMicro });
}

// deleteKey 物理删除一把**没有使用记录**的 Key（不可撤销：封存明文随行删除，删了
// 只能重签一把）。账本 / AIGC 任务 / 媒体生成里有它的行则 409 key_has_history，
// 出路是 archiveKey。
export function deleteKey(id: number): Promise<void> {
  return request("DELETE", `/admin/v1/keys/${id}`);
}

// archiveKey 归档一把 Key（不可逆）：凭据作废（数据面立即 401、明文再也复制不出），
// 行、标签与用量历史保留，用量页仍能把它对回名字。重复归档幂等。
export function archiveKey(id: number): Promise<{ key: ApiKey }> {
  return request("POST", `/admin/v1/keys/${id}/archive`);
}

// DevToolSubscriptionChoices 是五种订阅各自钉死的账号行 id（AgentAccount.id）；
// null = 这把 Key 未获授权使用该订阅。一把 Key 每种工具至多一个账号。
export interface DevToolSubscriptionChoices {
  codex: number | null;
  grok: number | null;
  claude: number | null;
  cursor: number | null;
  antigravity: number | null;
}

export interface DevToolSubscriptionStatus {
  provider: AgentProvider;
  /** 钉了账号（账号被删时钉随之解开）。 */
  configured: boolean;
  /** 钉了、且那个账号此刻可用。 */
  available: boolean;
  default_model: string;
  /** 钉死的账号行 id 与名称；未钉时为 null / 空串。 */
  account_id: number | null;
  account_label: string;
}

// DevToolConfig 是「可用订阅」读数：端点只管开发工具策略里五种订阅各自钉死的
// 账号。同一份策略里的目录模型选择（开发工具可见）由 api-models 端点连同调用
// 范围一起整份替换。
export interface DevToolConfig {
  revision: number;
  subscriptions: DevToolSubscriptionChoices;
  subscription_status: DevToolSubscriptionStatus[];
}

export function getKeyDevTools(id: number): Promise<DevToolConfig> {
  return request("GET", `/admin/v1/keys/${id}/dev-tools`);
}

export function putKeyDevTools(
  id: number,
  subscriptions: DevToolSubscriptionChoices,
): Promise<DevToolConfig> {
  return request("PUT", `/admin/v1/keys/${id}/dev-tools`, { subscriptions });
}

// ---- 可用模型（单把 Key 的调用范围 + 开发工具可见集合） ----

// APIModelOption 是一个候选模型。候选恒为 API密钥接入 承载的模型——订阅接入
// 的模型没有可路由的上游来源，本来就调不通 API 入口，不进这份清单。
// servable 是此刻能不能调通（模型启用、且有启用来源挂在启用的上游上），只作
// 展示：选择是策略，不因为一时不可用就不许勾。
export interface APIModelOption {
  id: number;
  name: string;
  kind: ModelKind;
  platforms: string[];
  selected: boolean;
  // selectable=false 的行只因旧选择还挂在清单里（模型已改由订阅接入承载），
  // 不能新勾为可用。
  selectable: boolean;
  servable: boolean;
  reason?: string;
  // dev_tools 是该模型可投影到的开发工具子集；空数组 = 不是开发工具候选。
  dev_tools: Array<"codex" | "opencode" | "mcode" | "claude">;
  dev_tool_selected: boolean;
  // dev_tool_reason 是已勾选却失去兼容性时的机器原因（服务端枚举，界面翻译）。
  dev_tool_reason?: string;
}

// KeyAPIModels 是「可用模型」读数，一份响应回答两个叠加的问题：这把 Key 能调
// 哪些模型（restricted + model_ids，restricted=false 是缺省的不限制；true 时只
// 能调 model_ids 里的那些，空集合 = 一个都不能调），以及其中哪些出现在开发工具
// 里（dev_tool_model_ids，即 Codex / Claude Code / OpenCode 的目录模型投影）。
// 收窄时服务端强制 dev_tool_model_ids ⊆ model_ids。
export interface KeyAPIModels {
  revision: number;
  restricted: boolean;
  model_ids: number[];
  dev_tool_model_ids: number[];
  models: APIModelOption[];
}

export function getKeyAPIModels(id: number): Promise<KeyAPIModels> {
  return request("GET", `/admin/v1/keys/${id}/api-models`);
}

export function putKeyAPIModels(
  id: number,
  restricted: boolean,
  modelIDs: number[],
  devToolModelIDs: number[],
): Promise<KeyAPIModels> {
  return request("PUT", `/admin/v1/keys/${id}/api-models`, {
    restricted,
    model_ids: modelIDs,
    dev_tool_model_ids: devToolModelIDs,
  });
}

// ---- 模型接入 · API按量计费 / API订阅套餐（持上游 Key 的账号） ----

export function listUpstreams(): Promise<{ upstreams: Upstream[] }> {
  return request("GET", "/admin/v1/upstreams");
}

// UpstreamPlatform 是当前生效数据目录里的可录入平台。id 是平台身份，type 是
// 固件稳定适配器；新平台可以通过数据升级新增 id 并复用兼容适配器。
export interface UpstreamPlatform {
  id: string;
  type: UpstreamType;
  vendor: string;
  base_url?: string;
  custom_base_url: boolean;
  billing_mode: BillingMode | "none";
  suggested_name: string;
  entries: string;
  protocols: Protocol[];
  ability: string;
}

export function listUpstreamPlatforms(): Promise<{ platforms: UpstreamPlatform[] }> {
  return request("GET", "/admin/v1/upstream-platforms");
}

// createUpstream 建上游。类型联动（服务端同口径）：mock 必须给 base_url 且
// 不需要凭证；deepseek/ark/ark_plan/qwen_plan/opencode_go 必须给 api_key 且不得带 base_url；
// minimax 必须给 api_key，base_url 是站点选择、只能留空（国内缺省）或取
// MinimaxSiteCN / MinimaxSiteIntl 之一；openai_compat 必须同时给 api_key
// 与 base_url（通用适配，端点根自填）。
export function createUpstream(
  name: string,
  type: UpstreamType,
  apiKey: string,
  baseURL: string,
  catalogID: string = type,
  protocolURLs?: ProtocolURLs,
): Promise<{ upstream: Upstream }> {
  const body: Record<string, unknown> = { name, type, catalog_id: catalogID };
  if (protocolURLs !== undefined) body["protocol_urls"] = protocolURLs;
  if (apiKey !== "") body["api_key"] = apiKey;
  if (baseURL !== "") body["base_url"] = baseURL;
  return request("POST", "/admin/v1/upstreams", body);
}

// UpstreamPatch 只列可写字段（type 不可改，故不在其中）。服务端拒绝未知
// 字段，调用方按需逐个赋值，不要回传 GET 来的整个对象。
export interface UpstreamPatch {
  protocol_urls?: ProtocolURLs;
  name?: string;
  // base_url：mock 任意合法地址；minimax 双站点白名单内换；openai_compat
  // 改为不同值时必须同请求携带 api_key（服务端 400 base_url_requires_key，
  // 封存的旧 Key 不能被发往新地址）；其余类型的历史行只允许清空（""）。
  base_url?: string;
  // api_key 缺省 = 不修改（没有清空凭证的路径）。
  api_key?: string;
  disabled?: boolean;
  // egress_mode：proxy 要求设备已配置代理端点（服务端 400 proxy_unconfigured）。
  egress_mode?: EgressMode;
}

export function updateUpstream(id: number, patch: UpstreamPatch): Promise<{ upstream: Upstream }> {
  return request("PATCH", `/admin/v1/upstreams/${id}`, patch);
}

// deleteUpstream 删上游；仍被模型来源引用时服务端 409 upstream_in_use。
export function deleteUpstream(id: number): Promise<void> {
  return request("DELETE", `/admin/v1/upstreams/${id}`);
}

// UpstreamBalanceAmount 是一种币种的余额读数：金额保持平台返回的十进制
// 字符串原样（设备不换算——这是厂商侧账户的读数，不是设备内的账）。
// granted/topped_up 平台没有对应口径时为空串，界面按空隐藏。
export interface UpstreamBalanceAmount {
  currency: string;
  total: string;
  granted: string;
  topped_up: string;
}

// UpstreamBalance 对应服务端 balanceReport。ok=false 时 message 是失败摘要；
// status 0 表示未收到 HTTP 响应（连接失败/超时）。
export interface UpstreamBalance {
  upstream_id: number;
  name: string;
  type: UpstreamType;
  ok: boolean;
  status: number;
  latency_ms: number;
  message: string;
  available: boolean;
  balances: UpstreamBalanceAmount[];
}

// queryUpstreamBalance 向上游平台的余额 API 发一次只读查询（特化平台能力，
// balance_supported 为 true 的上游才有此入口；其余类型服务端回 400
// balance_not_supported）。金额只在本响应里出现，不入库、不进日志与审计。
export function queryUpstreamBalance(id: number): Promise<UpstreamBalance> {
  return request("POST", `/admin/v1/upstreams/${id}/balance`);
}

// ---- API密钥接入 → 添加模型（2026-08-14） ----

// PlatformModel 是「添加模型」清单里的一行（来自平台模型信息文件：固件内嵌
// 基线或同步来的更新版本）。added = 已挂在这个账号上（置灰勾选）；
// in_catalog = 目录里已有同名行但没挂本账号（加它 = 给既有模型多挂一条上游）；
// blocked 非空 = 加不了，原因见 addModelBlockedLabel。
export interface PlatformModel {
  name: string;
  kind: ModelKind;
  /** AIGC 的协议面；文本恒空。由账号所属平台定，不由操作者选。 */
  family?: Protocol;
  upstream_model_id?: string;
  note?: string;
  added?: boolean;
  in_catalog?: boolean;
  blocked?: string;
}

// UpstreamKind 是这个账号能承载的一种模型种类：自定义录入时的种类选项，
// family 是该种类下这家平台走的协议面（文本恒空）。
export interface UpstreamKind {
  kind: ModelKind;
  family?: Protocol;
}

// UpstreamModelsCatalog 是清单本身的出处读数。listed=false 表示这家平台的官方
// 型号表还没收录——不是错误，对话框只提供「自定义」。
export interface UpstreamModelsCatalog {
  origin: "builtin" | "synced";
  version: number;
  updated_at?: string;
  listed: boolean;
  vendor?: string;
  note?: string;
  source?: string;
  checked_at?: string;
}

// UpstreamModels 是 GET 与 POST 共用的响应（POST 回添加后的最新清单，弹框
// 原地重绘，不必再发一次 GET）。created / added 是本次 POST 的产出，GET 恒 0。
export interface UpstreamModels {
  upstream_id: number;
  upstream_name: string;
  upstream_type: UpstreamType;
  /** 本次添加会用的来源优先级（服务端按计费模式取 100/200）。 */
  priority: number;
  kinds: UpstreamKind[];
  catalog: UpstreamModelsCatalog;
  models: PlatformModel[];
  created: number;
  added: number;
}

// AddUpstreamModel 是一条待添加的模型。family 不必给——服务端按这条账号服务
// 的协议面定（给了就必须相等）；upstream_model_id 留空 = 与模型名相同。
export interface AddUpstreamModel {
  name: string;
  kind: ModelKind;
  family?: Protocol;
  upstream_model_id?: string;
}

export function listUpstreamModels(upstreamID: number): Promise<UpstreamModels> {
  return request("GET", `/admin/v1/upstreams/${upstreamID}/models`);
}

// addUpstreamModels 幂等添加：缺的模型行自动建、已有同名同种类的行只多挂一条
// 上游、已挂过的原样跳过。名字**不限于清单**（自定义是产品要求：厂商上新而
// 清单还没更新时照样录得进去），裁决者是服务端与手工建模同一条的校验。
export function addUpstreamModels(upstreamID: number, models: AddUpstreamModel[]): Promise<UpstreamModels> {
  return request("POST", `/admin/v1/upstreams/${upstreamID}/models`, { models });
}

// addModelBlockedLabel 把「这条为什么加不了」译成 zh-CN。未知取值原样回显：
// 服务端加了新原因而界面还没跟上时，宁可显示机读值也别说成别的意思。
export function addModelBlockedLabel(reason: string): string {
  switch (reason) {
    case "kind_mismatch":
      return t("同名模型是另一种种类");
    case "family_mismatch":
      return t("同名模型走另一个协议面");
    case "agent_managed":
      return t("同名模型由 Agent 订阅承载");
    default:
      return reason;
  }
}

// ---- Agents 订阅账号（iteration-11，仅 admin） ----

// AgentStatus 与服务端 store 的三值同域：active 可用 / disabled 管理员停用 /
// auth_expired 刷新被上游确定性拒绝（界面显「需重新登录」徽章）。
export type AgentStatus = "active" | "disabled" | "auth_expired";

// AgentAccount 是一份已连接的订阅账号（管理视图）。同一种订阅可以有多个账号，
// 每个账号一行、各持各的凭据；哪把 Key 用哪个账号在 API密钥页的「可用订阅」里
// 钉死。**没有凭据字段**：auth.json 与它的密文只在盒子里，任何响应都不带
//（服务端契约，§15.1）。
export interface AgentAccount {
  id: number;
  /** codex | grok | claude | cursor | antigravity（见 AgentProvider）。 */
  provider: AgentProvider;
  label: string;
  /** 上游侧账号标识（明文值，非密钥物料），用来认「连的是哪个账号」。 */
  account_id: string;
  /** 默认或可见模型；Cursor 透明代理与 Antigravity 恒为空。 */
  default_model: string;
  status: AgentStatus;
  /** null = 从未由本盒刷新过（刚连上就是这个状态）。 */
  last_refresh_at: string | null;
  created_at: string;
  updated_at: string;
  quota?: AgentQuota;
  credential_kind?: "oauth" | "setup_token" | "setup_token+oauth";
  setup_token_configured?: boolean;
  quota_oauth_configured?: boolean;
  quota_oauth_expired?: boolean;
}

export interface AgentQuota {
  windows: { id: string; label: string; period: string; used_bps: number | null; window_seconds?: number; resets_at: string | null }[];
  source: string;
  /**
   * 额度查询顺带返回的可选型号（仅 Antigravity），按基础名归并：efforts 是以独立型号 ID
   * （`<id>-<档位>`）提供的思考档位，空串表示不带后缀的 id 本身。label 是上游显示名，不翻译。
   */
  models?: { id: string; label: string; efforts?: string[] }[];
  status: string;
  error_code?: string;
  last_attempt_at: string | null;
  last_success_at: string | null;
  next_sync_at: string | null;
  stale: boolean;
}

export function syncAgentQuota(id: number): Promise<{ quota: AgentQuota }> {
  return request("POST", `/admin/v1/agent-accounts/${id}/quota/sync`, {});
}

export function listAgentAccounts(): Promise<{ accounts: AgentAccount[] }> {
  return request("GET", "/admin/v1/agent-accounts");
}

// AgentLoginStart 是发起登录的应答，形态随 provider 分两种（provider 字段说
// 明这是哪一种，前端据此渲染）：
//   - codex / antigravity（授权码+PKCE）：authorize_url + redirect_uri（那个打不开的回调地址）；
//   - grok（设备码流）：user_code + verification_uri(_complete)。
export interface AgentLoginStart {
  provider: OAuthAgentProvider;
  expires_in: number;
  // codex / antigravity 侧
  authorize_url?: string;
  redirect_uri?: string;
  // grok 侧
  user_code?: string;
  verification_uri?: string;
  verification_uri_complete?: string;
}

export function startAgentLogin(provider: OAuthAgentProvider): Promise<AgentLoginStart> {
  return request("POST", "/admin/v1/agent-accounts/login/start", { provider });
}

// 四条连接写入路都收可选的 accountId：0 = 新建一个账号行；非零 = 把凭据覆盖进
// 那一行（重新登录 / 重新连接），行必须存在且是同一种订阅。

// completeAgentLogin 完成一次登录。codex / antigravity 传管理员从地址栏整条复制
// 回来的回调地址；grok 不传码（盒子打一次令牌端点问「批准了没」），callbackURL 传空串。
// 换码/问询、密封落库都在这一次 POST 里同步走完（没有轮询，没有读态 GET）。
// grok 还没批准、或 antigravity 的 Google 账号项目还在初始化时服务端回 409
// agent_login_pending——调用方据此提示「稍后再点」，会话仍在。antigravity 没有
// 默认模型，defaultModel 传空串。
export function completeAgentLogin(
  provider: OAuthAgentProvider,
  callbackURL: string,
  label: string,
  defaultModel: string,
  accountId = 0,
): Promise<{ account: AgentAccount }> {
  return request("POST", "/admin/v1/agent-accounts/login/callback", {
    provider,
    callback_url: callbackURL,
    label,
    default_model: defaultModel,
    account_id: accountId,
  });
}

// importAgentAuth 是「粘贴 auth.json」兜底入口：在别处 codex/grok login 之后把
// ~/.codex/auth.json 或 ~/.grok/auth.json 整份贴进来，盒子密封留存、自己刷新。
export function importAgentAuth(
  provider: ImportAgentProvider,
  authJSON: string,
  label: string,
  defaultModel: string,
  accountId = 0,
): Promise<{ account: AgentAccount }> {
  return request("POST", "/admin/v1/agent-accounts/import", {
    provider,
    auth_json: authJSON,
    label,
    default_model: defaultModel,
    account_id: accountId,
  });
}

export interface ClaudeLoginStart {
  provider: "claude";
  authorize_url: string;
  expires_in: number;
}

export function startClaudeLogin(): Promise<ClaudeLoginStart> {
  return request("POST", "/admin/v1/agent-accounts/claude/login/start", {});
}

export function completeClaudeLogin(code: string, label: string, defaultModel: string, accountId = 0): Promise<{ account: AgentAccount }> {
  return request("POST", "/admin/v1/agent-accounts/claude/login/callback", {
    code,
    label,
    default_model: defaultModel,
    account_id: accountId,
  });
}

// Static setup-token remains available without automatic refresh.
// 该值只进这一次管理请求；响应没有凭据字段。
export function connectClaudeSetupToken(
  setupToken: string,
  label: string,
  defaultModel: string,
  accountId = 0,
): Promise<{ account: AgentAccount }> {
  return request("POST", "/admin/v1/agent-accounts/claude/setup-token", {
    setup_token: setupToken,
    label,
    default_model: defaultModel,
    account_id: accountId,
  });
}

// connectCursorAPIKey 封存管理员在 cursor.com/dashboard 签发的 Cursor API Key。
// 连接离线完成（设备只校验形态、不联网验证，同 setup-token 纪律）；该值只进
// 这一次管理请求，响应没有凭据字段。
export function connectCursorAPIKey(
  apiKey: string,
  label: string,
  accountId = 0,
): Promise<{ account: AgentAccount }> {
  return request("POST", "/admin/v1/agent-accounts/cursor/api-key", {
    api_key: apiKey,
    label,
    account_id: accountId,
  });
}

// AgentAccountPatch 三态同 KeyPatch：字段缺席 = 不改，null 或空串 = 清空，
// 有值 = 设置。disabled 走同一条 PATCH（服务端拒绝把 auth_expired 直接启用）。
export interface AgentAccountPatch {
  label?: string | null;
  default_model?: string | null;
  disabled?: boolean;
}

export function updateAgentAccount(id: number, patch: AgentAccountPatch): Promise<{ account: AgentAccount }> {
  return request("PATCH", `/admin/v1/agent-accounts/${id}`, patch);
}

export function deleteAgentAccount(id: number): Promise<void> {
  return request("DELETE", `/admin/v1/agent-accounts/${id}`);
}

// refreshAgentAccount 是「自检」：让盒子强制换一代令牌，回状态不回令牌。
// 成功时若该行原为 auth_expired 会被带回 active。
export function refreshAgentAccount(id: number): Promise<{ account: AgentAccount }> {
  return request("POST", `/admin/v1/agent-accounts/${id}/refresh`);
}

export interface CursorPricingView {
  models: { name: string; pricing: Pricing | null }[];
}
export function getCursorPricing(): Promise<CursorPricingView> {
  return request("GET", "/admin/v1/cursor-pricing");
}

// Agent 订阅模型没有管理端点：一份订阅带哪些模型由模型目录数据的 agents 段
// 定义，设备连上订阅即把它们建进模型目录（服务端收敛器），管理台只在
// 「模型接入 → 开发工具订阅」右列**读出来显示**，不提供任何增删改。

// ---- 模型目录与来源（iteration-5） ----

export function listModels(): Promise<{ models: Model[] }> {
  return request("GET", "/admin/v1/models");
}

// PricingSyncApplied 是一条被填上官方价的模型。created 是历史字段：2026-08-15
// 起同步本身不再建任何行（Agent 订阅模型改由目录 agents 段与在场订阅收敛出来，
// 见 AgentModelSyncResult），所以它恒缺席。
export interface PricingSyncApplied {
  model: string;
  kind: ModelKind;
  // platform 是这条价取自目录里的哪条平台（挂了来源的模型按来源平台，没来源的按名兜底）。
  platform?: string;
  vendor?: string;
  pricing: Pricing;
  note?: string;
}

// PricingSyncSkipReason 是服务端给的机读跳过原因（文案在 pricingSkipLabel）。
export type PricingSyncSkipReason =
  | "already_priced"
  | "not_in_file"
  | "kind_mismatch"
  | "no_price_in_file"
  | "invalid_pricing"
  | "agent_managed";

export interface PricingSyncSkipped {
  model: string;
  kind: ModelKind;
  reason: PricingSyncSkipReason | string;
  detail?: string;
}

// AgentModelSyncResult 是同步收尾那次 Agent 订阅模型收敛的账（2026-08-15）：
// 按新目录建了几行、补了几行（补名义价或恢复启用）、回收了几行（厂商下架的
// 型号）。三个数都是 0 = 订阅模型没变化。
export interface AgentModelSyncResult {
  created: number;
  updated: number;
  removed: number;
}

// CatalogSyncResult 是一次「立即更新」的结果：目录文件的状态（source）、按生效
// 目录补价的逐条结果（applied / skipped），外加一次 Agent 订阅模型收敛的账。
export interface CatalogSyncResult {
  source: ModelCatalogStatus;
  updated?: boolean; // 服务端本轮是否启用了更高版本。
  applied: PricingSyncApplied[];
  skipped: PricingSyncSkipped[];
  agent_models: AgentModelSyncResult;
}

// syncCatalog 重新获取模型数据仓库最新正式 tag 的快照，在设备上合成并验证目录。
// 手动与自动检查共用同一把单飞锁，并发调用答 409 catalog_sync_busy。
// 两条路径均按生效目录补填未定价的模型，并按 agents 段收敛订阅模型。
export function syncCatalog(): Promise<CatalogSyncResult> {
  return request("POST", "/admin/v1/system/data/update");
}

// pricingSkipLabel 把跳过原因译成 zh-CN。未知取值原样回显：服务端加了新原因
// 而界面还没跟上时，宁可显示一个机读值，也别把那一条说成别的意思。
export function pricingSkipLabel(reason: string): string {
  switch (reason) {
    case "already_priced":
      return t("已有目录价，未改动");
    case "not_in_file":
      return t("模型目录里没有这个模型");
    case "kind_mismatch":
      return t("模型目录里同名条目是另一种模型种类");
    case "no_price_in_file":
      return t("模型目录里这一条没有定价");
    case "invalid_pricing":
      return t("模型目录里这一条的价目不合本种类的形态");
    case "agent_managed":
      return t("订阅计价行，价随订阅清单");
    default:
      return reason;
  }
}

// createModel 建模型。kind 与 family 建后都不可改（服务端 PATCH 对改动回
// kind_immutable / family_immutable），换种类/换协议面只能删了重建。entries 仅
// 文本模型可带（服务端对 AIGC 带开关回 400 entries_text_only），缺省双开；
// family 仅 AIGC 模型可带（text 带值回 400 family_text_only）——video 界面上
// 必选（服务端可缺省 = 未声明、由首条上游懒钉，那是旧调用方的兼容口径），
// image 恒 ark_image（缺省服务端自动补）。
export function createModel(
  name: string,
  kind: ModelKind,
  entries?: { entry_openai: boolean; entry_responses?: boolean; entry_anthropic: boolean },
  family?: Protocol,
): Promise<{ model: Model }> {
  return request("POST", "/admin/v1/models", { name, kind, family, ...entries });
}

// ModelPatch 只列可写字段：改名即改客户端可见名。pricing 三态与限额同规：
// 不传 = 不改，null = 清除定价（回到未定价），对象 = 整表替换（服务端按 kind
// 校验字段集并拒绝未知字段，故必须整表给全，不能只带改动的那一档）。
// 协议面开关仅文本模型可带；全部关闭时服务端 400 entries_required。
export interface ModelPatch {
  name?: string;
  disabled?: boolean;
  pricing?: Pricing | null;
  entry_openai?: boolean;
  entry_responses?: boolean;
  entry_anthropic?: boolean;
}

export function updateModel(id: number, patch: ModelPatch): Promise<{ model: Model }> {
  return request("PATCH", `/admin/v1/models/${id}`, patch);
}

// deleteModel 删模型，其全部来源随外键级联删除。
export function deleteModel(id: number): Promise<void> {
  return request("DELETE", `/admin/v1/models/${id}`);
}

// createModelSource 给模型挂来源。upstreamModelID 留空 = 与模型名相同；
// 同一 (模型, 上游) 只能有一条来源（重复挂服务端 409 source_exists）。
export function createModelSource(
  modelID: number,
  upstreamID: number,
  upstreamModelID: string,
  priority: number,
): Promise<{ source: ModelSource }> {
  return request("POST", `/admin/v1/models/${modelID}/sources`, {
    upstream_id: upstreamID,
    upstream_model_id: upstreamModelID,
    priority,
  });
}

// SourcePatch 只列可写字段（上游归属不可改——换上游即删了重挂）。
export interface SourcePatch {
  upstream_model_id?: string;
  priority?: number;
  disabled?: boolean;
}

export function updateModelSource(id: number, patch: SourcePatch): Promise<{ source: ModelSource }> {
  return request("PATCH", `/admin/v1/sources/${id}`, patch);
}

export function deleteModelSource(id: number): Promise<void> {
  return request("DELETE", `/admin/v1/sources/${id}`);
}

// SourceTestResult 是一次入口协议探测的结果。status 0 表示未收到 HTTP 响应
// （连接失败/超时）；message 为失败摘要（上游错误 message 或传输错误归类），
// 成功时为空。
export interface SystemOneTestQuestion {
  type: "choice" | "noul" | "score";
  ok: boolean;
  message: string;
  choice?: "billing" | "technical";
  noul?: number;
  score?: number;
}

export interface SourceTestResult {
  questions?: SystemOneTestQuestion[];
  protocol: Protocol;
  ok: boolean;
  status: number;
  latency_ms: number;
  message: string;
}

// SourceTestReport 对应测试端点响应：服务端对该来源能服务的每个入口协议
// 各发一次最小探测请求（与 protocols 徽标同序）；results 为空表示该来源
// 当前不服务任何入口。upstream_model_id 已解析（留空的来源回填模型名）。
export interface SourceTestReport {
  source_id: number;
  model_id: number;
  model: string;
  upstream: string;
  upstream_model_id: string;
  results: SourceTestResult[];
}

// testModelSource 触发一条来源的连通性测试。这会真实调用上游（max_tokens=1
// 的最小请求），产生极小量计费；凭证密文解不开时服务端 409
// upstream_key_unreadable，指引到「模型接入」页重新录入 Key。
export function testModelSource(id: number): Promise<SourceTestReport> {
  return request("POST", `/admin/v1/sources/${id}/test`);
}

// ---- 设备状态（仅 admin） ----

// SystemStatus 对应服务端 sysinfo.Snapshot：除 sampled_at/window_ms 外的节
// 均为「平台读得到才有」（开发机 darwin 没有 /proc 时整节缺省），界面按节
// 省略渲染，不显示编造的零。
export interface CpuCore {
  cpu: number;
  percent: number;
}

// CpuCluster 是一个 cpufreq 簇：big.LITTLE 的大核/小核各一簇，服务端已按
// 大→小排序并起好用户可见名（大核/小核/CPU…）。
export interface CpuCluster {
  label: string;
  core_model?: string; // 如 Cortex-A76；识别不出则缺省
  percent: number;
  cur_freq_mhz?: number;
  max_freq_mhz?: number;
  cores: CpuCore[];
}

export interface CpuStatus {
  overall_percent: number;
  clusters: CpuCluster[];
}

export interface MemoryStatus {
  total_bytes: number;
  used_bytes: number;
  available_bytes: number;
  buff_cache_bytes: number;
  swap_total_bytes: number;
  swap_used_bytes: number;
}

export interface NetIface {
  name: string;
  up: boolean;
  rx_bytes_per_sec: number;
  tx_bytes_per_sec: number;
  rx_total_bytes: number;
  tx_total_bytes: number;
}

export interface TempZone {
  label: string;
  celsius: number;
  /** 机身表面那一路；label 按语言本地化，排除它只能认这个标记。 */
  surface?: boolean;
}

export interface DiskStatus {
  mount: string;
  total_bytes: number;
  used_bytes: number;
  avail_bytes: number;
}

export interface SystemStatus {
  sampled_at: string;
  window_ms: number;
  uptime_seconds?: number;
  load_avg?: number[]; // 1/5/15 分钟
  cpu?: CpuStatus;
  memory?: MemoryStatus;
  network?: NetIface[];
  temperatures?: TempZone[];
  disk?: DiskStatus;
}

// getSystemStatus 取一份设备状态快照。服务端按需采样并带 2s 结果缓存：
// 页面永不轮询，刷新由人按（资源纪律见 internal/sysinfo）。
// firmwareVersion 来自 buildinfo；hardwareModel 来自服务端的本机 boardinfo
// 型号档案。设备状态页的整机读数条使用这两项。
export function getSystemStatus(): Promise<{
  system: SystemStatus;
  firmwareVersion: string;
  hardwareModel: string;
}> {
  return request("GET", "/admin/v1/system");
}

// HistoryMetric 是一段窗口内某读数的均值与峰值（分钟层两者相等）。
export interface HistoryMetric {
  avg: number;
  max: number;
}

export interface LabeledHistoryMetric extends HistoryMetric {
  label: string;
  /** 温度区里机身表面那一路为 true（与 TempZone.surface 同源）。 */
  surface?: boolean;
}

export interface NetHistoryMetric {
  name: string;
  rx_avg: number;
  rx_max: number;
  tx_avg: number;
  tx_max: number;
}

// HistoryPoint 是历史序列一个点；各节读不到即缺省（与快照同口径）。
// t 为归档窗口起点。
export interface HistoryPoint {
  t: string;
  cpu?: HistoryMetric;
  clusters?: LabeledHistoryMetric[];
  memory_percent?: HistoryMetric;
  swap_percent?: HistoryMetric;
  net?: NetHistoryMetric[];
  temps?: LabeledHistoryMetric[];
  disk_percent?: HistoryMetric;
}

// HistoryRange："6h" 是内存分钟层；"7d" 是磁盘归档层——名字是习惯叫法，
// 实际跨度以 retention_days 为准。
export type HistoryRange = "6h" | "7d";

export interface SystemHistory {
  enabled: boolean; // false = history_days: 0，历史记录整体关闭
  range: HistoryRange;
  interval_seconds: number;
  retention_days: number;
  points: HistoryPoint[];
}

// getSystemHistory 取历史序列。服务端只在此刻读归档文件，平时只有每
// 10 分钟一行的追加——不因打开页面产生额外磁盘压力。
export function getSystemHistory(range: HistoryRange): Promise<{ history: SystemHistory }> {
  return request("GET", `/admin/v1/system/history?range=${range}`);
}

// ---- 网络与代理——网络配置（仅 admin） ----

// NetIPv4 一份 IPv4 配置：连接（配置文件）视角带 method；运行时视角无。
export interface NetIPv4 {
  method?: string; // manual | auto | 其他 NM 值原样
  addresses?: string[]; // CIDR，如 192.168.50.101/24
  gateway?: string;
  dns?: string[];
}

// NetConnection 修改将写入的 NM 连接（配置文件视角）：已连接网卡是活动连接，
// 未连接网卡是离线直写的候选 profile。
export interface NetConnection {
  id: string;
  uuid: string;
  ipv4: NetIPv4;
}

// NetInterface 一块物理网卡（服务端只下发 wifi/ethernet）。
export interface NetInterface {
  device: string;
  type: string; // wifi | ethernet
  mac?: string;
  state: string; // NM 状态词原样（connected/unavailable/…）
  connected: boolean;
  default_route?: boolean; // 运行时持有 0.0.0.0/0（多卡在线时的默认出口）
  entry?: boolean; // 本次请求经由的网卡（当前入口）；回环/反代进来时全员缺省
  connection?: NetConnection; // 无可修改连接（未连接且无候选 profile）时缺省
  runtime?: NetIPv4; // 已连接时的实际生效值
}

// NetPending 一次进行中的变更。phase=scheduled 是提交后尚未动网的约 2 秒；
// awaiting_confirm 表示新配置已在运行时生效，等确认或到期回滚。
export interface NetPending {
  device: string;
  connection_id: string;
  phase: "scheduled" | "awaiting_confirm";
  old: NetIPv4;
  new: NetIPv4;
  applies_at: string;
  confirm_deadline?: string; // 应用成功后才有
}

// NetLastResult 上一轮变更的终局（服务端内存态，重启即失）：回滚与失败
// 必须留痕，否则管理员只会看到"配置无事发生"。
export interface NetLastResult {
  at: string;
  event: "confirmed" | "rolled_back" | "apply_failed" | "revert_failed";
  ok: boolean;
  device: string;
  detail: string;
}

export interface NetworkStatus {
  supported: boolean;
  reason?: string; // supported=false 的说明（开发环境无 NetworkManager）
  interfaces?: NetInterface[];
  pending?: NetPending;
  last?: NetLastResult;
  confirm_window_seconds: number;
  apply_delay_seconds: number;
}

// getNetwork 读网络配置状态。服务端按需跑几条 nmcli（毫秒级），无轮询。
export function getNetwork(): Promise<{ network: NetworkStatus }> {
  return request("GET", "/admin/v1/system/network");
}

// NetworkChange 修改入参：method=auto（DHCP）时静态字段必须留空。
export interface NetworkChange {
  device: string;
  method: "manual" | "auto";
  address?: string;
  prefix?: number;
  gateway?: string;
  dns?: string[];
}

// NetPersisted 未连接网卡的离线直写结果：已写入连接配置文件，接入时生效。
export interface NetPersisted {
  device: string;
  connection_id: string;
  old: NetIPv4;
  new: NetIPv4;
}

// updateNetwork 提交修改，二选一返回。已连接网卡（pending）：约 2 秒后生效
// （先改运行时，不写配置文件），改当前入口的 IP 本页会失联，须到新地址登录
// 并在确认窗口内 confirmNetwork，否则自动回滚。未连接网卡（persisted）：直接
// 写入连接配置文件，接入时生效，无确认窗口。
export function updateNetwork(
  change: NetworkChange,
): Promise<{ pending?: NetPending; persisted?: NetPersisted }> {
  return request("PUT", "/admin/v1/system/network", change);
}

// confirmNetwork 确认保留：把已生效的新配置写入连接配置文件（持久化）。
export function confirmNetwork(): Promise<{ ok: boolean }> {
  return request("POST", "/admin/v1/system/network/confirm");
}

// ---- 用量读数（iteration-9） ----

// UsageRange 是读数区间关键词，窗口按**设备本地时区**裁（服务端 usage.Range*
// 同值）。服务端对不认识的关键词回 400 而不是静默换成缺省区间。
export type UsageRange = "today" | "month" | "7d" | "30d";

// UsageSummary 是一组行的合计。金额为主读数，token / 秒 / 张 / 个为辅——**不是每种
// 消费都按 token 计价**：H3 视频按秒（外加超出免费额度的参考图张数）、Seedream 与
// Grok Imagine 按出图张数、Grok Imagine 视频按受理个数、语音合成按厂商计费字符数，那些行的
// token 恒为 0，量在 video_seconds / image_count / video_count / tts_chars 里。
export interface UsageSummary {
  cost_micro: number;
  requests: number;
  errors: number;
  rejected_requests: number;
  estimated_requests: number;
  unavailable_requests: number;
  prompt_tokens: number;
  completion_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  total_tokens: number;
  video_seconds: number;
  image_count: number;
  video_count: number;
  tts_chars: number;
  duration_ms_sum: number;
}

// UsageDimRow 是某个维度取值的合计。id 只在用户/密钥两个维度有意义；key 是
// 展示名快照，**可能为空串**（准入被拒的行没有上游名、未挂来源的模型没有
// 上游）——空取值照样进表，否则各维度合计与总计对不上，界面按「—」渲染。
export interface UsageDimRow extends UsageSummary {
  id?: number;
  key: string;
  // label 只在按 API 密钥维度出现，取该 Key 当前的管理标签；空标签缺省。
  label?: string;
  // archived 只在按 API 密钥维度出现：这把 Key 已归档（凭据作废，行只为账留名）。
  archived?: boolean;
  // priced 只在**按模型**这一个维度出现，且只对目录里真的有这一行的名字给值：
  // false = 该模型尚未录目录价（挂「未定价」徽章），缺省 = 无从判断（客户端
  // 随口给的模型名、被并进哨兵的行、以及其余五个维度）。
  // 服务端读目录得来的真值——**别再从「有请求却 0 元」反推**，两个方向都会错。
  priced?: boolean;
}

// UsageKeyRef 是用量页「全部 / 单 Key」统计对象的选择项。display 只有脱敏
// 展示串；当前已不存在的历史 Key 没有 label。已归档的 Key 只在本区间有用量时
// 出现，带 archived 标记。
export interface UsageKeyRef {
  id: number;
  display: string;
  label?: string;
  archived?: boolean;
}

// UsageDayPoint 是按日序列的一个点（day 为设备本地日期 YYYY-MM-DD）。序列
// **只含有数据的那些天**，补零是展示层的事。
export interface UsageDayPoint extends UsageSummary {
  day: string;
}

// UsageEvent 是明细环里的一条。两类行混在一起，渲染前先分清：
//   - 普通请求行：status 是 HTTP 状态码，attempts ≥ 1；
//   - **视频任务清算行**（带 task_id）：status/attempts 恒为 0，它不是一次
//     调用而是一笔补记的账（提交那一刻的请求早已记过），按状态码渲染会把
//     它们全画成错误。
export interface UsageEvent {
  at: string;
  key_id: number;
  key_display: string;
  model_name: string;
  upstream_name: string;
  entry: string;
  kind: string;
  status: number;
  attempts: number;
  prompt_tokens: number;
  completion_tokens: number;
  total_tokens: number;
  video_seconds: number;
  image_count: number;
  video_count: number;
  tts_chars: number;
  cost_micro: number;
  duration_ms: number;
  estimated?: boolean;
  usage_unavailable?: boolean;
  cache_read_tokens: number;
  cache_write_tokens: number;
  rejected?: boolean;
  reject_reason?: string;
  task_id?: string;
}

// UsageReport 是用量端点的响应形（服务端 Report 内嵌平铺 + range 回显）。
export interface UsageReport {
  range: UsageRange;
  key_id?: number;
  from: string;
  to: string;
  total: UsageSummary;
  by_key: UsageDimRow[];
  by_model: UsageDimRow[];
  by_upstream: UsageDimRow[];
  by_entry: UsageDimRow[];
  by_kind: UsageDimRow[];
  keys: UsageKeyRef[];
  days: UsageDayPoint[];
  recent: UsageEvent[];
}

// getUsage 取用量报表：不传 keyID 是设备总览，传入后总计、五个维度、按日
// 序列与明细环都只保留该 Key；keys 选择项始终完整。计量未装配时服务端
// 503 usage_unavailable。
export function getUsage(range: UsageRange, keyID?: number): Promise<UsageReport> {
  const key = keyID === undefined ? "" : `&key_id=${keyID}`;
  return request("GET", `/admin/v1/usage?range=${range}${key}`);
}

// entryLabel 是消费入口的展示名，与模型列表的入口徽标同一套词（chat / messages /
// Claude Code / video / images / tts）。空串 = 服务端没记到入口（如准入在选路前就拒了），按「—」渲染。
export function entryLabel(entry: string): string {
  switch (entry) {
    case "systemone":
      return "System One";
    case "chat":
      return protocolLabel("openai_chat");
    case "responses":
      return protocolLabel("openai_responses");
    case "responses_agents":
    case "claude_code":
    case "cursor_agent":
    case "antigravity":
    case "imagine_image":
    case "imagine_video":
    case "subscription":
      return t("订阅流量");
    case "messages":
      return protocolLabel("anthropic_messages");
    case "video":
      return t("视频");
    case "image":
      return t("图像");
    case "tts":
      return t("语音合成");
    default:
      return entry === "" ? "—" : entry;
  }
}

// usageKindLabel 是账本里 kind 维度的展示名（值域同 ModelKind，但账本行是
// 历史快照，容得下没见过的值——原样透出而不是编一个）。
export function usageKindLabel(kind: string): string {
  switch (kind) {
    case "systemone":
    case "text":
    case "video":
    case "image":
    case "audio":
      return kindLabel(kind);
    default:
      return kind === "" ? "—" : kind;
  }
}

// BillingMode 是上游类型自带的计费模式：subscription（订阅，已付费套餐）
// 与 usage（用量，按 token 计费）。它影响调度优先级——订阅通道先用满、
// 用量兜底（默认优先级 100/200，同值时服务端按订阅先行裁决）。
export type BillingMode = "subscription" | "usage";

export function billingModeLabel(mode: BillingMode): string {
  return mode === "subscription" ? t("订阅") : t("用量");
}

// 文本模型只有这三个协议面；名称、顺序、路径与开关字段共用同一份定义。
export const TextProtocolSurfaces = [
  { protocol: "openai_chat", field: "entry_openai", path: "/v1/chat/completions" },
  { protocol: "openai_responses", field: "entry_responses", path: "/v1/responses" },
  { protocol: "anthropic_messages", field: "entry_anthropic", path: "/v1/messages" },
] as const;

// protocolLabel 是协议面的唯一展示名称定义。文本三面按协议本名；厂商协议面是
// 「厂商 模态」（火山方舟 视频、火山方舟 图像、火山方舟 语音合成、MiniMax 视频），全部都叫协议面，
// 不再有「兼容」「接口族」这类第二套说法。
export function protocolLabel(p: Protocol): string {
  switch (p) {
    case "systemone":
      return "System One";
    case "openai_chat":
      return t("OpenAI Chat");
    case "openai_responses":
      return t("OpenAI Responses");
    case "anthropic_messages":
      return t("Anthropic Messages");
    case "minimax_video":
      return t("MiniMax 视频");
    case "ark_video":
      return t("火山方舟 视频");
    case "ark_image":
      return t("火山方舟 图像");
    case "ark_tts":
      return t("火山方舟 语音合成");
  }
}

// protocolFaceLabel 是厂商段的展示名（厂商名本身）。
export function protocolFaceLabel(face: ProtocolFace): string {
  switch (face) {
    case "typesafe":
      return "TypeSafe";
    case "ark":
      return t("火山方舟");
    case "minimax":
      return "MiniMax";
  }
}

// kindLabel 是模型种类的展示名（模型列表徽章与使用API页共用）。
export function kindLabel(kind: ModelKind): string {
  switch (kind) {
    case "systemone":
      return t("语义判断");
    case "text":
      return t("文本");
    case "video":
      return t("视频");
    case "image":
      return t("图像");
    case "audio":
      return t("语音");
  }
}

// ---- 媒体生成 ----
//
// 同一张页面两种身份：管理员会话走 /admin/v1/media/*（看得到全部页面任务，含各把
// Key 发起的，任务行带 key_display）；Key 持有人在「接入方法」页凭 Key 走数据面
// /gate-helper/v1/media/*（只看自己的任务，可用模型按这把 Key 的授权裁决）。
// 页面组件只认 MediaClient，两份实现在下面。模型知识（操作、输入角色、参数）全部来自
// 设备的能力表 GET …/media/models，界面不写死任何模型名、枚举或取值范围。

/** 媒体输入的四种角色；能力表里某个操作没列出的角色，该操作不接受。 */
export type MediaInputRole = "first_frame" | "last_frame" | "reference_images" | "source_video";

/** 一个操作接受的一种输入：个数上限、单值字节上限与格式（png / jpeg / webp / gif / mp4）。 */
export interface MediaInputSpec {
  role: MediaInputRole; label: string; max: number; max_bytes?: number; formats?: string[]; required?: boolean;
}

/** 一个生成参数：enum 看 values，integer 看 min / max（unit 是给人看的单位），strings 看
 *  max_items（元素 [a-z0-9_-]{1,64}），string 看 max_length。缺省 = 不带，由平台取缺省值。 */
export interface MediaParamSpec {
  name: string; type: "enum" | "integer" | "boolean" | "strings" | "string"; label: string; description?: string;
  values?: string[]; min?: number; max?: number; unit?: string; max_items?: number; max_length?: number; required?: boolean;
}

export interface MediaOperation {
  /** generate | edit | extend */
  name: string; label: string;
  inputs?: MediaInputSpec[];
  /** 带了其中任一角色的输入时提示词可省；空 = 提示词必填。 */
  prompt_optional_with?: MediaInputRole[];
  params?: MediaParamSpec[];
}

/** 能力表的一项。label / note / reason 已由设备本地化，界面直接显示。 */
export interface MediaModel {
  id: string;
  /** grok | codex | ark_image | ark_video | ark_tts | minimax_video */
  backend: string;
  kind: "image" | "video" | "audio";
  billing: "subscription" | "metered";
  note?: string;
  available: boolean; reason_code?: string; reason?: string;
  operations: MediaOperation[];
}

export interface MediaModels {
  /** 每把 Key 同时未到终态的任务上限，也是一次提交的候选数上限。 */
  running_per_key: number;
  models: MediaModel[];
}

export interface MediaJob {
  id: string;
  /** page | studio | cli；页面列表只有 page。 */
  origin?: string;
  /** 一次提交出多个候选时同批任务共用的 ULID；单个提交为空串。 */
  batch_id?: string;
  backend: string; provider?: string; kind: "image" | "video" | "audio"; model: string;
  /** generate | edit | extend */
  operation?: string;
  prompt?: string; vendor_id?: string; status: string; media_url?: string;
  media_type?: string; error?: string;
  /** 提交时间 / 行最后写回时间 / 首次到终态的完成时间（未完成时缺省）。 */
  created_at: string; updated_at: string; finished_at?: string;
  /** 结果已保存在设备上时的文件名（<ID>.<扩展名>）；没有它的旧任务只剩平台链接 media_url
   *  （data URI 结果在 JSON 里只带头不带正文，正文一律经 …/media 取）。 */
  media_file?: string;
  /** 结果缩略图（短边 480 的 JPEG）文件名；空 = 设备还没有缩略图（视频等页面回传封面帧）。 */
  thumb_file?: string;
  /** 发起这条任务的 API 密钥（管理员视角据此标出发起密钥）。 */
  key_id?: number; key_display?: string;
  /** 提交时的生成参数快照：键名即该模型的参数名；可缺。 */
  params?: Record<string, unknown>;
  /** 输入形态快照：各角色带了几个，不含媒体本身；可缺。 */
  inputs?: Partial<Record<MediaInputRole, number>>;
}

/** 任务有可看的结果：已成功，且设备上有文件或（旧任务）还留着平台链接。 */
export function mediaJobHasResult(job: MediaJob): boolean {
  return job.status === "succeeded" && Boolean(job.media_file || job.media_url);
}

/** 提交里的媒体输入：值是浏览器读出的 data URI 或 https 地址，设备只在内存里经过、不落库。 */
export interface MediaSubmissionInputs {
  first_frame?: string; last_frame?: string; reference_images?: string[]; source_video?: string;
}

/** 提交一次生成：model 决定后端，输入按角色、参数按模型（params 自由对象，设备按能力表校验）。 */
export interface MediaSubmission {
  /** 管理面必填：这次生成挂靠的 API密钥行 id——可用模型按它的授权裁决，用量记在它头上。
   *  Key 持有人的端点凭 Key 自证，忽略这个字段。 */
  key_id?: number;
  model: string; operation: string; prompt: string;
  inputs?: MediaSubmissionInputs;
  params?: Record<string, unknown>;
  /** 候选数 1–running_per_key：同批任务全部受理或全部拒绝。 */
  count?: number;
}

export interface MediaClient {
  /** 能力表 + 可用性。管理面按 keyID 裁决（null = 只回能力表，每项 available=false）；
   *  Key 持有人那份按自证的 Key，忽略入参。 */
  models(keyID: number | null): Promise<MediaModels>;
  list(): Promise<{ jobs: MediaJob[] }>;
  /** 受理即回 202：count=1 时 batch_id 为空串、jobs 一项。 */
  create(input: MediaSubmission): Promise<{ batch_id: string; jobs: MediaJob[] }>;
  refresh(id: string): Promise<MediaJob>;
  /** 陪等设备后台的生成：任务离开 running / queued 或服务端陪等上限到了就回一帧；
   *  回来的仍未到终态时由页面再发起下一轮（人发起陪等，零轮询例外）。 */
  wait(id: string): Promise<MediaJob>;
  /** 删一条任务记录，连带删除设备上已保存的结果。 */
  remove(id: string): Promise<{ deleted: number }>;
  clear(): Promise<{ deleted: number }>;
  /** 下载媒体：管理员用会话 Cookie 直接开链接，Key 持有人先取回 Blob 再交给浏览器保存。 */
  download(job: MediaJob): Promise<void>;
  /** 给放大查看用的原图 / 原视频地址：管理员是设备的内联端点（带会话 Cookie），
   *  Key 持有人凭 Key 取回 Blob 后给对象 URL（调用方负责 revoke）。只在放大查看时
   *  才取——列表与任务信息只看缩略图。 */
  mediaSource(job: MediaJob): Promise<string>;
  /** 给列表与任务信息用的缩略图地址（短边 480 的 JPEG），取法同 mediaSource。 */
  thumbSource(job: MediaJob): Promise<string>;
  /** 回传浏览器抓到的封面帧（视频第一帧，或设备解不开的图像格式）；设备重新缩放
   *  保存后回更新后的任务行，已有缩略图时原样回当前行。 */
  uploadThumb(id: string, image: Blob): Promise<MediaJob>;
}

// blobToBase64 把封面帧编成 base64（不含 data: 头），给 {"image": …} 的 JSON 体。
async function blobToBase64(blob: Blob): Promise<string> {
  const bytes = new Uint8Array(await blob.arrayBuffer());
  let binary = "";
  const chunk = 0x8000;
  for (let i = 0; i < bytes.length; i += chunk) binary += String.fromCharCode(...bytes.subarray(i, i + chunk));
  return btoa(binary);
}

function mediaJobPath(base: string, id: string, suffix = ""): string {
  return `${base}/jobs/${encodeURIComponent(id)}${suffix}`;
}

// saveBlob 把取回的媒体交给浏览器保存；对象 URL 用完即撤。
function saveBlob(blob: Blob, filename: string): void {
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = filename;
  a.style.display = "none";
  document.body.appendChild(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

const adminMediaBase = "/admin/v1/media";

export const adminMedia: MediaClient = {
  models: (keyID) => request("GET", keyID === null ? `${adminMediaBase}/models` : `${adminMediaBase}/models?key_id=${keyID}`),
  list: () => request("GET", `${adminMediaBase}/jobs`),
  create: (input) => request("POST", `${adminMediaBase}/jobs`, input),
  refresh: (id) => request("POST", mediaJobPath(adminMediaBase, id, "/refresh"), {}),
  wait: (id) => request("POST", mediaJobPath(adminMediaBase, id, "/wait"), {}),
  remove: (id) => request("DELETE", mediaJobPath(adminMediaBase, id)),
  clear: () => request("DELETE", `${adminMediaBase}/jobs`),
  download: (job) => {
    window.location.assign(mediaJobPath(adminMediaBase, job.id, "/download"));
    return Promise.resolve();
  },
  mediaSource: (job) => Promise.resolve(mediaJobPath(adminMediaBase, job.id, "/media")),
  thumbSource: (job) => Promise.resolve(mediaJobPath(adminMediaBase, job.id, "/thumb")),
  uploadThumb: async (id, image) => request("POST", mediaJobPath(adminMediaBase, id, "/thumb"), { image: await blobToBase64(image) }),
};

const keyMediaBase = "/gate-helper/v1/media";

// keyMedia 是 Key 持有人那份：每次请求带这把 Key，Key 只活在调用方内存里。
// 页面不带 X-LLMGate-Client 头，设备据此把任务来源记成 page。
export function keyMedia(key: string): MediaClient {
  return {
    models: () => keyRequest(`${keyMediaBase}/models`, key),
    list: () => keyRequest(`${keyMediaBase}/jobs`, key),
    create: (input) => keyRequest(`${keyMediaBase}/jobs`, key, "POST", input),
    refresh: (id) => keyRequest(mediaJobPath(keyMediaBase, id, "/refresh"), key, "POST"),
    wait: (id) => keyRequest(mediaJobPath(keyMediaBase, id, "/wait"), key, "POST"),
    remove: (id) => keyRequest(mediaJobPath(keyMediaBase, id), key, "DELETE"),
    clear: () => keyRequest(`${keyMediaBase}/jobs`, key, "DELETE"),
    download: async (job) => {
      const { blob, filename } = await keyRequestBlob(mediaJobPath(keyMediaBase, job.id, "/download"), key);
      saveBlob(blob, filename || job.id);
    },
    mediaSource: async (job) => {
      const { blob } = await keyRequestBlob(mediaJobPath(keyMediaBase, job.id, "/media"), key);
      return URL.createObjectURL(blob);
    },
    thumbSource: async (job) => {
      const { blob } = await keyRequestBlob(mediaJobPath(keyMediaBase, job.id, "/thumb"), key);
      return URL.createObjectURL(blob);
    },
    uploadThumb: async (id, image) => keyRequest(mediaJobPath(keyMediaBase, id, "/thumb"), key, "POST", { image: await blobToBase64(image) }),
  };
}

// ---- 智能体 · 主机管理（/admin/v1/agent-hosts）----
//
// 设备自己的访问证书是一把 ed25519 SSH 密钥对：私钥留在设备上（封存，任何响应
// 都不回显），公钥可下载成 .pub 手工装到主机上，也可以由设备用一次用户名口令
// 自动装上去。口令只在提交那一次请求里，不保存、不回显。

export interface AgentCertificate {
  /** authorized_keys 单行，可直接粘到主机上。 */
  public_key: string;
  /** SHA256:… 指纹，与主机上 ssh-keygen -lf 的输出同一形状。 */
  fingerprint: string;
  key_type: string;
  created_at: string;
  /** 下载公钥文件时用的文件名。 */
  file_name: string;
}

/**
 * 一台主机上守护进程 devd（llmgate-devd）的读数；主机行没装时整个字段缺席。守护进程
 * 没有自己的端口或证书：设备凭访问证书登录主机、经 SSH 转发通道连到它的本机 socket。
 */
export interface AgentHostDevd {
  /** ready = 经 SSH 连得上守护进程；error = 最近一次安装 / 检查失败，原因见 last_error。 */
  status: "ready" | "error";
  version?: string;
  home?: string;
  tmux: boolean;
  last_error?: string;
  last_checked_at?: string;
}

/**
 * 主机类型，纳管时选定、之后不改：managed = 仅受控，只能用 Agent远控；
 * worker = 工作节点，直连承载一个工作空间（守护进程 devd，工具在那个工作空间的工具配置里）；
 * model_service = 算力节点，装守护进程 modeld（管算力服务器、任务队列、模型缓存、引擎会话），
 * 引擎工具在算力节点页；vm_node = Firecracker 节点，装守护进程 vmd（以 root 运行，必须免密 sudo），
 * 为每个工作空间新起一台 microVM，自己没有工作空间、gate 与开发工具。
 */
export type AgentHostKind = "managed" | "worker" | "model_service" | "vm_node";

/** 这种类型的主机上守护进程的短名（devd / modeld / vmd）；仅受控没有守护进程。 */
export function daemonName(kind: AgentHostKind): "devd" | "modeld" | "vmd" | "" {
  return kind === "worker" ? "devd" : kind === "model_service" ? "modeld" : kind === "vm_node" ? "vmd" : "";
}

export interface AgentHost {
  id: number;
  name: string;
  kind: AgentHostKind;
  /**
   * 非空 = 这台主机是那个 Firecracker 节点上为工作空间新起的 VM（连接经节点中转）：它随工作空间建立与删除，
   * 不单独解除纳管或重新纳管（设备答 409 vm_host_managed）。
   */
  via_host_id?: number;
  via_host_name?: string;
  address: string;
  port: number;
  username: string;
  /** ready = 凭证书免密登录可用；error = 最近一次操作失败，原因见 last_error。 */
  status: "ready" | "error";
  /** false = 主机上装的不是当前证书（多半错过了一次更新），补救动作是「补发证书」。 */
  cert_current: boolean;
  key_fingerprint?: string;
  /** 首次纳管时钉死的主机公钥指纹；之后连接逐字比对，变了就拒绝。 */
  host_key_fingerprint?: string;
  sudo_nopasswd: boolean;
  system?: string;
  last_error?: string;
  last_checked_at?: string;
  created_at: string;
  /** 这台主机上的守护进程（工作节点 devd / 算力节点 modeld / Firecracker 节点 vmd）；缺席 = 没装。 */
  devd?: AgentHostDevd;
}

export interface AgentHostsSnapshot {
  /** 缺席 = 还没生成访问证书。 */
  certificate?: AgentCertificate;
  hosts: AgentHost[];
  /** 固件内嵌的 devd 版本；缺席 = 本固件没有制品，不能安装。 */
  daemon_version?: string;
  /** 固件内嵌的 modeld 版本；缺席 = 没有制品。 */
  model_daemon_version?: string;
  /** 固件内嵌的 vmd 版本；缺席 = 没有制品，不能安装。 */
  vm_daemon_version?: string;
}

/** 这台主机该装的那种守护进程的固件内嵌版本。 */
export function embeddedDaemonVersion(snap: AgentHostsSnapshot, kind: AgentHostKind): string | undefined {
  return kind === "model_service" ? snap.model_daemon_version : kind === "vm_node" ? snap.vm_daemon_version : snap.daemon_version;
}

/** 一台主机在「轮换证书」时的下发结果。 */
export interface AgentHostPushResult {
  id: number;
  name: string;
  address: string;
  ok: boolean;
  error?: string;
}

export interface AgentCertificateRotation {
  certificate: AgentCertificate;
  results: AgentHostPushResult[];
  hosts: AgentHost[];
}

/** 纳管入参。password 只用于装公钥那一次，设备不保存；kind 只在添加时生效。 */
export interface AgentHostEnrollInput {
  name?: string;
  kind?: AgentHostKind;
  address?: string;
  port?: number;
  username?: string;
  password: string;
  configure_sudo: boolean;
  accept_new_host_key?: boolean;
}

export function getAgentHosts(): Promise<AgentHostsSnapshot> {
  return request("GET", "/admin/v1/agent-hosts");
}

export function generateAgentCertificate(): Promise<{ certificate: AgentCertificate }> {
  return request("POST", "/admin/v1/agent-hosts/certificate", {});
}

export function rotateAgentCertificate(): Promise<AgentCertificateRotation> {
  return request("POST", "/admin/v1/agent-hosts/certificate/rotate", {});
}

export function addAgentHost(input: AgentHostEnrollInput): Promise<{ host: AgentHost }> {
  return request("POST", "/admin/v1/agent-hosts", input);
}

export function enrollAgentHost(id: number, input: AgentHostEnrollInput): Promise<{ host: AgentHost }> {
  return request("POST", `/admin/v1/agent-hosts/${id}/enroll`, input);
}

export function pushAgentHost(id: number): Promise<{ host: AgentHost }> {
  return request("POST", `/admin/v1/agent-hosts/${id}/push`, {});
}

export function checkAgentHost(id: number): Promise<{ host: AgentHost }> {
  return request("POST", `/admin/v1/agent-hosts/${id}/check`, {});
}

export function renameAgentHost(id: number, name: string): Promise<{ host: AgentHost }> {
  return request("PATCH", `/admin/v1/agent-hosts/${id}`, { name });
}

export function removeAgentHost(id: number, removeKey: boolean, password = ""): Promise<{ key_removed: boolean; devd_removed: boolean }> {
  return request("DELETE", `/admin/v1/agent-hosts/${id}`, { remove_key: removeKey, password });
}

// ---- 主机上的守护进程 devd（/admin/v1/agent-hosts/{id}/devd）----
//
// 安装经这台主机已有的免密 SSH 连接进行：root 或已免密 sudo 的主机不要口令；没有免密
// sudo 时填一次该用户的口令（只用这一次，不保存、不回显）。之后的检查与透传都经同一
// 把访问证书的 SSH 连接到达守护进程，没有第二套证书。

export interface DevdInstallInput {
  /** 只在该用户没有免密 sudo 时需要。 */
  password?: string;
}

export function installDevd(id: number, input: DevdInstallInput): Promise<{ host: AgentHost }> {
  return request("POST", `/admin/v1/agent-hosts/${id}/devd/install`, input);
}

export function checkDevd(id: number): Promise<{ host: AgentHost }> {
  return request("POST", `/admin/v1/agent-hosts/${id}/devd/check`, {});
}

export function uninstallDevd(id: number, password = ""): Promise<{ host: AgentHost }> {
  return request("DELETE", `/admin/v1/agent-hosts/${id}/devd`, { password });
}

// ---- 算力节点（/admin/v1/agent-hosts/{id}/model）----
//
// 全部是对主机上守护进程 modeld 的透传（经 SSH 转发通道到它的本机 socket）：读数也要开一条 SSH
// 连接，所以只在进页 / 刷新 / 动作后取；引擎会话的事件用 wait=1 陪等（守护进程最多等 25 秒）。
// 起引擎会话时密钥由设备解封后经 SSH 交给守护进程，明文不回响应。

export interface ModelApiStatus {
  listen: string;
  running: boolean;
  addr?: string;
  error?: string;
  tokens: number;
}

export interface ModelDaemonInfo {
  version: string;
  daemon: string;
  hostname: string;
  system: string;
  arch: string;
  user: string;
  home: string;
  state_dir: string;
  started_at: string;
  api: ModelApiStatus;
}

export interface ModelBackend {
  id: string;
  name: string;
  base_url: string;
  models: string[];
  slots: number;
  enabled: boolean;
  note?: string;
  status: "unknown" | "ready" | "error";
  last_error?: string;
  checked_at?: string;
  latency_ms?: number;
  active: number;
  completed: number;
  failed: number;
  reported_models?: string[];
  reported_slots?: number;
}

export interface ModelBackendInput {
  name: string;
  base_url: string;
  models: string[];
  slots: number;
  enabled?: boolean;
  note?: string;
}

export type ModelTaskStatus = "queued" | "running" | "succeeded" | "failed" | "cancelled";

export interface ModelTask {
  id: string;
  model: string;
  input?: unknown;
  priority: number;
  status: ModelTaskStatus;
  source: "admin" | "api";
  position?: number;
  backend_id?: string;
  backend_name?: string;
  backend_task_id?: string;
  attempts: number;
  output?: unknown;
  error?: string;
  created_at: string;
  started_at?: string;
  finished_at?: string;
}

export interface ModelQueueStats {
  queued: number;
  running: number;
  succeeded: number;
  failed: number;
  cancelled: number;
  capacity: number;
  busy: number;
}

export interface ModelCacheFile {
  name: string;
  size: number;
  modified_at: string;
  sha256?: string;
}

export interface ModelCacheStats {
  dir: string;
  files: number;
  bytes: number;
  free_bytes: number;
  pulling: number;
}

export interface ModelPull {
  id: string;
  name: string;
  url: string;
  sha256?: string;
  status: "running" | "succeeded" | "failed" | "cancelled";
  received: number;
  total: number;
  error?: string;
  started_at: string;
  finished_at?: string;
}

export interface ModelToken {
  id: string;
  name: string;
  prefix: string;
  created_at: string;
  last_used_at?: string;
}

export type ModelEngine = "codex" | "claude";

export interface ModelEngineInfo {
  id: ModelEngine;
  label: string;
  binary?: string;
  ready: boolean;
}

export interface ModelSession {
  id: string;
  engine: ModelEngine;
  model?: string;
  effort?: string;
  workdir: string;
  binary: string;
  status: "starting" | "idle" | "running" | "closed";
  title?: string;
  partial?: string;
  last_error?: string;
  input_tokens: number;
  output_tokens: number;
  seq: number;
  created_at: string;
  last_active_at: string;
}

export interface ModelEvent {
  seq: number;
  at: string;
  type: "system" | "user" | "message" | "reasoning" | "activity" | "command" | "file" | "usage" | "error" | "done";
  text?: string;
  exit_code?: number;
  output?: string;
  input_tokens?: number;
  output_tokens?: number;
  outcome?: string;
}

export interface ModelSummary {
  info: ModelDaemonInfo;
  backends: ModelBackend[];
  queue: ModelQueueStats;
  cache: ModelCacheStats;
  engines: { engines: ModelEngineInfo[]; sessions: number };
  tokens: number;
}

const modelBase = (hostId: number) => `/admin/v1/agent-hosts/${hostId}/model`;

export function getModelSummary(hostId: number): Promise<ModelSummary> {
  return request("GET", modelBase(hostId));
}

export function listModelBackends(hostId: number): Promise<{ backends: ModelBackend[] }> {
  return request("GET", `${modelBase(hostId)}/backends`);
}

export function createModelBackend(hostId: number, input: ModelBackendInput): Promise<{ backend: ModelBackend }> {
  return request("POST", `${modelBase(hostId)}/backends`, input);
}

export function updateModelBackend(hostId: number, id: string, input: ModelBackendInput): Promise<{ backend: ModelBackend }> {
  return request("PUT", `${modelBase(hostId)}/backends/${id}`, input);
}

export function deleteModelBackend(hostId: number, id: string): Promise<{ ok: boolean }> {
  return request("DELETE", `${modelBase(hostId)}/backends/${id}`);
}

export function checkModelBackend(hostId: number, id: string): Promise<{ backend: ModelBackend }> {
  return request("POST", `${modelBase(hostId)}/backends/${id}/check`, {});
}

export function listModelTasks(hostId: number, status = ""): Promise<{ tasks: ModelTask[]; stats: ModelQueueStats }> {
  const qs = status === "" ? "" : `?status=${encodeURIComponent(status)}`;
  return request("GET", `${modelBase(hostId)}/tasks${qs}`);
}

export interface ModelTaskInput {
  model: string;
  input: unknown;
  priority?: number;
  timeout_sec?: number;
}

export function createModelTask(hostId: number, input: ModelTaskInput): Promise<{ task: ModelTask }> {
  return request("POST", `${modelBase(hostId)}/tasks`, input);
}

export function getModelTask(hostId: number, id: string): Promise<{ task: ModelTask }> {
  return request("GET", `${modelBase(hostId)}/tasks/${id}`);
}

export function cancelModelTask(hostId: number, id: string): Promise<{ task: ModelTask }> {
  return request("DELETE", `${modelBase(hostId)}/tasks/${id}`);
}

export function retryModelTask(hostId: number, id: string): Promise<{ task: ModelTask }> {
  return request("POST", `${modelBase(hostId)}/tasks/${id}/retry`, {});
}

export function clearModelTasks(hostId: number): Promise<{ removed: number }> {
  return request("DELETE", `${modelBase(hostId)}/tasks`);
}

export function getModelCache(hostId: number): Promise<{ files: ModelCacheFile[]; stats: ModelCacheStats; pulls: ModelPull[] }> {
  return request("GET", `${modelBase(hostId)}/cache`);
}

export function pullModelCache(hostId: number, input: { url: string; name?: string; sha256?: string }): Promise<{ pull: ModelPull }> {
  return request("POST", `${modelBase(hostId)}/cache/pull`, input);
}

export function cancelModelPull(hostId: number, id: string): Promise<{ ok: boolean }> {
  return request("DELETE", `${modelBase(hostId)}/cache/pulls/${id}`);
}

export function deleteModelCacheFile(hostId: number, name: string): Promise<{ ok: boolean }> {
  return request("DELETE", `${modelBase(hostId)}/cache/${encodeURIComponent(name)}`);
}

export function getModelApi(hostId: number): Promise<{ api: ModelApiStatus; tokens: ModelToken[] }> {
  return request("GET", `${modelBase(hostId)}/api`);
}

export function setModelApiListen(hostId: number, listen: string): Promise<{ api: ModelApiStatus; tokens: ModelToken[] }> {
  return request("PUT", `${modelBase(hostId)}/api`, { listen });
}

/** 明文只在这一份响应里出现一次。 */
export function createModelToken(hostId: number, name: string): Promise<{ token: ModelToken; plaintext: string }> {
  return request("POST", `${modelBase(hostId)}/tokens`, { name });
}

export function deleteModelToken(hostId: number, id: string): Promise<{ ok: boolean }> {
  return request("DELETE", `${modelBase(hostId)}/tokens/${id}`);
}

export function listModelSessions(hostId: number): Promise<{ sessions: ModelSession[]; engines: ModelEngineInfo[] }> {
  return request("GET", `${modelBase(hostId)}/engines/sessions`);
}

export interface ModelSessionInput {
  engine: ModelEngine;
  key_id: number;
  base_url: string;
  model?: string;
  effort?: string;
  workdir?: string;
  instructions?: string;
  binary?: string;
  title?: string;
}

export function createModelSession(hostId: number, input: ModelSessionInput): Promise<{ session: ModelSession }> {
  return request("POST", `${modelBase(hostId)}/engines/sessions`, input);
}

export function closeModelSession(hostId: number, id: string): Promise<{ ok: boolean }> {
  return request("DELETE", `${modelBase(hostId)}/engines/sessions/${id}`);
}

export function sendModelSessionTurn(hostId: number, id: string, text: string): Promise<{ session: ModelSession }> {
  return request("POST", `${modelBase(hostId)}/engines/sessions/${id}/turns`, { text });
}

export function interruptModelSession(hostId: number, id: string): Promise<{ session: ModelSession }> {
  return request("POST", `${modelBase(hostId)}/engines/sessions/${id}/interrupt`, {});
}

export function getModelSessionEvents(
  hostId: number,
  id: string,
  after: number,
  wait: boolean,
  signal?: AbortSignal,
): Promise<{ session: ModelSession; events: ModelEvent[] }> {
  const qs = `after=${after}${wait ? "&wait=1" : ""}`;
  return request("GET", `${modelBase(hostId)}/engines/sessions/${id}/events?${qs}`, undefined, signal === undefined ? undefined : { signal });
}

// ---- 主机的工具（/admin/v1/agent-hosts/{id}/tools：工作空间的工具配置与算力节点的引擎工具）----
//
// devd 之外的工具——git、tmux、ffmpeg 与 gate——的读数不落库：每次进页经 SSH 探一次，动作之后
// 再探一次。装 git / tmux / ffmpeg 要 root（同 devd 的 sudo 口令规则）；装 gate 以 SSH 用户身份跑设备自己
// 的 /gate-helper/install.sh，首次安装须选一把密钥（设备解封明文经 SSH 交给主机，不回响应）。

/** 经包管理器安装的程序（git / tmux / ffmpeg）的读数。 */
export interface HostToolPackage {
  installed: boolean;
  /** `git --version` / `tmux -V` / `ffmpeg -version` 的第一行。 */
  version?: string;
}

/** 工具配置里可经包管理器安装的程序。 */
export type HostPackage = "git" | "tmux";
export type StudioTool = "ffmpeg" | "fonts-cjk" | "imagemagick";
export type StudioJobTool = `studio/${StudioTool}`;
export interface HostStudioTools {
  ffmpeg: HostToolPackage & { ffprobe: boolean; h264: boolean; aac: boolean; subtitles: boolean };
  fonts_cjk: { count: number; family: string };
  imagemagick: HostToolPackage;
  ready: boolean;
}

export interface HostToolGate {
  installed: boolean;
  path?: string;
  /** `gate version` 的输出，与固件版本同一形状。 */
  version?: string;
  /** gate 配置里保存的设备地址；configured = 配置里有 API Key。 */
  base_url?: string;
  configured: boolean;
  /** gate 保存的那把 Key 对各开发工具的授权；没有 Key 时缺席。 */
  access?: HostGateAccess;
}

/**
 * 主机上 gate 保存的那把 Key 认出来是谁（设备按摘要认，界面只看到名字）、各开发工具能不能经 gate 启动。认不出
 * （别的设备的、已归档或已删除的 Key）即 key_unknown，没有逐工具读数。没权限不挡安装，只是不能经 gate 启动。
 */
export interface HostGateAccess {
  key_id?: number;
  key_label?: string;
  key_unknown?: boolean;
  key_disabled?: boolean;
  dev_tools?: Partial<Record<DevTool, { allowed: boolean; reason?: string }>>;
}

/** 只探 gate 保存的地址与 Key（比整份工具探测轻）：工作空间页给「新建终端或对话」判经 gate 能不能用。 */
export function getHostGateAccess(id: number): Promise<{ configured: boolean; access?: HostGateAccess }> {
  return request("GET", `/admin/v1/agent-hosts/${id}/tools/gate`);
}

/** 经 gate 不能启动的开发工具 → 原因；没有读数、认不出的 Key 一概不判。 */
export function gateDeniedTools(access: HostGateAccess | undefined): Map<DevTool, string> {
  const out = new Map<DevTool, string>();
  for (const [tool, v] of Object.entries(access?.dev_tools ?? {})) {
    if (v !== undefined && !v.allowed) out.set(tool as DevTool, v.reason ?? "");
  }
  return out;
}

/** 主机上一个开发工具（DEV_TOOLS 之一）的读数：linked = gate 配置里有它的关联。 */
export interface HostDevTool {
  name: DevTool;
  linked: boolean;
  /** 关联表里的程序路径、自检版本与来源（gate = gate 经设备装的受管安装，external = 使用者自己装的）。 */
  path?: string;
  version?: string;
  origin?: "gate" | "external" | string;
  /** PATH 上找到的同名程序（cursor 找 cursor-agent，antigravity 找 agy）；未关联时「安装」会先关联它。 */
  found?: string;
}

/** 对主机上一个开发工具能做的动作：gate <tool> install | update | disconnect | uninstall --yes。 */
export type HostDevToolAction = "install" | "update" | "disconnect" | "uninstall";

export interface HostTools {
  host: AgentHost;
  git: HostToolPackage;
  tmux: HostToolPackage;
  studio: HostStudioTools;
  /** 主机上认得的包管理器（apt-get / dnf / yum / apk / pacman / zypper）；缺席 = 没有，装 git / tmux / ffmpeg 只能手工。 */
  package_manager?: string;
  /** 主机上有没有 curl（装 gate 要用它）。 */
  curl: boolean;
  gate: HostToolGate;
  /** gate 管的开发工具，按 DEV_TOOLS 的顺序。 */
  dev_tools: HostDevTool[];
  /** 固件内嵌的 gate / devd 版本；缺席 = 本固件没有制品。 */
  gate_version?: string;
  daemon_version?: string;
  /** 只在安装 gate 之后带回安装脚本的最后几行（不含 Key）。 */
  output?: string;
}

export function getHostTools(id: number): Promise<HostTools> {
  return request("GET", `/admin/v1/agent-hosts/${id}/tools`);
}

export function installHostPackage(id: number, name: HostPackage, password = ""): Promise<HostTools> {
  return request("POST", `/admin/v1/agent-hosts/${id}/tools/${name}/install`, { password });
}

export function installHostStudioTool(id: number, tool: StudioTool, password = ""): Promise<HostDevToolJobs> {
  return request("POST", `/admin/v1/agent-hosts/${id}/tools/studio/${tool}/install`, { password });
}

export interface HostGateInstallInput {
  /** 主机访问本设备的地址（站点根）。 */
  base_url: string;
  /** 要写进 gate 的密钥；主机上还没有已保存的密钥时必填。 */
  key_id?: number;
}

/**
 * 把安装 gate 排进这台主机的动作队列（202，与开发工具的动作同一条队列）：地址形态在入队时验
 * （400），主机上没有 curl、首次安装没选密钥这类要连上主机才知道的落在那条记录的 error 里；
 * 成功那帧的 tools 带着复核读数。已有排队 / 执行中的安装时再入队被忽略。
 */
export function installHostGate(id: number, input: HostGateInstallInput): Promise<HostDevToolJobs> {
  return request("POST", `/admin/v1/agent-hosts/${id}/tools/gate/install`, input);
}

/** 升级主机上的 gate（gate update）：从它已保存的设备地址取新版，不动地址与 API 密钥。 */
export function updateHostGate(id: number): Promise<HostTools> {
  return request("POST", `/admin/v1/agent-hosts/${id}/tools/gate/update`, {});
}

export interface HostGateConfigInput {
  /** 主机访问本设备的地址（站点根）。 */
  base_url: string;
  /** 要写进 gate 的密钥；省略即沿用主机上已保存的。 */
  key_id?: number;
}

/** 重新设置主机上 gate 的设备地址与 API 密钥（gate bootstrap）：验证通过才落盘，不重装、不动工具关联。 */
export function configureHostGate(id: number, input: HostGateConfigInput): Promise<HostTools> {
  return request("POST", `/admin/v1/agent-hosts/${id}/tools/gate/config`, input);
}

export function uninstallHostGate(id: number): Promise<HostTools> {
  return request("POST", `/admin/v1/agent-hosts/${id}/tools/gate/uninstall`, {});
}

/** 队列里「安装 gate」那种动作的 tool 值：不是开发工具，页面把它摆在 gate 卡片里。 */
export const GATE_JOB_TOOL = "gate";

/**
 * 队列里一个动作的读数：开发工具的 `gate <tool> <action>`，或 tool 为 GATE_JOB_TOOL 的安装 gate。
 * 设备后台逐个执行，离开页面不打断；percent 从 gate 的进度行读出（缺席 = 还没有），line /
 * output 是主机上最近吐的行（不含密钥）。
 */
export interface HostDevToolJob {
  id: number;
  tool: DevTool | typeof GATE_JOB_TOOL | StudioJobTool;
  action: HostDevToolAction;
  status: "queued" | "running" | "succeeded" | "failed" | "cancelled";
  /** 只在执行中有：connecting / probing / running / verifying。 */
  stage?: "connecting" | "probing" | "running" | "verifying" | string;
  percent?: number;
  line?: string;
  output?: string;
  error?: string;
  error_code?: string;
  /** 成功后复核到的该工具版本。 */
  version?: string;
  created_at: string;
  started_at?: string;
  finished_at?: string;
}

/** 一台主机开发工具队列的一帧：tools 是最近一次动作结束时复核到的整份读数（tools_at 是那一刻）。 */
export interface HostDevToolJobs {
  revision: number;
  jobs: HostDevToolJob[];
  tools?: HostTools;
  tools_at?: string;
}

/** 把 `gate <tool> <action>` 排进这台主机的队列（202；install 幂等：已有可用安装只关联，缺失才安装——先直连官方源，不可达再经设备）。 */
export function hostDevToolAction(id: number, tool: DevTool, action: HostDevToolAction): Promise<HostDevToolJobs> {
  return request("POST", `/admin/v1/agent-hosts/${id}/tools/dev/${tool}/${action}`, {});
}

/** 一次排进多个动作（开发工具组的「升级已安装」「安装全部」）；同一工具同一动作已在排队 / 执行中的被忽略。 */
export function enqueueHostDevTools(id: number, jobs: { tool: DevTool | StudioJobTool; action: HostDevToolAction }[], password = ""): Promise<HostDevToolJobs> {
  return request("POST", `/admin/v1/agent-hosts/${id}/tools/jobs`, { jobs, password });
}

export function getHostDevToolJobs(id: number): Promise<HostDevToolJobs> {
  return request("GET", `/admin/v1/agent-hosts/${id}/tools/jobs`);
}

/** 陪等：队列 revision 变化或 30 秒即回一帧。 */
export function waitHostDevToolJobs(id: number, revision: number, signal?: AbortSignal): Promise<HostDevToolJobs> {
  const qs = new URLSearchParams({ revision: String(revision) }).toString();
  return request("GET", `/admin/v1/agent-hosts/${id}/tools/jobs/wait?${qs}`, undefined, signal === undefined ? undefined : { signal });
}

/** 取消排队 / 执行中的动作（执行中的是关掉那条 SSH 会话），或移除一条已结束的记录。 */
export function cancelHostDevToolJob(id: number, jobId: number): Promise<HostDevToolJobs> {
  return request("DELETE", `/admin/v1/agent-hosts/${id}/tools/jobs/${jobId}`);
}

/** 清掉已结束的记录，排队与执行中的保留。 */
export function clearHostDevToolJobs(id: number): Promise<HostDevToolJobs> {
  return request("DELETE", `/admin/v1/agent-hosts/${id}/tools/jobs`);
}

// ---- 智能体 · 凭证管理（/admin/v1/credentials）----
//
// 交给智能体使用的第三方凭证。目前只有一种类型 git：托管站点（github.com / gitee.com）
// 的账号 + 令牌。令牌只在添加 / 修改的请求体里出现一次，设备封存后任何响应都不回显，
// 行里只带末 4 位作辨认。

export type CredentialKind = "git";

export interface Credential {
  id: string;
  kind: CredentialKind;
  name: string;
  host: string;
  username: string;
  /** 令牌末 4 位；短令牌缺席。 */
  secret_hint?: string;
  created_at: string;
  updated_at: string;
}

/** 一种凭证类型可选的站点词汇表（下拉即此表）。 */
export interface CredentialKindSpec {
  kind: CredentialKind;
  hosts: string[];
}

export interface CredentialsSnapshot {
  credentials: Credential[];
  kinds: CredentialKindSpec[];
}

/** 添加 / 修改入参。修改时缺席的字段保持原值；secret 留空在修改时表示不换令牌。 */
export interface CredentialInput {
  kind?: CredentialKind;
  name?: string;
  host?: string;
  username?: string;
  secret?: string;
}

export function credentialKindLabel(kind: CredentialKind): string {
  switch (kind) {
    case "git":
      return "Git";
  }
}

export function listCredentials(): Promise<CredentialsSnapshot> {
  return request("GET", "/admin/v1/credentials");
}

export function createCredential(input: CredentialInput): Promise<{ credential: Credential }> {
  return request("POST", "/admin/v1/credentials", input);
}

export function updateCredential(id: string, input: CredentialInput): Promise<{ credential: Credential }> {
  return request("PATCH", `/admin/v1/credentials/${encodeURIComponent(id)}`, input);
}

export function deleteCredential(id: string): Promise<void> {
  return request("DELETE", `/admin/v1/credentials/${encodeURIComponent(id)}`);
}

// ---- 智能体 · 工作空间（/admin/v1/workspaces）----
//
// 一个工作空间独占一台主机（docs/firmware/workspaces.md#放置）：直连一台还没有工作空间的工作节点，或在
// Firecracker 节点上为它新起一台 microVM；根固定为 ~/workspace（layout = host）。存量的 dir 布局
// （~/workspaces/<name>，同一台主机上可以有多个）照旧可用，读数标 legacy。建立不在一条请求里完成：POST 答 202
// 与建立任务，页面按 revision 陪等任务进度（job/wait，README「零轮询例外」）。打开工作空间走 devd 的透传端点
// （devConsole(host_id)）。

/**
 * 工作空间类型：dev = 开发工作空间；project = 项目工作空间（同 dev，另有任务编排）；studio = 创作工作空间。
 * 都在工作节点上（早先的创作空间也可能在设备上，host_* 全空）。
 */
export type WorkspaceKind = "dev" | "project" | "studio";

/** 主机上的布局：host = 独占主机、根在 ~/workspace；dir = 存量，~/workspaces/<name>。 */
export type WorkspaceLayout = "host" | "dir";

/** 仓库凭据的形态：host = 沿用主机自有凭据；deploy_key = 只对这一个仓库有权限的 deploy key；token = 单仓令牌。 */
export type WorkspaceGitAuth = "host" | "deploy_key" | "token";

/** VM 状态（与 vmd 同一词汇表，设备另有 unknown = 节点够不着时的读数）。 */
export type VMState = "creating" | "starting" | "running" | "stopping" | "stopped" | "failed" | "unknown";

/** VM 工作空间的 VM 读数（最近一次向 vmd 读到的）。 */
export interface WorkspaceVM {
  id: string;
  node_id: number;
  node_name: string;
  node_address: string;
  state: VMState | string;
  last_error?: string;
  vcpus: number;
  memory_mib: number;
  disk_gib: number;
  ip: string;
  image_version?: string;
  firecracker_version?: string;
  autostart: boolean;
  /** 客户从自己电脑登录这台 VM 的命令（ssh -J <节点> dev@<VM>）。 */
  ssh_jump?: string;
  /** 这台 VM 发布的域名：节点 HTTP 入口按 Host 转到 VM 里的端口（按域名排序）。 */
  http_routes: HTTPRoute[] | null;
}

/** 一条 HTTP 路由：Host 为 host 的请求转到 VM 的 port 端口（host 是规范后的小写完整域名）。 */
export interface HTTPRoute {
  host: string;
  port: number;
}

/** 一台 VM 至多发布的域名数（与 vmd.MaxRoutesPerVM 一致）。 */
export const MAX_ROUTES_PER_VM = 32;

export interface Workspace {
  id: string;
  kind: WorkspaceKind;
  host_id: number;
  host_name: string;
  host_address: string;
  /** 这台主机的 devd 当前可用（装了 devd 且连得上；VM 还要在运行）：打开开发 / 项目工作空间要靠它。 */
  host_ready: boolean;
  /** 这台主机上 devd 的读数（devd 归工作空间，卡片上显示）；没装或没有主机即缺席。 */
  devd?: AgentHostDevd;
  name: string;
  /** 目录的绝对路径（在工作节点上；设备上的存量创作空间在设备上）。 */
  path: string;
  repo_url?: string;
  branch?: string;
  /** 克隆时用的凭证；凭证已删除时缺席。 */
  credential_id?: string;
  credential_label?: string;
  /** 创作工作空间的创作类型（创建时选定一次、之后不改）与它的名称；开发 / 项目工作空间缺席。 */
  template?: string;
  template_name?: string;
  layout: WorkspaceLayout;
  /** 存量布局（layout = dir）：列表里标「旧式」。 */
  legacy: boolean;
  git_auth: WorkspaceGitAuth;
  /** deploy key 公钥（只用于展示）。 */
  git_deploy_pub?: string;
  /** 工作空间的专属 Key；没有即缺席。 */
  key_id?: number;
  key_label?: string;
  /** 开发 / 项目工作空间里每个开发工具勾选的启动方式（工具配置里设）；按 launchModesOf 取。 */
  launch_modes: LaunchModes;
  /** 非空 = 这个工作空间独占 Firecracker 节点上的一台 VM。 */
  vm?: WorkspaceVM;
  created_at: string;
  updated_at: string;
}

/** 开发工具的启动方式：经主机上的 gate（gate <tool>），或直接运行工具自己的程序。 */
export type LaunchMode = "gate" | "direct";
/** 每个开发工具勾选的启动方式（非空，按 gate、direct 的顺序）；没写的工具两种都给。 */
export type LaunchModes = Partial<Record<DevTool, LaunchMode[]>>;

/**
 * 一个开发工具在「新建终端或对话」里给出的启动方式：工具配置里勾过的照勾的，没设过的两种都给（直连主机与 VM 工作空间
 * 一样）。工具配置弹框与「新建终端或对话」都按它显示，别各写一份。
 */
export function launchModesOf(modes: LaunchModes | undefined, tool: DevTool): LaunchMode[] {
  return modes?.[tool] ?? ["gate", "direct"];
}

/** 整份替换开发工具勾选的启动方式（没写的工具两种都给，每个工具至少一种）。 */
export function setWorkspaceLaunchModes(id: string, modes: LaunchModes): Promise<{ workspace: Workspace }> {
  return request("PUT", `/admin/v1/workspaces/${encodeURIComponent(id)}/launch-modes`, { launch_modes: modes });
}

/** 创作类型：决定写进智能体开发者指令的工作规程与 agent/PROJECT.md 的初始骨架。 */
export interface StudioTemplate {
  id: string;
  name: string;
  description: string;
}

/** 创建对话框可选的工作节点（直连放置）。 */
export interface WorkspaceHost {
  id: number;
  name: string;
  address: string;
  username: string;
  devd_ready: boolean;
  /** 主机上已有工作空间：一个工作空间独占一台主机，不能再选。 */
  occupied: boolean;
}

/** 创建对话框可选的 Firecracker 节点（容量等实时读数在选中后另读节点页端点）。 */
export interface WorkspaceNode {
  id: number;
  name: string;
  address: string;
  /** vmd 装着且最近一次连得上。 */
  daemon_ready: boolean;
  vms: number;
}

/** 建立任务的步骤名（界面按它配文案）。 */
export type WorkspaceJobStepName = "vm" | "provision" | "devd" | "deploy_key" | "key" | "gate" | "tools" | "clone" | "setup" | "finish";

export interface WorkspaceJobStep {
  name: WorkspaceJobStepName | string;
  status: "pending" | "running" | "waiting" | "succeeded" | "failed";
  /** 进度说明；setup 一步建成后留着结果（脚本没有 / 已运行 / 运行失败与日志尾段）。 */
  detail?: string;
  /** 这一步算完成、但结果要管理员留意（如仓库的 .llmgate/setup.sh 运行失败）；设备没标时缺席。 */
  warning?: boolean;
  error?: string;
  error_code?: string;
  started_at?: string;
  finished_at?: string;
}

/**
 * 工作空间的建立任务（任务 id 即它先占下的工作空间 id）。失败的一步可重试，也可放弃并销毁已建的 VM；
 * deploy key 形态在 clone 前停在 waiting，等管理员把公钥加进仓库后「继续」。设备重启后中断的（interrupted）只能放弃。
 */
export interface WorkspaceJob {
  id: string;
  kind: WorkspaceKind;
  name: string;
  placement: "vm" | "host";
  host_id?: number;
  host_name?: string;
  node_id?: number;
  node_name?: string;
  status: "running" | "waiting" | "failed" | "succeeded" | "aborting" | "aborted";
  error?: string;
  error_code?: string;
  revision: number;
  steps: WorkspaceJobStep[];
  repo_url?: string;
  branch?: string;
  git_auth: WorkspaceGitAuth;
  /** deploy key 公钥：管理员把它加成仓库的 Deploy key。 */
  deploy_key?: string;
  confirmed: boolean;
  key_id?: number;
  key_label?: string;
  tools: string[];
  vm?: { id: string; ip?: string; vcpus: number; memory_mib: number; disk_gib: number };
  interrupted?: boolean;
  /** 已经放弃过（放弃中途失败时只能再放弃，不能重试或继续）。 */
  abort_requested?: boolean;
  created_at: string;
}

/** 建立任务已结束（成功或已放弃）；失败的还能重试或放弃，不算结束。 */
export function workspaceJobDone(job: WorkspaceJob): boolean {
  return job.status === "succeeded" || job.status === "aborted";
}

export interface WorkspacesSnapshot {
  workspaces: Workspace[];
  /** 还没结束的建立任务（进行中、等确认、失败待处理、设备重启后中断的）。 */
  jobs: WorkspaceJob[];
  hosts: WorkspaceHost[];
  vm_nodes: WorkspaceNode[];
  credentials: { id: string; label: string }[];
  /** 创作工作空间可选的创作类型，按展示顺序，首项是缺省。 */
  studio_templates: StudioTemplate[];
  /** 固件内嵌的 devd 版本：卡片据此标出版本不一致；空 = 没有制品。 */
  daemon_version?: string;
}

/** VM 放置的规格：零值取缺省（4 vCPU、8 GiB、64 GiB），autostart 缺省开。 */
export interface WorkspaceVMSpecInput {
  node_id: number;
  vcpus?: number;
  memory_mib?: number;
  disk_gib?: number;
  autostart?: boolean;
}

/** 规格范围与缺省值（与 internal/vmd 同步）。 */
export const VM_SPEC = {
  vcpus: { min: 1, max: 16, def: 4 },
  memoryGiB: { min: 2, max: 64, def: 8 },
  diskGiB: { min: 16, max: 512, def: 64 },
} as const;

export interface WorkspaceInput {
  /** 缺省 dev。project 与 dev 同形（可选仓库）；studio 不带仓库。 */
  kind?: WorkspaceKind;
  /** vm = Firecracker 节点上新起一台 VM（带 vm）；host = 直连 host_id 那台空闲的工作节点。 */
  placement: "vm" | "host";
  host_id?: number;
  vm?: WorkspaceVMSpecInput;
  name: string;
  repo_url?: string;
  branch?: string;
  /** 空按放置方式取缺省：VM 的 SSH 地址是 deploy_key、选了凭证是 token；直连主机是 host。 */
  git_auth?: WorkspaceGitAuth;
  credential_id?: string;
  /** 只对 studio 有意义：创作类型，缺省取清单首项。 */
  template?: string;
  /**
   * Key：new 建一把专属 Key（VM 恒为 new，subscriptions 是它要打开的订阅）；existing 把 key_id 这把现有 Key 写进
   * 直连主机上的 gate（不是专属 Key，删除工作空间不归档）；none 不动主机上 gate 已保存的（界面不用）。
   */
  key?: { mode: "new" | "existing" | "none"; key_id?: number; subscriptions?: DevToolSubscriptionChoices };
  /** 要经 gate 装的开发工具。 */
  tools?: DevTool[];
  /** 主机访问本设备的地址（装 gate、调模型都走它）：VM、选了 Key 或要装工具时必填。 */
  gate_base_url?: string;
}

export function listWorkspaces(): Promise<WorkspacesSnapshot> {
  return request("GET", "/admin/v1/workspaces");
}

/**
 * 向各 Firecracker 节点读一次工作空间 VM 的现状并写回，VM 在跑而 devd 标着连不上的补查一次（清单进页与点刷新时一次，
 * 不轮询；节点断过又恢复后靠它改回读数）。答 204，随后重取一次清单。
 */
export function refreshWorkspaces(): Promise<void> {
  return request("POST", "/admin/v1/workspaces/refresh", {});
}

export function getWorkspace(id: string): Promise<{ workspace: Workspace }> {
  return request("GET", `/admin/v1/workspaces/${encodeURIComponent(id)}`);
}

/** 排成建立任务（202）：校验不过当场 4xx，之后的进度看任务。 */
export function createWorkspace(input: WorkspaceInput): Promise<{ job: WorkspaceJob }> {
  return request("POST", "/admin/v1/workspaces", input);
}

const wsPath = (id: string, suffix = "") => `/admin/v1/workspaces/${encodeURIComponent(id)}${suffix}`;

export function getWorkspaceJob(id: string): Promise<{ job: WorkspaceJob }> {
  return request("GET", wsPath(id, "/job"));
}

/** 陪等：revision 变化或 30 秒即回一帧（README「零轮询例外」）。 */
export function waitWorkspaceJob(id: string, revision: number, signal?: AbortSignal): Promise<{ job: WorkspaceJob }> {
  return request("GET", wsPath(id, `/job/wait?revision=${revision}`), undefined, signal === undefined ? undefined : { signal });
}

/** deploy key 已加进仓库：继续 clone。 */
export function continueWorkspaceJob(id: string): Promise<{ job: WorkspaceJob }> {
  return request("POST", wsPath(id, "/job/continue"), {});
}

/** 重试失败的那一步；带 tools 时先把要装的开发工具改成这份清单（装工具与克隆都还没成功时才能改）。 */
export function retryWorkspaceJob(id: string, tools?: DevTool[]): Promise<{ job: WorkspaceJob }> {
  return request("POST", wsPath(id, "/job/retry"), tools === undefined ? {} : { tools });
}

/** 放弃：停下任务，销毁已建的 VM 与主机行、归档专属 Key（202，收尾在后台）。 */
export function abortWorkspaceJob(id: string): Promise<{ job: WorkspaceJob }> {
  return request("POST", wsPath(id, "/job/abort"), {});
}

/** 删除前检查的一个仓库：工作空间根或一个任务 worktree。 */
export interface WorkspaceRepoCheck {
  path: string;
  worktree: boolean;
  /** 未提交的改动行数（含未跟踪文件）。 */
  dirty: number;
  /** 有没推送提交的分支（HEAD 游离时是 "HEAD"）。 */
  unpushed: string[] | null;
  stashes: number;
}

export interface WorkspaceDeleteCheck {
  /** 工作空间目录还在。 */
  exists: boolean;
  repos: WorkspaceRepoCheck[];
}

/** 删除前检查；VM 没在运行时答 409 vm_not_running（读不到仓库状态）。 */
export function workspaceDeleteCheck(id: string): Promise<{ check: WorkspaceDeleteCheck }> {
  return request("GET", wsPath(id, "/delete-check"));
}

export interface WorkspaceDeleteInput {
  /** 连主机上的目录一起删（直连主机与存量布局；VM 工作空间恒连 VM 一起销毁）。 */
  remove_dir: boolean;
  /** 归档工作空间的专属 Key（VM 工作空间恒归档）。 */
  archive_key: boolean;
  /** 节点够不着也照删 VM 工作空间的设备侧记录（节点上的 VM 由管理员手工清理）。 */
  force: boolean;
}

export function deleteWorkspace(id: string, input: WorkspaceDeleteInput): Promise<void> {
  return request("DELETE", wsPath(id), input);
}

/** 向 vmd 读一次 VM 状态（打开页面时一次，不轮询）；节点够不着时回库里的读数并标 unknown。 */
export function getWorkspaceVM(id: string): Promise<{ vm: WorkspaceVM }> {
  return request("GET", wsPath(id, "/vm"));
}

export type WorkspaceVMAction = "start" | "stop" | "restart" | "rebuild" | "resize" | "autostart";

/** 生命周期动作：rebuild 可带 image_version（空 = 最新），resize 带新规格（须停机），autostart 带开关。 */
export function workspaceVMAction(
  id: string,
  action: WorkspaceVMAction,
  body: { image_version?: string; vcpus?: number; memory_mib?: number; disk_gib?: number; autostart?: boolean } = {},
): Promise<{ vm: WorkspaceVM }> {
  return request("POST", wsPath(id, `/vm/${action}`), body);
}

/**
 * 整份替换 VM 工作空间发布的域名（空 = 撤下全部）。回执带着节点 HTTP 入口的实时读数：入口没起来（端口被占……）
 * 不算失败，界面据此提示。整台设备内域名不重名（http_route_conflict）。
 */
export function putWorkspaceHTTPRoutes(id: string, routes: HTTPRoute[]): Promise<{ vm: WorkspaceVM; ingress: VMNodeIngress }> {
  return request("PUT", wsPath(id, "/vm/http-routes"), { routes });
}

/** 工作空间在主机上的 tmux 会话名前缀：ws-<name>；终端会话是 ws-<name>-main 与 ws-<name>-t<n>（标签上只显示 main / t<n>）。 */
export function workspaceSessionPrefix(ws: Workspace): string {
  return `ws-${ws.name}`;
}

// ---- 智能体 · Firecracker 节点（/admin/v1/vm-nodes/{id}）----
//
// 节点上的守护进程 vmd（以 root 运行）管 Firecracker、VM 镜像与 VM；设备只在管理员动作时经 SSH 到达它，读数
// 只在进页与每次动作之后取一次。Firecracker 与镜像是「节点组件」：设备验签名清单与防回退，把精确 asset 交给
// vmd 在节点上核对后装进槽位；传输先让节点直连下载，失败时经设备中转，离线时管理员导入清单与签名再上传制品
// （设备边收边转，不落盘）。

/** vmd 的自述（与 devd.Info 同形）。 */
export interface VMNodeInfo {
  version: string;
  hostname: string;
  system: string;
  arch: string;
  user: string;
  home: string;
  shell: string;
  started_at: string;
}

/** 节点检查项 id（界面按 id 配中文说明，detail 只放事实）。 */
export type VMNodeCheckID =
  | "arch"
  | "kvm"
  | "cgroup_v2"
  | "systemd"
  | "e2fsprogs"
  | "nftables"
  | "iproute2"
  | "disk_space"
  | "disk_free"
  | "gate_reachable"
  | "nested_virt"
  | "kvm_async_pf"
  | "cpu_tested"
  | "kernel_tested"
  | "smt"
  | "ksm"
  | "swap"
  | "docker"
  | "forward_policy"
  | "ip_forward";

export interface VMNodeCheck {
  id: VMNodeCheckID | string;
  /** required = 不满足就不能建 VM；warning = 可以建，界面提示。 */
  level: "required" | "warning";
  ok: boolean;
  detail?: string;
}

export interface VMNodeSettings {
  /** VM 私网（IPv4 CIDR，前缀 16–28）；空 = 自动挑一段与节点现有路由不冲突的。 */
  subnet: string;
  /** 给节点自己留的内存；0 = 缺省 max(2 GiB, 10%)。 */
  memory_reserve_mib: number;
}

export interface VMNodeNetwork {
  bridge: string;
  subnet: string;
  gateway: string;
  dns: string[] | null;
  ip_forward: boolean;
}

export interface VMNodeCapacity {
  cpus: number;
  memory_mib: number;
  reserve_mib: number;
  allocated_vcpus: number;
  /** 全部 VM（不论开关）的内存之和：内存不超卖。 */
  allocated_memory_mib: number;
  /** 节点内存 − 预留 − 已分配（可为负：改了预留之后）。 */
  available_memory_mib: number;
  data_dir: string;
  disk_total_bytes: number;
  disk_free_bytes: number;
  /** 全部数据盘的逻辑大小之和（稀疏文件，只作展示）。 */
  disk_allocated_gib: number;
  vms: number;
}

export interface FirecrackerSlot {
  name: string;
  version: string;
  current: boolean;
}

export interface FirecrackerState {
  /** 当前槽位的版本（形如 1.17.0）；空 = 还没装。 */
  current: string;
  slots: FirecrackerSlot[] | null;
}

export interface VMImage {
  version: string;
  kernel_bytes: number;
  rootfs_bytes: number;
  installed_at?: string;
  /** false = 只到了一部分（离线上传的中间态），parts 列出已到齐的部分。 */
  complete: boolean;
  parts?: ("kernel" | "rootfs" | string)[] | null;
}

/** vmd 报的一台 VM。 */
export interface VMInstance {
  id: string;
  hostname: string;
  vcpus: number;
  memory_mib: number;
  disk_gib: number;
  ip: string;
  mac: string;
  image_version: string;
  firecracker_version: string;
  state: VMState | string;
  autostart: boolean;
  last_error?: string;
  created_at: string;
  /** 发布到这台 VM 的域名（vmd 的实时读数）。 */
  http_routes: HTTPRoute[] | null;
}

/** 节点 HTTP 入口的设置。 */
export interface VMNodeIngressSettings {
  /** 监听地址（[IP]:端口）；空 = :80。 */
  listen: string;
  /** 前置代理的 IP 或网段：非空时只接受来自它们的请求，并信任它们带来的 X-Forwarded-*。 */
  trusted_proxies: string[] | null;
}

/** 节点 HTTP 入口单元的状态：systemd 的 ActiveState，另有 not_installed（旧版 vmd，要重装）与 unknown。 */
export type VMNodeIngressActive = "active" | "inactive" | "failed" | "activating" | "deactivating" | "reloading" | "not_installed" | "unknown";

/** 节点 HTTP 入口的读数：按 Host 把节点上收到的明文 HTTP 转给 VM 的某个端口。 */
export interface VMNodeIngress {
  settings: VMNodeIngressSettings;
  /** 生效的监听地址。 */
  listen: string;
  /** 没有路由时停着（inactive）是正常的。 */
  active: VMNodeIngressActive | string;
  /** 入口没在跑、而监听端口已被节点上别的程序占着。 */
  port_busy: boolean;
  routes: { host: string; vm: string; port: number }[] | null;
  /** 最近一次让入口生效失败的原因。 */
  last_error?: string;
}

export interface VMNodeReport {
  info: VMNodeInfo;
  arch: string;
  kernel: string;
  cpu_model: string;
  checks: VMNodeCheck[] | null;
  /** 必需项全部满足（能建 VM 还要 Firecracker 与完整镜像在场）。 */
  ready: boolean;
  settings: VMNodeSettings;
  network: VMNodeNetwork;
  capacity: VMNodeCapacity;
  firecracker: FirecrackerState;
  images: VMImage[] | null;
  vms: VMInstance[] | null;
  ingress?: VMNodeIngress;
}

/** 节点页 VM 列表的一行：vmd 的实时读数并上设备侧的工作空间归属。 */
export interface VMNodeVM extends VMInstance {
  workspace_id?: string;
  workspace_name?: string;
  host_id?: number;
  /** 还在旧版本的 Firecracker 上（下次启动才换）。 */
  stale_firecracker: boolean;
  /** 设备上没有这台 VM 的记录（手工建的，或设备侧记录已丢）。 */
  orphan: boolean;
}

/** 一类节点组件（Firecracker / VM 镜像）在设备上已接受的签名清单的读数。 */
export interface NodeComponent {
  /** 0 = 还没有清单（在线取不到时请离线导入）。 */
  revision: number;
  /** online（官网）或 offline（管理员导入）。 */
  source?: string;
  accepted_at?: string;
  /** 清单里本节点平台可装的版本，新的在前。 */
  versions: string[] | null;
  latest?: string;
}

export interface NodeComponents {
  firecracker: NodeComponent;
  vm_image: NodeComponent;
}

export interface VMNodePage {
  node: AgentHost;
  /** 固件内嵌的 vmd 版本；缺席 = 没有制品。 */
  daemon_version?: string;
  /** vmd 的实时读数；没装或连不上时缺席，原因在 report_error。 */
  report?: VMNodeReport;
  report_error?: { code: string; message: string };
  vms: VMNodeVM[];
  components: NodeComponents;
}

const vmNodeBase = (id: number) => `/admin/v1/vm-nodes/${id}`;

/** 节点页读数（经 vmd 实时读）；gate 给了才检查节点能否访问这个设备地址。 */
export function getVMNode(id: number, gate = ""): Promise<VMNodePage> {
  return request("GET", gate === "" ? vmNodeBase(id) : `${vmNodeBase(id)}?${new URLSearchParams({ gate }).toString()}`);
}

/** 改网段与内存预留（改网段要求节点上没有 VM，答 node_has_vms）；回整页读数。 */
export function putVMNodeSettings(id: number, settings: VMNodeSettings): Promise<VMNodePage> {
  return request("PUT", `${vmNodeBase(id)}/settings`, settings);
}

/** 改节点 HTTP 入口的设置（监听地址、前置代理）；回整页读数。 */
export function putVMNodeIngress(id: number, settings: VMNodeIngressSettings): Promise<VMNodePage> {
  return request("PUT", `${vmNodeBase(id)}/ingress`, settings);
}

export interface NodeComponentsCheck {
  components: NodeComponents;
  firecracker_error?: string;
  vm_image_error?: string;
}

/** 在线取两类节点组件的签名清单。 */
export function checkVMNodeComponents(id: number): Promise<NodeComponentsCheck> {
  return request("POST", `${vmNodeBase(id)}/components/check`, {});
}

export type NodeComponentName = "firecracker" | "vm-image";

/** 离线导入一份清单与签名（stable.json 与 stable.json.sig 的原文）。 */
export function importVMNodeManifest(id: number, input: { component: NodeComponentName; manifest: string; signature: string }): Promise<{ components: NodeComponents }> {
  return request("POST", `${vmNodeBase(id)}/manifests`, input);
}

/** Firecracker 安装走的传输路：node = 节点直连下载；device = 设备下载后经 SSH 流给节点；upload = 离线上传。 */
export type NodeTransferVia = "node" | "device" | "upload" | string;

/** 按清单安装 / 升级 Firecracker（version 空 = 最新）。 */
export function installVMNodeFirecracker(id: number, version = ""): Promise<{ firecracker: FirecrackerState; via: NodeTransferVia }> {
  return request("POST", `${vmNodeBase(id)}/firecracker/install`, version === "" ? {} : { version });
}

/** 离线上传官方整包 tgz（版本须在已导入的清单里，裸二进制体、设备边收边转）。 */
export function uploadVMNodeFirecracker(id: number, version: string, file: Blob): Promise<{ firecracker: FirecrackerState; via: NodeTransferVia }> {
  return requestBinary(`${vmNodeBase(id)}/firecracker/upload?${new URLSearchParams({ version }).toString()}`, file);
}

/** 按清单安装一个 VM 镜像版本（version 空 = 最新）。 */
export function installVMNodeImage(id: number, version = ""): Promise<{ images: VMImage[] | null; via: NodeTransferVia }> {
  return request("POST", `${vmNodeBase(id)}/images/install`, version === "" ? {} : { version });
}

/** 离线上传镜像的一部分（清单里那份 gzip）。两部分都到齐并核对通过才算装好。 */
export function uploadVMNodeImage(id: number, version: string, part: "kernel" | "rootfs", file: Blob): Promise<{ images: VMImage[] | null; via: NodeTransferVia }> {
  return requestBinary(`${vmNodeBase(id)}/images/upload?${new URLSearchParams({ version, part }).toString()}`, file);
}

export function deleteVMNodeImage(id: number, version: string): Promise<{ images: VMImage[] | null }> {
  return request("DELETE", `${vmNodeBase(id)}/images/${encodeURIComponent(version)}`);
}

// ---- 创作工作空间（/admin/v1/workspaces/{id}/files 与 …/agent）----
//
// kind = studio 的工作空间：独占的一台主机（工作节点或 VM）上经守护进程读写的一个目录（设备数据目录下的存量空间
// host_id 为 0，只能管理文件），固定三个子目录——agent/（智能体文档）、docs/（创作文档）、media/（媒体）
// ——文件一律以「子目录/文件名」的路径引用。管理员往 media/ 上传素材，在对话里给智能体下指令；智能体
// （主机上的 Codex、Claude Code 或 Grok）在工作空间目录里直接跑命令、改文件，用设备的工具看素材、生成图像 /
// 视频（落 media/）、整理文件。对话 / 指令 / 事件的形状与 Agent远控相同，事件种类另有 tool / generate /
// file / command。

export type StudioFileKind = "image" | "video" | "audio" | "text" | "other";
export type StudioFileOrigin = "upload" | "generated" | "agent" | "unknown";
/** 创作工作空间的三个子目录（与固件 studio.Dirs 同序）。 */
export type StudioDir = "agent" | "docs" | "media";
export const STUDIO_DIRS: readonly StudioDir[] = ["agent", "docs", "media"];

/** 把路径拆成子目录与文件名（路径恒是「子目录/文件名」）。 */
export function studioSplitPath(path: string): { dir: StudioDir | ""; base: string } {
  const i = path.indexOf("/");
  if (i < 0) return { dir: "", base: path };
  const dir = path.slice(0, i);
  return { dir: (STUDIO_DIRS as readonly string[]).includes(dir) ? (dir as StudioDir) : "", base: path.slice(i + 1) };
}

/** 按扩展名判文本文件（与固件 studio.FileKind 的文本扩展名表同源）。 */
export function studioIsTextName(name: string): boolean {
  const ext = name.toLowerCase().split(".").pop() ?? "";
  return ["md", "txt", "json", "csv", "srt", "vtt", "yaml", "yml", "xml", "html", "htm", "css", "js", "ts", "py", "sh", "toml", "ini"].includes(ext);
}

/** 文本只能进 agent/ 或 docs/，其余只能进 media/（固件 studio.DirAllows）。 */
export function studioDirAllows(dir: StudioDir, name: string): boolean {
  return studioIsTextName(name) ? dir !== "media" : dir === "media";
}

export interface StudioFile {
  /** 「子目录/文件名」的路径，也是文件的唯一标识。 */
  name: string;
  kind: StudioFileKind;
  mime?: string;
  bytes: number;
  width?: number;
  height?: number;
  origin: StudioFileOrigin;
  /** 只对生成的文件有值。 */
  provider?: string;
  model?: string;
  prompt?: string;
  /** 生成参数的 JSON 文本。 */
  params?: string;
  chat_id?: string;
  run_id?: string;
  created_at: string;
  updated_at: string;
  /** 原件的大小与修改时刻派生的版本，补预览图不改变它。 */
  source_revision: string;
  /** 设备上有短边 480 的 JPEG 预览图；GET 可补图，视频等由浏览器回传封面。 */
  has_thumb: boolean;
}

const studioBase = (wsId: string) => `/admin/v1/workspaces/${encodeURIComponent(wsId)}`;
/** 路径的两段各自编码：路由是 /files/{dir}/{name}。 */
const studioFilePath = (wsId: string, path: string, suffix = "") => `${studioBase(wsId)}/files/${path.split("/").map(encodeURIComponent).join("/")}${suffix}`;

export function listStudioFiles(wsId: string): Promise<{ files: StudioFile[] }> {
  return request("GET", `${studioBase(wsId)}/files`);
}

/** 上传一个文件到「子目录/文件名」（裸二进制体，同名覆盖；目录须与种类相配）。 */
export function uploadStudioFile(wsId: string, path: string, body: Blob): Promise<{ file: StudioFile }> {
  return requestBinary(`${studioBase(wsId)}/files?path=${encodeURIComponent(path)}`, body);
}

/** 内联地址（<img> / <video>，带会话 Cookie）；v 用原件版本破缓存。 */
export function studioFileURL(wsId: string, file: StudioFile): string {
  return `${studioFilePath(wsId, file.name)}?v=${encodeURIComponent(file.source_revision)}`;
}

export function studioThumbURL(wsId: string, file: StudioFile): string {
  return `${studioFilePath(wsId, file.name, "/thumb")}?v=${encodeURIComponent(file.source_revision)}`;
}

export function studioDownloadURL(wsId: string, path: string): string {
  return studioFilePath(wsId, path, "/download");
}

/** 改名或在子目录之间挪动：newPath 是完整的「子目录/文件名」。 */
export function renameStudioFile(wsId: string, path: string, newPath: string): Promise<{ file: StudioFile }> {
  return request("PATCH", studioFilePath(wsId, path), { path: newPath });
}

export function deleteStudioFile(wsId: string, path: string): Promise<void> {
  return request("DELETE", studioFilePath(wsId, path));
}

/** 回传浏览器封面帧，原件版本须保持一致；后端重新缩放编码，已有预览图不覆盖。 */
export async function uploadStudioThumb(wsId: string, path: string, image: Blob, revision: string, signal?: AbortSignal): Promise<void> {
  const body = { image: await blobToBase64(image) };
  return request("POST", `${studioFilePath(wsId, path, "/thumb")}?v=${encodeURIComponent(revision)}`, body, signal === undefined ? undefined : { signal });
}

export interface StudioRun {
  id: string;
  workspace_id: string;
  chat_id: string;
  status: AgentRunStatus;
  text: string;
  image_count: number;
  engine?: string;
  model?: string;
  error?: string;
  input_tokens: number;
  output_tokens: number;
  created_at: string;
  started_at?: string;
  finished_at?: string;
}

export type StudioEventKind = "user" | "assistant" | "reasoning" | "tool" | "generate" | "file" | "command" | "run" | "session" | "error";

export interface StudioEvent {
  id: number;
  workspace_id: string;
  chat_id: string;
  run_id?: string;
  at: string;
  kind: StudioEventKind;
  /** tool = 工具名；generate = 落成的文件名（失败为空）；file = 文件名；command = 命令行；run / session = 状态。 */
  title?: string;
  /** user / assistant = 正文；tool = 文件名；generate = 提示词；file = 写入的内容头部；command = 输出尾段。 */
  body?: string;
  /** 与 kind 相关的小 JSON（generate：provider / model / kind / status / error / width / height；file：action / bytes / from；command：exit_code / truncated / error）。 */
  meta?: string;
  reason?: string;
  duration_ms?: number;
}

export interface StudioSessionState {
  chat_id: string;
  revision: number;
  status: AgentSessionStatus;
  engine_started_at?: string;
  current?: StudioRun;
  queue: StudioRun[];
  live?: AgentLive;
}

export interface StudioChat {
  id: string;
  workspace_id: string;
  title: string;
  engine: string;
  key_id: number;
  key_display: string;
  model: string;
  effort: string;
  created_at: string;
  updated_at: string;
  /** 有值即已归档：只能查看，不再接受指令。 */
  archived_at?: string;
  status: AgentSessionStatus;
  busy: boolean;
}

export interface StudioPage {
  workspace: Workspace;
  /** 为假时这个空间不能新建对话、不能提交指令（设备上的存量空间），chats_reason 说明原因。 */
  chats_enabled: boolean;
  chats_reason?: string;
  chats: StudioChat[];
  files: StudioFile[];
  /** 这一次没读到目录的原因（工作节点暂时连不上等）：对话照常，素材库为空、可重取。 */
  files_error?: string;
}

export interface StudioChatPage {
  chat: StudioChat;
  state: StudioSessionState;
  events: StudioEvent[];
}

/** 新建对话时一种引擎在工作节点上的读数（现探）：节点上有没有它的 CLI（gate 关联的或 PATH 上的）。 */
export interface StudioEngineOption {
  /** codex_app_server | claude_code | grok_acp */
  id: string;
  label: string;
  /** gate 管的开发工具名：codex | claude | grok。 */
  tool: string;
  efforts: string[];
  ready: boolean;
  reason?: string;
  path?: string;
  version?: string;
}

/** 一把密钥在一种引擎对应的开发工具接入面上的读数。 */
export interface StudioEngineKeyAccess {
  /** 钉了该订阅账号或有开发工具可见的目录模型：这把密钥能驱动这种引擎。 */
  enabled: boolean;
  configured: boolean;
  available: boolean;
  models: AgentModelOption[];
  default_model: string;
}

/** 新建对话的密钥选项：每种引擎上的可见模型（按引擎 id）加这个空间启用的生成模型对这把密钥的可用性（工具用）。 */
export interface StudioKeyOption {
  id: number;
  label: string;
  display: string;
  disabled: boolean;
  plaintext_available: boolean;
  engines: Record<string, StudioEngineKeyAccess>;
  media_models: MediaModel[] | null;
}

export interface StudioChatOptions {
  engines: StudioEngineOption[];
  keys: StudioKeyOption[];
}

/** 创作对话的引擎在界面上的名字（对话行里存的是标识）。 */
export function studioEngineLabel(id: string): string {
  switch (id) {
    case "codex_app_server":
      return "Codex";
    case "claude_code":
      return "Claude Code";
    case "grok_acp":
      return "Grok";
    default:
      return id;
  }
}


const studioChatBase = (wsId: string, chatId: string) => `${studioBase(wsId)}/agent/chats/${encodeURIComponent(chatId)}`;

export function getStudio(wsId: string): Promise<StudioPage> {
  return request("GET", `${studioBase(wsId)}/agent`);
}

/** 媒体生成能力的一行：能力表项 + 这个空间是否启用、存下来的使用场景说明与缺省说明。 */
export interface StudioMediaModel extends Omit<MediaModel, "available" | "reason_code" | "reason"> {
  enabled: boolean;
  usage: string;
  default_usage: string;
  /** 启用过、但设备上已经没有这个模型了；保存时丢掉。 */
  missing?: boolean;
}

export function getStudioMedia(wsId: string): Promise<{ models: StudioMediaModel[] }> {
  return request("GET", `${studioBase(wsId)}/agent/media`);
}

/** 整份替换这个空间启用的生成模型；存下即对进行中的对话生效。 */
export function putStudioMedia(wsId: string, models: { model: string; usage: string }[]): Promise<{ models: StudioMediaModel[] }> {
  return request("PUT", `${studioBase(wsId)}/agent/media`, { models });
}

export function archiveStudioChat(wsId: string, chatId: string): Promise<{ chat: StudioChat; state: StudioSessionState }> {
  return request("POST", `${studioChatBase(wsId, chatId)}/archive`);
}

export function getStudioOptions(wsId: string): Promise<StudioChatOptions> {
  return request("GET", `${studioBase(wsId)}/agent/options`);
}

export function createStudioChat(wsId: string, input: { title: string; engine: string; key_id: number; model: string; effort: string }): Promise<{ chat: StudioChat }> {
  return request("POST", `${studioBase(wsId)}/agent/chats`, input);
}

export function getStudioChat(wsId: string, chatId: string): Promise<StudioChatPage> {
  return request("GET", studioChatBase(wsId, chatId));
}

export function deleteStudioChat(wsId: string, chatId: string): Promise<{ deleted: string }> {
  return request("DELETE", studioChatBase(wsId, chatId));
}

export function waitStudio(wsId: string, chatId: string, revision: number, afterEventId: number, signal?: AbortSignal): Promise<{ state: StudioSessionState; events: StudioEvent[] }> {
  const qs = new URLSearchParams({ revision: String(revision), after: String(afterEventId) }).toString();
  return request("GET", `${studioChatBase(wsId, chatId)}/wait?${qs}`, undefined, signal === undefined ? undefined : { signal });
}

export function submitStudioRun(wsId: string, chatId: string, text: string, images: string[]): Promise<{ run: StudioRun; state: StudioSessionState }> {
  return request("POST", `${studioChatBase(wsId, chatId)}/runs`, { text, images });
}

export function cancelStudioRun(wsId: string, chatId: string, runId: string): Promise<{ state: StudioSessionState }> {
  return request("DELETE", `${studioChatBase(wsId, chatId)}/runs/${encodeURIComponent(runId)}`);
}

export function stopStudio(wsId: string, chatId: string): Promise<{ state: StudioSessionState }> {
  return request("POST", `${studioChatBase(wsId, chatId)}/stop`, {});
}

export function getStudioChatEvents(wsId: string, chatId: string, opts: { before?: number; limit?: number }): Promise<{ events: StudioEvent[] }> {
  const qs = new URLSearchParams();
  if (opts.before !== undefined) qs.set("before", String(opts.before));
  if (opts.limit !== undefined) qs.set("limit", String(opts.limit));
  const suffix = qs.toString();
  return request("GET", `${studioChatBase(wsId, chatId)}/events${suffix === "" ? "" : "?" + suffix}`);
}

/**
 * 把公钥存成本地文件。公钥是公开值：不经服务端下载端点，直接用手里这份读数
 * 生成 Blob——少一条端点，也少一次往返。
 */
export function downloadAgentPublicKey(cert: AgentCertificate): void {
  saveBlob(new Blob([cert.public_key + "\n"], { type: "text/plain" }), cert.file_name || "llmgate-agent.pub");
}

// ---- Agent远控（/admin/v1/agent-hosts/{id}/agent）----
//
// 一台已纳管主机的「Agent远控」页：一台主机可开多个对话，每个对话新建时钉死 API 密钥、
// 模型与推理档位并注入当时的主机档案与最近操作，之后不改；管理员在对话里逐条提交指令，
// 设备用智能体引擎（缺省 Codex App Server）按提交顺序逐条执行；智能体对主机的每一步操作
// （命令、写文件、档案变更）都落在时间线里——它同时是整台主机的操作日志。读数按对话的
// 会话 revision 陪等（零轮询例外，同媒体生成）。

export interface AgentEngineStatus {
  id: string;
  label: string;
  ready: boolean;
  reason?: string;
}

export type AgentRunStatus = "queued" | "running" | "succeeded" | "failed" | "cancelled";

export interface AgentRun {
  id: string;
  host_id: number;
  chat_id?: string;
  status: AgentRunStatus;
  text: string;
  image_count: number;
  engine?: string;
  model?: string;
  error?: string;
  input_tokens: number;
  output_tokens: number;
  created_at: string;
  started_at?: string;
  finished_at?: string;
}

export type AgentEventKind = "user" | "assistant" | "reasoning" | "command" | "file" | "profile" | "run" | "session" | "error";

export interface AgentEvent {
  id: number;
  host_id: number;
  /** 所属对话；主机级事件（管理员改档案）没有。 */
  chat_id?: string;
  run_id?: string;
  at: string;
  kind: AgentEventKind;
  /** command = 命令行；file = 路径；profile = 改动者（agent / admin）；run / session = 状态。 */
  title?: string;
  /** user / assistant = 正文；command = 输出尾段；file = 内容头部；profile = 新档案。 */
  body?: string;
  /** 与 kind 相关的小 JSON（图片张数、是否截断、sudo…）。 */
  meta?: string;
  /** run / session / error 三种的可读原因（已按界面语言本地化）；其余种类没有。 */
  reason?: string;
  exit_code?: number;
  duration_ms?: number;
}

export interface AgentLive {
  run_id: string;
  /** 正在流出的回复正文（未落库）。 */
  text: string;
  /** 正在做的事（执行命令：…）。 */
  activity?: string;
}

export type AgentSessionStatus = "idle" | "waiting" | "starting" | "running" | "stopping";

export interface AgentSessionState {
  chat_id: string;
  revision: number;
  status: AgentSessionStatus;
  engine_started_at?: string;
  current?: AgentRun;
  queue: AgentRun[];
  live?: AgentLive;
}

export interface AgentProfile {
  host_id: number;
  content: string;
  updated_by: string;
  updated_at: string;
}

/** 一个对话：密钥 / 模型 / 档位在新建时钉死。 */
export interface AgentChat {
  id: string;
  host_id: number;
  title: string;
  engine: string;
  key_id: number;
  key_display: string;
  model: string;
  effort: string;
  created_at: string;
  updated_at: string;
  status: AgentSessionStatus;
  busy: boolean;
}

export interface AgentPage {
  host: AgentHost;
  engine: AgentEngineStatus;
  chats: AgentChat[];
  profile: AgentProfile;
  /** 整台主机最近的操作日志（跨全部对话，升序）。 */
  ops: AgentEvent[];
}

export interface AgentChatPage {
  chat: AgentChat;
  state: AgentSessionState;
  events: AgentEvent[];
}

const hostAgentBase = (hostId: number) => `/admin/v1/agent-hosts/${hostId}/agent`;
const hostChatBase = (hostId: number, chatId: string) => `${hostAgentBase(hostId)}/chats/${chatId}`;

export function getHostAgent(hostId: number): Promise<AgentPage> {
  return request("GET", hostAgentBase(hostId));
}

export function getHostAgentChat(hostId: number, chatId: string): Promise<AgentChatPage> {
  return request("GET", hostChatBase(hostId, chatId));
}

/** 新建对话：标题可空（第一条指令的首行会成为标题）；模型留空取该密钥的缺省模型。 */
export function createHostAgentChat(hostId: number, input: { title: string; key_id: number; model: string; effort: string }): Promise<{ chat: AgentChat }> {
  return request("POST", `${hostAgentBase(hostId)}/chats`, input);
}

/** 删除对话：结束它的会话；对主机的操作记录留在主机的操作日志里。 */
export function deleteHostAgentChat(hostId: number, chatId: string): Promise<{ deleted: string }> {
  return request("DELETE", hostChatBase(hostId, chatId));
}

/** 陪等：会话 revision 变化或 30 秒即回一帧，顺带带回 afterEventId 之后这个对话的新事件。 */
export function waitHostAgent(
  hostId: number,
  chatId: string,
  revision: number,
  afterEventId: number,
  signal?: AbortSignal,
): Promise<{ state: AgentSessionState; events: AgentEvent[] }> {
  const qs = new URLSearchParams({ revision: String(revision), after: String(afterEventId) }).toString();
  return request("GET", `${hostChatBase(hostId, chatId)}/wait?${qs}`, undefined, signal === undefined ? undefined : { signal });
}

/** 提交一条指令；images 是 image/* 的 data URI（至多 5 张，每张 ≤ 8 MiB）。202 受理进队列。 */
export function submitHostAgentRun(hostId: number, chatId: string, text: string, images: string[]): Promise<{ run: AgentRun; state: AgentSessionState }> {
  return request("POST", `${hostChatBase(hostId, chatId)}/runs`, { text, images });
}

/** 取消排队中的指令，或中止正在执行的那条。 */
export function cancelHostAgentRun(hostId: number, chatId: string, runId: string): Promise<{ state: AgentSessionState }> {
  return request("DELETE", `${hostChatBase(hostId, chatId)}/runs/${runId}`);
}

/** 结束会话：清空队列、中止当前指令、关掉引擎；下一条指令会起新的一段（附上此前的记录）。 */
export function stopHostAgent(hostId: number, chatId: string): Promise<{ state: AgentSessionState }> {
  return request("POST", `${hostChatBase(hostId, chatId)}/stop`, {});
}

/** 翻一个对话的历史：before 之前的 limit 条（升序返回）。 */
export function getHostAgentChatEvents(hostId: number, chatId: string, opts: { before?: number; limit?: number }): Promise<{ events: AgentEvent[] }> {
  const qs = new URLSearchParams();
  if (opts.before !== undefined) qs.set("before", String(opts.before));
  if (opts.limit !== undefined) qs.set("limit", String(opts.limit));
  const suffix = qs.toString();
  return request("GET", `${hostChatBase(hostId, chatId)}/events${suffix === "" ? "" : "?" + suffix}`);
}

/** 翻整台主机的历史：ops=true 只取操作日志种类（跨全部对话）。 */
export function getHostAgentEvents(hostId: number, opts: { before?: number; limit?: number; ops?: boolean }): Promise<{ events: AgentEvent[] }> {
  const qs = new URLSearchParams();
  if (opts.before !== undefined) qs.set("before", String(opts.before));
  if (opts.limit !== undefined) qs.set("limit", String(opts.limit));
  if (opts.ops === true) qs.set("ops", "1");
  const suffix = qs.toString();
  return request("GET", `${hostAgentBase(hostId)}/events${suffix === "" ? "" : "?" + suffix}`);
}

export function getHostAgentProfile(hostId: number): Promise<{ profile: AgentProfile }> {
  return request("GET", `${hostAgentBase(hostId)}/profile`);
}

export function putHostAgentProfile(hostId: number, content: string): Promise<{ profile: AgentProfile }> {
  return request("PUT", `${hostAgentBase(hostId)}/profile`, { content });
}

// ---- 主机文件（Agent远控页「文件」页签，GET …/agent/files[/preview|/raw]）----
//
// 以纳管用的 SSH 用户身份只读浏览主机，不需要 devd；每个请求设备现连一次主机，不缓存、不轮询。

export interface HostFileEntry {
  name: string;
  path: string;
  /** 目录，或指向目录的符号链接。 */
  dir: boolean;
  symlink?: boolean;
  size: number;
  mode: string;
  owner?: string;
  mod_time: string;
}

export interface HostFileListing {
  path: string;
  /** 根目录没有。 */
  parent?: string;
  home?: string;
  entries: HostFileEntry[];
  /** 条目太多，只带回了前一部分。 */
  truncated?: boolean;
}

export interface HostFilePreview {
  path: string;
  size: number;
  mode: string;
  mod_time: string;
  binary: boolean;
  /** 只读了开头一段（HOST_FILE_PREVIEW_LIMIT）。 */
  truncated: boolean;
  content: string;
}

/** 文本预览读取的上限，与 agenthost.PreviewLimit 一致。 */
export const HOST_FILE_PREVIEW_LIMIT = 1 << 20;
/** 整份读取（图片预览、下载）的上限，与 agenthost.RawLimit 一致。 */
export const HOST_FILE_RAW_LIMIT = 16 << 20;

/** 列一层目录；path 为空即 SSH 用户的家目录。 */
export function listHostFiles(hostId: number, path: string): Promise<HostFileListing> {
  const qs = path === "" ? "" : `?${new URLSearchParams({ path }).toString()}`;
  return request("GET", `${hostAgentBase(hostId)}/files${qs}`);
}

export function previewHostFile(hostId: number, path: string, opts?: { signal?: AbortSignal }): Promise<HostFilePreview> {
  return request("GET", `${hostAgentBase(hostId)}/files/preview?${new URLSearchParams({ path }).toString()}`, undefined, opts);
}

/** 整份原字节的地址（同源，凭会话 Cookie）：图片可直接做 <img src>，download 为真时是附件。 */
export function hostFileRawURL(hostId: number, path: string, download = false): string {
  const q: Record<string, string> = { path };
  if (download) q.download = "1";
  return `${hostAgentBase(hostId)}/files/raw?${new URLSearchParams(q).toString()}`;
}

/** 把一段文本存成本地文件（操作日志 / 主机档案导出）。 */
export function downloadText(filename: string, text: string): void {
  saveBlob(new Blob([text], { type: "text/markdown;charset=utf-8" }), filename);
}

// ---- 新建对话的可选项（GET …/agent/options）----
//
// 哪些 API 密钥能给智能体用、每把密钥在 Codex 面可见的模型、可选的推理档位。密钥须在
// Codex 面开放（钉了 Codex 订阅账号，或勾了开发工具可见的目录模型）；每把密钥各带自己
// 可见的模型（订阅自带的 + 目录模型，标明来源），模型留空 = 该密钥的缺省模型。

export interface AgentModelOption {
  name: string;
  source: "subscription" | "catalog";
}

export interface AgentKeyOption {
  id: number;
  label: string;
  display: string;
  disabled: boolean;
  plaintext_available: boolean;
  codex_configured: boolean;
  codex_available: boolean;
  codex_enabled: boolean;
  models: AgentModelOption[];
  default_model: string;
}

export interface AgentChatOptions {
  engine: AgentEngineStatus;
  keys: AgentKeyOption[];
  efforts: string[];
}

export function getHostAgentOptions(hostId: number): Promise<AgentChatOptions> {
  return request("GET", `${hostAgentBase(hostId)}/options`);
}

// ---- devd 透传：文件 / Git / 终端（经设备的 SSH 连接转给主机上的守护进程）----
//
// 装了守护进程的主机（AgentHost.devd 在场且 ready）才开得了工作空间；请求经
// /admin/v1/agent-hosts/{id}/console/* 逐条转给守护进程，终端走同前缀的 /terminal。

export interface DevEntry {
  name: string;
  path: string;
  dir: boolean;
  symlink?: boolean;
  /** 被 Git 忽略（只在仓库里判；旧版 devd 不带）。 */
  ignored?: boolean;
  size: number;
  mode: string;
  mod_time: string;
}

export interface DevListing {
  path: string;
  parent?: string;
  entries: DevEntry[];
  git_root?: string;
}

export interface DevFile {
  path: string;
  size: number;
  binary: boolean;
  truncated: boolean;
  content: string;
  mode: string;
}

/** 按原字节写成的文件（文件树上传的结果）。 */
export interface DevRawFile {
  path: string;
  size: number;
  mod_time: string;
}

/** 文件树上传一个文件的上限，与设备的 consoleUploadMax、守护进程的 maxRawWrite 一致。 */
export const DEV_UPLOAD_LIMIT = 1 << 30;

export interface GitStatusEntry {
  path: string;
  orig_path?: string;
  index: string;
  worktree: string;
  untracked: boolean;
  conflict: boolean;
}

export interface GitStatus {
  root: string;
  branch: string;
  upstream?: string;
  ahead: number;
  behind: number;
  detached: boolean;
  entries: GitStatusEntry[];
}

export interface GitCommit {
  hash: string;
  short: string;
  author: string;
  date: string;
  subject: string;
}

export interface GitBranch {
  name: string;
  current: boolean;
}

export interface GitResult {
  ok: boolean;
  output: string;
}

/**
 * 会话里开发工具的运行态（守护进程按工具所在 pane 的一屏字样与最后输出时刻判断）：busy 执行中，waiting 停在审批或
 * 选择提示上等确认，idle 空闲（等输入）。
 */
export type DevToolState = "busy" | "waiting" | "idle";

export interface TmuxSession {
  name: string;
  windows: number;
  attached: number;
  created?: string;
  /** 会话里正在跑的开发工具（守护进程沿 pane 的子进程树认出来的，DEV_TOOLS 之一）；没有即缺省。 */
  tool?: DevTool;
  /** tool 的运行态；没有 tool、旧版守护进程或读不出屏幕时缺省。 */
  state?: DevToolState;
}

/** 新终端能启动的开发工具：gate 是经 gate 启动的前提（ready 或缺什么），tools 是主机上已安装的工具（DEV_TOOLS 顺序）。 */
export interface LaunchTools {
  gate: "ready" | "gate_missing" | "gate_unconfigured";
  tools: DevTool[];
}

export interface TmuxList {
  available: boolean;
  sessions: TmuxSession[];
  /** 旧版守护进程不带，此时界面不知道装了哪些工具。 */
  launch?: LaunchTools;
}

function consolePath(id: number, path: string, query?: Record<string, string>): string {
  const base = `/admin/v1/agent-hosts/${id}/console/${path}`;
  if (query === undefined) return base;
  const qs = new URLSearchParams(query).toString();
  return qs === "" ? base : `${base}?${qs}`;
}

/** 一台主机的 devd 透传客户端。每个方法一条请求，不缓存、不轮询。 */
export interface DevConsole {
  list: (path: string) => Promise<DevListing>;
  read: (path: string) => Promise<DevFile>;
  write: (path: string, content: string) => Promise<DevFile>;
  /** 把一个本地文件按原字节传到主机上的 path（同名覆盖；裸二进制体，设备边收边转）。 */
  upload: (path: string, file: Blob) => Promise<DevRawFile>;
  /**
   * 主机上一个文件的原字节地址（同源，凭会话 Cookie；设备流式转发、支持 Range、没有整份上限）：图片与浏览器能
   * 播放的音视频按扩展名给真实类型、可直接做 <img> / <video> 的 src，其余是附件。
   */
  rawURL: (path: string) => string;
  mkdir: (path: string) => Promise<{ path: string }>;
  rename: (from: string, to: string) => Promise<{ path: string }>;
  remove: (path: string, recursive: boolean) => Promise<{ ok: boolean }>;
  gitStatus: (path: string) => Promise<GitStatus>;
  gitLog: (path: string, n: number) => Promise<{ commits: GitCommit[] }>;
  gitDiff: (path: string, file: string, staged: boolean) => Promise<{ diff: string }>;
  /**
   * 仓库（path 是仓库里的目录）里 file（相对仓库顶层）在 HEAD 或暂存区那一版的原字节地址（同源，凭会话 Cookie）：
   * diff 里变更前 / 后的图片。类型与 rawURL 同一张表；旧版 devd 没有这个端点，答 409 devd_outdated。
   */
  gitShowURL: (path: string, file: string, rev: "HEAD" | "index") => string;
  gitBranches: (path: string) => Promise<{ branches: GitBranch[] }>;
  gitStage: (path: string, files: string[], unstage: boolean) => Promise<{ ok: boolean }>;
  gitDiscard: (path: string, files: string[]) => Promise<{ ok: boolean }>;
  gitCommit: (path: string, message: string) => Promise<GitResult>;
  gitCheckout: (path: string, branch: string, create: boolean) => Promise<GitResult>;
  gitRemote: (path: string, action: "pull" | "push" | "fetch") => Promise<GitResult>;
  tmuxList: () => Promise<TmuxList>;
  /** 建一个 tmux 会话；tool 非空时守护进程在会话里启动 `gate <tool>`（DEV_TOOLS 之一），direct 为真时不经 gate、直接运行工具自己的程序。 */
  tmuxNew: (name: string, dir: string, tool?: DevTool, direct?: boolean) => Promise<{ ok: boolean }>;
  tmuxKill: (name: string) => Promise<{ ok: boolean }>;
  /** 终端 WebSocket 地址（同源，凭会话 Cookie）。 */
  terminalURL: (name: string, dir: string, cols: number, rows: number) => string;
  /** 文件监视 WebSocket 地址：发 DevWatchRequest，收 DevWatchMessage（同源，凭会话 Cookie）。 */
  watchURL: () => string;
}

/** 文件监视的一份订阅（整份替换）：dirs 是文件树看得见的目录（每个只看这一层），repo 是递归监视的仓库。 */
export interface DevWatchRequest {
  dirs: string[];
  repo?: string;
}

/**
 * 文件监视发回的一条：ready 是订阅已生效；dirs / repo / git 是一批改动（列表变了的订阅目录、工作树有改动、
 * 暂存区或引用变了）；partial 是有目录没监视上；error 之后连接即关，code 是原因（devd_outdated 等）。
 */
export interface DevWatchMessage {
  ready?: boolean;
  partial?: boolean;
  dirs?: string[];
  repo?: boolean;
  git?: boolean;
  error?: string;
  code?: string;
}

/** 「新终端」能启动的开发工具：与守护进程 devd.DevTools 同一张表，会话里跑 `gate <id>` 或工具自己的程序 program（cursor 是 cursor-agent，antigravity 是 agy）。 */
export const DEV_TOOLS = [
  { id: "codex", label: "Codex", program: "codex" },
  { id: "claude", label: "Claude Code", program: "claude" },
  { id: "grok", label: "Grok Build", program: "grok" },
  { id: "cursor", label: "Cursor", program: "cursor-agent" },
  { id: "antigravity", label: "Antigravity", program: "agy" },
  { id: "opencode", label: "OpenCode", program: "opencode" },
  { id: "mcode", label: "MiniMax Code", program: "mcode" },
] as const;
export type DevTool = (typeof DEV_TOOLS)[number]["id"];

export function devConsole(id: number): DevConsole {
  return {
    list: (path) => request("GET", consolePath(id, "fs/list", { path })),
    read: (path) => request("GET", consolePath(id, "fs/read", { path })),
    write: (path, content) => request("PUT", consolePath(id, "fs/write"), { path, content }),
    upload: (path, file) => requestBinary(consolePath(id, "fs/upload", { path }), file),
    rawURL: (path) => consolePath(id, "fs/raw", { path }),
    mkdir: (path) => request("POST", consolePath(id, "fs/mkdir"), { path }),
    rename: (from, to) => request("POST", consolePath(id, "fs/rename"), { from, to }),
    remove: (path, recursive) => request("POST", consolePath(id, "fs/delete"), { path, recursive }),
    gitStatus: (path) => request("GET", consolePath(id, "git/status", { path })),
    gitLog: (path, n) => request("GET", consolePath(id, "git/log", { path, n: String(n) })),
    gitDiff: (path, file, staged) => request("GET", consolePath(id, "git/diff", { path, file, staged: staged ? "1" : "0" })),
    gitShowURL: (path, file, rev) => consolePath(id, "git/show", { path, file, rev }),
    gitBranches: (path) => request("GET", consolePath(id, "git/branches", { path })),
    gitStage: (path, files, unstage) => request("POST", consolePath(id, "git/stage"), { path, files, unstage }),
    gitDiscard: (path, files) => request("POST", consolePath(id, "git/discard"), { path, files }),
    gitCommit: (path, message) => request("POST", consolePath(id, "git/commit"), { path, message }),
    gitCheckout: (path, branch, create) => request("POST", consolePath(id, "git/checkout"), { path, branch, create }),
    gitRemote: (path, action) => request("POST", consolePath(id, `git/${action}`), { path }),
    tmuxList: () => request("GET", consolePath(id, "tmux/sessions")),
    tmuxNew: (name, dir, tool, direct) => request("POST", consolePath(id, "tmux/sessions"), tool === undefined ? { name, dir } : direct === true ? { name, dir, tool, direct } : { name, dir, tool }),
    tmuxKill: (name) => request("DELETE", consolePath(id, `tmux/sessions/${encodeURIComponent(name)}`)),
    terminalURL: (name, dir, cols, rows) => {
      const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
      const qs = new URLSearchParams({ name, dir, cols: String(cols), rows: String(rows) }).toString();
      return `${proto}//${window.location.host}/admin/v1/agent-hosts/${id}/terminal?${qs}`;
    },
    watchURL: () => {
      const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
      return `${proto}//${window.location.host}/admin/v1/agent-hosts/${id}/console/fs/watch`;
    },
  };
}

export function testUpstreamProtocol(input: { protocol: Protocol; base_url: string; api_key: string; model: string; upstream_id?: number | undefined; egress_mode?: EgressMode | undefined }): Promise<SourceTestResult> {
  return request("POST", "/admin/v1/upstreams/test", input);
}

// ---- 开发 / 项目工作空间对话（/admin/v1/workspaces/{id}/devchat）----
//
// 终端面板里与 tmux 标签并列的对话标签：设备经 SSH 在工作节点上以与终端相同的方式（登录 shell、
// 同一 `gate <tool>` / `<tool>`、同一配置与登录）拉起开发工具的无头协议模式，会话原生落在节点上，
// 终端里可以 resume 同一会话。工具审批一律放行。只有当前激活的对话标签按 revision 陪等（wait）。
// 可选模型由 CLI 拉起后自己报（与终端里 /model 同一份），所以新对话先预先拉起（start）。

export type DevChatStatus = "idle" | "starting" | "running";

/** 能开对话的开发工具（目前 claude / codex / grok），DEV_TOOLS 之一。 */
export interface DevChatTool {
  name: DevTool;
  label: string;
}

export interface DevChat {
  id: string;
  tool: DevTool;
  via_gate: boolean;
  /** 第一条指令后自动取；之前为空。 */
  title: string;
  /** 选的模型（CLI 报的模型 id）；空 = 沿用 CLI 的缺省。每次拉起（含续接）后让 CLI 切过去。 */
  model: string;
  /** 选的思考强度（所选模型可选的档位 id）；空 = 沿用模型的缺省档位。换模型时新模型不支持就清空。 */
  effort: string;
  /** CLI 自己的会话 id，第一轮后才有。 */
  session_id: string;
  created_at: string;
  updated_at: string;
  archived_at: string | null;
  status: DevChatStatus;
  /** 节点上的 CLI 进程开着。 */
  engine: boolean;
  /** 任务编排里的角色（docs/firmware/devtask.md#角色与分工）：free 是普通对话，其余由任务编排管理。 */
  role: DevChatRole;
  /** 执行 / 审查对话所属的任务 id；别的对话为空。 */
  task_id: string;
  /** CLI 的工作目录；空 = 工作空间目录（执行对话是任务的 worktree）。 */
  dir: string;
  /** 角色对话按哪份任务编排配置拉起；普通对话为空。 */
  profile_id: string;
}

/**
 * 对话的角色：free 普通对话；main 主对话、orchestrator 编排对话（每空间恒一个，常驻、不能归档）；
 * executor 执行对话（一个任务一段，cwd 是任务的 worktree）；reviewer 审查对话（出结论即归档）。
 */
export type DevChatRole = "free" | "main" | "orchestrator" | "executor" | "reviewer";

/** 有收件箱的角色：发来的消息先排队，对话空闲时一轮取走全部。 */
export function devChatHasInbox(role: DevChatRole): boolean {
  return role === "main" || role === "orchestrator";
}

/** CLI 报的一个可选思考强度档位；label 是设备配好的界面名。 */
export interface DevChatEffort {
  id: string;
  label: string;
  description?: string;
}

/** CLI 报的一个可选模型。 */
export interface DevChatModel {
  id: string;
  label: string;
  description?: string;
  /** 这个模型可选的思考强度，按 CLI 报的顺序；缺省 = CLI 没报或模型不支持选档位。 */
  efforts?: DevChatEffort[];
  /** 不选档位时模型的缺省档位。 */
  default_effort?: string;
}

export interface DevChatState {
  revision: number;
  status: DevChatStatus;
  /** 正在预先拉起 CLI、还没有指令要跑（status 为 starting）：这时提交的指令排在拉起之后。 */
  warm: boolean;
  engine: boolean;
  /** 这一轮正在输出、尚未写完的助手正文。 */
  partial: string;
  /** 当前模型的 id；本次开机还没拉起过时为空（看 chat.model）。 */
  model: string;
  /** CLI 最近一次报的可选模型；本次开机还没拉起过时为 null。 */
  models: DevChatModel[] | null;
  /** 当前思考强度；空 = 模型的缺省档位或还不知道（看 chat.effort）。 */
  effort: string;
}

/**
 * notice 是主 / 编排对话收件箱里的系统项在时间线上的样子：title 是种类（task_ready、task_verified、approval…），
 * body 是正文，meta 带 category（decision / info）、task_id、task_seq、inbox_id。从收件箱取走的用户消息仍是 user
 * 事件，meta 多一个 inbox_id。
 */
export type DevChatEventKind = "user" | "assistant" | "reasoning" | "command" | "file" | "tool" | "turn" | "session" | "notice";

export interface DevChatEvent {
  id: number;
  at: string;
  kind: DevChatEventKind;
  title: string;
  body: string;
  meta: Record<string, unknown> | null;
}

/** user 事件 meta.images 里的一项：随指令附上的图片，经 devChatImageURL 取回。 */
export interface DevChatImageRef {
  id: number;
  mime: string;
  /** 像素尺寸；设备读不出时缺省。 */
  width?: number;
  height?: number;
  bytes: number;
}

/** 指令附图的上限，与固件 internal/devchat 的 MaxImages、MaxImageBytes（base64 后正好 5 MiB）、MaxPromptImageBytes 一致。 */
export const DEV_CHAT_MAX_IMAGES = 8;
export const DEV_CHAT_MAX_IMAGE_BYTES = ((5 << 20) * 3) / 4;
export const DEV_CHAT_MAX_PROMPT_IMAGE_BYTES = 16 << 20;
/** 三种 CLI 都认、设备照收的图片类型；其余格式由页面先转成 PNG / JPEG。 */
export const DEV_CHAT_IMAGE_TYPES: readonly string[] = ["image/png", "image/jpeg", "image/gif", "image/webp"];

/** 取 user 事件附的图片引用；没有或形状不对时为空。 */
export function devChatEventImages(ev: DevChatEvent): DevChatImageRef[] {
  const raw = ev.meta?.images;
  if (!Array.isArray(raw)) return [];
  return raw.filter((x): x is DevChatImageRef => typeof x === "object" && x !== null && typeof (x as DevChatImageRef).id === "number");
}

export interface DevChatList {
  tools: DevChatTool[];
  /** 含已归档的，最近活动在前。 */
  chats: DevChat[];
}

/** 一个对话的读数：GET 给最近 500 条事件，wait 只给 after 之后的新事件（都按 id 升序）。 */
export interface DevChatPage {
  chat: DevChat;
  state: DevChatState;
  events: DevChatEvent[];
  /** 主 / 编排对话收件箱里待处理（还没取走）的项，按到达顺序；别的对话为 null。 */
  inbox: DevChatInboxItem[] | null;
}

/** 主 / 编排对话收件箱里的一项。用户消息未取走前可撤回、改写；系统项是编排内核投来的决策包或通知。 */
export interface DevChatInboxItem {
  id: number;
  source: "user" | "system";
  /** decision 立即唤醒对话；info 随下一轮附上。用户消息恒为 decision。 */
  category: "decision" | "info";
  /** 系统项的种类（task_ready、task_verified、approval…）；用户消息为空。 */
  kind: string;
  task_id: string;
  body: string;
  /** 系统项带 task_seq；用户消息的附图在 images（同 user 事件）。 */
  meta: Record<string, unknown> | null;
  created_at: string;
  updated_at: string;
}

function devChatBase(wsId: string, chatId?: string): string {
  const base = `/admin/v1/workspaces/${encodeURIComponent(wsId)}/devchat`;
  return chatId === undefined ? base : `${base}/chats/${encodeURIComponent(chatId)}`;
}

export function devChatList(wsId: string): Promise<DevChatList> {
  return request("GET", devChatBase(wsId));
}

export function devChatCreate(wsId: string, tool: DevTool, viaGate: boolean): Promise<{ chat: DevChat }> {
  return request("POST", `${devChatBase(wsId)}/chats`, { tool, via_gate: viaGate });
}

export function devChatGet(wsId: string, chatId: string, signal?: AbortSignal): Promise<DevChatPage> {
  return request("GET", devChatBase(wsId, chatId), undefined, signal === undefined ? undefined : { signal });
}

/** revision 变化或 25 秒到期才返回；events 只含 after 之后的新事件。 */
export function devChatWait(wsId: string, chatId: string, revision: number, after: number, signal?: AbortSignal): Promise<DevChatPage> {
  const qs = new URLSearchParams({ revision: String(revision), after: String(after) }).toString();
  return request("GET", `${devChatBase(wsId, chatId)}/wait?${qs}`, undefined, signal === undefined ? undefined : { signal });
}

/** 预先拉起 CLI（读出可选模型），不执行指令；进程已开着或正忙时什么也不做。 */
export function devChatStart(wsId: string, chatId: string): Promise<{ state: DevChatState }> {
  return request("POST", `${devChatBase(wsId, chatId)}/start`);
}

/** 换模型：进程开着时当场生效于之后各轮，没开着就下次拉起后生效。启动中、执行中 409 chat_busy。 */
export function devChatSetModel(wsId: string, chatId: string, model: string): Promise<{ chat: DevChat; state: DevChatState }> {
  return request("POST", `${devChatBase(wsId, chatId)}/model`, { model });
}

/** 换思考强度（当前模型可选的档位）：进程开着时当场生效于之后各轮，没开着就下次拉起后生效。启动中、执行中 409 chat_busy。 */
export function devChatSetEffort(wsId: string, chatId: string, effort: string): Promise<{ chat: DevChat; state: DevChatState }> {
  return request("POST", `${devChatBase(wsId, chatId)}/effort`, { effort });
}

/**
 * 提交一条指令：正文与附图（data URI，PNG / JPEG / GIF / WebP）至少一样。进行中再提交 409 chat_busy（预先拉起期间
 * 可以提交一条，排在拉起之后），已归档 409 chat_archived，附图不合要求 400 invalid_input。
 *
 * 主 / 编排对话的消息进收件箱排队（对话忙也收），回 202 与对话此刻的行、运行态与收件箱（events 为空）；执行对话
 * 只有任务被接管（paused）时能发，审查对话不能发，都答 409。
 */
export function devChatSend(wsId: string, chatId: string, text: string, images: string[] = []): Promise<{ state: DevChatState; chat?: DevChat; inbox?: DevChatInboxItem[] | null }> {
  return request("POST", `${devChatBase(wsId, chatId)}/messages`, images.length === 0 ? { text } : { text, images });
}

/** 指令附图的地址（会话 Cookie 鉴权，可直接作 <img src>；按 id 不变，浏览器长缓存）。 */
export function devChatImageURL(wsId: string, chatId: string, imageId: number): string {
  return `${devChatBase(wsId, chatId)}/images/${imageId}`;
}

export function devChatInterrupt(wsId: string, chatId: string): Promise<{ state: DevChatState }> {
  return request("POST", `${devChatBase(wsId, chatId)}/interrupt`);
}

/** 关掉节点上的 CLI 进程；会话仍在节点上，下一条指令自动续接。 */
export function devChatStop(wsId: string, chatId: string): Promise<{ state: DevChatState }> {
  return request("POST", `${devChatBase(wsId, chatId)}/stop`);
}

/** 归档会先关进程；取消归档后可以接着聊。 */
export function devChatArchive(wsId: string, chatId: string, archived: boolean): Promise<{ chat: DevChat }> {
  return request("POST", `${devChatBase(wsId, chatId)}/archive`, { archived });
}

/** 只删设备上的记录，节点上的会话不动。 */
export function devChatDelete(wsId: string, chatId: string): Promise<void> {
  return request("DELETE", devChatBase(wsId, chatId));
}

/** 在终端里接着这个会话聊的命令；还没有 session_id（第一轮之前）或工具不认时为 null。 */
export function devChatResumeCommand(chat: Pick<DevChat, "tool" | "via_gate" | "session_id">): string | null {
  if (chat.session_id === "") return null;
  let cmd: string;
  switch (chat.tool) {
    case "claude":
      cmd = `claude --resume ${chat.session_id}`;
      break;
    case "codex":
      cmd = `codex resume ${chat.session_id}`;
      break;
    case "grok":
      cmd = `grok --resume ${chat.session_id}`;
      break;
    default:
      return null;
  }
  return chat.via_gate ? `gate ${cmd}` : cmd;
}

/** 主 / 编排对话收件箱里待处理的项（按到达顺序）。别的对话 404。 */
export function devChatInbox(wsId: string, chatId: string): Promise<{ inbox: DevChatInboxItem[] }> {
  return request("GET", `${devChatBase(wsId, chatId)}/inbox`);
}

/** 撤回一条还没被取走的用户消息（连同附图）；已取走 409 inbox_item_gone。回收件箱此刻的待处理项。 */
export function devChatInboxWithdraw(wsId: string, chatId: string, itemId: number): Promise<{ inbox: DevChatInboxItem[] }> {
  return request("DELETE", `${devChatBase(wsId, chatId)}/inbox/${itemId}`);
}

/** 改写一条还没被取走的用户消息的正文（附图不变）；已取走 409 inbox_item_gone。回收件箱此刻的待处理项。 */
export function devChatInboxRewrite(wsId: string, chatId: string, itemId: number, text: string): Promise<{ inbox: DevChatInboxItem[] }> {
  return request("PATCH", `${devChatBase(wsId, chatId)}/inbox/${itemId}`, { text });
}

/** 重开主 / 编排对话的会话：关进程、清空原生会话 id，时间线保留，下一轮开新会话。别的对话 409 chat_role_fixed。 */
export function devChatReopen(wsId: string, chatId: string): Promise<{ chat: DevChat; state: DevChatState }> {
  return request("POST", `${devChatBase(wsId, chatId)}/reopen`);
}

// ---- 项目工作空间的任务编排（/admin/v1/workspaces/{id}/devtask）----
//
// 主对话收需求、写任务书，编排对话派任务、看验证结果作决定，执行对话在任务自己的 worktree 里干活，审查对话
// 对照任务书审 diff；机械步骤（worktree、检查命令、提交、合入推送）由设备上的编排内核执行。设计与契约见
// docs/firmware/devtask.md。任务面板只在工作空间页挂载期间按 revision 陪等（devTaskWait）。

/** 编排配置的角色：main / orchestrator / reviewer 各至多一份，executor 可多份。 */
export type DevTaskProfileRole = "main" | "orchestrator" | "executor" | "reviewer";

/** 一份编排配置：某个角色用哪个工具、怎么启动、什么模型与思考强度。 */
export interface DevTaskProfile {
  id: string;
  name: string;
  role: DevTaskProfileRole;
  tool: DevTool;
  via_gate: boolean;
  /** CLI 报的模型 id；空 = CLI 的缺省。 */
  model: string;
  /** 思考强度档位；空 = 模型的缺省档位。 */
  effort: string;
  /** 给编排对话看的：擅长什么、成本、何时用（执行配置用）。 */
  description: string;
  enabled: boolean;
  /** 执行配置的排列顺序（小的在前）。 */
  sort: number;
  created_at: string;
  updated_at: string;
}

/** 新建 / 改配置的请求体（改时 role 被忽略）。 */
export type DevTaskProfileInput = Pick<DevTaskProfile, "name" | "role" | "tool" | "via_gate" | "model" | "effort" | "description" | "enabled" | "sort">;

export type DevTaskPushPolicy = "auto" | "confirm";

/** 每个工作空间一份的编排设置。 */
export interface DevTaskSettings {
  /** worktree 建好后跑一次（如装依赖）；空 = 不跑。 */
  prepare_cmd: string;
  /** 每轮报告后在 worktree 里跑的检查命令（如 make test）；空 = 不跑。 */
  check_cmd: string;
  /** 检查命令的超时，10–7200 秒。 */
  check_timeout_sec: number;
  /** confirm：合入推送前要用户确认；auto：通过即合入推送。 */
  push_policy: DevTaskPushPolicy;
  /** 同时占并发名额（running / fixing / paused）的任务上限，1–8。 */
  max_running: number;
  /** 返修轮次上限，0–10；到了仍不过进 blocked。 */
  max_fix_rounds: number;
  updated_at: string;
}

export type DevTaskSettingsInput = Omit<DevTaskSettings, "updated_at">;

/** 设置的取值范围，与固件 internal/store 的校验一致。 */
export const DEV_TASK_MAX_RUNNING = 8;
export const DEV_TASK_MAX_FIX_ROUNDS = 10;
export const DEV_TASK_CHECK_TIMEOUT_MIN = 10;
export const DEV_TASK_CHECK_TIMEOUT_MAX = 7200;
export const DEV_TASK_PROFILE_NAME_MAX = 40;
export const DEV_TASK_PROFILE_DESC_MAX = 500;

/** 任务编排能不能跑：主 / 编排对话的 id（还没建时为空）与缺的配置（已本地化的人话）。 */
export interface DevTaskReadiness {
  main_chat_id: string;
  orchestrator_chat_id: string;
  missing: string[];
}

/** GET /devtask：就绪情况、设置、全部配置与能开对话的工具。取它时设备顺手按配置建好主 / 编排对话。 */
export interface DevTaskOverview {
  revision: number;
  readiness: DevTaskReadiness;
  settings: DevTaskSettings;
  /** 按 main、orchestrator、executor（按 sort）、reviewer 排。 */
  profiles: DevTaskProfile[];
  tools: DevChatTool[];
}

export type DevTaskBacklogKind = "feature" | "change" | "bugfix" | "question" | "chore";
export type DevTaskBacklogStatus = "collecting" | "ready" | "tasked" | "closed";

/** 需求池的一条（主对话经工具维护）。 */
export interface DevTaskBacklog {
  id: number;
  kind: DevTaskBacklogKind;
  status: DevTaskBacklogStatus;
  title: string;
  body: string;
  /** 来源消息。 */
  source: string;
  created_at: string;
  updated_at: string;
}

export type DevTaskKind = "feature" | "change" | "bugfix" | "research" | "chore";

export type DevTaskStatus =
  | "ready"
  | "queued"
  | "running"
  | "verifying"
  | "deciding"
  | "fixing"
  | "committing"
  | "approving"
  | "merging"
  | "blocked"
  | "paused"
  | "done"
  | "cancelled";

/** deciding 时等编排对话决定的是哪种决策包。 */
export type DevTaskDecision = "task_verified" | "task_failed" | "merge_conflict" | "push_failed";

/** 任务清单里的一项。 */
export interface DevTask {
  id: string;
  /** 空间内递增，界面显示 #seq。 */
  seq: number;
  kind: DevTaskKind;
  title: string;
  status: DevTaskStatus;
  /** status 为 deciding 时的决策包种类；其余为空。 */
  decision: DevTaskDecision | "";
  priority: number;
  depends_on: number[];
  backlog_ids: number[];
  profile_id: string;
  /** 执行配置的名称；配置已删或还没派时为空。 */
  profile_name: string;
  executor_chat_id: string;
  reviewer_chat_id: string;
  base_branch: string;
  branch: string;
  worktree: string;
  base_commit: string;
  head_commit: string;
  merge_commit: string;
  /** 已返修的轮次。 */
  rounds: number;
  approved: boolean;
  /** 阻塞 / 失败 / 取消的原因。 */
  reason: string;
  created_by: "main" | "user";
  created_at: string;
  updated_at: string;
  started_at: string | null;
  finished_at: string | null;
  /** 本轮检查是否通过；本轮还没检查为 null。 */
  checks_passed: boolean | null;
  /** 本轮审查结论（approve / reject / none / skipped）；本轮还没审查为空。 */
  verdict: DevTaskVerdict | "";
}

export type DevTaskVerdict = "approve" | "reject" | "none" | "skipped";

/** 执行者经 task_report 交的报告（没交时内核把末条回复当报告，inferred 为真）。 */
export interface DevTaskReport {
  round: number;
  summary: string;
  verification?: string;
  assumptions?: string;
  commit_message?: string;
  inferred?: boolean;
  at: string;
}

/** 检查命令的运行结果。 */
export interface DevTaskCommandResult {
  ran: boolean;
  exit_code: number;
  timed_out?: boolean;
  duration_ms: number;
  /** 输出尾段。 */
  output?: string;
  error?: string;
}

/** 确定性检查的结论。 */
export interface DevTaskChecks {
  round: number;
  /** research 型任务没有改动可查。 */
  skipped?: boolean;
  passed: boolean;
  /** diff 为空。 */
  empty?: boolean;
  files: string[] | null;
  added: number;
  deleted: number;
  out_of_scope?: string[];
  forbidden?: string[];
  command?: DevTaskCommandResult;
  /** 合入前 rebase 改变了基线后重跑的检查。 */
  rebased?: boolean;
  error?: string;
}

export interface DevTaskFinding {
  severity?: "blocker" | "major" | "minor";
  file?: string;
  line?: number;
  issue: string;
}

/** 审查结论：none = 审查者没给结论，skipped = 没有审查配置。 */
export interface DevTaskReview {
  round: number;
  verdict: DevTaskVerdict;
  summary: string;
  findings?: DevTaskFinding[];
  inferred?: boolean;
  at: string;
}

export type DevTaskActor = "main" | "orchestrator" | "executor" | "reviewer" | "user" | "kernel";

/** 任务时间线上的一条。 */
export interface DevTaskEvent {
  id: number;
  at: string;
  kind: string;
  actor: DevTaskActor;
  body: string;
  meta: Record<string, unknown> | null;
}

/** 任务详情：任务书、报告、检查、审查、事件时间线与它的执行 / 审查对话。 */
export interface DevTaskDetail extends DevTask {
  /** 六节 Markdown：背景、目标、验收标准、范围、禁区、已知假设。 */
  spec: string;
  scope: string[];
  forbidden: string[];
  /** 编排对话派任务时给执行者的补充说明。 */
  extra: string;
  /** 最近一次返修反馈。 */
  feedback: string;
  commit_message: string;
  report: DevTaskReport | null;
  checks: DevTaskChecks | null;
  review: DevTaskReview | null;
  events: DevTaskEvent[];
  chats: DevChat[];
}

/** 主 / 编排对话此刻的运行态（固定标签上的状态点）。 */
export interface DevTaskRoleChatState {
  id: string;
  status: DevChatStatus;
  engine: boolean;
}

/**
 * devTaskWait 的回包：revision 变了（或 25 秒到期）才回。inbox 是主 / 编排对话收件箱里待处理的条数，chats 是它们此刻的
 * 运行态（一轮开始取收件箱与一轮结束都会让 revision 变）；对话还没建时缺省。
 */
export interface DevTaskWaitPage {
  revision: number;
  tasks: DevTask[];
  backlog: DevTaskBacklog[];
  inbox: { main?: number; orchestrator?: number };
  chats?: { main?: DevTaskRoleChatState; orchestrator?: DevTaskRoleChatState };
}

function devTaskBase(wsId: string): string {
  return `/admin/v1/workspaces/${encodeURIComponent(wsId)}/devtask`;
}

export function devTaskOverview(wsId: string): Promise<DevTaskOverview> {
  return request("GET", devTaskBase(wsId));
}

export function devTaskSettings(wsId: string): Promise<{ settings: DevTaskSettings }> {
  return request("GET", `${devTaskBase(wsId)}/settings`);
}

/** 存编排设置；取值越界 400 invalid_input（message 说明哪一项）。 */
export function devTaskSaveSettings(wsId: string, settings: DevTaskSettingsInput): Promise<{ settings: DevTaskSettings }> {
  return request("PUT", `${devTaskBase(wsId)}/settings`, settings);
}

export function devTaskProfiles(wsId: string): Promise<{ profiles: DevTaskProfile[] }> {
  return request("GET", `${devTaskBase(wsId)}/profiles`);
}

/** 新建配置；main / orchestrator / reviewer 已有一份时 409 conflict。 */
export function devTaskCreateProfile(wsId: string, input: DevTaskProfileInput): Promise<{ profile: DevTaskProfile }> {
  return request("POST", `${devTaskBase(wsId)}/profiles`, input);
}

/** 改配置（整份覆盖，role 被忽略）。 */
export function devTaskUpdateProfile(wsId: string, profileId: string, input: DevTaskProfileInput): Promise<{ profile: DevTaskProfile }> {
  return request("PATCH", `${devTaskBase(wsId)}/profiles/${encodeURIComponent(profileId)}`, input);
}

export function devTaskDeleteProfile(wsId: string, profileId: string): Promise<void> {
  return request("DELETE", `${devTaskBase(wsId)}/profiles/${encodeURIComponent(profileId)}`);
}

/** 在工作节点上按工具与启动方式拉一次 CLI 读出可选模型（与对话里的模型选择同一来源），要 10–60 秒；失败 502 probe_failed。 */
export function devTaskProbeModels(wsId: string, tool: DevTool, viaGate: boolean): Promise<{ models: DevChatModel[] }> {
  return request("POST", `${devTaskBase(wsId)}/profiles/models`, { tool, via_gate: viaGate });
}

/** 需求池（含已关闭的）。 */
export function devTaskBacklog(wsId: string): Promise<{ backlog: DevTaskBacklog[] }> {
  return request("GET", `${devTaskBase(wsId)}/backlog`);
}

export function devTaskList(wsId: string): Promise<{ revision: number; tasks: DevTask[] }> {
  return request("GET", `${devTaskBase(wsId)}/tasks`);
}

export function devTaskGet(wsId: string, taskId: string, signal?: AbortSignal): Promise<{ task: DevTaskDetail }> {
  return request("GET", `${devTaskBase(wsId)}/tasks/${encodeURIComponent(taskId)}`, undefined, signal === undefined ? undefined : { signal });
}

/**
 * 陪等空间的 revision（任务、需求池、收件箱合一）变化，最多 25 秒；回任务清单、需求池与收件箱待处理数。
 * revision 与设备此刻的不同就立即回（revision 从 0 起只增，传 -1 即取一次全量）。
 */
export function devTaskWait(wsId: string, revision: number, signal?: AbortSignal): Promise<DevTaskWaitPage> {
  const qs = new URLSearchParams({ revision: String(revision) }).toString();
  return request("GET", `${devTaskBase(wsId)}/wait?${qs}`, undefined, signal === undefined ? undefined : { signal });
}

function devTaskAction(wsId: string, taskId: string, action: string, body?: unknown): Promise<{ task: DevTaskDetail }> {
  return request("POST", `${devTaskBase(wsId)}/tasks/${encodeURIComponent(taskId)}/${action}`, body);
}

/** 取消任务：worktree 与未提交的改动随之丢弃。已结束 409 invalid_transition。 */
export function devTaskCancel(wsId: string, taskId: string, reason = ""): Promise<{ task: DevTaskDetail }> {
  return devTaskAction(wsId, taskId, "cancel", reason === "" ? {} : { reason });
}

/** 批准合入推送（只在 approving）。 */
export function devTaskApprove(wsId: string, taskId: string): Promise<{ task: DevTaskDetail }> {
  return devTaskAction(wsId, taskId, "approve");
}

/** 重派 / 重试：执行失败、推送失败（deciding）或已阻塞的任务；可换一份执行配置。 */
export function devTaskRetry(wsId: string, taskId: string, profileId = ""): Promise<{ task: DevTaskDetail }> {
  return devTaskAction(wsId, taskId, "retry", profileId === "" ? {} : { profile_id: profileId });
}

/** 接管执行对话（running / fixing → paused）：内核不再驱动它，用户可以在执行对话里输入。 */
export function devTaskTakeover(wsId: string, taskId: string): Promise<{ task: DevTaskDetail }> {
  return devTaskAction(wsId, taskId, "takeover");
}

/** 交还执行对话（paused → 原状态）：内核向执行者索要报告，报告到了重新验证。 */
export function devTaskReturn(wsId: string, taskId: string): Promise<{ task: DevTaskDetail }> {
  return devTaskAction(wsId, taskId, "return");
}

/** 任务是否已结束（done / cancelled）。 */
export function devTaskTerminal(status: DevTaskStatus): boolean {
  return status === "done" || status === "cancelled";
}
