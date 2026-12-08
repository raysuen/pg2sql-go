package app

// v1.4.4（十审 P2）：自定义 range/multirange 的 DDL 生成回归。
// 此前 typeComplete 无 'r'/'m' 分支，自定义 range 列被判 custom_type_unresolved，
// 整张 CREATE TABLE 被省略；即便建表也无 CREATE TYPE AS RANGE，回灌缺类型。
// 这里钉死：range 列发射 CREATE TYPE AS RANGE（SUBTYPE/SUBTYPE_DIFF），
// multirange 列归约到其 range（不重复发射），range 数组/域 over range 正确渲染。

import (
	"strings"
	"testing"

	"pg2sql/internal/datatype"
	"pg2sql/internal/ddl"
	"pg2sql/internal/engine"
)

func TestV144RangeDDL(t *testing.T) {
	scan := &datatype.DynamicScan{
		TypeDefs: map[uint32]*datatype.TypeDef{
			701:   {OID: 701, Name: "float8", Type: 'b', Len: 8, Align: 'd', ByVal: true},
			16389: {OID: 16389, Name: "floatrange", Type: 'r', Len: -1, Align: 'd', Array: 16390, Nsp: 2200},
			16387: {OID: 16387, Name: "floatmultirange", Type: 'm', Len: -1, Align: 'd', Nsp: 2200},
			16390: {OID: 16390, Name: "_floatrange", Type: 'b', Len: -1, Align: 'd', Elem: 16389},
			16400: {OID: 16400, Name: "frdomain", Type: 'd', Len: -1, Align: 'd', Base: 16389, Nsp: 2200},
		},
		RangeDefs: map[uint32]datatype.RangeDef{
			16389: {Subtype: 701, MultitypID: 16387, Subdiff: 1234},
		},
		RegProc:           map[uint32]datatype.RegProcInfo{1234: {Name: "float8mi", Nsp: 11}},
		RegNamespaceNames: map[uint32]string{11: "pg_catalog", 2200: "public"},
	}
	datatype.RebuildDynamicDecoders(scan)
	oldChecks := ddl.DomainCheckSnapshot()
	ddl.SetDomainChecks(map[uint32][]ddl.DomainCheck{})
	t.Cleanup(func() {
		datatype.RebuildDynamicDecoders(&datatype.DynamicScan{})
		ddl.SetDomainChecks(oldChecks)
	})

	names := map[uint32]string{
		701: "float8", 16389: "floatrange", 16387: "floatmultirange",
		16390: "_floatrange", 16400: "frdomain",
	}
	ddl := generateDDL(&engine.TableMeta{
		Schema: "public", RelName: "t_rng", TypeNames: names,
		Columns: []engine.ColumnDef{
			{Name: "fr", TypeOID: 16389},
			{Name: "fm", TypeOID: 16387},
			{Name: "fra", TypeOID: 16390},
			{Name: "fd", TypeOID: 16400},
		},
	})

	for _, want := range []string{
		`CREATE TYPE "public"."floatrange" AS RANGE`,
		`SUBTYPE = float8`,
		`SUBTYPE_DIFF = pg_catalog.float8mi`,
		`CREATE DOMAIN "public"."frdomain" AS "public"."floatrange"`,
		`"fr" "public"."floatrange"`,
		`"fm" "public"."floatmultirange"`,
		`"fra" "public"."floatrange"[]`,
		`"fd" "public"."frdomain"`,
	} {
		if !strings.Contains(ddl, want) {
			t.Errorf("missing %q in DDL:\n%s", want, ddl)
		}
	}
	if n := strings.Count(ddl, "AS RANGE"); n != 1 {
		t.Errorf("CREATE TYPE AS RANGE must be emitted exactly once, got %d:\n%s", n, ddl)
	}
	if strings.Contains(ddl, "custom_type_unresolved") || strings.Contains(ddl, "已省略 CREATE TABLE") {
		t.Errorf("range table must not be omitted:\n%s", ddl)
	}
	// range 必须先于域 over range 发射（依赖拓扑序）。
	if i, j := strings.Index(ddl, "AS RANGE"), strings.Index(ddl, "CREATE DOMAIN"); i < 0 || j < 0 || i > j {
		t.Errorf("range must precede domain over range:\n%s", ddl)
	}
}
