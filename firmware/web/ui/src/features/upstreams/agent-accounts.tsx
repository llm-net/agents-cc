// 开发工具订阅列：把已有的 Agent 订阅账号（Codex / Grok Build / Claude Code / Cursor /
// Antigravity）关联到这台设备。订阅凭据只留在设备里，不下发到任何人的电脑上。
//
// 同一种订阅可以录入多个账号，每个账号一张卡片、各持各的凭据；哪把 Key 用哪个账号在
// API密钥页的「可用订阅」里钉死。列头的「连接订阅」新建账号（对话框里选订阅类型）；
// 一个账号都没有的订阅种类画成一条虚线槽位，连接入口就长在槽上——扫一眼就知道各种里
// 哪几种还没接。卡片上的「重新登录 / 重新连接」只覆盖自己这一行的凭据，不新建账号。
//
// 卡片只有一条顶栏：左起品牌图标、订阅名 + 账号名 + 状态灯，下面一行小字是事实
// （默认或可见模型 / 最近刷新），右端是动作（自检、编辑外露，重新登录/停用/删除收进
// 「⋯」菜单；Claude 的两份凭据状态与「配置 Claude 凭据」也在菜单里）。上游账号标识收纳在「上游账号」
// 这个词后面，鼠标悬停或聚焦才展开——它只在排查时有用，平时不占版面。凭据过期时顶栏
// 下方加一条琥珀提示，修复入口直接长在那句话旁边；已停用压暗左侧、动作留亮，「启用」
// 就在动作组里。
//
// 各订阅按自己的官方授权方式接入：
//   Codex   授权码 + 人肉搬运回调 URL——授权完浏览器会停在一个**打不开的**
//           localhost:1455 页面上，不写清楚管理员会以为登录失败。
//   「打开授权页」旁边配一个「复制地址」：管理台常常开在没有 OpenAI / xAI 登录态的
//   浏览器里（或者另一台机器上），授权地址要搬到别处去打开，新标签页帮不上忙。
//   Grok    设备码流（RFC 8628）：显示 user_code，去浏览器批准，回来点「完成连接」。
//           **还没批准时服务端回 agent_login_pending，那不是失败**——留在原地提示
//           稍后再点，会话仍在。丢了这条分支，用户会以为连接失败。
//           设备不轮询，管理员的每一次点击就是一次尝试。
//   Claude  setup-token 用于模型调用；浏览器授权后粘回授权码，独立查询额度。
//   Cursor  API Key 粘贴：管理员在 cursor.com/dashboard 的 API Keys 页签发，粘给
//           设备封存。连接离线完成、不做联网验证（同 setup-token 纪律）；Key 是否
//           有效由「自检」（设备重新 exchange）与真实转发揭晓。
//   Antigravity  授权码 + PKCE，同 Codex 的人肉搬运回调 URL（localhost:51121），没有
//           auth.json 导入入口。换码后 Google 可能还在初始化账号项目：服务端回
//           agent_login_pending，留在原地、保留已粘贴的地址，提示稍后再点「完成连接」。
//           对话框顶部是醒目的条款风险说明，勾选「已了解」之前不给「开始连接」。

import { CircleHelp, Copy, ShieldAlert, TriangleAlert } from "lucide-react";
import { useState } from "react";
import { toast } from "sonner";

import { AgentProviderIcon } from "@/components/brand-icon";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Textarea } from "@/components/ui/textarea";
import * as api from "@/lib/api";
import { cn } from "@/lib/cn";
import { useConfirm } from "@/lib/confirm";
import { fmtTime, fmtTimeShort } from "@/lib/format";
import { t } from "@/lib/i18n";

import { accountName, hasDefaultModel, PROVIDERS, reconnectVerb, StatusPill, visibleModelSemantics } from "./agent-status";
import { ClaudeConnect, copyAuthorizeURL } from "./claude-connect";
import { AgentQuotaPanel } from "./agent-quota";
import { RowActionsMenu, type RowAction, type RowInfo } from "./row-actions";

const DEFAULT_PROVIDER: api.AgentProvider = "codex";

function SubscriptionHelpDialog({
  open,
  onOpenChange,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
}) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent closeOnOutsideClick className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{t("开发工具订阅说明")}</DialogTitle>
          <DialogDescription asChild>
            <div className="space-y-3 leading-relaxed">
              <p>
                {t("将已有的 Codex、Grok Build、Claude Code、Cursor 或 Antigravity 订阅接入设备后，获授权的成员可用自己的 API密钥，在对应的官方开发工具中使用这份订阅。订阅凭据只保存在设备中，不会下发给成员。")}
              </p>
              <p>
                {t("Antigravity 风险最高：Google 条款明文禁止用第三方软件访问 Antigravity，已有付费账号因此被停用的先例；接入前请阅读连接对话框里的条款风险说明。合规接入 Gemini 模型请在「API按量计费」页用 Gemini API Key。")}
              </p>
              <p>
                {t("多人共享或高频使用可能触发上游限流、风控、停用或其他账号处置；设备不能保证订阅持续可用，也不能规避上游限制。")}
              </p>
              <p className="text-foreground font-medium">
                {t("仅接入你有权管理和共享的订阅，并确保所有使用者遵守对应上游的订阅协议、账号规则、组织政策和使用限制。")}
              </p>
            </div>
          </DialogDescription>
        </DialogHeader>
        <DialogFooter showCloseButton />
      </DialogContent>
    </Dialog>
  );
}

// Antigravity 连接前的条款风险说明：整块警示框、逐条列出，不是可忽略的小字；勾选
// 「已了解」之后才放行「开始连接」。口径照 docs/firmware/dev-tools.md#使用范围与条款风险：
// 只声明 wire 兼容，不写成 Google 授权、不保证不封号。
function AntigravityRiskNotice({ ack, onAck }: { ack: boolean; onAck: (v: boolean) => void }): React.ReactElement {
  return (
    <section
      role="note"
      aria-labelledby="antigravity-risk-title"
      className="border-destructive/50 bg-destructive/5 flex flex-col gap-2 rounded-lg border p-3 text-sm"
    >
      <h3 id="antigravity-risk-title" className="text-destructive flex items-center gap-2 font-semibold">
        <ShieldAlert className="size-4 shrink-0" aria-hidden="true" />
        {t("条款风险：接入前请逐条阅读")}
      </h3>
      <ul className="list-disc space-y-1.5 pl-5 text-xs leading-relaxed">
        <li>
          {t("Google 在 Antigravity 附加服务条款与官方 FAQ 中明文禁止用第三方软件、工具或服务访问 Antigravity，违者的 Antigravity 账号可被暂停或终止。")}
        </li>
        <li>{t("已有付费账号因此被停用、请求直接返回 403 的先例。")}</li>
        <li>
          {t("本设备只转接官方 Antigravity CLI（agy），不做协议翻译；但凭据由第三方设备持有、以官方客户端身份访问未公开端点，仍落在该禁令的字面范围内。「一人一订阅」也不能免除这一风险。")}
        </li>
        <li>{t("这不代表 Google 的授权，设备不保证账号不被停用；设备不轮换账号、不伪装多台设备、不绕过风控。")}</li>
        <li className="font-medium">
          {t("合规的替代是 Gemini API Key：在「模型接入 → API按量计费」页添加 Gemini 平台。")}
        </li>
        <li>{t("Antigravity 可用地区不含中国大陆与港澳；Workspace 账号可能无法登录。")}</li>
      </ul>
      <label className="flex items-start gap-2 pt-1 text-xs font-medium">
        <Checkbox className="border-destructive/60 mt-0.5" checked={ack} onCheckedChange={(c) => onAck(c === true)} />
        <span>{t("我已了解上述风险，账号被停用的后果由我自行承担")}</span>
      </label>
    </section>
  );
}

// 订阅类型选择：等宽卡片网格（手机 3 列、桌面 5 列），名称不折行、不撑宽对话框。
// 单选语义用 radiogroup 表达；卡片下方一行是这种订阅已连接的账号数。
function ProviderPicker({
  active,
  countOf,
  onSelect,
}: {
  active: api.AgentProvider;
  countOf: (p: api.AgentProvider) => number;
  onSelect: (p: api.AgentProvider) => void;
}): React.ReactElement {
  return (
    <div className="flex flex-col gap-1.5">
      <span id="agent-provider-picker" className="text-sm font-medium">
        {t("订阅类型")}
      </span>
      <div role="radiogroup" aria-labelledby="agent-provider-picker" className="grid grid-cols-3 gap-2 sm:grid-cols-5">
        {PROVIDERS.map((p) => {
          const selected = p === active;
          const n = countOf(p);
          return (
            <button
              key={p}
              type="button"
              role="radio"
              aria-checked={selected}
              onClick={() => {
                if (!selected) onSelect(p);
              }}
              className={cn(
                "flex min-w-0 flex-col items-center gap-1 rounded-md border px-1.5 py-2 text-sm transition-colors",
                selected
                  ? "border-primary bg-primary/5 text-foreground ring-primary ring-1"
                  : "text-muted-foreground hover:bg-muted hover:text-foreground",
              )}
            >
              <AgentProviderIcon provider={p} />
              <span className="max-w-full truncate text-xs font-medium whitespace-nowrap sm:text-sm">{api.agentProviderLabel(p)}</span>
              <span className="flex items-center gap-1 text-xs">
                <span className={cn("inline-block size-1.5 rounded-full", n > 0 ? "bg-signal-ok" : "bg-muted-foreground/40")} />
                {n > 0 ? t("{n} 个账号", { n }) : t("未连接")}
              </span>
            </button>
          );
        })}
      </div>
    </div>
  );
}

// ---- 连接对话框 ----

function ConnectDialog({
  open,
  initialProvider,
  target,
  onOpenChange,
  accounts,
  onDone,
}: {
  open: boolean;
  /** 打开时预选的订阅类型：列头「连接订阅」与槽位给自己那家，卡片「重新登录/重新连接」给自己那家。 */
  initialProvider: api.AgentProvider;
  /** 非空 = 重新登录/重新连接这一个账号（凭据覆盖进它那一行）；空 = 新建账号。 */
  target: api.AgentAccount | null;
  onOpenChange: (o: boolean) => void;
  accounts: api.AgentAccount[];
  onDone: () => void;
}) {
  const [provider, setProvider] = useState<api.AgentProvider>(initialProvider);
  // 切到别的订阅类型就不再是重连那一个账号：目标只对它自己那家有效。
  const existing = target !== null && target.provider === provider ? target : undefined;
  const accountId = existing?.id ?? 0;
  const countOf = (p: api.AgentProvider) => accounts.filter((a) => a.provider === p).length;

  // 重连既有账号时名称与默认模型预填其现值（服务端「空即保持」口径）；新建时留空。
  // 切 provider 时重填。
  const [label, setLabel] = useState(existing?.label ?? "");
  const [model, setModel] = useState(existing?.default_model ?? "");
  const [error, setError] = useState<string | null>(null);

  // Codex / Grok 的第一步结果。
  const [start, setStart] = useState<api.AgentLoginStart | null>(null);
  const [starting, setStarting] = useState(false);
  const [callback, setCallback] = useState("");
  const [pending, setPending] = useState("");
  const [apiKey, setApiKey] = useState("");
  const [importText, setImportText] = useState("");
  const [busy, setBusy] = useState(false);
  // Antigravity：勾选「已了解条款风险」之前不给「开始连接」。
  const [riskAck, setRiskAck] = useState(false);

  function switchProvider(p: api.AgentProvider): void {
    setProvider(p);
    const ex = target !== null && target.provider === p ? target : undefined;
    setLabel(ex?.label ?? "");
    setModel(ex?.default_model ?? "");
    setError(null);
    setStart(null);
    setCallback("");
    setPending("");
    setApiKey("");
    setImportText("");
    setRiskAck(false);
  }

  function done(msg: string): void {
    setBusy(false);
    onOpenChange(false);
    toast(msg);
    onDone();
  }

  function beginLogin(p: api.OAuthAgentProvider): void {
    setStarting(true);
    setError(null);
    api.startAgentLogin(p).then(
      (res) => {
        setStarting(false);
        setStart(res);
      },
      (err: unknown) => {
        setStarting(false);
        setError(api.errorMessage(err));
      },
    );
  }

  // Codex 与 Antigravity 同一形态：粘回浏览器地址栏里那条打不开的回调地址。
  function completeCallback(p: "codex" | "antigravity"): void {
    const pasted = callback.trim();
    if (pasted === "") {
      setError(t("请先把浏览器地址栏里的整条地址粘贴进来"));
      return;
    }
    setError(null);
    setPending("");
    setBusy(true);
    // Antigravity 没有默认模型：服务端恒空，传空串。
    api.completeAgentLogin(p, pasted, label.trim(), p === "antigravity" ? "" : model.trim(), accountId).then(
      () => done(p === "antigravity" ? t("Antigravity 订阅已连接") : t("Codex 订阅已连接")),
      (err: unknown) => {
        setBusy(false);
        // Antigravity：Google 还在初始化账号项目，不是失败——会话与已粘贴的地址都保留，
        // 稍后再点一次「完成连接」即可，授权码不会重复兑换。
        if (p === "antigravity" && err instanceof api.ApiError && err.code === "agent_login_pending") {
          setPending(t("Google 正在为这个账号初始化 Antigravity 项目，请稍候片刻再点一次「完成连接」。授权会话仍然有效，不需要重新授权，也不要清空上面的地址。"));
          return;
        }
        setError(api.errorMessage(err));
      },
    );
  }

  function completeGrok(): void {
    setError(null);
    setPending("");
    setBusy(true);
    api.completeAgentLogin("grok", "", label.trim(), model.trim(), accountId).then(
      () => done(t("Grok Build 订阅已连接")),
      (err: unknown) => {
        setBusy(false);
        // **还没批准不是失败**：留在原地，提示稍后再点，会话仍在。
        if (err instanceof api.ApiError && err.code === "agent_login_pending") {
          setPending(api.errorMessage(err));
          return;
        }
        setError(api.errorMessage(err));
      },
    );
  }


  function submitCursor(): void {
    const value = apiKey.trim();
    if (value === "") {
      setError(t("请先粘贴 Cursor API Key"));
      return;
    }
    setError(null);
    setBusy(true);
    api.connectCursorAPIKey(value, label.trim(), accountId).then(
      () => {
        setApiKey("");
        done(t("Cursor 订阅已连接"));
      },
      (err: unknown) => {
        setBusy(false);
        setError(api.errorMessage(err));
      },
    );
  }

  function submitImport(): void {
    const value = importText.trim();
    if (value === "") {
      setError(t("请先粘贴 auth.json 的完整内容"));
      return;
    }
    setError(null);
    setBusy(true);
    api.importAgentAuth(provider as api.ImportAgentProvider, value, label.trim(), model.trim(), accountId).then(
      () => done(t("{provider} 订阅已连接", { provider: api.agentProviderLabel(provider) })),
      (err: unknown) => {
        setBusy(false);
        setError(api.errorMessage(err));
      },
    );
  }

  const secure = window.location.protocol === "https:";
  const redirect = start?.redirect_uri ?? "";
  const verifyURL = start?.verification_uri_complete ?? start?.verification_uri ?? "#";

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>
            {existing === undefined
              ? t("连接 Agent 订阅")
              : t("{verb} — {account}", { verb: reconnectVerb(existing.provider), account: accountName(existing) })}
          </DialogTitle>
          <DialogDescription>
            {existing === undefined
              ? t("新建一个订阅账号。同一种订阅可以录入多个账号，成员的 API密钥各自固定使用其中一个。")
              : t("凭据只覆盖进这一个账号，不新建账号；钉着它的 API密钥继续用它。")}
          </DialogDescription>
        </DialogHeader>
        {existing === undefined ? (
          <ProviderPicker active={provider} countOf={countOf} onSelect={switchProvider} />
        ) : null}
        <div className="flex flex-col gap-3">
          <div className="flex flex-col gap-1.5">
            <Label>
              {t("名称")}
              <span className="text-muted-foreground ml-1 text-xs font-normal">{t("本页与 API密钥页显示")}</span>
            </Label>
            <Input
              value={label}
              maxLength={api.LabelMaxLen}
              placeholder={t("给这个账号起个名字，可留空；多个账号时靠它分辨")}
              autoComplete="off"
              onChange={(e) => setLabel(e.target.value)}
            />
          </div>
          {provider === "cursor" ? (
            <p className="text-muted-foreground text-xs">
              {t("Cursor 的可用模型由 cursor-agent 经订阅面自行发现并保存选择，设备不维护默认模型或可见模型清单。")}
            </p>
          ) : provider === "antigravity" ? (
            <p className="text-muted-foreground text-xs">
              {t("Antigravity 的可用模型由设备每次向 Google 现查，成员在 agy 里用 --model 或 /model 选择，设备不设默认模型。")}
            </p>
          ) : (
            <div className="flex flex-col gap-1.5">
              {/* 同一个 default_model 字段两种语义：codex/grok 是写进成员 CLI 的默认
                  模型，claude 是「对成员可见的模型」（收窄模型发现）。 */}
              <Label>
                {visibleModelSemantics(provider) ? t("对成员可见的模型") : t("默认模型")}
                <span className="text-muted-foreground ml-1 text-xs font-normal">
                  {visibleModelSemantics(provider) ? t("留空 = 不收窄") : t("写进成员的 CLI 配置")}
                </span>
              </Label>
              <Input
                value={model}
                maxLength={api.CatalogNameMaxLen}
                placeholder={
                  provider === "claude" ? t("例如 claude-fable-5，可留空") : t("例如 gpt-5-codex / grok-4.5，可留空")
                }
                autoComplete="off"
                spellCheck={false}
                onChange={(e) => setModel(e.target.value)}
              />
            </div>
          )}
        </div>

        {provider === "claude" ? (
          <ClaudeConnect label={label} model={model} secure={secure} account={existing} onDone={() => done(t("Claude 凭据已保存"))} />
        ) : provider === "cursor" ? (
          <div className="flex flex-col gap-2">
            <h3 className="text-sm font-medium">{t("在 Cursor Dashboard 签发 API Key")}</h3>
            <p className="text-muted-foreground text-xs">
              {t(
                "用你的 Cursor 订阅账号登录 cursor.com/dashboard，在 API Keys 页新建一把 API Key。设备只封存这把 Key，不索取账号密码，也不仿造登录流程；连接离线完成、不做联网验证，Key 是否有效由「自检」与真实转发揭晓。",
              )}
            </p>
            {secure ? (
              <p className="text-muted-foreground text-xs">
                {t("把生成的整串 Key 粘贴到下面。提交后由设备密钥封存，不会在响应、界面、日志或成员接入脚本里回显。")}
              </p>
            ) : (
              <p className="text-signal-alert text-xs">
                {t(
                  "当前管理页使用明文 HTTP，API Key 可能在链路上被截获。建议改用系统信任的 HTTPS 地址；如由反向代理提供 HTTPS，可在代理处终止 TLS 后以 HTTP 回源设备。",
                )}
              </p>
            )}
            <div className="flex flex-col gap-1.5">
              <Label htmlFor="cursor-key">API Key</Label>
              <Input
                id="cursor-key"
                type="password"
                value={apiKey}
                autoComplete="off"
                spellCheck={false}
                placeholder={t("粘贴 Cursor Dashboard 生成的 API Key")}
                onChange={(e) => setApiKey(e.target.value)}
              />
            </div>
            <div>
              <Button disabled={busy} onClick={submitCursor}>
                {t("连接并封存")}
              </Button>
            </div>
          </div>
        ) : (
          <>
            {provider === "antigravity" ? <AntigravityRiskNotice ack={riskAck} onAck={setRiskAck} /> : null}
            <div className="flex flex-col gap-2">
              <h3 className="text-sm font-medium">
                {provider === "antigravity" ? t("用浏览器登录 Google 账号") : t("用浏览器登录（推荐）")}
              </h3>
              <p className="text-muted-foreground text-xs">
                {provider === "grok"
                  ? t("点「开始连接」拿到一串授权码，在浏览器里登录 xAI 并批准它。")
                  : provider === "antigravity"
                    ? t("点「开始连接」拿到授权链接，在浏览器里用 Antigravity 订阅所在的 Google 账号登录并授权。")
                    : t("点「开始连接」拿到授权链接，在浏览器里完成 OpenAI 登录与授权。")}
              </p>
              <div>
                <Button
                  disabled={starting || (provider === "antigravity" && !riskAck)}
                  onClick={() => beginLogin(provider as api.OAuthAgentProvider)}
                >
                  {start === null ? t("开始连接") : t("重新开始连接")}
                </Button>
              </div>
              {start === null ? null : provider === "grok" ? (
                <>
                  <p className="text-muted-foreground text-xs">
                    {t("在浏览器里打开授权页，登录 xAI 后核对并批准下面这串代码，然后回到本页点「完成连接」。")}
                  </p>
                  <div className="flex items-center gap-3 rounded-md border p-3">
                    <span className="text-muted-foreground text-xs">{t("授权码")}</span>
                    <code className="font-mono text-lg tracking-widest">{start.user_code ?? ""}</code>
                  </div>
                  <div className="flex flex-wrap items-center gap-2">
                    <Button asChild>
                      <a href={verifyURL} target="_blank" rel="noopener noreferrer" title={t("在新标签页打开 xAI 授权页")}>
                        {t("打开授权页")}
                      </a>
                    </Button>
                    <Button type="button" variant="outline" onClick={() => copyAuthorizeURL(verifyURL)}>
                      <Copy />
                      {t("复制地址")}
                    </Button>
                  </div>
                  <p className="text-muted-foreground text-xs">
                    {t("授权码 {n} 分钟内有效，超时请重新点「开始连接」。", { n: Math.round(start.expires_in / 60) })}
                  </p>
                  <div>
                    <Button disabled={busy} onClick={completeGrok}>
                      {t("完成连接")}
                    </Button>
                  </div>
                  {/* 还没批准：留在原地，会话仍在——这不是错误提示。 */}
                  {pending === "" ? null : <p className="text-muted-foreground text-xs">{pending}</p>}
                </>
              ) : (
                <>
                  <p className="text-signal-alert text-xs">
                    {t(
                      "授权完成后，浏览器会跳到一个打不开的页面（地址以 {redirect} 开头）——这是正常的，本设备并不监听那个地址。请把浏览器地址栏里的整条地址复制下来，粘贴到下面的框里。",
                      { redirect },
                    )}
                  </p>
                  <div className="flex flex-wrap items-center gap-2">
                    <Button asChild>
                      <a
                        href={start.authorize_url ?? "#"}
                        target="_blank"
                        rel="noopener noreferrer"
                        title={provider === "antigravity" ? t("在新标签页打开 Google 授权页") : t("在新标签页打开 OpenAI 授权页")}
                      >
                        {t("打开授权页")}
                      </a>
                    </Button>
                    <Button type="button" variant="outline" onClick={() => copyAuthorizeURL(start.authorize_url ?? "")}>
                      <Copy />
                      {t("复制地址")}
                    </Button>
                  </div>
                  <p className="text-muted-foreground text-xs">
                    {t(
                      "授权链接 {n} 分钟内有效，超时请重新点「开始连接」。地址栏那条 URL 里带着一次性授权码，除本页外不要发给任何人。",
                      { n: Math.round(start.expires_in / 60) },
                    )}
                  </p>
                  <div className="flex flex-col gap-1.5">
                    <Label htmlFor="codex-cb">{t("粘贴回调地址")}</Label>
                    <Textarea
                      id="codex-cb"
                      rows={3}
                      value={callback}
                      spellCheck={false}
                      placeholder={`${redirect}?code=...&state=...`}
                      onChange={(e) => setCallback(e.target.value)}
                    />
                  </div>
                  <div>
                    <Button disabled={busy} onClick={() => completeCallback(provider === "antigravity" ? "antigravity" : "codex")}>
                      {t("完成连接")}
                    </Button>
                  </div>
                  {/* Antigravity 项目初始化中：留在原地，会话与已粘贴的地址都在——这不是错误提示。 */}
                  {pending === "" ? null : <p className="text-muted-foreground text-xs">{pending}</p>}
                </>
              )}
            </div>

            {/* 兜底：粘贴在别处登录得到的 auth.json（Antigravity 没有这个入口）。 */}
            {provider === "antigravity" ? null : (
              <div className="flex flex-col gap-2 border-t pt-3">
                <h3 className="text-sm font-medium">{t("或粘贴已有的 auth.json")}</h3>
                <p className="text-muted-foreground text-xs">
                  {provider === "grok"
                    ? t("在别处登录过 Grok Build 的话，把 ~/.grok/auth.json 的完整内容粘进来。")
                    : t("在别处登录过 Codex 的话，把 ~/.codex/auth.json 的完整内容粘进来。")}
                </p>
                <Textarea
                  rows={3}
                  value={importText}
                  spellCheck={false}
                  placeholder='{"tokens":{...}}'
                  onChange={(e) => setImportText(e.target.value)}
                />
                <div>
                  <Button variant="outline" disabled={busy} onClick={submitImport}>
                    {t("导入并封存")}
                  </Button>
                </div>
              </div>
            )}
          </>
        )}

        {error === null ? null : (
          <p role="alert" className="text-destructive text-sm">
            {error}
          </p>
        )}
        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)}>
            {t("关闭")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

// ---- 编辑 ----

function EditAgentDialog({
  target,
  onClose,
  onSaved,
}: {
  target: api.AgentAccount | null;
  onClose: () => void;
  onSaved: () => void;
}) {
  const [label, setLabel] = useState(target?.label ?? "");
  const [model, setModel] = useState(target?.default_model ?? "");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  if (target === null) return <Dialog open={false} onOpenChange={() => undefined} />;
  const a = target;

  function submit(ev: React.FormEvent): void {
    ev.preventDefault();
    const patch: api.AgentAccountPatch = {};
    if (label.trim() !== a.label) patch.label = label.trim();
    if (hasDefaultModel(a.provider) && model.trim() !== a.default_model) {
      patch.default_model = model.trim();
    }
    if (Object.keys(patch).length === 0) {
      onClose();
      toast(t("未做任何修改"));
      return;
    }
    setError(null);
    setBusy(true);
    api.updateAgentAccount(a.id, patch).then(
      () => {
        setBusy(false);
        onClose();
        toast(t("订阅已更新"));
        onSaved();
      },
      (err: unknown) => {
        setBusy(false);
        setError(api.errorMessage(err));
      },
    );
  }

  return (
    <Dialog
      open
      onOpenChange={(o) => {
        if (!o) onClose();
      }}
    >
      <DialogContent>
        <form className="flex flex-col gap-4" onSubmit={submit}>
          <DialogHeader>
            <DialogTitle>{t("编辑账号 — {provider} · {account}", { provider: api.agentProviderLabel(a.provider), account: accountName(a) })}</DialogTitle>
          </DialogHeader>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="ag-label">{t("名称")}</Label>
            <Input
              id="ag-label"
              autoFocus
              value={label}
              maxLength={api.LabelMaxLen}
              placeholder={t("本页与 API密钥页的账号选择里显示，可留空")}
              autoComplete="off"
              onChange={(e) => setLabel(e.target.value)}
            />
          </div>
          {!hasDefaultModel(a.provider) ? null : (
            <div className="flex flex-col gap-1.5">
              <Label htmlFor="ag-model">{visibleModelSemantics(a.provider) ? t("对成员可见的模型") : t("默认模型")}</Label>
              <Input
                id="ag-model"
                value={model}
                maxLength={api.CatalogNameMaxLen}
                placeholder={visibleModelSemantics(a.provider) ? t("留空 = 不收窄") : t("写进成员的 CLI 配置，可留空")}
                autoComplete="off"
                spellCheck={false}
                onChange={(e) => setModel(e.target.value)}
              />
            </div>
          )}
          {error === null ? null : (
            <p role="alert" className="text-destructive text-sm">
              {error}
            </p>
          )}
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose}>
              {t("取消")}
            </Button>
            <Button type="submit" disabled={busy}>
              {t("保存")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

// ---- 卡片 ----

// 一种订阅的连接方式，写在没连上的槽位上：管理员点「连接订阅」之前就知道要准备什么。
function connectMethod(p: api.AgentProvider): string {
  switch (p) {
    case "codex":
      return t("浏览器授权 OpenAI 账号");
    case "grok":
      return t("浏览器授权 xAI 账号");
    case "claude":
      return t("setup-token 用于调用，OAuth 授权用于查询额度");
    case "cursor":
      return t("粘贴 Cursor API Key");
    case "antigravity":
      return t("浏览器授权 Google 账号");
  }
}

// 没连上的槽位：虚线框 + 压暗的品牌图标，连接入口就在槽上。
function ProviderSlot({
  provider,
  onConnect,
}: {
  provider: api.AgentProvider;
  onConnect: () => void;
}): React.ReactElement {
  return (
    <div className="flex items-center gap-3 rounded-xl border border-dashed px-4 py-3">
      <span className="opacity-60 grayscale">
        <AgentProviderIcon provider={provider} size="list" />
      </span>
      <div className="min-w-0 flex-1">
        <div className="text-sm leading-5 font-medium">{api.agentProviderLabel(provider)}</div>
        <div className="text-muted-foreground truncate text-xs leading-4">
          {t("未连接 · {method}", { method: connectMethod(provider) })}
        </div>
      </div>
      <Button size="sm" variant="outline" onClick={onConnect}>
        {t("连接订阅")}
      </Button>
    </div>
  );
}

function AgentCard({
  a,
  onEdit,
  onReconnect,
  reload,
}: {
  a: api.AgentAccount;
  onEdit: () => void;
  onReconnect: () => void;
  reload: () => void;
}): React.ReactElement {
  const confirm = useConfirm();
  const [checking, setChecking] = useState(false);
  const disabled = a.status === "disabled";
  const expired = a.status === "auth_expired";

  async function selfCheck(): Promise<void> {
    setChecking(true);
    try {
      await api.refreshAgentAccount(a.id);
      toast(t("自检完成"));
    } catch (err) {
      toast.error(api.errorMessage(err));
    }
    setChecking(false);
    reload();
  }

  async function toggle(): Promise<void> {
    try {
      await api.updateAgentAccount(a.id, { disabled: !disabled });
      toast(disabled ? t("订阅已启用") : t("订阅已停用"));
    } catch (err) {
      toast.error(api.errorMessage(err));
    }
    reload();
  }

  async function remove(): Promise<void> {
    const ok = await confirm({
      title: t("删除账号"),
      body: (
        <>
          <p>{t("确定删除 {provider} 账号「{account}」？", { provider: api.agentProviderLabel(a.provider), account: accountName(a) })}</p>
          <p className="text-destructive">{t("封存的订阅凭据一并销毁；钉着它的 API密钥失去该订阅的授权，成员经它转发的调用立即失败。")}</p>
        </>
      ),
      confirmText: t("确定删除"),
      danger: true,
    });
    if (!ok) return;
    try {
      await api.deleteAgentAccount(a.id);
      toast(t("订阅已删除"));
    } catch (err) {
      toast.error(api.errorMessage(err));
    }
    reload();
  }

  // 标题行只放订阅种类与账号名，按钮只留「编辑」与「⋯」：窄列里账号名是区分同种
  // 多个账号的唯一依据，不能被按钮挤没。第二行是状态灯与读数，读数之间不画点号
  // （换行时点号会悬在行尾），靠「浅色标签 + 深色值」分隔。
  const meta: { key: string; label: string; value: React.ReactNode }[] = [];
  if (hasDefaultModel(a.provider)) {
    // Claude 这格读作「对成员可见的模型」：未设 = 不收窄 = 成员看得到全部。
    const visible = visibleModelSemantics(a.provider);
    meta.push({
      key: "model",
      label: visible ? t("可见模型") : t("默认模型"),
      value:
        a.default_model === "" ? (
          visible ? t("全部") : t("未设")
        ) : (
          <code className="font-mono" title={a.default_model}>
            {a.default_model}
          </code>
        ),
    });
  }
  // Claude 只在配了 OAuth 时有「续期」可言（setup-token 是固定凭据，两份凭据的状态在
  // 「⋯」菜单里）；Cursor 走常规时间戳，读作最近一次凭据自检/换发成功的时刻。
  if (a.provider !== "claude" || a.quota_oauth_configured) {
    meta.push({
      key: "refresh",
      label: a.provider === "claude" ? t("额度授权最近续期") : t("最近刷新"),
      value:
        a.last_refresh_at === null ? (
          t("从未刷新")
        ) : (
          <time dateTime={a.last_refresh_at} title={fmtTime(a.last_refresh_at)} className="tabular-nums">
            {fmtTimeShort(a.last_refresh_at)}
          </time>
        ),
    });
  }

  // 低频事实收进「⋯」菜单顶部：上游账号标识（codex / grok / antigravity 的连接流才存，
  // antigravity 是 Google 邮箱）与 Claude
  // 两份凭据的状态。「配置 Claude 凭据」覆盖 setup-token 与 OAuth 两条流，所以它替代
  // 「重新连接」常驻菜单。
  const info: RowInfo[] = [];
  if (a.provider === "codex" || a.provider === "grok" || a.provider === "antigravity") {
    info.push({
      label: t("上游账号"),
      value: a.account_id === "" ? t("未知") : <code className="font-mono break-all">{a.account_id}</code>,
    });
  }
  if (a.provider === "claude") {
    info.push({
      label: t("模型调用"),
      value: a.setup_token_configured ? (expired ? t("setup-token 已失效") : t("setup-token 已配置")) : t("待配置 setup-token"),
    });
    info.push({
      label: t("额度授权"),
      value: a.quota_oauth_configured ? (a.quota_oauth_expired ? t("需重新授权") : t("已授权")) : t("未授权"),
    });
  }

  // 凭据过期时修复入口已经长在琥珀提示上，菜单里不再重复；也先不提供启停——先修凭据。
  // cursor 的「重新连接」打开粘贴 API Key 的连接流（它没有 login/start 可走）。
  // 自检是低频的排障动作，与重连、启停、删除一起收在菜单里；Claude 的自检只查额度授权，
  // 没配 OAuth 时无可自检。
  const menu: RowAction[] = [];
  if (a.provider !== "claude" || a.quota_oauth_configured) {
    menu.push({
      label: checking ? t("自检中…") : a.provider === "claude" ? t("额度授权自检") : t("自检"),
      disabled: checking,
      onSelect: () => void selfCheck(),
    });
  }
  if (a.provider === "claude") menu.push({ label: t("配置 Claude 凭据"), onSelect: onReconnect });
  else if (!expired) menu.push({ label: reconnectVerb(a.provider), onSelect: onReconnect });
  if (!expired && !disabled) menu.push({ label: t("停用订阅"), onSelect: () => void toggle() });
  menu.push({ label: t("删除订阅"), destructive: true, onSelect: () => void remove() });

  const name = accountName(a);
  return (
    <article
      className={cn("bg-card overflow-hidden rounded-xl border shadow-xs", expired && "border-signal-alert/60")}
    >
      <div className="flex items-start gap-3 px-4 py-3">
        <div className={cn("flex min-w-0 flex-1 items-start gap-3", disabled && "opacity-60")}>
          <AgentProviderIcon provider={a.provider} size="list" />
          <div className="min-w-0 flex-1">
            <div className="flex min-w-0 items-baseline gap-2">
              <h3 className="shrink-0 text-sm leading-5 font-semibold">{api.agentProviderLabel(a.provider)}</h3>
              <span className="text-muted-foreground min-w-0 truncate text-xs leading-5" title={name}>
                {name}
              </span>
            </div>
            <div className="mt-1 flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 text-[11px] leading-4">
              <StatusPill a={a} />
              {meta.map((m) => (
                <span key={m.key} className="flex min-w-0 max-w-full items-baseline gap-1">
                  <span className="text-muted-foreground shrink-0">{m.label}</span>
                  <span className="text-foreground/80 min-w-0 truncate">{m.value}</span>
                </span>
              ))}
            </div>
          </div>
        </div>
        <div className="flex shrink-0 items-center gap-1.5">
          {disabled ? (
            <Button size="xs" variant="outline" onClick={() => void toggle()}>
              {t("启用")}
            </Button>
          ) : null}
          <Button size="xs" variant="outline" onClick={onEdit}>
            {t("编辑")}
          </Button>
          <RowActionsMenu label={t("账号 {account} 的更多操作", { account: name })} actions={menu} info={info} />
        </div>
      </div>
      {expired ? (
        <div className="bg-signal-alert/10 flex flex-wrap items-center gap-2 border-t px-4 py-2 text-xs">
          <TriangleAlert className="text-signal-alert size-3.5 shrink-0" aria-hidden="true" />
          <span className="min-w-0 flex-1">{t("凭据已失效，成员经这份订阅的调用会失败。")}</span>
          <Button size="xs" onClick={onReconnect}>
            {reconnectVerb(a.provider)}
          </Button>
        </div>
      ) : null}
      {/* 非 Claude 的失效卡：琥珀提示已说明调用会失败，额度区不再补一句「已暂停」。 */}
      {expired && a.provider !== "claude" ? null : <AgentQuotaPanel account={a} reload={reload} />}
    </article>
  );
}

// ---- 列 ----

// 渲染成 Fragment：列头与卡片列表是页面网格的两个直接子节点（页面把两列的列头钉在
// 同一网格行上，两列的卡片顶因此对齐），对话框都是 Portal、不占格。
export function AgentAccountsColumn({
  accounts,
  reload,
  tiled = false,
}: {
  accounts: api.AgentAccount[];
  reload: () => void;
  /** 右列「模型」收起时为 true：本列吃掉整宽，卡片按可用宽度两三列平铺，而不是一根长条。 */
  tiled?: boolean;
}): React.ReactElement {
  // null = 关闭；有值 = 打开且预选这一家：列头「连接订阅」与槽位新建账号（target 为空），
  // 卡片「重新登录 / 重新连接」覆盖自己那一行（target 为该账号）。
  const [connecting, setConnecting] = useState<{ provider: api.AgentProvider; target: api.AgentAccount | null } | null>(null);
  const [editing, setEditing] = useState<api.AgentAccount | null>(null);
  const [helpOpen, setHelpOpen] = useState(false);

  // 已有的账号按 PROVIDERS 顺序、同种订阅按 id 排前面，一个账号都没有的订阅种类以
  // 虚线槽位跟在后面：整张卡片是「在用的」，虚线槽位是「还没接的」，两段各自连续。
  const connected = PROVIDERS.flatMap((p) => accounts.filter((a) => a.provider === p));
  const vacant = PROVIDERS.filter((p) => !accounts.some((a) => a.provider === p));

  return (
    <>
      <div className="flex flex-col gap-1 lg:col-start-1 lg:row-start-1">
        <div className="flex min-h-8 flex-wrap items-center gap-2">
          <h2 className="text-base font-semibold">{t("订阅账号")}</h2>
          <Badge variant="secondary" title={t("共 {n} 个订阅账号", { n: connected.length })}>
            {connected.length}
          </Badge>
          <Button variant="ghost" size="xs" className="text-muted-foreground" onClick={() => setHelpOpen(true)}>
            <CircleHelp />
            {t("说明")}
          </Button>
          <Button size="xs" variant="outline" className="ml-auto" onClick={() => setConnecting({ provider: DEFAULT_PROVIDER, target: null })}>
            {t("连接订阅")}
          </Button>
        </div>
        <p className="text-muted-foreground text-xs">
          {t("每种订阅可录入多个账号；凭据只封存在设备里，成员的 API密钥各自固定使用其中一个账号（在「API密钥 → 可用订阅」里指定）。")}
        </p>
      </div>
      <div
        className={cn(
          "lg:col-start-1 lg:row-start-2",
          // 平铺用多栏流式排布而不是网格：卡片高矮差很多（额度窗口 0～6 条），网格按行
          // 对齐会在矮卡下面留大块空白；多栏里卡片按列依次往下接，列内不留洞。
          tiled
            ? "columns-1 gap-3 md:columns-2 2xl:columns-3 [&>*]:mb-3 [&>*]:break-inside-avoid"
            : "flex flex-col gap-3",
        )}
      >
        {connected.map((a) => (
          <AgentCard
            key={a.id}
            a={a}
            reload={reload}
            onEdit={() => setEditing(a)}
            onReconnect={() => setConnecting({ provider: a.provider, target: a })}
          />
        ))}
        {vacant.map((p) => (
          <ProviderSlot key={p} provider={p} onConnect={() => setConnecting({ provider: p, target: null })} />
        ))}
      </div>

      <SubscriptionHelpDialog open={helpOpen} onOpenChange={setHelpOpen} />

      <ConnectDialog
        key={`connect-${connecting === null ? "closed" : `${connecting.provider}-${connecting.target?.id ?? "new"}`}`}
        open={connecting !== null}
        initialProvider={connecting?.provider ?? DEFAULT_PROVIDER}
        target={connecting?.target ?? null}
        onOpenChange={(o) => {
          if (!o) setConnecting(null);
        }}
        accounts={accounts}
        onDone={reload}
      />
      <EditAgentDialog
        key={`ea-${editing?.id ?? "none"}`}
        target={editing}
        onClose={() => setEditing(null)}
        onSaved={reload}
      />
    </>
  );
}
