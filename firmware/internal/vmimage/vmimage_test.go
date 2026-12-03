package vmimage

import (
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"debug/elf"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/llm-net/llm-gate/firmware/internal/vmd"
	"github.com/llm-net/llm-gate/firmware/internal/vmimage/shape"
)

const (
	sumA = "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"
	sumB = "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2"
	sumC = "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3"
	sumD = "d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4"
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
		Version:   version,
		Platform:  "linux-amd64",
		Packaging: "gzip",
		Kernel: Part{
			ArtifactURL: KernelURL(version, "x86_64"), ArtifactSHA256: sumA, SizeBytes: 12 << 20,
			UnpackedSHA256: sumB, UnpackedSizeBytes: 48 << 20,
			License: "GPL-2.0", SourceURL: "https://cdn.kernel.org/pub/linux/kernel/v6.x/linux-6.18.1.tar.xz",
		},
		Rootfs: Part{
			ArtifactURL: RootfsURL(version, "x86_64"), ArtifactSHA256: sumC, SizeBytes: 700 << 20,
			UnpackedSHA256: sumD, UnpackedSizeBytes: 4 << 30,
			License: "Ubuntu 24.04 各软件包按各自许可证", SourceURL: "https://github.com/" + ReleaseRepo + "/tree/" + version,
		},
		MinComponentManager: 1,
		AllowInstall:        true,
		AllowUpdate:         true,
	}
}

func index(rels ...Release) Index {
	return Index{Schema: IndexSchema, Component: ComponentName, Channel: "stable", Revision: 1,
		UpdatedAt: "2026-10-01T00:00:00Z", Releases: rels}
}

func marshal(t *testing.T, idx Index) []byte {
	t.Helper()
	raw, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestParseIndexAcceptsReleaseEntry(t *testing.T) {
	keys, priv := testKeys(t)
	raw := marshal(t, index(release("2610011200-abcd")))
	v, err := ParseIndex(raw, signRaw(t, priv, "test-key", raw), keys)
	if err != nil {
		t.Fatal(err)
	}
	a := v.Index.Releases[0].ToArtifact()
	want := vmd.ImageArtifact{
		Version: "2610011200-abcd",
		Arch:    "x86_64",
		Kernel: vmd.ImagePart{URL: "https://github.com/llm-net/agents-cc/releases/download/vm-image-2610011200-abcd/vmlinux-2610011200-abcd-x86_64.gz",
			GzSize: 12 << 20, GzSHA256: sumA, Size: 48 << 20, SHA256: sumB},
		Rootfs: vmd.ImagePart{URL: "https://github.com/llm-net/agents-cc/releases/download/vm-image-2610011200-abcd/rootfs-2610011200-abcd-x86_64.ext4.gz",
			GzSize: 700 << 20, GzSHA256: sumC, Size: 4 << 30, SHA256: sumD},
	}
	if a != want {
		t.Fatalf("ImageArtifact 不对:\n got %+v\nwant %+v", a, want)
	}
}

func TestParseIndexSignature(t *testing.T) {
	keys, priv := testKeys(t)
	raw := marshal(t, index(release("2610011200-abcd")))
	sig := signRaw(t, priv, "test-key", raw)
	tampered := []byte(strings.Replace(string(raw), sumA, sumB, 1))
	var me *ManifestError
	if _, err := ParseIndex(tampered, sig, keys); !errors.As(err, &me) || !strings.Contains(err.Error(), "签名校验失败") {
		t.Fatalf("篡改后应验签失败: %v", err)
	}
	if _, err := ParseIndex(raw, signRaw(t, priv, "other", raw), keys); !errors.As(err, &me) {
		t.Fatalf("未知密钥应拒绝: %v", err)
	}
	if _, err := ParseIndex(raw, sig, nil); !errors.As(err, &me) {
		t.Fatalf("空信任表应拒绝: %v", err)
	}
}

func TestParseIndexRejectsPolicyViolations(t *testing.T) {
	keys, priv := testKeys(t)
	cases := map[string]func(*Index){
		"schema":        func(i *Index) { i.Schema = "x" },
		"component":     func(i *Index) { i.Component = "firecracker" },
		"channel":       func(i *Index) { i.Channel = "beta" },
		"revision":      func(i *Index) { i.Revision = -1 },
		"duplicate":     func(i *Index) { i.Releases = append(i.Releases, i.Releases[0]) },
		"version dirty": func(i *Index) { i.Releases[0].Version = "2610011200-abcd-d" },
		"version upper": func(i *Index) { i.Releases[0].Version = "2610011200-ABCD" },
		"version v":     func(i *Index) { i.Releases[0].Version = "v2610011200-abcd" },
		"platform":      func(i *Index) { i.Releases[0].Platform = "linux-arm64" },
		"packaging":     func(i *Index) { i.Releases[0].Packaging = "zstd" },
		"kernel url repo": func(i *Index) {
			i.Releases[0].Kernel.ArtifactURL = strings.Replace(i.Releases[0].Kernel.ArtifactURL, ReleaseRepo, "llm-net/llm-gate", 1)
		},
		"unpublished legacy release": func(i *Index) {
			i.Releases[0].Kernel.ArtifactURL = "https://github.com/llm-net/llm-gate-vm-image/releases/download/2610011200-abcd/vmlinux-2610011200-abcd-x86_64.gz"
		},
		"kernel url latest": func(i *Index) {
			i.Releases[0].Kernel.ArtifactURL = "https://github.com/" + ReleaseRepo + "/releases/latest/download/vmlinux-2610011200-abcd-x86_64.gz"
		},
		"kernel url swapped": func(i *Index) { i.Releases[0].Kernel.ArtifactURL = i.Releases[0].Rootfs.ArtifactURL },
		"rootfs url ver":     func(i *Index) { i.Releases[0].Rootfs.ArtifactURL = RootfsURL("2610011100-abcd", "x86_64") },
		"rootfs url http": func(i *Index) {
			i.Releases[0].Rootfs.ArtifactURL = strings.Replace(i.Releases[0].Rootfs.ArtifactURL, "https:", "http:", 1)
		},
		"kernel sha":         func(i *Index) { i.Releases[0].Kernel.ArtifactSHA256 = strings.ToUpper(sumA) },
		"kernel raw sha":     func(i *Index) { i.Releases[0].Kernel.UnpackedSHA256 = "" },
		"rootfs sha":         func(i *Index) { i.Releases[0].Rootfs.ArtifactSHA256 = sumC[:10] },
		"kernel size":        func(i *Index) { i.Releases[0].Kernel.SizeBytes = 0 },
		"kernel raw size":    func(i *Index) { i.Releases[0].Kernel.UnpackedSizeBytes = MaxKernelBytes + 1 },
		"rootfs size":        func(i *Index) { i.Releases[0].Rootfs.SizeBytes = MaxRootfsGzBytes + 1 },
		"rootfs raw size":    func(i *Index) { i.Releases[0].Rootfs.UnpackedSizeBytes = -1 },
		"kernel license":     func(i *Index) { i.Releases[0].Kernel.License = "MIT" },
		"rootfs license":     func(i *Index) { i.Releases[0].Rootfs.License = " " },
		"kernel source":      func(i *Index) { i.Releases[0].Kernel.SourceURL = "" },
		"rootfs source http": func(i *Index) { i.Releases[0].Rootfs.SourceURL = "http://example.com/src" },
		"min manager":        func(i *Index) { i.Releases[0].MinComponentManager = 0 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			idx := index(release("2610011200-abcd"))
			mutate(&idx)
			raw := marshal(t, idx)
			_, err := ParseIndex(raw, signRaw(t, priv, "test-key", raw), keys)
			var me *ManifestError
			if !errors.As(err, &me) {
				t.Fatalf("应被策略拒绝，得到 %v", err)
			}
		})
	}
	// 未知字段（比如一条镜像地址）一律拒绝。
	raw := marshal(t, index(release("2610011200-abcd")))
	extra := []byte(strings.Replace(string(raw), `"blocked": false`, `"blocked": false, "mirror": "https://evil.example/"`, 1))
	if _, err := ParseIndex(extra, signRaw(t, priv, "test-key", extra), keys); err == nil {
		t.Fatal("未知字段应拒绝")
	}
}

func TestSelect(t *testing.T) {
	a := release("2610011200-aaaa")
	b := release("2611011200-bbbb")
	c := release("2612011200-cccc")
	c.Blocked = true
	d := release("2701011200-dddd")
	d.MinComponentManager = ComponentManagerVersion + 1
	idx := index(a, b, c, d)

	adv := idx.Select("linux-amd64", nil)
	if adv.Latest == nil || adv.Latest.Version != b.Version || adv.Newest.Version != d.Version {
		t.Fatalf("节点上没有镜像时应选 %s: %+v", b.Version, adv)
	}
	adv = idx.Select("linux-amd64", []string{a.Version})
	if adv.Latest == nil || adv.Latest.Version != b.Version {
		t.Fatalf("应升到 %s: %+v", b.Version, adv)
	}
	adv = idx.Select("linux-amd64", []string{b.Version, a.Version})
	if adv.Latest != nil || !adv.NeedsFirmware {
		t.Fatalf("已有最新可装版本、更高版本要新固件: %+v", adv)
	}
	adv = idx.Select("linux-amd64", []string{c.Version, a.Version})
	if len(adv.BlockedInstalled) != 1 || adv.BlockedInstalled[0] != c.Version {
		t.Fatalf("节点上被阻断的版本应报出: %+v", adv)
	}
	// 同一分钟的另一个构建不构成升级。
	same := release("2611011200-eeee")
	idx2 := index(same)
	if adv := idx2.Select("linux-amd64", []string{b.Version}); adv.Latest != nil {
		t.Fatalf("同一时间戳不应算更新: %+v", adv)
	}
	if adv := idx.Select("linux-arm64", nil); adv.Latest != nil || adv.Newest != nil {
		t.Fatalf("别的平台不应有条目: %+v", adv)
	}
	if r, ok := idx.Find("linux-amd64", b.Version); !ok || r.Version != b.Version {
		t.Fatal("Find 应命中")
	}
	if avail := idx.Available("linux-amd64"); len(avail) != 2 || avail[0].Version != b.Version || avail[1].Version != a.Version {
		t.Fatalf("Available 应去掉阻断与要新固件的、新的在前: %+v", avail)
	}
}

func TestVersionHelpers(t *testing.T) {
	for _, v := range []string{"2610011200-abcd", "0000000000-0000"} {
		if !ValidVersion(v) {
			t.Errorf("%s 应合法", v)
		}
	}
	for _, v := range []string{"", "2610011200", "2610011200-abcg", "2610011200-abcd-d", "261001120-abcde", "2610011200_abcd"} {
		if ValidVersion(v) {
			t.Errorf("%s 应不合法", v)
		}
	}
	if CompareVersion("2610011200-ffff", "2610011201-0000") != -1 || CompareVersion("2610011200-aaaa", "2610011200-bbbb") != 0 {
		t.Fatal("版本比较不对")
	}
	if string(Marker("2610011200-abcd")) != "lgvm1{2610011200-abcd|}lgvm1" {
		t.Fatalf("版本标记不对: %s", Marker("2610011200-abcd"))
	}
}

func gzipBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write(b)
	zw.Close()
	return buf.Bytes()
}

func hexSum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// TestVerifyPart 用一对合成的内核 / rootfs 走一遍设备侧的流式核对。
func TestVerifyPart(t *testing.T) {
	version := "2610011200-abcd"
	kernel := make([]byte, 8192)
	copy(kernel, elf.ELFMAG)
	kernel[elf.EI_CLASS], kernel[elf.EI_DATA], kernel[elf.EI_VERSION] = byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)
	binary.LittleEndian.PutUint16(kernel[16:], uint16(elf.ET_EXEC))
	binary.LittleEndian.PutUint16(kernel[18:], uint16(elf.EM_X86_64))
	rootfs := make([]byte, 64<<10)
	binary.LittleEndian.PutUint16(rootfs[1080:], 0xEF53)
	binary.LittleEndian.PutUint32(rootfs[1024+0x4C:], 1)
	binary.LittleEndian.PutUint32(rootfs[1024+0x60:], 0x40)
	binary.LittleEndian.PutUint32(rootfs[1024+0x18:], 2)
	copy(rootfs[50000:], Marker(version))

	kz, rz := gzipBytes(t, kernel), gzipBytes(t, rootfs)
	rel := release(version)
	rel.Kernel.ArtifactSHA256, rel.Kernel.SizeBytes = hexSum(kz), int64(len(kz))
	rel.Kernel.UnpackedSHA256, rel.Kernel.UnpackedSizeBytes = hexSum(kernel), int64(len(kernel))
	rel.Rootfs.ArtifactSHA256, rel.Rootfs.SizeBytes = hexSum(rz), int64(len(rz))
	rel.Rootfs.UnpackedSHA256, rel.Rootfs.UnpackedSizeBytes = hexSum(rootfs), int64(len(rootfs))

	var out bytes.Buffer
	if err := rel.VerifyPart(vmd.ImagePartKernel, bytes.NewReader(kz), &out); err != nil || !bytes.Equal(out.Bytes(), kernel) {
		t.Fatalf("内核核对失败: %v", err)
	}
	if err := rel.VerifyPart(vmd.ImagePartRootfs, bytes.NewReader(rz), nil); err != nil {
		t.Fatalf("rootfs 核对失败: %v", err)
	}
	// 两部分对调：摘要先不符。
	if err := rel.VerifyPart(vmd.ImagePartKernel, bytes.NewReader(rz), nil); !errors.Is(err, shape.ErrDigestMismatch) {
		t.Fatalf("对调应判摘要不符: %v", err)
	}
	// 别的版本的条目（摘要照抄）：标记不符。
	other := rel
	other.Version = "2610011300-abcd"
	if err := other.VerifyPart(vmd.ImagePartRootfs, bytes.NewReader(rz), nil); !errors.Is(err, shape.ErrInvalid) {
		t.Fatalf("版本标记不符应拒绝: %v", err)
	}
	if err := rel.VerifyPart("initrd", bytes.NewReader(kz), nil); err == nil {
		t.Fatal("未知部分应报错")
	}
}
