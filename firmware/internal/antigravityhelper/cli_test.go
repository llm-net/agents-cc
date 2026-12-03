package antigravityhelper

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestValidCLIPath(t *testing.T) {
	valid := []string{
		"manifests/linux_amd64.json",
		"manifests/linux_amd64_musl.json",
		"manifests/linux_arm64.json",
		"manifests/linux_arm64_musl.json",
		"manifests/darwin_amd64.json",
		"manifests/darwin_arm64.json",
		"manifests/windows_amd64.json",
		"manifests/windows_arm64.json",
		"releases/1.2.11-6016716732497920/linux-x64/cli_linux_x64.tar.gz",
		"releases/1.2.11-6016716732497920/linux-x64-musl/cli_linux_x64_musl.tar.gz",
		"releases/1.2.11-6016716732497920/linux-arm/cli_linux_arm64.tar.gz",
		"releases/1.2.11-6016716732497920/linux-arm-musl/cli_linux_arm64_musl.tar.gz",
		"releases/1.2.11-6016716732497920/darwin-x64/cli_mac_x64.tar.gz",
		"releases/1.2.11-6016716732497920/darwin-arm/cli_mac_arm64.tar.gz",
		"releases/1.2.11-6016716732497920/windows-x64/cli_windows_x64.exe",
		"releases/1.2.11-6016716732497920/windows-arm/cli_windows_arm64.exe",
		"releases/1.2.11/linux-x64/cli_linux_x64.tar.gz",
	}
	for _, path := range valid {
		if !ValidCLIPath(path) {
			t.Errorf("ValidCLIPath(%q) = false", path)
		}
	}
	invalid := []string{
		"", "manifests/", "manifests/linux_386.json", "manifests/linux_amd64", "manifests/linux_amd64.json/x",
		"manifests/../install.sh", "install.sh", "latest",
		"releases/latest/linux-x64/cli_linux_x64.tar.gz",
		"releases/1.2/linux-x64/cli_linux_x64.tar.gz",
		"releases/1.2.11-abc/linux-x64/cli_linux_x64.tar.gz",
		"releases/1.2.11-1/linux-x64/cli_linux_arm64.tar.gz",
		"releases/1.2.11-1/linux-x64/cli_linux_x64.zip",
		"releases/1.2.11-1/linux-x64/../../other/file",
		"releases/1.2.11-1/darwin-arm/Antigravity.dmg",
		"releases/1.2.11-1/linux-x64/cli_linux_x64.tar.gz/x",
		"releases/1.2.11-1",
		"https://evil.invalid/antigravity-cli/1.2.11-1/linux-x64/cli_linux_x64.tar.gz",
		strings.Repeat("a", 161),
	}
	for _, path := range invalid {
		if ValidCLIPath(path) {
			t.Errorf("ValidCLIPath(%q) = true", path)
		}
	}
}

func testCLIProxy(t *testing.T, manifests, storage http.HandlerFunc) *CLIProxy {
	t.Helper()
	p := NewCLIProxy(slog.New(slog.DiscardHandler))
	var manifestsURL, storageURL string
	if manifests != nil {
		srv := httptest.NewServer(manifests)
		t.Cleanup(srv.Close)
		manifestsURL = srv.URL
	}
	if storage != nil {
		srv := httptest.NewServer(storage)
		t.Cleanup(srv.Close)
		storageURL = srv.URL + "/antigravity-public/antigravity-cli"
	}
	p.SetBases(manifestsURL, storageURL)
	return p
}

func cliRequest(t *testing.T, p *CLIProxy, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(method, "/antigravity-helper/cli/"+path, nil)
	request.SetPathValue("path", path)
	p.ServeHTTP(recorder, request)
	return recorder
}

func TestCLIProxyMapsManifestAndStorageOrigins(t *testing.T) {
	var manifestPath, storagePath, auth string
	p := testCLIProxy(t,
		func(w http.ResponseWriter, r *http.Request) {
			manifestPath, auth = r.URL.Path, r.Header.Get("Authorization")
			w.Header().Set("Set-Cookie", "must-not-leak")
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"version":"1.2.11"}`)
		},
		func(w http.ResponseWriter, r *http.Request) {
			storagePath = r.URL.Path
			_, _ = io.WriteString(w, "package")
		},
	)
	manifest := cliRequest(t, p, http.MethodGet, "manifests/linux_arm64_musl.json")
	if manifest.Code != http.StatusOK || manifest.Body.String() != `{"version":"1.2.11"}` ||
		manifestPath != "/manifests/linux_arm64_musl.json" || auth != "" ||
		manifest.Header().Get("Set-Cookie") != "" || manifest.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("manifest=%d %q path=%q headers=%v", manifest.Code, manifest.Body.String(), manifestPath, manifest.Header())
	}
	pkg := cliRequest(t, p, http.MethodGet, "releases/1.2.11-6016716732497920/windows-arm/cli_windows_arm64.exe")
	if pkg.Code != http.StatusOK || pkg.Body.String() != "package" ||
		storagePath != "/antigravity-public/antigravity-cli/1.2.11-6016716732497920/windows-arm/cli_windows_arm64.exe" {
		t.Fatalf("package=%d %q path=%q", pkg.Code, pkg.Body.String(), storagePath)
	}
}

func TestCLIProxyRejectsUnknownPathWithoutDial(t *testing.T) {
	dialed := false
	hit := func(http.ResponseWriter, *http.Request) { dialed = true }
	p := testCLIProxy(t, hit, hit)
	for _, path := range []string{"manifests/linux_386.json", "releases/1.2.11-1/linux-x64/other.tar.gz", "install.sh"} {
		if recorder := cliRequest(t, p, http.MethodGet, path); recorder.Code != http.StatusNotFound {
			t.Fatalf("%s: code=%d", path, recorder.Code)
		}
	}
	if dialed {
		t.Fatal("invalid path reached upstream")
	}
	if recorder := cliRequest(t, p, http.MethodPost, "manifests/linux_amd64.json"); recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST=%d", recorder.Code)
	}
}

func TestCLIProxyDoesNotFollowRedirects(t *testing.T) {
	followed := false
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed = true }))
	t.Cleanup(target.Close)
	p := testCLIProxy(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/elsewhere", http.StatusFound)
	}, nil)
	recorder := cliRequest(t, p, http.MethodGet, "manifests/linux_amd64.json")
	if recorder.Code != http.StatusFound || followed || recorder.Header().Get("Location") != "" {
		t.Fatalf("redirect=%d followed=%v headers=%v", recorder.Code, followed, recorder.Header())
	}
}

func TestCLIProxyRangeHeadOversizeAndBodyLogging(t *testing.T) {
	const marker = "SECRET-ANTIGRAVITY-BYTES-MUST-NOT-BE-LOGGED"
	var gotRange string
	var logs bytes.Buffer
	p := NewCLIProxy(slog.New(slog.NewTextHandler(&logs, nil)))
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRange = r.Header.Get("Range")
		w.Header().Set("Content-Range", "bytes 0-3/10")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, marker)
	}))
	t.Cleanup(upstream.Close)
	p.SetBases(upstream.URL, upstream.URL)

	recorder := httptest.NewRecorder()
	const path = "releases/1.2.11-1/linux-x64/cli_linux_x64.tar.gz"
	request := httptest.NewRequest(http.MethodGet, "/antigravity-helper/cli/"+path, nil)
	request.SetPathValue("path", path)
	request.Header.Set("Range", "bytes=0-3")
	p.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusPartialContent || gotRange != "bytes=0-3" || recorder.Body.String() != marker ||
		recorder.Header().Get("Content-Range") != "bytes 0-3/10" {
		t.Fatalf("range=%d %q %q", recorder.Code, gotRange, recorder.Body.String())
	}
	if strings.Contains(logs.String(), marker) {
		t.Fatalf("logs contain body: %s", logs.String())
	}
	if head := cliRequest(t, p, http.MethodHead, "manifests/linux_amd64.json"); head.Code != http.StatusPartialContent || head.Body.Len() != 0 {
		t.Fatalf("HEAD=%d %q", head.Code, head.Body.String())
	}

	p = testCLIProxy(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "999999999")
		_, _ = io.WriteString(w, "tiny")
	})
	if oversized := cliRequest(t, p, http.MethodGet, path); oversized.Code != http.StatusBadGateway || strings.Contains(oversized.Body.String(), "tiny") {
		t.Fatalf("oversize=%d %q", oversized.Code, oversized.Body.String())
	}

	p = testCLIProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "upstream body")
	}, nil)
	if missing := cliRequest(t, p, http.MethodGet, "manifests/darwin_arm64.json"); missing.Code != http.StatusNotFound || missing.Body.Len() != 0 {
		t.Fatalf("upstream 404=%d %q", missing.Code, missing.Body.String())
	}
}

func TestCLIProxyUnconfiguredOriginFailsClosed(t *testing.T) {
	p := NewCLIProxy(slog.New(slog.DiscardHandler))
	p.SetBases("", "")
	if recorder := cliRequest(t, p, http.MethodGet, "manifests/linux_amd64.json"); recorder.Code != http.StatusBadGateway {
		t.Fatalf("unconfigured=%d", recorder.Code)
	}
}
