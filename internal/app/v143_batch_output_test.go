// v1.4.3（六审 C4）：--table-name 多表导出与批量 runAllTables 口径统一。
package app

import (
	"strings"
	"testing"

	"pg2sql/internal/config"
	"pg2sql/internal/engine"
)

// --table-name + --ddl 旧实现被误拒（校验只认 --sql/--data），管线本身支持。
func TestV143NamedTablesDDLOnlyAccepted(t *testing.T) {
	resetRunState()
	dir := t.TempDir()
	tm := &engine.TableMeta{Schema: "public", RelName: "t1", RelKind: "r",
		Columns: []engine.ColumnDef{{Name: "id", AttNum: 1, TypeOID: 23}}}
	tables := map[string]*engine.TableMeta{tableMetaKey(tm): tm}
	o := &config.Options{Output: dir, DDL: true, PageSize: 8192, ImportScript: "none"}
	if err := runNamedTables(o, []string{"public.t1"}, tables); err != nil {
		t.Fatalf("--table-name + --ddl 不应被拒: %v", err)
	}
	if files := dirFiles(t, dir); len(files) != 1 || files[0] != "public.t1.ddl" {
		t.Fatalf("应产出 public.t1.ddl，得 %v", files)
	}
	resetRunState()
}

// 无任何输出类型仍须拒绝（校验不能被放宽成空检查）。
func TestV143NamedTablesRequiresOutputType(t *testing.T) {
	o := &config.Options{Output: t.TempDir(), ImportScript: "none"}
	err := runNamedTables(o, []string{"public.t1"}, map[string]*engine.TableMeta{})
	if err == nil || !strings.Contains(err.Error(), "必须指定输出类型") {
		t.Fatalf("无输出类型应被拒: %v", err)
	}
}
