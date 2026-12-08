package catalog

import (
	"encoding/binary"
	"reflect"
	"strings"
	"testing"

	"pg2sql/internal/engine"
)

func TestV143SequenceRequiresCatalogAttributes(t *testing.T) {
	si := &SequenceInfo{Schema: "public", Name: "s", Warn: "pg_sequence 不可用"}
	if got := si.CreateSQL(engine.QuoteName); !strings.HasPrefix(got, "-- ") || !strings.Contains(got, "已省略") {
		t.Fatalf("missing attributes must not produce a default sequence: %q", got)
	}
	si.HasAttrs = true
	si.TypeOID = 4659
	si.Increment = "7"
	si.Min = "3"
	si.Max = "10000"
	si.Start = "17"
	si.Cache = 5
	si.Cycle = true
	got := si.CreateSQL(engine.QuoteName)
	for _, want := range []string{"AS int16", "INCREMENT BY 7", "MINVALUE 3", "MAXVALUE 10000", "START WITH 17", "CACHE 5", "CYCLE"} {
		if !strings.Contains(got, want) {
			t.Fatalf("sequence missing %q: %s", want, got)
		}
	}
}

func TestV143SequenceInt16BoundsAndSetval(t *testing.T) {
	si := &SequenceInfo{Schema: "app", Name: "s", HasAttrs: true, Increment: "-3",
		Min: "-999999999999999999999999999", Max: "9999999999999999999999999999",
		Start: "-999999999999999999999999999", Cache: 1, HasLast: true,
		LastValue: "-999999999999999999999999999", IsCalled: true}
	got := si.CreateSQL(engine.QuoteName)
	for _, want := range []string{"INCREMENT BY -3", "MINVALUE -999999999999999999999999999", "MAXVALUE 9999999999999999999999999999", "START WITH -999999999999999999999999999"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q: %s", want, got)
		}
	}
	if got := si.SetvalSQL(engine.QuoteName, func(s string) string { return "'" + s + "'" }); !strings.Contains(got, ", -999999999999999999999999999, true)") {
		t.Fatalf("lost precision: %s", got)
	}
}

func TestV143IdentityOptionsPreserveAllAttributes(t *testing.T) {
	si := &SequenceInfo{HasAttrs: true, Start: "100", Increment: "7", Min: "10", Max: "1000000", Cache: 11, Cycle: true}
	want := " (START WITH 100 INCREMENT BY 7 MINVALUE 10 MAXVALUE 1000000 CACHE 11 CYCLE)"
	if got := si.IdentityOptionsSQL(); got != want {
		t.Fatalf("identity options = %q, want %q", got, want)
	}
	if got := (&SequenceInfo{}).IdentityOptionsSQL(); got != "" {
		t.Fatalf("missing identity attributes must fail closed: %q", got)
	}
}

func TestV143SingleFileCatalogDDLFailsClosed(t *testing.T) {
	_, _, warn := BuildDdlStatements("", &engine.TableMeta{}, 0, false)
	if !strings.Contains(warn, "扩展 DDL 无法读取") {
		t.Fatalf("single-file catalog silently lost extended DDL: %q", warn)
	}
}

func TestV143BuiltinSequenceSchemas(t *testing.T) {
	for _, name := range []string{"pg_catalog", "information_schema", "sys", "sys_catalog", "sysaudit", "sysmac", "sys_hm", "sys_toast", "sysencrypt", "rg_tde", "pg_temp_1", "pg_toast_temp_1"} {
		if !isBuiltinSequenceSchema(name) {
			t.Errorf("builtin schema not filtered: %s", name)
		}
	}
	for _, name := range []string{"public", "app", "rg_data", "my_sys_catalog", "anon", "src_restrict"} {
		if isBuiltinSequenceSchema(name) {
			t.Errorf("user schema incorrectly filtered: %s", name)
		}
	}
}

func TestV143IndexKeyPartExpressionAndSort(t *testing.T) {
	classes := map[uint32]OpclassInfo{
		42: {Schema: "public", Name: "TextOps", Default: false},
	}
	got, ok := indexKeyPart(0, `lower("Name")`, 1, map[int]string{1: "Name"}, classes,
		[]uint32{0, 42}, []uint16{0, 0x0003})
	if !ok {
		t.Fatal("valid expression key was rejected")
	}
	want := `(lower("Name")) "public"."TextOps" DESC NULLS FIRST`
	if got != want {
		t.Fatalf("index key = %q, want %q", got, want)
	}
}

func TestV143IndexKeyPartColumnDefaultsAndFailClosed(t *testing.T) {
	got, ok := indexKeyPart(1, "", 0, map[int]string{1: "Name"}, nil, nil, []uint16{0})
	if !ok || got != `"Name" ASC NULLS LAST` {
		t.Fatalf("column key = %q, %v", got, ok)
	}
	if _, ok := indexKeyPart(2, "", 0, map[int]string{1: "Name"}, nil, nil, nil); ok {
		t.Fatal("unresolved column was accepted")
	}
	if _, ok := indexKeyPart(0, "", 0, nil, nil, nil, nil); ok {
		t.Fatal("missing expression was accepted")
	}
}

func TestV143CatalogVectorsRejectTruncation(t *testing.T) {
	payload := testVectorPayload(2, []uint32{1, 42})
	full := make([]byte, 1+len(payload))
	full[0] = byte((len(payload)+1)<<1 | 1)
	copy(full[1:], payload)
	if got := indexIndkey(&full); !reflect.DeepEqual(got, []int{1, 42}) {
		t.Fatalf("indkey = %v", got)
	}
	if got := attrNumVector(payload[:len(payload)-1]); got != nil {
		t.Fatalf("truncated int2vector accepted: %v", got)
	}
	if got := parseOidVector(append(payload, 0)); got != nil {
		t.Fatalf("vector with trailing bytes accepted: %v", got)
	}
	badDim := append([]byte(nil), payload...)
	binary.LittleEndian.PutUint32(badDim[:4], 2)
	if got := parseOidVector(badDim); got != nil {
		t.Fatalf("multidimensional oidvector accepted: %v", got)
	}
}

func testVectorPayload(width int, values []uint32) []byte {
	payload := make([]byte, 20+len(values)*width)
	binary.LittleEndian.PutUint32(payload[:4], 1)
	binary.LittleEndian.PutUint32(payload[12:16], uint32(len(values)))
	binary.LittleEndian.PutUint32(payload[16:20], 1)
	for i, value := range values {
		binary.LittleEndian.PutUint16(payload[20+i*width:], uint16(value))
	}
	return payload
}
