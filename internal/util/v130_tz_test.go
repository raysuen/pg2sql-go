// v1.3.0（五审项5b）：IANA 兜底表时区单位统一（秒）。
// 缺陷背景：原表 Kolkata/Kathmandu 写秒、其余写小时，出口统一 ×3600
// 把 Kolkata 放大 3600 倍（+5:30 → +3.26 年）。
package util

import "testing"

func TestParseTZOffsetKnownHalfHourZones(t *testing.T) {
	want := map[string]int64{
		"Asia/Kolkata":   (5*3600 + 30*60) * 1e6,
		"Asia/Kathmandu": (5*3600 + 45*60) * 1e6,
		"Asia/Shanghai":  8 * 3600 * 1e6,
		"Asia/Tokyo":     9 * 3600 * 1e6,
		"UTC":            0,
	}
	for name, w := range want {
		got, ok := ParseTZOffset(name)
		if !ok {
			t.Fatalf("%s 解析失败", name)
		}
		if got != w {
			t.Fatalf("%s = %d µs, want %d µs（差 %.1f 倍）", name, got, w, float64(got)/float64(w))
		}
	}
}

func TestParseTZOffsetNumeric(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"+05:30", (5*3600 + 30*60) * 1e6},
		{"+08", 8 * 3600 * 1e6},
		{"-0330", -((3*3600 + 30*60) * 1e6)},
	}
	for _, c := range cases {
		if v, ok := ParseTZOffset(c.in); !ok || v != c.want {
			t.Fatalf("%s = %d/%v, want %d", c.in, v, ok, c.want)
		}
	}
}
