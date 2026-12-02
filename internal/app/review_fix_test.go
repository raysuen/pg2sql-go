package app

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pg2sql/internal/config"
	"pg2sql/internal/datatype"
	"pg2sql/internal/engine"
	"pg2sql/internal/integrity"
)

func TestReviewPartitionParentMissingKeyIsAudited(t *testing.T) {
	integrity.ResetSkip()
	tm := &engine.TableMeta{Schema: "app", RelName: "p", RelKind: "p", PartStrat: 'r',
		Columns: []engine.ColumnDef{{Name: "id", AttNum: 1, TypeOID: 23}}}
	out := generateDDL(tm)
	if strings.Contains(out, "PARTITION BY RANGE") || !strings.Contains(out, "分区键无法离线还原") {
		t.Fatalf("missing parent partition fallback: %s", out)
	}
	var skips []integrity.SkipEntry
	for _, sk := range integrity.SkippedObjects.Snapshot() {
		if sk.Reason == "partition_bound_unresolved" && sk.Table == tm.FullName() {
			skips = append(skips, sk)
		}
	}
	if len(skips) != 1 {
		t.Fatalf("parent partition loss not audited: %+v", skips)
	}
	if v := integrity.BuildVerdict(integrity.ReportSummary{TablesTotal: 1}, nil, nil, skips); v.Level != "fail" {
		t.Fatalf("partition loss must fail closed, got %+v", v)
	}
	integrity.ResetSkip()
}

func TestReviewPartitionChildMissingBoundIsAudited(t *testing.T) {
	integrity.ResetSkip()
	tm := &engine.TableMeta{Schema: "app", RelName: "c", RelKind: "r", PartParent: 1,
		PartParentQual: `"app"."p"`, Columns: []engine.ColumnDef{{Name: "id", AttNum: 1, TypeOID: 23}}}
	out := generateDDL(tm)
	if strings.Contains(out, "PARTITION OF") || !strings.Contains(out, "ATTACH PARTITION") {
		t.Fatalf("missing child partition fallback: %s", out)
	}
	found := false
	for _, sk := range integrity.SkippedObjects.Snapshot() {
		if sk.Reason == "partition_bound_unresolved" && sk.Table == tm.FullName() {
			found = true
		}
	}
	if !found {
		t.Fatal("missing child relpartbound not audited")
	}
	integrity.ResetSkip()
}

func TestReviewVirtualGeneratedColumnFallbackIsAudited(t *testing.T) {
	integrity.ResetSkip()
	t.Cleanup(integrity.ResetSkip)
	tm := &engine.TableMeta{Schema: "app", RelName: "v", RelKind: "r", Columns: []engine.ColumnDef{
		{Name: "stored", AttNum: 1, TypeOID: 23},
		{Name: "virtual", AttNum: 2, TypeOID: 23, AttGenerated: "v", NotNull: true},
	}}
	out := generateDDL(tm)
	if !strings.Contains(out, "虚拟生成列") || !strings.Contains(out, "按源库表达式重建") || strings.Contains(out, `"virtual" int4 NOT NULL`) {
		t.Fatalf("virtual column fallback changed: %s", out)
	}
	skips := integrity.SkippedObjects.Snapshot()
	if len(skips) != 1 || skips[0].Reason != "virtual_generated_unresolved" || !strings.Contains(skips[0].Detail, "virtual") {
		t.Fatalf("virtual column degradation not audited: %+v", skips)
	}
	s := integrity.BuildSummary([]integrity.ExportReportEntry{{Table: tm.FullName()}}, skips, nil)
	if s.TablesSkipped != 0 || s.SkippedNonTable != 1 {
		t.Fatalf("column degradation must not count as a skipped table: %+v", s)
	}
	if v := integrity.BuildVerdict(s, nil, nil, skips); v.Level != "warn" || !strings.Contains(strings.Join(v.Reasons, ";"), "虚拟生成列") {
		t.Fatalf("virtual column degradation must warn: %+v", v)
	}
}

type reviewFailWriter struct {
	calls int
	fail  int
}

func (w *reviewFailWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls == w.fail {
		return 0, errors.New("write failed")
	}
	return len(p), nil
}

type reviewShortWriter struct{}

func (reviewShortWriter) Write(p []byte) (int, error) { return len(p) - 1, nil }

func TestReviewSchemaStdoutWriteErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		w        *reviewFailWriter
		wantCall int
	}{
		{"header", &reviewFailWriter{fail: 1}, 1},
		{"body", &reviewFailWriter{fail: 2}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, err := writeSchemaDDL(tc.w, "header", "body")
			if err == nil || n != int64(tc.wantCall-1)*int64(len("header")) || tc.w.calls != tc.wantCall {
				t.Fatalf("write error not propagated: n=%d err=%v calls=%d", n, err, tc.w.calls)
			}
		})
	}
	if n, err := writeSchemaDDL(reviewShortWriter{}, "header", "body"); err != io.ErrShortWrite || n != int64(len("header")-1) {
		t.Fatalf("short write not detected: n=%d err=%v", n, err)
	}
	var b strings.Builder
	if n, err := writeSchemaDDL(&b, "header", "body"); err != nil || n != int64(len("headerbody")) || b.String() != "headerbody" {
		t.Fatalf("valid write: n=%d err=%v body=%q", n, err, b.String())
	}
}

func TestReviewSchemaOnlyInitializesDynamicTypes(t *testing.T) {
	dbDir := t.TempDir()
	outDir := t.TempDir()
	oldScanner := datatype.DynamicScanner
	oldHook := datatype.PostScanHook
	oldDefs := datatype.DynamicTypeDefs
	calls := 0
	datatype.DynamicScanner = func(gotDir string, version int, isKB bool) *datatype.DynamicScan {
		calls++
		if gotDir != dbDir || version != 12 || isKB {
			t.Fatalf("scanner args = %q, %d, %v", gotDir, version, isKB)
		}
		return &datatype.DynamicScan{TypeDefs: map[uint32]*datatype.TypeDef{
			9100: {OID: 9100, Name: "mood", Type: 'e', Array: 9101},
			9101: {OID: 9101, Name: "_mood", Type: 'b', Elem: 9100},
		}}
	}
	datatype.PostScanHook = nil
	reportSink.reset()
	t.Cleanup(func() {
		datatype.DynamicScanner = oldScanner
		datatype.PostScanHook = oldHook
		datatype.DynamicTypeDefs = oldDefs
		reportSink.reset()
	})

	out := filepath.Join(outDir, "schema.ddl")
	_, err := exportSchemaObjects(&config.Options{DDL: true, DataFile: dbDir, Output: out})
	if err == nil {
		t.Fatal("schema export without namespace/class catalogs must fail")
	}
	if calls != 1 {
		t.Fatalf("independent schema export did not initialize dynamic catalog: calls=%d", calls)
	}
	if _, ok := datatype.UserArrayElemOID(9101); !ok {
		t.Fatal("dynamic array metadata missing after independent schema initialization")
	}
	if _, err := os.Stat(filepath.Join(outDir, "schema_objects.ddl")); !os.IsNotExist(err) {
		t.Fatalf("failed schema export created an artifact: %v", err)
	}
}
