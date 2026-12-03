package devhost

// 工作节点上的「工作空间」（store/workspaces.go）：主机上的一个目录，可选从 git 仓库克隆而来。两种布局
// （store.Workspace.Layout）：
//
//   - dir（存量）：~/workspaces/<name>，同一台主机上可以有多个；任务 worktree 在 ~/workspaces/.llmgate/<name>/。
//   - host（新布局）：工作空间独占这台主机，根固定为 ~/workspace，任务 worktree 在 ~/.llmgate/worktrees/
//     （internal/devtask）。名称仍要校验（tmux 会话名用它），但不进路径。~/workspace 已存在即拒绝
//     （CodeWorkspaceDirExists），让管理员先挪开——设备不动不是自己建的目录。
//
// 创建、删除与删除前检查都经这台主机已有的免密 SSH 连接、以 SSH 用户身份跑一段固定的 POSIX sh（整段放进
// sh -c '…'，里面没有单引号；拼进去的名称、地址、分支、主机名与路径先过白名单）；读数在设备的 workspaces
// 表里，主机上不留任何记录。
//
//   - 创建先校验后落地：脚本先 `git ls-remote` 验仓库地址、分支与凭证，任一不通就退出、
//     不建目录。dir 布局通过后 mkdir，再 `git clone`（克隆失败把目录收掉）；没给仓库只建空目录。
//   - host 布局的创建可以重试：SSH 这一趟可能半路结束（clone 超时、设备取消、放弃建立任务），主机上的
//     脚本却还在跑、收不了尾。所以通过校验后先写标记 ~/.llmgate/workspace.creating（内容是脚本的进程号），
//     clone（没给仓库就是 mkdir）进暂存目录 ~/.llmgate/workspace.staging，配好仓库凭据后先往 stdout 写一行
//     探一下设备还在不在（连接已断时写不出去，脚本按失败退出、收掉暂存目录与标记），再 mv 成 ~/workspace；
//     标记等 path= 交出去才删。下一次创建见到标记：写标记的进程还活着（/proc 里的命令行是本脚本）答 99
//     （CodeWorkspaceBusy，等它自己收尾）；否则是设备自己的残留——暂存目录还在就收掉暂存目录，不在就说明
//     上一次已把它挪成 ~/workspace、结果没交到设备手里，收掉那个 ~/workspace 与专用凭据文件——然后照常
//     创建。没有标记时 ~/workspace 已在一律 91。clone 的输出全进 stderr，stdout 只有探针行与 path=
//     （stdout 截取有上限）。
//   - git 凭据的三种形态（store.GitAuth*；deploy_key / token 只用于 host 布局且带仓库）：
//     · host（存量与直连主机的缺省）：可选一把设备上的 git 凭证（托管站点的账号 + 令牌），经 stdin 交给
//       脚本、只存在于脚本进程的环境变量里，再由一次性的 credential.helper 交给 git：不进 argv、不进仓库
//       配置、不落主机磁盘；克隆完成后仓库里没有它（之后的 pull / push 用主机自己的凭据）。
//     · deploy_key：主机里生成的 ~/.ssh/llmgate_deploy_ed25519（EnsureDeployKey，0600，私钥不出主机），
//       管理员把公钥加成仓库的 Deploy key。仓库地址须是 SSH 形式；ls-remote / clone 经 GIT_SSH_COMMAND
//       指定这把密钥（首次连接的 Git 主机公钥按 accept-new 记下），克隆后给仓库设同样的 core.sshCommand，
//       之后的 pull / push（含任务编排）都用它。
//     · token：设备上的 git 凭证（应只授权这一个仓库）写进主机上专用的 ~/.config/llmgate/git-credentials
//       （目录 0700、文件 0600，git-credential-store 的格式，只有这一行）。它不在 git 缺省查找的凭据文件
//       路径上（~/.git-credentials、~/.config/git/credentials），全局配了 credential.helper=store 也读不到
//       它，只由工作空间仓库的 credential.helper = store --file=… 引用（先设空值，挡掉全局 / 系统级的
//       helper）；使用者自己的凭据文件一概不碰。账号与令牌由设备按百分号编码成一整行、经 stdin 交给脚本，
//       脚本只用 shell 内建（read / printf）写同目录下的临时文件（umask 077、noclobber），不进 argv；
//       校验与克隆都指向临时文件，任何退出都由 trap 删掉它。暂存仓库配好 helper、探针通过后才把临时文件
//       mv 成凭据文件，随后的一步失败连凭据文件一起删（不留半配好的凭据）。令牌在主机上只落这一个文件
//       （和它同目录、脚本退出即删的临时文件），删除工作空间目录时一并删掉。
//       令牌在设备侧不入库明文、不进日志、不进审计 detail（§15.1）。
//   - 删除只认设备自己当初落成的那个路径形状：dir 布局 $HOME/workspaces/<name>；host 布局 $HOME/workspace，
//     并连带删 $HOME/.llmgate/worktrees、创建的标记与暂存目录和 token 形态的凭据文件。别的路径一律拒绝。
//   - 删除前检查（WorkspaceDeleteCheck）只读：工作空间根与各任务 worktree 里的仓库各有多少未提交改动、
//     哪些分支有没推送的提交、多少条 stash。
//
// 只有工作节点能开工作空间（store.AgentHost.AllowsWorkspaces）：模型服务节点、Firecracker 节点与受控纳管
// 的主机，全部入口先按类型拒绝（CodeKindNotAllowed），不连主机。

import (
	"context"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/llm-net/llm-gate/firmware/internal/agenthost"
	"github.com/llm-net/llm-gate/firmware/internal/store"
)

// 错误码（补充 devhost.go 的那组）。
const (
	// CodeWorkspaceDirExists：主机上已有同名目录 / ~/workspace（不是设备建的，不敢动）。
	CodeWorkspaceDirExists = "workspace_dir_exists"
	// CodeRepoUnreachable：主机连不上仓库（解析不了、超时、被拒）。
	CodeRepoUnreachable = "repo_unreachable"
	// CodeRepoAuthFailed：仓库要求认证而凭证不对或没给。
	CodeRepoAuthFailed = "repo_auth_failed"
	// CodeRepoNotFound：仓库不存在（或凭证看不到它）。
	CodeRepoNotFound = "repo_not_found"
	// CodeBranchNotFound：仓库里没有这个分支。
	CodeBranchNotFound = "branch_not_found"
	// CodeCloneFailed：校验通过但克隆失败（目录已收掉）。
	CodeCloneFailed = "clone_failed"
	// CodeDeployKeyMissing：deploy_key 形态而主机上没有 ~/.ssh/llmgate_deploy_ed25519（先 EnsureDeployKey）。
	CodeDeployKeyMissing = "deploy_key_missing"
	// CodeWorkspaceBusy：主机上上一次的 host 布局创建（SSH 已断而脚本还在跑）还没结束。
	CodeWorkspaceBusy = "workspace_busy"
)

// WorkspacesDir 是 dir 布局放工作空间的目录（相对 SSH 用户的家目录）。
const WorkspacesDir = "workspaces"

// HostWorkspaceDir 是 host 布局的工作空间根（相对家目录）。
const HostWorkspaceDir = "workspace"

// HostWorktreesDir 是 host 布局的任务 worktree 目录（相对家目录；与 internal/devtask 的 worktreeRoot 同形）。
const HostWorktreesDir = ".llmgate/worktrees"

// DeployKeyFile 是 deploy key 私钥在主机上的位置（相对家目录；公钥是同名 .pub）。
const DeployKeyFile = ".ssh/llmgate_deploy_ed25519"

// HostCreatingMarker 是 host 布局创建进行中的标记（相对家目录；内容是创建脚本的进程号）。
const HostCreatingMarker = ".llmgate/workspace.creating"

// HostStagingDir 是 host 布局 clone 的暂存目录（相对家目录）：全部做完才 mv 成 ~/workspace。
const HostStagingDir = ".llmgate/workspace.staging"

// GitCredentialsFile 是 token 形态的凭据文件（相对家目录）：专给工作空间仓库用，不在 git 缺省查找的路径上。
const GitCredentialsFile = ".config/llmgate/git-credentials"

// deploySSHCommand 是用 deploy key 连 Git 主机的 ssh 命令（git 经 shell 执行它，$HOME 在那时展开）：
// clone 时放进 GIT_SSH_COMMAND，克隆后写成仓库的 core.sshCommand。github.com / gitlab.com 的主机公钥随 VM
// 镜像预置在 /etc/ssh/ssh_known_hosts，其余 Git 主机首次连接时记下（accept-new）。
const deploySSHCommand = `ssh -i "$HOME/` + DeployKeyFile + `" -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new`

const (
	workspaceCheckWait  = 3 * time.Minute
	workspaceCloneWait  = 10 * time.Minute
	workspaceRemoveWait = 2 * time.Minute
	deployKeyWait       = time.Minute
	// deleteCheckOutputLimit 是删除前检查的输出上限（每个分支一行；超过即报错，不给残缺的结论）。
	deleteCheckOutputLimit = 1 << 20
)

// 脚本的首行：假主机凭它认出这是哪段脚本并读出参数。
const (
	workspaceMarker       = "# llmgate-workspace"
	workspaceRemoveMarker = "# llmgate-workspace-remove"
	workspaceCheckMarker  = "# llmgate-workspace-check"
	deployKeyMarker       = "# llmgate-deploy-key"
)

// 脚本的退出码：每一个对应一种可读的失败。
const (
	wsExitGitMissing   = 90
	wsExitDirExists    = 91
	wsExitRemoteError  = 92
	wsExitNoBranch     = 93
	wsExitMkdirFailed  = 94
	wsExitCloneFailed  = 95
	wsExitNoDeployKey  = 96
	wsExitSSHMissing   = 97
	wsExitCredFailed   = 98
	wsExitBusy         = 99
	dkExitNoKeygen     = 90
	dkExitKeygenFailed = 95
)

// WorkspaceRequest 是「创建工作空间」的入参。Name / RepoURL / Branch 须已经过 store 的
// Normalize* 收窄（这里再校验一遍：它们要拼进 shell 脚本）。
type WorkspaceRequest struct {
	HostID  int64
	Name    string
	RepoURL string
	Branch  string
	// Layout 是主机上的布局：空 = store.WorkspaceLayoutDir（存量形状 ~/workspaces/<name>）；
	// store.WorkspaceLayoutHost = 独占主机、根在 ~/workspace。
	Layout string
	// GitAuth 是仓库凭据的形态：空 = store.GitAuthHost。deploy_key / token 只用于 host 布局且带仓库。
	GitAuth string
	// Credential 是 git 凭证：host 形态下是克隆用的一次性凭证（nil = 不带）；token 形态必填，写进主机的
	// 凭据文件；deploy_key 形态必须为 nil。令牌只在本次请求内经 stdin 交给主机。
	Credential *store.CredentialSecret
}

// WorkspaceResult 是创建的结果。
type WorkspaceResult struct {
	Host *store.AgentHost
	// Path 是主机上落成的绝对路径。
	Path string
}

// scriptParams 是创建脚本的参数（都已过白名单）。
type scriptParams struct {
	Name, Repo, Branch string
	// Host 为真是 host 布局（根在 $HOME/workspace）。
	Host bool
	// Auth 是 git 凭据形态（store.GitAuth*）；dir 布局只有 host。
	Auth string
	// WithCred：host 形态带一次性凭证（stdin 前两行是账号与令牌）。
	WithCred bool
}

// workspaceScript 生成创建脚本：整段放进 sh -c '…'，里面没有单引号；名称、地址、分支都已收窄到能安全地
// 放进双引号。host 形态带凭证时前两行 stdin 是账号与令牌；token 形态第一行 stdin 是凭据文件的整行
// （https://账号:令牌@主机，已百分号编码）。git 的输出一律进 stderr：stdout 只报 path=（设备截取 stdout
// 有上限，冗长的 clone 输出不能把它挤掉）。
func workspaceScript(p scriptParams) string {
	var b strings.Builder
	if p.Host {
		fmt.Fprintf(&b, "%s name=%s url=%s branch=%s layout=%s auth=%s\n", workspaceMarker, p.Name, p.Repo, p.Branch, store.WorkspaceLayoutHost, p.Auth)
	} else {
		fmt.Fprintf(&b, "%s name=%s url=%s branch=%s\n", workspaceMarker, p.Name, p.Repo, p.Branch)
	}
	b.WriteString("export GIT_TERMINAL_PROMPT=0\n")
	switch {
	case p.Auth == store.GitAuthToken:
		b.WriteString("IFS= read -r GIT_LINE\n")
	case p.WithCred:
		b.WriteString("IFS= read -r GIT_USER; IFS= read -r GIT_TOKEN; export GIT_USER GIT_TOKEN\n")
		b.WriteString(`helper="!f() { printf \"username=%s\\npassword=%s\\n\" \"\$GIT_USER\" \"\$GIT_TOKEN\"; }; f"` + "\n")
		b.WriteString(`set -- -c credential.helper= -c credential.helper="$helper"` + "\n")
	}
	fmt.Fprintf(&b, "command -v git >/dev/null 2>&1 || exit %d\n", wsExitGitMissing)
	if p.Host {
		hostLayoutScript(&b, p)
	} else {
		dirLayoutScript(&b, p)
	}
	return b.String()
}

// lsRemoteLines 是先校验的那一步：ls-remote 不通就退出（92 / 93），stderr 带 git 的原话。
func lsRemoteLines(b *strings.Builder, p scriptParams) {
	ref := ""
	if p.Branch != "" {
		ref = "refs/heads/" + p.Branch
	}
	fmt.Fprintf(b, "out=$(git \"$@\" ls-remote --exit-code --heads -- \"%s\" %s 2>&1); rc=$?\n", p.Repo, ref)
	fmt.Fprintf(b, "if [ $rc -ne 0 ]; then printf \"%%s\\n\" \"$out\" >&2; [ $rc -eq 2 ] && exit %d; exit %d; fi\n", wsExitNoBranch, wsExitRemoteError)
}

// cloneLine 是 clone 进 dest 的那条命令（输出全进 stderr）；失败时先跑 onFail。
func cloneLine(b *strings.Builder, p scriptParams, dest, onFail string) {
	clone := "git \"$@\" clone"
	if p.Branch != "" {
		clone += " --branch \"" + p.Branch + "\""
	}
	fmt.Fprintf(b, "%s -- \"%s\" \"%s\" >&2 || { %sexit %d; }\n", clone, p.Repo, dest, onFail, wsExitCloneFailed)
}

// dirLayoutScript 是存量 dir 布局（~/workspaces/<name>，只有 host 形态）：校验、mkdir、clone，失败把目录收掉。
func dirLayoutScript(b *strings.Builder, p scriptParams) {
	fmt.Fprintf(b, "ws=\"$HOME/%s/%s\"\n", WorkspacesDir, p.Name)
	fmt.Fprintf(b, "[ -e \"$ws\" ] && exit %d\n", wsExitDirExists)
	if p.Repo != "" {
		lsRemoteLines(b, p)
	}
	fmt.Fprintf(b, "mkdir -p \"$HOME/%s\" && mkdir \"$ws\" || exit %d\n", WorkspacesDir, wsExitMkdirFailed)
	if p.Repo != "" {
		cloneLine(b, p, "$ws", "rm -rf \"$ws\"; ")
	}
	b.WriteString("printf \"path=%s\\n\" \"$ws\"\n")
}

// hostLayoutScript 是 host 布局（根 ~/workspace）：可重试的创建（标记 + 暂存目录，见文件头注释），三种 git 凭据。
func hostLayoutScript(b *strings.Builder, p scriptParams) {
	fmt.Fprintf(b, "ws=\"$HOME/%s\"; mk=\"$HOME/%s\"; st=\"$HOME/%s\"; tmp=\"\"; own=0; cfset=\"\"\n", HostWorkspaceDir, HostCreatingMarker, HostStagingDir)
	// 任何退出（含 HUP / INT / PIPE / TERM）都删临时凭据文件；own=1（这一次写下了标记、暂存目录还没挪到位）
	// 时连暂存目录与标记一起收，凭据文件已顶到位（cfset）的也删掉——不留半配好的凭据。
	b.WriteString("cleanup() { [ -z \"$tmp\" ] || rm -f -- \"$tmp\"; [ \"$own\" != 1 ] || { rm -rf -- \"$st\" \"$mk\"; [ -z \"$cfset\" ] || rm -f -- \"$cf\"; }; }\n")
	b.WriteString("trap cleanup EXIT; trap \"exit 129\" HUP; trap \"exit 130\" INT; trap \"exit 141\" PIPE; trap \"exit 143\" TERM\n")
	// 上一次创建留下的标记：写它的进程还活着（进程号对得上、命令行是本脚本）就答忙，等它自己收尾；否则是设备
	// 自己的残留——暂存目录不在说明上一次已挪成 ~/workspace 而结果没交到设备手里，连它与它引用的专用凭据文件
	// 一起收掉。
	b.WriteString("if [ -e \"$mk\" ]; then\n")
	b.WriteString("  pid=\"\"; IFS= read -r pid < \"$mk\"; case \"$pid\" in *[!0-9]*) pid=\"\";; esac\n")
	fmt.Fprintf(b, "  if [ -n \"$pid\" ] && [ \"$pid\" != \"$$\" ] && [ -r \"/proc/$pid/cmdline\" ]; then\n"+
		"    case \"$(tr \"\\000\" \" \" < \"/proc/$pid/cmdline\" 2>/dev/null)\" in *\"%s name=\"*) printf \"pid=%%s\\n\" \"$pid\" >&2; exit %d;; esac\n  fi\n",
		workspaceMarker, wsExitBusy)
	fmt.Fprintf(b, "  if [ ! -e \"$st\" ] && [ ! -L \"$st\" ]; then rm -rf -- \"$ws\" && rm -f -- \"$HOME/%s\" || exit %d; fi\n", GitCredentialsFile, wsExitMkdirFailed)
	fmt.Fprintf(b, "  rm -f -- \"$mk\" || exit %d\nfi\n", wsExitMkdirFailed)
	// 暂存目录在设备自己的 ~/.llmgate 下，有就收；~/workspace 在（没有标记）就是别人的，不动。
	fmt.Fprintf(b, "rm -rf -- \"$st\" || exit %d\n", wsExitMkdirFailed)
	fmt.Fprintf(b, "if [ -e \"$ws\" ] || [ -L \"$ws\" ]; then exit %d; fi\n", wsExitDirExists)
	switch p.Auth {
	case store.GitAuthDeployKey:
		fmt.Fprintf(b, "command -v ssh >/dev/null 2>&1 || exit %d\n", wsExitSSHMissing)
		fmt.Fprintf(b, "[ -f \"$HOME/%s\" ] || exit %d\n", DeployKeyFile, wsExitNoDeployKey)
		// deploySSHCommand 里的双引号与 $ 转义后放进双引号：变量里是原样的命令文本，$HOME 留给 git 的 shell 展开。
		fmt.Fprintf(b, "export GIT_SSH_COMMAND=\"%s\"\n", strings.NewReplacer(`"`, `\"`, `$`, `\$`).Replace(deploySSHCommand))
		b.WriteString("set --\n")
	case store.GitAuthToken:
		// 凭据行只经 shell 内建写进同目录（0700）的临时文件：umask 077、noclobber（已有的文件或符号链接不跟），
		// 令牌不进任何进程的 argv；工作空间目录不受这个 umask 影响（在子 shell 里）。
		fmt.Fprintf(b, "cdir=\"$HOME/%s\"; cf=\"$HOME/%s\"\n", path.Dir(GitCredentialsFile), GitCredentialsFile)
		fmt.Fprintf(b, "mkdir -p \"$cdir\" && chmod 700 \"$cdir\" || exit %d\n", wsExitCredFailed)
		b.WriteString("tmp=\"$cf.tmp-$$\"\n")
		fmt.Fprintf(b, "( umask 077; set -C; printf \"%%s\\n\" \"$GIT_LINE\" > \"$tmp\" ) || exit %d\n", wsExitCredFailed)
		b.WriteString(`set -- -c credential.helper= -c "credential.helper=store --file=\"$tmp\""` + "\n")
	}
	if p.Repo != "" {
		lsRemoteLines(b, p)
	}
	// 校验通过：写标记（own=1 起失败即收暂存目录与标记），再 clone / mkdir 进暂存目录。
	fmt.Fprintf(b, "mkdir -p \"$HOME/%s\" || exit %d\n", path.Dir(HostCreatingMarker), wsExitMkdirFailed)
	fmt.Fprintf(b, "own=1; printf \"%%s\\n\" \"$$\" > \"$mk\" || exit %d\n", wsExitMkdirFailed)
	if p.Repo != "" {
		cloneLine(b, p, "$st", "")
		switch p.Auth {
		case store.GitAuthDeployKey:
			fmt.Fprintf(b, "git -C \"$st\" config core.sshCommand \"$GIT_SSH_COMMAND\" || exit %d\n", wsExitCloneFailed)
		case store.GitAuthToken:
			// 空值先清掉继承来的 helper（全局 / 系统级），再只留专用凭据文件这一个。
			fmt.Fprintf(b, "git -C \"$st\" config credential.helper \"\" && git -C \"$st\" config --add credential.helper \"store --file=\\\"$cf\\\"\" || exit %d\n", wsExitCloneFailed)
		}
	} else {
		fmt.Fprintf(b, "mkdir \"$st\" || exit %d\n", wsExitMkdirFailed)
	}
	// 探针：设备还在等结果才往下走。SSH 这一趟已结束（超时、取消、放弃）时写不出去（SIGPIPE 或写失败），
	// 脚本按失败退出，trap 收掉暂存目录、标记与临时凭据文件，不留半成品给下一次。
	fmt.Fprintf(b, "printf \"staged=1\\n\" || exit %d\n", wsExitCloneFailed)
	if p.Auth == store.GitAuthToken {
		// 临时文件顶成凭据文件（同目录 rename）；cfset 先置上：之后任何一步失败，trap 连它一起删。
		fmt.Fprintf(b, "cfset=1; mv -f \"$tmp\" \"$cf\" || exit %d\n", wsExitCredFailed)
		b.WriteString("tmp=\"\"\n")
		fmt.Fprintf(b, "chmod 600 \"$cf\" || exit %d\n", wsExitCredFailed)
	}
	fmt.Fprintf(b, "if [ -e \"$ws\" ] || [ -L \"$ws\" ]; then exit %d; fi\n", wsExitDirExists)
	fmt.Fprintf(b, "mv \"$st\" \"$ws\" || exit %d\n", wsExitMkdirFailed)
	// 已到位：标记等 path= 交出去才删。交不出去（设备已走）时标记留着，下一次把这个没人认领的 ~/workspace
	// 当作设备自己的收掉重来。
	b.WriteString("own=0\nprintf \"path=%s\\n\" \"$ws\" && rm -f -- \"$mk\"\n")
}

// wsPathRE 是设备自己落成的路径应有的形状；删除与删除前检查只认它。
var wsPathRE = regexp.MustCompile(`^/[A-Za-z0-9._@/-]+$`)

// busyPIDRE 取答忙（99）时脚本报出的进程号。
var busyPIDRE = regexp.MustCompile(`(?m)^pid=([0-9]+)$`)

// credHostRE 是 token 形态凭据行里的主机（含端口）：凭据行经 stdin 交给脚本，主机名先收窄。
var credHostRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}(:[0-9]{1,5})?$`)

// workspaceDirs 按布局核对工作空间的路径形状，回根与任务 worktree 的上级目录：
//   - host 布局：根是 <家目录>/workspace，worktree 在 <家目录>/.llmgate/worktrees；
//   - dir 布局：根是 …/workspaces/<name>，worktree 在 …/workspaces/.llmgate/<name>（与 internal/devtask 的
//     worktreeRoot 同形）。
func workspaceDirs(ws *store.Workspace) (root, worktrees string, ok bool) {
	p := ws.Path
	if !wsPathRE.MatchString(p) || strings.Contains(p, "/../") || strings.Contains(p, "//") {
		return "", "", false
	}
	if ws.HostLayout() {
		home := path.Dir(p)
		if path.Clean(p) != p || path.Base(p) != HostWorkspaceDir || home == "/" {
			return "", "", false
		}
		return p, home + "/" + HostWorktreesDir, true
	}
	if !strings.HasSuffix(p, "/"+WorkspacesDir+"/"+ws.Name) {
		return "", "", false
	}
	return p, path.Dir(p) + "/.llmgate/" + ws.Name, true
}

// workspaceRemoveScript 生成删除脚本：worktrees 非空时（host 布局，root 是 <家目录>/workspace）连带删任务
// worktree 目录、创建的暂存目录与标记，以及 token 形态的专用凭据文件（主机上只有这一个工作空间用它）。
func workspaceRemoveScript(root, worktrees string) string {
	if worktrees == "" {
		return fmt.Sprintf("%s path=%s\nrm -rf -- \"%s\"\n", workspaceRemoveMarker, root, root)
	}
	home := path.Dir(root)
	return fmt.Sprintf("%s path=%s worktrees=%s\nrm -rf -- \"%s\" \"%s\" \"%s/%s\" && rm -f -- \"%s/%s\" \"%s/%s\"\n",
		workspaceRemoveMarker, root, worktrees, root, worktrees, home, HostStagingDir, home, HostCreatingMarker, home, GitCredentialsFile)
}

// workspaceHost 取主机行并要求它能开工作空间（只有工作节点）。
func (m *Manager) workspaceHost(ctx context.Context, id int64) (*store.AgentHost, error) {
	host, err := m.hostRow(ctx, id)
	if err != nil {
		return nil, err
	}
	if !host.AllowsWorkspaces() {
		return nil, &Error{Code: CodeKindNotAllowed, Msg: "只有工作节点才能开工作空间：算力节点、Firecracker 节点与仅受控的主机都不能。"}
	}
	return host, nil
}

// sshRepoURL 报告仓库地址是 SSH 形式（ssh://… 或 git@主机:路径）。
func sshRepoURL(repo string) bool {
	return strings.HasPrefix(repo, "ssh://") || (!strings.Contains(repo, "://") && strings.Contains(repo, "@") && strings.Contains(repo, ":"))
}

// credPercent 按 git-credential-store 的解码规则编码账号 / 令牌：非保留字符原样，其余一律 %XX（不用
// url.QueryEscape：git 不把 + 解成空格）。
func credPercent(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}

// CreateWorkspace 在工作节点上校验并创建一个工作空间目录（可选克隆仓库）。
func (m *Manager) CreateWorkspace(ctx context.Context, req WorkspaceRequest) (*WorkspaceResult, error) {
	host, err := m.workspaceHost(ctx, req.HostID)
	if err != nil {
		return nil, err
	}
	name, err := store.NormalizeWorkspaceName(req.Name)
	if err != nil {
		return nil, &Error{Code: CodeInvalidHost, Msg: err.Error()}
	}
	repo, err := store.NormalizeRepoURL(req.RepoURL)
	if err != nil {
		return nil, &Error{Code: CodeInvalidHost, Msg: err.Error()}
	}
	branch, err := store.NormalizeBranch(req.Branch)
	if err != nil {
		return nil, &Error{Code: CodeInvalidHost, Msg: err.Error()}
	}
	layout := req.Layout
	if layout == "" {
		layout = store.WorkspaceLayoutDir
	}
	auth := req.GitAuth
	if auth == "" {
		auth = store.GitAuthHost
	}
	if !store.ValidWorkspaceLayout(layout) {
		return nil, &Error{Code: CodeInvalidHost, Msg: "未知的工作空间布局：" + layout}
	}
	if !store.ValidGitAuth(auth) {
		return nil, &Error{Code: CodeInvalidHost, Msg: "未知的 git 凭据形态：" + auth}
	}
	if repo == "" && branch != "" {
		return nil, &Error{Code: CodeInvalidHost, Msg: "没有仓库地址时不能指定分支"}
	}
	if repo == "" && req.Credential != nil {
		return nil, &Error{Code: CodeInvalidHost, Msg: "没有仓库地址时不需要凭证"}
	}
	p := scriptParams{Name: name, Repo: repo, Branch: branch, Host: layout == store.WorkspaceLayoutHost, Auth: auth}
	stdin := ""
	if req.Credential != nil {
		if strings.ContainsAny(req.Credential.Username, "\r\n") || strings.ContainsAny(req.Credential.Plaintext(), "\r\n") {
			return nil, &Error{Code: CodeInvalidHost, Msg: "凭证含换行，无法交给主机"}
		}
	}
	switch auth {
	case store.GitAuthHost:
		if req.Credential != nil {
			p.WithCred = true
			stdin = req.Credential.Username + "\n" + req.Credential.Plaintext() + "\n"
		}
	case store.GitAuthDeployKey:
		if !p.Host || repo == "" {
			return nil, &Error{Code: CodeInvalidHost, Msg: "deploy key 只用于独占主机、带仓库地址的工作空间"}
		}
		if req.Credential != nil {
			return nil, &Error{Code: CodeInvalidHost, Msg: "deploy key 形态不需要 git 凭证"}
		}
		if !sshRepoURL(repo) {
			return nil, &Error{Code: CodeInvalidHost, Msg: "deploy key 只能用于 SSH 形式的仓库地址（git@主机:路径 或 ssh://…），请改填 SSH 地址或换用仓库令牌"}
		}
	case store.GitAuthToken:
		if !p.Host || repo == "" {
			return nil, &Error{Code: CodeInvalidHost, Msg: "仓库令牌只用于独占主机、带仓库地址的工作空间"}
		}
		if req.Credential == nil {
			return nil, &Error{Code: CodeInvalidHost, Msg: "仓库令牌形态须选一把 git 凭证"}
		}
		if req.Credential.Kind != store.CredentialKindGit || req.Credential.Username == "" || req.Credential.Plaintext() == "" {
			return nil, &Error{Code: CodeInvalidHost, Msg: "仓库令牌须是带账号与令牌的 git 凭证"}
		}
		u, err := url.Parse(repo)
		if !strings.HasPrefix(repo, "https://") || err != nil || !credHostRE.MatchString(u.Host) {
			return nil, &Error{Code: CodeInvalidHost, Msg: "仓库令牌只能用于 https:// 形式的仓库地址，请改填 https 地址或换用 deploy key"}
		}
		stdin = "https://" + credPercent(req.Credential.Username) + ":" + credPercent(req.Credential.Plaintext()) + "@" + u.Host + "\n"
	}
	wait := workspaceCheckWait
	if repo != "" {
		wait = workspaceCloneWait
	}
	ctx, cancel := context.WithTimeout(ctx, hostTimeout+wait)
	defer cancel()
	c, err := m.hosts.Open(ctx, host.ID)
	if err != nil {
		return nil, fromAgent(err)
	}
	defer c.Close()
	command := "/bin/sh -c '" + workspaceScript(p) + "'"
	out, stderr, code, err := m.run(ctx, c, command, stdin, wait)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, workspaceFailure(code, stderr, p)
	}
	wsPath := ""
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "path=") {
			wsPath = strings.TrimPrefix(strings.TrimSpace(line), "path=")
		}
	}
	if wsPath == "" {
		return nil, &Error{Code: CodeCommandFailed, Msg: "主机上的脚本没有报出工作空间路径" + tail(stderr)}
	}
	return &WorkspaceResult{Host: host, Path: wsPath}, nil
}

// workspaceFailure 把脚本的退出码与 stderr 翻成人话。stderr 里没有令牌（git 不回显它）。
func workspaceFailure(code int, stderr string, p scriptParams) error {
	repo, branch := p.Repo, p.Branch
	switch code {
	case wsExitGitMissing:
		return &Error{Code: CodeToolMissing, Msg: "主机上没有 git：请先在主机上装好 git，再重试这一步。"}
	case wsExitDirExists:
		if p.Host {
			return &Error{Code: CodeWorkspaceDirExists, Msg: "主机上已有 ~/workspace 目录（一台主机只放一个工作空间，设备不动不是自己建的目录）：请先在主机上把它挪走（例如改名为 ~/workspace.old）后重试。"}
		}
		return &Error{Code: CodeWorkspaceDirExists, Msg: "主机上已有同名目录（可能是先前删除空间时保留下来的）：请换一个名称，或在主机上清理该目录后重试。"}
	case wsExitNoBranch:
		if branch == "" {
			return &Error{Code: CodeBranchNotFound, Msg: "仓库里没有任何分支" + tail(stderr)}
		}
		return &Error{Code: CodeBranchNotFound, Msg: fmt.Sprintf("仓库里没有分支 %s", branch)}
	case wsExitRemoteError:
		low := strings.ToLower(stderr)
		switch {
		case strings.Contains(low, "host key verification failed"):
			return &Error{Code: CodeRepoUnreachable, Msg: "Git 主机的 SSH 公钥与主机上 known_hosts 里记的不符，已拒绝连接" + tail(stderr)}
		case strings.Contains(low, "authentication failed"), strings.Contains(low, "could not read username"),
			strings.Contains(low, "invalid username or password"), strings.Contains(low, "permission denied"),
			strings.Contains(low, "403"), strings.Contains(low, "401"):
			switch p.Auth {
			case store.GitAuthDeployKey:
				return &Error{Code: CodeRepoAuthFailed, Msg: "仓库拒绝了这把 deploy key：请确认已把公钥加成该仓库的 Deploy key（要推送就勾写权限）" + tail(stderr)}
			case store.GitAuthToken:
				return &Error{Code: CodeRepoAuthFailed, Msg: "仓库拒绝了这把令牌：令牌不对、过期或没有这个仓库的权限" + tail(stderr)}
			}
			return &Error{Code: CodeRepoAuthFailed, Msg: "仓库拒绝了访问：凭证不对、没有权限，或私有仓库没有选凭证" + tail(stderr)}
		case strings.Contains(low, "not found"), strings.Contains(low, "does not appear to be a git repository"),
			strings.Contains(low, "404"):
			return &Error{Code: CodeRepoNotFound, Msg: "找不到仓库 " + repo + tail(stderr)}
		}
		return &Error{Code: CodeRepoUnreachable, Msg: "主机连不上仓库 " + repo + tail(stderr)}
	case wsExitMkdirFailed:
		return &Error{Code: CodeCommandFailed, Msg: "在主机上创建目录失败" + tail(stderr)}
	case wsExitCloneFailed:
		return &Error{Code: CodeCloneFailed, Msg: "克隆仓库失败，已收回目录" + tail(stderr)}
	case wsExitNoDeployKey:
		return &Error{Code: CodeDeployKeyMissing, Msg: "主机上没有 deploy key（~/" + DeployKeyFile + "）：请先生成 deploy key 并把公钥加到仓库后重试。"}
	case wsExitSSHMissing:
		return &Error{Code: CodeToolMissing, Msg: "主机上没有 ssh 客户端：deploy key 形态要用它连 Git 主机，请先安装 openssh-client。"}
	case wsExitCredFailed:
		return &Error{Code: CodeCommandFailed, Msg: "在主机上写 git 凭据文件（~/" + GitCredentialsFile + "）失败，已收回目录" + tail(stderr)}
	case wsExitBusy:
		pid := ""
		if m := busyPIDRE.FindStringSubmatch(stderr); m != nil {
			pid = "（进程 " + m[1] + "）"
		}
		return &Error{Code: CodeWorkspaceBusy, Msg: "主机上上一次创建工作空间的脚本" + pid + "还在运行（设备那头已断开）：它结束时会自己收掉没做完的目录，请稍后重试；等不及可在主机上结束该进程后重试。"}
	}
	return &Error{Code: CodeCommandFailed, Msg: fmt.Sprintf("在主机上创建工作空间失败（退出码 %d）%s", code, tail(stderr))}
}

// RemoveWorkspaceDir 在主机上删掉一个工作空间目录。只认设备自己落成的路径形状（dir 布局
// …/workspaces/<name>；host 布局 <家目录>/workspace，连带删 <家目录>/.llmgate/worktrees、创建的暂存目录与
// 标记和 <家目录>/.config/llmgate/git-credentials），别的一律拒绝；目录本来就不在也算成功。
func (m *Manager) RemoveWorkspaceDir(ctx context.Context, ws *store.Workspace) (*store.AgentHost, error) {
	host, err := m.workspaceHost(ctx, ws.HostID)
	if err != nil {
		return nil, err
	}
	root, worktrees, ok := workspaceDirs(ws)
	if !ok {
		return nil, &Error{Code: CodeInvalidHost, Msg: "工作空间路径形态异常，请手工删除主机上的目录：" + ws.Path}
	}
	if !ws.HostLayout() {
		// dir 布局只删工作空间目录本身；任务 worktree 由 internal/devtask 删空间时收。
		worktrees = ""
	}
	ctx, cancel := context.WithTimeout(ctx, hostTimeout)
	defer cancel()
	c, err := m.hosts.Open(ctx, host.ID)
	if err != nil {
		return nil, fromAgent(err)
	}
	defer c.Close()
	_, stderr, code, err := m.run(ctx, c, "/bin/sh -c '"+workspaceRemoveScript(root, worktrees)+"'", "", workspaceRemoveWait)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, &Error{Code: CodeCommandFailed, Msg: "在主机上删除目录失败" + tail(stderr)}
	}
	return host, nil
}

// ---- deploy key ----

// deployKeyScript 生成 deploy key 脚本：~/.ssh/llmgate_deploy_ed25519 不在才生成（幂等），私钥 0600、
// ~/.ssh 0700；只回公钥行，私钥不出主机。公钥文件丢了按私钥补回。
func deployKeyScript() string {
	var b strings.Builder
	b.WriteString(deployKeyMarker + "\n")
	fmt.Fprintf(&b, "command -v ssh-keygen >/dev/null 2>&1 || exit %d\n", dkExitNoKeygen)
	fmt.Fprintf(&b, "mkdir -p \"$HOME/.ssh\" && chmod 700 \"$HOME/.ssh\" || exit %d\n", wsExitMkdirFailed)
	fmt.Fprintf(&b, "key=\"$HOME/%s\"\n", DeployKeyFile)
	fmt.Fprintf(&b, "if [ ! -f \"$key\" ]; then rm -f \"$key.pub\"; ssh-keygen -q -t ed25519 -N \"\" -C llmgate-deploy -f \"$key\" </dev/null >/dev/null 2>&1 || exit %d; fi\n", dkExitKeygenFailed)
	fmt.Fprintf(&b, "chmod 600 \"$key\" || exit %d\n", dkExitKeygenFailed)
	fmt.Fprintf(&b, "[ -s \"$key.pub\" ] || ssh-keygen -y -f \"$key\" > \"$key.pub\" 2>/dev/null || exit %d\n", dkExitKeygenFailed)
	b.WriteString("IFS= read -r pub < \"$key.pub\"\nprintf \"pub=%s\\n\" \"$pub\"\n")
	return b.String()
}

// EnsureDeployKey 在工作节点上确保有一把 deploy key（~/.ssh/llmgate_deploy_ed25519，没有才生成），回它的
// 公钥行（authorized_keys 单行，给管理员加成仓库的 Deploy key）。私钥只在主机上。
func (m *Manager) EnsureDeployKey(ctx context.Context, hostID int64) (string, error) {
	host, err := m.workspaceHost(ctx, hostID)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, hostTimeout)
	defer cancel()
	c, err := m.hosts.Open(ctx, host.ID)
	if err != nil {
		return "", fromAgent(err)
	}
	defer c.Close()
	out, stderr, code, err := m.run(ctx, c, "/bin/sh -c '"+deployKeyScript()+"'", "", deployKeyWait)
	if err != nil {
		return "", err
	}
	switch code {
	case 0:
	case dkExitNoKeygen:
		return "", &Error{Code: CodeToolMissing, Msg: "主机上没有 ssh-keygen：请先安装 OpenSSH 客户端（openssh-client）后重试。"}
	default:
		return "", &Error{Code: CodeCommandFailed, Msg: fmt.Sprintf("在主机上生成 deploy key 失败（退出码 %d）%s", code, tail(stderr))}
	}
	pub := ""
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "pub="); ok {
			pub = strings.TrimSpace(v)
		}
	}
	key, _, _, rest, err := ssh.ParseAuthorizedKey([]byte(pub))
	if pub == "" || len(pub) > 1024 || err != nil || key.Type() != ssh.KeyAlgoED25519 || len(rest) != 0 {
		return "", &Error{Code: CodeCommandFailed, Msg: "主机报出的 deploy key 公钥形态异常"}
	}
	return pub, nil
}

// ---- 删除前检查 ----

// DeleteCheck 是删除前检查的结果：工作空间根在不在，以及根与各任务 worktree 里的 git 仓库各自有没有会随
// 目录丢掉的东西。只列是 git 仓库的目录（根不是仓库时 Repos 里没有它）。
type DeleteCheck struct {
	Exists bool        `json:"exists"`
	Repos  []RepoCheck `json:"repos"`
}

// RepoCheck 是一个仓库的检查结果：
//   - Dirty：`git status --porcelain` 的行数（未提交的改动，含未跟踪文件）；
//   - Unpushed：有没推送提交的分支（短名）。工作空间根列出全部本地分支里「领先上游」或「没有上游、且有不在
//     任何远端分支上的提交」的；worktree 只看它自己检出的分支（与根的清单可能重复，标出在哪个 worktree 里）。
//     HEAD 游离且有不在任何分支 / 远端上的提交时记一条 "HEAD"；
//   - Stashes：stash 条数（stash 是整个仓库共用的，只在根上数，worktree 为 0）。
type RepoCheck struct {
	Path     string   `json:"path"`
	Worktree bool     `json:"worktree"`
	Dirty    int      `json:"dirty"`
	Unpushed []string `json:"unpushed"`
	Stashes  int      `json:"stashes"`
}

// deleteCheckScript 生成删除前检查脚本（只读：GIT_OPTIONAL_LOCKS=0，status 不回写索引）。输出一行一个字段：
// exists=0|1，然后每个仓库 repo=<路径> 开头，接 kind=root|worktree、dirty=<n>、若干 unpushed=<完整引用名 | HEAD>、
// stashes=<n>。引用名不含换行与空格（git check-ref-format），路径过了白名单；worktree 目录名带换行的跳过。
func deleteCheckScript(root, worktrees string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s root=%s worktrees=%s\n", workspaceCheckMarker, root, worktrees)
	b.WriteString("export GIT_TERMINAL_PROMPT=0 GIT_OPTIONAL_LOCKS=0\n")
	fmt.Fprintf(&b, "command -v git >/dev/null 2>&1 || exit %d\n", wsExitGitMissing)
	b.WriteString(`unpushed() {
  if [ -n "$3" ] && git -C "$1" rev-parse --verify --quiet "$3^{commit}" >/dev/null 2>&1; then
    n=$(git -C "$1" rev-list --count "$3..$2" 2>/dev/null)
  else
    n=$(git -C "$1" rev-list --count "$2" --not --remotes 2>/dev/null)
  fi
  [ "${n:-0}" -gt 0 ] 2>/dev/null && printf "unpushed=%s\n" "$2"
  return 0
}
report() {
  [ -e "$1/.git" ] || return 0
  git -C "$1" rev-parse --git-dir >/dev/null 2>&1 || return 0
  printf "repo=%s\nkind=%s\n" "$1" "$2"
  printf "dirty=%s\n" "$(git -C "$1" status --porcelain 2>/dev/null | wc -l | tr -d " ")"
  if [ "$2" = root ]; then
    git -C "$1" for-each-ref --format="%(refname) %(upstream)" refs/heads/ 2>/dev/null | while read -r ref up; do unpushed "$1" "$ref" "$up"; done
  else
    ref=$(git -C "$1" symbolic-ref -q HEAD 2>/dev/null)
    [ -n "$ref" ] && unpushed "$1" "$ref" "$(git -C "$1" for-each-ref --format="%(upstream)" "$ref" 2>/dev/null)"
  fi
  if ! git -C "$1" symbolic-ref -q HEAD >/dev/null 2>&1; then
    n=$(git -C "$1" rev-list --count HEAD --not --branches --remotes 2>/dev/null)
    [ "${n:-0}" -gt 0 ] 2>/dev/null && printf "unpushed=HEAD\n"
  fi
  if [ "$2" = root ]; then printf "stashes=%s\n" "$(git -C "$1" stash list 2>/dev/null | wc -l | tr -d " ")"; fi
  return 0
}
`)
	fmt.Fprintf(&b, "if [ -e \"%s\" ]; then printf \"exists=1\\n\"; report \"%s\" root; else printf \"exists=0\\n\"; fi\n", root, root)
	fmt.Fprintf(&b, "for d in \"%s\"/*; do\n  [ -d \"$d\" ] || continue\n  case \"$d\" in *\"\n\"*) continue;; esac\n  report \"$d\" worktree\ndone\nexit 0\n", worktrees)
	return b.String()
}

// parseDeleteCheck 读删除前检查的输出（一行一个字段，按 repo= 分段；值原样保留，分支名可含 = 等字符）。
func parseDeleteCheck(out string) *DeleteCheck {
	dc := &DeleteCheck{Repos: []RepoCheck{}}
	cur := -1
	for _, line := range strings.Split(out, "\n") {
		key, value, ok := strings.Cut(strings.TrimRight(line, "\r"), "=")
		if !ok {
			continue
		}
		if key == "exists" {
			dc.Exists = value == "1"
			continue
		}
		if key == "repo" {
			dc.Repos = append(dc.Repos, RepoCheck{Path: value, Unpushed: []string{}})
			cur = len(dc.Repos) - 1
			continue
		}
		if cur < 0 {
			continue
		}
		r := &dc.Repos[cur]
		switch key {
		case "kind":
			r.Worktree = value == "worktree"
		case "dirty":
			r.Dirty, _ = strconv.Atoi(strings.TrimSpace(value))
		case "unpushed":
			if value != "" {
				r.Unpushed = append(r.Unpushed, strings.TrimPrefix(value, "refs/heads/"))
			}
		case "stashes":
			r.Stashes, _ = strconv.Atoi(strings.TrimSpace(value))
		}
	}
	return dc
}

// WorkspaceDeleteCheck 在删除工作空间前只读地检查主机上的目录：根（host 布局 ~/workspace；dir 布局 ws.Path）
// 在不在，根与各任务 worktree（host 布局 ~/.llmgate/worktrees/*；dir 布局 …/workspaces/.llmgate/<name>/*）里的
// 仓库有多少未提交改动、哪些分支没推送、多少条 stash。不改主机上的任何东西。
func (m *Manager) WorkspaceDeleteCheck(ctx context.Context, ws *store.Workspace) (*DeleteCheck, error) {
	if !ws.OnHost() {
		return nil, &Error{Code: CodeInvalidHost, Msg: "这个工作空间不在工作节点上，没有可检查的主机目录"}
	}
	host, err := m.workspaceHost(ctx, ws.HostID)
	if err != nil {
		return nil, err
	}
	root, worktrees, ok := workspaceDirs(ws)
	if !ok {
		return nil, &Error{Code: CodeInvalidHost, Msg: "工作空间路径形态异常，无法检查：" + ws.Path}
	}
	ctx, cancel := context.WithTimeout(ctx, hostTimeout+workspaceCheckWait)
	defer cancel()
	c, err := m.hosts.Open(ctx, host.ID)
	if err != nil {
		return nil, fromAgent(err)
	}
	defer c.Close()
	res, err := c.Run(ctx, agenthost.RunRequest{Command: "/bin/sh -c '" + deleteCheckScript(root, worktrees) + "'",
		Timeout: workspaceCheckWait, OutputLimit: deleteCheckOutputLimit})
	if err != nil {
		return nil, fromAgent(err)
	}
	switch {
	case res.ExitCode == wsExitGitMissing:
		return nil, &Error{Code: CodeToolMissing, Msg: "主机上没有 git，无法检查未提交的改动：请先在这个工作空间的「工具配置」页安装。"}
	case res.ExitCode != 0:
		return nil, &Error{Code: CodeCommandFailed, Msg: fmt.Sprintf("在主机上检查工作空间失败（退出码 %d）%s", res.ExitCode, tail(res.Stderr))}
	case res.Truncated:
		return nil, &Error{Code: CodeCommandFailed, Msg: "主机上的检查输出过长，没有给出完整结论"}
	}
	return parseDeleteCheck(res.Stdout), nil
}
