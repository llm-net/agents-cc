package devd

// 会话里的开发工具在做什么：执行中（busy）、停在审批 / 选择提示上等使用者确认（waiting），
// 还是空闲等输入（idle）。界面在终端标签与「活动终端」栏里标出来，随会话清单一起带回。
//
// 这些工具都是终端里的全屏界面，没有对外报状态的接口（Claude Code 在 tmux 里也不设终端标题），
// 所以看两样：tmux 记的窗口最后一次输出的时刻（#{window_activity}）——执行中状态行的转圈与
// 计时一直在刷，空闲时屏幕不动；以及工具所在 pane 当前这一屏的字样（capture-pane，只取可见的
// 一屏、不带历史）——执行中的状态行都带「esc to interrupt」一类的中断提示，审批与选择提示有
// 固定的选项文字。执行中要两样都对上：只有输出没有提示是使用者在打字，只有提示没有输出是
// 屏幕上留着的旧字样。
//
// 屏幕上是提示词与模型回复（§15.1）：只在这里的内存里比对字样，比完即丢，不回给设备、不进日志。

import (
	"strings"
	"time"
	"unicode"
)

// 开发工具的运行态（TmuxSession.State）。
const (
	ToolBusy    = "busy"
	ToolWaiting = "waiting"
	ToolIdle    = "idle"
)

// busyQuiet：窗口最后一次输出离现在不超过这么久才可能是执行中。执行中的状态行至少每秒刷一次
// （转圈、计时），tmux 记的时刻只到秒、还会晚一两秒，所以留到 5 秒。
const busyQuiet = 5 * time.Second

// waitingLines：审批与选择提示的选项、按键说明都在屏幕最下面，只在最后这么多个非空行里找，
// 上方回复里出现同样的字样不算。
const waitingLines = 12

// busyHints 是执行中的状态行上的中断提示（比对前屏幕已转小写、空白已并成一个空格）。
var busyHints = []string{
	"to interrupt",   // Claude Code「esc to interrupt」、Codex「(12s • esc to interrupt)」、Grok Build「send a message to interrupt」
	"esc to cancel",  // Antigravity（Gemini CLI 一系）「(esc to cancel, 3s)」、Grok Build「Press Esc to cancel the turn」
	"ctrl+c to stop", // Cursor 输入框右侧的「ctrl+c to stop」
}

// waitingHints 是审批与选择提示里固定的字样（同样小写比对）。
var waitingHints = []string{
	"what to do differently",                      // Claude Code / Codex 审批的「No, and tell Claude|Codex what to do differently」
	"no, keep planning",                           // Claude Code 计划确认
	"enter to select",                             // Claude Code 选择题与选单的「↑/↓ to navigate · Enter to select」
	"would you like to run the following command", // Codex 命令审批
	"would you like to make the following edits",  // Codex 改动审批
	"would you like to grant these permissions",   // Codex 权限申请
	"run this command",                            // Cursor「Run this command?」「Run this command outside the sandbox?」
	"run this mcp tool",                           // Cursor
}

// screenState 按工具所在 pane 的一屏字样与窗口已静默多久（quiet）判运行态：先看屏幕最下面是不是
// 停在审批 / 选择提示上，再看是不是执行中，都不是即空闲。
func screenState(screen []byte, quiet time.Duration) string {
	lines := screenLines(screen)
	tail := lines[max(0, len(lines)-waitingLines):]
	if containsAny(strings.Join(tail, " "), waitingHints) {
		return ToolWaiting
	}
	if quiet <= busyQuiet && containsAny(strings.Join(lines, " "), busyHints) {
		return ToolBusy
	}
	return ToolIdle
}

// screenLines 把一屏拆成非空行：两端的空白与框线字符（Claude Code 的提示框画在 │ 里）去掉，
// 中间的连续空白并成一个空格，转小写。工具自己折行的提示按空格接回一行再比对。
func screenLines(screen []byte) []string {
	var out []string
	for _, line := range strings.Split(string(screen), "\n") {
		line = strings.TrimFunc(line, func(r rune) bool { return unicode.IsSpace(r) || boxRune(r) })
		if line == "" {
			continue
		}
		out = append(out, strings.ToLower(strings.Join(strings.Fields(line), " ")))
	}
	return out
}

// boxRune 报告 r 是不是框线或方块字符（U+2500–U+259F）。
func boxRune(r rune) bool {
	return r >= 0x2500 && r <= 0x259f
}

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
