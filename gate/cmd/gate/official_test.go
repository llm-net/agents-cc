package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

type grokReleaseFixture struct {
	mu       sync.Mutex
	version  string
	requests []string
}

func fakeGrokBinary(version string) []byte {
	return []byte("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'grok " + version + " (build fixture)'; exit 0; fi\nexit 0\n")
}

func (f *grokReleaseFixture) server(t *testing.T) *httptest.Server {
	t.Helper()
	platform, err := grokPlatform()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rel, ok := strings.CutPrefix(r.URL.Path, grokCLIBasePath+"/"); ok {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.requests = append(f.requests, rel)
			switch rel {
			case "stable":
				_, _ = w.Write([]byte(f.version + "\n"))
			case "grok-" + f.version + "-" + platform:
				_, _ = w.Write(fakeGrokBinary(f.version))
			default:
				http.NotFound(w, r)
			}
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+fakeKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/gate-helper/v1/config":
			_, _ = w.Write([]byte(`{"schema_version":1,"revision":1,"subscriptions":[{"provider":"grok","configured":true,"available":true,"default_model":"grok-test"}],"tools":{"codex":{"default_model":"","models":[]},"grok":{"default_model":"grok-test","models":[{"name":"grok-test","source":"subscription"}]},"claude":{"default_model":"","models":[]}}}`))
		case "/grok-helper/managed-config":
			_, _ = w.Write([]byte("# >>> SOC AGENT grok managed block >>>\n[model.\"llmgate-grok-test\"]\nmodel = \"grok-test\"\n# <<< SOC AGENT grok managed block <<<\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *grokReleaseFixture) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	got := f.requests
	f.requests = nil
	return got
}

func TestGrokInstallAndUpdateUseOfficialLayout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixtures")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GROK_HOME", "")
	localBin := filepath.Join(home, ".local", "bin")
	// Another program already owns ~/.local/bin/agent (as Cursor's installer does).
	uninstallWrite(t, filepath.Join(localBin, "agent"), "cursor agent")
	t.Setenv("PATH", localBin)
	uninstallWrite(t, filepath.Join(home, ".grok", "config.toml"), "[ui]\ntheme = \"dark\"\n")
	fixture := &grokReleaseFixture{version: "9.9.9"}
	srv := fixture.server(t)
	a := uninstallApp(t)
	a.cfg.BaseURL, a.cfg.APIKey, a.hc = srv.URL, fakeKey, srv.Client()
	legacy := ownedFixture(t, a, "grok")
	// Binaries grok's own updater dropped into gate's GROK_HOME in old sessions.
	uninstallWrite(t, filepath.Join(a.derivedDir("grok"), "downloads", "grok-1.0.0-linux-x86_64"), "old")
	platform, _ := grokPlatform()

	if err := a.install("grok", false, false); err != nil {
		t.Fatalf("install: %v\nerr=%s", err, a.err)
	}
	entry := filepath.Join(home, ".grok", "bin", "grok")
	if got := a.cfg.Tools["grok"]; got.BinaryPath != entry || got.Origin != "gate" || !strings.Contains(got.DetectedVersion, "9.9.9") {
		t.Fatalf("state = %+v", got)
	}
	for _, name := range []string{"grok", "agent"} {
		// A fresh install uses the official installer's unversioned name.
		if got, _ := os.Readlink(filepath.Join(home, ".grok", "bin", name)); got != filepath.Join("..", "downloads", "grok-"+platform) {
			t.Fatalf("bin/%s -> %q", name, got)
		}
	}
	if got, _ := os.Readlink(filepath.Join(localBin, "grok")); got != entry {
		t.Fatalf("~/.local/bin/grok -> %q", got)
	}
	if uninstallRead(t, filepath.Join(localBin, "agent")) != "cursor agent" {
		t.Fatal("another program's agent was replaced")
	}
	if got := uninstallRead(t, filepath.Join(home, ".grok", "config.toml")); !strings.Contains(got, "theme = \"dark\"") || !strings.Contains(got, "[cli]\ninstaller = \"internal\"\n") {
		t.Fatalf("config.toml = %q", got)
	}
	if got := fixture.take(); len(got) != 2 || got[0] != "stable" {
		t.Fatalf("requests = %v", got)
	}
	uninstallMissing(t, legacy)
	uninstallMissing(t, filepath.Join(a.derivedDir("grok"), "downloads"))

	// Current already: only the channel pointer is read.
	a.out = &bytes.Buffer{}
	if err := a.install("grok", false, true); err != nil {
		t.Fatal(err)
	}
	if got := fixture.take(); len(got) != 1 || !strings.Contains(a.out.(*bytes.Buffer).String(), "已是最新版本") {
		t.Fatalf("up-to-date update requests=%v out=%s", got, a.out)
	}
	// A new release lands beside the old one and the links move, like grok update.
	fixture.mu.Lock()
	fixture.version = "9.9.10"
	fixture.mu.Unlock()
	if err := a.install("grok", false, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.Readlink(filepath.Join(home, ".grok", "bin", "grok")); got != filepath.Join("..", "downloads", "grok-9.9.10-"+platform) {
		t.Fatalf("bin/grok after update -> %q", got)
	}
	if _, err := os.Stat(filepath.Join(home, ".grok", "downloads", "grok-"+platform)); err != nil {
		t.Fatalf("previous version must stay: %v", err)
	}
	if got := uninstallRead(t, filepath.Join(home, ".grok", "config.toml")); strings.Count(got, "installer") != 1 {
		t.Fatalf("installer marker duplicated: %q", got)
	}
	// gate grok sessions keep their own GROK_HOME, never self-update into it, and
	// select the device's default entry (the first managed model) explicitly.
	if err := a.prepareGrok(runtimeTool{}); err != nil {
		t.Fatal(err)
	}
	env := a.toolEnv("grok")
	if got := envValue(env, "GROK_DEFAULT_MODEL"); got != "llmgate-grok-test" {
		t.Fatalf("GROK_DEFAULT_MODEL = %q", got)
	}
	if envValue(env, "GROK_HOME") != a.derivedDir("grok") || envValue(env, "GROK_DISABLE_AUTOUPDATER") != "1" {
		t.Fatalf("grok env: GROK_HOME=%q GROK_DISABLE_AUTOUPDATER=%q", envValue(env, "GROK_HOME"), envValue(env, "GROK_DISABLE_AUTOUPDATER"))
	}
	// Uninstall never deletes the official installation.
	if err := a.uninstall("grok", []string{"--yes", "--purge"}, strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(entry); err != nil {
		t.Fatalf("uninstall deleted the official grok: %v", err)
	}
}

func TestMarkGrokInstaller(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := markGrokInstaller(path); err != nil || uninstallRead(t, path) != "[cli]\ninstaller = \"internal\"\n" {
		t.Fatalf("new file: %v %q", err, uninstallRead(t, path))
	}
	uninstallWrite(t, path, "[cli]\nauto_update = false\n\n[ui]\nx = 1\n")
	if err := markGrokInstaller(path); err != nil || uninstallRead(t, path) != "[cli]\ninstaller = \"internal\"\nauto_update = false\n\n[ui]\nx = 1\n" {
		t.Fatalf("existing section: %v %q", err, uninstallRead(t, path))
	}
	uninstallWrite(t, path, "[cli]\ninstaller = \"brew\"\n")
	if err := markGrokInstaller(path); err != nil || uninstallRead(t, path) != "[cli]\ninstaller = \"brew\"\n" {
		t.Fatalf("existing installer must stay: %v %q", err, uninstallRead(t, path))
	}
}

func TestCodexDisconnectCleansDeviceModelOnly(t *testing.T) {
	a := uninstallApp(t)
	codexHomeDir := t.TempDir()
	t.Setenv("CODEX_HOME", codexHomeDir)
	program := filepath.Join(t.TempDir(), "codex")
	uninstallWrite(t, program, "official codex")
	cfgPath := filepath.Join(codexHomeDir, "config.toml")
	write := func(model string) {
		a.cfg.Tools["codex"] = toolState{BinaryPath: program, Origin: "gate"}
		if err := a.save(); err != nil {
			t.Fatal(err)
		}
		uninstallWrite(t, filepath.Join(a.derivedDir("codex"), "device-models.json"), `{"models":["deepseek-v4"]}`)
		uninstallWrite(t, cfgPath, "model = \""+model+"\"\nmodel_reasoning_effort = \"high\"\n\n[projects.\"/w\"]\ntrust_level = \"trusted\"\n")
		if err := os.Chmod(cfgPath, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("deepseek-v4")
	if err := a.disconnect("codex"); err != nil {
		t.Fatal(err)
	}
	if got := uninstallRead(t, cfgPath); got != "model_reasoning_effort = \"high\"\n\n[projects.\"/w\"]\ntrust_level = \"trusted\"\n" {
		t.Fatalf("config after disconnect = %q", got)
	}
	if st, _ := os.Stat(cfgPath); runtime.GOOS != "windows" && st.Mode().Perm() != 0o644 {
		t.Fatalf("mode changed: %v", st.Mode())
	}
	if uninstallRead(t, program) != "official codex" {
		t.Fatal("program touched")
	}
	// A model that plain codex also knows is the user's choice.
	write("gpt-5")
	if err := a.disconnect("codex"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(uninstallRead(t, cfgPath), "model = \"gpt-5\"") {
		t.Fatal("OpenAI model must be kept")
	}
}

func TestCodexKeyHelperPrintsOnlyTheKey(t *testing.T) {
	root := t.TempDir()
	t.Setenv("GATE_CONFIG_DIR", root)
	a := &app{root: root, cfg: config{SchemaVersion: 1, BaseURL: "https://device.invalid", APIKey: fakeKey}}
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := run([]string{codexKeyHelperCommand}, strings.NewReader(""), &out, &errOut); code != 0 || out.String() != fakeKey+"\n" {
		t.Fatalf("code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
}

func TestEditJSONTopLevelKeepsOrderAndBytes(t *testing.T) {
	in := "{\n  \"permissions\": {\n    \"allow\": [\"Bash(a && b)\"]\n  },\n  \"model\": \"anthropic/llmgate/x\",\n  \"theme\": \"dark\",\n  \"note\": \"<中文>\"\n}\n"
	restored := "opus"
	got, err := editJSONTopLevel([]byte(in), "model", &restored)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"permissions\": {\n    \"allow\": [\n      \"Bash(a && b)\"\n    ]\n  },\n  \"model\": \"opus\",\n  \"theme\": \"dark\",\n  \"note\": \"<中文>\"\n}\n"
	if string(got) != want {
		t.Fatalf("set =\n%s\nwant\n%s", got, want)
	}
	got, err = editJSONTopLevel([]byte(in), "model", nil)
	if err != nil || strings.Contains(string(got), "model") || !strings.HasPrefix(string(got), "{\n  \"permissions\"") {
		t.Fatalf("delete = %v\n%s", err, got)
	}
	if _, err := editJSONTopLevel([]byte(`{"a":1} {"b":2}`), "model", nil); err == nil {
		t.Fatal("trailing content must be refused")
	}
}

func TestClaudeSessionModelRestoredOnExit(t *testing.T) {
	_, userConfig := claudeTestHome(t)
	settings := filepath.Join(userConfig, "settings.json")
	for _, tc := range []struct {
		name, before, during, want string
	}{
		{"restores the user's model", `{"theme":"dark","model":"opus"}`, `{"theme":"dark","model":"anthropic/llmgate/deepseek-v4","x":1}`,
			"{\n  \"theme\": \"dark\",\n  \"model\": \"opus\",\n  \"x\": 1\n}"},
		{"removes a model the user never set", `{"theme":"dark"}`, `{"theme":"dark","model":"anthropic/llmgate/deepseek-v4"}`,
			"{\n  \"theme\": \"dark\"\n}"},
		{"removes a leftover catalog model", `{"model":"anthropic/llmgate/old"}`, `{"model":"anthropic/llmgate/new"}`, "{}"},
		{"keeps a subscription model", `{"model":"opus"}`, `{"model":"claude-sonnet-4-5"}`, `{"model":"claude-sonnet-4-5"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := uninstallApp(t)
			uninstallWrite(t, settings, tc.before)
			if err := os.Chmod(settings, 0o644); err != nil {
				t.Fatal(err)
			}
			restore := a.guardClaudeModel()
			uninstallWrite(t, settings, tc.during)
			if err := os.Chmod(settings, 0o644); err != nil {
				t.Fatal(err)
			}
			restore()
			if got := uninstallRead(t, settings); got != tc.want {
				t.Fatalf("settings = %q, want %q\nstderr=%s", got, tc.want, a.err)
			}
			if st, _ := os.Stat(settings); runtime.GOOS != "windows" && st.Mode().Perm() != 0o644 {
				t.Fatalf("mode changed: %v", st.Mode())
			}
		})
	}
}

func TestCodexSessionModelRestoredOnExit(t *testing.T) {
	a := uninstallApp(t)
	t.Setenv("CODEX_HOME", t.TempDir())
	cfgPath := filepath.Join(os.Getenv("CODEX_HOME"), "config.toml")
	uninstallWrite(t, filepath.Join(a.derivedDir("codex"), "device-models.json"), `{"models":["deepseek-v4"]}`)
	tail := "\n[projects.\"/w\"]\ntrust_level = \"trusted\"\n"
	for _, tc := range []struct {
		name, before, during, want string
	}{
		{"restores the user's model and effort", "model = \"gpt-5\"  # mine\nmodel_reasoning_effort = \"medium\"\n" + tail,
			"model = \"deepseek-v4\"\nmodel_reasoning_effort = \"high\"\n" + tail,
			"model = \"gpt-5\"  # mine\nmodel_reasoning_effort = \"medium\"\n" + tail},
		{"removes what the user never set", tail, "model = \"deepseek-v4\"\nmodel_reasoning_effort = \"high\"\n" + tail, tail},
		{"keeps an OpenAI model", "model = \"gpt-5\"\n", "model = \"gpt-5.1\"\n", "model = \"gpt-5.1\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uninstallWrite(t, cfgPath, tc.before)
			restore := a.guardCodexModel()
			uninstallWrite(t, cfgPath, tc.during)
			restore()
			if got := uninstallRead(t, cfgPath); got != tc.want {
				t.Fatalf("config = %q, want %q\nstderr=%s", got, tc.want, a.err)
			}
		})
	}
	// With shared access on, catalog models work for plain codex too.
	a.cfg.Shared = map[string]sharedCodex{"codex": {Home: os.Getenv("CODEX_HOME")}}
	if a.guardCodexModel() != nil {
		t.Fatal("shared access must keep the saved model")
	}
}

func TestExistingInstallsFindsOfficialEntriesOffPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix entry layout")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("MCODE_INSTALL_DIR", "")
	for name, rel := range map[string]string{
		"cursor":      ".local/bin/cursor-agent",
		"antigravity": ".local/bin/agy",
		"opencode":    ".opencode/bin/opencode",
		"mcode":       ".minimax-code/bin/mcode",
	} {
		if got := existingInstalls(name); len(got) != 0 {
			t.Fatalf("%s before install = %v", name, got)
		}
		entry := filepath.Join(home, filepath.FromSlash(rel))
		uninstallWrite(t, entry, "#!/bin/sh\n")
		if err := os.Chmod(entry, 0o755); err != nil {
			t.Fatal(err)
		}
		if got := existingInstalls(name); len(got) != 1 || got[0] != entry {
			t.Fatalf("%s = %v, want the official entry %s", name, got, entry)
		}
		// On PATH too: listed once.
		t.Setenv("PATH", filepath.Dir(entry))
		if got := existingInstalls(name); len(got) != 1 {
			t.Fatalf("%s on PATH = %v", name, got)
		}
		t.Setenv("PATH", t.TempDir())
	}
	custom := filepath.Join(t.TempDir(), "mc")
	t.Setenv("MCODE_INSTALL_DIR", custom)
	entry := filepath.Join(custom, "bin", "mcode")
	uninstallWrite(t, entry, "#!/bin/sh\n")
	if err := os.Chmod(entry, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := existingInstalls("mcode"); len(got) != 1 || got[0] != entry {
		t.Fatalf("MCODE_INSTALL_DIR entry = %v", got)
	}
}
