package nt

import "testing"

// v1.4.4（八审 P1）：纯 nextval 默认值判据（Docker PG18 实库节点文本）。
//
// 关键事实：nextval 返回 int8，赋给 int4 列时连**纯** nextval 也被包进根
// FUNCEXPR(funcid 480=int4(int8) 隐式强转, funcformat 2)。`nextval('s')+1` 的根
// 同样是 480，但内层是 OPEXPR。判据必须剥强转包装后区分核心，否则要么 +1 静默
// 丢失（旧 contains 480），要么纯 nextval 被误拒（只看根 funcid）。
const (
	// int8 列上的纯 nextval：根即 nextval(1574)，无强转包装。
	bareNextvalInt8 = `{FUNCEXPR :funcid 1574 :funcresulttype 20 :funcretset false :funcvariadic false :funcformat 0 :funccollid 0 :inputcollid 0 :args ({CONST :consttype 2205 :consttypmod -1 :constcollid 0 :constlen 4 :constbyval true :constisnull false :location -1 :constvalue 4 [ 2 64 0 0 0 0 0 0 ]}) :location -1}`
	// int4 列上的纯 nextval：根 480 强转包装 → 内层 nextval(1574) → regclass 常量。
	bareNextvalInt4 = `{FUNCEXPR :funcid 480 :funcresulttype 23 :funcretset false :funcvariadic false :funcformat 2 :funccollid 0 :inputcollid 0 :args ({FUNCEXPR :funcid 1574 :funcresulttype 20 :funcretset false :funcvariadic false :funcformat 0 :funccollid 0 :inputcollid 0 :args ({CONST :consttype 2205 :consttypmod -1 :constcollid 0 :constlen 4 :constbyval true :constisnull false :location -1 :constvalue 4 [ 2 64 0 0 0 0 0 0 ]}) :location -1}) :location -1}`
	// int4 列上的 nextval+1：根 480 强转包装 → 内层 OPEXPR(int8pl)。
	nextvalPlusOne = `{FUNCEXPR :funcid 480 :funcresulttype 23 :funcretset false :funcvariadic false :funcformat 2 :funccollid 0 :inputcollid 0 :args ({OPEXPR :opno 688 :opfuncid 1274 :opresulttype 20 :opretset false :opcollid 0 :inputcollid 0 :args ({FUNCEXPR :funcid 1574 :funcresulttype 20 :funcretset false :funcvariadic false :funcformat 0 :funccollid 0 :inputcollid 0 :args ({CONST :consttype 2205 :consttypmod -1 :constcollid 0 :constlen 4 :constbyval true :constisnull false :location -1 :constvalue 4 [ 2 64 0 0 0 0 0 0 ]}) :location -1} {CONST :consttype 23 :consttypmod -1 :constcollid 0 :constlen 4 :constbyval true :constisnull false :location -1 :constvalue 4 [ 1 0 0 0 0 0 0 0 ]}) :location -1}) :location -1}`
)

func TestV144IsPureNextvalExpr(t *testing.T) {
	procMap := map[uint32]string{1574: "nextval", 480: "int4", 1575: "currval", 1576: "setval"}
	cases := []struct {
		name string
		txt  string
		want bool
	}{
		{"int8纯nextval", bareNextvalInt8, true},
		{"int4纯nextval_强转包装", bareNextvalInt4, true},
		{"nextval加1_必须拒绝", nextvalPlusOne, false},
		{"currval不是nextval", `{FUNCEXPR :funcid 1575 :funcformat 0 :args ({CONST :consttype 2205 :constlen 4 :constbyval true :constisnull false :constvalue 4 [ 2 64 0 0 0 0 0 0 ]})}`, false},
		{"根OPEXPR", `{OPEXPR :opno 554 :args ({CONST :consttype 23 :constlen 4 :constbyval true :constisnull false :constvalue 4 [ 1 0 0 0 0 0 0 0 ]})}`, false},
		{"根CONST", `{CONST :consttype 23 :constlen 4 :constbyval true :constisnull false :constvalue 4 [ 1 0 0 0 0 0 0 0 ]}`, false},
		{"嵌套abs函数", `{FUNCEXPR :funcid 1574 :funcformat 0 :args ({FUNCEXPR :funcid 1574 :funcformat 0 :args ({CONST :consttype 2205 :constlen 4 :constbyval true :constisnull false :constvalue 4 [ 2 64 0 0 0 0 0 0 ]})})}`, false},
	}
	for _, c := range cases {
		if got := IsPureNextvalExpr(c.txt, procMap); got != c.want {
			t.Errorf("%s: IsPureNextvalExpr=%v want %v", c.name, got, c.want)
		}
	}
}

func TestV144IsPureNextvalExprFallback(t *testing.T) {
	// procMap 缺该 oid（金仓 pg_proc 非 1255 布局）→ 结构兜底：剥强转后核心是
	// 单 regclass 常量参数的 FUNCEXPR 即视为纯 nextval。
	empty := map[uint32]string{}
	if !IsPureNextvalExpr(bareNextvalInt8, empty) {
		t.Errorf("兜底：int8 纯 nextval 应 true")
	}
	if !IsPureNextvalExpr(bareNextvalInt4, empty) {
		t.Errorf("兜底：int4 强转包装纯 nextval 应 true")
	}
	if IsPureNextvalExpr(nextvalPlusOne, empty) {
		t.Errorf("兜底：nextval+1 核心是 OPEXPR，应 false")
	}
}
