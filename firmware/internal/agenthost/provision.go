package agenthost

// 预置纳管：Firecracker 节点上为工作空间新起的 VM 不收口令。建 VM 的任务先由设备生成
// VM 的 SSH 主机密钥（NewHostKey），连同设备证书公钥（CurrentCertificate().PublicKey 那一行）
// 交给节点的 vmd 写进数据盘种子；VM 起来之后调 Provision 登记并验收。
//
// 与 Enroll 的区别只在「信任从哪来」：Enroll 首连时记下对端给的主机公钥（TOFU），
// Provision 在连接之前就把设备自己生成的那把写进行里钉死，第一次连接就逐字比对，
// 对不上即 CodeHostKeyChanged——中转链路上没有「先信任再说」的窗口。
//
// 只在建 VM 工作空间的任务里内部调用，没有管理端点；管理面 enroll 拒绝空口令的规则不变。

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/llm-net/llm-gate/firmware/internal/store"
)

// ProvisionRequest 是预置纳管一台 VM 的入参。
type ProvisionRequest struct {
	// NodeID 是 VM 所在的 Firecracker 节点行（kind = vm_node）。
	NodeID int64
	// Name 是展示名称（规则同添加主机）；空取地址。
	Name string
	// Address 是 VM 在节点私网里的 IPv4 地址。
	Address string
	// Port 是 VM 的 SSH 端口；0 取 22。
	Port int
	// Username 是 VM 里的登录用户（镜像里固定为 dev）。
	Username string
	// HostKey 是 VM 的 SSH 主机公钥（NewHostKey 的 publicLine，authorized_keys 单行）。
	HostKey string
}

// Provision 预置纳管一台 VM：建一行 worker 主机（ViaHostID = 节点，地址 = VM 私网 IP），把已知的
// 主机公钥写进行里钉死，再经节点中转凭证书连上去装证书并复验（同 Push）。装证书这一步幂等：种子里
// 已是当前证书时什么也不改；种子写的是一次轮换之前的那把时，顺手换成当前的。
//
// 重试同一步是幂等的：(节点, 用户名, 地址, 端口) 相同、主机公钥也相同的行直接沿用（连接失败留下的
// 那行也是）；主机公钥不同即拒绝（CodeHostExists），不覆盖已钉死的那把。
func (m *Manager) Provision(ctx context.Context, req ProvisionRequest) (*store.AgentHost, error) {
	cert, prev, err := m.certPair(ctx)
	if err != nil {
		return nil, err
	}
	host, err := m.provisionRow(ctx, req)
	if err != nil {
		return nil, err
	}
	return m.pushTo(ctx, *host, cert, prev)
}

// provisionRow 校验入参，取（或建）VM 的行并把主机公钥钉上。
func (m *Manager) provisionRow(ctx context.Context, req ProvisionRequest) (*store.AgentHost, error) {
	node, err := m.st.GetAgentHost(ctx, req.NodeID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, &Error{Code: CodeInvalidHost, Msg: "所属 Firecracker 节点不存在"}
	}
	if err != nil {
		return nil, err
	}
	if !node.IsVMNode() {
		return nil, &Error{Code: CodeInvalidHost, Msg: "所属主机不是 Firecracker 节点，不能在上面预置纳管 VM"}
	}
	address, err := normalizeVMAddress(req.Address)
	if err != nil {
		return nil, err
	}
	username, err := normalizeUsername(req.Username)
	if err != nil {
		return nil, err
	}
	name, err := normalizeName(req.Name)
	if err != nil {
		return nil, err
	}
	if name == "" {
		name = address
	}
	port := req.Port
	if port == 0 {
		port = DefaultPort
	}
	if port < 1 || port > 65535 {
		return nil, &Error{Code: CodeInvalidHost, Msg: "SSH 端口须在 1–65535 之间"}
	}
	hostKey, err := normalizeHostKey(req.HostKey)
	if err != nil {
		return nil, err
	}

	host, err := m.findVMRow(ctx, node.ID, username, address, port)
	if err != nil {
		return nil, err
	}
	if host == nil {
		host, err = m.st.CreateAgentHost(ctx, store.NewAgentHost{
			Name: name, Kind: store.AgentHostKindWorker, ViaHostID: node.ID,
			Address: address, Port: port, Username: username, CreatedAt: m.now(),
		})
		if errors.Is(err, store.ErrConflict) {
			return nil, vmExists(username, address, port)
		}
		if err != nil {
			return nil, err
		}
	}
	switch host.HostKey {
	case hostKey:
		// 重试：同一台 VM、同一把主机公钥，行照旧，交给后面的连接复验。
		return host, nil
	case "":
		// 新行（或上次建完行、没来得及钉公钥就断了的那行）：先钉死再连接。镜像给 dev 配了免密 sudo，
		// 先照此记下，连上之后 verify 实测覆盖。
		return m.st.SetAgentHostState(ctx, store.AgentHostState{
			ID: host.ID, HostKey: hostKey, KeyFingerprint: host.KeyFingerprint, SudoNoPasswd: true,
			System: host.System, Status: store.AgentHostStatusError, CheckedAt: m.now(),
		})
	}
	return nil, &Error{Code: CodeHostExists, Msg: fmt.Sprintf(
		"%s 已经以另一把主机公钥登记过（指纹 %s）；设备不覆盖已钉死的主机公钥。", vmLabel(username, address, port), FingerprintOf(host.HostKey))}
}

// findVMRow 找同一节点下连接三元组相同的那行；没有返回 (nil, nil)。
func (m *Manager) findVMRow(ctx context.Context, nodeID int64, username, address string, port int) (*store.AgentHost, error) {
	hosts, err := m.st.ListAgentHosts(ctx)
	if err != nil {
		return nil, err
	}
	for i := range hosts {
		h := &hosts[i]
		if h.ViaHostID == nodeID && h.Username == username && h.Address == address && h.Port == port {
			return h, nil
		}
	}
	return nil, nil
}

func vmLabel(username, address string, port int) string {
	return fmt.Sprintf("VM %s@%s:%d", username, address, port)
}

func vmExists(username, address string, port int) error {
	return &Error{Code: CodeHostExists, Msg: vmLabel(username, address, port) + " 已经在这个节点的主机列表里了"}
}

// normalizeVMAddress 只收 IPv4 字面量：VM 只有节点私网里的一个 IPv4 地址（没有主机名、DNS 与 IPv6）。
func normalizeVMAddress(s string) (string, error) {
	s = strings.TrimSpace(s)
	ip, err := netip.ParseAddr(s)
	if err != nil || !ip.Is4() || ip.IsUnspecified() || ip.IsLoopback() || ip.IsMulticast() {
		return "", &Error{Code: CodeInvalidHost, Msg: "VM 地址须是节点私网里的 IPv4 地址"}
	}
	return ip.String(), nil
}

// normalizeHostKey 把主机公钥规格化成 authorizedLine 形状（去掉注释），只收单行。
func normalizeHostKey(s string) (string, error) {
	key, _, _, rest, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(s)))
	if err != nil || len(strings.TrimSpace(string(rest))) != 0 {
		return "", &Error{Code: CodeInvalidHost, Msg: "VM 主机公钥须是一行 authorized_keys 形状的 SSH 公钥"}
	}
	return authorizedLine(key), nil
}
