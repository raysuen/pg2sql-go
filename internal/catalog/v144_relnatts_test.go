// v1.4.4（八审 P1）：relnatts 随 meta.json 持久化往返。
//
// export 的幽灵列数据行截断以 tm.RelNatts<=0 为门控：relnatts>0 表示 catalog 已按
// 权威列数过滤幽灵列，不得再按行截断（否则误删 ADD COLUMN 可空尾列）。catalog-json
// 单文件模式往返后必须保留 relnatts，否则该模式会复现尾列丢失。
package catalog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestV144MetaJSONPersistsRelNatts(t *testing.T) {
	meta := MetaJSON{
		Database:  "db",
		PgVersion: 18,
		Tables: []MetaTableJSON{{
			Schema: "public", Table: "t", RelFileNode: 1, RelNatts: 3,
			Columns: []MetaColumnJSON{
				{Name: "a", TypeOID: 23, Len: 4, AttNum: 1, AttAlign: "i", AttByVal: true},
				{Name: "note", TypeOID: 25, Len: -1, AttNum: 2, AttAlign: "i", AttStorage: "x"},
				{Name: "flag", TypeOID: 23, Len: 4, AttNum: 3, AttAlign: "i", AttByVal: true},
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
	if tm.RelNatts != 3 {
		t.Errorf("relnatts 往返丢失: got %d want 3（export 会误按数据行截断 ADD COLUMN 尾列）", tm.RelNatts)
	}
	if len(tm.Columns) != 3 {
		t.Errorf("列数 = %d, want 3", len(tm.Columns))
	}
}

func TestV144MetaJSONRelNattsBackwardCompatible(t *testing.T) {
	// 旧 meta.json 无 relnatts → 缺省 0（export 保留数据行截断兜底，与修复前一致）。
	data := []byte(`{"database":"db","pg_version":16,"tables":[{"schema":"public","table":"t","relfilenode":1,"columns":[{"name":"id","type_oid":23,"len":4,"attnum":1,"attalign":"i","attbyval":true}]}]}`)
	path := filepath.Join(t.TempDir(), "old.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	_, tables, err := LoadMetaJSON(path)
	if err != nil {
		t.Fatalf("旧格式加载失败: %v", err)
	}
	if tm := tables["public.t"]; tm == nil || tm.RelNatts != 0 {
		t.Errorf("旧格式 relnatts 应为 0: %+v", tm)
	}
}
