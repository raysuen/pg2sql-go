// v1.4.3（三审 E4）：TOAST 页读取/解密失败的记账回归。
// 旧实现把 segReadAt 的 I/O 与 TDE 解密错误一律当"缺失"（integrity 只 warn），
// 错密钥/坏页导致的外联列不可恢复被静默降级。
package engine

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

type failDecryptor struct{ called int64 }

func (f *failDecryptor) Init() error { return nil }
func (f *failDecryptor) DecryptPage(b []byte) ([]byte, error) {
	atomic.AddInt64(&f.called, 1)
	return b, errors.New("模拟解密失败")
}

func TestToastMissingSegFileNotCountedAsCorrupt(t *testing.T) {
	tf := &ToastFile{
		Path:      filepath.Join(t.TempDir(), "99999"),
		PageSize:  8192,
		PosIndex:  map[uint32][]ChunkPos{},
		PageCache: map[int]map[int][]byte{},
		CacheMax:  8,
	}
	if got := tf.loadPagePayloads(0); got != nil {
		t.Fatalf("段文件不存在应返回 nil，got %v", got)
	}
	if atomic.LoadInt64(&tf.readErrPages) != 0 || atomic.LoadInt64(&tf.CorruptCount) != 0 {
		t.Fatalf("段文件不存在属缺失，不得计损坏: readErr=%d corrupt=%d",
			atomic.LoadInt64(&tf.readErrPages), atomic.LoadInt64(&tf.CorruptCount))
	}
}

func TestToastDecryptFailureCountsAsCorrupt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "99999")
	page := make([]byte, 8192)
	binary.LittleEndian.PutUint16(page[12:], 24)
	binary.LittleEndian.PutUint16(page[14:], 8192)
	binary.LittleEndian.PutUint16(page[16:], 8192)
	binary.LittleEndian.PutUint16(page[18:], 8192|4)
	if err := os.WriteFile(path, page, 0o644); err != nil {
		t.Fatal(err)
	}
	dec := &failDecryptor{}
	tf := &ToastFile{
		Path:      path,
		PageSize:  8192,
		Decryptor: dec,
		PosIndex:  map[uint32][]ChunkPos{},
		PageCache: map[int]map[int][]byte{},
		CacheMax:  8,
	}
	defer tf.Close()
	if got := tf.loadPagePayloads(0); got != nil {
		t.Fatalf("解密失败页应返回 nil，got %v", got)
	}
	if atomic.LoadInt64(&dec.called) == 0 {
		t.Fatal("测试前提不成立：解密器未被调用")
	}
	if atomic.LoadInt64(&tf.readErrPages) != 1 || atomic.LoadInt64(&tf.CorruptCount) != 1 {
		t.Fatalf("解密失败应计损坏: readErr=%d corrupt=%d",
			atomic.LoadInt64(&tf.readErrPages), atomic.LoadInt64(&tf.CorruptCount))
	}
}
