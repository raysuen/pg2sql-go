// v1.4.4（九审 P2）：noQuote 数值类型（int/oid/float/numeric）的损坏/短 datum
// 经 DecodeValue 退化为 \x hex 兜底值时，sqlQuote 旧实现按裸值输出 → VALUES(\x…)
// 是非法 SQL，整条 INSERT 语法错误丢行。hex 兜底必须按字符串字面量输出。
package engine

import (
	"strings"
	"testing"
)

func TestV144NoQuoteHexFallbackQuoted(t *testing.T) {
	for _, oid := range []uint32{20, 21, 23, 26, 700, 701, 1700} {
		got := sqlQuote("\\x010203", &ColumnDef{TypeOID: oid})
		if !strings.HasPrefix(got, "E'") && !strings.HasPrefix(got, "'") {
			t.Errorf("oid=%d hex 兜底裸输出非法 SQL：%q", oid, got)
		}
	}
}

// 正常数值仍裸输出，NaN/Infinity 仍引号（回归保护）。
func TestV144NoQuoteNormalUnchanged(t *testing.T) {
	if got := sqlQuote("123", &ColumnDef{TypeOID: 23}); got != "123" {
		t.Errorf("正常 int 应裸输出：%q", got)
	}
	if got := sqlQuote("1.5", &ColumnDef{TypeOID: 1700}); got != "1.5" {
		t.Errorf("正常 numeric 应裸输出：%q", got)
	}
	for _, s := range []string{"NaN", "Infinity", "-Infinity"} {
		if got := sqlQuote(s, &ColumnDef{TypeOID: 701}); got != "'"+s+"'" {
			t.Errorf("%s 应引号输出：%q", s, got)
		}
	}
}
