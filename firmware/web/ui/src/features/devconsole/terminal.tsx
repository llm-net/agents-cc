// 工作空间终端：一个 xterm.js 实例对接一条到设备的 WebSocket，设备再把帧原样转给主机上的
// 守护进程（tmux 客户端）。浏览器断开只是断了这条 tmux 客户端，会话本身留在主机上。
//
// 尺寸：FitAddon 按容器算 cols/rows，变化就发一帧 Resize；连接建立时把当时的尺寸带在
// 地址里，守护进程按它开伪终端。容器看不见（标签没激活、终端栏收起）或窄到只剩窄栏时不跟随：
// tmux 会话的尺寸跟着这里走，跟了就会把跑着的开发工具压成几列。
//
// 保活与重连：设备每 30 秒发一个 WebSocket ping（浏览器自动回 pong，页面不跑心跳定时器），
// 免得中间的代理与 NAT 按空闲掐线。连接意外断开（没有收到 Exit 帧）时自动重连：页面在前台、
// 标签激活时按 0、1、2、4、8 秒退避，连续 RECONNECT_TRIES 次连不上就停下等人点「重新连接」；
// 页面在后台或标签没激活时先不连，回到页面、网络恢复或切回这个标签时立刻再连。重连只是再
// attach 一次 tmux（会话一直在主机上），接通后先 reset 再由 tmux 重绘整屏。收到 Exit 帧（会话
// 结束、设备连不上守护进程）与没有 tmux 的非持久 shell 不自动重连，提示条上给「重新连接」；
// 父组件也可以经 retry 要求重连（点断开的标签）。
//
// 鼠标与剪贴板：tmux 开着 mouse 模式（守护进程 attach 时 source 内嵌的 tmux.conf），滚轮、
// 拖选、单击都交给 tmux，tmux 的复制经 OSC 52 由 clipboard addon 写进浏览器剪贴板；按住
// Shift（macOS 为 Option）拖选走 xterm.js 自己的选区，Ctrl+Shift+C / Ctrl+Insert 或带选区
// 时的 Ctrl+C 复制它（macOS 用 ⌘C），粘贴用浏览器自己的快捷键。剪贴板 API 只在安全上下文
// 里有，纯 IP HTTP 下退到 execCommand。
//
// 外观对齐 code-server（VS Code）缺省的 Dark Modern 主题与终端缺省设置：颜色取自 VS Code 的
// dark_modern.json 与终端颜色注册表，终端在面板里用 panel.background；字体、字号、行高按浏览器
// 所在平台取 VS Code 的缺省；左侧留 20px 槽、终端贴底排（VS Code terminal.css）。渲染走 WebGL
// （gpuAcceleration 缺省 auto），框线与方块字符由 xterm 自绘，行高大于 1 也不断线；建不起
// WebGL 或上下文丢失就留在 DOM 渲染。

import { ClipboardAddon } from "@xterm/addon-clipboard";
import { FitAddon } from "@xterm/addon-fit";
import { WebglAddon } from "@xterm/addon-webgl";
import { type ITheme, Terminal } from "@xterm/xterm";
import "@xterm/xterm/css/xterm.css";
import { RefreshCwIcon } from "lucide-react";
import { useEffect, useRef, useState } from "react";

import { Button } from "@/components/ui/button";
import { t } from "@/lib/i18n";

import { FRAME_DATA, FRAME_EXIT, decodeFrame, encodeFrame, encodeResize } from "./wire";

export type TerminalState = "idle" | "connecting" | "open" | "closed";

/** 容器窄于这个宽度不跟随：防的是收成窄栏（2.5rem）的那一帧；展开时终端下限 20vw，视口窄到 320 左右才碰得到。 */
const MIN_FIT_WIDTH = 64;

/** 自动重连连续失败（连接建立前就断）多少次后停下，等人点「重新连接」或回到页面。 */
const RECONNECT_TRIES = 5;

/** 自动重连前的等待：刚断开立刻连，之后 1、2、4、8 秒。 */
function reconnectDelay(failures: number): number {
  return failures === 0 ? 0 : Math.min(1000 * 2 ** (failures - 1), 8000);
}

interface Notice {
  text: string;
  /** 提示条上给不给「重新连接」按钮（自动重连进行中时不给）。 */
  retry: boolean;
}

// Dark Modern 的终端配色。底色同时写在 terminal-panel.tsx 的终端区容器上，改动两处一起改。
const DARK_MODERN: ITheme = {
  background: "#181818",
  foreground: "#cccccc",
  cursor: "#cccccc",
  cursorAccent: "#181818",
  selectionBackground: "#264f78",
  selectionInactiveBackground: "#3a3d41",
  scrollbarSliderBackground: "#79797966",
  scrollbarSliderHoverBackground: "#646464b3",
  scrollbarSliderActiveBackground: "#bfbfbf66",
  black: "#000000",
  red: "#cd3131",
  green: "#0dbc79",
  yellow: "#e5e510",
  blue: "#2472c8",
  magenta: "#bc3fbc",
  cyan: "#11a8cd",
  white: "#e5e5e5",
  brightBlack: "#666666",
  brightRed: "#f14c4c",
  brightGreen: "#23d18b",
  brightYellow: "#f5f543",
  brightBlue: "#3b8eea",
  brightMagenta: "#d670d6",
  brightCyan: "#29b8db",
  brightWhite: "#e5e5e5",
};

// VS Code 按客户端平台取的缺省字体与字号（终端没设字体时沿用编辑器的），Linux 行高 1.1、其余 1。
function platformFont(): { fontFamily: string; fontSize: number; lineHeight: number } {
  const ua = navigator.userAgent;
  if (ua.includes("Macintosh")) return { fontFamily: "Menlo, Monaco, 'Courier New', monospace, AppleBraille", fontSize: 12, lineHeight: 1 };
  if (ua.includes("Windows")) return { fontFamily: "Consolas, 'Courier New', monospace", fontSize: 14, lineHeight: 1 };
  return { fontFamily: "'Droid Sans Mono', monospace", fontSize: 14, lineHeight: ua.includes("Linux") ? 1.1 : 1 };
}

async function copyText(text: string): Promise<void> {
  if (text === "") return;
  try {
    await navigator.clipboard.writeText(text);
    return;
  } catch {
    // 非安全上下文或未授权：退到旧 API。
  }
  const ta = document.createElement("textarea");
  ta.value = text;
  ta.setAttribute("readonly", "");
  ta.style.position = "fixed";
  ta.style.opacity = "0";
  document.body.appendChild(ta);
  ta.select();
  try {
    document.execCommand("copy");
  } finally {
    ta.remove();
  }
}

export function TerminalView({
  url,
  active,
  persistent,
  retry,
  onState,
}: {
  /** 终端 WebSocket 地址的生成器：拿到首帧尺寸后再拼地址。 */
  url: (cols: number, rows: number) => string;
  /** 当前标签是否可见：不可见时不 fit（隐藏容器算不出尺寸），也不自动重连。 */
  active: boolean;
  /** 是不是主机上的 tmux 会话：非持久 shell 断了就没了，不自动重连。 */
  persistent: boolean;
  /** 父组件要求重连的计数：每加一就在断开时重连一次。 */
  retry: number;
  onState?: (state: TerminalState, reason?: string) => void;
}): React.ReactElement {
  const holder = useRef<HTMLDivElement | null>(null);
  const termRef = useRef<Terminal | null>(null);
  const fitRef = useRef<(() => void) | null>(null);
  const [notice, setNotice] = useState<Notice | null>(null);
  const stateRef = useRef(onState);
  stateRef.current = onState;
  const activeRef = useRef(active);
  activeRef.current = active;
  const persistentRef = useRef(persistent);
  persistentRef.current = persistent;
  /** 断开时手动重连（提示条按钮、父组件的 retry）。 */
  const reconnectRef = useRef<(() => void) | null>(null);
  /** 断开时按条件自动重连（切回标签）。 */
  const resumeRef = useRef<(() => void) | null>(null);

  useEffect(() => {
    const el = holder.current;
    if (el === null) return;
    // 光标（不闪的方块、失焦描边）、粗体、字距、制表位与滚动灵敏度用 xterm 缺省，与 VS Code 缺省相同。
    const term = new Terminal({
      ...platformFont(),
      minimumContrastRatio: 4.5,
      rescaleOverlappingGlyphs: true,
      scrollback: 5000,
      allowProposedApi: false,
      macOptionClickForcesSelection: true,
      theme: DARK_MODERN,
    });
    const fit = new FitAddon();
    term.loadAddon(fit);
    term.loadAddon(new ClipboardAddon());
    term.open(el);
    // 不能交给 FitAddon 自己判断：祖先 display:none 时它读到的计算值是 100%，算出的是一个 8 列左右的小窗。
    const refit = (): void => {
      if (el.offsetParent !== null && el.clientWidth >= MIN_FIT_WIDTH) fit.fit();
    };
    try {
      const webgl = new WebglAddon();
      webgl.onContextLoss(() => webgl.dispose());
      term.loadAddon(webgl);
    } catch {
      // 浏览器没有 WebGL2：DOM 渲染照常可用。
    }
    refit();
    term.attachCustomKeyEventHandler((ev) => {
      if (ev.type !== "keydown" || ev.metaKey || ev.altKey) return true;
      const copyKey = (ev.ctrlKey && ev.shiftKey && ev.code === "KeyC") || (ev.ctrlKey && !ev.shiftKey && ev.code === "Insert");
      if (copyKey || (ev.ctrlKey && !ev.shiftKey && ev.code === "KeyC" && term.hasSelection())) {
        void copyText(term.getSelection());
        term.clearSelection();
        ev.preventDefault();
        return false;
      }
      return true;
    });
    termRef.current = term;
    fitRef.current = refit;

    const encoder = new TextEncoder();
    let ws: WebSocket | null = null;
    let disposed = false;
    // 上一条连接以 Exit 帧结束：不自动重连。
    let exited = false;
    // 连续几次连接在建立前就断了。
    let failures = 0;
    // 接通过一次：之后的接通都是重连。
    let connected = false;
    let timer: number | undefined;

    const connect = (): void => {
      window.clearTimeout(timer);
      timer = undefined;
      if (disposed || ws !== null) return;
      exited = false;
      const sock = new WebSocket(url(term.cols, term.rows));
      sock.binaryType = "arraybuffer";
      ws = sock;
      let opened = false;
      setNotice((n) => (n === null ? null : { text: t("正在重新连接…"), retry: false }));
      stateRef.current?.("connecting");
      sock.onopen = () => {
        opened = true;
        failures = 0;
        // 重连：清掉旧屏，tmux attach 后会重绘整屏。
        if (connected) term.reset();
        connected = true;
        setNotice(null);
        stateRef.current?.("open");
        sock.send(encodeResize(term.cols, term.rows));
        if (activeRef.current) term.focus();
      };
      sock.onmessage = (ev: MessageEvent<ArrayBuffer>) => {
        const f = decodeFrame(ev.data);
        if (f === null) return;
        if (f.type === FRAME_DATA) {
          term.write(f.payload);
        } else if (f.type === FRAME_EXIT) {
          exited = true;
          const reason = new TextDecoder().decode(f.payload);
          setNotice({ text: reason === "" ? t("会话已结束") : reason, retry: true });
          stateRef.current?.("closed", reason);
        }
      };
      sock.onclose = () => {
        ws = null;
        if (disposed || exited) return;
        if (!opened) failures += 1;
        if (!persistentRef.current) {
          setNotice({ text: t("连接已断开：会话不持久，重新连接会开一个新的 shell"), retry: true });
        } else if (failures >= RECONNECT_TRIES) {
          setNotice({ text: t("连接已断开，自动重连没有成功"), retry: true });
        } else {
          setNotice({ text: t("连接已断开，正在重新连接…"), retry: false });
          // 页面在后台或标签没激活时先不连，等 resume；等着退避的这段标签上算「连接中」。
          if (!document.hidden && activeRef.current) {
            timer = window.setTimeout(connect, reconnectDelay(failures));
            stateRef.current?.("connecting");
            return;
          }
        }
        stateRef.current?.("closed");
      };
      sock.onerror = () => {
        // onclose 紧随其后，这里不重复处理。
      };
    };
    // 回到页面、网络恢复或切回这个标签：意外断开的持久会话立刻重连，失败计数清零。
    const resume = (): void => {
      if (disposed || ws !== null || exited || !persistentRef.current || document.hidden || !activeRef.current) return;
      failures = 0;
      connect();
    };
    reconnectRef.current = () => {
      if (disposed || ws !== null) return;
      failures = 0;
      connect();
    };
    resumeRef.current = resume;
    connect();
    document.addEventListener("visibilitychange", resume);
    window.addEventListener("online", resume);

    const dataSub = term.onData((data) => {
      if (ws?.readyState === WebSocket.OPEN) ws.send(encodeFrame(FRAME_DATA, encoder.encode(data)));
    });
    const binarySub = term.onBinary((data) => {
      if (ws?.readyState !== WebSocket.OPEN) return;
      const bytes = new Uint8Array(data.length);
      for (let i = 0; i < data.length; i += 1) bytes[i] = data.charCodeAt(i) & 0xff;
      ws.send(encodeFrame(FRAME_DATA, bytes));
    });
    const resizeSub = term.onResize(({ cols, rows }) => {
      if (ws?.readyState === WebSocket.OPEN) ws.send(encodeResize(cols, rows));
    });
    const observer = new ResizeObserver(refit);
    observer.observe(el);
    return () => {
      disposed = true;
      window.clearTimeout(timer);
      document.removeEventListener("visibilitychange", resume);
      window.removeEventListener("online", resume);
      observer.disconnect();
      dataSub.dispose();
      binarySub.dispose();
      resizeSub.dispose();
      ws?.close();
      term.dispose();
      termRef.current = null;
      fitRef.current = null;
      reconnectRef.current = null;
      resumeRef.current = null;
    };
    // url 由父组件按会话名固定；变了就是另一个终端（父组件换 key）。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  useEffect(() => {
    if (!active) return;
    const id = window.requestAnimationFrame(() => {
      fitRef.current?.();
      termRef.current?.focus();
      resumeRef.current?.();
    });
    return () => window.cancelAnimationFrame(id);
  }, [active]);

  useEffect(() => {
    if (retry > 0) reconnectRef.current?.();
  }, [retry]);

  return (
    <div className="relative h-full w-full min-h-0">
      <div
        ref={holder}
        className="relative h-full w-full [&_.xterm]:absolute [&_.xterm]:inset-x-0 [&_.xterm]:bottom-0 [&_.xterm]:pl-[20px] [&_.xterm-scrollable-element]:-ml-[20px] [&_.xterm-scrollable-element]:pl-[20px] [&_.xterm-viewport]:!overflow-y-auto"
      />
      {notice === null ? null : (
        <div className="bg-background/90 text-muted-foreground absolute inset-x-0 bottom-0 flex items-center gap-2 border-t px-3 py-1.5 text-xs">
          <span className="min-w-0 flex-1">{notice.text}</span>
          {notice.retry ? (
            <Button type="button" variant="outline" size="xs" onClick={() => reconnectRef.current?.()}>
              <RefreshCwIcon />
              {t("重新连接")}
            </Button>
          ) : null}
        </div>
      )}
    </div>
  );
}
