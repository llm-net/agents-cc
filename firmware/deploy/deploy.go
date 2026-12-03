// Package deploy 把可选组件的板上落位文件（systemd unit 与配置）原字节嵌进固件：升级引擎安装
// 组件时据此补齐部署（internal/updated/deploy.go）。一键安装脚本内嵌的是同一批文件，本目录是
// 唯一维护源。
package deploy

import "embed"

// 组件落位文件名（即本目录里的文件名）。
const (
	CloudflaredUnit   = "llmgate-cloudflared.service"
	CloudflaredResolv = "cloudflared-resolv.conf"
	CloudflaredNft    = "llmgate-cloudflared.nft"
	MihomoUnit        = "llmgate-mihomo.service"
)

//go:embed llmgate-cloudflared.service cloudflared-resolv.conf llmgate-cloudflared.nft llmgate-mihomo.service
var files embed.FS

// File 返回嵌入文件的原字节；name 取上面的常量，不在嵌入清单里即 panic（编程错误）。
func File(name string) []byte {
	b, err := files.ReadFile(name)
	if err != nil {
		panic("deploy: 未嵌入的落位文件 " + name)
	}
	return b
}
