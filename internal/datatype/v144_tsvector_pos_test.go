// v1.4.4（八审 P1，Docker 实库确认）：tsvector WordEntry.pos 相对偏移回归。
//
// 现场：PG18 与金仓 V8R6（GBK）真实 tsvector 列经 pg2sql 导出全部退化为 \x hex。
// 根因：WordEntry.pos 是词素相对字符串数据区起点 STRPTR(=4+size*4) 的偏移
// （PG ts_type.h：lexeme = STRPTR(ts)+entry->pos，首词素 pos=0），旧实现误当
// 相对整个 Payload 的绝对偏移，拿 pos 与绝对游标 cur 比较 → 首词素 0 != 4+size*4
// 恒不等 → 所有合法 tsvector 被判损坏。下列字节为实库 pg2sql 导出的原始 datum。
package datatype

import (
	"encoding/hex"
	"testing"
)

func v144HexDatum(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// PG18 'a fat cat'::tsvector：size=3，pos=0/1/4（相对），无位置信息。
func TestV144TsvectorRealPGNoPos(t *testing.T) {
	v144SetEnc(t, "utf-8")
	d := v144HexDatum(t, "310300000002000000061000000640000061636174666174")
	if got := DecodeValue(3614, d); got != "'a' 'cat' 'fat'" {
		t.Fatalf("PG tsvector = %q, want 'a' 'cat' 'fat'（旧实现误判损坏输出 hex）", got)
	}
}

// PG18 to_tsvector('english','the quick brown fox')：size=3，含位置信息，
// 词素 brown/fox/quick，位置 3/4/2（the 为停用词被去除）。
func TestV144TsvectorRealPGWithPos(t *testing.T) {
	v144SetEnc(t, "utf-8")
	d := v144HexDatum(t, "5b030000000b00000007a000000b20010062726f776e0001000300666f780001000400717569636b0001000200")
	if got := DecodeValue(3614, d); got != "'brown':3 'fox':4 'quick':2" {
		t.Fatalf("PG tsvector(含位置) = %q, want 'brown':3 'fox':4 'quick':2", got)
	}
}

// 金仓 V8R6 GBK 库 to_tsvector('simple','中文')：size=1，haspos=1，pos=0，
// len=4（GBK "中文"=d6d0cec4），位置数 1，位置 1。词素须按 GBK 解码。
func TestV144TsvectorRealKingbaseGBK(t *testing.T) {
	v144SetEnc(t, "gbk")
	d := v144HexDatum(t, "230100000009000000d6d0cec401000100")
	if got := DecodeValue(3614, d); got != "'中文':1" {
		t.Fatalf("金仓 GBK tsvector = %q, want '中文':1", got)
	}
}

// 损坏守卫仍有效：pos 与顺序游标不符（条目错序）必须判损坏输出 hex，
// 不能因放宽相对偏移而放过真损坏。
func TestV144TsvectorCorruptPosStillRejected(t *testing.T) {
	v144SetEnc(t, "utf-8")
	// 在合法 'a fat cat' 基础上把 e1 的 pos 由 1 篡改为 2（与游标不符）。
	d := v144HexDatum(t, "310300000002000000061000000640000061636174666174")
	// e1 位于 Payload[8:12] = datum[9:13]；pos 域 bit12-31，byte1 加 0x10 → pos 1→2。
	d[10] += 0x10
	got := DecodeValue(3614, d)
	if len(got) < 2 || got[:2] != "\\x" {
		t.Fatalf("错序 pos 应判损坏输出 hex，got %q", got)
	}
}
