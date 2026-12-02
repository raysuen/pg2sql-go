package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pg2sql/internal/config"
	"pg2sql/internal/engine"
	"pg2sql/internal/integrity"
)

func TestV144QuotedIdentifierLookupDoesNotCollide(t *testing.T) {
	a := &engine.TableMeta{OID: 1, Schema: "a.b", RelName: "c"}
	b := &engine.TableMeta{OID: 2, Schema: "a", RelName: "b.c"}
	tables := map[string]*engine.TableMeta{tableMetaKey(a): a, tableMetaKey(b): b}
	for _, tc := range []struct {
		name string
		want *engine.TableMeta
	}{
		{`"a.b"."c"`, a},
		{`"a"."b.c"`, b},
	} {
		specs, err := splitTableNameSpecs(tc.name)
		if err != nil || len(specs) != 1 {
			t.Fatalf("split %s: %q, %v", tc.name, specs, err)
		}
		if got := findTableByName(tables, specs[0]); got != tc.want {
			t.Fatalf("lookup %s = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestV144NumericTableNameDoesNotMatchRelFileNodeAlias(t *testing.T) {
	named := &engine.TableMeta{OID: 1, Schema: "public", RelName: "12345", RelFileNode: 20001}
	aliased := &engine.TableMeta{OID: 2, Schema: "public", RelName: "other", RelFileNode: 12345}
	tables := map[string]*engine.TableMeta{
		tableMetaKey(named):   named,
		tableMetaKey(aliased): aliased,
		"12345":               aliased,
	}
	if got := findTableByName(tables, "12345"); got != named {
		t.Fatalf("numeric table name resolved to relfilenode alias: got %v, want %v", got, named)
	}
	if got := findTableByDataFile(tables, "/data/base/12345/20001"); got != named {
		t.Fatalf("data file lookup = %v, want %v", got, named)
	}
	if got := findTableByName(tables, "99999"); got != nil {
		t.Fatalf("unknown numeric table name resolved through an alias: %v", got)
	}
}

func TestV144ExplicitMissingTableNameDoesNotFallBackToDataFile(t *testing.T) {
	fileTable := &engine.TableMeta{OID: 1, Schema: "public", RelName: "actual", RelFileNode: 20001}
	tables := map[string]*engine.TableMeta{tableMetaKey(fileTable): fileTable}
	if tm, err := resolveSingleTargetTable(tables, "/data/base/1/20001", "missing"); err == nil || tm != nil {
		t.Fatalf("explicit missing name must fail closed: tm=%v err=%v", tm, err)
	}
	if tm, err := resolveSingleTargetTable(tables, "/data/base/1/20001", ""); err != nil || tm != fileTable {
		t.Fatalf("implicit lookup should still resolve by data file: tm=%v err=%v", tm, err)
	}
}

func TestV144PartitionMissingChildFailsClosed(t *testing.T) {
	root := &engine.TableMeta{OID: 1, Schema: "public", RelName: "p", RelKind: "p", ChildOIDs: []uint32{2, 3}}
	leaf := &engine.TableMeta{OID: 2, Schema: "public", RelName: "p1", RelKind: "r"}
	leaves, err := partitionLeaves(map[uint32]*engine.TableMeta{1: root, 2: leaf}, root)
	if err == nil || leaves != nil {
		t.Fatalf("missing partition child must fail without partial leaves: leaves=%v err=%v", leaves, err)
	}
	root.ChildOIDs = []uint32{2}
	leaves, err = partitionLeaves(map[uint32]*engine.TableMeta{1: root, 2: leaf}, root)
	if err != nil || len(leaves) != 1 || leaves[0] != leaf {
		t.Fatalf("complete partition tree should resolve: leaves=%v err=%v", leaves, err)
	}
}

func TestV144PartitionCycleFailsClosed(t *testing.T) {
	root := &engine.TableMeta{OID: 1, Schema: "public", RelName: "p", RelKind: "p", ChildOIDs: []uint32{2}}
	child := &engine.TableMeta{OID: 2, Schema: "public", RelName: "p1", RelKind: "p", ChildOIDs: []uint32{1}}
	leaves, err := partitionLeaves(map[uint32]*engine.TableMeta{1: root, 2: child}, root)
	if err == nil || leaves != nil || !strings.Contains(err.Error(), "环") {
		t.Fatalf("partition cycle must fail closed: leaves=%v err=%v", leaves, err)
	}
}

func TestV144SingleFilePartitionMultiLeafFailsClosed(t *testing.T) {
	file := filepath.Join(t.TempDir(), "12345")
	if err := os.WriteFile(file, []byte{}, 0o644); err != nil {
		t.Fatal(err)
	}
	parent := &engine.TableMeta{OID: 1, Schema: "public", RelName: "p", RelKind: "p"}
	leaves := []*engine.TableMeta{
		{OID: 2, Schema: "public", RelName: "p1", RelKind: "r"},
		{OID: 3, Schema: "public", RelName: "p2", RelKind: "r"},
	}
	o := &config.Options{DataFile: file}
	if err := singleFilePartitionGuard(o, parent, leaves); err == nil {
		t.Fatal("single data file must not be reused for multiple partition leaves")
	}
	if err := singleFilePartitionGuard(o, parent, leaves[:1]); err != nil {
		t.Fatalf("single leaf keeps the existing single-file path: %v", err)
	}
	o.DataFile = t.TempDir()
	if err := singleFilePartitionGuard(o, parent, leaves); err != nil {
		t.Fatalf("database directory input should still expand all leaves: %v", err)
	}
}

func TestV144BatchRejectsSharedExplicitToast(t *testing.T) {
	tasks := []*engine.TableMeta{{OID: 1, Schema: "public", RelName: "a"}, {OID: 2, Schema: "public", RelName: "b"}}
	if _, err := dedupAndCheckTasks(&config.Options{Output: t.TempDir() + "/", Toast: "toast"}, tasks); err == nil {
		t.Fatal("multiple tables must not share an explicit TOAST file")
	}
}

func TestV144ImportAllFailsWhenRecordedDDLIsMissing(t *testing.T) {
	dir := t.TempDir()
	entries := []integrity.ExportReportEntry{{Table: "public.t", File: filepath.Join(dir, "t.sql"), DDLFile: filepath.Join(dir, "t.ddl"), Format: "sql"}}
	if err := makeImportAllScript(dir, entries, false, ",", nil); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "import_all.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "if [ ! -f 't.ddl' ]") || !strings.Contains(string(b), "exit 1") {
		t.Fatalf("missing DDL is not fail-closed: %s", b)
	}
}
