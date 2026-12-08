// v1.4.3（六审 B1/B2/B3）：TOAST 索引预建解密失败记账、孤外置指针计数、
// InvalidTransactionId 拒绝的回归用例。
package engine

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// TestV143BuildIndexDecryptFailureCounted：单页 TOAST 文件在串行/并行索引
// 预建阶段解密失败都必须计入 readErrPages（export.go 的 EncIndexEmpty 判据
// 依赖它；旧实现 <=8192B 的全失败文件不置位，外置列全 NULL 仍 rc=0）。
func TestV143BuildIndexDecryptFailureCounted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "99999")
	page := make([]byte, 8192)
	binary.LittleEndian.PutUint16(page[12:], 24)
	binary.LittleEndian.PutUint16(page[14:], 8192)
	binary.LittleEndian.PutUint16(page[16:], 8192)
	binary.LittleEndian.PutUint16(page[18:], 8192|4)
	if err := os.WriteFile(path, page, 0o644); err != nil {
		t.Fatal(err)
	}

	dec := &failDecryptor{}
	tf := &ToastFile{Path: path, PageSize: 8192, Decryptor: dec}
	tf.BuildIndex(false)
	if got := atomic.LoadInt64(&dec.called); got == 0 {
		t.Fatal("测试前提不成立：串行索引预建未调用解密器")
	}
	if got := tf.ReadErrPages(); got != 1 {
		t.Fatalf("串行索引预建解密失败计数 = %d, want 1", got)
	}
	if len(tf.PosIndex) != 0 {
		t.Fatalf("解密失败页不得进 PosIndex，got %d 条", len(tf.PosIndex))
	}

	tfp := &ToastFile{Path: path, PageSize: 8192, Decryptor: &failDecryptor{}}
	tfp.BuildIndexParallel(2, false)
	if got := tfp.ReadErrPages(); got != 1 {
		t.Fatalf("并行索引预建解密失败计数 = %d, want 1", got)
	}
	if len(tfp.PosIndex) != 0 {
		t.Fatalf("并行解密失败页不得进 PosIndex，got %d 条", len(tfp.PosIndex))
	}

	var nilTF *ToastFile
	if got := nilTF.ReadErrPages(); got != 0 {
		t.Fatalf("nil 接收者应返回 0，got %d", got)
	}
}

// TestV143OrphanExternalPointerCounted：外置指针存在但无 TOAST 上下文
// （ToastRelID==0 却出现外联列）时必须计入孤指针缺失并输出缺失占位符，
// 由 RowIter.ToastMissing 汇总，报告不能零计数。
func TestV143OrphanExternalPointerCounted(t *testing.T) {
	tm := &TableMeta{Columns: []ColumnDef{{Name: "v", TypeOID: 25, AttLen: -1, AttAlign: "i"}}}
	ptr := externalPointerForTest(9, 9, 1000, 0)

	var orphan int64
	got := decodeFields([]*[]byte{&ptr}, tm, nil, &orphan)
	if len(got) != 1 || got[0] != &toastMissingPlaceholder || orphan != 1 {
		t.Fatalf("孤外置指针应计缺失并输出占位符，got=%v orphan=%d", got, orphan)
	}

	// 无 RowIter 上下文的调用传 nil 通道：不得 panic。
	if got := decodeFields([]*[]byte{&ptr}, tm, nil, nil); len(got) != 1 || got[0] != &toastMissingPlaceholder {
		t.Fatalf("nil 通道调用应保持占位符输出，got=%v", got)
	}

	// RowIter 汇总：仅孤指针。
	ri := &RowIter{TM: tm}
	decodeFields([]*[]byte{&ptr}, tm, nil, &ri.OrphanExtMissing)
	if got := ri.ToastMissing(); got != 1 {
		t.Fatalf("RowIter.ToastMissing 孤指针汇总 = %d, want 1", got)
	}

	// 孤指针 + 真实 TOAST 缺失合并。
	missing := toastForTest([]ChunkPos{{Seq: 0, Pageno: 7, Off: 10}}, map[int]map[int][]byte{})
	ri2 := &RowIter{TM: tm, Toast: missing}
	decodeFields([]*[]byte{&ptr}, tm, missing, &ri2.OrphanExtMissing)
	decodeFields([]*[]byte{&ptr}, tm, nil, &ri2.OrphanExtMissing)
	if got := ri2.ToastMissing(); got != 2 {
		t.Fatalf("孤指针+TOAST 缺失汇总 = %d, want 2", got)
	}
}

// mkExtPointerTuple：24B 头 + (int4 id, 外置 varlena 指针) 的合成元组。
func mkExtPointerTuple(xmin uint32, id int32, ptr []byte) []byte {
	data := make([]byte, 4+len(ptr))
	binary.LittleEndian.PutUint32(data[0:], uint32(id))
	copy(data[4:], ptr)
	tup := make([]byte, 24)
	binary.LittleEndian.PutUint32(tup[0:], xmin)
	binary.LittleEndian.PutUint16(tup[18:], 2) // natts
	binary.LittleEndian.PutUint16(tup[20:], HEAP_XMIN_COMMITTED)
	tup[22] = 24
	return append(tup, data...)
}

// TestV143OrphanNotCountedWhenToastDeliberatelyOmitted：七审确认回归——--count
// 模式有意不加载 TOAST（ToastRelID!=0、ri.Toast==nil），buildRow 仍会解码字段，
// 孤指针计数若只看 toast==nil 会把完好数据虚报为 toast_missing（count --report
// 恒告警）。只有目录不一致（ToastRelID==0）才算孤指针缺失。
func TestV143OrphanNotCountedWhenToastDeliberatelyOmitted(t *testing.T) {
	ptr := externalPointerForTest(9, 9, 1000, 0)
	tm := &TableMeta{
		ToastRelID: 12345,
		Columns: []ColumnDef{
			{Name: "id", TypeOID: 23, AttLen: 4, AttNum: 1, AttAlign: "i", AttByVal: true},
			{Name: "v", TypeOID: 25, AttLen: -1, AttNum: 2, AttAlign: "i"},
		},
	}
	var orphan int64
	decodeFields([]*[]byte{nil, &ptr}, tm, nil, &orphan)
	if orphan != 0 {
		t.Fatalf("有意不加载 TOAST 时不得计孤指针缺失，orphan=%d", orphan)
	}

	page := buildAuditPage([][]byte{mkExtPointerTuple(100, 1, ptr)})
	path := filepath.Join(t.TempDir(), "12345")
	if err := os.WriteFile(path, page, 0644); err != nil {
		t.Fatal(err)
	}
	ri := &RowIter{TM: tm, PageSize: 8192, PGVersion: 17, Path: path, Parallel: 1}
	if n := ri.CountRows(); n != 1 {
		t.Fatalf("CountRows = %d, want 1", n)
	}
	if got := ri.ToastMissing(); got != 0 {
		t.Fatalf("count 模式外置列不得计入 toast_missing，got %d", got)
	}
}

// TestV143RawStatusInvalidXidNotCommitted：xid 0（InvalidTransactionId）不是
// 有效事务，rawStatus 必须返回不可判（-1）而非已提交；Bootstrap/Frozen 仍已提交。
func TestV143RawStatusInvalidXidNotCommitted(t *testing.T) {
	c := &ClogReader{}
	if got := c.rawStatus(0); got != -1 {
		t.Fatalf("rawStatus(0) = %d, want -1（不可判）", got)
	}
	if got := c.rawStatus(1); got != ClogCommitted {
		t.Fatalf("rawStatus(1) = %d, want ClogCommitted", got)
	}
	if got := c.rawStatus(2); got != ClogCommitted {
		t.Fatalf("rawStatus(2) = %d, want ClogCommitted", got)
	}
}

// TestV143TupleSaneRejectsInvalidXmin：t_xmin=0 的"元组"在真实 heap 中不存在，
// 标准解析路径必须在 TupleSane 层拒绝（旧实现放行 → CLOG 视为已提交 → 垃圾行导出）。
func TestV143TupleSaneRejectsInvalidXmin(t *testing.T) {
	good := mkAuditTuple(100, 0, HEAP_XMIN_COMMITTED, 1, "a")
	if !TupleSane(good, 2) {
		t.Fatal("xmin=100 的正常元组不应被拒")
	}
	bad := mkAuditTuple(0, 0, HEAP_XMIN_COMMITTED, 2, "b")
	if TupleSane(bad, 2) {
		t.Fatal("xmin=0 的伪元组必须被 TupleSane 拒绝")
	}
}

// TestV143ZeroXminGhostNotExported：页内混入 xmin=0 伪元组时，仅正常元组导出，
// 伪元组绝不能以活行出现在输出里（同时该页按结构损坏记账，属预期）。
// 注：mkAuditTuple 的数据区固定 6B，只支持单字符 text 值。
func TestV143ZeroXminGhostNotExported(t *testing.T) {
	page := buildAuditPage([][]byte{
		mkAuditTuple(100, 0, HEAP_XMIN_COMMITTED, 1, "r"),
		mkAuditTuple(0, 0, HEAP_XMIN_COMMITTED, 2, "g"),
	})
	out := strings.Join(collectBatch(t, page, 1, false, false), "\n")
	if !strings.Contains(out, "(1, 'r')") {
		t.Fatalf("正常元组应导出，out=%q", out)
	}
	if strings.Contains(out, "'g'") {
		t.Fatalf("xmin=0 伪元组不得导出，out=%q", out)
	}
}
