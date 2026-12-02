// v1.4.3（三审 E2）：ProbeDirPageSize 集簇根回退扫描回归。
//
// 旧实现只查 dbDir 下直接的目录文件；resolveDbDir 在 --datadir 未带
// DBOID 时返回集簇根，探测恒失败退回 8192——16K/32K 集群的 CLOG/
// multixact 段大小按 8K 解释，xid 跨段后事务状态错位。
package catalog

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func writeHeapPage(t *testing.T, path string, ps int) {
	t.Helper()
	page := make([]byte, ps)
	binary.LittleEndian.PutUint16(page[12:], 24)
	binary.LittleEndian.PutUint16(page[14:], uint16(ps))
	binary.LittleEndian.PutUint16(page[16:], uint16(ps))
	binary.LittleEndian.PutUint16(page[18:], uint16(ps)|4)
	if err := os.WriteFile(path, page, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestProbeDirPageSizeFromClusterRoot(t *testing.T) {
	root := t.TempDir()
	dbDir := filepath.Join(root, "base", "16384")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeHeapPage(t, filepath.Join(dbDir, "1259"), 16384)
	if got := ProbeDirPageSize(root); got != 16384 {
		t.Fatalf("集簇根探测应为 16384，got %d", got)
	}
}

func TestProbeDirPageSizeDirectDirWins(t *testing.T) {
	dbDir := t.TempDir()
	writeHeapPage(t, filepath.Join(dbDir, "1259"), 32768)
	if got := ProbeDirPageSize(dbDir); got != 32768 {
		t.Fatalf("数据库目录直探应为 32768，got %d", got)
	}
}

func TestProbeDirPageSizeFallsBackTo8192(t *testing.T) {
	if got := ProbeDirPageSize(t.TempDir()); got != 8192 {
		t.Fatalf("无目录文件时应回退 8192，got %d", got)
	}
	if got := ProbeDirPageSize(""); got != 8192 {
		t.Fatalf("空路径应回退 8192，got %d", got)
	}
}
