package nt

import (
	"strings"
	"testing"
)

func reviewVar(attno int) string { return "{VAR :varattno " + uitoa(uint32(attno)) + "}" }

// 节点树常量字节按小端十进制序列书写。
func reviewIConst(v int) string {
	raw := []byte{byte(v), byte(v >> 8), byte(v >> 16), byte(v >> 24)}
	parts := make([]string, len(raw))
	for i, b := range raw {
		parts[i] = string(rune('0'+b/100)) + string(rune('0'+(b/10)%10)) + string(rune('0'+b%10))
	}
	return "{CONST :consttype 23 :constlen 4 :constbyval true :constisnull false :constvalue 4 [ " + strings.Join(parts, " ") + " ]}"
}

func reviewOp(opno uint32, left, right string) string {
	return "{OPEXPR :opno " + uitoa(opno) + " :args (" + left + " " + right + ")}"
}

func TestReviewBinaryOperatorPrecedence(t *testing.T) {
	ops := map[uint32]OpInfo{551: {Name: "+", Kind: 'b'}, 514: {Name: "*", Kind: 'b'}, 96: {Name: "-", Kind: 'b'}}
	vars := func(int) string { return "a" }
	cases := []struct{ tree, want string }{
		{reviewOp(551, reviewOp(514, reviewVar(1), reviewIConst(2)), reviewVar(1)), "a * 2 + a"},
		{reviewOp(514, reviewOp(551, reviewVar(1), reviewIConst(2)), reviewVar(1)), "(a + 2) * a"},
		{reviewOp(96, reviewVar(1), reviewOp(96, reviewVar(1), reviewIConst(2))), "a - (a - 2)"},
	}
	for _, tc := range cases {
		if got := DeparseNodeTree(tc.tree, ops, nil, vars); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

func TestReviewExponentIsLeftAssociative(t *testing.T) {
	ops := map[uint32]OpInfo{2518: {Name: "^", Kind: 'b'}}
	vars := func(int) string { return "a" }
	cases := []struct{ tree, want string }{
		{reviewOp(2518, reviewOp(2518, reviewVar(1), reviewIConst(2)), reviewIConst(3)), "a ^ 2 ^ 3"},
		{reviewOp(2518, reviewVar(1), reviewOp(2518, reviewIConst(2), reviewIConst(3))), "a ^ (2 ^ 3)"},
	}
	for _, tc := range cases {
		if got := DeparseNodeTree(tc.tree, ops, nil, vars); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

func TestReviewNestedBooleanSemantics(t *testing.T) {
	ops := map[uint32]OpInfo{96: {Name: "=", Kind: 'b'}}
	pred := func(v int) string { return reviewOp(96, reviewVar(1), reviewIConst(v)) }
	andOr := "{BOOLEXPR :boolop and :args (" + pred(1) + " {BOOLEXPR :boolop or :args (" + pred(2) + " " + pred(3) + ")})}"
	if got, want := DeparseNodeTree(andOr, ops, nil, func(int) string { return "a" }), "(a = 1 AND (a = 2 OR a = 3))"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestReviewSingleArgCastGatedByNamespace(t *testing.T) {
	old := procNamespaces
	t.Cleanup(func() { procNamespaces = old })
	procNamespaces = map[uint32]string{1: "pg_catalog", 2: "public", 3: "custom"}
	procs := map[uint32]string{1: "float8", 2: "float8", 3: "float8"}
	tree := func(id uint32) string {
		return "{FUNCEXPR :funcid " + uitoa(id) + " :args (" + reviewVar(1) + ")}"
	}
	for id, want := range map[uint32]string{1: "CAST(a AS float8)", 2: `"public".float8(a)`, 3: `"custom".float8(a)`} {
		if got := DeparseNodeTree(tree(id), nil, procs, func(int) string { return "a" }); got != want {
			t.Errorf("funcid %d: got %q, want %q", id, got, want)
		}
	}
}

func TestReviewCustomOperatorSchema(t *testing.T) {
	vars := func(int) string { return "a" }
	ops := map[uint32]OpInfo{
		1: {Name: "##", Kind: 'b', Schema: "my ops"},
		2: {Name: "@", Kind: 'l', Schema: "my ops"},
		3: {Name: "=", Kind: 'b', Schema: "my ops"},
		4: {Name: "+", Kind: 'b', Schema: "my ops"},
		5: {Name: "*", Kind: 'b'},
	}
	if got, want := DeparseNodeTree(reviewOp(1, reviewVar(1), reviewIConst(2)), ops, nil, vars), `a OPERATOR("my ops".##) 2`; got != want {
		t.Errorf("binary: got %q, want %q", got, want)
	}
	unary := "{OPEXPR :opno 2 :args (" + reviewVar(1) + ")}"
	if got, want := DeparseNodeTree(unary, ops, nil, vars), `OPERATOR("my ops".@) a`; got != want {
		t.Errorf("unary: got %q, want %q", got, want)
	}
	array := `{SCALARARRAYOPEXPR :opno 3 :useOr true :args (` + reviewVar(1) + ` {ARRAYEXPR :elements (` + reviewIConst(1) + `)})}`
	if got, want := DeparseNodeTree(array, ops, nil, vars), `a OPERATOR("my ops".=) ANY (ARRAY[1])`; got != want {
		t.Errorf("scalar array: got %q, want %q", got, want)
	}
	if got, want := DeparseNodeTree(reviewOp(5, reviewOp(4, reviewVar(1), reviewIConst(2)), reviewVar(1)), ops, nil, vars), `(a OPERATOR("my ops".+) 2) * a`; got != want {
		t.Errorf("custom operator precedence: got %q, want %q", got, want)
	}
	systemArray := `{SCALARARRAYOPEXPR :opno 3 :useOr false :args (` + reviewVar(1) + ` {ARRAYEXPR :elements (` + reviewIConst(1) + `)})}`
	delete(ops, 3)
	ops[3] = OpInfo{Name: "<>", Kind: 'b'}
	if got, want := DeparseNodeTree(systemArray, ops, nil, vars), "a NOT IN (1)"; got != want {
		t.Errorf("builtin scalar array: got %q, want %q", got, want)
	}
}

func TestReviewTriggerNodeVarContext(t *testing.T) {
	tree := reviewOp(96, "{VAR :varno 2 :varattno 1}", "{VAR :varno 1 :varattno 2}")
	got := DeparseTriggerNodeTree(tree, map[uint32]OpInfo{96: {Name: "=", Kind: 'b'}}, nil,
		func(varno, attno int) string {
			switch {
			case varno == 1 && attno == 2:
				return `OLD."old_value"`
			case varno == 2 && attno == 1:
				return `NEW."new_value"`
			default:
				return ""
			}
		})
	if want := `NEW."new_value" = OLD."old_value"`; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func reviewCastNode(kind string, resultType uint32, arg string) string {
	return "{" + kind + " :resulttype " + uitoa(resultType) + " :arg " + arg + "}"
}

func TestReviewCoerceViaIOExplicitCast(t *testing.T) {
	cases := []struct {
		name       string
		resultType uint32
		want       string
	}{
		{"int4 to text", 25, `CAST("int_col" AS text)`},
		{"int4 to varchar", 1043, `CAST("int_col" AS character varying)`},
		{"int2 to bigint", 20, `CAST("int_col" AS bigint)`},
		{"int8 to numeric", 1700, `CAST("int_col" AS numeric)`},
		{"float4 to float8", 701, `CAST("int_col" AS double precision)`},
		{"bool to text", 25, `CAST("int_col" AS text)`},
		{"date to text", 25, `CAST("int_col" AS text)`},
		{"internal char", 18, `CAST("int_col" AS "char")`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tree := reviewCastNode("COERCEVIAIO", tc.resultType, reviewVar(1))
			got := DeparseNodeTree(tree, nil, nil, func(int) string { return `"int_col"` })
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReviewCoerceViaIOFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		tree string
	}{
		{"unknown type", reviewCastNode("COERCEVIAIO", 999999, reviewVar(1))},
		{"array type", reviewCastNode("COERCEVIAIO", 1007, reviewVar(1))},
		{"missing resulttype", `{COERCEVIAIO :arg ({VAR :varattno 1})}`},
		{"missing arg", `{COERCEVIAIO :resulttype 25}`},
		{"unresolved arg", reviewCastNode("COERCEVIAIO", 25, reviewVar(99))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := DeparseNodeTree(tc.tree, nil, nil, func(attno int) string {
				if attno == 1 {
					return `"int_col"`
				}
				return ""
			}); got != "" {
				t.Fatalf("unknown IO coercion must fail closed, got %q", got)
			}
		})
	}
}

func TestReviewRelabelTypeStillTransparent(t *testing.T) {
	tree := reviewCastNode("RELABELTYPE", 25, reviewVar(1))
	if got, want := DeparseNodeTree(tree, nil, nil, func(int) string { return `"int_col"` }), `"int_col"`; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestReviewCoerceViaIOInIndexAndCheck(t *testing.T) {
	castText := reviewCastNode("COERCEVIAIO", 25, reviewVar(1))
	vars := func(attno int) string {
		if attno == 1 {
			return `"int_col"`
		}
		return ""
	}
	exprs := DeparseNodeTreeList(castText, nil, nil, vars)
	if len(exprs) != 1 || exprs[0] != `CAST("int_col" AS text)` {
		t.Fatalf("index expressions = %v", exprs)
	}
	predicate := reviewOp(96, castText, reviewCastNode("COERCEVIAIO", 25, reviewIConst(1)))
	if got, want := DeparseNodeTree(predicate, map[uint32]OpInfo{96: {Name: "=", Kind: 'b'}}, nil, vars),
		`CAST("int_col" AS text) = CAST(1 AS text)`; got != want {
		t.Fatalf("CHECK predicate got %q, want %q", got, want)
	}
}
