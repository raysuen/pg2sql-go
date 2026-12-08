package ddl

import (
	"encoding/binary"
	"reflect"
	"strings"
	"testing"

	"pg2sql/internal/catalog"
	"pg2sql/internal/datatype"
	"pg2sql/internal/integrity"
	"pg2sql/internal/nt"
)

func reviewVarlena(payload []byte) []byte {
	raw := make([]byte, 4)
	binary.LittleEndian.PutUint32(raw, uint32(len(payload)+4)<<2)
	return append(raw, payload...)
}

func TestReviewProcArgDefaultsNodeTreeList(t *testing.T) {
	tree := `({CONST :consttype 23 :constlen 4 :constbyval true :constisnull false :constvalue 4 [ 2 0 0 0 ]} {CONST :consttype 23 :constlen 4 :constbyval true :constisnull false :constvalue 4 [ 7 0 0 0 ]})`
	got, ok := parseProcArgDefaults(reviewVarlena([]byte(tree)), map[uint32]nt.OpInfo{}, map[uint32]string{})
	if !ok || !reflect.DeepEqual(got, []string{"2", "7"}) {
		t.Fatalf("node-tree defaults: %v, %v", got, ok)
	}
	for _, bad := range []string{
		`({CONST :consttype 23 :constlen 4 :constbyval true :constisnull false :constvalue 4 [ 2 0 0 0 ]}`,
		`{CONST :consttype 23 :constlen 4 :constbyval true :constisnull false :constvalue 4 [ 2 0 0 0 ]} garbage`,
	} {
		if got, ok := parseProcArgDefaults(reviewVarlena([]byte(bad)), nil, nil); ok || got != nil {
			t.Fatalf("malformed defaults accepted: %v, %v", got, ok)
		}
	}
}

func TestReviewVectorStrictRejectsTruncatedElements(t *testing.T) {
	oid := make([]byte, 20+4*2)
	binary.LittleEndian.PutUint32(oid[0:], 1)
	binary.LittleEndian.PutUint32(oid[8:], 26)
	binary.LittleEndian.PutUint32(oid[12:], 2)
	binary.LittleEndian.PutUint32(oid[16:], 1)
	if got, ok := ParseOidVectorStrict(oid[:27]); ok || got != nil {
		t.Fatalf("truncated oidvector accepted: %v, %v", got, ok)
	}
	if got := ParseOidVector(oid[:27]); got != nil {
		t.Fatalf("legacy API returned partial oidvector: %v", got)
	}
	i2 := make([]byte, 20+2*2)
	binary.LittleEndian.PutUint32(i2[0:], 1)
	binary.LittleEndian.PutUint32(i2[8:], 21)
	binary.LittleEndian.PutUint32(i2[12:], 2)
	binary.LittleEndian.PutUint32(i2[16:], 1)
	if got, ok := ParseInt2VectorStrict(i2[:23]); ok || got != nil {
		t.Fatalf("truncated int2vector accepted: %v, %v", got, ok)
	}
	if got, ok := ParseOidVectorStrict(oid); !ok || !reflect.DeepEqual(got, []uint32{0, 0}) {
		t.Fatalf("complete oidvector rejected: %v, %v", got, ok)
	}
}

func TestReviewOidVectorAcceptsZeroLowerBound(t *testing.T) {
	for _, dims := range []int{0, 2} {
		payload := make([]byte, 20+4*dims)
		binary.LittleEndian.PutUint32(payload[0:], 1)
		binary.LittleEndian.PutUint32(payload[8:], 26)
		binary.LittleEndian.PutUint32(payload[12:], uint32(dims))
		for i := 0; i < dims; i++ {
			binary.LittleEndian.PutUint32(payload[20+4*i:], uint32(23+i))
		}
		got, ok := ParseOidVectorStrict(payload)
		if !ok || len(got) != dims {
			t.Fatalf("oidvector lbound=0 rejected: dims=%d got=%v ok=%v", dims, got, ok)
		}
	}
}

func TestReviewCatalogVectorStorageLayouts(t *testing.T) {
	for _, dims := range []int{0, 2} {
		raw := make([]byte, 20+4*dims)
		binary.LittleEndian.PutUint32(raw[0:], 1)
		binary.LittleEndian.PutUint32(raw[8:], 26)
		binary.LittleEndian.PutUint32(raw[12:], uint32(dims))
		for i := 0; i < dims; i++ {
			binary.LittleEndian.PutUint32(raw[20+4*i:], uint32(23+i))
		}
		got, valid := parseOidVectorDatum(reviewVarlena(raw))
		if !valid || len(got) != dims {
			t.Fatalf("plain oidvector datum rejected: dims=%d got=%v valid=%v", dims, got, valid)
		}
	}
	for _, tc := range []struct {
		width    int
		elemType uint32
		values   []uint32
		parse    func([]byte) ([]int32, bool)
	}{
		{4, 26, []uint32{23, 25}, func(b []byte) ([]int32, bool) {
			values, valid := parseOidArrayDatum(b)
			if !valid {
				return nil, false
			}
			out := make([]int32, len(values))
			for i, value := range values {
				out[i] = int32(value)
			}
			return out, valid
		}},
		{2, 21, []uint32{1, 3}, parseInt2ArrayDatum},
	} {
		payload := make([]byte, 20+tc.width*len(tc.values))
		binary.LittleEndian.PutUint32(payload[0:], 1)
		binary.LittleEndian.PutUint32(payload[4:], 0)
		binary.LittleEndian.PutUint32(payload[8:], tc.elemType)
		binary.LittleEndian.PutUint32(payload[12:], uint32(len(tc.values)))
		binary.LittleEndian.PutUint32(payload[16:], 1)
		for i, value := range tc.values {
			pos := 20 + i*tc.width
			if tc.width == 4 {
				binary.LittleEndian.PutUint32(payload[pos:], value)
			} else {
				binary.LittleEndian.PutUint16(payload[pos:], uint16(value))
			}
		}
		got, valid := tc.parse(reviewVarlena(payload))
		want := make([]int32, len(tc.values))
		for i, value := range tc.values {
			want[i] = int32(value)
		}
		if !valid || !reflect.DeepEqual(got, want) {
			t.Fatalf("catalog integer array rejected: got=%v valid=%v want=%v", got, valid, want)
		}
		if got, valid := tc.parse(reviewVarlena(payload[:len(payload)-1])); valid || got != nil {
			t.Fatalf("truncated catalog integer array accepted: got=%v valid=%v", got, valid)
		}
	}
}

func TestReviewTriggerArgsClassifiesVarlena(t *testing.T) {
	valid := reviewVarlena([]byte("one\x00two's\x00"))
	got, ok, why := parseTriggerArgs(valid)
	if !ok || !reflect.DeepEqual(got, []string{"one", "two's"}) || why != "" {
		t.Fatalf("valid tgargs: %v, %v, %q", got, ok, why)
	}
	external := make([]byte, 18)
	external[0], external[1] = 1, datatype.VARTAG_ONDISK
	empty, ok, why := parseTriggerArgs(reviewVarlena(nil))
	if !ok || len(empty) != 0 || why != "" {
		t.Fatalf("empty tgargs must mean no arguments: %v, %v, %q", empty, ok, why)
	}
	for _, raw := range [][]byte{
		external,
		{8, 0, 0, 0, 0xff, 0xff, 0xff, 0xff}, // 4BC，解压失败
		valid[:len(valid)-1],
	} {
		if got, ok, why := parseTriggerArgs(raw); ok || got != nil || !strings.Contains(why, "tgargs") {
			t.Fatalf("unresolved tgargs accepted: %v, %v, %q", got, ok, why)
		}
	}
}

func TestReviewConstraintTriggerAndForeignKeySemantics(t *testing.T) {
	sc := &SchemaCatalog{
		nsMap: map[uint32]string{10: "app"},
		classMap: map[uint32]*catalog.ClassRow{
			20: {OID: 20, RelNamespace: 10, RelName: "parent"},
		},
		TrigRows: []triggerRow{{
			Schema: "app", Table: "child", Name: "deferred_trg", TGType: 0x0011,
			FuncSchema: "app", Func: "check_child", Constraint: true,
			Deferrable: true, InitDeferred: true, Args: []string{},
		}},
		ConstrRows: []constrRow{
			{
				Schema: "app", Table: "child", Name: "fk_child", Type: 'f', ConfRelID: 20,
				ConKey: []int32{1, 2}, ConfKey: []int32{1, 2}, ColNames: map[int]string{1: "pa", 2: "pb"},
				ConfColNames: map[int]string{1: "ia", 2: "ib"}, MatchType: 'f',
				UpdType: 'd', DelType: 'n', DelSetCols: []int32{1}, Validated: true,
			},
			{Schema: "app", Table: "child", Name: "ck_child", Type: 'c', Expr: `"pa" > 0`, NoInherit: true, Validated: true},
		},
	}
	out := GenFullSchemaDDL(sc, map[string]bool{"trigger": true, "constraint": true})
	for _, want := range []string{
		`CREATE CONSTRAINT TRIGGER "deferred_trg" AFTER UPDATE ON "app"."child" DEFERRABLE INITIALLY DEFERRED`,
		`EXECUTE FUNCTION "app"."check_child"();`,
		`REFERENCES "app"."parent" ("ia", "ib") MATCH FULL ON UPDATE SET DEFAULT ON DELETE SET NULL ("pa")`,
		`ADD CONSTRAINT "ck_child" CHECK ("pa" > 0) NO INHERIT;`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing DDL semantics %q:\n%s", want, out)
		}
	}
}

func TestReviewForeignKeySubsetFailureDoesNotBroadenAction(t *testing.T) {
	integrity.ResetSkip()
	defer integrity.ResetSkip()
	sc := &SchemaCatalog{ConstrRows: []constrRow{{
		Schema: "app", Table: "child", Name: "fk_bad", Type: 'f', ConfRelID: 20,
		ConKey: []int32{1}, ConfKey: []int32{1}, ColNames: map[int]string{1: "pa"},
		ConfColNames: map[int]string{1: "ia"}, DelType: 'n', DelSetColsUnresolved: true,
	}}}
	out := GenFullSchemaDDL(sc, map[string]bool{"fk": true})
	if strings.Contains(out, `FOREIGN KEY (`) || strings.Contains(out, "ON DELETE SET NULL") {
		t.Fatalf("unresolved subset must not become an unrestricted action:\n%s", out)
	}
	found := false
	for _, sk := range integrity.SkippedObjects.Snapshot() {
		found = found || sk.Reason == "fk_definition_unresolved"
	}
	if !found {
		t.Fatal("unresolved foreign key did not record skip evidence")
	}
}

func TestReviewCheckQuotesMixedCaseAndReservedColumns(t *testing.T) {
	tree := `{OPEXPR :opno 96 :opfuncid 65 :opresulttype 16 :opretset false :args ({VAR :varno 1 :varattno 1 :vartype 25} {VAR :varno 1 :varattno 2 :vartype 25})}`
	got := deparseCheckExpr([]byte(tree), map[uint32]nt.OpInfo{96: {Name: "=", Kind: 'b'}}, nil,
		map[int]string{1: "MixedCase", 2: "select"})
	if got != `"MixedCase" = "select"` {
		t.Fatalf("CHECK identifiers: %q", got)
	}
}

func TestReviewBatchCheckDoesNotDuplicateTableDDL(t *testing.T) {
	row := constrRow{Schema: "app", Table: "t", Name: "ck", Type: 'c', Expr: `"x" > 0`, Validated: true}
	sc := &SchemaCatalog{ConstrRows: []constrRow{row}}
	standalone := GenFullSchemaDDL(sc, map[string]bool{"constraint": true})
	if !strings.Contains(standalone, `ADD CONSTRAINT "ck" CHECK`) || strings.Contains(standalone, "DO $pg2sql$") {
		t.Fatalf("standalone CHECK rendering changed:\n%s", standalone)
	}
	sc.BatchMode = true
	batch := GenFullSchemaDDL(sc, map[string]bool{"constraint": true})
	if !strings.Contains(batch, "DO $pg2sql$") || !strings.Contains(batch, "IF NOT EXISTS") || !strings.Contains(batch, `ADD CONSTRAINT "ck" CHECK`) {
		t.Fatalf("batch CHECK is not duplicate-safe:\n%s", batch)
	}
}

func TestReviewCheckFailureAddsSkipEvidence(t *testing.T) {
	integrity.ResetSkip()
	sc := &SchemaCatalog{ConstrRows: []constrRow{{Schema: "app", Table: "t", Name: "ck", Type: 'c', Expr: ""}}}
	out := GenFullSchemaDDL(sc, map[string]bool{"constraint": true})
	if !strings.Contains(out, "表达式无法离线反解") {
		t.Fatalf("missing CHECK fallback: %s", out)
	}
	found := false
	for _, sk := range integrity.SkippedObjects.Snapshot() {
		if sk.Reason == "check_constraint_undecoded" && sk.Table == "constraint:app.t.ck" {
			found = true
		}
	}
	if !found {
		t.Fatal("CHECK deparse failure did not add skip evidence")
	}
	integrity.ResetSkip()
}

func TestReviewSignatureAndTriggerArgsFailClosed(t *testing.T) {
	integrity.ResetSkip()
	sc := &SchemaCatalog{
		langNames: map[uint32]string{14: "sql"}, typeNames: map[uint32]string{23: "int4"},
		ProcRows: []procRow{{Schema: "app", Name: "bad", RetType: 23, SignatureUnresolved: true}},
		TrigRows: []triggerRow{{Schema: "app", Table: "t", Name: "trg", ArgsUnresolved: true}},
	}
	out := GenFullSchemaDDL(sc, map[string]bool{"function": true, "trigger": true})
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "--") {
			continue
		}
		t.Fatalf("unresolved metadata must not emit non-comment DDL: %q", line)
	}
	reasons := map[string]bool{}
	for _, sk := range integrity.SkippedObjects.Snapshot() {
		reasons[sk.Reason] = true
	}
	if !reasons["proc_signature_unresolved"] || !reasons["trigger_args_unresolved"] {
		t.Fatalf("missing fail-closed evidence: %v", reasons)
	}
	integrity.ResetSkip()
}

func TestReviewProcDependencyOrdering(t *testing.T) {
	old := datatype.DynamicTypeDefs
	t.Cleanup(func() { datatype.DynamicTypeDefs = old })
	datatype.DynamicTypeDefs = map[uint32]*datatype.TypeDef{
		100: {OID: 100, Type: 'd', Base: 101, Input: 20},
	}
	rows := []procRow{
		{OID: 1, Schema: "app", Name: "a", Body: `SELECT 'app.z()'; -- app.fake()
SELECT app.z(); /* app.fake() */`},
		{OID: 2, Schema: "app", Name: "b", Body: "SELECT 1"},
		{OID: 3, Schema: "app", Name: "z", Body: "SELECT 1"},
	}
	got, cycle := orderProcRows(rows)
	var names []string
	for _, p := range got {
		names = append(names, p.Name)
	}
	if len(cycle) != 0 || !reflect.DeepEqual(names, []string{"b", "z", "a"}) {
		t.Fatalf("SQL-body dependency order: %v, cycle=%v", names, cycle)
	}
	// 签名域 → typinput=20，必须排在类型 I/O 函数之后。
	got, cycle = orderProcRows([]procRow{
		{OID: 1, Schema: "app", Name: "a", RetType: 100},
		{OID: 20, Schema: "app", Name: "type_in"},
	})
	if cycle != nil || got[0].OID != 20 || got[1].OID != 1 {
		t.Fatalf("signature type dependency order: %+v, cycle=%v", got, cycle)
	}
	// 环稳定降级并明确返回告警对象。
	got, cycle = orderProcRows([]procRow{
		{OID: 1, Schema: "app", Name: "a", Body: "SELECT app.b()"},
		{OID: 2, Schema: "app", Name: "b", Body: "SELECT app.a()"},
	})
	if len(cycle) != 2 || got[0].Name != "a" || got[1].Name != "b" {
		t.Fatalf("cycle fallback: %+v, cycle=%v", got, cycle)
	}
}

func TestReviewSchemaCatalogInitializesProcNamespaceGate(t *testing.T) {
	nt.ResetProcNamespaces()
	t.Cleanup(nt.ResetProcNamespaces)
	sc := &SchemaCatalog{dbDir: t.TempDir(), nsMap: map[uint32]string{1: "myschema"}}
	sc.SetProcNamespaces() // 无 pg_proc 时也必须注入非 nil 空映射。
	if !nt.ProcNamespacesInjected() {
		t.Fatal("namespace gate was not initialized")
	}
	// 已知用户函数必须走 nt 的 schema 门控；缺失 OID 的兼容策略仍由 nt 决定。
	nt.SetProcNamespaces(map[uint32]string{99999: "myschema"})
	tree := `{FUNCEXPR :funcid 99999 :funcresulttype 1700 :funcretset false :funcvariadic false :funcformat 0 :args ({CONST :consttype 1700 :constlen -1 :constbyval false :constisnull false :constvalue 10 [ 0 0 0 0 0 0 0 0 ]} {CONST :consttype 23 :constlen 4 :constbyval true :constisnull false :constvalue 4 [ 2 0 0 0 ]})}`
	got := nt.DeparseNodeTree(tree, nil, map[uint32]string{99999: "numeric"}, nil)
	if strings.Contains(got, "CAST(") || !strings.Contains(got, `"myschema"."numeric"(`) {
		t.Fatalf("user function namespace gate failed: %q", got)
	}
}

func TestReviewTriggerResolvesFilteredExtensionProcByOID(t *testing.T) {
	const procOID = 26479
	sc := &SchemaCatalog{
		nsMap:      map[uint32]string{10: "round2", 11: "round2ext"},
		procNames:  map[uint32]procName{procOID: {Schema: "round2ext", Name: "trig_fn"}},
		extMembers: map[catalog.ExtKey]bool{{ClassID: catalog.ExtClassProc, ObjID: procOID}: true},
		extNames:   []string{"round2ext"},
	}
	// 扩展函数不在 ProcRows；触发器仍应通过独立 OID 身份映射解析。
	if len(sc.ProcRows) != 0 {
		t.Fatal("test setup must model a filtered extension function")
	}
	schema, name := sc.splitProcName(procOID)
	sc.TrigRows = []triggerRow{{
		OID: 26509, Schema: "round2", Table: "ext_table", Name: "ext_trg",
		TGType: 0x03, FuncSchema: schema, Func: name,
	}}
	out := GenFullSchemaDDL(sc, map[string]bool{"function": true, "trigger": true})
	for _, want := range []string{
		`CREATE TRIGGER "ext_trg" BEFORE INSERT ON "round2"."ext_table"`,
		`EXECUTE FUNCTION "round2ext"."trig_fn"();`,
		`请在目标端先执行 CREATE EXTENSION`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "oid_26479") || strings.Contains(out, `CREATE FUNCTION "round2ext"."trig_fn"`) {
		t.Fatalf("filtered extension proc identity/export contract broken:\n%s", out)
	}
}

func TestReviewAggregateAndWindowProcsAddSkipEvidence(t *testing.T) {
	integrity.ResetSkip()
	defer integrity.ResetSkip()
	sc := &SchemaCatalog{ProcRows: []procRow{
		{OID: 1, Schema: "app", Name: "sum_agg", Kind: 'a', RetType: 23},
		{OID: 2, Schema: "app", Name: "win_agg", Kind: 'w', RetType: 23},
	}}
	out := GenFullSchemaDDL(sc, map[string]bool{"function": true})
	if strings.Contains(out, `CREATE FUNCTION "app"."sum_agg"`) || strings.Contains(out, `CREATE FUNCTION "app"."win_agg"`) {
		t.Fatalf("aggregate/window must not become ordinary functions:\n%s", out)
	}
	skips := integrity.SkippedObjects.Snapshot()
	if len(skips) != 2 {
		t.Fatalf("aggregate/window skip evidence count=%d, want 2: %+v", len(skips), skips)
	}
	kinds := map[string]string{}
	for _, sk := range skips {
		if sk.Reason != "proc_kind_unsupported" || sk.RelKind != "f" || sk.Schema != "app" {
			t.Errorf("invalid skip entry: %+v", sk)
		}
		if strings.Contains(sk.Table, "sum_agg") {
			kinds["a"] = sk.Detail
		}
		if strings.Contains(sk.Table, "win_agg") {
			kinds["w"] = sk.Detail
		}
	}
	if !strings.Contains(kinds["a"], "prokind=a") || !strings.Contains(kinds["w"], "prokind=w") {
		t.Fatalf("skip details must identify unsupported prokind: %+v", kinds)
	}
}
