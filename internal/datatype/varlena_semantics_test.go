package datatype

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
)

// v1.0.59：钉死 varlena 头位语义（与真实磁盘数据核对，勿按"记忆中的上游宏"改写）。
// 实证样本：金仓 V8R6C9B14 pg_proc.prosrc 短字符串，磁盘字节 0x11 "lsegin"
// → 1B 头 total = 8 = 头 1B + "lsegin" 7B。
// 规则：1B 头 = 首字节奇数（(total<<1)|1，total∈[2,127]）；
//
//	4B 头 = 首字节偶数，&0x03==0x02 为压缩（4BC），否则未压缩；
//	total_4B = (LE32>>2)&0x3FFFFFFF；外联指针 = 0x01 0x12。
func TestVarlenaHeaderSemanticsPinned(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
		kind string
		tot  int
	}{
		{"1b_total8_真实样本", []byte{0x11, 'l', 's', 'e', 'g', 'i', 'n', 0x00}, VARLENA_1B, 8},
		{"1b_total5", []byte{0x0B, 'Z', 'Z', 'Z', 'Z'}, VARLENA_1B, 5},
		{"1b_total2_最小", []byte{0x05, 'x'}, VARLENA_1B, 2},
		{"4bu_低2位00", []byte{0x10, 0x00, 0x00, 0x00, 0x01, 0x02, 0x03, 0x04}, VARLENA_4B, 4},
		{"4bc_低2位02", []byte{0x22, 0x00, 0x00, 0x00, 0x01, 0x02, 0x03, 0x04, 0x99}, VARLENA_4BC, 8},
		{"4b_total太小_非法", []byte{0x08, 0x00, 0x00, 0x00}, "", 0}, // 偶数→4B 路径，total=2<4 → 非法
	}
	for _, c := range cases {
		kind, tot, _, _ := VarlenaParse(c.raw, 0)
		if kind != c.kind || tot != c.tot {
			t.Errorf("%s: got kind=%q total=%d, want kind=%q total=%d", c.name, kind, tot, c.kind, c.tot)
		}
	}
	// 外联指针：0x01 + VARTAG_ONDISK(0x12)
	ext := append([]byte{0x01, VARTAG_ONDISK}, make([]byte, 16)...)
	kind, _, _, _ := VarlenaParse(ext, 0)
	if kind != VARLENA_EXTERNAL {
		t.Errorf("外联指针: got kind=%q, want %q", kind, VARLENA_EXTERNAL)
	}
}

// v1.0.59 回归（P1-3）：decodeOidvector/decodeInt2vector 必须剥 varlena 头 +
// 20B 数组头，按 dim1 输出元素（旧实现把头字节当元素、长度含头）。
func TestDecodeVectorStripHeaders(t *testing.T) {
	// oidvector [1, 2, 16384]：varlena 4B 头 total=4+20+12=36 → word=(36<<2)=0x90
	ov := []byte{0x90, 0x00, 0x00, 0x00} // varlena 头
	ov = append(ov, 1, 0, 0, 0)          // ndim=1
	ov = append(ov, 0, 0, 0, 0)          // dataoffset=0
	ov = append(ov, 30, 0, 0, 0)         // elemtype=30 (oidvector)
	ov = append(ov, 3, 0, 0, 0)          // dim1=3
	ov = append(ov, 1, 0, 0, 0)          // lbound=1
	for _, v := range []uint32{1, 2, 16384} {
		ov = append(ov, byte(v), byte(v>>8), byte(v>>16), byte(v>>24))
	}
	if got := decodeOidvector(ov); got != "1 2 16384" {
		t.Errorf("decodeOidvector = %q, want %q", got, "1 2 16384")
	}
	// int2vector [10, -1]：varlena 4B 头 total=4+20+4=28 → word=0x70
	iv := []byte{0x70, 0x00, 0x00, 0x00}
	iv = append(iv, 1, 0, 0, 0, 0, 0, 0, 0, 21, 0, 0, 0, 2, 0, 0, 0, 1, 0, 0, 0)
	iv = append(iv, 0x0A, 0x00, 0xFF, 0xFF)
	if got := decodeInt2vector(iv); got != "10 -1" {
		t.Errorf("decodeInt2vector = %q, want %q", got, "10 -1")
	}
	// 1B varlena 头同样要剥：1 元素 int2vector，total=1+20+2=23 → 头=(23<<1)|1=0x2F
	iv1 := []byte{0x2F}
	iv1 = append(iv1, 1, 0, 0, 0, 0, 0, 0, 0, 21, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0)
	iv1 = append(iv1, 0x07, 0x00)
	if got := decodeInt2vector(iv1); got != "7" {
		t.Errorf("decodeInt2vector(1B头) = %q, want %q", got, "7")
	}
}

func TestToastDecompressRejectsImplausibleSize(t *testing.T) {
	for _, method := range []uint32{TOAST_COMPRESS_METHOD_PGLZ, TOAST_COMPRESS_METHOD_LZ4} {
		payload := make([]byte, 5)
		binary.LittleEndian.PutUint32(payload, uint32(method)<<30|0x3FFFFFFF)
		if got := ToastDecompress(payload, 0x3FFFFFFF, method); got != nil {
			t.Fatalf("method %d: forged size was accepted", method)
		}
	}
}

func TestLZ4RejectsOversizedLiteralsWithoutOutputGrowth(t *testing.T) {
	// 10005B：token + 40B 长度扩展(39*255+18) + 9964B 字面量。
	stream := []byte{0xf0}
	for i := 0; i < 39; i++ {
		stream = append(stream, 255)
	}
	stream = append(stream, 18)
	stream = append(stream, bytes.Repeat([]byte{'A'}, 9964)...)
	if len(stream) != 10005 {
		t.Fatalf("畸形流长度错误: %d", len(stream))
	}
	if got := lz4BlockDecompress(stream, 1024); got != nil {
		t.Fatalf("超限字面量必须拒绝, got %d bytes", len(got))
	}
	alloc := testing.Benchmark(func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_ = lz4BlockDecompress(stream, 1024)
		}
	}).AllocedBytesPerOp()
	if alloc > 4096 {
		t.Fatalf("输出增长超过 expectedSize 的容量: %d bytes/op", alloc)
	}
}

func TestToastDecompressValidStreams(t *testing.T) {
	pglz := []byte{0xFE, 'A', 0x0F, 0x01, 255, 0x0F, 0x01, 8}
	if got := pglzDecompress(pglz, 300); !bytes.Equal(got, bytes.Repeat([]byte{'A'}, 300)) {
		t.Fatalf("PGLZ valid stream decoded incorrectly: %d bytes", len(got))
	}
	lz4 := []byte{0x1F, 'A', 0x01, 0x00, 255, 255, 100}
	if got := lz4BlockDecompress(lz4, 630); !bytes.Equal(got, bytes.Repeat([]byte{'A'}, 630)) {
		t.Fatalf("LZ4 valid stream decoded incorrectly: %d bytes", len(got))
	}
}

func externalDatumForTest(rawSize, extSize, valueID, toastRelID uint32) []byte {
	raw := make([]byte, 18)
	raw[0], raw[1] = 0x01, VARTAG_ONDISK
	binary.LittleEndian.PutUint32(raw[2:], rawSize)
	binary.LittleEndian.PutUint32(raw[6:], extSize)
	binary.LittleEndian.PutUint32(raw[10:], valueID)
	binary.LittleEndian.PutUint32(raw[14:], toastRelID)
	return raw
}

func TestDecodeValueMalformedExternalReturnsWholeHex(t *testing.T) {
	defer resetDefaultHits()()
	base := externalDatumForTest(9, 9, 1000, 999)
	cases := map[string][]byte{
		"valueid_below_100":    externalDatumForTest(9, 9, 99, 999),
		"toastrelid_below_100": externalDatumForTest(9, 9, 1000, 99),
		"zero_rawsize":         externalDatumForTest(0, 9, 1000, 999),
		"zero_extsize":         externalDatumForTest(9, 0, 1000, 999),
		"truncated":            base[:17],
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			got := DecodeValue(TEXTOID, raw)
			want := `\x` + hex.EncodeToString(raw)
			if got != want {
				t.Fatalf("损坏外联指针必须保留整值 hex：got=%q want=%q", got, want)
			}
		})
	}
	if summary := DefaultHitSnapshot(); !strings.Contains(summary, fmt.Sprint(TEXTOID)) || !strings.Contains(summary, "×5") {
		t.Fatalf("损坏外联指针未完整登记 DefaultHit：%q", summary)
	}
}

func compressedDatumForTest(total int, comp []byte) []byte {
	raw := make([]byte, 4, 4+len(comp))
	binary.LittleEndian.PutUint32(raw, uint32(total)<<2|2)
	return append(raw, comp...)
}

func TestDecodeValueMalformedCompressedReturnsWholeHex(t *testing.T) {
	defer resetDefaultHits()()
	goodComp := []byte{44, 1, 0, 0, 0xFE, 'A', 0x0F, 0x01, 255, 0x0F, 0x01, 8}
	cases := map[string][]byte{
		"declared_size_exceeds_input": compressedDatumForTest(4+len(goodComp)+1, goodComp),
		"missing_compression_body":    compressedDatumForTest(8, []byte{1, 0, 0, 0}),
		"decompression_failure":       compressedDatumForTest(9, []byte{3, 0, 0, 0, 0xff}),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			got := DecodeValue(TEXTOID, raw)
			want := `\x` + hex.EncodeToString(raw)
			if got != want {
				t.Fatalf("损坏 4BC 必须保留整值 hex：got=%q want=%q", got, want)
			}
		})
	}
	if summary := DefaultHitSummary(); !strings.Contains(summary, fmt.Sprint(TEXTOID)) || !strings.Contains(summary, "×3") {
		t.Fatalf("损坏 4BC 未完整登记 DefaultHit：%q", summary)
	}

	good := compressedDatumForTest(4+len(goodComp), goodComp)
	if got := DecodeValue(TEXTOID, good); got != strings.Repeat("A", 300) {
		t.Fatalf("合法 4BC 回归：got %d bytes %q", len(got), got)
	}
	if summary := DefaultHitSnapshot(); summary != "" {
		t.Fatalf("合法 4BC 不应产生降级计数：%q", summary)
	}
}

func TestRebuildVarlenaUsesActualHeaderSize(t *testing.T) {
	for _, payload := range [][]byte{nil, []byte("hello"), bytes.Repeat([]byte{'x'}, 124)} {
		raw := RebuildVarlena(payload)
		kind, total, off, n := VarlenaParse(raw, 0)
		if kind == "" || total != len(raw) || off+n != len(raw) || !bytes.Equal(raw[off:], payload) {
			t.Fatalf("重建 varlena 头长度错误：len=%d kind=%q total=%d payload=%d", len(raw), kind, total, n)
		}
		got, external, _, ok := varPayloadChecked(raw)
		if !ok || external || !bytes.Equal(got, payload) {
			t.Fatalf("重建 varlena 无法严格解析：len=%d kind=%q", len(raw), kind)
		}
	}
}

func tsqueryDatumForTest(items [][]byte, operands []byte) []byte {
	payload := make([]byte, 4)
	binary.LittleEndian.PutUint32(payload, uint32(len(items)))
	for _, item := range items {
		payload = append(payload, item...)
	}
	return varlena(append(payload, operands...))
}

func tsqueryNotChainForTest(depth int) []byte {
	items := make([][]byte, 0, depth+1)
	for i := 0; i < depth; i++ {
		item := make([]byte, 12)
		item[0], item[1] = 2, 1 // QI_OPR / OP_NOT
		items = append(items, item)
	}
	operand := make([]byte, 12)
	operand[0] = 1 // QI_VAL
	binary.LittleEndian.PutUint32(operand[8:], 1)
	items = append(items, operand)
	return tsqueryDatumForTest(items, []byte("x"))
}

func TestTsqueryInfixDepthLimitFailsClosed(t *testing.T) {
	atLimit := tsqueryNotChainForTest(maxTsqueryInfixDepth)
	if got, want := DecodeValue(3615, atLimit), strings.Repeat("!", maxTsqueryInfixDepth)+"'x'"; got != want {
		t.Fatalf("深度上限内的合法 tsquery 被拒绝：got=%q want=%q", got, want)
	}
	overLimit := tsqueryNotChainForTest(maxTsqueryInfixDepth + 1)
	if got, want := DecodeValue(3615, overLimit), corruptDatumHex(overLimit); got != want {
		t.Fatalf("超深 tsquery 必须整体退化为 hex：got=%q want=%q", got, want)
	}
	missingOperand := tsqueryDatumForTest([][]byte{{2, 1}}, nil)
	if got, want := DecodeValue(3615, missingOperand), corruptDatumHex(missingOperand); got != want {
		t.Fatalf("缺失操作数的 tsquery 不得输出部分正常值：got=%q want=%q", got, want)
	}
}

func vectorDatumForTest(elemOID uint32, dim1 int32, vals []byte) []byte {
	payload := make([]byte, 20)
	binary.LittleEndian.PutUint32(payload, 1)
	binary.LittleEndian.PutUint32(payload[8:], elemOID)
	binary.LittleEndian.PutUint32(payload[12:], uint32(dim1))
	binary.LittleEndian.PutUint32(payload[16:], 1)
	return varlena(append(payload, vals...))
}

func TestInternalCountCorruptionReturnsWholeHex(t *testing.T) {
	tsvectorPos := make([]byte, 4)
	binary.LittleEndian.PutUint32(tsvectorPos, 1)
	entry := make([]byte, 4)
	binary.LittleEndian.PutUint32(entry, 3) // haspos=1, len=1, pos=0（相对 STRPTR）
	tsvectorPos = append(tsvectorPos, entry...)
	tsvectorPos = append(tsvectorPos, 'x', 0, 2, 0, 1, 0) // np=2，但只有 1 个位置

	bitShort := make([]byte, 5)
	binary.LittleEndian.PutUint32(bitShort, 9)
	bitShort[4] = 0xaa

	txidShort := make([]byte, 28)
	binary.LittleEndian.PutUint32(txidShort, 2) // nxip=2
	binary.LittleEndian.PutUint64(txidShort[4:], 10)
	binary.LittleEndian.PutUint64(txidShort[12:], 20)
	binary.LittleEndian.PutUint64(txidShort[20:], 15) // 缺少第二个 xip

	jsonbNested := make([]byte, 8)
	binary.LittleEndian.PutUint32(jsonbNested, JB_FARRAY|2) // 嵌套 array count=2，无条目

	cases := []struct {
		name string
		oid  uint32
		raw  []byte
	}{
		{"tsvector_count", 3614, varlena([]byte{1, 0, 0, 0})},
		{"tsvector_positions", 3614, varlena(tsvectorPos)},
		{"bit_length", BITOID, varlena(bitShort)},
		{"txid_snapshot_xips", 2970, varlena(txidShort)},
		{"oidvector_dim", OIDVECTOROID, vectorDatumForTest(OIDOID, 2, []byte{1, 0, 0, 0})},
		{"int2vector_dim", INT2VECTOROID, vectorDatumForTest(INT2OID, 2, []byte{1, 0})},
		{"jsonb_array_count", JSONBOID, varlena([]byte{2, 0, 0, 0x40})},
		{"jsonb_object_count", JSONBOID, varlena([]byte{1, 0, 0, 0x20, 1, 0, 0, 0})},
		{"jsonb_scalar_count", JSONBOID, varlena([]byte{0, 0, 0, 0x10})},
		{"jsonb_nested_count", JSONBOID, varlena(jsonbNested)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer resetDefaultHits()()
			got := DecodeValue(tc.oid, tc.raw)
			want := corruptDatumHex(tc.raw)
			if got != want {
				t.Fatalf("内部计数损坏必须保留整值 hex：got=%q want=%q", got, want)
			}
			if summary := DefaultHitSnapshot(); !strings.Contains(summary, fmt.Sprint(tc.oid)) {
				t.Fatalf("损坏值未登记 DefaultHit：%q", summary)
			}
		})
	}
}

func TestInternalCountValidControls(t *testing.T) {
	defer resetDefaultHits()()
	tsvector := make([]byte, 9)
	binary.LittleEndian.PutUint32(tsvector, 1)
	binary.LittleEndian.PutUint32(tsvector[4:], 1<<1) // haspos=0, len=1, pos=0（相对 STRPTR）
	tsvector[8] = 'x'
	bit := []byte{9, 0, 0, 0, 0xaa, 0x80}
	txid := make([]byte, 28)
	binary.LittleEndian.PutUint32(txid, 1)
	binary.LittleEndian.PutUint64(txid[4:], 10)
	binary.LittleEndian.PutUint64(txid[12:], 20)
	binary.LittleEndian.PutUint64(txid[20:], 15)
	jsonbArray := make([]byte, 12)
	binary.LittleEndian.PutUint32(jsonbArray, JB_FARRAY|1)
	binary.LittleEndian.PutUint32(jsonbArray[4:], 3)
	copy(jsonbArray[8:], "abc")
	cases := []struct {
		oid  uint32
		raw  []byte
		want string
	}{
		{3614, varlena(tsvector), "'x'"},
		{BITOID, varlena(bit), "101010101"},
		{2970, varlena(txid), "10:20:15"},
		{OIDVECTOROID, vectorDatumForTest(OIDOID, 1, []byte{7, 0, 0, 0}), "7"},
		{INT2VECTOROID, vectorDatumForTest(INT2OID, 1, []byte{7, 0}), "7"},
		{JSONBOID, varlena(jsonbArray), `["abc"]`},
	}
	for _, tc := range cases {
		if got := DecodeValue(tc.oid, tc.raw); got != tc.want {
			t.Errorf("oid=%d 合法值被拒绝：got=%q want=%q", tc.oid, got, tc.want)
		}
	}
	if summary := DefaultHitSnapshot(); summary != "" {
		t.Fatalf("合法值不应产生降级计数：%q", summary)
	}
}

func TestJSONBCorruptArrayElementFailsWholeArray(t *testing.T) {
	defer resetDefaultHits()()
	badJSONB := varlena([]byte{2, 0, 0, 0x40}) // array count=2，无条目
	raw := makeArray1D(JSONBOID, badJSONB)
	got := DecodeValue(3807, raw)
	if want := `\x` + hex.EncodeToString(raw); !strings.EqualFold(got, want) {
		t.Fatalf("jsonb[] 元素损坏不得输出伪正常数组：got=%q want=%q", got, want)
	}
	if summary := DefaultHitSnapshot(); !strings.Contains(summary, "3807") {
		t.Fatalf("jsonb[] 损坏未登记 DefaultHit：%q", summary)
	}
}

// TestV143PglzRejectsTrailingGarbage：v1.4.3（六审 A-P2）。PG 的
// pglz_decompress(check_complete=true) 要求输入恰好消费完（sp == srcend）；
// 旧实现输出达到期望长度即退出，尾随坏字节被静默忽略——恰好长度匹配的
// 坏流会被当作完好数据接受（错值、无告警）。
func TestV143PglzRejectsTrailingGarbage(t *testing.T) {
	valid := []byte{0xFE, 'A', 0x0F, 0x01, 255, 0x0F, 0x01, 8}
	if got := pglzDecompress(valid, 300); len(got) != 300 {
		t.Fatalf("合法流不应受影响: %d bytes", len(got))
	}
	withTail := append(append([]byte(nil), valid...), 0x00)
	if got := pglzDecompress(withTail, 300); got != nil {
		t.Fatalf("尾随字节的坏流必须拒绝，got %d bytes", len(got))
	}
}
