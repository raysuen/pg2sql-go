package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pg2sql/internal/charset"
	"pg2sql/internal/config"
	"pg2sql/internal/engine"
	"pg2sql/internal/integrity"
)

func TestV143CatalogDDLWarningFailsReport(t *testing.T) {
	integrity.ResetSkip()
	defer integrity.ResetSkip()
	tm := &engine.TableMeta{Schema: "public", RelName: "t", RelKind: "r"}
	registerCheckSkip(tm, "系统目录缺失/不可读: pg_constraint/sys_constraint（UNIQUE/EXCLUDE/CHECK）")
	registerCheckSkip(tm, "序列 public.s 属性不可用，CREATE SEQUENCE 与 DEFAULT nextval 已省略")
	skips := integrity.SkippedObjects.Snapshot()
	if len(skips) != 1 || skips[0].Reason != "sys_catalog_io_error" {
		t.Fatalf("catalog DDL loss must fail the report: %+v", skips)
	}
	summary := integrity.BuildSummary(nil, skips, nil)
	if got := integrity.BuildVerdict(summary, nil, nil, skips).Level; got != "fail" {
		t.Fatalf("verdict = %s, want fail", got)
	}
}

// v1.4.2（审计 P1-1）：报告路径必须与源文件/导出产物做 SameFile 检查。
func TestV142ReportPathGuard(t *testing.T) {
	resetExportPathRegistry()
	defer resetExportPathRegistry()

	dir := t.TempDir()
	src := filepath.Join(dir, "heap.dat")
	out := filepath.Join(dir, "data.sql")
	if err := os.WriteFile(src, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, []byte("y"), 0644); err != nil {
		t.Fatal(err)
	}
	registerExportSources(src)
	registerExportOutput(out)
	o := &config.Options{}

	if err := guardReportPath(src, o); err == nil {
		t.Fatal("报告路径指向源文件时必须拒绝")
	}
	if err := guardReportPath(out, o); err == nil {
		t.Fatal("报告路径指向已导出产物时必须拒绝")
	}
	if err := guardReportPath(filepath.Join(dir, "report.json"), o); err != nil {
		t.Fatalf("正常报告路径不应被拒绝: %v", err)
	}

	// --datadir 内任意路径都可能是源数据文件，必须拒绝
	dd := filepath.Join(dir, "base")
	if err := os.MkdirAll(dd, 0755); err != nil {
		t.Fatal(err)
	}
	o2 := &config.Options{Datadir: dd}
	if err := guardReportPath(filepath.Join(dd, "report.json"), o2); err == nil {
		t.Fatal("报告路径落在 --datadir 内时必须拒绝")
	}
}

// v1.4.2（审计 P2-13）：schema/table 中的点号必须编码，避免路径碰撞。
func TestV142FileNameCollision(t *testing.T) {
	a := filepath.Join("out", sanitizeFileComponent("a.b")+"."+sanitizeFileComponent("c")+".sql")
	b := filepath.Join("out", sanitizeFileComponent("a")+"."+sanitizeFileComponent("b.c")+".sql")
	if a == b {
		t.Fatalf("不同对象生成了同一路径: %s", a)
	}
	if got := sanitizeFileComponent("normal"); got != "normal" {
		t.Fatalf("普通名称不应被改写: %q", got)
	}
}

// v1.4.2（审计 P3）：引号内首尾空格必须保留。
func TestV142SplitTableNamesQuotedSpace(t *testing.T) {
	got, err := splitTableNames(`a, " t ", b.c`)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a", " t ", "b.c"}
	if len(got) != len(want) {
		t.Fatalf("got %#v want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %#v want %#v", got, want)
		}
	}
}

func TestV143ReportGuardPositionalDatadir(t *testing.T) {
	resetExportPathRegistry()
	defer resetExportPathRegistry()
	root := t.TempDir()
	control := filepath.Join(root, "global", "pg_control")
	if err := os.MkdirAll(filepath.Dir(control), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(control, []byte("source-control"), 0644); err != nil {
		t.Fatal(err)
	}
	registerExportSources(root)
	o := &config.Options{DataFile: root}
	if err := guardReportPath(control, o); err == nil {
		t.Fatal("位置参数数据目录内的 pg_control 必须拒绝作为报告目标")
	}
}

// TestV143ReportGuardSingleFileProtectsDatabaseDir：单文件输入不得把报告写进
// 实际源文件所在数据库目录，即使目标是未被 registerExportSources 登记的 1259。
func TestV143ReportGuardSingleFileProtectsDatabaseDir(t *testing.T) {
	resetExportPathRegistry()
	defer resetExportPathRegistry()
	root := t.TempDir()
	dbDir := filepath.Join(root, "base", "16384")
	if err := os.MkdirAll(dbDir, 0755); err != nil {
		t.Fatal(err)
	}
	catalogFile := filepath.Join(dbDir, "1259")
	sourceFile := filepath.Join(dbDir, "26489")
	if err := os.WriteFile(catalogFile, []byte("catalog-source"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sourceFile, []byte("heap-source"), 0644); err != nil {
		t.Fatal(err)
	}
	registerExportSources(sourceFile)
	o := &config.Options{DataFile: sourceFile}
	if err := guardReportPath(catalogFile, o); err == nil {
		t.Fatal("单文件输入的报告不得覆盖同库 1259")
	}
	if err := guardReportPath(filepath.Join(dbDir, "new-report.json"), o); err == nil {
		t.Fatal("单文件输入的报告不得新建在源数据库目录内")
	}
	outside := filepath.Join(root, "reports", "report.json")
	if err := guardReportPath(outside, o); err != nil {
		t.Fatalf("数据库目录外的报告路径不应被拒绝: %v", err)
	}
}

// TestV143AuxiliaryFailureReplacesStaleReport：辅助导出失败必须写出本次 fail
// 报告，不能保留上一次 ok 结论，也不能把失败条目当成成功辅助产物。
func TestV143AuxiliaryFailureReplacesStaleReport(t *testing.T) {
	resetRunState()
	defer resetRunState()
	dir := t.TempDir()
	reportPath := filepath.Join(dir, "report.json")
	stale := []byte(`{"verdict":{"level":"ok"},"stale_marker":"previous-run"}`)
	if err := os.WriteFile(reportPath, stale, 0644); err != nil {
		t.Fatal(err)
	}
	o := &config.Options{Report: true, ReportPath: reportPath, Roles: true}
	if err := runPostExportStepsAndReportOnError(o); err == nil {
		t.Fatal("无数据库目录的角色导出应失败")
	}
	data, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "stale_marker") {
		t.Fatalf("失败后仍残留旧报告: %s", data)
	}
	var rep struct {
		Verdict integrity.ReportVerdict       `json:"verdict"`
		Summary integrity.ReportSummary       `json:"summary"`
		Exports []integrity.ExportReportEntry `json:"exports"`
	}
	if err := json.Unmarshal(data, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Verdict.Level != "fail" || rep.Summary.TablesFailed != 1 {
		t.Fatalf("辅助导出失败报告必须为 fail: verdict=%+v summary=%+v", rep.Verdict, rep.Summary)
	}
	if len(rep.Exports) != 1 || rep.Exports[0].Table != "pg_catalog.pg_authid" || rep.Exports[0].Error == "" {
		t.Fatalf("辅助导出失败条目缺失: %+v", rep.Exports)
	}
}

func TestV143TerminalFailureReplacesStaleReport(t *testing.T) {
	resetRunState()
	defer resetRunState()
	dir := t.TempDir()
	reportPath := filepath.Join(dir, "report.json")
	if err := os.WriteFile(reportPath, []byte(`{"verdict":{"level":"ok"},"stale_marker":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	o := &config.Options{Report: true, ReportPath: reportPath}
	recordRunFailure(o, fmt.Errorf("catalog parse failed"))
	data, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "stale_marker") {
		t.Fatalf("terminal failure did not replace stale report: %s", data)
	}
	var rep struct {
		Verdict integrity.ReportVerdict       `json:"verdict"`
		Exports []integrity.ExportReportEntry `json:"exports"`
	}
	if err := json.Unmarshal(data, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Verdict.Level != "fail" || len(rep.Exports) != 1 || !strings.Contains(rep.Exports[0].Error, "catalog parse failed") {
		t.Fatalf("terminal failure report missing error: %s", data)
	}
}

func TestV143OutputGuardInventedSegment(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "16391")
	if err := os.WriteFile(src, []byte("heap"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := guardOutputAgainstSource(src+".2", src, ""); err == nil {
		t.Fatal("不存在的数字续段必须拒绝作为输出目标")
	}
	out := filepath.Join(dir, "rows.sql")
	if err := guardOutputAgainstSource(out, src, ""); err != nil {
		t.Fatalf("普通输出路径不应被拒绝: %v", err)
	}
}

func TestV143OutputGuardSourceDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := guardOutputAgainstSource(filepath.Join(dir, "new.sql"), dir); err == nil {
		t.Fatal("源目录内新建输出必须拒绝")
	}
	if err := guardOutputAgainstSource(filepath.Join(t.TempDir(), "new.sql"), dir); err != nil {
		t.Fatalf("源目录外输出不应被拒绝: %v", err)
	}
	src := filepath.Join(dir, "12345")
	if err := os.WriteFile(src, []byte("heap"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := guardOutputAgainstSource(filepath.Join(dir, "global", "new.sql"), src, dir); err == nil {
		t.Fatal("--datadir 内输出必须拒绝，即使位置参数是单表文件")
	}
}

func TestV143DefaultReportUsesFilePrefixParent(t *testing.T) {
	resetExportPathRegistry()
	defer resetExportPathRegistry()
	reportSink.reset()
	integrity.ResetSkip()
	dir := t.TempDir()
	prefix := filepath.Join(dir, "rows")
	reportSink.add(integrity.ExportReportEntry{Table: "public.t", Format: "csv", Rows: 1})
	writeReport(&config.Options{Output: prefix, Report: true})
	path := filepath.Join(dir, "report.json")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("report should be written beside file prefix: %v", err)
	}
	if _, err := os.Stat(filepath.Join(prefix, "report.json")); !os.IsNotExist(err) {
		t.Fatalf("file prefix must not become a report directory, stat error: %v", err)
	}
}

func TestV143ReportSinkReset(t *testing.T) {
	reportSink.reset()
	reportSink.add(integrity.ExportReportEntry{Table: "public.old"})
	reportSink.reset()
	if got := reportSink.snapshot(); len(got) != 0 {
		t.Fatalf("reset left stale report entries: %+v", got)
	}
}

func TestV143ResetRunState(t *testing.T) {
	oldEncoding := charset.CurTextEncoding()
	defer charset.SetTextEncoding(oldEncoding)
	charset.SetTextEncoding("big5")
	reportSink.add(integrity.ExportReportEntry{Table: "public.old"})
	registerExportSources("old-source")
	registerExportOutput("old-output")
	integrity.AddSkip(integrity.SkipEntry{Table: "public.old", Reason: "named_missing"})
	batchExportActive = true
	resetRunState()
	if got := reportSink.snapshot(); len(got) != 0 {
		t.Fatalf("report entries not reset: %+v", got)
	}
	if got := integrity.SkippedObjects.Snapshot(); len(got) != 0 {
		t.Fatalf("skips not reset: %+v", got)
	}
	exportPathRegistry.mu.Lock()
	sources, outputs := len(exportPathRegistry.sources), len(exportPathRegistry.outputs)
	exportPathRegistry.mu.Unlock()
	if sources != 0 || outputs != 0 {
		t.Fatalf("path registry not reset: sources=%d outputs=%d", sources, outputs)
	}
	if batchExportActive {
		t.Fatal("batch export state not reset")
	}
	if charset.CurTextEncoding() == "big5" {
		t.Fatal("text encoding not reset")
	}
}
