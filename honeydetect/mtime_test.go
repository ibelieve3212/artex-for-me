package honeydetect

import (
	"os"
	"testing"
	"time"
)

// bumpMtime 显式推进文件 mtime，避免文件系统时间精度导致热更新测试假通过。
func bumpMtime(t *testing.T, path string) {
	t.Helper()
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatalf("推 mtime 失败: %v", err)
	}
}
