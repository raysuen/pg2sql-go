// v1.4.3（回归 V9R3-MYSQL 实测）：金仓系统 schema 过滤。
package ddl

import "testing"

func TestV143UserSchemaFiltersKingbaseSystemSchemas(t *testing.T) {
	sc := &SchemaCatalog{nsMap: map[uint32]string{
		1: "pg_catalog", 2: "information_schema", 3: "sys_catalog", 4: "",
		5: "sys", 6: "mysql", 7: "pg_temp_1", 8: "sys_freespacemap",
		9: "r", 10: "public",
	}}
	for oid, want := range map[uint32]string{
		1: "", 2: "", 3: "", 4: "", 5: "", 6: "", 7: "", 8: "",
		9: "r", 10: "public",
	} {
		if got := sc.userSchema(oid); got != want {
			t.Errorf("schema oid=%d: got %q, want %q", oid, got, want)
		}
	}
}
