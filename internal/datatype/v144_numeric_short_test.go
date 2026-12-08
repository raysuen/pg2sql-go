// v1.4.4（十审 P2）：numeric 短/坏 payload 不得静默造值 "0"。
//
// 旧 numericDiskToStr 对 len<2（长格式 len<4）直接返回 "0"，无记账——截断元组/
// 坏页下 numeric 列被伪造成合法 0 静默错值回灌。修复后返回 ok=false，由调用方
// fail-closed：标量 DecodeNumeric 走 recordCorruptDatum（\x hex + 告警），
// jsonb/数组元素拒绝整值。合法零（长格式 4B 头、ndigits=0）仍输出 "0"。
//
// Author: raysuen
package datatype

import (
	"encoding/hex"
	"strings"
	"testing"
)

func TestV144NumericShortPayloadFailsClosed(t *testing.T) {
	if s, ok := numericDiskToStr(nil); ok || s != "" {
		t.Fatalf("空 payload 须 ok=false，got %q ok=%v", s, ok)
	}
	if s, ok := numericDiskToStr([]byte{0x00}); ok || s != "" {
		t.Fatalf("1B payload 须 ok=false，got %q ok=%v", s, ok)
	}
	// 长格式标志（flags=0）但仅 2B（缺 weight）→ ok=false。
	if s, ok := numericDiskToStr([]byte{0x00, 0x00}); ok || s != "" {
		t.Fatalf("长格式 2B 须 ok=false，got %q ok=%v", s, ok)
	}
	// 合法零：长格式 4B 头 ndigits=0 → "0", true。
	if s, ok := numericDiskToStr([]byte{0x00, 0x00, 0x00, 0x00}); !ok || s != "0" {
		t.Fatalf("合法零被拒：got %q ok=%v", s, ok)
	}
}

func TestV144NumericCorruptDatumHexAccounting(t *testing.T) {
	defer resetDefaultHits()()
	// 1B varlena 头 total=2（头 1B + payload 1B）→ 剥头后 payload<2。
	raw := []byte{0x05, 0x00}
	got := DecodeValue(NUMERICOID, raw)
	if want := `\x` + hex.EncodeToString(raw); got != want {
		t.Fatalf("短 numeric 须整值 hex 兜底：got=%q want=%q（旧实现静默造 0）", got, want)
	}
	if s := DefaultHitSnapshot(); !strings.Contains(s, "1700") {
		t.Fatalf("短 numeric 未登记降级计数：%q", s)
	}
}

func TestV144NumericArrayShortElemFailsWhole(t *testing.T) {
	defer resetDefaultHits()()
	// numeric[] 元素：1B varlena 头 total=2 + 1B payload（短）→ 整数组拒绝。
	shortElem := []byte{0x05, 0x00}
	raw := makeArray1D(NUMERICOID, shortElem)
	got := DecodeValue(1231, raw) // _numeric = 1231
	if want := `\x` + hex.EncodeToString(raw); !strings.EqualFold(got, want) {
		t.Fatalf("numeric[] 短元素不得输出伪正常数组：got=%q want=%q", got, want)
	}
}
