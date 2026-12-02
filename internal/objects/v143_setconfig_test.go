// v1.4.3（四审 P1）：setconfig text[] 数组解析回归测试。
//
// Author: raysuen
package objects

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// mkTextArray 构造 text[] 的磁盘字节（4B varlena 头）。
func mkTextArray(elems []string, ndim, lbound int, elemType uint32, dataoff uint32) []byte {
	var body []byte
	for _, s := range elems {
		e := make([]byte, 4+len(s))
		binary.LittleEndian.PutUint32(e, uint32(len(e))<<2)
		copy(e[4:], s)
		body = append(body, e...)
	}
	payload := make([]byte, 20+len(body))
	binary.LittleEndian.PutUint32(payload[0:], uint32(int32(ndim)))
	binary.LittleEndian.PutUint32(payload[4:], dataoff)
	binary.LittleEndian.PutUint32(payload[8:], elemType)
	binary.LittleEndian.PutUint32(payload[12:], uint32(len(elems)))
	binary.LittleEndian.PutUint32(payload[16:], uint32(int32(lbound)))
	copy(payload[20:], body)
	raw := make([]byte, 4+len(payload))
	binary.LittleEndian.PutUint32(raw[0:], uint32(len(raw))<<2)
	copy(raw[4:], payload)
	return raw
}

func TestV143DecodeGUCArray(t *testing.T) {
	// ALTER ROLE ... SET work_mem = '64MB' 的真实形态：{"work_mem","64MB"}
	raw := mkTextArray([]string{"work_mem", "64MB"}, 1, 1, 25, 0)
	got, err := decodeGUCArray(raw)
	if err != nil {
		t.Fatalf("合法 setconfig 解析失败: %v（旧实现元素起点少 4 字节，全部跳过）", err)
	}
	if len(got) != 2 || got[0] != "work_mem" || got[1] != "64MB" {
		t.Fatalf("setconfig = %v, want [work_mem 64MB]", got)
	}

	// 空数组（ndim=0，仅 12 字节头）
	empty := make([]byte, 4+12)
	binary.LittleEndian.PutUint32(empty[0:], uint32(len(empty))<<2)
	if got, err := decodeGUCArray(empty); err != nil || len(got) != 0 {
		t.Fatalf("空数组 = %v, %v", got, err)
	}

	// 非法形态：含 NULL 位图（dataoffset!=0）、元素类型非 text、下界非 1
	if _, err := decodeGUCArray(mkTextArray([]string{"a"}, 1, 1, 25, 25)); err == nil {
		t.Error("含 NULL 位图的数组应拒绝")
	}
	if _, err := decodeGUCArray(mkTextArray([]string{"a"}, 1, 1, 23, 0)); err == nil {
		t.Error("非 text 元素类型应拒绝")
	}
	if _, err := decodeGUCArray(mkTextArray([]string{"a"}, 1, 0, 25, 0)); err == nil {
		t.Error("下界非 1 应拒绝")
	}

	// 元素区截断（声明 2 个元素但只保留 1 个）必须报错而非静默少值
	trunc := mkTextArray([]string{"a", "b"}, 1, 1, 25, 0)
	trunc = trunc[:len(trunc)-6]
	if _, err := decodeGUCArray(trunc); err == nil {
		t.Error("元素区截断应报错")
	}
}

// TestV144DecodeGUCArrayAligned：4B 头长元素（>126B）按 typalign='i'(4) 对齐填充。
//
// v1.4.4（八审 P2·Docker 实库）：ALTER ROLE bob SET application_name='<130字符>' +
// work_mem='64MB'，首元素 4B 头总长非 4 倍数，真实 PG 在下一元素前填充对齐字节。
// 旧实现 pos+=size 漏对齐 → 读到填充 0x00 当 4B 头 → "第 1 个元素越界" 整条 GUC 丢失。
func TestV144DecodeGUCArrayAligned(t *testing.T) {
	long := strings.Repeat("s", 130)
	elems := []string{"application_name=" + long, "work_mem=" + strings.Repeat("m", 120)}
	raw := mkTextArrayPadded(elems)
	got, err := decodeGUCArray(raw)
	if err != nil {
		t.Fatalf("对齐填充的长 GUC 数组解析失败: %v（旧实现漏 typalign 对齐）", err)
	}
	if len(got) != 2 || got[0] != elems[0] || got[1] != elems[1] {
		t.Fatalf("GUC 解析错位: got %v", got)
	}
}

// mkTextArrayPadded：构造真实 PG 布局的 text[]——每个 4B 头元素起点按 4 对齐填充。
func mkTextArrayPadded(elems []string) []byte {
	var body []byte
	for _, s := range elems {
		for len(body)%4 != 0 {
			body = append(body, 0)
		}
		e := make([]byte, 4+len(s))
		binary.LittleEndian.PutUint32(e, uint32(len(e))<<2)
		copy(e[4:], s)
		body = append(body, e...)
	}
	payload := make([]byte, 20+len(body))
	binary.LittleEndian.PutUint32(payload[0:], 1)
	binary.LittleEndian.PutUint32(payload[4:], 0)
	binary.LittleEndian.PutUint32(payload[8:], 25)
	binary.LittleEndian.PutUint32(payload[12:], uint32(len(elems)))
	binary.LittleEndian.PutUint32(payload[16:], 1)
	copy(payload[20:], body)
	raw := make([]byte, 4+len(payload))
	binary.LittleEndian.PutUint32(raw[0:], uint32(len(raw))<<2)
	copy(raw[4:], payload)
	return raw
}

// TestV143RoleSettingsReadFromGlobal：pg_db_role_setting 是共享目录，物理文件在
// global/ 下（PG18 实库 pg_class.relfilenode=0，文件名仍为 2964）。旧实现只扫
// base/<oid>，导致 ALTER ROLE/DATABASE ... SET 全部丢失。
func TestV143RoleSettingsReadFromGlobal(t *testing.T) {
	root := t.TempDir()
	dbDir := filepath.Join(root, "base", "16384")
	globalDir := filepath.Join(root, "global")
	for _, dir := range []string{dbDir, globalDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tuple := func(setdb, setrole uint32, arr []byte) []byte {
		raw := make([]byte, 24+4+4+len(arr))
		binary.LittleEndian.PutUint32(raw[0:], 100) // xmin
		binary.LittleEndian.PutUint16(raw[18:], 3)  // natts
		raw[22] = 24                                // t_hoff
		binary.LittleEndian.PutUint32(raw[24:], setdb)
		binary.LittleEndian.PutUint32(raw[28:], setrole)
		copy(raw[32:], arr)
		return raw
	}
	page := reviewLargeObjectHeapPage([][]byte{
		tuple(0, 10, mkTextArray([]string{"work_mem=64MB"}, 1, 1, 25, 0)),
		tuple(16384, 0, mkTextArray([]string{`search_path="public, pg_catalog"`}, 1, 1, 25, 0)),
	})
	if err := os.WriteFile(filepath.Join(globalDir, "2964"), page, 0o644); err != nil {
		t.Fatal(err)
	}
	rs := &RoleSet{}
	if err := loadRoleDatabaseSettings(rs, dbDir, root, 18, false, 8192); err != nil {
		t.Fatalf("global/2964 应被读取: %v", err)
	}
	if len(rs.Settings) != 2 {
		t.Fatalf("settings = %+v, want 2 行", rs.Settings)
	}
	if s := rs.Settings[0]; s.SetDatabase != 0 || s.SetRole != 10 || len(s.Settings) != 1 || s.Settings[0] != "work_mem=64MB" {
		t.Fatalf("角色级 GUC 解析错误: %+v", s)
	}
	if s := rs.Settings[1]; s.SetDatabase != 16384 || s.SetRole != 0 || len(s.Settings) != 1 || s.Settings[0] != `search_path="public, pg_catalog"` {
		t.Fatalf("库级 GUC 解析错误: %+v", s)
	}
}
