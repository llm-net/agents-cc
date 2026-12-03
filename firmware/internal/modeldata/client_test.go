package modeldata

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/llm-net/llm-gate/firmware/internal/egress"
)

// 接住生产客户端的两个 GitHub 目的地，离线覆盖完整的请求与合成路径。
type githubStub struct {
	t       *testing.T
	handler http.HandlerFunc
}

func (g githubStub) Transport(scope egress.Scope, _ *http.Transport) http.RoundTripper {
	g.t.Helper()
	if scope != egress.ScopeOfficialSite {
		g.t.Fatalf("模型数据出口 = %q", scope)
	}
	return g
}

func (g githubStub) RoundTrip(req *http.Request) (*http.Response, error) {
	g.t.Helper()
	if req.Method != http.MethodGet || req.URL.Scheme != "https" || req.URL.User != nil ||
		req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" || req.Header.Get("If-None-Match") != "" {
		g.t.Fatal("数据仓库请求应为匿名 HTTPS GET")
	}
	response := httptest.NewRecorder()
	g.handler(response, req)
	return response.Result(), nil
}

func TestClientBuildsLatestTagAcrossPages(t *testing.T) {
	const tag = "data-2026.09.17.10"
	const sha = "0123456789012345678901234567890123456789"
	root := "llm-model-data-" + sha + "/providers/deepseek/"
	archive := testArchive(t,
		archiveFile(root+"provider.json", `{"id":"deepseek","sources":[{"id":"api","url":"https://example.org/models","purpose":"models"}]}`),
		archiveFile(root+"offerings/api-cn/catalog.json", `{"schema_version":1,"provider_id":"deepseek","id":"api-cn","models":[{"id":"m","request_id":"m","modalities":["text"],"capabilities":{"interfaces":["openai_chat"]}}]}`),
	)
	var archives, pages int
	client := NewClient(githubStub{t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Host + r.URL.Path {
		case "api.github.com/repos/llm-net/llm-model-data/tags":
			pages++
			if r.URL.Query().Get("per_page") != "100" {
				t.Fatal("标签查询缺少分页参数")
			}
			switch r.URL.Query().Get("page") {
			case "1":
				w.Header().Set("Link", `<https://api.github.com/repos/llm-net/llm-model-data/tags?per_page=100&page=2>; rel="next"`)
				fmt.Fprintf(w, `[{"name":"latest"},{"name":"data-2026.09.17.9","commit":{"sha":%q}}]`, strings.Repeat("a", 40))
			case "2":
				fmt.Fprintf(w, `[{"name":"data-2026.13.01.1"},{"name":%q,"commit":{"sha":%q}}]`, tag, sha)
			default:
				t.Fatalf("意外的标签页 %s", r.URL.Query().Get("page"))
			}
		case "codeload.github.com/llm-net/llm-model-data/tar.gz/" + sha:
			archives++
			w.Write(archive)
		default:
			t.Fatalf("未按固定仓库及提交取数据：%s", r.URL)
		}
	}})
	file, err := client.FetchModelCatalog(t.Context(), `"old-website-etag"`)
	if err != nil {
		t.Fatal(err)
	}
	if file.URL != client.ModelCatalogURL() || file.Doc.Version != 20260917010 || file.Doc.Source.Tag != tag || file.Doc.Source.Commit != sha {
		t.Fatalf("目录来源 = %+v，版本 %d", file.Doc.Source, file.Doc.Version)
	}
	if _, ok := file.Doc.PlatformModel("deepseek", "deepseek", "m", "text"); !ok {
		t.Error("目录里缺快照中的模型")
	}
	if _, err := client.FetchModelCatalog(t.Context(), tag+"@"+sha); !errors.Is(err, ErrNotModified) {
		t.Fatalf("相同 tag 与提交应报告未变化，得到 %v", err)
	}
	if _, err := client.FetchModelCatalog(t.Context(), tag+"@"+strings.Repeat("a", 40)); err != nil {
		t.Fatal(err)
	}
	if archives != 2 || pages != 6 {
		t.Errorf("请求了 %d 个快照和 %d 页标签，期望 2 和 6", archives, pages)
	}
}

func TestClientRejectsUnusableTags(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"unreleased", 200, `[{"name":"main"},{"name":"data-2026.02.30.1"}]`},
		{"invalid commit", 200, `[{"name":"data-2026.12.01.1","commit":{"sha":"../../main"}}]`},
		{"conflicting tag", 200, `[{"name":"data-2026.12.01.1","commit":{"sha":"0123456789012345678901234567890123456789"}},{"name":"data-2026.12.01.1","commit":{"sha":"1234567890123456789012345678901234567890"}}]`},
		{"unsupported version", 200, `[{"name":"data-2026.12.01.1000","commit":{"sha":"0123456789012345678901234567890123456789"}}]`},
		{"broken response", 200, "{remote-content"},
		{"oversize", 200, strings.Repeat(" ", (1<<20)+1)},
		{"rate limited", 403, "remote-content"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewClient(githubStub{t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Host != "api.github.com" {
					t.Fatal("没有可用的正式标签时不应访问归档")
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}})
			if _, err := client.FetchModelCatalog(t.Context(), ""); err == nil || strings.Contains(err.Error(), "remote-content") {
				t.Fatalf("应返回不含远端正文的错误，得到 %v", err)
			}
		})
	}
}

func TestLiveModelDataRepository(t *testing.T) {
	if os.Getenv("LLMGATE_MODEL_DATA_LIVE") != "1" {
		t.Skip("设置 LLMGATE_MODEL_DATA_LIVE=1 才访问公开数据仓库")
	}
	file, err := NewClient(nil).FetchModelCatalog(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s @ %s，%d 个平台、%d 个工具订阅", file.Doc.Source.Tag, file.Doc.Source.Commit,
		len(file.Doc.Platforms), len(file.Doc.Agents))
}
