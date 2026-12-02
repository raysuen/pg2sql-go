package nt

import "testing"

// v1.4.4（八审）：name(OID19) 是定长 64B cstring，非 varlena。
func TestV144NameLiteralNotVarlena(t *testing.T) {
	raw := make([]byte, 64)
	copy(raw, "abc")
	if got := ntLiteral(19, raw); got != "'abc'" {
		t.Fatalf("name 'abc' 反解 = %q, 期望 'abc'（旧实现误读 varlena 头得 'bc'）", got)
	}
	// 首字节偶数（旧实现判 4B/超长静默输出 ''）
	raw2 := make([]byte, 64)
	copy(raw2, "Bcd")
	if got := ntLiteral(19, raw2); got != "'Bcd'" {
		t.Fatalf("name 'Bcd' 反解 = %q, 期望 'Bcd'", got)
	}
}

// v1.4.4（八审）：time 合法值 24:00:00 不得回绕成 00:00:00。
func TestV144TimeOfDay24(t *testing.T) {
	if got := formatTimeOfDay(86400 * 1e6); got != "24:00:00" {
		t.Fatalf("24:00:00 反解 = %q, 期望 24:00:00", got)
	}
	if got := formatTimeOfDay(0); got != "00:00:00" {
		t.Fatalf("00:00:00 反解 = %q", got)
	}
	if got := formatTimeOfDay(3661 * 1e6); got != "01:01:01" {
		t.Fatalf("01:01:01 反解 = %q", got)
	}
}

// v1.4.4（八审）：numeric NaN/Infinity 必须加引号 + ::numeric，裸输出会被当列名。
func TestV144NumericSpecialLiteral(t *testing.T) {
	// 构造 4B 头 varlena，payload 为 numeric NaN 头 0xC000（LE: 00 C0）
	mk := func(hi, lo byte) []byte {
		payload := []byte{lo, hi}
		total := 4 + len(payload)
		hdr := uint32(total) << 2
		return []byte{byte(hdr), byte(hdr >> 8), byte(hdr >> 16), byte(hdr >> 24), lo, hi}
	}
	if got := ntLiteral(1700, mk(0xC0, 0x00)); got != "'NaN'::numeric" {
		t.Fatalf("numeric NaN = %q, 期望 'NaN'::numeric", got)
	}
	if got := ntLiteral(1700, mk(0xD0, 0x00)); got != "'Infinity'::numeric" {
		t.Fatalf("numeric Infinity = %q", got)
	}
	if got := ntLiteral(1700, mk(0xF0, 0x00)); got != "'-Infinity'::numeric" {
		t.Fatalf("numeric -Infinity = %q", got)
	}
}

// v1.4.4（八审）：一元 +/- 优先级弱于 ^、强于 * /；自定义前缀算符按通用优先级。
func TestV144UnaryPrecedenceBelowExp(t *testing.T) {
	if !(ntPrecUnary < ntPrecExp) {
		t.Fatalf("一元优先级 %d 应低于 ^ %d（-2^2=-(2^2)）", ntPrecUnary, ntPrecExp)
	}
	if !(ntPrecUnary > ntPrecMul) {
		t.Fatalf("一元优先级 %d 应高于 * / %d", ntPrecUnary, ntPrecMul)
	}
}
