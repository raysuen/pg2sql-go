package nt

// pg_node_tree 通用反解模块（v1.0.51，自 domain_check.go 泛化）
//
// PostgreSQL 目录中的表达式类对象（默认值/索引表达式/分区边界/视图/域 CHECK 等）
// 均以序列化解析树文本（pg_node_tree）存储。本文件提供与具体目录无关的通用层：
//
//	L0 解析器：ntParser / ntNode / ntVal —— {NODE :attr value :sub ({...})} 递归下降
//	L1 反解器：DeparseNodeTree / ntDeparse —— 节点 → SQL 表达式
//	L2 名字解析：buildOperatorMap（pg_operator 算符符号）+ 调用方传入 procMap（pg_proc）
//	L3 安全网：未知节点返回空串，调用方回退为人工提示注释，绝不输出错误 SQL
//
// VAR 语义由调用方通过 varAt 钩子决定：
//   - 域 CHECK 上下文：varAt=nil，VAR/COERCETODOMAINVALUE 统一渲染为 VALUE
//   - 表达式索引等上下文：varAt(attno) 返回限定列名；返回空串表示无法解析 → 整体不可还原
//
// 支持的节点：OPEXPR / SCALARARRAYOPEXPR(+ARRAYEXPR/ARRAY/常量数组) / FUNCEXPR / CONST /
// VAR / COERCETODOMAINVALUE / BOOLEXPR / NULLTEST / RELABELTYPE / COERCEVIAIO / FUNCCOERCE。
// 常量类型：bool/int2/int4/int8/float4/float8/numeric/text/varchar/bpchar/name/"char"/
// date/time/timestamp/timestamptz（时间类按 UTC 基准渲染，为已知限制）。

import (
	"encoding/hex"
	"fmt"
	"math"
	"pg2sql/internal/datatype"
	"strconv"
	"strings"
	"time"
)

// ---------- L2：算符映射 ----------

// OpInfo：算符符号与结合形式（oprkind：b=中缀 l=前缀 r=后缀）
type OpInfo struct {
	Name string
	Kind byte
	// v1.4.0（六审 N7）：operator 所属 schema（pg_operator.oprnamespace → nspname）。
	// pg_catalog 内建仍会带 pg_catalog 前缀；空 = 目录读不到（退裸名）。
	Schema string
}

// ---------- L0：节点树文本解析 ----------

type ntVal struct {
	node   *Node
	list   []*ntVal
	str    string // 标量（去引号、已解转义）
	isNode bool
	isList bool
}

type Node struct {
	Kind  string
	Attrs map[string]*ntVal
}

func (n *Node) s(name string) string {
	if n == nil {
		return ""
	}
	if v, ok := n.Attrs[name]; ok && !v.isNode && !v.isList {
		return v.str
	}
	return ""
}

func (n *Node) i(name string) int {
	s := n.s(name)
	if s == "" {
		return 0
	}
	v, err := strconv.Atoi(strings.TrimPrefix(s, "+"))
	if err != nil {
		return 0
	}
	return v
}

func (n *Node) sub(name string) *Node {
	if n == nil {
		return nil
	}
	if v, ok := n.Attrs[name]; ok && v.isNode {
		return v.node
	}
	return nil
}

func (n *Node) subs(name string) []*Node {
	if n == nil {
		return nil
	}
	if v, ok := n.Attrs[name]; ok && v.isList {
		out := make([]*Node, 0, len(v.list))
		for _, e := range v.list {
			if e.isNode {
				out = append(out, e.node)
			}
		}
		return out
	}
	return nil
}

type Parser struct {
	Src string
	pos int
	err bool
}

func (p *Parser) skipWS() {
	for p.pos < len(p.Src) && (p.Src[p.pos] == ' ' || p.Src[p.pos] == '\n' || p.Src[p.pos] == '\t') {
		p.pos++
	}
}

func (p *Parser) ParseNode() *Node {
	p.skipWS()
	if p.err || p.pos >= len(p.Src) || p.Src[p.pos] != '{' {
		p.err = true
		return nil
	}
	p.pos++
	p.skipWS()
	start := p.pos
	for p.pos < len(p.Src) && p.Src[p.pos] != ' ' && p.Src[p.pos] != '}' {
		p.pos++
	}
	n := &Node{Kind: p.Src[start:p.pos], Attrs: map[string]*ntVal{}}
	for {
		p.skipWS()
		if p.err || p.pos >= len(p.Src) {
			p.err = true
			return nil
		}
		if p.Src[p.pos] == '}' {
			p.pos++
			return n
		}
		if p.Src[p.pos] != ':' {
			// 容错：非属性 token（异常格式），跳过
			before := p.pos
			p.skipToken()
			// v1.0.56 修复（P3-G13）：skipToken 遇 ) } ( { 等终止字符时不前进，
			// 畸形输入下 continue 原地打转 → 无限循环挂死。未前进时强制消费 1 字符。
			if p.pos == before {
				p.pos++
			}
			continue
		}
		p.pos++
		start := p.pos
		for p.pos < len(p.Src) && p.Src[p.pos] != ' ' {
			p.pos++
		}
		attr := p.Src[start:p.pos]
		v := p.parseValue()
		if p.err {
			return nil
		}
		n.Attrs[attr] = v
	}
}

func (p *Parser) skipToken() {
	for p.pos < len(p.Src) && p.Src[p.pos] != ' ' && p.Src[p.pos] != ')' &&
		p.Src[p.pos] != '}' && p.Src[p.pos] != '(' && p.Src[p.pos] != '{' {
		p.pos++
	}
}

func (p *Parser) parseValue() *ntVal {
	p.skipWS()
	if p.err || p.pos >= len(p.Src) {
		p.err = true
		return nil
	}
	switch p.Src[p.pos] {
	case '{':
		n := p.ParseNode()
		if p.err {
			return nil
		}
		return &ntVal{node: n, isNode: true}
	case '(':
		p.pos++
		list := []*ntVal{}
		for {
			p.skipWS()
			if p.err || p.pos >= len(p.Src) {
				p.err = true
				return nil
			}
			if p.Src[p.pos] == ')' {
				p.pos++
				break
			}
			if p.Src[p.pos] == '(' {
				// 嵌套裸列表（少见）→ 原样捕获
				depth := 0
				start := p.pos
				for p.pos < len(p.Src) {
					if p.Src[p.pos] == '(' {
						depth++
					} else if p.Src[p.pos] == ')' {
						depth--
						if depth == 0 {
							p.pos++
							break
						}
					}
					p.pos++
				}
				list = append(list, &ntVal{str: p.Src[start:p.pos]})
				continue
			}
			before := p.pos
			v := p.parseValue()
			if p.err {
				return nil
			}
			// v1.0.59 修复（P0-1）：列表元素遇到 '}' 等终止字符时 parseValue 的
			// skipToken 不前进且不置 err → 外层 for 原地追加空元素无限循环挂死。
			// 与 ParseNode 属性循环 / DeparseNodeTreeList 的 P3-G13 兜底统一：
			// 无进展即置 err 终止（畸形 pg_node_tree 直接判不可还原）。
			if p.pos == before {
				p.err = true
				return nil
			}
			list = append(list, v)
		}
		return &ntVal{list: list, isList: true}
	case '<':
		if p.pos+1 < len(p.Src) && p.Src[p.pos+1] == '>' {
			p.pos += 2
			return &ntVal{str: ""}
		}
		p.err = true
		return nil
	case '"':
		p.pos++
		var sb strings.Builder
		closed := false
		for p.pos < len(p.Src) {
			c := p.Src[p.pos]
			if c == '\\' && p.pos+1 < len(p.Src) {
				sb.WriteByte(p.Src[p.pos+1])
				p.pos += 2
				continue
			}
			if c == '"' {
				p.pos++
				closed = true
				break
			}
			sb.WriteByte(c)
			p.pos++
		}
		if !closed {
			p.err = true
			return nil
		}
		return &ntVal{str: sb.String()}
	default:
		start := p.pos
		p.skipToken()
		tok := p.Src[start:p.pos]
		// constvalue 的 "<len> [ b b ... ]" 形式：裸 token 后跟 [...] 字节列表，
		// 一并吞入（节点树中裸 token 后紧跟 '[' 仅此一处）
		save := p.pos
		p.skipWS()
		if p.pos < len(p.Src) && p.Src[p.pos] == '[' {
			depth := 0
			for p.pos < len(p.Src) {
				if p.Src[p.pos] == '[' {
					depth++
				} else if p.Src[p.pos] == ']' {
					depth--
					if depth == 0 {
						p.pos++
						break
					}
				}
				p.pos++
			}
			tok = p.Src[start:p.pos]
		} else {
			p.pos = save
		}
		return &ntVal{str: tok}
	}
}

// ---------- L1：反解 ----------

// parseSingleNode 要求输入恰好包含一个完整节点，拒绝截断及任何尾随非空白内容。
func parseSingleNode(s string) (*Node, bool) {
	p := &Parser{Src: s}
	n := p.ParseNode()
	p.skipWS()
	if p.err || n == nil || p.pos != len(p.Src) {
		return nil, false
	}
	return n, true
}

// IsPureNextvalExpr：节点树是否是**纯** nextval('seq') 默认值表达式（允许外层
// 强转包装）。供 catalog 判定能否走 colSeq 正则路径提取序列 oid。
//
// v1.4.4（八审 P1·Docker 实库）：PG18 中 nextval=1574 返回 int8，赋给 int4 列时
// 连**纯** nextval 也被包进根 FUNCEXPR(funcid 480=int4(int8) 隐式强转,
// funcformat 2)，内层才是 nextval。而 `nextval('s')+1` 的根同样是 480，内层却是
// OPEXPR。旧 `contains funcid 480` 守卫对两者都命中 → +1 被静默截断成纯 nextval。
//
// 判据：剥掉强转包装（funcformat != COERCE_EXPLICIT_CALL(0) 且单参的 FUNCEXPR），
// 核心必须是 nextval（procMap 判名；缺该 oid 时按单 regclass 常量参数结构兜底），
// 且唯一参数是 regclass 常量（consttype 2205）。复合表达式（OPEXPR / 嵌套其它
// 函数）一律 false，落入完整反解 / 人工提示，绝不静默截断。
func IsPureNextvalExpr(s string, procMap map[uint32]string) bool {
	n, ok := parseSingleNode(s)
	if !ok {
		return false
	}
	for n != nil && n.Kind == "FUNCEXPR" && n.i("funcformat") != 0 {
		args := n.subs("args")
		if len(args) != 1 {
			return false
		}
		n = args[0]
	}
	if n == nil || n.Kind != "FUNCEXPR" {
		return false
	}
	if name, ok := procMap[uint32(n.i("funcid"))]; ok && name != "nextval" {
		return false
	}
	args := n.subs("args")
	if len(args) != 1 {
		return false
	}
	a := args[0]
	return a.Kind == "CONST" && a.i("consttype") == 2205 && a.s("constisnull") != "true"
}

// DeparseNodeTree：pg_node_tree 文本 → SQL 表达式；失败返回空串。
// varAt 语义见文件头注释；nil 时 VAR 渲染为 VALUE（域上下文）。
func DeparseNodeTree(s string, opMap map[uint32]OpInfo, procMap map[uint32]string, varAt func(int) string) string {
	n, ok := parseSingleNode(s)
	if !ok {
		return ""
	}
	expr := DeparseNode(n, opMap, procMap, varAt)
	if strings.TrimSpace(expr) == "" {
		return ""
	}
	return expr
}

// DeparseTriggerNodeTree 反解触发器 WHEN，并保留 VAR 的 varno 以区分 OLD/NEW。
// 调用方必须为每个行引用提供可定位的限定列名；无法定位时返回空串，由调用方披露降级。
func DeparseTriggerNodeTree(s string, opMap map[uint32]OpInfo, procMap map[uint32]string, varAt func(varno, attno int) string) string {
	n, ok := parseSingleNode(s)
	if !ok {
		return ""
	}
	expr := deparseNode(n, opMap, procMap, func(v *Node) string {
		if varAt == nil {
			return ""
		}
		return varAt(v.i("varno"), v.i("varattno"))
	})
	if strings.TrimSpace(expr) == "" {
		return ""
	}
	return expr
}

// DeparseNodeTreeList：pg_node_tree List（indexprs 等表达式列表）→ 逐项反解。
// 兼容两种序列化形态：PG13+ 的 `{NODE} {NODE} ...` 与旧格式的 `({NODE} {NODE})`。
// 任一项反解失败整体返回 nil（调用方回退人工提示）。
func DeparseNodeTreeList(s string, opMap map[uint32]OpInfo, procMap map[uint32]string, varAt func(int) string) []string {
	p := &Parser{Src: s}
	var out []string
	wrapped := false
	closed := !wrapped
	p.skipWS()
	if p.pos < len(p.Src) && p.Src[p.pos] == '(' { // 旧格式外层列表括号
		wrapped = true
		closed = false
		p.pos++
	}
	for {
		p.skipWS()
		if p.err || p.pos >= len(p.Src) {
			break
		}
		if wrapped && p.Src[p.pos] == ')' {
			p.pos++
			p.skipWS()
			if p.pos != len(p.Src) {
				return nil
			}
			closed = true
			break
		}
		if p.Src[p.pos] != '{' {
			return nil
		}
		n := p.ParseNode()
		if p.err || n == nil {
			return nil
		}
		d := DeparseNode(n, opMap, procMap, varAt)
		if d == "" {
			return nil
		}
		out = append(out, d)
	}
	if p.err || !closed || len(out) == 0 {
		return nil
	}
	return out
}

// NodeTreeFunctionIDs 提取节点树（含 List）中已知的 FUNCEXPR 依赖。
// 输入畸形时返回 nil，调用方不得把部分结果当作完整依赖图。
func NodeTreeFunctionIDs(s string) []uint32 {
	p := &Parser{Src: s}
	var nodes []*Node
	depth := 0
	for {
		p.skipWS()
		if p.err || p.pos >= len(p.Src) {
			break
		}
		switch p.Src[p.pos] {
		case '(':
			depth++
			p.pos++
		case ')':
			if depth == 0 {
				return nil
			}
			depth--
			p.pos++
		case '{':
			n := p.ParseNode()
			if p.err || n == nil {
				return nil
			}
			nodes = append(nodes, n)
		default:
			return nil
		}
	}
	if p.err || depth != 0 || len(nodes) == 0 {
		return nil
	}
	seen := map[uint32]bool{}
	var ids []uint32
	var walk func(*ntVal)
	walk = func(v *ntVal) {
		if v == nil {
			return
		}
		if v.isNode {
			if v.node.Kind == "FUNCEXPR" {
				if id := uint32(v.node.i("funcid")); id != 0 && !seen[id] {
					seen[id] = true
					ids = append(ids, id)
				}
			}
			for _, a := range v.node.Attrs {
				walk(a)
			}
		}
		if v.isList {
			for _, e := range v.list {
				walk(e)
			}
		}
	}
	for _, n := range nodes {
		walk(&ntVal{node: n, isNode: true})
	}
	return ids
}

// ntBuiltinCastTypes：单参数同名转型函数（如 numeric(integer)）→ CAST 形式
var ntBuiltinCastTypes = map[string]bool{
	"bool": true, "bytea": true, "char": true, "name": true, "int8": true,
	"int2": true, "int4": true, "text": true, "oid": true, "float4": true,
	"float8": true, "numeric": true, "date": true, "time": true,
	"timestamp": true, "timestamptz": true, "interval": true, "varchar": true,
	"bpchar": true, "uuid": true, "json": true, "jsonb": true, "money": true,
	"regclass": true, "xml": true, "macaddr": true, "inet": true, "cidr": true,
}

// ntIOCastTypeNames：COERCEVIAIO 可安全还原的内置标量类型。
// 与 RELABELTYPE 不同，IO 转型会改变值的表示（如 int4::text），不能透传。
// 这里沿用 format_type 的常用 SQL 名称；数组、域及未知 OID 不猜测，直接失败关闭。
var ntIOCastTypeNames = map[uint32]string{
	16: "boolean", 17: "bytea", 18: QuoteSQLIdent("char"), 19: "name",
	20: "bigint", 21: "smallint", 23: "integer", 25: "text", 26: "oid",
	114: "json", 142: "xml", 650: "cidr", 700: "real", 701: "double precision",
	774: "macaddr8", 790: "money", 829: "macaddr", 869: "inet",
	1042: "character", 1043: "character varying",
	1082: "date", 1083: "time without time zone",
	1114: "timestamp without time zone", 1184: "timestamp with time zone",
	1186: "interval", 1266: "time with time zone",
	1560: "bit", 1562: "bit varying", 1700: "numeric", 2950: "uuid", 3802: "jsonb",
	24: "regproc", 2202: "regprocedure", 2203: "regoper", 2204: "regoperator",
	2205: "regclass", 2206: "regtype", 3734: "regconfig", 3769: "regdictionary",
	4089: "regnamespace", 4096: "regrole", 4191: "regcollation",
}

// ---------- v1.4.2（审计 P1-4）：算符优先级与结合性 ----------
//
// 旧实现把二元表达式直接拼成 `l op r`，子表达式的括号信息在反解时丢失：
// `(a + b) * c` → `a + b * c`、`a - (b - c)` → `a - b - c`。反解本身不报错，
// 但默认值/CHECK/索引/分区谓词的语义已被静默改写。这里按 PostgreSQL 优先级
// 决定何时必须给子表达式补括号，能证明可省略时保持原有简洁输出。
const (
	ntPrecOr    = 1
	ntPrecAnd   = 2
	ntPrecNot   = 3
	ntPrecIs    = 4
	ntPrecCmp   = 5
	ntPrecLike  = 6
	ntPrecOther = 7 // PostgreSQL 的 "any other operator"
	ntPrecAdd   = 8
	ntPrecMul   = 9
	// v1.4.4（八审 P2）：PG 一元 +/- 弱于 ^、强于 * /（-2^2 = -(2^2) = -4）。
	// 旧实现把一元算符置为最高优先级（高于 ^），导致 (-x)^2 反解成 -x^2 语义翻转。
	ntPrecUnary = 10
	ntPrecExp   = 11
	ntPrecAtom  = 12
)

// ntIsCustomOperator：只有非系统 schema 的算符需要 OPERATOR(schema.op) 语法。
func ntIsCustomOperator(oi OpInfo) bool {
	return oi.Schema != "" && !systemSchemaNames[oi.Schema]
}

// ntOperatorSQL 保留自定义算符所属 schema，避免 search_path 中的同名算符截获。
func ntOperatorSQL(oi OpInfo) string {
	if ntIsCustomOperator(oi) {
		return "OPERATOR(" + QuoteSQLIdent(oi.Schema) + "." + oi.Name + ")"
	}
	return oi.Name
}

// ntOpPrec：内建二元算符的 PostgreSQL 优先级（值越大结合越紧）。
func ntOpPrec(name string) int {
	switch name {
	case "+", "-":
		return ntPrecAdd
	case "*", "/", "%":
		return ntPrecMul
	case "^":
		return ntPrecExp
	case "=", "<>", "!=", "<", ">", "<=", ">=":
		return ntPrecCmp
	case "~~", "!~~", "~~*", "!~~*": // LIKE / ILIKE
		return ntPrecLike
	default:
		return ntPrecOther
	}
}

// ntOperatorPrec：自定义 schema 算符即使符号与内建相同，也只能按通用优先级处理。
func ntOperatorPrec(oi OpInfo) int {
	if ntIsCustomOperator(oi) {
		return ntPrecOther
	}
	return ntOpPrec(oi.Name)
}

// ntNodePrec：子节点作为算符操作数时的优先级；原子节点取最高。
func ntNodePrec(n *Node, opMap map[uint32]OpInfo) int {
	if n == nil {
		return ntPrecAtom
	}
	switch n.Kind {
	case "OPEXPR":
		oi, ok := opMap[uint32(n.i("opno"))]
		if !ok || oi.Name == "" {
			return ntPrecAtom
		}
		if oi.Kind == 'b' {
			return ntOperatorPrec(oi)
		}
		// v1.4.4（八审 P2）：自定义前缀/后缀算符按 PG "any other operator" 通用
		// 优先级（低于 * /），不能与内建一元 +/- 同级，否则 (|/ x)*y 反解成 |/ (x*y)。
		if ntIsCustomOperator(oi) {
			return ntPrecOther
		}
		return ntPrecUnary
	case "BOOLEXPR":
		switch n.s("boolop") {
		case "and", "0":
			return ntPrecAnd
		case "or", "1":
			return ntPrecOr
		case "not", "2":
			return ntPrecNot
		}
		return ntPrecAtom
	case "NULLTEST":
		return ntPrecIs
	case "SCALARARRAYOPEXPR":
		return ntPrecCmp
	}
	return ntPrecAtom
}

// ntTypmodCastTypes：带 typmod 强转函数的类型名。
//
// v1.2.14 修复：PG 对"unknown 字面量 → 带 typmod 的类型"的强转，adbin 里不是
// 裸 CONST，而是同名函数调用，形如
//
//	varchar / bpchar / bit / varbit：T(value, typmod, isExplicit)   —— 三参
//	numeric                        ：T(value, typmod)               —— 两参
//	timestamp / time / interval 等 ：T(value, typmod)               —— 两参
//
// 旧代码只处理"单参转型"（len(parts)==1 → CAST(x AS T)），三参形态直接掉进
// 通用 name(a, b, c) 分支，产出非法 SQL：
//
//	ALTER COLUMN "v" SET DEFAULT varchar('dflt', 14, FALSE);   -- 语法错误
//	ALTER COLUMN "b" SET DEFAULT bpchar('ab', 8, FALSE);       -- 语法错误
//	ALTER COLUMN "n" SET DEFAULT numeric(1.5, 393222);         -- 语法错误
//
// 该缺陷在 PG 17.6 原生、金仓 pg/mysql/oracle 三种兼容模式下**均可复现**，
// 与兼容模式无关，属通用反解缺陷。此处按 typmod 规则还原为合法 CAST。
var ntTypmodCastTypes = map[string]bool{
	"varchar": true, "bpchar": true, "char": true, "bit": true, "varbit": true,
	"numeric": true, "time": true, "timetz": true, "timestamp": true,
	"timestamptz": true, "interval": true,
}

// ntTypmodCastSpec 把 typmod 强转函数调用还原为 CAST 表达式。
//
// parts[0] 为值表达式，parts[1] 为 typmod（整数常量），parts[2]（可选）为
// isExplicit 布尔常量。无法确认形态时返回 ok=false，交由调用方走通用分支/
// 安全网（L3：宁可少输出，不出错误 SQL）。
func ntTypmodCastSpec(name string, parts []string) (string, bool) {
	if !ntTypmodCastTypes[name] || len(parts) < 2 || len(parts) > 3 {
		return "", false
	}
	if len(parts) == 3 {
		// 第三参必须是布尔常量标记，否则可能是普通三参函数，不能误判
		if parts[2] != "TRUE" && parts[2] != "FALSE" &&
			parts[2] != "true" && parts[2] != "false" {
			return "", false
		}
	}
	typmod, err := strconv.Atoi(parts[1])
	if err != nil || typmod < -1 {
		return "", false
	}
	inner := parts[0]
	plainCast := "CAST(" + inner + " AS " + name + ")"
	if typmod == -1 {
		return plainCast, true
	}
	switch name {
	case "varchar", "bpchar", "char":
		// PG：varchar(n)/bpchar(n) 的 typmod = n + VARHDRSZ(4)
		n := typmod - 4
		if n <= 0 {
			return plainCast, true
		}
		return fmt.Sprintf("CAST(%s AS %s(%d))", inner, name, n), true
	case "bit", "varbit":
		// v1.4.7 修复（B3-3）：bit/varbit 的 typmod 就是位数 n（无 VARHDRSZ 偏移）。
		// 旧实现落到下方兜底丢 typmod，bit(5)→bit 重新解析为 bit(1)，表达式
		// 值被静默截断（DEFAULT 场景列 typmod 兜底，但索引表达式/约束没有）。
		if typmod <= 0 {
			return plainCast, true
		}
		return fmt.Sprintf("CAST(%s AS %s(%d))", inner, name, typmod), true
	case "numeric":
		// PG12+：precision = (typmod-4) >> 16，scale = (typmod-4) & 0x7ff 带符号扩展
		raw := typmod - 4
		p := raw >> 16
		s := raw & 0x7ff
		if s >= 0x400 {
			s -= 0x800
		}
		if p <= 0 || s < 0 {
			// 负标度（PG15+）等少见形态：退化为不带修饰的 CAST，避免目标端版本不支持
			return plainCast, true
		}
		if s == 0 {
			return fmt.Sprintf("CAST(%s AS numeric(%d))", inner, p), true
		}
		return fmt.Sprintf("CAST(%s AS numeric(%d,%d))", inner, p, s), true
	}
	// timestamp/time/interval/bit 等 typmod 语义各异，只保留类型本身；
	// 默认值都是字面量，字面量自身精度已由服务端定型，丢 typmod 不改变取值。
	return plainCast, true
}

// ntVarResolver 保留 VAR 节点的 varno/varattno 上下文；普通表达式仍使用 attno 钩子。
type ntVarResolver func(*Node) string

func DeparseNode(n *Node, opMap map[uint32]OpInfo, procMap map[uint32]string, varAt func(int) string) string {
	return deparseNode(n, opMap, procMap, func(v *Node) string {
		if varAt != nil {
			return varAt(v.i("varattno"))
		}
		return "VALUE"
	})
}

func deparseNode(n *Node, opMap map[uint32]OpInfo, procMap map[uint32]string, varAt ntVarResolver) string {
	if n == nil {
		return ""
	}
	switch n.Kind {
	case "VAR":
		if varAt != nil {
			// 表达式上下文：解析失败整体不可还原
			return varAt(n)
		}
		return "VALUE" // 域上下文：VAR 即域值

	case "COERCETODOMAINVALUE":
		return "VALUE"

	case "OPEXPR":
		args := n.subs("args")
		oi, ok := opMap[uint32(n.i("opno"))]
		if !ok || oi.Name == "" {
			return ""
		}
		if oi.Kind == 'b' && len(args) == 2 {
			l, r := deparseNode(args[0], opMap, procMap, varAt), deparseNode(args[1], opMap, procMap, varAt)
			if l == "" || r == "" {
				return ""
			}
			// v1.4.2（审计 P1-4）：按优先级/结合性补括号，避免静默改变语义。
			// PostgreSQL 的 ^ 是左结合；自定义 schema 算符统一按 "any other operator"
			// 的通用优先级处理，不能仅凭符号猜成内建优先级。
			pp := ntOperatorPrec(oi)
			lp, rp := ntNodePrec(args[0], opMap), ntNodePrec(args[1], opMap)
			if lp < pp {
				l = "(" + l + ")"
			}
			if rp <= pp {
				r = "(" + r + ")"
			}
			return l + " " + ntOperatorSQL(oi) + " " + r
		}
		if len(args) == 1 {
			a := deparseNode(args[0], opMap, procMap, varAt)
			if a == "" {
				return ""
			}
			if oi.Kind == 'l' { // 前缀
				if ntIsCustomOperator(oi) && args[0] != nil &&
					(args[0].Kind == "OPEXPR" || args[0].Kind == "BOOLEXPR" || args[0].Kind == "SCALARARRAYOPEXPR") {
					a = "(" + a + ")"
				} else if ntNodePrec(args[0], opMap) < ntPrecUnary {
					a = "(" + a + ")"
				}
				return ntOperatorSQL(oi) + " " + a
			}
			if oi.Kind == 'r' { // 后缀
				if ntIsCustomOperator(oi) && args[0] != nil &&
					(args[0].Kind == "OPEXPR" || args[0].Kind == "BOOLEXPR" || args[0].Kind == "SCALARARRAYOPEXPR") {
					a = "(" + a + ")"
				} else if ntNodePrec(args[0], opMap) < ntPrecUnary {
					a = "(" + a + ")"
				}
				return a + " " + ntOperatorSQL(oi)
			}
			return ntOperatorSQL(oi) + "(" + a + ")"
		}
		return ""

	case "SCALARARRAYOPEXPR":
		args := n.subs("args")
		if len(args) != 2 {
			return ""
		}
		lhs := deparseNode(args[0], opMap, procMap, varAt)
		if lhs == "" {
			return ""
		}
		// v1.4.4（八审 P2）：左操作数若是低优先级表达式（NOT/AND/OR/IS NULL/比较），
		// 裸拼 `NOT f IN (...)` 会被重解析成 NOT(f IN ...)，布尔真值翻转。
		// 非原子左操作数一律补括号（多余括号无害）。
		if ntNodePrec(args[0], opMap) < ntPrecAtom {
			lhs = "(" + lhs + ")"
		}
		elems := ntArrayElemsNode(args[1], opMap, procMap, varAt)
		if len(elems) == 0 {
			return ""
		}
		op := opMap[uint32(n.i("opno"))]
		if op.Name == "" {
			return ""
		}
		useOr := n.s("useOr") == "true"
		list := strings.Join(elems, ", ")
		opName := ntOperatorSQL(op)
		// 只有内建比较算符才能等价改写为 IN/NOT IN；自定义算符即使符号相同，
		// 其语义也不一定等同于集合成员判断。
		builtinCompare := !ntIsCustomOperator(op)
		switch {
		case builtinCompare && op.Name == "=" && useOr:
			return lhs + " IN (" + list + ")"
		case builtinCompare && op.Name == "<>" && !useOr:
			return lhs + " NOT IN (" + list + ")"
		case useOr:
			return lhs + " " + opName + " ANY (ARRAY[" + list + "])"
		default:
			return lhs + " " + opName + " ALL (ARRAY[" + list + "])"
		}

	case "FUNCEXPR":
		fid := uint32(n.i("funcid"))
		name := procMap[fid]
		args := n.subs("args")
		if name == "" {
			return ""
		}
		var parts []string
		for _, a := range args {
			d := deparseNode(a, opMap, procMap, varAt)
			if d == "" {
				return ""
			}
			parts = append(parts, d)
		}
		// v1.4.2 修复（审计 P1-5）：
		//   ① 单参 cast 重写必须先过系统函数门控——否则用户函数 myschema.numeric(x)
		//      会被静默改写成 x（函数调用消失）；分区表达式反解时 namespace 映射
		//      尚未注入更容易误判。
		//   ② 不再「数字字面量 + 数值族 cast → 直接透传」。`1::float8 / 2::float8`
		//      被改写成 `1 / 2` 会从浮点除法变成整数除法，静默改变结果。
		// namespace 状态只取一次，保证系统门控与用户函数限定名使用同一份映射。
		ns := getProcNamespaceState(fid)
		systemProc := !ns.injected || (ns.known && systemSchemaNames[ns.schema])
		if len(parts) == 1 && ntBuiltinCastTypes[name] && systemProc {
			typeName := name
			// v1.4.4（八审 P2）：OID18 "char" 是带引号的单字节类型，裸 char 关键字
			// 绑到 bpchar(1)，DEFAULT 65::"char" 会被改写成错误类型。
			if name == "char" {
				typeName = `"char"`
			}
			return "CAST(" + parts[0] + " AS " + typeName + ")"
		}
		// v1.2.14：typmod 强转（T(value, typmod[, isExplicit])）不是普通函数调用，
		// 直接按 name(a, b, c) 渲染会得到非法 SQL，见 ntTypmodCastTypes 注释。
		// v1.2.18：再加一条 schema 门控 —— procMap 只有函数名、没有 namespace，
		// 用户自定义的 myschema.numeric(x, 2) 会被误当内置 typmod 强转渲染成
		// CAST(x AS numeric)，把函数调用悄悄变成类型转换（不报错、语义变了）。
		if systemProc {
			if spec, ok := ntTypmodCastSpec(name, parts); ok {
				return spec
			}
		}
		// v1.2.18：用户 schema 下的同名函数必须补限定名。不加限定的话，回灌时
		// search_path 会命中 pg_catalog 里的同名内置函数，把函数调用解析成
		// 语法错误的类型转换（如 `numeric(12.5, 2)` → syntax error）。
		// v1.4.2（审计 P3）：函数名同样必须加标识符引号——"MyFunc" 裸拼会被
		// 解析器折成 myfunc，回灌报 function myfunc() does not exist。
		callName := quoteFuncIdent(name)
		if ns.injected && ns.known && ns.schema != "" {
			callName = QuoteSQLIdent(ns.schema) + "." + callName
		}
		return callName + "(" + strings.Join(parts, ", ") + ")"

	case "CONST":
		return ntConstDeparse(n)

	case "BOOLEXPR":
		args := n.subs("args")
		bo := n.s("boolop")
		var parts []string
		for _, a := range args {
			d := deparseNode(a, opMap, procMap, varAt)
			if d == "" {
				return ""
			}
			parts = append(parts, d)
		}
		switch bo {
		case "and", "0": // AND_EXPR
			if len(parts) < 2 {
				return ""
			}
			return "(" + strings.Join(parts, " AND ") + ")"
		case "or", "1": // OR_EXPR
			if len(parts) < 2 {
				return ""
			}
			return "(" + strings.Join(parts, " OR ") + ")"
		case "not", "2": // NOT_EXPR
			if len(parts) != 1 {
				return ""
			}
			return "NOT (" + parts[0] + ")"
		}
		return ""

	case "NULLTEST":
		a := n.sub("arg")
		if a == nil {
			return ""
		}
		inner := deparseNode(a, opMap, procMap, varAt)
		if inner == "" {
			return ""
		}
		// v1.4.7 修复（B3-1）：IS/IS NOT 的优先级低于 NOT/AND/OR，但被打包的
		// BOOLEXPR 里只有 AND/OR 自带外层括号。`(NOT x) IS NULL` 原来反解成
		// `NOT (x) IS NULL`，回灌后被解析为 `NOT ((x) IS NULL)`——语义静默反转
		// （源库 ck=true 时应拒绝 CHECK，回灌库却接受）。对不自带括号且优先级
		// 低于 IS 的 arg 必须补括号。
		needParen := ntNodePrec(a, opMap) < ntPrecIs
		if a.Kind == "BOOLEXPR" {
			if bo := a.s("boolop"); bo == "and" || bo == "0" || bo == "or" || bo == "1" {
				needParen = false // AND/OR 反解时已自带外层括号
			}
		}
		if needParen {
			inner = "(" + inner + ")"
		}
		if strings.Contains(n.s("nulltesttype"), "not") || n.s("nulltesttype") == "1" {
			return inner + " IS NOT NULL"
		}
		return inner + " IS NULL"

	case "RELABELTYPE":
		// 二进制兼容转型，SQL 文本不可见 → 透传
		if a := n.sub("arg"); a != nil {
			return deparseNode(a, opMap, procMap, varAt)
		}
		return ""

	case "COERCEVIAIO":
		// IO 转型会改变值的表示，必须按 resulttype 显式还原；未知类型不得丢转型。
		arg := n.sub("arg")
		typeName, known := ntIOCastTypeNames[uint32(n.i("resulttype"))]
		if arg == nil || !known {
			return ""
		}
		inner := deparseNode(arg, opMap, procMap, varAt)
		if inner == "" {
			return ""
		}
		return "CAST(" + inner + " AS " + typeName + ")"

	case "FUNCCOERCE":
		// 函数式二进制兼容转型：透传入参
		if args := n.subs("args"); len(args) >= 1 {
			return deparseNode(args[0], opMap, procMap, varAt)
		}
		return ""
	case "ARRAYEXPR", "ARRAY":
		// v1.4.7 修复（B3-2）：ARRAY[...] 语法的 DEFAULT/约束表达式（PG16+ 与
		// 金仓 V9 旧内核都输出该节点）。元素逐个反解；多维（嵌套构造）不还原。
		if n.s("multidims") == "true" {
			return ""
		}
		name, ok := ntArrayElemSQLName[uint32(n.i("element_typeid"))]
		if !ok {
			return ""
		}
		var parts []string
		for _, e := range n.subs("elements") {
			if e.Kind == "ARRAYEXPR" || e.Kind == "ARRAY" {
				return "" // 旧内核用嵌套 ARRAY 表达多维，ARRAY[...] 扁平输出会改语义
			}
			d := deparseNode(e, opMap, procMap, varAt)
			if d == "" {
				return ""
			}
			parts = append(parts, d)
		}
		if len(parts) == 0 {
			return "ARRAY[]::" + name + "[]"
		}
		return "ARRAY[" + strings.Join(parts, ", ") + "]::" + name + "[]"
	}
	return "" // 未知节点 → 不可还原
}

// ntArrayElemSQLName：ARRAYEXPR 元素类型 OID → 可安全用于 ::type[] 强转的
// SQL 元素类型名。故意不含 bpchar（裸名=bpchar(1) 会截断）与 jsonb
// （ARRAYEXPR 形式暂无实库回灌样本，保守维持降级；CONST 数组路径经
// ntArrayTypeInfo 的 3807 已支持，元素解码见 ntWalkArrayElems 的 hex 防护）。
var ntArrayElemSQLName = map[uint32]string{
	16:   "boolean",
	21:   "smallint",
	23:   "integer",
	25:   "text",
	1043: "varchar",
	20:   "bigint",
	700:  "real",
	701:  "double precision",
	1114: "timestamp",
	1082: "date",
	1083: "time",
	1184: "timestamptz",
	1186: "interval",
	1700: "numeric",
	114:  "json",
	790:  "money",
	2950: "uuid",
}

// ntArrayElemsNode：IN 列表右侧（ARRAYEXPR/ARRAY 或数组类型 CONST）→ 字面量列表
func ntArrayElemsNode(v *Node, opMap map[uint32]OpInfo, procMap map[uint32]string, varAt ntVarResolver) []string {
	if v == nil {
		return nil
	}
	switch v.Kind {
	case "ARRAYEXPR", "ARRAY": // PG16+ / PG15-（金仓 V9 内核）的数组构造节点
		var out []string
		for _, e := range v.subs("elements") {
			d := deparseNode(e, opMap, procMap, varAt)
			if d == "" {
				return nil
			}
			out = append(out, d)
		}
		return out
	case "CONST":
		return ntArrayDatumElems(v)
	}
	return nil
}

// ntArrayTypeInfo：受支持的一维数组常量类型：数组 OID → (元素 OID, SQL 元素类型名)。
//
// v1.4.7 修复（B3-2）：此前 CONST 数组（'{1,2}'::int[] 这类 DEFAULT）完全无法
// 反解——ntArrayDatumElems 不认识 varlena 头、缺 interval/money 等定长布局，
// 且 CONST 路径根本没有数组分支，全部降级丢失。此白名单只收"裸类型名无截断
// 语义、元素能被 ntLiteral 精确渲染"的数组；bpchar[]/bit[] 因裸类型名带隐式
// typmod（bpchar=1、bit=1）会静默截断元素，故意不收，维持降级。
var ntArrayTypeInfo = map[uint32]struct {
	elem uint32
	name string
}{
	1000: {16, "boolean"},
	1005: {21, "smallint"},
	1007: {23, "integer"},
	1009: {25, "text"},
	1015: {1043, "varchar"},
	1016: {20, "bigint"},
	1021: {700, "real"},
	1022: {701, "double precision"},
	1115: {1114, "timestamp"},
	1182: {1082, "date"},
	1183: {1083, "time"},
	1185: {1184, "timestamptz"},
	1187: {1186, "interval"},
	1231: {1700, "numeric"},
	199:  {114, "json"},
	3807: {3802, "jsonb"},
	791:  {790, "money"},
	2951: {2950, "uuid"},
}

// ntArrayConstDeparse：数组类型 CONST → ARRAY[...]::元素类型[]。
// 返回 ok=false 表示不属于白名单或解析失败，调用方按原逻辑降级。
func ntArrayConstDeparse(ct uint32, raw []byte) (string, bool) {
	info, ok := ntArrayTypeInfo[ct]
	if !ok {
		return "", false
	}
	elems, elemType, ok := ntArrayElemsFromDatum(raw)
	if !ok || elemType != info.elem {
		return "", false
	}
	if len(elems) == 0 {
		return "ARRAY[]::" + info.name + "[]", true
	}
	return "ARRAY[" + strings.Join(elems, ", ") + "]::" + info.name + "[]", true
}

// ntArrayDatumElems：IN 列表右侧的数组常量 → 元素字面量列表。
// 空数组返回 nil（IN () 不是合法 SQL，按不可还原处理）。
func ntArrayDatumElems(n *Node) []string {
	elems, _, ok := ntArrayElemsFromDatum(ntConstBytes(n))
	if !ok || len(elems) == 0 {
		return nil
	}
	return elems
}

// ntArrayElemsFromDatum：一维、无 NULL 位图的数组 datum（含 varlena 头）→
// (元素 SQL 字面量, 元素类型 OID, ok)。任何不确定情形返回 ok=false——
// 宁可少输出，决不输出错值。
func ntArrayElemsFromDatum(raw []byte) ([]string, uint32, bool) {
	if len(raw) == 0 {
		return nil, 0, false
	}
	payload, ext, _ := datatype.VarPayload(raw)
	if ext || len(payload) < 12 {
		return nil, 0, false
	}
	ndim := int(int32(datatype.U32(payload, 0)))
	dataOff := int(int32(datatype.U32(payload, 4)))
	elemType := datatype.U32(payload, 8)
	if dataOff != 0 || ndim < 0 || ndim > 1 {
		return nil, 0, false
	}
	if ndim == 0 {
		return []string{}, elemType, true
	}
	if len(payload) < 20 {
		return nil, 0, false
	}
	dim := int(int32(datatype.U32(payload, 12)))
	lbound := int(int32(datatype.U32(payload, 16)))
	if dim < 0 || dim > 10000 || lbound != 1 {
		return nil, 0, false
	}
	// 数据区起点：ArrayType（含 4B varlena 头）后 MAXALIGN(16+8)=24 字节，
	// 即 payload 偏移 20（64 位源端）。32 位源端 MAXALIGN=4 时 8 字节对齐
	// 元素会多 4 字节补齐，用"恰好消耗完 payload"甄别，两种来源都兼容。
	align, _, _ := ntElemLayout(elemType)
	starts := []int{20}
	if align == 8 {
		starts = append(starts, 24)
	}
	for _, start := range starts {
		if elems, ok := ntWalkArrayElems(payload, start, dim, elemType); ok {
			return elems, elemType, true
		}
	}
	return nil, 0, false
}

func ntWalkArrayElems(payload []byte, pos, dim int, elemType uint32) ([]string, bool) {
	out := make([]string, 0, dim)
	for i := 0; i < dim; i++ {
		b, next, ok := ntArrayElemBytes(payload, pos, elemType)
		if !ok {
			return nil, false
		}
		lit := ntLiteral(elemType, b)
		if lit == "" {
			return nil, false
		}
		// jsonb 元素解码失败会退化成 '\x...' 原始字节，这种字面量回灌 jsonb
		// 必报错；数组整体按不可还原降级（不输出同类半成品）。顶层标量容器
		// （0x50000001）自 B3-5 修复后可正常解码，此防护只拦坏数据。
		if elemType == 3802 && strings.HasPrefix(lit, `'\x`) {
			return nil, false
		}
		out = append(out, lit)
		pos = next
	}
	rest := len(payload) - pos
	if rest < 0 {
		return nil, false
	}
	_, size, _ := ntElemLayout(elemType)
	if size == 0 {
		// varlena 元素：PG 构造数组时在最后一个元素后也按 typalign('i'=4)
		// 补齐（真值实测 text[] 'a','b' 末尾有 3 字节零），补位 <4 且必须全零。
		if rest >= 4 {
			return nil, false
		}
		for _, c := range payload[pos:] {
			if c != 0 {
				return nil, false
			}
		}
	} else if rest != 0 {
		// 定长元素的长度是自身对齐的整数倍，数组尾部不允许任何残留。
		return nil, false
	}
	return out, true
}

// ntArrayElemBytes：从一维无 NULL 数组的 payload 中取一个元素的原始 datum 字节。
// 对齐规则同 PG att_align_pointer：varlena 短格式不要求对齐，4B 头按 4 对齐；
// 定长元素在数据区起点已满足自身对齐、步长又是对齐的整数倍，无需逐元素补位。
func ntArrayElemBytes(b []byte, pos int, elemType uint32) ([]byte, int, bool) {
	if pos < 0 || pos > len(b) {
		return nil, pos, false
	}
	_, size, ok := ntElemLayout(elemType)
	if !ok {
		return nil, pos, false
	}
	if size > 0 { // 定长
		if pos+size > len(b) {
			return nil, pos, false
		}
		return b[pos : pos+size], pos + size, true
	}
	if pos >= len(b) {
		return nil, pos, false
	}
	if b[pos]&0x01 == 0 { // 4B 头（短格式低 bit 为 1，不需要对齐）
		pos = (pos + 3) &^ 3
	}
	kind, total, _, _ := datatype.VarlenaParse(b, pos)
	if kind == "" || kind == datatype.VARLENA_EXTERNAL || total <= 0 || pos+total > len(b) {
		return nil, pos, false
	}
	return b[pos : pos+total], pos + total, true
}

// ntElemLayout：元素类型的 (对齐, 定长字节数；0=varlena, 是否已知类型)。
// ok=false 的类型（name/tid/inet/几何类型等）解析器不得猜测布局，
// 整个数组按不可还原降级。
func ntElemLayout(t uint32) (int, int, bool) {
	switch t {
	case 16: // bool
		return 1, 1, true
	case 21: // int2
		return 2, 2, true
	case 23, 700, 1082, 26: // int4, float4, date, oid
		return 4, 4, true
	case 20, 701, 1114, 1184, 1083, 790: // int8, float8, timestamp, timestamptz, time, money
		return 8, 8, true
	case 1186: // interval
		return 8, 16, true
	case 2950: // uuid
		return 1, 16, true
	case 25, 1043, 1042, 1700, 114, 3802, 1560, 1562: // Varlena 元素：text/varchar/bpchar/numeric/json/jsonb/bit/varbit
		return 4, 0, true
	}
	return 0, 0, false
}

// ntConstBytes：CONST 节点的 constvalue 标量 → 原始 datum 字节。
// 节点树格式：<len> [ b b ... ]（十进制字节）或 \x<十六进制>。
func ntConstBytes(n *Node) []byte {
	tok := n.s("constvalue")
	if tok == "" {
		return nil
	}
	if strings.HasPrefix(tok, "\\x") {
		b, err := hex.DecodeString(tok[2:])
		if err != nil {
			return nil
		}
		return b
	}
	// "<len> [ b b b ... ]"
	lt := strings.IndexByte(tok, '[')
	gt := strings.IndexByte(tok, ']')
	if lt < 0 || gt < lt {
		return nil
	}
	fields := strings.Fields(tok[lt+1 : gt])
	out := make([]byte, 0, len(fields))
	for _, fs := range fields {
		// nodeToString 把 >127 的字节输出为有符号负数（如 -1/-128），转回无符号
		v, err := strconv.ParseInt(fs, 10, 32)
		if err != nil || v < -128 || v > 255 {
			return nil
		}
		out = append(out, byte(v&0xFF))
	}
	return out
}

// ntConstDeparse：CONST 节点 → 字面量
func ntConstDeparse(n *Node) string {
	if n.s("constisnull") == "true" {
		return "NULL"
	}
	ct := uint32(n.i("consttype"))
	byval := n.s("constbyval") == "true"
	raw := ntConstBytes(n)
	if raw == nil {
		return ""
	}
	cl := n.i("constlen")
	if byval {
		// constvalue 可能是 8B Datum 宽度，定长类型取前 |typlen| 字节
		if cl > 0 && len(raw) > cl {
			raw = raw[:cl]
		}
	} else if cl == -1 {
		// v1.4.1：只有真 varlena（typlen=-1）才做外联检查。interval/uuid 等
		// "定长非 byval" 类型首字节可能形似 varlena 头（如负月份 0xFF），旧实现
		// 对它们也调 VarPayload，会被误判为外联并返回空串，导致 DEFAULT 丢失。
		if _, ext, _ := datatype.VarPayload(raw); ext {
			return "" // 外联 datum 不支持（防御）
		}
	}
	// v1.4.7 修复（B3-2）：数组类型 CONST 走专用反解；失败时落回 ntLiteral
	// （未知类型返回空串），与旧实现一致地降级。
	if s, ok := ntArrayConstDeparse(ct, raw); ok {
		return s
	}
	return ntLiteral(ct, raw)
}

// ntLiteral：按类型 OID 把 datum 字节渲染为 SQL 字面量
func ntLiteral(t uint32, raw []byte) string {
	switch t {
	case 16: // bool
		if len(raw) >= 1 && raw[0] != 0 {
			return "TRUE"
		}
		return "FALSE"
	case 21: // int2
		if len(raw) < 2 {
			return ""
		}
		return strconv.Itoa(int(int16(datatype.U16(raw, 0))))
	case 23: // int4
		if len(raw) < 4 {
			return ""
		}
		return strconv.Itoa(int(int32(datatype.U32(raw, 0))))
	case 20: // int8
		if len(raw) < 8 {
			return ""
		}
		return strconv.FormatInt(int64(binary_U64LE(raw)), 10)
	case 700: // float4
		if len(raw) < 4 {
			return ""
		}
		return ntFloatLiteral(float64(math.Float32frombits(datatype.U32(raw, 0))), "float4")
	case 701: // float8
		if len(raw) < 8 {
			return ""
		}
		return ntFloatLiteral(math.Float64frombits(binary_U64LE(raw)), "float8")
	case 1700: // numeric（varlena datum）
		s := datatype.DecodeNumeric(raw)
		// v1.4.4（八审 P2）：NaN/Infinity 不是 SQL 关键字，裸输出会被当列名
		// （DEFAULT NaN 回灌报 column does not exist）。加引号并显式 ::numeric。
		switch s {
		case "NaN", "Infinity", "-Infinity":
			return QuoteSQLLiteral(s) + "::numeric"
		}
		return s
	case 25, 1043, 1042: // text, varchar, bpchar（varlena datum）
		payload, _, _ := datatype.VarPayload(raw)
		return QuoteSQLLiteral(datatype.CString(payload, 0))
	case 19: // name：定长 64B、null 结尾的 cstring，不是 varlena。
		// v1.4.4（八审 P1·Docker 实库）：旧实现与 text 同分支走 VarPayload，
		// 首字节被当 varlena 头 → DEFAULT 'abc'::name 反解成 'bc'（奇数首字节）
		// 或静默 ''（偶数首字节判 4B/超长）。按定长 cstring 直接取 null 前内容。
		return QuoteSQLLiteral(datatype.CString(raw, 0))
	case 18: // "char"
		if len(raw) < 1 {
			return ""
		}
		return QuoteSQLLiteral(string(raw[:1]))
	case 1082: // date：int32 天数自 2000-01-01
		if len(raw) < 4 {
			return ""
		}
		days := int32(datatype.U32(raw, 0))
		// 与 timestamp 一样，PG 用极值表示 +/-infinity，不能格式化成普通日期。
		if days == math.MinInt32 || days == math.MaxInt32 {
			value := "infinity"
			if days == math.MinInt32 {
				value = "-infinity"
			}
			return QuoteSQLLiteral(value) + "::date"
		}
		d := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, int(days))
		return QuoteSQLLiteral(d.Format("2006-01-02"))
	case 1083: // time：int64 微秒自 00:00:00
		if len(raw) < 8 {
			return ""
		}
		us := int64(binary_U64LE(raw))
		return QuoteSQLLiteral(formatTimeOfDay(us))
	case 1114, 1184: // timestamp / timestamptz：int64 微秒自 2000-01-01（UTC 基准）
		if len(raw) < 8 {
			return ""
		}
		us := int64(binary_U64LE(raw))
		// PG datetime.h：int64 最小/最大值是 -infinity/infinity，不是可格式化日期。
		if us == math.MinInt64 || us == math.MaxInt64 {
			typ := "timestamp"
			if t == 1184 {
				typ = "timestamptz"
			}
			value := "infinity"
			if us == math.MinInt64 {
				value = "-infinity"
			}
			return QuoteSQLLiteral(value) + "::" + typ
		}
		// v1.0.56 修复（P3-G14）：us*1000 在年份 ≳2292 时 int64 溢出
		//（PG 时间戳上限 294276 年），改秒/微秒拆分传入 time.Unix
		ts := time.Unix(946684800+us/1000000, (us%1000000)*1000).UTC()
		s := ts.Format("2006-01-02 15:04:05")
		if frac := ts.Nanosecond(); frac != 0 {
			s += fmt.Sprintf(".%06d", frac/1000)
		}
		// v1.0.52：timestamptz 字面量必须显式 +00——无时区后缀的裸字面量
		// 回灌时按会话时区解释，分区边界/约束比较会随会话时区漂移
		if t == 1184 {
			s += "+00"
		}
		return QuoteSQLLiteral(s)
	case 3802: // jsonb（varlena）
		return QuoteSQLLiteral(datatype.DecodeJSONB(raw))
	case 114: // json（varlena）
		return QuoteSQLLiteral(datatype.DecodeJSON(raw))
	case 1186: // interval（定长 16B，非 varlena）
		if len(raw) < 16 {
			return ""
		}
		return QuoteSQLLiteral(datatype.DecodeInterval(raw))
	case 790: // money（byval int64）
		if len(raw) < 8 {
			return ""
		}
		return QuoteSQLLiteral(datatype.DecodeMoney(raw))
	case 26: // oid（byval 无符号 32 位）
		if len(raw) < 4 {
			return ""
		}
		return strconv.FormatUint(uint64(datatype.U32(raw, 0)), 10)
	case 2950: // uuid（定长 16B，非 varlena）
		if len(raw) < 16 {
			return ""
		}
		return QuoteSQLLiteral(ntUUIDString(raw[:16]))
	case 1560, 1562: // bit / varbit（varlena：int32 位数 + MSB-first 位图）
		// v1.4.7 修复（B3-3）：用 B'...' 位串常量输出——长度自带类型语义，
		// 不依赖目标列 typmod 截断（裸 '101' 在 bit(3) 列会被取前 3 位，
		// 与 bit(5) 常量比较时语义会静默改变）。
		payload, ext, _ := datatype.VarPayload(raw)
		if ext || len(payload) < 4 {
			return ""
		}
		nbits := int(int32(datatype.U32(payload, 0)))
		if nbits < 0 || nbits > 83886080 { // bit 类型上限 1GB，这里限到 typmod 上限量级
			return ""
		}
		if len(payload) < 4+(nbits+7)/8 {
			return ""
		}
		var sb strings.Builder
		sb.Grow(nbits)
		for i := 0; i < nbits; i++ {
			if payload[4+i/8]&(0x80>>uint(i%8)) != 0 {
				sb.WriteByte('1')
			} else {
				sb.WriteByte('0')
			}
		}
		return "B'" + sb.String() + "'"
	}
	// v1.2.16 修复（D2）：金仓兼容模式的内建日期时间类型常量。
	// 旧实现只认 PG 硬编码 OID，金仓 oracle 模式的 sys.date（8020）、mysql 模式的
	// date（7944）等一律返回空串 → DeparsePartBound 失败 → 分区子表退化为普通表。
	if s, ok := ntKbDateTimeLiteral(t, raw); ok {
		return s
	}
	return ""
}

// ntUUIDString：16 字节 uuid → 标准 8-4-4-4-12 小写文本形式。
func ntUUIDString(b []byte) string {
	const hexd = "0123456789abcdef"
	var out [36]byte
	j := 0
	for i, c := range b {
		switch i {
		case 4, 6, 8, 10:
			out[j] = '-'
			j++
		}
		out[j] = hexd[c>>4]
		out[j+1] = hexd[c&0x0F]
		j += 2
	}
	return string(out[:])
}

// ntKbDateTimeLiteral：金仓模式内建日期时间常量 → SQL 字面量。
//
// v1.2.16 新增（回归报告 D2）。datatype 包早已有这些 OID 的解码器
// （见 types.go 的 Decoders 表），但本文件历史上只用硬编码 PG OID 的 switch，
// 金仓专有 OID 全部落空。这里按白名单借用解码器，避免把 reg*/数组等
// 需要额外 quoting 规则的族误当普通字面量。
//
// 白名单只收"渲染出来就是 SQL 字符串字面量"的日期时间类型：
//
//	7944 金仓 date（4B 天数，同 PG date）
//	8020 金仓 oracle DATE（8B timestamp 格式）/ mysql 模式 ora_date
//	4189 金仓 datetime（domain of timestamp 1114）
//	7952 金仓 V9 datetime（8B timestamp 格式）
//	7954 金仓 mysql timestamp（本地时间文本，无时区后缀）
//	7950 金仓 mysql time（微秒 int64）
//
// 返回 false 表示不属于该族或解码失败（调用方按"不可还原"处理，
// 不得输出半成品字面量——错误的分区边界比缺失更危险）。
func ntKbDateTimeLiteral(t uint32, raw []byte) (string, bool) {
	if !ntKbLiteralOIDs[t] {
		return "", false
	}
	dec, ok := datatype.Decoders[t]
	if !ok {
		return "", false
	}
	// v1.3.0（五审项5a）：定长解码器最短宽度预检。此处绕过 DecodeValue 直调
	// Decoders 表，0 字节 raw（NULL 域）或畸形短读会越界 panic 拖死整个导出进程
	// （实测 6 个金仓日期 OID：7944/8020/4189/7952/7954/7950）。不达标按
	// "不可还原"处理（调用方回退普通表 + 人工提示），与上方"不得输出半成品"口径一致。
	if !datatype.MinWidthOK(t, raw) {
		return "", false
	}
	if s := dec(raw); s != "" {
		return QuoteSQLLiteral(s), true
	}
	return "", false
}

var ntKbLiteralOIDs = map[uint32]bool{
	7944: true,
	8020: true,
	4189: true,
	7952: true,
	7954: true,
	7950: true,
}

// ---------- 辅助 ----------

func ntFloatLiteral(v float64, typ string) string {
	if math.IsNaN(v) {
		return "'NaN'::" + typ
	}
	if math.IsInf(v, 1) {
		return "'Infinity'::" + typ
	}
	if math.IsInf(v, -1) {
		return "'-Infinity'::" + typ
	}
	bits := 64
	if typ == "float4" {
		bits = 32
	}
	return strconv.FormatFloat(v, 'g', -1, bits)
}

func binary_U64LE(b []byte) uint64 {
	if len(b) < 8 {
		return 0
	}
	return uint64(b[0]) | uint64(b[1])<<8 | uint64(b[2])<<16 | uint64(b[3])<<24 |
		uint64(b[4])<<32 | uint64(b[5])<<40 | uint64(b[6])<<48 | uint64(b[7])<<56
}

func formatTimeOfDay(us int64) string {
	if us < 0 {
		us = 0
	}
	sec := us / 1e6
	frac := us % 1e6
	// v1.4.4（八审 P2·Docker 实库）：time 合法值含 24:00:00，旧实现 sec/3600%24
	// 把它回绕成 00:00:00（静默错值）。小时不做 24 取模。
	h, m, s := sec/3600, sec/60%60, sec%60
	if frac != 0 {
		return fmt.Sprintf("%02d:%02d:%02d.%06d", h, m, s, frac)
	}
	return fmt.Sprintf("%02d:%02d:%02d", h, m, s)
}

func isPlainNumber(s string) bool {
	if s == "" {
		return false
	}
	_, err := strconv.ParseFloat(s, 64)
	return err == nil
}

func QuoteSQLLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func QuoteSQLIdent(name string) string {
	return "\"" + strings.ReplaceAll(name, "\"", "\"\"") + "\""
}

// quoteFuncIdent：函数名按 PostgreSQL quote_identifier 规则加引号。
// 混合大小写、特殊字符以及 select/authorization 等关键字都必须引用。
func quoteFuncIdent(name string) string {
	return datatype.QuotePGIdent(name)
}
