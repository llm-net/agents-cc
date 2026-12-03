package devhost

import (
	"strings"
	"testing"
)

func TestReadOnlyHint(t *testing.T) {
	got := readOnlyHint("bash: line 1: /tmp/llmgate-devd-4d5c7524530b: Read-only file system\n")
	if !strings.Contains(got, "只读") || !strings.Contains(got, "重建系统盘") {
		t.Fatalf("只读 = %q", got)
	}
	for _, stderr := range []string{"", "bash: line 1: /tmp/x: No space left on device", "Permission denied"} {
		if got := readOnlyHint(stderr); got != "" {
			t.Fatalf("%q 不该有提示：%q", stderr, got)
		}
	}
}
