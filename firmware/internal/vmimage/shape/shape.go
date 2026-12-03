// Package shape 是 VM 镜像两部分（内核与 rootfs）的形状检查与 gzip 流式核对
// （docs/firmware/hosts.md#节点组件）：x86-64 内核是 ELF 可执行文件、rootfs 是 ext4 并含版本标记，
// gzip 压缩流与解压结果各自的长度与 SHA-256 与清单一致。
//
// 全部按流处理：检查器是 io.Writer，解压出来的字节边流过边看，任何时刻都不把整份正文放进内存。本包只
// 依赖标准库、不 import internal/vmd，Firecracker 节点守护进程（internal/vmd）与设备（internal/vmimage、
// internal/nodecomponent）都能直接用。它挡的是「拿错文件」与传输损坏；签名清单与 SHA-256 才是完整性依据。
package shape

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"
)

// 哨兵错误：vmd 按它们映射 artifact_digest_mismatch / artifact_invalid。
var (
	// ErrDigestMismatch 表示长度或 SHA-256 与清单不符。
	ErrDigestMismatch = errors.New("镜像长度或 SHA-256 与清单不符")
	// ErrInvalid 表示内容形状不对（不是 gzip、不是 x86-64 ELF 内核、不是 ext4、缺版本标记）。
	ErrInvalid = errors.New("镜像内容不合格")
)

func invalid(reason string) error { return fmt.Errorf("%w：%s", ErrInvalid, reason) }

// Digest 是一段字节的精确长度与小写十六进制 SHA-256。
type Digest struct {
	Size   int64
	SHA256 string
}

func (d Digest) valid() bool {
	if d.Size <= 0 || len(d.SHA256) != 64 || strings.ToLower(d.SHA256) != d.SHA256 {
		return false
	}
	_, err := hex.DecodeString(d.SHA256)
	return err == nil
}

// Checker 边写边看解压后的字节，流结束后由 Check 给出结论。Write 从不报错（检查不打断流）。
type Checker interface {
	io.Writer
	Check() error
}

// ---- 内核 ----

// elfHeaderSize 是 64 位 ELF 文件头的长度。
const elfHeaderSize = 64

// CheckKernelHeader 校验内核文件开头的 ELF 头：64 位、小端、当前版本、可执行类型（ET_EXEC）、x86-64。
// h 至少要有 64 字节。
func CheckKernelHeader(h []byte) error {
	if len(h) < elfHeaderSize {
		return invalid("内核文件过短，不是 ELF")
	}
	if !bytes.Equal(h[:4], []byte(elf.ELFMAG)) {
		return invalid("内核不是 ELF 文件")
	}
	if elf.Class(h[elf.EI_CLASS]) != elf.ELFCLASS64 || elf.Data(h[elf.EI_DATA]) != elf.ELFDATA2LSB ||
		elf.Version(h[elf.EI_VERSION]) != elf.EV_CURRENT {
		return invalid("内核不是 64 位小端 ELF")
	}
	if typ := elf.Type(binary.LittleEndian.Uint16(h[16:18])); typ != elf.ET_EXEC {
		return invalid("内核 ELF 类型是 " + typ.String() + "，不是可执行文件")
	}
	if m := elf.Machine(binary.LittleEndian.Uint16(h[18:20])); m != elf.EM_X86_64 {
		return invalid("内核面向 " + m.String() + "，不是 x86-64")
	}
	return nil
}

type kernelChecker struct {
	hdr [elfHeaderSize]byte
	n   int
}

// NewKernelChecker 返回 x86-64 内核（未压缩的 vmlinux）的检查器：只截留开头 64 字节看 ELF 头。
func NewKernelChecker() Checker { return &kernelChecker{} }

func (k *kernelChecker) Write(p []byte) (int, error) {
	if k.n < len(k.hdr) {
		k.n += copy(k.hdr[k.n:], p)
	}
	return len(p), nil
}

func (k *kernelChecker) Check() error { return CheckKernelHeader(k.hdr[:k.n]) }

// ---- rootfs ----

// ext4 超级块在文件系统第 1024 字节起、长 1024 字节；魔数 0xEF53 在超级块第 56 字节（整盘第 1080 字节）。
const (
	superblockOffset = 1024
	superblockSize   = 1024

	sbLogBlockSize    = 0x18
	sbMagic           = 0x38
	sbRevLevel        = 0x4C
	sbFeatureIncompat = 0x60

	ext4Magic = 0xEF53
	// incompatExtents 是 ext4 的 extents 特性位：ext2/ext3 没有它，mkfs.ext4 缺省打开。
	incompatExtents = 0x40
	// maxLogBlockSize：块大小 = 1024 << s_log_block_size，ext4 最大 64 KiB。
	maxLogBlockSize = 6
)

// CheckExt4Superblock 校验 rootfs 第 1024–2047 字节的超级块：魔数、动态修订版、extents 特性（ext4）与块大小。
func CheckExt4Superblock(sb []byte) error {
	if len(sb) < superblockSize {
		return invalid("rootfs 过短，没有完整的 ext4 超级块")
	}
	if binary.LittleEndian.Uint16(sb[sbMagic:]) != ext4Magic {
		return invalid("rootfs 不是 ext 文件系统（超级块魔数不符）")
	}
	if binary.LittleEndian.Uint32(sb[sbRevLevel:]) < 1 {
		return invalid("rootfs 超级块修订版过旧")
	}
	if binary.LittleEndian.Uint32(sb[sbFeatureIncompat:])&incompatExtents == 0 {
		return invalid("rootfs 不是 ext4（没有 extents 特性）")
	}
	if binary.LittleEndian.Uint32(sb[sbLogBlockSize:]) > maxLogBlockSize {
		return invalid("rootfs 超级块块大小不合法")
	}
	return nil
}

type rootfsChecker struct {
	off    int64
	sb     [superblockSize]byte
	sbN    int
	marker *MarkerScanner
}

// NewRootfsChecker 返回 rootfs（未压缩的 ext4 整盘镜像）的检查器：截留超级块，并在全部字节里找 marker
// （镜像版本标记，形如 lgvm1{<版本>|}lgvm1，见 vmd.ImageMarkerPrefix / ImageMarkerSuffix）。
func NewRootfsChecker(marker []byte) Checker {
	return &rootfsChecker{marker: NewMarkerScanner(marker)}
}

func (c *rootfsChecker) Write(p []byte) (int, error) {
	if c.sbN < superblockSize {
		// 本块覆盖的整盘区间 [off, off+len(p)) 与超级块区间的交集。
		start := int64(superblockOffset + c.sbN)
		if end := c.off + int64(len(p)); start < end && start >= c.off {
			c.sbN += copy(c.sb[c.sbN:], p[start-c.off:])
		}
	}
	c.off += int64(len(p))
	c.marker.Write(p)
	return len(p), nil
}

func (c *rootfsChecker) Check() error {
	if err := CheckExt4Superblock(c.sb[:c.sbN]); err != nil {
		return err
	}
	if !c.marker.Found() {
		return invalid("rootfs 里没有该版本的镜像标记")
	}
	return nil
}

// ---- 标记扫描 ----

// MarkerScanner 在流过的字节里找一段固定标记（跨 Write 边界也能认出），找到后不再扫描。
type MarkerScanner struct {
	needle []byte
	tail   []byte // 上一块末尾最多 len(needle)-1 字节
	buf    []byte // 边界拼接用的暂存
	found  bool
}

// NewMarkerScanner 返回找 needle 的扫描器；needle 为空时恒为未找到。
func NewMarkerScanner(needle []byte) *MarkerScanner {
	n := append([]byte(nil), needle...)
	return &MarkerScanner{needle: n, tail: make([]byte, 0, len(n)), buf: make([]byte, 0, 2*len(n))}
}

// Write 扫描 p；从不报错。
func (s *MarkerScanner) Write(p []byte) (int, error) {
	if s.found || len(s.needle) == 0 {
		return len(p), nil
	}
	keep := len(s.needle) - 1
	if len(s.tail) > 0 {
		head := p
		if len(head) > keep {
			head = head[:keep]
		}
		s.buf = append(append(s.buf[:0], s.tail...), head...)
		if bytes.Contains(s.buf, s.needle) {
			s.found = true
			return len(p), nil
		}
	}
	if bytes.Contains(p, s.needle) {
		s.found = true
		return len(p), nil
	}
	if keep == 0 {
		return len(p), nil
	}
	if len(p) >= keep {
		s.tail = append(s.tail[:0], p[len(p)-keep:]...)
	} else {
		s.tail = append(s.tail, p...)
		if over := len(s.tail) - keep; over > 0 {
			s.tail = append(s.tail[:0], s.tail[over:]...)
		}
	}
	return len(p), nil
}

// Found 报告是否已经见到标记。
func (s *MarkerScanner) Found() bool { return s.found }

// ---- gzip 流式核对 ----

type hashingReader struct {
	r   io.Reader
	h   hash.Hash
	n   int64
	err error // 上游读错误（不含 io.EOF）
}

func (h *hashingReader) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	if n > 0 {
		h.h.Write(p[:n])
		h.n += int64(n)
	}
	if err != nil && err != io.EOF && h.err == nil {
		h.err = err
	}
	return n, err
}

type trackingWriter struct {
	w   io.Writer
	err error
}

func (t *trackingWriter) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	if err != nil && t.err == nil {
		t.err = err
	}
	return n, err
}

// Gunzip 从 r 读一段 gzip 流、解压，核对压缩流（gz）与解压结果（raw）各自的精确长度与 SHA-256，
// 解压出的字节依次写给 w（nil = 丢弃）与 check（nil = 不做形状检查）。任一侧超过声明长度立即停止。
//
// 结论的优先级：上游读错误或 w 写错误原样返回；长度或摘要不符回 ErrDigestMismatch；gzip 损坏或
// 形状不对回 ErrInvalid（都可用 errors.Is 判别）。只有返回 nil 时写给 w 的字节才可信——调用方把 w
// 接在临时文件上，成功后再改名。
func Gunzip(r io.Reader, gz, raw Digest, w io.Writer, check Checker) error {
	if !gz.valid() || !raw.valid() {
		return errors.New("镜像清单的长度或摘要形态不对")
	}
	in := &hashingReader{r: io.LimitReader(r, gz.Size+1), h: sha256.New()}
	zr, err := gzip.NewReader(in)
	if err != nil {
		if in.err != nil {
			return in.err
		}
		if in.n > gz.Size {
			return ErrDigestMismatch
		}
		return invalid("不是合法的 gzip 流")
	}
	outHash := sha256.New()
	sinks := []io.Writer{outHash}
	var tw *trackingWriter
	if w != nil {
		tw = &trackingWriter{w: w}
		sinks = append(sinks, tw)
	}
	if check != nil {
		sinks = append(sinks, check)
	}
	n, err := io.Copy(io.MultiWriter(sinks...), io.LimitReader(zr, raw.Size+1))
	switch {
	case tw != nil && tw.err != nil:
		return tw.err
	case in.err != nil:
		return in.err
	case in.n > gz.Size || n > raw.Size:
		return ErrDigestMismatch
	case err != nil:
		return invalid("gzip 流损坏或不完整")
	}
	// 解压到了流尾：压缩流也必须恰好读完（多成员 gzip 由 gzip.Reader 连读到上游 EOF）。
	if _, err := io.Copy(io.Discard, in); err != nil {
		return err
	}
	if in.n != gz.Size || hex.EncodeToString(in.h.Sum(nil)) != gz.SHA256 {
		return ErrDigestMismatch
	}
	if n != raw.Size || hex.EncodeToString(outHash.Sum(nil)) != raw.SHA256 {
		return ErrDigestMismatch
	}
	if check != nil {
		return check.Check()
	}
	return nil
}
