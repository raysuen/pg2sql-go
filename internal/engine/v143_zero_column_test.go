package engine

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func zeroColumnTupleForTest(xmin, xmax uint32, infomask uint16, posid uint16) []byte {
	raw := make([]byte, (HEAP_TUPLE_HEADER_SIZE+7)&^7)
	binary.LittleEndian.PutUint32(raw[0:], xmin)
	binary.LittleEndian.PutUint32(raw[4:], xmax)
	binary.LittleEndian.PutUint16(raw[16:], posid)
	binary.LittleEndian.PutUint16(raw[20:], infomask)
	raw[22] = (HEAP_TUPLE_HEADER_SIZE + 7) &^ 7
	return raw
}

func zeroColumnIterForTest(t *testing.T, page []byte, parallel int) *RowIter {
	t.Helper()
	path := filepath.Join(t.TempDir(), "16400")
	if err := os.WriteFile(path, page, 0o644); err != nil {
		t.Fatal(err)
	}
	return &RowIter{
		TM:        &TableMeta{Schema: "round2", RelName: "t0"},
		PageSize:  8192,
		PGVersion: 18,
		Path:      path,
		Parallel:  parallel,
	}
}

func TestZeroColumnTupleAdmission(t *testing.T) {
	raw := zeroColumnTupleForTest(100, 0, HEAP_XMIN_COMMITTED, 1)
	if !TupleSane(raw, 0) {
		t.Fatal("目录明确为零列时必须接受合法零属性元组")
	}
	if TupleSane(raw, -1) || TupleSane(raw, 1) {
		t.Fatal("列数未知或非零目录不得放行 natts=0")
	}
	for _, mutate := range []func([]byte){
		func(b []byte) { binary.LittleEndian.PutUint32(b[0:], 0) },
		func(b []byte) { binary.LittleEndian.PutUint16(b[16:], 0) },
		func(b []byte) { b[22] = 32 },
		func(b []byte) { binary.LittleEndian.PutUint16(b[20:], HEAP_HASNULL) },
		func(b []byte) { binary.LittleEndian.PutUint16(b[18:], 1) },
	} {
		bad := append([]byte(nil), raw...)
		mutate(bad)
		if TupleSane(bad, 0) {
			t.Fatalf("损坏零属性头不得放行: %x", bad)
		}
	}

	ri := zeroColumnIterForTest(t, buildAuditPage([][]byte{raw}), 1)
	if n, ok := MaxRowNattsChecked(ri.Path, ri.PageSize, false, nil); !ok || n != 0 {
		t.Fatalf("零列最大列数探测应可靠返回 0: n=%d ok=%v", n, ok)
	}
}

func TestZeroColumnOutputModes(t *testing.T) {
	page := buildAuditPage([][]byte{
		zeroColumnTupleForTest(100, 0, HEAP_XMIN_COMMITTED, 1),
		zeroColumnTupleForTest(100, 0, HEAP_XMIN_COMMITTED, 2),
	})
	for _, parallel := range []int{1, 2} {
		t.Run(string(rune('0'+parallel)), func(t *testing.T) {
			ri := zeroColumnIterForTest(t, page, parallel)
			var sql []string
			for line := range ToSQL(ri, true, nil) {
				sql = append(sql, line)
			}
			want := []string{
				`INSERT INTO "round2"."t0" DEFAULT VALUES;`,
				`INSERT INTO "round2"."t0" DEFAULT VALUES;`,
			}
			if !reflect.DeepEqual(sql, want) {
				t.Fatalf("零列 SQL: got %q want %q", sql, want)
			}

			ri = zeroColumnIterForTest(t, page, parallel)
			var count int64
			var batch []string
			for line := range ToSQLBatch(ri, true, nil, 100, &count) {
				batch = append(batch, line)
			}
			if count != 2 || !reflect.DeepEqual(batch, want) {
				t.Fatalf("零列批处理不得合成 VALUES: count=%d out=%q", count, batch)
			}

			ri = zeroColumnIterForTest(t, page, parallel)
			var csv []string
			for line := range ToData(ri, ",", nil, true) {
				csv = append(csv, line)
			}
			if !reflect.DeepEqual(csv, []string{"", "", ""}) {
				t.Fatalf("零列 CSV 应保留表头与两个空行: %q", csv)
			}

			ri = zeroColumnIterForTest(t, page, parallel)
			var text []string
			for line := range ToData(ri, "\t", nil, false) {
				text = append(text, line)
			}
			if !reflect.DeepEqual(text, []string{"", ""}) {
				t.Fatalf("零列 text 应保留两个空行: %q", text)
			}
			if got := ri.CountRows(); got != 2 {
				t.Fatalf("零列计数: got %d want 2", got)
			}
		})
	}
}

func generatedColumnTupleForTest(natts int, infomask uint16, bitmap byte, data ...byte) []byte {
	raw := make([]byte, 24, 24+len(data))
	binary.LittleEndian.PutUint32(raw[0:], 100)
	binary.LittleEndian.PutUint16(raw[16:], 1)
	binary.LittleEndian.PutUint16(raw[18:], uint16(natts))
	binary.LittleEndian.PutUint16(raw[20:], infomask)
	raw[22] = 24
	if infomask&HEAP_HASNULL != 0 {
		raw[23] = bitmap
	}
	return append(raw, data...)
}

func TestVirtualGeneratedColumnAllNullAndZeroStored(t *testing.T) {
	stored := ColumnDef{Name: "stored", TypeOID: 23, AttLen: 4, AttAlign: "i"}
	virtual := ColumnDef{Name: "virtual", TypeOID: 23, AttLen: 4, AttAlign: "i", AttGenerated: "v"}
	for _, parallel := range []int{1, 2} {
		t.Run(string(rune('0'+parallel)), func(t *testing.T) {
			deleted := generatedColumnTupleForTest(2, HEAP_XMIN_COMMITTED|HEAP_XMAX_COMMITTED|HEAP_HASNULL, 0)
			binary.LittleEndian.PutUint32(deleted[4:], 200)
			page := buildAuditPage([][]byte{
				generatedColumnTupleForTest(2, HEAP_XMIN_COMMITTED|HEAP_HASNULL, 0),
				deleted,
			})
			newIter := func() *RowIter {
				ri := zeroColumnIterForTest(t, page, parallel)
				ri.TM.Columns = []ColumnDef{stored, virtual}
				return ri
			}
			ri := newIter()
			items, ok := ri.IterTuples(0, page)
			if !ok || len(items) != 2 {
				t.Fatalf("虚拟列必须保留 natts 槽位: ok=%v rows=%d", ok, len(items))
			}
			wrong := generatedColumnTupleForTest(3, HEAP_XMIN_COMMITTED|HEAP_HASNULL, 0)
			wrongPage := buildAuditPage([][]byte{wrong})
			wrongIter := zeroColumnIterForTest(t, wrongPage, parallel)
			wrongIter.TM.Columns = []ColumnDef{stored, virtual}
			if got, ok := wrongIter.IterTuples(0, wrongPage); ok && len(got) != 0 {
				t.Fatalf("超过物理列数的 natts 必须拒绝: %d", len(got))
			}
			if wrongIter.probeRowValid(ParseTuple(wrong, 18)) {
				t.Fatal("错误 natts 不得通过有效值探测")
			}
			var wrongOut []string
			emit := func(line string) bool { wrongOut = append(wrongOut, line); return true }
			if parallel > 1 {
				wrongIter.streamScanParallel(nil, emit)
			} else {
				wrongIter.streamScanSerial(nil, emit)
			}
			if len(wrongOut) != 0 {
				t.Fatalf("回退扫描不得接受错误 natts: %q", wrongOut)
			}
			var live []string
			for line := range ToSQL(ri, true, nil) {
				live = append(live, line)
			}
			wantLive := `INSERT INTO "round2"."t0" ("stored") VALUES (NULL);`
			if !reflect.DeepEqual(live, []string{wantLive}) {
				t.Fatalf("全 NULL 存储列应经回退保留活行: %q", live)
			}
			if got := newIter().CountRows(); got != 1 {
				t.Fatalf("全 NULL 虚拟列表计数: got %d want 1", got)
			}
			ri = newIter()
			ri.IncludeDel = true
			var all []string
			for line := range ToSQL(ri, true, nil) {
				all = append(all, line)
			}
			deletedCount := 0
			for _, line := range all {
				if strings.HasPrefix(line, "-- DELETED ctid=") {
					deletedCount++
				}
			}
			if len(all) != 2 || deletedCount != 1 {
				t.Fatalf("虚拟列活/死行输出: %q", all)
			}

			// 全部列均为虚拟时物理 natts=1，虚拟列仍占 NULL 位图槽位。
			virtualPage := buildAuditPage([][]byte{generatedColumnTupleForTest(1, HEAP_XMIN_COMMITTED|HEAP_HASNULL, 0)})
			ri = zeroColumnIterForTest(t, virtualPage, parallel)
			ri.TM.Columns = []ColumnDef{virtual}
			var defaults []string
			for line := range ToSQL(ri, true, nil) {
				defaults = append(defaults, line)
			}
			if !reflect.DeepEqual(defaults, []string{`INSERT INTO "round2"."t0" DEFAULT VALUES;`}) || ri.CountRows() != 1 {
				t.Fatalf("零存储列虚拟表输出/计数错误: %q", defaults)
			}
		})
	}
}

func TestStandardTupleAdmissionRejectsCorruptHeaderOnly(t *testing.T) {
	valid := generatedColumnTupleForTest(1, HEAP_XMIN_COMMITTED, 0, 42, 0, 0, 0)
	corrupt := append([]byte(nil), valid...)
	corrupt[22] = 255
	page := buildAuditPage([][]byte{corrupt, valid})
	for _, parallel := range []int{1, 2} {
		ri := zeroColumnIterForTest(t, page, parallel)
		ri.TM.Columns = []ColumnDef{{Name: "stored", TypeOID: 23, AttLen: 4, AttAlign: "i"}}
		items, ok := ri.IterTuples(0, page)
		if ok || len(items) != 1 {
			t.Fatalf("t_hoff=255 应标记页损坏且不得产生伪 NULL 行: parallel=%d ok=%v rows=%d", parallel, ok, len(items))
		}
		if got := items[0][1].(*HeapTuple).THoff; got != 24 {
			t.Fatalf("应只保留合法元组, t_hoff=%d", got)
		}
		var out []string
		for line := range ToSQL(ri, true, nil) {
			out = append(out, line)
		}
		if !reflect.DeepEqual(out, []string{`INSERT INTO "round2"."t0" ("stored") VALUES (42);`}) {
			t.Fatalf("标准扫描串并行输出错误: %q", out)
		}
		if ri.BadCount != 1 || len(ri.BadPagesSnapshot()) != 1 {
			t.Fatalf("parallel=%d 损坏页应只记一次: bad=%d details=%v", parallel, ri.BadCount, ri.BadPagesSnapshot())
		}
	}

	// 未知列数的密文探测仍使用原 TupleSane；新增准入不得放宽它。
	if TupleSane(corrupt, -1) || !TupleSane(valid, -1) {
		t.Fatal("未知列数 TupleSane 被意外放宽")
	}
	padded := make([]byte, 32)
	copy(padded, valid[:24])
	padded[22] = 28 // TupleSane 既有的合法头部尾部对齐容差
	binary.LittleEndian.PutUint32(padded[28:], 42)
	paddedPage := buildAuditPage([][]byte{padded})
	ri := zeroColumnIterForTest(t, paddedPage, 1)
	ri.TM.Columns = []ColumnDef{{Name: "stored", TypeOID: 23, AttLen: 4, AttAlign: "i"}}
	if items, ok := ri.IterTuples(0, paddedPage); !ok || len(items) != 1 {
		t.Fatalf("合法 t_hoff 对齐容差不得被拒绝: ok=%v rows=%d", ok, len(items))
	}
	ri = &RowIter{PageSize: 8192, PGVersion: 18} // expected=-1
	items, ok := ri.IterTuples(0, page)
	if ok || len(items) != 1 {
		t.Fatalf("未知目录应拒绝损坏元组但保留合法元组: ok=%v rows=%d", ok, len(items))
	}
	if !(&HeapTuple{Raw: zeroColumnTupleForTest(100, 0, HEAP_XMIN_COMMITTED, 1), THoff: 24}).admissionSane(0) {
		t.Fatal("合法零属性元组不得被标准准入拒绝")
	}
	if (&HeapTuple{Raw: valid, THoff: 24, NAttrs: 1}).admissionSane(2) != true {
		t.Fatal("ALTER 前 natts 小于目录的合法旧布局不得被拒绝")
	}
	if (&HeapTuple{Raw: valid, THoff: 24, NAttrs: 2}).admissionSane(1) {
		t.Fatal("超过物理目录列数的 natts 必须拒绝")
	}
}

func TestZeroColumnFallbackAndDeletedRow(t *testing.T) {
	page := buildAuditPage([][]byte{
		zeroColumnTupleForTest(100, 0, HEAP_XMIN_COMMITTED, 1),
		zeroColumnTupleForTest(100, 200, HEAP_XMIN_COMMITTED|HEAP_XMAX_COMMITTED, 2),
	})
	for _, parallel := range []int{1, 2} {
		ri := zeroColumnIterForTest(t, page, parallel)
		ri.IncludeDel = true
		var out []string
		emit := func(line string) bool {
			out = append(out, line)
			return true
		}
		c := buildFmtCtx(ri.TM, fmtSQL, true, nil, ",")
		if parallel > 1 {
			ri.streamScanParallel(c, emit)
		} else {
			ri.streamScanSerial(c, emit)
		}
		deleted := 0
		for _, line := range out {
			if strings.HasPrefix(line, "-- DELETED ctid=") {
				deleted++
				if !strings.HasSuffix(line, ` DEFAULT VALUES;`) {
					t.Fatalf("删除行缺少完整 DEFAULT VALUES 语句: %q", line)
				}
			} else if line != `INSERT INTO "round2"."t0" DEFAULT VALUES;` {
				t.Fatalf("零列回退扫描输出错误: %q", line)
			}
		}
		if len(out) != 2 || deleted != 1 {
			t.Fatalf("零列回退扫描或删除标记错误: %q", out)
		}
	}
}
