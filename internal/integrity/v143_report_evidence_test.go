package integrity

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestV143SummarySeparatesFailuresAuxiliaryAndMissingStats(t *testing.T) {
	entries := []ExportReportEntry{
		{Table: "public.t", Rows: 3, RowsCheck: "unanalyzed", PagesCheck: "nostats"},
		{Table: "public.failed", Error: "write failed", Rows: 1},
		{Table: "pg_catalog.schema_objects"},
		{Table: "pg_catalog.large_objects"},
		{Table: "pg_catalog.pg_authid"},
	}
	s := BuildSummary(entries, nil, nil)
	if s.TablesTotal != 1 || s.TablesFailed != 1 {
		t.Fatalf("tables total/failed = %d/%d, want 1/1", s.TablesTotal, s.TablesFailed)
	}
	if s.RowsExported != 4 {
		t.Fatalf("rows exported = %d, want 4", s.RowsExported)
	}
	if s.TablesUnanalyzed != 1 || s.TablesNoPageStats != 1 {
		t.Fatalf("missing statistics = %d/%d", s.TablesUnanalyzed, s.TablesNoPageStats)
	}
}

func TestV143AuxiliaryCountsDoNotInflateTableRows(t *testing.T) {
	entries := []ExportReportEntry{
		{Table: "public.t", Rows: 10},
		{Table: "pg_catalog.pg_authid", Rows: 3},
		{Table: "pg_catalog.large_objects", Rows: 2},
	}
	s := BuildSummary(entries, nil, nil)
	if s.TablesTotal != 1 || s.RowsExported != 10 {
		t.Fatalf("auxiliary object counts inflated table totals: %+v", s)
	}
}

func TestV143AuxiliarySuccessSurvivesFilterOnlyTables(t *testing.T) {
	s := BuildSummary([]ExportReportEntry{{Table: "pg_catalog.schema_objects"}}, []SkipEntry{{Reason: "schema_filter"}}, nil)
	v := BuildVerdict(s, nil, nil, []SkipEntry{{Reason: "schema_filter"}})
	if v.Level == "fail" {
		t.Fatalf("successful auxiliary export was judged as all-filtered failure: %+v", v)
	}
}

func TestV143LargeObjectRefusalsAlwaysFailAndAreNotTables(t *testing.T) {
	for _, reason := range []string{"lo_page_dup", "lo_page_incomplete", "lo_tail_unverified", "lo_metadata_missing", "lo_metadata_invalid", "lo_metadata_unavailable"} {
		t.Run(reason, func(t *testing.T) {
			skips := []SkipEntry{{Table: "large_object.1", Reason: reason}}
			s := BuildSummary([]ExportReportEntry{{Table: "public.t", Rows: 1}}, skips, nil)
			if s.TablesSkipped != 0 || s.SkippedNonTable != 1 {
				t.Fatalf("large-object refusal counted as a skipped table: %+v", s)
			}
			v := BuildVerdict(s, &DbState{StateCode: 1}, nil, skips)
			if v.Level != "fail" || !strings.Contains(strings.Join(v.Reasons, ";"), "大对象") {
				t.Fatalf("large-object refusal must fail: %+v", v)
			}
		})
	}
}

func TestV143VerdictSuccessfulAuxiliaryExportIsNonEmpty(t *testing.T) {
	for _, table := range []string{"pg_catalog.schema_objects", "pg_catalog.large_objects", "pg_catalog.pg_authid"} {
		t.Run(table, func(t *testing.T) {
			s := BuildSummary([]ExportReportEntry{{Table: table}}, nil, nil)
			if s.TablesTotal != 0 || s.auxiliaryExported != 1 {
				t.Fatalf("辅助产物不得计入表数，但必须参与非空判定: %+v", s)
			}
			v := BuildVerdict(s, &DbState{StateCode: 1}, nil, nil)
			if v.Level != "ok" {
				t.Fatalf("纯辅助导出成功不应判 fail: %+v", v)
			}
			for _, reason := range v.Reasons {
				if strings.Contains(reason, "未发现任何可导出对象") {
					t.Fatalf("成功的辅助产物被误判为零对象: %+v", v)
				}
			}
		})
	}
}

func TestV143VerdictAuxiliaryFailureAndAllSkippedStillFail(t *testing.T) {
	failed := BuildSummary([]ExportReportEntry{{Table: "pg_catalog.pg_authid", Error: "read failed"}}, nil, nil)
	if failed.auxiliaryExported != 0 {
		t.Fatalf("失败条目不得充当成功辅助产物: %+v", failed)
	}
	if v := BuildVerdict(failed, &DbState{StateCode: 1}, nil, nil); v.Level != "fail" || !strings.Contains(strings.Join(v.Reasons, ";"), "导出失败") {
		t.Fatalf("辅助导出失败必须判 fail: %+v", v)
	}

	skips := []SkipEntry{{Table: "public.t", Reason: "schema_filter"}}
	allSkipped := BuildSummary(nil, skips, nil)
	if v := BuildVerdict(allSkipped, &DbState{StateCode: 1}, nil, skips); v.Level != "fail" || !strings.Contains(strings.Join(v.Reasons, ";"), "过滤条件筛选后没有任何表") {
		t.Fatalf("全部跳过仍必须判 fail: %+v", v)
	}
	if v := BuildVerdict(BuildSummary(nil, nil, nil), &DbState{StateCode: 1}, nil, nil); v.Level != "fail" || !strings.Contains(strings.Join(v.Reasons, ";"), "未发现任何可导出对象") {
		t.Fatalf("零产物仍必须判 fail: %+v", v)
	}
}

func TestV143VerdictSystemCatalogIOFails(t *testing.T) {
	s := BuildSummary([]ExportReportEntry{{Table: "public.t"}}, nil, nil)
	skips := []SkipEntry{{Table: "pg_catalog.pg_class", Reason: "sys_catalog_io_error"}}
	v := BuildVerdict(s, &DbState{StateCode: 1}, nil, skips)
	if v.Level != "fail" || !strings.Contains(strings.Join(v.Reasons, ";"), "系统目录读取失败") {
		t.Fatalf("system catalog I/O error must fail: %+v", v)
	}
}

func TestV143VerdictMissingControlEvidenceWarns(t *testing.T) {
	s := BuildSummary([]ExportReportEntry{{Table: "public.t", RowsCheck: "match", PagesCheck: "match"}}, nil, nil)
	v := BuildVerdict(s, nil, nil, nil)
	if v.Level != "warn" || !strings.Contains(strings.Join(v.Reasons, ";"), "pg_control/sys_control") {
		t.Fatalf("missing control evidence must warn: %+v", v)
	}
}

func TestV143FunctionSkipsAreNotTablesAndProduceWarnings(t *testing.T) {
	reasons := []string{
		"proc_signature_unresolved",
		"proc_kind_unsupported",
		"proc_config_unresolved",
		"proc_arg_default_unresolved",
	}
	skips := make([]SkipEntry, 0, len(reasons))
	for i, reason := range reasons {
		skips = append(skips, SkipEntry{Table: "aud.f" + string(rune('a'+i)), RelKind: "f", Reason: reason})
	}
	s := BuildSummary([]ExportReportEntry{{Table: "pg_catalog.schema_objects"}}, skips, nil)
	if s.TablesSkipped != 0 || s.FunctionsIncomplete != len(reasons) || s.TablesTotal != 0 {
		t.Fatalf("function skips must not inflate table accounting: %+v", s)
	}
	v := BuildVerdict(s, &DbState{StateCode: 1}, nil, skips)
	if v.Level != "warn" {
		t.Fatalf("successful schema export with incomplete functions should warn: %+v", v)
	}
	joined := strings.Join(v.Reasons, ";")
	for _, reason := range reasons {
		if !strings.Contains(joined, "reason="+reason) {
			t.Errorf("missing verdict reason for %s: %s", reason, joined)
		}
	}
	if strings.Contains(joined, "过滤条件筛选后没有任何表") {
		t.Fatalf("function skip was mistaken for filtered table: %+v", v)
	}
	// v1.4.6（十二审 P1-4）：函数跳过不再否决"过滤后空导出"判定（函数有独立
	// warn 分支，上面已断言原因码齐全）；旧断言把混合场景挡在 fail 之外致 rc=0。
	if !filterOnlySkips(skips) {
		t.Fatal("function omissions must not veto the filtered-empty-run fail")
	}
	if v := BuildVerdict(BuildSummary(nil, skips, nil), &DbState{StateCode: 1}, nil, skips); v.Level != "fail" {
		t.Fatalf("skip-only run without an exported artifact must still fail: %+v", v)
	}
}

func TestV143DDLChecksumIsSerialized(t *testing.T) {
	b, err := json.Marshal(ExportReportEntry{Table: "public.t", Checksum: "data", DDLChecksum: "ddl"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"ddl_checksum":"ddl"`) {
		t.Fatalf("DDL checksum missing from report JSON: %s", b)
	}
}

func TestV143DecodeDegradationIsNotSkippedTable(t *testing.T) {
	skips := []SkipEntry{{Table: "public.t", Reason: "value_decode_degraded"}}
	s := BuildSummary([]ExportReportEntry{{Table: "public.t", Rows: 2}}, skips, nil)
	if s.TablesSkipped != 0 || s.ValueDecodeDegraded != 1 || s.SkippedNonTable != 1 {
		t.Fatalf("value-level warning changed table accounting: %+v", s)
	}
	// v1.4.6（十二审 P1-4）：解码降级/虚拟列有独立 warn 分支，与过滤类混合时
	// 空导出仍须走 fail（旧语义让 rc=0 放行"实际零表导出"）。
	if !filterOnlySkips(skips) {
		t.Fatal("decode degradation must not veto the filtered-empty-run fail")
	}
}

func TestV143TriggerAndFKDefinitionOmissionsAffectVerdict(t *testing.T) {
	for _, reason := range []string{"trigger_args_unresolved", "trigger_update_of_unresolved", "trigger_when_unresolved", "fk_definition_unresolved"} {
		t.Run(reason, func(t *testing.T) {
			skips := []SkipEntry{{Table: "public.t", Reason: reason}}
			v := BuildVerdict(BuildSummary([]ExportReportEntry{{Table: "public.t", Rows: 1}}, skips, nil), &DbState{StateCode: 1}, nil, skips)
			want := "触发器"
			if reason == "fk_definition_unresolved" {
				want = "外键"
			}
			if v.Level != "warn" || !strings.Contains(strings.Join(v.Reasons, ";"), want) {
				t.Fatalf("omission %s missing from verdict: %+v", reason, v)
			}
			if filterOnlySkips(skips) {
				t.Fatalf("omission %s was treated as a normal filter", reason)
			}
		})
	}
}
