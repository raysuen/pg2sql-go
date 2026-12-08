// v1.4.5（十一审 P2，PG12/PG16/PG18 实库 COPY 取证）：bpchar 尾空格保留回归。
// PG 的 bpcharout 不裁 character(n) 的补齐空格——COPY 文本实测 'xy'::char(4)
// 输出 "xy  "（只有 bpchar→text 强转才裁）。九审曾误改为裁剪，导致导出值与
// 源库文本不一致、且与数组元素（本就保留填充）行为分裂；本组用例锁定原样透传。
package datatype

import "testing"

func TestV145BpcharKeepsTrailingSpaces(t *testing.T) {
	v144SetEnc(t, "utf-8")
	cases := []struct {
		in   string
		want string
	}{
		{"ab      ", "ab      "}, // char(8) 补齐原样输出
		{"x       ", "x       "}, // 单字符 + 补齐
		{"        ", "        "}, // 全空格也原样（PG COPY 同）
		{"ab", "ab"},             // 无补齐
		{"a b  ", "a b  "},       // 内部与尾部空格都保留
		{"  ab", "  ab"},         // 前导空格保留
	}
	for _, c := range cases {
		if got := DecodeValue(1042, v144Varlena4([]byte(c.in))); got != c.want {
			t.Errorf("bpchar(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// varchar/text 同样不裁（与 bpchar 一致）。
func TestV145VarcharTextKeepSpaces(t *testing.T) {
	v144SetEnc(t, "utf-8")
	for _, oid := range []uint32{1043, 25} {
		if got := DecodeValue(oid, v144Varlena4([]byte("ab      "))); got != "ab      " {
			t.Errorf("oid=%d 不应裁尾空格：got %q", oid, got)
		}
	}
}

// 多字节字符 + 尾空格：解码不得误伤多字节字符（GBK "中文"）。
func TestV145BpcharGBKTrailingSpaces(t *testing.T) {
	v144SetEnc(t, "gbk")
	payload := append(append([]byte{}, gbkZhongWen...), ' ', ' ', ' ')
	if got := DecodeValue(1042, v144Varlena4(payload)); got != "中文   " {
		t.Errorf("GBK bpchar(中文+尾空格) = %q, want 中文+三空格", got)
	}
}
