package vmdtest

// Builders for fake artifacts (a Firecracker release tarball whose binaries are minimal x86-64 ELF headers that the
// fake `--version` understands; VM image parts with an ext4 superblock magic and the version marker), device-style VM
// identities (OpenSSH ed25519 host key + authorized_keys line), and a ready vmd.Server on a FakeSystem.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"debug/elf"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/llm-net/llm-gate/firmware/internal/vmd"
)

// ELF is a 64-byte ELF64 header for the machine (enough for debug/elf; not a runnable program).
func ELF(machine elf.Machine, typ elf.Type) []byte {
	b := make([]byte, 64)
	copy(b[:4], []byte{0x7f, 'E', 'L', 'F'})
	b[4] = byte(elf.ELFCLASS64)
	b[5] = byte(elf.ELFDATA2LSB)
	b[6] = byte(elf.EV_CURRENT)
	binary.LittleEndian.PutUint16(b[16:], uint16(typ))
	binary.LittleEndian.PutUint16(b[18:], uint16(machine))
	binary.LittleEndian.PutUint32(b[20:], uint32(elf.EV_CURRENT))
	binary.LittleEndian.PutUint16(b[52:], 64)
	binary.LittleEndian.PutUint16(b[54:], 56)
	binary.LittleEndian.PutUint16(b[58:], 64)
	return b
}

// FirecrackerBinary is a fake firecracker / jailer binary (kind "firecracker" or "jailer") reporting version.
func FirecrackerBinary(kind, version string) []byte {
	return append(ELF(elf.EM_X86_64, elf.ET_EXEC), []byte("\n"+fakeMarker+kind+":"+version+"\n")...)
}

// TarEntry is one entry of a hand-built tarball.
type TarEntry struct {
	Name     string
	Type     byte
	Body     []byte
	Linkname string
}

// Tgz builds a gzip'd tarball.
func Tgz(entries []TarEntry) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, e := range entries {
		typ := e.Type
		if typ == 0 {
			typ = tar.TypeReg
		}
		hdr := &tar.Header{Name: e.Name, Typeflag: typ, Mode: 0o755, Size: int64(len(e.Body)), Linkname: e.Linkname, ModTime: time.Unix(1700000000, 0)}
		if typ != tar.TypeReg {
			hdr.Size = 0
		}
		tw.WriteHeader(hdr)
		if typ == tar.TypeReg {
			tw.Write(e.Body)
		}
	}
	tw.Close()
	zw.Close()
	return buf.Bytes()
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// FirecrackerRelease builds an official-shaped release tarball for version (x86_64) and its artifact description.
func FirecrackerRelease(version string) ([]byte, vmd.FirecrackerArtifact) {
	fc, jailer := FirecrackerBinary("firecracker", version), FirecrackerBinary("jailer", version)
	dir := "release-v" + version + "-x86_64/"
	tgz := Tgz([]TarEntry{
		{Name: dir, Type: tar.TypeDir},
		{Name: dir + "firecracker-v" + version + "-x86_64", Body: fc},
		{Name: dir + "jailer-v" + version + "-x86_64", Body: jailer},
		{Name: dir + "seccompiler-bin-v" + version + "-x86_64", Body: []byte("other tool")},
		{Name: dir + "firecracker", Type: tar.TypeSymlink, Linkname: "../../etc/passwd"},
		{Name: dir + "LICENSE", Body: []byte("Apache-2.0\n")},
	})
	return tgz, ArtifactFor(version, tgz, fc, jailer)
}

// ArtifactFor describes a Firecracker tarball whose two expected files have the given bodies.
func ArtifactFor(version string, tgz, fc, jailer []byte) vmd.FirecrackerArtifact {
	dir := "release-v" + version + "-x86_64/"
	return vmd.FirecrackerArtifact{
		Version: version, Arch: "x86_64", URL: vmd.OfficialFirecrackerURL(version, "x86_64"),
		Size: int64(len(tgz)), SHA256: digest(tgz),
		Firecracker: vmd.FileDigest{Path: dir + "firecracker-v" + version + "-x86_64", Size: int64(len(fc)), SHA256: digest(fc)},
		Jailer:      vmd.FileDigest{Path: dir + "jailer-v" + version + "-x86_64", Size: int64(len(jailer)), SHA256: digest(jailer)},
	}
}

func gz(b []byte) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write(b)
	zw.Close()
	return buf.Bytes()
}

// Rootfs is a fake ext4 rootfs: mostly zeros, the superblock magic at 1080 and the version marker in the middle.
func Rootfs(version string) []byte {
	b := make([]byte, 256<<10)
	binary.LittleEndian.PutUint16(b[1080:], 0xEF53)
	copy(b[100000:], vmd.ImageMarkerPrefix+version+vmd.ImageMarkerSuffix)
	return b
}

// Kernel is a fake x86-64 vmlinux.
func Kernel() []byte {
	return append(ELF(elf.EM_X86_64, elf.ET_EXEC), bytes.Repeat([]byte{0x90}, 4096)...)
}

// ImageParts builds both gzip'd parts of a VM image and its artifact description (URLs under example.invalid).
func ImageParts(version string) (kernelGz, rootfsGz []byte, a vmd.ImageArtifact) {
	return ImagePartsFrom(version, Kernel(), Rootfs(version))
}

// ImagePartsFrom is ImageParts with given raw bodies.
func ImagePartsFrom(version string, kernel, rootfs []byte) (kernelGz, rootfsGz []byte, a vmd.ImageArtifact) {
	kernelGz, rootfsGz = gz(kernel), gz(rootfs)
	base := "https://example.invalid/vm-image/" + version + "/"
	a = vmd.ImageArtifact{
		Version: version, Arch: "x86_64",
		Kernel: vmd.ImagePart{URL: base + "vmlinux.gz", GzSize: int64(len(kernelGz)), GzSHA256: digest(kernelGz), Size: int64(len(kernel)), SHA256: digest(kernel)},
		Rootfs: vmd.ImagePart{URL: base + "rootfs.ext4.gz", GzSize: int64(len(rootfsGz)), GzSHA256: digest(rootfsGz), Size: int64(len(rootfs)), SHA256: digest(rootfs)},
	}
	return
}

// ArtifactParam encodes an artifact for the ?artifact= query parameter (base64url JSON).
func ArtifactParam(a any) string {
	raw, _ := json.Marshal(a)
	return base64.RawURLEncoding.EncodeToString(raw)
}

// VMIdentity is what the device generates for a new VM: the SSH host key pair and the authorized_keys line.
type VMIdentity struct {
	HostKeyPrivate string
	HostKeyPublic  string
	Signer         ssh.Signer
}

// NewIdentity generates an ed25519 host key the way the device does (OpenSSH PEM, no comment).
func NewIdentity(t testing.TB) VMIdentity {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return VMIdentity{
		HostKeyPrivate: string(pem.EncodeToMemory(block)),
		HostKeyPublic:  strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))),
		Signer:         signer,
	}
}

// AuthorizedKey is a device-certificate-style authorized_keys line (with the llmgate-agent comment).
func AuthorizedKey(t testing.TB) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, _ := ssh.NewPublicKey(pub)
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " llmgate-agent"
}

// CreateRequest is a valid vmd.CreateVMRequest with small specs and a fresh identity.
func CreateRequest(t testing.TB, id string) vmd.CreateVMRequest {
	ident := NewIdentity(t)
	return vmd.CreateVMRequest{
		ID: id, Hostname: "ws-" + id, VCPUs: 2, MemoryMiB: 4096, DiskGiB: 32,
		HostKeyPrivate: ident.HostKeyPrivate, HostKeyPublic: ident.HostKeyPublic, AuthorizedKey: AuthorizedKey(t),
	}
}

// ServerOptions tunes NewServer.
type ServerOptions struct {
	Node Options
	// User is the SSH user vmd is installed for (default "dev").
	User string
	// NoWatchdog leaves the watchdog loop off (tests call WatchdogPass directly).
	NoWatchdog bool
	// UploadIdle is vmd's upload stall limit (0 = vmd's default).
	UploadIdle time.Duration
}

// NewServer installs vmd on a fresh fake node (through vmd.Install, systemd faked) and starts a vmd.Server with short
// timeouts. The server is stopped and every VM unit halted at test cleanup.
func NewServer(t testing.TB, o ServerOptions) (*vmd.Server, *FakeSystem) {
	t.Helper()
	f := New(t, o.Node)
	if o.User == "" {
		o.User = "dev"
	}
	if _, err := vmd.Install(context.Background(), f, vmd.InstallOptions{User: o.User}); err != nil {
		t.Fatalf("vmd install: %v", err)
	}
	wd := time.Duration(-1)
	if !o.NoWatchdog {
		wd = 50 * time.Millisecond
	}
	srv, err := vmd.New(vmd.Options{
		Sys: f, Version: "fake", Logger: slog.New(slog.DiscardHandler),
		BootTimeout: 3 * time.Second, StopTimeout: 2 * time.Second, PollInterval: 10 * time.Millisecond,
		WatchdogInterval: wd, WatchdogGrace: time.Millisecond, WatchdogFailures: 2, WatchdogTimeout: 200 * time.Millisecond,
		UploadIdle: o.UploadIdle,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	t.Cleanup(func() { f.StopAll(); srv.Stop() })
	return srv, f
}

// Provision uploads a Firecracker release and a complete VM image to the vmd behind h.
func Provision(t testing.TB, h http.Handler, fcVersion, imageVersion string) {
	t.Helper()
	tgz, fa := FirecrackerRelease(fcVersion)
	if rec := Do(h, http.MethodPut, "/v1/firecracker/upload?artifact="+ArtifactParam(fa), bytes.NewReader(tgz)); rec.Code != 200 {
		t.Fatalf("firecracker upload: %d %s", rec.Code, rec.Body)
	}
	k, r, ia := ImageParts(imageVersion)
	for part, body := range map[string][]byte{"kernel": k, "rootfs": r} {
		if rec := Do(h, http.MethodPut, "/v1/images/upload?part="+part+"&artifact="+ArtifactParam(ia), bytes.NewReader(body)); rec.Code != 200 {
			t.Fatalf("image upload %s: %d %s", part, rec.Code, rec.Body)
		}
	}
}

// Do sends one request to h and records the response.
func Do(h http.Handler, method, path string, body io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, body)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// DoJSON sends v as JSON.
func DoJSON(h http.Handler, method, path string, v any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(v)
	return Do(h, method, path, bytes.NewReader(raw))
}
