// v1.4.3（三审 A3）：--count 多叶子逐叶导出共用 -o 单文件时必须在
// 第一个叶子写盘前预检冲突（此前后叶覆盖前叶且各叶均报成功）。
package app

import (
	"path/filepath"
	"testing"

	"pg2sql/internal/config"
	"pg2sql/internal/engine"
)

func TestV143CountMultiLeafOutputConflict(t *testing.T) {
	a := &engine.TableMeta{OID: 11, Schema: "public", RelName: "p1"}
	b := &engine.TableMeta{OID: 12, Schema: "public", RelName: "p2"}
	o := &config.Options{Output: filepath.Join(t.TempDir(), "rows.sql"), Count: true}
	if err := validateTaskOutputs(o, []*engine.TableMeta{a, b}); err == nil {
		t.Fatal("--count 多叶子共用单文件应预检冲突")
	}
	o.Output = filepath.Join(t.TempDir(), "rows")
	if err := validateTaskOutputs(o, []*engine.TableMeta{a, b}); err == nil {
		t.Fatal("--count 多叶子共用无扩展名前缀应预检冲突")
	}
	o.Output = t.TempDir() + "/"
	if err := validateTaskOutputs(o, []*engine.TableMeta{a, b}); err != nil {
		t.Fatalf("目录输出不应冲突: %v", err)
	}
}
