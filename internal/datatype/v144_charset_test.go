// v1.4.4（八审 P1）：全文检索/xml 文本类型的库编码解码回归。
//
// 旧实现 decodeTsvector/decodeTsquery 对词素做 string() 裸转、decodeXml 对非
// UTF8 内容输出 \x hex——GBK/EUC_CN 等非 UTF8 集群下：tsvector/tsquery 词素乱码，
// xml 的 \x hex 字面量 xml_in 无法解析（回灌必失败）。修复后三者统一走
// charset.DecodeBytes（与 text/varchar 同口径），按库编码转 UTF8。
//
// Author: raysuen
package datatype

import (
	"encoding/binary"
	"testing"

	"pg2sql/internal/charset"
)

// v144Varlena4：给 payload 加 4 字节 varlena 头（total<<2）。
func v144Varlena4(payload []byte) []byte {
	total := len(payload) + 4
	out := make([]byte, total)
	binary.LittleEndian.PutUint32(out, uint32(total)<<2)
	copy(out[4:], payload)
	return out
}

// gbkZhongWen："中文" 的 GBK 字节（与 charset v1058 回归现场同源）。
var gbkZhongWen = []byte{0xD6, 0xD0, 0xCE, 0xC4}

func v144SetEnc(t *testing.T, enc string) {
	t.Helper()
	prev := charset.CurTextEncoding()
	charset.SetTextEncoding(enc)
	t.Cleanup(func() { charset.SetTextEncoding(prev) })
}

// mkTsvector1：构造单词素 tsvector（无位置信息）。
// WordEntry.pos 为相对字符串数据区起点（STRPTR=4+size*4）的偏移，首词素恒 0。
func mkTsvector1(word []byte) []byte {
	payload := make([]byte, 8+len(word))
	binary.LittleEndian.PutUint32(payload[0:], 1) // size=1
	e := uint32(len(word) << 1)                   // pos=0（相对 STRPTR）, len, haspos=0
	binary.LittleEndian.PutUint32(payload[4:], e)
	copy(payload[8:], word)
	return v144Varlena4(payload)
}

// mkTsquery1：构造单 QI_VAL tsquery（无权重/前缀）。
func mkTsquery1(word []byte) []byte {
	payload := make([]byte, 4+12+len(word))
	binary.LittleEndian.PutUint32(payload[0:], 1) // size=1
	item := payload[4:16]
	item[0] = 1                                                // QI_VAL
	item[1] = 0                                                // weight
	item[2] = 0                                                // prefix
	binary.LittleEndian.PutUint32(item[8:], uint32(len(word))) // distance=0, length
	copy(payload[16:], word)
	return v144Varlena4(payload)
}

func TestV144TsvectorGBK(t *testing.T) {
	v144SetEnc(t, "gbk")
	got := DecodeValue(3614, mkTsvector1(gbkZhongWen))
	if got != "'中文'" {
		t.Fatalf("GBK tsvector = %q, want '中文'（旧实现 string() 裸转乱码）", got)
	}
}

func TestV144TsqueryGBK(t *testing.T) {
	v144SetEnc(t, "gbk")
	got := DecodeValue(3615, mkTsquery1(gbkZhongWen))
	if got != "'中文'" {
		t.Fatalf("GBK tsquery = %q, want '中文'（旧实现 string() 裸转乱码）", got)
	}
}

func TestV144XmlGBK(t *testing.T) {
	v144SetEnc(t, "gbk")
	// PG 标准：4B 类型标记（CONTENT=0）+ 文本
	withMarker := append([]byte{0, 0, 0, 0}, gbkZhongWen...)
	if got := DecodeValue(XMLOID, v144Varlena4(withMarker)); got != "中文" {
		t.Fatalf("GBK xml(带标记) = %q, want 中文（旧实现输出 \\x hex，xml_in 无法回灌）", got)
	}
	// 金仓 mysql 模式：纯文本无标记
	if got := DecodeValue(XMLOID, v144Varlena4(gbkZhongWen)); got != "中文" {
		t.Fatalf("GBK xml(无标记) = %q, want 中文", got)
	}
}

// UTF8 库回归：修复不得改变 UTF8 集群的既有正确输出。
func TestV144FullTextUTF8Unchanged(t *testing.T) {
	v144SetEnc(t, "utf-8")
	utf8Word := []byte("中文")
	if got := DecodeValue(3614, mkTsvector1(utf8Word)); got != "'中文'" {
		t.Fatalf("UTF8 tsvector = %q, want '中文'", got)
	}
	if got := DecodeValue(3615, mkTsquery1(utf8Word)); got != "'中文'" {
		t.Fatalf("UTF8 tsquery = %q, want '中文'", got)
	}
	if got := DecodeValue(XMLOID, v144Varlena4(utf8Word)); got != "中文" {
		t.Fatalf("UTF8 xml = %q, want 中文", got)
	}
}

// 词素含单引号/反斜杠时，解码后仍按 PG 转义规则翻倍（GBK 多字节字符字节均 >=0x80，
// 按字节翻倍不会误伤）。
func TestV144TsvectorQuoteAfterDecode(t *testing.T) {
	v144SetEnc(t, "utf-8")
	word := []byte(`a'b\c`)
	got := DecodeValue(3614, mkTsvector1(word))
	if got != `'a''b\\c'` {
		t.Fatalf("tsvector 转义 = %q, want 'a''b\\\\c'", got)
	}
}
