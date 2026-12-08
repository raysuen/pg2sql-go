//go:build tde

// v1.4.6（十二审）TDE 修复回归：S9 强校验信息位放行、P1-2 空表降级、
// P2-13 --enckey 回退不被钱包错误否决。
package paid

import (
	"encoding/binary"
	"errors"
	"testing"

	"pg2sql/internal/config"
	"pg2sql/internal/datatype"
	"pg2sql/internal/engine"
	"pg2sql/tde"
)

// S9：PG12+ t_infomask 全部 16 位均有定义；t_infomask2 的
// KEYS_UPDATED/HOT_UPDATED/HEAP_ONLY_TUPLE 也是合法位。旧掩码把 HOT
// 更新链尾与加锁元组判为"不合规"，整表只有 HOT 链时会被误判错密钥。
func TestStrongTupleSaneAcceptsHOTAndLockInfomasks(t *testing.T) {
	layout := []datatype.ColLen{{AttLen: 4, AttAlign: "i"}}
	cases := []struct {
		name string
		im2  uint16
		im   uint16
	}{
		{"HOT链尾(ONLY_TUPLE)", 1 | 0x8000, engine.HEAP_XMIN_COMMITTED | engine.HEAP_XMAX_COMMITTED},
		{"HOT_UPDATED|ONLY_TUPLE", 1 | engine.HEAP_HOT_UPDATED | 0x8000, engine.HEAP_XMIN_COMMITTED | engine.HEAP_XMAX_COMMITTED},
		{"KEYS_UPDATED", 1 | engine.HEAP_KEYS_UPDATED, engine.HEAP_XMIN_COMMITTED | 0x0080 | 0x0010},
		{"LOCK_ONLY|EXCL_LOCK", 1, engine.HEAP_XMIN_COMMITTED | 0x0080 | 0x0040},
		{"COMBOCID", 1, engine.HEAP_XMIN_COMMITTED | 0x0020 | engine.HEAP_XMAX_COMMITTED},
	}
	for _, c := range cases {
		raw := make([]byte, 28)
		binary.LittleEndian.PutUint32(raw[0:], 100) // xmin
		binary.LittleEndian.PutUint32(raw[4:], 200) // xmax
		binary.LittleEndian.PutUint16(raw[16:], 1)  // t_ctid.ip_posid
		binary.LittleEndian.PutUint16(raw[18:], c.im2)
		binary.LittleEndian.PutUint16(raw[20:], c.im)
		raw[22] = 24
		binary.LittleEndian.PutUint32(raw[24:], 42)
		if !strongTupleSane(raw, 1, layout) {
			t.Fatalf("%s: 合法的 infomask2=0x%04x infomask=0x%04x 被拒绝", c.name, c.im2, c.im)
		}
	}
}

// P1-2：空表/全删表的加密页页头合法但无行指针，必须降级为
// ErrKeyUnverified（导出侧告警），不得硬判 ErrKeyMismatch 中止导出。
func TestVerifyDecryptorKeyEmptyTableUnverified(t *testing.T) {
	layout := []datatype.ColLen{{AttLen: 4, AttAlign: "i"}}
	emptyPage := func() []byte {
		page := make([]byte, 8192)
		binary.LittleEndian.PutUint16(page[12:], 24)
		binary.LittleEndian.PutUint16(page[14:], 8192)
		binary.LittleEndian.PutUint16(page[16:], 8192)
		binary.LittleEndian.PutUint16(page[18:], 8192|4)
		return page
	}
	path := encryptVerifyPages(t, "correct", emptyPage(), emptyPage())
	err := VerifyDecryptorKeyWithLayout(tde.NewTableDecryptor("correct"), path, 8192, 1, layout)
	if !errors.Is(err, ErrKeyUnverified) {
		t.Fatalf("空表正确密钥应降级为未验证: %v", err)
	}
	if errors.Is(err, ErrKeyMismatch) {
		t.Fatalf("空表不得被判错密钥: %v", err)
	}
	// 注：页头 0~63B 为明文（TDE 只加密 offset 64+），空表页在任何密钥下
	// 布局都合法、无行指针——空表天然无法提供否定证据，只能降级告警；
	// 非空表的错密钥否定由 TestVerifyDecryptorKeyRejectsRandomCiphertextFromWrongKey 覆盖。
	// 从未写过的全零页（加密前即零页）：跳过解密，同样只降级告警
	zeroPath := writeVerifyPages(t, make([]byte, 8192), make([]byte, 8192))
	if err := VerifyDecryptorKeyWithLayout(tde.NewTableDecryptor("correct"), zeroPath, 8192, 1, layout); !errors.Is(err, ErrKeyUnverified) || errors.Is(err, ErrKeyMismatch) {
		t.Fatalf("全零数据页应降级为未验证: %v", err)
	}
}

// P2-13：--enckey 回退成功后，钱包缺失错误只作提示，不得否决该解密器；
// 但完全没有任何解密器时，钱包错误必须致命。
func TestBuildPaidDecryptorsEnckeySurvivesWalletError(t *testing.T) {
	dir := t.TempDir() // 无 masterkey.kr 的"钱包目录"
	tm := &engine.TableMeta{RelFileNode: 8888}
	o := &config.Options{EncKey: "synthetic-key", WalletPassword: "pw", WalletDir: dir}
	mainDec, toastDec, err := BuildPaidDecryptorsChecked(o, tm, "")
	if err != nil {
		t.Fatalf("--enckey 回退不得被钱包缺失否决: %v", err)
	}
	if mainDec == nil || toastDec != nil {
		t.Fatalf("main=%v toast=%v，期望关系级 enckey 解密器且无 TOAST", mainDec, toastDec)
	}
	if err := mainDec.Init(); err != nil {
		t.Fatalf("enckey 解密器应可用: %v", err)
	}
	o2 := &config.Options{WalletPassword: "pw", WalletDir: dir}
	if _, _, err := BuildPaidDecryptorsChecked(o2, tm, ""); !errors.Is(err, ErrWalletNotFound) {
		t.Fatalf("无 enckey 时钱包缺失必须报错: %v", err)
	}
}
