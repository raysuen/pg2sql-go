// v1.4.4（八审 P2）：TOAST 索引预建（BuildIndex / BuildIndexParallel）硬 I/O
// 错误记账回归。旧实现把段读取的硬错误（如 EISDIR）一律静默 break/continue，
// readErrPages 不增 → export.go 的 ReadErrPages()>0 fail 门失效，坏段被当缺失。
//
// 触发方式：把段路径做成目录——os.Open 成功，但 readFullPage/ReadAt 返回
// EISDIR（非 io.EOF / io.ErrUnexpectedEOF / os.ErrNotExist），属硬 I/O 错误。
package engine

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// v144ZeroPage 写一个 pageSize 大小的合法空页（pd_lower=24 → 0 个 item）。
func v144ZeroPage(t *testing.T, path string, pageSize int) {
	t.Helper()
	page := make([]byte, pageSize)
	binary.LittleEndian.PutUint16(page[12:], 24)
	binary.LittleEndian.PutUint16(page[14:], uint16(pageSize))
	binary.LittleEndian.PutUint16(page[16:], uint16(pageSize))
	binary.LittleEndian.PutUint16(page[18:], uint16(pageSize)|4)
	if err := os.WriteFile(path, page, 0o644); err != nil {
		t.Fatal(err)
	}
}

func v144NewToast(path string, pageSize int) *ToastFile {
	return &ToastFile{
		Path:      path,
		PageSize:  pageSize,
		PosIndex:  map[uint32][]ChunkPos{},
		PageCache: map[int]map[int][]byte{},
		CacheMax:  8,
	}
}

// 串行：正常段 + 目录段（.1）。目录段读取 EISDIR 必须计 readErrPages。
func TestV144ToastIndexSerialIOErrAccounting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "99999")
	v144ZeroPage(t, path, 8192)
	if err := os.Mkdir(path+".1", 0o755); err != nil {
		t.Fatal(err)
	}
	tf := v144NewToast(path, 8192)
	defer tf.Close()
	tf.BuildIndex(false)
	if got := atomic.LoadInt64(&tf.readErrPages); got != 1 {
		t.Fatalf("目录段硬 I/O 错误应计 1 次 readErrPages，got %d", got)
	}
}

// 串行对照：仅正常段（清洁 EOF）不得计 readErrPages。
func TestV144ToastIndexSerialCleanNoErr(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "99999")
	v144ZeroPage(t, path, 8192)
	tf := v144NewToast(path, 8192)
	defer tf.Close()
	tf.BuildIndex(false)
	if got := atomic.LoadInt64(&tf.readErrPages); got != 0 {
		t.Fatalf("正常段不应计 readErrPages，got %d", got)
	}
}

// 串行对照：截断残页（io.ErrUnexpectedEOF）由 recordResidualPages 处置，
// 索引预建不得重复计 readErrPages。
func TestV144ToastIndexSerialResidualNoErr(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "99999")
	// 半页全零残页：readFullPage 返回 io.ErrUnexpectedEOF（非硬错误）。
	if err := os.WriteFile(path, make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	tf := v144NewToast(path, 8192)
	defer tf.Close()
	tf.BuildIndex(false)
	if got := atomic.LoadInt64(&tf.readErrPages); got != 0 {
		t.Fatalf("清洁残页（ErrUnexpectedEOF）不应计 readErrPages，got %d", got)
	}
}

// 并行：主段路径为目录。buildSegPageTableFromPaths 按目录大小算出 >=1 页，
// worker ReadAt 返回 EISDIR 必须计 readErrPages。
func TestV144ToastIndexParallelIOErrAccounting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "99999")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// 目录大小作为页大小，确保并行扫描为该段生成至少一个读页任务。
	pageSize := int(fi.Size())
	if pageSize <= 0 {
		t.Skip("文件系统目录大小为 0，无法构造并行读页任务")
	}
	tf := v144NewToast(path, pageSize)
	defer tf.Close()
	tf.BuildIndexParallel(2, false)
	if got := atomic.LoadInt64(&tf.readErrPages); got < 1 {
		t.Fatalf("目录段并行硬 I/O 错误应计 readErrPages，got %d", got)
	}
}

// 并行对照：仅正常段不得计 readErrPages。
func TestV144ToastIndexParallelCleanNoErr(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "99999")
	v144ZeroPage(t, path, 8192)
	tf := v144NewToast(path, 8192)
	defer tf.Close()
	tf.BuildIndexParallel(2, false)
	if got := atomic.LoadInt64(&tf.readErrPages); got != 0 {
		t.Fatalf("正常段并行不应计 readErrPages，got %d", got)
	}
}
