// 自定义 range/multirange 目录读取（v1.4.4 十审 P2）。
//
// pg_range（relfilenode 3541，金仓 sys_range）记录每个 range 类型的子类型
// （rngsubtype）与 PG14+ 自动生成的 multirange（rngmultitypid）。此前全库无
// pg_range 扫描，rangeSubtypes 仅硬编码 6 个内置 range，CREATE TYPE AS RANGE
// 列整列退化 \x hex，range_in/multirange_in 回灌必失败。
//
// 布局经 engine.NamedTableLayout 从 pg_attribute 实时读取（版本/金仓感知），
// 无需硬编码列偏移；rngmultitypid 在 PG12/13 不存在，FU32 缺列返回 0。
//
// Author: raysuen
package catalog

import (
	"pg2sql/internal/datatype"
	"pg2sql/internal/engine"
)

const PG_RANGE_RELFILE = 3541

// buildRangeDefs 读 pg_range 构建 rangeOID → RangeDef 映射（数据解码与 DDL 共用）。
func buildRangeDefs(dbDir string, version int, isKB bool) map[uint32]datatype.RangeDef {
	m := map[uint32]datatype.RangeDef{}
	p := engine.DetectSysFile(dbDir, PG_RANGE_RELFILE, map[string]bool{"pg_range": true, "sys_range": true}, 0)
	if p == "" {
		return m
	}
	cols := engine.NamedTableLayout(dbDir, PG_RANGE_RELFILE, version, isKB)
	if len(cols) == 0 {
		return m
	}
	for tup := range engine.IterSysTuples(p, version, isKB) {
		if !tup.IsLive() {
			continue
		}
		f, _ := engine.ParseNamedTuple(tup, cols, false, false)
		if len(f) == 0 {
			continue
		}
		rngtypid := engine.FU32(f, "rngtypid")
		rngsubtype := engine.FU32(f, "rngsubtype")
		if rngtypid == 0 || rngsubtype == 0 {
			continue
		}
		m[rngtypid] = datatype.RangeDef{
			Subtype:    rngsubtype,
			MultitypID: engine.FU32(f, "rngmultitypid"),
			Collation:  engine.FU32(f, "rngcollation"),
			Subopc:     engine.FU32(f, "rngsubopc"),
			Canonical:  engine.FU32(f, "rngcanonical"),
			Subdiff:    engine.FU32(f, "rngsubdiff"),
		}
	}
	return m
}
