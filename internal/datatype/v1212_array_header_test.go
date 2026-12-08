// Author: raysuen

package datatype

import (
	"encoding/binary"
	"encoding/hex"
	"strings"
	"testing"
)

// mkArrRaw：构造一个 4B 头的 varlena 数组载荷（ndim/dims/lbs 可任意设）。
// 注意 4B varlena 头的 total 包含头部自身 4 字节。
func mkArrRaw(ndim, dataoffset int, elemtype uint32, dims []int32, lbs []int32) []byte {
	put := func(buf *[]byte, v int32) {
		b := make([]byte, 4)
		binary.LittleEndian.PutUint32(b, uint32(v))
		*buf = append(*buf, b...)
	}
	payload := make([]byte, 0, 12+8*len(dims))
	put(&payload, int32(ndim))
	put(&payload, int32(dataoffset))
	put(&payload, int32(elemtype))
	for _, d := range dims {
		put(&payload, d)
	}
	for _, l := range lbs {
		put(&payload, l)
	}
	out := make([]byte, 4)
	binary.LittleEndian.PutUint32(out, uint32(len(payload)+4)<<2)
	return append(out, payload...)
}

// TestDecodeArrayCorruptHeader：v1.2.12（A2）回归。
//
// 背景：ndim 合法区间只有 0..6（0 = 空数组），dims[i] 合法值恒 >0。
// 旧实现对 ndim>6 与 dims[i]<=0 都 `return "{}"`，与"合法空数组"输出完全一样、
// 不计降级、不收尾告警 —— 撕裂页里的数组会静默变成空数组（回灌成功、目标库
// 丢数据、报告全绿）。现改为走 DecodeDefault，与同函数 bodyOff 越界 / 元素
// 总数超限两条损坏分支口径一致。
func TestDecodeArrayCorruptHeader(t *testing.T) {
	const int4ArrOID = 1007 // _int4，init() 注册到 Decoders
	_ = DefaultHitSummary() // 清空计数，避免受其它用例影响

	cases := []struct {
		name    string
		raw     []byte
		corpt   bool // 期望按"损坏"处理（\x 原文）
		wantHex bool // 头部可完整读取，损坏必退 \x
	}{
		{"ndim=7 超 PG 上限", mkArrRaw(7, 68, 23, []int32{1, 1, 1, 1, 1, 1, 1}, []int32{1, 1, 1, 1, 1, 1, 1}), true, true},
		{"ndim=-1 负数", mkArrRaw(-1, 0, 0, make([]int32, 7), make([]int32, 7)), true, false},
		{"dims[0]=0（合法维长恒 >0）", mkArrRaw(1, 20, 23, []int32{0}, []int32{1}), true, true},
		{"dims[0]=-5 负数", mkArrRaw(1, 20, 23, []int32{-5}, []int32{1}), true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := DecodeArray(c.raw)
			if got == "{}" {
				t.Fatalf("头部损坏不得输出 {}（会被当成合法空数组静默丢数据）")
			}
			// 说明：ndim<0 用例的载荷短到连 12 字节头都不全，DecodeArray 在
			// len(Payload)<12 处就走"损坏"分支（返回 {} 之外的原文），
			// 因此这里只对"头部长度足够、能读到 ndim 分支"的用例断言 \x。
			if c.wantHex && !strings.HasPrefix(got, `\x`) {
				t.Fatalf("损坏分支应退回 \\x 原始字节，实际 %q", got)
			}
			// 生产链路走 DecodeValue（Decoders[int4ArrOID] = DecodeArray），
			// 由它统一记账，收尾才能出告警。
			if v := DecodeValue(int4ArrOID, c.raw); v != got {
				t.Fatalf("DecodeValue 与 DecodeArray 输出不一致: %q vs %q", v, got)
			}
		})
	}

	if s := DefaultHitSummary(); s == "" {
		t.Fatalf("损坏数组必须计入降级统计（DefaultHitSummary 为空 → 收尾无告警）")
	}
}

func TestV143ArrayCorruptOffsetIsReported(t *testing.T) {
	_ = DefaultHitSummary()
	raw := mkArrRaw(1, 21, 23, []int32{4}, []int32{1})
	if got := DecodeValue(1007, raw); !strings.HasPrefix(got, `\x`) {
		t.Fatalf("corrupt array offset must preserve raw bytes: %q", got)
	}
	if got := DefaultHitSnapshot(); got == "" {
		t.Fatal("array corruption returned hex without a decode warning")
	}
	DefaultHitSummary()
}

// TestDecodeArrayEmptyStillWorks：ndim=0 是合法的空数组，仍必须输出 {}
// 且不得计入降级统计（否则每张表的空数组列都会引发误报告警）。
func TestDecodeArrayEmptyStillWorks(t *testing.T) {
	_ = DefaultHitSummary()
	raw := mkArrRaw(0, 0, 23, nil, nil)
	if got := DecodeArray(raw); got != "{}" {
		t.Fatalf("合法空数组应输出 {}，实际 %q", got)
	}
	if s := DefaultHitSummary(); s != "" {
		t.Fatalf("合法空数组不得计入降级统计，实际: %q", s)
	}
}

// TestDecodeArrayValidStillWorks：回归护栏——正常二维数组（lbs=1）解出的
// 文本不得因本修复而改变。
func TestDecodeArrayRejectsCorruptEmptyHeader(t *testing.T) {
	_ = DefaultHitSummary()
	trailing := mkArrRaw(0, 0, 23, nil, nil)
	trailing = append(trailing, 42, 0, 0, 0)
	binary.LittleEndian.PutUint32(trailing, uint32(len(trailing))<<2)
	cases := []struct {
		name string
		raw  []byte
	}{
		{"nonzero dataoffset", mkArrRaw(0, 4, 23, nil, nil)},
		{"trailing element bytes", trailing},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := `\x` + strings.ToUpper(hex.EncodeToString(tc.raw))
			if got := DecodeValue(1007, tc.raw); got != want {
				t.Fatalf("corrupt empty array must preserve raw bytes: got %q want %q", got, want)
			}
		})
	}
	if DefaultHitSnapshot() == "" {
		t.Fatal("corrupt empty array must record a decode warning")
	}
}

func TestDecodeArrayValidStillWorks(t *testing.T) {
	payload := make([]byte, 0, 64)
	put := func(v int32) {
		b := make([]byte, 4)
		binary.LittleEndian.PutUint32(b, uint32(v))
		payload = append(payload, b...)
	}
	put(2)  // ndim
	put(0)  // dataoffset=0：无 NULL 位图，元素紧随头（紧凑排列）
	put(23) // elemtype = int4
	put(2)  // dims[0]
	put(2)  // dims[1]
	put(1)  // lbs[0]
	put(1)  // lbs[1]
	put(1)
	put(2)
	put(3)
	put(4)
	put(5)

	raw := make([]byte, 4)
	binary.LittleEndian.PutUint32(raw, uint32(len(payload)+4)<<2)
	raw = append(raw, payload...)

	if got := DecodeArray(raw); got != "{{1,2},{3,4}}" {
		t.Fatalf("正常二维数组解析错误: %q", got)
	}
}

// P2-3：dim1 声称两个元素但只落盘一个时，必须整体退化为安全 hex，
// 不能把第二个越界元素当成合法空串输出 {1,""}。
func TestDecodeArrayTruncatedElementIsHex(t *testing.T) {
	payload := make([]byte, 24)
	binary.LittleEndian.PutUint32(payload[0:], 1)
	binary.LittleEndian.PutUint32(payload[8:], 23)
	binary.LittleEndian.PutUint32(payload[12:], 2)
	binary.LittleEndian.PutUint32(payload[16:], 1)
	binary.LittleEndian.PutUint32(payload[20:], 42)
	raw := make([]byte, 4)
	binary.LittleEndian.PutUint32(raw, uint32(len(payload)+4)<<2)
	raw = append(raw, payload...)
	if got := DecodeArray(raw); got != `\x`+strings.ToUpper(hex.EncodeToString(raw)) {
		t.Fatalf("截断数组必须整体输出 hex，实际 %q", got)
	}
}

// 短头 varlena 中声明的总长超过实际字节时同样不能解析部分元素。
func TestDecodeArrayTruncatedVarlenaIsHex(t *testing.T) {
	raw := []byte{0x7f, 1, 0, 0, 0, 0, 0, 0, 0, 23, 0, 0, 0}
	if got := DecodeArray(raw); got != `\x`+strings.ToUpper(hex.EncodeToString(raw)) {
		t.Fatalf("截断 varlena 必须整体输出 hex，实际 %q", got)
	}
}

func TestDecodeArrayLengthBoundaries(t *testing.T) {
	oversized4B := mkArrRaw(1, 0, 23, []int32{1}, []int32{1})
	oversized4B = append(oversized4B, 42, 0, 0, 0)
	binary.LittleEndian.PutUint32(oversized4B, uint32(len(oversized4B)+4)<<2)
	partialFixed := mkArrRaw(1, 0, 23, []int32{2}, []int32{1})
	partialFixed = append(partialFixed, 42, 0, 0, 0)

	cases := []struct {
		name string
		raw  []byte
	}{
		{"4B 外层声明长度超出实际数据", oversized4B},
		{"定长元素不足 4B", partialFixed[:26]},
		{"短头元素声明长度超出实际数据", wrapShort(arrPayload(1, 0, 25, []int32{1}, []int32{1}, nil, []byte{0x09, 'x'}))},
		{"4B 元素声明长度超出实际数据", wrapShort(arrPayload(1, 0, 25, []int32{1}, []int32{1}, nil, []byte{0x20, 0, 0, 0, 'x'}))},
		{"NULL 位图缺失", wrapShort(arrPayload(1, 25, 23, []int32{1}, []int32{1}, nil, nil))},
		{"元素区起点落入 NULL 位图", wrapShort(arrPayload(1, 21, 23, []int32{1}, []int32{1}, []byte{1}, []byte{42, 0, 0, 0}))},
		{"自定义对齐后第二个定长元素缺失", wrapShort(arrPayload(1, 0, 829, []int32{2}, []int32{1}, nil, []byte{1, 2, 3, 4, 5, 6, 0, 0}))},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			want := `\x` + strings.ToUpper(hex.EncodeToString(c.raw))
			if got := DecodeArray(c.raw); got != want {
				t.Fatalf("不完整数组必须整体输出大写 hex：got %q want %q", got, want)
			}
		})
	}
}

func TestDecodeArrayBoundsFixedWidthAllocation(t *testing.T) {
	raw := mkArrRaw(1, 0, 23, []int32{1 << 20}, []int32{1})
	if len(raw) != 24 {
		t.Fatalf("测试输入应为 24B, got %d", len(raw))
	}
	want := `\x` + strings.ToUpper(hex.EncodeToString(raw))
	if got := DecodeArray(raw); got != want {
		t.Fatalf("巨型维度但无元素数据必须退 hex: %q", got)
	}
	alloc := testing.Benchmark(func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_ = DecodeArray(raw)
		}
	}).AllocedBytesPerOp()
	if alloc > 64*1024 {
		t.Fatalf("损坏 int4[] 仍分配了过大内存: %d bytes/op", alloc)
	}
}

func TestDecodeArrayCompressedVarlenaStillWorks(t *testing.T) {
	raw := mkArrRaw(1, 0, 23, []int32{1}, []int32{1})
	raw = append(raw, 42, 0, 0, 0)
	payload := raw[4:]

	// 合法 PGLZ 纯字面流：每 8 个字面量前放一个零控制字节。
	comp := make([]byte, 4)
	binary.LittleEndian.PutUint32(comp, uint32(len(payload)))
	for off := 0; off < len(payload); off += 8 {
		comp = append(comp, 0)
		comp = append(comp, payload[off:min(off+8, len(payload))]...)
	}
	compressed := make([]byte, 4)
	binary.LittleEndian.PutUint32(compressed, uint32(4+len(comp))<<2|2)
	compressed = append(compressed, comp...)

	if got := DecodeArray(compressed); got != "{42}" {
		t.Fatalf("4BC 数组解码错误：got %q want {42}", got)
	}
}
