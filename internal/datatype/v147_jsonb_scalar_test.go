package datatype

import "testing"

// v1.4.7 修复（B3-5）：PG 顶层标量根容器在磁盘上是 JB_FSCALAR|JB_FARRAY
// （0x50000001，count=1），PG jsonb_util.c IsAJsonbScalar 按位判定。
// 旧实现 flags == JB_FSCALAR 精确匹配不命中，'1'/'true'/"s"/1.5 全部
// 退化为 \x hex（回灌报错）。以下字节为 PG18.7 实库 pageinspect 取证
// （表 jt，j jsonb 列，t_data 已剥元组头与 varlena 头）。
func TestJsonbTopLevelScalarContainer(t *testing.T) {
	cases := []struct {
		name    string
		payload []byte
		want    string
	}{
		{"bool_true", []byte{0x01, 0x00, 0x00, 0x50, 0x00, 0x00, 0x00, 0xb0}, "true"},
		{"string", []byte{0x01, 0x00, 0x00, 0x50, 0x01, 0x00, 0x00, 0x80, 's'}, `"s"`},
		{"numeric_int", []byte{0x01, 0x00, 0x00, 0x50, 0x08, 0x00, 0x00, 0x90,
			0x20, 0x00, 0x00, 0x00, 0x00, 0x80, 0x01, 0x00}, "1"},
		{"numeric_frac", []byte{0x01, 0x00, 0x00, 0x50, 0x0a, 0x00, 0x00, 0x90,
			0x28, 0x00, 0x00, 0x00, 0x80, 0x80, 0x01, 0x00, 0x88, 0x13}, "1.5"},
	}
	for _, c := range cases {
		got, ok := jsonbContainerToTextChecked(c.payload)
		if !ok || got != c.want {
			t.Fatalf("%s: got (%q, ok=%v), want %q", c.name, got, ok, c.want)
		}
	}
}

// PG18 短 varlena 头（0x13 = 总长 9B）+ 标量容器，走完整 decodeJSONB 路径。
func TestDecodeJSONBTopLevelScalarShortVarlena(t *testing.T) {
	datum := []byte{0x13, 0x01, 0x00, 0x00, 0x50, 0x00, 0x00, 0x00, 0xb0}
	if got := decodeJSONB(datum); got != "true" {
		t.Fatalf("decodeJSONB scalar got %q, want %q", got, "true")
	}
}

// 标量标志但 count!=1 的坏数据保持拒绝（不输出半截容器）。
func TestJsonbScalarCountMustBeOne(t *testing.T) {
	bad := []byte{0x02, 0x00, 0x00, 0x50, 0x00, 0x00, 0x00, 0xb0, 0x00, 0x00, 0x00, 0xb0}
	if got, ok := jsonbContainerToTextChecked(bad); ok {
		t.Fatalf("scalar count=2 must be rejected, got %q", got)
	}
}
