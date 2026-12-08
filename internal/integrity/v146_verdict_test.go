// v1.4.6（十二审）verdict 修复回归：P1-4 混合跳过空导出、P2-2 自定义类型缺表、
// P2-3 主键元数据降级。
package integrity

import (
	"strings"
	"testing"
)

// P1-4：过滤类跳过与域/虚拟列/解码降级混合时，空导出仍必须 fail
// （旧实现把域/虚拟列当表级跳过一次判定，混合场景落地 warn、rc=0）。
func TestVerdictMixedFilterAndSyntheticSkipsFailEmptyExport(t *testing.T) {
	s := ReportSummary{TablesSkipped: 3}
	skips := []SkipEntry{
		{Schema: "other", Table: "t1", Reason: "schema_filter"},
		{Schema: "public", Table: "d1", RelKind: RelKindDomain, Reason: "domain_default_unresolved"},
		{Schema: "public", Table: "t2", Reason: "virtual_generated_unresolved", Detail: "g int GENERATED ALWAYS AS (a+1)"},
	}
	v := BuildVerdict(s, nil, nil, skips)
	if v.Level != "fail" {
		t.Fatalf("过滤+域/虚拟列混合空导出必须 fail，got %q: %v", v.Level, v.Reasons)
	}
	found := false
	for _, r := range v.Reasons {
		if strings.Contains(r, "过滤条件筛选后没有任何表被导出") {
			found = true
		}
	}
	if !found {
		t.Fatalf("fail 理由必须指向过滤筛选空集: %v", v.Reasons)
	}
}

// P2-2：自定义类型定义不完整 → CREATE TABLE 被省略，属实质缺表，必须 fail。
func TestVerdictCustomTypeUnresolvedFails(t *testing.T) {
	s := ReportSummary{TablesSkipped: 1}
	skips := []SkipEntry{
		{Schema: "public", Table: "t1", Reason: "custom_type_unresolved", Detail: "类型 public.mood 未解析"},
	}
	v := BuildVerdict(s, nil, nil, skips)
	if v.Level != "fail" {
		t.Fatalf("custom_type_unresolved 必须 fail，got %q: %v", v.Level, v.Reasons)
	}
	joined := strings.Join(v.Reasons, "\n")
	if !strings.Contains(joined, "custom_type_unresolved") {
		t.Fatalf("fail 理由必须包含原因码: %v", v.Reasons)
	}
}

// P2-3：主键约束名/延迟性元数据缺失 → 结构降级，数据不变，口径为 warn。
func TestVerdictPrimaryKeyMetadataWarns(t *testing.T) {
	s := ReportSummary{TablesTotal: 1, TablesSkipped: 1}
	skips := []SkipEntry{
		{Schema: "public", Table: "t1", Reason: "primary_key_metadata_unresolved", Detail: "conname 缺失"},
	}
	v := BuildVerdict(s, nil, nil, skips)
	if v.Level != "warn" {
		t.Fatalf("primary_key_metadata_unresolved 应为 warn，got %q: %v", v.Level, v.Reasons)
	}
	joined := strings.Join(v.Reasons, "\n")
	if !strings.Contains(joined, "PRIMARY KEY") {
		t.Fatalf("warn 理由必须说明已按内联 PRIMARY KEY 输出: %v", v.Reasons)
	}
}
