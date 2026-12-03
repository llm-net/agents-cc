package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// antigravityDeviceState 驱动假设备：订阅两开关、/agents/antigravity/v1/models 的应答，
// 以及匿名公开面 /antigravity-helper/cli/* 的文件表。
type antigravityDeviceState struct {
	mu                    sync.Mutex
	configured, available bool
	modelsStatus          int    // 0 = 200
	modelsBody            string // 空 = 缺省两条（一内置一自定义）
	cliFiles              map[string][]byte
	cliHits               map[string]int
}

func (s *antigravityDeviceState) hits(rel string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cliHits[rel]
}

func newAntigravityDeviceServer(t *testing.T, state *antigravityDeviceState) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rel, ok := strings.CutPrefix(r.URL.Path, "/antigravity-helper/cli/"); ok {
			if r.Header.Get("Authorization") != "" {
				t.Errorf("public antigravity CLI request carried Authorization")
			}
			state.mu.Lock()
			if state.cliHits == nil {
				state.cliHits = map[string]int{}
			}
			state.cliHits[rel]++
			body, ok := state.cliFiles[rel]
			state.mu.Unlock()
			if ok {
				_, _ = w.Write(body)
				return
			}
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+fakeKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/gate-helper/v1/config":
			fmt.Fprintf(w, `{"schema_version":1,"revision":1,"subscriptions":[{"provider":"antigravity","configured":%t,"available":%t,"default_model":""}],"tools":{"codex":{"default_model":"","models":[]},"antigravity":{"default_model":"","models":[]},"opencode":{"default_model":"","models":[]}}}`,
				state.configured, state.available)
		case "/agents/antigravity/v1/models":
			if state.modelsStatus != 0 {
				w.WriteHeader(state.modelsStatus)
				return
			}
			body := state.modelsBody
			if body == "" {
				body = `{"object":"list","data":[{"id":"gemini-3.8-flash-high","display_name":"Gemini 3.8 Flash (High)","cli_builtin":true,"quota_group":"gemini"},{"id":"claude-sonnet-4-6-thinking","display_name":"Claude Sonnet 4.6 (Thinking)","cli_builtin":false,"quota_group":"claude_gpt"}]}`
			}
			_, _ = fmt.Fprint(w, body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newAntigravityApp(t *testing.T, base string) *app {
	t.Helper()
	return &app{root: t.TempDir(), cfg: config{SchemaVersion: 1, BaseURL: base, APIKey: fakeKey, Tools: map[string]toolState{}},
		hc: newHTTPClient(), out: &bytes.Buffer{}, err: &bytes.Buffer{}}
}

// fakeAgyScript 仿真 agy：--version 打裸版本串（真机形态），透传启动时回显参数与环境。
func fakeAgyScript(version string) string {
	return `#!/bin/sh
if [ "$1" = "--version" ]; then echo '` + version + `'; exit 0; fi
printf 'args=%s\n' "$*"
printf 'key=%s\n' "$GEMINI_API_KEY"
printf 'base=%s\n' "$GOOGLE_GEMINI_BASE_URL"
printf 'autoupdate=%s\n' "$AGY_CLI_DISABLE_AUTO_UPDATE"
printf 'google_api_key=%s\n' "${GOOGLE_API_KEY-unset}"
printf 'vertex=%s\n' "${GOOGLE_GENAI_USE_VERTEXAI-unset}"
printf 'project=%s\n' "${GOOGLE_CLOUD_PROJECT-unset}"
printf 'gateway=%s\n' "${AGY_GATEWAY_URL-unset}"
printf 'appdata=%s\n' "${ANTIGRAVITY_APP_DATA_DIR-unset}"
printf 'creds=%s\n' "${GOOGLE_APPLICATION_CREDENTIALS-unset}"
`
}

func writeFakeAgy(t *testing.T, version string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(path, []byte(fakeAgyScript(version)), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

type agyTarEntry struct {
	name     string
	typeflag byte
	body     string
	link     string
}

func agyTarGz(t *testing.T, entries []agyTarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.typeflag, Mode: 0o755, Linkname: e.link}
		if e.typeflag == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sha512Hex(b []byte) string {
	sum := sha512.Sum512(b)
	return hex.EncodeToString(sum[:])
}

func TestAntigravityPlatformMatrix(t *testing.T) {
	cases := []struct {
		goos, goarch string
		musl         bool
		key, asset   string
	}{
		{"linux", "amd64", false, "linux_amd64", "linux-x64/cli_linux_x64.tar.gz"},
		{"linux", "amd64", true, "linux_amd64_musl", "linux-x64-musl/cli_linux_x64_musl.tar.gz"},
		{"linux", "arm64", false, "linux_arm64", "linux-arm/cli_linux_arm64.tar.gz"},
		{"linux", "arm64", true, "linux_arm64_musl", "linux-arm-musl/cli_linux_arm64_musl.tar.gz"},
		{"darwin", "amd64", false, "darwin_amd64", "darwin-x64/cli_mac_x64.tar.gz"},
		{"darwin", "arm64", true, "darwin_arm64", "darwin-arm/cli_mac_arm64.tar.gz"},
		{"windows", "amd64", false, "windows_amd64", "windows-x64/cli_windows_x64.exe"},
		{"windows", "arm64", false, "windows_arm64", "windows-arm/cli_windows_arm64.exe"},
	}
	for _, tc := range cases {
		key, asset, err := antigravityPlatform(tc.goos, tc.goarch, tc.musl)
		if err != nil || key != tc.key || asset != tc.asset {
			t.Errorf("%s/%s musl=%v: %q %q %v", tc.goos, tc.goarch, tc.musl, key, asset, err)
		}
	}
	for _, bad := range [][2]string{{"freebsd", "amd64"}, {"linux", "386"}, {"windows", "arm"}} {
		if _, _, err := antigravityPlatform(bad[0], bad[1], false); err == nil {
			t.Errorf("%s/%s must be unsupported", bad[0], bad[1])
		}
	}
}

func TestParseAntigravityManifest(t *testing.T) {
	sum := strings.Repeat("ab", 64)
	asset := "linux-x64/cli_linux_x64.tar.gz"
	good := fmt.Sprintf(`{"version":"1.2.11","url":%q,"sha512":%q}`, antigravityPackagePrefix+"1.2.11-6016716732497920/"+asset, sum)
	m, rel, err := parseAntigravityManifest([]byte(good), asset)
	if err != nil || m.Version != "1.2.11" || m.SHA512 != sum || rel != "releases/1.2.11-6016716732497920/"+asset {
		t.Fatalf("good manifest: %+v %q %v", m, rel, err)
	}
	for name, body := range map[string]string{
		"not json":       `{`,
		"bad version":    fmt.Sprintf(`{"version":"latest","url":%q,"sha512":%q}`, antigravityPackagePrefix+"1.2.11-1/"+asset, sum),
		"bad sha":        fmt.Sprintf(`{"version":"1.2.11","url":%q,"sha512":"abc"}`, antigravityPackagePrefix+"1.2.11-1/"+asset),
		"upper sha":      fmt.Sprintf(`{"version":"1.2.11","url":%q,"sha512":%q}`, antigravityPackagePrefix+"1.2.11-1/"+asset, strings.ToUpper(sum)),
		"foreign host":   fmt.Sprintf(`{"version":"1.2.11","url":%q,"sha512":%q}`, "https://evil.invalid/antigravity-public/antigravity-cli/1.2.11-1/"+asset, sum),
		"http":           fmt.Sprintf(`{"version":"1.2.11","url":%q,"sha512":%q}`, "http://storage.googleapis.com/antigravity-public/antigravity-cli/1.2.11-1/"+asset, sum),
		"other platform": fmt.Sprintf(`{"version":"1.2.11","url":%q,"sha512":%q}`, antigravityPackagePrefix+"1.2.11-1/linux-arm/cli_linux_arm64.tar.gz", sum),
		"dir mismatch":   fmt.Sprintf(`{"version":"1.2.11","url":%q,"sha512":%q}`, antigravityPackagePrefix+"1.2.12-1/"+asset, sum),
		"traversal":      fmt.Sprintf(`{"version":"1.2.11","url":%q,"sha512":%q}`, antigravityPackagePrefix+"1.2.11-1/../"+asset, sum),
		"query":          fmt.Sprintf(`{"version":"1.2.11","url":%q,"sha512":%q}`, antigravityPackagePrefix+"1.2.11-1/"+asset+"?x=1", sum),
	} {
		if _, _, err := parseAntigravityManifest([]byte(body), asset); err == nil {
			t.Errorf("%s: manifest must be rejected", name)
		}
	}
}

func TestExtractAntigravityBinaryRejectsHostileArchives(t *testing.T) {
	reg := func(name, body string) agyTarEntry { return agyTarEntry{name: name, typeflag: tar.TypeReg, body: body} }
	extract := func(entries []agyTarEntry) (string, error) {
		path := filepath.Join(t.TempDir(), "cli.tar.gz")
		if err := os.WriteFile(path, agyTarGz(t, entries), 0o600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		err := extractAntigravityBinary(path, &out)
		return out.String(), err
	}
	for _, name := range []string{"antigravity", "./antigravity"} {
		if got, err := extract([]agyTarEntry{reg(name, "binary")}); err != nil || got != "binary" {
			t.Fatalf("%s: %q %v", name, got, err)
		}
	}
	for label, entries := range map[string][]agyTarEntry{
		"extra file":   {reg("antigravity", "binary"), reg("README", "x")},
		"extra before": {reg("notes.txt", "x"), reg("antigravity", "binary")},
		"duplicate":    {reg("antigravity", "a"), reg("antigravity", "b")},
		"symlink":      {{name: "antigravity", typeflag: tar.TypeSymlink, link: "/bin/sh"}},
		"hardlink":     {{name: "antigravity", typeflag: tar.TypeLink, link: "other"}},
		"directory":    {{name: "antigravity/", typeflag: tar.TypeDir}},
		"nested":       {reg("bin/antigravity", "binary")},
		"empty body":   {reg("antigravity", "")},
		"no entries":   {},
	} {
		if _, err := extract(entries); err == nil {
			t.Errorf("%s: archive must be rejected", label)
		}
	}
}

// 受管安装经设备 helper（官方源清空）取清单与包，SHA-512 与 --version 自检通过后落成
// tools/antigravity/bin/agy；清单版本未变时 update 不再下载；SHA-512 不符时保留原程序。
func TestAntigravityManagedInstallUpdateAndChecksumFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixtures")
	}
	key, asset, err := currentAntigravityPlatform()
	if err != nil {
		t.Skip(err)
	}
	pkg := agyTarGz(t, []agyTarEntry{{name: "antigravity", typeflag: tar.TypeReg, body: fakeAgyScript("1.2.11")}})
	manifestRel := "manifests/" + key + ".json"
	pkgRel := "releases/1.2.11-42/" + asset
	manifest := func(version, dir, sum string) []byte {
		return []byte(fmt.Sprintf(`{"version":%q,"url":%q,"sha512":%q}`, version, antigravityPackagePrefix+dir+"/"+asset, sum))
	}
	state := &antigravityDeviceState{configured: true, available: true, cliFiles: map[string][]byte{
		manifestRel: manifest("1.2.11", "1.2.11-42", sha512Hex(pkg)),
		pkgRel:      pkg,
	}}
	srv := newAntigravityDeviceServer(t, state)
	t.Setenv("PATH", t.TempDir())
	a := newAntigravityApp(t, srv.URL)
	if err := a.install("antigravity", false, false); err != nil {
		t.Fatalf("install: %v\n%s", err, a.err.(*bytes.Buffer).String())
	}
	target := filepath.Join(a.root, "tools", "antigravity", "bin", "agy")
	if st := a.cfg.Tools["antigravity"]; st.Origin != "gate" || st.BinaryPath != target || st.DetectedVersion != "1.2.11" {
		t.Fatalf("linked state=%+v", st)
	}
	if state.hits(manifestRel) != 1 || state.hits(pkgRel) != 1 {
		t.Fatalf("device hits=%v", state.cliHits)
	}
	if entries, _ := filepath.Glob(filepath.Join(filepath.Dir(target), ".*")); len(entries) != 0 {
		t.Fatalf("staging leftovers: %v", entries)
	}
	if err := a.install("antigravity", false, true); err != nil {
		t.Fatalf("update: %v", err)
	}
	if state.hits(pkgRel) != 1 || !strings.Contains(a.out.(*bytes.Buffer).String(), "已是官方当前版本 1.2.11") {
		t.Fatalf("same-version update must not download: hits=%d out=%s", state.hits(pkgRel), a.out.(*bytes.Buffer).String())
	}
	before, _ := os.ReadFile(target)

	newPkg := agyTarGz(t, []agyTarEntry{{name: "antigravity", typeflag: tar.TypeReg, body: fakeAgyScript("1.2.12")}})
	state.mu.Lock()
	state.cliFiles[manifestRel] = manifest("1.2.12", "1.2.12-43", strings.Repeat("0", 128))
	state.cliFiles["releases/1.2.12-43/"+asset] = newPkg
	state.mu.Unlock()
	if err := a.install("antigravity", false, true); err == nil || !strings.Contains(err.Error(), "SHA-512") {
		t.Fatalf("checksum mismatch must fail: %v", err)
	}
	if got, _ := os.ReadFile(target); !bytes.Equal(got, before) {
		t.Fatal("checksum failure replaced the managed program")
	}

	// 自检版本与清单不一致同样拒绝。
	state.mu.Lock()
	state.cliFiles[manifestRel] = manifest("1.2.13", "1.2.13-44", sha512Hex(newPkg))
	state.cliFiles["releases/1.2.13-44/"+asset] = newPkg
	state.mu.Unlock()
	if err := a.install("antigravity", false, true); err == nil || !strings.Contains(err.Error(), "不一致") {
		t.Fatalf("version mismatch must fail: %v", err)
	}
	if got, _ := os.ReadFile(target); !bytes.Equal(got, before) {
		t.Fatal("self-check failure replaced the managed program")
	}

	// PATH 上已有 agy 时 install 只关联为 external。
	b := newAntigravityApp(t, srv.URL)
	external := writeFakeAgy(t, "1.2.10")
	t.Setenv("PATH", filepath.Dir(external))
	if err := b.install("antigravity", false, false); err != nil {
		t.Fatal(err)
	}
	if st := b.cfg.Tools["antigravity"]; st.Origin != "external" || st.BinaryPath != external {
		t.Fatalf("external link=%+v", st)
	}
	if err := b.install("antigravity", false, true); err == nil || !strings.Contains(err.Error(), "--adopt") {
		t.Fatalf("external update must require --adopt: %v", err)
	}
}

func TestAntigravityConnectLaunchIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixtures")
	}
	state := &antigravityDeviceState{configured: true, available: true}
	srv := newAntigravityDeviceServer(t, state)
	a := newAntigravityApp(t, srv.URL)
	derived := a.derivedDir("antigravity")
	settingsPath := filepath.Join(derived, "antigravity-cli", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	existing := `{"theme":"dark","modelProvider":"other","customModelsConfig":{"customModels":{"stale":{"modelName":"stale"}}},"permissions":{"allow":["read_file(*)"]}}`
	if err := os.WriteFile(settingsPath, []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := writeFakeAgy(t, "1.2.11")
	if err := a.connect("antigravity", bin, "external"); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(body, []byte(fakeKey)) {
		t.Fatalf("settings leaked key: %s", body)
	}
	var got struct {
		Theme              string `json:"theme"`
		ModelProvider      string `json:"modelProvider"`
		CustomModelsConfig struct {
			CustomModels map[string]map[string]string `json:"customModels"`
		} `json:"customModelsConfig"`
		Permissions map[string][]string `json:"permissions"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]string{"claude-sonnet-4-6-thinking": {
		"modelName": "claude-sonnet-4-6-thinking", "label": "Claude Sonnet 4.6 (Thinking)", "apiProvider": "gemini",
	}}
	if got.Theme != "dark" || got.ModelProvider != "gemini" || len(got.Permissions["allow"]) != 1 ||
		fmt.Sprint(got.CustomModelsConfig.CustomModels) != fmt.Sprint(want) {
		t.Fatalf("settings=%s", body)
	}
	if st, err := os.Stat(settingsPath); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("settings mode=%v err=%v", st.Mode().Perm(), err)
	}

	t.Setenv("GOOGLE_API_KEY", "user-own-google-key")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "true")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "user-project")
	t.Setenv("AGY_GATEWAY_URL", "https://gateway.invalid")
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", "/tmp/elsewhere")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/tmp/adc.json")
	t.Setenv("GEMINI_API_KEY", "user-own-gemini-key")
	a.out = &bytes.Buffer{}
	if err := a.launch("antigravity", []string{"--model", "claude-sonnet-4-6-thinking", "-p", "hello"}, strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	out := a.out.(*bytes.Buffer).String()
	for _, line := range []string{
		"args=--gemini_dir=" + derived + " --model claude-sonnet-4-6-thinking -p hello",
		"key=" + fakeKey,
		"base=" + srv.URL + "/agents/antigravity",
		"autoupdate=true",
		"google_api_key=unset",
		"vertex=unset",
		"project=unset",
		"gateway=unset",
		"appdata=unset",
		"creds=/tmp/adc.json",
	} {
		if !strings.Contains(out, line+"\n") {
			t.Fatalf("launch output missing %q:\n%s", line, out)
		}
	}
	if strings.Contains(out, "user-own") {
		t.Fatalf("user credentials reached agy: %s", out)
	}
	if strings.Contains(strings.SplitN(out, "\n", 2)[0], fakeKey) {
		t.Fatal("key reached argv")
	}

	// disconnect 撤掉 gate 的两个键，agy 自己的偏好留下。
	if err := a.disconnect("antigravity"); err != nil {
		t.Fatal(err)
	}
	body, err = os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(body, []byte("modelProvider")) || bytes.Contains(body, []byte("customModelsConfig")) ||
		!bytes.Contains(body, []byte(`"theme": "dark"`)) || !bytes.Contains(body, []byte("read_file")) {
		t.Fatalf("disconnect cleanup=%s", body)
	}
	if _, ok := a.cfg.Tools["antigravity"]; ok {
		t.Fatal("disconnect must unlink")
	}
}

// 订阅没勾或不可用时照样关联、不生成派生设置，gate antigravity 启动前拒绝。
func TestAntigravityWithoutSubscriptionLinksAndLaunchRefuses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixtures")
	}
	for _, tc := range []struct {
		name                  string
		configured, available bool
		hint, want            string
	}{
		{"unconfigured", false, false, "未勾选 Antigravity 订阅", "API密钥 → 可用订阅"},
		{"unavailable", true, false, "Antigravity 订阅当前不可用", "订阅当前不可用"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newAntigravityDeviceServer(t, &antigravityDeviceState{configured: tc.configured, available: tc.available})
			a := newAntigravityApp(t, srv.URL)
			stderr := &bytes.Buffer{}
			a.err = stderr
			bin := writeFakeAgy(t, "1.2.11")
			if err := a.connect("antigravity", bin, "external"); err != nil {
				t.Fatalf("connect without subscription = %v", err)
			}
			if got := a.cfg.Tools["antigravity"]; got.BinaryPath != bin {
				t.Fatalf("state = %+v", got)
			}
			if !strings.Contains(stderr.String(), tc.hint) {
				t.Fatalf("hint = %q want %q", stderr, tc.hint)
			}
			if _, err := os.Stat(filepath.Join(a.derivedDir("antigravity"), "antigravity-cli", "settings.json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("settings must not be created: %v", err)
			}
			if err := a.launch("antigravity", nil, strings.NewReader("")); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("launch err=%v want %q", err, tc.want)
			}
		})
	}
}

func TestAntigravityModelFailures(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixtures")
	}
	for _, tc := range []struct {
		name                  string
		configured, available bool
		status                int
		body                  string
		want                  string
	}{
		{"models 403", true, true, http.StatusForbidden, "", "HTTP 403"},
		{"models empty", true, true, 0, `{"data":[]}`, "没有可用模型"},
		{"models bad id", true, true, 0, `{"data":[{"id":"bad id","cli_builtin":false}]}`, "形态未知"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &antigravityDeviceState{configured: tc.configured, available: tc.available, modelsStatus: tc.status, modelsBody: tc.body}
			srv := newAntigravityDeviceServer(t, state)
			a := newAntigravityApp(t, srv.URL)
			bin := writeFakeAgy(t, "1.2.11")
			err := a.connect("antigravity", bin, "external")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("connect err=%v want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), fakeKey) {
				t.Fatalf("error leaked key: %v", err)
			}
			if _, ok := a.cfg.Tools["antigravity"]; ok {
				t.Fatal("refused antigravity must not be linked")
			}
			if _, err := os.Stat(filepath.Join(a.derivedDir("antigravity"), "antigravity-cli", "settings.json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("settings must not be created: %v", err)
			}
			a.cfg.Tools["antigravity"] = toolState{BinaryPath: bin, DetectedVersion: "1.2.11", Origin: "external"}
			if err := a.launch("antigravity", nil, strings.NewReader("")); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("launch err=%v want %q", err, tc.want)
			}
		})
	}
}

func TestAntigravityInvalidSettingsAreNotOverwritten(t *testing.T) {
	state := &antigravityDeviceState{configured: true, available: true}
	srv := newAntigravityDeviceServer(t, state)
	a := newAntigravityApp(t, srv.URL)
	path := filepath.Join(a.derivedDir("antigravity"), "antigravity-cli", "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, broken := range []string{`{"theme":`, `["not","object"]`, `null`} {
		if err := os.WriteFile(path, []byte(broken), 0o600); err != nil {
			t.Fatal(err)
		}
		rc, err := a.fetchRuntime()
		if err != nil {
			t.Fatal(err)
		}
		if err := a.prepareAntigravity(rc); err == nil || !strings.Contains(err.Error(), "拒绝覆盖") {
			t.Fatalf("%s: err=%v", broken, err)
		}
		if got, _ := os.ReadFile(path); string(got) != broken {
			t.Fatalf("%s: settings changed to %q", broken, got)
		}
	}
}

func TestAntigravityLaunchRejectsOwnedDirectoryFlags(t *testing.T) {
	a := newAntigravityApp(t, "https://offline.invalid")
	for _, args := range [][]string{
		{"--gemini_dir=/tmp/x"},
		{"--gemini_dir", "/tmp/x"},
		{"-gemini_dir=/tmp/x"},
		{"-p", "hi", "--app_data_dir=/tmp/y"},
		{"--app_data_dir", "/tmp/y"},
	} {
		err := a.launch("antigravity", args, strings.NewReader(""))
		if err == nil || !strings.Contains(err.Error(), "不接受") {
			t.Fatalf("%v: err=%v", args, err)
		}
	}
	// "--" 之后是位置参数；提示词里提到这个参数名也不算。
	for _, args := range [][]string{{"--", "--gemini_dir=/tmp/x"}, {"-p", "explain --gemini_dir"}} {
		got, err := a.antigravityLaunchArgs(args)
		if err != nil || got[0] != "--gemini_dir="+a.derivedDir("antigravity") || len(got) != len(args)+1 {
			t.Fatalf("%v: %v %v", args, got, err)
		}
	}
}

func TestStatusAndHelpListAntigravity(t *testing.T) {
	state := &antigravityDeviceState{configured: true, available: true}
	srv := newAntigravityDeviceServer(t, state)
	a := newAntigravityApp(t, srv.URL)
	if err := a.status(); err != nil {
		t.Fatal(err)
	}
	out := a.out.(*bytes.Buffer).String()
	if !strings.Contains(out, "antigravity：已授权，未关联") || strings.Contains(out, fakeKey) {
		t.Fatalf("status=%s", out)
	}
	a.out = &bytes.Buffer{}
	if err := a.toolStatus("antigravity"); err != nil {
		t.Fatal(err)
	}
	if got := a.out.(*bytes.Buffer).String(); !strings.HasPrefix(got, "antigravity：未关联\n") || strings.Contains(got, "可见模型") {
		t.Fatalf("tool status=%s", got)
	}
	var help bytes.Buffer
	printHelp(&help)
	if !strings.Contains(help.String(), "antigravity") {
		t.Fatalf("help does not mention antigravity: %s", help.String())
	}
	t.Setenv("GATE_CONFIG_DIR", t.TempDir())
	var stdout, stderr bytes.Buffer
	if code := run([]string{"antigravity"}, strings.NewReader(""), &stdout, &stderr); code == 0 || !strings.Contains(stderr.String(), "尚未关联") {
		t.Fatalf("run antigravity: code=%d stderr=%s", code, stderr.String())
	}
	if base, err := normalizeBaseURL("https://box.example/agents/antigravity"); err != nil || base != "https://box.example" {
		t.Fatalf("normalize=%q %v", base, err)
	}
}

func TestInstallerEnvStripsAntigravityVariables(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "must-not-reach-installer")
	t.Setenv("GOOGLE_GEMINI_BASE_URL", "https://box.example/agents/antigravity")
	env := installerEnv()
	if envValue(env, "GEMINI_API_KEY") != "" || envValue(env, "GOOGLE_GEMINI_BASE_URL") != "" {
		t.Fatal("antigravity session variables must be stripped from installer env")
	}
}
