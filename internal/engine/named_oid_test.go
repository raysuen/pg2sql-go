package engine

import (
	"encoding/binary"
	"testing"

	"pg2sql/internal/datatype"
)

func TestFIntText(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
		want string
		ok   bool
	}{
		{name: "missing"},
		{name: "truncated", raw: make([]byte, 7)},
		{name: "int64 min", raw: make([]byte, 8), want: "-9223372036854775808", ok: true},
	}
	cases[2].raw[7] = 0x80
	raw16 := make([]byte, 16)
	binary.LittleEndian.PutUint64(raw16[:8], 223372036854775807)
	binary.LittleEndian.PutUint64(raw16[8:], 9)
	cases = append(cases, struct {
		name string
		raw  []byte
		want string
		ok   bool
	}{name: "kingbase int16", raw: raw16, want: "9223372036854775807", ok: true})
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := FIntText(map[string][]byte{"v": tt.raw}, "v")
			if got != tt.want || ok != tt.ok {
				t.Fatalf("got %q, %v; want %q, %v", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestParseNamedTupleOIDLayouts(t *testing.T) {
	physicalCols := []NamedCol{
		{Name: "oid", AttNum: 1, ColLen: datatype.ColLen{AttLen: 4, AttAlign: "i"}},
		{Name: "namespace", AttNum: 2, ColLen: datatype.ColLen{AttLen: 4, AttAlign: "i"}},
		{Name: "name", AttNum: 3, ColLen: datatype.ColLen{IsVarlena: true, AttAlign: "i"}},
	}
	metadataCols := append([]NamedCol(nil), physicalCols...)
	tests := []struct {
		name         string
		cols         []NamedCol
		hasOID       bool
		skipOIDMeta  bool
		wantReturnID uint32
		wantFieldID  bool
	}{
		{name: "implicit oid prefix", cols: metadataCols[1:], hasOID: true, skipOIDMeta: true, wantReturnID: 16385},
		{name: "oid metadata skipped", cols: metadataCols, hasOID: true, skipOIDMeta: true, wantReturnID: 16385},
		{name: "physical oid column", cols: physicalCols, hasOID: true, skipOIDMeta: false, wantReturnID: 16385, wantFieldID: true},
		{name: "physical oid without prefix flag", cols: physicalCols, wantFieldID: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			thoff := 24
			raw := make([]byte, thoff)
			raw[18] = 3
			raw[20] = 0x01
			raw[22] = byte(thoff)
			raw[23] = 0x07
			body := make([]byte, 4, 12)
			binary.LittleEndian.PutUint32(body, 16385)
			namespace := make([]byte, 4)
			binary.LittleEndian.PutUint32(namespace, 2200)
			body = append(body, namespace...)
			body = append(body, 0x0B, 't', 'a', 'k', 'e')
			raw = append(raw, body...)
			tup := &HeapTuple{Raw: raw, THoff: thoff, NAttrs: 3, TInfomask: 0x0001, PgVersion: 18}

			out, oid := ParseNamedTuple(tup, tt.cols, tt.hasOID, tt.skipOIDMeta)
			if oid != tt.wantReturnID {
				t.Fatalf("oid = %d, want %d", oid, tt.wantReturnID)
			}
			if got := FU32(out, "namespace"); got != 2200 {
				t.Errorf("namespace = %d, want 2200", got)
			}
			if got := FCstr(out, "name"); got != "\vtake" {
				t.Errorf("name = %q, want varlena take", got)
			}
			_, hasFieldID := out["oid"]
			if hasFieldID != tt.wantFieldID {
				t.Errorf("physical oid field present = %v, want %v", hasFieldID, tt.wantFieldID)
			}
		})
	}
}
