package devhost

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Run the actual POSIX probe with an isolated PATH: FFmpeg's build details and
// stderr must not become the version, and a missing binary must remain absent.
func TestFFmpegProbeScript(t *testing.T) {
	dir := t.TempDir()
	head, err := exec.LookPath("head")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(head, filepath.Join(dir, "head")); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n[ \"$1\" = -version ] || exit 1\nprintf 'ffmpeg version test-build\\nconfiguration: test\\n'\necho diagnostic >&2\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, installed := range []bool{true, false} {
		if !installed {
			if err := os.Remove(binary); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("/bin/sh", "-c", probeScript)
		cmd.Env = []string{"PATH=" + dir, "HOME=" + dir}
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		got := parseProbe(nil, string(out)).Studio.FFmpeg.ToolPackage
		want := ToolPackage{}
		if installed {
			want = ToolPackage{Installed: true, Version: "ffmpeg version test-build"}
		}
		if got != want {
			t.Fatalf("installed=%v: got %+v, want %+v", installed, got, want)
		}
	}
}

func TestStudioProbeCapabilities(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"head", "awk", "sort"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, script string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	probe := func() StudioTools {
		t.Helper()
		cmd := exec.Command("/bin/sh", "-s")
		cmd.Env = []string{"PATH=" + dir, "HOME=" + dir}
		cmd.Stdin = strings.NewReader(probeScript)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(out), "configuration:") {
			t.Fatalf("unexpected build details: %s", out)
		}
		return parseProbe(nil, string(out)).Studio
	}
	write("ffmpeg", `case "$*" in
  -version) printf 'ffmpeg version sample\nconfiguration: ignored\n';;
  *-encoders) printf ' V....D h264_v4l2m2m hardware\n A..... aac audio\n';;
  *-filters) printf ' ... subtitles V->V Render subtitles\n';;
  *) exit 1;;
esac`)
	write("ffprobe", "exit 0")
	write("fc-list", `printf 'Noto Sans CJK SC\nNoto Sans CJK SC\nNoto Serif CJK SC\n'`)
	write("convert", `echo 'Version: ImageMagick 6.9 test'`)
	st := probe()
	if !st.Ready || !st.ImageMagick.Installed || st.FontsCJK.Count != 2 || st.FontsCJK.Family != "Noto Sans CJK SC" {
		t.Fatalf("full probe: %+v", st)
	}
	// Prefer magick to convert, but ignore unrelated executables with the same name.
	write("magick", `echo 'Version: ImageMagick 7.1 test'`)
	if got := probe().ImageMagick.Version; !strings.Contains(got, "7.1") {
		t.Fatal(got)
	}
	for _, name := range []string{"magick", "convert"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if st := probe(); !st.Ready || st.ImageMagick.Installed {
		t.Fatalf("optional program affects readiness: %+v", st)
	}
	write("ffmpeg", `case "$*" in
  -version) echo 'ffmpeg version limited';;
  *-encoders) printf ' V....D libx264 encoder\n A..... aac audio\n';;
  *-filters) printf ' ... scale V->V Scale\n';;
esac`)
	if st := probe(); st.Ready || !st.FFmpeg.H264 || st.FFmpeg.Subtitles {
		t.Fatalf("missing subtitles: %+v", st)
	}
	if err := os.Remove(filepath.Join(dir, "fc-list")); err != nil {
		t.Fatal(err)
	}
	if st := probe(); st.FontsCJK.Count != 0 || st.FontsCJK.Family != "" {
		t.Fatalf("missing fontconfig: %+v", st)
	}
}

func TestStudioReadyRequiresEachCapability(t *testing.T) {
	full := "ffmpeg_version=ffmpeg test\nffprobe=yes\nffmpeg_h264=yes\nffmpeg_aac=yes\nffmpeg_subtitles=yes\nfonts_cjk_count=1\n"
	for _, line := range strings.Split(strings.TrimSpace(full), "\n") {
		st := parseProbe(nil, strings.ReplaceAll(full, line+"\n", "")).Studio
		if st.Ready {
			t.Errorf("ready without %s", line)
		}
	}
	if !parseProbe(nil, full).Studio.Ready {
		t.Fatal("complete capabilities should be ready")
	}
}

// 真探测脚本：antigravity 在 PATH 上找 agy（cursor 找 cursor-agent），关联表里的
// antigravity 一行照常读出，api_key 不经过输出。
func TestDevToolProbeScriptFindsAgy(t *testing.T) {
	dir := t.TempDir()
	for _, tool := range []string{"head", "sed", "grep", "awk"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skip(tool + " missing")
		}
		if err := os.Symlink(p, filepath.Join(dir, tool)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"agy", "cursor-agent", "antigravity"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfgDir := filepath.Join(dir, ".config", "gate")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := `{
  "schema_version": 1,
  "base_url": "http://192.168.1.10",
  "api_key": "sk_example_only_never_real",
  "tools": {
    "antigravity": {
      "binary_path": "/home/dev/.config/gate/tools/antigravity/bin/agy",
      "detected_version": "1.2.11",
      "origin": "gate"
    }
  }
}
`
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", probeScript)
	cmd.Env = []string{"PATH=" + dir, "HOME=" + dir}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "sk_example_only_never_real") {
		t.Fatalf("probe output carried the key: %s", out)
	}
	tools := parseProbe(nil, string(out))
	byName := map[string]ToolDev{}
	for _, d := range tools.DevTools {
		byName[d.Name] = d
	}
	ag := byName["antigravity"]
	if !ag.Linked || ag.Path != "/home/dev/.config/gate/tools/antigravity/bin/agy" || ag.Version != "1.2.11" || ag.Origin != "gate" ||
		ag.Found != filepath.Join(dir, "agy") {
		t.Fatalf("antigravity = %+v\n%s", ag, out)
	}
	if byName["cursor"].Found != filepath.Join(dir, "cursor-agent") {
		t.Fatalf("cursor = %+v", byName["cursor"])
	}
}

// A self-installed Claude Code lives in ~/.local/bin, which a non-login shell's
// PATH often lacks: the probe still reports it as found; PATH wins when both exist.
func TestProbeFindsToolsInLocalBin(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	local := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(local, "claude"), filepath.Join(local, "codex"), filepath.Join(dir, "codex")} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("/bin/sh", "-s")
	cmd.Env = []string{"PATH=" + dir, "HOME=" + home}
	cmd.Stdin = strings.NewReader(probeScript)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]string{}
	for _, dev := range parseProbe(nil, string(out)).DevTools {
		found[dev.Name] = dev.Found
	}
	if found["claude"] != filepath.Join(local, "claude") || found["codex"] != filepath.Join(dir, "codex") || found["grok"] != "" {
		t.Fatalf("found = %v", found)
	}
}

// 用真的 sh 跑读 gate 配置那一段：报地址、「有 Key」与 Key 的 SHA-256 摘要（与设备库里的同一形态），输出里没有
// Key 明文；整份探测与只读 gate Key 的小探测是同一段。
func TestGateKeyProbeScript(t *testing.T) {
	if _, err := exec.LookPath("sha256sum"); err != nil {
		if _, err := exec.LookPath("shasum"); err != nil {
			t.Skip("本机没有 sha256sum / shasum")
		}
	}
	home := t.TempDir()
	const key = "sk_FakeGateKeyForProbeOnly0123456789abcdefghij"
	if err := os.MkdirAll(filepath.Join(home, ".config", "gate"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := "{\n  \"schema_version\": 1,\n  \"base_url\": \"http://10.0.0.1\",\n  \"api_key\": \"" + key + "\",\n  \"tools\": {}\n}\n"
	if err := os.WriteFile(filepath.Join(home, ".config", "gate", "config.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(key))
	for _, script := range []string{gateKeyScript, probeScript} {
		cmd := exec.Command("/bin/sh", "-s")
		cmd.Stdin = strings.NewReader(script)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home}
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(out), key) {
			t.Fatalf("探测输出带了 Key 明文：%q", out)
		}
		g := parseProbe(nil, string(out)).Gate
		if !g.Configured || g.BaseURL != "http://10.0.0.1" || g.KeyDigest != hex.EncodeToString(sum[:]) {
			t.Fatalf("gate 读数 = %+v", g)
		}
	}
	// 没有 Key：不报摘要。
	if err := os.WriteFile(filepath.Join(home, ".config", "gate", "config.json"), []byte("{\n  \"base_url\": \"http://10.0.0.1\",\n  \"api_key\": \"\"\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-s")
	cmd.Stdin = strings.NewReader(gateKeyScript)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if g := parseProbe(nil, string(out)).Gate; g.Configured || g.KeyDigest != "" {
		t.Fatalf("没有 Key 时 = %+v", g)
	}
}
