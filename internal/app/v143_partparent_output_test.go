// v1.4.3（六审 C2）：分区父表（relkind='p'）没有独立数据——-o + 数据格式
// 不得产出只含会话头/注释的空壳 .sql/.csv（旧实现 --data 时甚至是空文件）。
package app

import (
	"os"
	"path/filepath"
	"testing"

	"pg2sql/internal/config"
	"pg2sql/internal/engine"
)

func partParentTM() *engine.TableMeta {
	return &engine.TableMeta{
		Schema: "public", RelName: "t_part", RelKind: "p",
		Columns:   []engine.ColumnDef{{Name: "id", AttNum: 1, TypeOID: 23}},
		PartStrat: 'r', PartKeyCols: []int{1},
	}
}

func dirFiles(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

// --sql --ddl：唯一产物是 .ddl，报告 File 指向 .ddl。
func TestV143PartParentNoShellSQLFile(t *testing.T) {
	resetRunState()
	dir := t.TempDir()
	o := &config.Options{Output: dir, SQL: true, DDL: true, PageSize: 8192}
	if err := exportOneTable(o, partParentTM(), nil, false); err != nil {
		t.Fatalf("exportOneTable: %v", err)
	}
	files := dirFiles(t, dir)
	if len(files) != 1 || files[0] != "public.t_part.ddl" {
		t.Fatalf("分区父表 --sql --ddl 应只产出 public.t_part.ddl，得 %v", files)
	}
	entries := reportSink.snapshot()
	if len(entries) != 1 {
		t.Fatalf("报告条目数 = %d", len(entries))
	}
	e := entries[0]
	if e.Format != "ddl" || filepath.Base(e.File) != "public.t_part.ddl" {
		t.Fatalf("报告 Format/File 错误: %q %q", e.Format, e.File)
	}
	resetRunState()
}

// --sql（无 --ddl）：无任何文件，报告 File 留空（import_all.sh 跳过 File==""）。
func TestV143PartParentNoDataFileWithoutDDL(t *testing.T) {
	resetRunState()
	dir := t.TempDir()
	o := &config.Options{Output: dir, SQL: true, PageSize: 8192}
	if err := exportOneTable(o, partParentTM(), nil, false); err != nil {
		t.Fatalf("exportOneTable: %v", err)
	}
	if files := dirFiles(t, dir); len(files) != 0 {
		t.Fatalf("分区父表只要求 --sql 时不得产出文件，得 %v", files)
	}
	entries := reportSink.snapshot()
	if len(entries) != 1 || entries[0].File != "" {
		t.Fatalf("报告条目 File 应为空: %+v", entries)
	}
	if entries[0].Format != "ddl" {
		t.Fatalf("分区父表条目 Format 应为 ddl，得 %q", entries[0].Format)
	}
	resetRunState()
}

// --ddl 单开：主输出本来就是 .ddl，抑制逻辑不得误伤。
func TestV143PartParentDDLStillExported(t *testing.T) {
	resetRunState()
	dir := t.TempDir()
	o := &config.Options{Output: dir, DDL: true, PageSize: 8192}
	if err := exportOneTable(o, partParentTM(), nil, false); err != nil {
		t.Fatalf("exportOneTable: %v", err)
	}
	files := dirFiles(t, dir)
	if len(files) != 1 || files[0] != "public.t_part.ddl" {
		t.Fatalf("分区父表 --ddl 应产出 public.t_part.ddl，得 %v", files)
	}
	b, err := os.ReadFile(filepath.Join(dir, "public.t_part.ddl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(b) == 0 {
		t.Fatal("DDL 文件为空")
	}
	resetRunState()
}
