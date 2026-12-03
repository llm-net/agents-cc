package admin

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/llm-net/llm-gate/firmware/internal/devd"
	"github.com/llm-net/llm-gate/firmware/internal/devhost"
)

func TestWatchRequestLine(t *testing.T) {
	line, ok := watchRequestLine([]byte(`{"dirs":["/a","/a/b"],"repo":"/a","extra":1}`))
	if !ok || string(line) != `{"dirs":["/a","/a/b"],"repo":"/a"}`+"\n" {
		t.Fatalf("改写 = %q %v", line, ok)
	}
	for _, bad := range []string{`not json`, `{"dirs":["rel"]}`, `{"dirs":["/a\u0000b"]}`, `{"dirs":[],"repo":"~/x"}`} {
		if _, ok := watchRequestLine([]byte(bad)); ok {
			t.Fatalf("%s 应被拒", bad)
		}
	}
	// 路径预算用完就截住，后面的目录不转。
	long := "/" + strings.Repeat("x", watchPathMax-1)
	dirs := make([]string, 0, 200)
	for range 200 {
		dirs = append(dirs, long)
	}
	b, _ := json.Marshal(map[string]any{"dirs": dirs})
	line, ok = watchRequestLine(b)
	if !ok || len(line) > devd.MaxWatchLine {
		t.Fatalf("预算：%d 字节 %v", len(line), ok)
	}
	// 旧版守护进程没有这个端点：说成要更新 devd。
	if code, _ := watchFailure(&devhost.Error{Code: devd.CodeNotFound, Msg: "路径不存在", Status: http.StatusNotFound}); code != "devd_outdated" {
		t.Fatalf("旧版 devd = %s", code)
	}
}
