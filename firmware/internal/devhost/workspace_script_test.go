package devhost

// 工作空间脚本交本机 /bin/sh 跑一遍（假 git / ssh-keygen 记 argv、环境与仓库配置，外部命令都经记 argv 的
// 包装）：
//   - dir 布局：凭证只经 helper 到达 git、不在 argv；已有目录退出码 91；没给仓库只建目录；
//   - host 布局：根固定在 $HOME/workspace、没有创建标记时已存在即 91；clone 进暂存目录、探针通过才挪到位，
//     被打断的创建可以重试（残留收掉、写标记的脚本还在跑答 99），设备已走时不把半成品挪到位，冗长的 clone
//     输出进 stderr、stdout 只有 path=；三种 git 凭据——token 的令牌不进任何外部命令的 argv，只落专用凭据
//     文件（0600、目录 0700，使用者自己的凭据文件不碰），临时文件任何退出都删，仓库的 credential.helper 先空值
//     再指向专用文件；deploy key 幂等生成、没有即 96、GIT_SSH_COMMAND 与 core.sshCommand 同为固定命令；
//   - 删除前检查在真 git 仓库上报未提交改动、未推送分支（分支名带怪字符）、stash 与各 worktree；
//   - 删除只认两种布局各自的路径形状。

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/llm-net/llm-gate/firmware/internal/store"
)

// fakeGit 记 argv、GIT_SSH_COMMAND、`git -C … config …` 与凭据 helper 的所见；clone 建出目标目录（带 .git）。
// FAIL_LSREMOTE 非空时 ls-remote 按认证失败退出；FAIL_CLONE 非空时 clone 建了半个目录后失败；VERBOSE_CLONE
// 非空时 clone 往 stdout 与 stderr 各吐约 20 KiB；SLOW_CLONE 非空时 clone 先记 clone.started 再睡一秒；RACE_WS
// 非空时 clone 期间有人建了 ~/workspace（里面放一个 mine）。
const fakeGit = `#!/bin/sh
printf 'ARGV:%s\n' "$*" >> "$HOME/git.log"
[ -n "$GIT_SSH_COMMAND" ] && printf 'SSHCMD:%s\n' "$GIT_SSH_COMMAND" >> "$HOME/git.log"
helper=""; store=""; dir=""; cmd=""; last=""
for a in "$@"; do last="$a"; done
while [ $# -gt 0 ]; do
  case "$1" in
    -c) shift; case "$1" in credential.helper=!*) helper="${1#credential.helper=!}";; credential.helper=store*) store="${1#credential.helper=}";; esac;;
    -C) shift; dir="$1";;
    config) shift; printf 'CONFIG:%s:%s=%s\n' "$dir" "$1" "$2" >> "$HOME/git.log"; exit 0;;
    ls-remote|clone) cmd="$1";;
  esac
  shift
done
if [ -n "$helper" ]; then sh -c "$helper" >> "$HOME/cred.log"; fi
if [ -n "$store" ]; then
  f=$(printf '%s' "$store" | sed -n 's/^store --file="\(.*\)"$/\1/p')
  printf 'STORE:%s:%s:%s\n' "$cmd" "$f" "$(stat -c %a "$f")" >> "$HOME/git.log"
fi
if [ -n "$FAIL_LSREMOTE" ] && [ "$cmd" = ls-remote ]; then echo "fatal: Authentication failed for x" >&2; exit 128; fi
if [ "$cmd" = clone ]; then
  mkdir -p "$last/.git" || exit 128
  if [ -n "$FAIL_CLONE" ]; then echo "fatal: early EOF" >&2; exit 128; fi
  if [ -n "$SLOW_CLONE" ]; then : > "$HOME/clone.started"; sleep 1; fi
  if [ -n "$RACE_WS" ]; then mkdir -p "$HOME/workspace" && : > "$HOME/workspace/mine"; fi
  if [ -n "$VERBOSE_CLONE" ]; then
    i=0; while [ $i -lt 400 ]; do printf 'remote: Counting objects: %s, done ..........\n' $i; printf 'Receiving objects: %s ..........\n' $i >&2; i=$((i+1)); done
  fi
fi
exit 0
`

// fakeKeygen 像 ssh-keygen 那样生成 / 导出公钥（只认脚本用到的两种调用），每次调用记一行。
const fakeKeygen = `#!/bin/sh
printf '%s\n' "$*" >> "$HOME/keygen.log"
case "$1" in
  -y) printf 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFakeFakeFakeFakeFakeFakeFakeFakeFakeFakeFake llmgate-deploy\n'; exit 0;;
esac
f=""
while [ $# -gt 0 ]; do [ "$1" = -f ] && { shift; f="$1"; }; shift; done
[ -e "$f" ] && exit 1
printf 'PRIVATE KEY\n' > "$f"
printf 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFakeFakeFakeFakeFakeFakeFakeFakeFakeFakeFake llmgate-deploy\n' > "$f.pub"
`

// shellEnv 是一个临时家目录与 PATH（bin 在前）：git / ssh-keygen 用假的，mkdir / chmod / mv / rm 经包装记 argv。
type shellEnv struct {
	t    *testing.T
	home string
	bin  string
	env  []string
}

func newShellEnv(t *testing.T) *shellEnv {
	t.Helper()
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("本机没有 /bin/sh")
	}
	home := t.TempDir()
	bin := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	e := &shellEnv{t: t, home: home, bin: bin, env: []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin"}}
	e.write("git", fakeGit)
	e.write("ssh", "#!/bin/sh\nexit 0\n")
	for _, name := range []string{"mkdir", "chmod", "mv", "rm"} {
		real, err := exec.LookPath(name)
		if err != nil {
			t.Skipf("本机没有 %s", name)
		}
		e.write(name, "#!/bin/sh\nprintf '%s %s\\n' "+name+" \"$*\" >> \"$HOME/argv.log\"\nexec "+real+" \"$@\"\n")
	}
	return e
}

func (e *shellEnv) write(name, body string) {
	e.t.Helper()
	if err := os.WriteFile(filepath.Join(e.bin, name), []byte(body), 0o755); err != nil {
		e.t.Fatal(err)
	}
}

func (e *shellEnv) run(script, stdin string, extra ...string) (string, int) {
	e.t.Helper()
	cmd := e.command(script, stdin, extra...)
	out, _ := cmd.CombinedOutput()
	return string(out), cmd.ProcessState.ExitCode()
}

// exec 跑脚本，stdout 与 stderr 分开收。gone 为真时两者都接在读端已关的管道上：设备那头的 SSH 这一趟已经
// 结束，脚本往外写即 SIGPIPE。
func (e *shellEnv) exec(script, stdin string, gone bool, extra ...string) (stdout, stderr string, code int) {
	e.t.Helper()
	cmd := e.command(script, stdin, extra...)
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if gone {
		r, w, err := os.Pipe()
		if err != nil {
			e.t.Fatal(err)
		}
		r.Close()
		defer w.Close()
		cmd.Stdout, cmd.Stderr = w, w
	}
	_ = cmd.Run()
	return out.String(), errOut.String(), cmd.ProcessState.ExitCode()
}

func (e *shellEnv) command(script, stdin string, extra ...string) *exec.Cmd {
	e.t.Helper()
	if strings.Contains(script, "'") {
		e.t.Fatalf("脚本里有单引号，放不进 sh -c '…'：\n%s", script)
	}
	cmd := exec.Command("/bin/sh", "-c", "umask 022\n"+script)
	cmd.Env = append(append([]string(nil), e.env...), extra...)
	cmd.Stdin = strings.NewReader(stdin)
	return cmd
}

func (e *shellEnv) read(name string) string {
	data, _ := os.ReadFile(filepath.Join(e.home, name))
	return string(data)
}

func (e *shellEnv) reset(names ...string) {
	for _, n := range names {
		_ = os.Remove(filepath.Join(e.home, n))
	}
}

// exists 报告路径在不在（符号链接本身也算）。
func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func mode(t *testing.T, p string) os.FileMode {
	t.Helper()
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func TestWorkspaceScriptLocalShell(t *testing.T) {
	e := newShellEnv(t)
	home := e.home
	dir := func(name, repo, branch string, withCred bool) string {
		return workspaceScript(scriptParams{Name: name, Repo: repo, Branch: branch, Auth: store.GitAuthHost, WithCred: withCred})
	}

	out, code := e.run(dir("demo", "https://example.com/o/r.git", "main", true), "alice\nsecret-token\n")
	if code != 0 || !strings.Contains(out, "path="+home+"/workspaces/demo") {
		t.Fatalf("code=%d out=%s", code, out)
	}
	gitLog, credLog := e.read("git.log"), e.read("cred.log")
	if strings.Contains(gitLog, "secret-token") || strings.Contains(gitLog, "alice") {
		t.Fatalf("凭证出现在 git 的 argv 里：%s", gitLog)
	}
	if !strings.Contains(credLog, "username=alice\npassword=secret-token\n") {
		t.Fatalf("helper 输出 = %q", credLog)
	}
	if !strings.Contains(gitLog, "ls-remote --exit-code --heads -- https://example.com/o/r.git refs/heads/main\n") ||
		!strings.Contains(gitLog, "clone --branch main -- https://example.com/o/r.git "+home+"/workspaces/demo\n") {
		t.Fatalf("git argv = %s", gitLog)
	}
	if strings.Contains(gitLog, "CONFIG:") {
		t.Fatalf("host 形态不该改仓库配置：%s", gitLog)
	}
	if _, err := os.Stat(filepath.Join(home, "workspaces", "demo")); err != nil {
		t.Fatal(err)
	}
	// 同名目录已在：91，不动它。
	if _, code := e.run(dir("demo", "", "", false), ""); code != wsExitDirExists {
		t.Fatalf("已存在时退出码 = %d", code)
	}
	// 没给仓库：只建目录，不调 git。
	before := e.read("git.log")
	if out, code := e.run(dir("scratch", "", "", false), ""); code != 0 || !strings.Contains(out, "path="+home+"/workspaces/scratch") {
		t.Fatalf("code=%d out=%s", code, out)
	}
	if e.read("git.log") != before {
		t.Fatal("空目录空间不该调 git")
	}
	// 删除：dir 布局只删目录本身。
	if _, code := e.run(workspaceRemoveScript(home+"/workspaces/scratch", ""), ""); code != 0 {
		t.Fatalf("删除退出码 = %d", code)
	}
	if _, err := os.Stat(filepath.Join(home, "workspaces", "scratch")); !os.IsNotExist(err) {
		t.Fatalf("目录没删掉：%v", err)
	}
}

// host 布局 + host 形态：根在 $HOME/workspace，名称不进路径；clone 进暂存目录再挪到位，做完不留标记与暂存
// 目录；已存在即 91；删除连带 worktree 目录、标记、暂存目录与专用凭据文件。
func TestHostLayoutScriptLocalShell(t *testing.T) {
	e := newShellEnv(t)
	home := e.home
	st, mk := filepath.Join(home, HostStagingDir), filepath.Join(home, HostCreatingMarker)
	p := scriptParams{Name: "demo", Repo: "https://example.com/o/r.git", Branch: "main", Host: true, Auth: store.GitAuthHost, WithCred: true}
	out, code := e.run(workspaceScript(p), "alice\nsecret-token\n")
	if code != 0 || !strings.Contains(out, "path="+home+"/workspace\n") {
		t.Fatalf("code=%d out=%s", code, out)
	}
	if gitLog := e.read("git.log"); !strings.Contains(gitLog, "clone --branch main -- https://example.com/o/r.git "+st+"\n") || strings.Contains(gitLog, "secret-token") {
		t.Fatalf("git argv = %s", gitLog)
	}
	if !exists(filepath.Join(home, "workspace", ".git")) || exists(st) || exists(mk) {
		t.Fatal("clone 没挪到位，或标记 / 暂存目录没收")
	}
	if !strings.Contains(e.read("cred.log"), "password=secret-token") {
		t.Fatal("一次性 helper 没交出凭证")
	}
	if _, err := os.Stat(filepath.Join(home, "workspaces")); !os.IsNotExist(err) {
		t.Fatal("host 布局不该建 ~/workspaces")
	}
	// ~/workspace 已在（不论是不是仓库）：91，不调 git。
	e.reset("git.log")
	if _, code := e.run(workspaceScript(scriptParams{Name: "other", Host: true, Auth: store.GitAuthHost}), ""); code != wsExitDirExists {
		t.Fatalf("已存在时退出码 = %d", code)
	}
	// 删除：根、~/.llmgate/worktrees、创建的标记与暂存目录、专用凭据文件一起删，别的不动。
	wt := filepath.Join(home, ".llmgate", "worktrees", "t1")
	cf := filepath.Join(home, GitCredentialsFile)
	keep := filepath.Join(home, ".llmgate", "other")
	for _, d := range []string{wt, st, filepath.Dir(cf), keep} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{mk, cf} {
		if err := os.WriteFile(f, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, code := e.run(workspaceRemoveScript(home+"/workspace", home+"/.llmgate/worktrees"), ""); code != 0 {
		t.Fatalf("删除退出码 = %d", code)
	}
	for _, p := range []string{filepath.Join(home, "workspace"), filepath.Dir(wt), st, mk, cf} {
		if exists(p) {
			t.Fatalf("%s 没删掉", p)
		}
	}
	if !exists(keep) {
		t.Fatal("删除脚本删了不归它管的目录")
	}
	// 没给仓库：只建 ~/workspace（同样经暂存目录）。
	if out, code := e.run(workspaceScript(scriptParams{Name: "scratch", Host: true, Auth: store.GitAuthHost}), ""); code != 0 || !strings.Contains(out, "path="+home+"/workspace\n") {
		t.Fatalf("code=%d out=%s", code, out)
	}
	if e.read("git.log") != "" {
		t.Fatal("空目录空间不该调 git")
	}
	if info, err := os.Stat(filepath.Join(home, "workspace")); err != nil || !info.IsDir() || info.Mode().Perm() != 0o755 || exists(st) || exists(mk) {
		t.Fatalf("空工作空间：%v / %v", info, err)
	}
}

// host 布局的创建可以重试：SSH 这一趟半路结束留下的标记与暂存目录（或已挪到位、结果没交出去的 ~/workspace）
// 在下一次创建时收掉；写标记的脚本还在跑答 99、什么都不动；没有标记时 ~/workspace 是使用者的，91、不动。
// clone 的冗长输出进 stderr，stdout 只有探针行与 path=；clone 失败、被 TERM、设备已走时都收掉暂存目录与标记。
func TestHostLayoutRetryLocalShell(t *testing.T) {
	e := newShellEnv(t)
	home := e.home
	ws, st, mk := filepath.Join(home, HostWorkspaceDir), filepath.Join(home, HostStagingDir), filepath.Join(home, HostCreatingMarker)
	script := workspaceScript(scriptParams{Name: "demo", Repo: "https://example.com/o/r.git", Branch: "main", Host: true, Auth: store.GitAuthHost})
	write := func(p, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	deadPID := func() string {
		cmd := exec.Command("true")
		if err := cmd.Run(); err != nil {
			t.Skip("本机没有 true")
		}
		return strconv.Itoa(cmd.ProcessState.Pid())
	}
	// leave 留下一次被打断的创建：标记（进程号 pid）+ clone 到一半的暂存目录，或已挪成 ~/workspace 的那一份。
	leave := func(published bool, pid string) {
		t.Helper()
		write(mk, pid+"\n")
		dir := st
		if published {
			dir = ws
		}
		write(filepath.Join(dir, ".git", "HEAD"), "ref: refs/heads/main\n")
		write(filepath.Join(dir, "half"), "x\n")
	}
	clean := func() {
		for _, p := range []string{ws, st, mk} {
			_ = os.RemoveAll(p)
		}
	}
	ok := func(what string, extra ...string) {
		t.Helper()
		stdout, stderr, code := e.exec(script, "", false, extra...)
		if code != 0 || stdout != "staged=1\npath="+ws+"\n" {
			t.Fatalf("%s：code=%d stdout=%q stderr=%s", what, code, stdout, stderr)
		}
		if exists(mk) || exists(st) || exists(filepath.Join(ws, "half")) || !exists(filepath.Join(ws, ".git")) {
			t.Fatalf("%s：残留没收干净或没建成", what)
		}
	}
	start := func(name string, args ...string) *exec.Cmd {
		t.Helper()
		cmd := exec.Command(name, args...)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		return cmd
	}

	leave(false, deadPID())
	ok("clone 到一半被打断")
	clean()
	leave(true, deadPID())
	ok("已挪到位、path= 没交到设备")
	clean()
	leave(false, "not-a-pid")
	ok("标记内容不是进程号")
	// 标记里的进程号已被别的进程占了（命令行不是本脚本）：照样当残留。
	clean()
	leave(false, strconv.Itoa(start("sleep", "30").Process.Pid))
	ok("进程号被别的进程占了")

	// 写标记的脚本还在跑（/proc 里的命令行是本脚本）：99，暂存目录与标记原样；它结束后重试照常建成。
	if _, err := os.Stat("/proc/self/cmdline"); err == nil {
		clean()
		orphan := start("/bin/sh", "-c", workspaceMarker+" name=old url= branch=\nwhile :; do sleep 1; done")
		pid := strconv.Itoa(orphan.Process.Pid)
		leave(false, pid)
		e.reset("git.log")
		if _, stderr, code := e.exec(script, "", false); code != wsExitBusy || !strings.Contains(stderr, "pid="+pid+"\n") {
			t.Fatalf("上一次还在跑：code=%d stderr=%q", code, stderr)
		}
		if !exists(mk) || !exists(filepath.Join(st, "half")) || e.read("git.log") != "" {
			t.Fatal("答忙时不该动任何东西、不该调 git")
		}
		if err := workspaceFailure(wsExitBusy, "pid="+pid+"\n", scriptParams{Host: true}); errCode(err) != CodeWorkspaceBusy || !strings.Contains(err.Error(), pid) {
			t.Fatalf("答忙的错误 = %v", err)
		}
		_ = orphan.Process.Kill()
		_ = orphan.Wait()
		ok("上一次的脚本已结束")
	}

	// 没有标记而 ~/workspace 在：使用者的，91，一个字节不动，也不调 git。
	clean()
	write(filepath.Join(ws, "mine"), "keep\n")
	e.reset("git.log")
	if _, _, code := e.exec(script, "", false); code != wsExitDirExists || !exists(filepath.Join(ws, "mine")) || e.read("git.log") != "" {
		t.Fatalf("使用者的 ~/workspace：code=%d", code)
	}
	// 标记与暂存目录都在、~/workspace 也在（后来有人放的）：收掉设备自己的暂存目录与标记，~/workspace 不动，91。
	leave(false, deadPID())
	if _, _, code := e.exec(script, "", false); code != wsExitDirExists || !exists(filepath.Join(ws, "mine")) || exists(st) || exists(mk) {
		t.Fatalf("标记 + 暂存目录 + 使用者的 ~/workspace：code=%d", code)
	}

	// clone 输出很长：全进 stderr，stdout 只有探针行与 path=（远在设备截取 stdout 的 8 KiB 之内）。
	clean()
	stdout, stderr, code := e.exec(script, "", false, "VERBOSE_CLONE=1")
	if code != 0 || stdout != "staged=1\npath="+ws+"\n" || len(stderr) < 16<<10 {
		t.Fatalf("冗长 clone：code=%d stdout=%q stderr %d 字节", code, stdout, len(stderr))
	}
	// clone 失败：95，暂存目录与标记收掉，~/workspace 不在。
	clean()
	if _, stderr, code := e.exec(script, "", false, "FAIL_CLONE=1"); code != wsExitCloneFailed || !strings.Contains(stderr, "early EOF") || exists(st) || exists(mk) || exists(ws) {
		t.Fatalf("clone 失败：code=%d stderr=%q", code, stderr)
	}
	// 设备已走（stdout / stderr 都写不出去）：探针失败，收掉暂存目录与标记，不把半成品挪成 ~/workspace。
	if _, _, code := e.exec(script, "", true); code == 0 || exists(ws) || exists(st) || exists(mk) {
		t.Fatalf("设备已走：code=%d ws=%v st=%v mk=%v", code, exists(ws), exists(st), exists(mk))
	}
	// clone 中途被 TERM：trap 收掉暂存目录与标记。
	cmd := e.command(script, "", "SLOW_CLONE=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, filepath.Join(home, "clone.started"))
	_ = cmd.Process.Signal(syscall.SIGTERM)
	_ = cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 143 || exists(st) || exists(mk) || exists(ws) {
		t.Fatalf("被 TERM：code=%d st=%v mk=%v ws=%v", code, exists(st), exists(mk), exists(ws))
	}
}

// waitFile 等一个文件出现（最多 5 秒）。
func waitFile(t *testing.T, p string) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if exists(p) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等不到 %s", p)
}

// token 形态：令牌只在 stdin，外部命令的 argv 里没有它；只落专用凭据文件（0600、目录 0700、只有这一行），
// 使用者自己的凭据文件（git 缺省查找的 ~/.git-credentials、~/.config/git/credentials）一个字节不动；ls-remote /
// clone 指向 0600 的临时文件，校验失败、clone 失败、被 TERM 都不留临时文件、凭据文件、暂存目录与标记；暂存
// 仓库的 credential.helper 先空值再指向专用文件；工作空间目录不受 umask 077 影响；删除目录时专用文件一并删掉。
func TestTokenScriptLocalShell(t *testing.T) {
	e := newShellEnv(t)
	home := e.home
	const token = "ghp_S3cretTokenValue"
	line := "https://" + credPercent("octo cat") + ":" + credPercent(token+"/+@:") + "@git.example.com:8443\n"
	if line != "https://octo%20cat:ghp_S3cretTokenValue%2F%2B%40%3A@git.example.com:8443\n" {
		t.Fatalf("凭据行编码 = %q", line)
	}
	ws, st, mk := filepath.Join(home, HostWorkspaceDir), filepath.Join(home, HostStagingDir), filepath.Join(home, HostCreatingMarker)
	cf := filepath.Join(home, GitCredentialsFile)
	cdir := filepath.Dir(cf)
	userFiles := map[string]string{
		filepath.Join(home, ".git-credentials"):              "https://me:mine@git.example.com:8443\n",
		filepath.Join(home, ".config", "git", "credentials"): "https://old:oldtoken@git.example.com:8443\nhttps://x:y@other.example.com\n",
	}
	for p, body := range userFiles {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	userUntouched := func(what string) {
		t.Helper()
		for p, body := range userFiles {
			if got, _ := os.ReadFile(p); string(got) != body {
				t.Fatalf("%s：动了使用者的凭据文件 %s = %q", what, p, got)
			}
		}
	}
	// clean 断言失败的一次什么都没留下：临时文件、凭据文件、暂存目录、标记、工作空间目录。
	clean := func(what string) {
		t.Helper()
		if matches, _ := filepath.Glob(cf + ".tmp-*"); len(matches) != 0 {
			t.Fatalf("%s：留下了临时文件 %v", what, matches)
		}
		for _, p := range []string{cf, st, mk, ws} {
			if exists(p) {
				t.Fatalf("%s：留下了 %s", what, p)
			}
		}
		userUntouched(what)
	}
	p := scriptParams{Name: "demo", Repo: "https://git.example.com:8443/o/r.git", Branch: "main", Host: true, Auth: store.GitAuthToken}
	script := workspaceScript(p)
	if strings.Contains(script, token) {
		t.Fatal("令牌进了脚本")
	}
	if strings.Contains(script, ".config/git") || strings.Contains(script, ".git-credentials") {
		t.Fatal("脚本碰了 git 缺省查找的凭据文件路径")
	}

	if _, code := e.run(script, line, "FAIL_LSREMOTE=1"); code != wsExitRemoteError {
		t.Fatalf("认证失败退出码 = %d", code)
	}
	clean("校验失败")
	if _, code := e.run(script, line, "FAIL_CLONE=1"); code != wsExitCloneFailed {
		t.Fatalf("clone 失败退出码 = %d", code)
	}
	clean("clone 失败")
	cmd := e.command(script, line, "SLOW_CLONE=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, filepath.Join(home, "clone.started"))
	if matches, _ := filepath.Glob(cf + ".tmp-*"); len(matches) != 1 {
		t.Fatalf("clone 时应正好有一个临时凭据文件：%v", matches)
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	_ = cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 143 {
		t.Fatalf("被 TERM 退出码 = %d", code)
	}
	clean("clone 中途被 TERM")
	_ = os.Remove(filepath.Join(home, "clone.started"))
	// 凭据文件已顶到位、最后一步挪不过去（clone 期间有人建了 ~/workspace）：91，凭据文件随暂存目录一起收掉，
	// 那个 ~/workspace 不动。
	if _, code := e.run(script, line, "RACE_WS=1"); code != wsExitDirExists || !exists(filepath.Join(ws, "mine")) {
		t.Fatalf("最后一步前 ~/workspace 出现：code=%d", code)
	}
	if err := os.RemoveAll(ws); err != nil {
		t.Fatal(err)
	}
	clean("最后一步失败")

	e.reset("git.log", "argv.log")
	out, code := e.run(script, line)
	if code != 0 || !strings.Contains(out, "path="+ws+"\n") {
		t.Fatalf("code=%d out=%s", code, out)
	}
	if got, _ := os.ReadFile(cf); string(got) != line {
		t.Fatalf("凭据文件 = %q", got)
	}
	if m := mode(t, cf); m != 0o600 {
		t.Fatalf("凭据文件权限 = %o", m)
	}
	if m := mode(t, cdir); m != 0o700 {
		t.Fatalf("凭据目录权限 = %o", m)
	}
	if m := mode(t, ws); m != 0o755 {
		t.Fatalf("工作空间目录权限 = %o（umask 077 漏到了子 shell 外）", m)
	}
	userUntouched("成功")
	gitLog, argvLog := e.read("git.log"), e.read("argv.log")
	for _, secret := range []string{token, "ghp_S3cretTokenValue%2F", "octo"} {
		if strings.Contains(gitLog, secret) || strings.Contains(argvLog, secret) {
			t.Fatalf("令牌 / 账号进了外部命令的 argv：\ngit:\n%s\nargv:\n%s", gitLog, argvLog)
		}
	}
	// ls-remote 与 clone 都指向 0600 的临时文件；暂存仓库的配置先空值挡掉继承的 helper，再指向专用文件。
	for _, cmd := range []string{"ls-remote", "clone"} {
		if !strings.Contains(gitLog, "STORE:"+cmd+":"+cf+".tmp-") || !strings.Contains(gitLog, ":600\n") {
			t.Fatalf("%s 没用 0600 的临时凭据文件：\n%s", cmd, gitLog)
		}
	}
	reset := strings.Index(gitLog, "CONFIG:"+st+":credential.helper=\n")
	add := strings.Index(gitLog, "CONFIG:"+st+":--add=credential.helper\n")
	if reset < 0 || add < reset || !strings.Contains(gitLog, "ARGV:-C "+st+" config --add credential.helper store --file=\""+cf+"\"\n") {
		t.Fatalf("仓库的 credential.helper 配置：\n%s", gitLog)
	}
	if matches, _ := filepath.Glob(cf + ".tmp-*"); len(matches) != 0 || exists(st) || exists(mk) {
		t.Fatalf("临时文件 / 暂存目录 / 标记没收：%v", matches)
	}
	// 家目录里除了专用文件，没有别的文件里有令牌。
	_ = filepath.Walk(home, func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() && p != cf {
			if data, _ := os.ReadFile(p); strings.Contains(string(data), "ghp_S3cretTokenValue") {
				t.Errorf("令牌落进了 %s", p)
			}
		}
		return nil
	})

	// 删除工作空间目录：专用凭据文件一并删掉，使用者的不动。
	if _, code := e.run(workspaceRemoveScript(ws, home+"/.llmgate/worktrees"), ""); code != 0 {
		t.Fatalf("删除退出码 = %d", code)
	}
	clean("删除之后")
}

// deploy key：幂等生成（第二次不再调 ssh-keygen）、~/.ssh 0700、私钥 0600；公钥丢了按私钥补；没有 ssh-keygen
// 即 90。创建脚本：没有密钥 96；有密钥时 ls-remote / clone 带固定的 GIT_SSH_COMMAND，克隆后设同样的 core.sshCommand。
func TestDeployKeyScriptLocalShell(t *testing.T) {
	e := newShellEnv(t)
	home := e.home
	// 先不装 ssh-keygen：90。PATH 里只剩 bin，免得用到本机真的 ssh-keygen。
	noKeygen := []string{"PATH=" + e.bin + ":" + t.TempDir()}
	if _, code := e.run(deployKeyScript(), "", noKeygen...); code != dkExitNoKeygen {
		t.Fatalf("没 ssh-keygen 退出码 = %d", code)
	}

	// 创建脚本：还没有密钥 → 96，不调 git。
	p := scriptParams{Name: "demo", Repo: "git@github.com:acme/app.git", Branch: "main", Host: true, Auth: store.GitAuthDeployKey}
	if _, code := e.run(workspaceScript(p), ""); code != wsExitNoDeployKey {
		t.Fatalf("没有 deploy key 退出码 = %d", code)
	}
	if e.read("git.log") != "" {
		t.Fatal("没有 deploy key 时不该调 git")
	}

	e.write("ssh-keygen", fakeKeygen)
	out1, code := e.run(deployKeyScript(), "")
	if code != 0 || !strings.Contains(out1, "pub=ssh-ed25519 ") {
		t.Fatalf("code=%d out=%s", code, out1)
	}
	out2, code := e.run(deployKeyScript(), "")
	if code != 0 || out2 != out1 {
		t.Fatalf("第二次 = %d %q（第一次 %q）", code, out2, out1)
	}
	if n := strings.Count(e.read("keygen.log"), "\n"); n != 1 || !strings.Contains(e.read("keygen.log"), "-q -t ed25519 -N  -C llmgate-deploy -f "+home+"/.ssh/llmgate_deploy_ed25519") {
		t.Fatalf("ssh-keygen 调用 = %q", e.read("keygen.log"))
	}
	if m := mode(t, filepath.Join(home, ".ssh")); m != 0o700 {
		t.Fatalf("~/.ssh 权限 = %o", m)
	}
	if m := mode(t, filepath.Join(home, DeployKeyFile)); m != 0o600 {
		t.Fatalf("私钥权限 = %o", m)
	}
	if strings.Contains(out1, "PRIVATE") {
		t.Fatal("私钥出了主机")
	}
	// 公钥丢了：按私钥补回（ssh-keygen -y），不重新生成。
	_ = os.Remove(filepath.Join(home, DeployKeyFile+".pub"))
	if out3, code := e.run(deployKeyScript(), ""); code != 0 || out3 != out1 {
		t.Fatalf("补公钥 = %d %q", code, out3)
	}
	if log := e.read("keygen.log"); !strings.Contains(log, "-y -f "+home+"/.ssh/llmgate_deploy_ed25519") || strings.Count(log, "-t ed25519") != 1 {
		t.Fatalf("ssh-keygen 调用 = %q", log)
	}

	// 有密钥：GIT_SSH_COMMAND 与 core.sshCommand 都是固定命令（$HOME 原样，留给 git 的 shell 展开）。
	out, code := e.run(workspaceScript(p), "")
	if code != 0 || !strings.Contains(out, "path="+home+"/workspace\n") {
		t.Fatalf("code=%d out=%s", code, out)
	}
	gitLog := e.read("git.log")
	if !strings.Contains(gitLog, "ls-remote --exit-code --heads -- git@github.com:acme/app.git refs/heads/main\nSSHCMD:"+deploySSHCommand+"\n") ||
		!strings.Contains(gitLog, "CONFIG:"+home+"/"+HostStagingDir+":core.sshCommand="+deploySSHCommand+"\n") {
		t.Fatalf("git 所见：\n%s", gitLog)
	}
	if deploySSHCommand != `ssh -i "$HOME/.ssh/llmgate_deploy_ed25519" -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new` {
		t.Fatalf("deploySSHCommand = %s", deploySSHCommand)
	}

	// 本机有真 ssh-keygen 时再跑一遍：公钥行过 ParseAuthorizedKey、是 ed25519。
	if real, err := exec.LookPath("ssh-keygen"); err == nil {
		r := newShellEnv(t)
		if err := os.Symlink(real, filepath.Join(r.bin, "ssh-keygen")); err != nil {
			t.Fatal(err)
		}
		out, code := r.run(deployKeyScript(), "")
		pub := strings.TrimPrefix(strings.TrimSpace(out), "pub=")
		key, comment, _, _, err := ssh.ParseAuthorizedKey([]byte(pub))
		if code != 0 || err != nil || key.Type() != ssh.KeyAlgoED25519 || comment != "llmgate-deploy" {
			t.Fatalf("真 ssh-keygen：code=%d out=%q err=%v", code, out, err)
		}
		if m := mode(t, filepath.Join(r.home, DeployKeyFile)); m != 0o600 {
			t.Fatalf("真 ssh-keygen 私钥权限 = %o", m)
		}
	}
}

// 删除前检查在真 git 仓库上：根的未提交改动（含未跟踪）、领先上游的分支、没有上游且有不在远端上的提交的分支
// （名字带 = # 与中文）、stash；有上游且已同步的、没有上游但提交都在远端上的分支不算；worktree 报自己检出的
// 分支与改动，游离 HEAD 上的新提交记 HEAD；不是仓库的目录跳过。
func TestDeleteCheckScriptRealGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("本机没有 git")
	}
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("本机没有 /bin/sh")
	}
	home := t.TempDir()
	env := []string{"HOME=" + home, "PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "LANG=C.UTF-8",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com"}
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = dir, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	file := func(p, body string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	origin := filepath.Join(t.TempDir(), "origin.git")
	git(home, "init", "--quiet", "--bare", origin)
	git(origin, "symbolic-ref", "HEAD", "refs/heads/main")
	ws := filepath.Join(home, "workspace")
	git(home, "init", "--quiet", ws)
	git(ws, "symbolic-ref", "HEAD", "refs/heads/main")
	git(ws, "remote", "add", "origin", origin)
	file(filepath.Join(ws, "a.txt"), "seed\n")
	git(ws, "add", "-A")
	git(ws, "commit", "--quiet", "-m", "seed")
	git(ws, "push", "--quiet", "-u", "origin", "main")
	git(ws, "branch", "synced")
	git(ws, "push", "--quiet", "-u", "origin", "synced")
	git(ws, "branch", "--no-track", "copy", "origin/main")
	for _, br := range []string{"feat/odd=name#1", "功能/草稿"} {
		git(ws, "checkout", "--quiet", "-b", br)
		file(filepath.Join(ws, "b.txt"), br+"\n")
		git(ws, "add", "-A")
		git(ws, "commit", "--quiet", "-m", br)
		git(ws, "checkout", "--quiet", "main")
	}
	file(filepath.Join(ws, "a.txt"), "ahead\n")
	git(ws, "commit", "--quiet", "-am", "ahead")
	file(filepath.Join(ws, "a.txt"), "stashed\n")
	git(ws, "stash", "--quiet")
	file(filepath.Join(ws, "a.txt"), "dirty\n")
	file(filepath.Join(ws, "untracked.txt"), "u\n")

	wts := filepath.Join(home, ".llmgate", "worktrees")
	t1 := filepath.Join(wts, "t1")
	git(ws, "worktree", "add", "--quiet", "-b", "llmgate/t1-x", t1, "origin/main")
	file(filepath.Join(t1, "c.txt"), "task\n")
	git(t1, "add", "-A")
	git(t1, "commit", "--quiet", "-m", "task")
	file(filepath.Join(t1, "d.txt"), "wip\n")
	t2 := filepath.Join(wts, "t2")
	git(ws, "worktree", "add", "--quiet", "--detach", t2, "origin/main")
	file(filepath.Join(t2, "e.txt"), "detached\n")
	git(t2, "add", "-A")
	git(t2, "commit", "--quiet", "-m", "detached")
	if err := os.MkdirAll(filepath.Join(wts, "junk"), 0o755); err != nil {
		t.Fatal(err)
	}

	run := func(root, worktrees string) *DeleteCheck {
		t.Helper()
		script := deleteCheckScript(root, worktrees)
		if strings.Contains(script, "'") {
			t.Fatalf("脚本里有单引号：\n%s", script)
		}
		cmd := exec.Command("/bin/sh", "-c", script)
		cmd.Env = env
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("删除前检查：%v\n%s", err, out)
		}
		return parseDeleteCheck(string(out))
	}
	dc := run(ws, wts)
	if !dc.Exists || len(dc.Repos) != 3 {
		t.Fatalf("检查结果 = %+v", dc)
	}
	root := dc.Repos[0]
	slices.Sort(root.Unpushed)
	wantRoot := []string{"feat/odd=name#1", "llmgate/t1-x", "main", "功能/草稿"}
	if root.Path != ws || root.Worktree || root.Dirty != 2 || root.Stashes != 1 || !slices.Equal(root.Unpushed, wantRoot) {
		t.Fatalf("根 = %+v，应未推送 %v", root, wantRoot)
	}
	if w := dc.Repos[1]; w.Path != t1 || !w.Worktree || w.Dirty != 1 || w.Stashes != 0 || !slices.Equal(w.Unpushed, []string{"llmgate/t1-x"}) {
		t.Fatalf("worktree t1 = %+v", w)
	}
	if w := dc.Repos[2]; w.Path != t2 || !w.Worktree || w.Dirty != 0 || !slices.Equal(w.Unpushed, []string{"HEAD"}) {
		t.Fatalf("worktree t2 = %+v", w)
	}
	// 检查只读：索引与 stash 都没变。
	if again := run(ws, wts); len(again.Repos) != 3 || again.Repos[0].Dirty != 2 || again.Repos[0].Stashes != 1 {
		t.Fatalf("第二次检查 = %+v", again)
	}
	// 根不在：exists=0；不是仓库的根只报在不在。
	if dc := run(filepath.Join(home, "nope"), filepath.Join(home, "nowt")); dc.Exists || len(dc.Repos) != 0 || dc.Repos == nil {
		t.Fatalf("根不在 = %+v", dc)
	}
	if err := os.MkdirAll(filepath.Join(home, "plain"), 0o755); err != nil {
		t.Fatal(err)
	}
	if dc := run(filepath.Join(home, "plain"), filepath.Join(home, "nowt")); !dc.Exists || len(dc.Repos) != 0 {
		t.Fatalf("不是仓库的根 = %+v", dc)
	}
}

func TestParseDeleteCheck(t *testing.T) {
	dc := parseDeleteCheck("noise\nkind=root\nexists=1\nrepo=/h/workspace\nkind=root\ndirty=3\nunpushed=refs/heads/a=b\nunpushed=HEAD\nstashes=2\n" +
		"repo=/h/.llmgate/worktrees/t1\nkind=worktree\ndirty=0\nunpushed=refs/heads/llmgate/t1-x\n")
	want := DeleteCheck{Exists: true, Repos: []RepoCheck{
		{Path: "/h/workspace", Dirty: 3, Unpushed: []string{"a=b", "HEAD"}, Stashes: 2},
		{Path: "/h/.llmgate/worktrees/t1", Worktree: true, Unpushed: []string{"llmgate/t1-x"}},
	}}
	if len(dc.Repos) != 2 || dc.Exists != want.Exists {
		t.Fatalf("parse = %+v", dc)
	}
	for i := range want.Repos {
		g, w := dc.Repos[i], want.Repos[i]
		if g.Path != w.Path || g.Worktree != w.Worktree || g.Dirty != w.Dirty || g.Stashes != w.Stashes || !slices.Equal(g.Unpushed, w.Unpushed) {
			t.Fatalf("repo %d = %+v，应为 %+v", i, g, w)
		}
	}
	if empty := parseDeleteCheck("exists=0\nrepo=/x\n"); empty.Repos[0].Unpushed == nil {
		t.Fatal("Unpushed 应为空切片（JSON 里是 []）")
	}
}

// 删除与检查只认两种布局各自的路径形状。
func TestWorkspaceDirsShape(t *testing.T) {
	for _, c := range []struct {
		ws        store.Workspace
		root, wts string
		ok        bool
	}{
		{store.Workspace{Name: "demo", Path: "/home/u/workspaces/demo"}, "/home/u/workspaces/demo", "/home/u/workspaces/.llmgate/demo", true},
		{store.Workspace{Name: "demo", Path: "/home/u/workspaces/demo", Layout: store.WorkspaceLayoutDir}, "/home/u/workspaces/demo", "/home/u/workspaces/.llmgate/demo", true},
		{store.Workspace{Name: "demo", Path: "/home/u/workspace", Layout: store.WorkspaceLayoutHost}, "/home/u/workspace", "/home/u/.llmgate/worktrees", true},
		{store.Workspace{Name: "demo", Path: "/root/workspace", Layout: store.WorkspaceLayoutHost}, "/root/workspace", "/root/.llmgate/worktrees", true},
		// dir 布局的形状不能冒充 host 布局，反之亦然。
		{store.Workspace{Name: "demo", Path: "/home/u/workspace/demo", Layout: store.WorkspaceLayoutHost}, "", "", false},
		{store.Workspace{Name: "demo", Path: "/home/u/workspace"}, "", "", false},
		{store.Workspace{Name: "demo", Path: "/workspace", Layout: store.WorkspaceLayoutHost}, "", "", false},
		{store.Workspace{Name: "demo", Path: "/home/u/workspace/", Layout: store.WorkspaceLayoutHost}, "", "", false},
		{store.Workspace{Name: "demo", Path: "/home/u/./workspace", Layout: store.WorkspaceLayoutHost}, "", "", false},
		{store.Workspace{Name: "demo", Path: "/home/../workspace", Layout: store.WorkspaceLayoutHost}, "", "", false},
		{store.Workspace{Name: "demo", Path: "/home/u/workspace'", Layout: store.WorkspaceLayoutHost}, "", "", false},
		{store.Workspace{Name: "demo", Path: "/home//u/workspace", Layout: store.WorkspaceLayoutHost}, "", "", false},
		{store.Workspace{Name: "demo", Path: "/home/u/myworkspace", Layout: store.WorkspaceLayoutHost}, "", "", false},
		{store.Workspace{Name: "demo", Path: "/", Layout: store.WorkspaceLayoutHost}, "", "", false},
		{store.Workspace{Name: "demo", Path: "/home/u/workspaces/other"}, "", "", false},
	} {
		ws := c.ws
		root, wts, ok := workspaceDirs(&ws)
		if ok != c.ok || root != c.root || wts != c.wts {
			t.Errorf("workspaceDirs(%s %q) = %q %q %v", ws.Layout, ws.Path, root, wts, ok)
		}
	}
}

// 各形态生成的脚本都放得进 sh -c '…'：没有单引号。
func TestWorkspaceScriptsHaveNoSingleQuote(t *testing.T) {
	scripts := []string{deployKeyScript(), deleteCheckScript("/h/workspace", "/h/.llmgate/worktrees"),
		workspaceRemoveScript("/h/workspace", "/h/.llmgate/worktrees"), workspaceRemoveScript("/h/workspaces/x", "")}
	for _, host := range []bool{false, true} {
		for _, auth := range []string{store.GitAuthHost, store.GitAuthDeployKey, store.GitAuthToken} {
			for _, cred := range []bool{false, true} {
				scripts = append(scripts, workspaceScript(scriptParams{Name: "n", Repo: "https://h/o/r.git", Branch: "b", Host: host, Auth: auth, WithCred: cred}),
					workspaceScript(scriptParams{Name: "n", Host: host, Auth: auth, WithCred: cred}))
			}
		}
	}
	for _, s := range scripts {
		if strings.Contains(s, "'") {
			t.Fatalf("脚本里有单引号：\n%s", s)
		}
	}
}
