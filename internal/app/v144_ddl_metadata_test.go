package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pg2sql/internal/catalog"
	"pg2sql/internal/datatype"
	"pg2sql/internal/ddl"
	"pg2sql/internal/engine"
	"pg2sql/internal/integrity"
)

func loadDDLMetaForTest(t *testing.T, meta catalog.MetaJSON) *engine.TableMeta {
	t.Helper()
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "meta.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	_, tables, err := catalog.LoadMetaJSON(path)
	if err != nil {
		t.Fatal(err)
	}
	tm := tables[meta.Tables[0].Schema+"."+meta.Tables[0].Table]
	if tm == nil {
		t.Fatal("table not loaded")
	}
	return tm
}

func preserveDDLMetaGlobals(t *testing.T) {
	t.Helper()
	oldDefs, oldAttrs, oldEnum := datatype.DynamicTypeDefs, datatype.CompositeAttrs, datatype.EnumMapSnapshot()
	oldChecks := ddl.DomainCheckSnapshot()
	integrity.ResetSkip()
	t.Cleanup(func() {
		datatype.DynamicTypeDefs, datatype.CompositeAttrs = oldDefs, oldAttrs
		datatype.SetEnumMap(oldEnum)
		ddl.SetDomainChecks(oldChecks)
		integrity.ResetSkip()
	})
}

func TestV144CatalogJSONDDLPreservesTypesIdentityAndPrimaryKey(t *testing.T) {
	preserveDDLMetaGlobals(t)
	const identityOptions = " (START WITH 100 INCREMENT BY 7 MINVALUE 1 MAXVALUE 999 CACHE 11 CYCLE)"
	meta := catalog.MetaJSON{
		Database: "d", PgVersion: 17,
		TypeNames: map[string]string{
			"23": "int4", "91000": "mood", "91001": "_mood",
			"91002": "mood_domain", "91003": "contact",
		},
		TypeDefs: map[string]catalog.MetaTypeDefJSON{
			"91000": {OID: 91000, Name: "mood", Schema: "app", Nsp: 44, Type: 'e', Array: 91001},
			"91001": {OID: 91001, Name: "_mood", Schema: "app", Nsp: 44, Type: 'b', Elem: 91000},
			"91002": {OID: 91002, Name: "mood_domain", Schema: "app", Nsp: 44, Type: 'd', Base: 91000, TypDefault: "'ok'::app.mood", NotNull: true},
			"91003": {OID: 91003, Name: "contact", Schema: "app", Nsp: 44, Type: 'c', TypRelid: 100},
		},
		Enums: map[string][]catalog.MetaEnumMemberJSON{
			"91000": {{MemberOID: 1, Label: "ok", SortOrder: 1}, {MemberOID: 2, Label: "sad", SortOrder: 2}},
		},
		CompositeAttrs: map[string][]catalog.MetaCompositeAttrJSON{
			"100": {
				{AttRelID: 100, AttNum: 1, AttName: "id", AttTypID: 23, AttLen: 4, AttAlign: "i"},
				{AttRelID: 100, AttNum: 2, AttName: "gone", AttTypID: 23, AttLen: 4, AttAlign: "i", AttIsDropped: true},
				{AttRelID: 100, AttNum: 3, AttName: "m", AttTypID: 91000, AttLen: 4, AttAlign: "i"},
			},
		},
		DomainChecks: map[string][]catalog.MetaDomainCheckJSON{
			"91002": {{Name: "mood_domain_check", Expr: "VALUE <> 'sad'"}},
		},
		Tables: []catalog.MetaTableJSON{{
			Schema: "app", Table: "t", OID: 200, PrimaryKey: []string{"id"},
			PrimaryKeyMeta: &catalog.MetaPrimaryKeyJSON{Name: "pk custom", Deferrable: true, Deferred: true},
			Columns: []catalog.MetaColumnJSON{
				{Name: "id", TypeOID: 23, AttNum: 1, Identity: "a", IdentityOptions: identityOptions},
				{Name: "m", TypeOID: 91000, AttNum: 2},
				{Name: "ma", TypeOID: 91001, AttNum: 3},
				{Name: "d", TypeOID: 91002, AttNum: 4},
				{Name: "c", TypeOID: 91003, AttNum: 5},
			},
		}},
	}
	tm := loadDDLMetaForTest(t, meta)
	got := generateDDL(tm)
	for _, want := range []string{
		`CREATE SCHEMA IF NOT EXISTS "app";`,
		`CREATE TYPE "app"."mood" AS ENUM ('ok', 'sad')`,
		`CREATE DOMAIN "app"."mood_domain" AS "app"."mood" DEFAULT 'ok'::app.mood NOT NULL CONSTRAINT mood_domain_check CHECK (VALUE <> 'sad')`,
		`CREATE TYPE "app"."contact" AS (`,
		`"m" "app"."mood"`,
		`"ma" "app"."mood"[]`,
		`"id" int4 GENERATED ALWAYS AS IDENTITY` + identityOptions,
		`CONSTRAINT "pk custom" PRIMARY KEY ("id") DEFERRABLE INITIALLY DEFERRED`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("DDL missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, `"gone"`) {
		t.Fatalf("dropped composite attribute leaked into CREATE TYPE:\n%s", got)
	}
	for _, sk := range integrity.SkippedObjects.Snapshot() {
		if sk.Reason == "custom_type_unresolved" || sk.Reason == "identity_options_unresolved" || sk.Reason == "check_constraint_undecoded" {
			t.Fatalf("complete metadata unexpectedly skipped: %+v", sk)
		}
	}
}

func TestV144OldCatalogJSONUnknownCustomTypeFailsClosed(t *testing.T) {
	preserveDDLMetaGlobals(t)
	tm := loadDDLMetaForTest(t, catalog.MetaJSON{
		Database: "d", PgVersion: 17, TypeNames: map[string]string{"91000": "mood"},
		Tables: []catalog.MetaTableJSON{{
			Schema: "public", Table: "old_type", Columns: []catalog.MetaColumnJSON{{Name: "m", TypeOID: 91000, AttNum: 1}},
		}},
	})
	got := generateDDL(tm)
	if strings.Contains(got, "CREATE TABLE IF NOT EXISTS") || !strings.Contains(got, "自定义类型定义不完整") {
		t.Fatalf("unknown custom type must not produce executable DDL:\n%s", got)
	}
	found := false
	for _, sk := range integrity.SkippedObjects.Snapshot() {
		if sk.Reason == "custom_type_unresolved" && strings.Contains(sk.Detail, "91000") {
			found = true
		}
	}
	if !found {
		t.Fatalf("unknown custom type was not audited: %+v", integrity.SkippedObjects.Snapshot())
	}
}

func TestV144CatalogJSONUnknownTypeSchemaFailsClosed(t *testing.T) {
	preserveDDLMetaGlobals(t)
	tm := loadDDLMetaForTest(t, catalog.MetaJSON{
		Database: "d", PgVersion: 17, TypeNames: map[string]string{"91000": "mood"},
		TypeDefs: map[string]catalog.MetaTypeDefJSON{
			"91000": {OID: 91000, Name: "mood", Type: 'e'},
		},
		Enums: map[string][]catalog.MetaEnumMemberJSON{"91000": {{Label: "ok", SortOrder: 1}}},
		Tables: []catalog.MetaTableJSON{{
			Schema: "public", Table: "unknown_schema", Columns: []catalog.MetaColumnJSON{{Name: "m", TypeOID: 91000, AttNum: 1}},
		}},
	})
	got := generateDDL(tm)
	if strings.Contains(got, "CREATE TABLE IF NOT EXISTS") || !strings.Contains(got, "自定义类型定义不完整") {
		t.Fatalf("unknown type schema must not fall back to the table schema:\n%s", got)
	}
	found := false
	for _, sk := range integrity.SkippedObjects.Snapshot() {
		if sk.Reason == "custom_type_unresolved" && strings.Contains(sk.Detail, "schema unknown") {
			found = true
		}
	}
	if !found {
		t.Fatalf("unknown type schema was not audited: %+v", integrity.SkippedObjects.Snapshot())
	}
}

func TestV144OldCatalogJSONIdentityAndPrimaryKeyLossIsExplicit(t *testing.T) {
	preserveDDLMetaGlobals(t)
	tm := loadDDLMetaForTest(t, catalog.MetaJSON{
		Database: "d", PgVersion: 17, TypeNames: map[string]string{"23": "int4"},
		Tables: []catalog.MetaTableJSON{{
			Schema: "public", Table: "old_pk", PrimaryKey: []string{"id"},
			Columns: []catalog.MetaColumnJSON{{Name: "id", TypeOID: 23, AttNum: 1, Identity: "d"}},
		}},
	})
	got := generateDDL(tm)
	if !strings.Contains(got, `"id" int4 GENERATED BY DEFAULT AS IDENTITY`) || !strings.Contains(got, `PRIMARY KEY ("id")`) {
		t.Fatalf("legacy inline fallback changed:\n%s", got)
	}
	reasons := map[string]bool{}
	for _, sk := range integrity.SkippedObjects.Snapshot() {
		reasons[sk.Reason] = true
	}
	if !reasons["identity_options_unresolved"] || !reasons["primary_key_metadata_unresolved"] {
		t.Fatalf("legacy metadata loss must be explicit, got %+v", integrity.SkippedObjects.Snapshot())
	}
}
