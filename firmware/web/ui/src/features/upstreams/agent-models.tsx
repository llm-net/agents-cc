// 订阅模型列：「开发工具订阅」页的右列，一张按订阅分组的目录价表。
//
// 模型和价格由目录数据定义，连接订阅后自动显示。共享目录行由服务端收敛器维护，
// Cursor 直接读取平台目录。整列只读，不提供添加、修改或删除价格的动作。
//
// 分组顺序与左列订阅卡同一份 PROVIDERS；组行右端是该订阅每个账号此刻的状态灯（与左列
// 同一个件，多账号时逐个列出并带名字）：型号能不能被成员调到，先看它钉的那个账号通
// 不通。默认模型 / 对成员可见的模型在行上打标，读数与左列卡片同源
// （account.default_model，多账号时标出是哪几个账号设的）。Cursor 的计价清单单独从
// 平台目录读取并放进同一张表，可用模型仍由 cursor-agent 经订阅面自行发现。Antigravity
// 的可用模型由设备向 Google 现查：额度同步顺带带回各账号的可选型号（account.quota.models，
// 各思考档位已按基础名归并成一行、档位列在行上），与目录 agents 段的条目按名合并；目录里
// 没有的型号没有价目，挂「未定价」。
//
// 状态徽章只标「需要操作者处理的状态」：已禁用、未定价。正常态不标。
//
// 整列可以收起：收起后只剩一根窄轨（大屏竖排、小屏一条横杠）写着「模型 · N」和展开
// 入口，左列订阅卡吃掉整宽平铺。开合状态由页面持有，本列只画两种形态。

import { PanelRightClose, PanelRightOpen } from "lucide-react";
import { Fragment } from "react";

import { AgentProviderIcon } from "@/components/brand-icon";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import * as api from "@/lib/api";
import { cn } from "@/lib/cn";
import { t } from "@/lib/i18n";

import { accountName, hasDefaultModel, PROVIDERS, StatusPill, visibleModelSemantics } from "./agent-status";
import { agentPricingModel } from "./domain";

type PricingModel = Pick<api.Model, "name" | "pricing" | "disabled"> & {
  /** 上游显示名（仅 Antigravity 现查型号）。 */
  label?: string;
  /** 思考档位（仅 Antigravity 现查型号）；空串 = 不带后缀的型号本身。 */
  efforts?: string[];
  /** true = 只来自账号现查、目录里没有这个型号。 */
  live?: boolean;
};

interface Group {
  provider: api.AgentProvider;
  accounts: api.AgentAccount[];
  models: PricingModel[];
}

const headCell = "text-muted-foreground h-9 text-xs font-medium";

function ModelLine({
  m,
  provider,
  accounts,
  fields,
}: {
  m: PricingModel;
  provider: api.AgentProvider;
  accounts: api.AgentAccount[];
  fields: api.PricingField[];
}): React.ReactElement {
  const pricing = m.pricing ?? {};
  const priced = fields.some((f) => pricing[f.name] !== undefined);
  // 与左列卡片上的「默认模型 / 可见模型」同一份读数；名字对得上才打标，多账号时
  // 标出是哪几个账号设的。
  const markedBy = !hasDefaultModel(provider) ? [] : accounts.filter((a) => a.default_model !== "" && a.default_model === m.name);
  const markedNames = markedBy.map(accountName).join(" / ");
  return (
    <TableRow className={cn(m.disabled && "opacity-60")}>
      <TableCell className="pl-4">
        <div className="flex flex-wrap items-center gap-2">
          <code className="font-mono text-[13px] leading-5" title={m.label ?? m.name}>
            {m.name}
          </code>
          {m.efforts?.map((e) => (
            <Badge
              key={e}
              variant="outline"
              className="text-muted-foreground font-mono font-normal"
              title={e === "" ? m.name : `${m.name}-${e}`}
            >
              {e === "" ? t("标准") : e}
            </Badge>
          ))}
          {markedBy.length > 0 ? (
            <Badge
              variant="secondary"
              title={
                visibleModelSemantics(provider)
                  ? t("对成员可见的模型：钉着这些账号的成员，Claude Code 只看得到它 — {accounts}", { accounts: markedNames })
                  : t("写进成员 CLI 配置的默认模型 — {accounts}", { accounts: markedNames })
              }
            >
              {visibleModelSemantics(provider) ? t("成员可见") : t("默认")}
              {accounts.length > 1 ? ` · ${markedNames}` : ""}
            </Badge>
          ) : null}
          {m.disabled ? <Badge variant="secondary">{t("已禁用")}</Badge> : null}
          {priced ? null : (
            // 未定价的模型照常转发，但每一次调用都记 0 元，账上看不出这台设备在替谁花钱
            // ——这是需要操作者处理的状态，用警示色而非熄灭色。
            <Badge
              variant="outline"
              className="text-signal-alert"
              title={
                m.live
                  ? t("模型目录暂无这个型号的价格：调用照常，但每次的名义金额都记 0 元，用量页上看不到它的花费")
                  : t(
                      "尚未取到官方目录价：调用照常，但每次的名义金额都记 0 元，用量页上看不到它的花费——设备会自动执行数据升级，也可到「设备更新 → 数据升级」点「立即更新」取一次",
                    )
              }
            >
              {t("未定价")}
            </Badge>
          )}
        </div>
      </TableCell>
      {fields.map((f, i) => {
        const v = pricing[f.name];
        return (
          <TableCell
            key={f.name}
            className={cn("text-right font-mono text-xs tabular-nums", i === fields.length - 1 && "pr-4")}
          >
            {v === undefined ? <span className="text-muted-foreground">—</span> : api.fmtMoney(v)}
          </TableCell>
        );
      })}
    </TableRow>
  );
}

// antigravityRows 把目录条目与各账号现查的可选型号按基础名合并：目录条目在前（带价目），
// 现查多出来的按账号先后、选择清单顺序接在后面；多账号的思考档位取并集。
function antigravityRows(catalog: api.Model[], accounts: api.AgentAccount[]): PricingModel[] {
  const rows: PricingModel[] = [...catalog];
  for (const a of accounts) {
    for (const m of a.quota?.models ?? []) {
      const efforts = m.efforts ?? [];
      const i = rows.findIndex((r) => r.name === m.id);
      const row = rows[i];
      if (row === undefined) {
        rows.push({ name: m.id, label: m.label, pricing: null, disabled: false, live: true, efforts: [...efforts] });
        continue;
      }
      const merged = [...(row.efforts ?? [])];
      for (const e of efforts) if (!merged.includes(e)) merged.push(e);
      rows[i] = { ...row, efforts: merged };
    }
  }
  return rows;
}

export function AgentModelsColumn({
  all,
  accounts,
  cursorPrices,
  open,
  onToggle,
}: {
  all: api.Model[];
  accounts: api.AgentAccount[];
  cursorPrices: api.CursorPricingView;
  /** false = 收起成窄轨，只留标题、计数与展开入口。 */
  open: boolean;
  onToggle: () => void;
}): React.ReactElement {
  const models = all.filter(agentPricingModel);
  // 目录只收文本模型，价目使用输入、输出与缓存读写四档；列头文案与录价表单同一份字段规格。
  const fields = api.pricingFieldsFor("text");
  const groups: Group[] = PROVIDERS.map((p) => {
    const own = accounts.filter((a) => a.provider === p);
    let rows: PricingModel[];
    if (p === "cursor") rows = cursorPrices.models.map((m) => ({ ...m, disabled: false }));
    else if (p === "antigravity") rows = antigravityRows(models.filter((m) => m.agent === p), own);
    else rows = models.filter((m) => m.agent === p);
    return { provider: p, accounts: own, models: rows };
  }).filter((g) => g.models.length > 0);
  const modelCount = groups.reduce((count, group) => count + group.models.length, 0);

  if (!open) {
    return (
      <div className="max-lg:mt-3 lg:col-start-2 lg:row-start-1 lg:row-span-2">
        <div className="bg-card flex items-center gap-2 rounded-xl border px-2 py-1.5 shadow-xs lg:sticky lg:top-4 lg:w-10 lg:flex-col lg:px-1 lg:py-2">
          <Button size="icon-xs" variant="ghost" onClick={onToggle} aria-expanded={false} title={t("展开模型列")} aria-label={t("展开模型列")}>
            <PanelRightOpen />
          </Button>
          <h2 className="text-sm font-semibold lg:[writing-mode:vertical-rl]">{t("模型")}</h2>
          <Badge variant="secondary" title={t("共 {n} 个模型", { n: modelCount })}>
            {modelCount}
          </Badge>
        </div>
      </div>
    );
  }

  return (
    <>
      <div className="flex flex-col gap-1 max-lg:mt-3 lg:col-start-2 lg:row-start-1">
        <div className="flex min-h-8 flex-wrap items-center gap-2">
          <h2 className="text-base font-semibold">{t("模型")}</h2>
          <Badge variant="secondary" title={t("共 {n} 个模型", { n: modelCount })}>
            {modelCount}
          </Badge>
          <Button size="xs" variant="ghost" className="text-muted-foreground ml-auto" onClick={onToggle} aria-expanded={true}>
            <PanelRightClose />
            {t("收起")}
          </Button>
        </div>
        <p className="text-muted-foreground text-xs">
          {t("订阅文本按目录价格记名义金额，模型和价格自动同步且只读；图像/视频无按量费。")}
        </p>
      </div>
      <div className="lg:col-start-2 lg:row-start-2">
        {groups.length === 0 ? (
          <p className="text-muted-foreground rounded-xl border border-dashed px-5 py-8 text-center text-sm leading-relaxed">
            {t(
              "暂无订阅目录模型。在左列连上 Codex、Grok Build、Claude Code、Cursor 或 Antigravity 订阅后，目录中的文本模型价格会自动出现在这里。",
            )}
          </p>
        ) : (
          <div className="bg-card overflow-hidden rounded-xl border shadow-xs">
            <Table>
              <TableHeader>
                <TableRow className="hover:bg-transparent">
                  <TableHead className={cn(headCell, "pl-4")}>{t("模型")}</TableHead>
                  {fields.map((f, i) => (
                    <TableHead
                      key={f.name}
                      className={cn(headCell, "w-24 text-right", i === fields.length - 1 && "pr-4")}
                    >
                      {f.label}
                    </TableHead>
                  ))}
                </TableRow>
              </TableHeader>
              <TableBody>
                {groups.map((g) => (
                  <Fragment key={g.provider}>
                    <TableRow className="bg-muted/40 hover:bg-muted/40">
                      <TableCell colSpan={fields.length + 1} className="px-4 py-2">
                        <div className="flex flex-wrap items-center gap-x-2.5 gap-y-1">
                          <AgentProviderIcon provider={g.provider} size="tab" />
                          <span className="text-sm font-semibold">{api.agentProviderLabel(g.provider)}</span>
                          <span className="text-muted-foreground text-xs">
                            {t("{n} 个模型", { n: g.models.length })}
                          </span>
                          {g.accounts.length === 0 ? null : (
                            <span className="ml-auto flex flex-wrap items-center justify-end gap-1.5">
                              {g.accounts.map((a) => (
                                <span key={a.id} className="flex items-center gap-1" title={accountName(a)}>
                                  {g.accounts.length > 1 ? (
                                    <span className="text-muted-foreground max-w-32 truncate text-xs">{accountName(a)}</span>
                                  ) : null}
                                  <StatusPill a={a} />
                                </span>
                              ))}
                            </span>
                          )}
                        </div>
                      </TableCell>
                    </TableRow>
                    {g.models.map((m) => (
                      <ModelLine key={m.name} m={m} provider={g.provider} accounts={g.accounts} fields={fields} />
                    ))}
                  </Fragment>
                ))}
              </TableBody>
            </Table>
            <p className="text-muted-foreground border-t px-4 py-2 text-[11px] leading-4">
              {t("目录价单位：元 / 百万 token；未列缓存命中价的模型按输入价计。")}
            </p>
          </div>
        )}
      </div>
    </>
  );
}
