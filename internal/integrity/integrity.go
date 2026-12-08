package integrity

// v1.0.53：完整性自证（report.json 增强）
//
// 离线导出最大的风险不是"报错"，而是"静默不完整"——导出成功退出码 0、
// 但少了段文件/少了 TOAST/少了表，现场无感知。本文件提供三类可核对的证据：
//  1. db_state      —— 快照来源状态（pg_control 离线解析）：干净关闭 or 运行中/崩溃恢复中
//  2. rows/pages    —— 逐表 pg_class.reltuples/relpages 与实测值对照（少导即告警）
//  3. skipped/types —— 跳过对象清单（含原因码）与类型解码覆盖度
//
// 设计原则：全部为"只读推断"，任一环节解析失败只降级不报错（evidence 缺省即视为无法自证）。

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"pg2sql/internal/catalog"
	"pg2sql/internal/datatype"
	"pg2sql/internal/engine"
	"sort"
	"strings"
	"sync"
	"time"
)

// ---------- pg_control 离线解析 ----------

// DbState：数据目录快照的关库状态证据
type DbState struct {
	Datadir       string `json:"datadir,omitempty"`
	ControlFile   string `json:"control_file,omitempty"`
	PgVersion     int    `json:"pg_version,omitempty"`
	IsKingbase    bool   `json:"is_kingbase,omitempty"`
	ControlVer    uint32 `json:"control_version,omitempty"`
	CatalogVer    uint32 `json:"catalog_version_no,omitempty"`
	SystemID      uint64 `json:"system_identifier,omitempty"`
	StateCode     uint32 `json:"control_state_code,omitempty"`
	State         string `json:"control_state,omitempty"`
	CheckpointAt  string `json:"checkpoint_time,omitempty"`
	CheckpointLSN string `json:"checkpoint_lsn,omitempty"`
	RedoLSN       string `json:"redo_lsn,omitempty"`
	Note          string `json:"note,omitempty"`
}

// ControlStateName：ControlFileData.state 枚举（PG 12-18 与金仓 V8/V9 一致）
func ControlStateName(code uint32) string {
	switch code {
	case 0:
		return "DB_STARTUP"
	case 1:
		return "DB_SHUTDOWNED"
	case 2:
		return "DB_SHUTDOWNED_IN_RECOVERY"
	case 3:
		return "DB_SHUTDOWNING"
	case 4:
		return "DB_IN_CRASH_RECOVERY"
	case 5:
		return "DB_IN_ARCHIVE_RECOVERY"
	case 6:
		return "DB_IN_PRODUCTION"
	}
	return ""
}

// datadirRoot：库目录（<root>/base/<oid>）→ 数据根目录
func DatadirRoot(dbDir string) string {
	if dbDir == "" {
		return ""
	}
	if filepath.Base(filepath.Dir(dbDir)) == "base" {
		return filepath.Dir(filepath.Dir(dbDir))
	}
	if fi, err := os.Stat(filepath.Join(dbDir, "global")); err == nil && fi.IsDir() {
		return dbDir
	}
	return filepath.Dir(filepath.Dir(dbDir))
}

// LSNString：XLogRecPtr → PG 风格 "hi/lo"（hi=段号，lo=段内偏移）
func LSNString(v uint64) string {
	return fmt.Sprintf("%X/%X", v>>32, v&0xFFFFFFFF)
}

// pgControlInfo：pg_control 关键字段（偏移经 PG17/金仓 V8/V9 实库校验）
// PgControlInfo：pg_control 关键字段的离线解析结果。
// 字段导出是为了让跨包的 report 生成/回归用例可以直接断言。
type PgControlInfo struct {
	SysID    uint64
	CtrlVer  uint32
	CatVer   uint32
	State    uint32
	CkptTime int64
	CkptLSN  uint64
	RedoLSN  uint64
}

// ParsePgControl：解析 global/pg_control（金仓为 global/sys_control），
// 校验失败返回 nil（宁可"无法自证"也不给出错误结论）。
//
// 布局（PG10+ 与金仓 V8/V9，均经实库 od 比对）：
//
//	@0  uint64 system_identifier
//	@8  uint32 pg_control_version
//	@12 uint32 catalog_version_no
//	@16 uint32 state（DBState 枚举）
//	@24 int64  time（pg_time_t，8 字节对齐，@20 为填充）
//	@32 uint64 checkPoint（XLogRecPtr）
//	@40 uint64 checkPointCopy.redo
func ParsePgControl(b []byte) *PgControlInfo {
	if len(b) < 48 {
		return nil
	}
	ci := &PgControlInfo{
		SysID:    binary.LittleEndian.Uint64(b[0:8]),
		CtrlVer:  binary.LittleEndian.Uint32(b[8:12]),
		CatVer:   binary.LittleEndian.Uint32(b[12:16]),
		State:    binary.LittleEndian.Uint32(b[16:20]),
		CkptTime: int64(binary.LittleEndian.Uint64(b[24:32])),
		CkptLSN:  binary.LittleEndian.Uint64(b[32:40]),
		RedoLSN:  binary.LittleEndian.Uint64(b[40:48]),
	}
	// 三重校验：版本号/状态枚举/checkpoint 时间落在合理区间（2001-01-01 之后）
	// v1.0.62 修复（P2-6）：下界从 1000 放宽到 900——PG 9.5/9.6 的
	// PG_CONTROL_VERSION 是 960（不是 9xx 的"新版格式"），旧校验把整个
	// PG9.6 快照的 db_state 证据直接判成"无法自证"而丢弃。
	// 上界 1999 保留（PG13+ 为 1300，金仓 V8/V9 同族）。
	if ci.CtrlVer < 900 || ci.CtrlVer > 1999 {
		return nil
	}
	// v1.0.62 修复（P2-6）：state=0（DB_STARTUP）是合法枚举值——实例刚启动、
	// 尚未做过一次 checkpoint 时控制文件就是这个值。旧校验 `State < 1`
	// 把它当损坏丢弃，恰恰是"取快照时实例在跑"这一最需要提示的场景。
	if ci.State > 6 {
		return nil
	}
	if ci.CkptTime < 978307200 || ci.CkptTime > 4102444800 { // 2001-01-01 ~ 2100-01-01
		return nil
	}
	return ci
}

// ProbeDbState：从库目录反推数据根，读取并解析控制文件。
// 读不到/解析不通过返回 nil（报告里 db_state 缺省）。
func ProbeDbState(dbDir string) *DbState {
	root := DatadirRoot(dbDir)
	if root == "" {
		return nil
	}
	ps := catalog.ProbeDirPageSize(dbDir)
	if ps == 0 {
		ps = 8192
	}
	type cand struct{ name, kind string }
	cands := []cand{
		{filepath.Join(root, "global", "pg_control"), "pg"},
		{filepath.Join(root, "global", "sys_control"), "kb"},
	}
	var path string
	for _, c := range cands {
		if fi, err := os.Stat(c.name); err == nil && fi.Mode().IsRegular() && fi.Size() >= 48 {
			path = c.name
			break
		}
	}
	if path == "" {
		return nil
	}
	buf := make([]byte, 512)
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	n, _ := f.Read(buf)
	f.Close()
	ci := ParsePgControl(buf[:n])
	if ci == nil {
		return nil
	}
	version := catalog.DetectPgVersion(dbDir)
	isKB := catalog.IsKingbaseDatadir(dbDir)
	st := &DbState{
		Datadir:       root,
		ControlFile:   filepath.Base(path),
		PgVersion:     version,
		IsKingbase:    isKB,
		ControlVer:    ci.CtrlVer,
		CatalogVer:    ci.CatVer,
		SystemID:      ci.SysID,
		StateCode:     ci.State,
		State:         ControlStateName(ci.State),
		CheckpointAt:  time.Unix(ci.CkptTime, 0).UTC().Format(time.RFC3339),
		CheckpointLSN: LSNString(ci.CkptLSN),
		RedoLSN:       LSNString(ci.RedoLSN),
	}
	// 结论性提示：只陈述"快照来自什么状态"，不替用户判定业务一致性
	switch ci.State {
	case 0:
		st.Note = "控制文件处于 DB_STARTUP（实例启动中、尚未完成首次 checkpoint），此时库内尚无一致的数据页快照，建议等实例稳定后重新取证"
	case 1:
		st.Note = "数据库为干净关闭时的快照（DB_SHUTDOWNED），磁盘页一致性最佳"
	case 2:
		st.Note = "数据库在恢复中关闭（DB_SHUTDOWNED_IN_RECOVERY），可能含未完成的重放"
	case 3:
		st.Note = "取快照时数据库正在关闭（DB_SHUTDOWNING），建议关库完成后重新拷贝"
	case 4:
		st.Note = "数据库处于崩溃恢复态（DB_IN_CRASH_RECOVERY），磁盘数据可能未一致，导出结果需回灌校验"
	case 5:
		st.Note = "数据库处于归档恢复态（DB_IN_ARCHIVE_RECOVERY），数据可能尚未到达一致点"
	case 6:
		st.Note = "数据库取自运行中的实例（DB_IN_PRODUCTION），最近提交可能未落盘；建议源库 CHECKPOINT 后重新取快照"
	}
	if isKB {
		st.Note += "（金仓使用 global/sys_control，状态位与 PG 同构）"
	}
	return st
}

// ---------- 行数/页数对照 ----------

// RowsVerdict：实测行数 vs pg_class.reltuples（分析估计值）。
// 返回 (估计行数, 判定)。reltuples 含死元组，故 actual<est 属常见膨胀，
// 但偏差过大即说明"少导"（坏页/段文件缺失/权限受限读到的旧快照）。
func RowsVerdict(actual int64, reltuples float32, limited, filtered, ddlOnly bool) (int64, string) {
	if ddlOnly {
		return 0, ""
	}
	if limited {
		return 0, "limited"
	}
	if filtered {
		return 0, "filtered"
	}
	if reltuples < 0 { // PG14+ 未分析过：reltuples = -1
		return 0, "unanalyzed"
	}
	est := int64(reltuples + 0.5)
	if est <= 0 {
		if actual == 0 {
			return 0, "match"
		}
		return 0, "" // 无估计值（空表/未统计），不做判定
	}
	switch {
	case actual == 0:
		return est, "under"
	case float64(actual) < float64(est)*0.9:
		return est, "under"
	case float64(actual) > float64(est)*1.1:
		return est, "over"
	}
	return est, "match"
}

// PagesVerdict：relpages（上次 VACUUM/ANALYZE 记录的页数）vs 实测主文件页数。
// 实测 < 期望 = 段文件缺失/被截断（严重，必须告警）；实测 > 期望 = 正常增长（不告警）。
func PagesVerdict(expected int32, actual int64) string {
	if expected <= 0 {
		if actual > 0 {
			return "nostats"
		}
		return ""
	}
	if actual < int64(expected) {
		return "short"
	}
	return "match"
}

// MainForkPages：主文件（含 .1/.2 段）总页数
func MainForkPages(path string, pageSize int) int64 {
	if path == "" || pageSize <= 0 {
		return 0
	}
	var total int64
	for _, seg := range engine.SegFiles(path) {
		if fi, err := os.Stat(seg); err == nil && fi.Size() > 0 {
			total += fi.Size() / int64(pageSize)
		}
	}
	return total
}

// LastSegExactlyFull：末段字节数是否恰好为 1GB 段上限的整数倍（v1.2.20 弱信号）。
//
// 背景末段缺失零信号：buildSegFiles 的缺口检测只看"最大段号以内是否有洞"，
// 末尾段（.N）整体缺失时 maxIdx 退到最后一个存在的段，无法感知。而
// pages_check=short 依赖 relpages>0 —— 未 analyze 的表 relpages=0，两种手段都失效。
// 唯一可用的弱信号是"末段恰好写满"：正常表的末段一般不满 1GB（表大小恰好
// 为 N GB 时也会命中，属误报），因此只作 --verbose 提示，不进 verdict。
func LastSegExactlyFull(path string, pageSize int) bool {
	if path == "" || pageSize <= 0 {
		return false
	}
	segs := engine.SegFiles(path)
	if len(segs) == 0 {
		return false
	}
	fi, err := os.Stat(segs[len(segs)-1])
	if err != nil || fi.Size() <= 0 {
		return false
	}
	segBytes := int64(0x40000000/pageSize) * int64(pageSize) // RELSEG_SIZE
	return fi.Size()%segBytes == 0
}

// ---------- 跳过清单 ----------

// SkipEntry：未导出对象及原因（自证"少了哪些、为什么少"）
type SkipEntry struct {
	Table   string `json:"table"`
	Schema  string `json:"schema,omitempty"`
	RelKind string `json:"relkind,omitempty"`
	Reason  string `json:"reason"`           // 机器可读原因码
	Detail  string `json:"detail,omitempty"` // 人类可读补充
}

type skipSink struct {
	mu      sync.Mutex
	entries []SkipEntry
	seen    map[string]bool
}

var SkippedObjects = &skipSink{seen: map[string]bool{}}

// AddSkip：记录一条跳过（按 table+reason 去重，并发安全）
func AddSkip(e SkipEntry) {
	if e.Table == "" {
		return
	}
	SkippedObjects.mu.Lock()
	defer SkippedObjects.mu.Unlock()
	if SkippedObjects.seen == nil {
		SkippedObjects.seen = map[string]bool{}
	}
	k := e.Table + "|" + e.Reason
	if SkippedObjects.seen[k] {
		return
	}
	SkippedObjects.seen[k] = true
	SkippedObjects.entries = append(SkippedObjects.entries, e)
}

// snapshot：按表名排序返回（报告可 diff）
func (s *skipSink) Snapshot() []SkipEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]SkipEntry, len(s.entries))
	copy(out, s.entries)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Table == out[j].Table {
			return out[i].Reason < out[j].Reason
		}
		return out[i].Table < out[j].Table
	})
	return out
}

// ResetSkip：单次进程只需一份（多入口重复调用 runAllTables 的场景不会被重复统计）
func ResetSkip() {
	SkippedObjects.mu.Lock()
	SkippedObjects.entries = nil
	SkippedObjects.seen = map[string]bool{}
	SkippedObjects.mu.Unlock()
}

// ---------- 类型解码覆盖度 ----------

// TypeCoverage：类型解码覆盖度（"哪些类型的值不是精确还原"）
type TypeCoverage struct {
	OID      uint32   `json:"oid"`
	Name     string   `json:"name"`
	Kind     string   `json:"kind"` // fallback=文本/hex 退化 | unresolved=pg_type 查不到名字
	Columns  []string `json:"columns,omitempty"`
	ColCount int      `json:"column_count"`
}

type typeSink struct {
	mu   sync.Mutex
	byID map[uint32]*TypeCoverage
}

var typeCoverageSink = &typeSink{byID: map[uint32]*TypeCoverage{}}

func ResetTypeCoverage() {
	typeCoverageSink.mu.Lock()
	typeCoverageSink.byID = map[uint32]*TypeCoverage{}
	typeCoverageSink.mu.Unlock()
}

// TypeCoverageKind：按 datatype.DecodeValue 的分发顺序判定精确度
//
//	exact     —— 有专用解码器（硬编码/动态 typinput 映射/数组/枚举/复合）
//	fallback  —— 落到 datatype.DecodeDefault（文本透传或 \x hex），字节可逆但不保证与源库文本一致
//	unresolved——pg_type 中也找不到该 oid（DDL 将退化为 oid 类型）
func TypeCoverageKind(oid uint32, depth int) string {
	if _, ok := datatype.Decoders[oid]; ok {
		return "exact"
	}
	if _, ok := datatype.EnumMapSnapshot()[oid]; ok {
		return "exact"
	}
	td, has := datatype.DynamicTypeDefs[oid]
	if !has {
		return "unresolved"
	}
	switch td.Type {
	case 'c': // 复合类型：record 文本输出
		return "exact"
	case 'e': // 枚举
		return "exact"
	case 'd': // 域：按基类型判定（限递归深度，防自引用环）
		if td.Base != 0 && depth < 8 {
			return TypeCoverageKind(td.Base, depth+1)
		}
		return "fallback"
	case 'p': // 伪类型，不落存储
		return "exact"
	}
	if _, ok := datatype.DynamicDecoders[oid]; ok {
		return "exact"
	}
	return "fallback"
}

// CollectTypeCoverage：登记单表内所有非精确类型（并发安全，按 oid 聚合列名）
func CollectTypeCoverage(tm *engine.TableMeta) {
	if tm == nil {
		return
	}
	datatype.CatalogMu.Lock()
	type hit struct {
		oid  uint32
		name string
		kind string
	}
	var found []hit
	for _, cd := range tm.Columns {
		if cd.Dropped || cd.Name == "" {
			continue
		}
		if k := TypeCoverageKind(cd.TypeOID, 0); k != "exact" {
			nm := tm.TypeNames[cd.TypeOID]
			if nm == "" {
				if td, ok := datatype.DynamicTypeDefs[cd.TypeOID]; ok {
					nm = td.Name
				}
			}
			found = append(found, hit{cd.TypeOID, nm, k})
		}
	}
	datatype.CatalogMu.Unlock()
	if len(found) == 0 {
		return
	}
	typeCoverageSink.mu.Lock()
	defer typeCoverageSink.mu.Unlock()
	for _, h := range found {
		e := typeCoverageSink.byID[h.oid]
		if e == nil {
			e = &TypeCoverage{OID: h.oid, Name: h.name, Kind: h.kind}
			typeCoverageSink.byID[h.oid] = e
		}
		e.ColCount++
		// 列清单封顶 200 条，避免超大库报告膨胀
		if len(e.Columns) < 200 {
			e.Columns = append(e.Columns, tm.FullName()+"."+h.name)
		}
	}
}

func TypeCoverageSnapshot() []TypeCoverage {
	typeCoverageSink.mu.Lock()
	defer typeCoverageSink.mu.Unlock()
	out := make([]TypeCoverage, 0, len(typeCoverageSink.byID))
	for _, e := range typeCoverageSink.byID {
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind == out[j].Kind {
			return out[i].Name < out[j].Name
		}
		return out[i].Kind < out[j].Kind
	})
	return out
}

// ---------- 汇总与判定 ----------

// ReportSummary：report.json 的汇总段（一行看清"该导多少、导了多少、少了什么"）
type ReportSummary struct {
	TablesTotal   int `json:"tables_exported"`
	TablesSkipped int `json:"tables_skipped"`
	// v1.2.29（审计残留 P3）：过滤类跳过（schema_filter/system_schema/
	// shared_catalog/relkind/no_storage——视图、序列、系统表等"按设计不导"的
	// 对象）单列披露，避免与"该导没导的表"混在一个数里。verdict 仍按
	// TablesSkipped 全量口径（与 filterOnlySkips/审计 #13 判定耦合，勿改）。
	SkippedFiltered int `json:"skipped_filtered,omitempty"`
	// SkippedNonTable：非表对象的跳过条目（当前离线仅 lo_page_dup 重复页大对象）。
	// 单独成字段，避免混进 tables_skipped 把"少导几个大对象"和"少导几张表"糊成一个数。
	SkippedNonTable     int   `json:"skipped_non_table,omitempty"`
	ValueDecodeDegraded int   `json:"value_decode_degraded,omitempty"`
	FunctionsIncomplete int   `json:"functions_incomplete,omitempty"`
	TablesFailed        int   `json:"tables_failed"`
	RowsExported        int64 `json:"rows_exported"`
	RowsEstimate        int64 `json:"rows_estimate,omitempty"`
	TablesRowsShort     int   `json:"tables_rows_under"`
	TablesPagesShort    int   `json:"tables_pages_short"`
	TablesUnanalyzed    int   `json:"tables_unanalyzed,omitempty"`
	TablesNoPageStats   int   `json:"tables_no_page_stats,omitempty"`
	// v1.2.20：存在"打不开的段文件"的表数（见 exports[].segments_unreadable）。
	// 段打不开 = 该段全部页静默消失，与 trunc_rows 同属"导出成功但数据丢失"，
	// 判定必须 fail（不能再只靠 stderr 告警）。
	TablesSegUnread int `json:"tables_segments_unreadable"`
	// v1.2.20：加密表 TOAST 无法解密（外置列全 NULL）
	TablesToastUndecryptable int   `json:"tables_toast_undecryptable,omitempty"`
	BadBlocks                int64 `json:"bad_blocks"`
	// BadBlocksSystem：坏块中落在系统模式（pg_catalog/sys*/information_schema/pg_toast）的部分。
	// 金仓系统表存在私有写入机制（页头 item 目录不更新），离线校验会判"坏页"，
	// 这类噪声不应把整体判定拉到 fail——用户表坏块才是真信号。
	BadBlocksSystem int64 `json:"bad_blocks_system,omitempty"`
	ToastMissing    int64 `json:"toast_missing"`
	ToastCorrupt    int64 `json:"toast_corrupt"`
	Bytes           int64 `json:"bytes"`
	ElapsedMs       int64 `json:"elapsed_ms"`
	UnknownTypes    int   `json:"unknown_types"`
	// RowsTruncated：列头越界导致部分列降级为 NULL 的行数（v1.2.13）。
	// 这类行"导出成功、回灌成功"但值不完整，必须计入判定，否则报告全绿而数据已丢。
	RowsTruncated int64 `json:"rows_truncated,omitempty"`
	// DomainsUnresolved：DEFAULT 表达式无法离线还原的域数量（v1.2.18）。
	// 单独成字段而不是混进 tables_skipped：域不是表，"跳过 N 张表"里算进域会让
	// 报告口径失真（用户会去表清单里找那多出来的一个）。
	DomainsUnresolved int `json:"domains_unresolved,omitempty"`
	// auxiliaryExported 仅用于 BuildVerdict 的非空判定，不改变 report.json 的
	// 公开汇总结构：角色/大对象/Schema 等辅助产物成功时不应被误判为“零对象”。
	auxiliaryExported int
}

// RelKindDomain：pg_class.relkind 'd' = 域类型。
//
// 口径耦合警告（v1.2.18 R3）：BuildSummary 按 RelKind==RelKindDomain 把域从
// tables_skipped 拆出；BuildVerdict 的 warn 分组按 reason=="domain_default_unresolved"
// 计数。当前两者恒等价——域跳过条目只有这一个 reason。若将来给域新增其它
// skip 原因（或把其它对象类型也标成 'd'），两处口径必须一起重新审视，
// 否则 summary 的 domains_unresolved 与 verdict 的 warn 计数会分叉。
const RelKindDomain = "d"

// ReportVerdict：一句话结论（脚本可按 level 判读，不必自己拼规则）
type ReportVerdict struct {
	Level   string   `json:"level"` // ok | warn | fail
	Reasons []string `json:"reasons,omitempty"`
}

func BuildSummary(entries []ExportReportEntry, skips []SkipEntry, types []TypeCoverage) ReportSummary {
	s := ReportSummary{UnknownTypes: len(types)}
	// v1.2.18：tables_skipped 只能数"表"，不能把域/视图/序列等混进来。
	// 域条目（RelKind=RelKindDomain，reason=domain_default_unresolved）此前被
	// len(skips) 一并计入，stderr 的"跳过 N"会把"少导了几个域"和"少导了几张表"
	// 糊成一个数。
	domains := 0
	for _, sk := range skips {
		// v1.4.1：大对象重复页（lo_page_dup）不是表对象，单列 skipped_non_table，
		// 不再计入 tables_skipped。
		if isLargeObjectSkip(sk) || sk.Reason == "virtual_generated_unresolved" || sk.Reason == "value_decode_degraded" {
			s.SkippedNonTable++
			if sk.Reason == "value_decode_degraded" {
				s.ValueDecodeDegraded++
			}
			continue
		}
		if sk.RelKind == RelKindDomain {
			domains++
			continue
		}
		if sk.RelKind == "f" {
			s.FunctionsIncomplete++
			continue
		}
		// v1.2.29：过滤类原因单独披露（TablesSkipped 口径不变，verdict 耦合见
		// SkippedFiltered 字段注释）
		if isFilteredSkipReason(sk.Reason) {
			s.SkippedFiltered++
		}
		s.TablesSkipped++
	}
	s.DomainsUnresolved = domains
	for _, e := range entries {
		auxiliary := isAuxiliaryReportTable(e.Table)
		if e.Error != "" {
			s.TablesFailed++
		} else if auxiliary {
			s.auxiliaryExported++
		} else {
			s.TablesTotal++
		}
		if !auxiliary {
			s.RowsExported += e.Rows
			s.RowsEstimate += e.RowsEstimate
		}
		s.BadBlocks += e.BadBlocks
		if IsSystemSchemaTable(e.Table) {
			s.BadBlocksSystem += e.BadBlocks
		}
		s.ToastMissing += e.ToastMissing
		s.ToastCorrupt += e.ToastCorrupt
		s.RowsTruncated += e.TruncRows
		s.Bytes += e.Bytes
		s.ElapsedMs += e.ElapsedMs
		switch e.RowsCheck {
		case "under":
			s.TablesRowsShort++
		case "unanalyzed":
			s.TablesUnanalyzed++
		}
		if e.PagesCheck == "short" {
			s.TablesPagesShort++
		} else if e.PagesCheck == "nostats" {
			s.TablesNoPageStats++
		}
		if len(e.SegmentsUnreadable) > 0 {
			s.TablesSegUnread++
		}
		if e.ToastUndecryptable {
			s.TablesToastUndecryptable++
		}
	}
	return s
}

func isAuxiliaryReportTable(table string) bool {
	switch table {
	case "pg_catalog.schema_objects", "pg_catalog.large_objects", "pg_catalog.pg_authid":
		return true
	}
	return false
}

func isLargeObjectSkip(sk SkipEntry) bool {
	return strings.HasPrefix(sk.Table, "large_object.") || strings.HasPrefix(sk.Reason, "lo_")
}

// filterOnlySkips：skips 是否全部为过滤类/结构性原因（不含 named_missing、
// partition_bound_unresolved、domain_default_unresolved 等有独立判定的原因）。
// v1.2.28（审计 #13）配套：用于"任务集为空但全是过滤跳过"的 fail 判定。
// isFilteredSkipReason：过滤类跳过原因（视图/序列/系统表等"按设计不导"的对象）。
// 与 filterOnlySkips 的口径保持一致：BuildVerdict 的"全过滤跳过 → fail"判定
// （filterOnlySkips）把 partition_parent/partition_no_leaf 也当过滤类（排除法，
// 不在 named_missing 等有独立判定的名单内即视为过滤类），report.json 的
// skipped_filtered 披露字段须与该口径对齐——v1.2.29 首版漏了这两项，导致
// 纯分区展开场景下 skipped_filtered 与 fail 文案里的"过滤类"计数不一致。
// named_missing 属于用户点名未命中，两边都排除。
func isFilteredSkipReason(reason string) bool {
	switch reason {
	case "schema_filter", "system_schema", "shared_catalog", "relkind", "no_storage",
		"partition_parent", "partition_no_leaf":
		return true
	}
	return false
}

func filterOnlySkips(skips []SkipEntry) bool {
	for _, sk := range skips {
		if isLargeObjectSkip(sk) {
			return false
		}
		// v1.4.6（十二审 P1-4）：域/函数/虚拟列/解码降级不是"表被过滤"语义，
		// 各自有独立 verdict 分支。旧实现把它们当表级跳过一次判定，混合场景
		// （过滤类 + 域/虚拟列）会让本函数返回 false，空导出落到 warn、rc=0。
		if sk.RelKind == RelKindDomain || sk.RelKind == "f" ||
			sk.Reason == "virtual_generated_unresolved" || sk.Reason == "value_decode_degraded" {
			continue
		}
		switch sk.Reason {
		case "named_missing", "partition_bound_unresolved", "domain_default_unresolved", "check_constraint_undecoded", "sys_catalog_io_error", "virtual_generated_unresolved", "value_decode_degraded",
			"proc_signature_unresolved", "proc_kind_unsupported", "proc_config_unresolved", "proc_arg_default_unresolved",
			"trigger_args_unresolved", "trigger_update_of_unresolved", "trigger_when_unresolved", "fk_definition_unresolved",
			"custom_type_unresolved": // v1.4.6（十二审 P2-2）：缺 CREATE TABLE 属实质缺表，不算过滤
			return false
		}
	}
	return true
}

// BuildVerdict：把各项证据折成 ok/warn/fail 三级结论
func BuildVerdict(s ReportSummary, db *DbState, types []TypeCoverage, skips []SkipEntry) ReportVerdict {
	v := ReportVerdict{Level: "ok"}
	fail := func(f string, a ...any) { v.Level = "fail"; v.Reasons = append(v.Reasons, fmt.Sprintf(f, a...)) }
	warn := func(f string, a ...any) {
		if v.Level == "ok" {
			v.Level = "warn"
		}
		v.Reasons = append(v.Reasons, fmt.Sprintf(f, a...))
	}
	if s.TablesTotal == 0 && s.auxiliaryExported == 0 && s.TablesSkipped == 0 && s.TablesFailed == 0 && s.DomainsUnresolved == 0 && s.SkippedNonTable == 0 {
		// 什么都没发现 = 目标目录/表名错了，不能报"通过"（旧行为：0 表 0 行 → ok，
		// 与"静默不完整"同源，现场最容易漏）
		// v1.2.18：DomainsUnresolved 也参与判空 —— 目录里只有域没有表时，
		// 上面的 NewSummary 拆分让 TablesSkipped 变 0，若不加这一项会被误报成
		// "未发现任何可导出对象"（真实现场：只建了域还没建表）。
		// v1.4.2：成功的角色/大对象/Schema 辅助产物也参与非空判定，但失败
		// 条目只计入 TablesFailed，不能充当成功产物。
		fail("未发现任何可导出对象（检查位置参数/--datadir+--db-oid、--schema、--table-name 是否正确）")
	} else if s.TablesTotal == 0 && s.auxiliaryExported == 0 && s.TablesFailed == 0 && s.TablesSkipped > 0 && filterOnlySkips(skips) {
		// v1.2.28 修复（审计 #13）：过滤类跳过（schema_filter/system_schema/
		// shared_catalog/partition_parent/partition_no_leaf）只进 skipped[] 备查、
		// 不拉判定级别。--schema 写错时任务集为空但 TablesSkipped 很大，旧保护
		// （TablesSkipped==0）失效——干净关闭的库上 verdict=ok、rc=0，"导出
		// 0 张表"被静默放行。现在"全部被过滤类条件跳过"明确 fail；named_missing
		// 等用户点名未命中维持既有 warn 口径（不并入）。
		fail("过滤条件筛选后没有任何表被导出（%d 个对象被过滤类条件跳过；--schema/--table-name/--all-tables 可能写错，见 skipped[].reason）", s.TablesSkipped)
	}
	if s.TablesFailed > 0 {
		fail("%d 张表导出失败（见 exports[].error）", s.TablesFailed)
	}
	// v1.4.3（五审 P1-1）：分区父表的子分区数据文件缺失是真实数据损失，
	// 不能混在"过滤类跳过"里只靠空集分支的泛化文案（旧理由误标为用户过滤条件问题）。
	for _, sk := range skips {
		if sk.Reason == "partition_child_missing" {
			fail("分区子表数据缺失（%s：%s），该子树的子分区数据未导出", sk.Table, sk.Detail)
		}
	}
	if userBad := s.BadBlocks - s.BadBlocksSystem; userBad > 0 {
		fail("检出 %d 个损坏数据块（见 exports[].bad_pages）", userBad)
	}
	if s.BadBlocksSystem > 0 {
		warn("%d 个系统表数据块不符合页头校验（金仓私有写机制常见；用户表未受影响，仅供排查参考）", s.BadBlocksSystem)
	}
	if s.TablesPagesShort > 0 {
		fail("%d 张表数据文件页数少于 pg_class.relpages（疑段文件缺失/被截断）", s.TablesPagesShort)
	}
	if s.TablesSegUnread > 0 {
		fail("%d 张表存在无法读取的段文件（该段全部页丢失，见 exports[].segments_unreadable）", s.TablesSegUnread)
	}
	if s.TablesToastUndecryptable > 0 {
		fail("%d 张加密表的 TOAST 外置数据无法解密（金仓加密表 TOAST 使用独立密钥，--enckey 不适用），这些表的大字段已导出为 NULL", s.TablesToastUndecryptable)
	}
	if s.ToastCorrupt > 0 {
		fail("检出 %d 处 TOAST 数据损坏", s.ToastCorrupt)
	}
	if s.ToastMissing > 0 {
		warn("%d 处外置列指向缺失的 TOAST 数据（已输出 NULL 并在行内标记）", s.ToastMissing)
	}
	if s.RowsTruncated > 0 {
		// v1.2.13：列头越界降级为 NULL 的行 —— 导出成功、回灌成功、值却是 NULL，
		// 与真实 NULL 无法区分，属"静默数据丢失"，判定为 fail（不可作为完整取证）。
		fail("%d 行的列头越界/非法，部分列已降级为 NULL（行数据不完整，见 exports[].trunc_rows）", s.RowsTruncated)
	}
	if s.TablesRowsShort > 0 {
		warn("%d 张表导出行数明显低于 reltuples 估计（可能含大量死元组，也可能少导）", s.TablesRowsShort)
	}
	if s.TablesUnanalyzed > 0 || s.TablesNoPageStats > 0 {
		warn("%d 张表缺少 reltuples 分析统计、%d 张表缺少 relpages 页统计，无法独立核验行数/页数完整性", s.TablesUnanalyzed, s.TablesNoPageStats)
	}
	if s.UnknownTypes > 0 {
		warn("%d 种类型的值按文本/hex 退化输出（字节可逆，文本形态可能与源库不同）", s.UnknownTypes)
	}
	if db != nil {
		switch db.StateCode {
		case 1:
			// 干净关闭：最理想
		case 6:
			warn("快照取自运行中的实例（DB_IN_PRODUCTION），最近提交可能未落盘")
		default:
			warn("快照来源状态为 %s，磁盘数据可能未达一致点", db.State)
		}
	} else {
		warn("未获得 pg_control/sys_control 状态证据，无法确认快照一致性")
	}
	if len(skips) > 0 {
		// 只有"用户点名要的表却没找到"才是异常；索引/视图/序列/系统对象/分区父表
		// 等结构性跳过属正常，仅列在 skipped[] 备查，不拉高判定级别（避免噪声淹没信号）。
		missing := 0
		partBound := 0
		domDefault := 0
		ckUndecoded := 0
		largeObjects := 0
		sysIO := 0
		procSignature := 0
		procKind := 0
		procConfig := 0
		procDefaults := 0
		virtualGenerated := 0
		decodeDegraded := 0
		triggerArgs := 0
		triggerUpdateOf := 0
		triggerWhen := 0
		foreignKeyUnresolved := 0
		fkDefinition := 0
		customType := 0            // v1.4.6（十二审 P2-2）
		pkMeta := 0                // v1.4.6（十二审 P2-3）
		for _, sk := range skips { // v1.2.20：改 sk，不再遮蔽汇总参数 s
			if isLargeObjectSkip(sk) {
				largeObjects++
				continue
			}
			switch sk.Reason {
			case "named_missing":
				missing++
			case "partition_bound_unresolved":
				partBound++
			case "domain_default_unresolved":
				domDefault++
			case "check_constraint_undecoded":
				ckUndecoded++
			case "sys_catalog_io_error":
				sysIO++
			case "proc_signature_unresolved":
				procSignature++
			case "proc_kind_unsupported":
				procKind++
			case "proc_config_unresolved":
				procConfig++
			case "proc_arg_default_unresolved":
				procDefaults++
			case "virtual_generated_unresolved":
				virtualGenerated++
			case "value_decode_degraded":
				decodeDegraded++
			case "trigger_args_unresolved":
				triggerArgs++
			case "trigger_update_of_unresolved":
				triggerUpdateOf++
			case "trigger_when_unresolved":
				triggerWhen++
			case "fk_definition_unresolved":
				fkDefinition++
			case "identity_options_unresolved":
				warn("IDENTITY 序列选项无法离线还原，已按目标端默认值输出（见 skipped[] reason=identity_options_unresolved）")
			case "foreign_key_unresolved":
				foreignKeyUnresolved++
			case "custom_type_unresolved":
				customType++
			case "primary_key_metadata_unresolved":
				pkMeta++
			}
		}
		// 与 BuildSummary 的口径耦合见 RelKindDomain 常量注释：此处按 reason
		// 分组（verdict 文案绑定具体失败原因），summary 按 RelKind 分桶
		// （对象类型口径）。两者当前恒等价。
		// v1.2.16（D2）：分区边界反解失败时子表按普通表输出，回灌后分区语义与
		// 数据归属全部丢失，属"数据看起来都在、实际结构错位"的静默降级 → fail。
		if partBound > 0 {
			fail("%d 张分区子表的分区边界无法离线还原（已按普通表输出，回灌后需人工 ATTACH PARTITION，见 skipped[] reason=partition_bound_unresolved）", partBound)
		}
		// v1.2.18（P3）：域 DEFAULT 无法还原 → warn 而非 fail。
		// 与上面 partition_bound_unresolved 判 fail 的区别要说清（否则下一轮会被问
		// "同样是 unresolved 为什么一个 fail 一个 warn"）：
		//   - 分区边界丢失：结构错位 + 数据归属丢失 → 取证结论不可信 → fail
		//   - 域 DEFAULT 丢失：结构信息缺失，但**已有数据一个字节都没变**，
		//     回灌后只是新写入的列默认值缺失 → warn（提示人工补回）
		if domDefault > 0 {
			warn("%d 个域的 DEFAULT 表达式无法离线还原（DDL 已省略 DEFAULT，回灌后引用该域的列默认值缺失，见 skipped[] reason=domain_default_unresolved）", domDefault)
		}
		// v1.4.0（六审 N3）：CHECK 约束反解失败 → warn（口径与 domain_default 一致：
		// 已有数据不变，仅未来写入失去表级校验；旧版完全静默）。
		if ckUndecoded > 0 {
			warn("%d 个 CHECK 约束的表达式无法离线反解（回灌后表级校验缺失，需按源库 pg_get_constraintdef 人工补建，见 skipped[] reason=check_constraint_undecoded）", ckUndecoded)
		}
		if largeObjects > 0 {
			fail("%d 个大对象因页数据、元数据或完整性不可确认被拒绝输出（数据不完整，见 skipped[] 的 lo_* 原因）", largeObjects)
		}
		if sysIO > 0 {
			fail("系统目录读取失败 %d 处，表/列/对象定义可能不完整（见 skipped[] reason=sys_catalog_io_error）", sysIO)
		}
		if procSignature > 0 {
			warn("%d 个函数的参数类型无法完整解析，CREATE FUNCTION 已省略（见 skipped[] reason=proc_signature_unresolved）", procSignature)
		}
		if procKind > 0 {
			warn("%d 个聚合/窗口函数需 pg_aggregate/pg_window 才能还原，CREATE FUNCTION 已省略（见 skipped[] reason=proc_kind_unsupported）", procKind)
		}
		if procConfig > 0 {
			warn("%d 个函数的 SET 配置无法完整解析，相关配置未导出（见 skipped[] reason=proc_config_unresolved）", procConfig)
		}
		if procDefaults > 0 {
			warn("%d 个函数的参数默认值无法完整解析，相关 DEFAULT 未导出（见 skipped[] reason=proc_arg_default_unresolved）", procDefaults)
		}
		if virtualGenerated > 0 {
			warn("%d 个虚拟生成列未落盘，DDL 已降级为普通可空列，需按源库表达式重建（见 skipped[] reason=virtual_generated_unresolved）", virtualGenerated)
		}
		if missing > 0 {
			if s.TablesTotal == 0 && s.auxiliaryExported == 0 {
				fail("指定的 %d 张表在 catalog 中未找到，且没有成功导出任何表或辅助对象（见 skipped[]，reason=named_missing）", missing)
			} else {
				warn("指定的 %d 张表在 catalog 中未找到（见 skipped[]，reason=named_missing）", missing)
			}
		}
		if decodeDegraded > 0 {
			warn("%d 处值解码发生降级，已保留原文但可能无法按原类型回灌（见 skipped[] reason=value_decode_degraded）", decodeDegraded)
		}
		if triggerArgs > 0 || triggerUpdateOf > 0 || triggerWhen > 0 {
			warn("%d 个触发器的参数、UPDATE OF 列或 WHEN 条件无法完整还原，相关触发器未导出（见 skipped[] 的 trigger_* 原因）", triggerArgs+triggerUpdateOf+triggerWhen)
		}
		if foreignKeyUnresolved > 0 {
			warn("%d 张表的外键约束未导出，需人工补建（见 skipped[] reason=foreign_key_unresolved）", foreignKeyUnresolved)
		}
		if fkDefinition > 0 {
			warn("%d 个外键定义无法完整还原，相关外键未导出（见 skipped[] reason=fk_definition_unresolved）", fkDefinition)
		}
		// v1.4.6（十二审 P2-2）：自定义类型定义不完整时 CREATE TABLE 被省略，
		// 数据行仍会导出——回灌时该表不存在，属实质缺表，不能静默。
		if customType > 0 {
			fail("%d 张表的自定义类型定义不完整，CREATE TABLE 已省略（回灌缺表，见 skipped[] reason=custom_type_unresolved；请重新导出 meta.json 或提供 --datadir）", customType)
		}
		// v1.4.6（十二审 P2-3）：主键约束名/DEFERRABLE 语义缺失——结构信息降级，
		// 已有数据不变，口径同 check_constraint_undecoded → warn。
		if pkMeta > 0 {
			warn("%d 张表的主键约束名/延迟性元数据缺失，已按内联 PRIMARY KEY 输出（见 skipped[] reason=primary_key_metadata_unresolved）", pkMeta)
		}
	}
	return v
}

// SummarizeSkips：按原因码聚合计数（报告顶部速览用）
func SummarizeSkips(skips []SkipEntry) map[string]int {
	out := map[string]int{}
	for _, s := range skips {
		out[s.Reason]++
	}
	return out
}

// IsSystemSchemaTable：表名是否为系统模式对象。
// v1.0.62 修复（P3）：本函数是"哪些坏块算系统自带噪声"的唯一口径。
// 旧实现只认 6 个 schema 名，而 app.isSystemSchema 还认 kdb_schedule/
// anon/src_restrict/SYS_HM*/sys_* —— 两处口径不一致导致这些系统 schema 的
// 坏块被计入内置表统计（BadBlocksSystem 漏计 → 用户表 verdict 假阳性 fail）。
// 现统一到本函数，app 侧改为直接调用。
//
// v1.0.65 复核（F13，评估后维持原判据）：审计提出裸 "sys_" 前缀过宽
// （用户自建 sys_data 的坏块会被当系统噪声降级），但金仓内置 schema 确实
// 使用 sys_ 前缀族（sys_audit、sys_hm、sys_toast 等），且 v1.0.62 的
// 「app 批量过滤 vs 报告坏块归属」口径统一契约依赖该前缀（见
// TestV1062SystemSchemaParity）。收紧会导致金仓系统表坏块计入用户 verdict
// 形成假阳性 fail，代价高于收益：sys_ 是金仓保留前缀，用户建同名 schema
// 本身即属越界用法。此处仅在文档中明确该边界。
func IsSystemSchemaTable(full string) bool {
	i := strings.IndexByte(full, '.')
	if i <= 0 {
		return false
	}
	s := strings.Trim(full[:i], `"`)
	switch s {
	case "pg_catalog", "information_schema", "sys", "sys_catalog",
		"sysaudit", "sysmac", "kdb_schedule", "anon", "src_restrict":
		return true
	}
	return strings.HasPrefix(s, "pg_toast") || strings.HasPrefix(s, "sys_toast") ||
		strings.HasPrefix(s, "SYS_HM") || strings.HasPrefix(s, "sys_")
}

// RelKindName：pg_class.relkind → 中文对象类型（跳过清单可读性）
func RelKindName(k string) string {
	switch k {
	case "r":
		return "普通表"
	case "i":
		return "索引"
	case "I":
		return "分区索引"
	case "S":
		return "序列"
	case "t":
		return "TOAST 表"
	case "v":
		return "视图"
	case "m":
		return "物化视图"
	case "c":
		return "复合类型"
	case "f":
		return "外部表"
	case "p":
		return "分区父表"
	case "":
		return "未知"
	}
	return "relkind=" + k
}

// ExportReportEntry：单表导出报告条目
type ExportReportEntry struct {
	Table     string `json:"table"`
	Format    string `json:"format"` // sql|csv|ddl
	Rows      int64  `json:"rows"`
	BadBlocks int64  `json:"bad_blocks"`
	// v1.0.44 P2-2/P2-3：坏页明细页号 + TOAST 损坏计数（宕机救数排障）
	BadPages []int `json:"bad_pages,omitempty"`
	// v1.2.20（缺陷 B）：明细上限 1000 条；截断时为 true，bad_blocks 仍是真实总数
	BadPagesTruncated bool `json:"bad_pages_truncated,omitempty"`
	// v1.2.20：实际读取的堆文件 + catalog 来源目录（事后自证"这份报告读的是哪个文件"）
	SourceFile string `json:"source_file,omitempty"`
	CatalogDir string `json:"catalog_dir,omitempty"`
	// v1.2.20：打不开的段文件（路径→错误信息）。open 失败属真实罕见错误
	// （EACCES/ESTALE/被删），该段全部页会静默跳过，必须机读留痕。
	// 明细上限 50 条（按路径去重），超出后 segments_unreadable_truncated=true。
	SegmentsUnreadable map[string]string `json:"segments_unreadable,omitempty"`
	SegUnreadTruncated bool              `json:"segments_unreadable_truncated,omitempty"`
	ToastMissing       int64             `json:"toast_missing,omitempty"`
	// v1.2.20：加密表 TOAST 索引为空（金仓加密表的 TOAST 用独立密钥，--enckey 解不开）
	// → 该表外置列必然全 NULL。属确定性数据丢失，判 fail。
	ToastUndecryptable       bool     `json:"toast_undecryptable,omitempty"`
	ToastUndecryptableReason string   `json:"toast_undecryptable_reason,omitempty"`
	ToastCorrupt             int64    `json:"toast_corrupt,omitempty"`
	File                     string   `json:"file,omitempty"`
	DDLFile                  string   `json:"ddl_file,omitempty"`
	SQLName                  string   `json:"sql_name,omitempty"`
	Fields                   []string `json:"fields,omitempty"`
	// v1.4.2（审计 P1-2）：--fields 裁剪时的最终有序列清单。
	// import_all.sh 必须按同一列清单生成 \copy，否则批量回灌会静默错列。
	// 与 Fields 保留同一投影；CopyColumns 是面向 COPY 的兼容别名。
	CopyColumns []string `json:"copy_columns,omitempty"`
	Bytes       int64    `json:"bytes,omitempty"`
	Checksum    string   `json:"checksum,omitempty"`
	DDLChecksum string   `json:"ddl_checksum,omitempty"`
	ElapsedMs   int64    `json:"elapsed_ms"`
	PageSize    int      `json:"page_size"`
	Encoding    string   `json:"encoding,omitempty"`
	Error       string   `json:"error,omitempty"`
	// ---- v1.0.53 完整性自证 ----
	// RowsEstimate：pg_class.reltuples 取整（上次 VACUUM/ANALYZE 的估计行数）
	RowsEstimate int64 `json:"rows_estimate,omitempty"`
	// RowsCheck：match|under|over|unanalyzed|limited|filtered
	//   under = 实测明显少于估计（可能死元组膨胀，也可能少导/坏页）
	RowsCheck string `json:"rows_check,omitempty"`
	// PagesExpected/PagesActual/PagesCheck：relpages 与实测主文件页数对照
	//   PagesCheck=short 表示实测少于 catalog 记录（段文件缺失/被截断，严重）
	PagesExpected int32  `json:"pages_expected,omitempty"`
	PagesActual   int64  `json:"pages_actual,omitempty"`
	PagesCheck    string `json:"pages_check,omitempty"`
	// EncOverride：表级编码覆盖（v1.0.52），非空表示本表未按库级基线解码
	EncOverride string `json:"enc_override,omitempty"`
	// TruncRows：列头越界导致该行部分列降级为 NULL 的行数（v1.2.13，0 = 完好）
	TruncRows int64 `json:"trunc_rows,omitempty"`
}
