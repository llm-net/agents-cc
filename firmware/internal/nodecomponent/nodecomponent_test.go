package nodecomponent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/llm-net/llm-gate/firmware/internal/cloudflared"
	"github.com/llm-net/llm-gate/firmware/internal/firecracker"
	"github.com/llm-net/llm-gate/firmware/internal/officialsite"
	"github.com/llm-net/llm-gate/firmware/internal/sitefiles"
	"github.com/llm-net/llm-gate/firmware/internal/store"
	"github.com/llm-net/llm-gate/firmware/internal/vmd"
	"github.com/llm-net/llm-gate/firmware/internal/vmimage"
)

var _ Settings = (*store.Store)(nil)

const (
	sumA = "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"
	sumB = "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2"
	sumC = "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3"
	sumD = "d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4"
)

// ---- 夹具 ----

type memSettings struct {
	mu      sync.Mutex
	m       map[string]string
	failSet error
	writes  int
}

func newMemSettings() *memSettings { return &memSettings{m: map[string]string{}} }

func (s *memSettings) GetSetting(_ context.Context, key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[key], nil
}

func (s *memSettings) SetSettingsAtomic(_ context.Context, plain, sealed map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failSet != nil {
		return s.failSet
	}
	if len(sealed) != 0 {
		return errors.New("清单是公开物，不应走密封写入")
	}
	for k, v := range plain {
		s.m[k] = v
	}
	s.writes++
	return nil
}

type signer struct {
	keys map[string]ed25519.PublicKey
	priv ed25519.PrivateKey
}

func newSigner(t *testing.T) signer {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return signer{keys: map[string]ed25519.PublicKey{"test-key": pub}, priv: priv}
}

func (s signer) sign(t *testing.T, raw []byte) []byte {
	t.Helper()
	sig, err := json.Marshal(map[string]string{
		"schema": "llmgate.component-signature/v1", "keyId": "test-key", "algorithm": "ed25519",
		"signature": base64.StdEncoding.EncodeToString(ed25519.Sign(s.priv, raw)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

func fcManifest(t *testing.T, revision int64, note string) []byte {
	t.Helper()
	v := "1.17.0"
	idx := firecracker.Index{Schema: firecracker.IndexSchema, Component: firecracker.ComponentName, Channel: "stable",
		Revision: revision, UpdatedAt: "2026-09-29T00:00:00Z", Releases: []firecracker.Release{{
			Version: v, Platform: "linux-amd64", ArtifactURL: firecracker.OfficialURL(v, "x86_64"),
			ArtifactSHA256: sumA, SizeBytes: 1000, Packaging: firecracker.Packaging,
			Firecracker: firecracker.File{Path: "release-v1.17.0-x86_64/firecracker-v1.17.0-x86_64", SizeBytes: 600, SHA256: sumB},
			Jailer:      firecracker.File{Path: "release-v1.17.0-x86_64/jailer-v1.17.0-x86_64", SizeBytes: 300, SHA256: sumC},
			License:     firecracker.License, MinComponentManager: 1, AllowInstall: true, AllowUpdate: true, Note: note,
		}}}
	raw, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func imgManifest(t *testing.T, revision int64) []byte {
	t.Helper()
	v := "2610011200-abcd"
	part := func(u, gz, rawSum string) vmimage.Part {
		return vmimage.Part{ArtifactURL: u, ArtifactSHA256: gz, SizeBytes: 100, UnpackedSHA256: rawSum,
			UnpackedSizeBytes: 400, License: "GPL-2.0", SourceURL: "https://example.com/src"}
	}
	idx := vmimage.Index{Schema: vmimage.IndexSchema, Component: vmimage.ComponentName, Channel: "stable",
		Revision: revision, UpdatedAt: "2026-10-01T00:00:00Z", Releases: []vmimage.Release{{
			Version: v, Platform: "linux-amd64", Packaging: vmimage.Packaging,
			Kernel:              part(vmimage.KernelURL(v, "x86_64"), sumA, sumB),
			Rootfs:              part(vmimage.RootfsURL(v, "x86_64"), sumC, sumD),
			MinComponentManager: 1, AllowInstall: true, AllowUpdate: true,
		}}}
	raw, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

type fakeSite struct {
	index, sig []byte
	indexErr   error
	payload    []byte
	gotURL     string
	gotPolicy  officialsite.ArtifactPolicy
	component  string
}

func (f *fakeSite) FetchComponentIndex(_ context.Context, component string) ([]byte, []byte, error) {
	f.component = component
	return f.index, f.sig, f.indexErr
}

func (f *fakeSite) FetchComponentArtifact(_ context.Context, u string, pol officialsite.ArtifactPolicy, w io.Writer) (string, int64, error) {
	f.gotURL, f.gotPolicy = u, pol
	if int64(len(f.payload)) > pol.MaxBytes {
		return "", 0, errors.New("组件制品超过上限")
	}
	n, err := w.Write(f.payload)
	sum := sha256.Sum256(f.payload)
	return hex.EncodeToString(sum[:]), int64(n), err
}

func newManager(t *testing.T, st Settings, site Website, keys map[string]ed25519.PublicKey) *Manager {
	t.Helper()
	opt := Options{Settings: st, Keys: keys, Now: func() time.Time { return time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC) }}
	if site != nil {
		opt.Website = site
	}
	return New(opt)
}

// ---- 接受与防回退 ----

func TestImportAndLoad(t *testing.T) {
	sg := newSigner(t)
	st := newMemSettings()
	m := newManager(t, st, nil, sg.keys)
	ctx := context.Background()

	if v, s, err := m.Firecracker(ctx); err != nil || v != nil || s != nil {
		t.Fatalf("还没有清单时应全 nil: %v %v %v", v, s, err)
	}
	raw := fcManifest(t, 3, "")
	status, err := m.Import(ctx, raw, sg.sign(t, raw))
	if err != nil {
		t.Fatal(err)
	}
	if status.Component != Firecracker || status.Revision != 3 || status.Source != SourceUpload || status.KeyID != "test-key" ||
		status.Releases != 1 || status.UpdatedAt != "2026-09-29T00:00:00Z" {
		t.Fatalf("状态不对: %+v", status)
	}
	v, s, err := m.Firecracker(ctx)
	if err != nil || v == nil || s == nil {
		t.Fatalf("应读回已接受的清单: %v %v %v", v, s, err)
	}
	if !bytes.Equal(v.Raw, raw) || s.Revision != 3 || s.Source != SourceUpload || !s.AcceptedAt.Equal(status.AcceptedAt) {
		t.Fatalf("读回的清单或状态不对: %+v", s)
	}
	adv := v.Index.Select("linux-amd64", "")
	if adv.Latest == nil || adv.Latest.ToArtifact().Firecracker.SHA256 != sumB {
		t.Fatalf("应能从读回的清单取条目: %+v", adv)
	}
	// 另一个组件互不影响。
	if v, _, _ := m.VMImage(ctx); v != nil {
		t.Fatal("VM 镜像清单不应存在")
	}
	img := imgManifest(t, 1)
	if st, err := m.Import(ctx, img, sg.sign(t, img)); err != nil || st.Component != VMImage {
		t.Fatalf("VM 镜像清单导入: %+v %v", st, err)
	}
	iv, _, err := m.VMImage(ctx)
	if err != nil || iv == nil || iv.Index.Releases[0].ToArtifact().Rootfs.GzSHA256 != sumC {
		t.Fatalf("VM 镜像清单读回: %v %v", iv, err)
	}
	all, err := m.Statuses(ctx)
	if err != nil || len(all) != 2 || all[0].Component != Firecracker || all[1].Component != VMImage {
		t.Fatalf("Statuses 不对: %+v %v", all, err)
	}
	// 键名形状（运维排查与备份都按它找）。
	if st.m["node_component.vm_image.manifest_revision"] != "1" || st.m["node_component.firecracker.manifest_revision"] != "3" {
		t.Fatalf("settings 键不对: %v", keys(st.m))
	}
}

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestAntiRollback(t *testing.T) {
	sg := newSigner(t)
	st := newMemSettings()
	m := newManager(t, st, nil, sg.keys)
	ctx := context.Background()

	r5 := fcManifest(t, 5, "")
	if _, err := m.Import(ctx, r5, sg.sign(t, r5)); err != nil {
		t.Fatal(err)
	}
	// 同 revision 同内容：重复导入放行。
	if _, err := m.Import(ctx, r5, sg.sign(t, r5)); err != nil {
		t.Fatalf("同内容重复导入应放行: %v", err)
	}
	// 同 revision 换内容：拒绝。
	r5b := fcManifest(t, 5, "改过的说明")
	if _, err := m.Import(ctx, r5b, sg.sign(t, r5b)); !errors.Is(err, ErrManifestStale) || !IsRejected(err) {
		t.Fatalf("同 revision 换内容应拒绝: %v", err)
	}
	// revision 回退：拒绝。
	r4 := fcManifest(t, 4, "")
	if _, err := m.Import(ctx, r4, sg.sign(t, r4)); !errors.Is(err, ErrManifestStale) {
		t.Fatalf("revision 回退应拒绝: %v", err)
	}
	// 更高 revision：放行。
	r6 := fcManifest(t, 6, "改过的说明")
	if s, err := m.Import(ctx, r6, sg.sign(t, r6)); err != nil || s.Revision != 6 {
		t.Fatalf("更高 revision 应放行: %+v %v", s, err)
	}
	// 被拒的导入不改已存状态。
	if v, _, _ := m.Firecracker(ctx); v == nil || v.Index.Revision != 6 {
		t.Fatalf("已存清单应是 revision 6: %+v", v)
	}
	// 防回退按组件分开：VM 镜像 revision 1 照常接受。
	img := imgManifest(t, 1)
	if _, err := m.Import(ctx, img, sg.sign(t, img)); err != nil {
		t.Fatalf("另一组件的 revision 独立: %v", err)
	}
}

func TestAcceptRejects(t *testing.T) {
	sg := newSigner(t)
	st := newMemSettings()
	m := newManager(t, st, nil, sg.keys)
	ctx := context.Background()
	raw := fcManifest(t, 1, "")

	cases := map[string]func() error{
		"坏签名": func() error {
			_, err := m.Import(ctx, raw, sg.sign(t, []byte("别的内容")))
			return err
		},
		"别的签名密钥": func() error {
			other := newSigner(t)
			_, err := m.Import(ctx, raw, other.sign(t, raw))
			return err
		},
		"板上组件清单": func() error {
			cf := []byte(`{"schema":"llmgate.component-index/v1","component":"cloudflared","channel":"stable","revision":1,"releases":[]}`)
			_, err := m.Import(ctx, cf, sg.sign(t, cf))
			return err
		},
		"不是 JSON": func() error {
			_, err := m.Import(ctx, []byte("<html>"), nil)
			return err
		},
		"组件名与清单不符": func() error {
			_, err := m.Accept(ctx, VMImage, raw, sg.sign(t, raw), SourceUpload)
			return err
		},
		"非 UTF-8": func() error {
			bad := append(append([]byte{}, raw[:len(raw)-1]...), 0xff, '}')
			_, err := m.Accept(ctx, Firecracker, bad, sg.sign(t, bad), SourceUpload)
			return err
		},
	}
	for name, run := range cases {
		err := run()
		if err == nil || !IsRejected(err) {
			t.Errorf("%s: 应作为清单被拒，得到 %v", name, err)
		}
	}
	if st.writes != 0 {
		t.Fatalf("被拒的清单不应写 settings: %d 次", st.writes)
	}
	if _, err := m.Accept(ctx, Firecracker, raw, sg.sign(t, raw), "somewhere"); err == nil {
		t.Fatal("未知来源应报错")
	}
	// settings 写失败：原样返回、不算被拒。
	st.failSet = errors.New("disk full")
	if _, err := m.Import(ctx, raw, sg.sign(t, raw)); err == nil || IsRejected(err) {
		t.Fatalf("写库失败应原样返回: %v", err)
	}
}

func TestLoadAfterKeyRotation(t *testing.T) {
	sg := newSigner(t)
	st := newMemSettings()
	ctx := context.Background()
	raw := fcManifest(t, 7, "")
	if _, err := newManager(t, st, nil, sg.keys).Import(ctx, raw, sg.sign(t, raw)); err != nil {
		t.Fatal(err)
	}
	// 换了信任表（旧键被吊销）：已存清单验不过，按没有处理……
	other := newSigner(t)
	m := newManager(t, st, nil, other.keys)
	if v, s, err := m.Firecracker(ctx); err != nil || v != nil || s != nil {
		t.Fatalf("验不过的已存清单应按没有处理: %v %v %v", v, s, err)
	}
	// ……但它的 revision 仍参与防回退。
	r6 := fcManifest(t, 6, "")
	if _, err := m.Import(ctx, r6, other.sign(t, r6)); !errors.Is(err, ErrManifestStale) {
		t.Fatalf("旧 revision 仍应防回退: %v", err)
	}
	// 同内容用新键重签：同 revision 同摘要，放行。
	if _, err := m.Import(ctx, raw, other.sign(t, raw)); err != nil {
		t.Fatalf("同内容重签应放行: %v", err)
	}
}

func TestCheckOnline(t *testing.T) {
	sg := newSigner(t)
	ctx := context.Background()
	raw := imgManifest(t, 2)
	site := &fakeSite{index: raw, sig: sg.sign(t, raw)}
	m := newManager(t, newMemSettings(), site, sg.keys)
	s, err := m.Check(ctx, VMImage)
	if err != nil || s.Source != SourceWebsite || s.Revision != 2 || site.component != "vm-image" {
		t.Fatalf("在线检查: %+v %v（取的组件 %q）", s, err, site.component)
	}
	// 官网返回的是另一个组件的清单：拒绝。
	if _, err := m.Check(ctx, Firecracker); !IsRejected(err) {
		t.Fatalf("官网给错组件应拒绝: %v", err)
	}
	// 清单本身 404：官网还没有发布这一组件，不算官网故障。
	site.indexErr = &officialsite.HTTPError{Status: 404, Path: "/updates/components/vm-image/stable-v2.json"}
	if _, err := m.Check(ctx, VMImage); !errors.Is(err, ErrNotPublished) || IsRejected(err) {
		t.Fatalf("清单 404 应答 ErrNotPublished: %v", err)
	}
	// 签名 404、其他状态码：官网故障原样返回。
	for _, he := range []*officialsite.HTTPError{
		{Status: 404, Path: "/updates/components/vm-image/stable-v2.json.sig"},
		{Status: 503, Path: "/updates/components/vm-image/stable-v2.json"},
	} {
		site.indexErr = he
		if _, err := m.Check(ctx, VMImage); err == nil || errors.Is(err, ErrNotPublished) || IsRejected(err) {
			t.Fatalf("官网故障应原样返回（%+v）: %v", he, err)
		}
	}
	if _, err := m.Check(ctx, "cloudflared"); !errors.Is(err, ErrNotNodeComponent) {
		t.Fatalf("板上组件不走这里: %v", err)
	}
	if _, err := newManager(t, newMemSettings(), nil, sg.keys).Check(ctx, VMImage); !errors.Is(err, ErrNoWebsite) {
		t.Fatalf("没有官网客户端: %v", err)
	}
}

// ---- 制品直下 ----

func TestStreamFirecracker(t *testing.T) {
	payload := bytes.Repeat([]byte("fc"), 500)
	sum := sha256.Sum256(payload)
	a := vmd.FirecrackerArtifact{Version: "1.17.0", Arch: "x86_64", URL: firecracker.OfficialURL("1.17.0", "x86_64"),
		Size: int64(len(payload)), SHA256: hex.EncodeToString(sum[:])}
	site := &fakeSite{payload: payload}
	m := newManager(t, newMemSettings(), site, nil)
	ctx := context.Background()

	var out bytes.Buffer
	if err := m.StreamFirecracker(ctx, a, &out); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), payload) || site.gotURL != a.URL || site.gotPolicy.MaxBytes != a.Size {
		t.Fatalf("下载参数或内容不对: url=%s pol=%+v", site.gotURL, site.gotPolicy)
	}
	if strings.Join(site.gotPolicy.AllowedHosts, ",") != strings.Join(artifactHosts, ",") {
		t.Fatalf("允许主机不对: %v", site.gotPolicy.AllowedHosts)
	}
	bad := a
	bad.SHA256 = sumA
	if err := m.StreamFirecracker(ctx, bad, io.Discard); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("摘要不符应报错: %v", err)
	}
	short := a
	short.Size = a.Size + 1
	if err := m.StreamFirecracker(ctx, short, io.Discard); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("长度不符应报错: %v", err)
	}
	fork := a
	fork.URL = "https://github.com/evil/firecracker/releases/download/v1.17.0/firecracker-v1.17.0-x86_64.tgz"
	if err := m.StreamFirecracker(ctx, fork, io.Discard); !errors.Is(err, ErrArtifactNotListed) {
		t.Fatalf("非官方地址应拒绝: %v", err)
	}
	if err := newManager(t, newMemSettings(), nil, nil).StreamFirecracker(ctx, a, io.Discard); !errors.Is(err, ErrNoWebsite) {
		t.Fatalf("没有官网客户端: %v", err)
	}
}

func TestStreamImagePart(t *testing.T) {
	payload := []byte("gzip bytes")
	sum := sha256.Sum256(payload)
	v := "2610011200-abcd"
	a := vmd.ImageArtifact{Version: v, Arch: "x86_64",
		Kernel: vmd.ImagePart{URL: vmimage.KernelURL(v, "x86_64"), GzSize: int64(len(payload)), GzSHA256: hex.EncodeToString(sum[:]), Size: 1, SHA256: sumA},
		Rootfs: vmd.ImagePart{URL: vmimage.RootfsURL(v, "x86_64"), GzSize: 5, GzSHA256: sumB, Size: 1, SHA256: sumC},
	}
	site := &fakeSite{payload: payload}
	m := newManager(t, newMemSettings(), site, nil)
	ctx := context.Background()
	var out bytes.Buffer
	if err := m.StreamImagePart(ctx, a, vmd.ImagePartKernel, &out); err != nil || site.gotURL != a.Kernel.URL {
		t.Fatalf("内核部分: %v %s", err, site.gotURL)
	}
	// 缓存的旧签名清单在固件升级后仍可经设备中转。
	legacy := a
	legacy.Version = "2610061825-da9f"
	legacy.Kernel.URL = "https://github.com/llm-net/llm-gate-vm-image/releases/download/2610061825-da9f/vmlinux-2610061825-da9f-x86_64.gz"
	if err := m.StreamImagePart(ctx, legacy, vmd.ImagePartKernel, io.Discard); err != nil || site.gotURL != legacy.Kernel.URL {
		t.Fatalf("旧签名清单中的内核应从原地址中转: %v %s", err, site.gotURL)
	}
	// rootfs 声明 5 字节，官网给了 10 字节：按上限截断报错。
	if err := m.StreamImagePart(ctx, a, vmd.ImagePartRootfs, io.Discard); err == nil {
		t.Fatal("超出声明长度应报错")
	}
	swapped := a
	swapped.Kernel.URL = a.Rootfs.URL
	if err := m.StreamImagePart(ctx, swapped, vmd.ImagePartKernel, io.Discard); !errors.Is(err, ErrArtifactNotListed) {
		t.Fatalf("地址与部分不符应拒绝: %v", err)
	}
	if err := m.StreamImagePart(ctx, a, "initrd", io.Discard); err == nil {
		t.Fatal("未知部分应报错")
	}
}

func TestVerifier(t *testing.T) {
	payload := []byte("firecracker tgz")
	sum := sha256.Sum256(payload)
	v := NewVerifier(int64(len(payload)), hex.EncodeToString(sum[:]))
	io.Copy(v, bytes.NewReader(payload))
	if err := v.Check(); err != nil {
		t.Fatal(err)
	}
	v = NewVerifier(int64(len(payload))-1, hex.EncodeToString(sum[:]))
	if _, err := io.Copy(v, bytes.NewReader(payload)); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("超长写入应立即报错: %v", err)
	}
	if err := v.Check(); !errors.Is(err, ErrDigestMismatch) {
		t.Fatal("超长后 Check 也应失败")
	}
	v = NewVerifier(int64(len(payload)), sumA)
	v.Write(payload)
	if err := v.Check(); !errors.Is(err, ErrDigestMismatch) {
		t.Fatal("摘要不符应失败")
	}
}

func TestNodePlatform(t *testing.T) {
	for arch, want := range map[string]string{"x86_64": "linux-amd64", "amd64": "linux-amd64", "aarch64": "linux-arm64"} {
		if got, err := NodePlatform(arch); err != nil || got != want {
			t.Errorf("%s → %s %v", arch, got, err)
		}
	}
	if _, err := NodePlatform("riscv64"); err == nil {
		t.Error("不支持的架构应报错")
	}
}

// ---- 与真实 store、官网清单的端到端 ----

// TestRealStoreRoundTrip 用真实 SQLite store 走一遍：原始字节经 settings 表原样读回、能再次验签；
// 官网的 Firecracker 清单用固件内嵌公钥接受。
func TestRealStoreRoundTrip(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()

	raw := sitefiles.Read(t, "updates", "components", "firecracker", "stable.json")
	sig, err := os.ReadFile(sitefiles.Path("updates", "components", "firecracker", "stable.json.sig"))
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	m := New(Options{Settings: st, Keys: cloudflared.TrustedKeys(), Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	s, err := m.Import(ctx, raw, sig)
	if err != nil {
		t.Fatal(err)
	}
	if s.Component != Firecracker || s.KeyID != "llmgate-components-2026-09" {
		t.Fatalf("状态不对: %+v", s)
	}
	v, _, err := New(Options{Settings: st}).Firecracker(ctx)
	if err != nil || v == nil || !bytes.Equal(v.Raw, raw) || !bytes.Equal(v.Sig, sig) {
		t.Fatalf("经 store 读回的字节应与原文一致: %v", err)
	}
	art := v.Index.Select("linux-amd64", "").Latest.ToArtifact()
	if art.Version != "1.17.0" || art.Arch != "x86_64" {
		t.Fatalf("条目不对: %+v", art)
	}
	// 日志不带清单正文。
	if strings.Contains(logs.String(), "artifactSha256") || strings.Contains(logs.String(), art.SHA256) {
		t.Fatalf("日志不应含清单正文: %s", logs.String())
	}
}

func TestReleasePickers(t *testing.T) {
	sg := newSigner(t)
	m := newManager(t, newMemSettings(), nil, sg.keys)
	ctx := context.Background()
	if _, err := m.FirecrackerRelease(ctx, "linux-amd64", ""); !errors.Is(err, ErrNoManifest) {
		t.Fatalf("没有清单: %v", err)
	}
	if _, err := m.ImageRelease(ctx, "linux-amd64", ""); !errors.Is(err, ErrNoManifest) {
		t.Fatalf("没有清单: %v", err)
	}

	mk := func(v string, blocked bool, minMgr int) firecracker.Release {
		return firecracker.Release{Version: v, Platform: "linux-amd64", ArtifactURL: firecracker.OfficialURL(v, "x86_64"),
			ArtifactSHA256: sumA, SizeBytes: 1000, Packaging: firecracker.Packaging,
			Firecracker: firecracker.File{Path: "release-v" + v + "-x86_64/firecracker-v" + v + "-x86_64", SizeBytes: 600, SHA256: sumB},
			Jailer:      firecracker.File{Path: "release-v" + v + "-x86_64/jailer-v" + v + "-x86_64", SizeBytes: 300, SHA256: sumC},
			License:     firecracker.License, MinComponentManager: minMgr, AllowInstall: true, AllowUpdate: true, Blocked: blocked}
	}
	idx := firecracker.Index{Schema: firecracker.IndexSchema, Component: firecracker.ComponentName, Channel: "stable", Revision: 1,
		Releases: []firecracker.Release{mk("1.9.0", false, 1), mk("1.17.0", false, 1), mk("1.18.0", true, 1), mk("1.19.0", false, 99)}}
	raw, _ := json.Marshal(idx)
	if _, err := m.Import(ctx, raw, sg.sign(t, raw)); err != nil {
		t.Fatal(err)
	}
	if rel, err := m.FirecrackerRelease(ctx, "linux-amd64", ""); err != nil || rel.Version != "1.17.0" {
		t.Fatalf("缺省应取可选装的最新版本 1.17.0: %+v %v", rel, err)
	}
	if rel, err := m.FirecrackerRelease(ctx, "linux-amd64", "1.9.0"); err != nil || rel.ToArtifact().Version != "1.9.0" {
		t.Fatalf("指定旧版本: %+v %v", rel, err)
	}
	for version, want := range map[string]error{"1.18.0": ErrReleaseBlocked, "1.19.0": ErrNeedsFirmware, "1.20.0": ErrReleaseNotListed} {
		if _, err := m.FirecrackerRelease(ctx, "linux-amd64", version); !errors.Is(err, want) {
			t.Errorf("%s: 应报 %v，得到 %v", version, want, err)
		}
	}
	if _, err := m.FirecrackerRelease(ctx, "linux-arm64", ""); !errors.Is(err, ErrReleaseNotListed) {
		t.Fatalf("别的平台没有条目: %v", err)
	}
	v, _, _ := m.Firecracker(ctx)
	var got []string
	for _, r := range v.Index.Available("linux-amd64") {
		got = append(got, r.Version)
	}
	if strings.Join(got, ",") != "1.17.0,1.9.0" {
		t.Fatalf("Available 应去掉阻断与要新固件的、新的在前: %v", got)
	}

	img := imgManifest(t, 1)
	if _, err := m.Import(ctx, img, sg.sign(t, img)); err != nil {
		t.Fatal(err)
	}
	rel, err := m.ImageRelease(ctx, "linux-amd64", "")
	if err != nil || rel.Version != "2610011200-abcd" || rel.ToArtifact().Kernel.GzSHA256 != sumA {
		t.Fatalf("镜像缺省条目: %+v %v", rel, err)
	}
	if _, err := m.ImageRelease(ctx, "linux-amd64", "2610011300-abcd"); !errors.Is(err, ErrReleaseNotListed) {
		t.Fatalf("不在清单的镜像版本: %v", err)
	}
}
