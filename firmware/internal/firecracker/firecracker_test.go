package firecracker

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const (
	sumA = "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"
	sumB = "2222222222222222222222222222222222222222222222222222222222222222"
	sumC = "3333333333333333333333333333333333333333333333333333333333333333"
)

func testKeys(t *testing.T) (map[string]ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]ed25519.PublicKey{"test-key": pub}, priv
}

func signRaw(t *testing.T, priv ed25519.PrivateKey, keyID string, raw []byte) []byte {
	t.Helper()
	sig, err := json.Marshal(signatureFile{Schema: SignatureSchema, KeyID: keyID, Algorithm: "ed25519",
		Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, raw))})
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

func release(version string) Release {
	return Release{
		Version:        version,
		Platform:       "linux-amd64",
		ArtifactURL:    OfficialURL(version, "x86_64"),
		ArtifactSHA256: sumA,
		SizeBytes:      7464385,
		Packaging:      "tar.gz",
		Firecracker: File{Path: "release-v" + version + "-x86_64/firecracker-v" + version + "-x86_64",
			SizeBytes: 3676680, SHA256: sumB},
		Jailer: File{Path: "release-v" + version + "-x86_64/jailer-v" + version + "-x86_64",
			SizeBytes: 2243000, SHA256: sumC},
		License:             "Apache-2.0",
		SourceURL:           "https://github.com/firecracker-microvm/firecracker/tree/v" + version,
		MinComponentManager: 1,
		AllowInstall:        true,
		AllowUpdate:         true,
	}
}

func index(rels ...Release) Index {
	return Index{Schema: IndexSchema, Component: ComponentName, Channel: "stable", Revision: 1,
		UpdatedAt: "2026-09-29T00:00:00Z", Releases: rels}
}

func marshal(t *testing.T, idx Index) []byte {
	t.Helper()
	raw, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestParseIndexAcceptsOfficialEntry(t *testing.T) {
	keys, priv := testKeys(t)
	raw := marshal(t, index(release("1.17.0")))
	v, err := ParseIndex(raw, signRaw(t, priv, "test-key", raw), keys)
	if err != nil {
		t.Fatal(err)
	}
	if v.KeyID != "test-key" || len(v.SHA256) != 64 || string(v.Raw) != string(raw) {
		t.Fatalf("验签结果不对: %+v", v)
	}
	a := v.Index.Releases[0].ToArtifact()
	if a.Version != "1.17.0" || a.Arch != "x86_64" || a.Size != 7464385 || a.SHA256 != sumA ||
		a.URL != "https://github.com/firecracker-microvm/firecracker/releases/download/v1.17.0/firecracker-v1.17.0-x86_64.tgz" {
		t.Fatalf("整包描述不对: %+v", a)
	}
	if a.Firecracker.Path != "release-v1.17.0-x86_64/firecracker-v1.17.0-x86_64" || a.Firecracker.Size != 3676680 || a.Firecracker.SHA256 != sumB {
		t.Fatalf("firecracker 文件描述不对: %+v", a.Firecracker)
	}
	if a.Jailer.Path != "release-v1.17.0-x86_64/jailer-v1.17.0-x86_64" || a.Jailer.Size != 2243000 || a.Jailer.SHA256 != sumC {
		t.Fatalf("jailer 文件描述不对: %+v", a.Jailer)
	}
}

func TestParseIndexSignature(t *testing.T) {
	keys, priv := testKeys(t)
	raw := marshal(t, index(release("1.17.0")))
	sig := signRaw(t, priv, "test-key", raw)

	var me *ManifestError
	// 改一个字节即验签失败。
	tampered := []byte(strings.Replace(string(raw), "7464385", "7464386", 1))
	if _, err := ParseIndex(tampered, sig, keys); !errors.As(err, &me) || !strings.Contains(err.Error(), "签名校验失败") {
		t.Fatalf("篡改后应验签失败: %v", err)
	}
	// 不认识的 keyId。
	if _, err := ParseIndex(raw, signRaw(t, priv, "other", raw), keys); err == nil || !strings.Contains(err.Error(), "信任表") {
		t.Fatalf("未知密钥应拒绝: %v", err)
	}
	// 空信任表。
	if _, err := ParseIndex(raw, sig, nil); err == nil {
		t.Fatal("空信任表应拒绝")
	}
	// 签名文件形态。
	bad, _ := json.Marshal(signatureFile{Schema: "x", KeyID: "test-key", Algorithm: "ed25519", Signature: "AA=="})
	if _, err := ParseIndex(raw, bad, keys); err == nil || !strings.Contains(err.Error(), "形态") {
		t.Fatalf("签名 schema 不符应拒绝: %v", err)
	}
	if _, err := ParseIndex(raw, []byte("not json"), keys); err == nil {
		t.Fatal("签名文件不是 JSON 应拒绝")
	}
}

func TestParseIndexRejectsPolicyViolations(t *testing.T) {
	keys, priv := testKeys(t)
	cases := map[string]func(*Index){
		"schema":         func(i *Index) { i.Schema = "llmgate.component-index/v2" },
		"component":      func(i *Index) { i.Component = "cloudflared" },
		"channel":        func(i *Index) { i.Channel = "beta" },
		"revision":       func(i *Index) { i.Revision = 0 },
		"duplicate":      func(i *Index) { i.Releases = append(i.Releases, i.Releases[0]) },
		"version v":      func(i *Index) { i.Releases[0].Version = "v1.17.0" },
		"version short":  func(i *Index) { i.Releases[0].Version = "1.17" },
		"platform arm64": func(i *Index) { i.Releases[0].Platform = "linux-arm64" },
		"platform empty": func(i *Index) { i.Releases[0].Platform = "" },
		"url latest": func(i *Index) {
			i.Releases[0].ArtifactURL = "https://github.com/firecracker-microvm/firecracker/releases/latest/download/firecracker-v1.17.0-x86_64.tgz"
		},
		"url fork": func(i *Index) {
			i.Releases[0].ArtifactURL = "https://github.com/evil/firecracker/releases/download/v1.17.0/firecracker-v1.17.0-x86_64.tgz"
		},
		"url http": func(i *Index) {
			i.Releases[0].ArtifactURL = "http://github.com/firecracker-microvm/firecracker/releases/download/v1.17.0/firecracker-v1.17.0-x86_64.tgz"
		},
		"url query":      func(i *Index) { i.Releases[0].ArtifactURL += "?x=1" },
		"url other ver":  func(i *Index) { i.Releases[0].ArtifactURL = OfficialURL("1.16.0", "x86_64") },
		"url other arch": func(i *Index) { i.Releases[0].ArtifactURL = OfficialURL("1.17.0", "aarch64") },
		"url debug asset": func(i *Index) {
			i.Releases[0].ArtifactURL = strings.TrimSuffix(OfficialURL("1.17.0", "x86_64"), ".tgz") + ".tgz.sha256.txt"
		},
		"sha upper":      func(i *Index) { i.Releases[0].ArtifactSHA256 = strings.ToUpper(sumA) },
		"sha short":      func(i *Index) { i.Releases[0].ArtifactSHA256 = sumA[:63] },
		"size zero":      func(i *Index) { i.Releases[0].SizeBytes = 0 },
		"size huge":      func(i *Index) { i.Releases[0].SizeBytes = MaxArtifactBytes + 1 },
		"packaging":      func(i *Index) { i.Releases[0].Packaging = "gzip" },
		"fc path":        func(i *Index) { i.Releases[0].Firecracker.Path = "./release-v1.17.0-x86_64/firecracker-v1.17.0-x86_64" },
		"fc path escape": func(i *Index) { i.Releases[0].Firecracker.Path = "../firecracker" },
		"fc as jailer":   func(i *Index) { i.Releases[0].Firecracker.Path = i.Releases[0].Jailer.Path },
		"jailer path":    func(i *Index) { i.Releases[0].Jailer.Path = "release-v1.17.0-x86_64/jailer-v1.17.0-x86_64.debug" },
		"fc sha":         func(i *Index) { i.Releases[0].Firecracker.SHA256 = "" },
		"jailer sha":     func(i *Index) { i.Releases[0].Jailer.SHA256 = "zz" + sumC[2:] },
		"fc size":        func(i *Index) { i.Releases[0].Firecracker.SizeBytes = 0 },
		"jailer size":    func(i *Index) { i.Releases[0].Jailer.SizeBytes = MaxFileBytes + 1 },
		"license":        func(i *Index) { i.Releases[0].License = "MIT" },
		"min manager":    func(i *Index) { i.Releases[0].MinComponentManager = 0 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			idx := index(release("1.17.0"))
			mutate(&idx)
			raw := marshal(t, idx)
			_, err := ParseIndex(raw, signRaw(t, priv, "test-key", raw), keys)
			var me *ManifestError
			if !errors.As(err, &me) {
				t.Fatalf("应被策略拒绝，得到 %v", err)
			}
		})
	}
}

func TestParseIndexRejectsUnknownFieldsAndTrailing(t *testing.T) {
	keys, priv := testKeys(t)
	raw := marshal(t, index(release("1.17.0")))
	extra := []byte(strings.Replace(string(raw), `"blocked": false`, `"blocked": false, "mirror": "https://evil.example/fc.tgz"`, 1))
	if _, err := ParseIndex(extra, signRaw(t, priv, "test-key", extra), keys); err == nil || !strings.Contains(err.Error(), "未知字段") {
		t.Fatalf("未知字段应拒绝: %v", err)
	}
	trailing := append(append([]byte{}, raw...), []byte(`{"x":1}`)...)
	if _, err := ParseIndex(trailing, signRaw(t, priv, "test-key", trailing), keys); err == nil {
		t.Fatal("末尾多余内容应拒绝")
	}
}

func TestSelect(t *testing.T) {
	old := release("1.16.0")
	cur := release("1.17.0")
	blocked := release("1.18.0")
	blocked.Blocked = true
	future := release("1.19.0")
	future.MinComponentManager = ComponentManagerVersion + 1
	idx := index(old, cur, blocked, future)

	adv := idx.Select("linux-amd64", "")
	if adv.Latest == nil || adv.Latest.Version != "1.17.0" || adv.Newest.Version != "1.19.0" || adv.NeedsFirmware {
		t.Fatalf("首装应选 1.17.0: %+v", adv)
	}
	adv = idx.Select("linux-amd64", "1.17.0")
	if adv.Latest != nil || !adv.NeedsFirmware {
		t.Fatalf("已是最新可装版本、更高版本要新固件: %+v", adv)
	}
	adv = idx.Select("linux-amd64", "1.18.0")
	if !adv.InstalledBlocked {
		t.Fatalf("当前版本被阻断应报出: %+v", adv)
	}
	adv = idx.Select("linux-amd64", "1.16.0")
	if adv.Latest == nil || adv.Latest.Version != "1.17.0" {
		t.Fatalf("应升到 1.17.0: %+v", adv)
	}
	noUpdate := release("1.17.0")
	noUpdate.AllowUpdate = false
	idxNoUpdate := index(old, noUpdate)
	if adv := idxNoUpdate.Select("linux-amd64", "1.16.0"); adv.Latest != nil {
		t.Fatalf("allowUpdate=false 不应作为升级目标: %+v", adv)
	}
	noInstall := release("1.17.0")
	noInstall.AllowInstall = false
	idxNoInstall := index(noInstall)
	if adv := idxNoInstall.Select("linux-amd64", ""); adv.Latest != nil {
		t.Fatalf("allowInstall=false 不应首装: %+v", adv)
	}
	if adv := idx.Select("linux-arm64", ""); adv.Latest != nil || adv.Newest != nil {
		t.Fatalf("别的平台不应有条目: %+v", adv)
	}
	// 返回的是副本：改它不影响清单。
	adv = idx.Select("linux-amd64", "")
	adv.Latest.Version = "9.9.9"
	if idx.Releases[1].Version != "1.17.0" {
		t.Fatal("Select 不应返回清单内部指针")
	}
}

func TestFind(t *testing.T) {
	idx := index(release("1.16.0"), release("1.17.0"))
	r, ok := idx.Find("linux-amd64", "1.17.0")
	if !ok || r.Version != "1.17.0" {
		t.Fatalf("应找到 1.17.0: %+v", r)
	}
	if _, ok := idx.Find("linux-arm64", "1.17.0"); ok {
		t.Fatal("别的平台不应命中")
	}
	if _, ok := idx.FindByDigest("linux-amd64", sumA); !ok {
		t.Fatal("按整包摘要应命中")
	}
	if _, ok := idx.FindByDigest("linux-amd64", sumB); ok {
		t.Fatal("包内文件摘要不是整包摘要")
	}
}

func TestVersionHelpers(t *testing.T) {
	for _, v := range []string{"1.17.0", "0.0.1", "10.200.3000"} {
		if !ValidVersion(v) {
			t.Errorf("%s 应合法", v)
		}
	}
	for _, v := range []string{"", "1.17", "v1.17.0", "1.17.0-rc1", "1..0", "1.17.0.1", "1234567.0.0"} {
		if ValidVersion(v) {
			t.Errorf("%s 应不合法", v)
		}
	}
	if CompareVersion("1.9.0", "1.17.0") != -1 || CompareVersion("1.17.0", "1.17.0") != 0 || CompareVersion("2.0.0", "1.99.99") != 1 {
		t.Fatal("版本比较不对")
	}
	if arch, ok := ArchForPlatform("linux-amd64"); !ok || arch != "x86_64" {
		t.Fatal("linux-amd64 应映到 x86_64")
	}
	if _, ok := ArchForPlatform("linux-arm64"); ok {
		t.Fatal("ARM64 节点不在范围内")
	}
}
