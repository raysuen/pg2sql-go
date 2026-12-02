// v1.3.0（五审项2）：内置标量类型表 + meta.json type_names 字段往返。
package app

import (
	"encoding/json"
	"testing"

	"pg2sql/internal/catalog"
)

// TestBuiltinTypeNamesScalars：内置标量 OID 不得落 "oid:N" 占位。
// OID 以 141 PG17 实测 pg_type 为准（multirange 标量经 typarray 反查核定）。
func TestBuiltinTypeNamesScalars(t *testing.T) {
	cases := map[uint32]string{
		3904: "int4range", 3906: "numrange", 3908: "tsrange",
		3910: "tstzrange", 3912: "daterange", 3926: "int8range",
		4451: "int4multirange", 4532: "nummultirange", 4533: "tsmultirange",
		4534: "tstzmultirange", 4535: "datemultirange", 4536: "int8multirange",
		3614: "tsvector", 3615: "tsquery", 3220: "pg_lsn", 5069: "xid8",
		4072: "jsonpath", 3734: "regconfig", 3769: "regdictionary",
		4089: "regnamespace", 4096: "regrole", 4191: "regcollation",
		5038: "pg_snapshot", 2970: "txid_snapshot", 1033: "aclitem",
		2205: "regclass", 2206: "regtype", 600: "point", 718: "circle",
	}
	for oid, want := range cases {
		if got := builtinTypeNames[oid]; got != want {
			t.Fatalf("builtinTypeNames[%d]=%q, want %q", oid, got, want)
		}
	}
}

// TestMetaJSONTypeNamesRoundTrip：type_names 导出→加载往返不丢（五审项2）。
func TestMetaJSONTypeNamesRoundTrip(t *testing.T) {
	meta := catalog.MetaJSON{
		Database:  "db1",
		PgVersion: 120000,
		TypeNames: map[string]string{"3904": "int4range", "16384": "mytype"},
	}
	data, err := json.Marshal(&meta)
	if err != nil {
		t.Fatal(err)
	}
	var back catalog.MetaJSON
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if back.TypeNames["3904"] != "int4range" || back.TypeNames["16384"] != "mytype" {
		t.Fatalf("type_names 往返丢失: %#v", back.TypeNames)
	}
}
