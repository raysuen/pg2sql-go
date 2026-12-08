//go:build tde

package paid

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pg2sql/internal/config"
	"pg2sql/internal/engine"
)

type identityDecryptor struct{}

func (identityDecryptor) Init() error                          { return nil }
func (identityDecryptor) DecryptPage(b []byte) ([]byte, error) { return b, nil }

type failingDecryptor struct{ err error }

func (d failingDecryptor) Init() error                        { return d.err }
func (d failingDecryptor) DecryptPage([]byte) ([]byte, error) { return nil, d.err }

func verifyTestPage(hoff byte, natts uint16) []byte {
	const ps = 8192
	page := make([]byte, ps)
	tuple := make([]byte, 24)
	binary.LittleEndian.PutUint32(tuple[0:], 100)
	binary.LittleEndian.PutUint16(tuple[18:], natts)
	binary.LittleEndian.PutUint16(tuple[16:], 1) // t_ctid.ip_posid 非零
	tuple[22] = hoff
	off := ps - len(tuple)
	copy(page[off:], tuple)
	binary.LittleEndian.PutUint16(page[12:], 28)
	binary.LittleEndian.PutUint16(page[14:], uint16(off))
	binary.LittleEndian.PutUint16(page[16:], ps)
	binary.LittleEndian.PutUint16(page[18:], uint16(ps)|4)
	raw := uint32(off) | 1<<15 | uint32(len(tuple))<<17
	binary.LittleEndian.PutUint16(page[24:], uint16(raw))
	binary.LittleEndian.PutUint16(page[26:], uint16(raw>>16))
	return page
}

func setVerifyPageHeader(page []byte) {
	binary.LittleEndian.PutUint16(page[12:], 24)
	binary.LittleEndian.PutUint16(page[14:], uint16(len(page)))
	binary.LittleEndian.PutUint16(page[16:], uint16(len(page)))
	binary.LittleEndian.PutUint16(page[18:], uint16(len(page))|4)
}

func writeVerifyPages(t *testing.T, pages ...[]byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "12345")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, page := range pages {
		if _, err := f.Write(page); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestVerifyFindsEvidenceAfterThirtyTwoPages(t *testing.T) {
	pages := make([][]byte, 33)
	for i := range pages {
		pages[i] = make([]byte, 8192)
	}
	pages = append(pages, verifyTestPage(24, 2), verifyTestPage(24, 2), verifyTestPage(24, 2))
	path := writeVerifyPages(t, pages...)
	if err := VerifyDecryptorKey(identityDecryptor{}, path, 8192, 2); err != nil {
		t.Fatalf("第 33 页出现有效元组时应验证通过，got %v", err)
	}
}

func TestVerifyNoEvidenceIsUnverified(t *testing.T) {
	path := writeVerifyPages(t, make([]byte, 8192), bytes.Repeat([]byte{0xaa}, 8192))
	if err := VerifyDecryptorKey(identityDecryptor{}, path, 8192, 2); !errors.Is(err, ErrKeyUnverified) && !errors.Is(err, ErrKeyMismatch) {
		t.Fatalf("没有合法元组证据应明确拒绝，got %v", err)
	}
	empty := writeVerifyPages(t)
	if err := VerifyDecryptorKey(identityDecryptor{}, empty, 8192, 2); !errors.Is(err, ErrKeyUnverified) {
		t.Fatalf("空文件也不能视为验证成功，got %v", err)
	}
}

func TestVerifyItemPointersWithoutSaneTupleRejectKey(t *testing.T) {
	path := writeVerifyPages(t, verifyTestPage(23, 2)) // t_hoff 非法，但 ItemId 合法
	err := VerifyDecryptorKey(identityDecryptor{}, path, 8192, 2)
	if err == nil || !errors.Is(err, ErrKeyMismatch) || !strings.Contains(err.Error(), "密钥不正确") {
		t.Fatalf("有行指针但无合法元组应报告错密钥且证据未验证，got %v", err)
	}
}

func TestVerifyRejectsInvalidPathAndPageSize(t *testing.T) {
	path := writeVerifyPages(t, make([]byte, 8192))
	for _, tc := range []struct {
		path string
		ps   int
	}{
		{"", 8192},
		{path, 0},
		{path, 512},
	} {
		if err := VerifyDecryptorKey(identityDecryptor{}, tc.path, tc.ps, 2); !errors.Is(err, ErrKeyUnverified) {
			t.Fatalf("path=%q ps=%d 应返回 ErrKeyUnverified，got %v", tc.path, tc.ps, err)
		}
	}
}

func TestVerifyPropagatesBuildAndDecryptErrors(t *testing.T) {
	buildErr := errors.New("sentinel build failure")
	if err := VerifyDecryptorKey(&failedDecryptor{err: buildErr}, "", 0, 0); !errors.Is(err, buildErr) {
		t.Fatalf("构造错误应原样可识别，got %v", err)
	}
	path := writeVerifyPages(t, bytes.Repeat([]byte{0xaa}, 8192))
	if err := VerifyDecryptorKey(failingDecryptor{err: buildErr}, path, 8192, 2); !errors.Is(err, ErrKeyMismatch) {
		t.Fatalf("全部非零页解密失败必须拒绝导出，got %v", err)
	}
}

func TestToastMissingKeyDoesNotReuseMainKey(t *testing.T) {
	o := &config.Options{EncKey: "table-key"}
	tm := &engine.TableMeta{RelFileNode: 100, ToastRelFile: 200}
	mainDec, toastDec, err := BuildPaidDecryptorsChecked(o, tm, "")
	if err != nil || mainDec == nil || toastDec != nil {
		t.Fatalf("TOAST _enc 缺失时 checked API 应返回主解密器和 nil TOAST，got main=%v toast=%v err=%v", mainDec, toastDec, err)
	}
	legacyMain, legacyToast := BuildPaidDecryptors(o, tm, "")
	if legacyMain == nil || legacyToast == nil {
		t.Fatal("兼容 API 应返回非 nil 解密器以明确失败")
	}
	if err := legacyToast.Init(); !errors.Is(err, ErrToastKeyMissing) {
		t.Fatalf("兼容 API 的 TOAST 解密器应明确报告密钥缺失，got %v", err)
	}
}

func TestExportAPIStaysFailClosed(t *testing.T) {
	tm := &engine.TableMeta{RelFileNode: 100, ToastRelFile: 200}
	mainDec, toastDec, missing := BuildPaidDecryptorsForExport(&config.Options{EncKey: "table-key"}, tm, "")
	if !missing || mainDec == nil || toastDec == nil {
		t.Fatalf("导出 API 应显式报告 TOAST 密钥缺失，got main=%v toast=%v missing=%v", mainDec, toastDec, missing)
	}
	if err := toastDec.Init(); !errors.Is(err, ErrToastKeyMissing) {
		t.Fatalf("缺失 TOAST 必须由失败解密器拒绝，got %v", err)
	}

	badWallet := filepath.Join(t.TempDir(), "missing")
	mainDec, toastDec, missing = BuildPaidDecryptorsForExport(&config.Options{WalletDir: badWallet}, tm, "")
	if missing || mainDec == nil || toastDec == nil {
		t.Fatalf("钱包错误不得降级为明文路径，got main=%v toast=%v missing=%v", mainDec, toastDec, missing)
	}
	if err := mainDec.Init(); !errors.Is(err, ErrWalletNotFound) {
		t.Fatalf("导出 API 必须传播钱包构造错误，got %v", err)
	}
	if err := toastDec.Init(); !errors.Is(err, ErrWalletNotFound) {
		t.Fatalf("导出 API 的 TOAST 解密器也必须失败，got %v", err)
	}
}

func TestTablespaceFallbackReusesTSPKForToast(t *testing.T) {
	wallet := filepath.Join("..", "..", "tde", "testdata", "wallet")
	tm := &engine.TableMeta{RelFileNode: 100, ToastRelFile: 200, TableSpace: 32768}
	mainDec, toastDec, err := BuildPaidDecryptorsChecked(&config.Options{WalletDir: wallet}, tm, "")
	if err != nil || mainDec == nil || toastDec == nil {
		t.Fatalf("表空间加密回退应同时提供主表和 TOAST 解密器，got main=%v toast=%v err=%v", mainDec, toastDec, err)
	}
	cipher := []byte{
		0x60, 0xba, 0x1e, 0xcc, 0x0b, 0x74, 0xff, 0x78,
		0x5c, 0xd8, 0x36, 0x1e, 0x1f, 0x85, 0x88, 0x91,
	}
	mainPage, toastPage := make([]byte, 8192), make([]byte, 8192)
	setVerifyPageHeader(mainPage)
	setVerifyPageHeader(toastPage)
	copy(mainPage[64:], cipher)
	copy(toastPage[64:], cipher)
	mainPlain, err := mainDec.DecryptPage(mainPage)
	if err != nil {
		t.Fatalf("主表解密失败: %v", err)
	}
	toastPlain, err := toastDec.DecryptPage(toastPage)
	if err != nil {
		t.Fatalf("TOAST 解密失败: %v", err)
	}
	if !bytes.Equal(mainPlain, toastPlain) || !bytes.Equal(mainPlain[64:80], make([]byte, 16)) {
		t.Fatal("TOAST 未复用主表空间 TSPK，黄金密文解密结果不一致")
	}
}

func TestWalletErrorsAreIdentifiable(t *testing.T) {
	tm := &engine.TableMeta{RelFileNode: 100}
	_, _, err := BuildPaidDecryptorsChecked(&config.Options{WalletDir: filepath.Join(t.TempDir(), "missing")}, tm, "")
	if !errors.Is(err, ErrWalletNotFound) {
		t.Fatalf("钱包缺失应返回 ErrWalletNotFound，got %v", err)
	}
	wallet := t.TempDir()
	if err := os.WriteFile(filepath.Join(wallet, "masterkey.kr"), []byte("bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err = BuildPaidDecryptorsChecked(&config.Options{WalletDir: wallet}, tm, "")
	if !errors.Is(err, ErrWalletConstruct) {
		t.Fatalf("钱包构造失败应返回 ErrWalletConstruct，got %v", err)
	}
	main, toast := BuildPaidDecryptors(&config.Options{WalletDir: wallet}, tm, "")
	if main == nil || toast == nil || !errors.Is(main.Init(), ErrWalletConstruct) {
		t.Fatalf("兼容 API 不应静默按明文继续: main=%v toast=%v", main, toast)
	}
}

func TestVerifyTotalScanBudgetReturnsUnverified(t *testing.T) {
	// 4097 个全零页：超过 4096 页总预算后必须报告不可验证，不能返回 nil。
	path := filepath.Join(t.TempDir(), "12345")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zero := make([]byte, 8192)
	for i := 0; i < 4097; i++ {
		if _, err := f.Write(zero); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := VerifyDecryptorKey(identityDecryptor{}, path, 8192, 2); !errors.Is(err, ErrKeyUnverified) {
		t.Fatalf("扫描预算耗尽应返回 ErrKeyUnverified，got %v", err)
	}
}
