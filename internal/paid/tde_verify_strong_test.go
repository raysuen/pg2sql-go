//go:build tde

package paid

import (
	"encoding/binary"
	"errors"
	"testing"

	"pg2sql/internal/datatype"
	"pg2sql/internal/engine"
	"pg2sql/tde"
)

func shortText(s string) []byte {
	if len(s) > 62 {
		panic("test text too long")
	}
	out := make([]byte, len(s)+1)
	out[0] = byte(((len(s) + 1) << 1) | 1)
	copy(out[1:], s)
	return out
}

func strongVerifyPage(rows int, corruptVarlena bool) []byte {
	const ps = 8192
	page := make([]byte, ps)
	tuples := make([][]byte, rows)
	for i := 0; i < rows; i++ {
		text := shortText("row-value")
		if corruptVarlena && i == rows-1 {
			text = []byte{0xff, 0xff, 0xff, 0xff} // 4B varlena，声称巨大长度
		}
		tup := make([]byte, 24+4+len(text))
		binary.LittleEndian.PutUint32(tup, 1) // xmin
		binary.LittleEndian.PutUint16(tup[12:], 1)
		binary.LittleEndian.PutUint16(tup[16:], uint16(i+1))
		binary.LittleEndian.PutUint16(tup[18:], 2)
		tup[22] = 24
		binary.LittleEndian.PutUint32(tup[24:], uint32(i+1))
		copy(tup[28:], text)
		tuples[i] = tup
	}
	off := ps
	for i, tup := range tuples {
		off -= len(tup)
		off &^= 3
		copy(page[off:], tup)
		raw := uint32(off) | 1<<15 | uint32(len(tup))<<17
		binary.LittleEndian.PutUint16(page[24+4*i:], uint16(raw))
		binary.LittleEndian.PutUint16(page[26+4*i:], uint16(raw>>16))
	}
	binary.LittleEndian.PutUint16(page[12:], uint16(24+4*rows))
	binary.LittleEndian.PutUint16(page[14:], uint16(off))
	binary.LittleEndian.PutUint16(page[16:], ps)
	binary.LittleEndian.PutUint16(page[18:], ps|4)
	return page
}

func encryptVerifyPages(t *testing.T, key string, pages ...[]byte) string {
	t.Helper()
	d := tde.NewTableDecryptor(key)
	enc := make([][]byte, len(pages))
	for i, p := range pages {
		enc[i] = append([]byte(nil), p...)
		ct, err := tde.SM4ECBEncrypt(d.Key, enc[i][64:])
		if err != nil {
			t.Fatal(err)
		}
		copy(enc[i][64:], ct)
	}
	return writeVerifyPages(t, enc...)
}

func TestVerifyDecryptorKeyRequiresMultipleStrongSamples(t *testing.T) {
	layout := []datatype.ColLen{{AttLen: 4, AttAlign: "i"}, {AttLen: 0, IsVarlena: true, AttAlign: "i"}}
	one := encryptVerifyPages(t, "correct", strongVerifyPage(1, false))
	if err := VerifyDecryptorKeyWithLayout(tde.NewTableDecryptor("correct"), one, 8192, 2, layout); !errors.Is(err, ErrKeyUnverified) {
		t.Fatalf("单个候选不能证明密钥: %v", err)
	}
	short := encryptVerifyPages(t, "correct", strongVerifyPage(3, false))
	if err := VerifyDecryptorKeyWithLayout(tde.NewTableDecryptor("correct"), short, 8192, 2, layout); err != nil {
		t.Fatalf("真实单页三行短表不应误拒绝: %v", err)
	}
	badField := encryptVerifyPages(t, "correct", strongVerifyPage(3, true))
	if err := VerifyDecryptorKeyWithLayout(tde.NewTableDecryptor("correct"), badField, 8192, 2, layout); !errors.Is(err, ErrKeyUnverified) {
		t.Fatalf("varlena 越界候选不得计入证据: %v", err)
	}
}

func TestStrongTupleSaneAcceptsVisibilityHints(t *testing.T) {
	layout := []datatype.ColLen{{AttLen: 4, AttAlign: "i"}}
	for _, mask := range []uint16{
		engine.HEAP_XMIN_COMMITTED,
		engine.HEAP_XMIN_INVALID,
		engine.HEAP_XMIN_FROZEN,
		engine.HEAP_XMIN_COMMITTED | engine.HEAP_XMAX_COMMITTED,
		engine.HEAP_XMIN_COMMITTED | engine.HEAP_XMAX_IS_MULTI,
	} {
		raw := make([]byte, 28)
		binary.LittleEndian.PutUint32(raw[0:], 100)
		binary.LittleEndian.PutUint16(raw[16:], 1)
		binary.LittleEndian.PutUint16(raw[18:], 1)
		binary.LittleEndian.PutUint16(raw[20:], mask)
		raw[22] = 24
		binary.LittleEndian.PutUint32(raw[24:], 42)
		if !strongTupleSane(raw, 1, layout) {
			t.Fatalf("合法可见性 hint 0x%04x 被拒绝", mask)
		}
	}
}

func TestStrongTupleSaneAcceptsCatalogBackedZeroColumns(t *testing.T) {
	raw := make([]byte, 24)
	binary.LittleEndian.PutUint32(raw[0:], 100)
	binary.LittleEndian.PutUint16(raw[16:], 1)
	binary.LittleEndian.PutUint16(raw[20:], engine.HEAP_XMIN_COMMITTED)
	raw[22] = 24
	if !strongTupleSane(raw, 0, nil) {
		t.Fatal("目录明确为零列时不得拒绝合法元组")
	}
	if strongTupleSane(raw, -1, nil) || strongTupleSane(raw, 1, nil) {
		t.Fatal("列数未知或非零目录不得放行零属性元组")
	}
	binary.LittleEndian.PutUint32(raw[0:], 0)
	if strongTupleSane(raw, 0, nil) {
		t.Fatal("xmin=0 的损坏零属性元组不得计入密钥证据")
	}
}

func TestStrongTupleSaneNonNullBitmap(t *testing.T) {
	layout := []datatype.ColLen{{AttLen: 4, AttAlign: "i"}, {AttLen: 4, AttAlign: "i"}, {AttLen: 4, AttAlign: "i"}}
	raw := make([]byte, 32)
	binary.LittleEndian.PutUint32(raw[0:], 100)
	binary.LittleEndian.PutUint16(raw[16:], 1)
	binary.LittleEndian.PutUint16(raw[18:], 3)
	binary.LittleEndian.PutUint16(raw[20:], engine.HEAP_HASNULL)
	raw[22] = 24
	raw[23] = 0b101 // 三个 int4 中第 1、3 个非 NULL，需要 8B；中间 NULL 不占数据。
	binary.LittleEndian.PutUint32(raw[24:], 11)
	binary.LittleEndian.PutUint32(raw[28:], 33)
	// PG 位图 101 表示两个非 NULL int4，只需 8B；111 才需要 12B。
	if !strongTupleSane(raw[:32], 3, layout) {
		t.Fatal("bitmap=101 的两个非 NULL int4 应通过")
	}
	raw = raw[:28]
	for i := 24; i < 28; i++ {
		raw[i] = 0
	}
	raw[23] = 0b111
	if strongTupleSane(raw, 3, layout) {
		t.Fatal("bitmap=111 需要 12B，8B 数据必须失败")
	}
	raw[23] = 0b000
	if !strongTupleSane(raw[:24], 3, layout) {
		t.Fatal("bitmap=000 的全 NULL 元组无需数据字节")
	}
}

func TestVerifyDecryptorKeyRejectsRandomCiphertextFromWrongKey(t *testing.T) {
	layout := []datatype.ColLen{{AttLen: 4, AttAlign: "i"}, {AttLen: 0, IsVarlena: true, AttAlign: "i"}}
	path := encryptVerifyPages(t, "correct", strongVerifyPage(4, false), strongVerifyPage(4, false), strongVerifyPage(4, false))
	if err := VerifyDecryptorKeyWithLayout(tde.NewTableDecryptor("wrong"), path, 8192, 2, layout); !errors.Is(err, ErrKeyMismatch) {
		t.Fatalf("错密钥解出的随机密文不得被接受: %v", err)
	}
	if err := VerifyDecryptorKeyWithLayout(tde.NewTableDecryptor("correct"), path, 8192, 2, layout); err != nil {
		t.Fatalf("正确密钥多页验证应通过: %v", err)
	}
}

// v1.4.3（三审 E1）：LP_DEAD 是 PG 合法页状态，强校验不得整页判坏；
// 但其保留偏移/长度仍必须落在数据区内。
func TestStrongVerifyPageLayoutAcceptsLPDead(t *testing.T) {
	page := strongVerifyPage(3, false)
	// 第一条目：LP_DEAD 清零形态（ItemIdSetDead）
	binary.LittleEndian.PutUint32(page[24:], 3<<15)
	if _, err := strongVerifyPageLayout(page, 8192); err != nil {
		t.Fatalf("LP_DEAD 清零条目不得判坏页: %v", err)
	}
	// 最后一条目：LP_DEAD 保留原元组位置（ItemIdMarkDead）
	last := 24 + 4*2
	raw := binary.LittleEndian.Uint32(page[last:])
	binary.LittleEndian.PutUint32(page[last:], raw&^(3<<15)|3<<15)
	if _, err := strongVerifyPageLayout(page, 8192); err != nil {
		t.Fatalf("LP_DEAD 保留位置条目不得判坏页: %v", err)
	}
	// 保留位置的偏移越界仍必须拒绝
	binary.LittleEndian.PutUint32(page[last:], 3<<15|24<<17|8)
	if _, err := strongVerifyPageLayout(page, 8192); err == nil {
		t.Fatal("越界 LP_DEAD 必须拒绝")
	}
}
