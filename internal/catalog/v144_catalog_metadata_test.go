package catalog

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"pg2sql/internal/datatype"
	"pg2sql/internal/engine"
)

func TestV144CompositeAttrsDedupeLatestLive(t *testing.T) {
	rows := []*datatype.AttrRow{
		{AttRelID: 100, AttNum: 2, AttName: "dropped_old", AttIsDropped: true, TXmin: 2},
		{AttRelID: 100, AttNum: 1, AttName: "old", AttTypID: 23, TXmin: 1},
		{AttRelID: 100, AttNum: 1, AttName: "new", AttTypID: 25, TXmin: 3},
		{AttRelID: 100, AttNum: 1, AttName: "stale_dropped", AttIsDropped: true, TXmin: 99},
		{AttRelID: 100, AttNum: 2, AttName: "dropped_new", AttIsDropped: true, TXmin: 5},
		{AttRelID: 100, AttNum: 3, AttName: "third", AttTypID: 23, TXmin: 1},
		nil,
		{AttRelID: 100, AttNum: 0, AttName: "system"},
	}
	got := dedupeCompositeAttrs(rows)
	if len(got) != 3 {
		t.Fatalf("deduped attrs = %+v, want exactly attnum 1..3", got)
	}
	for i, want := range []string{"new", "dropped_new", "third"} {
		if got[i].AttNum != i+1 || got[i].AttName != want {
			t.Fatalf("attr[%d] = %+v, want attnum=%d name=%q", i, got[i], i+1, want)
		}
	}
	if !got[1].AttIsDropped {
		t.Fatal("all-dropped slot must remain for physical composite datum layout")
	}
}

func testU32Bytes(v uint32) []byte {
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, v)
	return b
}

func TestV144PrimaryKeyConstraintFields(t *testing.T) {
	f := map[string][]byte{
		"contype":       {'p'},
		"conrelid":      testU32Bytes(123),
		"conparentid":   testU32Bytes(0),
		"conname":       []byte("pk custom\x00"),
		"condeferrable": {1},
		"condeferred":   {1},
	}
	got, ok := primaryKeyInfoFromFields(f)
	if !ok || got.Name != "pk custom" || !got.Deferrable || !got.Deferred {
		t.Fatalf("primary key metadata = %+v, %v", got, ok)
	}
	f["conparentid"] = testU32Bytes(9)
	if _, ok := primaryKeyInfoFromFields(f); ok {
		t.Fatal("inherited constraint clone must not become a local primary key")
	}
}

func TestV144CatalogJSONRestoresCompleteMetadata(t *testing.T) {
	oldDefs, oldDec, oldAttrs, oldEnum := datatype.DynamicTypeDefs, datatype.DynamicDecoders, datatype.CompositeAttrs, datatype.EnumMapSnapshot()
	oldKb := datatype.KbEngine.Load()
	oldRoles := datatype.RoleMap.Load()
	oldNsp := typeNspNames
	catalogJSONMeta.RLock()
	oldPK := catalogJSONMeta.primaryKeys
	oldIdentity := catalogJSONMeta.identity
	oldLoaded := catalogJSONMeta.loadedTables
	oldChecks := catalogJSONMeta.domainChecks
	oldChecksOK := catalogJSONMeta.domainChecksOK
	catalogJSONMeta.RUnlock()
	t.Cleanup(func() {
		// 清空本用例安装的 reg* 反查表（Rebuild 对 nil 字段赋值），再恢复旧状态。
		datatype.RebuildDynamicDecoders(&datatype.DynamicScan{})
		datatype.DynamicTypeDefs, datatype.DynamicDecoders, datatype.CompositeAttrs = oldDefs, oldDec, oldAttrs
		datatype.SetEnumMap(oldEnum)
		datatype.KbEngine.Store(oldKb)
		if oldRoles == nil {
			datatype.SetRoleMap(nil)
		} else {
			datatype.SetRoleMap(oldRoles.(map[uint32]string))
		}
		typeNspNames = oldNsp
		catalogJSONMeta.Lock()
		catalogJSONMeta.primaryKeys = oldPK
		catalogJSONMeta.identity = oldIdentity
		catalogJSONMeta.loadedTables = oldLoaded
		catalogJSONMeta.domainChecks = oldChecks
		catalogJSONMeta.domainChecksOK = oldChecksOK
		catalogJSONMeta.Unlock()
	})

	meta := MetaJSON{
		Database: "d", PgVersion: 17, IsKB: true,
		TypeNames: map[string]string{"23": "int4", "91000": "mood", "91001": "_mood"},
		ProcNames: map[string]string{"999": "int4in"},
		RoleMap:   map[string]string{"10": "alice", "20": "bob"},
		TypeDefs: map[string]MetaTypeDefJSON{
			"91000": {OID: 91000, Name: "mood", Schema: "app", Nsp: 44, Type: 'e', Len: 4, Array: 91001},
			"91001": {OID: 91001, Name: "_mood", Schema: "app", Nsp: 44, Type: 'b', Len: -1, Elem: 91000},
			"91002": {OID: 91002, Name: "mood_domain", Schema: "app", Nsp: 44, Type: 'd', Base: 91000, TypDefault: "'ok'::app.mood", NotNull: true},
			"91003": {OID: 91003, Name: "contact", Schema: "app", Nsp: 44, Type: 'c', TypRelid: 100, Array: 91004},
			"91004": {OID: 91004, Name: "_contact", Schema: "app", Nsp: 44, Type: 'b', Len: -1, Elem: 91003},
			"91005": {OID: 91005, Name: "mood_array_domain", Schema: "app", Nsp: 44, Type: 'd', Len: -1, Base: 91001},
			"91006": {OID: 91006, Name: "custom_int", Schema: "app", Nsp: 44, Type: 'b', Len: 4, Input: 999},
		},
		Enums: map[string][]MetaEnumMemberJSON{
			"91000": {{MemberOID: 1, Label: "ok", SortOrder: 1}, {MemberOID: 2, Label: "sad", SortOrder: 2}},
		},
		RegClassNames: map[string]string{"200": "t"},
		RegClassNsps:  map[string]string{"200": "44"},
		RegNamespaces: map[string]string{"44": "app", "11": "pg_catalog"},
		RegProc:       map[string]MetaRegProcJSON{"999": {Name: "f", Nsp: 44, Args: []uint32{91000}}},
		RegOper: map[string]MetaRegOperJSON{
			"998": {Name: "##", Nsp: 44, Kind: "b", Left: 91000, Right: 91000},
			"994": {Name: "@", Nsp: 44, Kind: "l", Right: 91000},
		},
		RegConfig: map[string]MetaRegNamedJSON{"997": {Name: "My Cfg", Nsp: 44}},
		RegDict:   map[string]MetaRegNamedJSON{"996": {Name: "english", Nsp: 11}},
		RegColl:   map[string]MetaRegNamedJSON{"995": {Name: "C", Nsp: 11}},
		CompositeAttrs: map[string][]MetaCompositeAttrJSON{
			"100": {
				{AttRelID: 100, AttNum: 1, AttName: "id", AttTypID: 23, AttLen: 4, AttAlign: "i"},
				{AttRelID: 100, AttNum: 2, AttName: "gone", AttTypID: 23, AttLen: 4, AttAlign: "i", AttIsDropped: true, TXmin: 5},
			},
		},
		DomainChecks: map[string][]MetaDomainCheckJSON{
			"91002": {{Name: "mood_domain_check", Expr: "VALUE <> 'sad'"}},
		},
		Tables: []MetaTableJSON{{
			Schema: "app", Table: "t", OID: 200, RelFileNode: 777, PrimaryKey: []string{"id"},
			PrimaryKeyMeta: &MetaPrimaryKeyJSON{Name: "t_pkey", Deferrable: true, Deferred: true},
			Columns: []MetaColumnJSON{{Name: "id", TypeOID: 23, AttNum: 1, Identity: "a",
				IdentityOptions: " (START WITH 100 INCREMENT BY 7 MINVALUE 1 MAXVALUE 999 CACHE 11 CYCLE)"}},
		}},
	}
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "meta.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	_, tables, err := LoadMetaJSON(path)
	if err != nil {
		t.Fatal(err)
	}
	tm := tables["app.t"]
	if tm == nil {
		t.Fatal("table not restored")
	}
	if len(tables) != 1 || tables["777"] != nil {
		t.Fatalf("relfilenode alias leaked into catalog-json table index: %d entries, alias=%v", len(tables), tables["777"])
	}
	acl := append(append(testU32Bytes(10), testU32Bytes(20)...), testU32Bytes(1<<12)...)
	if got := datatype.DecodeValue(datatype.ACLITEMOID, acl); got != "alice=p/bob" {
		t.Fatalf("Kingbase ACL/role mapping not restored from catalog-json: %q", got)
	}
	if td := datatype.DynamicTypeDefs[91002]; td == nil || td.Base != 91000 || td.TypDefault == "" || !td.NotNull {
		t.Fatalf("domain definition not restored: %+v", td)
	}
	if got := TypeSchemaName(91000); got != "app" {
		t.Fatalf("type schema = %q, want app", got)
	}
	if got := datatype.EnumMapSnapshot()[91000]; len(got) != 2 || got[0].Label != "ok" || got[1].Label != "sad" {
		t.Fatalf("enum labels not restored: %+v", got)
	}
	attrs := datatype.CompositeAttrs[100]
	if len(attrs) != 2 || attrs[0].AttNum != 1 || !attrs[1].AttIsDropped {
		t.Fatalf("composite slots not restored: %+v", attrs)
	}
	for _, oid := range []uint32{91001, 91004, 91005, 91006} {
		if datatype.DynamicDecoders[oid] == nil {
			t.Fatalf("dynamic decoder %d was not rebuilt from catalog-json", oid)
		}
	}
	enumArray := make([]byte, 28)
	binary.LittleEndian.PutUint32(enumArray[0:4], 112)
	binary.LittleEndian.PutUint32(enumArray[4:8], 1)
	binary.LittleEndian.PutUint32(enumArray[8:12], 0)
	binary.LittleEndian.PutUint32(enumArray[12:16], 91000)
	binary.LittleEndian.PutUint32(enumArray[16:20], 1)
	binary.LittleEndian.PutUint32(enumArray[20:24], 1)
	binary.LittleEndian.PutUint32(enumArray[24:28], 1)
	if got := datatype.DecodeValue(91005, enumArray); got != "{ok}" {
		t.Fatalf("domain over enum array decoded as %q, want {ok}", got)
	}
	customInt := testU32Bytes(42)
	if got := datatype.DecodeValue(91006, customInt); got != "42" {
		t.Fatalf("custom base type decoded as %q, want 42", got)
	}
	// v1.4.3（三审 M1）：reg* 反查表必须随 catalog-json 往返恢复。
	regVal := func(oid uint32) []byte { return testU32Bytes(oid) }
	for _, tc := range []struct {
		typeOID uint32
		val     uint32
		want    string
	}{
		{2205, 200, "app.t"},
		{2206, 91000, "app.mood"},
		{24, 999, "app.f"},
		{2202, 999, "app.f(app.mood)"},
		{2203, 998, "app.##"},
		{2204, 998, "app.##(app.mood,app.mood)"},
		{2204, 994, "app.@(app.mood)"}, // meta.IsKB=true：金仓旧形态（无 NONE）
		{3734, 997, `app."My Cfg"`},
		{3769, 996, "english"},
		{4096, 10, "alice"},
		{4191, 995, `"C"`},
		{4089, 44, "app"},
	} {
		if got := datatype.DecodeValue(tc.typeOID, regVal(tc.val)); got != tc.want {
			t.Fatalf("reg* type %d value %d decoded as %q, want %q", tc.typeOID, tc.val, got, tc.want)
		}
	}
	// 同一份 metadata 以非金仓 PG17 装载时必须恢复 NONE 形态（版本位随 meta.json 往返）。
	pgMeta := meta
	pgMeta.IsKB = false
	installMetaTypeMetadata(&pgMeta)
	if got := datatype.DecodeValue(2204, regVal(994)); got != "app.@(NONE,app.mood)" {
		t.Fatalf("PG17 regoperator prefix decoded as %q, want NONE form", got)
	}
	pk := PrimaryKeyFor(tm)
	if pk == nil || pk.Name != "t_pkey" || !pk.Deferrable || !pk.Deferred {
		t.Fatalf("primary key metadata not restored: %+v", pk)
	}
	if got := IdentityOptionsFor(tm, 1); got != meta.Tables[0].Columns[0].IdentityOptions {
		t.Fatalf("identity options not restored: %q", got)
	}
	checks, ok := CatalogDomainChecks()
	if !ok || len(checks["91002"]) != 1 || checks["91002"][0].Expr != "VALUE <> 'sad'" {
		t.Fatalf("domain checks not restored: %+v, known=%v", checks, ok)
	}
	var roundTrip MetaJSON
	if err := json.Unmarshal(data, &roundTrip); err != nil {
		t.Fatal(err)
	}
	if roundTrip.Tables[0].PrimaryKeyMeta == nil || roundTrip.TypeDefs["91003"].Schema != "app" {
		t.Fatalf("new metadata fields were not serialized: %+v", roundTrip.Tables[0])
	}
	if roundTrip.RegClassNames["200"] != "t" || roundTrip.RegClassNsps["200"] != "44" ||
		roundTrip.RegNamespaces["44"] != "app" || roundTrip.RegProc["999"].Name != "f" ||
		len(roundTrip.RegProc["999"].Args) != 1 || roundTrip.RegOper["994"].Kind != "l" ||
		roundTrip.RegConfig["997"].Name != "My Cfg" || roundTrip.RegDict["996"].Name != "english" ||
		roundTrip.RegColl["995"].Name != "C" {
		t.Fatalf("reg* metadata was not serialized: %+v", roundTrip)
	}
}

func TestV144PrimaryKeyForReturnsCopy(t *testing.T) {
	tm := &engine.TableMeta{Schema: "s", RelName: "t"}
	registerPrimaryKey(tm.Schema, tm.RelName, &MetaPrimaryKeyJSON{Name: "pk", Deferrable: true})
	t.Cleanup(func() { registerPrimaryKey(tm.Schema, tm.RelName, nil) })
	pk := PrimaryKeyFor(tm)
	pk.Name = "changed"
	if got := PrimaryKeyFor(tm); got.Name != "pk" {
		t.Fatalf("caller mutated stored primary key metadata: %+v", got)
	}
}
