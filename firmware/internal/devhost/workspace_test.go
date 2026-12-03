package devhost_test

// 工作空间（workspace.go）验收：先校验后落地（仓库找不到 / 凭证不对 / 分支不存在都不建
// 目录）、凭证只经 stdin 交给脚本、克隆成功记下路径、同名目录拒绝、删除只认自己的路径、
// 受控纳管主机一律被拒。

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/llm-net/llm-gate/firmware/internal/devhost"
	"github.com/llm-net/llm-gate/firmware/internal/devhost/devhosttest"
	"github.com/llm-net/llm-gate/firmware/internal/store"
)

const wsToken = "ghp_TESTTOKEN0123456789abcdef"

func TestWorkspaceCreateAndRemove(t *testing.T) {
	f := newFixture(t, devhosttest.Options{Username: "dev", Git: "git version 2.43.0", Repos: map[string]devhosttest.FakeRepo{
		"https://github.com/octocat/hello.git": {Branches: []string{"main", "dev"}},
		"https://github.com/acme/private.git":  {Branches: []string{"main"}, User: "octocat", Token: wsToken},
	}})
	host := f.enroll(t, "dev", false)
	ctx := context.Background()
	cred, err := f.st.CreateCredential(ctx, store.NewCredential{Kind: store.CredentialKindGit, Host: "github.com", Username: "octocat", Secret: wsToken})
	if err != nil {
		t.Fatal(err)
	}
	secret, err := f.st.GetCredentialSecret(ctx, cred.ID)
	if err != nil {
		t.Fatal(err)
	}

	// 公开仓库、指定分支：建成。
	res, err := f.dev.CreateWorkspace(ctx, devhost.WorkspaceRequest{HostID: host.ID, Name: "hello", RepoURL: "https://github.com/octocat/hello.git", Branch: "dev"})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	if !strings.HasSuffix(res.Path, "/workspaces/hello") || res.Host.ID != host.ID {
		t.Fatalf("结果 = %+v", res)
	}
	if ws := f.host.Workspaces()["hello"]; ws.URL != "https://github.com/octocat/hello.git" || ws.Branch != "dev" || ws.User != "" {
		t.Fatalf("主机上的目录 = %+v", ws)
	}
	// 同名再建：主机上已有目录。
	if _, err := f.dev.CreateWorkspace(ctx, devhost.WorkspaceRequest{HostID: host.ID, Name: "hello"}); err == nil || code(t, err) != devhost.CodeWorkspaceDirExists {
		t.Fatalf("同名应答 workspace_dir_exists：%v", err)
	}
	// 分支不存在：不建目录。
	if _, err := f.dev.CreateWorkspace(ctx, devhost.WorkspaceRequest{HostID: host.ID, Name: "nobranch", RepoURL: "https://github.com/octocat/hello.git", Branch: "nope"}); err == nil || code(t, err) != devhost.CodeBranchNotFound {
		t.Fatalf("分支不存在应答 branch_not_found：%v", err)
	}
	// 仓库不存在。
	if _, err := f.dev.CreateWorkspace(ctx, devhost.WorkspaceRequest{HostID: host.ID, Name: "norepo", RepoURL: "https://github.com/octocat/missing.git"}); err == nil || code(t, err) != devhost.CodeRepoNotFound {
		t.Fatalf("仓库不存在应答 repo_not_found：%v", err)
	}
	// 私有仓库没带凭证 / 凭证不对：认证失败。
	if _, err := f.dev.CreateWorkspace(ctx, devhost.WorkspaceRequest{HostID: host.ID, Name: "private", RepoURL: "https://github.com/acme/private.git"}); err == nil || code(t, err) != devhost.CodeRepoAuthFailed {
		t.Fatalf("没带凭证应答 repo_auth_failed：%v", err)
	}
	if got := f.host.Workspaces(); len(got) != 1 {
		t.Fatalf("失败的创建不该留下目录：%+v", got)
	}
	// 带凭证：建成，凭证只在 stdin、不在命令行。
	res, err = f.dev.CreateWorkspace(ctx, devhost.WorkspaceRequest{HostID: host.ID, Name: "private", RepoURL: "https://github.com/acme/private.git", Branch: "main", Credential: &secret})
	if err != nil {
		t.Fatalf("带凭证 CreateWorkspace: %v", err)
	}
	if ws := f.host.Workspaces()["private"]; ws.User != "octocat" || ws.Token != wsToken {
		t.Fatalf("主机收到的凭证 = %+v", ws)
	}
	for _, e := range f.host.Execs() {
		if strings.Contains(e.Command, wsToken) {
			t.Fatal("令牌拼进了命令行")
		}
	}
	// 空目录空间：不调 git 也行，但主机得有 git（脚本第一步就查）。
	res, err = f.dev.CreateWorkspace(ctx, devhost.WorkspaceRequest{HostID: host.ID, Name: "scratch"})
	if err != nil || f.host.Workspaces()["scratch"].URL != "" {
		t.Fatalf("空目录空间：%v / %+v", err, f.host.Workspaces())
	}
	// 入参：没仓库不能有分支 / 凭证；名称非法。
	for name, req := range map[string]devhost.WorkspaceRequest{
		"没仓库有分支": {HostID: host.ID, Name: "x1", Branch: "main"},
		"没仓库有凭证": {HostID: host.ID, Name: "x2", Credential: &secret},
		"名称非法":   {HostID: host.ID, Name: "bad name"},
		"地址非法":   {HostID: host.ID, Name: "x3", RepoURL: "https://x/$(id)"},
	} {
		if _, err := f.dev.CreateWorkspace(ctx, req); err == nil || code(t, err) != devhost.CodeInvalidHost {
			t.Fatalf("%s 应答 invalid_host：%v", name, err)
		}
	}

	// 删除：只认自己的路径形状；目录收掉。
	ws := &store.Workspace{HostID: host.ID, Name: "scratch", Path: res.Path}
	if _, err := f.dev.RemoveWorkspaceDir(ctx, ws); err != nil {
		t.Fatalf("RemoveWorkspaceDir: %v", err)
	}
	if _, still := f.host.Workspaces()["scratch"]; still {
		t.Fatal("目录没删掉")
	}
	for name, bad := range map[string]*store.Workspace{
		"根目录":  {HostID: host.ID, Name: "scratch", Path: "/"},
		"越界":   {HostID: host.ID, Name: "scratch", Path: "/home/dev/workspaces/../scratch"},
		"名字不符": {HostID: host.ID, Name: "scratch", Path: "/home/dev/workspaces/other"},
		"带引号":  {HostID: host.ID, Name: "scratch", Path: "/home/dev/workspaces/scratch'"},
	} {
		if _, err := f.dev.RemoveWorkspaceDir(ctx, bad); err == nil || code(t, err) != devhost.CodeInvalidHost {
			t.Fatalf("%s 应拒绝：%v", name, err)
		}
	}
}

func TestWorkspaceNeedsGitAndWorker(t *testing.T) {
	ctx := context.Background()
	// 没装 git：tool_missing。
	f := newFixture(t, devhosttest.Options{Username: "dev"})
	host := f.enroll(t, "dev", false)
	if _, err := f.dev.CreateWorkspace(ctx, devhost.WorkspaceRequest{HostID: host.ID, Name: "x"}); err == nil || code(t, err) != devhost.CodeToolMissing {
		t.Fatalf("没 git 应答 tool_missing：%v", err)
	}
	if _, err := f.dev.WorkspaceDeleteCheck(ctx, &store.Workspace{HostID: host.ID, Name: "x", Path: "/home/dev/workspace", Layout: store.WorkspaceLayoutHost}); err == nil || code(t, err) != devhost.CodeToolMissing {
		t.Fatalf("没 git 的删除前检查应答 tool_missing：%v", err)
	}
	// 只有工作节点能开工作空间：受控纳管、模型服务节点、Firecracker 节点一律 host_kind_not_allowed，不连主机。
	for _, kind := range []string{store.AgentHostKindManaged, store.AgentHostKindModelService, store.AgentHostKindVMNode} {
		g := newFixture(t, devhosttest.Options{Username: "root", Git: "git version 2.43.0"})
		other := g.enrollKind(t, kind, "root", false)
		before := len(g.host.Execs())
		if _, err := g.dev.CreateWorkspace(ctx, devhost.WorkspaceRequest{HostID: other.ID, Name: "x"}); err == nil || code(t, err) != devhost.CodeKindNotAllowed {
			t.Fatalf("%s 建工作空间应答 host_kind_not_allowed：%v", kind, err)
		}
		if _, err := g.dev.CreateWorkspace(ctx, devhost.WorkspaceRequest{HostID: other.ID, Name: "x", Layout: store.WorkspaceLayoutHost}); err == nil || code(t, err) != devhost.CodeKindNotAllowed {
			t.Fatalf("%s 建新布局工作空间应答 host_kind_not_allowed：%v", kind, err)
		}
		if _, err := g.dev.RemoveWorkspaceDir(ctx, &store.Workspace{HostID: other.ID, Name: "x", Path: "/root/workspaces/x"}); err == nil || code(t, err) != devhost.CodeKindNotAllowed {
			t.Fatalf("%s 删除应答 host_kind_not_allowed：%v", kind, err)
		}
		if _, err := g.dev.EnsureDeployKey(ctx, other.ID); err == nil || code(t, err) != devhost.CodeKindNotAllowed {
			t.Fatalf("%s 生成 deploy key 应答 host_kind_not_allowed：%v", kind, err)
		}
		if _, err := g.dev.WorkspaceDeleteCheck(ctx, &store.Workspace{HostID: other.ID, Name: "x", Path: "/root/workspace", Layout: store.WorkspaceLayoutHost}); err == nil || code(t, err) != devhost.CodeKindNotAllowed {
			t.Fatalf("%s 删除前检查应答 host_kind_not_allowed：%v", kind, err)
		}
		if len(g.host.Execs()) != before {
			t.Fatalf("%s 的主机不该被连", kind)
		}
		// 工具配置照旧：模型服务节点能探工具，受控纳管与 Firecracker 节点不能。
		_, err := g.dev.Tools(ctx, other.ID)
		if kind == store.AgentHostKindModelService && err != nil {
			t.Fatalf("模型服务节点的工具配置应照常可用：%v", err)
		}
		if kind != store.AgentHostKindModelService && (err == nil || code(t, err) != devhost.CodeKindNotAllowed) {
			t.Fatalf("%s 没有工具配置：%v", kind, err)
		}
	}
}

// host 布局（独占主机）：根固定在 ~/workspace，名称不进路径；~/workspace 已在（设备建的或主机上本来就有）即
// workspace_dir_exists；删除连带 ~/.llmgate/worktrees；删除前检查报根与 worktree。
func TestHostLayoutWorkspace(t *testing.T) {
	home := t.TempDir()
	f := newFixture(t, devhosttest.Options{Username: "dev", Home: home, Git: "git version 2.43.0", Repos: map[string]devhosttest.FakeRepo{
		"https://github.com/acme/private.git": {Branches: []string{"main"}, User: "octocat", Token: wsToken},
	}})
	host := f.enroll(t, "dev", false)
	ctx := context.Background()
	secret := gitSecret(t, f, "octocat", wsToken)

	// 主机上本来就有 ~/workspace：不动它。
	if err := os.MkdirAll(filepath.Join(home, "workspace"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := f.dev.CreateWorkspace(ctx, devhost.WorkspaceRequest{HostID: host.ID, Name: "hello", Layout: store.WorkspaceLayoutHost})
	if err == nil || code(t, err) != devhost.CodeWorkspaceDirExists || !strings.Contains(err.Error(), "~/workspace") {
		t.Fatalf("~/workspace 已在应答 workspace_dir_exists：%v", err)
	}
	if err := os.Remove(filepath.Join(home, "workspace")); err != nil {
		t.Fatal(err)
	}

	// host 形态 + 一次性凭证：克隆进 ~/workspace，凭证只在 stdin。
	res, err := f.dev.CreateWorkspace(ctx, devhost.WorkspaceRequest{HostID: host.ID, Name: "hello", RepoURL: "https://github.com/acme/private.git",
		Branch: "main", Layout: store.WorkspaceLayoutHost, Credential: &secret})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	if res.Path != home+"/workspace" {
		t.Fatalf("路径 = %s", res.Path)
	}
	if ws := f.host.Workspaces()["hello"]; ws.Layout != "host" || ws.Auth != "host" || ws.User != "octocat" || ws.Token != wsToken || ws.SSHCommand != "" || ws.CredentialHelper != "" {
		t.Fatalf("主机上的工作空间 = %+v", ws)
	}
	if f.host.GitCredentials() != nil {
		t.Fatal("host 形态不该写凭据文件")
	}
	noTokenInArgv(t, f)
	// 再建一个（名字不同也不行）：一台主机只放一个。
	if _, err := f.dev.CreateWorkspace(ctx, devhost.WorkspaceRequest{HostID: host.ID, Name: "second", Layout: store.WorkspaceLayoutHost}); err == nil || code(t, err) != devhost.CodeWorkspaceDirExists {
		t.Fatalf("第二个应答 workspace_dir_exists：%v", err)
	}

	// 删除前检查：根与 worktree 的状态原样带回。
	row := &store.Workspace{HostID: host.ID, Name: "hello", Path: res.Path, Layout: store.WorkspaceLayoutHost}
	wt := home + "/.llmgate/worktrees/t1"
	f.host.SetRepoStatus(res.Path, devhosttest.FakeRepoStatus{Dirty: 2, Unpushed: []string{"main", "feat/x=y"}, Stashes: 1})
	f.host.SetRepoStatus(wt, devhosttest.FakeRepoStatus{Dirty: 1, Unpushed: []string{"llmgate/t1-x"}})
	dc, err := f.dev.WorkspaceDeleteCheck(ctx, row)
	if err != nil {
		t.Fatalf("WorkspaceDeleteCheck: %v", err)
	}
	if !dc.Exists || len(dc.Repos) != 2 {
		t.Fatalf("检查结果 = %+v", dc)
	}
	if r := dc.Repos[0]; r.Path != res.Path || r.Worktree || r.Dirty != 2 || r.Stashes != 1 || strings.Join(r.Unpushed, ",") != "main,feat/x=y" {
		t.Fatalf("根 = %+v", r)
	}
	if r := dc.Repos[1]; r.Path != wt || !r.Worktree || r.Dirty != 1 || strings.Join(r.Unpushed, ",") != "llmgate/t1-x" {
		t.Fatalf("worktree = %+v", r)
	}
	if raw, _ := json.Marshal(dc); !strings.Contains(string(raw), `"repos":[{"path":`) || !strings.Contains(string(raw), `"worktree":true`) {
		t.Fatalf("JSON = %s", raw)
	}

	// 删除：根与 ~/.llmgate/worktrees 一起删；之后可以再建。
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := f.dev.RemoveWorkspaceDir(ctx, row); err != nil {
		t.Fatalf("RemoveWorkspaceDir: %v", err)
	}
	for _, p := range []string{res.Path, filepath.Dir(wt)} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s 没删掉：%v", p, err)
		}
	}
	last := f.host.Execs()[len(f.host.Execs())-1].Command
	if !strings.Contains(last, "worktrees="+home+"/.llmgate/worktrees") {
		t.Fatalf("删除命令 = %q", last)
	}
	if dc, err := f.dev.WorkspaceDeleteCheck(ctx, row); err != nil || dc.Exists || len(dc.Repos) != 0 {
		t.Fatalf("删除后的检查 = %+v / %v", dc, err)
	}
	// 形状不对的一律拒绝：host 布局只认 <家目录>/workspace。
	for name, bad := range map[string]*store.Workspace{
		"dir 形状": {HostID: host.ID, Name: "hello", Path: home + "/workspaces/hello", Layout: store.WorkspaceLayoutHost},
		"根目录":    {HostID: host.ID, Name: "hello", Path: "/workspace", Layout: store.WorkspaceLayoutHost},
		"越界":     {HostID: host.ID, Name: "hello", Path: home + "/../workspace", Layout: store.WorkspaceLayoutHost},
	} {
		if _, err := f.dev.RemoveWorkspaceDir(ctx, bad); err == nil || code(t, err) != devhost.CodeInvalidHost {
			t.Fatalf("%s 删除应拒绝：%v", name, err)
		}
		if _, err := f.dev.WorkspaceDeleteCheck(ctx, bad); err == nil || code(t, err) != devhost.CodeInvalidHost {
			t.Fatalf("%s 检查应拒绝：%v", name, err)
		}
	}
	// 空工作空间：只建 ~/workspace。
	res, err = f.dev.CreateWorkspace(ctx, devhost.WorkspaceRequest{HostID: host.ID, Name: "scratch", Layout: store.WorkspaceLayoutHost})
	if err != nil || res.Path != home+"/workspace" {
		t.Fatalf("空工作空间：%v / %+v", err, res)
	}
	if info, err := os.Stat(res.Path); err != nil || !info.IsDir() {
		t.Fatalf("~/workspace 没建出来：%v", err)
	}
	// 设备上的工作空间没有主机目录可查。
	if _, err := f.dev.WorkspaceDeleteCheck(ctx, &store.Workspace{Name: "local", Path: "/data/workspaces/x"}); err == nil || code(t, err) != devhost.CodeInvalidHost {
		t.Fatalf("设备上的工作空间应拒绝检查：%v", err)
	}
}

// dir 布局的删除前检查：根是 …/workspaces/<name>，worktree 在 …/workspaces/.llmgate/<name>/。
func TestDirLayoutDeleteCheck(t *testing.T) {
	f := newFixture(t, devhosttest.Options{Username: "dev", Git: "git version 2.43.0", Repos: map[string]devhosttest.FakeRepo{
		"https://github.com/octocat/hello.git": {Branches: []string{"main"}},
	}})
	host := f.enroll(t, "dev", false)
	ctx := context.Background()
	res, err := f.dev.CreateWorkspace(ctx, devhost.WorkspaceRequest{HostID: host.ID, Name: "hello", RepoURL: "https://github.com/octocat/hello.git"})
	if err != nil {
		t.Fatal(err)
	}
	wt := filepath.Dir(res.Path) + "/.llmgate/hello/t3"
	f.host.SetRepoStatus(wt, devhosttest.FakeRepoStatus{Unpushed: []string{"llmgate/t3-y"}})
	f.host.SetRepoStatus(filepath.Dir(res.Path)+"/.llmgate/other/t1", devhosttest.FakeRepoStatus{Dirty: 9})
	dc, err := f.dev.WorkspaceDeleteCheck(ctx, &store.Workspace{HostID: host.ID, Name: "hello", Path: res.Path})
	if err != nil {
		t.Fatal(err)
	}
	if !dc.Exists || len(dc.Repos) != 2 || dc.Repos[0].Path != res.Path || dc.Repos[0].Dirty != 0 || len(dc.Repos[0].Unpushed) != 0 ||
		dc.Repos[1].Path != wt || !dc.Repos[1].Worktree || dc.Repos[1].Unpushed[0] != "llmgate/t3-y" {
		t.Fatalf("检查结果 = %+v", dc)
	}
	// dir 布局的删除只删目录本身，不带 worktrees。
	if _, err := f.dev.RemoveWorkspaceDir(ctx, &store.Workspace{HostID: host.ID, Name: "hello", Path: res.Path}); err != nil {
		t.Fatal(err)
	}
	if last := f.host.Execs()[len(f.host.Execs())-1].Command; strings.Contains(last, "worktrees=") {
		t.Fatalf("dir 布局的删除命令 = %q", last)
	}
}

// deploy key：只用于 host 布局、SSH 地址、不带凭证；生成幂等、公钥是 ed25519；主机上没密钥 deploy_key_missing；
// 公钥没加到仓库时认证失败；加上后克隆并设 core.sshCommand。
func TestDeployKeyWorkspace(t *testing.T) {
	const repo = "git@github.com:acme/app.git"
	f := newFixture(t, devhosttest.Options{Username: "dev", Git: "git version 2.43.0", Repos: map[string]devhosttest.FakeRepo{
		repo:                                   {Branches: []string{"main"}},
		"https://github.com/acme/app.git":      {Branches: []string{"main"}},
		"ssh://git@git.example.com/acme/x.git": {Branches: []string{"main"}},
	}})
	host := f.enroll(t, "dev", false)
	ctx := context.Background()
	secret := gitSecret(t, f, "octocat", wsToken)
	base := devhost.WorkspaceRequest{HostID: host.ID, Name: "app", RepoURL: repo, Branch: "main", Layout: store.WorkspaceLayoutHost, GitAuth: store.GitAuthDeployKey}

	for name, mutate := range map[string]func(*devhost.WorkspaceRequest){
		"dir 布局":   func(r *devhost.WorkspaceRequest) { r.Layout = "" },
		"没有仓库":     func(r *devhost.WorkspaceRequest) { r.RepoURL, r.Branch = "", "" },
		"https 地址": func(r *devhost.WorkspaceRequest) { r.RepoURL = "https://github.com/acme/app.git" },
		"带凭证":      func(r *devhost.WorkspaceRequest) { r.Credential = &secret },
		"未知形态":     func(r *devhost.WorkspaceRequest) { r.GitAuth = "ssh_agent" },
		"未知布局":     func(r *devhost.WorkspaceRequest) { r.Layout = "vm" },
	} {
		req := base
		mutate(&req)
		if _, err := f.dev.CreateWorkspace(ctx, req); err == nil || code(t, err) != devhost.CodeInvalidHost {
			t.Fatalf("%s 应答 invalid_host：%v", name, err)
		}
	}
	// 还没生成密钥。
	if _, err := f.dev.CreateWorkspace(ctx, base); err == nil || code(t, err) != devhost.CodeDeployKeyMissing {
		t.Fatalf("没有 deploy key 应答 deploy_key_missing：%v", err)
	}
	pub, err := f.dev.EnsureDeployKey(ctx, host.ID)
	if err != nil {
		t.Fatalf("EnsureDeployKey: %v", err)
	}
	key, comment, _, _, err := ssh.ParseAuthorizedKey([]byte(pub))
	if err != nil || key.Type() != ssh.KeyAlgoED25519 || comment != "llmgate-deploy" || pub != f.host.DeployKey() {
		t.Fatalf("公钥 = %q（err=%v）", pub, err)
	}
	if again, err := f.dev.EnsureDeployKey(ctx, host.ID); err != nil || again != pub {
		t.Fatalf("第二次生成应沿用同一把：%q / %v", again, err)
	}
	// 公钥还没加到仓库：认证失败，不建目录。
	_, err = f.dev.CreateWorkspace(ctx, base)
	if err == nil || code(t, err) != devhost.CodeRepoAuthFailed || !strings.Contains(err.Error(), "Deploy key") {
		t.Fatalf("公钥没加应答 repo_auth_failed：%v", err)
	}
	if len(f.host.Workspaces()) != 0 {
		t.Fatal("认证失败不该留下目录")
	}
	f.host.AddDeployKey(repo, pub)
	res, err := f.dev.CreateWorkspace(ctx, base)
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	ws := f.host.Workspaces()["app"]
	if !strings.HasSuffix(res.Path, "/workspace") || ws.Auth != "deploy_key" ||
		ws.SSHCommand != `ssh -i "$HOME/.ssh/llmgate_deploy_ed25519" -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new` {
		t.Fatalf("结果 = %+v，主机上 = %+v", res, ws)
	}
	// ssh:// 形式同样可以。
	g := newFixture(t, devhosttest.Options{Username: "dev", Git: "git version 2.43.0", Repos: map[string]devhosttest.FakeRepo{
		"ssh://git@git.example.com/acme/x.git": {Branches: []string{"main"}},
	}})
	gh := g.enroll(t, "dev", false)
	gpub, err := g.dev.EnsureDeployKey(ctx, gh.ID)
	if err != nil {
		t.Fatal(err)
	}
	g.host.AddDeployKey("ssh://git@git.example.com/acme/x.git", gpub)
	if _, err := g.dev.CreateWorkspace(ctx, devhost.WorkspaceRequest{HostID: gh.ID, Name: "x", RepoURL: "ssh://git@git.example.com/acme/x.git",
		Layout: store.WorkspaceLayoutHost, GitAuth: store.GitAuthDeployKey}); err != nil {
		t.Fatalf("ssh:// 地址：%v", err)
	}

	// 没有 ssh-keygen：tool_missing。
	n := newFixture(t, devhosttest.Options{Username: "dev", Git: "git version 2.43.0", NoSSHKeygen: true})
	nh := n.enroll(t, "dev", false)
	if _, err := n.dev.EnsureDeployKey(ctx, nh.ID); err == nil || code(t, err) != devhost.CodeToolMissing || !strings.Contains(err.Error(), "ssh-keygen") {
		t.Fatalf("没 ssh-keygen 应答 tool_missing：%v", err)
	}
}

// token：只用于 host 布局、https 地址、必须带 git 凭证；令牌只在 stdin；只落专用凭据文件
// ~/.config/llmgate/git-credentials（0600、目录 0700、只有这一行），使用者自己的凭据文件不动；令牌不对时不写
// 文件、不建目录；克隆后仓库 helper 指向专用文件；删除主机目录时专用文件一并删掉。
func TestTokenWorkspace(t *testing.T) {
	const repo = "https://github.com/acme/private.git"
	home := t.TempDir()
	f := newFixture(t, devhosttest.Options{Username: "dev", Home: home, Git: "git version 2.43.0", Repos: map[string]devhosttest.FakeRepo{
		repo:                          {Branches: []string{"main"}, User: "octocat", Token: wsToken},
		"git@github.com:acme/app.git": {Branches: []string{"main"}},
	}})
	host := f.enroll(t, "dev", false)
	ctx := context.Background()
	secret := gitSecret(t, f, "octocat", wsToken)
	base := devhost.WorkspaceRequest{HostID: host.ID, Name: "app", RepoURL: repo, Branch: "main", Layout: store.WorkspaceLayoutHost,
		GitAuth: store.GitAuthToken, Credential: &secret}
	for name, mutate := range map[string]func(*devhost.WorkspaceRequest){
		"dir 布局": func(r *devhost.WorkspaceRequest) { r.Layout = store.WorkspaceLayoutDir },
		"没有凭证":   func(r *devhost.WorkspaceRequest) { r.Credential = nil },
		"ssh 地址": func(r *devhost.WorkspaceRequest) { r.RepoURL = "git@github.com:acme/app.git" },
		"没有仓库":   func(r *devhost.WorkspaceRequest) { r.RepoURL, r.Branch, r.Credential = "", "", nil },
	} {
		req := base
		mutate(&req)
		if _, err := f.dev.CreateWorkspace(ctx, req); err == nil || code(t, err) != devhost.CodeInvalidHost {
			t.Fatalf("%s 应答 invalid_host：%v", name, err)
		}
	}
	// 使用者自己的凭据文件（git 缺省查找的两处）：设备一概不碰。
	cf := f.host.GitCredentialsPath()
	if cf != home+"/.config/llmgate/git-credentials" {
		t.Fatalf("专用凭据文件 = %s", cf)
	}
	userFiles := map[string]string{
		home + "/.config/git/credentials": "https://old:stale@github.com\nhttps://x:y@gitlab.com\n",
		home + "/.git-credentials":        "https://me:mine@github.com\n",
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
				t.Fatalf("%s：动了使用者的 %s = %q", what, p, got)
			}
		}
	}
	// 令牌不对：认证失败，不写凭据文件、不建目录。
	wrong := gitSecret(t, f, "octocat2", "ghp_WRONG")
	bad := base
	bad.Credential = &wrong
	if _, err := f.dev.CreateWorkspace(ctx, bad); err == nil || code(t, err) != devhost.CodeRepoAuthFailed {
		t.Fatalf("令牌不对应答 repo_auth_failed：%v", err)
	}
	if got := f.host.GitCredentials(); got != nil || len(f.host.Workspaces()) != 0 {
		t.Fatalf("失败后凭据文件 = %q，目录 = %+v", got, f.host.Workspaces())
	}
	userUntouched("令牌不对")

	res, err := f.dev.CreateWorkspace(ctx, base)
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	if res.Path != home+"/workspace" {
		t.Fatalf("路径 = %s", res.Path)
	}
	if got := f.host.GitCredentials(); strings.Join(got, "\n") != "https://octocat:"+wsToken+"@github.com" {
		t.Fatalf("凭据文件 = %q", got)
	}
	userUntouched("建成")
	info, err := os.Stat(cf)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("凭据文件权限 = %v（err=%v）", info.Mode(), err)
	}
	if dir, _ := os.Stat(filepath.Dir(cf)); dir.Mode().Perm() != 0o700 {
		t.Fatalf("凭据目录权限 = %v", dir.Mode())
	}
	ws := f.host.Workspaces()["app"]
	if ws.Auth != "token" || ws.User != "octocat" || ws.Token != wsToken || ws.CredentialHelper != `store --file="`+cf+`"` {
		t.Fatalf("主机上的工作空间 = %+v", ws)
	}
	noTokenInArgv(t, f)
	sawStdin := false
	for _, e := range f.host.Execs() {
		sawStdin = sawStdin || strings.Contains(e.Stdin, wsToken)
	}
	if !sawStdin {
		t.Fatal("令牌应经 stdin 交给主机")
	}
	// 删除主机目录：专用凭据文件一并删掉，使用者的不动。
	if _, err := f.dev.RemoveWorkspaceDir(ctx, &store.Workspace{HostID: host.ID, Name: "app", Path: res.Path, Layout: store.WorkspaceLayoutHost, GitAuth: store.GitAuthToken}); err != nil {
		t.Fatalf("RemoveWorkspaceDir: %v", err)
	}
	if _, err := os.Stat(cf); !os.IsNotExist(err) {
		t.Fatalf("专用凭据文件没删：%v", err)
	}
	last := f.host.Execs()[len(f.host.Execs())-1].Command
	if !strings.Contains(last, home+"/.config/llmgate/git-credentials") || !strings.Contains(last, home+"/.llmgate/workspace.staging") ||
		!strings.Contains(last, home+"/.llmgate/workspace.creating") {
		t.Fatalf("删除命令 = %q", last)
	}
	userUntouched("删除之后")
}

// host 布局的创建可以重试：SSH 这一趟半路结束留下的现场（标记 + 暂存目录，或已挪到位、结果没交出去的
// ~/workspace）在下一次创建时收掉、照常建成；那段脚本还在跑时答 409 workspace_busy、什么都不动；没有标记的
// ~/workspace 仍是 workspace_dir_exists。
func TestHostLayoutCreateRetry(t *testing.T) {
	const repo = "https://github.com/acme/private.git"
	home := t.TempDir()
	f := newFixture(t, devhosttest.Options{Username: "dev", Home: home, Git: "git version 2.43.0", Repos: map[string]devhosttest.FakeRepo{
		repo: {Branches: []string{"main"}, User: "octocat", Token: wsToken},
	}})
	host := f.enroll(t, "dev", false)
	ctx := context.Background()
	secret := gitSecret(t, f, "octocat", wsToken)
	req := devhost.WorkspaceRequest{HostID: host.ID, Name: "app", RepoURL: repo, Branch: "main", Layout: store.WorkspaceLayoutHost,
		GitAuth: store.GitAuthToken, Credential: &secret}
	ws := home + "/workspace"
	exists := func(p string) bool {
		_, err := os.Lstat(p)
		return err == nil
	}
	created := func(what string) {
		t.Helper()
		res, err := f.dev.CreateWorkspace(ctx, req)
		if err != nil || res.Path != ws {
			t.Fatalf("%s：%v / %+v", what, err, res)
		}
		if exists(f.host.CreatingMarkerPath()) || exists(f.host.StagingPath()) || exists(ws+"/half-cloned") || len(f.host.GitCredentials()) != 1 {
			t.Fatalf("%s：残留没收干净", what)
		}
		if _, err := f.dev.RemoveWorkspaceDir(ctx, &store.Workspace{HostID: host.ID, Name: "app", Path: ws, Layout: store.WorkspaceLayoutHost}); err != nil {
			t.Fatal(err)
		}
	}

	// clone 到一半被打断（脚本已不在）：重试收掉暂存目录，照常建成。
	if err := f.host.InterruptCreate(false, false); err != nil {
		t.Fatal(err)
	}
	created("clone 到一半被打断")
	// 已挪成 ~/workspace、path= 没交到设备手里：连那个 ~/workspace 一起收掉重来。
	if err := f.host.InterruptCreate(true, false); err != nil {
		t.Fatal(err)
	}
	created("已到位没交出去")

	// 那段脚本还在跑：409 workspace_busy，暂存目录与标记原样；它自己收尾之后重试照常建成。
	if err := f.host.InterruptCreate(false, true); err != nil {
		t.Fatal(err)
	}
	_, err := f.dev.CreateWorkspace(ctx, req)
	if err == nil || code(t, err) != devhost.CodeWorkspaceBusy || !strings.Contains(err.Error(), "4242") {
		t.Fatalf("上一次还在跑应答 workspace_busy：%v", err)
	}
	if c, status, ok := devhost.StatusFromError(err); !ok || c != devhost.CodeWorkspaceBusy || status != http.StatusConflict {
		t.Fatalf("workspace_busy 的 HTTP 状态 = %s %d", c, status)
	}
	if !exists(f.host.CreatingMarkerPath()) || !exists(f.host.StagingPath()) || exists(ws) {
		t.Fatal("答忙时不该动主机上的东西")
	}
	if err := f.host.FinishOrphan(); err != nil {
		t.Fatal(err)
	}
	created("上一次的脚本已收尾")

	// 没有标记而 ~/workspace 在：不是设备的，照旧 workspace_dir_exists，不动它。
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ws+"/mine", []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := f.dev.CreateWorkspace(ctx, req); err == nil || code(t, err) != devhost.CodeWorkspaceDirExists {
		t.Fatalf("使用者的 ~/workspace 应答 workspace_dir_exists：%v", err)
	}
	if !exists(ws+"/mine") || f.host.GitCredentials() != nil {
		t.Fatal("使用者的 ~/workspace 被动了，或留下了凭据文件")
	}
}

// gitSecret 在设备上建一把 git 凭证并取回带明文的那一份。
func gitSecret(t *testing.T, f *fixture, user, token string) store.CredentialSecret {
	t.Helper()
	ctx := context.Background()
	cred, err := f.st.CreateCredential(ctx, store.NewCredential{Kind: store.CredentialKindGit, Host: "github.com", Username: user, Secret: token})
	if err != nil {
		t.Fatal(err)
	}
	secret, err := f.st.GetCredentialSecret(ctx, cred.ID)
	if err != nil {
		t.Fatal(err)
	}
	return secret
}

// noTokenInArgv 断言令牌没拼进任何一条命令行。
func noTokenInArgv(t *testing.T, f *fixture) {
	t.Helper()
	for _, e := range f.host.Execs() {
		if strings.Contains(e.Command, wsToken) || strings.Contains(e.Command, "ghp_WRONG") {
			t.Fatalf("令牌拼进了命令行：%q", e.Command)
		}
	}
}
