package store

// 0069（工作空间独占主机）验收：存量库升级后的 CHECK 与新列、中转主机的表达式唯一索引、新布局的一对一、VM 行的
// 生命周期与「节点上还有 VM 不能删」。

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestMigration0069WorkspaceHost(t *testing.T) {
	dir := t.TempDir()
	db := openLegacyDB(t, dir, 68)
	const ts = "'2026-09-01T00:00:00.000Z'"
	for _, row := range []string{
		`INSERT INTO agent_hosts (id, kind, name, address, port, username, host_key, sudo_nopasswd, status, created_at, updated_at, devd_status, devd_version)
		   VALUES (7, 'worker', 'pi', '10.0.0.7', 22, 'pi', 'ssh-ed25519 AAAA', 1, 'ready', ` + ts + `, ` + ts + `, 'ready', 'v1')`,
		`INSERT INTO agent_hosts (id, kind, name, address, port, username, status, created_at, updated_at) VALUES (8, 'model_service', 'gpu', '10.0.0.8', 22, 'root', 'ready', ` + ts + `, ` + ts + `)`,
		`INSERT INTO workspaces (id, kind, host_id, name, path, repo_url, branch, created_at, updated_at) VALUES ('code', 'dev', 7, 'code', '/home/pi/workspaces/code', 'https://github.com/x/y.git', 'main', ` + ts + `, ` + ts + `)`,
		`INSERT INTO workspaces (id, kind, host_id, name, path, created_at, updated_at) VALUES ('more', 'project', 7, 'more', '/home/pi/workspaces/more', ` + ts + `, ` + ts + `)`,
		`INSERT INTO agent_host_chats (id, host_id, title, key_id, model, effort, instructions, created_at, updated_at) VALUES ('hc', 7, '', 1, 'm', '', '', ` + ts + `, ` + ts + `)`,
	} {
		if _, err := db.Exec(row); err != nil {
			t.Fatalf("插入存量行: %v\n%s", err, row)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("升级 Open: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	pi, err := s.GetAgentHost(ctx, 7)
	if err != nil || pi.Kind != AgentHostKindWorker || pi.ViaHostID != 0 || pi.HostKey != "ssh-ed25519 AAAA" || !pi.SudoNoPasswd || pi.Devd.Version != "v1" {
		t.Fatalf("存量主机应原样：%+v（err=%v）", pi, err)
	}
	if !pi.AllowsWorkspaces() || pi.IsVM() {
		t.Fatalf("存量工作节点判据：%+v", pi)
	}
	if gpu, _ := s.GetAgentHost(ctx, 8); gpu.AllowsWorkspaces() || !gpu.AllowsTools() {
		t.Fatalf("模型服务节点不开工作空间、有工具配置：%+v", gpu)
	}
	for _, id := range []string{"code", "more"} {
		ws, err := s.GetWorkspace(ctx, id)
		if err != nil || ws.Layout != WorkspaceLayoutDir || ws.GitAuth != GitAuthHost || ws.KeyID != 0 || ws.GitDeployPub != "" || ws.HostLayout() {
			t.Fatalf("存量工作空间 %s 应取缺省值：%+v（err=%v）", id, ws, err)
		}
	}
	// 同主机上的多个存量工作空间保留，但主机上已有工作空间就不能再建新布局的。
	if _, err := s.CreateWorkspace(ctx, NewWorkspace{Kind: WorkspaceKindDev, HostID: 7, Name: "new", Path: "/home/pi/workspace", Layout: WorkspaceLayoutHost}); !errors.Is(err, ErrHostHasWorkspace) {
		t.Fatalf("有存量工作空间的主机上建新布局应 ErrHostHasWorkspace，得到 %v", err)
	}
	if n, err := s.CountHostWorkspaces(ctx, 7); err != nil || n != 2 {
		t.Fatalf("CountHostWorkspaces = %d（err=%v）", n, err)
	}

	// Firecracker 节点：新类型入得了库，判据齐。
	node, err := s.CreateAgentHost(ctx, NewAgentHost{Name: "fc", Kind: AgentHostKindVMNode, Address: "10.0.0.9", Port: 22, Username: "root"})
	if err != nil {
		t.Fatalf("建 Firecracker 节点: %v", err)
	}
	if !node.IsVMNode() || !node.AllowsDaemon() || node.AllowsTools() || node.AllowsWorkspaces() || node.AllowsDevd() || node.DaemonName() != "vmd" {
		t.Fatalf("Firecracker 节点判据：%+v", node)
	}
	// 经节点中转的 VM 行：同一私网地址在两个节点下各一行；同一节点下重复即冲突。
	vm1, err := s.CreateAgentHost(ctx, NewAgentHost{Name: "vm1", Kind: AgentHostKindWorker, ViaHostID: node.ID, Address: "172.30.0.2", Port: 22, Username: "dev"})
	if err != nil || vm1.ViaHostID != node.ID || !vm1.IsVM() {
		t.Fatalf("建 VM 主机行 = %+v（err=%v）", vm1, err)
	}
	if _, err := s.CreateAgentHost(ctx, NewAgentHost{Kind: AgentHostKindWorker, ViaHostID: node.ID, Address: "172.30.0.2", Port: 22, Username: "dev"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("同节点同地址应冲突，得到 %v", err)
	}
	node2, err := s.CreateAgentHost(ctx, NewAgentHost{Name: "fc2", Kind: AgentHostKindVMNode, Address: "10.0.0.10", Port: 22, Username: "root"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateAgentHost(ctx, NewAgentHost{Kind: AgentHostKindWorker, ViaHostID: node2.ID, Address: "172.30.0.2", Port: 22, Username: "dev"}); err != nil {
		t.Fatalf("另一个节点下的同一私网地址应可建: %v", err)
	}
	// 直连主机与中转主机同地址互不冲突；直连之间仍冲突。
	if _, err := s.CreateAgentHost(ctx, NewAgentHost{Kind: AgentHostKindWorker, Address: "172.30.0.2", Port: 22, Username: "dev"}); err != nil {
		t.Fatalf("直连同地址应可建: %v", err)
	}
	if _, err := s.CreateAgentHost(ctx, NewAgentHost{Kind: AgentHostKindWorker, Address: "172.30.0.2", Port: 22, Username: "dev"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("直连重复应冲突，得到 %v", err)
	}
	// 中转只能挂在 Firecracker 节点下、只能是工作节点。
	if _, err := s.CreateAgentHost(ctx, NewAgentHost{Kind: AgentHostKindWorker, ViaHostID: 7, Address: "172.30.0.3", Port: 22, Username: "dev"}); err == nil {
		t.Fatal("挂在工作节点下应被拒")
	}
	if _, err := s.CreateAgentHost(ctx, NewAgentHost{Kind: AgentHostKindManaged, ViaHostID: node.ID, Address: "172.30.0.3", Port: 22, Username: "dev"}); err == nil {
		t.Fatal("中转的受控纳管应被拒")
	}

	// VM 行的生命周期。
	vm, err := s.CreateVMInstance(ctx, NewVMInstance{ID: "ab12cd34", NodeID: node.ID, WorkspaceID: "01WS", Name: "demo", VCPUs: 4, MemoryMiB: 8192, DiskGiB: 64, Autostart: true})
	if err != nil || vm.State != VMStateCreating || vm.HostID != 0 || !vm.Autostart {
		t.Fatalf("登记 VM = %+v（err=%v）", vm, err)
	}
	if _, err := s.CreateVMInstance(ctx, NewVMInstance{ID: "BAD", NodeID: node.ID, VCPUs: 1, MemoryMiB: 1, DiskGiB: 1}); err == nil {
		t.Fatal("非法 id 应被拒")
	}
	if _, err := s.CreateVMInstance(ctx, NewVMInstance{ID: "zz12cd34", NodeID: 7, VCPUs: 1, MemoryMiB: 1, DiskGiB: 1}); err == nil {
		t.Fatal("挂在非 Firecracker 节点下应被拒")
	}
	if err := s.SetVMInstanceHost(ctx, vm.ID, vm1.ID); err != nil {
		t.Fatal(err)
	}
	got, err := s.ObserveVMInstance(ctx, VMObservation{ID: vm.ID, IP: "172.30.0.2", MAC: "06:00:ac:1e:00:02", ImageVersion: "2609011200-abcd", FirecrackerVersion: "1.17.0", State: VMStateRunning})
	if err != nil || got.HostID != vm1.ID || got.IP != "172.30.0.2" || got.State != VMStateRunning || got.VCPUs != 4 {
		t.Fatalf("写回读数 = %+v（err=%v）", got, err)
	}
	// 空字段保持原值、规格可改。
	got, err = s.ObserveVMInstance(ctx, VMObservation{ID: vm.ID, State: VMStateStopped, LastError: "x", MemoryMiB: 4096})
	if err != nil || got.IP != "172.30.0.2" || got.State != VMStateStopped || got.LastError != "x" || got.MemoryMiB != 4096 || got.VCPUs != 4 {
		t.Fatalf("部分写回 = %+v（err=%v）", got, err)
	}
	if _, err := s.ObserveVMInstance(ctx, VMObservation{ID: vm.ID, State: "exploded"}); err == nil {
		t.Fatal("非法状态应被拒")
	}
	if byHost, err := s.GetVMInstanceByHost(ctx, vm1.ID); err != nil || byHost.ID != vm.ID {
		t.Fatalf("按主机点查 = %+v（err=%v）", byHost, err)
	}
	if byWS, err := s.GetVMInstanceByWorkspace(ctx, "01WS"); err != nil || byWS.ID != vm.ID {
		t.Fatalf("按工作空间点查 = %+v（err=%v）", byWS, err)
	}
	if list, err := s.ListVMInstances(ctx, node.ID); err != nil || len(list) != 1 {
		t.Fatalf("按节点列 = %+v（err=%v）", list, err)
	}
	if list, err := s.ListVMInstances(ctx, node2.ID); err != nil || len(list) != 0 {
		t.Fatalf("另一节点 = %+v（err=%v）", list, err)
	}

	// 新布局一对一：VM 主机上建一个，再建即 ErrHostHasWorkspace；存量布局照旧可以同主机多个。
	ws, err := s.CreateWorkspace(ctx, NewWorkspace{Kind: WorkspaceKindProject, HostID: vm1.ID, Name: "demo", Path: "/home/dev/workspace",
		RepoURL: "git@github.com:x/y.git", Layout: WorkspaceLayoutHost, GitAuth: GitAuthDeployKey, KeyID: 42})
	if err != nil || !ws.HostLayout() || ws.GitAuth != GitAuthDeployKey || ws.KeyID != 42 {
		t.Fatalf("新布局工作空间 = %+v（err=%v）", ws, err)
	}
	if err := s.SetWorkspaceGitDeployPub(ctx, ws.ID, "ssh-ed25519 AAAAdeploy llmgate-deploy"); err != nil {
		t.Fatal(err)
	}
	if again, _ := s.GetWorkspace(ctx, ws.ID); again.GitDeployPub != "ssh-ed25519 AAAAdeploy llmgate-deploy" {
		t.Fatalf("deploy key 公钥 = %q", again.GitDeployPub)
	}
	// 0071 / 0072：启动方式缺省是空表，整份替换，行不存在 ErrNotFound。
	if len(ws.LaunchModes) != 0 {
		t.Fatalf("新建的启动方式 = %v", ws.LaunchModes)
	}
	if err := s.SetWorkspaceLaunchModes(ctx, ws.ID, map[string][]string{"claude": {LaunchModeDirect}, "codex": {LaunchModeGate, LaunchModeDirect}}); err != nil {
		t.Fatal(err)
	}
	if again, _ := s.GetWorkspace(ctx, ws.ID); len(again.LaunchModes) != 2 || !slices.Equal(again.LaunchModes["claude"], []string{LaunchModeDirect}) ||
		!slices.Equal(again.LaunchModes["codex"], []string{LaunchModeGate, LaunchModeDirect}) {
		t.Fatalf("启动方式 = %v", again.LaunchModes)
	}
	if err := s.SetWorkspaceLaunchModes(ctx, ws.ID, nil); err != nil {
		t.Fatal(err)
	}
	if again, _ := s.GetWorkspace(ctx, ws.ID); again.LaunchModes == nil || len(again.LaunchModes) != 0 {
		t.Fatalf("清空后的启动方式 = %v", again.LaunchModes)
	}
	if err := s.SetWorkspaceLaunchModes(ctx, "01MISSING", map[string][]string{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的工作空间应 ErrNotFound，得到 %v", err)
	}
	if _, err := s.CreateWorkspace(ctx, NewWorkspace{HostID: vm1.ID, Name: "other", Path: "/home/dev/workspace", Layout: WorkspaceLayoutHost}); !errors.Is(err, ErrHostHasWorkspace) {
		t.Fatalf("同主机第二个新布局应 ErrHostHasWorkspace，得到 %v", err)
	}
	for _, bad := range []NewWorkspace{
		{HostID: vm1.ID, Name: "a", Path: "/p", Layout: "flat"},
		{HostID: vm1.ID, Name: "a", Path: "/p", GitAuth: "ssh"},
		// deploy key / 令牌只用于带仓库、独占主机的工作空间。
		{HostID: 7, Name: "a", Path: "/p", RepoURL: "git@github.com:x/y.git", GitAuth: GitAuthDeployKey},
		{HostID: node2.ID, Name: "a", Path: "/p", Layout: WorkspaceLayoutHost, GitAuth: GitAuthToken},
		{HostID: vm1.ID, Name: "a", Path: "/p", Layout: WorkspaceLayoutHost, RepoURL: "https://github.com/x/y.git", GitDeployPub: "ssh-ed25519 A"},
		{Kind: WorkspaceKindStudio, Name: "a", Path: "/p", Template: "general", Layout: WorkspaceLayoutHost},
	} {
		if _, err := s.CreateWorkspace(ctx, bad); !errors.Is(err, ErrInvalidWorkspace) {
			t.Fatalf("%+v 应 ErrInvalidWorkspace，得到 %v", bad, err)
		}
	}

	// 节点上还有 VM 就不能删；VM 行与主机行都收掉以后才行。
	if err := s.DeleteAgentHost(ctx, node.ID); !errors.Is(err, ErrNodeHasVMs) {
		t.Fatalf("有 VM 的节点删除应 ErrNodeHasVMs，得到 %v", err)
	}
	if err := s.DeleteVMInstance(ctx, vm.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteAgentHost(ctx, node.ID); !errors.Is(err, ErrNodeHasVMs) {
		t.Fatalf("还有中转主机行时删除应 ErrNodeHasVMs，得到 %v", err)
	}
	if n, _ := s.CountNodeVMs(ctx, node.ID); n != 1 {
		t.Fatalf("CountNodeVMs = %d", n)
	}
	if err := s.DeleteAgentHost(ctx, vm1.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetWorkspace(ctx, ws.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("VM 主机行删除后工作空间应级联删除，得到 %v", err)
	}
	if err := s.DeleteAgentHost(ctx, node.ID); err != nil {
		t.Fatalf("空节点应可删: %v", err)
	}
	// 子表引用仍指向重建后的表：删主机级联删掉它的对话。
	if err := s.DeleteAgentHost(ctx, 7); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, s.db, "agent_host_chats"); n != 0 {
		t.Fatalf("删主机后 agent_host_chats 行数 = %d", n)
	}
	var fk int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_foreign_key_check`).Scan(&fk); err != nil || fk != 0 {
		t.Fatalf("外键检查 = %d（err=%v）", fk, err)
	}
}

func TestVMInstanceHostSetNull(t *testing.T) {
	s, _ := mustOpen(t)
	ctx := context.Background()
	node, err := s.CreateAgentHost(ctx, NewAgentHost{Kind: AgentHostKindVMNode, Address: "10.0.0.9", Port: 22, Username: "root"})
	if err != nil {
		t.Fatal(err)
	}
	host, err := s.CreateAgentHost(ctx, NewAgentHost{Kind: AgentHostKindWorker, ViaHostID: node.ID, Address: "172.30.0.5", Port: 22, Username: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	vm, err := s.CreateVMInstance(ctx, NewVMInstance{ID: "0000abcd", NodeID: node.ID, VCPUs: 1, MemoryMiB: 2048, DiskGiB: 16})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetVMInstanceHost(ctx, vm.ID, host.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateVMInstance(ctx, NewVMInstance{ID: "0000abcd", NodeID: node.ID, VCPUs: 1, MemoryMiB: 2048, DiskGiB: 16}); !errors.Is(err, ErrConflict) {
		t.Fatalf("重复 id 应冲突，得到 %v", err)
	}
	if err := s.DeleteAgentHost(ctx, host.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetVMInstance(ctx, vm.ID); err != nil || got.HostID != 0 {
		t.Fatalf("主机行删除后 host_id 应置空：%+v（err=%v）", got, err)
	}
	if err := s.SetVMInstanceAutostart(ctx, vm.ID, false); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetVMInstance(ctx, vm.ID); got.Autostart {
		t.Fatal("autostart 应关")
	}
	if err := s.SetVMInstanceKey(ctx, vm.ID, 42); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetVMInstance(ctx, vm.ID); got.KeyID != 42 {
		t.Fatalf("key_id = %d", got.KeyID)
	}
}

// 0072：0071 存的单个启动方式折成只含它的数组，空表与已是数组的不动。
func TestMigration0072LaunchModeSets(t *testing.T) {
	dir := t.TempDir()
	db := openLegacyDB(t, dir, 71)
	const ts = "'2026-09-01T00:00:00.000Z'"
	for _, row := range []string{
		`INSERT INTO agent_hosts (id, kind, name, address, port, username, status, created_at, updated_at) VALUES (7, 'worker', 'pi', '10.0.0.7', 22, 'pi', 'ready', ` + ts + `, ` + ts + `)`,
		`INSERT INTO workspaces (id, kind, host_id, name, path, launch_modes, created_at, updated_at) VALUES ('a', 'dev', 7, 'a', '/home/pi/workspaces/a', '{"claude":"direct","codex":"gate"}', ` + ts + `, ` + ts + `)`,
		`INSERT INTO workspaces (id, kind, host_id, name, path, created_at, updated_at) VALUES ('b', 'dev', 7, 'b', '/home/pi/workspaces/b', ` + ts + `, ` + ts + `)`,
	} {
		if _, err := db.Exec(row); err != nil {
			t.Fatalf("插入存量行: %v\n%s", err, row)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("升级 Open: %v", err)
	}
	defer s.Close()
	ctx := context.Background()
	a, err := s.GetWorkspace(ctx, "a")
	if err != nil || len(a.LaunchModes) != 2 || !slices.Equal(a.LaunchModes["claude"], []string{LaunchModeDirect}) || !slices.Equal(a.LaunchModes["codex"], []string{LaunchModeGate}) {
		t.Fatalf("折成数组 = %v（err=%v）", a, err)
	}
	if b, err := s.GetWorkspace(ctx, "b"); err != nil || len(b.LaunchModes) != 0 {
		t.Fatalf("空表 = %v（err=%v）", b, err)
	}
}
