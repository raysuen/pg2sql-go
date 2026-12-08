package charset

import (
	"sync"
	"testing"
)

// v1.4.7 修复（B3-4）：singleByteToUTF8 里 sync.Map 的 Load+Store 不是原子
// 读改写，并行 worker 同时遇到未定义字节会丢计数。此测试在旧实现下不稳定
// 失败（最终计数小于调用数），修复后必须精确相等。
func TestV147SingleByteUndefCounterConcurrent(t *testing.T) {
	const enc = "latin3" // 0xA5 在该编码中未定义
	tbl, ok := sbTables[enc]
	if !ok {
		t.Fatalf("缺少 %s 码表", enc)
	}
	SingleByteUndefSummary() // 清零已有计数

	const workers = 8
	const perWorker = 500
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				_ = singleByteToUTF8([]byte{0xA5}, enc, tbl)
			}
		}()
	}
	wg.Wait()

	v, ok := singleByteUndefEnc.Load(enc)
	if !ok {
		t.Fatalf("未记录 %s 的未定义字节计数", enc)
	}
	if got, want := v.(int64), int64(workers*perWorker); got != want {
		t.Errorf("并发计数丢失: got %d, want %d", got, want)
	}
	SingleByteUndefSummary() // 清理，避免污染其它测试
}
