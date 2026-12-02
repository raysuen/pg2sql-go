package datatype

import (
	"encoding/binary"
	"strings"
	"testing"
)

// 实机 PG17.5 抓到的真实字节：int4multirange '{[1,3),[5,8)}'，datum 33 字节
func TestTmpMultiRangeReal(t *testing.T) {
	raw := []byte{67, 99, 17, 0, 0, 2, 0, 0, 0, 8, 0, 0, 0, 2, 2, 0, 0, 1, 0, 0, 0, 3, 0, 0, 0, 5, 0, 0, 0, 8, 0, 0, 0}
	got := DecodeValue(4451, raw)
	want := "{[1,3),[5,8)}"
	if got != want {
		t.Fatalf("得到 %q，期望 %q", got, want)
	}
}

func TestRangeRejectsTruncatedRequiredBounds(t *testing.T) {
	makeDatum := func(payload []byte) []byte {
		raw := make([]byte, 4, 4+len(payload))
		binary.LittleEndian.PutUint32(raw, uint32(4+len(payload))<<2)
		return append(raw, payload...)
	}
	oid := make([]byte, 4)
	binary.LittleEndian.PutUint32(oid, 3904)
	numericOID := make([]byte, 4)
	binary.LittleEndian.PutUint32(numericOID, 3906)
	bound := []byte{5, 0, 0, 0}
	cases := []struct {
		name    string
		oid     uint32
		payload []byte
	}{
		{"short_lower", 3904, append(append(append([]byte{}, oid...), 1, 2, 3), 0x10)},
		{"short_upper", 3904, append(append(append([]byte{}, oid...), bound...), 0)},
		{"truncated_numeric_varlena", 3906, append(append([]byte{}, numericOID...), 16, 0, 0, 0)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := makeDatum(tc.payload)
			if got := DecodeValue(tc.oid, raw); !strings.HasPrefix(got, `\x`) {
				t.Fatalf("截断的必填边界必须保留原始字节，得到 %q", got)
			}
		})
	}
}

func TestRangeNullBounds(t *testing.T) {
	bound := make([]byte, 4)
	binary.LittleEndian.PutUint32(bound, 5)
	cases := []struct {
		flags byte
		lo    []byte
		hi    []byte
		want  string
	}{
		{0x24, nil, bound, "(,5]"},
		{0x42, bound, nil, "[5,)"},
		{0x60, nil, nil, "(,)"},
	}
	for _, tc := range cases {
		raw := buildRangeDatum(3904, tc.lo, tc.hi, tc.flags)
		if got := DecodeValue(3904, raw); got != tc.want {
			t.Errorf("flags %#02x: got %q want %q", tc.flags, got, tc.want)
		}
	}

	raw := []byte{80, 0, 0, 0, 163, 17, 0, 0, 1, 0, 0, 0, 0x24, 0, 0, 0, 5, 0, 0, 0}
	if got := DecodeValue(4451, raw); got != "{(,5]}" {
		t.Fatalf("NULL lower multirange bound: got %q", got)
	}
}
