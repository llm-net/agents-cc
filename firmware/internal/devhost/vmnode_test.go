package devhost_test

// Firecracker 节点：经 daemonSpec 安装 vmd（只在 x86-64 上）、类型闸、类型化客户端（节点读数、设置、Firecracker 与
// 镜像的安装与按流上传、VM 的建查启停重建改规格删）、有 VM 时拒绝卸载。假节点上跑真 vmd（vmdtest 的假系统），
// VM 开机后是一台嵌套的假主机，节点的 direct-tcpip 转发接到它。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/llm-net/llm-gate/firmware/internal/devd"
	"github.com/llm-net/llm-gate/firmware/internal/devhost"
	"github.com/llm-net/llm-gate/firmware/internal/devhost/devhosttest"
	"github.com/llm-net/llm-gate/firmware/internal/modeld"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/vmd"
	"github.com/llm-net/llm-gate/firmware/internal/vmd/vmdtest"
)

const (
	vmFC    = "1.17.0"
	vmImage = "2609291200-ab12"
)

func status(t *testing.T, err error) (string, int) {
	t.Helper()
	c, st, ok := devhost.StatusFromError(err)
	if !ok {
		t.Fatalf("不是 devhost.Error: %v", err)
	}
	return c, st
}

// chunkReader 一次只吐一小块（模拟边收边转的上传来源）。
type chunkReader struct {
	r     io.Reader
	reads int
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if len(p) > 4096 {
		p = p[:4096]
	}
	c.reads++
	return c.r.Read(p)
}

func TestVMNodeInstallAndLifecycle(t *testing.T) {
	tgz, fa := vmdtest.FirecrackerRelease("1.16.0")
	f := newFixture(t, devhosttest.Options{Username: "dev", Arch: "x86_64"})
	f.host.SetVMNodeOptions(vmdtest.Options{Downloads: map[string][]byte{fa.URL: tgz}})
	ctx := context.Background()
	row := f.enrollKind(t, store.AgentHostKindVMNode, "dev", true)
	if !row.IsVMNode() || !row.AllowsDaemon() || row.AllowsDevd() || row.AllowsTools() || row.DaemonName() != "vmd" {
		t.Fatalf("类型能力 = %+v", row)
	}
	if f.dev.VMDaemonVersion() != "test" || f.dev.DaemonVersionFor(row) != "test" {
		t.Fatalf("vmd 版本 = %q", f.dev.VMDaemonVersion())
	}
	// 没装之前：类型化客户端与透传都答没装。
	if _, err := f.dev.VMNodeReport(ctx, row.ID, ""); code(t, err) != devhost.CodeNotInstalled {
		t.Fatalf("未装读数 = %v", err)
	}
	h, err := f.dev.Install(ctx, devhost.InstallRequest{ID: row.ID})
	if err != nil {
		t.Fatal(err)
	}
	if !h.Devd.Installed() || h.Devd.Status != store.DevdStatusReady || h.Devd.Version != "fake" {
		t.Fatalf("守护进程 = %+v", h.Devd)
	}
	node := f.host.VMNode()
	if !node.Installed() || node.InstalledAs() != "dev" || !bytes.Contains(node.InstalledBinary(), []byte("fake llmgate-devd for amd64")) {
		t.Fatalf("节点上装的 = %v %q", node.Installed(), node.InstalledAs())
	}
	for _, ex := range f.host.Execs() {
		if strings.Contains(ex.Command, devd.DefaultBinPath) || strings.Contains(ex.Command, modeld.DefaultBinPath) {
			t.Fatalf("Firecracker 节点不该碰 devd / modeld：%q", ex.Command)
		}
	}
	if socks := f.host.Sockets(); len(socks) == 0 || socks[len(socks)-1] != vmd.DefaultSocket {
		t.Fatalf("转发目标 = %v", socks)
	}
	if h, err = f.dev.Check(ctx, row.ID); err != nil || h.Devd.Status != store.DevdStatusReady {
		t.Fatalf("检查 = %+v %v", h, err)
	}

	// 节点读数（带 gate 可达性）与透传。
	rep, err := f.dev.VMNodeReport(ctx, row.ID, "http://10.0.0.8:80")
	if err != nil || !rep.Ready || rep.CanCreate() || rep.Info.User != "dev" {
		t.Fatalf("读数 = %+v %v", rep, err)
	}
	gateSeen := false
	for _, c := range rep.Checks {
		gateSeen = gateSeen || (c.ID == vmd.CheckGateReachable && c.OK)
	}
	if !gateSeen {
		t.Fatalf("没查 gate 可达性：%+v", rep.Checks)
	}
	resp, err := f.dev.ProxyVMNode(ctx, row.ID, http.MethodGet, "settings", nil, nil, "")
	if err != nil || resp.Status != 200 {
		t.Fatalf("透传 = %+v %v", resp, err)
	}

	// Firecracker：节点直连下载；下载不到答 artifact_download_failed（502，设备据此改走中转）；按流上传。
	st, err := f.dev.InstallFirecracker(ctx, row.ID, fa)
	if err != nil || st.Current != "1.16.0" {
		t.Fatalf("节点直连装 Firecracker = %+v %v", st, err)
	}
	tgz2, fa2 := vmdtest.FirecrackerRelease(vmFC)
	_, err = f.dev.InstallFirecracker(ctx, row.ID, fa2)
	if c, s := status(t, err); c != vmd.CodeDownloadFailed || s != http.StatusBadGateway {
		t.Fatalf("下载失败 = %s %d", c, s)
	}
	src := &chunkReader{r: bytes.NewReader(tgz2)}
	if st, err = f.dev.UploadFirecracker(ctx, row.ID, fa2, src); err != nil || st.Current != vmFC || src.reads < 2 {
		t.Fatalf("上传 Firecracker = %+v %v（读了 %d 次）", st, err, src.reads)
	}
	bad := fa2
	bad.SHA256 = strings.Repeat("0", 64)
	_, err = f.dev.UploadFirecracker(ctx, row.ID, bad, bytes.NewReader(tgz2))
	if c, s := status(t, err); c != vmd.CodeDigestMismatch || s != 400 {
		t.Fatalf("摘要不符 = %s %d", c, s)
	}

	// 镜像：一次一部分，经管道按流上传。
	kgz, rgz, ia := vmdtest.ImageParts(vmImage)
	images, err := f.dev.UploadImagePart(ctx, row.ID, ia, vmd.ImagePartKernel, bytes.NewReader(kgz))
	if err != nil || len(images) != 1 || images[0].Complete {
		t.Fatalf("上传内核 = %+v %v", images, err)
	}
	pr, pw := io.Pipe()
	go func() {
		for off := 0; off < len(rgz); off += 1000 {
			pw.Write(rgz[off:min(off+1000, len(rgz))])
		}
		pw.Close()
	}()
	if images, err = f.dev.UploadImagePart(ctx, row.ID, ia, vmd.ImagePartRootfs, pr); err != nil || !images[0].Complete {
		t.Fatalf("上传 rootfs = %+v %v", images, err)
	}
	if _, err := f.dev.UploadImagePart(ctx, row.ID, ia, "initrd", nil); code(t, err) != vmd.CodeInvalid {
		t.Fatalf("坏 part = %v", err)
	}

	// 建 VM：设备生成主机密钥，授权公钥是设备证书那一行。
	cert, err := f.hosts.CurrentCertificate(ctx)
	if err != nil || cert == nil {
		t.Fatalf("证书 = %v", err)
	}
	ident := vmdtest.NewIdentity(t)
	req := vmd.CreateVMRequest{ID: "vmab1234", Hostname: "ws-demo", VCPUs: 2, MemoryMiB: 4096, DiskGiB: 32,
		HostKeyPrivate: ident.HostKeyPrivate, HostKeyPublic: ident.HostKeyPublic, AuthorizedKey: cert.PublicKey}
	vm, err := f.dev.CreateVM(ctx, row.ID, req)
	if err != nil || vm.State != vmd.VMRunning || vm.IP == "" || vm.ImageVersion != vmImage || vm.FirecrackerVersion != vmFC {
		t.Fatalf("建 VM = %+v %v", vm, err)
	}
	// VM 是一台嵌套的假主机：主机公钥就是设备给的那把，授权公钥是设备证书。
	vmh := node.VMHost(req.ID)
	if vmh == nil || vmh.HostKeyLine() != ident.HostKeyPublic || !vmh.SSH.HasKey(cert.PublicKey) {
		t.Fatalf("VM 主机 = %v", vmh)
	}
	// 经节点的 direct-tcpip 转发到 VM 的 22 端口，对面是它的 sshd。
	c, err := f.hosts.Open(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := c.Dial("tcp", vm.IP+":22")
	if err != nil {
		t.Fatalf("经节点连 VM：%v", err)
	}
	banner, _ := bufio.NewReader(conn).ReadString('\n')
	conn.Close()
	c.Close()
	if !strings.HasPrefix(banner, "SSH-2.0-") {
		t.Fatalf("VM 的 22 端口 = %q", banner)
	}
	// 同 id 再建：vm_exists，带着那台。
	again, err := f.dev.CreateVM(ctx, row.ID, req)
	if !devhost.IsVMExists(err) || again == nil || again.IP != vm.IP {
		t.Fatalf("重复建 = %+v %v", again, err)
	}
	if _, s := status(t, err); s != http.StatusConflict {
		t.Fatalf("vm_exists 的状态 = %d", s)
	}

	vms, err := f.dev.ListVMs(ctx, row.ID)
	if err != nil || len(vms) != 1 || vms[0].ID != req.ID {
		t.Fatalf("列表 = %+v %v", vms, err)
	}
	if got, err := f.dev.GetVM(ctx, row.ID, req.ID); err != nil || got.IP != vm.IP {
		t.Fatalf("读 VM = %+v %v", got, err)
	}
	if _, err := f.dev.GetVM(ctx, row.ID, "nothere1"); code(t, err) != vmd.CodeNotFound {
		t.Fatalf("不存在的 VM = %v", err)
	}
	if _, err := f.dev.GetVM(ctx, row.ID, "../../x"); code(t, err) != vmd.CodeInvalid {
		t.Fatalf("坏 id = %v", err)
	}
	if got, err := f.dev.VMAction(ctx, row.ID, req.ID, "stop"); err != nil || got.State != vmd.VMStopped {
		t.Fatalf("停止 = %+v %v", got, err)
	}
	if got, err := f.dev.ResizeVM(ctx, row.ID, req.ID, vmd.ResizeRequest{DiskGiB: 40}); err != nil || got.DiskGiB != 40 {
		t.Fatalf("改规格 = %+v %v", got, err)
	}
	if got, err := f.dev.VMAction(ctx, row.ID, req.ID, "start"); err != nil || got.State != vmd.VMRunning {
		t.Fatalf("启动 = %+v %v", got, err)
	}
	if _, err := f.dev.VMAction(ctx, row.ID, req.ID, "hibernate"); code(t, err) != vmd.CodeInvalid {
		t.Fatalf("坏动作 = %v", err)
	}
	if got, err := f.dev.RebuildVM(ctx, row.ID, req.ID, ""); err != nil || got.State != vmd.VMRunning || got.ImageVersion != vmImage {
		t.Fatalf("重建 = %+v %v", got, err)
	}
	if got, err := f.dev.SetVMAutostart(ctx, row.ID, req.ID, true); err != nil || !got.Autostart {
		t.Fatalf("自动启动 = %+v %v", got, err)
	}

	// 有 VM：不能改网段，不能卸载（行不动）。
	_, err = f.dev.UpdateVMNodeSettings(ctx, row.ID, vmd.Settings{Subnet: "10.99.0.0/24"})
	if c, s := status(t, err); c != vmd.CodeHasVMs || s != http.StatusConflict {
		t.Fatalf("有 VM 改网段 = %s %d", c, s)
	}
	_, err = f.dev.Uninstall(ctx, devhost.UninstallRequest{ID: row.ID})
	if c, s := status(t, err); c != vmd.CodeHasVMs || s != http.StatusConflict {
		t.Fatalf("有 VM 卸载 = %s %d", c, s)
	}
	if fresh, _ := f.st.GetAgentHost(ctx, row.ID); !fresh.Devd.Installed() || fresh.Devd.LastError != "" || !node.Installed() {
		t.Fatalf("被拒的卸载动了行或节点：%+v", fresh.Devd)
	}

	// 镜像删除回之后的列表；唯一的完整版本不删。
	if _, err := f.dev.DeleteImage(ctx, row.ID, vmImage); code(t, err) != vmd.CodeImageInUse {
		t.Fatalf("删唯一镜像 = %v", err)
	}

	// 删 VM 后可以卸载。
	if err := f.dev.DeleteVM(ctx, row.ID, req.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.dev.DeleteVM(ctx, row.ID, req.ID); code(t, err) != vmd.CodeNotFound {
		t.Fatalf("再删 = %v", err)
	}
	if s, err := f.dev.UpdateVMNodeSettings(ctx, row.ID, vmd.Settings{Subnet: "10.99.0.0/24"}); err != nil || s.Subnet != "10.99.0.0/24" {
		t.Fatalf("改网段 = %+v %v", s, err)
	}
	if h, err = f.dev.Uninstall(ctx, devhost.UninstallRequest{ID: row.ID}); err != nil || h.Devd.Installed() {
		t.Fatalf("卸载 = %+v %v", h, err)
	}
	if node.Installed() {
		t.Fatal("节点上应已卸载")
	}
	sawStrict := false
	for _, ex := range f.host.Execs() {
		sawStrict = sawStrict || strings.Contains(ex.Command, vmd.DefaultBinPath+" uninstall || exit $?")
	}
	if !sawStrict {
		t.Fatal("vmd 的卸载脚本没有在它拒绝时中止")
	}
}

func TestVMNodeKindAndArchGates(t *testing.T) {
	f := newFixture(t, devhosttest.Options{Username: "dev", Arch: "x86_64"})
	ctx := context.Background()
	worker := f.enroll(t, "dev", true)
	if _, err := f.dev.Install(ctx, devhost.InstallRequest{ID: worker.ID}); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"report": func() error { _, err := f.dev.VMNodeReport(ctx, worker.ID, ""); return err }(),
		"create": func() error {
			_, err := f.dev.CreateVM(ctx, worker.ID, vmd.CreateVMRequest{ID: "abcd1234"})
			return err
		}(),
		"proxy": func() error {
			_, err := f.dev.ProxyVMNode(ctx, worker.ID, http.MethodGet, "node", nil, nil, "")
			return err
		}(),
		"upload": func() error {
			_, err := f.dev.UploadFirecracker(ctx, worker.ID, vmd.FirecrackerArtifact{}, strings.NewReader(""))
			return err
		}(),
	} {
		if c, s := status(t, err); c != devhost.CodeKindNotAllowed || s != http.StatusConflict {
			t.Fatalf("%s 对工作节点 = %s %d", name, c, s)
		}
	}
	if f.host.HasVMNode() {
		t.Fatal("工作节点不该起假 Firecracker 节点")
	}

	// aarch64 的节点不装 vmd：不上传、不动主机。
	arm := newFixture(t, devhosttest.Options{Username: "dev", Arch: "aarch64"})
	row := arm.enrollKind(t, store.AgentHostKindVMNode, "dev", true)
	_, err := arm.dev.Install(ctx, devhost.InstallRequest{ID: row.ID})
	if c, s := status(t, err); c != devhost.CodeUnsupportedArch || s != http.StatusBadRequest {
		t.Fatalf("aarch64 装 vmd = %s %d", c, s)
	}
	for _, ex := range arm.host.Execs() {
		if strings.Contains(ex.Command, "cat > ") {
			t.Fatalf("不支持的架构不该上传二进制：%q", ex.Command)
		}
	}
	// 没有 vmd 制品的内嵌提供者：arm64 不会有，amd64 看构建。
	eb := &devhost.EmbeddedBinaries{BinName: "llmgate-vmd"}
	if _, _, err := eb.Binary("arm64"); err == nil {
		t.Fatal("vmd 不该有 arm64 制品")
	}
	if eb.Version() != "" {
		data, _, err := eb.Binary("amd64")
		if err != nil || !bytes.HasPrefix(data, []byte("\x7fELF")) {
			t.Fatalf("vmd amd64 制品 = %v", err)
		}
	}
}

// 节点读数的 JSON 形状能原样转给界面（设备不另造字段）。
func TestVMNodeReportRoundTrip(t *testing.T) {
	var rep vmd.NodeReport
	raw := `{"ready":true,"firecracker":{"current":"1.17.0","slots":[]},"images":[{"version":"2609291200-ab12","complete":true}],"checks":[{"id":"kvm","level":"required","ok":true}]}`
	if err := json.Unmarshal([]byte(raw), &rep); err != nil || !rep.CanCreate() {
		t.Fatalf("读数 = %+v %v", rep, err)
	}
}
