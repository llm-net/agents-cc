// 文件监视：工作空间页挂一条到设备的 WebSocket（设备转给主机 devd 的 /v1/fs/watch，inotify），把文件树看得见的
// 目录与 Git 面板选中的仓库订阅上，主机上一有改动就推回来——对齐 code-server 的资源管理器与源代码管理，不轮询。
// 订阅随文件树展开 / 收起、换根与换仓库整份重发；推回来的改动按什么节奏落地由调用方定（workspace.tsx）。
//
// 页面在后台时改动只攒着，回到前台一次交出去。保活与重连同终端：设备每 30 秒发 ping；意外断开且页面在前台时按
// 0 / 1 / 2 / 4 / 8 秒退避重连，连续 RECONNECT_TRIES 次连不上即停，回到页面或网络恢复时再试；重连上之后 onResync
// 让整树与 Git 重取一次（断开那段的改动没收到）。设备回 error（主机 devd 版本旧、主机不支持、会话太多、连不上）
// 不自动重连，回到页面时再试一次。state 为 "off" 时 note 是原因，界面据此提示要手动刷新。

import { useEffect, useRef, useState } from "react";

import type * as api from "@/lib/api";
import { t } from "@/lib/i18n";

const RECONNECT_TRIES = 5;

function reconnectDelay(failures: number): number {
  return failures === 0 ? 0 : Math.min(1000 * 2 ** (failures - 1), 8000);
}

export interface FsChange {
  /** 列表变了的订阅目录。 */
  dirs: string[];
  /** 工作树里有改动（git status 可能变了）。 */
  repo: boolean;
  /** 暂存区、HEAD 或引用变了。 */
  git: boolean;
}

export interface FsWatchState {
  state: "connecting" | "live" | "off";
  /** 有目录没监视上（主机的 inotify 额度或单个会话的上限）。 */
  partial: boolean;
  /** state 为 "off" 时的原因。 */
  note: string | null;
}

export function useFsWatch({ url, dirs, repo, onChange, onResync }: {
  url: string;
  dirs: readonly string[];
  repo: string | null;
  onChange: (change: FsChange) => void;
  onResync: () => void;
}): FsWatchState {
  const [status, setStatus] = useState<FsWatchState>({ state: "connecting", partial: false, note: null });
  const request = JSON.stringify({ dirs: [...dirs], ...(repo === null ? {} : { repo }) } satisfies api.DevWatchRequest);
  const requestRef = useRef(request);
  requestRef.current = request;
  const changeRef = useRef(onChange);
  changeRef.current = onChange;
  const resyncRef = useRef(onResync);
  resyncRef.current = onResync;
  const sendRef = useRef<(() => void) | null>(null);

  useEffect(() => {
    let ws: WebSocket | null = null;
    let disposed = false;
    let failures = 0;
    // 设备回了 error：不自动重连，等回到页面。
    let refused = false;
    // 接通过一次：之后的 ready 都是重连，要整树重取。
    let connected = false;
    let sent = "";
    let timer: number | undefined;
    // 页面在后台时攒下的改动。
    let held: FsChange | null = null;

    const deliver = (c: FsChange): void => {
      if (!document.hidden) {
        changeRef.current(c);
        return;
      }
      held = held === null ? { dirs: [...c.dirs], repo: c.repo, git: c.git } : { dirs: [...new Set([...held.dirs, ...c.dirs])], repo: held.repo || c.repo, git: held.git || c.git };
    };

    const connect = (): void => {
      window.clearTimeout(timer);
      timer = undefined;
      if (disposed || ws !== null) return;
      refused = false;
      const sock = new WebSocket(url);
      ws = sock;
      sent = "";
      let opened = false;
      let ready = false;
      setStatus((s) => (s.state === "connecting" ? s : { state: "connecting", partial: false, note: null }));
      sock.onopen = () => {
        opened = true;
        failures = 0;
        sent = requestRef.current;
        sock.send(sent);
      };
      sock.onmessage = (ev: MessageEvent<string>) => {
        let msg: api.DevWatchMessage;
        try {
          msg = JSON.parse(ev.data) as api.DevWatchMessage;
        } catch {
          return;
        }
        if (msg.error !== undefined) {
          refused = true;
          setStatus({ state: "off", partial: false, note: msg.error });
          return;
        }
        if (msg.ready === true) {
          setStatus({ state: "live", partial: msg.partial === true, note: null });
          if (!ready) {
            ready = true;
            if (connected) resyncRef.current();
            connected = true;
          }
          return;
        }
        if (msg.partial === true) setStatus((s) => (s.partial ? s : { ...s, partial: true }));
        deliver({ dirs: msg.dirs ?? [], repo: msg.repo === true, git: msg.git === true });
      };
      sock.onclose = () => {
        ws = null;
        if (disposed || refused) return;
        if (!opened) failures += 1;
        if (failures >= RECONNECT_TRIES) {
          setStatus({ state: "off", partial: false, note: t("文件监视连不上，文件树暂不自动刷新；回到页面时会再试") });
          return;
        }
        setStatus({ state: "connecting", partial: false, note: null });
        if (!document.hidden) timer = window.setTimeout(connect, reconnectDelay(failures));
      };
    };

    // 回到页面、网络恢复：先交出后台攒下的改动；断着的立刻再连，失败计数清零。
    const resume = (): void => {
      if (disposed || document.hidden) return;
      if (held !== null) {
        const c = held;
        held = null;
        changeRef.current(c);
      }
      if (ws === null) {
        failures = 0;
        connect();
      }
    };
    sendRef.current = () => {
      if (ws?.readyState === WebSocket.OPEN && requestRef.current !== sent) {
        sent = requestRef.current;
        ws.send(sent);
      }
    };
    connect();
    document.addEventListener("visibilitychange", resume);
    window.addEventListener("online", resume);
    return () => {
      disposed = true;
      window.clearTimeout(timer);
      document.removeEventListener("visibilitychange", resume);
      window.removeEventListener("online", resume);
      sendRef.current = null;
      ws?.close();
    };
  }, [url]);

  // 订阅变了：整份重发（接通时 onopen 发的是当时的最新一份）。
  useEffect(() => {
    sendRef.current?.();
  }, [request]);

  return status;
}
