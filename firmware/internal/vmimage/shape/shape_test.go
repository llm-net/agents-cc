package shape

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func digestOf(b []byte) Digest {
	sum := sha256.Sum256(b)
	return Digest{Size: int64(len(b)), SHA256: hex.EncodeToString(sum[:])}
}

func gz(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// fakeKernel 是一个只有 ELF 头有意义的「内核」。
func fakeKernel(machine elf.Machine, typ elf.Type, size int) []byte {
	b := make([]byte, size)
	copy(b, elf.ELFMAG)
	b[elf.EI_CLASS] = byte(elf.ELFCLASS64)
	b[elf.EI_DATA] = byte(elf.ELFDATA2LSB)
	b[elf.EI_VERSION] = byte(elf.EV_CURRENT)
	binary.LittleEndian.PutUint16(b[16:], uint16(typ))
	binary.LittleEndian.PutUint16(b[18:], uint16(machine))
	return b
}

// fakeRootfs 是一个只有 ext4 超级块与版本标记有意义的「rootfs」；marker 放在 at 处。
func fakeRootfs(size int, incompat uint32, marker string, at int) []byte {
	b := make([]byte, size)
	sb := b[superblockOffset : superblockOffset+superblockSize]
	binary.LittleEndian.PutUint16(sb[sbMagic:], ext4Magic)
	binary.LittleEndian.PutUint32(sb[sbRevLevel:], 1)
	binary.LittleEndian.PutUint32(sb[sbFeatureIncompat:], incompat)
	binary.LittleEndian.PutUint32(sb[sbLogBlockSize:], 2)
	if marker != "" {
		copy(b[at:], marker)
	}
	return b
}

const marker = "lgvm1{2610011200-abcd|}lgvm1"

func feed(c io.Writer, b []byte, chunk int) {
	for len(b) > 0 {
		n := min(chunk, len(b))
		c.Write(b[:n])
		b = b[n:]
	}
}

func TestKernelChecker(t *testing.T) {
	good := fakeKernel(elf.EM_X86_64, elf.ET_EXEC, 4096)
	for _, chunk := range []int{1, 7, 63, 64, 4096} {
		c := NewKernelChecker()
		feed(c, good, chunk)
		if err := c.Check(); err != nil {
			t.Fatalf("chunk %d: 合格内核被拒: %v", chunk, err)
		}
	}
	bad := map[string][]byte{
		"arm64":   fakeKernel(elf.EM_AARCH64, elf.ET_EXEC, 4096),
		"dyn":     fakeKernel(elf.EM_X86_64, elf.ET_DYN, 4096),
		"rel":     fakeKernel(elf.EM_X86_64, elf.ET_REL, 4096),
		"short":   fakeKernel(elf.EM_X86_64, elf.ET_EXEC, 4096)[:63],
		"bzImage": append([]byte("MZ"), make([]byte, 4094)...),
	}
	b32 := fakeKernel(elf.EM_X86_64, elf.ET_EXEC, 4096)
	b32[elf.EI_CLASS] = byte(elf.ELFCLASS32)
	bad["32bit"] = b32
	for name, b := range bad {
		c := NewKernelChecker()
		feed(c, b, 13)
		if err := c.Check(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: 应判为不合格，得到 %v", name, err)
		}
	}
}

func TestRootfsChecker(t *testing.T) {
	good := fakeRootfs(64<<10, incompatExtents|0x2, marker, 40000)
	for _, chunk := range []int{1, 100, 1023, 1024, 1025, 3000, 64 << 10} {
		c := NewRootfsChecker([]byte(marker))
		feed(c, good, chunk)
		if err := c.Check(); err != nil {
			t.Fatalf("chunk %d: 合格 rootfs 被拒: %v", chunk, err)
		}
	}
	cases := map[string][]byte{
		"ext3":      fakeRootfs(64<<10, 0x2, marker, 40000),
		"no marker": fakeRootfs(64<<10, incompatExtents, "", 0),
		"other ver": fakeRootfs(64<<10, incompatExtents, "lgvm1{2610011200-ffff|}lgvm1", 40000),
		"truncated": fakeRootfs(64<<10, incompatExtents, marker, 40000)[:1500],
		"not ext":   append(make([]byte, 2048), []byte(marker)...),
	}
	for name, b := range cases {
		c := NewRootfsChecker([]byte(marker))
		feed(c, b, 777)
		if err := c.Check(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: 应判为不合格，得到 %v", name, err)
		}
	}
}

func TestMarkerScannerAcrossBoundaries(t *testing.T) {
	needle := []byte(marker)
	for at := 0; at < 80; at++ {
		b := make([]byte, 120)
		copy(b[at:], needle)
		for chunk := 1; chunk <= len(needle)+2; chunk++ {
			s := NewMarkerScanner(needle)
			feed(s, b, chunk)
			if !s.Found() {
				t.Fatalf("at=%d chunk=%d: 没找到标记", at, chunk)
			}
		}
	}
	// 只差一个字节不算。
	s := NewMarkerScanner(needle)
	feed(s, []byte(strings.Repeat("x", 50)+marker[:len(marker)-1]+"X"), 5)
	if s.Found() {
		t.Fatal("不完整的标记不应命中")
	}
	if NewMarkerScanner(nil).Write([]byte("abc")); NewMarkerScanner(nil).Found() {
		t.Fatal("空标记恒为未找到")
	}
}

func TestGunzip(t *testing.T) {
	raw := fakeKernel(elf.EM_X86_64, elf.ET_EXEC, 200<<10)
	for i := 64; i < len(raw); i++ {
		raw[i] = byte(i * 7)
	}
	z := gz(t, raw)
	gzd, rawd := digestOf(z), digestOf(raw)

	t.Run("ok", func(t *testing.T) {
		var out bytes.Buffer
		if err := Gunzip(iotest.HalfReader(bytes.NewReader(z)), gzd, rawd, &out, NewKernelChecker()); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(out.Bytes(), raw) {
			t.Fatal("解压结果不对")
		}
		if err := Gunzip(bytes.NewReader(z), gzd, rawd, nil, nil); err != nil {
			t.Fatalf("w 与 check 都可省: %v", err)
		}
	})
	t.Run("digest mismatch", func(t *testing.T) {
		cases := map[string]struct{ gz, raw Digest }{
			"gz sha":    {Digest{gzd.Size, rawd.SHA256}, rawd},
			"gz short":  {Digest{gzd.Size - 1, gzd.SHA256}, rawd},
			"gz long":   {Digest{gzd.Size + 1, gzd.SHA256}, rawd},
			"raw sha":   {gzd, Digest{rawd.Size, gzd.SHA256}},
			"raw short": {gzd, Digest{rawd.Size - 1, rawd.SHA256}},
			"raw long":  {gzd, Digest{rawd.Size + 1, rawd.SHA256}},
		}
		for name, c := range cases {
			err := Gunzip(bytes.NewReader(z), c.gz, c.raw, nil, NewKernelChecker())
			if !errors.Is(err, ErrDigestMismatch) {
				t.Errorf("%s: 应判摘要不符，得到 %v", name, err)
			}
		}
		// 压缩流后面多一段垃圾：要么 gzip 报错、要么长度不符，不能通过。
		junk := append(append([]byte{}, z...), 'x')
		if err := Gunzip(bytes.NewReader(junk), digestOf(junk), rawd, nil, nil); err == nil {
			t.Error("gzip 流尾部有垃圾不应通过")
		}
	})
	t.Run("invalid", func(t *testing.T) {
		notGz := bytes.Repeat([]byte("x"), 100)
		if err := Gunzip(bytes.NewReader(notGz), digestOf(notGz), rawd, nil, nil); !errors.Is(err, ErrInvalid) {
			t.Errorf("不是 gzip 应判不合格: %v", err)
		}
		trunc := z[:len(z)/2]
		if err := Gunzip(bytes.NewReader(trunc), digestOf(trunc), rawd, nil, nil); !errors.Is(err, ErrInvalid) {
			t.Errorf("截断的 gzip 应判不合格: %v", err)
		}
		arm := fakeKernel(elf.EM_AARCH64, elf.ET_EXEC, 4096)
		za := gz(t, arm)
		if err := Gunzip(bytes.NewReader(za), digestOf(za), digestOf(arm), nil, NewKernelChecker()); !errors.Is(err, ErrInvalid) {
			t.Errorf("摘要对、形状错也应拒绝: %v", err)
		}
	})
	t.Run("io errors pass through", func(t *testing.T) {
		boom := errors.New("boom")
		if err := Gunzip(iotest.TimeoutReader(bytes.NewReader(z)), gzd, rawd, nil, nil); !errors.Is(err, iotest.ErrTimeout) {
			t.Errorf("上游读错误应原样返回: %v", err)
		}
		if err := Gunzip(bytes.NewReader(z), gzd, rawd, failWriter{boom}, nil); !errors.Is(err, boom) {
			t.Errorf("下游写错误应原样返回: %v", err)
		}
	})
	t.Run("bad digests", func(t *testing.T) {
		if err := Gunzip(bytes.NewReader(z), Digest{}, rawd, nil, nil); err == nil || errors.Is(err, ErrDigestMismatch) {
			t.Errorf("清单摘要形态不对应单独报错: %v", err)
		}
	})
	t.Run("rootfs", func(t *testing.T) {
		fs := fakeRootfs(256<<10, incompatExtents, marker, 200<<10)
		zf := gz(t, fs)
		if err := Gunzip(bytes.NewReader(zf), digestOf(zf), digestOf(fs), nil, NewRootfsChecker([]byte(marker))); err != nil {
			t.Fatal(err)
		}
		if err := Gunzip(bytes.NewReader(zf), digestOf(zf), digestOf(fs), nil, NewRootfsChecker([]byte("lgvm1{2610011200-0000|}lgvm1"))); !errors.Is(err, ErrInvalid) {
			t.Fatalf("版本标记不符应拒绝: %v", err)
		}
	})
}

type failWriter struct{ err error }

func (f failWriter) Write([]byte) (int, error) { return 0, f.err }
