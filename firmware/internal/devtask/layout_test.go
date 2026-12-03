package devtask

// 两种布局的 worktree 位置与收尾（不起对话，只跑 git.go 的固定脚本）：假工作节点（agenthosttest）把 /bin/sh -s
// 交给本机 sh，HOME 是临时目录，工作空间是真 Git 仓库（远端是本机裸仓库）：
//   - host 布局：worktree 在 ~/.llmgate/worktrees/t<seq>，收尾删 worktree 与分支，删空间时整个 ~/.llmgate/worktrees 收掉；
//   - dir 布局：worktree 在 ~/workspaces/.llmgate/<空间名>/t<seq>，同样的收尾；
//   - deploy_key / token 形态不注入一次性凭证（凭据在仓库配置里）。

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/llm-net/llm-gate/firmware/internal/agenthost"
	"github.com/llm-net/llm-gate/firmware/internal/agenthost/agenthosttest"
	"github.com/llm-net/llm-gate/firmware/internal/store"
)

func TestWorktreeRootByLayout(t *testing.T) {
	for _, c := range []struct {
		ws   store.Workspace
		want string
	}{
		{store.Workspace{Name: "demo", Path: "/home/u/workspaces/demo"}, "/home/u/workspaces/.llmgate/demo/t7"},
		{store.Workspace{Name: "demo", Path: "/home/u/workspaces/demo", Layout: store.WorkspaceLayoutDir}, "/home/u/workspaces/.llmgate/demo/t7"},
		{store.Workspace{Name: "demo", Path: "/home/u/workspace", Layout: store.WorkspaceLayoutHost}, "/home/u/.llmgate/worktrees/t7"},
		{store.Workspace{Name: "demo", Path: "/root/workspace", Layout: store.WorkspaceLayoutHost}, "/root/.llmgate/worktrees/t7"},
	} {
		if wt, err := worktreePath(c.ws, 7); err != nil || wt != c.want {
			t.Errorf("worktreePath(%s %s) = %q（err=%v），应为 %q", c.ws.Layout, c.ws.Path, wt, err, c.want)
		}
	}
	for _, bad := range []store.Workspace{
		{Name: "demo", Path: "/home/u/workspace"}, // dir 布局的行不能是 host 形状
		{Name: "demo", Path: "/home/u/workspaces/demo", Layout: store.WorkspaceLayoutHost},
		{Name: "demo", Path: "/workspace", Layout: store.WorkspaceLayoutHost},
		{Name: "demo", Path: "/home/u/./workspace", Layout: store.WorkspaceLayoutHost},
		{Name: "demo", Path: "/home/u/../workspace", Layout: store.WorkspaceLayoutHost},
		{Name: "demo", Path: "/home/u/work space", Layout: store.WorkspaceLayoutHost},
	} {
		if _, err := worktreePath(bad, 1); err == nil {
			t.Errorf("%s 路径 %q 应被拒绝", bad.Layout, bad.Path)
		}
	}
}

// gitHost 是一台跑本机 sh 的假工作节点与只装了 Git 脚本所需部件的内核。
type gitHost struct {
	t      *testing.T
	home   string
	origin string
	env    []string
	st     *store.Store
	k      *Kernel
	hostID int64
}

func newGitHost(t *testing.T) *gitHost {
	t.Helper()
	for _, bin := range []string{"/bin/sh", "git", "base64"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("本机没有 %s", bin)
		}
	}
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	for _, d := range []string{home, filepath.Join(dir, "data")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	g := &gitHost{t: t, home: home, origin: filepath.Join(dir, "origin.git"),
		env: []string{"HOME=" + home, "PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "LANG=C.UTF-8"}}
	fake := agenthosttest.New(t, agenthosttest.Options{Password: testPassword, Username: "dev",
		CommandStderr: func(command, stdin string) (string, string, int, bool) {
			if command != "/bin/sh -s" {
				return "", "", 0, false
			}
			cmd := exec.Command("/bin/sh", "-s")
			cmd.Env, cmd.Dir = g.env, home
			cmd.Stdin = strings.NewReader(stdin)
			var out, errOut strings.Builder
			cmd.Stdout, cmd.Stderr = &out, &errOut
			err := cmd.Run()
			var ee *exec.ExitError
			switch {
			case errors.As(err, &ee):
				return out.String(), errOut.String(), ee.ExitCode(), true
			case err != nil:
				return "", err.Error(), 127, true
			}
			return out.String(), errOut.String(), 0, true
		},
	})
	st, err := store.Open(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	hosts := agenthost.New(agenthost.Options{Store: st, Dial: fake.Dial})
	ctx := context.Background()
	if _, err := hosts.GenerateCertificate(ctx); err != nil {
		t.Fatal(err)
	}
	addr, port := fake.Addr()
	host, err := hosts.Enroll(ctx, agenthost.EnrollRequest{Name: "node", Kind: store.AgentHostKindWorker, Address: addr, Port: port, Username: "dev", Password: testPassword})
	if err != nil {
		t.Fatalf("enroll: %v", err)
	}
	g.st, g.hostID = st, host.ID
	g.k = New(Options{Store: st, Hosts: hosts})
	t.Cleanup(g.k.Shutdown)
	return g
}

func (g *gitHost) git(dir string, args ...string) string {
	g.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = dir, g.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		g.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// clone 把远端（没有就建一个带一次提交的）克隆到 wsDir。
func (g *gitHost) clone(wsDir string) {
	g.t.Helper()
	if _, err := os.Stat(g.origin); err != nil {
		g.git(g.home, "init", "--quiet", "--bare", "-b", "main", g.origin)
		seed := filepath.Join(g.t.TempDir(), "seed")
		g.git(g.home, "clone", "--quiet", g.origin, seed)
		if err := os.WriteFile(filepath.Join(seed, "a.txt"), []byte("a\n"), 0o644); err != nil {
			g.t.Fatal(err)
		}
		g.git(seed, "add", "-A")
		g.git(seed, "-c", "user.name=seed", "-c", "user.email=seed@x", "commit", "--quiet", "-m", "seed")
		g.git(seed, "push", "--quiet", "origin", "HEAD:refs/heads/main")
	}
	if err := os.MkdirAll(filepath.Dir(wsDir), 0o755); err != nil {
		g.t.Fatal(err)
	}
	g.git(g.home, "clone", "--quiet", g.origin, wsDir)
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func TestWorktreeLifecycleByLayout(t *testing.T) {
	for _, c := range []struct {
		name   string
		layout string
		rel    string // 工作空间根（相对家目录）
		wtRoot string // worktree 上级（相对家目录）
	}{
		{"host", store.WorkspaceLayoutHost, "workspace", ".llmgate/worktrees"},
		{"dir", store.WorkspaceLayoutDir, "workspaces/demo", "workspaces/.llmgate/demo"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newGitHost(t)
			ctx := context.Background()
			wsDir := filepath.Join(g.home, c.rel)
			g.clone(wsDir)
			ws, err := g.st.CreateWorkspace(ctx, store.NewWorkspace{Kind: store.WorkspaceKindProject, HostID: g.hostID, Name: "demo", Path: wsDir,
				RepoURL: "https://git.example/demo.git", Branch: "main", Layout: c.layout})
			if err != nil {
				t.Fatal(err)
			}
			if ws.Layout != c.layout {
				t.Fatalf("布局 = %q", ws.Layout)
			}
			root := filepath.Join(g.home, c.wtRoot)
			var tasks []store.DevTask
			for seq := int64(1); seq <= 2; seq++ {
				wt, err := worktreePath(*ws, seq)
				if err != nil || wt != filepath.Join(root, "t"+strconv.FormatInt(seq, 10)) {
					t.Fatalf("worktreePath = %q（err=%v）", wt, err)
				}
				task := store.DevTask{Seq: seq, Worktree: wt, Branch: branchName(seq, "work"), BaseBranch: "main"}
				su, err := g.k.setupWorktree(ctx, *ws, &task)
				if err != nil {
					t.Fatalf("setupWorktree: %v", err)
				}
				if su.base != "main" || su.reused || !exists(filepath.Join(wt, "a.txt")) {
					t.Fatalf("setup = %+v，worktree 在 = %v", su, exists(filepath.Join(wt, "a.txt")))
				}
				tasks = append(tasks, task)
			}
			if branches := g.git(wsDir, "branch", "--list", "llmgate/*"); !strings.Contains(branches, "llmgate/t1-work") || !strings.Contains(branches, "llmgate/t2-work") {
				t.Fatalf("任务分支 = %q", branches)
			}
			// 单个收尾：worktree 与分支都删。
			if err := g.k.removeWorktree(ctx, *ws, &tasks[0]); err != nil {
				t.Fatal(err)
			}
			if exists(tasks[0].Worktree) || strings.Contains(g.git(wsDir, "branch", "--list", "llmgate/*"), "llmgate/t1-work") {
				t.Fatal("t1 的 worktree 或分支没收掉")
			}
			// 删空间：剩下的 worktree、分支与整个上级目录都收掉，工作空间目录不动。
			if err := g.k.removeAllWorktrees(ctx, *ws, tasks); err != nil {
				t.Fatal(err)
			}
			if exists(root) || g.git(wsDir, "branch", "--list", "llmgate/*") != "" || strings.Count(g.git(wsDir, "worktree", "list", "--porcelain"), "worktree ") != 1 {
				t.Fatalf("删空间后 worktree 上级在 = %v，分支 = %q", exists(root), g.git(wsDir, "branch", "--list", "llmgate/*"))
			}
			if !exists(filepath.Join(wsDir, "a.txt")) {
				t.Fatal("工作空间目录不该被动")
			}
		})
	}
}

// deploy_key / token 形态的凭据在仓库配置里：内核不注入一次性凭证；host 形态照旧注入关联的那把。
func TestCredentialByGitAuth(t *testing.T) {
	g := newGitHost(t)
	ctx := context.Background()
	cred, err := g.st.CreateCredential(ctx, store.NewCredential{Kind: store.CredentialKindGit, Host: "github.com", Username: "octocat", Secret: "ghp_TESTTOKEN"})
	if err != nil {
		t.Fatal(err)
	}
	for auth, want := range map[string]bool{"": true, store.GitAuthHost: true, store.GitAuthDeployKey: false, store.GitAuthToken: false} {
		got, err := g.k.credential(ctx, store.Workspace{CredentialID: cred.ID, GitAuth: auth, Layout: store.WorkspaceLayoutHost})
		if err != nil || (got != nil) != want {
			t.Fatalf("git_auth=%q：凭证 = %v（err=%v），应注入 = %v", auth, got, err, want)
		}
	}
}
