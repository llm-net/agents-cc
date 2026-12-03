package admin

import (
	"net/http"
	"testing"

	"github.com/llm-net/llm-gate/firmware/internal/devd"
)

// 旧版守护进程没有 git/show，兜底路由答 404 not_found：说成要更新 devd；新版答的「这一版里没有」与 fs/raw 的
// 文件不存在照原样。
func TestDevFileOutdated(t *testing.T) {
	if !devFileOutdated("git/show", http.StatusNotFound, devd.CodeNotFound) {
		t.Fatal("旧版 devd 的 git/show 应认作要更新")
	}
	for _, c := range []struct {
		op     string
		status int
		code   string
	}{
		{"git/show", http.StatusNotFound, devd.CodeNotInRevision},
		{"git/show", http.StatusNotFound, devd.CodeNotRepo},
		{"fs/raw", http.StatusNotFound, devd.CodeNotFound},
	} {
		if devFileOutdated(c.op, c.status, c.code) {
			t.Fatalf("%+v 不该认作旧版 devd", c)
		}
	}
}
