//go:build tde

package paid

import (
	"os"
	"path/filepath"
	"testing"

	"pg2sql/internal/config"
	"pg2sql/internal/engine"
)

// TestToastDataPathSingleFileMode：v1.2.25 回归发现缺陷的防回归用例。
//
// 单文件模式（--catalog-json + 关系数据文件）下 dbDir 为空，
// config.ResolveTableFilePath 一律返回空串；若只依赖它，TOAST 文件永远定位不到，
// 加密表的外置列会全部按 toast_missing 导出为 NULL（修复前的实测表现）。
// 这里断言会回退到「主表数据文件所在目录 + <toastrelfilenode>」。
func TestToastDataPathSingleFileMode(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "26477")
	if err := os.WriteFile(data, []byte{1}, 0o600); err != nil {
		t.Fatal(err)
	}
	tm := &engine.TableMeta{RelFileNode: 26477, ToastRelFile: 26480}
	o := &config.Options{}

	got := toastDataPath(o, "", data, tm)
	want := filepath.Join(dir, "26480")
	if got != want {
		t.Fatalf("toastDataPath = %q, want %q", got, want)
	}

	// relfilenode 为 0（无 TOAST）时必须返回空串，避免拼出 "0" 这种伪路径
	if got := toastDataPath(o, "", data, &engine.TableMeta{RelFileNode: 26477}); got != "" {
		t.Fatalf("无 TOAST 关系应返回空串，got %q", got)
	}
}
