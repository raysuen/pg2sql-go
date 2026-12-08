package engine

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"pg2sql/internal/datatype"
)

func toastForTest(pos []ChunkPos, pages map[int]map[int][]byte) *ToastFile {
	return &ToastFile{
		PageSize:  8192,
		PosIndex:  map[uint32][]ChunkPos{1000: pos},
		PageCache: pages,
		CacheMax:  8,
	}
}

func TestToastReassembleRequiresContiguousUniqueSeq(t *testing.T) {
	pages := map[int]map[int][]byte{
		0: {10: []byte("hel"), 20: []byte("lo")},
		1: {30: []byte("!")},
	}
	valid := []ChunkPos{{Seq: 1, Pageno: 0, Off: 20}, {Seq: 0, Pageno: 0, Off: 10}}
	before := append([]ChunkPos(nil), valid...)
	if got := string(toastForTest(valid, pages).FetchAndReassemble(1000, 5)); got != "hello" {
		t.Fatalf("乱序但连续的 chunk 应正确重组，got %q", got)
	}
	if !reflect.DeepEqual(valid, before) {
		t.Fatalf("重组不得修改调用方持有的 positions: got %#v want %#v", valid, before)
	}
	cases := map[string][]ChunkPos{
		"gap":          {{Seq: 0, Pageno: 0, Off: 10}, {Seq: 2, Pageno: 1, Off: 30}},
		"duplicate":    {{Seq: 0, Pageno: 0, Off: 10}, {Seq: 0, Pageno: 0, Off: 20}, {Seq: 1, Pageno: 1, Off: 30}},
		"not_zero":     {{Seq: 1, Pageno: 0, Off: 10}, {Seq: 2, Pageno: 0, Off: 20}},
		"missing_page": {{Seq: 0, Pageno: 9, Off: 10}},
		"missing_off":  {{Seq: 0, Pageno: 0, Off: 99}},
	}
	for name, pos := range cases {
		t.Run(name, func(t *testing.T) {
			if got := toastForTest(pos, pages).FetchAndReassemble(1000, 0); got != nil {
				t.Fatalf("非法 Seq 或缺失 chunk 应拒绝重组，got %q", got)
			}
		})
	}
	if got := toastForTest(valid, pages).FetchAndReassemble(1000, 6); got != nil {
		t.Fatalf("expectedSize 不符应拒绝重组，got %q", got)
	}
	if got := toastForTest(valid, pages).FetchAndReassemble(1000, 0); !bytes.Equal(got, []byte("hello")) {
		t.Fatalf("expectedSize=0 应保持兼容，got %q", got)
	}
}

func externalPointerForTest(rawSize, extSize, valueID, method uint32) []byte {
	raw := make([]byte, 18)
	raw[0], raw[1] = 0x01, datatype.VARTAG_ONDISK
	binary.LittleEndian.PutUint32(raw[2:], rawSize)
	binary.LittleEndian.PutUint32(raw[6:], extSize|method<<30)
	binary.LittleEndian.PutUint32(raw[10:], valueID)
	binary.LittleEndian.PutUint32(raw[14:], 999)
	return raw
}

func TestDecodeFieldsUsesRawSizeMinusHeader(t *testing.T) {
	ptr := externalPointerForTest(9, 9, 1000, 0) // RawSize-4=5
	tf := toastForTest([]ChunkPos{{Seq: 0, Pageno: 0, Off: 10}}, map[int]map[int][]byte{0: {10: []byte("hello")}})
	tm := &TableMeta{Columns: []ColumnDef{{Name: "v", TypeOID: 25, AttLen: -1, AttAlign: "i"}}}
	got := decodeFields([]*[]byte{&ptr}, tm, tf, nil)
	if len(got) != 1 || got[0] == nil || *got[0] != "hello" || tf.MissingCount != 0 {
		t.Fatalf("未压缩外联值应按 RawSize-4 重组，got=%v value=%q missing=%d", got, *got[0], tf.MissingCount)
	}
}

func TestDecodeFieldsCompressedUsesStoredSizeThenRawSize(t *testing.T) {
	// PGLZ: 一个字面量 'a' + 一个长度 19、偏移 1 的匹配，解压为 20 个 'a'。
	compressed := []byte{20, 0, 0, 0, 0x02, 'a', 0x0f, 0x01, 0x01}
	// v1.4.3（五审 P0）：真实 PG 的 va_extsize = toast 表 chunk 数据总字节
	// （tcinfo 4B + 压缩流），即 len(compressed)，不含额外 +4 的虚增。
	ptr := externalPointerForTest(24, uint32(len(compressed)), 1000, 0)
	tf := toastForTest([]ChunkPos{{Seq: 0, Pageno: 0, Off: 10}}, map[int]map[int][]byte{0: {10: compressed}})
	tm := &TableMeta{Columns: []ColumnDef{{Name: "v", TypeOID: 25, AttLen: -1, AttAlign: "i"}}}
	got := decodeFields([]*[]byte{&ptr}, tm, tf, nil)
	want := strings.Repeat("a", 20)
	if len(got) != 1 || got[0] == nil || *got[0] != want || tf.MissingCount != 0 || tf.CorruptCount != 0 {
		t.Fatalf("压缩外联值应按 ExtSize 全量重组（含 tcinfo）再按 RawSize-4 解压，got=%v missing=%d corrupt=%d", got, tf.MissingCount, tf.CorruptCount)
	}
}

func TestDecodeFieldsRejectsForeignToastRelation(t *testing.T) {
	ptr := externalPointerForTest(9, 9, 1000, 0)
	binary.LittleEndian.PutUint32(ptr[14:], 1000)
	tf := toastForTest([]ChunkPos{{Seq: 0, Pageno: 0, Off: 10}}, map[int]map[int][]byte{0: {10: []byte("hello")}})
	tm := &TableMeta{ToastRelID: 999, Columns: []ColumnDef{{Name: "v", TypeOID: 25, AttLen: -1, AttAlign: "i"}}}
	got := decodeFields([]*[]byte{&ptr}, tm, tf, nil)
	if len(got) != 1 || got[0] != &toastCorruptPlaceholder || tf.CorruptCount != 1 || tf.MissingCount != 0 {
		t.Fatalf("foreign TOAST pointer must be corrupt: got=%v corrupt=%d missing=%d", got, tf.CorruptCount, tf.MissingCount)
	}
}

func TestDecodeFieldsPreservesToastCounters(t *testing.T) {
	tm := &TableMeta{Columns: []ColumnDef{{Name: "v", TypeOID: 25, AttLen: -1, AttAlign: "i"}}}
	missingPtr := externalPointerForTest(9, 9, 1000, 0)
	missing := toastForTest([]ChunkPos{{Seq: 0, Pageno: 7, Off: 10}}, map[int]map[int][]byte{})
	decodeFields([]*[]byte{&missingPtr}, tm, missing, nil)
	if missing.MissingCount != 1 || missing.CorruptCount != 0 {
		t.Fatalf("缺失 chunk 计数错误: missing=%d corrupt=%d", missing.MissingCount, missing.CorruptCount)
	}

	// v1.4.3（五审 P0）：ExtSize = chunk 数据总字节（含 tcinfo）。构造 5B 数据让
	// 重组成功（长度匹配），再由 pglz 解压失败计入 corrupt；若仍用 1B chunk，
	// 会在重组长度校验先失败而记 missing。
	corruptPtr := externalPointerForTest(24, 5, 1000, 0)
	corrupt := toastForTest([]ChunkPos{{Seq: 0, Pageno: 0, Off: 10}}, map[int]map[int][]byte{0: {10: {20, 0, 0, 0, 0xff}}})
	decodeFields([]*[]byte{&corruptPtr}, tm, corrupt, nil)
	if corrupt.MissingCount != 0 || corrupt.CorruptCount != 1 {
		t.Fatalf("损坏压缩流计数错误: missing=%d corrupt=%d", corrupt.MissingCount, corrupt.CorruptCount)
	}
}

func TestDecodeFieldsRejectsMalformedExternalPointers(t *testing.T) {
	base := externalPointerForTest(9, 9, 1000, 0)
	cases := map[string][]byte{
		"valueid_below_100": externalPointerForTest(9, 9, 99, 0),
		"toastrelid_below_100": func() []byte {
			p := append([]byte(nil), base...)
			binary.LittleEndian.PutUint32(p[14:], 99)
			return p
		}(),
		"zero_rawsize": externalPointerForTest(0, 9, 1000, 0),
		"zero_extsize": externalPointerForTest(9, 0, 1000, 0),
		"truncated":    base[:17],
	}
	for name, ptr := range cases {
		t.Run(name, func(t *testing.T) {
			tf := toastForTest(nil, nil)
			tm := &TableMeta{ToastRelID: 999, Columns: []ColumnDef{{Name: "v", TypeOID: 25, AttLen: -1, AttAlign: "i"}}}
			got := decodeFields([]*[]byte{&ptr}, tm, tf, nil)
			if len(got) != 1 || got[0] != &toastCorruptPlaceholder {
				t.Fatalf("非法外联指针必须走损坏占位符：got=%v", got)
			}
			if tf.CorruptCount != 1 || tf.MissingCount != 0 {
				t.Fatalf("非法外联指针计数错误：corrupt=%d missing=%d", tf.CorruptCount, tf.MissingCount)
			}
		})
	}
}

func TestDecodeFieldsCountsMissingToastDecryptor(t *testing.T) {
	ptr := externalPointerForTest(9, 9, 1000, 0)
	tf := &ToastFile{ToastRelID: 999, RequireDecryptor: true}
	tm := &TableMeta{ToastRelID: 999, Columns: []ColumnDef{{Name: "v", TypeOID: 25, AttLen: -1, AttAlign: "i"}}}
	got := decodeFields([]*[]byte{&ptr}, tm, tf, nil)
	if len(got) != 1 || got[0] != &toastMissingPlaceholder || tf.KeyMissingCount != 1 || tf.MissingCount != 0 {
		t.Fatalf("missing TOAST decryptor must be counted before fetch: got=%v key_missing=%d missing=%d", got, tf.KeyMissingCount, tf.MissingCount)
	}
}

func TestDeletedOutCountsOnlySuccessfullyEmittedRows(t *testing.T) {
	page := buildAuditPage([][]byte{
		mkAuditTuple(100, 0, HEAP_XMIN_COMMITTED, 1, "a"),
		mkAuditTuple(100, 200, HEAP_XMIN_COMMITTED|HEAP_XMAX_COMMITTED, 2, "b"),
		mkAuditTuple(100, 201, HEAP_XMIN_COMMITTED, 3, "c"),
		mkAuditTuple(100, 202, HEAP_XMIN_COMMITTED|HEAP_XMAX_COMMITTED, 4, "d"),
		mkAuditTuple(100, 0, HEAP_XMIN_COMMITTED, 5, "e"),
	})
	path := filepath.Join(t.TempDir(), "12345")
	if err := os.WriteFile(path, page, 0o600); err != nil {
		t.Fatal(err)
	}
	type streamCase struct {
		name string
		run  func(*RowIter, *fmtCtx, func(string) bool)
	}
	streams := []streamCase{
		{"std_serial", (*RowIter).streamStdSerial},
		{"std_parallel", (*RowIter).streamStdParallel},
	}
	allStreams := []streamCase{
		streams[0], streams[1],
		{"scan_serial", (*RowIter).streamScanSerial},
		{"scan_parallel", (*RowIter).streamScanParallel},
	}
	modes := []struct {
		name         string
		includeDel   bool
		onlyDeleted  bool
		wantDeleted  int64
		wantPrefixes []string
	}{
		{"only_deleted", true, true, 2, []string{"-- DELETED", "-- SUSPECTED_DELETED"}},
		{"deleted", true, false, 1, []string{"INSERT", "-- DELETED"}},
	}
	for _, stream := range streams {
		for _, parallel := range []int{1, 4} {
			for _, mode := range modes {
				t.Run(fmt.Sprintf("%s/p%d/%s", stream.name, parallel, mode.name), func(t *testing.T) {
					ri := &RowIter{TM: mkTestMeta(), PageSize: 8192, PGVersion: 17, Path: path,
						IncludeDel: mode.includeDel, OnlyDeleted: mode.onlyDeleted, Parallel: parallel, Limit: 2}
					var out []string
					stream.run(ri, buildFmtCtx(ri.TM, fmtSQL, true, nil, ""), func(line string) bool {
						out = append(out, line)
						return true
					})
					if len(out) != 2 {
						t.Fatalf("Limit=2 应实际输出 2 行：got=%d %q", len(out), out)
					}
					for i, prefix := range mode.wantPrefixes {
						if !strings.HasPrefix(out[i], prefix) {
							t.Errorf("out[%d] 前缀错误：got=%q want=%q", i, out[i], prefix)
						}
					}
					if got := atomic.LoadInt64(&ri.DeletedOut); got != mode.wantDeleted {
						t.Fatalf("DeletedOut 必须按成功 emit 计数：got=%d want=%d", got, mode.wantDeleted)
					}
				})
			}
		}
	}
	for _, stream := range allStreams[2:] {
		t.Run(stream.name+"/scan_count_matches_output", func(t *testing.T) {
			ri := &RowIter{TM: mkTestMeta(), PageSize: 8192, PGVersion: 17, Path: path,
				IncludeDel: true, OnlyDeleted: true, Parallel: 4, Limit: 5}
			var emittedDeleted int64
			stream.run(ri, buildFmtCtx(ri.TM, fmtSQL, true, nil, ""), func(line string) bool {
				if strings.HasPrefix(line, "-- DELETED") || strings.HasPrefix(line, "-- SUSPECTED_DELETED") {
					emittedDeleted++
				}
				return true
			})
			if emittedDeleted == 0 {
				t.Fatal("扫描回退应至少恢复一个删除候选")
			}
			if got := atomic.LoadInt64(&ri.DeletedOut); got != emittedDeleted {
				t.Fatalf("扫描回退 DeletedOut 必须与实际输出一致：got=%d emitted=%d", got, emittedDeleted)
			}
		})
	}
	for _, stream := range allStreams {
		t.Run(stream.name+"/emit_rejected", func(t *testing.T) {
			ri := &RowIter{TM: mkTestMeta(), PageSize: 8192, PGVersion: 17, Path: path,
				IncludeDel: true, OnlyDeleted: true, Parallel: 4, Limit: 2}
			stream.run(ri, buildFmtCtx(ri.TM, fmtSQL, true, nil, ""), func(string) bool { return false })
			if got := atomic.LoadInt64(&ri.DeletedOut); got != 0 {
				t.Fatalf("emit 拒绝的删除行不得计数：got=%d", got)
			}
		})
	}
}

func TestBuildFmtCtxPreservesRequestedFieldOrder(t *testing.T) {
	str := func(s string) *string { return &s }
	tm := &TableMeta{
		Schema:  "s",
		RelName: "t",
		Columns: []ColumnDef{
			{Name: "id", TypeOID: 25, AttLen: -1, AttAlign: "i"},
			{Name: "v", TypeOID: 25, AttLen: -1, AttAlign: "i"},
			{Name: "other", TypeOID: 25, AttLen: -1, AttAlign: "i"},
			{Name: "dropped", TypeOID: 25, AttLen: -1, AttAlign: "i", Dropped: true},
			{Name: "virtual", TypeOID: 25, AttLen: -1, AttAlign: "i", AttGenerated: "v"},
		},
	}
	row := &Row{Values: []*string{str("1"), str("two"), str("3")}}
	fields := []string{"other", "v", "id", "v", "missing"}

	csvCtx := buildFmtCtx(tm, fmtCSV, false, fields, ",")
	if got := strings.Join(intsToStrings(csvCtx.outIdx), ","); got != "2,1,0" {
		t.Fatalf("CSV 字段顺序应遵循 --fields 且去重，got %s", got)
	}
	if got := csvCtx.headerLine(); got != "other,v,id" {
		t.Fatalf("CSV 表头顺序错误，got %q", got)
	}
	if got := csvCtx.formatRow(row); got != "3,two,1" {
		t.Fatalf("CSV 行值顺序错误，got %q", got)
	}

	sqlCtx := buildFmtCtx(tm, fmtSQL, true, fields, "")
	if got := sqlCtx.colStr; got != `("other", "v", "id")` {
		t.Fatalf("INSERT 列顺序错误，got %s", got)
	}
	if got := sqlCtx.formatRow(row); got != `INSERT INTO "s"."t" ("other", "v", "id") VALUES ('3', 'two', '1');` {
		t.Fatalf("INSERT 值顺序错误，got %q", got)
	}

	textCtx := buildFmtCtx(tm, fmtText, false, fields, "\t")
	if got := textCtx.formatRow(row); got != "3\ttwo\t1" {
		t.Fatalf("COPY text 行值顺序错误，got %q", got)
	}
}

func intsToStrings(v []int) []string {
	out := make([]string, len(v))
	for i, n := range v {
		out[i] = fmt.Sprintf("%d", n)
	}
	return out
}

func TestCTIDOffnumAndScanOffsetSemantics(t *testing.T) {
	page := buildAuditPage([][]byte{mkAuditTuple(100, 200, HEAP_XMIN_COMMITTED|HEAP_XMAX_COMMITTED, 1, "x")})
	path := filepath.Join(t.TempDir(), "12345")
	if err := os.WriteFile(path, page, 0o600); err != nil {
		t.Fatal(err)
	}
	newIter := func() *RowIter {
		return &RowIter{TM: mkTestMeta(), PageSize: 8192, PGVersion: 17, Path: path, IncludeDel: true, Parallel: 1}
	}
	collect := func(ri *RowIter, scan bool) string {
		t.Helper()
		c := buildFmtCtx(ri.TM, fmtSQL, true, nil, "")
		var out []string
		emit := func(s string) bool { out = append(out, s); return true }
		if scan {
			ri.streamScanSerial(c, emit)
		} else {
			ri.streamStdSerial(c, emit)
		}
		if len(out) != 1 {
			t.Fatalf("应输出 1 行，got %d: %q", len(out), out)
		}
		return out[0]
	}
	if line := collect(newIter(), false); !strings.Contains(line, "-- DELETED ctid=(0,1)") {
		t.Fatalf("标准 ItemId 路径应输出 1 基 offnum=1，got %q", line)
	}
	upper := int(binary.LittleEndian.Uint16(page[14:]))
	if line := collect(newIter(), true); !strings.Contains(line, fmt.Sprintf("-- DELETED ctid=(0,%d)", upper)) {
		t.Fatalf("扫描回退应保留页内字节偏移 %d，got %q", upper, line)
	}
}

func TestSysCheckedAPIsDistinguishEmptyFromErrors(t *testing.T) {
	dir := t.TempDir()
	if got, err := DetectSysFileWithError(dir, 123, map[string]bool{"x": true}, 8192); err != nil || got != "" {
		t.Fatalf("正常空目录应返回空路径和 nil，got %q, %v", got, err)
	}
	var iterErr error
	IterSysTuplesWithError(dir, 17, false, func(err error) { iterErr = err })(func(*HeapTuple) bool { return true })
	if iterErr != nil {
		t.Fatalf("正常空目录遍历不应报错，got %v", iterErr)
	}
	if _, err := ProbePageSizeWithError(dir); err == nil {
		t.Fatal("把目录当堆文件探测应报错")
	}
	if _, err := ProbePageSizeWithError(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("缺失文件探测应报错")
	}
	if _, err := DetectSysFileWithError(filepath.Join(dir, "missing"), 123, nil, 8192); err == nil {
		t.Fatal("缺失目录探测应报错")
	}
	iterErr = nil
	IterSysTuplesWithError(filepath.Join(dir, "missing"), 17, false, func(err error) { iterErr = err })(func(*HeapTuple) bool { return true })
	if iterErr == nil {
		t.Fatal("缺失路径遍历应传播错误")
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, npages, err := IterSysTuplesOneWithError(empty, 17, false, 0, func(*HeapTuple) bool { return true }); err != nil || !ok || npages != 0 {
		t.Fatalf("正常空文件应成功且 0 页，got ok=%v npages=%d err=%v", ok, npages, err)
	}
	if ps, err := ProbePageSizeWithError(empty); err != nil || ps != 8192 {
		t.Fatalf("空文件页大小应回退 8192，got ps=%d err=%v", ps, err)
	}
}

func TestSegFilesWithErrorAndLegacySysReport(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "123")
	if err := os.WriteFile(base, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(base+".1", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := SegFilesWithError(base)
	if err != nil || !reflect.DeepEqual(files, []string{base, base + ".1"}) {
		t.Fatalf("段文件枚举错误: files=%v err=%v", files, err)
	}
	if _, err := SegFilesWithError(filepath.Join(dir, "absent", "123")); err == nil {
		t.Fatal("缺失段目录应传播错误")
	}

	TakeSysScanErrors()
	parentFile := filepath.Join(dir, "parent-file")
	if err := os.WriteFile(parentFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	IterSysTuples(filepath.Join(parentFile, "123"), 17, false)(func(*HeapTuple) bool { return true })
	if got := TakeSysScanErrors(); len(got) == 0 {
		t.Fatal("旧系统表 API 的 I/O 错误必须进入全局报告收集器")
	}
}
