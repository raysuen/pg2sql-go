package ddl

import (
	"encoding/binary"
	"strings"
	"testing"

	"pg2sql/internal/catalog"
)

func reviewTextArray(values ...string) []byte {
	payload := make([]byte, 20)
	binary.LittleEndian.PutUint32(payload[0:4], 1)
	binary.LittleEndian.PutUint32(payload[8:12], 25)
	binary.LittleEndian.PutUint32(payload[12:16], uint32(len(values)))
	for _, value := range values {
		raw := []byte(value)
		var hdr [4]byte
		binary.LittleEndian.PutUint32(hdr[:], uint32(len(raw)+4)<<2)
		payload = append(payload, hdr[:]...)
		payload = append(payload, raw...)
		for len(payload)%4 != 0 {
			payload = append(payload, 0)
		}
	}
	return payload
}

func TestReviewFunctionArgumentNamesDefaultsAndConfig(t *testing.T) {
	sc := &SchemaCatalog{
		langNames: map[uint32]string{14: "sql"},
		typeNames: map[uint32]string{23: "int4", 25: "text"},
		ProcRows: []procRow{{
			Schema: "app", Name: "f", ArgTypes: []uint32{23, 23, 25},
			ArgNames: []string{"a", "b", "c"}, ArgDefaults: []string{"2", "'x'"},
			Config:  []string{"search_path=app, pg_catalog", "work_mem=4MB"},
			RetType: 23, Language: 14, Kind: 'f', Volatile: 'i', Body: "SELECT a + b",
		}},
	}
	out := GenFullSchemaDDL(sc, map[string]bool{"function": true})
	for _, want := range []string{
		`"a" int4, "b" int4 DEFAULT 2, "c" text DEFAULT 'x'`,
		`SET "search_path" TO 'app, pg_catalog'`, `SET "work_mem" TO '4MB'`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestReviewFunctionMetadataParseWarning(t *testing.T) {
	sc := &SchemaCatalog{
		langNames: map[uint32]string{14: "sql"}, typeNames: map[uint32]string{23: "int4"},
		ProcRows: []procRow{{Schema: "app", Name: "f", ArgTypes: []uint32{23}, RetType: 23,
			Language: 14, Kind: 'f', Body: "SELECT 1", ParseWarn: "（proargdefaults 无法解析）"}},
	}
	out := GenFullSchemaDDL(sc, map[string]bool{"function": true})
	if !strings.Contains(out, "proargdefaults 无法解析") {
		t.Fatalf("解析失败必须明确告警:\n%s", out)
	}
}

func TestReviewFunctionArgumentModesFailClosed(t *testing.T) {
	payload := make([]byte, 20)
	binary.LittleEndian.PutUint32(payload[0:4], 1)
	binary.LittleEndian.PutUint32(payload[4:8], 0)
	binary.LittleEndian.PutUint32(payload[8:12], 18)
	binary.LittleEndian.PutUint32(payload[12:16], 2)
	binary.LittleEndian.PutUint32(payload[16:20], 1)
	payload = append(payload, 'i', 'o')
	if modes, ok := ParseCharArrayStrict(payload); !ok || string(modes) != "io" {
		t.Fatalf("valid modes rejected: %q %v", modes, ok)
	}
	if modes, ok := ParseCharArrayStrict(payload[:len(payload)-1]); ok || modes != nil {
		t.Fatalf("truncated modes accepted: %q", modes)
	}
	payload[len(payload)-1] = 'x'
	if modes, ok := ParseCharArrayStrict(payload); ok || modes != nil {
		t.Fatalf("invalid mode accepted: %q", modes)
	}
	sc := &SchemaCatalog{
		langNames: map[uint32]string{14: "sql"}, typeNames: map[uint32]string{23: "int4"},
		ProcRows: []procRow{{Schema: "app", Name: "bad_modes", ArgTypes: []uint32{23, 23},
			ArgModes: []byte{'i'}, RetType: 23, Language: 14, Kind: 'f', Body: "SELECT 1"}},
	}
	out := GenFullSchemaDDL(sc, map[string]bool{"function": true})
	if strings.Contains(out, "CREATE OR REPLACE FUNCTION") || !strings.Contains(out, "已省略 CREATE FUNCTION") {
		t.Fatalf("mismatched modes must omit function DDL:\n%s", out)
	}
}

func TestReviewTriggerFullMetadata(t *testing.T) {
	sc := &SchemaCatalog{TrigRows: []triggerRow{{
		Schema: "app", Table: "t", Name: "trg", FuncSchema: "app", Func: "hook",
		TGType:  0x0010, // AFTER UPDATE；转换表要求语句级触发器
		Enabled: 'D', Args: []string{"one", "two's", ""}, UpdateCols: []int32{1, 3},
		NewTable: "new_table", OldTable: "old_table",
		ColNames: map[int]string{1: "a", 3: "select"},
	}}}
	out := GenFullSchemaDDL(sc, map[string]bool{"trigger": true})
	for _, want := range []string{
		"AFTER UPDATE OF \"a\", \"select\" ON \"app\".\"t\" REFERENCING OLD TABLE AS \"old_table\" NEW TABLE AS \"new_table\"",
		"FOR EACH STATEMENT EXECUTE FUNCTION \"app\".\"hook\"('one', E'two''s', '')",
		"ALTER TABLE \"app\".\"t\" DISABLE TRIGGER \"trg\";",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestReviewTriggerUnresolvedFieldsWarn(t *testing.T) {
	sc := &SchemaCatalog{TrigRows: []triggerRow{{Schema: "app", Table: "t", Name: "trg",
		TGType: 0x0010, Enabled: 'X', HasWhen: true, ParseWarn: "（tgqual 无法解析，WHEN 条件未导出）"}}}
	out := GenFullSchemaDDL(sc, map[string]bool{"trigger": true})
	if !strings.Contains(out, "tgqual 无法解析") || !strings.Contains(out, "tgenabled=88 无法识别") {
		t.Fatalf("无法解析的触发器字段必须告警:\n%s", out)
	}
	if !strings.Contains(out, "离线无法还原") {
		t.Fatalf("未还原的 WHEN 必须保守披露:\n%s", out)
	}
}

func TestReviewTriggerWhenCondition(t *testing.T) {
	sc := &SchemaCatalog{TrigRows: []triggerRow{{
		Schema: "app", Table: "t", Name: "trg", TGType: 0x0001 | 0x0010, Enabled: 'O',
		When: `"a" > 0`, HasWhen: true,
	}}}
	out := GenFullSchemaDDL(sc, map[string]bool{"trigger": true})
	if !strings.Contains(out, `WHEN ("a" > 0)`) || !strings.Contains(out, "FOR EACH ROW") {
		t.Fatalf("缺少 WHEN 或行级触发语义:\n%s", out)
	}
}

func TestReviewTriggerUpdateOfNeverInventsColumnNames(t *testing.T) {
	sc := &SchemaCatalog{TrigRows: []triggerRow{{
		Schema: "app", Table: "t", Name: "trg", TGType: 0x0010, Enabled: 'O',
		UpdateCols: []int32{1, 99},
	}}}
	out := GenFullSchemaDDL(sc, map[string]bool{"trigger": true})
	if !strings.Contains(out, "CREATE TRIGGER \"trg\" AFTER UPDATE ON") || strings.Contains(out, "CREATE TRIGGER \"trg\" AFTER UPDATE OF") {
		t.Fatalf("列名不全时应扩大为 UPDATE，且不得输出 UPDATE OF:\n%s", out)
	}
	if strings.Contains(out, "attnum_") || strings.Contains(out, "column99") {
		t.Fatalf("不得输出合成列名:\n%s", out)
	}
	if !strings.Contains(out, "部分列名无法解析") {
		t.Fatalf("扩大触发范围必须披露:\n%s", out)
	}
}

func TestReviewSequenceOwnedBy(t *testing.T) {
	sc := &SchemaCatalog{
		classMap: map[uint32]*catalog.ClassRow{99: {OID: 99, RelName: "t", RelNamespace: 11}},
		nsMap:    map[uint32]string{11: "app"},
		SeqRows:  []*catalog.SequenceInfo{{OID: 1, Schema: "app", Name: "s", HasAttrs: true, Increment: "1", Min: "1", Max: "2147483647", OwnedBy: true, OwnerRel: 99, OwnerAtt: 2}},
	}
	// 无磁盘目录时列名不能凭空解析，应输出可追查告警而不是静默省略。
	out := GenFullSchemaDDL(sc, map[string]bool{"sequence": true})
	if !strings.Contains(out, "OWNED BY 列 attnum=2 无法解析") {
		t.Fatalf("missing unresolved OWNED BY warning:\n%s", out)
	}
	sc.SeqRows[0].OwnerCol = "id"
	out = GenFullSchemaDDL(sc, map[string]bool{"sequence": true})
	if !strings.Contains(out, `ALTER SEQUENCE "app"."s" OWNED BY "app"."t"."id";`) {
		t.Fatalf("missing OWNED BY:\n%s", out)
	}
}

func TestReviewParseTextArrayStrictRejectsTruncation(t *testing.T) {
	good := reviewTextArray("2", "'x'")
	if got, ok := parseTextArrayStrict(good); !ok || len(got) != 2 || got[1] != "'x'" {
		t.Fatalf("good array: %v, %v", got, ok)
	}
	if _, ok := parseTextArrayStrict(good[:len(good)-2]); ok {
		t.Fatal("truncated array must not be accepted")
	}
}
