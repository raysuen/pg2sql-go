// pg2sql 完整 Schema DDL 导出（--full-schema + --schema-objects，v1.0.40）
// 输出：函数（pg_proc）、触发器（pg_trigger）、外键/CHECK 约束（pg_constraint）、
//
//	视图（pg_class relkind='v'：占位注释 + pg_depend 依赖清单）。
//
// 视图定义为 pg_node_tree 序列化树（nodeToString），离线反编译不可行 →
// 输出占位注释 + 依赖清单（与用户确认的默认决策一致）。
// v1.4.0（七审②）：CHECK 表达式同源但可离线反解（nt.DeparseNodeTree），
// full-schema 路径现按 ADD CONSTRAINT ... CHECK 真实重建；反解失败才降级注释。
package ddl

import (
	"encoding/binary"
	"fmt"
	"pg2sql/internal/catalog"
	"pg2sql/internal/charset"
	"pg2sql/internal/datatype"
	"pg2sql/internal/engine"
	"pg2sql/internal/integrity"
	"pg2sql/internal/nt"
	"pg2sql/internal/util"
	"sort"
	"strconv"
	"strings"
)

// parseVector 严格校验整个元素区。strictHeader 供目录解析使用；兼容 API
// 允许旧测试/调用方省略 ndim、dataoffset、elemtype 和 lbound 等头字段。
func parseVector(payload []byte, width int, strictHeader bool) (int, bool) {
	if len(payload) < 20 {
		return 0, false
	}
	dim1 := int(int32(binary.LittleEndian.Uint32(payload[12:16])))
	if dim1 < 0 || dim1 > 4000 {
		return 0, false
	}
	if strictHeader {
		ndim := int32(binary.LittleEndian.Uint32(payload[0:4]))
		dataOff := binary.LittleEndian.Uint32(payload[4:8])
		elemType := binary.LittleEndian.Uint32(payload[8:12])
		wantType := uint32(21) // int2vector 与 int2[]
		if width == 4 {
			wantType = 26 // oidvector 与 oid[] 的头记录元素类型，而非 vector 自身 OID
		}
		lbound := binary.LittleEndian.Uint32(payload[16:20])
		if ndim != 1 || dataOff != 0 || elemType != wantType || (width == 4 && lbound > 1) || (width == 2 && lbound != 1) {
			return 0, false
		}
	}
	// 不截断 dim1，也不把不完整的尾部当作已解码元素。
	if dim1 > (len(payload)-20)/width {
		return 0, false
	}
	return dim1, true
}

// ParseInt2Vector：int2vector 磁盘值 → int32 数组（2 字节元素）
// 内容（去 varlena 头）：[0:4) ndim=1 [4:8) dataoffset [8:12) elemtype [12:16) dim1 [16:20) lb [20:) 元素
func ParseInt2Vector(payload []byte) []int32 {
	dim1, ok := parseVector(payload, 2, false)
	if !ok {
		return nil
	}
	out := make([]int32, dim1)
	for i := range out {
		out[i] = int32(int16(binary.LittleEndian.Uint16(payload[20+i*2:])))
	}
	return out
}

// ParseInt2VectorStrict 校验 int2vector 完整头部和元素区；截断/畸形返回 false。
func ParseInt2VectorStrict(payload []byte) ([]int32, bool) {
	dim1, ok := parseVector(payload, 2, true)
	if !ok {
		return nil, false
	}
	out := make([]int32, dim1)
	for i := range out {
		out[i] = int32(int16(binary.LittleEndian.Uint16(payload[20+i*2:])))
	}
	return out, true
}

// ParseOidVector：oidvector 磁盘值 → []uint32（4 字节元素）
// v1.0.56 修复（P2-G3）：proargtypes 是 oidvector（元素为 4 字节 Oid），
// 旧版复用 ParseInt2Vector 按 2 字节步长解析，第 2 个参数起全部错位
// （多数落空回退 "oid"），--full-schema 导出的多参函数签名错误、回灌失败。
// 头部布局与 int2vector 相同（20B），仅元素宽度不同。
func ParseOidVector(payload []byte) []uint32 {
	dim1, ok := parseVector(payload, 4, false)
	if !ok {
		return nil
	}
	out := make([]uint32, dim1)
	for i := range out {
		out[i] = binary.LittleEndian.Uint32(payload[20+i*4:])
	}
	return out
}

// ParseOidVectorStrict 校验 oidvector 完整头部和元素区；截断/畸形返回 false。
func ParseOidVectorStrict(payload []byte) ([]uint32, bool) {
	dim1, ok := parseVector(payload, 4, true)
	if !ok {
		return nil, false
	}
	out := make([]uint32, dim1)
	for i := range out {
		out[i] = binary.LittleEndian.Uint32(payload[20+i*4:])
	}
	return out, true
}

func parseOidVectorDatum(b []byte) ([]uint32, bool) {
	kind, total, header, _ := datatype.VarlenaParse(b, 0)
	if kind == "" || kind == datatype.VARLENA_EXTERNAL || total < header || total > len(b) {
		return nil, false
	}
	return ParseOidVectorStrict(datatype.VarlenaPayloadBytes(b))
}

func parseInt2VectorDatum(b []byte) ([]int32, bool) {
	kind, total, header, _ := datatype.VarlenaParse(b, 0)
	if kind == "" || kind == datatype.VARLENA_EXTERNAL || total < header || total > len(b) {
		return nil, false
	}
	return ParseInt2VectorStrict(datatype.VarlenaPayloadBytes(b))
}

// proallargtypes 是 oid[]，confdelsetcols 是 int2[]；它们与同名 vector 不同，
// 磁盘值带 varlena 头和一维普通数组头，无 NULL 位图时元素紧接 20 字节数组头。
func parseIntegerArrayDatum(b []byte, width int, elemType uint32) ([]uint32, bool) {
	kind, total, header, _ := datatype.VarlenaParse(b, 0)
	if kind == "" || kind == datatype.VARLENA_EXTERNAL || total < header || total > len(b) {
		return nil, false
	}
	payload := datatype.VarlenaPayloadBytes(b)
	if len(payload) < 20 {
		return nil, false
	}
	ndim := int32(binary.LittleEndian.Uint32(payload[0:4]))
	dataOff := binary.LittleEndian.Uint32(payload[4:8])
	if ndim != 1 || dataOff != 0 || binary.LittleEndian.Uint32(payload[8:12]) != elemType ||
		int32(binary.LittleEndian.Uint32(payload[16:20])) != 1 {
		return nil, false
	}
	dims := int(int32(binary.LittleEndian.Uint32(payload[12:16])))
	if dims < 0 || dims > 4000 || dims > (len(payload)-20)/width {
		return nil, false
	}
	out := make([]uint32, dims)
	for i := range out {
		pos := 20 + i*width
		if width == 4 {
			out[i] = binary.LittleEndian.Uint32(payload[pos:])
		} else {
			out[i] = uint32(int32(int16(binary.LittleEndian.Uint16(payload[pos:]))))
		}
	}
	return out, true
}

func parseOidArrayDatum(b []byte) ([]uint32, bool) {
	return parseIntegerArrayDatum(b, 4, 26)
}

func parseInt2ArrayDatum(b []byte) ([]int32, bool) {
	values, valid := parseIntegerArrayDatum(b, 2, 21)
	if !valid {
		return nil, false
	}
	out := make([]int32, len(values))
	for i, value := range values {
		out[i] = int32(value)
	}
	return out, true
}

// ParseCharArray：char[] 磁盘值（已剥 varlena 头）→ 字节数组（元素 1 字节）。
// v1.0.61（P2-9）：proargmodes 是 char[]，头部布局与 int2vector/oidvector 相同
// （占 20B），只是元素宽度 1 字节。
func ParseCharArray(payload []byte) []byte {
	out, _ := ParseCharArrayStrict(payload)
	return out
}

func ParseCharArrayStrict(payload []byte) ([]byte, bool) {
	if len(payload) < 20 {
		return nil, false
	}
	if int32(binary.LittleEndian.Uint32(payload[0:4])) != 1 ||
		binary.LittleEndian.Uint32(payload[4:8]) != 0 ||
		binary.LittleEndian.Uint32(payload[8:12]) != 18 ||
		binary.LittleEndian.Uint32(payload[16:20]) != 1 {
		return nil, false
	}
	dim1 := int(int32(binary.LittleEndian.Uint32(payload[12:16])))
	if dim1 < 0 || dim1 > 4000 || dim1 > len(payload)-20 {
		return nil, false
	}
	out := append([]byte(nil), payload[20:20+dim1]...)
	for _, mode := range out {
		switch mode {
		case 'i', 'o', 'b', 'v', 't':
		default:
			return nil, false
		}
	}
	return out, true
}

func validProcArgumentLayout(p *procRow) bool {
	if len(p.ArgModes) != 0 && len(p.ArgModes) != len(p.ArgTypes) {
		return false
	}
	if len(p.ArgNames) != 0 && len(p.ArgNames) != len(p.ArgTypes) {
		return false
	}
	for _, mode := range p.ArgModes {
		switch mode {
		case 'i', 'o', 'b', 'v', 't':
		default:
			return false
		}
	}
	return true
}

// splitCStringArgs：tgargs（NUL 分隔的字节串）→ 参数文本切片。
// PostgreSQL 在末尾放置一个 NUL 终止符；只移除该终止符，保留合法的空参数。
func splitCStringArgs(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	if b[len(b)-1] == 0 {
		b = b[:len(b)-1]
	}
	if len(b) == 0 {
		return []string{""}
	}
	parts := strings.Split(string(b), "\x00")
	for i := range parts {
		parts[i] = charset.DecodeBytes([]byte(parts[i]))
	}
	return parts
}

// ParseTextArray：text[] 磁盘值（已剥 varlena 头）→ 字符串切片。
// v1.0.63 修复（A-1）：proargnames 是 text[]，用于还原 RETURNS TABLE 的列名；
// PG 的语法要求 RETURNS TABLE (列名 类型)，只给类型是非法 SQL。
// 元素是 varlena（可能 1B/4B 头），元素间按 INTALIGN(4) 对齐。
// v1.0.65 修复（F5）：
//   - NULL 位图语义：PG 约定与堆 t_bits 一致——【位置位 = 非 NULL】（array.h
//     "a 1 indicates a non-null entry"）。旧实现写反，非 NULL 元素被当 NULL 丢弃、
//     真 NULL 元素反而去解码，混合命名函数（f(a int, OUT int, c text)）的
//     RETURNS TABLE 列名错位/串位。
//   - dataoffset 坐标：dataoffset 是【含 4 字节 varlena 头】的 datum 内偏移
//     （ARR_DATA_PTR 定义），本函数 payload 已剥头，须 -4（与 datatype 包
//     DecodeArray 的 dataoffset-4 同坐标）。旧实现直接用 dataOff 当 payload
//     偏移，多跳 4 字节。
func ParseTextArray(payload []byte) []string {
	out, _ := parseTextArrayStrict(payload)
	return out
}

// parseTextArrayStrict 与 ParseTextArray 的区别是区分 NULL 元素与截断/畸形元素。
// 函数元数据不允许把解析失败当成空数组静默丢弃。
func parseTextArrayStrict(payload []byte) ([]string, bool) {
	if len(payload) < 20 {
		return nil, false
	}
	if ndim := int(int32(binary.LittleEndian.Uint32(payload[0:4]))); ndim != 1 {
		return nil, false
	}
	dataOff := int(binary.LittleEndian.Uint32(payload[4:8]))
	dim1 := int(int32(binary.LittleEndian.Uint32(payload[12:16])))
	if dim1 < 0 || dim1 > 4000 {
		return nil, false
	}
	pos := 20
	if dataOff > 0 {
		p := dataOff - 4
		if p < 20 || p > len(payload) || 20+(dim1+7)/8 > p {
			return nil, false
		}
		pos = p
	}
	out := make([]string, 0, dim1)
	for i := 0; i < dim1; i++ {
		// NULL 位图：位序与元素顺序一致，位置位 = 非 NULL
		if dataOff > 0 && payload[20+i/8]&(1<<uint(i%8)) == 0 {
			out = append(out, "")
			continue
		}
		if pos < 0 || pos >= len(payload) {
			return nil, false
		}
		kind, total, _, _ := datatype.VarlenaParse(payload, pos)
		if kind == "" || kind == datatype.VARLENA_EXTERNAL || total < 1 || pos+total > len(payload) {
			return nil, false
		}
		out = append(out, strings.TrimRight(datatype.DecodeVarlenaText(payload[pos:pos+total]), "\x00"))
		next := pos + total
		// 元素按 4 字节对齐；先探测对齐位置是否能解析出合法 varlena 头再前移，
		// 避免把 1B 头元素的紧凑排列误对齐（proargnames 两种都存在）
		if aligned := (next + 3) &^ 3; aligned > next && aligned < len(payload) {
			if k2, _, _, _ := datatype.VarlenaParse(payload, aligned); k2 != "" {
				next = aligned
			}
		}
		pos = next
	}
	return out, true
}

// sqlTypeName：typname → SQL 类型名（数组 "_xxx" → "xxx[]"）
func sqlTypeName(typname string) string {
	if typname == "" {
		return "oid"
	}
	if strings.HasPrefix(typname, "_") {
		inner := sqlTypeName(typname[1:])
		return inner + "[]"
	}
	return typname
}

// ddlUserTypeOID：v1.4.2（审计冗余）统一转调 datatype.IsUserTypeOID。
func ddlUserTypeOID(oid uint32) bool {
	return datatype.IsUserTypeOID(oid)
}

// isPlainIdent：是否只含 [A-Za-z0-9_]（可裸输出、无需引号）。
func isPlainIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' {
			continue
		}
		return false
	}
	return true
}

// procTypeName：函数签名/返回类型用的类型名（v1.0.61 修复 P1-8）。
// 旧实现只用 pg_type.typname 裸名：自定义类型（枚举/域/复合）既不加 schema 限定
// 也不加引号，回灌时按 search_path 解析 → 跨 schema 同名类型静默绑错，
// 名字含大写/空格/保留字时直接语法错误；typname 本身还可能注入任意 SQL。
// 现在：用户自定义类型走 catalog.TypeSchemaName + QuoteIdent，数组输出 "elem[]"；
// 内置类型保持裸名（varchar/int4 等，加引号反而会改变类型解析）。
func procTypeName(sc *SchemaCatalog, oid uint32) string {
	if oid == 0 {
		return "oid"
	}
	// 数组：元素类型自定义时输出 schema 限定的 "elem"[]
	if eo, ok := datatype.UserArrayElemOID(oid); ok {
		return procTypeName(sc, eo) + "[]"
	}
	return procScalarTypeName(sc, oid)
}

// procScalarTypeName：非数组类型的 SQL 名（用户自定义类型加 schema + 引号）。
func procScalarTypeName(sc *SchemaCatalog, oid uint32) string {
	// v1.2.7 修复（F1）：oid 18/1002 是内置类型且名字是合法标识符，旧逻辑走
	// isPlainIdent 裸输出 `char` —— SQL 里这是 character(1) 的别名，函数签名/
	// 域基类型会静默绑到 1042。必须强制加引号。
	if n, ok := datatype.CharTypeSQL(oid); ok {
		return n
	}
	raw := typeNameRaw(sc, oid)
	if ddlUserTypeOID(oid) {
		if sch := catalog.TypeSchemaName(oid); sch != "" {
			return util.QuoteIdent(sch) + "." + util.QuoteIdent(raw)
		}
		// 拿不到 typnamespace（元数据缺失）时退回裸引号名，保证语法可解析
		return util.QuoteIdent(raw)
	}
	base := sqlTypeName(raw) // "_xxx" → "xxx[]"
	// 内置类型：正常标识符裸输出（加引号会改变类型解析，如 "character varying"）
	if isPlainIdent(base) {
		return base
	}
	// 数组内部名兜底（typarray 未互指时拿不到元素 oid）：只给元素名加引号
	if strings.HasSuffix(base, "[]") {
		if inner := strings.TrimSuffix(base, "[]"); !isPlainIdent(inner) {
			return util.QuoteIdent(inner) + "[]"
		}
		return base
	}
	return util.QuoteIdent(base) // 防 typname 注入
}

// typeNameRaw：oid → pg_type.typname（数组内部名 "_xxx" 换成 "xxx[]" 之前的原始名）
func typeNameRaw(sc *SchemaCatalog, oid uint32) string {
	if sc != nil {
		if n := sc.typeNames[oid]; n != "" {
			return n
		}
	}
	return ""
}

// dollarQuote：选择不与 body 冲突的美元引号
func dollarQuote(body string) string {
	for i := 0; ; i++ {
		tag := "$pg2sql"
		if i > 0 {
			tag += strconv.Itoa(i)
		}
		tag += "$"
		if !strings.Contains(body, tag) {
			return tag
		}
	}
}

// SchemaCatalog：--full-schema 的目录读取上下文（一次读取，多次复用）
type SchemaCatalog struct {
	version      int
	isKB         bool
	dbDir        string
	nsMap        map[uint32]string
	classMap     map[uint32]*catalog.ClassRow // OID → pg_class 行
	classByRF    map[uint32]*catalog.ClassRow // relfilenode → 行（表空间自动发现）
	colNameCache map[uint32]map[int]string    // rel OID → attnum → 列名（目录运行期不变）
	typeNames    map[uint32]string
	roleNames    map[uint32]string
	langNames    map[uint32]string // prolang OID → lanname
	// v1.0.63 第 4 轮（D-1）：扩展成员对象。扩展装进 public 后其函数/视图/触发器
	// 全部落在用户 schema，被当成自建对象导出 → 回灌时 LANGUAGE c 的 AS 段被当作
	// 共享库路径，报 could not access file。目标端 CREATE EXTENSION 即可装齐，
	// 故这类对象一律跳过，产物里注明。
	extMembers map[catalog.ExtKey]bool
	extNames   []string
	// procNames 保存 pg_proc OID 到真实 namespace/proname 的映射，独立于导出过滤。
	// 用户触发器可以引用扩展成员函数；该函数定义虽不导出，触发器仍须引用真实名称。
	procNames  map[uint32]procName
	ProcRows   []procRow
	TrigRows   []triggerRow
	ConstrRows []constrRow
	ViewRows   []viewRow
	// v1.4.0（七审②）：CHECK 表达式反解用的算符/函数名映射（惰性构建一次）
	opMap   map[uint32]nt.OpInfo
	procMap map[uint32]string
	// v1.0.63（N-2）：独立序列（无任何列 DEFAULT nextval 引用的序列）此前
	// 在任何导出路径都不出现，整库搬迁后 nextval('seq') 直接 relation does not exist
	SeqRows   []*catalog.SequenceInfo
	BatchMode bool
}

type procName struct {
	Schema string
	Name   string
}

type procRow struct {
	OID      uint32
	Schema   string
	Name     string
	RetType  uint32
	ArgTypes []uint32
	Language uint32
	Volatile byte
	IsStrict bool
	SecDef   bool
	Body     string
	// v1.0.63 第 4 轮（D-2）：probin —— C 语言函数的共享库路径。
	// LANGUAGE c 的 AS 段是「'共享库', '符号名'」两部分：只写符号名时 PG 把
	// 它当库路径去找文件，回灌报 could not access file "xxx"。
	ProBin string
	// v1.4.2（审计 P2-12）：proconfig（函数级 GUC，形如 search_path=public）
	Config []string
	// v1.4.2（审计 P2-12）：proargdefaults 反解后的 DEFAULT 表达式（对应末尾若干 IN 参数）
	ArgDefaults []string
	// DefaultsUnresolved=true 表示 proargdefaults 存在但无法反解（进 skipped 清单）
	DefaultsUnresolved  bool
	SignatureUnresolved bool
	// v1.0.61 修复（P2-9）：补全把函数变成"普通函数"的语义字段。
	Kind     byte   // prokind：'f' 普通 'p' 存储过程 'a' 聚合 'w' 窗口（PG11+；旧版由 proisagg/proiswindow 推）
	RetSet   bool   // proretset：返回集合 → RETURNS SETOF
	ArgModes []byte // proargmodes：每个参数的模式字符 i/o/b/v/t（空=全 IN）
	// v1.0.63 修复（A-1）：proargnames（text[]，与 ArgTypes 同序）——RETURNS TABLE
	// 必须输出「列名 类型」，此前全代码库没有读取点，TABLE 函数整段 DDL 语法非法。
	ArgNames []string
	// ParseWarn 记录元数据存在但无法解析的字段；不能静默生成缺参默认值/GUC 的 DDL。
	ParseWarn string
}

type triggerRow struct {
	OID        uint32
	Schema     string
	Table      string
	TableOID   uint32
	FuncSchema string
	Func       string
	Name       string
	TGType     uint16
	Enabled    byte
	Internal   bool
	// v1.4.2（审计 P2-12）：补齐触发器目录字段
	Args                 []string // tgargs：NUL 分隔的实参
	UpdateCols           []int32  // tgattr：UPDATE OF 列 attnum
	UpdateColsUnresolved bool
	ArgsUnresolved       bool
	ColNames             map[int]string
	OldTable             string // tgoldtable：真实过渡表别名
	NewTable             string // tgnewtable：真实过渡表别名
	When                 string // tgqual：可安全反解时保留
	HasWhen              bool   // tgqual 非空
	Constraint           bool
	Deferrable           bool
	InitDeferred         bool
	ParseWarn            string
}

type constrRow struct {
	OID                  uint32
	Schema               string
	Table                string
	Name                 string
	Type                 byte
	ConKey               []int32
	ConfRelID            uint32
	ConfKey              []int32
	UpdType              byte
	DelType              byte
	UpdSetCols           []int32
	DelSetCols           []int32
	DelSetColsUnresolved bool
	MatchType            byte
	MatchUnresolved      bool
	NoInherit            bool
	Defrable             bool
	Deferred             bool
	Validated            bool
	ColNames             map[int]string
	ConfColNames         map[int]string
	// v1.4.0（七审②）：CHECK 表达式离线反解结果（contype='c' 专用）。
	// 空串 = 反解失败，渲染层降级为注释占位——与单表路径（catalog.go ckRows）
	// 同口径，full-schema 不再是"只出注释"的二等公民。
	Expr string
}

type viewRow struct {
	OID    uint32
	Schema string
	Name   string
	Deps   []string // 依赖对象（schema.name 形式，去重）
}

// OpenSchemaCatalog：构建目录上下文
func OpenSchemaCatalog(dbDir string, version int, isKB bool) (*SchemaCatalog, error) {
	sc := &SchemaCatalog{
		version: version, isKB: isKB, dbDir: dbDir,
		nsMap: map[uint32]string{}, classMap: map[uint32]*catalog.ClassRow{},
		classByRF: map[uint32]*catalog.ClassRow{}, typeNames: map[uint32]string{},
		roleNames: map[uint32]string{}, langNames: map[uint32]string{},
		extMembers: map[catalog.ExtKey]bool{},
	}
	// 扩展成员集合（v1.0.63 D-1）：读不到 pg_depend 时为空，行为与旧版一致
	sc.extMembers = catalog.ExtensionMembers(dbDir, version, isKB)
	sc.extNames = catalog.ExtensionNames(dbDir, version, isKB)
	// namespace
	if p := engine.DetectSysFile(dbDir, catalog.PG_NAMESPACE_RELFILE, map[string]bool{"pg_namespace": true, "sys_namespace": true}, 0); p != "" {
		for tup := range engine.IterSysTuples(p, version, isKB) {
			oid, name := catalog.NsFields(tup, version)
			if name != "" {
				sc.nsMap[oid] = name
			}
		}
	}
	// pg_class 全表
	if p := engine.DetectSysFile(dbDir, catalog.PG_CLASS_RELFILE, map[string]bool{"pg_class": true, "sys_class": true}, 0); p != "" {
		for tup := range engine.IterSysTuples(p, version, isKB) {
			row := catalog.ClassFields(tup, version)
			if row != nil {
				sc.classMap[row.OID] = row
				if row.RelFileNode != 0 {
					sc.classByRF[row.RelFileNode] = row
				}
			}
		}
	}
	sc.typeNames = catalog.BuildTypeNameMap(dbDir)
	sc.roleNames = catalog.BuildRoleNameMap(dbDir)
	// pg_language（2612）：oid + lanname
	if p := engine.DetectSysFile(dbDir, 2612, map[string]bool{"pg_language": true, "sys_language": true}, 0); p != "" {
		for tup := range engine.IterSysTuples(p, version, isKB) {
			oid := uint32(0)
			if tup.THoff+4 <= len(tup.Raw) {
				oid = datatype.U32(tup.Raw, tup.THoff)
			}
			name := datatype.CString(tup.Raw, tup.THoff+4)
			if name != "" {
				sc.langNames[oid] = name
			}
		}
	}
	if len(sc.nsMap) == 0 || len(sc.classMap) == 0 {
		return nil, fmt.Errorf("pg_namespace/pg_class 缺失或不可读，无法导出完整 Schema")
	}
	return sc, nil
}

// extMember：该（系统目录, 对象 OID）是否为某个扩展的成员对象。
// pg_depend 未读到（老目录/坏块）时 extMembers 为空 → 一律返回 false，保持旧行为。
func (sc *SchemaCatalog) extMember(classID, objID uint32) bool {
	if len(sc.extMembers) == 0 {
		return false
	}
	return sc.extMembers[catalog.ExtKey{ClassID: classID, ObjID: objID}]
}

// procAsClause：函数的 AS 子句。
//
// v1.0.63 第 4 轮（D-2）：LANGUAGE c 的 AS 段是「'共享库', '符号名'」两个字符串——
// probin 是共享库路径、prosrc 是符号名。只写符号名时 PG 把它当库文件名去找，
// 回灌报 could not access file "brin_metapage_info": No such file or directory。
// 其它语言（sql/plpgsql/internal）的 AS 段就是函数体本身，用美元引号包起来。
func procAsClause(lang, probin, body, name, q string) string {
	if lang != "c" {
		return q + "\n" + body + "\n" + q
	}
	sym := body
	if sym == "" {
		sym = name
	}
	return "'" + strings.ReplaceAll(probin, "'", "''") + "', '" +
		strings.ReplaceAll(sym, "'", "''") + "'"
}

func (sc *SchemaCatalog) relName(oid uint32) string {
	row, ok := sc.classMap[oid]
	if !ok {
		return ""
	}
	schema := sc.nsMap[row.RelNamespace]
	if schema == "" {
		schema = "public"
	}
	// v1.0.56 修复（P3-G9）：返回值直接拼进 FK 的 REFERENCES 与视图依赖清单，
	// 旧版不加引号，大写/空格/保留字表名生成非法 SQL。统一走 quoteIdent。
	return util.QuoteIdent(schema) + "." + util.QuoteIdent(row.RelName)
}

// userSchema：过滤系统 schema（只导出用户对象）
func (sc *SchemaCatalog) userSchema(oid uint32) string {
	ns := sc.nsMap[oid]
	switch ns {
	case "pg_catalog", "information_schema", "pg_toast", "sys_catalog", "":
		return ""
	}
	// v1.4.3（回归 V9R3-MYSQL 实测）：金仓系统 schema "sys"/"mysql" 与 pg_catalog
	// 同级——其函数为 LANGUAGE internal 内置实现（sys.binaryin 等），离线导出后
	// 回灌必然报 "no built-in function named ..."，且目标端本就自带。
	if ns == "sys" || ns == "mysql" {
		return ""
	}
	if strings.HasPrefix(ns, "pg_") || strings.HasPrefix(ns, "sys_") {
		return ""
	}
	return ns
}

// ensureNtMaps：惰性构建表达式反解所需的算符/函数名映射（v1.4.2）。
func (sc *SchemaCatalog) ensureNtMaps() {
	if sc.opMap == nil {
		sc.opMap = catalog.BuildOperatorMap(sc.dbDir, sc.version, sc.isKB)
	}
	if sc.procMap == nil {
		sc.procMap = catalog.BuildProcNameMap(sc.dbDir, sc.version, sc.isKB)
	}
}

// SetProcNamespaces 构建并注入 pg_proc OID → namespace 映射。full-schema 与
// ScanDynamic 都必须先做这一步，否则 nt 会把用户 schema 的函数误当系统 CAST。
// 映射只读 SchemaCatalog 已收集的 namespace 和 pg_proc，不修改 catalog 包。
func (sc *SchemaCatalog) SetProcNamespaces() {
	out := map[uint32]string{}
	cols := []datatype.ColLen{
		{AttLen: 4, IsVarlena: false, AttAlign: "i"},
		{AttLen: 64, IsVarlena: false, AttAlign: "c"},
		{AttLen: 4, IsVarlena: false, AttAlign: "i"},
	}
	p := engine.DetectSysFile(sc.dbDir, 1255, map[string]bool{"pg_proc": true, "sys_proc": true}, 0)
	if p != "" {
		for tup := range engine.IterSysTuples(p, sc.version, sc.isKB) {
			if !tup.IsLive() {
				continue
			}
			fields := datatype.ExtractFieldsDirect(tup.Raw, tup.THoff, tup.GetNulls(), cols)
			if len(fields) < 3 || fields[0] == nil || fields[2] == nil || len(*fields[2]) < 4 {
				continue
			}
			oid := binary.LittleEndian.Uint32(*fields[0])
			nsOID := binary.LittleEndian.Uint32(*fields[2])
			if oid != 0 {
				out[oid] = sc.nsMap[nsOID]
			}
		}
	}
	nt.SetProcNamespaces(out)
}

// deparseCheckExpr 统一 CHECK 列引用：节点树 attno 是列名而不是 SQL 片段，
// 必须按标识符引用，避免大小写折叠及保留字生成非法表达式。
func deparseCheckExpr(raw []byte, opMap map[uint32]nt.OpInfo, procMap map[uint32]string, names map[int]string) string {
	varAt := func(attno int) string {
		if attno <= 0 {
			return ""
		}
		return util.QuoteIdent(names[attno])
	}
	return nt.DeparseNodeTree(charset.DecodeBytes(raw), opMap, procMap, varAt)
}

func parseTriggerArgs(b []byte) ([]string, bool, string) {
	kind, total, header, _ := datatype.VarlenaParse(b, 0)
	if kind == "" || kind == datatype.VARLENA_EXTERNAL || total < header || total > len(b) {
		return nil, false, "tgargs 外联、截断或畸形，触发器参数未导出"
	}
	payload, external, _ := datatype.VarPayload(b)
	if external {
		return nil, false, "tgargs 外联、解压失败或截断，触发器参数未导出"
	}
	if len(payload) == 0 {
		return []string{}, true, ""
	}
	return splitCStringArgs(payload), true, ""
}

func parseProcArgDefaults(b []byte, opMap map[uint32]nt.OpInfo, procMap map[uint32]string) ([]string, bool) {
	kind, total, header, _ := datatype.VarlenaParse(b, 0)
	if kind == "" || kind == datatype.VARLENA_EXTERNAL || total < header || total > len(b) {
		return nil, false
	}
	defaults := nt.DeparseNodeTreeList(charset.DecodeBytes(datatype.VarlenaPayloadBytes(b)), opMap, procMap, nil)
	return defaults, len(defaults) > 0
}

// CollectProcs：pg_proc（1255）函数
func (sc *SchemaCatalog) CollectProcs() {
	p := engine.DetectSysFile(sc.dbDir, 1255, map[string]bool{"pg_proc": true, "sys_proc": true}, 0)
	if p == "" {
		return
	}
	cols := engine.NamedTableLayout(sc.dbDir, 1255, sc.version, sc.isKB)
	if len(cols) == 0 {
		return
	}
	sc.procNames = make(map[uint32]procName)
	for tup := range engine.IterSysTuples(p, sc.version, sc.isKB) {
		if !tup.IsLive() {
			continue
		}
		f, oid := engine.ParseNamedTuple(tup, cols, true, !sc.isKB)
		if oid == 0 {
			continue
		}
		// 必须先记录真实身份，再应用扩展/用户 schema 过滤：触发器可引用扩展函数，
		// 但该扩展函数本身仍按既有约定不进入 ProcRows、不输出 CREATE FUNCTION。
		procNS := engine.FU32(f, "pronamespace")
		name := engine.FCstr(f, "proname")
		if schema := sc.nsMap[procNS]; schema != "" && name != "" {
			sc.procNames[oid] = procName{schema, name}
		}
		// v1.0.63 第 4 轮（D-1）：扩展自带的函数不导出（目标端 CREATE EXTENSION 即可）。
		// 导出的 LANGUAGE c 函数缺少 probin，回灌必然 could not access file。
		if sc.extMember(catalog.ExtClassProc, oid) {
			continue
		}
		schema := sc.userSchema(engine.FU32(f, "pronamespace"))
		if schema == "" {
			continue
		}
		row := procRow{
			OID: oid, Schema: schema, Name: engine.FCstr(f, "proname"),
			RetType: engine.FU32(f, "prorettype"), Language: engine.FU32(f, "prolang"),
			Volatile: engine.FByte(f, "provolatile"), IsStrict: engine.FBool(f, "proisstrict"),
			SecDef: engine.FBool(f, "prosecdef"),
		}
		// v1.0.61（P2-9）：prokind（PG11+）。金仓 V8/PG10 无此列 → 由
		// proisagg/proiswindow 两个旧 bool 推回，否则一律按普通函数处理。
		row.Kind = 'f'
		if k := engine.FByte(f, "prokind"); k != 0 {
			row.Kind = k
		} else if engine.FBool(f, "proisagg") {
			row.Kind = 'a'
		} else if engine.FBool(f, "proiswindow") {
			row.Kind = 'w'
		}
		row.RetSet = engine.FBool(f, "proretset")
		warn := func(field string) {
			row.ParseWarn = appendParseWarn(row.ParseWarn, field+" 无法解析，相关定义未导出，请用 pg_get_functiondef 核对")
		}
		if b, ok := f["proargmodes"]; ok && len(b) > 0 {
			if modes, valid := ParseCharArrayStrict(datatype.VarlenaPayloadBytes(b)); valid {
				row.ArgModes = modes
			} else {
				row.SignatureUnresolved = true
				warn("proargmodes")
			}
		}
		if b, ok := f["proargtypes"]; ok {
			if types, valid := parseOidVectorDatum(b); valid {
				row.ArgTypes = types
			} else {
				row.SignatureUnresolved = true
				warn("proargtypes")
			}
		}
		// v1.0.63 修复（A-1）：proallargtypes 是【全部】参数（含 OUT/TABLE/INOUT），
		// proargtypes 只有 IN。只读后者时 proargmodes 比 ArgTypes 长，TABLE 参数
		// 整个缺席 → RETURNS TABLE 退化成 RETURNS SETOF record。
		if b, ok := f["proallargtypes"]; ok && len(b) > 0 {
			if all, valid := parseOidArrayDatum(b); valid && len(all) > 0 {
				row.ArgTypes = all
			} else {
				row.SignatureUnresolved = true
				warn("proallargtypes")
			}
		}
		if b, ok := f["proargnames"]; ok && len(b) > 0 {
			if names, ok := parseTextArrayStrict(datatype.VarlenaPayloadBytes(b)); ok {
				row.ArgNames = names
			} else {
				warn("proargnames")
			}
		}
		if !validProcArgumentLayout(&row) {
			row.SignatureUnresolved = true
			warn("参数数组长度或模式")
		}
		if b, ok := f["prosrc"]; ok {
			row.Body = datatype.DecodeVarlenaText(b)
		}
		// v1.0.63 第 4 轮（D-2）：probin（C 函数的共享库）
		row.ProBin = engine.FCstr(f, "probin")
		if b, ok := f["proconfig"]; ok && len(b) > 0 {
			// proconfig 是 text[]，必须严格解析，不能把截断值静默当成空配置。
			if config, ok := parseTextArrayStrict(datatype.VarlenaPayloadBytes(b)); ok {
				row.Config = config
			} else {
				warn("proconfig")
			}
		}
		if b, ok := f["proargdefaults"]; ok && len(b) > 0 {
			// proargdefaults 是 pg_node_tree List，不是 text[]；逐项保留表达式。
			sc.ensureNtMaps()
			defaults, valid := parseProcArgDefaults(b, sc.opMap, sc.procMap)
			if !valid {
				row.DefaultsUnresolved = true
				warn("proargdefaults")
			} else {
				row.ArgDefaults = defaults
			}
		}
		sc.ProcRows = append(sc.ProcRows, row)
	}
	sc.ProcRows, _ = orderProcRows(sc.ProcRows)
}

// CollectTriggers：pg_trigger（2620）
func (sc *SchemaCatalog) CollectTriggers() {
	p := engine.DetectSysFile(sc.dbDir, 2620, map[string]bool{"pg_trigger": true, "sys_trigger": true}, 0)
	if p == "" {
		return
	}
	cols := engine.NamedTableLayout(sc.dbDir, 2620, sc.version, sc.isKB)
	if len(cols) == 0 {
		return
	}
	for tup := range engine.IterSysTuples(p, sc.version, sc.isKB) {
		if !tup.IsLive() {
			continue
		}
		f, oid := engine.ParseNamedTuple(tup, cols, true, !sc.isKB)
		if oid == 0 {
			continue
		}
		// v1.0.63 第 4 轮（D-1）：扩展自带的触发器（及其函数）由 CREATE EXTENSION 重建
		if sc.extMember(catalog.ExtClassTrigger, oid) {
			continue
		}
		row := triggerRow{
			OID: oid, Name: engine.FCstr(f, "tgname"),
			TGType: engine.FU16(f, "tgtype"), Enabled: engine.FByte(f, "tgenabled"),
			Internal:     engine.FBool(f, "tgisinternal"),
			Constraint:   engine.FU32(f, "tgconstraint") != 0,
			Deferrable:   engine.FBool(f, "tgdeferrable"),
			InitDeferred: engine.FBool(f, "tginitdeferred"),
		}
		if row.Internal {
			continue
		}
		relOID := engine.FU32(f, "tgrelid")
		row.TableOID = relOID
		row.Schema, row.Table = sc.splitRelName(relOID)
		if row.Schema == "" {
			continue
		}
		row.ColNames = sc.colNameMap(relOID)
		fnOID := engine.FU32(f, "tgfoid")
		row.FuncSchema, row.Func = sc.splitProcName(fnOID)
		// v1.4.2（审计 P2-12）：补齐 tgargs / tgattr / 过渡表 / WHEN。
		if b, ok := f["tgargs"]; ok && len(b) > 0 {
			args, valid, why := parseTriggerArgs(b)
			if !valid {
				row.ArgsUnresolved = true
				row.ParseWarn = appendParseWarn(row.ParseWarn, why)
			} else {
				row.Args = args
			}
		}
		if row.TGType&0x0010 != 0 {
			if b, ok := f["tgattr"]; ok && len(b) > 0 {
				cols, valid := parseInt2VectorDatum(b)
				row.UpdateCols = cols
				if !valid || len(cols) == 0 {
					row.UpdateColsUnresolved = true
					row.ParseWarn = appendParseWarn(row.ParseWarn, "tgattr 无法解析，UPDATE OF 列未导出")
				}
			}
		}
		row.OldTable = engine.FCstr(f, "tgoldtable")
		row.NewTable = engine.FCstr(f, "tgnewtable")
		if b, ok := f["tgqual"]; ok && len(b) > 0 {
			row.HasWhen = true
			payload := datatype.VarlenaPayloadBytes(b)
			if len(payload) == 0 {
				row.ParseWarn = appendParseWarn(row.ParseWarn, "tgqual 无法解析，WHEN 条件未导出")
			} else {
				sc.ensureNtMaps()
				names := row.ColNames
				row.When = nt.DeparseTriggerNodeTree(charset.DecodeBytes(payload), sc.opMap, sc.procMap,
					func(varno, attno int) string {
						prefix := ""
						switch varno {
						case 1:
							prefix = "OLD"
						case 2:
							prefix = "NEW"
						default:
							return ""
						}
						name := names[attno]
						if name == "" {
							return ""
						}
						return prefix + "." + util.QuoteIdent(name)
					})
				if row.When == "" {
					row.ParseWarn = appendParseWarn(row.ParseWarn, "tgqual 无法解析，WHEN 条件未导出")
				}
			}
		}
		sc.TrigRows = append(sc.TrigRows, row)
	}
	sort.Slice(sc.TrigRows, func(i, j int) bool {
		if sc.TrigRows[i].Schema != sc.TrigRows[j].Schema {
			return sc.TrigRows[i].Schema < sc.TrigRows[j].Schema
		}
		return sc.TrigRows[i].Table < sc.TrigRows[j].Table
	})
}

// CollectConstraints：pg_constraint（2606）FK + CHECK
func (sc *SchemaCatalog) CollectConstraints() {
	p := engine.DetectSysFile(sc.dbDir, 2606, map[string]bool{"pg_constraint": true, "sys_constraint": true}, 0)
	if p == "" {
		integrity.AddSkip(integrity.SkipEntry{
			Table: "pg_catalog.pg_constraint", Reason: "sys_catalog_io_error",
			Detail: "pg_constraint/sys_constraint 不可用，外键与 CHECK 约束无法导出",
		})
		return
	}
	cols := engine.NamedTableLayout(sc.dbDir, 2606, sc.version, sc.isKB)
	if len(cols) == 0 {
		integrity.AddSkip(integrity.SkipEntry{
			Table: "pg_catalog.pg_constraint", Reason: "sys_catalog_io_error",
			Detail: "pg_constraint/sys_constraint 列布局不可用，外键与 CHECK 约束无法导出",
		})
		return
	}
	for tup := range engine.IterSysTuples(p, sc.version, sc.isKB) {
		if !tup.IsLive() {
			continue
		}
		// PG12+/V9 的 pg_constraint 无 oid 系统列 → 字段判据
		f, _ := engine.ParseNamedTuple(tup, cols, false, false)
		if len(f) == 0 {
			continue
		}
		typ := engine.FByte(f, "contype")
		if typ != 'f' && typ != 'c' {
			continue
		}
		// v1.4.0（六审 N2）：分区表的外键在 PG11+ 会被克隆到引用方的每个分区
		// （克隆行 conparentid 指向父 FK），CHECK 在父分区表上定义时也会克隆到
		// 子分区。克隆行重复输出会报同名约束冲突，且克隆 FK 的引用目标指向
		// 单个分区（语义错误）。只保留本地行（conparentid=0）。
		if engine.FU32(f, "conparentid") != 0 {
			continue
		}
		relOID := engine.FU32(f, "conrelid")
		schema, table := sc.splitRelName(relOID)
		if schema == "" {
			continue
		}
		row := constrRow{
			OID: 0, Schema: schema, Table: table, Name: engine.FCstr(f, "conname"),
			Type: typ, ConfRelID: engine.FU32(f, "confrelid"),
			UpdType: engine.FByte(f, "confupdtype"), DelType: engine.FByte(f, "confdeltype"),
			MatchType: engine.FByte(f, "confmatchtype"), NoInherit: engine.FBool(f, "connoinherit"),
			Defrable: engine.FBool(f, "condeferrable"), Deferred: engine.FBool(f, "condeferred"),
			Validated: engine.FBool(f, "convalidated"),
		}
		row.MatchUnresolved = row.MatchType != 's' && row.MatchType != 'f' && row.MatchType != 'p'
		if b, ok := f["conkey"]; ok {
			row.ConKey = ParseInt2Vector(datatype.VarlenaPayloadBytes(b))
		}
		if b, ok := f["confkey"]; ok {
			row.ConfKey = ParseInt2Vector(datatype.VarlenaPayloadBytes(b))
		}
		row.ColNames = sc.colNameMap(relOID)
		if typ == 'f' {
			if b, ok := f["confdelsetcols"]; ok && len(b) > 0 {
				var valid bool
				row.DelSetCols, valid = parseInt2ArrayDatum(b)
				row.DelSetColsUnresolved = !valid || len(row.DelSetCols) == 0
			}
			row.ConfColNames = sc.colNameMap(row.ConfRelID)
		} else if typ == 'c' {
			// v1.4.0（七审②）：full-schema 路径 CHECK 表达式离线反解——conbin 与
			// pg_attrdef.adbin 同为 nodeToString 文本，复用 nt.DeparseNodeTree
			// （与单表路径 catalog.go ckRows 同链路）。失败 Expr 留空，渲染层
			// 降级为注释占位（宁可少输出，不出错误 SQL）。opMap/procMap 只在
			// 真出现 CHECK 行时惰性构建一次。
			if b, ok := f["conbin"]; ok {
				sc.ensureNtMaps()
				row.Expr = deparseCheckExpr(datatype.VarlenaPayloadBytes(b), sc.opMap, sc.procMap, row.ColNames)
			}
		}
		sc.ConstrRows = append(sc.ConstrRows, row)
	}
	sort.Slice(sc.ConstrRows, func(i, j int) bool {
		if sc.ConstrRows[i].Schema != sc.ConstrRows[j].Schema {
			return sc.ConstrRows[i].Schema < sc.ConstrRows[j].Schema
		}
		if sc.ConstrRows[i].Table != sc.ConstrRows[j].Table {
			return sc.ConstrRows[i].Table < sc.ConstrRows[j].Table
		}
		return sc.ConstrRows[i].Name < sc.ConstrRows[j].Name
	})
}

// CollectViews：视图（relkind='v'）+ pg_depend 依赖清单
func (sc *SchemaCatalog) CollectViews() {
	for _, row := range sc.classMap {
		if row.RelKind != "v" && row.RelKind != "m" {
			continue
		}
		// v1.0.63 第 4 轮（D-1）：扩展自带的视图（pg_stat_statements 等）不导出
		if sc.extMember(catalog.ExtClassClass, row.OID) {
			continue
		}
		schema := sc.userSchema(row.RelNamespace)
		if schema == "" {
			continue
		}
		v := viewRow{OID: row.OID, Schema: schema, Name: row.RelName}
		sc.ViewRows = append(sc.ViewRows, v)
	}
	if len(sc.ViewRows) == 0 {
		return
	}
	// pg_depend(2608)：无 oid 系统列。视图依赖直连 pg_depend.classid=1259(pg_class)
	// 且 objid=视图OID 的行 → refobjid 即依赖对象（规避 pg_rewrite 无 oid 无法反查）。
	viewSet := map[uint32]bool{}
	for _, v := range sc.ViewRows {
		viewSet[v.OID] = true
	}
	if p := engine.DetectSysFile(sc.dbDir, 2608, map[string]bool{"pg_depend": true, "sys_depend": true}, 0); p != "" {
		for tup := range engine.IterSysTuples(p, sc.version, sc.isKB) {
			if !tup.IsLive() {
				continue
			}
			f, _ := engine.ParseNamedTuple(tup, []engine.NamedCol{
				{Name: "classid", AttNum: 1, ColLen: datatype.ColLen{AttLen: 4, IsVarlena: false, AttAlign: "i"}},
				{Name: "objid", AttNum: 2, ColLen: datatype.ColLen{AttLen: 4, IsVarlena: false, AttAlign: "i"}},
				{Name: "objsubid", AttNum: 3, ColLen: datatype.ColLen{AttLen: 4, IsVarlena: false, AttAlign: "i"}},
				{Name: "refclassid", AttNum: 4, ColLen: datatype.ColLen{AttLen: 4, IsVarlena: false, AttAlign: "i"}},
				{Name: "refobjid", AttNum: 5, ColLen: datatype.ColLen{AttLen: 4, IsVarlena: false, AttAlign: "i"}},
				{Name: "refobjsubid", AttNum: 6, ColLen: datatype.ColLen{AttLen: 4, IsVarlena: false, AttAlign: "i"}},
				{Name: "deptype", AttNum: 7, ColLen: datatype.ColLen{AttLen: 1, IsVarlena: false, AttAlign: "c"}},
			}, false, false)
			if len(f) == 0 || engine.FU32(f, "classid") != 1259 {
				continue
			}
			viewOID := engine.FU32(f, "objid")
			if !viewSet[viewOID] {
				continue
			}
			if engine.FU32(f, "refclassid") != 1259 {
				continue
			}
			depName := sc.relName(engine.FU32(f, "refobjid"))
			if depName == "" {
				continue
			}
			for i := range sc.ViewRows {
				if sc.ViewRows[i].OID == viewOID {
					sc.ViewRows[i].Deps = append(sc.ViewRows[i].Deps, depName)
					break
				}
			}
		}
	}
	sort.Slice(sc.ViewRows, func(i, j int) bool {
		if sc.ViewRows[i].Schema != sc.ViewRows[j].Schema {
			return sc.ViewRows[i].Schema < sc.ViewRows[j].Schema
		}
		return sc.ViewRows[i].Name < sc.ViewRows[j].Name
	})
	// 依赖去重排序
	for i := range sc.ViewRows {
		seen := map[string]bool{}
		var deps []string
		for _, d := range sc.ViewRows[i].Deps {
			if !seen[d] {
				seen[d] = true
				deps = append(deps, d)
			}
		}
		sort.Strings(deps)
		sc.ViewRows[i].Deps = deps
	}
}

// CollectSequences：收集库内全部序列（v1.0.63 N-2）。
// 走 catalog.CollectSequences（pg_class + pg_sequence + 序列关系 + pg_depend），
// 逐表 DDL 只会输出"被列引用"的序列，独立序列必须在这里兜住。
func (sc *SchemaCatalog) CollectSequences() {
	all := catalog.SortedSequences(catalog.CollectSequences(sc.dbDir, sc.version, sc.isKB))
	// v1.0.63 第 4 轮（D-1 延伸）：扩展自带的序列（金仓 sysmac/sys_hm 等）会随
	// CREATE EXTENSION 自动创建，且宿主 schema 在目标端可能尚不存在 →
	// 单独 CREATE SEQUENCE 会报 schema does not exist。一并跳过。
	if len(sc.extMembers) == 0 {
		sc.SeqRows = all
		return
	}
	for _, si := range all {
		if sc.extMember(catalog.ExtClassClass, si.OID) {
			continue
		}
		sc.SeqRows = append(sc.SeqRows, si)
	}
}

// splitRelName：按 OID 取 (schema, relname)
func (sc *SchemaCatalog) splitRelName(oid uint32) (string, string) {
	row, ok := sc.classMap[oid]
	if !ok {
		return "", ""
	}
	schema := sc.nsMap[row.RelNamespace]
	if schema == "" {
		schema = "public"
	}
	return schema, row.RelName
}

// splitProcName：按函数 OID 取真实 (schema, 函数名)。ProcRows 只含可导出函数，
// 扩展成员等被过滤的函数仍须通过独立 procNames 映射解析，避免退化成 public.oid_N。
func (sc *SchemaCatalog) splitProcName(oid uint32) (string, string) {
	for _, pr := range sc.ProcRows {
		if pr.OID == oid {
			return pr.Schema, pr.Name
		}
	}
	if name, ok := sc.procNames[oid]; ok {
		return name.Schema, name.Name
	}
	// 回退：函数名 = 无 schema 前缀（触发器中由调用方补 schema）
	return "public", fmt.Sprintf("oid_%d", oid)
}

// colNameMap：表 OID → attnum → 列名
func (sc *SchemaCatalog) colNameMap(relOID uint32) map[int]string {
	if cached, ok := sc.colNameCache[relOID]; ok {
		return cached
	}
	cols := engine.NamedTableLayout(sc.dbDir, relOID, sc.version, sc.isKB)
	out := map[int]string{}
	for _, c := range cols {
		out[c.AttNum] = c.Name
	}
	if sc.colNameCache == nil {
		sc.colNameCache = make(map[uint32]map[int]string)
	}
	sc.colNameCache[relOID] = out
	return out
}

// ---------- 输出 ----------

func (sc *SchemaCatalog) colNameMapForOID(relOID uint32, attno int32) string {
	if sc == nil || relOID == 0 {
		return ""
	}
	return sc.colNameMap(relOID)[int(attno)]
}

func appendParseWarn(warn, field string) string {
	if warn == "" {
		return "（" + field + "）"
	}
	return warn + "；" + field
}

func triggerArgsSQL(args []string) string {
	parts := make([]string, len(args))
	for i, a := range args {
		parts[i] = datatype.SQLStringLiteral(a)
	}
	return strings.Join(parts, ", ")
}

// sequenceOwnedBySQL 还原普通序列的 OWNED BY 依赖（IDENTITY 序列由建表语句负责）。
func (sc *SchemaCatalog) sequenceOwnedBySQL(si *catalog.SequenceInfo) string {
	if si == nil || !si.OwnedBy {
		return ""
	}
	name := util.QuoteIdent(si.Schema) + "." + util.QuoteIdent(si.Name)
	row := sc.classMap[si.OwnerRel]
	if row == nil || si.OwnerAtt <= 0 {
		return "-- 警告: 序列 " + name + " 的 OWNED BY 目标无法解析，属主依赖未导出"
	}
	col := si.OwnerCol
	if col == "" {
		col = sc.colNameMapForOID(si.OwnerRel, int32(si.OwnerAtt))
	}
	if col == "" {
		return fmt.Sprintf("-- 警告: 序列 %s 的 OWNED BY 列 attnum=%d 无法解析，属主依赖未导出", name, si.OwnerAtt)
	}
	owner := sc.relName(si.OwnerRel)
	if owner == "" {
		return "-- 警告: 序列 " + name + " 的 OWNED BY 表名无法解析，属主依赖未导出"
	}
	return "ALTER SEQUENCE " + name + " OWNED BY " + owner + "." + util.QuoteIdent(col) + ";"
}

// tgTiming：tgtype 时机
func tgTiming(t uint16) string {
	if t&0x0040 != 0 {
		return "INSTEAD OF"
	}
	if t&0x0002 != 0 {
		return "BEFORE"
	}
	return "AFTER"
}

// tgEvents：tgtype 事件（可组合）
func tgEvents(t uint16) string {
	var evs []string
	if t&0x0004 != 0 {
		evs = append(evs, "INSERT")
	}
	if t&0x0008 != 0 {
		evs = append(evs, "DELETE")
	}
	if t&0x0010 != 0 {
		evs = append(evs, "UPDATE")
	}
	if t&0x0020 != 0 {
		evs = append(evs, "TRUNCATE")
	}
	if len(evs) == 0 {
		evs = append(evs, "INSERT")
	}
	return strings.Join(evs, " OR ")
}

func quoteConstraintColumns(names map[int]string, attnums []int32) ([]string, bool) {
	cols := make([]string, 0, len(attnums))
	for _, attnum := range attnums {
		name := names[int(attnum)]
		if name == "" {
			return nil, false
		}
		cols = append(cols, util.QuoteIdent(name))
	}
	return cols, len(cols) > 0
}

func fkSetColumnsSQL(names map[int]string, attnums []int32, unresolved bool) (string, bool) {
	if unresolved {
		return "", false
	}
	if len(attnums) == 0 {
		return "", true
	}
	cols, ok := quoteConstraintColumns(names, attnums)
	if !ok {
		return "", false
	}
	return " (" + strings.Join(cols, ", ") + ")", true
}

func fkActionKnown(t byte) bool {
	switch t {
	case 'a', 'r', 'c', 'n', 'd':
		return true
	}
	return false
}

// fkAction：confupdtype/confdeltype 动作
func fkAction(t byte) string {
	switch t {
	case 'a':
		return "NO ACTION"
	case 'r':
		return "RESTRICT"
	case 'c':
		return "CASCADE"
	case 'n':
		return "SET NULL"
	case 'd':
		return "SET DEFAULT"
	}
	return "NO ACTION"
}

// GenFullSchemaDDL：生成完整 Schema DDL 文本（按 --schema-objects 过滤）
func GenFullSchemaDDL(sc *SchemaCatalog, filter map[string]bool) string {
	var sb strings.Builder
	w := func(s string) { sb.WriteString(s) }
	if len(filter) == 0 {
		filter = map[string]bool{"view": true, "function": true, "trigger": true, "constraint": true, "fk": true, "sequence": true}
	}
	// v1.0.63 第 4 轮（D-1）：扩展成员一律不导出，这里统一注明（与是否有函数无关，
	// 否则扩展全被过滤后使用者会以为是漏导）。
	// v1.0.64 修复（E-12）：仅在扩展成员过滤真正生效（pg_depend 读到，extMembers
	// 非空）时才打印"未导出"注记；pg_depend 缺失时成员仍在产物里，注记会误导使用者。
	if len(sc.extMembers) > 0 && len(sc.extNames) > 0 {
		w("--\n-- 扩展（pg_extension）\n--\n")
		w("-- 注: 扩展 " + strings.Join(sc.extNames, ", ") +
			" 的成员对象（函数/视图/触发器）未导出，请在目标端先执行 CREATE EXTENSION。\n\n")
	}
	// v1.0.63 修复（N-2）：序列段放最前面（无依赖），
	// 独立序列（无任何列 DEFAULT nextval 引用）只有这里会输出。
	if filter["sequence"] && len(sc.SeqRows) > 0 {
		w("--\n-- 序列（pg_class relkind='S' + pg_sequence，v1.0.63 起含独立序列与完整选项）\n--\n")
		w("-- 注意：本段必须在各表的建表 DDL 之后执行——IDENTITY 列的序列由 CREATE TABLE 创建，\n-- 此处只补 setval 同步当前值。\n")
		for _, si := range sc.SeqRows {
			if !si.HasAttrs {
				integrity.AddSkip(integrity.SkipEntry{
					Table: "sequence:" + si.QualifiedName(), Schema: si.Schema, RelKind: "S",
					Reason: "sys_catalog_io_error", Detail: si.Warn,
				})
				w(si.WarnSQL(util.QuoteIdent) + "\n")
			}
			if si.Internal {
				// IDENTITY 列的内部序列：随 CREATE TABLE ... GENERATED AS IDENTITY
				// 自动重建，单独 CREATE 会报 relation already exists；只补当前值。
				if s := si.SetvalSQL(util.QuoteIdent, datatype.SQLStringLiteral); s != "" {
					w("-- 序列 " + util.QuoteIdent(si.Schema) + "." + util.QuoteIdent(si.Name) +
						" 由 IDENTITY 列自动创建，仅同步当前值\n")
					w(s + "\n")
				}
				continue
			}
			w(si.CreateSQL(util.QuoteIdent) + "\n")
			if !si.HasAttrs {
				continue
			}
			if s := si.SetvalSQL(util.QuoteIdent, datatype.SQLStringLiteral); s != "" {
				w(s + "\n")
			}
			if si.OwnedBy {
				w(sc.sequenceOwnedBySQL(si) + "\n")
			}
			// v1.0.64 修复（E-8）：当前值读取失败时明示（表空间序列等），
			// 不再静默——回灌后从 START 重计数可能撞主键
			if ws := si.WarnSQL(util.QuoteIdent); ws != "" {
				w(ws + "\n")
			}
		}
		w("\n")
	}
	// 函数
	if filter["function"] && len(sc.ProcRows) > 0 {
		w("--\n-- 函数（pg_proc）\n--\n")
		var cycles []string
		sc.ProcRows, cycles = orderProcRows(sc.ProcRows)
		if len(cycles) > 0 {
			w(fmt.Sprintf("-- 警告: 函数依赖存在环（%s），相关函数已按名称稳定降级排列，请检查函数体引用。\n", strings.Join(cycles, ", ")))
		}
		for _, p := range sc.ProcRows {
			if p.SignatureUnresolved || !validProcArgumentLayout(&p) {
				w(fmt.Sprintf("-- 警告: 函数 %s.%s 的参数元数据截断、畸形或长度不一致，已省略 CREATE FUNCTION，请用 pg_get_functiondef 核对。\n\n",
					util.QuoteIdent(p.Schema), util.QuoteIdent(p.Name)))
				integrity.AddSkip(integrity.SkipEntry{
					Table: "function:" + p.Schema + "." + p.Name, Schema: p.Schema, RelKind: "f",
					Reason: "proc_signature_unresolved",
					Detail: "函数参数元数据无法完整解析或长度不一致，避免输出错误函数签名，CREATE FUNCTION 已省略",
				})
				continue
			}
			// v1.0.61 修复（P2-9）：聚合/窗口函数此前被当作普通函数输出
			//（CREATE FUNCTION 回灌后变成一个同名的普通 SQL 函数，行为完全不同），
			// 离线拿不到 pg_aggregate 的 transfn/finalfn，只能跳过并明示。
			if p.Kind == 'a' || p.Kind == 'w' {
				kindName := "聚合函数"
				if p.Kind == 'w' {
					kindName = "窗口函数"
				}
				w(fmt.Sprintf("-- 注: %s.%s 是%s（prokind=%c），需 pg_aggregate/pg_window 才能还原，本工具不导出\n\n",
					util.QuoteIdent(p.Schema), util.QuoteIdent(p.Name), kindName, p.Kind))
				integrity.AddSkip(integrity.SkipEntry{
					Table: "function:" + p.Schema + "." + p.Name, Schema: p.Schema, RelKind: "f",
					Reason: "proc_kind_unsupported",
					Detail: fmt.Sprintf("%s（prokind=%c）需 pg_aggregate/pg_window 才能还原，CREATE FUNCTION 已省略", kindName, p.Kind),
				})
				continue
			}
			args := make([]string, 0, len(p.ArgTypes))
			var tableCols []string
			hasOut, hasTable := false, false
			tableIdx := 0
			// 参数默认值对应末尾若干个输入参数（含 VARIADIC；proargmodes 缺省为 IN）。
			inputCount := 0
			for i := range p.ArgTypes {
				mode := byte('i')
				if i < len(p.ArgModes) {
					mode = p.ArgModes[i]
				}
				if mode == 'i' || mode == 'v' || mode == 0 {
					inputCount++
				}
			}
			defaultAt := -1
			if len(p.ArgDefaults) > 0 {
				defaultAt = inputCount - len(p.ArgDefaults)
			}
			inputIdx := -1
			for i, a := range p.ArgTypes {
				mode := byte('i')
				if i < len(p.ArgModes) {
					mode = p.ArgModes[i]
				}
				tn := procTypeName(sc, a)
				// v1.0.63 修复（A-1）：proargnames 与 ArgTypes 同序（含 OUT/TABLE）。
				// RETURNS TABLE 的列定义里列名是必填项；proargnames 该位为空
				// （未命名 TABLE 参数）时按 PG 自身约定回退 column1..N，
				// 否则整段 DDL 报 syntax error at or near ")"。
				argName := ""
				if i < len(p.ArgNames) {
					argName = strings.TrimSpace(p.ArgNames[i])
				}
				switch mode {
				case 'o':
					hasOut = true
					if argName != "" {
						args = append(args, "OUT "+util.QuoteIdent(argName)+" "+tn)
					} else {
						args = append(args, "OUT "+tn)
					}
				case 'b':
					hasOut = true
					if argName != "" {
						args = append(args, "INOUT "+util.QuoteIdent(argName)+" "+tn)
					} else {
						args = append(args, "INOUT "+tn)
					}
				case 'v':
					inputIdx++
					arg := "VARIADIC " + tn
					if argName != "" {
						arg = "VARIADIC " + util.QuoteIdent(argName) + " " + tn
					}
					if defaultAt >= 0 && inputIdx >= defaultAt && inputIdx-defaultAt < len(p.ArgDefaults) {
						arg += " DEFAULT " + p.ArgDefaults[inputIdx-defaultAt]
					}
					args = append(args, arg)
				case 't':
					// TABLE 模式：只出现在 RETURNS TABLE 列表里
					hasOut, hasTable = true, true
					tableIdx++
					if argName == "" {
						argName = fmt.Sprintf("column%d", tableIdx)
					}
					tableCols = append(tableCols, util.QuoteIdent(argName)+" "+tn)
				default:
					inputIdx++
					arg := tn
					if argName != "" {
						arg = util.QuoteIdent(argName) + " " + tn
					}
					if defaultAt >= 0 && inputIdx >= defaultAt && inputIdx-defaultAt < len(p.ArgDefaults) {
						arg += " DEFAULT " + p.ArgDefaults[inputIdx-defaultAt]
					}
					args = append(args, arg)
				}
			}
			if len(p.ArgDefaults) > inputCount {
				w(fmt.Sprintf("-- 警告: 函数 %s.%s 的 proargdefaults 多于输入参数，默认值未导出\n",
					util.QuoteIdent(p.Schema), util.QuoteIdent(p.Name)))
			}
			if p.ParseWarn != "" {
				w(fmt.Sprintf("-- 警告: 函数 %s.%s: %s\n", util.QuoteIdent(p.Schema), util.QuoteIdent(p.Name), p.ParseWarn))
			}
			ret := procTypeName(sc, p.RetType)
			lang := sc.langNames[p.Language]
			if lang == "" {
				lang = "sql"
			}
			q := dollarQuote(p.Body)
			var flags []string
			switch p.Volatile {
			case 'i':
				flags = append(flags, "IMMUTABLE")
			case 's':
				flags = append(flags, "STABLE")
			default:
				flags = append(flags, "VOLATILE")
			}
			if p.IsStrict {
				flags = append(flags, "STRICT")
			}
			if p.SecDef {
				flags = append(flags, "SECURITY DEFINER")
			}
			// 返回子句：TABLE > OUT 参数（此时不得写 RETURNS） > 普通/SETOF
			retClause := ""
			switch {
			case hasTable:
				retClause = " RETURNS TABLE (" + strings.Join(tableCols, ", ") + ")"
			case hasOut:
				// 有 OUT/INOUT 参数时 PG 禁止写 RETURNS，返回类型由 OUT 参数决定
			case p.Kind == 'p':
				// 存储过程没有返回值子句
			case p.RetSet:
				retClause = " RETURNS SETOF " + ret
			default:
				retClause = " RETURNS " + ret
			}
			// v1.0.61（P2-9）：存储过程用 CREATE PROCEDURE（此前统一 CREATE
			// FUNCTION，回灌报错或建出错误对象）；返回子句按 TABLE/OUT/SETOF 分流。
			kind := "FUNCTION"
			if p.Kind == 'p' {
				kind = "PROCEDURE"
			}
			// v1.0.63 第 4 轮（D-2）：C 函数的 AS 段必须是「'共享库', '符号名'」。
			asBody := procAsClause(lang, p.ProBin, p.Body, p.Name, q)
			// v1.4.2（审计 P2-12）：函数级 proconfig → SET 子句（位于 AS 之前）。
			var cfg []string
			configWarn := ""
			for _, c := range p.Config {
				k, v, ok := strings.Cut(c, "=")
				if !ok || k == "" {
					configWarn = appendParseWarn(configWarn, "proconfig 项缺少参数名，未导出")
					continue
				}
				cfg = append(cfg, "    SET "+util.QuoteIdent(k)+" TO "+nt.QuoteSQLLiteral(v))
			}
			if configWarn != "" {
				w(fmt.Sprintf("-- 警告: 函数 %s.%s: %s\n", util.QuoteIdent(p.Schema), util.QuoteIdent(p.Name), configWarn))
				integrity.AddSkip(integrity.SkipEntry{
					Table: "function:" + p.Schema + "." + p.Name, Schema: p.Schema, RelKind: "f",
					Reason: "proc_config_unresolved",
					Detail: "函数 proconfig 含无法解析的项，相关 SET 子句未导出",
				})
			}
			if p.DefaultsUnresolved {
				integrity.AddSkip(integrity.SkipEntry{
					Table:  "function:" + p.Schema + "." + p.Name,
					Schema: p.Schema, RelKind: "f",
					Reason: "proc_arg_default_unresolved",
					Detail: "函数参数默认值（proargdefaults）无法离线反解，DDL 已省略 DEFAULT，回灌后调用方需显式传参",
				})
			}
			stmt := fmt.Sprintf("CREATE OR REPLACE %s %s.%s(%s)%s\n    LANGUAGE %s\n    %s\n",
				kind, util.QuoteIdent(p.Schema), util.QuoteIdent(p.Name), strings.Join(args, ", "), retClause,
				util.QuoteIdent(lang), strings.Join(flags, " "))
			for _, line := range cfg {
				stmt += line + "\n"
			}
			w(stmt + "AS " + asBody + ";\n\n")
		}
	}
	// 触发器
	if filter["trigger"] && len(sc.TrigRows) > 0 {
		w("--\n-- 触发器（pg_trigger）\n--\n")
		for _, t := range sc.TrigRows {
			if t.ArgsUnresolved {
				w(fmt.Sprintf("-- 警告: 触发器 %s.%s 的 tgargs 外联、解压失败或截断，已省略 CREATE TRIGGER，请用 pg_get_triggerdef 核对。\n\n",
					util.QuoteIdent(t.Schema)+"."+util.QuoteIdent(t.Table), util.QuoteIdent(t.Name)))
				integrity.AddSkip(integrity.SkipEntry{
					Table: "trigger:" + t.Schema + "." + t.Table + "." + t.Name, Schema: t.Schema, RelKind: "g",
					Reason: "trigger_args_unresolved",
					Detail: "tgargs 无法完整还原，为避免改变触发器实参，CREATE TRIGGER 已省略",
				})
				continue
			}
			// v1.0.63 修复（B-12）：函数名一律加引号。旧实现在 schema=="public"
			// 时裸输出 t.Func，函数名含大写/特殊字符时 'MyTrig' 被解析器折成
			// mytrig → 回灌报 function mytrig() does not exist。
			fnTarget := util.QuoteIdent(t.Func)
			if t.FuncSchema != "" {
				fnTarget = util.QuoteIdent(t.FuncSchema) + "." + fnTarget
			}
			relQ := util.QuoteIdent(t.Schema) + "." + util.QuoteIdent(t.Table)
			events := tgEvents(t.TGType)
			updateUnresolved := false
			if t.TGType&0x0010 != 0 && len(t.UpdateCols) > 0 {
				cols := make([]string, 0, len(t.UpdateCols))
				for _, att := range t.UpdateCols {
					name := t.ColNames[int(att)]
					if name == "" {
						name = sc.colNameMapForOID(t.TableOID, att)
					}
					if name == "" {
						updateUnresolved = true
						continue
					}
					cols = append(cols, util.QuoteIdent(name))
				}
				if updateUnresolved {
					w(fmt.Sprintf("-- 注: 原触发器为 UPDATE OF（列 attnum: %v），部分列名无法解析，已按 UPDATE 输出（触发范围更宽）\n", t.UpdateCols))
					integrity.AddSkip(integrity.SkipEntry{
						Table: "trigger:" + t.Schema + "." + t.Table + "." + t.Name, Schema: t.Schema, RelKind: "g",
						Reason: "trigger_update_of_unresolved",
						Detail: "触发器 UPDATE OF 列清单（tgattr）未完整还原，DDL 按 UPDATE 输出，触发范围比源库更宽",
					})
				} else {
					events = strings.Replace(events, "UPDATE", "UPDATE OF "+strings.Join(cols, ", "), 1)
				}
			} else if t.UpdateColsUnresolved && t.TGType&0x0010 != 0 {
				updateUnresolved = true
				w("-- 注: 触发器 UPDATE OF 列清单（tgattr）无法解析，已按 UPDATE 输出（触发范围更宽）\n")
				integrity.AddSkip(integrity.SkipEntry{
					Table: "trigger:" + t.Schema + "." + t.Table + "." + t.Name, Schema: t.Schema, RelKind: "g",
					Reason: "trigger_update_of_unresolved",
					Detail: "触发器 UPDATE OF 列清单（tgattr）无法解析，DDL 按 UPDATE 输出，触发范围比源库更宽",
				})
			}
			referencing := ""
			if !t.Constraint {
				if t.OldTable != "" {
					referencing += " OLD TABLE AS " + util.QuoteIdent(t.OldTable)
				}
				if t.NewTable != "" {
					referencing += " NEW TABLE AS " + util.QuoteIdent(t.NewTable)
				}
				if referencing != "" {
					referencing = " REFERENCING" + referencing
				}
			}
			constraintClause := ""
			triggerKind := "CREATE TRIGGER"
			if t.Constraint {
				triggerKind = "CREATE CONSTRAINT TRIGGER"
				constraintClause = " NOT DEFERRABLE INITIALLY IMMEDIATE"
				if t.Deferrable {
					constraintClause = " DEFERRABLE"
					if t.InitDeferred {
						constraintClause += " INITIALLY DEFERRED"
					} else {
						constraintClause += " INITIALLY IMMEDIATE"
					}
				}
			}
			whenClause := ""
			if t.When != "" {
				whenClause = " WHEN (" + t.When + ")"
			}
			w(fmt.Sprintf("%s %s %s %s ON %s%s%s%s\n    FOR EACH %s EXECUTE FUNCTION %s(%s);\n",
				triggerKind, util.QuoteIdent(t.Name), tgTiming(t.TGType), events,
				relQ, constraintClause, referencing, whenClause,
				map[bool]string{true: "ROW", false: "STATEMENT"}[t.TGType&0x0001 != 0],
				fnTarget, triggerArgsSQL(t.Args)))
			switch t.Enabled {
			case 'O': // 默认 enabled
			case 'D':
				w(fmt.Sprintf("ALTER TABLE %s DISABLE TRIGGER %s;\n", relQ, util.QuoteIdent(t.Name)))
			case 'R':
				w(fmt.Sprintf("ALTER TABLE %s ENABLE REPLICA TRIGGER %s;\n", relQ, util.QuoteIdent(t.Name)))
			case 'A':
				w(fmt.Sprintf("ALTER TABLE %s ENABLE ALWAYS TRIGGER %s;\n", relQ, util.QuoteIdent(t.Name)))
			default:
				w(fmt.Sprintf("-- 警告: 触发器 %s 的 tgenabled=%d 无法识别，状态未导出\n", relQ, t.Enabled))
			}
			if t.HasWhen && t.When == "" {
				// 缺少 varno→OLD/NEW 列上下文或节点无法反解时，不猜测 WHEN 语义。
				w("-- 注: 该触发器带 WHEN 条件（tgqual），离线无法还原，请手工补 WHEN (...)\n")
				integrity.AddSkip(integrity.SkipEntry{
					Table: "trigger:" + t.Schema + "." + t.Table + "." + t.Name, Schema: t.Schema, RelKind: "g",
					Reason: "trigger_when_unresolved",
					Detail: "触发器 WHEN 条件（tgqual）无法离线反解，DDL 已省略 WHEN 子句，需人工补回",
				})
			}
			if t.ParseWarn != "" {
				w("-- 警告: 触发器 " + relQ + "." + util.QuoteIdent(t.Name) + ": " + t.ParseWarn + "\n")
			}
			w("\n")
		}
	}
	// 约束（FK + CHECK）
	if filter["constraint"] || filter["fk"] {
		w("--\n-- 约束（pg_constraint: 外键/CHECK）\n--\n")
		for _, c := range sc.ConstrRows {
			if c.Type == 'f' {
				cols, colsOK := quoteConstraintColumns(c.ColNames, c.ConKey)
				refCols, refColsOK := quoteConstraintColumns(c.ConfColNames, c.ConfKey)
				delSet, delOK := fkSetColumnsSQL(c.ColNames, c.DelSetCols, c.DelSetColsUnresolved)
				ref := sc.relName(c.ConfRelID)
				if !colsOK || !refColsOK || !delOK || ref == "" || c.MatchUnresolved || !fkActionKnown(c.UpdType) || !fkActionKnown(c.DelType) {
					w(fmt.Sprintf("-- 警告: 外键 %s.%s 的列、MATCH 或 SET 列子集无法完整解析，已省略 ADD CONSTRAINT，请用 pg_get_constraintdef 核对。\n\n",
						util.QuoteIdent(c.Schema)+"."+util.QuoteIdent(c.Table), util.QuoteIdent(c.Name)))
					integrity.AddSkip(integrity.SkipEntry{
						Table: "constraint:" + c.Schema + "." + c.Table + "." + c.Name, Schema: c.Schema, RelKind: "r",
						Reason: "fk_definition_unresolved",
						Detail: "外键列、MATCH 或 SET NULL/DEFAULT 列子集无法完整还原，为避免扩大引用范围或改变匹配语义，约束定义已省略",
					})
					continue
				}
				match := ""
				switch c.MatchType {
				case 'f':
					match = " MATCH FULL"
				case 'p':
					match = " MATCH PARTIAL"
				}
				act := ""
				if c.UpdType != 'a' {
					act += " ON UPDATE " + fkAction(c.UpdType)
				}
				if c.DelType != 'a' {
					act += " ON DELETE " + fkAction(c.DelType) + delSet
				}
				def := ""
				if c.Defrable {
					def = " DEFERRABLE"
					if c.Deferred {
						def += " INITIALLY DEFERRED"
					}
				}
				notVal := ""
				if !c.Validated {
					notVal = " NOT VALID"
				}
				w(fmt.Sprintf("ALTER TABLE ONLY %s\n    ADD CONSTRAINT %s FOREIGN KEY (%s) REFERENCES %s (%s)%s%s%s%s;\n\n",
					util.QuoteIdent(c.Schema)+"."+util.QuoteIdent(c.Table), util.QuoteIdent(c.Name),
					strings.Join(cols, ", "), ref, strings.Join(refCols, ", "), match, act, def, notVal))
			} else if c.Type == 'c' && filter["constraint"] {
				// v1.4.0（七审②）：CHECK 表达式反解成功 → ADD CONSTRAINT ... CHECK
				// 真实重建（与单表路径同能力）；失败才降级为注释占位。
				// NOT VALID 语义保留（!convalidated）。
				if c.Expr != "" {
					notVal := ""
					if c.NoInherit {
						notVal += " NO INHERIT"
					}
					if !c.Validated {
						notVal += " NOT VALID"
					}
					rel := util.QuoteIdent(c.Schema) + "." + util.QuoteIdent(c.Table)
					check := fmt.Sprintf("ALTER TABLE ONLY %s\n    ADD CONSTRAINT %s CHECK (%s)%s;",
						rel, util.QuoteIdent(c.Name), c.Expr, notVal)
					if sc.BatchMode {
						// v1.4.7 修复（B5-1）：固定 $pg2sql$ 标签与 CHECK 表达式/标识符
						// 文本冲突时（用户字面量里恰好含 $pg2sql$），DO 体会被提前
						// 截断——回灌报 unterminated quoted string（PG18 实测）。
						// 按内容选不与 body 冲突的标签。
						body := fmt.Sprintf("BEGIN\n    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = %s::regclass AND conname = %s) THEN\n        %s\n    END IF;\nEND",
							datatype.SQLStringLiteral(rel), datatype.SQLStringLiteral(c.Name), strings.ReplaceAll(check, "\n", "\n        "))
						tag := dollarQuote(body)
						w("DO " + tag + "\n" + body + "\n" + tag + ";\n\n")
					} else {
						w(check + "\n\n")
					}
				} else {
					// v1.0.65 修复（F8）：PG12+/V9 的 pg_constraint 无 oid 系统列，
					// 解析侧恒填 0——旧实现恒打印 "(oid 0)" 误导交付物。仅在有真实
					// OID（旧版本目录/外部构造）时打印。
					oidNote := ""
					if c.OID != 0 {
						oidNote = fmt.Sprintf(" (oid %d)", c.OID)
					}
					w(fmt.Sprintf("-- CHECK 约束 %s%s: 表达式无法离线反解，需人工补建（源库 pg_get_constraintdef 可查）。\n\n",
						util.QuoteIdent(c.Schema)+"."+util.QuoteIdent(c.Table)+"."+util.QuoteIdent(c.Name), oidNote))
					integrity.AddSkip(integrity.SkipEntry{
						Table: "constraint:" + c.Schema + "." + c.Table + "." + c.Name, Schema: c.Schema, RelKind: "r",
						Reason: "check_constraint_undecoded",
						Detail: "CHECK 表达式（conbin）无法离线反解，约束定义已省略，需人工补建",
					})
				}
			}
		}
	}
	// 视图（占位 + 依赖清单）
	if filter["view"] && len(sc.ViewRows) > 0 {
		w("--\n-- 视图（pg_class relkind='v'）：定义不可离线反编译，输出依赖清单\n--\n")
		for _, v := range sc.ViewRows {
			w(fmt.Sprintf("-- 视图 %s (oid %d)\n", util.QuoteIdent(v.Schema)+"."+util.QuoteIdent(v.Name), v.OID))
			if len(v.Deps) == 0 {
				w("--   依赖: （无/不可解析）\n")
			} else {
				w("--   依赖: " + strings.Join(v.Deps, ", ") + "\n")
			}
			w("-- 如需完整视图 DDL，请使用在线 pg_dump --schema-only\n\n")
		}
	}
	return sb.String()
}

// ParseSchemaObjectFilter：解析 --schema-objects 逗号列表（v1.0.56 P3-G10）
// 非法取值直接报错（旧版静默落空 → 输出仅剩头注释且 exit 0）
func ParseSchemaObjectFilter(s string, base map[string]bool) (map[string]bool, error) {
	known := map[string]bool{"view": true, "function": true, "trigger": true, "constraint": true, "fk": true, "sequence": true}
	out := base
	for _, k := range strings.Split(s, ",") {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if !known[k] {
			return nil, fmt.Errorf("--schema-objects 含非法取值 %q（合法值: view,function,trigger,constraint,fk,sequence）", k)
		}
		out[k] = true
	}
	return out, nil
}

// CreateSchemaStatements：为 schema 对象导出补 CREATE SCHEMA 头部（v1.2.17）。
//
// 与 app.generateDDL 的 schemaDDLPrefix 同一取舍：非默认 schema 一律先建，
// 用 IF NOT EXISTS 保证多段/多文件回灌可重复执行。覆盖序列/函数/触发器/
// 外键与 CHECK（表所在 schema）、以及触发器函数所在 schema。
func CreateSchemaStatements(sc *SchemaCatalog) string {
	need := map[string]bool{}
	add := func(n string) {
		// v1.2.18 修复（P2）：口径收敛到 IsBuiltinSchemaForCreate（精确名单）。
		// 旧实现用 `HasPrefix(n, "sys") || HasPrefix(n, "pg_")`，把用户自建的
		// syslog / system / sysutils / pg_mine 误判成系统 schema → 不建 →
		// 空库回灌报 schema does not exist。详见 builtin_schema.go 文件头。
		if IsBuiltinSchemaForCreate(n) {
			return
		}
		need[n] = true
	}
	for _, si := range sc.SeqRows {
		if si != nil {
			add(si.Schema)
		}
	}
	for _, p := range sc.ProcRows {
		add(p.Schema)
	}
	for _, t := range sc.TrigRows {
		add(t.Schema)
		add(t.FuncSchema)
	}
	for _, c := range sc.ConstrRows {
		add(c.Schema)
	}
	for _, v := range sc.ViewRows {
		add(v.Schema)
	}
	if len(need) == 0 {
		return ""
	}
	names := make([]string, 0, len(need))
	for n := range need {
		names = append(names, n)
	}
	sort.Strings(names)
	var sb strings.Builder
	sb.WriteString("--\n-- Schema（v1.2.17：非默认 schema 先建，空库回灌才能定位对象）\n--\n")
	for _, n := range names {
		sb.WriteString("CREATE SCHEMA IF NOT EXISTS " + util.QuoteIdent(n) + ";\n")
	}
	sb.WriteString("\n")
	return sb.String()
}
