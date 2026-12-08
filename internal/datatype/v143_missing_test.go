// v1.4.3（四审 P1）：atthasmissing 快速默认值 anyarray 解析回归测试。
//
// Author: raysuen
package datatype

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// mkAnyArray 构造 1 维 anyarray 的磁盘字节（4B varlena 头 + 20B 头 + 元素）。
func mkAnyArray(elem []byte, ndim, dim, lbound int, elemType uint32, dataoff uint32) []byte {
	payload := make([]byte, 20+len(elem))
	binary.LittleEndian.PutUint32(payload[0:], uint32(int32(ndim)))
	binary.LittleEndian.PutUint32(payload[4:], dataoff)
	binary.LittleEndian.PutUint32(payload[8:], elemType)
	binary.LittleEndian.PutUint32(payload[12:], uint32(int32(dim)))
	binary.LittleEndian.PutUint32(payload[16:], uint32(int32(lbound)))
	copy(payload[20:], elem)
	raw := make([]byte, 4+len(payload))
	binary.LittleEndian.PutUint32(raw[0:], uint32(len(raw))<<2) // 4B varlena 头，低 2 位 00
	copy(raw[4:], payload)
	return raw
}

func TestV143MissingElemFromArrayFixedLen(t *testing.T) {
	// int4 DEFAULT 7：定长元素裸 4 字节
	raw := mkAnyArray([]byte{7, 0, 0, 0}, 1, 1, 1, 23, 0)
	got := MissingElemFromArray(raw, 23, 4)
	want := []byte{7, 0, 0, 0}
	if !bytes.Equal(got, want) {
		t.Fatalf("int4 missing = %v, want %v", got, want)
	}

	// int8：数据区起点 raw+24 已满足 8 字节标称对齐（数组列 typalign='d'），
	// 元素直接在 payload 偏移 20 处，无需额外填充。
	raw8 := mkAnyArray([]byte{0, 0, 0, 0, 9, 0, 0, 0}, 1, 1, 1, 20, 0)
	if got := MissingElemFromArray(raw8, 20, 8); !bytes.Equal(got, []byte{0, 0, 0, 0, 9, 0, 0, 0}) {
		t.Fatalf("int8 missing = %v", got)
	}
}

func TestV143MissingElemFromArrayVarlena(t *testing.T) {
	// text 'abc'：4B 头 total=7 → header 7<<2=28
	text := make([]byte, 7)
	binary.LittleEndian.PutUint32(text[0:], uint32(len(text))<<2)
	copy(text[4:], "abc")
	raw := mkAnyArray(text, 1, 1, 1, 25, 0)
	got := MissingElemFromArray(raw, 25, -1)
	if !bytes.Equal(got, text) {
		t.Fatalf("text missing = %v, want %v", got, text)
	}
}

func TestV143MissingElemFromArrayRejectsMalformed(t *testing.T) {
	elem := []byte{7, 0, 0, 0}
	cases := []struct {
		name string
		raw  []byte
	}{
		{"元素类型不符", mkAnyArray(elem, 1, 1, 1, 25, 0)},
		{"含NULL位图", mkAnyArray(elem, 1, 1, 1, 23, 25)},
		{"下界非1", mkAnyArray(elem, 1, 1, 0, 23, 0)},
		{"维数非1", mkAnyArray(elem, 2, 1, 1, 23, 0)},
		{"维度大小为0", mkAnyArray(elem, 1, 0, 1, 23, 0)},
		{"截断", mkAnyArray(elem, 1, 1, 1, 23, 0)[:24]},
	}
	for _, c := range cases {
		if got := MissingElemFromArray(c.raw, 23, 4); got != nil {
			t.Errorf("%s: 应拒绝，得到 %v", c.name, got)
		}
	}
	if got := MissingElemFromArray(nil, 23, 4); got != nil {
		t.Errorf("空输入应拒绝，得到 %v", got)
	}
}
