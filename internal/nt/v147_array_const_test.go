package nt

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// 真实 PG18 adbin 原文（/docker/tmp/b3/truth/adbin.txt，r.t_def 的 DEFAULT）。
// 数组 datum 布局：4B varlena 头 + ArrayType(ndim/dataoffset/elemtype) +
// dim/lbound + 数据区（datum 偏移 24）。
const (
	v147AdbinInt4Arr  = `{CONST :consttype 1007 :consttypmod -1 :constcollid 0 :constlen -1 :constbyval false :constisnull false :location -1 :constvalue 36 [ 144 0 0 0 1 0 0 0 0 0 0 0 23 0 0 0 3 0 0 0 1 0 0 0 1 0 0 0 2 0 0 0 3 0 0 0 ]}`
	v147AdbinTextArr  = `{CONST :consttype 1009 :consttypmod -1 :constcollid 100 :constlen -1 :constbyval false :constisnull false :location -1 :constvalue 40 [ 160 0 0 0 1 0 0 0 0 0 0 0 25 0 0 0 2 0 0 0 1 0 0 0 20 0 0 0 97 0 0 0 20 0 0 0 98 0 0 0 ]}`
	v147AdbinEmptyArr = `{CONST :consttype 1009 :consttypmod -1 :constcollid 100 :constlen -1 :constbyval false :constisnull false :location -1 :constvalue 16 [ 64 0 0 0 0 0 0 0 0 0 0 0 25 0 0 0 ]}`
	v147AdbinDateArr  = `{CONST :consttype 1182 :consttypmod -1 :constcollid 0 :constlen -1 :constbyval false :constisnull false :location -1 :constvalue 32 [ 128 0 0 0 1 0 0 0 0 0 0 0 58 4 0 0 2 0 0 0 1 0 0 0 137 28 0 0 138 28 0 0 ]}`
	v147AdbinMoneyArr = `{CONST :consttype 791 :consttypmod -1 :constcollid 0 :constlen -1 :constbyval false :constisnull false :location -1 :constvalue 40 [ 160 0 0 0 1 0 0 0 0 0 0 0 22 3 0 0 2 0 0 0 1 0 0 0 150 0 0 0 0 0 0 0 250 0 0 0 0 0 0 0 ]}`
	v147AdbinIvArr    = `{CONST :consttype 1187 :consttypmod -1 :constcollid 0 :constlen -1 :constbyval false :constisnull false :location -1 :constvalue 56 [ 224 0 0 0 1 0 0 0 0 0 0 0 162 4 0 0 2 0 0 0 1 0 0 0 0 0 0 0 0 0 0 0 1 0 0 0 0 0 0 0 0 230 30 184 1 0 0 0 0 0 0 0 0 0 0 0 ]}`
	v147AdbinBitExpr  = `{FUNCEXPR :funcid 1685 :funcresulttype 1560 :funcretset false :funcvariadic false :funcformat 1 :funccollid 0 :inputcollid 0 :args ({CONST :consttype 1560 :consttypmod -1 :constcollid 0 :constlen -1 :constbyval false :constisnull false :location -1 :constvalue 9 [ 36 0 0 0 3 0 0 0 160 ]} {CONST :consttype 23 :consttypmod -1 :constcollid 0 :constlen 4 :constbyval true :constisnull false :location -1 :constvalue 4 [ 3 0 0 0 0 0 0 0 ]} {CONST :consttype 16 :consttypmod -1 :constcollid 0 :constlen 1 :constbyval true :constisnull false :location -1 :constvalue 1 [ 1 0 0 0 0 0 0 0 ]}) :location -1}`
)

func v147Const(typeOID uint32, cl int, byval bool, raw []byte) string {
	parts := make([]string, len(raw))
	for i, b := range raw {
		parts[i] = strconv.Itoa(int(b))
	}
	bv := "false"
	if byval {
		bv = "true"
	}
	return fmt.Sprintf("{CONST :consttype %d :consttypmod -1 :constcollid 0 :constlen %d :constbyval %s :constisnull false :location -1 :constvalue %d [ %s ]}",
		typeOID, cl, bv, len(raw), strings.Join(parts, " "))
}

func TestV147ArrayConstDeparse(t *testing.T) {
	cases := []struct{ name, tree, want string }{
		{"int4-arr", v147AdbinInt4Arr, `ARRAY[1, 2, 3]::integer[]`},
		{"text-arr-4bheader-padded", v147AdbinTextArr, `ARRAY['a', 'b']::text[]`},
		{"text-arr-empty", v147AdbinEmptyArr, `ARRAY[]::text[]`},
		{"date-arr", v147AdbinDateArr, `ARRAY['2020-01-01', '2020-01-02']::date[]`},
		{"money-arr", v147AdbinMoneyArr, `ARRAY['$1.50', '$2.50']::money[]`},
	}
	for _, tc := range cases {
		if got := DeparseNodeTree(tc.tree, nil, nil, nil); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	// interval 的元素文本格式取决于 DecodeInterval，这里只校验结构与首元素语义。
	got := DeparseNodeTree(v147AdbinIvArr, nil, nil, nil)
	if !strings.HasPrefix(got, "ARRAY['") || !strings.HasSuffix(got, "']::interval[]") {
		t.Errorf("interval-arr: unexpected shape %q", got)
	}
	if !strings.Contains(got, "1 day") {
		t.Errorf("interval-arr: missing '1 day' in %q", got)
	}
}

func TestV147BitVarbitUUIDOidLiterals(t *testing.T) {
	// bit/varbit 物理格式：int32 位数 + MSB-first 位图（真实 adbin 提取）。
	bit := v147Const(1560, -1, false, []byte{36, 0, 0, 0, 3, 0, 0, 0, 160})
	if got, want := DeparseNodeTree(bit, nil, nil, nil), `B'101'`; got != want {
		t.Errorf("bit: got %q, want %q", got, want)
	}
	varbit := v147Const(1562, -1, false, []byte{36, 0, 0, 0, 5, 0, 0, 0, 168})
	if got, want := DeparseNodeTree(varbit, nil, nil, nil), `B'10101'`; got != want {
		t.Errorf("varbit: got %q, want %q", got, want)
	}
	uuid := v147Const(2950, 16, false, []byte{0xa0, 0xee, 0xbc, 0x99, 0x9c, 0x0b, 0x4e, 0xf8, 0xbb, 0x6d, 0x6b, 0xb9, 0xbd, 0x38, 0x0a, 0x11})
	if got, want := DeparseNodeTree(uuid, nil, nil, nil), `'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'`; got != want {
		t.Errorf("uuid: got %q, want %q", got, want)
	}
	oid := v147Const(26, 4, true, []byte{42, 0, 0, 0, 0, 0, 0, 0})
	if got, want := DeparseNodeTree(oid, nil, nil, nil), `42`; got != want {
		t.Errorf("oid: got %q, want %q", got, want)
	}
}

func TestV147BitTypmodCastKeepsModifier(t *testing.T) {
	procs := map[uint32]string{1685: "bit", 1687: "varbit"}
	if got, want := DeparseNodeTree(v147AdbinBitExpr, nil, procs, nil), `CAST(B'101' AS bit(3))`; got != want {
		t.Errorf("bit typmod: got %q, want %q", got, want)
	}
}

func TestV147ArrayConstRejectsUnsafeShapes(t *testing.T) {
	// 多维（ndim=2，无元素）→ 不可还原
	md := []byte{128, 0, 0, 0, 2, 0, 0, 0, 0, 0, 0, 0, 23, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0}
	if got := DeparseNodeTree(v147Const(1007, -1, false, md), nil, nil, nil); got != "" {
		t.Errorf("multidim: got %q, want empty", got)
	}
	// 含 NULL 位图（dataoffset != 0）→ 不可还原
	nb := []byte{64, 0, 0, 0, 1, 0, 0, 0, 8, 0, 0, 0, 23, 0, 0, 0}
	if got := DeparseNodeTree(v147Const(1007, -1, false, nb), nil, nil, nil); got != "" {
		t.Errorf("null-bitmap: got %q, want empty", got)
	}
	// 非 1 起始下标 → 不可还原（ARRAY[...] 无法表达异位下标）
	lb := []byte{112, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 23, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 7, 0, 0, 0}
	if got := DeparseNodeTree(v147Const(1007, -1, false, lb), nil, nil, nil); got != "" {
		t.Errorf("lbound!=1: got %q, want empty", got)
	}
	// name[] 不在白名单（元素布局不猜测）→ 不可还原
	nm := []byte{144, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 19, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0}
	for i := 0; i < 64; i++ {
		nm = append(nm, 'x')
	}
	if got := DeparseNodeTree(v147Const(1003, -1, false, nm), nil, nil, nil); got != "" {
		t.Errorf("name[]: got %q, want empty", got)
	}
}

// 真实 ARRAYEXPR 原文（r.t_def2.bb / r.t_def.ts 的 DEFAULT）：
// ARRAY[...] 语法不落 CONST 而落 ARRAYEXPR，此前表达式路径无该分支，
// DEFAULT 全部降级丢失。
const (
	v147AdbinBBExpr  = `{ARRAYEXPR :array_typeid 1000 :array_collid 0 :element_typeid 16 :elements ({CONST :consttype 16 :consttypmod -1 :constcollid 0 :constlen 1 :constbyval true :constisnull false :location -1 :constvalue 1 [ 1 0 0 0 0 0 0 0 ]} {CONST :consttype 16 :consttypmod -1 :constcollid 0 :constlen 1 :constbyval true :constisnull false :location -1 :constvalue 1 [ 0 0 0 0 0 0 0 0 ]}) :multidims false :list_start -1 :list_end -1 :location -1}`
	v147AdbinJAArray = `{CONST :consttype 3807 :consttypmod -1 :constcollid 0 :constlen -1 :constbyval false :constisnull false :location -1 :constvalue 76 [ 48 1 0 0 1 0 0 0 0 0 0 0 218 14 0 0 2 0 0 0 1 0 0 0 80 0 0 0 1 0 0 80 8 0 0 144 32 0 0 0 0 128 1 0 128 0 0 0 2 0 0 64 8 0 0 144 8 0 0 16 32 0 0 0 0 128 1 0 32 0 0 0 0 128 2 0 ]}`
)

func TestV147ArrayExprDeparse(t *testing.T) {
	if got, want := DeparseNodeTree(v147AdbinBBExpr, nil, nil, nil), `ARRAY[TRUE, FALSE]::boolean[]`; got != want {
		t.Errorf("bool ARRAYEXPR: got %q, want %q", got, want)
	}
	// 空构造 + 不支持的嵌套构造都不是可还原形态
	empty := `{ARRAYEXPR :array_typeid 1007 :element_typeid 23 :elements () :multidims false}`
	if got, want := DeparseNodeTree(empty, nil, nil, nil), `ARRAY[]::integer[]`; got != want {
		t.Errorf("empty ARRAYEXPR: got %q, want %q", got, want)
	}
	nested := `{ARRAYEXPR :array_typeid 1007 :element_typeid 23 :elements ({ARRAYEXPR :array_typeid 1007 :element_typeid 23 :elements ()}) :multidims false}`
	if got := DeparseNodeTree(nested, nil, nil, nil); got != "" {
		t.Errorf("nested ARRAYEXPR: got %q, want empty", got)
	}
	// B3-5 修复后 jsonb 标量容器（0x50000001）可解码，CONST 数组默认值恢复输出
	if got, want := DeparseNodeTree(v147AdbinJAArray, nil, nil, nil), `ARRAY['1', '[1, 2]']::jsonb[]`; got != want {
		t.Errorf("jsonb scalar array: got %q, want %q", got, want)
	}
}

func TestV147ArrayConstInList(t *testing.T) {
	// IN 列表右侧的数组常量同样要走 varlena 头剥离（旧实现恒失败）。
	ops := map[uint32]OpInfo{521: {Name: "=", Kind: 'b'}}
	tree := `{SCALARARRAYOPEXPR :opno 521 :opfuncid 96 :useOr true :args ({VAR :varattno 1} ` + v147AdbinInt4Arr + `) :location -1}`
	vars := func(int) string { return `"a"` }
	if got, want := DeparseNodeTree(tree, ops, nil, vars), `"a" IN (1, 2, 3)`; got != want {
		t.Errorf("in-list: got %q, want %q", got, want)
	}
}

func TestV147BitTypmodSpec(t *testing.T) {
	if got, ok := ntTypmodCastSpec("bit", []string{`B'10101'`, "5"}); !ok || got != `CAST(B'10101' AS bit(5))` {
		t.Errorf("bit(5): got %q ok=%v", got, ok)
	}
	if got, ok := ntTypmodCastSpec("varbit", []string{"v", "5"}); !ok || got != `CAST(v AS varbit(5))` {
		t.Errorf("varbit(5): got %q ok=%v", got, ok)
	}
	if got, ok := ntTypmodCastSpec("bit", []string{"v", "-1"}); !ok || got != `CAST(v AS bit)` {
		t.Errorf("bit untypmod: got %q ok=%v", got, ok)
	}
}
