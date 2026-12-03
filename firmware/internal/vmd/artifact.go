package vmd

// 制品（Firecracker 官方整包、VM 镜像两部分）入库前的共同校验：入参形状、按流写临时文件时边写边算长度与
// SHA-256、读停滞看门狗、稀疏写（镜像里大片的零不占盘）、ELF 架构、ext4 超级块与版本标记。设备已按签名清单
// 验过签名与防回退，这里核对的是「到手的字节就是清单说的那份，并且形状对」（9.1 / 9.2）。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

var (
	fcVersionRE    = regexp.MustCompile(`^[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}$`)
	imageVersionRE = regexp.MustCompile(`^[0-9]{10}-[0-9a-f]{4}(-d)?$`)
	sha256RE       = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// 制品长度上限（入参校验；实际长度以清单为准）。
const (
	maxFirecrackerTgz  = 256 << 20
	maxFirecrackerFile = 128 << 20
	maxKernelGz        = 256 << 20
	maxKernel          = 512 << 20
	maxRootfsGz        = 16 << 30
	maxRootfs          = 64 << 30
	// downloadIdle 是下载或上传读停滞的上限：这么久一个字节都没来就放弃。
	downloadIdle = 2 * time.Minute
)

// nodeArch 是节点架构（uname -m 形状）：vmd 只为 x86-64 构建。
const nodeArch = "x86_64"

func validSHA(s string) bool { return sha256RE.MatchString(s) }

// decodeArtifactParam 解查询参数里的 base64url(JSON)。
func decodeArtifactParam(v string, dst any) error {
	v = strings.TrimRight(strings.TrimSpace(v), "=")
	if v == "" {
		return newErr(CodeInvalid, "缺少 artifact 参数")
	}
	if len(v) > 32<<10 {
		return newErr(CodeInvalid, "artifact 参数过长")
	}
	raw, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil {
		return newErr(CodeInvalid, "artifact 参数不是 base64url")
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return newErr(CodeInvalid, "artifact 参数不是合法 JSON")
	}
	return nil
}

// digestWriter 边写边算长度与 SHA-256。
type digestWriter struct {
	h hash.Hash
	n int64
}

func newDigest() *digestWriter { return &digestWriter{h: sha256.New()} }

func (d *digestWriter) Write(p []byte) (int, error) {
	d.h.Write(p)
	d.n += int64(len(p))
	return len(p), nil
}

func (d *digestWriter) sum() string { return hex.EncodeToString(d.h.Sum(nil)) }

// check 核对长度与摘要；what 是给人看的名字（「整包」「内核压缩包」……）。
func (d *digestWriter) check(what string, size int64, sha string) error {
	if d.n != size {
		return newErr(CodeDigestMismatch, fmt.Sprintf("%s长度不对：清单 %d 字节，实际 %d 字节", what, size, d.n))
	}
	if got := d.sum(); got != sha {
		return newErr(CodeDigestMismatch, fmt.Sprintf("%s的 SHA-256 与清单不符", what))
	}
	return nil
}

// errStalled 是读停滞看门狗动了手之后读到的错。
var errStalled = errors.New("读停滞：长时间没有收到一个字节，已放弃")

// idleReader 在 idle 这么久读不到一个字节时调 cancel（断掉底下的下载，或把上传连接的读截止时间设到过去），之后的
// 读错一律报 errStalled。
type idleReader struct {
	r       io.Reader
	timer   *time.Timer
	idle    time.Duration
	stalled atomic.Bool
}

func newIdleReader(r io.Reader, idle time.Duration, cancel func()) *idleReader {
	i := &idleReader{r: r, idle: idle}
	i.timer = time.AfterFunc(idle, func() {
		i.stalled.Store(true)
		cancel()
	})
	return i
}

func (i *idleReader) Read(p []byte) (int, error) {
	n, err := i.r.Read(p)
	if n > 0 && !i.stalled.Load() {
		i.timer.Reset(i.idle)
	}
	if err != nil && err != io.EOF && i.stalled.Load() {
		err = errStalled
	}
	return n, err
}

func (i *idleReader) stop() { i.timer.Stop() }

// sparseWriter 把写进来的字节落到文件里，整块全零的地方只挪偏移不写（镜像里大片的空闲块不占盘），
// 结束时 finish 把文件截到最终长度。
type sparseWriter struct {
	f   *os.File
	off int64
}

const sparseBlock = 4096

func (w *sparseWriter) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		n := sparseBlock - int(w.off%sparseBlock)
		if n > len(p) {
			n = len(p)
		}
		chunk := p[:n]
		if !allZero(chunk) {
			if _, err := w.f.WriteAt(chunk, w.off); err != nil {
				return total - len(p), err
			}
		}
		w.off += int64(n)
		p = p[n:]
	}
	return total, nil
}

func (w *sparseWriter) finish() error { return w.f.Truncate(w.off) }

func allZero(b []byte) bool {
	for len(b) >= 8 {
		if binary.LittleEndian.Uint64(b) != 0 {
			return false
		}
		b = b[8:]
	}
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// markerScanner 在流过的字节里找一段固定的标记（跨块也认得出）。
type markerScanner struct {
	marker []byte
	tail   []byte
	found  bool
}

func newMarkerScanner(marker string) *markerScanner { return &markerScanner{marker: []byte(marker)} }

func (m *markerScanner) Write(p []byte) (int, error) {
	if m.found || len(p) == 0 {
		return len(p), nil
	}
	buf := append(m.tail, p...)
	if bytes.Contains(buf, m.marker) {
		m.found = true
		m.tail = nil
		return len(p), nil
	}
	keep := len(m.marker) - 1
	if keep > len(buf) {
		keep = len(buf)
	}
	m.tail = append(m.tail[:0:0], buf[len(buf)-keep:]...)
	return len(p), nil
}

// imageMarker 是 rootfs 里的版本标记。
func imageMarker(version string) string { return ImageMarkerPrefix + version + ImageMarkerSuffix }

// checkELFx86 校验 path 是 x86-64 的 ELF 可执行文件（不执行它）。what 是给人看的名字。
func checkELFx86(path, what string) error {
	f, err := elf.Open(path)
	if err != nil {
		return newErr(CodeArtifactInvalid, what+"不是 ELF 文件")
	}
	defer f.Close()
	if f.Class != elf.ELFCLASS64 || f.Machine != elf.EM_X86_64 {
		return newErr(CodeArtifactInvalid, fmt.Sprintf("%s面向 %s，节点是 x86-64", what, f.Machine))
	}
	if f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN {
		return newErr(CodeArtifactInvalid, fmt.Sprintf("%s的 ELF 类型 %s 不是可执行文件", what, f.Type))
	}
	return nil
}

// checkExt4 校验 path 的 ext4 超级块魔数（偏移 1024 + 0x38，小端 0xEF53）。
func checkExt4(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var b [2]byte
	if _, err := f.ReadAt(b[:], 1080); err != nil || binary.LittleEndian.Uint16(b[:]) != 0xEF53 {
		return newErr(CodeArtifactInvalid, "rootfs 不是 ext4 文件系统（超级块魔数不对）")
	}
	return nil
}

// selfReport 跑 `<bin> --version`，要求输出里有 v<version> 这个词（Firecracker 答「Firecracker v1.17.0」，
// jailer 答「Jailer v1.17.0」）。程序还没入库，经 RunUntrusted 以空环境与一次性 uid 跑。
func selfReport(ctx context.Context, sys System, bin, what, version string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := sys.RunUntrusted(ctx, bin, "--version")
	if err != nil {
		return newErr(CodeArtifactInvalid, fmt.Sprintf("%s --version 跑不起来：%s", what, err))
	}
	for _, f := range strings.Fields(string(out)) {
		if f == "v"+version {
			return nil
		}
	}
	return newErr(CodeArtifactInvalid, fmt.Sprintf("%s 自述版本不是 v%s：%s", what, version, oneLine(string(out), 80)))
}

// tmpFile 在状态目录的 tmp/ 里建一个临时文件（与入库位置同一文件系统，校验通过即改名）。
func tmpFile(l layout, pattern string) (*os.File, error) {
	if err := os.MkdirAll(l.tmpDir(), 0o700); err != nil {
		return nil, err
	}
	return os.CreateTemp(l.tmpDir(), pattern)
}
