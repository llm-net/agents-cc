package modeldata

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

type archiveEntry struct {
	header tar.Header
	data   []byte
}

func archiveFile(name, contents string) archiveEntry {
	return archiveEntry{header: tar.Header{Name: name, Typeflag: tar.TypeReg}, data: []byte(contents)}
}

type archiveZeroes struct{}

func (archiveZeroes) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func testArchive(t *testing.T, files ...archiveEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(gz)
	for _, f := range files {
		h := f.header
		if h.Size == 0 {
			h.Size = int64(len(f.data))
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if len(f.data) > 0 {
			if _, err := tw.Write(f.data); err != nil {
				t.Fatal(err)
			}
		}
		if remaining := h.Size - int64(len(f.data)); remaining > 0 {
			if _, err := io.CopyN(tw, archiveZeroes{}, remaining); err != nil {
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

func TestLoadArchiveBuildsSameBytes(t *testing.T) {
	source := fixture(t)
	root := "llm-model-data-" + source.Commit + "/"
	files := []archiveEntry{
		{header: tar.Header{Name: "pax_global_header", Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": source.Commit}}},
		{header: tar.Header{Name: root, Typeflag: tar.TypeDir}},
		{header: tar.Header{Name: root + "CLAUDE.md", Typeflag: tar.TypeSymlink, Linkname: "AGENTS.md"}},
		archiveFile(root+"templates/offerings/example/catalog.json", "unrelated"),
		archiveFile(root+"providers/test/offerings/examples/nested/catalog.json", "unrelated"),
	}
	addJSON := func(path string, v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, archiveFile(root+path, string(raw)))
	}
	// 归档成员顺序与本地 git ls-tree 顺序不同，每次合成仍须逐字节一致。
	for i := len(source.Catalogs) - 1; i >= 0; i-- {
		c := source.Catalogs[i]
		addJSON("providers/"+c.ProviderID+"/offerings/"+c.ID+"/catalog.json", c)
	}
	for _, p := range source.Providers {
		addJSON("providers/"+p.ID+"/provider.json", p)
	}
	in, err := LoadArchive(bytes.NewReader(testArchive(t, files...)), source.Tag, source.Commit)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Build(in, Options{})
	if err != nil {
		t.Fatal(err)
	}
	want, err := Build(source, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Raw, want.Raw) {
		t.Fatal("读取归档后合成的目录与相同来源的字节不一致")
	}
}

func TestLoadArchiveRejectsInvalidSources(t *testing.T) {
	tag, _ := ParseTag("data-2026.09.17.2")
	commit := strings.Repeat("a", 40)
	root := "llm-model-data-" + commit + "/"
	provider := archiveFile(root+"providers/deepseek/provider.json", `{"id":"deepseek"}`)
	catalog := archiveFile(root+"providers/deepseek/offerings/api-cn/catalog.json", `{"provider_id":"deepseek","id":"api-cn","models":[]}`)
	for _, tc := range []struct {
		name  string
		files []archiveEntry
	}{
		{"缺产品", []archiveEntry{provider}},
		{"缺服务商", []archiveEntry{catalog}},
		{"重复服务商", []archiveEntry{catalog, provider, provider}},
		{"重复产品", []archiveEntry{provider, catalog, catalog}},
		{"服务商身份与路径不符", []archiveEntry{catalog, archiveFile(provider.header.Name, `{"id":"other"}`)}},
		{"产品身份与路径不符", []archiveEntry{provider, archiveFile(catalog.header.Name, `{"provider_id":"deepseek","id":"other","models":[]}`)}},
		{"缺模型数组", []archiveEntry{provider, archiveFile(catalog.header.Name, `{"provider_id":"deepseek","id":"api-cn"}`)}},
		{"文件损坏", []archiveEntry{provider, archiveFile(catalog.header.Name, "bad json")}},
		{"产品是软链", []archiveEntry{provider, {header: tar.Header{Name: catalog.header.Name, Typeflag: tar.TypeSymlink, Linkname: "../../../not-a-file"}}}},
		{"根目录不符", []archiveEntry{provider, catalog, archiveFile("llm-model-data-other/README.md", "")}},
		{"非规范路径", []archiveEntry{provider, catalog, archiveFile(root+"../README.md", "")}},
		{"归档提交不符", []archiveEntry{{header: tar.Header{Name: "pax_global_header", Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": strings.Repeat("b", 40)}}}, provider, catalog}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadArchive(bytes.NewReader(testArchive(t, tc.files...)), tag, commit); err == nil {
				t.Fatal("应拒绝归档")
			}
		})
	}
	t.Run("传输截断或校验错误", func(t *testing.T) {
		good := testArchive(t, provider, catalog)
		badCRC := bytes.Clone(good)
		badCRC[len(badCRC)-8] ^= 1
		for _, data := range [][]byte{good[:len(good)-1], badCRC, []byte("invalid")} {
			if _, err := LoadArchive(bytes.NewReader(data), tag, commit); err == nil {
				t.Fatal("应拒绝损坏的 gzip 流")
			}
		}
	})
	t.Run("单个数据文件过大", func(t *testing.T) {
		catalog.header.Size = maxDataFile + 1
		_, err := LoadArchive(bytes.NewReader(testArchive(t, provider, catalog)), tag, commit)
		if err == nil || !strings.Contains(err.Error(), "大小") {
			t.Fatalf("应拒绝超大文件，实际错误 %v", err)
		}
	})
	t.Run("整个归档解压量过大", func(t *testing.T) {
		doc := archiveEntry{header: tar.Header{Name: root + "docs/large", Typeflag: tar.TypeReg, Size: maxExpandedArchive}}
		_, err := LoadArchive(bytes.NewReader(testArchive(t, provider, doc)), tag, commit)
		if err == nil || !strings.Contains(err.Error(), "上限") {
			t.Fatalf("应拒绝解压过大的归档，实际错误 %v", err)
		}
	})
}
