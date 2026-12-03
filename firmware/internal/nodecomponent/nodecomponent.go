// Package nodecomponent 是设备侧的「节点组件」清单状态（docs/firmware/updates.md#节点组件）：Firecracker
// （internal/firecracker）与 VM 镜像（internal/vmimage）两份签名清单在设备上的接受、防回退、落库与读取，以及
// 经设备中转时把官方制品流式转给节点（传输三条路的第二条）。
//
// 信任链与板上组件相同：清单要用固件内嵌公钥验签、schema / 组件 / 通道相符、revision 不回退且同 revision
// 不换内容，之后才作为允许决策；制品只认清单里的精确地址、长度与 SHA-256。不同的是制品不在设备上落盘、
// 不经 internal/updated——设备把条目换成 vmd 的接口类型交给节点，由 vmd 下载或接收、核对、落位。
//
// 清单是全设备一份（与节点无关），原始字节、签名、revision、摘要、来源与接受时刻存在 settings 表里
// （键见 settingKey），不另建表。读取时每次重新验签：信任表随固件更换后验不过的旧清单按「没有」处理，
// 但它的 revision 仍参与防回退。
//
// 清单与制品都是公开物；本包日志只记组件、revision、来源、版本与字节数，不记远端正文。
package nodecomponent

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/llm-net/llm-gate/firmware/internal/cloudflared"
	"github.com/llm-net/llm-gate/firmware/internal/firecracker"
	"github.com/llm-net/llm-gate/firmware/internal/officialsite"
	"github.com/llm-net/llm-gate/firmware/internal/vmd"
	"github.com/llm-net/llm-gate/firmware/internal/vmimage"
)

// 两个节点组件的名字（也是官网路径段 /updates/components/<名>/）。
const (
	Firecracker = firecracker.ComponentName
	VMImage     = vmimage.ComponentName
)

// 清单来源。
const (
	SourceWebsite = "website"
	SourceUpload  = "upload"
)

// 哨兵错误（管理面按它们映射状态码；文案面向管理员）。
var (
	// ErrManifestStale：新清单的 revision 低于设备已接受的，或同 revision 换了内容（409）。
	ErrManifestStale = errors.New("组件清单被拒绝：revision 回退或同 revision 内容变化")
	// ErrNotNodeComponent：导入的不是这两个节点组件之一的清单（400）。
	ErrNotNodeComponent = errors.New("不是节点组件清单：只接受 Firecracker 与 VM 镜像的签名清单")
	// ErrNoWebsite：本进程没有接入官网客户端（在线检查与经设备中转下载不可用，离线导入照常）。
	ErrNoWebsite = errors.New("本进程未接入 Agents Gate 官网客户端")
	// ErrNotPublished：官网上还没有这一组件的清单（清单本身 404；签名缺失仍算官网故障）。
	ErrNotPublished = errors.New("Agents Gate 官网还没有发布这一组件，暂时没有可装的版本")
	// ErrDigestMismatch：制品长度或 SHA-256 与清单不符（502 / 400）。
	ErrDigestMismatch = errors.New("组件制品长度或 SHA-256 与清单不符")
	// ErrArtifactNotListed：要下载的制品地址不是该版本的发布地址（调用方没有按清单条目构造）。
	ErrArtifactNotListed = errors.New("组件制品地址与清单条目不一致")
	// ErrNoManifest：设备上还没有（验得过的）这一组件的清单（409）。
	ErrNoManifest = errors.New("设备上还没有已验证的节点组件清单：请先检查更新或导入签名清单")
	// ErrReleaseNotListed：清单里没有该平台的这个版本，或该平台没有可装的版本（404 / 409）。
	ErrReleaseNotListed = errors.New("签名清单里没有这个平台可装的该版本")
	// ErrReleaseBlocked：指定的版本被清单标为阻断（409）。
	ErrReleaseBlocked = errors.New("该版本已被签名清单阻断，不能安装")
	// ErrNeedsFirmware：指定的版本要求更高的组件管理器版本（409，先升级固件）。
	ErrNeedsFirmware = errors.New("该版本需要更新的固件才能安装，请先升级固件")
	// errNotText：清单或签名不是 UTF-8 文本（settings 是 TEXT 列，原始字节必须原样读回才能再次验签）。
	errNotText = errors.New("组件清单被拒绝：清单或签名不是 UTF-8 文本")
)

// artifactHosts 是两个节点组件的制品（都在 GitHub release 上）直下允许经过的主机：release 资产恒经
// 一次 302 到 *.githubusercontent.com。
var artifactHosts = []string{
	"github.com",
	"objects.githubusercontent.com",
	"release-assets.githubusercontent.com",
	"github-releases.githubusercontent.com",
}

// Settings 是本包对单值配置的全部依赖（生产 *store.Store）。
type Settings interface {
	GetSetting(ctx context.Context, key string) (string, error)
	SetSettingsAtomic(ctx context.Context, plain, sealed map[string]string) error
}

// Website 是本包对官网的全部依赖（生产 *officialsite.Client）：清单走官网自身的出站分类，制品直下走
// component_artifacts 分类，长度上限按清单精确给出，远端正文不进日志。
type Website interface {
	FetchComponentIndex(ctx context.Context, component string) (index, signature []byte, err error)
	FetchComponentArtifact(ctx context.Context, artifactURL string, pol officialsite.ArtifactPolicy, w io.Writer) (string, int64, error)
}

var _ Website = (*officialsite.Client)(nil)

// Options 装配 Manager。Settings 必填；Website 可为 nil（在线检查与经设备中转下载答 ErrNoWebsite）。
type Options struct {
	Settings Settings
	Website  Website
	// Keys 是清单签名的信任表；nil = 固件内嵌公钥（cloudflared.TrustedKeys）。
	Keys   map[string]ed25519.PublicKey
	Logger *slog.Logger
	Now    func() time.Time
}

// Manager 是节点组件清单的设备侧状态，并发安全。
type Manager struct {
	opt    Options
	logger *slog.Logger
	// mu 串行化「读已接受的 revision → 比较 → 写入」，两次并发导入不能都过防回退。
	mu sync.Mutex
}

// New 装配 Manager。
func New(opt Options) *Manager {
	if opt.Keys == nil {
		opt.Keys = cloudflared.TrustedKeys()
	}
	if opt.Logger == nil {
		opt.Logger = slog.New(slog.DiscardHandler)
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	return &Manager{opt: opt, logger: opt.Logger.With("srv", "nodecomponent")}
}

// Status 是一份已接受清单的元数据（给管理面展示；不含清单正文）。
type Status struct {
	Component string `json:"component"`
	Revision  int64  `json:"revision"`
	// SHA256 是清单原始字节的摘要。
	SHA256 string `json:"sha256"`
	KeyID  string `json:"key_id"`
	// Source 是 website（在线检查）或 upload（离线导入）。
	Source string `json:"source"`
	// AcceptedAt 是设备接受它的时刻；UpdatedAt 是清单自述的更新时刻。
	AcceptedAt time.Time `json:"accepted_at,omitzero"`
	UpdatedAt  string    `json:"updated_at,omitempty"`
	// Releases 是清单条目数（全部平台）。
	Releases int `json:"releases"`
}

// ---- settings 键 ----

const (
	fieldManifest   = "manifest"
	fieldSignature  = "manifest_sig"
	fieldRevision   = "manifest_revision"
	fieldSHA256     = "manifest_sha256"
	fieldSource     = "manifest_source"
	fieldAcceptedAt = "manifest_accepted_at"
)

// settingKey 是某组件某字段的 settings 键：node_component.<firecracker|vm_image>.<字段>。
func settingKey(component, field string) string {
	return "node_component." + strings.ReplaceAll(component, "-", "_") + "." + field
}

func knownComponent(component string) bool {
	return component == Firecracker || component == VMImage
}

// ---- 解析 ----

// parsed 是两种清单验签后的公共部分。
type parsed struct {
	component string
	revision  int64
	sha256    string
	keyID     string
	updatedAt string
	releases  int
	fc        *firecracker.VerifiedIndex
	img       *vmimage.VerifiedIndex
}

func (m *Manager) parse(component string, raw, sig []byte) (*parsed, error) {
	switch component {
	case Firecracker:
		v, err := firecracker.ParseIndex(raw, sig, m.opt.Keys)
		if err != nil {
			return nil, err
		}
		return &parsed{component: component, revision: v.Index.Revision, sha256: v.SHA256, keyID: v.KeyID,
			updatedAt: v.Index.UpdatedAt, releases: len(v.Index.Releases), fc: v}, nil
	case VMImage:
		v, err := vmimage.ParseIndex(raw, sig, m.opt.Keys)
		if err != nil {
			return nil, err
		}
		return &parsed{component: component, revision: v.Index.Revision, sha256: v.SHA256, keyID: v.KeyID,
			updatedAt: v.Index.UpdatedAt, releases: len(v.Index.Releases), img: v}, nil
	}
	return nil, ErrNotNodeComponent
}

// DetectComponent 读清单自述的 component 字段（只用于选解析器，之后照常验签与校验）。
func DetectComponent(raw []byte) (string, error) {
	var head struct {
		Component string `json:"component"`
	}
	if err := json.Unmarshal(raw, &head); err != nil || !knownComponent(head.Component) {
		return "", ErrNotNodeComponent
	}
	return head.Component, nil
}

// CheckRevision 是防回退规则（与板上组件相同）：revision 低于已接受的拒绝；同 revision 而原始字节摘要
// 不同拒绝；同 revision 同内容视为重复导入、放行。storedSHA 为空表示设备还没接受过。
func CheckRevision(revision int64, sha string, storedRevision int64, storedSHA string) error {
	switch {
	case revision < storedRevision:
		return ErrManifestStale
	case revision == storedRevision && storedSHA != "" && sha != storedSHA:
		return ErrManifestStale
	}
	return nil
}

// IsRejected 报告 err 是不是「清单本身不被接受」（验签 / 策略 / 防回退 / 不是节点组件），区别于读写
// settings 或访问官网的故障。
func IsRejected(err error) bool {
	var fe *firecracker.ManifestError
	var ie *vmimage.ManifestError
	return errors.As(err, &fe) || errors.As(err, &ie) ||
		errors.Is(err, ErrManifestStale) || errors.Is(err, ErrNotNodeComponent) || errors.Is(err, errNotText)
}

// ---- 接受 ----

// Import 接受管理员离线导入的一份清单与签名（组件由清单自述的 component 字段决定），验签与防回退与在线
// 检查完全相同。
func (m *Manager) Import(ctx context.Context, raw, sig []byte) (*Status, error) {
	component, err := DetectComponent(raw)
	if err != nil {
		return nil, err
	}
	return m.Accept(ctx, component, raw, sig, SourceUpload)
}

// Check 匿名读取官网上某个节点组件的签名清单并接受（在线路径）。
func (m *Manager) Check(ctx context.Context, component string) (*Status, error) {
	if !knownComponent(component) {
		return nil, ErrNotNodeComponent
	}
	if m.opt.Website == nil {
		return nil, ErrNoWebsite
	}
	raw, sig, err := m.opt.Website.FetchComponentIndex(ctx, component)
	var he *officialsite.HTTPError
	if errors.As(err, &he) && he.Status == http.StatusNotFound && he.Path == officialsite.ComponentIndexPath(component) {
		return nil, ErrNotPublished
	}
	if err != nil {
		return nil, err
	}
	return m.Accept(ctx, component, raw, sig, SourceWebsite)
}

// Accept 验签、校验、防回退后把清单原样落库。source 为 SourceWebsite 或 SourceUpload。
func (m *Manager) Accept(ctx context.Context, component string, raw, sig []byte, source string) (*Status, error) {
	if !knownComponent(component) {
		return nil, ErrNotNodeComponent
	}
	if source != SourceWebsite && source != SourceUpload {
		return nil, fmt.Errorf("未知的清单来源 %q", source)
	}
	if !utf8.Valid(raw) || !utf8.Valid(sig) {
		return nil, errNotText
	}
	p, err := m.parse(component, raw, sig)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	storedRev, storedSHA, err := m.storedRevision(ctx, component)
	if err != nil {
		return nil, err
	}
	if err := CheckRevision(p.revision, p.sha256, storedRev, storedSHA); err != nil {
		return nil, err
	}
	now := m.opt.Now().UTC()
	plain := map[string]string{
		settingKey(component, fieldManifest):   string(raw),
		settingKey(component, fieldSignature):  string(sig),
		settingKey(component, fieldRevision):   strconv.FormatInt(p.revision, 10),
		settingKey(component, fieldSHA256):     p.sha256,
		settingKey(component, fieldSource):     source,
		settingKey(component, fieldAcceptedAt): now.Format(time.RFC3339),
	}
	if err := m.opt.Settings.SetSettingsAtomic(ctx, plain, nil); err != nil {
		return nil, err
	}
	m.logger.Info("节点组件清单已接受", "component", component, "revision", p.revision,
		"source", source, "releases", p.releases)
	return &Status{Component: component, Revision: p.revision, SHA256: p.sha256, KeyID: p.keyID,
		Source: source, AcceptedAt: now.Truncate(time.Second), UpdatedAt: p.updatedAt, Releases: p.releases}, nil
}

func (m *Manager) storedRevision(ctx context.Context, component string) (int64, string, error) {
	rev, err := m.opt.Settings.GetSetting(ctx, settingKey(component, fieldRevision))
	if err != nil {
		return 0, "", err
	}
	sha, err := m.opt.Settings.GetSetting(ctx, settingKey(component, fieldSHA256))
	if err != nil {
		return 0, "", err
	}
	n, _ := strconv.ParseInt(rev, 10, 64)
	return n, sha, nil
}

// ---- 读取 ----

// load 读回某组件已接受的清单并重新验签；没有或验不过回 nil（不是错误）。
func (m *Manager) load(ctx context.Context, component string) (*parsed, *Status, error) {
	get := func(field string) (string, error) {
		return m.opt.Settings.GetSetting(ctx, settingKey(component, field))
	}
	raw, err := get(fieldManifest)
	if err != nil {
		return nil, nil, err
	}
	sig, err := get(fieldSignature)
	if err != nil {
		return nil, nil, err
	}
	if raw == "" || sig == "" {
		return nil, nil, nil
	}
	p, err := m.parse(component, []byte(raw), []byte(sig))
	if err != nil {
		m.logger.Warn("已存节点组件清单验证失败，按没有清单处理", "component", component, "reason", err.Error())
		return nil, nil, nil
	}
	source, err := get(fieldSource)
	if err != nil {
		return nil, nil, err
	}
	accepted, err := get(fieldAcceptedAt)
	if err != nil {
		return nil, nil, err
	}
	at, _ := time.Parse(time.RFC3339, accepted)
	return p, &Status{Component: component, Revision: p.revision, SHA256: p.sha256, KeyID: p.keyID,
		Source: source, AcceptedAt: at, UpdatedAt: p.updatedAt, Releases: p.releases}, nil
}

// Firecracker 返回设备已接受的 Firecracker 清单；还没有（或验不过）时两个都是 nil。
//
// 取节点要装的条目：
//
//	v, _, err := m.Firecracker(ctx)            // v == nil → 先检查更新或导入清单
//	platform, err := nodecomponent.NodePlatform(report.Arch)
//	adv := v.Index.Select(platform, report.Firecracker.Current)
//	art := adv.Latest.ToArtifact()             // adv.Latest == nil → 没有可装 / 可升的版本
func (m *Manager) Firecracker(ctx context.Context) (*firecracker.VerifiedIndex, *Status, error) {
	p, st, err := m.load(ctx, Firecracker)
	if err != nil || p == nil {
		return nil, nil, err
	}
	return p.fc, st, nil
}

// VMImage 返回设备已接受的 VM 镜像清单；还没有（或验不过）时两个都是 nil。
// 取条目：v.Index.Select(platform, 节点上完整镜像的版本列表).Latest.ToArtifact()。
func (m *Manager) VMImage(ctx context.Context) (*vmimage.VerifiedIndex, *Status, error) {
	p, st, err := m.load(ctx, VMImage)
	if err != nil || p == nil {
		return nil, nil, err
	}
	return p.img, st, nil
}

// FirecrackerRelease 在已接受的 Firecracker 清单里取某节点平台的一条：version 空 = 可选装的最新版本
// （firecracker.Index.Available 的第一条）。取到的条目用 ToArtifact 换成交给 vmd 的 FirecrackerArtifact。
// 错误：ErrNoManifest、ErrReleaseNotListed、ErrReleaseBlocked、ErrNeedsFirmware，或读 settings 的故障。
func (m *Manager) FirecrackerRelease(ctx context.Context, platform, version string) (*firecracker.Release, error) {
	v, _, err := m.Firecracker(ctx)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, ErrNoManifest
	}
	if version == "" {
		avail := v.Index.Available(platform)
		if len(avail) == 0 {
			return nil, ErrReleaseNotListed
		}
		return &avail[0], nil
	}
	rel, ok := v.Index.Find(platform, version)
	if !ok {
		return nil, ErrReleaseNotListed
	}
	if err := pickable(rel.Blocked, rel.MinComponentManager, firecracker.ComponentManagerVersion); err != nil {
		return nil, err
	}
	return rel, nil
}

// ImageRelease 在已接受的 VM 镜像清单里取某节点平台的一条：version 空 = 可选装的最新版本。取到的条目用
// ToArtifact 换成交给 vmd 的 ImageArtifact。错误同 FirecrackerRelease。
func (m *Manager) ImageRelease(ctx context.Context, platform, version string) (*vmimage.Release, error) {
	v, _, err := m.VMImage(ctx)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, ErrNoManifest
	}
	if version == "" {
		avail := v.Index.Available(platform)
		if len(avail) == 0 {
			return nil, ErrReleaseNotListed
		}
		return &avail[0], nil
	}
	rel, ok := v.Index.Find(platform, version)
	if !ok {
		return nil, ErrReleaseNotListed
	}
	if err := pickable(rel.Blocked, rel.MinComponentManager, vmimage.ComponentManagerVersion); err != nil {
		return nil, err
	}
	return rel, nil
}

func pickable(blocked bool, minManager, manager int) error {
	switch {
	case blocked:
		return ErrReleaseBlocked
	case minManager > manager:
		return ErrNeedsFirmware
	}
	return nil
}

// Statuses 返回两份清单的状态（按 Firecracker、VM 镜像的顺序；没有的那份省略）。
func (m *Manager) Statuses(ctx context.Context) ([]Status, error) {
	var out []Status
	for _, c := range []string{Firecracker, VMImage} {
		_, st, err := m.load(ctx, c)
		if err != nil {
			return nil, err
		}
		if st != nil {
			out = append(out, *st)
		}
	}
	return out, nil
}

// NodePlatform 把节点自述的架构（uname -m 或 GOARCH 形状）换成清单平台标识。
func NodePlatform(arch string) (string, error) {
	switch strings.TrimSpace(arch) {
	case "x86_64", "amd64":
		return "linux-amd64", nil
	case "aarch64", "arm64":
		return "linux-arm64", nil
	}
	return "", fmt.Errorf("节点架构 %q 不受支持", arch)
}

// ---- 经设备中转的制品直下 ----

// StreamFirecracker 由设备从官方地址下载 Firecracker 整包，边下边写给 w（通常是经 SSH 发给 vmd
// PUT /v1/firecracker/upload 的请求体），结束后核对长度与 SHA-256。返回 nil 之前写给 w 的字节都不可信：
// 失败时调用方中止这次上传（vmd 也会自己核对摘要并丢弃临时文件）。
func (m *Manager) StreamFirecracker(ctx context.Context, a vmd.FirecrackerArtifact, w io.Writer) error {
	if a.URL != firecracker.OfficialURL(a.Version, a.Arch) {
		return ErrArtifactNotListed
	}
	return m.stream(ctx, Firecracker, a.Version, a.URL, a.Size, a.SHA256, w)
}

// StreamImagePart 由设备下载 VM 镜像的一部分（part 为 vmd.ImagePartKernel / vmd.ImagePartRootfs）的 gzip
// 制品，边下边写给 w（经 SSH 发给 vmd PUT /v1/images/upload?part= 的请求体），结束后核对 gzip 的长度与
// SHA-256；解压与形状检查由 vmd 做。
func (m *Manager) StreamImagePart(ctx context.Context, a vmd.ImageArtifact, part string, w io.Writer) error {
	var p vmd.ImagePart
	var want string
	switch part {
	case vmd.ImagePartKernel:
		p, want = a.Kernel, vmimage.KernelURL(a.Version, a.Arch)
	case vmd.ImagePartRootfs:
		p, want = a.Rootfs, vmimage.RootfsURL(a.Version, a.Arch)
	default:
		return fmt.Errorf("未知的镜像部分 %q", part)
	}
	if !vmimage.MatchesReleaseURL(p.URL, want) {
		return ErrArtifactNotListed
	}
	return m.stream(ctx, VMImage+"/"+part, a.Version, p.URL, p.GzSize, p.GzSHA256, w)
}

func (m *Manager) stream(ctx context.Context, what, version, artifactURL string, size int64, sum string, w io.Writer) error {
	if m.opt.Website == nil {
		return ErrNoWebsite
	}
	if size <= 0 || !isSHA256Hex(sum) {
		return errors.New("组件制品描述不完整（缺长度或摘要）")
	}
	start := m.opt.Now()
	got, n, err := m.opt.Website.FetchComponentArtifact(ctx, artifactURL,
		officialsite.ArtifactPolicy{AllowedHosts: artifactHosts, MaxBytes: size}, w)
	if err != nil {
		m.logger.Warn("节点组件制品下载失败", "component", what, "version", version, "reason", err.Error())
		return err
	}
	if n != size || got != sum {
		m.logger.Warn("节点组件制品摘要不符", "component", what, "version", version, "bytes", n)
		return ErrDigestMismatch
	}
	m.logger.Info("节点组件制品已转发", "component", what, "version", version, "bytes", n,
		"elapsed_ms", m.opt.Now().Sub(start).Milliseconds())
	return nil
}

func isSHA256Hex(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// ---- 离线上传的边收边核对 ----

// Verifier 边写边核对长度与 SHA-256：写入超过声明长度立即报 ErrDigestMismatch（上传端点据此提前截断），
// 流结束后 Check 给出结论。离线上传 Firecracker 整包时，设备把请求体 tee 给它、同时转给节点。
// VM 镜像的一部分另有 vmimage.Release.VerifyPart（连解压结果与形状一起核对）。
type Verifier struct {
	size int64
	want string
	n    int64
	h    hash.Hash
}

// NewVerifier 返回期望 size 字节、摘要 sha256hex 的核对器。
func NewVerifier(size int64, sha256hex string) *Verifier {
	return &Verifier{size: size, want: sha256hex, h: sha256.New()}
}

// Write 计入 p；超过声明长度时报错且不计入。
func (v *Verifier) Write(p []byte) (int, error) {
	if v.n+int64(len(p)) > v.size {
		v.n = v.size + 1
		return 0, ErrDigestMismatch
	}
	v.n += int64(len(p))
	v.h.Write(p)
	return len(p), nil
}

// Check 核对总长度与摘要。
func (v *Verifier) Check() error {
	if v.n != v.size || hex.EncodeToString(v.h.Sum(nil)) != v.want {
		return ErrDigestMismatch
	}
	return nil
}
