// v1.4.6（B2b-3）：损坏的 path/polygon/inet/cidr 与短 macaddr(8) 必须失败关闭。
// 旧实现对内部坏 payload 静默返回空串，既不计数也不告警，回灌必失败且产物不可恢复。
package datatype

import (
	"encoding/binary"
	"strings"
	"testing"
)

func TestV146CorruptGeometryFailClosed(t *testing.T) {
	// 完整 varlena 头 + 截断/非法 payload：绕过 DecodeValue 的入口头校验，
	// 直接覆盖各解码器内部的损坏分支。
	varlena := func(payload []byte) []byte {
		b := make([]byte, 4+len(payload))
		binary.LittleEndian.PutUint32(b, uint32(len(b))<<2)
		copy(b[4:], payload)
		return b
	}
	cases := []struct {
		name string
		oid  uint32
		raw  []byte
	}{
		{"path/payload-short", 602, varlena([]byte{1, 0, 0, 0})},
		{"polygon/payload-short", 604, varlena([]byte{1, 0, 0, 0})},
		{"inet/bad-family", INETOID, varlena([]byte{9, 32, 1, 2, 3, 4})},
		{"cidr/bad-family", CIDROID, varlena([]byte{9, 32, 1, 2, 3, 4})},
	}
	for _, c := range cases {
		if got := DecodeValue(c.oid, c.raw); !strings.HasPrefix(got, `\x`) {
			t.Errorf("%s => %q，期望十六进制原文", c.name, got)
		}
	}
	_ = DefaultHitSummary() // 清零，避免污染后续用例
}

func TestV146ShortMacaddrAccounting(t *testing.T) {
	_ = ShortDatumSummary()
	if got := decodeMacaddr([]byte{1, 2, 3}); !strings.HasPrefix(got, `\x`) {
		t.Errorf("macaddr 短值 = %q，期望十六进制原文", got)
	}
	if got := decodeMacaddr8([]byte{1, 2, 3}); !strings.HasPrefix(got, `\x`) {
		t.Errorf("macaddr8 短值 = %q，期望十六进制原文", got)
	}
	if s := ShortDatumSummary(); !strings.Contains(s, "829") || !strings.Contains(s, "774") {
		t.Errorf("短值汇总缺少 829/774: %q", s)
	}
}
