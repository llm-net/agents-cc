package agenthost

// 与被纳管主机之间的 SSH 传输层：拨号、主机公钥钉死、跑一条命令。
//
// 只用 golang.org/x/crypto/ssh（纯 Go，满足 CGO_ENABLED=0）。设备**不执行**
// ssh/ssh-copy-id 等外部命令：板上未必装得有，且拼命令行是把口令送进 argv 的
// 最短路径（§15.1 明确禁止）。口令与私钥一律只经会话的 stdin 或内存里的
// signer 传递。
//
// 主机公钥不做 TOFU 之外的信任：首次纳管时记下那一把，之后每次连接逐字比对，
// 不一致即 ErrHostKeyChanged——这是 SSH 面上与「禁止关闭 TLS 校验」同一条纪律，
// 没有「忽略主机公钥」的开关。管理员确认主机确实重装过，可在界面上重新纳管并
// 显式接受新的主机公钥。
//
// Firecracker 节点上的 VM 只在节点私网里，设备够不着它的地址：连接经节点中转（target.Via）。
// 先凭证书登上节点（节点自己钉死的主机公钥照常比对），再在这条连接上开一条 direct-tcpip 通道
// 到 VM 的 SSH 端口，把通道当成 net.Conn 对 VM 握手（VM 钉死的主机公钥同样逐字比对）。返回的
// conn 持有节点那条父连接，两层同生共死：Close 一并关掉，VM 那层因故结束时父连接随之关掉，父连接
// 断了通道随之 EOF。上层（Open、Check、Push、证书轮换……）只认主机行，中转对它们透明。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	// defaultDialTimeout 是 TCP 拨号（中转时是在节点上开转发通道）的上限；defaultHandshakeTimeout
	// 覆盖版本交换、密钥交换与认证。经节点中转是两跳，每跳各算一份（Manager.connectBudget）。
	defaultDialTimeout      = 10 * time.Second
	defaultHandshakeTimeout = 15 * time.Second
	// defaultKeepAlive 是长连接（Open）的保活间隔；连续 keepAliveMisses 次没有应答即断开，
	// 让终端、对话这类长连接在对端静默消失时尽快失败，而不是挂死。
	defaultKeepAlive = 30 * time.Second
	keepAliveMisses  = 3
	// commandTimeout 是单条远端命令的上限：装公钥、写 sudoers、读自述都是毫秒级，
	// 超过这个数只可能是对端卡住。
	commandTimeout = 30 * time.Second
	// outputLimit 是单次命令 stdout/stderr 各自的截取上限——远端可以吐任意长度，
	// 设备只取够写错误提示的那一段。
	outputLimit = 8 << 10
)

// DialFunc 是拨号入口（测试注入进程内监听地址）。
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// target 是一次连接所需的全部连接事实。
type target struct {
	Address  string
	Port     int
	Username string
	// HostKey 是已钉死的主机公钥（authorized_keys 单行）。空 = 尚未钉死。
	HostKey string
	// AcceptNewHostKey 允许这一次连接接受与 HostKey 不同的主机公钥（重新纳管时
	// 由管理员显式勾选）。
	AcceptNewHostKey bool
	// Via 非 nil = 这台主机是 Firecracker 节点上的 VM：Address 是节点私网里的 IP，连接经 Via 中转。
	Via *relay
}

func (t target) addr() string { return net.JoinHostPort(t.Address, strconv.Itoa(t.Port)) }

// relay 是中转的那一跳：先以 Node 与 Auth 登上 Firecracker 节点，再从节点转发到 VM。
// Auth 恒是设备证书（当前一把，退回上一把）：节点纳管过、证书装在上面，这一跳从不用口令。
type relay struct {
	// Name 是节点的展示名（错误文案用）；空取节点地址。
	Name string
	Node target
	Auth []ssh.AuthMethod
}

// label 是错误文案里称呼节点的那一截。
func (r *relay) label() string {
	name := r.Name
	if name == "" {
		name = r.Node.Address
	}
	return "节点「" + name + "」"
}

// wrap 给节点那一跳的失败加上「中转节点」的前缀：错误码不变，原句照录——节点连不上、登不上、
// 主机公钥变了，管理员要处理的是节点，不是 VM。
func (r *relay) wrap(err error) error {
	var e *Error
	if errors.As(err, &e) {
		return &Error{Code: e.Code, Msg: "中转" + r.label() + "：" + e.Msg}
	}
	return err
}

// conn 是一条已建立的 SSH 连接。
type conn struct {
	client *ssh.Client
	// hostKey 是本次连接实际见到的主机公钥（authorized_keys 单行）。
	hostKey string
	// parent 是经节点中转时节点那一条 SSH 连接（直连为 nil）：client 的传输就是 parent 上的一条
	// direct-tcpip 通道。Close 连它一起关。
	parent *conn

	stopOnce sync.Once
	stop     chan struct{}
}

func (c *conn) Close() {
	c.stopOnce.Do(func() {
		if c.stop != nil {
			close(c.stop)
		}
	})
	c.closeClients()
}

// closeClients 关掉这条连接的每一层 SSH 客户端（可重复调用）。
func (c *conn) closeClients() {
	c.client.Close()
	if c.parent != nil {
		c.parent.Close()
	}
}

// startKeepAlive 每隔 every 发一次 keepalive@openssh.com（OpenSSH 对未知全局请求答失败，
// 那也是应答）；连续 keepAliveMisses 次在半个间隔内没有应答即断开连接。
//
// 经节点中转的连接由这一个循环同时保活两层：同一节拍 VM 层与节点层各发一次、各自计数。VM 层的请求
// 走在节点连接的一条通道里，节点那条 TCP 静默时它同样收不到应答；节点层直接问节点 sshd。任一层出错
// 或连续失联，整条连接（两层）一并关掉——判定点只有一个，不会出现一层已断、另一层还挂着的半截状态
// （父连接不单独起循环，也就不会自己断开而让 VM 层的错误变成一句莫名的 EOF）。
func (c *conn) startKeepAlive(every time.Duration) {
	if every <= 0 {
		return
	}
	clients := []*ssh.Client{c.client}
	if c.parent != nil {
		clients = append(clients, c.parent.client)
	}
	c.stop = make(chan struct{})
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		misses := make([]int, len(clients))
		for {
			select {
			case <-c.stop:
				return
			case <-t.C:
			}
			pending := make([]chan error, len(clients))
			for i, cl := range clients {
				done := make(chan error, 1)
				pending[i] = done
				go func() {
					_, _, err := cl.SendRequest("keepalive@openssh.com", true, nil)
					done <- err
				}()
			}
			wait := time.NewTimer(every / 2)
			expired := false
			for i, done := range pending {
				var err error
				answered := true
				if !expired {
					select {
					case <-c.stop:
						wait.Stop()
						return
					case err = <-done:
					case <-wait.C:
						expired = true
					}
				}
				if expired {
					select {
					case err = <-done:
					default:
						answered = false
					}
				}
				switch {
				case answered && err != nil:
					wait.Stop()
					c.closeClients()
					return
				case answered:
					misses[i] = 0
				default:
					misses[i]++
					if misses[i] >= keepAliveMisses {
						wait.Stop()
						c.closeClients()
						return
					}
				}
			}
			wait.Stop()
		}
	}()
}

// hostKeyCallback 按 t 钉死的主机公钥逐字比对对端，并把实际见到的那把记进 *seen。
func hostKeyCallback(t target, seen *string) ssh.HostKeyCallback {
	return func(_ string, _ net.Addr, key ssh.PublicKey) error {
		*seen = authorizedLine(key)
		if t.Via != nil && t.HostKey == "" {
			// VM 行的主机公钥由预置纳管事先钉死；行里没有它（预置中途断了）就不连：首次连接即信任在 VM 上
			// 没有正当来由，Provision 重试会先把公钥补钉上。
			return &Error{Code: CodeHostKeyChanged, Msg: fmt.Sprintf(
				"经%s中转的 VM 还没有预置的主机公钥（预置纳管没有完成），设备不信任首次见到的主机公钥：请重试建立任务的预置纳管一步。",
				t.Via.label())}
		}
		if t.HostKey == "" || t.AcceptNewHostKey || *seen == t.HostKey {
			return nil
		}
		if t.Via != nil {
			// VM 的主机密钥是设备生成、预置在数据盘上的，没有「重装系统换了一把」这回事，也不走口令
			// 重新纳管：不一致只能是身份被改动或连接被劫持。
			return &Error{Code: CodeHostKeyChanged, Msg: fmt.Sprintf(
				"经%s中转连到的 VM 主机公钥与设备预置的不一致（指纹 %s）：VM 数据盘上的主机身份可能被改动过，也可能连接被劫持，设备拒绝连接。",
				t.Via.label(), ssh.FingerprintSHA256(key))}
		}
		return &Error{Code: CodeHostKeyChanged, Msg: fmt.Sprintf(
			"主机公钥与首次纳管时记下的不一致（指纹 %s）：这台主机可能重装过系统，也可能连接被劫持。确认无误后在界面上重新纳管并接受新的主机公钥。",
			ssh.FingerprintSHA256(key))}
	}
}

// dial 建一条 SSH 连接。auth 是按顺序尝试的认证方式（口令或证书）。t.Via 非 nil 时走中转分支。
func (m *Manager) dial(ctx context.Context, t target, auth []ssh.AuthMethod) (*conn, error) {
	if t.Via != nil {
		return m.dialVia(ctx, t, auth)
	}
	seen := ""
	dialer := m.dialer()
	dialCtx, cancel := context.WithTimeout(ctx, m.dialTimeout)
	defer cancel()
	raw, err := dialer(dialCtx, "tcp", t.addr())
	if err != nil {
		return nil, &Error{Code: CodeUnreachable, Msg: fmt.Sprintf("连接 %s 失败：%s", t.addr(), netReason(err))}
	}
	if err := raw.SetDeadline(time.Now().Add(m.handshakeTimeout)); err != nil {
		raw.Close()
		return nil, &Error{Code: CodeUnreachable, Msg: fmt.Sprintf("连接 %s 失败：%s", t.addr(), netReason(err))}
	}
	cfg := &ssh.ClientConfig{
		User:            t.Username,
		Auth:            auth,
		HostKeyCallback: hostKeyCallback(t, &seen),
		Timeout:         m.handshakeTimeout,
	}
	sc, chans, reqs, err := ssh.NewClientConn(raw, t.addr(), cfg)
	if err != nil {
		raw.Close()
		var pinned *Error
		if errors.As(err, &pinned) {
			return nil, pinned
		}
		return nil, &Error{Code: CodeAuthFailed, Msg: fmt.Sprintf("登录 %s@%s 失败：%s", t.Username, t.addr(), authReason(err))}
	}
	// 握手完成后撤掉整条连接的截止时间：之后每条命令各自受 commandTimeout 约束。
	raw.SetDeadline(time.Time{})
	return &conn{client: ssh.NewClient(sc, chans, reqs), hostKey: seen}, nil
}

// dialVia 是中转分支：先登上节点，再在节点连接上开 direct-tcpip 通道到 VM 的 SSH 端口，把通道交给
// ssh.NewClientConn 对 VM 握手。返回的 conn 持有节点那条父连接。
func (m *Manager) dialVia(ctx context.Context, t target, auth []ssh.AuthMethod) (*conn, error) {
	via := t.Via
	parent, err := m.dial(ctx, via.Node, via.Auth)
	if err != nil {
		return nil, via.wrap(err)
	}
	dialCtx, cancel := context.WithTimeout(ctx, m.dialTimeout)
	raw, err := parent.client.DialContext(dialCtx, "tcp", t.addr())
	cancel()
	if err != nil {
		parent.Close()
		return nil, &Error{Code: CodeUnreachable, Msg: fmt.Sprintf("经%s中转连接 %s 失败：%s", via.label(), t.addr(), relayReason(err))}
	}
	seen := ""
	cfg := &ssh.ClientConfig{
		User:            t.Username,
		Auth:            auth,
		HostKeyCallback: hostKeyCallback(t, &seen),
	}
	// 看门狗动手时连父连接一起关：只关通道只是发一个 CLOSE，节点本身静默时读永远等不到，握手照样挂住。
	sc, chans, reqs, err := handshake(ctx, raw, t.addr(), cfg, m.handshakeTimeout, parent.Close)
	if err != nil {
		raw.Close()
		parent.Close()
		var own *Error
		switch {
		case errors.Is(err, errHandshakeTimeout):
			return nil, &Error{Code: CodeUnreachable, Msg: fmt.Sprintf(
				"经%s中转连接 %s 超时：%s 内没有完成 SSH 握手（VM 的 sshd 没有应答）", via.label(), t.addr(), m.handshakeTimeout)}
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			return nil, &Error{Code: CodeUnreachable, Msg: fmt.Sprintf("经%s中转连接 %s 失败：%s", via.label(), t.addr(), netReason(err))}
		case errors.As(err, &own):
			return nil, own
		}
		return nil, &Error{Code: CodeAuthFailed, Msg: fmt.Sprintf("经%s中转登录 %s@%s 失败：%s", via.label(), t.Username, t.addr(), authReason(err))}
	}
	c := &conn{client: ssh.NewClient(sc, chans, reqs), hostKey: seen, parent: parent}
	// 两层同生共死：父连接断了，通道 EOF，VM 那层自然结束；VM 那层不论因何结束（对端断开、保活判死、
	// Close），这里都把父连接一并收掉，不留一条空挂在节点上的 SSH 连接。
	go func() {
		c.client.Wait()
		parent.Close()
	}()
	return c, nil
}

// errHandshakeTimeout 是握手看门狗动手的标记（dialVia 据此给出超时文案）。
var errHandshakeTimeout = errors.New("ssh handshake timed out")

// handshake 在 raw 上做 SSH 客户端握手，timeout 内没完成（或 ctx 先结束）就由看门狗关掉 raw 并调用 abort
// 打断它。中转拿到的 raw 是一条 SSH 通道：x/crypto 的 chanConn 的 SetDeadline 恒报错，ClientConfig.Timeout
// 又只在 ssh.Dial 里生效，对端接了 TCP 却不说 SSH 时握手会一直等下去——截止时间只能这样从外面兜；而关通道只
// 发一个 CLOSE，节点本身静默时读仍等不到结束，所以 abort 要把承载通道的父连接也关掉。
func handshake(ctx context.Context, raw net.Conn, addr string, cfg *ssh.ClientConfig, timeout time.Duration, abort func()) (ssh.Conn, <-chan ssh.NewChannel, <-chan *ssh.Request, error) {
	hsCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stop := context.AfterFunc(hsCtx, func() {
		raw.Close()
		if abort != nil {
			abort()
		}
	})
	sc, chans, reqs, err := ssh.NewClientConn(raw, addr, cfg)
	if !stop() {
		// 看门狗已经动手（或正在动手）：raw 已关，哪怕握手恰好在同一刻完成也只能作废。
		if err == nil {
			sc.Close()
		}
		if cerr := ctx.Err(); cerr != nil {
			return nil, nil, nil, cerr
		}
		return nil, nil, nil, errHandshakeTimeout
	}
	return sc, chans, reqs, err
}

// run 在这条连接上跑一条命令，stdin 原样喂给它，回收截断后的 stdout/stderr。
// 非零退出码不是 error：调用方按退出码给各自的判断（免密 sudo 探测就靠它）。
func (c *conn) run(ctx context.Context, command, stdin string) (stdout, stderr string, code int, err error) {
	stdout, stderr, code, _, err = c.runWith(ctx, command, stdin, commandTimeout, outputLimit, nil)
	return stdout, stderr, code, err
}

// runWith 是 run 的通用形态：超时与两侧输出的截取上限由调用方给（智能体命令用）。
// truncated 报告有一侧超过上限被截断。observe 非空时，stdout / stderr 每到一段都同步
// 抄送一份给它（进度观察，不受截取上限影响）；它的返回值与错误都不管。
func (c *conn) runWith(ctx context.Context, command, stdin string, timeout time.Duration, limit int, observe io.Writer) (stdout, stderr string, code int, truncated bool, err error) {
	session, err := c.client.NewSession()
	if err != nil {
		return "", "", 0, false, &Error{Code: CodeCommandFailed, Msg: fmt.Sprintf("打开会话失败：%s", err)}
	}
	defer session.Close()
	var out, errBuf bytes.Buffer
	outCap := &capped{buf: &out, limit: limit}
	errCap := &capped{buf: &errBuf, limit: limit}
	session.Stdout = outCap
	session.Stderr = errCap
	if observe != nil {
		session.Stdout = io.MultiWriter(outCap, observed{observe})
		session.Stderr = io.MultiWriter(errCap, observed{observe})
	}
	session.Stdin = strings.NewReader(stdin)

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- session.Run(command) }()
	select {
	case err = <-done:
	case <-runCtx.Done():
		session.Close()
		<-done
		if ctx.Err() != nil {
			return "", "", 0, false, &Error{Code: CodeCommandFailed, Msg: "远端命令已中止"}
		}
		return "", "", 0, false, &Error{Code: CodeCommandFailed, Msg: "远端命令超时未返回"}
	}
	stdout, stderr = out.String(), errBuf.String()
	truncated = outCap.truncated || errCap.truncated
	if err == nil {
		return stdout, stderr, 0, truncated, nil
	}
	var exit *ssh.ExitError
	if errors.As(err, &exit) {
		return stdout, stderr, exit.ExitStatus(), truncated, nil
	}
	return stdout, stderr, 0, truncated, &Error{Code: CodeCommandFailed, Msg: fmt.Sprintf("远端命令未能执行：%s", err)}
}

// observed 把输出抄送给观察者，吞掉它的错误：观察只是旁路，不能反过来打断命令。
type observed struct{ w io.Writer }

func (o observed) Write(p []byte) (int, error) {
	_, _ = o.w.Write(p)
	return len(p), nil
}

// capped 截断写入：远端可以吐任意长度，设备只留够写错误提示的那一段。
type capped struct {
	buf       *bytes.Buffer
	limit     int
	truncated bool
}

func (c *capped) Write(p []byte) (int, error) {
	limit := c.limit
	if limit <= 0 {
		limit = outputLimit
	}
	if room := limit - c.buf.Len(); room > 0 {
		if len(p) > room {
			c.buf.Write(p[:room])
			c.truncated = true
		} else {
			c.buf.Write(p)
		}
	} else if len(p) > 0 {
		c.truncated = true
	}
	return len(p), nil
}

// authorizedLine 把公钥规格化成 authorized_keys 单行（无换行、无注释）。
// 钉死的主机公钥与已装证书公钥都按这个形状逐字比对。
func authorizedLine(key ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

// netReason 把拨号错误折成一句人话，不回显对端地址以外的内部细节。
func netReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "连接超时"
	case errors.Is(err, context.Canceled):
		return "连接已取消"
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Err != nil {
		return opErr.Err.Error()
	}
	return err.Error()
}

// relayReason 把「在节点上开转发通道」的失败折成一句人话。OpenSSH 对 direct-tcpip 的一切失败
// （VM 没在运行、sshd 还没起来、节点禁了转发）都只回一句 open failed（见 CodeForwardDenied），
// 这里如实转述并列出几种可能，不替它猜。
func relayReason(err error) string {
	var oce *ssh.OpenChannelError
	if errors.As(err, &oce) {
		return fmt.Sprintf("节点答「%s」——VM 可能没在运行、sshd 还没起来，或节点 sshd 关了 AllowTcpForwarding", oce.Message)
	}
	return netReason(err)
}

// authReason 区分「口令/证书被拒」与「握手就没成」。SSH 的认证失败信息里不含
// 口令，可原样转述。
func authReason(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "unable to authenticate"), strings.Contains(msg, "no supported methods"):
		return "用户名或口令不对，或该主机不允许这种登录方式"
	case errors.Is(err, io.EOF):
		return "对端在认证过程中断开"
	}
	return msg
}
