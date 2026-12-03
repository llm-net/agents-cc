package devtask

// 节点上的 Git 与命令：每个任务一个分支 llmgate/t<seq>-<slug> 与一个 worktree（工作空间目录之外，按布局：
// host 布局（独占主机）在 ~/.llmgate/worktrees/t<seq>；dir 布局在 <工作空间的上级>/.llmgate/<空间名>/t<seq>），
// 建分支、准备命令、检查命令、提交、rebase、推送、更新本地检出、收尾全在这里。
//
// 脚本都是固件内嵌的固定文本，经 SSH 以 `/bin/sh -s` 从 stdin 交给节点（不进 argv）。拼进脚本的路径、
// 分支名先过白名单；准备 / 检查命令、提交说明、git 凭证这类任意文本以 base64 字面量嵌进脚本、在节点上
// 解码进变量，从不经 shell 再解释（准备 / 检查命令本身由设置写明，在 worktree 里经登录 shell 执行，与在
// 终端里敲同效）。整段脚本包在一个花括号里：shell 先读完整段再执行，里面的命令读 stdin 读到的是 /dev/null。
//
// 推送凭证按工作空间的 git 凭据形态（workspaces.git_auth）：
//   - host：沿用建空间时的一次性 credential.helper（internal/devhost/workspace.go）——凭 workspaces.credential_id
//     关联的凭证行，账号与令牌只存在于脚本进程的环境变量里，不进 argv、不进仓库配置、不落盘；没有关联凭证时
//     用节点自己的凭据；
//   - deploy_key / token：建空间时已写进仓库配置（core.sshCommand / credential.helper，worktree 共用仓库配置），
//     设备不再注入。
//
// 本文件不写日志：输出里可能有任何东西（§15.1），需要时进任务事件。

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/store"
)

// 脚本的退出码。
const (
	exitNotGit        = 91
	exitFetchFailed   = 92
	exitNoBase        = 93
	exitWorktree      = 94
	exitNoDir         = 95
	exitAddFailed     = 96
	exitCommitFailed  = 97
	exitConflict      = 98
	exitPushFailed    = 99
	exitTimeoutCoreut = 124
)

const (
	// gitTimeout 是一段 Git 脚本（fetch / worktree / 提交 / rebase / 推送）的上限。
	gitTimeout = 10 * time.Minute
	// outputTail 是命令输出在任务事件里保留的尾段。
	outputTail = 16 << 10
	// diffInline 是随审查指令内联的 diff 上限，超过只给文件清单与统计。
	diffInline = 200 << 10
	// marker 是脚本给设备的机读行前缀。
	marker = "@llmgate:"
	// diffMarker 分开 diff 统计与 diff 正文。
	diffMarker = "@@LLMGATE-DIFF@@"
)

var (
	// wsPathRE 与 devhost 删除工作空间时认的路径形状相同：设备自己落成的 $HOME/workspaces/<name>（dir 布局）或
	// $HOME/workspace（host 布局）。
	wsPathRE = regexp.MustCompile(`^/[A-Za-z0-9._@/-]+$`)
	// branchRE 与 store 的分支名白名单同形。
	branchRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
	// shaRE 是提交哈希。
	shaRE = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
)

// worktreePath 是任务的 worktree 路径：<worktreeRoot>/t<seq>。
func worktreePath(ws store.Workspace, seq int64) (string, error) {
	root, err := worktreeRoot(ws)
	if err != nil {
		return "", err
	}
	return root + "/t" + strconv.FormatInt(seq, 10), nil
}

// worktreeRoot 是一个工作空间全部 worktree 的上级目录（与 internal/devhost 的 workspaceDirs 同形）：
//   - host 布局：工作空间根是 <家目录>/workspace，worktree 在 <家目录>/.llmgate/worktrees（主机只有这一个工作空间，
//     整个目录都归它）；
//   - dir 布局：工作空间目录的上级（~/workspaces）下的 .llmgate/<空间名>。.llmgate 不是合法的空间名（空间名以
//     字母数字开头），不会与空间目录冲突。
func worktreeRoot(ws store.Workspace) (string, error) {
	p := ws.Path
	if !wsPathRE.MatchString(p) || strings.Contains(p, "/../") || strings.Contains(p, "//") {
		return "", fmt.Errorf("工作空间路径形态异常：%s", p)
	}
	if ws.HostLayout() {
		home := path.Dir(p)
		if path.Clean(p) != p || path.Base(p) != "workspace" || home == "/" {
			return "", fmt.Errorf("工作空间路径形态异常：%s", p)
		}
		return home + "/.llmgate/worktrees", nil
	}
	if !strings.HasSuffix(p, "/workspaces/"+ws.Name) {
		return "", fmt.Errorf("工作空间路径形态异常：%s", p)
	}
	return path.Dir(p) + "/.llmgate/" + ws.Name, nil
}

// q 按 POSIX sh 单引号规则引用。
func q(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// b64 是把任意文本解码进变量 name 的一行（文本以 base64 字面量嵌进脚本，不经 shell 解释）。
func b64(name, value string) string {
	return name + "=$(printf '%s' " + q(base64.StdEncoding.EncodeToString([]byte(value))) + " | base64 -d)"
}

// wrap 把脚本正文包进花括号：shell 读完整段再执行，stdin 换成 /dev/null，stderr 并进 stdout。没有配置
// 身份的节点用固定的 Agents Gate 身份提交（rebase 也要提交者身份）。
func wrap(body string) string {
	return "{\nexec </dev/null 2>&1\nexport GIT_TERMINAL_PROMPT=0\n" +
		"git config user.email >/dev/null 2>&1 || export GIT_AUTHOR_NAME='Agents Gate' GIT_AUTHOR_EMAIL=llmgate@localhost GIT_COMMITTER_NAME='Agents Gate' GIT_COMMITTER_EMAIL=llmgate@localhost\n" +
		body + "\n}\n"
}

// credLines 设好一次性的 credential.helper（没有凭证时 "$@" 为空）；之后的 git 命令写成 git "$@" …。
func credLines(cred *store.CredentialSecret) string {
	if cred == nil {
		return "set --\n"
	}
	return b64("GIT_USER", cred.Username) + "\n" + b64("GIT_TOKEN", cred.Plaintext()) + "\nexport GIT_USER GIT_TOKEN\n" +
		`helper='!f() { printf "username=%s\npassword=%s\n" "$GIT_USER" "$GIT_TOKEN"; }; f'` + "\n" +
		`set -- -c credential.helper= -c "credential.helper=$helper"` + "\n"
}

// targetLines 设 $target：有 origin 时是 refs/remotes/origin/$base，否则是本地分支。
const targetLines = `if git remote get-url origin >/dev/null 2>&1; then remote=1; target="refs/remotes/origin/$base"; else remote=0; target="refs/heads/$base"; fi
`

// scriptResult 是一段脚本的结果：out 是 stdout 与 stderr 合并后的尾段（去掉交互 shell 的噪音），vals 是机读行。
type scriptResult struct {
	out      string
	code     int
	timedOut bool
	dur      time.Duration
	vals     map[string]string
}

// runScript 在节点上以 /bin/sh -s 跑一段脚本（经 Start：没有 Run 的 15 分钟上限），输出只留尾段 limit。
func (k *Kernel) runScript(ctx context.Context, hostID int64, script string, timeout time.Duration, limit int) (scriptResult, error) {
	started := time.Now()
	conn, err := k.hosts.Open(ctx, hostID)
	if err != nil {
		return scriptResult{}, err
	}
	defer conn.Close()
	stream, err := conn.Start("/bin/sh -s")
	if err != nil {
		return scriptResult{}, err
	}
	go func() {
		_, _ = io.WriteString(stream.Stdin, script)
		_ = stream.Stdin.Close()
	}()
	buf := &tailBuf{limit: limit}
	read := make(chan struct{})
	go func() {
		_, _ = io.Copy(buf, stream.Stdout)
		close(read)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	res := scriptResult{}
	select {
	case <-stream.Done():
	case <-timer.C:
		res.timedOut = true
	case <-ctx.Done():
		res.timedOut = true
	}
	stream.Close(3 * time.Second)
	select {
	case <-read:
	case <-time.After(3 * time.Second):
	}
	code, ok := stream.ExitCode()
	switch {
	case res.timedOut:
		res.code = -1
	case !ok:
		return res, errors.New("与节点的连接中断，没有拿到脚本的退出码")
	default:
		res.code = code
	}
	if code == exitTimeoutCoreut && ok {
		res.timedOut = true
	}
	res.dur = time.Since(started)
	res.out, res.vals = parseOutput(buf.String())
	return res, nil
}

// parseOutput 分出机读行（@llmgate:key=value；num 可以多行，按行累积），其余是给人看的输出（去掉交互 shell
// 没有终端时的噪音）。
func parseOutput(raw string) (string, map[string]string) {
	vals := map[string]string{}
	var keep []string
	for _, line := range strings.Split(raw, "\n") {
		if rest, ok := strings.CutPrefix(line, marker); ok {
			k, v, _ := strings.Cut(rest, "=")
			if k == "num" {
				// 一个文件一行（名字里可能有空格），原样累积。
				vals[k] += v + "\n"
				continue
			}
			vals[k] = strings.TrimSpace(v)
			continue
		}
		if strings.Contains(line, "no job control in this shell") || strings.Contains(line, "cannot set terminal process group") ||
			strings.Contains(line, "Inappropriate ioctl for device") {
			continue
		}
		keep = append(keep, line)
	}
	return strings.TrimRight(strings.Join(keep, "\n"), "\n"), vals
}

// tailBuf 只留最后 limit 字节。
type tailBuf struct {
	mu    sync.Mutex
	buf   []byte
	limit int
}

func (t *tailBuf) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.limit; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

func (t *tailBuf) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// credential 取工作空间关联的 git 凭证（一次性注入给 fetch / push）；没有关联时 nil。deploy_key / token 形态的
// 凭据已在仓库配置里，不注入（注入的 -c credential.helper= 反倒会盖掉仓库配置里的凭据文件）。
func (k *Kernel) credential(ctx context.Context, ws store.Workspace) (*store.CredentialSecret, error) {
	if ws.CredentialID == "" || (ws.GitAuth != "" && ws.GitAuth != store.GitAuthHost) {
		return nil, nil
	}
	c, err := k.st.GetCredentialSecret(ctx, ws.CredentialID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if strings.ContainsAny(c.Username, "\r\n") || strings.ContainsAny(c.Plaintext(), "\r\n") {
		return nil, errors.New("凭证含换行，无法交给节点")
	}
	return &c, nil
}

// setup 是派发时建分支与 worktree 的结果。
type setup struct {
	base, start string
	reused      bool
}

// setupWorktree 在节点上 fetch、从 origin/<base>（没有远端时从本地分支尖）建任务分支与 worktree。worktree 已在
// 就沿用（重启后续做）。base 为空时取远端的缺省分支，再没有就取工作空间检出的当前分支。
func (k *Kernel) setupWorktree(ctx context.Context, ws store.Workspace, t *store.DevTask) (setup, error) {
	cred, err := k.credential(ctx, ws)
	if err != nil {
		return setup{}, err
	}
	var b strings.Builder
	b.WriteString("ws=" + q(ws.Path) + "; wt=" + q(t.Worktree) + "; br=" + q(t.Branch) + "; base=" + q(t.BaseBranch) + "\n")
	b.WriteString(credLines(cred))
	fmt.Fprintf(&b, `cd -- "$ws" || exit %d
git rev-parse --is-inside-work-tree >/dev/null 2>&1 || exit %d
if [ -z "$base" ]; then
  base=$(git symbolic-ref --quiet --short refs/remotes/origin/HEAD 2>/dev/null); base=${base#origin/}
  [ -n "$base" ] || base=$(git symbolic-ref --quiet --short HEAD 2>/dev/null)
  [ -n "$base" ] || exit %d
fi
echo "%sbase=$base"
`, exitNoDir, exitNotGit, exitNoBase, marker)
	b.WriteString(targetLines)
	fmt.Fprintf(&b, `if [ "$remote" = 1 ]; then git "$@" fetch --quiet origin "refs/heads/$base:refs/remotes/origin/$base" || exit %d; fi
start=$(git rev-parse --verify --quiet "$target^{commit}") || exit %d
echo "%sstart=$start"
if [ -e "$wt/.git" ]; then echo "%sreused=1"; exit 0; fi
mkdir -p -- "$(dirname -- "$wt")" || exit %d
git worktree prune
if git show-ref --verify --quiet "refs/heads/$br"; then
  git worktree add --quiet "$wt" "$br" || exit %d
else
  git worktree add --quiet -b "$br" "$wt" "$start" || exit %d
fi
`, exitFetchFailed, exitNoBase, marker, marker, exitWorktree, exitWorktree, exitWorktree)
	res, err := k.runScript(ctx, ws.HostID, wrap(b.String()), gitTimeout, outputTail)
	if err != nil {
		return setup{}, fmt.Errorf("连不上工作节点：%w", err)
	}
	if res.code != 0 {
		return setup{}, gitFailure("建任务分支与 worktree", res)
	}
	s := setup{base: res.vals["base"], start: res.vals["start"], reused: res.vals["reused"] == "1"}
	if !branchRE.MatchString(s.base) || !shaRE.MatchString(s.start) {
		return setup{}, fmt.Errorf("节点报出的基线分支或提交形态异常：%q %q", s.base, s.start)
	}
	return s, nil
}

// gitFailure 按退出码说明脚本失败，附输出尾段。
func gitFailure(what string, res scriptResult) error {
	msg := what + "失败"
	switch {
	case res.timedOut:
		msg += "（超时）"
	case res.code == exitNoDir:
		msg += "：目录在节点上不存在"
	case res.code == exitNotGit:
		msg += "：工作空间不是 Git 仓库"
	case res.code == exitFetchFailed:
		msg += "：git fetch 失败"
	case res.code == exitNoBase:
		msg += "：找不到基线分支"
	case res.code == exitWorktree:
		msg += "：建 worktree 失败"
	case res.code == exitAddFailed:
		msg += "：git add 失败"
	case res.code == exitCommitFailed:
		msg += "：git commit 失败"
	case res.code == exitConflict:
		msg += "：有冲突"
	case res.code == exitPushFailed:
		msg += "：git push 失败"
	default:
		msg += fmt.Sprintf("（退出码 %d）", res.code)
	}
	if out := strings.TrimSpace(tail(res.out, 2000)); out != "" {
		msg += "：" + out
	}
	return errors.New(msg)
}

// cmdResult 是准备 / 检查命令的结果（进任务事件与检查结论）。
type cmdResult struct {
	Ran        bool   `json:"ran"`
	ExitCode   int    `json:"exit_code"`
	TimedOut   bool   `json:"timed_out,omitempty"`
	DurationMS int64  `json:"duration_ms"`
	Output     string `json:"output,omitempty"`
	Error      string `json:"error,omitempty"`
}

// runCommand 在目录 dir 里经登录交互 shell 跑一条设置里写明的命令（与在终端里敲同效），上限 timeout，
// 输出留尾段。节点有 coreutils timeout 时由它收整棵进程树，没有就靠断开会话。
func (k *Kernel) runCommand(ctx context.Context, hostID int64, dir, command string, timeout time.Duration) cmdResult {
	secs := int(timeout / time.Second)
	body := "LLMGATE_WT=" + q(dir) + "; export LLMGATE_WT\n" +
		fmt.Sprintf("[ -d \"$LLMGATE_WT\" ] || exit %d\n", exitNoDir) +
		b64("LLMGATE_CMD", command) + "\nexport LLMGATE_CMD\n" +
		"set --\ncommand -v timeout >/dev/null 2>&1 && set -- timeout -k 10 " + strconv.Itoa(secs) + "\n" +
		`"$@" "${SHELL:-/bin/sh}" -lic 'cd -- "$LLMGATE_WT" || exit 95; eval "$LLMGATE_CMD"'` + "\n"
	res, err := k.runScript(ctx, hostID, wrap(body), timeout+30*time.Second, outputTail)
	if err != nil {
		return cmdResult{Ran: true, ExitCode: -1, Error: "连不上工作节点：" + err.Error()}
	}
	out := cmdResult{Ran: true, ExitCode: res.code, TimedOut: res.timedOut, DurationMS: res.dur.Milliseconds(), Output: tail(res.out, outputTail)}
	if res.code == exitNoDir {
		out.Error = "目录在节点上不存在"
	}
	return out
}

// changes 是任务相对基线的改动：文件清单与增删行数。
type changes struct {
	mergeBase string
	files     []string
	added     int
	deleted   int
}

// collectChanges 在 worktree 里 git add -A（执行者不提交，改动都在工作树里），对照任务分支与目标分支的
// merge-base 列改动的文件（rebase 之后基线随之前移）。
func (k *Kernel) collectChanges(ctx context.Context, ws store.Workspace, t *store.DevTask) (changes, error) {
	var b strings.Builder
	b.WriteString("wt=" + q(t.Worktree) + "; base=" + q(t.BaseBranch) + "; fallback=" + q(t.BaseCommit) + "\n")
	fmt.Fprintf(&b, "cd -- \"$wt\" || exit %d\ngit add -A || exit %d\n", exitNoDir, exitAddFailed)
	b.WriteString(targetLines)
	b.WriteString(`mb=$(git merge-base HEAD "$target" 2>/dev/null) || mb="$fallback"
echo "` + marker + `mergebase=$mb"
git -c core.quotePath=false diff --cached --no-renames --numstat "$mb" | sed 's/^/` + marker + `num=/'
`)
	res, err := k.runScript(ctx, ws.HostID, wrap(b.String()), gitTimeout, 4<<20)
	if err != nil {
		return changes{}, fmt.Errorf("连不上工作节点：%w", err)
	}
	if res.code != 0 {
		return changes{}, gitFailure("列改动", res)
	}
	c := changes{mergeBase: res.vals["mergebase"]}
	for _, line := range strings.Split(res.vals["num"], "\n") {
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		a, _ := strconv.Atoi(parts[0])
		d, _ := strconv.Atoi(parts[1])
		c.added += a
		c.deleted += d
		c.files = append(c.files, parts[2])
	}
	return c, nil
}

// diffText 取给审查者的 diff：先统计、再正文；正文超过 diffInline 时只给统计。
func (k *Kernel) diffText(ctx context.Context, ws store.Workspace, t *store.DevTask, mergeBase string) (stat, diff string, truncated bool, err error) {
	var b strings.Builder
	b.WriteString("wt=" + q(t.Worktree) + "; mb=" + q(mergeBase) + "\n")
	fmt.Fprintf(&b, "cd -- \"$wt\" || exit %d\ngit add -A || exit %d\n", exitNoDir, exitAddFailed)
	b.WriteString(`git -c core.quotePath=false diff --cached --no-renames --stat=160 "$mb"
echo "` + diffMarker + `"
git -c core.quotePath=false diff --cached --no-renames "$mb" | head -c ` + strconv.Itoa(diffInline+1) + `
`)
	res, err := k.runScript(ctx, ws.HostID, wrap(b.String()), gitTimeout, diffInline+(64<<10))
	if err != nil {
		return "", "", false, fmt.Errorf("连不上工作节点：%w", err)
	}
	if res.code != 0 {
		return "", "", false, gitFailure("取 diff", res)
	}
	stat, diff, _ = strings.Cut(res.out, diffMarker)
	diff = strings.TrimPrefix(diff, "\n")
	if len(diff) > diffInline {
		return strings.TrimSpace(stat), "", true, nil
	}
	return strings.TrimSpace(stat), diff, false, nil
}

// commit 在 worktree 里 git add -A 并以 message 提交（没有要提交的就不提交），返回 HEAD。执行者不提交，
// 提交只由内核做；已提交过（重启后续做）时照样返回 HEAD。
func (k *Kernel) commit(ctx context.Context, ws store.Workspace, t *store.DevTask, message string) (string, error) {
	var b strings.Builder
	b.WriteString("wt=" + q(t.Worktree) + "\n")
	fmt.Fprintf(&b, "cd -- \"$wt\" || exit %d\ngit add -A || exit %d\n", exitNoDir, exitAddFailed)
	b.WriteString("if ! git diff --cached --quiet; then\n  " + b64("MSG", message) + "\n")
	fmt.Fprintf(&b, "  printf '%%s\\n' \"$MSG\" | git commit --quiet -F - || exit %d\nfi\n", exitCommitFailed)
	b.WriteString(`echo "` + marker + `head=$(git rev-parse HEAD)"` + "\n")
	res, err := k.runScript(ctx, ws.HostID, wrap(b.String()), gitTimeout, outputTail)
	if err != nil {
		return "", fmt.Errorf("连不上工作节点：%w", err)
	}
	if res.code != 0 {
		return "", gitFailure("提交", res)
	}
	head := res.vals["head"]
	if !shaRE.MatchString(head) {
		return "", fmt.Errorf("节点报出的提交哈希形态异常：%q", head)
	}
	return head, nil
}

// rebaseResult 是合入前 rebase 的结果。
type rebaseResult struct {
	old, head string
	remote    bool
	conflict  bool
}

// rebase 在 worktree 里 fetch 后把任务分支 rebase 到 origin/<base>（没有远端时是本地分支）；已经在其上就
// 不动。冲突时 abort、如实报告。
func (k *Kernel) rebase(ctx context.Context, ws store.Workspace, t *store.DevTask, cred *store.CredentialSecret) (rebaseResult, error) {
	var b strings.Builder
	b.WriteString("wt=" + q(t.Worktree) + "; base=" + q(t.BaseBranch) + "\n")
	b.WriteString(credLines(cred))
	fmt.Fprintf(&b, "cd -- \"$wt\" || exit %d\n", exitNoDir)
	b.WriteString(targetLines)
	fmt.Fprintf(&b, `echo "%sremote=$remote"
if [ "$remote" = 1 ]; then git "$@" fetch --quiet origin "refs/heads/$base:refs/remotes/origin/$base" || exit %d; fi
echo "%sold=$(git rev-parse HEAD)"
if ! git merge-base --is-ancestor "$target" HEAD; then
  if ! git rebase --quiet "$target"; then git rebase --abort >/dev/null 2>&1; exit %d; fi
fi
echo "%shead=$(git rev-parse HEAD)"
`, marker, exitFetchFailed, marker, exitConflict, marker)
	res, err := k.runScript(ctx, ws.HostID, wrap(b.String()), gitTimeout, outputTail)
	if err != nil {
		return rebaseResult{}, fmt.Errorf("连不上工作节点：%w", err)
	}
	r := rebaseResult{old: res.vals["old"], head: res.vals["head"], remote: res.vals["remote"] == "1"}
	if res.code == exitConflict {
		r.conflict = true
		return r, gitFailure("rebase", res)
	}
	if res.code != 0 {
		return r, gitFailure("fetch 与 rebase", res)
	}
	if !shaRE.MatchString(r.head) {
		return r, fmt.Errorf("节点报出的提交哈希形态异常：%q", r.head)
	}
	return r, nil
}

// pushResult 是合入的结果。
type pushResult struct {
	// local 是本地检出的更新结局：updated / skipped / failed（有远端时）。
	local    string
	conflict bool
}

// push 合入：有远端时 git push origin HEAD:<base>，再尽力把工作空间的本地检出 ff 到新尖（本地有未推提交或
// 改动就不动，只报 skipped）；没有远端时在工作空间目录把 <base> ff 到任务分支（失败按冲突处理）。
func (k *Kernel) push(ctx context.Context, ws store.Workspace, t *store.DevTask, cred *store.CredentialSecret) (pushResult, error) {
	var b strings.Builder
	b.WriteString("ws=" + q(ws.Path) + "; wt=" + q(t.Worktree) + "; base=" + q(t.BaseBranch) + "\n")
	b.WriteString(credLines(cred))
	fmt.Fprintf(&b, "cd -- \"$wt\" || exit %d\nnew=$(git rev-parse HEAD)\n", exitNoDir)
	b.WriteString(targetLines)
	fmt.Fprintf(&b, `if [ "$remote" = 1 ]; then
  git "$@" push --quiet origin "HEAD:refs/heads/$base" || exit %d
  cd -- "$ws" || { echo "%slocal=skipped"; exit 0; }
  cur=$(git symbolic-ref --quiet --short HEAD 2>/dev/null)
  if [ "$cur" = "$base" ] && git diff --quiet && git diff --cached --quiet && git merge-base --is-ancestor HEAD "$new"; then
    if git merge --quiet --ff-only "$new"; then echo "%slocal=updated"; else echo "%slocal=failed"; fi
  else
    echo "%slocal=skipped"
  fi
else
  cd -- "$ws" || exit %d
  cur=$(git symbolic-ref --quiet --short HEAD 2>/dev/null)
  if [ "$cur" = "$base" ]; then
    git merge --quiet --ff-only "$new" || exit %d
  else
    old=$(git rev-parse --verify --quiet "refs/heads/$base") || exit %d
    git merge-base --is-ancestor "$old" "$new" || exit %d
    git update-ref "refs/heads/$base" "$new" "$old" || exit %d
  fi
  echo "%slocal=merged"
fi
`, exitPushFailed, marker, marker, marker, marker, exitNoDir, exitConflict, exitNoBase, exitConflict, exitConflict, marker)
	res, err := k.runScript(ctx, ws.HostID, wrap(b.String()), gitTimeout, outputTail)
	if err != nil {
		return pushResult{}, fmt.Errorf("连不上工作节点：%w", err)
	}
	if res.code == exitConflict {
		return pushResult{conflict: true}, gitFailure("合入", res)
	}
	if res.code != 0 {
		return pushResult{}, gitFailure("推送", res)
	}
	return pushResult{local: res.vals["local"]}, nil
}

// removeWorktree 收尾：删 worktree 与任务分支（提交哈希留在任务行）。尽力而为，失败不影响任务结局。
func (k *Kernel) removeWorktree(ctx context.Context, ws store.Workspace, t *store.DevTask) error {
	if t.Worktree == "" {
		return nil
	}
	root, err := worktreeRoot(ws)
	if err != nil || !strings.HasPrefix(t.Worktree, root+"/t") {
		return fmt.Errorf("worktree 路径形态异常：%s", t.Worktree)
	}
	body := "ws=" + q(ws.Path) + "; wt=" + q(t.Worktree) + "; br=" + q(t.Branch) + "\n" +
		`if cd -- "$ws" 2>/dev/null; then
  git worktree remove --force "$wt" >/dev/null 2>&1
  git worktree prune >/dev/null 2>&1
  [ -n "$br" ] && git branch -D "$br" >/dev/null 2>&1
fi
[ -d "$wt" ] && rm -rf -- "$wt"
true
`
	_, err = k.runScript(ctx, ws.HostID, wrap(body), gitTimeout, outputTail)
	return err
}

// removeAllWorktrees 删工作空间时尽力收掉它全部任务的 worktree 与分支，再删整个 worktree 上级目录（host 布局
// ~/.llmgate/worktrees；dir 布局 ~/workspaces/.llmgate/<空间名>）。
func (k *Kernel) removeAllWorktrees(ctx context.Context, ws store.Workspace, tasks []store.DevTask) error {
	root, err := worktreeRoot(ws)
	if err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("ws=" + q(ws.Path) + "; root=" + q(root) + "\n")
	b.WriteString(`if cd -- "$ws" 2>/dev/null; then` + "\n")
	for _, t := range tasks {
		if t.Worktree != "" && strings.HasPrefix(t.Worktree, root+"/t") {
			b.WriteString("  git worktree remove --force " + q(t.Worktree) + " >/dev/null 2>&1\n")
		}
		if t.Branch != "" && branchRE.MatchString(t.Branch) && strings.HasPrefix(t.Branch, "llmgate/") {
			b.WriteString("  git branch -D " + q(t.Branch) + " >/dev/null 2>&1\n")
		}
	}
	b.WriteString("  git worktree prune >/dev/null 2>&1\nfi\nrm -rf -- \"$root\"\ntrue\n")
	_, err = k.runScript(ctx, ws.HostID, wrap(b.String()), gitTimeout, outputTail)
	return err
}
