// Package firecracker 是「节点组件」firecracker 的清单策略（docs/firmware/updates.md#节点组件）：
// 官网 /updates/components/firecracker/stable.json 及其离线签名 stable.json.sig，形态同其他组件
// （llmgate.component-index/v1）、同一套组件签名密钥（公钥表在 internal/cloudflared/keys.go）。
//
// 与板上组件（cloudflared、mihomo、codex-app-server）不同，Firecracker 不装在设备上：设备只验签、
// 挑条目，把条目换成 vmd.FirecrackerArtifact 交给 Firecracker 节点上的 llmgate-vmd，由 vmd 下载或接收
// 官方整包、核对整包与包内两个文件的长度与摘要、ELF 架构与 --version 自述后装进槽位。所以本组件
// 不进 internal/updated 的 checkComponentName，设备也不落盘任何制品。
//
// 清单只能指向 Firecracker 官方 GitHub release 的整包：
//
//	https://github.com/firecracker-microvm/firecracker/releases/download/v<版本>/firecracker-v<版本>-<arch>.tgz
//
// 条目另记包内 release-v<版本>-<arch>/firecracker-v<版本>-<arch> 与 jailer-v<版本>-<arch> 的长度与
// SHA-256。平台是节点平台（linux-amd64 ↔ arch x86_64；ARM64 节点不在范围内）。
//
// 本包只依赖标准库与 internal/vmd 的接口类型；清单的接受、防回退与落库在 internal/nodecomponent。
// vmd 包不能反过来 import 本包（会成环）。
package firecracker

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/llm-net/llm-gate/firmware/internal/vmd"
)

const (
	// IndexSchema 是组件清单的 schema 标识（与其他组件同值）。
	IndexSchema = "llmgate.component-index/v1"
	// SignatureSchema 是清单签名文件的 schema 标识（与 tools/componentsign 同值）。
	SignatureSchema = "llmgate.component-signature/v1"
	// ComponentName 是本包管理的节点组件名，也是官网路径段。
	ComponentName = "firecracker"
	// ComponentManagerVersion 是本固件对 Firecracker 节点组件的管理器协议版本；条目的
	// minComponentManager 大于它时不可安装，提示先升级固件。
	ComponentManagerVersion = 1
	// Packaging 是官方整包的打包形态。
	Packaging = "tar.gz"
	// License 是 Firecracker 的许可证。
	License = "Apache-2.0"

	officialURLPrefix = "https://github.com/firecracker-microvm/firecracker/releases/download/"

	// MaxArtifactBytes / MaxFileBytes 是任何条目允许声明的上限（v1.17 整包约 7 MiB、firecracker
	// 约 3.6 MiB）；只挡明显不对的声明，精确长度以条目为准。
	MaxArtifactBytes = 256 << 20
	MaxFileBytes     = 128 << 20
)

// archByPlatform 把节点平台映到官方 release 的架构段（uname -m 形状）。
var archByPlatform = map[string]string{
	"linux-amd64": "x86_64",
}

// Index 是清单本体。
type Index struct {
	Schema    string    `json:"schema"`
	Component string    `json:"component"`
	Channel   string    `json:"channel"`
	Revision  int64     `json:"revision"`
	UpdatedAt string    `json:"updatedAt"`
	Releases  []Release `json:"releases"`
}

// File 是整包里的一个文件：包内路径（相对包根、不带 ./）、长度与小写 SHA-256。
type File struct {
	Path      string `json:"path"`
	SizeBytes int64  `json:"sizeBytes"`
	SHA256    string `json:"sha256"`
}

// Release 是清单里的一个精确版本条目。ArtifactSHA256 / SizeBytes 说的是官方整包 tgz；
// Firecracker / Jailer 说的是包内两个可执行文件。
type Release struct {
	Version             string `json:"version"`
	Platform            string `json:"platform"`
	ArtifactURL         string `json:"artifactUrl"`
	ArtifactSHA256      string `json:"artifactSha256"`
	SizeBytes           int64  `json:"sizeBytes"`
	Packaging           string `json:"packaging"`
	Firecracker         File   `json:"firecracker"`
	Jailer              File   `json:"jailer"`
	License             string `json:"license"`
	SourceURL           string `json:"sourceUrl,omitempty"`
	LicenseURL          string `json:"licenseUrl,omitempty"`
	MinComponentManager int    `json:"minComponentManager"`
	AllowInstall        bool   `json:"allowInstall"`
	AllowUpdate         bool   `json:"allowUpdate"`
	Blocked             bool   `json:"blocked"`
	Note                string `json:"note,omitempty"`
	PublishedAt         string `json:"publishedAt,omitempty"`
}

type signatureFile struct {
	Schema    string `json:"schema"`
	KeyID     string `json:"keyId"`
	Algorithm string `json:"algorithm"`
	Signature string `json:"signature"`
}

// ManifestError 是清单被拒的原因（面向管理员的一句话，不含清单内容）。
type ManifestError struct{ Reason string }

func (e *ManifestError) Error() string { return "Firecracker 组件清单被拒绝：" + e.Reason }

func rejected(reason string) error { return &ManifestError{Reason: reason} }

// VerifiedIndex 是验签通过的清单及其原始字节（落库与摘要都用原始字节，不重排）。
type VerifiedIndex struct {
	Index  Index
	Raw    []byte
	Sig    []byte
	SHA256 string
	KeyID  string
}

// ParseIndex 验签并解析清单：keys 为空或签名不认识一律拒绝；解析后逐条校验。
// 错误恒为 *ManifestError。
func ParseIndex(raw, sig []byte, keys map[string]ed25519.PublicKey) (*VerifiedIndex, error) {
	var sf signatureFile
	if err := json.Unmarshal(sig, &sf); err != nil {
		return nil, rejected("签名文件不是合法 JSON")
	}
	if sf.Schema != SignatureSchema || sf.Algorithm != "ed25519" {
		return nil, rejected("签名文件形态不符")
	}
	pub, ok := keys[sf.KeyID]
	if !ok {
		return nil, rejected("签名密钥不在固件信任表内（可能需要升级固件）")
	}
	sigBytes, err := base64.StdEncoding.DecodeString(sf.Signature)
	if err != nil || !ed25519.Verify(pub, raw, sigBytes) {
		return nil, rejected("签名校验失败")
	}
	var idx Index
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&idx); err != nil {
		return nil, rejected("清单不是合法 JSON 或含未知字段")
	}
	if dec.More() {
		return nil, rejected("清单末尾有多余内容")
	}
	if err := idx.validate(); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	return &VerifiedIndex{Index: idx, Raw: raw, Sig: sig, SHA256: hex.EncodeToString(sum[:]), KeyID: sf.KeyID}, nil
}

func (idx *Index) validate() error {
	if idx.Schema != IndexSchema {
		return rejected("schema 不符")
	}
	if idx.Component != ComponentName || idx.Channel != "stable" {
		return rejected("组件或通道不符")
	}
	if idx.Revision <= 0 {
		return rejected("revision 必须为正整数")
	}
	seen := map[string]bool{}
	for i := range idx.Releases {
		rel := &idx.Releases[i]
		if err := rel.validate(); err != nil {
			return err
		}
		key := rel.Platform + "/" + rel.Version
		if seen[key] {
			return rejected("同一平台重复声明版本 " + rel.Version)
		}
		seen[key] = true
	}
	return nil
}

func (r *Release) validate() error {
	if !ValidVersion(r.Version) {
		return rejected("版本号形态不符")
	}
	arch, ok := archByPlatform[r.Platform]
	if !ok {
		return rejected("平台标识不符")
	}
	if r.ArtifactURL != OfficialURL(r.Version, arch) {
		return rejected("制品地址不是该版本与平台的官方整包地址")
	}
	if !isSHA256Hex(r.ArtifactSHA256) {
		return rejected("制品摘要不是小写 SHA-256")
	}
	if r.SizeBytes <= 0 || r.SizeBytes > MaxArtifactBytes {
		return rejected("制品长度越界")
	}
	if r.Packaging != Packaging {
		return rejected("打包形态不符（只接受官方 tar.gz 整包）")
	}
	if err := r.Firecracker.validate(firecrackerPath(r.Version, arch)); err != nil {
		return err
	}
	if err := r.Jailer.validate(jailerPath(r.Version, arch)); err != nil {
		return err
	}
	if r.License != License {
		return rejected("许可证声明不符")
	}
	if r.MinComponentManager <= 0 {
		return rejected("minComponentManager 缺失")
	}
	return nil
}

func (f *File) validate(wantPath string) error {
	if f.Path != wantPath {
		return rejected("包内文件路径与版本/平台不一致")
	}
	if !isSHA256Hex(f.SHA256) {
		return rejected("包内文件摘要不是小写 SHA-256")
	}
	if f.SizeBytes <= 0 || f.SizeBytes > MaxFileBytes {
		return rejected("包内文件长度越界")
	}
	return nil
}

// OfficialURL 是某版本、某架构（x86_64）的官方整包地址。
func OfficialURL(version, arch string) string {
	return officialURLPrefix + "v" + version + "/firecracker-v" + version + "-" + arch + ".tgz"
}

func firecrackerPath(version, arch string) string {
	return "release-v" + version + "-" + arch + "/firecracker-v" + version + "-" + arch
}

func jailerPath(version, arch string) string {
	return "release-v" + version + "-" + arch + "/jailer-v" + version + "-" + arch
}

// ArchForPlatform 返回节点平台对应的官方架构段（linux-amd64 → x86_64）；不支持的平台回 false。
func ArchForPlatform(platform string) (string, bool) {
	arch, ok := archByPlatform[platform]
	return arch, ok
}

// ValidVersion 接受 Firecracker 的 x.y.z 三段数字版本（清单里不带 v 前缀）。
func ValidVersion(v string) bool {
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return false
	}
	for _, p := range parts {
		if p == "" || len(p) > 6 {
			return false
		}
		for _, c := range p {
			if c < '0' || c > '9' {
				return false
			}
		}
	}
	return true
}

// CompareVersion 比较两个 x.y.z 版本：a<b 回 -1、相等 0、a>b 1。非法段按 0 处理。
func CompareVersion(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < 3; i++ {
		av, bv := 0, 0
		if i < len(as) {
			av, _ = strconv.Atoi(as[i])
		}
		if i < len(bs) {
			bv, _ = strconv.Atoi(bs[i])
		}
		if av < bv {
			return -1
		}
		if av > bv {
			return 1
		}
	}
	return 0
}

func isSHA256Hex(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// ToArtifact 把条目换成交给 vmd 的 FirecrackerArtifact（install 用 URL；upload 时 vmd 忽略它）。
// 只对验签通过的条目调用。
func (r Release) ToArtifact() vmd.FirecrackerArtifact {
	arch := archByPlatform[r.Platform]
	return vmd.FirecrackerArtifact{
		Version:     r.Version,
		Arch:        arch,
		URL:         r.ArtifactURL,
		Size:        r.SizeBytes,
		SHA256:      r.ArtifactSHA256,
		Firecracker: vmd.FileDigest{Path: r.Firecracker.Path, Size: r.Firecracker.SizeBytes, SHA256: r.Firecracker.SHA256},
		Jailer:      vmd.FileDigest{Path: r.Jailer.Path, Size: r.Jailer.SizeBytes, SHA256: r.Jailer.SHA256},
	}
}

// Find 按平台与版本找一条（离线上传时管理员指定版本）。返回副本。
func (idx *Index) Find(platform, version string) (*Release, bool) {
	for i := range idx.Releases {
		rel := &idx.Releases[i]
		if rel.Platform == platform && rel.Version == version {
			r := *rel
			return &r, true
		}
	}
	return nil, false
}

// Available 返回某平台可以选装的条目（不阻断、管理器版本够），新的在前。返回副本。allowInstall /
// allowUpdate 按节点现状由 Select 判断；这里给「管理员挑版本」的列表。
func (idx *Index) Available(platform string) []Release {
	var out []Release
	for _, rel := range idx.Releases {
		if rel.Platform == platform && !rel.Blocked && rel.MinComponentManager <= ComponentManagerVersion {
			out = append(out, rel)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return CompareVersion(out[i].Version, out[j].Version) > 0 })
	return out
}

// FindByDigest 按整包摘要在本平台条目里找一条。返回副本。
func (idx *Index) FindByDigest(platform, sum string) (*Release, bool) {
	for i := range idx.Releases {
		rel := &idx.Releases[i]
		if rel.Platform == platform && rel.ArtifactSHA256 == sum {
			r := *rel
			return &r, true
		}
	}
	return nil, false
}

// Advisory 是按节点平台与节点上当前版本筛出的安装建议。
type Advisory struct {
	// Revision 是当前生效清单的 revision。
	Revision int64 `json:"revision"`
	// Latest 是此刻可以安装 / 升级到的条目；nil = 没有。
	Latest *Release `json:"latest,omitempty"`
	// Newest 是清单里该平台最新的条目（可能因阻断或许可不可装），供界面展示。
	Newest *Release `json:"newest,omitempty"`
	// InstalledBlocked 为真表示节点当前版本被清单标为阻断。
	InstalledBlocked bool `json:"installed_blocked"`
	// NeedsFirmware 为真表示更新的条目要求更高的组件管理器版本（先升级固件）。
	NeedsFirmware bool `json:"needs_firmware,omitempty"`
}

// Select 按节点平台与当前版本（空 = 还没装）筛选：不阻断、管理器版本够、没装要求 allowInstall、
// 否则要求 allowUpdate 且更新；多个候选取最高版本。语义与板上组件一致。
func (idx *Index) Select(platform, installed string) Advisory {
	adv := Advisory{Revision: idx.Revision}
	var newest, latest *Release
	for i := range idx.Releases {
		rel := &idx.Releases[i]
		if rel.Platform != platform {
			continue
		}
		if installed != "" && rel.Version == installed && rel.Blocked {
			adv.InstalledBlocked = true
		}
		if newest == nil || CompareVersion(rel.Version, newest.Version) > 0 {
			newest = rel
		}
		if rel.Blocked {
			continue
		}
		if rel.MinComponentManager > ComponentManagerVersion {
			if installed == "" || CompareVersion(rel.Version, installed) > 0 {
				adv.NeedsFirmware = true
			}
			continue
		}
		if installed == "" {
			if !rel.AllowInstall {
				continue
			}
		} else if !rel.AllowUpdate || CompareVersion(rel.Version, installed) <= 0 {
			continue
		}
		if latest == nil || CompareVersion(rel.Version, latest.Version) > 0 {
			latest = rel
		}
	}
	if newest != nil {
		n := *newest
		adv.Newest = &n
	}
	if latest != nil {
		l := *latest
		adv.Latest = &l
		// 有可装条目就不必再提示升级固件——那是更高版本的事。
		adv.NeedsFirmware = false
	}
	return adv
}

// Describe 是条目的一句话描述（日志与错误用，只含版本、平台与长度）。
func (r *Release) Describe() string {
	if r == nil {
		return "无"
	}
	return fmt.Sprintf("%s（%s，%d 字节）", r.Version, r.Platform, r.SizeBytes)
}
