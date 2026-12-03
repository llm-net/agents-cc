package devchat

// 协议驱动的公共接口：一种工具（claude / codex / grok）= 一组命令行参数 + 一个在 stdin/stdout
// 上说它自己协议的驱动。驱动只管协议，不碰 SSH、不管进程收尾——那是 launch.go 的事；
// 驱动 Close 时只关 stdin、停自己的 goroutine。

import (
	"context"
	"io"
	"log/slog"
	"time"
)

// 结局。
const (
	OutcomeCompleted   = "completed"
	OutcomeInterrupted = "interrupted"
	OutcomeFailed      = "failed"
)

// 文件动作。
const (
	FileWrite  = "write"
	FileDelete = "delete"
)

// Proc 是节点上跑着的 CLI 进程（经 SSH 的一条流式会话）：协议通道就是它的 stdin / stdout。
type Proc interface {
	// Stdin 是协议输入；驱动自己保证整行写入不交错。
	Stdin() io.Writer
	// Stdout 是协议输出（启动器已经吃掉了自己的哨兵行）。
	Stdout() io.Reader
	// CloseStdin 关掉输入，CLI 读到 EOF 自行退出。
	CloseStdin() error
	// Done 在进程结束（或 SSH 会话断开）后关闭。
	Done() <-chan struct{}
	// StderrTail 是 stderr 的末尾一段，用来说明启动失败；不进日志（可能含提示词片段）。
	StderrTail() string
}

// Sink 收一条指令执行期间的事实。同一轮内按发生顺序调用，驱动不并发调用。
type Sink interface {
	// Delta 是助手正文的增量（只用于界面上的「正在输出」，完整文本以 Message 为准）。
	Delta(text string)
	// Message 是一段写完的助手正文。
	Message(text string)
	// Reasoning 是一段写完的推理摘要。
	Reasoning(text string)
	// Command 是一条执行完的命令：命令行、输出（未截断）、退出码（没报告为 nil）、耗时。
	Command(command, output string, exitCode *int, dur time.Duration)
	// FileChange 是改动的一个文件：路径（引擎给的原样）与动作（FileWrite / FileDelete）。
	FileChange(path, action string)
	// ToolUse 是一次其它工具调用（读文件、搜索、MCP 工具等）：工具名与对象摘要。
	ToolUse(name, target string)
	// Usage 是这一轮的用量合计（token）。
	Usage(input, output int64)
}

// Prompt 是一条指令：正文与附图，至少有一样（DecodeImages 校验过的图片）。
type Prompt struct {
	Text   string
	Images []Image
}

// Image 是随指令附上的一张图片（已解码）；三种 CLI 都以协议自带的图片块内联传给模型，不在节点上落文件。
type Image struct {
	// MIME 是按内容嗅探出的类型：image/png、image/jpeg、image/gif、image/webp 之一。
	MIME string
	Data []byte
	// Width、Height 是像素尺寸（读不出时为 0，只给界面预留版面）。
	Width, Height int
}

// Outcome 是一条指令的结局。
type Outcome struct {
	Status string // OutcomeCompleted / OutcomeInterrupted / OutcomeFailed
	Error  string // 失败原因（可展示）
}

// Model 是 CLI 自己报的一个可选模型——与终端里 `/model` 列出的同一份（经 gate 时是 gate 下发的
// 模型，直接启动时是工具自己的登录能用的模型）。
type Model struct {
	// ID 是切换时交回给 CLI 的值（Claude 的 value、Codex 的 model、Grok 的 modelId）。
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	// Efforts 是这个模型可选的思考强度，按 CLI 报的顺序（与终端里列的一致；Claude、Codex 由低到高，Grok 由高到低）；
	// 空 = CLI 没报或模型不支持选档位。
	Efforts []Effort `json:"efforts,omitempty"`
	// DefaultEffort 是不选档位时模型的缺省档位（CLI 报了才有）。
	DefaultEffort string `json:"default_effort,omitempty"`
}

// Effort 是一个可选的思考强度档位——与终端里给这个模型选档位时列出的同一份。
type Effort struct {
	// ID 是交回给 CLI 的档位值，按 CLI 报的原样（low、medium、high……）。
	ID string `json:"id"`
	// Label 是界面名（effortLabel）。
	Label string `json:"label" i18n:"text"`
	// Description 是 CLI 给的说明（有才有）。
	Description string `json:"description,omitempty"`
}

// effortLabels 是认得的档位值的界面名；不认得的档位显示值本身。
var effortLabels = map[string]string{
	"none":    "不思考",
	"minimal": "极低",
	"low":     "低",
	"medium":  "中",
	"high":    "高",
	"xhigh":   "超高",
	"max":     "最高",
	"ultra":   "极致",
}

// effortLabelOr 是档位值的界面名；空值是 empty。
func effortLabelOr(id, empty string) string {
	if id == "" {
		return empty
	}
	return newEffort(id, "").Label
}

// newEffort 按档位值配上界面名。
func newEffort(id, description string) Effort {
	label := effortLabels[id]
	if label == "" {
		label = id
	}
	return Effort{ID: id, Label: label, Description: description}
}

// Session 是一段已经握手完毕的协议会话。
type Session interface {
	// NativeID 是 CLI 自己的会话 / 线程 id（落在节点上，续接用）；还不知道时为空。
	NativeID() string
	// Models 是 CLI 报的可选模型与当前生效的那个（id；CLI 没报时为空）。
	Models() (models []Model, current string)
	// SetModel 把之后各轮的模型换成 id（取自 Models）；不在执行中的一轮时调用。原思考强度新模型
	// 不支持时，驱动让 CLI 回到新模型的缺省档位（Effort 随之变化）。
	SetModel(ctx context.Context, id string) error
	// Effort 是当前生效的思考强度（档位值）；不知道或 CLI 按模型缺省时为空。
	Effort() string
	// SetEffort 把之后各轮的思考强度换成 id（取自当前模型的 Efforts）；不在执行中的一轮时调用。
	SetEffort(ctx context.Context, id string) error
	// Run 执行一条指令，这一轮结束才返回；ctx 取消视同中止。
	Run(ctx context.Context, p Prompt, sink Sink) (Outcome, error)
	// Interrupt 请求中止正在执行的那一轮（Run 随后以 OutcomeInterrupted 返回）。
	Interrupt(ctx context.Context) error
	// Done 在会话不可再用（进程退出、协议断开）时关闭。
	Done() <-chan struct{}
	// Close 关 stdin、停掉驱动；可重复调用。
	Close() error
}

// StartRequest 是握手的入参。
type StartRequest struct {
	Proc Proc
	// Dir 是 CLI 在节点上的 cwd（绝对路径）：工作空间目录，执行对话是任务的 worktree。
	Dir string
	// Resume 是要续接的原生会话 id；空 = 新会话。
	Resume string
	// ViaGate 为真 = 经 gate 启动（Grok 只列 gate 的受管模型条目）。
	ViaGate bool
	// Version 是握手时自报的客户端版本（固件版本）。
	Version string
	// Role 是带角色的对话在拉起时附加的东西（MCP 服务器、只读约束）；普通对话为 nil。
	Role *RoleArgs
	// Probe 为真 = 只为读出可选模型而拉起：握手到能报模型为止，不开线程（Codex）。
	Probe bool
	Log   *slog.Logger
}

// LaunchArgs 是拼命令行参数的入参。
type LaunchArgs struct {
	// Dir 是 CLI 的 cwd；Resume 是要续接的原生会话 id（空 = 新会话）。
	Dir, Resume string
	// Role 是带角色的对话的附加项；普通对话为 nil。
	Role *RoleArgs
}

// RoleArgs 是带角色的对话（任务编排的主 / 编排 / 执行 / 审查对话）拉起时比普通对话多的三样之二：设备的
// MCP 服务器（经这条 SSH 连接远程转发到节点回环）与只读约束。第三样（角色说明）作为每个进程第一条
// 指令的前缀，不进参数。这是对「与终端同效」的有限例外，只对带角色的对话生效。
type RoleArgs struct {
	// MCPName 是服务器名；MCPURL 是节点回环上的地址（http://127.0.0.1:<端口>/devtask-mcp）；MCPToken 是
	// 这一段会话的承载令牌。
	MCPName, MCPURL, MCPToken string
	// ConfigFile 是节点上 0600 的 Claude MCP 配置文件（令牌写在请求头里），Claude 以 --mcp-config 附加。
	ConfigFile string
	// TokenEnv 是 Codex 取令牌的环境变量名（令牌只进 CLI 进程环境）。
	TokenEnv string
	// ReadOnly 为真 = 只读角色：Codex 线程以 sandbox read-only 开（硬约束）；Claude 禁用 Edit / Write /
	// NotebookEdit；Grok 只靠角色说明。
	ReadOnly bool
}

// Tool 是一种工具：终端里 `gate <Name>` / `<Name>` 起的同一个程序，换成无头协议模式。
type Tool struct {
	// Name 是工具名（与 devd.DevTools、gate 的子命令同名）；Label 是界面名。
	Name, Label string
	// Args 是跟在程序（`<Name>` 或 `gate <Name>`）后面的参数。
	Args func(a LaunchArgs) []string
	// Env 是额外的环境变量（在登录 shell 之后、exec 之前设置）。
	Env map[string]string
	// Start 在 Proc 上握手，返回会话。
	Start func(ctx context.Context, req StartRequest) (Session, error)
}

// DefaultTools 是对话可选的工具，顺序即界面菜单顺序（与终端菜单同序：devd.DevTools）。
func DefaultTools() []Tool { return []Tool{Codex, Claude, Grok} }
