package vmimage_test

import (
	"os"
	"strings"
	"testing"

	"github.com/llm-net/llm-gate/firmware/internal/cloudflared"
	"github.com/llm-net/llm-gate/firmware/internal/sitefiles"
	"github.com/llm-net/llm-gate/firmware/internal/vmimage"
)

// TestWebsiteManifestVerifies 用固件公钥核对两组官网清单及签名。
// stable.json 保留已出货固件接受的版本和地址，stable-v2.json 可发布新镜像。
func TestWebsiteManifestVerifies(t *testing.T) {
	for _, file := range []string{"stable.json", "stable-v2.json"} {
		t.Run(file, func(t *testing.T) {
			path := []string{"updates", "components", "vm-image", file}
			raw := sitefiles.Read(t, path...)
			sig, err := os.ReadFile(sitefiles.Path(path...) + ".sig")
			if err != nil {
				t.Fatal(err)
			}
			v, err := vmimage.ParseIndex(raw, sig, cloudflared.TrustedKeys())
			if err != nil {
				t.Fatalf("官网清单验签/校验失败: %v", err)
			}
			adv := v.Index.Select("linux-amd64", nil)
			if adv.Latest == nil {
				t.Fatalf("linux-amd64 没有可安装的镜像: %+v", v.Index.Releases)
			}
			a := adv.Latest.ToArtifact()
			if a.Arch != "x86_64" || a.Kernel.URL == "" || a.Rootfs.URL == "" {
				t.Fatalf("镜像描述不对: %+v", a)
			}
			if file == "stable.json" {
				const prefix = "https://github.com/llm-net/llm-gate-vm-image/releases/download/"
				for _, rel := range v.Index.Releases {
					if !strings.HasPrefix(rel.Kernel.ArtifactURL, prefix) || !strings.HasPrefix(rel.Rootfs.ArtifactURL, prefix) {
						t.Fatal("旧固件校验整份清单，每条都必须使用原仓的制品地址")
					}
				}
			}
		})
	}
}
