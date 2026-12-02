// v1.4.3（四审 P2）：--export-meta -o 目录输出回归测试。
//
// Author: raysuen
package app

import (
	"os"
	"path/filepath"
	"testing"

	"pg2sql/internal/config"
)

func TestV143ExportMetaDirectoryOutput(t *testing.T) {
	dbDir := filepath.Join(t.TempDir(), "base", "16384")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	if err := exportMeta(&config.Options{Output: outDir}, dbDir, 8192); err != nil {
		t.Fatalf("--export-meta -o <dir> 失败: %v（旧实现把目录当文件 open 直接 EISDIR）", err)
	}
	fi, err := os.Stat(filepath.Join(outDir, "meta.json"))
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("meta.json 未写入目录: %v", err)
	}

	// 以 / 结尾但目录不存在时同样应按目录语义拼 meta.json（并自动创建目录）
	base := t.TempDir()
	missingDir := filepath.Join(base, "sub") + "/"
	if err := exportMeta(&config.Options{Output: missingDir}, dbDir, 8192); err != nil {
		t.Fatalf("--export-meta -o <dir/> 失败: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "sub", "meta.json")); err != nil {
		t.Fatalf("meta.json 未按目录语义写入: %v", err)
	}
}
