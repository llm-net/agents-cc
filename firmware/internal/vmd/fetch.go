package vmd

// vmd 自己的 HTTP 客户端（登记在 internal/egress/tripwire_test.go）：它们跑在被纳管的 Firecracker 节点上、不是
// 设备进程，所以不经设备的出站代理。三种：
//
//   - newDownloadClient：节点直连下载 Firecracker 官方整包与 VM 镜像（9.1 / 9.2 的第一条路）。只跟随 https
//     重定向（GitHub Release 会跳到对象存储）；不读 HTTP_PROXY 之类的环境变量——直连失败时设备改走经设备中转；
//     整体不设超时（GB 级镜像），由调用方的 ctx 与读停滞看门狗（artifact.go 的 idleReader）兜住。
//   - newProbeClient：节点到设备 gate 地址的可达性检查（GET <gate>/healthz），短超时，局域网地址。
//   - newAPIClient：节点本机、jailer chroot 里 Firecracker 的 API socket（看门狗探活、SendCtrlAltDel）。只经
//     System.DialAPI 拨号：socket 与对端都得是那台 VM 的 uid，不跟随 VM 放进 chroot 的符号链接。

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// newDownloadClient 是制品下载客户端。
func newDownloadClient() *http.Client {
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           dialer.DialContext,
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
			ForceAttemptHTTP2:     true,
			DisableCompression:    true,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("重定向过多")
			}
			if req.URL.Scheme != "https" {
				return errors.New("拒绝跟随到非 https 地址的重定向")
			}
			return nil
		},
	}
}

// newProbeClient 是 gate 可达性探测客户端（不跟随重定向：/healthz 该直接答）。
func newProbeClient() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return &http.Client{
		Timeout: 8 * time.Second,
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         dialer.DialContext,
			TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout: 5 * time.Second,
			DisableKeepAlives:   true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// newAPIClient 是对一台 VM 的 Firecracker API socket（Unix socket，在 jailer chroot 里）的客户端：uid 是那台 VM 的
// uid，拨号经 sys.DialAPI 核对 socket 与对端的身份。
func newAPIClient(sys System, socket string, uid int, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return sys.DialAPI(ctx, socket, uid)
			},
			DisableKeepAlives: true,
		},
	}
}

// firecrackerAPI 对一台 VM 的 Firecracker API 发一条请求，要求 2xx（应答正文丢弃，最多读 64 KiB）。
func firecrackerAPI(ctx context.Context, sys System, socket string, uid int, timeout time.Duration, method, path, body string) error {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://localhost"+path, rd)
	if err != nil {
		return err
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := newAPIClient(sys, socket, uid, timeout).Do(req)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("Firecracker API 答 HTTP %d", resp.StatusCode)
	}
	return nil
}

// sendCtrlAltDel 经 API 发 SendCtrlAltDel：guest 走重启流程（落盘后 reboot=k 让 Firecracker 退出）。
func sendCtrlAltDel(ctx context.Context, sys System, socket string, uid int) error {
	return firecrackerAPI(ctx, sys, socket, uid, 5*time.Second, http.MethodPut, "/actions", `{"action_type":"SendCtrlAltDel"}`)
}
