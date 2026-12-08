package nt

import "testing"

// 真实 PG18 conbin 原文（/docker/tmp/b3/truth/conbin.txt，r.t_def 的 CHECK 约束）。
// c_and_is 的 arg 是 AND（反解自带括号，修复前后都不应再包一层）；
// c_notnull_is 的 arg 是 NOT（不自带括号，修复前输出会被回灌解析成
// NOT ((ck) IS NULL)，约束语义静默反转）。
const v147ConbinAndIs = `{NULLTEST :arg {BOOLEXPR :boolop and :args ({OPEXPR :opno 521 :opfuncid 147 :opresulttype 16 :opretset false :opcollid 0 :inputcollid 0 :args ({VAR :varno 1 :varattno 1 :vartype 23 :vartypmod -1 :varcollid 0 :varnullingrels (b) :varlevelsup 0 :varreturningtype 0 :varnosyn 1 :varattnosyn 1 :location -1} {CONST :consttype 23 :consttypmod -1 :constcollid 0 :constlen 4 :constbyval true :constisnull false :location -1 :constvalue 4 [ 0 0 0 0 0 0 0 0 ]}) :location -1} {OPEXPR :opno 521 :opfuncid 147 :opresulttype 16 :opretset false :opcollid 0 :inputcollid 0 :args ({VAR :varno 1 :varattno 2 :vartype 23 :vartypmod -1 :varcollid 0 :varnullingrels (b) :varlevelsup 0 :varreturningtype 0 :varnosyn 1 :varattnosyn 2 :location -1} {CONST :consttype 23 :consttypmod -1 :constcollid 0 :constlen 4 :constbyval true :constisnull false :location -1 :constvalue 4 [ 0 0 0 0 0 0 0 0 ]}) :location -1}) :location -1} :nulltesttype 0 :argisrow false :location -1}`

const v147ConbinNotNullIs = `{NULLTEST :arg {BOOLEXPR :boolop not :args ({VAR :varno 1 :varattno 11 :vartype 16 :vartypmod -1 :varcollid 0 :varnullingrels (b) :varlevelsup 0 :varreturningtype 0 :varnosyn 1 :varattnosyn 11 :location -1}) :location -1} :nulltesttype 0 :argisrow false :location -1}`

func TestV147NullTestWrapsLowPrecedenceArg(t *testing.T) {
	ops := map[uint32]OpInfo{521: {Name: ">", Kind: 'b'}}
	vars := func(attno int) string {
		switch attno {
		case 1:
			return `"a"`
		case 2:
			return `"b"`
		case 11:
			return `"ck"`
		}
		return ""
	}
	cases := []struct{ name, tree, want string }{
		{"and-self-parens-not-doubled", v147ConbinAndIs, `("a" > 0 AND "b" > 0) IS NULL`},
		{"not-needs-parens", v147ConbinNotNullIs, `(NOT ("ck")) IS NULL`},
		{"not-is-not-null", v147ConbinNotNullIs[:len(v147ConbinNotNullIs)-len(":nulltesttype 0 :argisrow false :location -1}")] + `:nulltesttype 1 :argisrow false :location -1}`, `(NOT ("ck")) IS NOT NULL`},
		{"bare-var-no-parens", `{NULLTEST :arg {VAR :varattno 1} :nulltesttype 0}`, `"a" IS NULL`},
		{"comparison-no-parens", `{NULLTEST :arg ` + reviewOp(521, reviewVar(1), reviewIConst(0)) + ` :nulltesttype 0}`, `"a" > 0 IS NULL`},
		{"or-self-parens", `{NULLTEST :arg {BOOLEXPR :boolop or :args (` + reviewOp(521, reviewVar(1), reviewIConst(0)) + ` ` + reviewOp(521, reviewVar(2), reviewIConst(0)) + `)} :nulltesttype 0}`, `("a" > 0 OR "b" > 0) IS NULL`},
	}
	for _, tc := range cases {
		if got := DeparseNodeTree(tc.tree, ops, nil, vars); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
