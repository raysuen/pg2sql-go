// v1.4.3（六审 D1）：pg_largeobject 按内容形状探测的回归用例。
package objects

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// mkLOTuple：一行 pg_largeobject 堆元组（natts=3：loid int4、pageno int4、data bytea）。
func mkLOTuple(loid, pageno uint32, payload []byte) []byte {
	data := make([]byte, 8)
	binary.LittleEndian.PutUint32(data[0:], loid)
	binary.LittleEndian.PutUint32(data[4:], pageno)
	vl := make([]byte, 4+len(payload))
	binary.LittleEndian.PutUint32(vl[0:], uint32(4+len(payload))<<2) // PG 4B 头：长度左移 2 位（低 2 位标志 00）
	copy(vl[4:], payload)
	data = append(data, vl...)
	tup := make([]byte, 24)
	binary.LittleEndian.PutUint32(tup[0:], 100)     // t_xmin（非 0，真实元组恒如此）
	binary.LittleEndian.PutUint16(tup[18:], 3)      // natts
	binary.LittleEndian.PutUint16(tup[20:], 0x0800) // HEAP_XMIN_COMMITTED
	tup[22] = 24                                    // t_hoff
	return append(tup, data...)
}

func mkLOPage(tuples [][]byte) []byte {
	const ps = 8192
	pg := make([]byte, ps)
	binary.LittleEndian.PutUint16(pg[12:], uint16(24+4*len(tuples)))
	binary.LittleEndian.PutUint16(pg[16:], ps)
	binary.LittleEndian.PutUint16(pg[18:], uint16(ps)|4)
	off := ps
	for i, tp := range tuples {
		off -= len(tp)
		copy(pg[off:], tp)
		raw := uint32(off) | 1<<15 | uint32(len(tp))<<17
		binary.LittleEndian.PutUint16(pg[24+4*i:], uint16(raw))
		binary.LittleEndian.PutUint16(pg[24+4*i+2:], uint16(raw>>16))
	}
	binary.LittleEndian.PutUint16(pg[14:], uint16(off))
	return pg
}

// 旧实现用空 TableMeta（physicalNatts=0，准入上限 0）把 natts=3 的真实元组
// 全拒——探测恒 false，文件号非 2613 时大对象定位兜底完全失效。
func TestV143ProbeLargeObjectShapeRecognizesTuple(t *testing.T) {
	page := mkLOPage([][]byte{mkLOTuple(7, 0, []byte{0xab, 0xcd})})
	path := filepath.Join(t.TempDir(), "55555")
	if err := os.WriteFile(path, page, 0o644); err != nil {
		t.Fatal(err)
	}
	if !probePlaintextLargeObjectRelation(path, 8192) {
		t.Fatal("真实 pg_largeobject 三列元组应被形状探测识别")
	}
}

// 反向：loid=0 的普通表行不得被误认（真实大对象 loid 恒非 0）。
func TestV143ProbeLargeObjectRejectsZeroLoid(t *testing.T) {
	page := mkLOPage([][]byte{mkLOTuple(0, 0, []byte{0xab, 0xcd})})
	path := filepath.Join(t.TempDir(), "55556")
	if err := os.WriteFile(path, page, 0o644); err != nil {
		t.Fatal(err)
	}
	if probePlaintextLargeObjectRelation(path, 8192) {
		t.Fatal("loid=0 的行不得被识别为 pg_largeobject")
	}
}

// mkLOTupleWithOID：四属性布局（oid、loid、pageno、data）——金仓带 oid 普通列的
// pg_largeobject 变体，读取侧 largeObjectDiskColumns(loTM) 已支持该布局。
func mkLOTupleWithOID(loid, pageno uint32, payload []byte) []byte {
	data := make([]byte, 12)
	binary.LittleEndian.PutUint32(data[0:], loid) // oid 列
	binary.LittleEndian.PutUint32(data[4:], loid) // loid
	binary.LittleEndian.PutUint32(data[8:], pageno)
	vl := make([]byte, 4+len(payload))
	binary.LittleEndian.PutUint32(vl[0:], uint32(4+len(payload))<<2)
	copy(vl[4:], payload)
	data = append(data, vl...)
	tup := make([]byte, 24)
	binary.LittleEndian.PutUint32(tup[0:], 100)
	binary.LittleEndian.PutUint16(tup[18:], 4) // natts=4
	binary.LittleEndian.PutUint16(tup[20:], 0x0800)
	tup[22] = 24
	return append(tup, data...)
}

// v1.4.3（七审 P3）：固定三列探测对 natts=4 的目录假阴性——必须兼容两种布局。
func TestV143ProbeLargeObjectFourAttrLayout(t *testing.T) {
	page := mkLOPage([][]byte{mkLOTupleWithOID(7, 0, []byte{0xab, 0xcd})})
	path := filepath.Join(t.TempDir(), "55557")
	if err := os.WriteFile(path, page, 0o644); err != nil {
		t.Fatal(err)
	}
	if probePlaintextLargeObjectLayout(path, 8192, false) {
		t.Fatal("三列布局不得匹配 natts=4 元组")
	}
	if !probePlaintextLargeObjectLayout(path, 8192, true) {
		t.Fatal("四属性布局的 pg_largeobject 元组应被形状探测识别")
	}
	if !probePlaintextLargeObjectRelation(path, 8192) {
		t.Fatal("顶层探测应兼容三列与四属性两种布局")
	}
}
