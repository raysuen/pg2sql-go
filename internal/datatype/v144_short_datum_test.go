// v1.4.4（八审 P2）：uuid/几何/aclitem 短 datum 记账回归。
//
// 这些定长类型不在 minDecoderWidth 表内（解码器自带长度守卫、短输入不 panic，
// 故不满足该表"宽度-1 必 panic"的契约）。旧守卫静默返回 ""（aclitem 返回 "oid:0"），
// corrupt/截断 datum 被无声吞掉、回灌必失败且无告警。修复后守卫改走 recordShortDatum
// （\x hex + ShortDatumSummary），与其余定长类型同一"不静默"口径，且覆盖数组/复合/
// nodetree 等绕过 DecodeValue 中央预检的调用点。
//
// Author: raysuen
package datatype

import (
	"encoding/hex"
	"strconv"
	"strings"
	"testing"
)

func TestV144ShortDatumAccounting(t *testing.T) {
	cases := []struct {
		oid   uint32
		width int
	}{
		{UUIDOID, 16}, // uuid
		{600, 16},     // point
		{601, 32},     // lseg
		{603, 32},     // box
		{628, 24},     // line
		{718, 24},     // circle
		{ACLITEMOID, 12},
	}
	_ = ShortDatumSummary() // 清零
	for _, c := range cases {
		raw := make([]byte, c.width-1)
		for i := range raw {
			raw[i] = byte(i + 1)
		}
		got := DecodeValue(c.oid, raw)
		want := "\\x" + hex.EncodeToString(raw)
		if got != want {
			t.Errorf("oid=%d 短 datum = %q, want %q（旧实现静默返回空串/oid:0）", c.oid, got, want)
		}
		// 合法宽度不得退化为 hex（回归保护）
		full := make([]byte, c.width)
		if s := DecodeValue(c.oid, full); strings.HasPrefix(s, "\\x") {
			t.Errorf("oid=%d 合法宽度 %d 被误判为短 datum: %q", c.oid, c.width, s)
		}
	}
	s := ShortDatumSummary()
	for _, c := range cases {
		if !strings.Contains(s, strconv.Itoa(int(c.oid))) {
			t.Errorf("ShortDatumSummary 未报出 oid=%d: %q", c.oid, s)
		}
	}
	if ShortDatumSummary() != "" {
		t.Error("ShortDatumSummary 未自清零")
	}
}
