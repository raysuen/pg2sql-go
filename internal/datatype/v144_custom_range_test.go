package datatype

// v1.4.4（十审 P2）：自定义 range/multirange 动态注册回归。
//
// 此前全库无 pg_range 扫描，rangeSubtypes 仅硬编码 6 个内置 range，
// CREATE TYPE AS RANGE 列整列退化 \x hex，range_in/multirange_in 回灌必失败。
// 这里钉死：RebuildDynamicDecoders 据 RangeDefs 注册 range/multirange 解码器，
// 标量/域 over range/数组 of range/multirange 均按 range_out 文本输出，
// 且换代时动态条目被清除（内置 6 range 恒保留）。

import (
	"encoding/binary"
	"math"
	"testing"
)

func v144F8(v float64) []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, math.Float64bits(v))
	return b
}

// v144RangeScan 构造一个 float8 自定义 range（16389）+ multirange（16387）
// + range 数组（16390）+ 域 over range（16400）的目录扫描结果。
func v144RangeScan() *DynamicScan {
	return &DynamicScan{
		TypeDefs: map[uint32]*TypeDef{
			701:   {OID: 701, Name: "float8", Type: 'b', Len: 8, Align: 'd', ByVal: true},
			16389: {OID: 16389, Name: "floatrange", Type: 'r', Len: -1, Align: 'd', Array: 16390},
			16387: {OID: 16387, Name: "floatmultirange", Type: 'm', Len: -1, Align: 'd'},
			16390: {OID: 16390, Name: "_floatrange", Type: 'b', Len: -1, Align: 'd', Elem: 16389},
			16400: {OID: 16400, Name: "frdomain", Type: 'd', Len: -1, Align: 'd', Base: 16389},
		},
		RangeDefs: map[uint32]RangeDef{
			16389: {Subtype: 701, MultitypID: 16387},
		},
	}
}

func TestV144CustomRangeScalarAndDomain(t *testing.T) {
	defer resetDefaultHits()()
	RebuildDynamicDecoders(v144RangeScan())
	t.Cleanup(func() { RebuildDynamicDecoders(&DynamicScan{}) })

	cases := []struct {
		name  string
		lo    []byte
		hi    []byte
		flags byte
		want  string
	}{
		{"inclusive_lower", v144F8(1.5), v144F8(3.5), 0x02, "[1.5,3.5)"},
		{"both_inclusive", v144F8(1), v144F8(2), 0x02 | 0x04, "[1,2]"},
		{"both_exclusive", v144F8(1), v144F8(2), 0x00, "(1,2)"},
		{"empty", nil, nil, 0x01, "empty"},
		{"lower_inf", nil, v144F8(3.5), 0x08, "(,3.5)"},
		{"upper_inf", v144F8(1.5), nil, 0x02 | 0x10, "[1.5,)"},
		{"both_inf", nil, nil, 0x08 | 0x10, "(,)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			raw := buildRangeDatum(16389, c.lo, c.hi, c.flags)
			if got := DecodeValue(16389, raw); got != c.want {
				t.Fatalf("range: got %q want %q", got, c.want)
			}
			// 域 over range 必须命中同一解码器（域循环在 range 注册之后）。
			if got := DecodeValue(16400, raw); got != c.want {
				t.Fatalf("domain over range: got %q want %q", got, c.want)
			}
		})
	}
	if s := DefaultHitSnapshot(); s != "" {
		t.Fatalf("correctly decoded custom range must not record default hits: %s", s)
	}
}

// v144BuildMultiRange 按 PG multirangetypes.c 布局构造 multirange datum。
// items 区内容解码器不读取（仅用 flagsOff/boundsOff），置零即可。
func v144BuildMultiRange(mrOID, rangeOID uint32, align int, bounds [][2][]byte, flags []byte) []byte {
	n := len(flags)
	if n == 0 {
		raw := make([]byte, 12) // 4B varlena 头 + 4B mrOID + 4B n=0
		binary.LittleEndian.PutUint32(raw[0:], 12<<2)
		binary.LittleEndian.PutUint32(raw[4:], mrOID)
		return raw
	}
	flagsOff := 8 + 4*(n-1)
	boundsOff := pgAlignNominal(12+4*(n-1)+n, align) - 4
	p := make([]byte, boundsOff)
	binary.LittleEndian.PutUint32(p[0:], mrOID)
	binary.LittleEndian.PutUint32(p[4:], uint32(n))
	for i := 0; i < n; i++ {
		p[flagsOff+i] = flags[i]
	}
	pos := boundsOff
	for i := 0; i < n; i++ {
		if flags[i]&0x01 != 0 {
			continue
		}
		for _, bd := range bounds[i] {
			if bd == nil {
				continue
			}
			d := pgAlignNominal(pos+4, align)
			pos = d - 4
			for len(p) < pos {
				p = append(p, 0)
			}
			p = append(p, bd...)
			pos = len(p)
		}
	}
	raw := make([]byte, 4+len(p))
	binary.LittleEndian.PutUint32(raw[0:], uint32(len(raw))<<2)
	copy(raw[4:], p)
	return raw
}

func TestV144CustomMultirange(t *testing.T) {
	RebuildDynamicDecoders(v144RangeScan())
	t.Cleanup(func() { RebuildDynamicDecoders(&DynamicScan{}) })

	// {[1,2),[3,4)}：两个 float8 range，flags 各 0x02（LB_INC）。
	bounds := [][2][]byte{
		{v144F8(1), v144F8(2)},
		{v144F8(3), v144F8(4)},
	}
	raw := v144BuildMultiRange(16387, 16389, 8, bounds, []byte{0x02, 0x02})
	if got := DecodeValue(16387, raw); got != "{[1,2),[3,4)}" {
		t.Fatalf("multirange: got %q want {[1,2),[3,4)}", got)
	}
	// 空 multirange {}。
	empty := v144BuildMultiRange(16387, 16389, 8, nil, nil)
	if got := DecodeValue(16387, empty); got != "{}" {
		t.Fatalf("empty multirange: got %q want {}", got)
	}
}

// v144BuildRangeArray 构造 range 数组（varlena 元素，按元素 typalign 对齐）。
func v144BuildRangeArray(elemOID uint32, align int, elems [][]byte) []byte {
	const bodyOff = 20 // 12 + 8*1
	p := make([]byte, bodyOff)
	binary.LittleEndian.PutUint32(p[0:], 1) // ndim
	binary.LittleEndian.PutUint32(p[4:], 0) // dataoffset（无 NULL）
	binary.LittleEndian.PutUint32(p[8:], elemOID)
	binary.LittleEndian.PutUint32(p[12:], uint32(len(elems)))
	binary.LittleEndian.PutUint32(p[16:], 1) // lbound
	pos := bodyOff
	for _, e := range elems {
		d := pgAlignNominal(pos+4, align)
		pos = d - 4
		for len(p) < pos {
			p = append(p, 0)
		}
		p = append(p, e...)
		pos = len(p)
	}
	raw := make([]byte, 4+len(p))
	binary.LittleEndian.PutUint32(raw[0:], uint32(len(raw))<<2)
	copy(raw[4:], p)
	return raw
}

func TestV144CustomRangeArray(t *testing.T) {
	RebuildDynamicDecoders(v144RangeScan())
	t.Cleanup(func() { RebuildDynamicDecoders(&DynamicScan{}) })

	elems := [][]byte{
		buildRangeDatum(16389, v144F8(1.5), v144F8(3.5), 0x02),
		buildRangeDatum(16389, v144F8(4.5), v144F8(6.5), 0x02),
	}
	raw := v144BuildRangeArray(16389, 8, elems)
	want := `{"[1.5,3.5)","[4.5,6.5)"}`
	if got := DecodeValue(16390, raw); got != want {
		t.Fatalf("range array: got %q want %q", got, want)
	}
}

func TestV144CustomRangeResetIsolation(t *testing.T) {
	RebuildDynamicDecoders(v144RangeScan())
	if _, ok := rangeSubtypes[16389]; !ok {
		t.Fatal("custom range not registered")
	}
	if _, ok := multiRangeRanges[16387]; !ok {
		t.Fatal("custom multirange not registered")
	}
	// 换代：空扫描必须清除动态条目，内置 range 恒保留。
	RebuildDynamicDecoders(&DynamicScan{})
	if _, ok := rangeSubtypes[16389]; ok {
		t.Fatal("dynamic range survived rebuild")
	}
	if _, ok := multiRangeRanges[16387]; ok {
		t.Fatal("dynamic multirange survived rebuild")
	}
	if _, ok := rangeSubtypes[3904]; !ok {
		t.Fatal("built-in int4range must survive rebuild")
	}
	if _, ok := multiRangeRanges[4451]; !ok {
		t.Fatal("built-in int4multirange must survive rebuild")
	}
}
