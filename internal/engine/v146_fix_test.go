// v1.4.6（十二审）修复回归：P1-1 aborted xmin 残骸、S3 零 xid 成员、
// P2-9 TOAST 扫描回退步长、P2-5 SetPageSize 清 multixact 段缓存。
package engine

import (
	"bytes"
	"encoding/binary"
	"path/filepath"
	"testing"
)

// P1-1：xmin 已回滚的插入残骸不能被 IsDeletedCLog 判成"确定删除"
// （否则主导出既不出现在活行、也进不了"已删除"面，幽灵行被静默吞掉）。
func TestIsDeletedCLogAbortedXminResidue(t *testing.T) {
	dd := t.TempDir()
	writeClogSeg(t, filepath.Join(dd, "pg_xact"), 0, map[uint32]int{
		1000: ClogAborted,
		1001: ClogCommitted,
	})
	c := NewClogReader(dd)
	if !c.Available() {
		t.Fatal("clog 不可用")
	}
	// 回滚残骸：xmin 回滚、xmax 无记录（进行中）
	ghost := &HeapTuple{TXmin: 1000, TXmax: 2000}
	if deleted, certain := ghost.IsDeletedCLog(c); deleted || !certain {
		t.Fatalf("回滚残骸必须判为不可确定的非删除: deleted=%v certain=%v", deleted, certain)
	}
	if ghost.IsLiveCLog(c, false) {
		t.Fatal("回滚残骸不得计为活行")
	}
	// 删除已回滚：xmin 提交、xmax 回滚 → 活行（既有语义不得回归）
	restored := &HeapTuple{TXmin: 1001, TXmax: 1000}
	if deleted, certain := restored.IsDeletedCLog(c); deleted || !certain {
		t.Fatalf("删除回滚后应确定存活: deleted=%v certain=%v", deleted, certain)
	}
	if !restored.IsLiveCLog(c, false) {
		t.Fatal("删除回滚后必须计为活行")
	}
	// xmax 不可判：维持 fail-closed 的"删除但不确定"
	pending := &HeapTuple{TXmin: 1001, TXmax: 2000}
	if deleted, certain := pending.IsDeletedCLog(c); !deleted || certain {
		t.Fatalf("xmax 进行中应保持不确定删除: deleted=%v certain=%v", deleted, certain)
	}
}

// S3：multixact 成员的 xid=0 是目录损坏信号，不得当作可判定的锁成员/updater。
func TestMultiXactZeroXidMemberUnresolved(t *testing.T) {
	dir := t.TempDir()
	off := make([]byte, 8192)
	putLE32Idx(off, 1, 1)
	putLE32Idx(off, 2, 2)
	mem := make([]byte, 8192)
	mem[1] = mxStatusUpdate // updater 槽位但 xid=0（损坏）
	root := writeSegFiles(t, dir, map[string][]byte{"0000": off}, map[string][]byte{"0000": mem})
	mx := NewMultiXactReader(filepath.Dir(root), 0)
	if _, found, det := mx.UpdateXid(1); found || det {
		t.Fatalf("零 xid 成员不得认定为 updater: found=%v det=%v", found, det)
	}
	if members, ok := mx.Members(1); ok || members != nil {
		t.Fatalf("含零 xid 成员的 multi 必须整体不可判: members=%v ok=%v", members, ok)
	}
}

// v146ToastTuple：构造 TOAST 关系物理元组（chunk_id, chunk_seq, chunk_data）。
func v146ToastTuple(cid, seq uint32, payload []byte) []byte {
	tup := make([]byte, 36+len(payload))
	binary.LittleEndian.PutUint32(tup[0:], 900) // xmin
	binary.LittleEndian.PutUint16(tup[16:], 1)  // ctid.posid
	binary.LittleEndian.PutUint16(tup[18:], 3)  // infomask2: natts=3
	binary.LittleEndian.PutUint16(tup[20:], HEAP_XMIN_COMMITTED)
	tup[22] = 24
	binary.LittleEndian.PutUint32(tup[24:], cid)
	binary.LittleEndian.PutUint32(tup[28:], seq)
	binary.LittleEndian.PutUint32(tup[32:], uint32(4+len(payload))<<2) // 4B varlena 头
	copy(tup[36:], payload)
	return tup
}

// P2-9：无行指针时按物理布局扫描回退，旧步长 THoff+NAttrs 会踩进前一元组中部，
// 后续长 TOAST 链漏读；按真实元组尺寸推进后两条 chunk 都必须识别。
func TestExtractPageChunksScanFallbackStride(t *testing.T) {
	const ps = 8192
	page := make([]byte, ps)
	binary.LittleEndian.PutUint16(page[12:], 24) // lower=24：无 ItemId → 触发扫描回退
	binary.LittleEndian.PutUint16(page[14:], 24) // upper
	binary.LittleEndian.PutUint16(page[16:], ps) // special
	binary.LittleEndian.PutUint16(page[18:], ps|4)

	payload0 := bytes.Repeat([]byte("A"), 2000)
	payload1 := bytes.Repeat([]byte("B"), 300)
	t0 := v146ToastTuple(11, 0, payload0)
	t1 := v146ToastTuple(12, 1, payload1)
	copy(page[24:], t0)
	pos1 := 24 + ((len(t0) + 7) &^ 7)
	copy(page[pos1:], t1)

	out := extractPageChunks(page, 0, ps, true)
	if len(out) != 2 {
		t.Fatalf("扫描回退应识别 2 个 chunk，got %d: %v", len(out), out)
	}
	if out[0][1].(uint32) != 11 || out[1][1].(uint32) != 12 {
		t.Fatalf("chunk id 顺序错误: %v / %v", out[0][1], out[1][1])
	}
	if got := out[1][3].([]byte); len(got) != len(payload1) {
		t.Fatalf("第二 chunk payload 长度=%d want %d", len(got), len(payload1))
	}
}

// P2-5（S1 加固）：SetPageSize 必须清空 multixact 段缓存，避免旧页大小
// 解析出的 segment 字节被当新页大小复用（错位解析）。
func TestClogSetPageSizeResetsMultiXactCaches(t *testing.T) {
	dir := t.TempDir()
	off := make([]byte, 8192)
	putLE32Idx(off, 1, 1)
	putLE32Idx(off, 2, 3)
	mem := make([]byte, 8192)
	mem[1] = mxStatusForKeyShare
	putLE32(mem, 8, 544)
	mem[2] = mxStatusUpdate
	putLE32(mem, 12, 545)
	root := writeSegFiles(t, dir, map[string][]byte{"0000": off}, map[string][]byte{"0000": mem})
	dataDir := filepath.Dir(root)

	c := NewClogReader(dataDir)
	if !c.MX().Available() {
		t.Fatal("multixact 不可用")
	}
	if m, ok := c.MX().Members(1); !ok || len(m) != 2 || m[0].Xid != 544 {
		t.Fatalf("首读成员错误: %v ok=%v", m, ok)
	}
	// 磁盘段被改写（模拟换库/换页大小的新布局）
	off2 := make([]byte, 8192)
	putLE32Idx(off2, 1, 1)
	putLE32Idx(off2, 2, 2)
	mem2 := make([]byte, 8192)
	mem2[1] = mxStatusUpdate
	putLE32(mem2, 8, 600)
	writeSegFiles(t, dataDir, map[string][]byte{"0000": off2}, map[string][]byte{"0000": mem2})
	if m, _ := c.MX().Members(1); len(m) != 2 {
		t.Fatalf("重写后未清缓存时预期旧值（2 成员），got %v", m)
	}
	c.SetPageSize(8192)
	if m, ok := c.MX().Members(1); !ok || len(m) != 1 || m[0].Xid != 600 {
		t.Fatalf("SetPageSize 必须清 multixact 段缓存: %v ok=%v", m, ok)
	}
}
