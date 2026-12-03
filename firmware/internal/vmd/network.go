package vmd

// VM 私网（docs/firmware/hosts.md#网络隔离）：网桥 llmgate-vm0 带网关 IP；每台 VM 一个 tap（lgvm<id>，属该 VM 的 uid），接到网桥并开端口
// 隔离，VM 之间二层互不可达；vmd 独占的 nftables 表 inet llmgate_vm，不碰节点已有规则；打开 IPv4 转发（安装时
// 记下原值，卸载时恢复）。整套设置幂等：守护进程每次启动、每台 VM 的 run-vm 包装每次拉起前都重放一遍，
// 两者经状态目录里的文件锁串行。
//
// 防伪造：端口隔离只挡 VM 之间的二层，VM 仍能对节点（网桥本身）冒充别的 VM——ARP 应答里报别人的 IP、用别人的
// IP 作源地址出网、换源 MAC。所以另有一张 vmd 独占的 bridge 族同名表：每台 VM 的 tap 进来的帧只认它自己的 MAC 作
// 源地址、自己的 IP 作 ip saddr、ARP 发送方字段只能是自己的 MAC 与 IP；其余以太类型（IPv6、VLAN……）丢弃。
// 这张表由全部 VM 的元数据整表生成（NFTBridgeScript），与 inet 表一起重放，删 VM 后再重放一次；节点侧另给每台
// 在跑的 VM 钉一条永久邻居（ip neigh … nud permanent），拉起时加、结束时删。
//
// 网段缺省从 candidateSubnets 里挑第一段与节点现有路由（/proc/net/route，不算默认路由与本网桥）不重叠的；
// 挑出来即落进配置，之后不再重挑。节点设置里可以指定网段（前缀 16–28 的私网段），改网段要求节点上没有 VM。
//
// DNS：VM 用节点正在用的上游服务器（先读 systemd-resolved 的上游列表，再读 /etc/resolv.conf，跳过
// 127.0.0.0/8 的本机桩），经内核命令行 ip= 下发，最多两个。

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
)

const (
	ipForwardPath = "/proc/sys/net/ipv4/ip_forward"
	routePath     = "/proc/net/route"
	sysNetDir     = "/sys/class/net"
	// metadataAddr 是云厂商的实例元数据地址：VM 一律够不着它。
	metadataAddr = "169.254.169.254"
)

// candidateSubnets 是自动挑网段的候选（依次试，取第一段与现有路由不冲突的）。
var candidateSubnets = []string{
	"10.231.250.0/24",
	"172.30.250.0/24",
	"192.168.250.0/24",
	"10.232.250.0/24",
	"172.29.250.0/24",
	"192.168.251.0/24",
}

// privateRanges 是节点设置里允许的网段来源（RFC 1918 与 CGNAT）。
var privateRanges = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10"}

// netState 是 VM 私网的现状。
type netState struct {
	Subnet  *net.IPNet
	Gateway net.IP
	DNS     []string
}

func (n netState) prefix() int { ones, _ := n.Subnet.Mask.Size(); return ones }

func (n netState) mask() string { return net.IP(n.Subnet.Mask).String() }

// parseSubnet 解一段 IPv4 CIDR（前缀 16–28），回规范化后的网段与网关（第一个主机地址）。
func parseSubnet(cidr string) (*net.IPNet, net.IP, error) {
	ip, n, err := net.ParseCIDR(strings.TrimSpace(cidr))
	if err != nil || ip.To4() == nil {
		return nil, nil, fmt.Errorf("网段 %q 不是 IPv4 CIDR", cidr)
	}
	ones, bits := n.Mask.Size()
	if bits != 32 || ones < 16 || ones > 28 {
		return nil, nil, fmt.Errorf("网段前缀须在 /16 到 /28 之间")
	}
	n.IP = n.IP.To4()
	return n, hostIP(n, 1), nil
}

// hostIP 是网段里第 k 个地址（网络地址 + k）。
func hostIP(n *net.IPNet, k uint32) net.IP {
	base := binary.BigEndian.Uint32(n.IP.To4())
	out := make(net.IP, 4)
	binary.BigEndian.PutUint32(out, base+k)
	return out
}

// hostCount 是网段里可用给 VM 的地址数（去掉网络地址、网关与广播地址）。
func hostCount(n *net.IPNet) uint32 {
	ones, _ := n.Mask.Size()
	return (uint32(1) << (32 - ones)) - 3
}

func overlaps(a, b *net.IPNet) bool { return a.Contains(b.IP) || b.Contains(a.IP) }

// validateSettingsSubnet 校验节点设置里的网段：私网、前缀 16–28、不与节点现有路由重叠。
func validateSettingsSubnet(sys System, cidr string) error {
	n, _, err := parseSubnet(cidr)
	if err != nil {
		return err
	}
	private := false
	for _, r := range privateRanges {
		_, pn, _ := net.ParseCIDR(r)
		if pn.Contains(n.IP) && pn.Contains(hostIP(n, hostCount(n)+2)) {
			private = true
		}
	}
	if !private {
		return fmt.Errorf("网段 %s 不是私网段（10/8、172.16/12、192.168/16、100.64/10）", n)
	}
	for _, r := range nodeRoutes(sys) {
		if overlaps(n, r) {
			return fmt.Errorf("网段 %s 与节点现有路由 %s 重叠", n, r)
		}
	}
	return nil
}

// nodeRoutes 读节点主路由表里的非默认路由（不含本网桥上的那条）。
func nodeRoutes(sys System) []*net.IPNet {
	f, err := os.Open(rootPath(sys, routePath))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []*net.IPNet
	sc := bufio.NewScanner(f)
	first := true
	for sc.Scan() {
		if first {
			first = false
			continue
		}
		fields := strings.Fields(sc.Text())
		if len(fields) < 8 || fields[0] == BridgeName {
			continue
		}
		dst, err1 := hex.DecodeString(fields[1])
		mask, err2 := hex.DecodeString(fields[7])
		if err1 != nil || err2 != nil || len(dst) != 4 || len(mask) != 4 {
			continue
		}
		// /proc/net/route 按主机字节序（小端）写。
		ip := net.IPv4(dst[3], dst[2], dst[1], dst[0]).To4()
		m := net.IPv4Mask(mask[3], mask[2], mask[1], mask[0])
		if ones, _ := m.Size(); ones == 0 {
			continue
		}
		out = append(out, &net.IPNet{IP: ip.Mask(m), Mask: m})
	}
	return out
}

// chooseSubnet 挑第一段与现有路由不冲突的候选网段。
func chooseSubnet(sys System) (string, error) {
	routes := nodeRoutes(sys)
next:
	for _, c := range candidateSubnets {
		_, n, _ := net.ParseCIDR(c)
		for _, r := range routes {
			if overlaps(n, r) {
				continue next
			}
		}
		return c, nil
	}
	return "", fmt.Errorf("候选网段都与节点现有路由冲突，请在节点设置里指定 VM 网段")
}

// resolvers 是节点正在用的上游 DNS（最多两个 IPv4，跳过 127.0.0.0/8 的本机桩）。
func resolvers(sys System) []string {
	for _, p := range []string{"/run/systemd/resolve/resolv.conf", "/etc/resolv.conf"} {
		if out := parseResolvConf(rootPath(sys, p)); len(out) > 0 {
			return out
		}
	}
	return nil
}

func parseResolvConf(path string) []string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "nameserver" {
			continue
		}
		ip := net.ParseIP(f[1]).To4()
		if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || seen[ip.String()] {
			continue
		}
		seen[ip.String()] = true
		out = append(out, ip.String())
		if len(out) == 2 {
			break
		}
	}
	return out
}

// NFTScript 是 inet llmgate_vm 表的完整定义（nft -f - 一次事务整表替换：先确保表在、删掉、再按定义建）。
//
//   - input：从网桥进节点本机的只放行节点主动连 VM 的回包，其余丢弃（VM 连不到节点本机的任何地址）；
//   - forward：VM 之间经节点三层转发丢弃（二层已由端口隔离挡住）；到 169.254.169.254 丢弃；源地址在 VM 网段里的
//     放行（出互联网与局域网），其余从网桥进来的（伪造源地址、IPv6）丢弃；外面进 VM 的只放行回包；
//   - output：节点连 VM 的 22 端口放行（设备经节点中转的 SSH；其余方向的节点出站本就放行）；
//   - postrouting：VM 网段出网桥以外的接口一律 masquerade。
func NFTScript(subnet string) string {
	br := `"` + BridgeName + `"`
	return strings.Join([]string{
		"table inet " + NFTTable,
		"delete table inet " + NFTTable,
		"table inet " + NFTTable + " {",
		"\tchain input {",
		"\t\ttype filter hook input priority 0; policy accept;",
		"\t\tiifname " + br + " ct state established,related accept",
		"\t\tiifname " + br + " drop",
		"\t}",
		"\tchain forward {",
		"\t\ttype filter hook forward priority 0; policy accept;",
		"\t\tiifname " + br + " oifname " + br + " drop",
		"\t\tiifname " + br + " ip daddr " + metadataAddr + " drop",
		"\t\tiifname " + br + " ip saddr " + subnet + " accept",
		"\t\tiifname " + br + " drop",
		"\t\toifname " + br + " ct state established,related accept",
		"\t\toifname " + br + " drop",
		"\t}",
		"\tchain output {",
		"\t\ttype filter hook output priority 0; policy accept;",
		"\t\toifname " + br + " tcp dport " + fmt.Sprint(GuestSSHPort) + " accept",
		"\t}",
		"\tchain postrouting {",
		"\t\ttype nat hook postrouting priority 100; policy accept;",
		"\t\tip saddr " + subnet + " oifname != " + br + " masquerade",
		"\t}",
		"}",
		"",
	}, "\n")
}

// NFTGuest 是 bridge 防伪造表里的一台 VM：tap 名由 ID 推出，IP 与 MAC 取自它的元数据。
type NFTGuest struct {
	ID  string
	IP  string
	MAC string
}

// nftGuests 列出状态目录里全部 VM 的地址。元数据读不出来或形状不对的不列——那台的 tap 进来的帧整个丢弃
// （失败关闭）。
func nftGuests(l layout) []NFTGuest {
	var out []NFTGuest
	for _, id := range listVMIDs(l) {
		m, err := readMeta(l, id)
		if err != nil || m.ID != id {
			continue
		}
		ip := net.ParseIP(m.IP).To4()
		mac, err := net.ParseMAC(m.MAC)
		if ip == nil || err != nil || len(mac) != 6 {
			continue
		}
		out = append(out, NFTGuest{ID: id, IP: ip.String(), MAC: mac.String()})
	}
	return out
}

// NFTBridgeScript 是 bridge llmgate_vm 表的完整定义（nft -f - 一次事务整表替换）。prerouting 在网桥收帧、学习 MAC
// 之前按入口 tap 查表跳到那台 VM 的链：
//
//   - 源 MAC 不是它自己的：丢弃（也挡住往网桥转发表里塞别人的 MAC）；
//   - IPv4：只放行源地址是它自己的 IP；
//   - ARP：只放行发送方 MAC / IP 是它自己的（IP 另允许 0.0.0.0：地址冲突探测不改邻居表）；
//   - 其余（IPv6、VLAN、别的以太类型）丢弃。
//
// lgvm 前缀却不在表里的 tap（元数据读不出来）整个丢弃；别的端口（节点自己的接口）不管。
func NFTBridgeScript(guests []NFTGuest) string {
	lines := []string{
		"table bridge " + NFTTable,
		"delete table bridge " + NFTTable,
		"table bridge " + NFTTable + " {",
	}
	var vmap []string
	for _, g := range guests {
		chain := "guest_" + g.ID
		lines = append(lines,
			"\tchain "+chain+" {",
			"\t\tether saddr != "+g.MAC+" drop",
			"\t\tether type ip ip saddr "+g.IP+" accept",
			"\t\tether type arp arp hlen 6 arp plen 4 arp saddr ether "+g.MAC+" arp saddr ip { 0.0.0.0, "+g.IP+" } accept",
			"\t\tdrop",
			"\t}",
		)
		vmap = append(vmap, `"`+tapName(g.ID)+`" : jump `+chain)
	}
	lines = append(lines,
		"\tchain prerouting {",
		"\t\ttype filter hook prerouting priority -200; policy accept;",
	)
	if len(vmap) > 0 {
		lines = append(lines, "\t\tiifname vmap { "+strings.Join(vmap, ", ")+" }")
	}
	lines = append(lines,
		"\t\tiifname \""+TapPrefix+"*\" drop",
		"\t}",
		"}",
		"",
	)
	return strings.Join(lines, "\n")
}

func linkExists(sys System, name string) bool {
	_, err := os.Lstat(rootPath(sys, filepath.Join(sysNetDir, name)))
	return err == nil
}

// applyNetwork 把 VM 私网设成 subnet：网桥与网关地址、IPv4 转发、nftables 表。flush 为真时先清掉网桥上的旧地址
// （改网段）。幂等，经文件锁与其他进程串行。
func applyNetwork(ctx context.Context, sys System, stateDir, subnet string, flush bool) (netState, error) {
	n, gw, err := parseSubnet(subnet)
	if err != nil {
		return netState{}, err
	}
	ns := netState{Subnet: n, Gateway: gw, DNS: resolvers(sys)}
	lk, err := lockFile(newLayout(sys, stateDir).lockFile())
	if err != nil {
		return ns, err
	}
	defer lk.unlock()
	ones, _ := n.Mask.Size()
	var cmds [][]string
	if !linkExists(sys, BridgeName) {
		cmds = append(cmds, []string{"ip", "link", "add", "name", BridgeName, "type", "bridge"})
	}
	if flush {
		cmds = append(cmds, []string{"ip", "-4", "addr", "flush", "dev", BridgeName})
	}
	cmds = append(cmds,
		[]string{"ip", "addr", "replace", fmt.Sprintf("%s/%d", gw, ones), "dev", BridgeName},
		[]string{"ip", "link", "set", "dev", BridgeName, "up"},
	)
	for _, c := range cmds {
		if _, err := sys.Run(ctx, nil, c[0], c[1:]...); err != nil {
			return ns, fmt.Errorf("设置网桥 %s 失败：%w", BridgeName, err)
		}
	}
	// VM 只有 IPv4：网桥上不要 IPv6 地址（写不进去不算错，内核可能没开 IPv6）。
	os.WriteFile(rootPath(sys, "/proc/sys/net/ipv6/conf/"+BridgeName+"/disable_ipv6"), []byte("1\n"), 0o644)
	if readTrim(rootPath(sys, ipForwardPath)) != "1" {
		if err := os.WriteFile(rootPath(sys, ipForwardPath), []byte("1\n"), 0o644); err != nil {
			return ns, fmt.Errorf("打开 IPv4 转发失败：%w", err)
		}
	}
	if _, err := sys.Run(ctx, strings.NewReader(NFTScript(n.String())), "nft", "-f", "-"); err != nil {
		return ns, fmt.Errorf("写 nftables 表 %s 失败：%w", NFTTable, err)
	}
	if err := loadGuestFilter(ctx, sys, stateDir); err != nil {
		return ns, err
	}
	return ns, nil
}

// applyGuestFilter 按现有 VM 重放 bridge 防伪造表（删 VM 之后用；经文件锁与其他进程串行）。
func applyGuestFilter(ctx context.Context, sys System, stateDir string) error {
	lk, err := lockFile(newLayout(sys, stateDir).lockFile())
	if err != nil {
		return err
	}
	defer lk.unlock()
	return loadGuestFilter(ctx, sys, stateDir)
}

// loadGuestFilter 写 bridge 防伪造表（调用方持文件锁）。
func loadGuestFilter(ctx context.Context, sys System, stateDir string) error {
	script := NFTBridgeScript(nftGuests(newLayout(sys, stateDir)))
	if _, err := sys.Run(ctx, strings.NewReader(script), "nft", "-f", "-"); err != nil {
		return fmt.Errorf("写 nftables 表 bridge %s 失败：%w", NFTTable, err)
	}
	return nil
}

// teardownNetwork 收走两张 nftables 表与网桥、恢复 IPv4 转发原值（卸载用，尽力而为）。
func teardownNetwork(ctx context.Context, sys System, cfg Config) {
	sys.Run(ctx, nil, "nft", "delete", "table", "inet", NFTTable)
	sys.Run(ctx, nil, "nft", "delete", "table", "bridge", NFTTable)
	if linkExists(sys, BridgeName) {
		sys.Run(ctx, nil, "ip", "link", "del", "dev", BridgeName)
	}
	if v := cfg.OrigIPForward; v == "0" || v == "1" {
		if readTrim(rootPath(sys, ipForwardPath)) != v {
			os.WriteFile(rootPath(sys, ipForwardPath), []byte(v+"\n"), 0o644)
		}
	}
}

// tapName 是一台 VM 的 tap 名。
func tapName(id string) string { return TapPrefix + id }

// setupTap 建一台 VM 的 tap：属它的 uid / gid（Firecracker 以该身份打开）、接到网桥、开端口隔离；再在网桥上给它的
// IP 钉一条永久邻居（节点不再从 ARP 学这台 VM 的 MAC，别的 VM 冒充不了它）。tap 进来的帧由 bridge 防伪造表把关
// （applyNetwork 已按元数据写好）。
func setupTap(ctx context.Context, sys System, id string, uid int, ip, mac string) error {
	tap := tapName(id)
	if linkExists(sys, tap) {
		sys.Run(ctx, nil, "ip", "link", "del", "dev", tap)
	}
	for _, c := range [][]string{
		{"ip", "tuntap", "add", "dev", tap, "mode", "tap", "user", fmt.Sprint(uid), "group", fmt.Sprint(uid)},
		{"ip", "link", "set", "dev", tap, "master", BridgeName},
		{"ip", "link", "set", "dev", tap, "up"},
		{"bridge", "link", "set", "dev", tap, "isolated", "on"},
		{"ip", "neigh", "replace", ip, "lladdr", mac, "dev", BridgeName, "nud", "permanent"},
	} {
		if _, err := sys.Run(ctx, nil, c[0], c[1:]...); err != nil {
			return fmt.Errorf("建 tap %s 失败：%w", tap, err)
		}
	}
	return nil
}

// removeTap 删一台 VM 的 tap 与永久邻居（不在即罢；ip 为空时只删 tap）。
func removeTap(ctx context.Context, sys System, id, ip string) {
	if linkExists(sys, tapName(id)) {
		sys.Run(ctx, nil, "ip", "link", "del", "dev", tapName(id))
	}
	if ip != "" && linkExists(sys, BridgeName) {
		sys.Run(ctx, nil, "ip", "neigh", "del", ip, "dev", BridgeName)
	}
}

// guestMAC 由 VM 的 IPv4 推出 MAC（本地管理的单播地址 06:00:<IP 四字节>）。
func guestMAC(ip net.IP) string {
	v4 := ip.To4()
	return fmt.Sprintf("06:00:%02x:%02x:%02x:%02x", v4[0], v4[1], v4[2], v4[3])
}
