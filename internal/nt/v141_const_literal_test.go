package nt

// v1.4.1 回归：DEFAULT/CHECK 中的 json/jsonb/interval/money 常量必须能反解为
// 可回灌字面量；其中 interval（定长非 varlena）不得被误判为外联 datum。

import (
	"strings"
	"testing"
)

func TestV141ConstLiteralTypes(t *testing.T) {
	cases := []struct{ name, tree, wantSub string }{
		{
			// interval '-1 mon -00:00:00.000001'：布局 time(int64,前8B)/day(int32)/month(int32)。
			// time=-1 使首字节 0xFF（形似 external varlena 头），month=-1 在末 4B。
			"interval 负月份",
			`{CONST :consttype 1186 :consttypmod -1 :constcollid 0 :constlen 16 :constbyval false :constisnull false :location -1 :constvalue 16 [ -1 -1 -1 -1 -1 -1 -1 -1 0 0 0 0 -1 -1 -1 -1 ]}`,
			"mon",
		},
		{
			// money 2104 → $21.04
			"money",
			`{CONST :consttype 790 :consttypmod -1 :constcollid 0 :constlen 8 :constbyval true :constisnull false :location -1 :constvalue 8 [ 56 8 0 0 0 0 0 0 ]}`,
			"$",
		},
		{
			// json '{"a":1}'：4B varlena 头（11<<2=44）+ 文本
			"json",
			`{CONST :consttype 114 :consttypmod -1 :constcollid 0 :constlen -1 :constbyval false :constisnull false :location -1 :constvalue 11 [ 44 0 0 0 123 34 97 34 58 49 125 ]}`,
			`"a"`,
		},
	}
	for _, c := range cases {
		got := DeparseNodeTree(c.tree, nil, nil, nil)
		if got == "" || !strings.Contains(got, c.wantSub) {
			t.Fatalf("%s: got %q, want contains %q", c.name, got, c.wantSub)
		}
	}
}
