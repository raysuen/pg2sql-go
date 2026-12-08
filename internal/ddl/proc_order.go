package ddl

import (
	"sort"
	"strings"

	"pg2sql/internal/datatype"
	"pg2sql/internal/nt"
)

// qualifiedProcRef 是 SQL 体中的 schema.func 引用。未加引号的标识符按
// PostgreSQL 规则折叠为小写；加引号的标识符保留大小写。
type qualifiedProcRef struct {
	schema string
	name   string
}

// sqlQualifiedProcRefs 只提取限定函数调用，遮蔽字符串、注释和美元引号。
// 不猜测 search_path 下的无限定调用，避免凭空增加错误依赖。
func sqlQualifiedProcRefs(body string) []qualifiedProcRef {
	var out []qualifiedProcRef
	for i := 0; i < len(body); {
		switch {
		case body[i] == '\'':
			i++
			for i < len(body) {
				if body[i] == '\'' {
					i++
					if i < len(body) && body[i] == '\'' {
						i++
						continue
					}
					break
				}
				i++
			}
		case body[i] == '"':
			first, _, next := scanProcIdent(body, i)
			j := skipProcSpace(body, next)
			if j < len(body) && body[j] == '.' {
				j = skipProcSpace(body, j+1)
				if j < len(body) && (isProcIdentStart(body[j]) || body[j] == '"') {
					second, _, after := scanProcIdent(body, j)
					k := skipProcSpace(body, after)
					if k < len(body) && body[k] == '(' {
						out = append(out, qualifiedProcRef{schema: first, name: second})
					}
					i = after
					continue
				}
			}
			i = next
		case body[i] == '-' && i+1 < len(body) && body[i+1] == '-':
			i += 2
			for i < len(body) && body[i] != '\n' {
				i++
			}
		case body[i] == '/' && i+1 < len(body) && body[i+1] == '*':
			depth, next := 1, i+2
			for next < len(body) && depth > 0 {
				if next+1 < len(body) && body[next] == '/' && body[next+1] == '*' {
					depth++
					next += 2
				} else if next+1 < len(body) && body[next] == '*' && body[next+1] == '/' {
					depth--
					next += 2
				} else {
					next++
				}
			}
			i = next
		case body[i] == '$':
			if tag, next, ok := scanDollarTag(body, i); ok {
				if end := strings.Index(body[next:], tag); end >= 0 {
					i = next + end + len(tag)
				} else {
					i = len(body)
				}
			} else {
				i++
			}
		case isProcIdentStart(body[i]):
			first, quoted, next := scanProcIdent(body, i)
			j := skipProcSpace(body, next)
			if j < len(body) && body[j] == '.' {
				j = skipProcSpace(body, j+1)
				if j < len(body) && (isProcIdentStart(body[j]) || body[j] == '"') {
					second, quoted2, after := scanProcIdent(body, j)
					k := skipProcSpace(body, after)
					if k < len(body) && body[k] == '(' {
						if !quoted {
							first = strings.ToLower(first)
						}
						if !quoted2 {
							second = strings.ToLower(second)
						}
						out = append(out, qualifiedProcRef{schema: first, name: second})
					}
					i = after
					continue
				}
			}
			i = next
		default:
			i++
		}
	}
	return out
}

func isProcIdentStart(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

func isProcIdentPart(c byte) bool {
	return isProcIdentStart(c) || c >= '0' && c <= '9' || c == '$'
}

func scanProcIdent(s string, i int) (string, bool, int) {
	if s[i] == '"' {
		v, next := scanQuotedIdent(s, i)
		return v, true, next
	}
	j := i + 1
	for j < len(s) && isProcIdentPart(s[j]) {
		j++
	}
	return s[i:j], false, j
}

func scanQuotedIdent(s string, i int) (string, int) {
	var b strings.Builder
	for j := i + 1; j < len(s); j++ {
		if s[j] == '"' {
			if j+1 < len(s) && s[j+1] == '"' {
				b.WriteByte('"')
				j++
				continue
			}
			return b.String(), j + 1
		}
		b.WriteByte(s[j])
	}
	return b.String(), len(s)
}

func scanDollarTag(s string, i int) (string, int, bool) {
	j := i + 1
	for j < len(s) && (isProcIdentPart(s[j]) || s[j] >= '0' && s[j] <= '9') {
		j++
	}
	if j == i+1 || j >= len(s) || s[j] != '$' {
		return "", i + 1, false
	}
	return s[i : j+1], j + 1, true
}

func skipProcSpace(s string, i int) int {
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\r', '\n', '\f':
			i++
		default:
			return i
		}
	}
	return i
}

// orderProcRows 稳定 Kahn 拓扑排序：依赖函数先输出。环及受环影响的节点
// 最后按 schema/name/OID 稳定降级，由生成层明确告警。
func orderProcRows(rows []procRow) ([]procRow, []string) {
	ordered := append([]procRow(nil), rows...)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].Schema != ordered[j].Schema {
			return ordered[i].Schema < ordered[j].Schema
		}
		if ordered[i].Name != ordered[j].Name {
			return ordered[i].Name < ordered[j].Name
		}
		return ordered[i].OID < ordered[j].OID
	})
	if len(ordered) < 2 {
		return ordered, nil
	}
	byOID := make(map[uint32]int, len(ordered))
	byName := make(map[string][]int, len(ordered))
	for i, p := range ordered {
		if p.OID != 0 {
			byOID[p.OID] = i
		}
		key := ordered[i].Schema + "\x00" + ordered[i].Name
		byName[key] = append(byName[key], i)
	}
	deps := make([]map[int]bool, len(ordered))
	for i, p := range ordered {
		deps[i] = map[int]bool{}
		addRef := func(ref qualifiedProcRef) {
			for _, j := range byName[ref.schema+"\x00"+ref.name] {
				if j != i { // 合法递归函数不构成拓扑环。
					deps[i][j] = true
				}
			}
		}
		for _, ref := range sqlQualifiedProcRefs(p.Body) {
			addRef(ref)
		}
		for _, id := range ntNodeFunctionIDs(p.Body) {
			if j, ok := byOID[id]; ok && j != i {
				deps[i][j] = true
			}
		}
		for _, id := range procSignatureTypeOIDs(p) {
			for _, fn := range typeProcDependencies(id, map[uint32]bool{}) {
				if j, ok := byOID[fn]; ok && j != i {
					deps[i][j] = true
				}
			}
		}
	}
	indegree := make([]int, len(ordered))
	dependents := make([][]int, len(ordered))
	for i := range deps {
		indegree[i] = len(deps[i])
		for dependency := range deps[i] {
			dependents[dependency] = append(dependents[dependency], i)
		}
	}
	used := make([]bool, len(ordered))
	result := make([]procRow, 0, len(ordered))
	for {
		ready := -1
		for i := range ordered {
			if !used[i] && indegree[i] == 0 {
				ready = i
				break
			}
		}
		if ready < 0 {
			break
		}
		used[ready] = true
		result = append(result, ordered[ready])
		for _, dependent := range dependents[ready] {
			indegree[dependent]--
		}
	}
	var cycleRows []procRow
	var cycleNames []string
	for i := range ordered {
		if !used[i] {
			cycleRows = append(cycleRows, ordered[i])
			cycleNames = append(cycleNames, ordered[i].Schema+"."+ordered[i].Name)
		}
	}
	return append(result, cycleRows...), cycleNames
}

func ntNodeFunctionIDs(s string) []uint32 {
	return nt.NodeTreeFunctionIDs(s)
}

func procSignatureTypeOIDs(p procRow) []uint32 {
	out := make([]uint32, 0, len(p.ArgTypes)+1)
	out = append(out, p.RetType)
	out = append(out, p.ArgTypes...)
	return out
}

// typeProcDependencies 展开签名类型已知的函数依赖：域默认表达式、I/O
// 函数、域基类型和数组元素类型。只跟随 DynamicTypeDefs 中已知的边。
func typeProcDependencies(oid uint32, seen map[uint32]bool) []uint32 {
	if oid == 0 || seen[oid] {
		return nil
	}
	seen[oid] = true
	td := datatype.DynamicTypeDefs[oid]
	if td == nil {
		return nil
	}
	var out []uint32
	if td.Input != 0 {
		out = append(out, td.Input)
	}
	for _, text := range []string{td.TypDefault, td.TypDefaultBin} {
		out = append(out, ntNodeFunctionIDs(text)...)
	}
	out = append(out, typeProcDependencies(td.Base, seen)...)
	out = append(out, typeProcDependencies(td.Elem, seen)...)
	return out
}
