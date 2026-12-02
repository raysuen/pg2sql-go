package datatype

// v1.4.1 回归：域/自定义 base 类型经 DynamicDecoders 派发时，短 datum 也必须
// 命中定长预检并降级为 \x，而不是直接喂给 decodeInt4 越界 panic。

import (
	"encoding/binary"
	"strings"
	"testing"
)

func TestV141DynamicDecoderShortInput(t *testing.T) {
	oldDyn, oldW := DynamicDecoders, dynamicDecoderWidths
	defer func() { DynamicDecoders, dynamicDecoderWidths = oldDyn, oldW }()

	DynamicDecoders = map[uint32]func([]byte) string{90001: decodeInt4}
	dynamicDecoderWidths = map[uint32]int{90001: 4}

	// 2 字节 < int4 宽度 4：应降级为十六进制而非 panic
	got := DecodeValue(90001, []byte{0x01, 0x02})
	if !strings.HasPrefix(got, "\\x") {
		t.Fatalf("短 datum 应降级为 \\x，got %q", got)
	}
	// 正常长度仍正确解码
	if got := DecodeValue(90001, []byte{7, 0, 0, 0}); got != "7" {
		t.Fatalf("正常长度应解码为 7，got %q", got)
	}
}

func TestDomainVarlenaArrayElementsUseFullDatum(t *testing.T) {
	oldDefs, oldDec := DynamicTypeDefs, DynamicDecoders
	defer func() { DynamicTypeDefs, DynamicDecoders = oldDefs, oldDec }()

	const textDomain = uint32(95001)
	const numericDomain = uint32(95002)
	const rangeDomain = uint32(95003)
	DynamicTypeDefs = map[uint32]*TypeDef{
		textDomain:    {OID: textDomain, Type: 'd', Base: 25, Len: -1},
		numericDomain: {OID: numericDomain, Type: 'd', Base: 1700, Len: -1},
		rangeDomain:   {OID: rangeDomain, Type: 'd', Base: 3904, Len: -1},
	}
	DynamicDecoders = map[uint32]func([]byte) string{
		textDomain:    DecodeVarlenaText,
		numericDomain: DecodeNumeric,
		rangeDomain:   Decoders[3904],
	}

	textElems := append(wrapShort([]byte("alpha")), wrapShort([]byte("beta"))...)
	textRaw := wrapShort(arrPayload(1, 0, textDomain, []int32{2}, []int32{1}, nil, textElems))
	if got := DecodeArray(textRaw); got != "{alpha,beta}" {
		t.Fatalf("text domain array: got %q", got)
	}

	longText := make([]byte, 4+5)
	binary.LittleEndian.PutUint32(longText, uint32(len(longText))<<2)
	copy(longText[4:], "alpha")
	longRaw := mkArrRaw(1, 0, textDomain, []int32{1}, []int32{1})
	longRaw = append(longRaw, longText...)
	binary.LittleEndian.PutUint32(longRaw, uint32(len(longRaw))<<2)
	if got := DecodeArray(longRaw); got != "{alpha}" {
		t.Fatalf("4B text domain array: got %q", got)
	}

	numeric := wrapShort(numericPayload(false, 0, 2, []uint16{1, 2500}))
	numericRaw := wrapShort(arrPayload(1, 0, numericDomain, []int32{1}, []int32{1}, nil, numeric))
	if got := DecodeArray(numericRaw); got != "{1.25}" {
		t.Fatalf("numeric domain array: got %q", got)
	}

	bound := make([]byte, 4)
	binary.LittleEndian.PutUint32(bound, 5)
	rangeValue := buildRangeDatum(3904, bound, nil, 0x02|0x10)
	rangeRaw := wrapShort(arrPayload(1, 0, rangeDomain, []int32{1}, []int32{1}, nil, rangeValue))
	if got := DecodeArray(rangeRaw); got != `{"[5,)"}` {
		t.Fatalf("range domain array: got %q", got)
	}
}
