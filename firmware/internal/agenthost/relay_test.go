package agenthost_test

// 经 Firecracker 节点中转的离线验收：两台 agenthosttest 假主机，节点的 Forward 把 direct-tcpip
// 接到 VM 假主机（VM 的私网地址在设备的拨号表里查不到，绕过节点就连不上）。覆盖两跳的 Open / Run /
// Dial / Listen、Check、Push、证书轮换、握手看门狗、Close 连带父连接、两层保活，以及预置纳管的
// 主机公钥钉死与幂等。

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/llm-net/llm-gate/firmware/internal/agenthost"
	"github.com/llm-net/llm-gate/firmware/internal/agenthost/agenthosttest"
	"github.com/llm-net/llm-gate/firmware/internal/logging"
	"github.com/llm-net/llm-gate/firmware/internal/store"
)

// privnet 是节点私网：节点假主机的 Forward 按「VM 私网 IP:端口」查路由表，接到 VM 假主机的真实监听地址。
type privnet struct {
	mu     sync.Mutex
	routes map[string]func() (net.Conn, error)
	// conns 是经节点转发出去的每一条连接（节点 → VM 那一段），freeze / 关闭它们模拟 VM 那层出事。
	conns []*frozenConn
}

func (p *privnet) route(addr string, dial func() (net.Conn, error)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.routes[addr] = dial
}

func (p *privnet) forward(network, address string) (net.Conn, error) {
	if network != "tcp" {
		return nil, errors.New("only tcp is routed on the node")
	}
	p.mu.Lock()
	dial := p.routes[address]
	p.mu.Unlock()
	if dial == nil {
		return nil, errors.New("no route to host")
	}
	c, err := dial()
	if err != nil {
		return nil, err
	}
	fc := &frozenConn{Conn: c, gate: make(chan struct{})}
	p.mu.Lock()
	p.conns = append(p.conns, fc)
	p.mu.Unlock()
	return fc, nil
}

func (p *privnet) lastConn() *frozenConn {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.conns[len(p.conns)-1]
}

// trackedConn 记设备 → 节点的 TCP 连接还开着几条（节点那条父连接关没关，从设备这一侧看）。
type trackedConn struct {
	*frozenConn
	once    sync.Once
	onClose func()
}

func (c *trackedConn) Close() error {
	c.once.Do(c.onClose)
	return c.frozenConn.Close()
}

type relayEnv struct {
	*env
	net      *privnet
	node     *agenthosttest.Server
	nodeRow  *store.AgentHost
	cert     *agenthost.Certificate
	nodeOpen atomic.Int32

	mu       sync.Mutex
	nodeConn *trackedConn
	// failNodeInstall 让节点上的装公钥脚本失败（证书轮换时节点这一行掉队）。
	failNodeInstall atomic.Bool
}

// newRelayEnv 起一台 Firecracker 节点假主机并按 vm_node 纳管（口令一次、装证书、配免密 sudo）。
func newRelayEnv(t *testing.T, keepAlive time.Duration) *relayEnv {
	t.Helper()
	re := &relayEnv{env: newEnv(t), net: &privnet{routes: map[string]func() (net.Conn, error){}}}
	re.mgr = agenthost.New(agenthost.Options{
		Store: re.st, Logger: logging.New(re.buf, slog.LevelDebug), KeepAlive: keepAlive, Dial: re.dial,
	})
	re.node = re.host("fc1", agenthosttest.Options{Username: "admin", Forward: re.net.forward,
		Command: func(command, _ string) (string, int, bool) {
			if re.failNodeInstall.Load() && strings.Contains(command, "newkey") {
				return "", 1, true
			}
			return "", 0, false
		}})
	re.cert = re.env.cert()
	node, err := re.mgr.Enroll(context.Background(), agenthost.EnrollRequest{
		Name: "fc1", Kind: store.AgentHostKindVMNode, Address: "fc1", Port: 22, Username: "admin",
		Password: testPassword, ConfigureSudo: true,
	})
	if err != nil {
		t.Fatalf("纳管 Firecracker 节点: %v", err)
	}
	if node.Kind != store.AgentHostKindVMNode || node.Status != store.AgentHostStatusReady || !node.SudoNoPasswd {
		t.Fatalf("节点行 = %+v", node)
	}
	re.nodeRow = node
	return re
}

// dial 是设备的拨号器：经 fleet 路由，只有节点（与其他直连主机）连得上；包一层好观察连接何时被关。
func (re *relayEnv) dial(ctx context.Context, network, address string) (net.Conn, error) {
	c, err := re.fleet.dial(ctx, network, address)
	if err != nil {
		return nil, err
	}
	tc := &trackedConn{frozenConn: &frozenConn{Conn: c, gate: make(chan struct{})}}
	if host, _, _ := net.SplitHostPort(address); host == "fc1" {
		re.nodeOpen.Add(1)
		tc.onClose = func() { re.nodeOpen.Add(-1) }
		re.mu.Lock()
		re.nodeConn = tc
		re.mu.Unlock()
	} else {
		tc.onClose = func() {}
	}
	return tc, nil
}

func (re *relayEnv) lastNodeConn() *trackedConn {
	re.mu.Lock()
	defer re.mu.Unlock()
	return re.nodeConn
}

// vm 在节点私网 addr 上起一台 VM 假主机：主机密钥由设备生成（NewHostKey），dev 的 authorized_keys 预置
// 当前证书公钥那一行、免密 sudo——与 vmd 写的数据盘种子同形。返回假主机与要钉死的主机公钥行。
func (re *relayEnv) vm(addr string, opt agenthosttest.Options) (*agenthosttest.Server, string) {
	re.t.Helper()
	privatePEM, line, err := agenthost.NewHostKey()
	if err != nil {
		re.t.Fatalf("生成 VM 主机密钥: %v", err)
	}
	signer, err := ssh.ParsePrivateKey([]byte(privatePEM))
	if err != nil {
		re.t.Fatalf("解析 VM 主机密钥: %v", err)
	}
	opt.HostKey = signer
	opt.Username = "dev"
	opt.SudoNoPasswd = true
	if opt.AuthorizedKeys == nil {
		opt.AuthorizedKeys = []string{re.cert.PublicKey}
	}
	srv := agenthosttest.New(re.t, opt)
	re.net.route(net.JoinHostPort(addr, "22"), func() (net.Conn, error) {
		return srv.Dial(context.Background(), "tcp", "")
	})
	return srv, line
}

func (re *relayEnv) provision(addr, hostKey string) (*store.AgentHost, error) {
	return re.mgr.Provision(context.Background(), agenthost.ProvisionRequest{
		NodeID: re.nodeRow.ID, Name: "vm-" + addr, Address: addr, Username: "dev", HostKey: hostKey,
	})
}

// waitFor 轮询 cond 直到为真或超时。
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等不到：%s", what)
}

func TestRelayProvisionOpenRunDialListen(t *testing.T) {
	re := newRelayEnv(t, 0)
	vm, line := re.vm("172.30.0.2", agenthosttest.Options{
		Command: func(command, _ string) (string, int, bool) {
			if command == "hostname" {
				return "vm-1\n", 0, true
			}
			return "", 0, false
		},
		Forward: func(network, address string) (net.Conn, error) {
			if network != "unix" || address != "/run/llmgate-devd/devd.sock" {
				return nil, errors.New("no such socket")
			}
			a, b := net.Pipe()
			go func() { io.Copy(b, b); b.Close() }()
			return a, nil
		},
	})
	host, err := re.provision("172.30.0.2", line)
	if err != nil {
		t.Fatalf("预置纳管: %v", err)
	}
	if host.Status != store.AgentHostStatusReady || host.LastError != "" {
		t.Fatalf("状态 = %q，错误 = %q", host.Status, host.LastError)
	}
	if host.Kind != store.AgentHostKindWorker || host.ViaHostID != re.nodeRow.ID || host.Address != "172.30.0.2" ||
		host.Port != 22 || host.Username != "dev" {
		t.Fatalf("VM 行 = %+v", host)
	}
	if host.HostKey != line || host.HostKey != vm.HostKeyLine() {
		t.Fatalf("钉死的主机公钥 = %q，期望 %q", host.HostKey, line)
	}
	if host.KeyFingerprint != re.cert.Fingerprint || !host.SudoNoPasswd || host.System == "" {
		t.Fatalf("VM 行 = %+v", host)
	}
	// 种子里那一行就是 CurrentCertificate().PublicKey：逐字相同即判为已装，装证书那一步什么也不添。
	if keys := vm.Keys(); len(keys) != 1 || keys[0] != re.cert.PublicKey {
		t.Fatalf("VM 的 authorized_keys = %q", keys)
	}
	for _, ex := range vm.Execs() {
		if !ex.PublicKeyAuth {
			t.Fatalf("VM 上有一条命令不是凭证书登录后跑的：%q", ex.Command)
		}
	}

	ctx := context.Background()
	c, err := re.mgr.Open(ctx, host.ID)
	if err != nil {
		t.Fatalf("经中转 Open: %v", err)
	}
	defer c.Close()
	if c.Host().ViaHostID != re.nodeRow.ID {
		t.Fatalf("连接的主机行 = %+v", c.Host())
	}
	res, err := c.Run(ctx, agenthost.RunRequest{Command: "hostname"})
	if err != nil || res.Stdout != "vm-1\n" || res.ExitCode != 0 {
		t.Fatalf("Run = %+v, %v", res, err)
	}

	// direct-streamlocal 经两跳到 VM 上的 devd socket。
	sock, err := c.Dial("unix", "/run/llmgate-devd/devd.sock")
	if err != nil {
		t.Fatalf("经中转 Dial unix: %v", err)
	}
	if _, err := sock.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(sock, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("回显 = %q, %v", buf, err)
	}
	sock.Close()
	if _, err := c.Dial("unix", "/nowhere.sock"); err == nil || code(t, err) != agenthost.CodeUnreachable {
		t.Fatalf("不存在的 socket: %v", err)
	}

	// 远程转发开在 VM 的 sshd 上：VM 里连这个端口的连接经两跳回到设备。
	ln, err := c.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("经中转 Listen: %v", err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		a, err := ln.Accept()
		if err == nil {
			accepted <- a
		}
	}()
	inVM, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("连 VM 上的转发端口: %v", err)
	}
	defer inVM.Close()
	var back net.Conn
	select {
	case back = <-accepted:
	case <-time.After(3 * time.Second):
		t.Fatal("远程转发的连接没回到设备")
	}
	defer back.Close()
	if _, err := inVM.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 5)
	if _, err := io.ReadFull(back, got); err != nil || string(got) != "hello" {
		t.Fatalf("远程转发读到 %q, %v", got, err)
	}

	// Check 经中转、不改主机上的任何东西。
	checked, err := re.mgr.Check(ctx, host.ID)
	if err != nil || checked.Status != store.AgentHostStatusReady {
		t.Fatalf("Check = %+v, %v", checked, err)
	}
	if strings.Contains(re.buf.String(), "PRIVATE KEY") {
		t.Fatal("私钥写进了日志")
	}
}

func TestRelayCloseClosesNodeConnection(t *testing.T) {
	re := newRelayEnv(t, 0)
	_, line := re.vm("172.30.0.2", agenthosttest.Options{})
	host, err := re.provision("172.30.0.2", line)
	if err != nil {
		t.Fatalf("预置纳管: %v", err)
	}
	waitFor(t, "纳管用过的节点连接全部关掉", func() bool { return re.nodeOpen.Load() == 0 })

	c, err := re.mgr.Open(context.Background(), host.ID)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if n := re.nodeOpen.Load(); n != 1 {
		t.Fatalf("开着的节点连接 = %d，期望 1", n)
	}
	c.Close()
	if n := re.nodeOpen.Load(); n != 0 {
		t.Fatalf("Close 之后节点连接还开着 %d 条", n)
	}
	c.Close() // 可重复调用

	// VM 那层被对端断开：节点那条父连接随之收掉，不空挂在节点上。
	c, err = re.mgr.Open(context.Background(), host.ID)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()
	re.net.lastConn().Close()
	waitFor(t, "VM 那层断开后父连接被关掉", func() bool { return re.nodeOpen.Load() == 0 })
}

func TestRelayHandshakeWatchdog(t *testing.T) {
	re := newRelayEnv(t, 0)
	agenthost.SetTimeouts(re.mgr, 2*time.Second, 300*time.Millisecond)
	// VM 的 22 端口接了 TCP，却一个字节的 SSH 也不说。
	var (
		mu    sync.Mutex
		peers []net.Conn
	)
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		for _, p := range peers {
			p.Close()
		}
	})
	re.net.route("172.30.0.9:22", func() (net.Conn, error) {
		a, b := net.Pipe()
		mu.Lock()
		peers = append(peers, b)
		mu.Unlock()
		return a, nil
	})
	_, line, err := agenthost.NewHostKey()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = re.provision("172.30.0.9", line)
	if err == nil || code(t, err) != agenthost.CodeUnreachable {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "经节点「fc1」中转连接 172.30.0.9:22 超时") {
		t.Fatalf("原因 = %q", err.Error())
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("握手看门狗没兜住：用了 %s", d)
	}
	waitFor(t, "握手超时后节点连接被关掉", func() bool { return re.nodeOpen.Load() == 0 })

	// 行留着、记下原因、主机公钥照旧钉死。
	rows, err := re.mgr.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var row store.AgentHost
	for _, h := range rows {
		if h.Address == "172.30.0.9" {
			row = h
		}
	}
	if row.ID == 0 || row.Status != store.AgentHostStatusError || !strings.Contains(row.LastError, "超时") || row.HostKey != line {
		t.Fatalf("VM 行 = %+v", row)
	}

	start = time.Now()
	if _, err := re.mgr.Open(context.Background(), row.ID); err == nil || code(t, err) != agenthost.CodeUnreachable ||
		!strings.Contains(err.Error(), "超时") {
		t.Fatalf("Open err = %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Open 的握手看门狗没兜住：用了 %s", d)
	}
	waitFor(t, "Open 失败后节点连接被关掉", func() bool { return re.nodeOpen.Load() == 0 })
}

func TestRelayKeepAlive(t *testing.T) {
	for _, tc := range []struct {
		name   string
		freeze func(re *relayEnv)
	}{
		// 节点那条 TCP 静默消失：两层都收不到应答。
		{"node", func(re *relayEnv) { re.lastNodeConn().freeze() }},
		// 节点健在、VM 那层静默：VM 层判死，节点那层一并关掉。
		{"vm", func(re *relayEnv) { re.net.lastConn().freeze() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			re := newRelayEnv(t, 60*time.Millisecond)
			_, line := re.vm("172.30.0.2", agenthosttest.Options{
				Command: func(command, _ string) (string, int, bool) { return "", 0, command == "true" },
			})
			host, err := re.provision("172.30.0.2", line)
			if err != nil {
				t.Fatalf("预置纳管: %v", err)
			}
			ctx := context.Background()
			c, err := re.mgr.Open(ctx, host.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			// 活着的两层：几轮保活之后照常可用。
			time.Sleep(250 * time.Millisecond)
			if _, err := c.Run(ctx, agenthost.RunRequest{Command: "true"}); err != nil {
				t.Fatalf("保活不该打断健康的连接：%v", err)
			}
			if n := re.nodeOpen.Load(); n != 1 {
				t.Fatalf("开着的节点连接 = %d", n)
			}
			tc.freeze(re)
			waitFor(t, "对端静默后保活断开整条连接（含节点那层）", func() bool { return re.nodeOpen.Load() == 0 })
			if _, err := c.Run(ctx, agenthost.RunRequest{Command: "true"}); err == nil {
				t.Fatal("连接已被保活断开，Run 却成功了")
			}
		})
	}
}

func TestRelayRotateCertificateCoversNodeAndVM(t *testing.T) {
	re := newRelayEnv(t, 0)
	ctx := context.Background()
	board := re.host("board1", agenthosttest.Options{Username: "admin"})
	if _, err := re.enroll("board1", "board1", true); err != nil {
		t.Fatalf("纳管直连主机: %v", err)
	}
	vm, line := re.vm("172.30.0.2", agenthosttest.Options{})
	vmRow, err := re.provision("172.30.0.2", line)
	if err != nil {
		t.Fatalf("预置纳管: %v", err)
	}
	old := re.cert

	// 第一轮：节点这一行下发失败，只认旧证书；VM 那次下发登节点时退回上一把，照样换上新证书。
	re.failNodeInstall.Store(true)
	next, results, err := re.mgr.RotateCertificate(ctx)
	if err != nil {
		t.Fatalf("轮换证书: %v", err)
	}
	byID := map[int64]agenthost.HostResult{}
	for _, r := range results {
		byID[r.ID] = r
	}
	if len(results) != 3 || byID[re.nodeRow.ID].OK || !byID[vmRow.ID].OK {
		t.Fatalf("结果 = %+v", results)
	}
	if !re.node.HasKey(old.PublicKey) || re.node.HasKey(next.PublicKey) {
		t.Fatal("节点应当仍只认旧证书")
	}
	if !vm.HasKey(next.PublicKey) || vm.HasKey(old.PublicKey) {
		t.Fatal("VM 没换成新证书")
	}
	if !board.HasKey(next.PublicKey) {
		t.Fatal("直连主机没换成新证书")
	}
	got, err := re.st.GetAgentHost(ctx, vmRow.ID)
	if err != nil || got.KeyFingerprint != next.Fingerprint || got.Status != store.AgentHostStatusReady {
		t.Fatalf("VM 行 = %+v, %v", got, err)
	}
	// 节点掉队期间检查 VM：节点那一跳仍用上一把登上去。
	if _, err := re.mgr.Check(ctx, vmRow.ID); err != nil {
		t.Fatalf("节点掉队时检查 VM: %v", err)
	}
	// 补发节点之后，节点只认新证书，VM 照常可达。
	re.failNodeInstall.Store(false)
	if _, err := re.mgr.Push(ctx, re.nodeRow.ID); err != nil {
		t.Fatalf("补发节点: %v", err)
	}
	if !re.node.HasKey(next.PublicKey) || re.node.HasKey(old.PublicKey) {
		t.Fatal("节点没换成新证书")
	}
	if _, err := re.mgr.Push(ctx, vmRow.ID); err != nil {
		t.Fatalf("经中转补发 VM: %v", err)
	}

	// 之后几轮全员在线：节点与 VM 并发下发，VM 那一跳不论节点此刻认哪一把都登得上。
	for round := 0; round < 3; round++ {
		cur, results, err := re.mgr.RotateCertificate(ctx)
		if err != nil {
			t.Fatalf("第 %d 轮轮换: %v", round, err)
		}
		for _, r := range results {
			if !r.OK {
				t.Fatalf("第 %d 轮 %s 下发失败：%s", round, r.Address, r.Error)
			}
		}
		for name, srv := range map[string]*agenthosttest.Server{"节点": re.node, "VM": vm, "直连主机": board} {
			if keys := srv.Keys(); !srv.HasKey(cur.PublicKey) || len(keys) != 1 {
				t.Fatalf("第 %d 轮后%s的 authorized_keys = %q", round, name, keys)
			}
		}
	}
}

func TestProvisionPinsHostKey(t *testing.T) {
	re := newRelayEnv(t, 0)
	ctx := context.Background()

	// VM 实际的主机密钥与设备钉死的那把不同：首连即拒绝，行留着、钉死的那把不被改写。
	vm, _ := re.vm("172.30.0.3", agenthosttest.Options{})
	_, wrong, err := agenthost.NewHostKey()
	if err != nil {
		t.Fatal(err)
	}
	_, err = re.provision("172.30.0.3", wrong)
	if err == nil || code(t, err) != agenthost.CodeHostKeyChanged {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "经节点「fc1」中转连到的 VM 主机公钥与设备预置的不一致") {
		t.Fatalf("原因 = %q", err.Error())
	}
	if len(vm.Execs()) != 0 {
		t.Fatal("主机公钥不对时不该在 VM 上跑任何命令")
	}
	vmRows := func() []store.AgentHost {
		hosts, err := re.mgr.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var out []store.AgentHost
		for _, h := range hosts {
			if h.ViaHostID == re.nodeRow.ID {
				out = append(out, h)
			}
		}
		return out
	}
	rows := vmRows()
	if len(rows) != 1 || rows[0].Status != store.AgentHostStatusError || rows[0].HostKey != wrong ||
		rows[0].LastError == "" || rows[0].SudoNoPasswd {
		t.Fatalf("VM 行 = %+v", rows)
	}
	// 重试同一步（同一把）：沿用那一行，照样拒绝。
	if _, err := re.provision("172.30.0.3", wrong); err == nil || code(t, err) != agenthost.CodeHostKeyChanged {
		t.Fatalf("重试 err = %v", err)
	}
	// 换一把主机公钥来登记同一台 VM：不覆盖已钉死的那把。
	if _, err := re.provision("172.30.0.3", vm.HostKeyLine()); err == nil || code(t, err) != agenthost.CodeHostExists {
		t.Fatalf("换公钥 err = %v", err)
	}
	if rows := vmRows(); len(rows) != 1 || rows[0].HostKey != wrong {
		t.Fatalf("VM 行 = %+v", rows)
	}

	// 正确的那把：成功；重试幂等，沿用同一行。
	_, line := re.vm("172.30.0.4", agenthosttest.Options{})
	first, err := re.provision("172.30.0.4", line+" some-comment")
	if err != nil {
		t.Fatalf("预置纳管: %v", err)
	}
	if first.HostKey != line {
		t.Fatalf("主机公钥没规格化：%q", first.HostKey)
	}
	again, err := re.provision("172.30.0.4", line)
	if err != nil {
		t.Fatalf("重试预置纳管: %v", err)
	}
	if again.ID != first.ID || again.Status != store.AgentHostStatusReady {
		t.Fatalf("重试 = %+v", again)
	}
	if n := len(vmRows()); n != 2 {
		t.Fatalf("VM 行数 = %d", n)
	}

	// VM 行不收口令纳管。
	_, err = re.mgr.Enroll(ctx, agenthost.EnrollRequest{ID: first.ID, Password: testPassword, AcceptNewHostKey: true})
	if err == nil || code(t, err) != agenthost.CodeInvalidHost {
		t.Fatalf("口令纳管 VM 行: %v", err)
	}
	if got, err := re.st.GetAgentHost(ctx, first.ID); err != nil || got.Status != store.AgentHostStatusReady || got.HostKey != line {
		t.Fatalf("口令纳管被拒后 VM 行 = %+v, %v", got, err)
	}
}

func TestProvisionValidation(t *testing.T) {
	re := newRelayEnv(t, 0)
	re.host("board1", agenthosttest.Options{Username: "admin"})
	worker, err := re.enroll("board1", "board1", false)
	if err != nil {
		t.Fatal(err)
	}
	_, line, err := agenthost.NewHostKey()
	if err != nil {
		t.Fatal(err)
	}
	ok := agenthost.ProvisionRequest{NodeID: re.nodeRow.ID, Address: "172.30.0.2", Username: "dev", HostKey: line}
	for name, mutate := range map[string]func(*agenthost.ProvisionRequest){
		"节点不存在":        func(r *agenthost.ProvisionRequest) { r.NodeID = 9999 },
		"节点不是 vm_node": func(r *agenthost.ProvisionRequest) { r.NodeID = worker.ID },
		"主机名地址":        func(r *agenthost.ProvisionRequest) { r.Address = "vm-1" },
		"IPv6 地址":      func(r *agenthost.ProvisionRequest) { r.Address = "fd00::2" },
		"回环地址":         func(r *agenthost.ProvisionRequest) { r.Address = "127.0.0.1" },
		"用户名":          func(r *agenthost.ProvisionRequest) { r.Username = "Dev" },
		"端口":           func(r *agenthost.ProvisionRequest) { r.Port = 70000 },
		"主机公钥为空":       func(r *agenthost.ProvisionRequest) { r.HostKey = "" },
		"主机公钥不是公钥":     func(r *agenthost.ProvisionRequest) { r.HostKey = "not a key" },
		"主机公钥多行":       func(r *agenthost.ProvisionRequest) { r.HostKey = line + "\n" + line },
	} {
		req := ok
		mutate(&req)
		if _, err := re.mgr.Provision(context.Background(), req); err == nil || code(t, err) != agenthost.CodeInvalidHost {
			t.Fatalf("%s：应当被拒，err = %v", name, err)
		}
	}
	hosts, err := re.mgr.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 2 {
		t.Fatalf("校验失败时不该建出行：%+v", hosts)
	}
}

func TestRelayErrorsNameTheNode(t *testing.T) {
	re := newRelayEnv(t, 0)
	ctx := context.Background()

	// 节点上转发不过去（VM 没在运行）：节点只答 open failed，文案说清是经哪个节点、连哪个地址。
	_, line, err := agenthost.NewHostKey()
	if err != nil {
		t.Fatal(err)
	}
	_, err = re.provision("172.30.0.7", line)
	if err == nil || code(t, err) != agenthost.CodeUnreachable {
		t.Fatalf("err = %v", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "经节点「fc1」中转连接 172.30.0.7:22 失败") || !strings.Contains(msg, "open failed") {
		t.Fatalf("原因 = %q", msg)
	}

	_, line = re.vm("172.30.0.2", agenthosttest.Options{})
	host, err := re.provision("172.30.0.2", line)
	if err != nil {
		t.Fatalf("预置纳管: %v", err)
	}
	// 节点不在线：错误落在节点那一跳。
	re.fleet.setDown("fc1", true)
	_, err = re.mgr.Check(ctx, host.ID)
	if err == nil || code(t, err) != agenthost.CodeUnreachable || !strings.HasPrefix(err.Error(), "中转节点「fc1」：连接 fc1:22 失败") {
		t.Fatalf("节点不在线：%v", err)
	}
	re.fleet.setDown("fc1", false)

	// 节点被换了一台（主机公钥变了）：节点钉死的那把同样作数，VM 连不上。
	re.host("fc1", agenthosttest.Options{Username: "admin", Forward: re.net.forward})
	_, err = re.mgr.Open(ctx, host.ID)
	if err == nil || code(t, err) != agenthost.CodeHostKeyChanged || !strings.HasPrefix(err.Error(), "中转节点「fc1」：主机公钥") {
		t.Fatalf("节点换了主机公钥：%v", err)
	}
}

func TestRelayRemoveCleansVM(t *testing.T) {
	re := newRelayEnv(t, 0)
	vm, line := re.vm("172.30.0.2", agenthosttest.Options{})
	host, err := re.provision("172.30.0.2", line)
	if err != nil {
		t.Fatalf("预置纳管: %v", err)
	}
	cleaned, err := re.mgr.Remove(context.Background(), host.ID, true)
	if err != nil || !cleaned {
		t.Fatalf("删除 = %v, %v", cleaned, err)
	}
	if vm.HasKey(re.cert.PublicKey) {
		t.Fatal("经中转没把公钥从 VM 上摘掉")
	}
}

func TestNewHostKeyShape(t *testing.T) {
	privatePEM, line, err := agenthost.NewHostKey()
	if err != nil {
		t.Fatal(err)
	}
	if f := strings.Fields(line); len(f) != 2 || f[0] != "ssh-ed25519" {
		t.Fatalf("公钥行 = %q（应为不带注释的 authorized_keys 单行）", line)
	}
	signer, err := ssh.ParsePrivateKey([]byte(privatePEM))
	if err != nil {
		t.Fatalf("私钥解析: %v", err)
	}
	if got := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))); got != line {
		t.Fatalf("私钥与公钥行不配对：%q vs %q", got, line)
	}
	if agenthost.FingerprintOf(line) != ssh.FingerprintSHA256(signer.PublicKey()) {
		t.Fatal("指纹不一致")
	}
	if _, line2, _ := agenthost.NewHostKey(); line2 == line {
		t.Fatal("两次生成了同一把")
	}
}

// 节点在 direct-tcpip 通道打开之后整个静默：握手看门狗要连父连接一起关，预置纳管在时限内失败，而不是挂到
// TCP 重传超时。
func TestRelayWatchdogFrozenNode(t *testing.T) {
	re := newRelayEnv(t, 0)
	agenthost.SetTimeouts(re.mgr, 2*time.Second, 300*time.Millisecond)
	re.net.route("172.30.0.9:22", func() (net.Conn, error) {
		nc := re.lastNodeConn()
		go func() { time.Sleep(100 * time.Millisecond); nc.freeze() }()
		a, b := net.Pipe()
		t.Cleanup(func() { b.Close() })
		go func() {
			buf := make([]byte, 4096)
			for {
				if _, err := b.Read(buf); err != nil {
					return
				}
			}
		}()
		return a, nil
	})
	_, line, err := agenthost.NewHostKey()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := re.provision("172.30.0.9", line); done <- err }()
	select {
	case err := <-done:
		var he *agenthost.Error
		if !errors.As(err, &he) || he.Code != agenthost.CodeUnreachable {
			t.Fatalf("节点静默时应答 host_unreachable，得到 %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("握手时限 300ms，节点静默时预置纳管 8 秒后仍没返回")
	}
}

// 主机公钥没钉上的 VM 行（预置纳管在建行与钉公钥之间断了）：补发证书等一切连接都拒绝，不首次信任对端的主机公钥。
func TestRelayRefusesUnpinnedVMRow(t *testing.T) {
	re := newRelayEnv(t, 0)
	_, _ = re.vm("172.30.0.5", agenthosttest.Options{})
	row, err := re.st.CreateAgentHost(context.Background(), store.NewAgentHost{
		Name: "vm", Kind: store.AgentHostKindWorker, ViaHostID: re.nodeRow.ID, Address: "172.30.0.5", Port: 22, Username: "dev", CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := re.mgr.Push(context.Background(), row.ID); err == nil {
		t.Fatal("没钉主机公钥的 VM 行不该连得上")
	}
	if got, _ := re.st.GetAgentHost(context.Background(), row.ID); got.HostKey != "" {
		t.Fatalf("拒绝之后不该钉上对端的主机公钥：%q", got.HostKey)
	}
}
