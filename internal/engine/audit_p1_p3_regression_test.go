package engine

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func writeSubtransForTest(t *testing.T, datadir string, parents map[uint32]uint32) {
	t.Helper()
	dir := filepath.Join(datadir, "pg_subtrans")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, clogSegBytes)
	for xid, parent := range parents {
		binary.LittleEndian.PutUint32(buf[xid*4:], parent)
	}
	if err := os.WriteFile(filepath.Join(dir, "0000"), buf, 0o644); err != nil {
		t.Fatal(err)
	}
}

func pg11AttrTupleForTest(t *testing.T, name string, num int16, dropped, local bool, collation uint32) *HeapTuple {
	layout := pgAttributeLayout(11, false)
	offs := fieldOffsets(layout)
	fixedEnd := offs[19] + 4
	raw := make([]byte, 32+fixedEnd)
	binary.LittleEndian.PutUint32(raw[0:], 3)
	binary.LittleEndian.PutUint16(raw[18:], uint16(len(layout)))
	binary.LittleEndian.PutUint16(raw[20:], HEAP_HASNULL)
	raw[22] = 32
	raw[23], raw[24], raw[25] = 0xFF, 0xFF, 0x0F // 前 20 个定长字段非 NULL，后四个 varlena 字段为 NULL
	put32 := func(i int, v uint32) { binary.LittleEndian.PutUint32(raw[32+offs[i]:], v) }
	put16 := func(i int, v int16) { binary.LittleEndian.PutUint16(raw[32+offs[i]:], uint16(v)) }
	putBool := func(i int, v bool) {
		if v {
			raw[32+offs[i]] = 't'
		} else {
			raw[32+offs[i]] = 'f'
		}
	}
	put32(0, 1259)
	copy(raw[32+offs[1]:], name)
	put32(2, 25)
	put32(3, ^uint32(0))
	put16(4, -1)
	put16(5, num)
	put16(6, 0)
	put32(7, ^uint32(0))
	put32(8, ^uint32(0))
	putBool(9, true)
	raw[32+offs[10]], raw[32+offs[11]] = 'x', 'i'
	putBool(12, false)
	putBool(13, false)
	putBool(14, false)
	raw[32+offs[15]] = 0
	putBool(16, dropped)
	putBool(17, local)
	put16(18, 0)
	put32(19, collation)
	tup := ParseTuple(raw, 11)
	if tup == nil {
		t.Fatal("PG11 物理元组解析失败")
	}
	return tup
}

func TestPG11AttributePhysicalLayout(t *testing.T) {
	idx := attrIdx(11, false)
	// attislocal 无需单独解析，但 attisdropped 绝不能落到 islocal 槽位。
	if idx["attgenerated"] != -1 || idx["attisdropped"] != 16 {
		t.Fatalf("PG11 attrIdx 错误: %#v", idx)
	}
	local := AttrFields(pg11AttrTupleForTest(t, "note", 2, false, true, 950), 11, false)
	if local == nil || local.AttIsDropped || local.AttCollation != 950 || local.AttName != "note" || local.AttGenerated != "" {
		t.Fatalf("普通 local 列被误判或 collation 丢失: %#v", local)
	}
	dropped := AttrFields(pg11AttrTupleForTest(t, "old", 3, true, true, 0), 11, false)
	if dropped == nil || !dropped.AttIsDropped {
		t.Fatalf("dropped 列应被识别: %#v", dropped)
	}
	kept := 0
	for _, tup := range []*HeapTuple{
		pg11AttrTupleForTest(t, "id", 1, false, true, 0),
		pg11AttrTupleForTest(t, "old", 2, true, true, 0),
	} {
		if row := AttrFields(tup, 11, false); row != nil && !row.AttIsDropped {
			kept++
		}
	}
	if kept != 1 {
		t.Fatalf("dropped 列过滤错误，保留 %d 行，want 1", kept)
	}
}

func TestClogSubtransParentChainAndVisibility(t *testing.T) {
	dd := t.TempDir()
	states := map[uint32]int{
		100: ClogAborted, 101: ClogSubCommitted,
		102: ClogCommitted, 103: ClogSubCommitted,
		104: ClogInProgress, 105: ClogSubCommitted,
		106: ClogSubCommitted, 107: ClogSubCommitted, 108: ClogSubCommitted,
		200: ClogSubCommitted, 201: ClogSubCommitted,
	}
	for xid := uint32(300); xid < 364; xid++ {
		states[xid] = ClogSubCommitted
	}
	states[364] = ClogCommitted
	writeClogSeg(t, filepath.Join(dd, "pg_xact"), 0, states)
	parents := map[uint32]uint32{101: 100, 103: 102, 105: 104, 106: 106, 108: clogXactsPerS + 9, 200: 201, 201: 200}
	for xid := uint32(300); xid < 364; xid++ {
		parents[xid] = xid + 1
	}
	writeSubtransForTest(t, dd, parents)
	c := NewClogReader(dd)
	if got := c.Status(101); got != ClogAborted {
		t.Fatalf("committed child + aborted parent 必须判 aborted，got %d", got)
	}
	if q, _, ab, unk := c.Stats(); q != 1 || ab != 1 || unk != 0 {
		t.Fatalf("父链只能计一次外层查询: q=%d aborted=%d unknown=%d", q, ab, unk)
	}
	if got := c.Status(103); got != ClogCommitted {
		t.Fatalf("committed child + committed parent，got %d", got)
	}
	for _, xid := range []uint32{105, 106, 107, 108, 200, 300} {
		if got := c.Status(xid); got != -1 {
			t.Errorf("xid=%d 父链不可判时应返回 -1，got %d", xid, got)
		}
	}

	// xmin、普通 xmax、multixact updater 都必须使用解析后的父链状态。
	if tup := (&HeapTuple{TXmin: 101}); tup.IsLiveCLog(c, false) {
		t.Fatal("xmin 为 parent-aborted 子事务的元组必须剔除")
	}
	if deleted, certain := (&HeapTuple{TXmin: 3, TXmax: 103}).IsDeletedCLog(c); !deleted || !certain {
		t.Fatalf("xmax 为 parent-committed 子事务必须确定删除: deleted=%v certain=%v", deleted, certain)
	}
	off := make([]byte, 8192)
	putLE32Idx(off, 1, 1)
	putLE32Idx(off, 2, 3)
	mem := make([]byte, 8192)
	mem[1], mem[2] = 0x00, 0x04
	putLE32(mem, 4+4, 100)
	putLE32(mem, 4+8, 101)
	root := writeSegFiles(t, dd, map[string][]byte{"0000": off}, map[string][]byte{"0000": mem})
	c = NewClogReader(filepath.Dir(root))
	if got := (&HeapTuple{TXmax: 1, TInfomask: HEAP_XMAX_IS_MULTI}).judgeXmax(c); got != xmaxAlive {
		t.Fatalf("multixact updater 的父事务回滚时必须判活，got %v", got)
	}
}

func allNullTupleForTest(xmin uint32) []byte {
	raw := make([]byte, 24)
	binary.LittleEndian.PutUint32(raw[0:], xmin)
	binary.LittleEndian.PutUint16(raw[18:], 2)
	binary.LittleEndian.PutUint16(raw[20:], HEAP_HASNULL)
	raw[22] = 24
	return raw
}

func TestStandardAllNullUsesStandardPathsWithoutCLOG(t *testing.T) {
	page := buildAuditPage([][]byte{allNullTupleForTest(100)})
	for _, parallel := range []int{1, 4} {
		t.Run(string(rune('0'+parallel)), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "12345")
			if err := os.WriteFile(path, page, 0o644); err != nil {
				t.Fatal(err)
			}
			newIter := func() *RowIter {
				return &RowIter{TM: mkTestMeta(), PageSize: 8192, PGVersion: 17, Path: path, Parallel: parallel}
			}
			if got := newIter().CountRows(); got != 1 {
				t.Fatalf("标准布局全 NULL 行计数丢失: got %d", got)
			}
			var lines []string
			for line := range ToSQL(newIter(), true, nil) {
				lines = append(lines, line)
			}
			if len(lines) != 1 || !strings.Contains(lines[0], "NULL, NULL") {
				t.Fatalf("标准布局全 NULL 行导出丢失: %q", lines)
			}
			ri := newIter()
			var rows int64
			var batch []string
			for line := range ToSQLBatch(ri, true, nil, 10, &rows) {
				batch = append(batch, line)
			}
			if rows != 1 || len(batch) != 1 || !strings.Contains(batch[0], "NULL, NULL") {
				t.Fatalf("标准布局全 NULL 批导出丢失: rows=%d batch=%q", rows, batch)
			}
		})
	}
}

func TestIterTuplesRejectsOverlappingItemIDs(t *testing.T) {
	page := buildAuditPage([][]byte{mkAuditTuple(100, 0, 0, 1, "x"), mkAuditTuple(100, 0, 0, 1, "y")})
	binary.LittleEndian.PutUint32(page[28:], binary.LittleEndian.Uint32(page[24:]))
	ri := &RowIter{TM: mkTestMeta(), PageSize: 8192, PGVersion: 17}
	items, ok := ri.IterTuples(0, page)
	if ok || len(items) != 1 {
		t.Fatalf("重叠 ItemId 必须标记页结构损坏且只产生一个元组: ok=%v items=%d", ok, len(items))
	}
}

func TestIterTuplesStructuralCorruptionCountedOnce(t *testing.T) {
	const pageSize = 8192
	valid := mkAuditTuple(100, 0, HEAP_XMIN_COMMITTED, 1, "x")
	tests := []struct {
		name   string
		mutate func([]byte)
	}{
		{
			name: "out_of_bounds_itemid_offset",
			mutate: func(page []byte) {
				raw := binary.LittleEndian.Uint32(page[24:])
				raw = raw&^0x7fff | uint32(pageSize-8)
				binary.LittleEndian.PutUint32(page[24:], raw)
			},
		},
		{
			name: "malformed_tuple_t_hoff",
			mutate: func(page []byte) {
				raw := binary.LittleEndian.Uint32(page[24:])
				page[int(raw&0x7fff)+22] = 0
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			page := buildAuditPage([][]byte{valid})
			tt.mutate(page)
			ri := &RowIter{TM: mkTestMeta(), PageSize: pageSize, PGVersion: 17}
			items, ok := ri.IterTuples(0, page)
			if ok || len(items) != 0 {
				t.Fatalf("结构损坏不能静默成功: ok=%v items=%d", ok, len(items))
			}
			for _, parallel := range []int{1, 4} {
				path := filepath.Join(t.TempDir(), "12345")
				if err := os.WriteFile(path, page, 0o644); err != nil {
					t.Fatal(err)
				}
				ri := &RowIter{TM: mkTestMeta(), PageSize: pageSize, PGVersion: 17, Path: path, Parallel: parallel}
				if rows := ri.CountRows(); rows != 0 {
					t.Fatalf("parallel=%d 损坏元组不应输出: rows=%d", parallel, rows)
				}
				if ri.BadCount != 1 || len(ri.BadPagesSnapshot()) != 1 {
					t.Fatalf("parallel=%d 预扫与正式扫描后每页只能记一次坏页: bad=%d details=%v", parallel, ri.BadCount, ri.BadPagesSnapshot())
				}
			}
		})
	}
}

func TestIterTuplesIgnoresNonNormalIDsAndValidDeadTuples(t *testing.T) {
	page := buildAuditPage([][]byte{mkAuditTuple(100, 200, HEAP_XMIN_COMMITTED|HEAP_XMAX_COMMITTED, 1, "dead")})
	// 合法重定向与未使用 ItemId 没有 NORMAL 元组载荷，不应误报坏页。
	binary.LittleEndian.PutUint32(page[28:], 2<<15|4<<17)
	binary.LittleEndian.PutUint32(page[32:], 0)
	binary.LittleEndian.PutUint16(page[12:], 36)
	ri := &RowIter{TM: mkTestMeta(), PageSize: 8192, PGVersion: 17}
	items, ok := ri.IterTuples(0, page)
	if !ok || len(items) != 1 {
		t.Fatalf("合法死行及非 NORMAL ItemId 不应误报: ok=%v items=%d", ok, len(items))
	}
	for _, parallel := range []int{1, 4} {
		path := filepath.Join(t.TempDir(), "12345")
		if err := os.WriteFile(path, page, 0o644); err != nil {
			t.Fatal(err)
		}
		ri := &RowIter{TM: mkTestMeta(), PageSize: 8192, PGVersion: 17, Path: path, Parallel: parallel}
		if rows := ri.CountRows(); rows != 0 || ri.BadCount != 0 {
			t.Fatalf("parallel=%d 合法死行不应输出或记坏页: rows=%d bad=%d", parallel, rows, ri.BadCount)
		}
	}
}

func TestFallbackScanCommittedUnhintedAllNull(t *testing.T) {
	dd := t.TempDir()
	writeClogSeg(t, filepath.Join(dd, "pg_xact"), 0, map[uint32]int{100: ClogCommitted})
	c := NewClogReader(dd)
	page := buildAuditPage([][]byte{allNullTupleForTest(100)})
	for _, parallel := range []int{1, 4} {
		t.Run(string(rune('0'+parallel)), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "12345")
			if err := os.WriteFile(path, page, 0o644); err != nil {
				t.Fatal(err)
			}
			ri := &RowIter{TM: mkTestMeta(), PageSize: 8192, PGVersion: 17, Path: path, Clog: c, Parallel: parallel}
			ctx := buildFmtCtx(ri.TM, fmtSQL, true, nil, "")
			var lines []string
			emit := func(line string) bool { lines = append(lines, line); return true }
			if parallel > 1 {
				ri.streamScanParallel(ctx, emit)
			} else {
				ri.streamScanSerial(ctx, emit)
			}
			if len(lines) != 1 || !strings.Contains(lines[0], "NULL, NULL") {
				t.Fatalf("已提交无 hint 全 NULL 行不应丢失: %q", lines)
			}
		})
	}
	if q, cm, _, _ := c.Stats(); q == 0 || cm == 0 {
		t.Fatalf("全 NULL 行必须实际查询 CLOG: queries=%d committed=%d", q, cm)
	}
}

func TestCatalogClogRegistrationFiltersAbortedUnhintedTuple(t *testing.T) {
	dd := t.TempDir()
	ClearCatalogClogReaders()
	t.Cleanup(ClearCatalogClogReaders)
	writeClogSeg(t, filepath.Join(dd, "pg_xact"), 0, map[uint32]int{100: ClogAborted})
	path := filepath.Join(dd, "base", "16384", "1259")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buildAuditPage([][]byte{mkAuditTuple(100, 0, 0, 1, "x")}), 0o644); err != nil {
		t.Fatal(err)
	}
	count := func(iter func(func(*HeapTuple) bool)) int {
		n := 0
		iter(func(*HeapTuple) bool { n++; return true })
		return n
	}
	if got := count(IterSysTuples(path, 17, false)); got != 1 {
		t.Fatalf("未注册 CLOG 应保持原行为，got %d", got)
	}
	SetCatalogClogReader(dd, NewClogReader(dd))
	if got := count(IterSysTuples(path, 17, false)); got != 0 {
		t.Fatalf("注册后 aborted unhinted 系统元组必须过滤，got %d", got)
	}
	var iterErr error
	got := count(IterSysTuplesWithError(path, 17, false, func(err error) { iterErr = err }))
	if got != 0 || iterErr != nil {
		t.Fatalf("WithError 注册路径应过滤且无 I/O 错误: rows=%d err=%v", got, iterErr)
	}
	ClearCatalogClogReaders()
	if got := count(IterSysTuples(path, 17, false)); got != 1 {
		t.Fatalf("清除注册后应恢复原行为，got %d", got)
	}
}

func TestNonzeroShortTailSerialParallelAndSys(t *testing.T) {
	page := buildAuditPage([][]byte{mkAuditTuple(100, 0, HEAP_XMIN_COMMITTED, 1, "x")})
	for _, parallel := range []int{1, 4} {
		path := filepath.Join(t.TempDir(), "12345")
		if err := os.WriteFile(path, append(append([]byte(nil), page...), 1, 2, 3), 0o644); err != nil {
			t.Fatal(err)
		}
		ri := &RowIter{TM: mkTestMeta(), PageSize: 8192, PGVersion: 17, Path: path, Parallel: parallel}
		rows := 0
		emit := func(string) bool { rows++; return true }
		if parallel > 1 {
			ri.streamStdParallel(nil, emit)
		} else {
			ri.streamStdSerial(nil, emit)
		}
		if rows != 1 || ri.BadCount != 1 || atomicLoadBadPages(ri) != 1 || ri.ProgressDone != 1 {
			t.Fatalf("parallel=%d 残页应只记账不扫描: rows=%d bad=%d details=%d progress=%d", parallel, rows, ri.BadCount, atomicLoadBadPages(ri), ri.ProgressDone)
		}
	}

	TakeSysScanErrors()
	path := filepath.Join(t.TempDir(), "1259")
	if err := os.WriteFile(path, append(append([]byte(nil), page...), 1, 2, 3), 0o644); err != nil {
		t.Fatal(err)
	}
	rows := 0
	IterSysTuples(path, 17, false)(func(*HeapTuple) bool { rows++; return true })
	errs := TakeSysScanErrors()
	if rows != 1 || len(errs) != 1 || !strings.Contains(errs[0], "残页") {
		t.Fatalf("系统目录残页应告警/留痕且不扫描: rows=%d errs=%v", rows, errs)
	}
	var iterErr error
	IterSysTuplesWithError(path, 17, false, func(err error) { iterErr = err })(func(*HeapTuple) bool { return true })
	if iterErr == nil {
		t.Fatal("系统目录 WithError 必须传播非零残页")
	}
}

func atomicLoadBadPages(ri *RowIter) int { return len(ri.BadPagesSnapshot()) }

func TestToastChunkIDFullUint32Range(t *testing.T) {
	payload := []byte{5, 'x'} // 1B varlena，一个字节载荷
	for _, id := range []uint32{100000001, ^uint32(0)} {
		raw := make([]byte, 10)
		binary.LittleEndian.PutUint32(raw[0:], id)
		binary.LittleEndian.PutUint32(raw[4:], 7)
		copy(raw[8:], payload)
		if got, seq := toastLightTuple(raw, 0, nil); got != id || seq != 7 {
			t.Fatalf("toastLightTuple 拒绝合法 chunkID %d: got %d/%d", id, got, seq)
		}
		f0, f1, f2 := raw[:4], raw[4:8], raw[8:]
		got, seq, data := fieldsToChunk([]*[]byte{&f0, &f1, &f2})
		if got != id || seq != 7 || string(data) != "x" {
			t.Fatalf("fieldsToChunk 拒绝合法 chunkID %d: got %d/%d/%q", id, got, seq, data)
		}
	}
	zero := make([]byte, 10)
	copy(zero[8:], payload)
	if got, _ := toastLightTuple(zero, 0, nil); got != 0 {
		t.Fatalf("chunkID=0 必须无效，got %d", got)
	}
}

type staticPageDecryptor struct {
	page  []byte
	err   error
	calls int
}

func (d *staticPageDecryptor) Init() error { return d.err }
func (d *staticPageDecryptor) DecryptPage([]byte) ([]byte, error) {
	d.calls++
	return d.page, d.err
}

func TestMaxRowNattsDecryptsBeforeTruncation(t *testing.T) {
	plain := buildAuditPage([][]byte{mkAuditTuple(100, 0, HEAP_XMIN_COMMITTED, 1, "x")})
	cipher := make([]byte, len(plain))
	for i := range cipher {
		cipher[i] = 0xFF
	}
	path := filepath.Join(t.TempDir(), "12345")
	if err := os.WriteFile(path, cipher, 0o644); err != nil {
		t.Fatal(err)
	}
	dec := &staticPageDecryptor{page: plain}
	if n, ok := MaxRowNattsChecked(path, 8192, false, dec); !ok || n != 2 || dec.calls == 0 {
		t.Fatalf("解密后应可靠得到 natts=2: n=%d ok=%v calls=%d", n, ok, dec.calls)
	}
	if n, ok := MaxRowNattsChecked(path, 8192, false, nil); ok || n != 0 {
		t.Fatalf("无解密器的密文关系不得截列: n=%d ok=%v", n, ok)
	}
	bad := &staticPageDecryptor{err: errors.New("bad key")}
	if n, ok := MaxRowNattsChecked(path, 8192, false, bad); ok || n != 0 {
		t.Fatalf("解密失败不得按密文头截列: n=%d ok=%v", n, ok)
	}
}

type gatedPageDecryptor struct {
	mu      sync.Mutex
	calls   int
	started chan struct{}
	release chan struct{}
}

func (d *gatedPageDecryptor) Init() error { return nil }
func (d *gatedPageDecryptor) DecryptPage(b []byte) ([]byte, error) {
	d.mu.Lock()
	d.calls++
	call := d.calls
	d.mu.Unlock()
	if call == 2 {
		close(d.started)
		<-d.release
	}
	return b, nil
}

func TestParallelEarlyReturnWaitsForWorkers(t *testing.T) {
	page := buildAuditPage([][]byte{mkAuditTuple(100, 0, HEAP_XMIN_COMMITTED, 1, "x")})
	for _, fallback := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "12345")
		threePages := append(append(append([]byte(nil), page...), page...), page...)
		if err := os.WriteFile(path, threePages, 0o644); err != nil {
			t.Fatal(err)
		}
		dec := &gatedPageDecryptor{started: make(chan struct{}), release: make(chan struct{})}
		ri := &RowIter{TM: mkTestMeta(), PageSize: 8192, PGVersion: 17, Path: path, Parallel: 1, Decryptor: dec}
		done := make(chan struct{})
		go func() {
			defer close(done)
			emit := func(string) bool {
				select {
				case <-dec.started:
				case <-time.After(2 * time.Second):
					t.Error("worker 未进入下一页解密")
				}
				return false
			}
			if fallback {
				ri.streamScanParallel(nil, emit)
			} else {
				ri.streamStdParallel(nil, emit)
			}
		}()
		select {
		case <-done:
			t.Fatal("并行扫描在 worker 解密收尾前提前返回")
		case <-time.After(20 * time.Millisecond):
		}
		close(dec.release)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("停止信号未使发送逻辑退出，并行扫描未收尾")
		}
		if ri.ProgressDone < 1 {
			t.Fatalf("返回后统计应稳定: ProgressDone=%d", ri.ProgressDone)
		}
	}
}

func TestPG11LayoutHasNoGeneratedPhysicalField(t *testing.T) {
	layout := pgAttributeLayout(11, false)
	if len(layout) != 24 || layout[16].AttLen != 1 || layout[19].AttLen != 4 {
		t.Fatalf("PG11 布局列数/字段宽度错误: %#v", layout)
	}
	if got := fieldOffsets(layout)[19]; got != 104 {
		t.Fatalf("PG11 attcollation 物理偏移=%d, want 104", got)
	}
}
