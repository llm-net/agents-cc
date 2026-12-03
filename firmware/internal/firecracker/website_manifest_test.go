package firecracker_test

import (
	"os"
	"testing"

	"github.com/llm-net/llm-gate/firmware/internal/cloudflared"
	"github.com/llm-net/llm-gate/firmware/internal/firecracker"
	"github.com/llm-net/llm-gate/firmware/internal/sitefiles"
)

var websiteManifest = []string{"updates", "components", "firecracker", "stable.json"}

// TestWebsiteManifestVerifies 钉住官网伺服的那份 Firecracker 清单：用固件内嵌公钥能验签、逐条过
// 策略校验——改了清单没重签，这里先红。
func TestWebsiteManifestVerifies(t *testing.T) {
	raw := sitefiles.Read(t, websiteManifest...)
	sig, err := os.ReadFile(sitefiles.Path(websiteManifest...) + ".sig")
	if err != nil {
		t.Fatal("官网清单缺签名文件 stable.json.sig")
	}
	v, err := firecracker.ParseIndex(raw, sig, cloudflared.TrustedKeys())
	if err != nil {
		t.Fatalf("官网清单验签/校验失败: %v", err)
	}
	adv := v.Index.Select("linux-amd64", "")
	if adv.Latest == nil || adv.Latest.Version != "1.17.0" {
		t.Fatalf("linux-amd64 没有可安装的 1.17.0: %+v", v.Index.Releases)
	}
	a := adv.Latest.ToArtifact()
	if a.Arch != "x86_64" || a.URL != firecracker.OfficialURL("1.17.0", "x86_64") ||
		a.Firecracker.Size <= 0 || a.Jailer.Size <= 0 || a.Size <= a.Firecracker.Size {
		t.Fatalf("整包描述不对: %+v", a)
	}
}
