package catalog

import (
	"testing"

	"pg2sql/internal/engine"
)

// v1.4.0（六审 N8）回归：PG12/13 pgAttributeLayout 的 attinhcount 必须按 int4 读，
// 否则 attcollation 错位恒 0 → COLLATE 全静默丢失（v1.2.17 只修了金仓分支）。
// 金样取自 PG12.22 实库 n1.fk 的 pg_attribute 段文件拷贝（/tmp/collprobe_db），
// note 列 attcollation=950（"C"）、note2=100（默认）。
// 本测试仅在金样目录存在时运行（CI 环境无该资产则跳过）。
func TestV140PG12AttrCollationLayout(t *testing.T) {
	dbDir := "/tmp/collprobe_db"
	p := engine.DetectSysFile(dbDir, 1249, map[string]bool{"pg_attribute": true, "sys_attribute": true}, 0)
	if p == "" {
		t.Skip("金样目录不存在（/tmp/collprobe_db），跳过")
	}
	const fkOID = 34699
	want := map[string]int{"id": 0, "pid": 0, "note": 950, "note2": 100}
	seen := map[string]int{}
	for tup := range engine.IterSysTuples(p, 12, false) {
		ar := engine.AttrFields(tup, 12, false)
		if ar == nil || ar.AttRelID != fkOID || ar.AttNum <= 0 {
			continue
		}
		seen[ar.AttName] = int(ar.AttCollation)
	}
	for name, exp := range want {
		if seen[name] != exp {
			t.Errorf("col=%s attcollation=%d 期望=%d", name, seen[name], exp)
		}
	}
}
