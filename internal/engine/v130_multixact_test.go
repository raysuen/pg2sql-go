// v1.3.0（五审项4）：multixact 离线解析单测。
// 金样字节取自 2026-11-26 本地 PG12.22 docker 实测（walground truth：
// CREATE_ID 1 offset 1 nmembers 2: 544(keysh) 545(nokeyupd)），布局依据
// PG12.22 源码 multixact.c 的组结构（20B 组 = 4B flags + 4×4B xid）。
package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// writeSegFiles：在临时目录构造 offsets/members SLRU 文件。
func writeSegFiles(t *testing.T, dir string, offsetsSegs map[string][]byte, membersSegs map[string][]byte) string {
	root := filepath.Join(dir, "pg_multixact")
	if err := os.MkdirAll(filepath.Join(root, "offsets"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "members"), 0755); err != nil {
		t.Fatal(err)
	}
	for name, b := range offsetsSegs {
		if err := os.WriteFile(filepath.Join(root, "offsets", name), b, 0644); err != nil {
			t.Fatal(err)
		}
	}
	for name, b := range membersSegs {
		if err := os.WriteFile(filepath.Join(root, "members", name), b, 0644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// buildMembersSegPage0：按组布局构造 members 页 0。
// 输入成员列表（全局 offset 从 0 起），返回 8192B 页。
func buildMembersSegPage0(members []mxMember) []byte {
	page := make([]byte, 8192)
	const membersPerPage = 409 * 4
	for idx, m := range members {
		i := uint32(idx)
		groupOff := ((i / 4) % 409) * 20
		slot := i % 4
		page[groupOff+slot] = m.Status
		xidOff := groupOff + 4 + slot*4
		page[xidOff] = byte(m.Xid)
		page[xidOff+1] = byte(m.Xid >> 8)
		page[xidOff+2] = byte(m.Xid >> 16)
		page[xidOff+3] = byte(m.Xid >> 24)
	}
	_ = membersPerPage
	return page
}

// TestMultiXactUpdateXidCommitted：复刻 PG12 实测金样——multi 1 成员起点 1，
// (544, keysh=0x00) + (545, nokeyupd=0x04)，updater=545。
func TestMultiXactUpdateXidCommitted(t *testing.T) {
	dir := t.TempDir()
	// offsets：entry1 = 1（multi1 起点），entry2 = 3（下一起点，2 个成员）
	off := make([]byte, 8192)
	putU32 := func(idx int, v uint32) {
		off[idx*4] = byte(v)
		off[idx*4+1] = byte(v >> 8)
		off[idx*4+2] = byte(v >> 16)
		off[idx*4+3] = byte(v >> 24)
	}
	putU32(1, 1)
	putU32(2, 3)
	// members：offset 0 空置（PG 的成员 offset 从写入位置计数，实测金样 offset1/2）
	mem := make([]byte, 8192)
	// member@1: (544, keysh 0x00)；member@2: (545, nokeyupd 0x04)
	mem[1] = 0x00
	putLE32(mem, 4+1*4, 544)
	mem[2] = 0x04
	putLE32(mem, 4+2*4, 545)
	root := writeSegFiles(t, dir, map[string][]byte{"0000": off}, map[string][]byte{"0000": mem})

	mx := NewMultiXactReader(filepath.Dir(root), 0)
	if !mx.Available() {
		t.Fatal("multixact 目录不可用")
	}
	if mx.pageSize != 8192 {
		t.Fatalf("pageSize=%d, want 8192", mx.pageSize)
	}
	xid, found, det := mx.UpdateXid(1)
	if !det || !found {
		t.Fatalf("UpdateXid(1)=det:%v found:%v, want true/true", det, found)
	}
	if xid != 545 {
		t.Fatalf("updater xid=%d, want 545", xid)
	}
}

// TestMultiXactPureLock：成员全是锁（0x00/0x01）→ 无 updater，可判。
func TestMultiXactPureLock(t *testing.T) {
	dir := t.TempDir()
	off := make([]byte, 8192)
	putLE32Idx(off, 1, 1)
	putLE32Idx(off, 2, 3)
	mem := make([]byte, 8192)
	mem[1] = 0x00 // keyshare
	putLE32(mem, 4+1*4, 100)
	mem[2] = 0x01 // forshare
	putLE32(mem, 4+2*4, 101)
	writeSegFiles(t, dir, map[string][]byte{"0000": off}, map[string][]byte{"0000": mem})
	mx := NewMultiXactReader(dir, 0)
	xid, found, det := mx.UpdateXid(1)
	if !det {
		t.Fatal("want determined")
	}
	if found {
		t.Fatalf("pure lock multi 不应有 updater，got xid=%d", xid)
	}
}

// TestMultiXactUnresolvable：offsets[2] 未落盘（最新 multi）→ 不可判。
func TestMultiXactUnresolvable(t *testing.T) {
	dir := t.TempDir()
	off := make([]byte, 8192)
	putLE32Idx(off, 1, 1) // 只写 entry1，entry2 缺失
	mem := make([]byte, 8192)
	mem[1] = 0x04
	putLE32(mem, 4+1*4, 200)
	writeSegFiles(t, dir, map[string][]byte{"0000": off}, map[string][]byte{"0000": mem})
	mx := NewMultiXactReader(dir, 0)
	_, _, det := mx.UpdateXid(1)
	if det {
		t.Fatal("offsets[m+1] 缺失应不可判")
	}
}

func TestMultiXactControlFallbackOnlyForLatest(t *testing.T) {
	dir := t.TempDir()
	off := make([]byte, 8192)
	putLE32Idx(off, 1, 1)
	putLE32Idx(off, 2, 1)
	mem := make([]byte, 8192)
	mem[1] = mxStatusUpdate
	putLE32(mem, 8, 200)
	writeSegFiles(t, dir, map[string][]byte{"0000": off}, map[string][]byte{"0000": mem})
	if err := os.MkdirAll(filepath.Join(dir, "global"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctl := make([]byte, pgCtlNextMultiOffset+4)
	putLE32(ctl, pgCtlNextMulti, 3)
	putLE32(ctl, pgCtlNextMultiOffset, 2)
	if err := os.WriteFile(filepath.Join(dir, "global", "pg_control"), ctl, 0o644); err != nil {
		t.Fatal(err)
	}
	mx := NewMultiXactReader(dir, 8192)
	if members, ok := mx.Members(2); !ok || len(members) != 1 || members[0].Xid != 200 {
		t.Fatalf("latest multi must use nextMultiOffset: members=%v ok=%v", members, ok)
	}
	if members, ok := mx.Members(1); ok || members != nil {
		t.Fatalf("non-latest multi borrowed control endpoint: members=%v ok=%v", members, ok)
	}
	putLE32Idx(off, 1, 0)
	if err := os.WriteFile(filepath.Join(dir, "pg_multixact", "offsets", "0000"), off, 0o644); err != nil {
		t.Fatal(err)
	}
	if members, ok := NewMultiXactReader(dir, 8192).Members(1); ok || members != nil {
		t.Fatalf("zero member offset must be unresolved: members=%v ok=%v", members, ok)
	}
}

// TestMultiXactCrossPageGroup：成员跨组边界（offset 4 落第 2 组）。
func TestMultiXactCrossPageGroup(t *testing.T) {
	dir := t.TempDir()
	off := make([]byte, 8192)
	putLE32Idx(off, 1, 4) // 成员从 offset 4 起（跳过 offset 0 的空置与 1~3）
	putLE32Idx(off, 2, 5)
	// offset 4：组 idx = (4/4)%409 = 1，groupOff=20，slot=0
	mem := make([]byte, 8192)
	mem[20] = 0x05 // update
	putLE32(mem, 20+4, 999)
	writeSegFiles(t, dir, map[string][]byte{"0000": off}, map[string][]byte{"0000": mem})
	mx := NewMultiXactReader(dir, 0)
	xid, found, det := mx.UpdateXid(1)
	if !det || !found || xid != 999 {
		t.Fatalf("cross-group updater: det=%v found=%v xid=%d, want true/true/999", det, found, xid)
	}
}

// TestJudgeXmaxMultiThorough：judgeXmax 走彻底方案的三态。
func TestJudgeXmaxMultiThorough(t *testing.T) {
	dir := t.TempDir()
	off := make([]byte, 8192)
	putLE32Idx(off, 1, 1)
	putLE32Idx(off, 2, 3)
	mem := make([]byte, 8192)
	// updater=545 已提交（CLOG COMMITTED）
	mem[1] = 0x00
	putLE32(mem, 4+1*4, 544)
	mem[2] = 0x04
	putLE32(mem, 4+2*4, 545)
	root := writeSegFiles(t, dir, map[string][]byte{"0000": off}, map[string][]byte{"0000": mem})
	dataDir := filepath.Dir(root)

	// CLOG 段先落盘再建 reader：545 标记为已提交
	// 545: off=545%1024... clogXactsPerS=2^20 → seg0; byteNo=545/4=136, shift=(545%4)*2=2
	seg := make([]byte, 262144)
	seg[136] = 0x01 << 2 // COMMITTED
	if err := os.MkdirAll(filepath.Join(dataDir, "pg_xact"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "pg_xact", "0000"), seg, 0644); err != nil {
		t.Fatal(err)
	}
	c := NewClogReader(dataDir)
	if !c.Available() || !c.MX().Available() {
		t.Fatalf("clog/mx 不可用: %v %v", c.Available(), c.MX() != nil)
	}

	tup := &HeapTuple{TXmax: 1, TInfomask: HEAP_XMAX_IS_MULTI} // IS_MULTI, 无 LOCK_ONLY
	if v := tup.judgeXmax(c); v != xmaxDeleted {
		t.Fatalf("updater committed → want xmaxDeleted, got %v", v)
	}
	// 纯锁 multi → 活
	off2 := make([]byte, 8192)
	putLE32Idx(off2, 1, 1)
	putLE32Idx(off2, 2, 3)
	mem2 := make([]byte, 8192)
	mem2[1] = 0x00
	putLE32(mem2, 4+1*4, 544)
	mem2[2] = 0x01
	putLE32(mem2, 4+2*4, 546)
	writeSegFiles(t, dataDir, map[string][]byte{"0000": off2}, map[string][]byte{"0000": mem2})
	c2 := NewClogReader(dataDir)
	tup2 := &HeapTuple{TXmax: 1, TInfomask: HEAP_XMAX_IS_MULTI}
	if v := tup2.judgeXmax(c2); v != xmaxAlive {
		t.Fatalf("pure lock multi → want xmaxAlive, got %v", v)
	}
	// updater 已回滚 → 活
	off3 := make([]byte, 8192)
	putLE32Idx(off3, 1, 1)
	putLE32Idx(off3, 2, 3)
	mem3 := make([]byte, 8192)
	mem3[1] = 0x00
	putLE32(mem3, 4+1*4, 544)
	mem3[2] = 0x04
	putLE32(mem3, 4+2*4, 547)
	writeSegFiles(t, dataDir, map[string][]byte{"0000": off3}, map[string][]byte{"0000": mem3})
	seg3 := make([]byte, 262144)
	// 547: byteNo=136, shift=(547%4)*2=6 → ABORTED=2
	seg3[136] = 0x02 << 6
	os.WriteFile(filepath.Join(dataDir, "pg_xact", "0000"), seg3, 0644)
	c3 := NewClogReader(dataDir)
	tup3 := &HeapTuple{TXmax: 1, TInfomask: HEAP_XMAX_IS_MULTI}
	if v := tup3.judgeXmax(c3); v != xmaxAlive {
		t.Fatalf("updater aborted → want xmaxAlive, got %v", v)
	}
	// 成员不可判（multi 2 无 offsets[3]）→ v1.4.2（审计 P1-6）改为 uncertain，
	// 不再声称"确定删除"（原行可能仍可见，主导出须保留）。
	tup4 := &HeapTuple{TXmax: 2, TInfomask: HEAP_XMAX_IS_MULTI}
	if v := tup4.judgeXmax(c3); v != xmaxUncertain {
		t.Fatalf("unresolvable → want xmaxUncertain, got %v", v)
	}
	if tup4.hintXmaxKnown() || !tup4.HintMissing() {
		t.Fatal("unresolvable multixact 的 hint 必须标记为未知/缺失")
	}
}

func TestMultiXactInvalidStatusIsUncertain(t *testing.T) {
	for status := uint8(0); status <= mxStatusUpdate; status++ {
		want := status == mxStatusNoKeyUpdate || status == mxStatusUpdate
		if got := mxStatusIsUpdate(status); got != want {
			t.Fatalf("status %d: updater=%v want %v", status, got, want)
		}
	}
	for _, status := range []uint8{6, 255} {
		t.Run(fmt.Sprintf("status_%d", status), func(t *testing.T) {
			dir := t.TempDir()
			off := make([]byte, 8192)
			putLE32Idx(off, 1, 1)
			putLE32Idx(off, 2, 3)
			mem := make([]byte, 8192)
			mem[1] = mxStatusForKeyShare
			putLE32(mem, 8, 544)
			mem[2] = status
			putLE32(mem, 12, 545)
			root := writeSegFiles(t, dir, map[string][]byte{"0000": off}, map[string][]byte{"0000": mem})
			dataDir := filepath.Dir(root)
			seg := make([]byte, clogSegBytes)
			seg[545/4] |= ClogCommitted << ((545 % 4) * 2)
			if err := os.MkdirAll(filepath.Join(dataDir, "pg_xact"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dataDir, "pg_xact", "0000"), seg, 0o644); err != nil {
				t.Fatal(err)
			}
			c := NewClogReader(dataDir)
			if _, found, det := c.MX().UpdateXid(1); found || det {
				t.Fatalf("非法 status %d 不得认定为 updater: found=%v det=%v", status, found, det)
			}
			tup := &HeapTuple{TXmax: 1, TInfomask: HEAP_XMAX_IS_MULTI}
			if got := tup.judgeXmax(c); got != xmaxUncertain {
				t.Fatalf("非法 status %d 必须是不确定而非删除: %v", status, got)
			}
			_, unresolved, _, _, _, _ := c.MX().Stats()
			if unresolved != 2 { // UpdateXid 与 judgeXmax 各查询一次
				t.Fatalf("非法成员应计为 unresolved: %d", unresolved)
			}
		})
	}
}

// ---------- 辅助 ----------

func putLE32(buf []byte, off int, v uint32) {
	buf[off] = byte(v)
	buf[off+1] = byte(v >> 8)
	buf[off+2] = byte(v >> 16)
	buf[off+3] = byte(v >> 24)
}

func putLE32Idx(buf []byte, idx int, v uint32) {
	putLE32(buf, idx*4, v)
}
