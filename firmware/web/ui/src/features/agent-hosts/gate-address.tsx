// 「主机访问本设备的地址」：装 gate、gate 调模型、VM 里的开发工具都经这个地址访问设备。地址只能从设备自己公布的
// 接入地址里选（内网 IP / 公网地址，与「使用指南」同一份推导 features/access/access.tsx），不能手填。
// 工作空间工具配置的「安装 / 设置 gate」、工作空间的创建对话框与 Firecracker 节点页的可达性检查共用这一份下拉。

import { useEffect, useState } from "react";

import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectGroup, SelectItem, SelectLabel, SelectTrigger, SelectValue } from "@/components/ui/select";
import { type AccessTarget, accessTargets, defaultTarget } from "@/features/access/access";
import * as api from "@/lib/api";
import { t } from "@/lib/i18n";

/** 一条可选的设备地址：group 是所属接入路径的显示名，tag 是同一路径内多行时的行前标签。 */
export interface AddressOption {
  kind: AccessTarget["kind"] | "saved";
  group: string;
  tag: string;
  base: string;
  hint: string;
}

// addressOptions 把「使用指南」接入路径的可用基址摊平成下拉项：内网 IP 每块网卡一条，
// 公网地址是外网映射或 Tunnel。主机上 gate 已保存的
// 地址不在其中时也列进去（设置时不悄悄改道），但标明来源。
export function addressOptions(ep: api.DeviceEndpoints, saved: string): AddressOption[] {
  const targets = accessTargets(ep);
  const out: AddressOption[] = [];
  for (const target of targets) {
    for (const line of target.lines) {
      out.push({ kind: target.kind, group: target.label, tag: line.tag, base: line.base, hint: line.hint });
    }
  }
  if (saved !== "" && !out.some((o) => o.base === saved)) {
    out.push({ kind: "saved", group: t("主机上已保存"), tag: t("当前配置"), base: saved, hint: t("主机上 gate 现在用的地址；不在设备公布的接入地址里") });
  }
  return out;
}

// defaultAddress 缺省选主机上已保存的地址（设置时不改道）；首次安装按「使用指南」的缺省规则选内网 IP。
export function defaultAddress(options: AddressOption[], ep: api.DeviceEndpoints, saved: string): string {
  if (saved !== "" && options.some((o) => o.base === saved)) return saved;
  const target = defaultTarget(accessTargets(ep));
  const first = options.find((o) => o.kind === target.kind);
  return (first ?? options[0])?.base ?? "";
}

export function addressWarning(option: AddressOption | undefined): string | null {
  if (option === undefined) return null;
  switch (option.kind) {
    case "lan_ip":
      return t("纯 IP 明文 HTTP：没有 TLS 保护，只适合离线内网；gate 启动时也会提示这一点。");
    case "external":
      return t("主机会经公网入口访问设备：该入口须开放 /gate-helper/，且主机要能连到它。");
    default:
      return null;
  }
}

/**
 * 读一次设备的接入地址并摊平成下拉项（挂载时一次，不轮询）。initial 是按缺省规则选出的那一条，
 * 调用方在 options 到达时拿它填初值。
 */
export function useGateAddresses(saved = ""): { options: AddressOption[] | null; initial: string; error: string | null } {
  const [state, setState] = useState<{ options: AddressOption[] | null; initial: string; error: string | null }>({ options: null, initial: "", error: null });
  useEffect(() => {
    let alive = true;
    api.getEndpoints().then(
      (snap) => {
        if (!alive) return;
        const opts = addressOptions(snap.endpoints, saved);
        setState({ options: opts, initial: defaultAddress(opts, snap.endpoints, saved), error: null });
      },
      (err: unknown) => {
        if (alive) setState({ options: [], initial: "", error: api.errorMessage(err) });
      },
    );
    return () => {
      alive = false;
    };
  }, [saved]);
  return state;
}

/**
 * 地址下拉：按接入路径分组，下方一行说明（所选项的 hint，未选时是 fallbackHint）与告警。error 是读接入地址失败的原因
 * （useGateAddresses 的 error）：读失败时给出它，不当成「设备没有接入地址」。
 */
export function GateAddressSelect({
  value,
  onChange,
  options,
  error = null,
  disabled = false,
  label,
  fallbackHint,
}: {
  value: string;
  onChange: (base: string) => void;
  options: AddressOption[] | null;
  error?: string | null | undefined;
  disabled?: boolean;
  label?: string | undefined;
  fallbackHint: string;
}): React.ReactElement {
  const chosen = options?.find((o) => o.base === value);
  const warning = addressWarning(chosen);
  return (
    <div className="flex min-w-0 flex-col gap-1.5">
      <Label>{label ?? t("主机访问本设备的地址")}</Label>
      <Select value={value} disabled={disabled || options === null || options.length === 0} onValueChange={onChange}>
        <SelectTrigger className="w-full font-mono">
          <SelectValue placeholder={t("未选择")} />
        </SelectTrigger>
        <SelectContent>
          {["lan_ip", "external", "saved"].map((kind) => {
            const group = (options ?? []).filter((o) => o.kind === kind);
            const head = group[0];
            if (head === undefined) return null;
            return (
              <SelectGroup key={kind}>
                <SelectLabel>{head.group}</SelectLabel>
                {group.map((o) => (
                  <SelectItem key={o.base} value={o.base}>
                    <span className="font-mono">{o.base}</span>
                    <span className="text-muted-foreground ml-2 text-xs">{o.tag}</span>
                  </SelectItem>
                ))}
              </SelectGroup>
            );
          })}
        </SelectContent>
      </Select>
      <p className="text-muted-foreground text-xs">{chosen !== undefined ? chosen.hint : fallbackHint}</p>
      {warning === null ? null : <p className="text-signal-alert text-xs">{warning}</p>}
      {error !== null ? (
        <p role="alert" className="text-signal-alert text-xs">{t("读取设备的接入地址失败：{error}", { error })}</p>
      ) : options !== null && options.length === 0 ? (
        <p className="text-signal-alert text-xs">{t("设备没能给出任何接入地址：请先在「网络与代理」页配置，或检查设备的网卡读数。")}</p>
      ) : null}
    </div>
  );
}
