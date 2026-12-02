// v1.4.3（四审 P1/P2）：meta.json 往返持久化 atthasmissing 快照与 pg_class 统计。
//
// Author: raysuen
package catalog

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestV143MetaJSONPersistsMissingAndStats(t *testing.T) {
	meta := MetaJSON{
		Database:  "db",
		PgVersion: 17,
		Tables: []MetaTableJSON{{
			Schema:      "public",
			Table:       "t",
			RelFileNode: 12345,
			RelPages:    5,
			RelTuples:   10.5,
			Columns: []MetaColumnJSON{
				{Name: "id", TypeOID: 23, Len: 4, AttNum: 1, AttAlign: "i", AttByVal: true},
				{Name: "c", TypeOID: 23, Len: 4, AttNum: 2, AttAlign: "i", AttByVal: true,
					Missing: []byte{7, 0, 0, 0}},
			},
		}},
	}
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "meta.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	_, tables, err := LoadMetaJSON(path)
	if err != nil {
		t.Fatal(err)
	}
	tm := tables["public.t"]
	if tm == nil {
		t.Fatal("表未加载")
	}
	if tm.RelPages != 5 || tm.RelTuples != 10.5 {
		t.Errorf("统计快照往返丢失: pages=%d tuples=%v（catalog-json 完整性自检会退化为 nostats）", tm.RelPages, tm.RelTuples)
	}
	if len(tm.Columns) != 2 {
		t.Fatalf("列数 = %d, want 2", len(tm.Columns))
	}
	if !bytes.Equal(tm.Columns[1].Missing, []byte{7, 0, 0, 0}) {
		t.Errorf("atthasmissing 快照往返丢失: %v", tm.Columns[1].Missing)
	}
}

// TestV143MetaJSONBackwardCompatible：旧 meta.json（无 missing/relpages/reltuples）
// 必须正常加载（缺省=无 quick default、统计未分析）。
func TestV143MetaJSONBackwardCompatible(t *testing.T) {
	data := []byte(`{"database":"db","pg_version":16,"tables":[{"schema":"public","table":"t","relfilenode":1,"primary_key":null,"columns":[{"name":"id","type_oid":23,"len":4,"attnum":1,"typmod":-1,"notnull":false,"dropped":false,"attalign":"i","attbyval":true,"attstorage":"p"}]}]}`)
	path := filepath.Join(t.TempDir(), "old.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	_, tables, err := LoadMetaJSON(path)
	if err != nil {
		t.Fatalf("旧格式加载失败: %v", err)
	}
	tm := tables["public.t"]
	if tm == nil {
		t.Fatal("表未加载")
	}
	if tm.Columns[0].Missing != nil {
		t.Errorf("旧格式列不应带 Missing: %v", tm.Columns[0].Missing)
	}
	if tm.RelPages != 0 || tm.RelTuples != 0 {
		t.Errorf("旧格式统计应为 0: pages=%d tuples=%v", tm.RelPages, tm.RelTuples)
	}
}
