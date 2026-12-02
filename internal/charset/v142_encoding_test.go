package charset

import (
	"strings"
	"testing"
)

// v1.4.2（审计 P2-9）：未实现编码不得做 UTF-8 直通。
// BIG5 的 C2 A1 恰好是合法 UTF-8（"¡"），旧实现会静默输出错误字符。
func TestV142UnsupportedEncodingNoUTF8Passthrough(t *testing.T) {
	old := CurTextEncoding()
	defer SetTextEncoding(old)

	SetTextEncoding("big5")
	if got := DecodeBytes([]byte{0xC2, 0xA1}); got != `\xc2a1` {
		t.Fatalf("BIG5 高位字节应 hex 输出，got %q", got)
	}
	// 纯 ASCII 在各 ASCII 兼容编码下语义一致，允许直通
	if got := DecodeBytes([]byte("abc")); got != "abc" {
		t.Fatalf("纯 ASCII 应直通，got %q", got)
	}
}

func TestGB2312RejectsGBKExtensions(t *testing.T) {
	old := CurTextEncoding()
	t.Cleanup(func() { SetTextEncoding(old) })

	for _, enc := range []string{"euc-cn", "gb2312"} {
		t.Run(enc, func(t *testing.T) {
			SetTextEncoding(enc)
			MultiByteInvalidSummary()
			if got := DecodeBytes([]byte{0x81, 0x40}); got != `\x8140` {
				t.Fatalf("GBK extension decoded as %q, want byte-preserving hex", got)
			}
			if got := MultiByteInvalidSnapshot(); !strings.Contains(got, "1 ") {
				t.Fatalf("invalid GB2312 bytes not counted: %q", got)
			}
			MultiByteInvalidSummary()

			raw := []byte{0xD6, 0xD0, 0xCE, 0xC4} // 中文
			if got := DecodeBytes(raw); got != "中文" {
				t.Fatalf("valid GB2312 decoded as %q", got)
			}
			if got := MultiByteInvalidSnapshot(); got != "" {
				t.Fatalf("valid GB2312 reported illegal bytes: %q", got)
			}
		})
	}
}

func TestV143InvalidMultibyteBytesAreReported(t *testing.T) {
	old := CurTextEncoding()
	defer SetTextEncoding(old)
	MultiByteInvalidSummary()
	for _, tc := range []struct {
		enc string
		raw []byte
	}{
		{"gbk", []byte{0x81}},
		{"gb18030", []byte{0x81, 0x30, 0x81}},
		{"utf-8", []byte{0xff}},
	} {
		MultiByteInvalidSummary()
		SetTextEncoding(tc.enc)
		DecodeBytes(tc.raw)
		if got := MultiByteInvalidSnapshot(); got == "" {
			t.Fatalf("invalid %s bytes were not reported", tc.enc)
		}
	}
	MultiByteInvalidSummary()
}
