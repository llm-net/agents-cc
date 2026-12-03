// Package vmimage 是「节点组件」vm-image 的清单策略（docs/firmware/updates.md#节点组件）：
// 官网 /updates/components/vm-image/stable-v2.json 及其离线签名 stable-v2.json.sig，形态同其他组件
// （llmgate.component-index/v1）、同一套组件签名密钥（公钥表在 internal/cloudflared/keys.go）。
//
// VM 镜像是自建制品（配方与构建在 [ReleaseRepo] 仓库的 vm-image/），一个版本两部分：未压缩的 x86-64 内核（vmlinux，
// ELF）与 ext4 整盘 rootfs，各自以 gzip 发布在 [ReleaseRepo] 的 vm-image-<版本> tag 下。
// 镜像版本和文件名保留 YYMMDDHHMM-xxxx 格式。新制品的地址为：
//
//	https://github.com/<ReleaseRepo>/releases/download/vm-image-<版本>/vmlinux-<版本>-<arch>.gz
//	https://github.com/<ReleaseRepo>/releases/download/vm-image-<版本>/rootfs-<版本>-<arch>.ext4.gz
//
// 条目记两部分各自的精确地址、gzip 与解压后的长度和 SHA-256、许可证（内核恒为 GPL-2.0）与源码地址。
// 设备只验签、挑条目，把条目换成 vmd.ImageArtifact 交给 Firecracker 节点上的 llmgate-vmd；形状检查
// （内核是 x86-64 ELF、rootfs 是 ext4 且含版本标记）与 gzip 流式核对在子包 shape（纯标准库，vmd 也用）。
//
// 本包只依赖标准库、internal/vmd 的接口类型与 shape；清单的接受、防回退与落库在 internal/nodecomponent。
// vmd 包不能反过来 import 本包（会成环），要用形状检查请 import shape。
package vmimage

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"

	"github.com/llm-net/llm-gate/firmware/internal/vmd"
	"github.com/llm-net/llm-gate/firmware/internal/vmimage/shape"
)

const (
	// IndexSchema 是组件清单的 schema 标识（与其他组件同值）。
	IndexSchema = "llmgate.component-index/v1"
	// SignatureSchema 是清单签名文件的 schema 标识（与 tools/componentsign 同值）。
	SignatureSchema = "llmgate.component-signature/v1"
	// ComponentName 是本包管理的节点组件名，也是官网路径段。
	ComponentName = "vm-image"
	// ComponentManagerVersion 是本固件对 VM 镜像节点组件的管理器协议版本。
	ComponentManagerVersion = 1
	// Packaging 是两部分制品的打包形态（设备与节点都只用标准库解压）。
	Packaging = "gzip"
	// KernelLicense 是内核部分恒定的许可证。
	KernelLicense = "GPL-2.0"

	// ReleaseRepo 是发布 VM 镜像的公开仓库（owner/name）。
	ReleaseRepo = "llm-net/agents-cc"

	releaseURLPrefix = "https://github.com/" + ReleaseRepo + "/releases/download/vm-image-"

	// 此版本的已签清单仍用于已出货固件、设备缓存和离线导入。
	legacyVersion = "2610061825-da9f"
	legacyRelease = "https://github.com/llm-net/llm-gate-vm-image/releases/download/" + legacyVersion + "/"

	// 任何条目允许声明的上限：只挡明显不对的声明，精确长度以条目为准。
	MaxKernelGzBytes = 128 << 20
	MaxKernelBytes   = 512 << 20
	MaxRootfsGzBytes = 4 << 30
	MaxRootfsBytes   = 32 << 30
)

// archByPlatform 把节点平台映到制品文件名里的架构段（uname -m 形状）。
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

// Part 是镜像的一部分：ArtifactSHA256 / SizeBytes 说的是 gzip 制品，Unpacked* 说的是解压后的文件。
type Part struct {
	ArtifactURL       string `json:"artifactUrl"`
	ArtifactSHA256    string `json:"artifactSha256"`
	SizeBytes         int64  `json:"sizeBytes"`
	UnpackedSHA256    string `json:"unpackedSha256"`
	UnpackedSizeBytes int64  `json:"unpackedSizeBytes"`
	License           string `json:"license"`
	SourceURL         string `json:"sourceUrl"`
}

// Release 是清单里的一个镜像版本条目。
type Release struct {
	Version             string `json:"version"`
	Platform            string `json:"platform"`
	Packaging           string `json:"packaging"`
	Kernel              Part   `json:"kernel"`
	Rootfs              Part   `json:"rootfs"`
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

func (e *ManifestError) Error() string { return "VM 镜像清单被拒绝：" + e.Reason }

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
		return rejected("版本号形态不符（应为 YYMMDDHHMM-xxxx）")
	}
	arch, ok := archByPlatform[r.Platform]
	if !ok {
		return rejected("平台标识不符")
	}
	if r.Packaging != Packaging {
		return rejected("打包形态不符（只接受 gzip）")
	}
	if err := r.Kernel.validate("内核", KernelURL(r.Version, arch), MaxKernelGzBytes, MaxKernelBytes); err != nil {
		return err
	}
	if r.Kernel.License != KernelLicense {
		return rejected("内核许可证声明不符（应为 GPL-2.0）")
	}
	if err := r.Rootfs.validate("rootfs", RootfsURL(r.Version, arch), MaxRootfsGzBytes, MaxRootfsBytes); err != nil {
		return err
	}
	if r.MinComponentManager <= 0 {
		return rejected("minComponentManager 缺失")
	}
	return nil
}

func (p *Part) validate(what, wantURL string, maxGz, maxRaw int64) error {
	if !MatchesReleaseURL(p.ArtifactURL, wantURL) {
		return rejected(what + "制品地址不是该版本与平台的发布地址")
	}
	if !isSHA256Hex(p.ArtifactSHA256) || !isSHA256Hex(p.UnpackedSHA256) {
		return rejected(what + "摘要不是小写 SHA-256")
	}
	if p.SizeBytes <= 0 || p.SizeBytes > maxGz {
		return rejected(what + "制品长度越界")
	}
	if p.UnpackedSizeBytes <= 0 || p.UnpackedSizeBytes > maxRaw {
		return rejected(what + "解压长度越界")
	}
	if strings.TrimSpace(p.License) == "" {
		return rejected(what + "缺许可证声明")
	}
	if !httpsURL(p.SourceURL) {
		return rejected(what + "缺源码地址或不是 HTTPS 地址")
	}
	return nil
}

// KernelURL 是某版本、某架构（x86_64）内核 gzip 制品的发布地址。
func KernelURL(version, arch string) string {
	return releaseURLPrefix + version + "/vmlinux-" + version + "-" + arch + ".gz"
}

// RootfsURL 是某版本、某架构（x86_64）rootfs gzip 制品的发布地址。
func RootfsURL(version, arch string) string {
	return releaseURLPrefix + version + "/rootfs-" + version + "-" + arch + ".ext4.gz"
}

// MatchesReleaseURL 检查地址是否对应 KernelURL 或 RootfsURL 指定的制品。
// 已发布的 x86-64 镜像也接受其原签名清单中的两个精确地址。
func MatchesReleaseURL(raw, want string) bool {
	switch raw {
	case legacyRelease + "vmlinux-" + legacyVersion + "-x86_64.gz":
		return want == KernelURL(legacyVersion, "x86_64")
	case legacyRelease + "rootfs-" + legacyVersion + "-x86_64.ext4.gz":
		return want == RootfsURL(legacyVersion, "x86_64")
	}
	return raw == want
}

// ArchForPlatform 返回节点平台对应的架构段（linux-amd64 → x86_64）；不支持的平台回 false。
func ArchForPlatform(platform string) (string, bool) {
	arch, ok := archByPlatform[platform]
	return arch, ok
}

// ValidVersion 接受 YYMMDDHHMM-xxxx（十位数字、连字号、四位小写十六进制），不带 -d 等后缀。
func ValidVersion(v string) bool {
	if len(v) != 15 || v[10] != '-' {
		return false
	}
	for i := 0; i < 10; i++ {
		if v[i] < '0' || v[i] > '9' {
			return false
		}
	}
	for i := 11; i < 15; i++ {
		c := v[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// CompareVersion 只比较十位时间戳（同一分钟的两个版本互不构成升级，与固件版本同口径）：
// a<b 回 -1、相等 0、a>b 1。形态由 ValidVersion 保证。
func CompareVersion(a, b string) int {
	return strings.Compare(stamp(a), stamp(b))
}

func stamp(v string) string {
	head, _, _ := strings.Cut(v, "-")
	return head
}

func isSHA256Hex(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func httpsURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil
}

// Marker 是写进该版本 rootfs 的版本标记（vmd.ImageMarkerPrefix + 版本 + vmd.ImageMarkerSuffix）。
func Marker(version string) []byte {
	return []byte(vmd.ImageMarkerPrefix + version + vmd.ImageMarkerSuffix)
}

// ToArtifact 把条目换成交给 vmd 的 ImageArtifact（install 用 URL；upload 时 vmd 忽略它）。
// 只对验签通过的条目调用。
func (r Release) ToArtifact() vmd.ImageArtifact {
	return vmd.ImageArtifact{
		Version: r.Version,
		Arch:    archByPlatform[r.Platform],
		Kernel:  r.Kernel.toImagePart(),
		Rootfs:  r.Rootfs.toImagePart(),
	}
}

func (p Part) toImagePart() vmd.ImagePart {
	return vmd.ImagePart{
		URL:      p.ArtifactURL,
		GzSize:   p.SizeBytes,
		GzSHA256: p.ArtifactSHA256,
		Size:     p.UnpackedSizeBytes,
		SHA256:   p.UnpackedSHA256,
	}
}

// Part 按名字（vmd.ImagePartKernel / vmd.ImagePartRootfs）取一部分。
func (r Release) Part(name string) (Part, bool) {
	switch name {
	case vmd.ImagePartKernel:
		return r.Kernel, true
	case vmd.ImagePartRootfs:
		return r.Rootfs, true
	}
	return Part{}, false
}

// NewChecker 返回某一部分的形状检查器：内核是 x86-64 ELF；rootfs 是 ext4 且含该版本的标记。
func NewChecker(part, version string) (shape.Checker, error) {
	switch part {
	case vmd.ImagePartKernel:
		return shape.NewKernelChecker(), nil
	case vmd.ImagePartRootfs:
		return shape.NewRootfsChecker(Marker(version)), nil
	}
	return nil, fmt.Errorf("未知的镜像部分 %q", part)
}

// VerifyPart 按条目核对一部分的 gzip 流：gzip 与解压后的长度和摘要、形状与版本标记；解压出的字节
// 写给 w（nil = 丢弃）。设备在离线上传时把请求体 tee 给它、边转给节点边核对；错误可用
// errors.Is(err, shape.ErrDigestMismatch / shape.ErrInvalid) 判别。
func (r Release) VerifyPart(part string, src io.Reader, w io.Writer) error {
	p, ok := r.Part(part)
	if !ok {
		return fmt.Errorf("未知的镜像部分 %q", part)
	}
	check, err := NewChecker(part, r.Version)
	if err != nil {
		return err
	}
	return shape.Gunzip(src,
		shape.Digest{Size: p.SizeBytes, SHA256: p.ArtifactSHA256},
		shape.Digest{Size: p.UnpackedSizeBytes, SHA256: p.UnpackedSHA256},
		w, check)
}

// Find 按平台与版本找一条。返回副本。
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

// Advisory 是按节点平台与节点上已有镜像筛出的安装建议。
type Advisory struct {
	// Revision 是当前生效清单的 revision。
	Revision int64 `json:"revision"`
	// Latest 是此刻可以安装的最新条目（比节点上已有的都新）；nil = 没有。
	Latest *Release `json:"latest,omitempty"`
	// Newest 是清单里该平台最新的条目（可能因阻断或许可不可装），供界面展示。
	Newest *Release `json:"newest,omitempty"`
	// BlockedInstalled 是节点上已有、但被清单标为阻断的版本（界面持续警告，重建系统盘换掉）。
	BlockedInstalled []string `json:"blocked_installed,omitempty"`
	// NeedsFirmware 为真表示更新的条目要求更高的组件管理器版本（先升级固件）。
	NeedsFirmware bool `json:"needs_firmware,omitempty"`
}

// Select 按节点平台与节点上已有的完整镜像版本（空 = 还没有）筛选：不阻断、管理器版本够、节点上没有
// 镜像时要求 allowInstall，否则要求 allowUpdate 且比已有的最新版本更新；多个候选取最新。
func (idx *Index) Select(platform string, installed []string) Advisory {
	adv := Advisory{Revision: idx.Revision}
	have := ""
	for _, v := range installed {
		if have == "" || CompareVersion(v, have) > 0 {
			have = v
		}
	}
	var newest, latest *Release
	for i := range idx.Releases {
		rel := &idx.Releases[i]
		if rel.Platform != platform {
			continue
		}
		if rel.Blocked {
			for _, v := range installed {
				if v == rel.Version {
					adv.BlockedInstalled = append(adv.BlockedInstalled, v)
				}
			}
		}
		if newest == nil || CompareVersion(rel.Version, newest.Version) > 0 {
			newest = rel
		}
		if rel.Blocked {
			continue
		}
		if rel.MinComponentManager > ComponentManagerVersion {
			if have == "" || CompareVersion(rel.Version, have) > 0 {
				adv.NeedsFirmware = true
			}
			continue
		}
		if have == "" {
			if !rel.AllowInstall {
				continue
			}
		} else if !rel.AllowUpdate || CompareVersion(rel.Version, have) <= 0 {
			continue
		}
		if latest == nil || CompareVersion(rel.Version, latest.Version) > 0 {
			latest = rel
		}
	}
	sort.Strings(adv.BlockedInstalled)
	if newest != nil {
		n := *newest
		adv.Newest = &n
	}
	if latest != nil {
		l := *latest
		adv.Latest = &l
		adv.NeedsFirmware = false
	}
	return adv
}

// Describe 是条目的一句话描述（日志与错误用，只含版本、平台与长度）。
func (r *Release) Describe() string {
	if r == nil {
		return "无"
	}
	return fmt.Sprintf("%s（%s，内核 %d 字节，rootfs %d 字节）", r.Version, r.Platform, r.Kernel.SizeBytes, r.Rootfs.SizeBytes)
}
