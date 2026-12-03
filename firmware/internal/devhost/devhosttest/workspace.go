package devhosttest

// 假主机上的工作空间脚本（internal/devhost/workspace.go）：创建（dir / host 两种布局、host / deploy_key /
// token 三种 git 凭据）、删除、删除前检查与 deploy key 的生成。退出码与输出形状同真脚本；目录真的建在
// 假主机的家目录下（设备经守护进程读写工作空间里的文件），token 形态的专用凭据文件也真的写在家目录下
// （~/.config/llmgate/git-credentials，0600），供用例断言。host 布局创建的标记与暂存目录
// （~/.llmgate/workspace.creating、~/.llmgate/workspace.staging）按真脚本的规则处理：InterruptCreate 留下
// 一次被打断的创建的现场，之后的创建收掉设备自己的残留再照常建；写标记的脚本还在跑时答 99。
//
// 本文件里的字符串一律用英文（同 fake.go）。

import (
	"crypto/ed25519"
	"crypto/rand"
	neturl "net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"
)

var (
	wsCheckRE   = regexp.MustCompile(`^/bin/sh -c '# llmgate-workspace-check root=(\S+) worktrees=(\S+)\n`)
	deployKeyRE = regexp.MustCompile(`^/bin/sh -c '# llmgate-deploy-key\n`)
	// sshCommandRE 取脚本里 export 的 GIT_SSH_COMMAND（双引号里，\" 与 \$ 是转义）。
	sshCommandRE = regexp.MustCompile(`export GIT_SSH_COMMAND="((?:[^"\\]|\\.)*)"`)
)

// FakeRepoStatus 是删除前检查看到的一个仓库的状态（Options.RepoStatus / SetRepoStatus 的值，键是仓库的
// 绝对路径：工作空间根或任务 worktree）。
type FakeRepoStatus struct {
	Dirty int
	// Unpushed 是有没推送提交的分支（短名；"HEAD" 表示游离 HEAD 上的提交）。
	Unpushed []string
	// Stashes 只对工作空间根有意义（stash 是整个仓库共用的）。
	Stashes int
}

// DeployKey 是主机上 deploy key 的公钥行（空 = 还没生成）。
func (h *Host) DeployKey() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.deployPub
}

// MoveAwayWorkspace simulates the admin moving a leftover workspace directory away on the host (e.g. renaming
// ~/workspace to ~/workspace.old): the directory disappears and the fake forgets the workspace living there.
func (h *Host) MoveAwayWorkspace(path string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	for name, ws := range h.workspaces {
		if ws.Path == path {
			delete(h.workspaces, name)
		}
	}
	return os.RemoveAll(path)
}

// AddDeployKey 模拟管理员在 Git 托管站点上把公钥加成仓库 url 的 Deploy key。
func (h *Host) AddDeployKey(url, pub string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, _ := h.repo(url)
	r.DeployKeys = append(slices.Clone(r.DeployKeys), pub)
	if h.repos == nil {
		h.repos = map[string]FakeRepo{}
	}
	h.repos[url] = r
}

// SetRepoStatus 设删除前检查看到的仓库状态（覆盖 Options.RepoStatus 里的同一路径）。
func (h *Host) SetRepoStatus(path string, st FakeRepoStatus) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.repoStatus == nil {
		h.repoStatus = map[string]FakeRepoStatus{}
	}
	h.repoStatus[path] = st
}

// GitCredentialsPath 是 token 形态写的专用凭据文件（家目录下的 .config/llmgate/git-credentials）。
func (h *Host) GitCredentialsPath() string {
	return filepath.Join(h.opt.Home, ".config", "llmgate", "git-credentials")
}

// CreatingMarkerPath 是 host 布局创建进行中的标记（家目录下的 .llmgate/workspace.creating）。
func (h *Host) CreatingMarkerPath() string {
	return filepath.Join(h.opt.Home, ".llmgate", "workspace.creating")
}

// StagingPath 是 host 布局 clone 的暂存目录（家目录下的 .llmgate/workspace.staging）。
func (h *Host) StagingPath() string {
	return filepath.Join(h.opt.Home, ".llmgate", "workspace.staging")
}

// orphanCreatePID 是 InterruptCreate 写进标记的进程号。
const orphanCreatePID = 4242

// InterruptCreate 模拟一次 host 布局创建的 SSH 这一趟半路结束（clone 超时、设备取消、放弃）而脚本没来得及
// 收尾：标记（脚本的进程号）留在主机上；published 为假时还有一个 clone 到一半的暂存目录，为真时暂存目录已经
// 挪成 ~/workspace（结果没交到设备手里）。running 为真时那段脚本还在跑：之后的创建答 99，直到 FinishOrphan。
func (h *Host) InterruptCreate(published, running bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	marker := h.CreatingMarkerPath()
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(marker, []byte(strconv.Itoa(orphanCreatePID)+"\n"), 0o644); err != nil {
		return err
	}
	dir := h.StagingPath()
	if published {
		dir = h.opt.Home + "/workspace"
	}
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "half-cloned"), []byte("x\n"), 0o644); err != nil {
		return err
	}
	h.orphanPID = 0
	if running {
		h.orphanPID = orphanCreatePID
	}
	return nil
}

// FinishOrphan 模拟还在跑的那段脚本走到探针、发现设备已经走了：收掉暂存目录与标记后退出。
func (h *Host) FinishOrphan() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.orphanPID = 0
	if err := os.RemoveAll(h.StagingPath()); err != nil {
		return err
	}
	if err := os.Remove(h.CreatingMarkerPath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// resolveCreating 像真脚本那样处理上一次创建留下的标记与暂存目录（调用方持有 h.mu）：写标记的脚本还在跑答
// 99；否则暂存目录不在时连 ~/workspace 与专用凭据文件一起收（上一次已挪到位、结果没交到设备手里），再删标记；
// 暂存目录有就收。
func (h *Host) resolveCreating(ws string) (string, int) {
	marker, staging := h.CreatingMarkerPath(), h.StagingPath()
	if _, err := os.Lstat(marker); err == nil {
		if h.orphanPID != 0 {
			return "pid=" + strconv.Itoa(h.orphanPID) + "\n", 99
		}
		if _, err := os.Lstat(staging); err != nil {
			if err := os.RemoveAll(ws); err != nil {
				return err.Error() + "\n", 94
			}
			if err := os.Remove(h.GitCredentialsPath()); err != nil && !os.IsNotExist(err) {
				return err.Error() + "\n", 94
			}
		}
		if err := os.Remove(marker); err != nil {
			return err.Error() + "\n", 94
		}
	}
	if err := os.RemoveAll(staging); err != nil {
		return err.Error() + "\n", 94
	}
	return "", 0
}

// GitCredentials 是凭据文件现有的行（文件不在即 nil）。
func (h *Host) GitCredentials() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.readCredentials()
}

func (h *Host) readCredentials() []string {
	data, err := os.ReadFile(h.GitCredentialsPath())
	if err != nil {
		return nil
	}
	var lines []string
	for _, l := range strings.Split(string(data), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// repo 取仓库（AddDeployKey 改过的优先）；调用方持有 h.mu。
func (h *Host) repo(url string) (FakeRepo, bool) {
	if r, ok := h.repos[url]; ok {
		return r, true
	}
	r, ok := h.opt.Repos[url]
	return r, ok
}

// status 取仓库状态（SetRepoStatus 优先）；调用方持有 h.mu。
func (h *Host) status(path string) (FakeRepoStatus, bool) {
	if st, ok := h.repoStatus[path]; ok {
		return st, true
	}
	st, ok := h.opt.RepoStatus[path]
	return st, ok
}

// createWorkspace 解释工作空间创建脚本：退出码与真脚本相同（90 没 git、91 目录已在、92 远端出错、93 没这个
// 分支、96 没有 deploy key、98 写凭据文件失败、99 上一次的创建还在跑），成功回 path=… 行（host 布局前面还有
// 探针行 staged=1）。host 形态的凭证从 stdin 的前两行读，token 形态从第一行（https://账号:令牌@主机）读。
func (h *Host) createWorkspace(command, stdin string) (stdout, stderr string, code int) {
	m := workspaceRE.FindStringSubmatch(command)
	name, url, branch, layout, auth := m[1], m[2], m[3], m[4], m[5]
	if layout == "" {
		layout = "dir"
	}
	if auth == "" {
		auth = "host"
	}
	if strings.Contains(command, "secret") && !strings.Contains(command, "credential.helper") {
		h.t.Errorf("workspace script leaks a secret into argv: %q", command)
	}
	user, token := "", ""
	switch {
	case auth == "token":
		line, _, _ := strings.Cut(stdin, "\n")
		u, err := neturl.Parse(line)
		if !strings.Contains(command, "IFS= read -r GIT_LINE") || err != nil || u.Scheme != "https" || u.User == nil {
			return "", "bad credential line on stdin\n", 98
		}
		user = u.User.Username()
		token, _ = u.User.Password()
		if token == "" || strings.Contains(command, token) || strings.Contains(command, line) {
			h.t.Errorf("workspace script leaks the token into argv: %q", command)
		}
		if !strings.Contains(command, "umask 077") {
			h.t.Errorf("token script does not create the credentials file under umask 077: %q", command)
		}
		if !strings.Contains(command, "trap cleanup EXIT") {
			h.t.Errorf("token script does not trap-remove its temporary credentials file: %q", command)
		}
		if !strings.Contains(command, `cf="$HOME/.config/llmgate/git-credentials"`) || strings.Contains(command, ".config/git") {
			h.t.Errorf("token script does not use the dedicated credentials file: %q", command)
		}
	case strings.Contains(command, "read -r GIT_USER"):
		lines := strings.SplitN(stdin, "\n", 3)
		if len(lines) < 2 {
			return "", "", 2
		}
		user, token = lines[0], lines[1]
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.git == "" {
		return "", "", 90
	}
	path := h.opt.Home + "/workspaces/" + name
	if layout == "host" {
		path = h.opt.Home + "/workspace"
		if stderr, code := h.resolveCreating(path); code != 0 {
			return "", stderr, code
		}
		if _, err := os.Lstat(path); err == nil {
			return "", "", 91
		}
		for _, ws := range h.workspaces {
			if ws.Path == path {
				return "", "", 91
			}
		}
	} else if _, exists := h.workspaces[name]; exists {
		return "", "", 91
	}
	sshCommand := ""
	if auth == "deploy_key" {
		sm := sshCommandRE.FindStringSubmatch(command)
		if sm == nil {
			h.t.Errorf("deploy key script does not set GIT_SSH_COMMAND: %q", command)
			return "", "", 2
		}
		sshCommand = strings.NewReplacer(`\"`, `"`, `\$`, `$`).Replace(sm[1])
		if h.deployPub == "" {
			return "", "", 96
		}
	}
	if url != "" {
		repo, ok := h.repo(url)
		switch {
		case !ok:
			return "", "fatal: repository '" + url + "' not found\n", 92
		case auth == "deploy_key" && !slices.Contains(repo.DeployKeys, h.deployPub):
			return "", "git@example: Permission denied (publickey).\nfatal: Could not read from remote repository.\n", 92
		case auth != "deploy_key" && repo.User != "" && (repo.User != user || repo.Token != token):
			return "", "fatal: Authentication failed for '" + url + "'\n", 92
		case branch != "":
			if !slices.Contains(repo.Branches, branch) {
				return "", "", 93
			}
		case len(repo.Branches) == 0:
			return "", "", 93
		}
	}
	// 目录真的建在守护进程的家目录下：设备经守护进程读写工作空间里的文件（创作工作空间）。
	if err := os.MkdirAll(path, 0o755); err != nil {
		return "", err.Error() + "\n", 94
	}
	ws := FakeWorkspace{Name: name, Path: path, URL: url, Branch: branch, User: user, Token: token, Layout: layout, Auth: auth}
	if url != "" && auth == "deploy_key" && strings.Contains(command, `config core.sshCommand "$GIT_SSH_COMMAND"`) {
		ws.SSHCommand = sshCommand
	}
	if url != "" && auth == "token" {
		if err := h.writeCredential(strings.SplitN(stdin, "\n", 2)[0]); err != nil {
			_ = os.RemoveAll(path)
			return "", err.Error() + "\n", 98
		}
		if strings.Contains(command, `config credential.helper ""`) && strings.Contains(command, "config --add credential.helper") {
			ws.CredentialHelper = `store --file="` + h.GitCredentialsPath() + `"`
		}
	}
	h.workspaces[name] = ws
	if layout == "host" {
		return "staged=1\npath=" + path + "\n", "", 0
	}
	return "path=" + path + "\n", "", 0
}

// writeCredential 像真脚本那样落专用凭据文件：只有这一行（整份替换），目录 0700、文件 0600。调用方持有 h.mu。
func (h *Host) writeCredential(line string) error {
	file := h.GitCredentialsPath()
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	if err := os.Chmod(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, []byte(line+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

// removeWorkspace 解释删除脚本：删掉路径相同的记录与家目录下的目录；worktrees 非空（host 布局）连带删它、
// 创建的暂存目录与标记和专用凭据文件。
func (h *Host) removeWorkspace(path, worktrees string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for name, ws := range h.workspaces {
		if ws.Path == path {
			delete(h.workspaces, name)
		}
	}
	if path == h.opt.Home+"/workspace" || strings.HasPrefix(path, h.opt.Home+"/workspaces/") {
		_ = os.RemoveAll(path)
	}
	delete(h.repoStatus, path)
	if worktrees != "" && path == h.opt.Home+"/workspace" {
		_ = os.RemoveAll(h.StagingPath())
		_ = os.Remove(h.CreatingMarkerPath())
		_ = os.Remove(h.GitCredentialsPath())
	}
	if worktrees != "" && strings.HasPrefix(worktrees, h.opt.Home+"/") {
		_ = os.RemoveAll(worktrees)
		for p := range h.repoStatus {
			if strings.HasPrefix(p, worktrees+"/") {
				delete(h.repoStatus, p)
			}
		}
	}
}

// deleteCheck 答删除前检查脚本，输出形状同真脚本：没 git 即 90；exists=0|1，然后每个仓库一段 repo= / kind= /
// dirty= / unpushed= / stashes=。根在（目录在或有记录）且是仓库（有仓库地址或设了状态）时报它；worktree 按设了
// 状态的路径报（按路径排序）。
func (h *Host) deleteCheck(root, worktrees string) (string, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.git == "" {
		return "", 90
	}
	var b strings.Builder
	exists, cloned := false, false
	if _, err := os.Lstat(root); err == nil {
		exists = true
	}
	for _, ws := range h.workspaces {
		if ws.Path == root {
			exists, cloned = true, ws.URL != ""
		}
	}
	report := func(path, kind string, st FakeRepoStatus) {
		b.WriteString("repo=" + path + "\nkind=" + kind + "\n")
		b.WriteString("dirty=" + strconv.Itoa(st.Dirty) + "\n")
		for _, br := range st.Unpushed {
			if br == "HEAD" {
				b.WriteString("unpushed=HEAD\n")
			} else {
				b.WriteString("unpushed=refs/heads/" + br + "\n")
			}
		}
		if kind == "root" {
			b.WriteString("stashes=" + strconv.Itoa(st.Stashes) + "\n")
		}
	}
	if exists {
		b.WriteString("exists=1\n")
		if st, ok := h.status(root); ok || cloned {
			report(root, "root", st)
		}
	} else {
		b.WriteString("exists=0\n")
	}
	var wts []string
	seen := map[string]bool{}
	for _, m := range []map[string]FakeRepoStatus{h.repoStatus, h.opt.RepoStatus} {
		for p := range m {
			if strings.HasPrefix(p, worktrees+"/") && !seen[p] {
				seen[p] = true
				wts = append(wts, p)
			}
		}
	}
	sort.Strings(wts)
	for _, p := range wts {
		st, _ := h.status(p)
		report(p, "worktree", st)
	}
	return b.String(), 0
}

// ensureDeployKey 答 deploy key 脚本：没有 ssh-keygen 即 90；否则幂等地生成一把真 ed25519 公钥并回它。
func (h *Host) ensureDeployKey() (string, int) {
	if h.opt.NoSSHKeygen {
		return "", 90
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.deployPub == "" {
		pk, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return "", 95
		}
		sp, err := ssh.NewPublicKey(pk)
		if err != nil {
			return "", 95
		}
		h.deployPub = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp))) + " llmgate-deploy"
	}
	return "pub=" + h.deployPub + "\n", 0
}
