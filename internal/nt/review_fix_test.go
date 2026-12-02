package nt

import (
	"encoding/binary"
	"fmt"
	"math"
	"reflect"
	"testing"
)

func ntRawConst(oid uint32, bits uint64, width int) string {
	raw := make([]byte, 8)
	binary.LittleEndian.PutUint64(raw, bits)
	args := make([]string, 8)
	for i, b := range raw {
		args[i] = fmt.Sprint(b)
	}
	return fmt.Sprintf(`{CONST :consttype %d :consttypmod -1 :constcollid 0 :constlen %d :constbyval true :constisnull false :location -1 :constvalue %d [ %s ]}`,
		oid, width, width, joinSpace(args))
}

func joinSpace(v []string) string {
	out := ""
	for i, s := range v {
		if i > 0 {
			out += " "
		}
		out += s
	}
	return out
}

func TestReviewFloatSpecialLiterals(t *testing.T) {
	op, proc := ntTestMaps()
	for _, tc := range []struct {
		name string
		oid  uint32
		bits uint64
		want string
	}{
		{"float8 NaN", 701, math.Float64bits(math.NaN()), "'NaN'::float8"},
		{"float8 Infinity", 701, math.Float64bits(math.Inf(1)), "'Infinity'::float8"},
		{"float8 -Infinity", 701, math.Float64bits(math.Inf(-1)), "'-Infinity'::float8"},
		{"float4 Infinity", 700, uint64(math.Float32bits(float32(math.Inf(1)))), "'Infinity'::float4"},
		{"float4 -Infinity", 700, uint64(math.Float32bits(float32(math.Inf(-1)))), "'-Infinity'::float4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			width := 8
			if tc.oid == 700 {
				width = 4
			}
			if got := DeparseNodeTree(ntRawConst(tc.oid, tc.bits, width), op, proc, nil); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReviewTimestampInfinitySentinels(t *testing.T) {
	op, proc := ntTestMaps()
	for _, tc := range []struct {
		oid  uint32
		bits uint64
		want string
	}{
		{1114, uint64(math.MaxInt64), "'infinity'::timestamp"},
		{1114, uint64(1) << 63, "'-infinity'::timestamp"},
		{1184, uint64(math.MaxInt64), "'infinity'::timestamptz"},
		{1184, uint64(1) << 63, "'-infinity'::timestamptz"},
	} {
		if got := DeparseNodeTree(ntRawConst(tc.oid, tc.bits, 8), op, proc, nil); got != tc.want {
			t.Errorf("oid %d: got %q, want %q", tc.oid, got, tc.want)
		}
	}
}

func TestReviewDateInfinitySentinels(t *testing.T) {
	op, proc := ntTestMaps()
	for _, tc := range []struct {
		bits uint64
		want string
	}{
		{uint64(math.MaxInt32), "'infinity'::date"},
		{uint64(uint32(1) << 31), "'-infinity'::date"},
	} {
		if got := DeparseNodeTree(ntRawConst(1082, tc.bits, 4), op, proc, nil); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

func TestReviewReservedFunctionNameQuoted(t *testing.T) {
	tree := `{FUNCEXPR :funcid 90001 :funcresulttype 23 :funcretset false :funcvariadic false :funcformat 0 :funccollid 0 :inputcollid 0 :args <> :location -1}`
	got := DeparseNodeTree(tree, map[uint32]OpInfo{}, map[uint32]string{90001: "select"}, nil)
	if got != `"select"()` {
		t.Fatalf("reserved function name: got %q", got)
	}
}

func TestReviewNodeTreeFunctionIDsStrict(t *testing.T) {
	tree := `{FUNCEXPR :funcid 10 :args <>}`
	if got := NodeTreeFunctionIDs("(" + tree); got != nil {
		t.Fatalf("unclosed list returned partial dependencies: %v", got)
	}
	if got := NodeTreeFunctionIDs(")" + tree); got != nil {
		t.Fatalf("unmatched close returned dependencies: %v", got)
	}
	if got := NodeTreeFunctionIDs("(" + tree + ") garbage"); got != nil {
		t.Fatalf("trailing garbage returned dependencies: %v", got)
	}
	if got := NodeTreeFunctionIDs("(" + tree + ")"); !reflect.DeepEqual(got, []uint32{10}) {
		t.Fatalf("valid list: %v", got)
	}
}

func TestReviewSingleNodeEntrypointsStrict(t *testing.T) {
	node := `{CONST :consttype 16 :constlen 1 :constbyval true :constisnull false :constvalue 1 [ 1 ]}`
	bound := `{PARTITIONBOUNDSPEC :is_default true}`
	if got := DeparseNodeTree(node+" garbage", nil, nil, nil); got != "" {
		t.Errorf("DeparseNodeTree accepted trailing garbage: %q", got)
	}
	if got := DeparseTriggerNodeTree(node+" garbage", nil, nil, nil); got != "" {
		t.Errorf("DeparseTriggerNodeTree accepted trailing garbage: %q", got)
	}
	if got := DeparsePartBound(bound + " garbage"); got != "" {
		t.Errorf("DeparsePartBound accepted trailing garbage: %q", got)
	}
}

func TestReviewProcNamespaceMapCopied(t *testing.T) {
	old := procNamespaces
	t.Cleanup(func() { procNamespaces = old })
	input := map[uint32]string{1701: "pg_catalog"}
	SetProcNamespaces(input)
	input[1701] = "myschema"
	if !isSystemProc(1701) {
		t.Fatal("caller mutation changed injected namespace state")
	}
}
