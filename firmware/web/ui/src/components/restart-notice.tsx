// 网关重启时的整页遮罩倒计时：纯客户端计时器，到点整页刷新——此刻网关正被升级引擎重启（固件
// 安装 / 回退，或补齐组件部署后带上新的系统组），刷新回来就是重启后的网关。不探测网关是否已
// 回来（零轮询），倒计时按最坏情况留足。
//
// 计时器必须在 effect cleanup 里清掉：StrictMode 双挂载会跑两遍 effect，不清理就是双倒计时。

import { useEffect, useState } from "react";

import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { t } from "@/lib/i18n";

export function RestartNotice({
  title,
  seconds = 30,
  note,
}: {
  /** 非空即显示遮罩并开始倒计时。 */
  title: string | null;
  /** 刷新前等多久。 */
  seconds?: number;
  /** 倒计时下面的一行说明。 */
  note?: string;
}): React.ReactElement {
  const [left, setLeft] = useState(seconds);
  useEffect(() => {
    if (title === null) return;
    setLeft(seconds);
    const timer = window.setInterval(() => {
      setLeft((n) => {
        if (n <= 1) {
          window.clearInterval(timer);
          window.location.reload();
          return 0;
        }
        return n - 1;
      });
    }, 1000);
    return () => window.clearInterval(timer);
  }, [title, seconds]);

  return (
    <Dialog open={title !== null} onOpenChange={() => undefined}>
      {title === null ? null : (
        <DialogContent showCloseButton={false}>
          <DialogHeader>
            <DialogTitle>{title}</DialogTitle>
          </DialogHeader>
          <p className="text-sm">{t("设备网关正在重启，页面将在 {left} 秒后自动刷新。", { left })}</p>
          {note === undefined ? null : <p className="text-muted-foreground text-xs">{note}</p>}
        </DialogContent>
      )}
    </Dialog>
  );
}
