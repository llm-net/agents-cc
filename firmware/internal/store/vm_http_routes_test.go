package store

// 0070（VM 的 HTTP 路由）验收：整份替换、保留没变的行的创建时刻、域名在整台设备内唯一（撞了什么都不改）、
// VM 行删掉即级联删除。

import (
	"context"
	"errors"
	"testing"
)

func TestVMHTTPRoutes(t *testing.T) {
	s, _ := mustOpen(t)
	ctx := context.Background()
	var vms []string
	for i, addr := range []string{"10.0.0.9", "10.0.0.10"} {
		node, err := s.CreateAgentHost(ctx, NewAgentHost{Name: "fc" + addr, Kind: AgentHostKindVMNode, Address: addr, Port: 22, Username: "root"})
		if err != nil {
			t.Fatal(err)
		}
		id := []string{"route001", "route002"}[i]
		if _, err := s.CreateVMInstance(ctx, NewVMInstance{ID: id, NodeID: node.ID, WorkspaceID: "WS" + id, Name: id, VCPUs: 2, MemoryMiB: 2048, DiskGiB: 16}); err != nil {
			t.Fatal(err)
		}
		vms = append(vms, id)
	}
	a, b := vms[0], vms[1]

	if err := s.ReplaceVMHTTPRoutes(ctx, a, []VMHTTPRoute{{Host: "app.example.com", Port: 3000}, {Host: "api.example.com", Port: 8080}}); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListVMHTTPRoutes(ctx, a)
	if err != nil || len(got) != 2 || got[0].Host != "api.example.com" || got[0].Port != 8080 || got[0].VMID != a || got[0].CreatedAt.IsZero() {
		t.Fatalf("a 的路由 = %+v（err=%v）", got, err)
	}
	firstAt := got[1].CreatedAt
	if owner, err := s.HTTPRouteOwner(ctx, "app.example.com"); err != nil || owner != a {
		t.Fatalf("app.example.com 的归属 = %q %v", owner, err)
	}
	if owner, err := s.HTTPRouteOwner(ctx, "none.example.com"); err != nil || owner != "" {
		t.Fatalf("没发布的域名 = %q %v", owner, err)
	}

	// 另一个节点上的 VM 也不能用同一个域名：什么都不改。
	err = s.ReplaceVMHTTPRoutes(ctx, b, []VMHTTPRoute{{Host: "docs.example.com", Port: 4000}, {Host: "app.example.com", Port: 80}})
	var taken *ErrHTTPRouteTaken
	if !errors.As(err, &taken) || taken.Host != "app.example.com" || taken.Owner != a {
		t.Fatalf("撞名 = %v", err)
	}
	if got, _ := s.ListVMHTTPRoutes(ctx, b); len(got) != 0 {
		t.Fatalf("撞名之后 b 的路由 = %+v", got)
	}

	// 整份替换：去掉一条、改一条的端口；没变的域名保留创建时刻。
	if err := s.ReplaceVMHTTPRoutes(ctx, a, []VMHTTPRoute{{Host: "app.example.com", Port: 3001}}); err != nil {
		t.Fatal(err)
	}
	got, _ = s.ListVMHTTPRoutes(ctx, a)
	if len(got) != 1 || got[0].Port != 3001 || !got[0].CreatedAt.Equal(firstAt) {
		t.Fatalf("替换之后 a 的路由 = %+v（原创建时刻 %v）", got, firstAt)
	}
	// 腾出来的域名别的 VM 可以用了。
	if err := s.ReplaceVMHTTPRoutes(ctx, b, []VMHTTPRoute{{Host: "api.example.com", Port: 9000}}); err != nil {
		t.Fatal(err)
	}
	if all, _ := s.ListVMHTTPRoutes(ctx, ""); len(all) != 2 {
		t.Fatalf("全部路由 = %+v", all)
	}
	if err := s.ReplaceVMHTTPRoutes(ctx, "nosuchvm", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的 VM = %v", err)
	}

	// 删 VM 行：路由级联删除；清空用 nil。
	if err := s.DeleteVMInstance(ctx, a); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ListVMHTTPRoutes(ctx, a); len(got) != 0 {
		t.Fatalf("删 VM 之后的路由 = %+v", got)
	}
	if err := s.ReplaceVMHTTPRoutes(ctx, b, nil); err != nil {
		t.Fatal(err)
	}
	if all, _ := s.ListVMHTTPRoutes(ctx, ""); len(all) != 0 {
		t.Fatalf("清空之后 = %+v", all)
	}
}
