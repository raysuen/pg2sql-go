package datatype

import (
	"encoding/binary"
	"encoding/hex"
	"testing"
)

func TestDecodeCompositePreservesPhysicalSlotsAcrossDropAndAdd(t *testing.T) {
	oldDefs, oldAttrs := DynamicTypeDefs, CompositeAttrs
	t.Cleanup(func() { DynamicTypeDefs, CompositeAttrs = oldDefs, oldAttrs })

	const typeOID = uint32(94001)
	const relOID = uint32(94002)
	DynamicTypeDefs = map[uint32]*TypeDef{typeOID: {OID: typeOID, Type: 'c', TypRelid: relOID}}

	body := make([]byte, 23+3*4)
	binary.LittleEndian.PutUint32(body[0:], uint32(len(body)))
	binary.LittleEndian.PutUint32(body[8:], typeOID)
	binary.LittleEndian.PutUint16(body[14:], 3)
	body[18] = 27
	for i, value := range []uint32{11, 22, 33} {
		binary.LittleEndian.PutUint32(body[23+i*4:], value)
	}
	raw := make([]byte, 4+len(body))
	binary.LittleEndian.PutUint32(raw, uint32(len(body))<<2)
	copy(raw[4:], body)

	intAttr := func(num int, dropped bool) *AttrRow {
		return &AttrRow{AttNum: num, AttName: string(rune('a' + num - 1)), AttTypID: 23, AttLen: 4, AttAlign: "i", AttIsDropped: dropped}
	}
	CompositeAttrs = map[uint32][]*AttrRow{
		relOID: {intAttr(1, false), intAttr(2, true), intAttr(3, false)},
	}
	if got := DecodeComposite(typeOID, raw); got != "(11,33)" {
		t.Fatalf("dropped physical slot decoded as live value: %q", got)
	}

	CompositeAttrs[relOID] = append(CompositeAttrs[relOID], intAttr(4, false))
	if got := DecodeComposite(typeOID, raw); got != "(11,33,)" {
		t.Fatalf("new trailing attribute must decode as NULL: %q", got)
	}
}

func TestDecodeCompositeMalformedVarlenaFailsClosed(t *testing.T) {
	oldDefs, oldAttrs := DynamicTypeDefs, CompositeAttrs
	t.Cleanup(func() { DynamicTypeDefs, CompositeAttrs = oldDefs, oldAttrs })

	const typeOID = uint32(94003)
	const relOID = uint32(94004)
	DynamicTypeDefs = map[uint32]*TypeDef{typeOID: {OID: typeOID, Type: 'c', TypRelid: relOID}}
	CompositeAttrs = map[uint32][]*AttrRow{
		relOID: {
			{AttNum: 1, AttName: "id", AttTypID: 23, AttLen: 4, AttAlign: "i"},
			{AttNum: 2, AttName: "val", AttTypID: 25, AttLen: -1, AttAlign: "i"},
		},
	}

	body := make([]byte, 23+4+3)
	binary.LittleEndian.PutUint32(body[0:], uint32(len(body)))
	binary.LittleEndian.PutUint32(body[8:], typeOID)
	binary.LittleEndian.PutUint16(body[14:], 2)
	body[18] = 27
	binary.LittleEndian.PutUint32(body[23:], 1)
	copy(body[27:], []byte{0xFE, 'a', 'b'}) // 1B varlena 声明总长 127，实际仅有 3 字节。
	raw := make([]byte, 4+len(body))
	binary.LittleEndian.PutUint32(raw, uint32(len(body))<<2)
	copy(raw[4:], body)

	want := `\x` + hex.EncodeToString(raw)
	got := DecodeComposite(typeOID, raw)
	if got == "(1,)" {
		t.Fatalf("malformed second field produced partial record: %q", got)
	}
	if got != want {
		t.Fatalf("malformed composite must fail closed to whole-datum hex: got %q, want %q", got, want)
	}
}

func TestCompositeDomainArrayElement(t *testing.T) {
	oldDefs, oldAttrs := DynamicTypeDefs, CompositeAttrs
	t.Cleanup(func() { DynamicTypeDefs, CompositeAttrs = oldDefs, oldAttrs })

	const typeOID = uint32(95101)
	const domainOID = uint32(95103)
	const relOID = uint32(95102)
	DynamicTypeDefs = map[uint32]*TypeDef{
		typeOID:   {OID: typeOID, Type: 'c', TypRelid: relOID},
		domainOID: {OID: domainOID, Type: 'd', Base: typeOID, Len: -1},
	}
	CompositeAttrs = map[uint32][]*AttrRow{
		relOID: {{AttNum: 1, AttName: "x", AttTypID: 23, AttLen: 4, AttAlign: "i"}},
	}

	body := make([]byte, 27)
	binary.LittleEndian.PutUint32(body[0:], uint32(len(body)))
	binary.LittleEndian.PutUint32(body[8:], typeOID)
	binary.LittleEndian.PutUint16(body[14:], 1)
	body[18] = 27
	binary.LittleEndian.PutUint32(body[23:], 42)
	elem := make([]byte, 4+len(body))
	binary.LittleEndian.PutUint32(elem, uint32(len(elem))<<2)
	copy(elem[4:], body)

	raw := wrapShort(arrPayload(1, 0, domainOID, []int32{1}, []int32{1}, nil, elem))
	if got := DecodeArray(raw); got != "{(42)}" {
		t.Fatalf("composite domain array: got %q", got)
	}
}
