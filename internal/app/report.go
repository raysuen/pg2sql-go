// Author: raysuen
package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"pg2sql/internal/cli"
	"pg2sql/internal/config"
	"pg2sql/internal/datatype"
	"pg2sql/internal/engine"
	"pg2sql/internal/integrity"
	"pg2sql/internal/logx"
)

// ReportSink：批量/并行导出时的报告收集器（jobs 并发安全）
type ReportSink struct {
	mu      sync.Mutex
	entries []integrity.ExportReportEntry
}

var reportSink = &ReportSink{}

// 导出路径登记（v1.4.2，审计 P1-1）。
//
// 背景：v1.0.64 的 E-11 守卫只比较 --report-file 与 -o；默认报告 <输出目录>/report.json
// 完全没有冲突检查，且 --report-file 指向 heap/TOAST/续段文件时会在导出收尾时用
// JSON 截断源数据文件。这里在导出过程中登记"实际读取的源文件"与"计划/已写出的
// 产物"，writeReport 写盘前统一做 SameFile + 规范化路径比对。
var exportPathRegistry struct {
	mu      sync.Mutex
	sources []string
	outputs []string
}

func registerExportSources(paths ...string) {
	exportPathRegistry.mu.Lock()
	defer exportPathRegistry.mu.Unlock()
	for _, p := range paths {
		if p != "" {
			exportPathRegistry.sources = append(exportPathRegistry.sources, p)
		}
	}
}

// resetExportPathRegistry：仅供测试隔离全局登记表。
func resetExportPathRegistry() {
	exportPathRegistry.mu.Lock()
	exportPathRegistry.sources = nil
	exportPathRegistry.outputs = nil
	exportPathRegistry.mu.Unlock()
}

func registerExportOutput(path string) {
	if path == "" {
		return
	}
	exportPathRegistry.mu.Lock()
	exportPathRegistry.outputs = append(exportPathRegistry.outputs, path)
	exportPathRegistry.mu.Unlock()
}

// guardReportPath：报告路径不得与任何源数据文件或本次导出产物指向同一文件
// （含符号链接/硬链接），也不得落在 --datadir 源目录内。
func guardReportPath(reportPath string, o *config.Options, entries ...integrity.ExportReportEntry) error {
	exportPathRegistry.mu.Lock()
	srcs := append([]string(nil), exportPathRegistry.sources...)
	outs := append([]string(nil), exportPathRegistry.outputs...)
	exportPathRegistry.mu.Unlock()

	cands := make([]string, 0, len(srcs)*2+len(outs)+len(entries)*2+4)
	for _, s := range srcs {
		cands = append(cands, s)
		if fs := engine.SegFiles(s); len(fs) > 0 {
			cands = append(cands, fs...)
		}
	}
	cands = append(cands, outs...)
	if o != nil {
		cands = append(cands, o.CatalogJSON)
	}
	cands = append(cands, reportArtifactCandidates(o)...)
	// 报告条目是另一路产物账本：兼容未经过统一原子写辅助函数的旧调用方，
	// 并覆盖独立 DDL/脚本等次级产物。
	for _, e := range entries {
		cands = append(cands, e.File, e.DDLFile)
	}

	seen := map[string]bool{}
	for _, c := range cands {
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		if sameFilePath(reportPath, c) {
			return fmt.Errorf("报告路径 %s 与源数据文件或本次导出产物 %s 指向同一文件（含符号链接/硬链接），"+
				"写入会用 JSON 截断该文件，已中止；请为 --report-file 指定其他路径", reportPath, c)
		}
	}
	for _, dir := range reportSourceDirs(o, srcs) {
		if pathWithinDir(reportPath, dir) {
			return fmt.Errorf("报告路径 %s 位于源数据目录 %s 内：该目录下任意文件都可能是堆/TOAST/续段数据文件，"+
				"写入会破坏源库，已中止；请为 --report-file 指定数据目录之外的路径", reportPath, dir)
		}
	}
	return nil
}

func reportSourceDirs(o *config.Options, sources []string) []string {
	cands := make([]string, 0, len(sources)+3)
	if o != nil {
		cands = append(cands, o.Datadir, o.DataFile, resolveClusterRoot(o))
		// 单文件输入也需保护 resolveDbDir 推导出的数据库目录；实际读取路径发生
		// FSM/VM 纠正或重定位时， sources 还会在下方补上真实文件所在目录。
		if dbDir := resolveDbDir(o); dbDir != "" {
			cands = append(cands, dbDir)
		}
	}
	cands = append(cands, sources...)
	seenPaths := map[string]bool{}
	seenDirs := map[string]bool{}
	dirs := make([]string, 0, len(cands))
	addDir := func(dir string) {
		if dir == "" || seenDirs[dir] {
			return
		}
		seenDirs[dir] = true
		dirs = append(dirs, dir)
	}
	for _, p := range cands {
		if p == "" || seenPaths[p] {
			continue
		}
		seenPaths[p] = true
		if fi, err := os.Stat(p); err == nil {
			if fi.IsDir() {
				addDir(p)
				continue
			}
			// 旧实现只收录目录参数，base/<dboid>/<relfilenode> 单文件输入
			// 因而漏掉整个库目录，报告可覆盖同库的 1259/1247 等目录文件。
			// 仅对可识别的数据库目录补保护，避免把任意独立文件的父目录
			// 也禁掉（例如与单个 heap 文件同目录放 report.json 的既有用法）。
			dir := filepath.Dir(p)
			if isDatabaseSourceDir(dir) || isRelationSourcePath(p) {
				addDir(dir)
			}
			// 符号链接别名可能位于数据库目录之外；保护实际堆文件所在目录。
			if real, err := filepath.EvalSymlinks(p); err == nil && real != p {
				realDir := filepath.Dir(real)
				if isDatabaseSourceDir(realDir) || isRelationSourcePath(real) {
					addDir(realDir)
				}
			}
			// 表空间中的堆文件父目录没有 1247/1259（目录仍在默认表空间），
			// 但路径本身可推导出数据根与数据库 OID。
			if root, dboid, ok := config.ParseTblspcPath(p); ok && root != "" {
				addDir(dir)
				addDir(filepath.Join(root, "base", fmt.Sprintf("%d", dboid)))
			}
		}
	}
	return dirs
}

// isDatabaseSourceDir：判断文件父目录是否为可识别的 PostgreSQL/金仓数据库目录。
func isDatabaseSourceDir(dir string) bool {
	for _, marker := range []string{"1247", "1259", "pg_filenode.map", "sys_filenode.map"} {
		if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
			return true
		}
	}
	return false
}

// isRelationSourcePath：数字 relfilenode（含续段/FSM/VM 等辅助文件）即使所在
// 目录缺少 catalog 标记，也按数据库目录保护，避免报告覆盖同目录其它堆文件。
func isRelationSourcePath(path string) bool {
	base := filepath.Base(path)
	for _, suffix := range []string{"_fsm", "_vm", "_init", "_enc"} {
		base = strings.TrimSuffix(base, suffix)
	}
	return cli.IsNumericStr(stripRelationSegmentSuffix(base))
}

// reportArtifactCandidates：本次可能写出的产物路径（即使当前模式未实际写出）。
func reportArtifactCandidates(o *config.Options) []string {
	if o.Output == "" {
		return nil
	}
	cands := []string{o.Output}
	for _, n := range []string{"schema_objects.ddl", "large_objects.sql", "roles.ddl"} {
		if p := auxOutputCandidate(o, n); p != "" {
			cands = append(cands, p)
		}
	}
	return cands
}

// pathWithinDir：child 是否位于 dir 之内（解析符号链接后比较）。
func pathWithinDir(child, dir string) bool {
	c := filepath.Clean(child)
	d := filepath.Clean(dir)
	if rc, err := resolveParentLinks(c); err == nil {
		c = rc
	}
	if rd, err := filepath.EvalSymlinks(d); err == nil {
		d = rd
	} else if ra, err := filepath.Abs(d); err == nil {
		d = ra
	}
	if rc, err := filepath.Abs(c); err == nil {
		c = rc
	}
	rel, err := filepath.Rel(d, c)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

func (r *ReportSink) add(e integrity.ExportReportEntry) {
	r.mu.Lock()
	r.entries = append(r.entries, e)
	r.mu.Unlock()
}

func (r *ReportSink) reset() {
	r.mu.Lock()
	r.entries = nil
	r.mu.Unlock()
}

func (r *ReportSink) snapshot() []integrity.ExportReportEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]integrity.ExportReportEntry, len(r.entries))
	copy(out, r.entries)
	return out
}

// recordFailure：导出失败的表也写进报告（含错误原文），
// 保证 report.json 的 exports[] 与"成功+失败"总数一致，不留空白。
func recordFailure(tm *engine.TableMeta, err error) {
	if tm == nil || err == nil {
		return
	}
	reportSink.add(integrity.ExportReportEntry{
		Table: tm.FullName(), Format: "error", Error: err.Error(),
		PagesExpected: tm.RelPages,
	})
}

// v1.4.3（三审 E3）：verdict=fail 必须反映到进程退出码。writeReport 只落盘
// 报告不改退出码，旧行为下脚本拿到 rc=0 无法感知数据不完整。置位后由 Run
// 在正常返回时返回 1（失败路径的 logx.ErrorExit 本就退出 1）。
var verdictFailed atomic.Bool

// writeReport：--report 开启时输出 report.json（-o 目录/文件同目录；无 -o 打印 stderr JSON）
func writeReport(o *config.Options) {
	// v1.2.18：域 DEFAULT 无法还原的域 → 转成 skipped[] 条目（reason=domain_default_unresolved）。
	// 必须放在 --report 早退之前：不开报告时也要清理全局状态，否则同一进程多次
	// 调用（--jobs 多轮）会把上一轮的记录带进下一轮。
	registerDomainDefaultSkips()
	// v1.4.2 修复（审计 P2-11）：系统目录 I/O 错误不再被当成"正常空目录"。
	// 即使未开 --report 也要告警，并登记 skipped 供报告披露。
	if errs := engine.TakeSysScanErrors(); len(errs) > 0 {
		for _, e := range errs {
			logx.Logf("警告: 系统目录读取失败: %s（目录扫描可能不完整，DDL/对象定义可能遗漏）", e)
			integrity.AddSkip(integrity.SkipEntry{
				Table:  "pg_catalog",
				Reason: "sys_catalog_io_error",
				Detail: "系统目录读取失败: " + e,
			})
		}
	}
	if !o.Report {
		// v1.4.3（六审 C1）：不开 --report 也必须做完整性硬判定。坏页/TOAST
		// 损坏/段不可读/行降级等 fail 级证据在导出期间已记入 reportSink，旧实现
		// 在此直接返回，verdictFailed 永不置位——数据不完整仍退出 0，与 E3
		// "verdict=fail 必须反映退出码"的目标相悖。list/--export-meta 等模式
		// 不经过 writeReport；所有导出/DDL/count 路径均产生 entries，不会命中
		// "未发现任何可导出对象"空集分支，故前置判定无误伤。db 传 nil 只少一条
		// warn（pg_control 状态证据仅用于报告展示）。
		entries := reportSink.snapshot()
		skips := integrity.SkippedObjects.Snapshot()
		types := integrity.TypeCoverageSnapshot()
		summary := integrity.BuildSummary(entries, skips, types)
		if integrity.BuildVerdict(summary, nil, types, skips).Level == "fail" {
			verdictFailed.Store(true)
		}
		return
	}
	entries := reportSink.snapshot()
	skips := integrity.SkippedObjects.Snapshot()
	types := integrity.TypeCoverageSnapshot()
	var db *integrity.DbState
	dbDir := resolveDbDir(o)
	if dbDir != "" {
		db = integrity.ProbeDbState(dbDir)
	}
	summary := integrity.BuildSummary(entries, skips, types)
	verdict := integrity.BuildVerdict(summary, db, types, skips)
	if verdict.Level == "fail" {
		verdictFailed.Store(true)
	}
	pageSize := o.PageSize
	if pageSize == 0 {
		for _, e := range entries {
			if e.PageSize > 0 {
				pageSize = e.PageSize
				break
			}
		}
	}
	rep := struct {
		Tool           string                        `json:"tool"`
		Version        string                        `json:"version"`
		Generated      string                        `json:"generated_at"`
		Encoding       string                        `json:"db_encoding,omitempty"`
		EncBaseline    string                        `json:"encoding_baseline,omitempty"`
		PageSize       int                           `json:"page_size,omitempty"`
		Jobs           int                           `json:"jobs,omitempty"`
		ChecksumAlg    string                        `json:"checksum_alg,omitempty"`
		TableFilter    string                        `json:"table_filter,omitempty"`
		Limit          int                           `json:"limit,omitempty"`
		Verdict        integrity.ReportVerdict       `json:"verdict"`
		Summary        integrity.ReportSummary       `json:"summary"`
		DbState        *integrity.DbState            `json:"db_state,omitempty"`
		SkippedSummary map[string]int                `json:"skipped_summary,omitempty"`
		Skipped        []integrity.SkipEntry         `json:"skipped,omitempty"`
		UnknownTypes   []integrity.TypeCoverage      `json:"unknown_types,omitempty"`
		Exports        []integrity.ExportReportEntry `json:"exports"`
	}{
		Tool: "pg2sql", Version: cli.Version, Generated: time.Now().Format(time.RFC3339),
		Encoding: currentTextEncoding(), EncBaseline: o.EncBase, PageSize: pageSize,
		Jobs: o.Jobs, ChecksumAlg: o.Checksum, TableFilter: o.TableName, Limit: o.Limit,
		Verdict: verdict, Summary: summary, DbState: db,
		SkippedSummary: integrity.SummarizeSkips(skips), Skipped: skips, UnknownTypes: types,
		Exports: entries,
	}
	data, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		logx.Logf("报告生成失败: %v", err)
		return
	}
	// stderr 一行结论：现场不打开 JSON 也能判断这次导出是否可交付
	if msg := verdictLine(verdict, summary); msg != "" {
		logx.Logf("%s", msg)
	}
	if db != nil && db.State != "" && db.StateCode != 1 {
		logx.Logf("提示: %s（control_state=%s）", db.Note, db.State)
	}
	if o.Output == "" && o.ReportPath == "" {
		fmt.Fprintln(os.Stderr, string(data))
		return
	}
	// v1.0.53：--report-file 优先（显式路径），否则 <输出目录>/report.json
	if o.ReportPath != "" {
		// v1.4.2 修复（审计 P1-1）：报告路径与「全部源文件 + 本次计划/已写产物」
		// 统一做 SameFile/规范化路径检查，并禁止落在 --datadir 内。
		if err := guardReportPath(o.ReportPath, o, entries...); err != nil {
			logx.ErrorExit(err.Error())
		}
		ensureOutDir(o.ReportPath)
		if err := writeFileAtomic(o.ReportPath, data, 0644); err != nil {
			// v1.0.60 修复（P2-12）：--report 显式开启时报告写不出来仍 exit 0，
			// 调用方（取证/交付）会误认为证据文件已产出。改为硬失败。
			logx.ErrorExit("报告写入失败: " + err.Error() + "（--report 已开启，报告是交付物的一部分，不能静默成功）")
		}
		logx.Logf("导出报告: %s", o.ReportPath)
		return
	}
	dir := o.Output
	if isFileOutput(o.Output) {
		dir = filepath.Dir(o.Output)
	}
	path := filepath.Join(dir, "report.json")
	// v1.4.2（审计 P1-1）：默认 <输出目录>/report.json 此前完全没有冲突检查，
	// 若 -o 恰好是 .../report.json（或某张表产物同名）就会被 JSON 覆盖。
	if err := guardReportPath(path, o, entries...); err != nil {
		logx.ErrorExit(err.Error())
	}
	ensureOutDir(path)
	if err := writeFileAtomic(path, data, 0644); err != nil {
		logx.ErrorExit("报告写入失败: " + err.Error() + "（--report 已开启，报告是交付物的一部分，不能静默成功）")
	}
	logx.Logf("导出报告: %s", path)
}

// auxOutputPath：--full-schema / --large-objects / --roles 的输出路径解析。
// v1.0.59 修复（P0-2）：o.Output 为具体文件时是【数据导出保留路径】，
// 辅助导出绝不再复用它做 os.Create(O_TRUNC)——旧行为会让 Schema DDL /
// 大对象 / 角色 DDL 依次覆盖刚导出的数据文件（数据丢失且 report 记录伪校验和）。
// 统一规则：-o 是目录（或以 / 结尾）→ <dir>/<defaultName>；
// -o 是具体文件 → 改用其所在目录下的 <defaultName> 并打印提示。
func auxOutputPath(o *config.Options, defaultName string) string {
	p := auxOutputCandidate(o, defaultName)
	if p == "" {
		return ""
	}
	isDir := strings.HasSuffix(o.Output, "/")
	if fi, err := os.Stat(o.Output); err == nil && fi.IsDir() {
		isDir = true
	}
	// v1.4.3（四审 P2）：纯辅助运行中 -o 本来就是辅助产物的目标文件
	//（如 README 的 `-o large_objects.sql`），不存在"数据导出保留路径"，
	// 旧提示会误导用户以为输出被改到了别处。
	if !isDir && !isPureAuxiliaryRun(o) {
		logx.Logf("提示: -o %s 为数据导出保留路径，%s 改为输出到 %s", o.Output, defaultName, p)
	}
	return p
}

// auxOutputCandidate：auxOutputPath 的无副作用版本（不打印提示），供路径守卫使用。
func auxOutputCandidate(o *config.Options, defaultName string) string {
	if o.Output == "" {
		return ""
	}
	if fi, err := os.Stat(o.Output); (err == nil && fi.IsDir()) || strings.HasSuffix(o.Output, "/") {
		return filepath.Join(o.Output, defaultName)
	}
	return filepath.Join(filepath.Dir(o.Output), defaultName)
}

// isPureAuxiliaryRun：本次运行是否走"仅辅助导出"分支（run.go 中无表任务的
// --full-schema / --large-objects / --roles 独立分支，不写数据文件/表 DDL）。
// 判定与 run() 的分支条件同口径，避免两处漂移。
func isPureAuxiliaryRun(o *config.Options) bool {
	if o.TableName != "" || o.Tables || o.AllTables || o.Schema != "" {
		return false
	}
	if !(o.FullSchema || o.LargeObjects || o.Roles) {
		return false
	}
	return !singleFileArg(o)
}

func auxOutputSources(o *config.Options, outPath string) []string {
	sources := []string{o.DataFile, o.Datadir, o.CatalogJSON, o.Toast, resolveClusterRoot(o)}
	// v1.4.3（四审 P2）：o.Output 只在本次运行会向它写数据产物时才是需要保护的
	// "源路径"。纯辅助运行（无表任务）中 -o 就是辅助产物的目标文件本身，
	// 把它计入源集合会让 README 示例（`pg2sql <dbdir> --large-objects -o large_objects.sql`）
	// 在预检阶段自拒（"-o 路径与源数据目录重叠/相同"）。
	if isFileOutput(o.Output) && !isPureAuxiliaryRun(o) {
		sources = append(sources, o.Output)
	}
	return sources
}

func preflightAuxiliaryOutputs(o *config.Options) error {
	if o.Output == "" {
		return nil
	}
	steps := []struct {
		name    string
		enabled bool
	}{
		{"schema_objects.ddl", o.FullSchema},
		{"large_objects.sql", o.LargeObjects},
		{"roles.ddl", o.Roles},
	}
	for _, step := range steps {
		if !step.enabled {
			continue
		}
		path := auxOutputCandidate(o, step.name)
		if path == "" {
			continue
		}
		if err := guardOutputAgainstSource(path, auxOutputSources(o, path)...); err != nil {
			return fmt.Errorf("辅助导出预检失败: %w", err)
		}
	}
	return nil
}

// guardOutputAgainstSource：v1.0.59 修复（P0-3）。
// os.Create(O_TRUNC) 发生在读取任何源页之前——若 -o 指向源堆文件本身（或其
// 符号链接/硬链接），会先把源库数据文件清零、再导出 0 行并 exit 0，
// 对取证场景等于销毁证据源。创建输出文件前与全部源路径做 os.SameFile
// 比对（Stat 解引用符号链接），命中即拒绝。
// v1.2.12 修复（A1）：sources 此前只含主段（数据文件 / TOAST / --data-file），
// >1GB 的表有 16391.1 / 16391.2 等续段，`-o 16391.1` 时守卫比对不到 →
// os.Create 先截断续段、再回去读它，源数据段清零且导出 0 行。
// 现对每个源路径展开 engine.SegFiles（有 sync.Map 缓存，重复调用零 IO）。
func guardOutputAgainstSource(outPath string, sources ...string) error {
	ofi, statErr := os.Stat(outPath)
	if statErr != nil && !os.IsNotExist(statErr) {
		return fmt.Errorf("拒绝输出: 无法检查目标 %s: %w", outPath, statErr)
	}
	seen := make(map[string]bool, len(sources))
	for _, src := range sources {
		if src == "" || seen[src] {
			continue
		}
		seen[src] = true
		sfi, serr := os.Stat(src)
		if serr == nil && sfi.IsDir() {
			if pathWithinDir(outPath, src) {
				return fmt.Errorf("拒绝输出: -o 路径 %s 位于源数据目录 %s 内，写入可能破坏堆/TOAST/续段文件，已中止", outPath, src)
			}
			continue
		}
		if relationSegmentPathEqual(outPath, src) {
			return fmt.Errorf("拒绝输出: -o 路径 %s 与源关系文件 %s 相同，或是其不存在的数字续段；创建后会污染后续堆段扫描，已中止", outPath, src)
		}
		cand := []string{src}
		if fs := engine.SegFiles(src); len(fs) > 0 {
			cand = fs
		}
		for _, real := range cand {
			if real == "" {
				continue
			}
			rsfi, rerr := os.Stat(real)
			if rerr != nil {
				continue
			}
			if statErr == nil && os.SameFile(ofi, rsfi) {
				name := ""
				if real != src {
					name = "（续段文件 " + real + "）"
				}
				return fmt.Errorf("拒绝输出: -o 路径 %s 与源数据文件 %s%s 指向同一文件（含符号链接/硬链接），写入会先截断源库再导出 0 行，已中止", outPath, src, name)
			}
		}
	}
	return nil
}

func relationSegmentPathEqual(outPath, src string) bool {
	out := comparablePath(outPath)
	base := stripRelationSegmentSuffix(comparablePath(src))
	if base == "" {
		return false
	}
	return out == base || (stripRelationSegmentSuffix(out) == base && out != base)
}

func stripRelationSegmentSuffix(path string) string {
	base := strings.TrimSuffix(path, string(filepath.Separator))
	// v1.4.3（五审 P2）：fork 辅助文件（_fsm/_vm）与 PG16+ init fork（_init）同样
	// 是源库文件——此前只剥".数字"段后缀，-o 指向 16385_fsm 不被识别为与
	// 16385 同一关系，写入会破坏源库辅助文件。
	for _, suf := range []string{"_fsm", "_vm", "_init"} {
		if strings.HasSuffix(base, suf) {
			return strings.TrimSuffix(base, suf)
		}
	}
	i := len(base) - 1
	for i >= 0 && base[i] >= '0' && base[i] <= '9' {
		i--
	}
	if i < 0 || base[i] != '.' || i == len(base)-1 {
		return path
	}
	return base[:i]
}

func comparablePath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	}
	if resolved, err := resolveParentLinks(abs); err == nil {
		return resolved
	}
	return abs
}

// verdictLine：把判定渲染成一行中文结论（stderr）
//
// v1.2.18：域条目不再并入"跳过"计数。域不是表，混在一起会让用户拿着"跳过 5"
// 去表清单里数却只找到 4 条。有域未还原时单独追加一段。
func verdictLine(v integrity.ReportVerdict, s integrity.ReportSummary) string {
	head := map[string]string{"ok": "完整性自证: 通过", "warn": "完整性自证: 有告警", "fail": "完整性自证: 不完整"}
	h, ok := head[v.Level]
	if !ok {
		return ""
	}
	line := fmt.Sprintf("%s — 导出 %d 表 / %d 行（估计 %d）；跳过 %d；失败 %d；坏块 %d；行数偏低 %d 表；页数缺失 %d 表",
		h, s.TablesTotal, s.RowsExported, s.RowsEstimate, s.TablesSkipped, s.TablesFailed,
		s.BadBlocks, s.TablesRowsShort, s.TablesPagesShort)
	// v1.2.29：过滤类跳过（视图/序列/系统表等按设计不导的对象）单独披露
	if s.SkippedFiltered > 0 {
		line += fmt.Sprintf("；其中过滤类 %d（视图/序列/系统表等，见 skipped_filtered）", s.SkippedFiltered)
	}
	if s.DomainsUnresolved > 0 {
		line += fmt.Sprintf("；域 DEFAULT 未还原 %d 个", s.DomainsUnresolved)
	}
	return line
}

// sameFilePath：跨符号链接判定两路径是否指向同一文件（v1.0.65 修复 F15）。
// v1.0.64 的 E-11 守卫只用 filepath.Abs 比较字符串，经 symlink 指向同一文件
// 可绕过（报告覆盖数据产物）。优先用 os.SameFile（inode 级），文件尚不存在
// 时退化为"父目录 EvalSymlinks + 文件名"比较。
func sameFilePath(a, b string) bool {
	if fi1, e1 := os.Stat(a); e1 == nil {
		if fi2, e2 := os.Stat(b); e2 == nil {
			return os.SameFile(fi1, fi2)
		}
	}
	ra, ea := resolveParentLinks(a)
	rb, eb := resolveParentLinks(b)
	if ea == nil && eb == nil && ra == rb {
		return true
	}
	aa, e1 := filepath.Abs(a)
	bb, e2 := filepath.Abs(b)
	return e1 == nil && e2 == nil && aa == bb
}

func resolveParentLinks(p string) (string, error) {
	d, base := filepath.Split(filepath.Clean(p))
	rd, err := filepath.EvalSymlinks(d)
	if err != nil {
		return "", err
	}
	return filepath.Join(rd, base), nil
}

// registerDomainDefaultSkips：把 datatype 侧记录"域 DEFAULT 无法还原"的域
// 转成 skipped[] 条目，并打一条收尾告警（v1.2.18，P3）。
//
// 背景：typeTailDefault 定位失败 / typdefaultbin 反解失败时，旧实现让 TypDefault
// 保持空，DDL 只是少一段 DEFAULT：没有 report 字段、没有 fail 信号，除非有人比对
// pg_get_expr(typdefaultbin) 否则发现不了。对照 v1.2.16 给分区边界加的
// partition_bound_unresolved 计数，这里原本完全没有对应处置。
//
// 判 warn 不判 fail（见 integrity.BuildVerdict）：列默认值丢失不改变已有数据，
// 与 partition_bound_unresolved 那种"结构错位 + 数据归属丢失"的取证红线区别对待。
func registerDomainDefaultSkips() {
	list := datatype.DomainDefaultUnresolvedSummary()
	if len(list) == 0 {
		return
	}
	for _, d := range list {
		label := d.Name
		if d.Schema != "" && d.Schema != "-" {
			label = d.Schema + "." + d.Name
		}
		integrity.AddSkip(integrity.SkipEntry{
			Table:   "domain:" + label,
			Schema:  d.Schema,
			RelKind: "d",
			Reason:  "domain_default_unresolved",
			Detail: fmt.Sprintf("域 %s(oid=%d) 的 DEFAULT 表达式无法离线还原，"+
				"DDL 已省略 DEFAULT，回灌后引用该域的列默认值缺失，需人工补回",
				label, d.OID),
		})
	}
	names := make([]string, 0, len(list))
	for _, d := range list {
		n := d.Name
		if d.Schema != "" && d.Schema != "-" {
			n = d.Schema + "." + d.Name
		}
		names = append(names, fmt.Sprintf("%s(oid=%d)", n, d.OID))
	}
	sort.Strings(names)
	logx.Logf("警告: %d 个域的 DEFAULT 表达式无法离线还原（%s）——DDL 已省略 DEFAULT，"+
		"回灌后引用这些域的列默认值会丢失，需人工补回。请反馈并附上域 oid",
		len(names), strings.Join(names, ", "))
}
