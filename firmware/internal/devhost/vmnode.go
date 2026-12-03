package devhost

// Firecracker 节点（kind = vm_node）上守护进程 vmd 的类型化客户端：节点页与建 VM 工作空间的任务经它读节点检查、
// 改节点设置、装 Firecracker 与 VM 镜像（节点直连下载，或设备按流上传）、管 VM 的生命周期与 HTTP 入口（入口设置、
// 每台 VM 的 HTTP 路由）。契约在 internal/vmd/api.go。
//
// 每次调用借一条 SSH 连接（agenthost.Manager.Open），在上面开到 vmd socket 的转发通道说 HTTP，用完即断；可达性照
// Proxy 的规矩记回行里（vmd 自己答出来的错不算不可达）。上传类调用的请求体按流送上去、不整份进内存（同
// ProxyStream：一次调用一条 SSH 连接，换来不缓冲正文）。每类调用有自己的时限：建 VM 与启动要等 VM 开机，下载
// 镜像要以 GB 计。
//
// vmd 答出来的错误折成 Error{Code: vmd 的错误码, Msg, Status: vmd 的 HTTP 状态}；vm_exists 与 vm_boot_timeout 时
// 另把那台 VM 一并返回（error 与 *vmd.VM 同时非空）。建 VM 的请求体里有主机私钥：只经那条 SSH 通道交给 vmd 一次，
// 本文件不记、不回显（§15.1）。

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/agenthost"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/vmd"
)

// 各类调用的时限（含开 SSH 连接）。
const (
	vmdCallTimeout = 2 * time.Minute
	// vmdBootTimeout 覆盖建盘（拷系统盘、mke2fs）、优雅停机与等 VM 开机（vmd 那边 90 s）。
	vmdBootTimeout = 8 * time.Minute
	// vmdFirecrackerTimeout 是节点直连下载官方整包（几十 MB）的上限。
	vmdFirecrackerTimeout = 20 * time.Minute
	// vmdImageTimeout 是节点直连下载镜像两部分（压缩后可达 GB 级）的上限。
	vmdImageTimeout = 2 * time.Hour
	// vmdUploadTimeout 是按流上传一个制品的上限（真正的节奏由调用方的 ctx 与来源决定）。
	vmdUploadTimeout = 6 * time.Hour
)

// IsVMExists 报告 err 是 vmd 的 vm_exists（同 id 的 VM 已在节点上）。
func IsVMExists(err error) bool { return errCode(err) == vmd.CodeExists }

// vmNodeHost 取节点行并确认它是装着 vmd 的 Firecracker 节点。
func (m *Manager) vmNodeHost(ctx context.Context, id int64) (*store.AgentHost, error) {
	host, err := m.hostRow(ctx, id)
	if err != nil {
		return nil, err
	}
	if !host.IsVMNode() {
		return nil, &Error{Code: CodeKindNotAllowed, Msg: "只有 Firecracker 节点才能建 VM。"}
	}
	if !host.Devd.Installed() {
		return nil, &Error{Code: CodeNotInstalled, Msg: "这台 Firecracker 节点上没有装守护进程 vmd：先「安装 vmd」。"}
	}
	return host, nil
}

// withVMD 借一条到节点的 SSH 连接跑 fn（fn 里可以连着说几次 vmd），限时 timeout，结束后把可达性记回行里。
func (m *Manager) withVMD(ctx context.Context, nodeID int64, timeout time.Duration, fn func(ctx context.Context, v *vmdClient) error) error {
	host, err := m.vmNodeHost(ctx, nodeID)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c, err := m.hosts.Open(cctx, host.ID)
	if err != nil {
		err = fromAgent(err)
		m.note(ctx, host, err)
		return err
	}
	defer c.Close()
	err = fn(cctx, &vmdClient{d: newDaemonClient(c, vmdSpec)})
	m.note(ctx, host, err)
	return err
}

// vmdClient 在一条 SSH 连接上对 vmd 说 HTTP（每次请求一条转发通道）。
type vmdClient struct{ d *daemonClient }

// call 发一条请求，2xx 时把 JSON 响应解进 dst；vmd 答出来的错误回 *Error（带 HTTP 状态）与错误体里的那台 VM。
func (v *vmdClient) call(ctx context.Context, method, path string, query url.Values, body io.Reader, contentType string, dst any) (*vmd.VM, error) {
	resp, err := v.d.stream(ctx, method, path, query, body, contentType, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, daemonProxyMax))
	if err != nil {
		return nil, &Error{Code: CodeUnreachable, Msg: "读取 vmd 响应失败：" + netReason(err)}
	}
	if resp.StatusCode/100 != 2 {
		var eb vmd.ErrorBody
		if json.Unmarshal(raw, &eb) != nil || eb.Error.Code == "" {
			return nil, &Error{Code: CodeCommandFailed, Msg: fmt.Sprintf("vmd 答 HTTP %d", resp.StatusCode)}
		}
		return eb.VM, &Error{Code: eb.Error.Code, Msg: eb.Error.Message, Status: resp.StatusCode}
	}
	if dst != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, dst); err != nil {
			return nil, &Error{Code: CodeCommandFailed, Msg: "vmd 响应不是合法 JSON"}
		}
	}
	return nil, nil
}

// callJSON 以 JSON 请求体发一条请求。
func (v *vmdClient) callJSON(ctx context.Context, method, path string, in, dst any) (*vmd.VM, error) {
	var body io.Reader
	ct := ""
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body, ct = bytes.NewReader(raw), "application/json"
	}
	return v.call(ctx, method, path, nil, body, ct, dst)
}

func (v *vmdClient) images(ctx context.Context) ([]vmd.Image, error) {
	var list vmd.ImageList
	if _, err := v.call(ctx, http.MethodGet, "/v1/images", nil, nil, "", &list); err != nil {
		return nil, err
	}
	return list.Images, nil
}

// vmPath 是一台 VM 的接口路径；id 不合形状即 vm_invalid（不把任意字符串拼进路径）。
func vmPath(id string, suffix string) (string, error) {
	if !store.VMIDRE.MatchString(id) {
		return "", &Error{Code: vmd.CodeInvalid, Msg: "VM id 须是 8 位小写字母与数字", Status: http.StatusBadRequest}
	}
	return "/v1/vms/" + id + suffix, nil
}

// artifactParam 把制品描述编成 ?artifact= 的 base64url(JSON)。
func artifactParam(a any) (string, error) {
	raw, err := json.Marshal(a)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// ---- 透传与节点 ----

// ProxyVMNode 同 Proxy，但要求这台主机是 Firecracker 节点（透传给 vmd 的 JSON 接口，path 不含 /v1 前缀）。
func (m *Manager) ProxyVMNode(ctx context.Context, id int64, method, path string, query url.Values, body io.Reader, contentType string) (*ProxyResponse, error) {
	host, err := m.hostRow(ctx, id)
	if err != nil {
		return nil, err
	}
	if !host.IsVMNode() {
		return nil, &Error{Code: CodeKindNotAllowed, Msg: "只有 Firecracker 节点才有节点页。"}
	}
	return m.Proxy(ctx, id, method, path, query, body, contentType)
}

// VMNodeReport 读节点检查、容量、网络、Firecracker 与镜像、VM 列表；gateURL 非空时另查节点到设备 gate 地址的可达性。
func (m *Manager) VMNodeReport(ctx context.Context, nodeID int64, gateURL string) (*vmd.NodeReport, error) {
	var rep vmd.NodeReport
	var q url.Values
	if gateURL != "" {
		q = url.Values{"gate": {gateURL}}
	}
	err := m.withVMD(ctx, nodeID, vmdCallTimeout, func(ctx context.Context, v *vmdClient) error {
		_, err := v.call(ctx, http.MethodGet, "/v1/node", q, nil, "", &rep)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &rep, nil
}

// UpdateVMNodeSettings 改节点设置（网段只有节点上没有 VM 时才能改：否则 node_has_vms）。
func (m *Manager) UpdateVMNodeSettings(ctx context.Context, nodeID int64, s vmd.Settings) (*vmd.Settings, error) {
	var out vmd.Settings
	err := m.withVMD(ctx, nodeID, vmdCallTimeout, func(ctx context.Context, v *vmdClient) error {
		_, err := v.callJSON(ctx, http.MethodPut, "/v1/settings", s, &out)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateVMNodeIngress 改节点 HTTP 入口的设置（监听地址、前置代理），回改完之后的入口读数（入口没起来不算失败，原因
// 在 LastError）。
func (m *Manager) UpdateVMNodeIngress(ctx context.Context, nodeID int64, s vmd.IngressSettings) (*vmd.IngressState, error) {
	var out vmd.IngressState
	err := m.withVMD(ctx, nodeID, vmdCallTimeout, func(ctx context.Context, v *vmdClient) error {
		_, err := v.callJSON(ctx, http.MethodPut, "/v1/ingress", s, &out)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ---- VM ----

// ListVMs 列出节点上的 VM。
func (m *Manager) ListVMs(ctx context.Context, nodeID int64) ([]vmd.VM, error) {
	var list vmd.VMList
	err := m.withVMD(ctx, nodeID, vmdCallTimeout, func(ctx context.Context, v *vmdClient) error {
		_, err := v.call(ctx, http.MethodGet, "/v1/vms", nil, nil, "", &list)
		return err
	})
	if err != nil {
		return nil, err
	}
	return list.VMs, nil
}

// GetVM 读一台 VM（不在即 vm_not_found）。
func (m *Manager) GetVM(ctx context.Context, nodeID int64, id string) (*vmd.VM, error) {
	path, err := vmPath(id, "")
	if err != nil {
		return nil, err
	}
	var vm vmd.VM
	err = m.withVMD(ctx, nodeID, vmdCallTimeout, func(ctx context.Context, v *vmdClient) error {
		_, err := v.call(ctx, http.MethodGet, path, nil, nil, "", &vm)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &vm, nil
}

// CreateVM 请 vmd 建一台 VM 并等它的 22 端口可连。同 id 已在：回那台 VM 与 vm_exists（IsVMExists）；等开机超时：
// 回那台 VM 与 vm_boot_timeout（VM 留在节点上，可以重试启动或删除）。
func (m *Manager) CreateVM(ctx context.Context, nodeID int64, req vmd.CreateVMRequest) (*vmd.VM, error) {
	if _, err := vmPath(req.ID, ""); err != nil {
		return nil, err
	}
	var vm vmd.VM
	var withErr *vmd.VM
	err := m.withVMD(ctx, nodeID, vmdBootTimeout, func(ctx context.Context, v *vmdClient) error {
		var err error
		withErr, err = v.callJSON(ctx, http.MethodPost, "/v1/vms", req, &vm)
		return err
	})
	if err != nil {
		return withErr, err
	}
	return &vm, nil
}

// DeleteVM 停机并删除一台 VM（不在即 vm_not_found）。
func (m *Manager) DeleteVM(ctx context.Context, nodeID int64, id string) error {
	path, err := vmPath(id, "")
	if err != nil {
		return err
	}
	return m.withVMD(ctx, nodeID, vmdBootTimeout, func(ctx context.Context, v *vmdClient) error {
		_, err := v.call(ctx, http.MethodDelete, path, nil, nil, "", nil)
		return err
	})
}

// VMAction 是 start / stop / restart。启动与重启等到 VM 的 22 端口可连（超时即 vm_boot_timeout，同时回那台 VM）。
func (m *Manager) VMAction(ctx context.Context, nodeID int64, id, action string) (*vmd.VM, error) {
	if action != "start" && action != "stop" && action != "restart" {
		return nil, &Error{Code: vmd.CodeInvalid, Msg: "未知的 VM 动作 " + action, Status: http.StatusBadRequest}
	}
	return m.vmPost(ctx, nodeID, id, "/"+action, nil)
}

// RebuildVM 停机、把系统盘换成 imageVersion（空 = 节点上最新的完整镜像）的一份新拷贝、再启动。
func (m *Manager) RebuildVM(ctx context.Context, nodeID int64, id, imageVersion string) (*vmd.VM, error) {
	return m.vmPost(ctx, nodeID, id, "/rebuild", vmd.RebuildRequest{ImageVersion: imageVersion})
}

// ResizeVM 在停机状态下改规格（零值不改，数据盘只增不减）。
func (m *Manager) ResizeVM(ctx context.Context, nodeID int64, id string, req vmd.ResizeRequest) (*vmd.VM, error) {
	return m.vmPost(ctx, nodeID, id, "/resize", req)
}

// SetVMAutostart 开关节点重启后自动起这台 VM。
func (m *Manager) SetVMAutostart(ctx context.Context, nodeID int64, id string, on bool) (*vmd.VM, error) {
	path, err := vmPath(id, "/autostart")
	if err != nil {
		return nil, err
	}
	var vm vmd.VM
	err = m.withVMD(ctx, nodeID, vmdCallTimeout, func(ctx context.Context, v *vmdClient) error {
		_, err := v.callJSON(ctx, http.MethodPut, path, vmd.AutostartRequest{Autostart: on}, &vm)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &vm, nil
}

// SetVMHTTPRoutes 整份替换一台 VM 的 HTTP 路由（空 = 撤下全部），回那台 VM 与改完之后的入口读数。同节点上别的 VM
// 已发布同名域名即 http_route_conflict。
func (m *Manager) SetVMHTTPRoutes(ctx context.Context, nodeID int64, id string, routes []vmd.HTTPRoute) (*vmd.HTTPRoutesResponse, error) {
	path, err := vmPath(id, "/http-routes")
	if err != nil {
		return nil, err
	}
	if routes == nil {
		routes = []vmd.HTTPRoute{}
	}
	var out vmd.HTTPRoutesResponse
	err = m.withVMD(ctx, nodeID, vmdCallTimeout, func(ctx context.Context, v *vmdClient) error {
		_, err := v.callJSON(ctx, http.MethodPut, path, vmd.HTTPRoutesRequest{Routes: routes}, &out)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (m *Manager) vmPost(ctx context.Context, nodeID int64, id, suffix string, in any) (*vmd.VM, error) {
	path, err := vmPath(id, suffix)
	if err != nil {
		return nil, err
	}
	var vm vmd.VM
	var withErr *vmd.VM
	err = m.withVMD(ctx, nodeID, vmdBootTimeout, func(ctx context.Context, v *vmdClient) error {
		var err error
		withErr, err = v.callJSON(ctx, http.MethodPost, path, in, &vm)
		return err
	})
	if err != nil {
		return withErr, err
	}
	return &vm, nil
}

// ---- Firecracker 与镜像 ----

// FirecrackerState 读节点上的 Firecracker 槽位。
func (m *Manager) FirecrackerState(ctx context.Context, nodeID int64) (*vmd.FirecrackerState, error) {
	var st vmd.FirecrackerState
	err := m.withVMD(ctx, nodeID, vmdCallTimeout, func(ctx context.Context, v *vmdClient) error {
		_, err := v.call(ctx, http.MethodGet, "/v1/firecracker", nil, nil, "", &st)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &st, nil
}

// InstallFirecracker 请节点直连官方地址下载并安装一个 Firecracker 版本（节点上核对摘要、ELF 与自述版本，装进非活动
// 槽位后切换）。节点下载失败即 artifact_download_failed：调用方据此改走 UploadFirecracker 经设备中转。
func (m *Manager) InstallFirecracker(ctx context.Context, nodeID int64, a vmd.FirecrackerArtifact) (*vmd.FirecrackerState, error) {
	var st vmd.FirecrackerState
	err := m.withVMD(ctx, nodeID, vmdFirecrackerTimeout, func(ctx context.Context, v *vmdClient) error {
		_, err := v.callJSON(ctx, http.MethodPost, "/v1/firecracker/install", a, &st)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &st, nil
}

// UploadFirecracker 把官方整包 body 按流写给节点安装（核对同 InstallFirecracker）。body 不整份进内存。
func (m *Manager) UploadFirecracker(ctx context.Context, nodeID int64, a vmd.FirecrackerArtifact, body io.Reader) (*vmd.FirecrackerState, error) {
	param, err := artifactParam(a)
	if err != nil {
		return nil, err
	}
	var st vmd.FirecrackerState
	err = m.withVMD(ctx, nodeID, vmdUploadTimeout, func(ctx context.Context, v *vmdClient) error {
		_, err := v.call(ctx, http.MethodPut, "/v1/firecracker/upload", url.Values{"artifact": {param}}, body, "application/octet-stream", &st)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &st, nil
}

// ListImages 列出节点上的镜像（新版本在前）。
func (m *Manager) ListImages(ctx context.Context, nodeID int64) ([]vmd.Image, error) {
	var out []vmd.Image
	err := m.withVMD(ctx, nodeID, vmdCallTimeout, func(ctx context.Context, v *vmdClient) error {
		var err error
		out, err = v.images(ctx)
		return err
	})
	return out, err
}

// InstallImage 请节点直连下载一个镜像版本的两部分并入库，回之后节点上的镜像列表。节点下载失败即
// artifact_download_failed：调用方据此改走 UploadImagePart 经设备中转。
func (m *Manager) InstallImage(ctx context.Context, nodeID int64, a vmd.ImageArtifact) ([]vmd.Image, error) {
	var out []vmd.Image
	err := m.withVMD(ctx, nodeID, vmdImageTimeout, func(ctx context.Context, v *vmdClient) error {
		if _, err := v.callJSON(ctx, http.MethodPost, "/v1/images/install", a, nil); err != nil {
			return err
		}
		var err error
		out, err = v.images(ctx)
		return err
	})
	return out, err
}

// UploadImagePart 把镜像的一部分（part = kernel | rootfs，body 是那一部分的 gzip 流）按流写给节点，回之后节点上的镜像
// 列表（两部分都到齐并核对通过，那个版本才 complete）。body 不整份进内存。
func (m *Manager) UploadImagePart(ctx context.Context, nodeID int64, a vmd.ImageArtifact, part string, body io.Reader) ([]vmd.Image, error) {
	if part != vmd.ImagePartKernel && part != vmd.ImagePartRootfs {
		return nil, &Error{Code: vmd.CodeInvalid, Msg: "镜像部分须是 kernel 或 rootfs", Status: http.StatusBadRequest}
	}
	param, err := artifactParam(a)
	if err != nil {
		return nil, err
	}
	var out []vmd.Image
	err = m.withVMD(ctx, nodeID, vmdUploadTimeout, func(ctx context.Context, v *vmdClient) error {
		q := url.Values{"artifact": {param}, "part": {part}}
		if _, err := v.call(ctx, http.MethodPut, "/v1/images/upload", q, body, "application/octet-stream", nil); err != nil {
			return err
		}
		var err error
		out, err = v.images(ctx)
		return err
	})
	return out, err
}

// DeleteImage 删节点上的一个镜像版本（唯一可用的版本、正被拷贝的版本不删：image_in_use），回之后的镜像列表。
func (m *Manager) DeleteImage(ctx context.Context, nodeID int64, version string) ([]vmd.Image, error) {
	var out []vmd.Image
	err := m.withVMD(ctx, nodeID, vmdCallTimeout, func(ctx context.Context, v *vmdClient) error {
		if _, err := v.call(ctx, http.MethodDelete, "/v1/images/"+url.PathEscape(version), nil, nil, "", nil); err != nil {
			return err
		}
		var err error
		out, err = v.images(ctx)
		return err
	})
	return out, err
}

// ---- 卸载闸 ----

// refuseVMNodeUninstall 在节点上还有 VM 时回 node_has_vms（409）。vmd 连不上就不拦：它自己的 uninstall 会再查一遍。
func refuseVMNodeUninstall(ctx context.Context, c *agenthost.Conn) error {
	var list vmd.VMList
	if err := newDaemonClient(c, vmdSpec).getJSON(ctx, http.MethodGet, "/v1/vms", nil, nil, &list); err != nil {
		return nil
	}
	if n := len(list.VMs); n > 0 {
		return &Error{Code: vmd.CodeHasVMs, Msg: fmt.Sprintf("节点上还有 %d 台 VM：先删除它们（删除对应的工作空间）再卸载 vmd。", n), Status: http.StatusConflict}
	}
	return nil
}
