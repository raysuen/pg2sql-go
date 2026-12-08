package app

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pg2sql/internal/config"
	"pg2sql/internal/engine"
	"pg2sql/internal/integrity"
)

func TestExportMetaProtectsSourceAndReplacesHardlinkAtomically(t *testing.T) {
	dbDir := filepath.Join(t.TempDir(), "base", "16384")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(dbDir, "1259")
	sentinel := []byte("catalog-sentinel")
	if err := os.WriteFile(source, sentinel, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := exportMeta(&config.Options{Output: source}, dbDir, 8192); err == nil {
		t.Fatal("source path accepted as meta output")
	}
	alias := filepath.Join(t.TempDir(), "meta.json")
	if err := os.Link(source, alias); err != nil {
		t.Fatal(err)
	}
	if err := exportMeta(&config.Options{Output: alias}, dbDir, 8192); err != nil {
		t.Fatalf("atomic replacement of external hardlink failed: %v", err)
	}
	got, err := os.ReadFile(source)
	if err != nil || string(got) != string(sentinel) {
		t.Fatalf("source changed after meta export: %q, %v", got, err)
	}
	if fi, err := os.Stat(alias); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("meta output was not atomically replaced: %v", err)
	}
}

func TestV142SanitizeFileComponentInjective(t *testing.T) {
	cases := [][2]string{
		{"a.b", "c"}, {"a", "b.c"},
		{"a%b", "c"}, {"a", "b%c"},
		{"a/b", "c"}, {"a", "b\\c"},
		{"a_b", "c"}, {"a", "b_c"},
	}
	seen := map[string]string{}
	for _, c := range cases {
		got := sanitizeFileComponent(c[0]) + "." + sanitizeFileComponent(c[1])
		if prev, ok := seen[got]; ok {
			t.Fatalf("文件名碰撞: %q 与 %q -> %q", prev, c, got)
		}
		seen[got] = c[0] + "." + c[1]
	}
	if got := sanitizeFileComponent("订单 表"); got != "订单 表" {
		t.Fatalf("普通标识符被改写: %q", got)
	}
	if got := sanitizeFileComponent("../x"); strings.ContainsAny(got, `/\`) || got == ".." {
		t.Fatalf("路径穿越字符未编码: %q", got)
	}
}

func TestV142AtomicOutputAbortAndCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.sql")
	if err := os.WriteFile(path, []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}
	abortErr := errors.New("abort")
	if _, err := writeStreamAtomic(path, 0644, func(w io.Writer) (int64, error) {
		n, _ := w.Write([]byte("partial"))
		return int64(n), abortErr
	}); !errors.Is(err, abortErr) {
		t.Fatalf("写入错误未返回: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "old" {
		t.Fatalf("Abort 后原文件被破坏: %q, %v", data, err)
	}

	if _, err := writeStreamAtomic(path, 0644, func(w io.Writer) (int64, error) {
		n, err := w.Write([]byte("new"))
		return int64(n), err
	}); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "new" {
		t.Fatalf("Commit 未替换目标文件: %q, %v", data, err)
	}
}

func TestV143AtomicWritePreservesExistingPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.sql")
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(path, []byte("new"), 0644); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0600 {
		t.Fatalf("existing output permissions widened: got %04o want 0600", got)
	}

	newPath := filepath.Join(t.TempDir(), "new.sql")
	if err := writeFileAtomic(newPath, []byte("new"), 0640); err != nil {
		t.Fatal(err)
	}
	fi, err = os.Stat(newPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0640 {
		t.Fatalf("new output permissions mismatch: got %04o want 0640", got)
	}
}

func TestV143AuxiliaryOutputProtectsExplicitFile(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	output := filepath.Join(root, "output")
	for _, dir := range []string{source, output} {
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	o := &config.Options{DataFile: source, Output: output}
	sources := auxOutputSources(o, filepath.Join(output, "roles.sql"))
	if len(sources) != 5 || sources[0] != source || sources[1] != "" || sources[2] != "" || sources[3] != "" || sources[4] != "" {
		t.Fatalf("output directory must not be registered as its own source: %v", sources)
	}
	if err := guardOutputAgainstSource(filepath.Join(output, "roles.sql"), sources...); err != nil {
		t.Fatalf("auxiliary output inside its own directory rejected: %v", err)
	}

	for _, name := range []string{"schema_objects.ddl", "roles.ddl", "large_objects.sql"} {
		file := filepath.Join(output, name)
		if err := os.WriteFile(file, []byte("requested table DDL"), 0644); err != nil {
			t.Fatal(err)
		}
		o.Output = file
		sources = auxOutputSources(o, file)
		if len(sources) != 6 || sources[5] != file {
			t.Fatalf("explicit output must remain protected even when auxiliary destination matches: %v", sources)
		}
		if err := guardOutputAgainstSource(file, sources...); err == nil {
			t.Fatalf("auxiliary export must not overwrite explicit output %s", file)
		}
	}
}

func TestV143AuxiliaryOutputPreflightProtectsExplicitFile(t *testing.T) {
	cases := []struct {
		name string
		set  func(*config.Options)
	}{
		{"schema_objects.ddl", func(o *config.Options) { o.FullSchema = true }},
		{"large_objects.sql", func(o *config.Options) { o.LargeObjects = true }},
		{"roles.ddl", func(o *config.Options) { o.Roles = true }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.name)
			if err := os.WriteFile(path, []byte("DO NOT OVERWRITE"), 0644); err != nil {
				t.Fatal(err)
			}
			// v1.4.3（四审 P2）：-o 只有在"本次运行会向它写数据产物"时才是保留路径。
			// 这里构造单文件数据任务（位置参数为普通文件），此时辅助导出不得覆盖 -o。
			dataFile := filepath.Join(t.TempDir(), "16385")
			if err := os.WriteFile(dataFile, []byte("data"), 0644); err != nil {
				t.Fatal(err)
			}
			o := &config.Options{DataFile: dataFile, Output: path}
			tc.set(o)
			if err := preflightAuxiliaryOutputs(o); err == nil {
				t.Fatal("enabled auxiliary export must reject an explicit-output collision before export")
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != "DO NOT OVERWRITE" {
				t.Fatalf("preflight modified explicit output: %q, %v", data, err)
			}
		})
	}

	// 纯辅助运行（无表任务、位置参数为库目录）：-o 就是辅助产物本身，
	// README 的 `pg2sql <dbdir> --large-objects -o large_objects.sql` 必须放行。
	pureOut := filepath.Join(t.TempDir(), "large_objects.sql")
	pure := &config.Options{DataFile: t.TempDir(), Output: pureOut, LargeObjects: true}
	if err := preflightAuxiliaryOutputs(pure); err != nil {
		t.Fatalf("pure auxiliary run must not reserve its own -o path as source: %v", err)
	}

	o := &config.Options{Output: filepath.Join(t.TempDir(), "schema_objects.ddl")}
	if err := preflightAuxiliaryOutputs(o); err != nil {
		t.Fatalf("disabled auxiliary export must not reserve its default filename: %v", err)
	}
}

func TestV143ProtectsEntireClusterRoot(t *testing.T) {
	root := t.TempDir()
	dbDir := filepath.Join(root, "base", "12345")
	globalDir := filepath.Join(root, "global")
	for _, dir := range []string{dbDir, globalDir} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "PG_VERSION"), []byte("18"), 0644); err != nil {
		t.Fatal(err)
	}
	control := filepath.Join(globalDir, "pg_control")
	if err := os.WriteFile(control, []byte("cluster control"), 0600); err != nil {
		t.Fatal(err)
	}
	o := &config.Options{DataFile: dbDir}
	if got := resolveClusterRoot(o); got != root {
		t.Fatalf("cluster root = %q, want %q", got, root)
	}
	if err := guardOutputAgainstSource(control, o.DataFile, resolveClusterRoot(o)); err == nil {
		t.Fatal("output was allowed to overwrite cluster control")
	}
	if err := guardReportPath(control, o); err == nil {
		t.Fatal("report was allowed to overwrite cluster control")
	}
}

func TestV142AtomicWritePreservesSpecialFile(t *testing.T) {
	before, err := os.Stat(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	if before.Mode().IsRegular() {
		t.Skip("os.DevNull is not a special file on this platform")
	}
	if err := writeFileAtomic(os.DevNull, []byte("discard"), 0644); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || after.Mode().IsRegular() {
		t.Fatalf("特殊文件被替换: before=%v after=%v", before.Mode(), after.Mode())
	}
}

func TestV142SplitTableNamesPreservesQuotedSpaces(t *testing.T) {
	got, err := splitTableNames(`  public." 订单 " , "a""b" , plain  `)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"public. 订单 ", `a"b`, "plain"}
	if len(got) != len(want) {
		t.Fatalf("解析结果=%q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 项=%q, want %q", i, got[i], want[i])
		}
	}
}

func TestV142BatchTasksDedupeAndOutputConflict(t *testing.T) {
	a := &engine.TableMeta{OID: 1, Schema: "a.b", RelName: "c"}
	b := &engine.TableMeta{OID: 2, Schema: "a", RelName: "b.c"}
	tasks := dedupeTableTasks([]*engine.TableMeta{a, a, b})
	if len(tasks) != 2 {
		t.Fatalf("OID 去重失败: %d", len(tasks))
	}
	o := &config.Options{Output: t.TempDir() + "/", Data: true}
	if err := validateTaskOutputs(o, tasks); err != nil {
		t.Fatalf("无碰撞文件名被误判冲突: %v", err)
	}
	o.Output = filepath.Join(t.TempDir(), "same-prefix")
	if err := validateTaskOutputs(o, tasks); err == nil {
		t.Fatal("批量任务共用显式输出文件时应预检失败")
	}
}

func TestV142ImportAllUsesSelectedFieldOrder(t *testing.T) {
	dir := t.TempDir()
	entries := []integrity.ExportReportEntry{{
		Table: "s.t", SQLName: `"s"."t"`, Fields: []string{"b", "a"},
		File: filepath.Join(dir, "t.csv"), Format: "csv",
	}}
	if err := makeImportAllScript(dir, entries, true, "'", nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "import_all.sh"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	if !strings.Contains(s, `(\"b\", \"a\")`) {
		t.Fatalf("批量导入列清单未按导出字段顺序: %s", s)
	}
	if !strings.Contains(s, `DELIMITER ''''`) {
		t.Fatalf("delimiter 的 SQL 单引号未转义: %s", s)
	}
}

func TestV142ImportAllIncludesDDLOnlyEntries(t *testing.T) {
	dir := t.TempDir()
	entries := []integrity.ExportReportEntry{{
		Table: "s.parent", File: filepath.Join(dir, "s.parent.ddl"), Format: "ddl",
	}}
	if err := makeImportAllScript(dir, entries, false, ",", nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "import_all.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `-f 's.parent.ddl'`) {
		t.Fatalf("分区父表 DDL 未进入批量导入脚本: %s", data)
	}
}

func TestV142ImportScriptWriteFailureReturned(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "t.csv")
	if err := os.Mkdir(filepath.Join(dir, "import_t.sh"), 0755); err != nil {
		t.Fatal(err)
	}
	o := &config.Options{ImportScript: "csv"}
	tm := &engine.TableMeta{Schema: "s", RelName: "t"}
	if err := makeImportScript(o, tm, out, "csv", nil, ""); err == nil {
		t.Fatal("脚本写入失败应返回错误")
	}
}

func TestV142ImportScriptUsesPsqlVariables(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "t.csv")
	o := &config.Options{ImportScript: "csv"}
	tm := &engine.TableMeta{Schema: "s", RelName: "t"}
	if err := makeImportScript(o, tm, out, "csv", nil, ""); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "import_t.sh"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	if !strings.Contains(s, `-v db="$DB" -At -f - <<'SQL' | grep -qx 1`) ||
		!strings.Contains(s, "SELECT 1 FROM pg_database WHERE datname=:'db';") ||
		!strings.Contains(s, `-f - <<'SQL'`) ||
		!strings.Contains(s, `CREATE DATABASE :"db";`) {
		t.Fatalf("数据库名未通过 psql 标准输入安全插值: %s", s)
	}
	if strings.Contains(s, `-Atc "SELECT 1 FROM pg_database WHERE datname=:'db'"`) {
		t.Fatalf("psql -c 不执行变量插值，查询必须通过标准输入: %s", s)
	}
	if !strings.Contains(s, `-v db="$DB" -v ON_ERROR_STOP=1 -f - <<'SQL'`) {
		t.Fatalf("建库必须失败关闭: %s", s)
	}
	if strings.Index(s, "set -e") > strings.Index(s, "CREATE DATABASE") {
		t.Fatalf("set -e 必须位于建库之前: %s", s)
	}
	if !strings.Contains(s, `cd "$SCRIPT_DIR"`) {
		t.Fatalf("导入脚本未固定到自身目录: %s", s)
	}
}

func TestV142ImportAllUsesStructuredMetadata(t *testing.T) {
	dir := t.TempDir()
	entries := []integrity.ExportReportEntry{{
		Table: "a.b.c", SQLName: `"a.b"."c"`, DDLFile: "custom.ddl",
		CopyColumns: []string{"b", "a"}, File: filepath.Join(dir, "t.csv"), Format: "csv",
	}}
	if err := makeImportAllScript(dir, entries, true, ",", nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "import_all.sh"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	if !strings.Contains(s, `\copy \"a.b\".\"c\" (\"b\", \"a\")`) {
		t.Fatalf("SQLName/CopyColumns 结构化元数据未生效: %s", s)
	}
	if !strings.Contains(s, `-f 'custom.ddl'`) {
		t.Fatalf("DDLFile 元数据未生效: %s", s)
	}
}

func TestV142ReportGuardIncludesEntryArtifacts(t *testing.T) {
	resetExportPathRegistry()
	defer resetExportPathRegistry()
	path := filepath.Join(t.TempDir(), "table.ddl")
	entry := integrity.ExportReportEntry{File: path, DDLFile: path}
	if err := guardReportPath(path, &config.Options{}, entry); err == nil {
		t.Fatal("报告路径与条目中的 DDL 产物相同时应拒绝")
	}
}

func TestV143ImportAllDoesNotGuessStaleDDL(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "t.ddl"), []byte("stale"), 0644); err != nil {
		t.Fatal(err)
	}
	entries := []integrity.ExportReportEntry{{Table: "s.t", File: filepath.Join(dir, "t.sql"), Format: "sql"}}
	if err := makeImportAllScript(dir, entries, false, ",", nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "import_all.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "t.ddl") {
		t.Fatalf("未记录 DDLFile 时不应猜测并执行遗留 DDL: %s", data)
	}
}

func TestV143CatalogJSONPreservesVersionAndKingbaseContext(t *testing.T) {
	o := &config.Options{}
	tm := &engine.TableMeta{PgVersion: 11, IsKB: true}
	version, isKB := resolveTableVersion(o, tm)
	if version != 11 || !isKB {
		t.Fatalf("catalog-json context overwritten: version=%d isKB=%v", version, isKB)
	}
}

func TestV143FullSchemaRejectsMissingCatalogs(t *testing.T) {
	root := t.TempDir()
	dbDir := filepath.Join(root, "base", "12345")
	if err := os.MkdirAll(dbDir, 0755); err != nil {
		t.Fatal(err)
	}
	o := &config.Options{DDL: true, FullSchema: true, Datadir: root, DBOID: 12345, Output: filepath.Join(t.TempDir(), "schema_objects.ddl")}
	if _, err := exportSchemaObjects(o); err == nil {
		t.Fatal("missing namespace/class catalogs must fail closed")
	}
}

func TestV143InvalidatesStaleImportScripts(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"import_all.sh", "import_s_t.sh"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "keep.sh"), []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := invalidateExistingImportScripts(dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"import_all.sh", "import_s_t.sh"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || !strings.Contains(string(data), "exit 1") {
			t.Fatalf("stale import script %s remains executable as success: %q, %v", name, data, err)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "keep.sh"))
	if err != nil || string(data) != "keep" {
		t.Fatalf("unrelated script was modified: %q, %v", data, err)
	}
}

func TestV143PartitionDDLPartialFailureRecorded(t *testing.T) {
	resetRunState()
	defer resetRunState()
	parent := &engine.TableMeta{
		OID: 1, Schema: "s", RelName: "p", RelKind: "p", PartStrat: 'r', PartKeyCols: []int{1},
		ChildOIDs: []uint32{2}, Columns: []engine.ColumnDef{{Name: "id", AttNum: 1, TypeOID: 23}},
	}
	leaf := &engine.TableMeta{
		OID: 2, Schema: "s", RelName: "c", RelKind: "r", RelFileNode: 999999,
		PartParent: 1, PartParentQual: `"s"."p"`,
	}
	tables := map[string]*engine.TableMeta{"s.p": parent, "s.c": leaf}
	o := &config.Options{DDL: true, Output: t.TempDir() + "/"}
	if err := exportPartitionTreeDDL(o, tables, parent, []*engine.TableMeta{leaf}); err == nil {
		t.Fatal("缺失叶子数据文件应使分区 DDL 导出失败")
	}
	entries := reportSink.snapshot()
	if len(entries) != 2 || entries[0].Error != "" || entries[1].Table != "s.c" || entries[1].Error == "" {
		t.Fatalf("部分成功/失败必须分别登记: %+v", entries)
	}
	summary := integrity.BuildSummary(entries, nil, nil)
	if summary.TablesTotal != 1 || summary.TablesFailed != 1 {
		t.Fatalf("分区部分失败汇总错误: %+v", summary)
	}
	if verdict := integrity.BuildVerdict(summary, &integrity.DbState{StateCode: 1}, nil, nil); verdict.Level != "fail" {
		t.Fatalf("分区部分失败必须判 fail: %+v", verdict)
	}
}
