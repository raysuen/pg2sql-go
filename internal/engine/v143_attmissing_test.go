// v1.4.3（四审 P1）：PG11+ atthasmissing 快速默认值回归测试。
//
// Author: raysuen
package engine

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// TestV143AttrMissingIndexLayoutConsistency：各版本 attrIdx 的
// atthasmissing/attmissingval 下标必须指导到布局中的正确列位。
func TestV143AttrMissingIndexLayoutConsistency(t *testing.T) {
	cases := []struct {
		name         string
		version      int
		isKB         bool
		hasMissing   int
		missingVal   int
		hasDefOffset int // 用于锚定 hasmissing 必须紧邻 attidentity 之前
	}{
		{"kingbase", 9, true, 14, 24, 13},
		{"pg11", 11, false, 14, 23, 13},
		{"pg12", 12, false, 14, 24, 13},
		{"pg13", 13, false, 14, 24, 13},
		{"pg14", 14, false, 15, 25, 14},
		{"pg15", 15, false, 15, 25, 14},
		{"pg16", 16, false, 14, 25, 13},
		{"pg17", 17, false, 14, 25, 13},
		{"pg18", 18, false, 13, 24, 12},
	}
	for _, c := range cases {
		idx := attrIdx(c.version, c.isKB)
		layout := pgAttributeLayout(c.version, c.isKB)
		if got := idx["atthasmissing"]; got != c.hasMissing {
			t.Errorf("%s: atthasmissing 下标 = %d, want %d", c.name, got, c.hasMissing)
		}
		if got := idx["attmissingval"]; got != c.missingVal {
			t.Errorf("%s: attmissingval 下标 = %d, want %d", c.name, got, c.missingVal)
		}
		// 真实布局锚点：hasdef 之后紧跟 hasmissing，再之后 identity。
		if idx["atthasmissing"] != c.hasDefOffset+1 {
			t.Errorf("%s: atthasmissing 未紧邻 att(has)def（期望 %d，实际 %d）", c.name, c.hasDefOffset+1, idx["atthasmissing"])
		}
		if c.hasMissing >= len(layout) || layout[c.hasMissing].AttLen != 1 || layout[c.hasMissing].IsVarlena {
			t.Errorf("%s: atthasmissing 槽位不是 bool 列", c.name)
		}
		if c.missingVal >= len(layout) || !layout[c.missingVal].IsVarlena {
			t.Errorf("%s: attmissingval 槽位不是 varlena 列", c.name)
		}
		// 数组列 typalign 恒为 'd'。
		if layout[c.missingVal].AttAlign != "d" {
			t.Errorf("%s: attmissingval 槽对齐 = %q, want d", c.name, layout[c.missingVal].AttAlign)
		}
	}
}

// TestV143BuildRowFillsAttMissing：行内 natts 小于目录列数时，带 Missing
// 的尾列用快照默认值补齐；无 Missing 的尾列补 NULL（金仓旧语义）。
func TestV143BuildRowFillsAttMissing(t *testing.T) {
	tm := mkTestMeta()
	tm.Columns = append(tm.Columns,
		ColumnDef{Name: "c", TypeOID: 23, AttLen: 4, AttNum: 3, AttAlign: "i", AttByVal: true,
			Missing: []byte{7, 0, 0, 0}},
		ColumnDef{Name: "d", TypeOID: 23, AttLen: 4, AttNum: 4, AttAlign: "i", AttByVal: true},
	)
	// 行内只有前 2 列（natts=2，mkTuple 固定）：id int4 = 42；v = 'a'（1B 短头）。
	tu := mkTuple(100, 0, HEAP_XMIN_COMMITTED)
	binary.LittleEndian.PutUint32(tu.Raw[24:], 42)
	tu.Raw[28], tu.Raw[29] = 0x05, 'a'

	ri := &RowIter{PageSize: 8192, PGVersion: 17, TM: tm}
	row := ri.buildRow(tu, [2]int{0, 1})
	if row == nil {
		t.Fatal("活行应产出")
	}
	if len(row.Values) != 4 {
		t.Fatalf("values = %d 列, want 4", len(row.Values))
	}
	if row.Values[0] == nil || *row.Values[0] != "42" {
		t.Errorf("id = %v, want 42", row.Values[0])
	}
	if row.Values[1] == nil || *row.Values[1] != "a" {
		t.Errorf("v = %v, want a", row.Values[1])
	}
	if row.Values[2] == nil || *row.Values[2] != "7" {
		t.Errorf("atthasmissing 列应补默认值 7，实际 %v（旧实现输出 NULL）", row.Values[2])
	}
	if row.Values[3] != nil {
		t.Errorf("无 Missing 的尾列应为 NULL，实际 %v", row.Values[3])
	}
}

// TestV143BuildRowMissingNotAppliedInRow：行内已含该列（natts 覆盖）时，
// Missing 不得覆盖磁盘上的实际值。
func TestV143BuildRowMissingNotAppliedInRow(t *testing.T) {
	tm := mkTestMeta()
	tm.Columns[1].Missing = []byte{0x05, 'z'} // 仅验证不覆盖行内实际值
	tu := mkTuple(100, 0, HEAP_XMIN_COMMITTED)
	binary.LittleEndian.PutUint32(tu.Raw[24:], 42)
	tu.Raw[28], tu.Raw[29] = 0x05, 'a'

	ri := &RowIter{PageSize: 8192, PGVersion: 17, TM: tm}
	row := ri.buildRow(tu, [2]int{0, 1})
	if row == nil {
		t.Fatal("活行应产出")
	}
	if len(row.Values) < 2 || row.Values[1] == nil || *row.Values[1] != "a" {
		t.Fatalf("行内值应保持 'a'（不被 Missing 覆盖），实际 %v", row.Values)
	}
}

// TestV143ScanFallbackKeepsShortNattsRows：v1.4.3（五审 P2）。
// 回退线性扫描遇 natts < nExpected（ADD COLUMN 之前的旧行）不得跳过：
// admissionSane 本就允许 NAttrs<=expected，标准路径 buildRow 也会补
// atthasmissing 默认值；旧实现要求 natts==nExpected，旧行静默丢失。
func TestV143ScanFallbackKeepsShortNattsRows(t *testing.T) {
	for _, parallel := range []int{1, 2} {
		t.Run(string(rune('0'+parallel)), func(t *testing.T) {
			// natts=2 旧行：id=42, v='a'；目录 3 列，第 3 列有 Missing 默认值 7。
			page := buildAuditPage([][]byte{mkAuditTuple(100, 0, HEAP_XMIN_COMMITTED, 42, "a")})
			path := filepath.Join(t.TempDir(), "12345")
			if err := os.WriteFile(path, page, 0o600); err != nil {
				t.Fatal(err)
			}
			tm := mkTestMeta()
			tm.Columns = append(tm.Columns,
				ColumnDef{Name: "c", TypeOID: 23, AttLen: 4, AttNum: 3, AttAlign: "i", AttByVal: true,
					Missing: []byte{7, 0, 0, 0}},
			)
			ri := &RowIter{TM: tm, PageSize: 8192, PGVersion: 17, Path: path, Parallel: parallel}
			c := buildFmtCtx(ri.TM, fmtSQL, true, nil, "")
			var out []string
			emit := func(s string) bool { out = append(out, s); return true }
			if parallel > 1 {
				ri.streamScanParallel(c, emit)
			} else {
				ri.streamScanSerial(c, emit)
			}
			if len(out) != 1 {
				t.Fatalf("短 natts 旧行应经回退扫描导出，得 %d 行: %q", len(out), out)
			}
			want := `INSERT INTO "t"."t" ("id", "v", "c") VALUES (42, 'a', 7);`
			if out[0] != want {
				t.Fatalf("旧行导出值错误: got %q want %q", out[0], want)
			}
		})
	}
}
