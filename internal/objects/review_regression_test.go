package objects

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pg2sql/internal/config"
	"pg2sql/internal/engine"
)

type shortLargeObjectWriter struct{}

func (shortLargeObjectWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return len(p) - 1, nil
}

func TestReviewLargeObjectShortWriteFails(t *testing.T) {
	if _, err := WriteLargeObjectsSQL(shortLargeObjectWriter{}, nil, nil); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("large object short write must fail, got %v", err)
	}
}

func TestReviewLargeObjectUnresolvedAccessFailsBeforeOutput(t *testing.T) {
	for _, tc := range []struct {
		name  string
		entry *LargeObjectEntry
		want  string
	}{
		{"owner", &LargeObjectEntry{OID: 7, OwnerOID: 10, DataHex: "ab"}, "owner oid=10"},
		{"grantee", &LargeObjectEntry{OID: 8, DataHex: "ab", ACL: []LargeObjectGrant{{GranteeOID: 20, Privileges: []string{"SELECT"}}}}, "grantee oid=20"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			n, err := WriteLargeObjectsSQL(&out, []*LargeObjectEntry{tc.entry}, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) || n != 0 || out.Len() != 0 {
				t.Fatalf("must fail before output: n=%d err=%v output=%q", n, err, out.String())
			}
		})
	}
	e := &LargeObjectEntry{OID: 9, OwnerOID: 10, DataHex: "ab", ACL: []LargeObjectGrant{{GranteeOID: 20, Privileges: []string{"SELECT"}}}}
	var out strings.Builder
	if n, err := WriteLargeObjectsSQL(&out, []*LargeObjectEntry{e}, map[uint32]string{10: "owner", 20: "reader"}); err != nil || n != 1 {
		t.Fatalf("resolved access rejected: n=%d err=%v", n, err)
	}
	if !strings.Contains(out.String(), `OWNER TO "owner"`) || !strings.Contains(out.String(), `TO "reader"`) {
		t.Fatalf("resolved owner and ACL missing: %s", out.String())
	}
}

func TestReviewRoleSettingsMissingFailsClosed(t *testing.T) {
	root := t.TempDir()
	dbDir := filepath.Join(root, "base", "16384")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := loadRoleDatabaseSettings(&RoleSet{}, dbDir, root, 18, false, 8192); err == nil || !strings.Contains(err.Error(), "pg_db_role_setting") {
		t.Fatalf("missing role settings catalog must fail closed: %v", err)
	}
}

func TestReviewBuiltinRoleMembershipStillExported(t *testing.T) {
	rs := &RoleSet{
		Roles:   []RoleRow{{OID: 10, Name: "pg_read_all_data"}, {OID: 20, Name: "app"}},
		Members: []RoleMember{{Role: 10, Member: 20, Admin: true}, {Role: 20, Member: 10}},
	}
	out, notes := GenRolesDDL(rs, false)
	if strings.Contains(out, `CREATE ROLE "pg_read_all_data"`) {
		t.Fatalf("built-in role must not be recreated:\n%s", out)
	}
	for _, want := range []string{`GRANT "pg_read_all_data" TO "app" WITH ADMIN OPTION;`, `GRANT "app" TO "pg_read_all_data";`} {
		if !strings.Contains(out, want) {
			t.Errorf("missing membership %q:\n%s", want, out)
		}
	}
	if len(notes) == 0 {
		t.Fatal("skipped built-in CREATE ROLE should be reported")
	}
}

func TestReviewLargeObjectSparseGapAndDuplicate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pages  []loPageRef
		holes  int64
		reason string
	}{
		{"gap", []loPageRef{{pageno: 0}, {pageno: 2}}, 1, ""},
		{"missing-zero", []loPageRef{{pageno: 1}}, 1, ""},
		{"duplicate", []loPageRef{{pageno: 0}, {pageno: 0}}, 0, "lo_page_dup"},
		{"empty", nil, 0, "lo_page_empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			holes, reason, detail := validateLargeObjectPages(tc.pages, 0)
			if holes != tc.holes || reason != tc.reason || (reason != "" && detail == "") {
				t.Fatalf("got holes=%d %q %q, want holes=%d %q", holes, reason, detail, tc.holes, tc.reason)
			}
		})
	}
	if holes, reason, _ := validateLargeObjectPages([]loPageRef{{pageno: 0}, {pageno: 1}}, 0); holes != 0 || reason != "" {
		t.Fatalf("continuous pages rejected: holes=%d reason=%s", holes, reason)
	}
}

// v1.4.4（十审 P2）：非末页必须恒为整块 LOBLKSIZE。中间页变短（坏页/撕裂写）
// 时按序拼接会使后续字节整体错位、导出"看似成功"的错内容，必须 fail-closed 拒绝。
func TestReviewLargeObjectShortMiddlePageRejected(t *testing.T) {
	const full = 4096 // ps=8192 → 整块 hex 字符数 ps/2=4096（LOBLKSIZE=2048B）
	// 末页短合法（对象总长非整块倍数）；中间页短必须拒绝。
	cases := []struct {
		name   string
		pages  []loPageRef
		reason string
	}{
		{"middle_short", []loPageRef{{pageno: 0, hexLen: 100}, {pageno: 1, hexLen: full}}, "lo_page_short"},
		{"last_short_ok", []loPageRef{{pageno: 0, hexLen: full}, {pageno: 1, hexLen: 100}}, ""},
		{"all_full_ok", []loPageRef{{pageno: 0, hexLen: full}, {pageno: 1, hexLen: full}}, ""},
		{"single_short_ok", []loPageRef{{pageno: 0, hexLen: 100}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, reason, _ := validateLargeObjectPages(tc.pages, full)
			if reason != tc.reason {
				t.Fatalf("got reason=%q want %q", reason, tc.reason)
			}
		})
	}
}

func TestReviewLargeObjectExternalPageWithoutToastFails(t *testing.T) {
	// 18B TOAST 外联指针：0x01 + VARTAG_ONDISK(0x12) + 16B varatt_external。
	raw := make([]byte, 18)
	raw[0], raw[1] = 0x01, 0x12
	raw[2] = 8 // va_rawsize
	raw[6] = 8 // va_extinfo（未压缩）
	if _, err := decodeLargeObjectPage(raw, nil); err == nil || !strings.Contains(err.Error(), "TOAST") {
		t.Fatalf("external page without TOAST must fail, got %v", err)
	}
}

func TestReviewLargeObjectForeignToastRelationFails(t *testing.T) {
	raw := make([]byte, 18)
	raw[0], raw[1] = 0x01, 0x12
	binary.LittleEndian.PutUint32(raw[2:], 8)
	binary.LittleEndian.PutUint32(raw[6:], 8)
	binary.LittleEndian.PutUint32(raw[10:], 1000)
	binary.LittleEndian.PutUint32(raw[14:], 999)
	if _, err := decodeLargeObjectPage(raw, &engine.ToastFile{ToastRelID: 1000}); err == nil || !strings.Contains(err.Error(), "关系标识不符") {
		t.Fatalf("foreign TOAST relation must fail: %v", err)
	}
}

func TestReviewLargeObjectInlinePageDecodes(t *testing.T) {
	// 4B varlena bytea，payload = 00 ff。
	raw := []byte{24, 0, 0, 0, 0x00, 0xff}
	got, err := decodeLargeObjectPage(raw, nil)
	if err != nil || got != `\x00ff` {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestReviewLargeObjectMetadataMissingAndEmptyDiffer(t *testing.T) {
	t.Run("valid-empty", func(t *testing.T) {
		dbDir := t.TempDir()
		path := filepath.Join(dbDir, "2995")
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := collectLargeObjectMetadataChecked(dbDir, 18, false, 8192, path)
		if err != nil || len(got) != 0 {
			t.Fatalf("zero-byte regular metadata relation is a valid empty table: got=%v err=%v", got, err)
		}
	})
	t.Run("missing", func(t *testing.T) {
		dbDir := t.TempDir()
		got, err := collectLargeObjectMetadataChecked(dbDir, 18, false, 8192, filepath.Join(dbDir, "2995"))
		if err == nil || got != nil {
			t.Fatalf("missing metadata relation must fail closed: got=%v err=%v", got, err)
		}
	})
	t.Run("non-regular", func(t *testing.T) {
		dbDir := t.TempDir()
		path := filepath.Join(dbDir, "2995")
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
		if got, err := collectLargeObjectMetadataChecked(dbDir, 18, false, 8192, path); err == nil || got != nil {
			t.Fatalf("non-regular metadata relation must fail closed: got=%v err=%v", got, err)
		}
	})
	t.Run("traversal-error", func(t *testing.T) {
		dbDir := t.TempDir()
		path := filepath.Join(dbDir, "2995")
		page := reviewLargeObjectHeapPage(nil)
		if err := os.WriteFile(path, append(page, 1), 0o644); err != nil {
			t.Fatal(err)
		}
		if got, err := collectLargeObjectMetadataChecked(dbDir, 18, false, 8192, path); err == nil || got != nil {
			t.Fatalf("metadata traversal error must fail closed: got=%v err=%v", got, err)
		}
	})
}

func reviewLargeObjectTuple(loid, pageno, xmin, xmax uint32) []byte {
	// 24B 头 + oid(4B) + pageno(4B) + 4B varlena bytea("AB")。
	raw := make([]byte, 24+4+4+6)
	binary.LittleEndian.PutUint32(raw[0:], xmin)
	binary.LittleEndian.PutUint32(raw[4:], xmax)
	binary.LittleEndian.PutUint16(raw[18:], 3)
	raw[22] = 24
	binary.LittleEndian.PutUint32(raw[24:], loid)
	binary.LittleEndian.PutUint32(raw[28:], pageno)
	binary.LittleEndian.PutUint32(raw[32:], uint32(4+2)<<2)
	copy(raw[36:], "AB")
	return raw
}

func reviewLargeObjectHeapPage(tuples [][]byte) []byte {
	const ps = 8192
	page := make([]byte, ps)
	binary.LittleEndian.PutUint16(page[12:], uint16(24+4*len(tuples)))
	binary.LittleEndian.PutUint16(page[16:], ps)
	binary.LittleEndian.PutUint16(page[18:], uint16(ps)|4)
	off := ps
	for i, tuple := range tuples {
		off -= len(tuple)
		copy(page[off:], tuple)
		itemID := uint32(off) | 1<<15 | uint32(len(tuple))<<17
		binary.LittleEndian.PutUint16(page[24+4*i:], uint16(itemID))
		binary.LittleEndian.PutUint16(page[26+4*i:], uint16(itemID>>16))
	}
	binary.LittleEndian.PutUint16(page[14:], uint16(off))
	return page
}

func TestReviewLargeObjectScanUsesInjectedCLOG(t *testing.T) {
	datadir := t.TempDir()
	dbDir := filepath.Join(datadir, "base", "16384")
	xactDir := filepath.Join(datadir, "pg_xact")
	for _, dir := range []string{dbDir, xactDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// xmin=100 已提交；101 已回滚；102 已提交但被 200 已提交删除；
	// 103 已提交，xmax=201 已回滚因此仍为活行。
	states := map[uint32]byte{100: 1, 101: 2, 102: 1, 103: 1, 200: 1, 201: 2}
	seg := make([]byte, 32*8192)
	for xid, state := range states {
		seg[xid/4] |= state << (2 * (xid % 4))
	}
	if err := os.WriteFile(filepath.Join(xactDir, "0000"), seg, 0o644); err != nil {
		t.Fatal(err)
	}
	page := reviewLargeObjectHeapPage([][]byte{
		reviewLargeObjectTuple(1001, 0, 100, 0),
		reviewLargeObjectTuple(1002, 0, 101, 0),
		reviewLargeObjectTuple(1003, 0, 102, 200),
		reviewLargeObjectTuple(1004, 0, 103, 201),
	})
	path := filepath.Join(dbDir, "2613")
	if err := os.WriteFile(path, page, 0o644); err != nil {
		t.Fatal(err)
	}
	engine.ClearCatalogClogReaders()
	t.Cleanup(engine.ClearCatalogClogReaders)
	if got := largeObjectClogReader(&config.Options{}, dbDir, 8192); got != nil {
		t.Fatal("without --clog the large-object reader must remain nil")
	}
	reader := largeObjectClogReader(&config.Options{Clog: true, Datadir: datadir}, dbDir, 8192)
	if reader == nil || !reader.Available() {
		t.Fatal("available CLOG was not loaded for standalone large-object export")
	}
	scan := func(clog *engine.ClogReader) []uint32 {
		ri := &engine.RowIter{
			TM: &engine.TableMeta{Columns: []engine.ColumnDef{
				{Name: "loid", TypeOID: 26, AttLen: 4, AttAlign: "i"},
				{Name: "pageno", TypeOID: 23, AttLen: 4, AttAlign: "i"},
				{Name: "data", TypeOID: 17, AttAlign: "i"},
			}},
			PageSize: 8192, PGVersion: 18, Path: path, Clog: clog,
		}
		var loids []uint32
		complete, err := scanLargeObjectRows(ri, func(loid, pageno uint32, dataHex string) bool {
			loids = append(loids, loid)
			return true
		}, nil)
		if err != nil || !complete {
			t.Fatalf("large-object scan failed: complete=%v err=%v", complete, err)
		}
		return loids
	}
	// 无 --clog 保留旧 hint-bit 启发式：无法判定的 xmin/xmax 均按活行处理。
	if got := scan(nil); len(got) != 4 || got[0] != 1001 || got[1] != 1002 || got[2] != 1003 || got[3] != 1004 {
		t.Fatalf("legacy no-CLOG heuristic changed: %v", got)
	}
	if got := scan(reader); len(got) != 2 || got[0] != 1001 || got[1] != 1004 {
		t.Fatalf("CLOG must exclude aborted and committed-deleted rows: %v", got)
	}
	if queries, committed, aborted, _ := reader.Stats(); queries == 0 || committed == 0 || aborted == 0 {
		t.Fatalf("large-object scan did not consult CLOG: queries=%d committed=%d aborted=%d", queries, committed, aborted)
	}
}
