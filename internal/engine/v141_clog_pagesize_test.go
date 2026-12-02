package engine

// v1.4.1 回归：CLOG 段大小与每段事务数必须随 BLCKSZ（8K/16K/32K）缩放。
// 真实 PG17(8K/32K) 与金仓 V9R1(8K/16K/32K) 实测段文件恒为 32×BLCKSZ。

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func writeClogSegAt(t *testing.T, datadir string, ps int, segno, idxInSeg uint32, st byte) {
	t.Helper()
	dir := filepath.Join(datadir, "pg_xact")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	seg := make([]byte, 32*ps)
	byteNo := idxInSeg / 4
	if int(byteNo) >= len(seg) {
		t.Fatalf("byteNo %d 超出段长 %d", byteNo, len(seg))
	}
	seg[byteNo] |= st << ((idxInSeg % 4) * 2)
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%04X", segno)), seg, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestV141ClogSegmentScalesWithPageSize(t *testing.T) {
	// xid 超过 8K 的单段上限 2^20，但仍在 16K(2^21)/32K(2^22) 的段 0 内。
	const xid = uint32(1<<20) + 7
	for _, ps := range []int{16384, 32768} {
		dd := t.TempDir()
		per := uint32(32 * ps * 4)
		if xid >= per {
			t.Fatalf("ps=%d: xid=%d 超出单段 %d", ps, xid, per)
		}
		// 正确映射：该 xid 属于段 0
		writeClogSegAt(t, dd, ps, 0, xid, ClogCommitted)
		// 诱饵：旧固定 2^20 映射会把同一 xid 算到段 1、段内偏移 7
		writeClogSegAt(t, dd, ps, 1, 7, ClogAborted)

		// 未注入页大小（默认 8K）→ 误读段 1 诱饵（复现旧 bug）
		if got := NewClogReader(dd).Status(xid); got != ClogAborted {
			t.Fatalf("ps=%d 默认 8K 应误读为 Aborted, got %d", ps, got)
		}
		// 注入真实页大小 → 正确读段 0
		r := NewClogReader(dd)
		r.SetPageSize(ps)
		if r.xactsPerSeg() != per {
			t.Fatalf("ps=%d xactsPerSeg=%d want %d", ps, r.xactsPerSeg(), per)
		}
		if got := r.Status(xid); got != ClogCommitted {
			t.Fatalf("ps=%d 修正后应为 Committed, got %d", ps, got)
		}
	}
}

func TestV141MultixactDetectPageSize(t *testing.T) {
	for _, ps := range []int{8192, 16384, 32768} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "0000"), make([]byte, ps), 0o644); err != nil {
			t.Fatal(err)
		}
		mx := &MultiXactReader{offDir: dir}
		if got := mx.detectPageSize(0); got != ps {
			t.Fatalf("detectPageSize(0)=%d want %d", got, ps)
		}
		if got := mx.detectPageSize(ps); got != ps {
			t.Fatalf("detectPageSize(%d)=%d want %d", ps, got, ps)
		}
	}
}
