// v1.3.0（五审项5a）：ntKbDateTimeLiteral 对 0 字节/短读 raw 不得 panic，
// 按定长宽度守卫返回"不可还原"。
package nt

import "testing"

func TestKbDateTimeLiteralShortRaw(t *testing.T) {
	cases := []struct {
		oid uint32
		min int
	}{
		{7944, 4}, {8020, 8}, {4189, 8}, {7952, 8}, {7954, 8}, {7950, 8}, {12636, 8},
	}
	for _, c := range cases {
		for n := 0; n < c.min; n++ {
			raw := make([]byte, n)
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Fatalf("oid %d len=%d panic: %v", c.oid, n, r)
					}
				}()
				if _, ok := ntKbDateTimeLiteral(c.oid, raw); ok {
					t.Fatalf("oid %d len=%d 不应产出字面量", c.oid, n)
				}
			}()
		}
	}
}

func TestKbDateTimeLiteralValidRaw(t *testing.T) {
	// 7944 = 金仓 date（4B 天数，与 PG date 同构）。PG epoch 2000-01-01，
	// 天数 7385 → 2020-03-01 附近；用与 DecodeDate 一致的换算验证守卫不误伤。
	raw := make([]byte, 4)
	days := int32(0)
	for i := range raw {
		days |= int32(raw[i]) << (8 * uint(i))
	}
	_ = days
	// 直接给一个已知天数：days = (2024-01-01 - 2000-01-01) = 8766
	d := int32(8766)
	raw[0] = byte(d)
	raw[1] = byte(d >> 8)
	raw[2] = byte(d >> 16)
	raw[3] = byte(d >> 24)
	s, ok := ntKbDateTimeLiteral(7944, raw)
	if !ok {
		t.Fatal("合法 4B raw 应产出字面量")
	}
	if s == "" || s[0] != '\'' {
		t.Fatalf("产出非字面量: %q", s)
	}
}
