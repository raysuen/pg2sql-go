// pg2sql heapfile 层：堆文件页遍历、元组提取、字段提取、TOAST 重组、行/SQL/CSV 生成
// 对应 Python 版 pg2sql/{page.py, tuple.py, heapfile.py, toast.py}，语义等价翻译
// Author: raysuen
package engine

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"pg2sql/internal/datatype"
	"pg2sql/internal/logx"
	"pg2sql/internal/util"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// PageDecryptor：TDE 页解密器接口（v1.0.39）。
// 免费版编译（无 -tags tde）时不包含 tde 包，用接口解耦；TDE 版由 *tde.Decryptor 实现。
type PageDecryptor interface {
	Init() error
	DecryptPage(b []byte) ([]byte, error)
}

// ---------- 常量 ----------
const (
	PG_PAGE_VERSION = 4
	KB_PAGE_VERSION = 5
	// v1.2.24：金仓 V9R2（V009R002C016 实测）页版本升到 6，页尾 pd_special
	// 从 pageSize 变为 pageSize-16（页尾预留 16B，页内数据区相应收窄）。
	// 页头字段相对 PSV 偏移与版本 5 完全一致（lower@psv-6 / upper@psv-4 /
	// special@psv-2 / psv@psv），仅版本字节与 special 值不同。
	KB_PAGE_VERSION_V2 = 6
	PAGE_SIZE          = 8192
	PAGE_HEADER_SIZE   = 24
	ITEMID_NORMAL      = 1
	KB_EXTERNAL_SIZE   = datatype.KB_EXTERNAL_SIZE

	HEAP_TUPLE_HEADER_SIZE = 23
	HEAP_HASNULL           = datatype.HEAP_HASNULL
	HEAP_HASVARWIDTH       = 0x0002
	HEAP_HASEXTERNAL       = 0x0004
	HEAP_HASOID            = 0x0008
	HEAP_XMAX_LOCK_ONLY    = 0x0080
	HEAP_XMIN_COMMITTED    = 0x0100
	HEAP_XMIN_INVALID      = 0x0200
	HEAP_XMIN_FROZEN       = 0x0300
	HEAP_XMAX_COMMITTED    = 0x0400
	HEAP_XMAX_INVALID      = 0x0800
	HEAP_XMAX_IS_MULTI     = 0x1000
	// v1.2.28（审计 #1）：HEAP_KEYS_UPDATED 与 HEAP_HOT_UPDATED 是 t_infomask2
	// 的位，其余是 t_infomask 的位；二者不可混测。
	HEAP_KEYS_UPDATED = 0x2000
	HEAP_HOT_UPDATED  = 0x4000
	HEAP_NATTS_MASK   = datatype.HEAP_NATTS_MASK
)

var knownPageSizes = []uint16{8192, 16384, 32768}

// readFullPage：整页读取（v1.0.63 C-4）。
// 旧实现在串行路径用 `n, err := f.Read(buf); if err != nil || n < PageSize { break }`
// —— 把短读当成 EOF 静默结束扫描（NFS/CIFS 取证挂载、被截断的文件都会触发），
// 而并行路径用 ReadAt（短读必带 err）→ 同一文件 --parallel 1 与 4 行数可能不同。
// io.ReadFull 只在真正的 EOF 返回 io.EOF，短读返回 ErrUnexpectedEOF 并告警。
func readFullPage(f *os.File, buf []byte) (int, error) {
	n, err := io.ReadFull(f, buf)
	if err == io.ErrUnexpectedEOF && n > 0 && !ZeroPage(buf[:n]) {
		logx.Logf("警告: 短读（期望 %d 字节，实读 %d）—— 检测到非零残页，未将该页当完整页扫描", len(buf), n)
	}
	return n, err
}

// ---------- 页大小探测 ----------
func detectPageSize(raw []byte) int {
	if len(raw) < 130 {
		return 0
	}
	for off := 8; off < 128; off += 2 {
		psv := datatype.U16(raw, off)
		version := psv & 0xFF
		size := psv & 0xFF00
		// v1.2.24：金仓 V9R2 页版本 6（页尾 special=pageSize-16）
		if version != PG_PAGE_VERSION && version != KB_PAGE_VERSION && version != KB_PAGE_VERSION_V2 {
			continue
		}
		ok := false
		for _, s := range knownPageSizes {
			if size == s {
				ok = true
				break
			}
		}
		if !ok || off < 6 {
			continue
		}
		lower := datatype.U16(raw, off-6)
		upper := datatype.U16(raw, off-4)
		special := datatype.U16(raw, off-2)
		// v1.2.28 修复（审计 #18）：页头 24B 含 pd_prune_xid(20-23)，下界应为
		// (off+6+3)&^3（与 TryAutoLayout 的 v1.0.60 P1-9 修复同口径）。旧
		// (off+2+3)&^3 只算到 20，会放行 lower∈[20,24) 的伪页头，存在把非页
		// 数据误判为该页大小的低概率风险。
		headerEnd := (off + 6 + 3) &^ 3
		if headerEnd <= int(lower) && int(lower) <= int(upper) && int(upper) <= int(special) && int(special) <= int(size) {
			return int(size)
		}
	}
	return 0
}

// ---------- 页布局 ----------
type PageLayout struct {
	PsvOffset int
	HeaderEnd int
	PageSize  int
	Version   uint16
	Lower     uint16
	Upper     uint16
	Special   uint16
}

func TryStandardLayout(raw []byte, pageSize int) *PageLayout {
	if len(raw) < 24 {
		return nil
	}
	psv := datatype.U16(raw, 18)
	if psv&0xFF != PG_PAGE_VERSION || int(psv&0xFF00) != pageSize {
		return nil
	}
	lower, upper, special := datatype.U16(raw, 12), datatype.U16(raw, 14), datatype.U16(raw, 16)
	if !(24 <= int(lower) && int(lower) <= int(upper) && int(upper) <= int(special) && int(special) <= pageSize) {
		return nil
	}
	return &PageLayout{18, 24, pageSize, psv & 0xFF, lower, upper, special}
}

func TryAutoLayout(raw []byte, pageSize int) *PageLayout {
	// v1.0.56 修复（P3-G7）：旧版只检查 len>=8，但扫描循环读 datatype.U16(raw,off) 至
	// off<64——8~65 字节的截断/损坏文件会越界 panic（IterSysTuples/MaxRowNatts
	// 对小文件整文件传入本函数，无前置长度兜底）。防御下限提到 66。
	if len(raw) < 66 {
		return nil
	}
	for off := 8; off < 64; off += 2 {
		psv := datatype.U16(raw, off)
		version := psv & 0xFF
		// v1.2.24：金仓 V9R2 页版本 6（页尾 special=pageSize-16，其余同版本 5）
		if version != PG_PAGE_VERSION && version != KB_PAGE_VERSION && version != KB_PAGE_VERSION_V2 {
			continue
		}
		if int(psv&0xFF00) != pageSize {
			continue
		}
		lower, upper, special := datatype.U16(raw, off-6), datatype.U16(raw, off-4), datatype.U16(raw, off-2)
		// v1.0.60 修复（P1-9）：页头 24B 含 pd_prune_xid(20–23)，旧算法
		// (off+2+3)&^3 只算到 20 → ItemId 数组从 prune_xid 起算，伪 ItemId[0]
		// 使全部 CTID 页内偏移 +1，且 prune_xid 值恰好像 ItemId 时会多出一条垃圾行。
		// 金仓页版本=5、TryStandardLayout 只认 4 → 金仓所有堆页都走本函数，必中。
		headerEnd := (off + 6 + 3) &^ 3
		if headerEnd <= int(lower) && int(lower) <= int(upper) && int(upper) <= int(special) && int(special) <= pageSize {
			return &PageLayout{off, headerEnd, pageSize, version, lower, upper, special}
		}
	}
	return nil
}

// ---------- 元组 ----------
type HeapTuple struct {
	Raw       []byte
	TXmin     uint32
	TXmax     uint32
	TInfomask uint16
	// v1.2.28 修复（审计 #1）：t_infomask2 原值必须保留——HEAP_KEYS_UPDATED(0x2000)
	// 是 t_infomask2 的位（PG t_infomask2 只有 HEAP_NATTS_MASK/HEAP_KEYS_UPDATED/
	// HEAP_HOT_UPDATED 三个定义），t_infomask 里 0x2000 无定义。此前 multixact
	// 删行判定拿 t_infomask 测 0x2000 恒假，"FOR KEY SHARE 锁 + 另一事务 DELETE"
	// 产生的 multixact 删行被静默当活行导出。
	TInfomask2 uint16
	THoff      int
	NAttrs     int
	PgVersion  int
	// v1.2.22：t_ctid（自身位置，或已被更新时指向新版本的位置）与物理自身位置。
	// 用途：识别堆页里的"旧版本元组"。系统目录在**建表时会二次 UPDATE**
	// （先插 reltoastrelid=0 的初始行，CreateToastTable 后再 UPDATE 补值），
	// 旧版本仍留在页里；旧实现"物理序第一个胜出"取到初始行 → ToastRelID=0 →
	// 该表 TOAST 静默丢失（外置列全 NULL），ANALYZE 后才碰巧恢复。
	CTID    uint64 // t_ctid：block<<16 | offnum
	SelfTID uint64 // 迭代器回填的物理位置（同编码）；0 = 未回填
}

// PackTID：把 (block, offnum) 编码成可比较的 uint64（与 CTID/SelfTID 同口径）。
func PackTID(block uint32, off uint16) uint64 { return uint64(block)<<16 | uint64(off) }

// IsSelfCTID：t_ctid 指向自身 ⇒ 该元组是更新链的链尾（当前版本）。
// SelfTID 未回填（0）时返回 true —— 调用方未提供物理位置时保持旧行为，不误杀。
func (t *HeapTuple) IsSelfCTID() bool {
	if t == nil || t.SelfTID == 0 {
		return true
	}
	return t.CTID == t.SelfTID
}

func ParseTuple(raw []byte, pgVersion int) *HeapTuple {
	if len(raw) < HEAP_TUPLE_HEADER_SIZE {
		return nil
	}
	infomask2 := datatype.U16(raw, 18)
	infomask := datatype.U16(raw, 20)
	// v1.2.22：t_ctid @12 —— ItemPointerData{ BlockIdData{bi_hi,bi_lo}, ip_posid }，
	// block = bi_hi<<16 | bi_lo（BlockIdGetBlockNumber 同口径）。
	ctidBlock := uint32(datatype.U16(raw, 12))<<16 | uint32(datatype.U16(raw, 14))
	ctidOff := datatype.U16(raw, 16)
	t := &HeapTuple{
		Raw:        raw,
		TXmin:      datatype.U32(raw, 0),
		TXmax:      datatype.U32(raw, 4),
		TInfomask:  infomask,
		TInfomask2: infomask2,
		THoff:      int(raw[22]),
		NAttrs:     int(infomask2 & datatype.HEAP_NATTS_MASK),
		PgVersion:  pgVersion,
		CTID:       PackTID(ctidBlock, ctidOff),
	}
	return t
}

func (t *HeapTuple) headerConsistent() bool {
	if t.THoff < 24 || t.THoff > 256 {
		return false
	}
	bitmapLen := 0
	if t.TInfomask&datatype.HEAP_HASNULL != 0 {
		bitmapLen = (t.NAttrs + 7) / 8
	}
	oidLen := 0
	if t.PgVersion < 12 && t.TInfomask&HEAP_HASOID != 0 {
		oidLen = 4
	}
	expected := (HEAP_TUPLE_HEADER_SIZE + bitmapLen + oidLen + 7) &^ 7
	return expected == t.THoff
}

// admissionSane 是标准 ItemId 扫描的最小元组准入检查。expected 为目录中的属性
// 数（含虚拟生成列）；小于目录列数保留 ALTER/DROP 旧布局的兼容性，
// 但超过目录或目录非零时的零属性元组必须拒绝。
func (t *HeapTuple) admissionSane(expected int) bool {
	if t == nil || t.THoff > len(t.Raw) {
		return false
	}
	if expected < 0 {
		return TupleSane(t.Raw, -1)
	}
	// TupleSane 保留既有实现的 t_hoff 尾部对齐容差；目录已知时再收紧 natts
	// 上界，避免错误列数混入，同时允许 ALTER 前的较短物理布局。
	return t.NAttrs <= expected && TupleSane(t.Raw, expected)
}

// ---------- v1.2.0：可见性判定的 CLOG 兜底 ----------

// hintXminKnown：xmin 的 hint bit 是否已给出确定结论（COMMITTED 或 INVALID）
func (t *HeapTuple) hintXminKnown() bool {
	im := t.TInfomask
	if im&HEAP_XMIN_FROZEN == HEAP_XMIN_FROZEN {
		return true
	}
	return im&(HEAP_XMIN_INVALID|HEAP_XMIN_COMMITTED) != 0
}

// hintXmaxKnown：xmax 的 hint bit 是否已给出确定结论。
//
// HEAP_XMAX_IS_MULTI 只说明 xmax 是 multixact，不能单独证明行已删除：成员可能全是锁，
// 也可能包含已回滚的 updater。只有 LOCK_ONLY（纯锁）或其它确定性 hint 才能在这里
// 定局；其余 multixact 必须解析 pg_multixact/sys_multixact，解析失败时按不确定处理。
func (t *HeapTuple) hintXmaxKnown() bool {
	im := t.TInfomask
	if t.TXmax == 0 {
		return true
	}
	if im&(HEAP_XMAX_INVALID|HEAP_XMAX_LOCK_ONLY) != 0 {
		return true
	}
	// IS_MULTI 的成员可能包含已回滚 updater 或纯锁成员；即使同时残留
	// XMAX_COMMITTED，也不能代替 multixact 成员解析。保持与 judgeXmax 的
	// 不确定性披露一致，避免 HintMissing 漏报。
	if im&HEAP_XMAX_IS_MULTI != 0 {
		return false
	}
	return im&HEAP_XMAX_COMMITTED != 0
}

// HintMissing：该元组的可见性判定是否依赖了「缺失的 hint bit」或未能解析的
// multixact 成员。hint 缺失意味着结论来自启发式/CLOG 复核，在崩溃恢复或物理
// 拷贝场景可能不准；统计占比超阈值时提示用户加 --clog。
func (t *HeapTuple) HintMissing() bool {
	return !t.hintXminKnown() || !t.hintXmaxKnown()
}

// clogXminAlive：用 CLOG 复核 xmin。返回 (是否为活, 是否可判)。
// 不可判（IN_PROGRESS / 段缺失）时返回 (true, false) —— 宁可多导不丢行。
func (t *HeapTuple) clogXminAlive(c *ClogReader) (bool, bool) {
	switch c.Status(t.TXmin) {
	case ClogCommitted, ClogSubCommitted:
		return true, true
	case ClogAborted:
		return false, true
	default:
		return true, false // IN_PROGRESS / 不可判 → 按活，交给上层告警
	}
}

func (t *HeapTuple) isInsertAborted() bool {
	if t.TInfomask&HEAP_XMIN_FROZEN == HEAP_XMIN_FROZEN {
		return false
	}
	return t.TInfomask&HEAP_XMIN_INVALID != 0 && t.TInfomask&HEAP_XMIN_COMMITTED == 0
}

func (t *HeapTuple) IsDeleted() bool {
	d, _ := t.IsDeletedCLog(nil)
	return d
}

// xmaxVerdict：xmax 的三态判定结果（v1.2.1 引入）
type xmaxVerdict int

const (
	xmaxAlive     xmaxVerdict = iota // 行可见（未删 / 删除已回滚 / 仅加锁）
	xmaxDeleted                      // 行不可见（被已提交事务删除）
	xmaxUncertain                    // hint 缺失且无 CLOG 可判 —— 需要上层抉择
)

// judgeXmax：只看 xmax，给出三态判定。c 可为 nil。
//
// v1.2.1 重写要点：旧实现在「hint 缺失」时直接 return TXmax != 0（判死），
// 而 DELETE + ROLLBACK 后 PG 并不会清理 xmax，元组长这样：
//
//	xmin=已提交  xmax=<回滚的删除事务>  t_infomask=0x0102（无任何 XMAX 位）
//
// 这是误删/重试/脚本回滚的常见产物，旧逻辑会把整表判成"全已删除"，
// --sql 导出 0 行（实测 100 行表 → 0 行，静默丢光）。现在改为返回
// xmaxUncertain，由调用方按场景决定（主导出按活，审计模式可放宽）。
func (t *HeapTuple) judgeXmax(c *ClogReader) xmaxVerdict {
	if t.TInfomask&HEAP_XMAX_INVALID != 0 {
		return xmaxAlive
	}
	if t.TInfomask&HEAP_XMAX_LOCK_ONLY != 0 {
		return xmaxAlive
	}
	// v1.0.56 修复（P1-G1）；v1.2.28 修正位域（审计 #1）；v1.2.29 再修正（审计残留
	// P1）：PG 的 GetMultiXActIdHintBits（heapam.c:7591）对 NoKeyUpdate 成员只置
	// has_update（清除 LOCK_ONLY），不置 KEYS_UPDATED（仅 Update/ForUpdate 才置）；
	// 纯锁 multi 才置 LOCK_ONLY。由此可知「IS_MULTI 置位且 LOCK_ONLY 未置」通常含
	// updater，但 updater 可能已回滚，IS_MULTI 本身并不能证明行已删除。必须解析
	// multixact 成员并查 CLOG；解析失败时只能返回不确定，不能确定判删。
	// v1.3.0（五审项4）彻底方案：解析 pg_multixact/sys_multixact 的 offsets+members
	// 找到 updater 成员（status > ForUpdate，见 multixact.go 布局说明），再查其
	// CLOG 状态定局——与 heapam_visibility.c HeapTupleSatisfiesMVCC 的 multi 分支
	// （PG12 源码 1085-1112 行）逐条对齐：
	//	纯锁（无 updater）        → xmaxAlive
	//	updater 已提交            → xmaxDeleted
	//	updater 已回滚            → xmaxAlive
	//	updater IN_PROGRESS/不可判 → xmaxUncertain（主导出按活、审计按死行候选，
	//	                             与既有 uncertain 语义一致）
	// v1.4.2 修复（审计 P1-6）：multixact 目录/段文件缺失或 offsets 不完整时
	// 成员不可解析，无法判断 updater 是否提交/回滚。旧实现直接 return xmaxDeleted
	// 并包装成 certain=true，默认导出会静默过滤该元组（原行可能仍可见）。
	// 现改为 xmaxUncertain：主导出按活行保留、审计模式列为候选，并在报告中披露。
	if t.TInfomask&HEAP_XMAX_IS_MULTI != 0 {
		if c != nil && c.Available() && c.MX() != nil && c.MX().Available() {
			if updXid, found, det := c.MX().UpdateXid(t.TXmax); det {
				if !found {
					return xmaxAlive // 纯锁 multi：行可见
				}
				switch c.Status(updXid) {
				case ClogCommitted, ClogSubCommitted:
					atomic.AddInt64(&c.MX().UpdCommitted, 1)
					return xmaxDeleted
				case ClogAborted:
					atomic.AddInt64(&c.MX().UpdAborted, 1)
					return xmaxAlive
				default:
					atomic.AddInt64(&c.MX().UpdUnknown, 1)
					return xmaxUncertain
				}
			}
		}
		// v1.4.2（审计 P1-6）：不可解析 → 不确定，不得声称"确定删除"。
		return xmaxUncertain
	}
	if t.TInfomask&HEAP_XMAX_COMMITTED != 0 {
		return xmaxDeleted
	}
	if t.TXmax == 0 {
		return xmaxAlive
	}
	// 到这里说明 xmax 有值但 hint 位没写 —— 查 CLOG 定论
	if c != nil && c.Available() {
		switch c.Status(t.TXmax) {
		case ClogCommitted, ClogSubCommitted:
			return xmaxDeleted
		case ClogAborted:
			return xmaxAlive // 删除已回滚，行仍然活着
		}
		// IN_PROGRESS / 段缺失：不可判（CLOG 延迟落盘的正常现象）
	}
	return xmaxUncertain
}

// IsDeletedCLog：删除判定，返回 (是否被删除, 结论是否确定)。c 可为 nil。
//
// deleted=true + certain=false 表示「hint 缺失、无 CLOG 可判，按启发式猜的」，
// 调用方据此决定这条记录算不算死行、要不要计入不确定数。
func (t *HeapTuple) IsDeletedCLog(c *ClogReader) (deleted bool, certain bool) {
	if t.isInsertAborted() {
		return false, true
	}
	// v1.4.6（十二审 P1-1）：与 IsLiveCLog 同款 CLOG xmin 复核。插入事务已回滚的
	// 元组物理上不存在，但 xmax hint 缺失时 judgeXmax 返回 uncertain，本函数按
	// 「疑似已删」返回 (true,false)，buildRow 的「非活且非删」回滚残留跳过分支
	// 不会命中——幽灵行（插入已回滚）会被当成疑似删除行导出。先复核 xmin。
	if c != nil && c.Available() && !t.hintXminKnown() {
		if alive, ok := t.clogXminAlive(c); ok && !alive {
			return false, true
		}
	}
	switch t.judgeXmax(c) {
	case xmaxDeleted:
		return true, true
	case xmaxAlive:
		return false, true
	default:
		// 不确定：沿用「xmax 非 0 即疑似已删」的宽口径，但标记为不确定
		return true, false
	}
}

// IsLive：不带 CLOG 的存活判定。
//
// v1.2.1 起等价于「主导出路径」语义 —— hint 缺失时按活行处理，不再
// 因为 xmax 有值就判死（B19：DELETE+ROLLBACK 后整表导出 0 行）。
// 系统目录 / TOAST / 大对象等辅助路径全部走这里，统一享受该修正。
func (t *HeapTuple) IsLive() bool {
	return t.IsLiveCLog(nil, false)
}

// IsLiveCLog：存活判定。c 可为 nil；auditMode=true 表示处于 --deleted /
// --only-deleted 审计场景。
//
// v1.2.1 行为变更（B19 修复）：hint 缺失且无 CLOG 可判时——
//   - 主导出路径（auditMode=false）：按**活行**处理，宁可多导不丢行；
//   - 审计路径（auditMode=true）：沿用旧的「xmax 非 0 即疑似已删」宽口径，
//     让 --only-deleted 能列出所有"可能是死行"的候选供人工核对。
//
// 旧实现不分场景一律判死，导致 DELETE+ROLLBACK 后整表导出 0 行。
func (t *HeapTuple) IsLiveCLog(c *ClogReader, auditMode bool) bool {
	if t.isInsertAborted() {
		return false
	}
	// ---- xmin 阶段：插入事务回滚则元组根本不存在 ----
	if c != nil && c.Available() && !t.hintXminKnown() {
		if alive, ok := t.clogXminAlive(c); ok && !alive {
			return false
		}
	}
	// ---- xmax 阶段 ----
	switch t.judgeXmax(c) {
	case xmaxDeleted:
		return false
	case xmaxAlive:
		return true
	default:
		// 不可判：审计模式保守算"死行候选"，主导出按活行保数据完整
		return !auditMode
	}
}

// GetNulls：PG12+ bit 置 1 = 非空，清 0 = NULL；PG<=11 相反
func (t *HeapTuple) GetNulls() []bool {
	n := t.NAttrs
	res := make([]bool, n)
	if t.TInfomask&datatype.HEAP_HASNULL == 0 {
		return res
	}
	bitmapLen := (n + 7) / 8
	if HEAP_TUPLE_HEADER_SIZE+bitmapLen > len(t.Raw) {
		return res
	}
	bitmap := t.Raw[HEAP_TUPLE_HEADER_SIZE : HEAP_TUPLE_HEADER_SIZE+bitmapLen]
	for i := 0; i < n; i++ {
		bit := bitmap[i/8]&(1<<(i%8)) != 0
		// v1.0.65 修复（F9）：t_bits 语义全版本一致——置位 = 非空
		//（htup_details.h："All bits are 1 when there are no NULLs"；heap_fill_tuple
		// 仅对非空属性置位，PG12 前后无差异）。旧实现按 PgVersion<12 取反，
		// 会把非空属性判成 NULL → 密码/VALID UNTIL 等属性静默丢失。
		res[i] = !bit
	}
	return res
}

// ---------- 列布局 ----------
type ColumnDef struct {
	Name       string
	TypeOID    uint32
	AttLen     int
	AttNum     int
	TypMod     int
	NotNull    bool
	Dropped    bool
	AttAlign   string
	AttByVal   bool
	AttStorage string
	// AttGenerated：''=普通列；'s'=存储生成列（PG12+）。生成列的 adbin 语义是
	// 生成表达式而非 DEFAULT，导出 DDL 时必须跳过（v1.0.51）。
	AttGenerated string
	// v1.0.63（B-8）：attidentity（'a'=GENERATED ALWAYS / 'd'=BY DEFAULT）与
	// attcollation（排序规则 OID；0/默认 OID=不输出 COLLATE）
	Identity  string
	Collation uint32
	// v1.4.0（六审 N4）：已解析的排序规则限定名（`"ns"."name"`）。正常路径留空
	//（走 CollationOID→CollationSQL 目录查询）；--catalog-json 往返时 DbDir 为空、
	// 目录不可查，靠 meta.json 持久化的该字段保真 COLLATE。
	CollationName string
	// Missing：PG11+ 快速默认值（pg_attribute.attmissingval 解出的元素 datum）。
	// `ADD COLUMN ... DEFAULT` 后旧行 natts 小于目录列数，该列在旧行中的值恒为
	// Missing（配合 NOT NULL 也不违规）；nil=无（金仓或未用过该机制）。
	Missing []byte
	TXmin   uint32
}

type TableMeta struct {
	OID         uint32
	Schema      string
	RelName     string
	RelFileNode uint32
	ToastRelID  uint32
	// ToastRelFile 为 toast 表的 relfilenode。reltoastrelid 存的是 OID，
	// TRUNCATE/重建过的表 relfilenode != OID，磁盘文件名按 relfilenode 命名，
	// 直接拿 OID 拼路径会指向旧文件/空文件导致外联字段全部 NULL（v1.0.21 修复）。
	ToastRelFile uint32
	// TableSpace 为 pg_class.reltablespace：0=默认表空间（base/<dboid>/），非 0=pg_tblspc/<oid>（v1.0.34）。
	// ToastTableSpace 为 toast 表自身所在表空间（PG 中 toast 与主表同表空间，独立解析更严谨）。
	TableSpace      uint32
	ToastTableSpace uint32
	IsKB            bool
	RelKind         string
	// Persistence：pg_class.relpersistence（'p' 永久 / 'u' UNLOGGED / 't' 临时）
	// v1.0.63（B-8）：UNLOGGED 表此前按普通表输出，回灌后多出 WAL 开销/语义不符
	Persistence string
	Columns     []ColumnDef
	RoleMap     map[uint32]string
	TypeNames   map[uint32]string
	HasToast    bool
	PrimaryKey  []string
	// ChildOIDs 为分区/继承直接子表 OID 列表（pg_inherits.inhparent → inhrelid，v1.0.36）。
	// 仅收录本库内真实表对象（过滤索引继承）；声明式分区父表（relkind='p'）用它展开子分区。
	ChildOIDs []uint32
	// v1.0.52 表级编码覆盖：表数据文件三态探测命中且与库级判定不一致时设置
	// （"utf8"/"gbk"）；空 = 用库级基线。见 refineTableEncoding。
	EncOverride string
	// v1.0.52 分区元数据（见 partition.go）：
	PartStrat      byte     // 'r'/'l'/'h'（pg_partitioned_table.partstrat）；0=非分区父表
	PartKeyCols    []int    // 分区键列号（pg_partitioned_table.partattrs；含 0=表达式键）
	PartBound      string   // 子表绑定子句（relpartbound 反解）："FOR VALUES ..." / "DEFAULT"
	PartBoundFail  bool     // relpartbound 存在但反解失败 → 回退普通表 + 人工提示
	PartParent     uint32   // 子表父表 OID（pg_inherits 反查；0=非分区子表）
	PartParentQual string   // 父表限定名 schema.name（构建期解析；空=解析失败回退普通表）
	PartExprs      []string // 表达式分区键反解（partexprs，与 PartKeyCols 中 0 位对应）
	// v1.0.53 完整性自证：pg_class 统计量（上次 VACUUM/ANALYZE 的快照），
	// 与实测行数/页数对照，用于发现"静默少导"（-1=从未分析）。
	RelTuples float32
	RelPages  int32
	// RelNatts：pg_class.relnatts（表当前最大有效 attnum）。>0 表示 catalog 已按
	// 权威 relnatts 过滤幽灵列（见 catalog.ScanDynamic）；此时 export 不得再按数据行
	// 最大 natts 截断——ADD COLUMN 可空尾列（无默认、旧行不重写）的行内 natts 天然
	// 小于目录列数，按行截断会误删真实列（v1.4.4 八审 P1·Docker 实库）。
	// 0=未取到 relnatts（金仓 sys_class 读取失败等），export 保留数据行截断兜底。
	RelNatts int
	// v1.0.53：pg_class.relisshared —— 共享目录（pg_database/pg_authid 等）数据文件在
	// <PGDATA>/global/ 而非 base/<dboid>/，按库批量导出无法定位，需单独标注跳过。
	Shared bool
	// v1.0.63（B-8）：DDL 侧需要的库上下文（排序规则名/版本相关语法差异）。
	// DbDir 为数据库目录（base/<dboid>），PgVersion 为目录版本号。
	DbDir     string
	PgVersion int
}

func (tm *TableMeta) FullName() string { return tm.Schema + "." + tm.RelName }

// 与 Python types.VARLENA_TYPES 严格对齐：仅"可外联的 varlena 类型"。
// 注意：数组/几何/网络等 attlen==-1 的类型无需在此列出（attlen 判定已覆盖）；
// 定长类型（uuid/money/macaddr/point 等）绝不能误标 varlena，否则提取错位。
var varlenaTypes = map[uint32]bool{
	25: true, 1043: true, 1042: true, 17: true, 114: true, 3802: true,
	1700: true, 1560: true, 1562: true, 705: true, 142: true, 32: true,
	3361: true, 3402: true, 5017: true,
}

// MaxRowNatts：兼容旧调用，返回最大行内列数；无法可靠确定时返回 0（不截断）。
// 用于幽灵列截断：金仓 ALTER 残留 att 行（attnum 超出数据行实际列数）时，
// 行内列数 < catalog 列数，按行内最大列数截断列集，避免位图/值区错位丢行。
func MaxRowNatts(path string, pageSize int, isKB bool) int {
	n, _ := MaxRowNattsChecked(path, pageSize, isKB, nil)
	return n
}

// MaxRowNattsChecked 在读取行头前解密页面，返回 (最大行内列数, 是否可靠)。
// 调用方应先用 decryptor 构造并初始化 RowIter/解密器，再把 decryptor 传入；
// 解密失败、读失败、疑为密文却无解密器或未找到有效行时 ok=false，禁止截列。
func MaxRowNattsChecked(path string, pageSize int, isKB bool, decryptor PageDecryptor) (int, bool) {
	ps := pageSize
	if ps == 0 {
		ps = ProbePageSize(path)
	}
	if ps <= 0 {
		return 0, false
	}
	buf := make([]byte, ps)
	maxn, found := 0, false
	for _, seg := range SegFiles(path) {
		f, err := os.Open(seg)
		if err != nil {
			continue
		}
		fi, err := f.Stat()
		if err != nil || fi.Size() <= 0 {
			f.Close()
			continue
		}
		total := int(fi.Size())
		for off := 0; off+ps <= total; off += ps {
			if _, err := f.ReadAt(buf, int64(off)); err != nil {
				f.Close()
				return 0, false
			}
			page := buf
			if decryptor != nil {
				plain, derr := decryptor.DecryptPage(buf)
				if derr != nil || len(plain) != ps {
					f.Close()
					return 0, false
				}
				page = plain
			} else if suspectCipherPage(buf) {
				// 密文头不能用来推断 natts；返回不可靠而不是按随机值截列。
				f.Close()
				return 0, false
			}
			lay := TryStandardLayout(page, ps)
			if lay == nil {
				lay = TryAutoLayout(page, ps)
			}
			if lay == nil {
				continue
			}
			lower := int(lay.Lower)
			itemEnd := int(lay.HeaderEnd)
			for i := 0; itemEnd+4*i+4 <= lower; i++ {
				rawID := uint32(datatype.U16(page, itemEnd+4*i)) | uint32(datatype.U16(page, itemEnd+4*i+2))<<16
				o := int(rawID & 0x7FFF)
				flags := (rawID >> 15) & 0x03
				ln := int((rawID >> 17) & 0x7FFF)
				if flags != 1 || o >= ps || ln > ps || o+ln > ps || ln < HEAP_TUPLE_HEADER_SIZE {
					continue
				}
				td := page[o : o+ln]
				natts := int(datatype.U16(td, 18) & 0x7FF)
				if natts > 1600 || (natts == 0 && !zeroAttrTupleSane(td)) {
					continue
				}
				found = true
				if natts > maxn {
					maxn = natts
				}
			}
		}
		f.Close()
	}
	return maxn, found
}

func buildColLengths(tm *TableMeta) []datatype.ColLen {
	res := make([]datatype.ColLen, 0, len(tm.Columns))
	for _, col := range tm.Columns {
		isVar := col.AttLen == -1 || varlenaTypes[col.TypeOID]
		attlen := col.AttLen
		if attlen < 0 {
			attlen = 0
		}
		// v1.0.64 修复（E-1）：PG18 虚拟生成列（attgenerated='v'）不落盘。
		// 布局保留槽位（对齐 nulls/attnum），解析时跳过。
		res = append(res, datatype.ColLen{AttLen: attlen, IsVarlena: isVar, AttAlign: col.AttAlign, Virtual: col.AttGenerated == "v"})
	}
	return res
}

// physicalNatts 返回 t_infomask2 中应出现的属性数。虚拟生成列仍占 natts 与
// NULL 位图槽位，只是不消费数据区字节；DROPPED 列也保留物理槽位。
func physicalNatts(tm *TableMeta) int {
	if tm == nil {
		return -1
	}
	n := len(tm.Columns)
	for _, col := range tm.Columns {
		if col.AttNum > n {
			n = col.AttNum
		}
	}
	return n
}

func calculateTupleSize(t *HeapTuple, colLengths []datatype.ColLen) (int, bool) {
	nulls := t.GetNulls()
	dataSize := 0
	nraw := len(t.Raw)
	for i, item := range colLengths {
		align := datatype.LayoutAlign(item.AttLen, item.AttAlign)
		// v1.0.64 修复（E-1）：虚拟生成列不落盘，不消费字节（槽位保留对齐 nulls 下标）
		if item.Virtual {
			continue
		}
		if i < len(nulls) && nulls[i] {
			continue
		}
		if item.IsVarlena {
			offset := t.THoff + dataSize
			if offset >= nraw {
				break
			}
			if t.Raw[offset]&1 == 0 {
				if align > 1 && (t.THoff+dataSize)%align != 0 {
					dataSize = (dataSize + align - 1) &^ (align - 1)
					offset = t.THoff + dataSize
					if offset >= nraw {
						break
					}
				}
			}
			kind, total, _, _ := datatype.VarlenaParse(t.Raw, offset)
			if kind == datatype.VARLENA_EXTERNAL {
				// v1.0.63 修复（B-10）：累加前必须校验不越过元组末尾。
				// 旧实现在这里不校验（ExtractFieldsDirect 里有），坏 varlena 头会把
				// nextPos 顶出页外 → 该页后续可见元组静默丢失且不计 bad_pages。
				if offset+datatype.KB_EXTERNAL_SIZE > nraw {
					return nraw, true // v1.0.64（E-10）：越界回报给调用方记账告警
				}
				dataSize += datatype.KB_EXTERNAL_SIZE
			} else if kind != "" {
				if total <= 0 || offset+total > nraw {
					return nraw, true
				}
				dataSize += total
			} else {
				break
			}
		} else {
			if align > 1 {
				dataSize = (dataSize + align - 1) &^ (align - 1)
			}
			if item.AttLen > 0 && t.THoff+dataSize+item.AttLen > nraw {
				return nraw, true // 定长列同样越界 → 按"元组延伸到数据区末"处理
			}
			dataSize += item.AttLen
		}
	}
	return t.THoff + dataSize, false
}

// ---------- TOAST ----------
type ChunkPos struct {
	Seq    uint32
	Pageno int
	Off    int
}

type ToastFile struct {
	Path             string
	PageSize         int
	PosIndex         map[uint32][]ChunkPos
	PageCache        map[int]map[int][]byte
	CacheOrder       []int
	CacheMax         int
	PgVersion        int
	IsKB             bool
	Decryptor        PageDecryptor // v1.0.39 TDE：TOAST 页解密（与主表同密钥；免费版为 nil）
	RequireDecryptor bool
	KeyMissingCount  int64
	ToastRelID       uint32 // 所属 TOAST 关系 OID；0 表示调用方无法提供
	// v1.2.20：加密表 + TOAST 非空但索引为 0 —— 实测金仓 V9R1C10 的加密表 TOAST
	// 使用独立于表密钥的密钥，--enckey 解不开（主表页可解、TOAST 页解后仍随机）。
	// 此时外置列必然全部降级为 NULL，必须判 fail，不能只 warn。
	EncIndexEmpty bool
	fileOnce      sync.Once      // 并发解析时仅初始化一次段路径与页表
	segPaths      []string       // v1.2.22（T-1）：段路径（不再预持有句柄）
	segCache      *toastSegCache // v1.2.22（T-1）：按需打开的小 LRU（≤ toastSegCacheMax 个 FD）
	segTab        *SegPageTable  // v1.0.56 R3：按实际大小推导的段边界表（openFile 时构建）
	mu            sync.RWMutex   // 并发解析时保护 PageCache 读写与 LRU 淘汰
	// v1.0.44 P2-3：TOAST 数据损坏计数（atomic，并行 worker 安全；报告输出）
	MissingCount int64 // 外联 chunk 缺失/长度不符（整列降级占位符）
	CorruptCount int64 // 压缩数据解压失败（datatype.ToastDecompress 返回 nil）
	// v1.4.3（三审 E4）：TOAST 页读取/解密失败次数。此前 segReadAt 的 I/O 与
	// TDE 解密错误被 FetchAndReassemble 一律当缺失（只 warn），错密钥/坏页
	// 导致的外联列不可恢复被静默降级；现计入 CorruptCount（integrity fail）。
	readErrPages int64
	// v1.2.20：打不开的段文件（与 RowIter.segErrors 同款；TOAST 并行索引
	// worker 里 open 失败也要机读留痕，随宿主表条目输出）
	segErrMu        sync.Mutex
	segErrors       map[string]string
	segErrTruncated bool
}

// RecordSegError：TOAST 侧不可读段记账（并发安全；同一路径只记首条）。
func (tf *ToastFile) RecordSegError(path string, errMsg string) {
	if tf == nil {
		return
	}
	tf.segErrMu.Lock()
	defer tf.segErrMu.Unlock()
	if tf.segErrors == nil {
		tf.segErrors = make(map[string]string)
	}
	if _, ok := tf.segErrors[path]; ok {
		return
	}
	if len(tf.segErrors) < maxSegErrorsDetail {
		tf.segErrors[path] = errMsg
	} else {
		tf.segErrTruncated = true
	}
}

// ReadErrPages：TOAST 页读取/解密失败次数（v1.4.3 六审 B1：索引预建阶段的
// 解密失败也计入；export.go 用它扩展"索引为空即 fail"的判据，避免单页/全
// 失败文件 ≤8192B 时 EncIndexEmpty 不置位、外置列全 NULL 仍 rc=0）。
func (tf *ToastFile) ReadErrPages() int64 {
	if tf == nil {
		return 0
	}
	return atomic.LoadInt64(&tf.readErrPages)
}

// SegErrorsSnapshot：TOAST 侧不可读段明细副本（报告用）。
func (tf *ToastFile) SegErrorsSnapshot() (map[string]string, bool) {
	tf.segErrMu.Lock()
	defer tf.segErrMu.Unlock()
	// v1.2.20：判空移进锁内（此前 len(segErrors) 在加锁前读取，虽当前只在
	// 流结束后调用无实际竞态，但不该依赖调用时序）。
	if len(tf.segErrors) == 0 {
		return nil, false
	}
	out := make(map[string]string, len(tf.segErrors))
	for k, v := range tf.segErrors {
		out[k] = v
	}
	return out, tf.segErrTruncated
}

// ---------- TOAST 段句柄 LRU（v1.2.22，复审 T-1）----------
//
// 旧实现 openFile 一次性打开全部续段且**永不关闭**：TOAST 21 段 = 21 个常驻 FD，
// 多表连续导出时按表累积（每表一组），ulimit 1024 下大库必然 EMFILE。这与 v1.2.20
// 修掉的主表并行 FD 问题同源，只是 TOAST 侧更隐蔽（走自己的 openFile）。
//
// 为什么不能照搬主表的"只缓存当前段"：主表按页顺序扫描，段号单调递增；TOAST 是
// **随机读**（外置列值 → chunk 指针 → 页表 Locate 落段），相邻两次读可能跨段跳。
// 只缓存单段会让每次跨段访问都 open 一次，比旧实现慢一个量级。
//
// 因此用小 LRU（默认 4 槽）：
//   - FD 上限固定 = max，与段数解耦；
//   - 命中零系统调用；
//   - 打不开的段记忆为 dead，避免 EACCES 段每页重试一次 open（13 万次 syscall）；
//   - 句柄带引用计数：ReadAt 在锁外进行，淘汰时若仍在读则标记 orphan，由 release
//     关闭，避免 use-after-close 把"句柄被关"误判成 toast_missing（假阴性）。
const toastSegCacheMax = 4

type segHandle struct {
	f      *os.File
	ref    int
	orphan bool // 已从缓存移除，最后一个 release 负责关闭
}

type toastSegCache struct {
	mu    sync.Mutex
	paths []string
	h     map[int]*segHandle
	order []int // LRU：最近使用在尾部
	dead  map[int]bool
	max   int
}

func newToastSegCache(paths []string, max int) *toastSegCache {
	if max <= 0 {
		max = toastSegCacheMax
	}
	return &toastSegCache{paths: paths, h: map[int]*segHandle{}, dead: map[int]bool{}, max: max}
}

func (c *toastSegCache) touch(idx int) {
	for i, v := range c.order {
		if v == idx {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
	c.order = append(c.order, idx)
}

// acquire 取段句柄（ref++）。失败时记忆 dead：同段后续读直接返回 ErrNotExist，
// 不重复 open（真实原因由首次失败时的调用方记账，RecordSegError 只留首条）。
func (c *toastSegCache) acquire(idx int) (*segHandle, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if idx < 0 || idx >= len(c.paths) {
		return nil, os.ErrNotExist
	}
	if c.dead[idx] {
		return nil, os.ErrNotExist
	}
	if h, ok := c.h[idx]; ok {
		h.ref++
		c.touch(idx)
		return h, nil
	}
	f, err := os.Open(c.paths[idx])
	if err != nil {
		c.dead[idx] = true
		return nil, err
	}
	h := &segHandle{f: f, ref: 1}
	c.h[idx] = h
	c.touch(idx)
	c.evict()
	return h, nil
}

func (c *toastSegCache) release(h *segHandle) {
	if h == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	h.ref--
	if h.ref <= 0 && h.orphan {
		h.f.Close()
	}
}

// evict：调用方持锁。从最旧端找 ref==0 的槽淘汰；全部在用则暂时超限
// （上限 max + 同时活跃的读者数，不会无界增长）。
func (c *toastSegCache) evict() {
	for len(c.order) > c.max {
		victim := -1
		for i, idx := range c.order {
			if h, ok := c.h[idx]; ok && h.ref == 0 {
				victim = i
				break
			}
		}
		if victim < 0 {
			return
		}
		idx := c.order[victim]
		c.order = append(c.order[:victim], c.order[victim+1:]...)
		if h, ok := c.h[idx]; ok {
			delete(c.h, idx)
			h.orphan = true
			if h.ref == 0 {
				h.f.Close()
			}
		}
	}
}

// Close：关闭全部句柄（单表导出结束后调用；旧实现从不关闭，靠进程退出回收）。
func (c *toastSegCache) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for idx, h := range c.h {
		delete(c.h, idx)
		h.orphan = true
		if h.ref == 0 {
			h.f.Close()
		}
	}
	c.order = nil
}

// Close：释放本表占用的 TOAST 段句柄（v1.2.22）。
func (tf *ToastFile) Close() {
	if tf == nil {
		return
	}
	tf.segCache.Close()
}

// openFile：登记段路径 + 构建段页表（v1.2.22：不再预打开任何段）
func (tf *ToastFile) openFile() {
	tf.fileOnce.Do(func() {
		// v1.2.22：Path 为空是"TOAST 关系文件确实不存在"的既有表达（export.go 的
		// 空索引分支），不是错误——不 stat、不告警、不写 segments_unreadable。
		// 旧实现会对 "" 调 os.Open 失败并按段打开失败记账，报告里留下空路径条目。
		if tf.Path == "" {
			tf.segCache = newToastSegCache(nil, toastSegCacheMax)
			return
		}
		paths := SegFiles(tf.Path)
		// v1.0.56（R3）：段边界按实际文件大小统一推导（Stat 失败在此记账并截断）
		tf.segTab = buildSegPageTableFromPaths(tf, paths, tf.PageSize)
		// 主文件不存在/不可 stat：保持"无段可读"，读路径返回 ErrNotExist → toast_missing。
		// （原实现靠 segFs[0]==nil 表达同一语义；SegFiles 对缺失文件仍返回 [path]，
		//   所以必须显式 Stat，不能只看 len(paths)。）
		if fi, err := os.Stat(tf.Path); err == nil && fi.Mode().IsRegular() {
			tf.segPaths = paths
		}
		tf.segCache = newToastSegCache(tf.segPaths, toastSegCacheMax)
	})
}

// segReadAt：按全局页号跨段读取（v1.0.30；v1.0.49 段边界按页大小自适应）
func (tf *ToastFile) segReadAt(buf []byte, pageno int) (int, error) {
	// v1.0.56（R3）：统一走按实际文件大小累计的段边界表；表不可用（未 openFile）
	// 时回退旧均匀容量推导
	seg, off := tf.segTab.Locate(pageno)
	if tf.segTab == nil || len(tf.segTab.Base) == 0 {
		seg, off = segPos(pageno, tf.PageSize)
	}
	if tf.segCache == nil {
		return 0, os.ErrNotExist
	}
	// v1.2.22（T-1）：按需打开（LRU），失败在这里记账——原实现在 openFile 预扫时记，
	// 但预扫已取消；同段只记首条真实原因（EACCES/ESTALE），后续读走 dead 短路。
	h, aerr := tf.segCache.acquire(seg)
	if aerr != nil {
		if aerr != os.ErrNotExist && seg >= 0 && seg < len(tf.segCache.paths) {
			warnSegOpenOnce(tf, tf.segCache.paths[seg], aerr)
		}
		return 0, os.ErrNotExist
	}
	defer tf.segCache.release(h)
	n, err := h.f.ReadAt(buf, int64(off)*int64(tf.PageSize))
	if err != nil && n == 0 {
		return n, err
	}
	// v1.0.39 TDE：TOAST 页同样 offset64+ 加密（与主表同密钥），读后解密
	if tf.Decryptor != nil && n >= 80 {
		if _, derr := tf.Decryptor.DecryptPage(buf[:n]); derr != nil {
			return n, derr
		}
	}
	return n, err
}

var toastColLengths = []datatype.ColLen{
	{AttLen: 4, IsVarlena: false, AttAlign: "i"}, // chunk_id
	{AttLen: 4, IsVarlena: false, AttAlign: "i"}, // chunk_seq
	{AttLen: 0, IsVarlena: true, AttAlign: "i"},  // chunk_data (varlena)
}

// 提取 TOAST 元组的 (chunk_id, chunk_seq)
func toastLightTuple(raw []byte, tHoff int, nulls []bool) (uint32, uint32) {
	if tHoff+8 > len(raw) {
		return 0, 0
	}
	if len(nulls) >= 2 && (nulls[0] || nulls[1]) {
		return 0, 0
	}
	chunkID := datatype.U32(raw, tHoff)
	chunkSeq := datatype.U32(raw, tHoff+4)
	if chunkID == 0 {
		return 0, 0
	}
	if !(0 <= chunkSeq && chunkSeq <= 1000000) {
		return 0, 0
	}
	if len(nulls) > 2 && nulls[2] {
		return 0, 0
	}
	voff := tHoff + 8
	if voff >= len(raw) {
		return 0, 0
	}
	kind, total, _, _ := datatype.VarlenaParse(raw, voff)
	if kind == "" {
		return 0, 0
	}
	if kind == datatype.VARLENA_1B && total <= 1 {
		return 0, 0
	}
	if (kind == datatype.VARLENA_4B || kind == datatype.VARLENA_4BC) && total <= 4 {
		return 0, 0
	}
	return chunkID, chunkSeq
}

// 提取 TOAST 元组三字段 → chunk
func fieldsToChunk(fields []*[]byte) (uint32, uint32, []byte) {
	if len(fields) < 3 || fields[0] == nil || fields[1] == nil || fields[2] == nil {
		return 0, 0, nil
	}
	chunkID := datatype.U32(*fields[0], 0)
	chunkSeq := datatype.U32(*fields[1], 0)
	if chunkID == 0 {
		return 0, 0, nil
	}
	if !(0 <= chunkSeq && chunkSeq <= 1000000) {
		return 0, 0, nil
	}
	f := *fields[2]
	var payload []byte
	kind, total, _, _ := datatype.VarlenaParse(f, 0)
	switch kind {
	case datatype.VARLENA_1B:
		payload = f[1 : 1+total-1]
	case datatype.VARLENA_4B:
		payload = f[4 : 4+total-4]
	case datatype.VARLENA_4BC:
		// chunk_data 内联压缩极少见；此处按原样（解码层处理）
		payload = f[4 : 4+total-4]
	default:
		return 0, 0, nil
	}
	return chunkID, chunkSeq, payload
}

// 解析一页，返回 [(offset, chunk_id, chunk_seq, payload_or_nil)]
func extractPageChunks(raw []byte, pageno int, ps int, wantPayload bool) [][4]interface{} {
	lay := TryStandardLayout(raw, ps)
	if lay == nil {
		lay = TryAutoLayout(raw, ps)
	}
	if lay == nil {
		return nil
	}
	var out [][4]interface{}
	lower := int(lay.Lower)
	itemFound := false
	for i := 0; lay.HeaderEnd+4*i+4 <= lower; i++ {
		rawID := uint32(datatype.U16(raw, lay.HeaderEnd+4*i)) | uint32(datatype.U16(raw, lay.HeaderEnd+4*i+2))<<16
		off := int(rawID & 0x7FFF)
		flags := (rawID >> 15) & 0x03
		ln := int((rawID >> 17) & 0x7FFF)
		if flags != ITEMID_NORMAL || off >= ps || ln > ps || off+ln > ps {
			continue
		}
		itemFound = true
		td := raw[off : off+ln]
		tup := ParseTuple(td, 12)
		if tup == nil || !tup.headerConsistent() || !tup.IsLive() {
			continue
		}
		nulls := tup.GetNulls()
		if wantPayload {
			fields := datatype.ExtractFieldsDirect(td, tup.THoff, nulls, toastColLengths)
			cid, cseq, payload := fieldsToChunk(fields)
			if cid != 0 {
				out = append(out, [4]interface{}{off, cid, cseq, payload})
			}
		} else {
			cid, cseq := toastLightTuple(td, tup.THoff, nulls)
			if cid != 0 {
				out = append(out, [4]interface{}{off, cid, cseq, nil})
			}
		}
	}
	if !itemFound {
		// 扫描模式回退
		pos := int(lay.Upper)
		special := int(lay.Special)
		for pos+HEAP_TUPLE_HEADER_SIZE <= special {
			td := raw[pos:special]
			tup := ParseTuple(td, 12)
			if tup != nil && tup.headerConsistent() && tup.IsLive() {
				nulls := tup.GetNulls()
				if wantPayload {
					fields := datatype.ExtractFieldsDirect(td, tup.THoff, nulls, toastColLengths)
					cid, cseq, payload := fieldsToChunk(fields)
					if cid != 0 {
						out = append(out, [4]interface{}{pos, cid, cseq, payload})
					}
				} else {
					cid, cseq := toastLightTuple(td, tup.THoff, nulls)
					if cid != 0 {
						out = append(out, [4]interface{}{pos, cid, cseq, nil})
					}
				}
			}
			// v1.4.6（十二审 P2-9）：旧实现把 THoff+NAttrs（属性个数）当元组字节
			// 长度，短步长在前一页的压缩 chunk 行上会把指针推进到元组中部，后续
			// 长 TOAST 链漏读。按 TOAST 关系布局计算真实元组尺寸；越界时
			// calculateTupleSize 返回数据区剩余长度，循环自然收敛。
			est := HEAP_TUPLE_HEADER_SIZE
			if tup != nil {
				if sz, _ := calculateTupleSize(tup, toastColLengths); sz > 0 {
					est = sz
				} else {
					est = tup.THoff
				}
			}
			nxt := (est + 7) &^ 7
			if nxt < 8 {
				nxt = 8
			}
			pos += nxt
		}
	}
	return out
}

func (tf *ToastFile) recordResidualPages() {
	for _, seg := range SegFiles(tf.Path) {
		fi, err := os.Stat(seg)
		if err != nil {
			continue
		}
		remainder := fi.Size() % int64(tf.PageSize)
		if remainder == 0 {
			continue
		}
		f, err := os.Open(seg)
		if err != nil {
			continue
		}
		tail := make([]byte, remainder)
		n, err := f.ReadAt(tail, fi.Size()-remainder)
		f.Close()
		if err == nil && n == len(tail) && !ZeroPage(tail) {
			atomic.AddInt64(&tf.CorruptCount, 1)
			logx.Logf("警告: TOAST 文件 %s 含非零残页（%d 字节），未按完整页扫描", seg, remainder)
		}
	}
}

// 构建位置索引（light 模式）
func (tf *ToastFile) BuildIndex(verbose bool) {
	tf.recordResidualPages()
	tf.PosIndex = make(map[uint32][]ChunkPos)
	npages := 0
	for _, p := range SegFiles(tf.Path) {
		if fi, err := os.Stat(p); err == nil {
			npages += int(fi.Size()) / tf.PageSize
		}
	}
	buf := make([]byte, tf.PageSize)
	base := 0
	for _, seg := range SegFiles(tf.Path) {
		f, err := os.Open(seg)
		if err != nil {
			// v1.2.20：串行索引预建同样记账（此前完全静默，文档"TOAST 段失败
			// 留痕"对本路径不成立）。
			warnSegOpenOnce(tf, seg, err)
			// 段打不开但文件存在：按实际大小推进 base，保证后续段全局页号与
			// 并行版（按实际布局累计）一致，索引里的 CTID 不漂移。
			if fi, serr := os.Stat(seg); serr == nil {
				base += int(fi.Size()) / tf.PageSize
			}
			continue
		}
		pageno := base
		for {
			_, rerr := readFullPage(f, buf)
			if rerr != nil {
				// v1.4.4（八审 P2）：索引预建的硬 I/O 错误此前完全静默 break。
				// 清洁 EOF（n==0）是段正常结束；非零残页（ErrUnexpectedEOF）已由
				// recordResidualPages 计 CorruptCount。唯独硬错误（EIO 等）既无
				// 告警也不计 readErrPages——单页/≤8192B 段读失败使 PosIndex 为空时，
				// export.go 的 ReadErrPages()>0 fail 门不触发，外置列全 NULL 仍 rc=0
				// （与六审 B1 解密失败同款缺口，扩展到 I/O 读取失败）。
				if rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
					atomic.AddInt64(&tf.readErrPages, 1)
				}
				break
			}
			allZero := true
			for i := 0; i < 64; i++ {
				if buf[i] != 0 {
					allZero = false
					break
				}
			}
			if allZero {
				pageno++
				continue
			}
			// v1.2.20：串行索引预建同样先解密再解析（并行版 v1.0.39 已有）。
			// 缺失后果：-tags tde + 分片加密 + 有 TOAST 列 + --parallel<=1（默认
			// 就是串行）时，TOAST 元组头（页尾，必然 ≥64B 偏移）是密文，
			// extractPageChunks 全部解析失败 → PosIndex 为空 → 外置列全 NULL，
			// 仅 warn 级 toast_missing，rc=0。
			if tf.Decryptor != nil {
				if _, derr := tf.Decryptor.DecryptPage(buf); derr != nil {
					// v1.4.3（六审 B1）：索引预建解密失败必须留痕。旧实现仅
					// continue：TOAST 全解不开且文件 ≤8192B 时 export.go 的
					// EncIndexEmpty（按文件大小判定）不置位，外置列全 NULL 仍
					// rc=0——数据丢失没有任何 fail 级证据。
					atomic.AddInt64(&tf.readErrPages, 1)
					pageno++
					continue
				}
			}
			chunks := extractPageChunks(buf, pageno, tf.PageSize, false)
			for _, c := range chunks {
				off := c[0].(int)
				cid := c[1].(uint32)
				cseq := c[2].(uint32)
				tf.PosIndex[cid] = append(tf.PosIndex[cid], ChunkPos{cseq, pageno, off})
			}
			pageno++
		}
		f.Close()
		if fi, err := os.Stat(seg); err == nil {
			base += int(fi.Size()) / tf.PageSize
		}
	}
	for vid := range tf.PosIndex {
		sort.Slice(tf.PosIndex[vid], func(a, b int) bool {
			return tf.PosIndex[vid][a].Seq < tf.PosIndex[vid][b].Seq
		})
	}
}

// BuildIndexParallel：并发构建位置索引（worker 池按页分片，worker 各自 ReadAt + 页内解析，
// 避免共享读缓冲的复用覆盖；worker 独立本地 map，归并在 wg.Wait 后单 goroutine 执行）。
func (tf *ToastFile) BuildIndexParallel(workers int, verbose bool) {
	tf.PosIndex = make(map[uint32][]ChunkPos)
	npages := 0
	for _, p := range SegFiles(tf.Path) {
		if fi, err := os.Stat(p); err == nil {
			npages += int(fi.Size()) / tf.PageSize
		}
	}
	if workers <= 1 || npages <= 1 {
		tf.BuildIndex(verbose)
		return
	}
	tf.recordResidualPages()
	jobs := make(chan int)
	var wg sync.WaitGroup
	localMaps := make([]map[uint32][]ChunkPos, workers)
	for w := 0; w < workers; w++ {
		local := map[uint32][]ChunkPos{}
		localMaps[w] = local
		wg.Add(1)
		go func(local map[uint32][]ChunkPos) {
			defer wg.Done()
			segPaths := SegFiles(tf.Path)
			segTab := buildSegPageTableFromPaths(tf, segPaths, tf.PageSize) // v1.0.56 R3
			// v1.2.20（缺陷 A 第三处）：TOAST 表同样可能 >1GB，旧实现每个 worker
			// 开全部段，FD 峰值 = workers × 段数。改用按需打开 + 缓存当前段。
			failedSegs := make([]bool, len(segPaths))
			curSeg := -1
			var curFile *os.File
			defer func() {
				if curFile != nil {
					curFile.Close()
				}
			}()
			buf := make([]byte, tf.PageSize)
			processed := 0
			for pageno := range jobs {
				seg, off := segTab.Locate(pageno)
				if seg != curSeg {
					if curFile != nil {
						curFile.Close()
						curFile = nil
					}
					curSeg = seg
					if seg < len(segPaths) && !failedSegs[seg] {
						f, err := os.Open(segPaths[seg])
						if err != nil {
							failedSegs[seg] = true
							warnSegOpenOnce(tf, segPaths[seg], err)
						} else {
							curFile = f
						}
					}
				}
				if curFile == nil {
					continue
				}
				n, err := curFile.ReadAt(buf, int64(off)*int64(tf.PageSize))
				if err != nil || n < tf.PageSize {
					// v1.4.4（八审 P2）：按期望页号读取却短读/出错。清洁 EOF 残页
					// 已由 recordResidualPages 计 CorruptCount；硬 I/O 错误（非 EOF、
					// 非文件不存在）此前静默 continue，计 readErrPages 留 fail 级痕迹
					// （与串行索引预建/loadPagePayloads 同口径）。
					if err != nil && err != io.EOF && !errors.Is(err, os.ErrNotExist) {
						atomic.AddInt64(&tf.readErrPages, 1)
					}
					continue
				}
				// v1.0.39 TDE：TOAST 索引预建同样需要先解密页
				if tf.Decryptor != nil {
					if _, derr := tf.Decryptor.DecryptPage(buf[:n]); derr != nil {
						// v1.4.3（六审 B1）：同串行索引预建——解密失败计入
						// readErrPages，避免 fail 级证据缺失。
						atomic.AddInt64(&tf.readErrPages, 1)
						continue
					}
				}
				allZero := true
				for i := 0; i < 64; i++ {
					if buf[i] != 0 {
						allZero = false
						break
					}
				}
				if allZero {
					continue
				}
				chunks := extractPageChunks(buf, pageno, tf.PageSize, false)
				for _, c := range chunks {
					off := c[0].(int)
					cid := c[1].(uint32)
					cseq := c[2].(uint32)
					local[cid] = append(local[cid], ChunkPos{cseq, pageno, off})
				}
				processed++
				if verbose && processed%2000 == 0 {
					logx.Logf("  TOAST 索引: %d/%d 页...", pageno, npages)
				}
			}
		}(local)
	}
	for pageno := 0; pageno < npages; pageno++ {
		jobs <- pageno
	}
	close(jobs)
	wg.Wait()
	// 归并（单 goroutine，无竞争）
	for _, local := range localMaps {
		for vid, poss := range local {
			tf.PosIndex[vid] = append(tf.PosIndex[vid], poss...)
		}
	}
	for vid := range tf.PosIndex {
		sort.Slice(tf.PosIndex[vid], func(a, b int) bool {
			return tf.PosIndex[vid][a].Seq < tf.PosIndex[vid][b].Seq
		})
	}
}

func (tf *ToastFile) loadPagePayloads(pageno int) map[int][]byte {
	tf.mu.RLock()
	cached, ok := tf.PageCache[pageno]
	tf.mu.RUnlock()
	if ok {
		// LRU：命中页移到队列末尾
		tf.mu.Lock()
		for i, p := range tf.CacheOrder {
			if p == pageno {
				tf.CacheOrder = append(tf.CacheOrder[:i], tf.CacheOrder[i+1:]...)
				break
			}
		}
		tf.CacheOrder = append(tf.CacheOrder, pageno)
		tf.mu.Unlock()
		return cached
	}
	tf.openFile()
	if len(tf.segPaths) == 0 {
		return nil
	}
	buf := make([]byte, tf.PageSize)
	_, err := tf.segReadAt(buf, pageno)
	if err != nil {
		// v1.4.3（三审 E4）：段文件不存在属缺失（调用方按 missing 记账）；
		// I/O 错误与 TDE 解密失败意味着外联数据不可恢复，计入损坏（fail）。
		if !errors.Is(err, os.ErrNotExist) {
			atomic.AddInt64(&tf.readErrPages, 1)
			atomic.AddInt64(&tf.CorruptCount, 1)
		}
		return nil
	}
	result := map[int][]byte{}
	chunks := extractPageChunks(buf, pageno, tf.PageSize, true)
	for _, c := range chunks {
		off := c[0].(int)
		payload := c[3].([]byte)
		if payload != nil {
			result[off] = payload
		}
	}
	tf.mu.Lock()
	tf.PageCache[pageno] = result
	tf.CacheOrder = append(tf.CacheOrder, pageno)
	// 真 LRU 淘汰：从队头（最久未用）删除，直到不超过 CacheMax
	for len(tf.PageCache) > tf.CacheMax && len(tf.CacheOrder) > 0 {
		victim := tf.CacheOrder[0]
		tf.CacheOrder = tf.CacheOrder[1:]
		if _, ok := tf.PageCache[victim]; ok {
			delete(tf.PageCache, victim)
		}
	}
	tf.mu.Unlock()
	return result
}

func (tf *ToastFile) FetchAndReassemble(valueid uint32, expectedSize int) []byte {
	positions, ok := tf.PosIndex[valueid]
	if !ok || len(positions) == 0 {
		return nil
	}
	// PosIndex 通常已按 Seq 排序，但调用方也可能直接注入索引。
	// 复制后排序，避免修改共享映射；随后强制 seq=0..N-1，缺号或重复都视为损坏。
	ordered := append([]ChunkPos(nil), positions...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Seq < ordered[j].Seq })
	for i, p := range ordered {
		if p.Seq != uint32(i) {
			return nil
		}
	}
	parts := make([][]byte, 0, len(ordered))
	total := 0
	for _, p := range ordered {
		payloads := tf.loadPagePayloads(p.Pageno)
		if payloads == nil {
			return nil
		}
		payload, ok := payloads[p.Off]
		if !ok || payload == nil {
			return nil
		}
		if len(payload) > expectedSize-total && expectedSize > 0 {
			return nil
		}
		parts = append(parts, payload)
		total += len(payload)
	}
	if total == 0 || (expectedSize > 0 && total != expectedSize) {
		return nil
	}
	out := make([]byte, 0, total)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// ---------- 行生成 ----------
type Row struct {
	CTID    string
	Values  []*string // nil = NULL
	Deleted bool
	// v1.2.2（BUG-10）：Suspect=true 表示 Deleted 只是启发式猜测（xmax!=0 但
	// hint 缺失、无 CLOG 可判），与"确定已删除"区分，输出不同标记：
	//   确定 → "-- DELETED ctid=(p,n)"
	//   疑似 → "-- SUSPECTED_DELETED ctid=(p,n)"
	// 两者 Deleted 均为 true，旧解析脚本按 Deleted 处理仍然兼容。
	Suspect bool
}

// deletedOutputRow：保持 v1.2.30 统计口径——--deleted 只计确定删除，
// --only-deleted 计全部删除候选。调用点必须在 emit 成功后执行，避免并行
// worker 预先解析 pending 页时把尚未输出的行计入 DeletedOut。
func (ri *RowIter) deletedOutputRow(row *Row) bool {
	return row != nil && row.Deleted && (ri.OnlyDeleted || (ri.IncludeDel && !row.Suspect))
}

func (ri *RowIter) recordDeletedEmit(row *Row) {
	if ri.deletedOutputRow(row) {
		atomic.AddInt64(&ri.DeletedOut, 1)
	}
}

// 检查 varlena 是否外联：返回 (payload, isExt, extInfo)
func CheckExternal(raw []byte) ([]byte, bool, *datatype.ExternalInfo) {
	if len(raw) == 0 {
		return raw, false, nil
	}
	kind, total, _, _ := datatype.VarlenaParse(raw, 0)
	switch kind {
	case datatype.VARLENA_EXTERNAL:
		ext := datatype.ParseExternalPointer(raw, 0)
		if ext != nil {
			return []byte{}, true, ext
		}
		return raw, false, nil
	case datatype.VARLENA_1B:
		p := total - 1
		if p < 0 {
			p = 0
		}
		if 1+p > len(raw) {
			p = len(raw) - 1
		}
		return raw[1 : 1+p], false, nil
	case datatype.VARLENA_4B, datatype.VARLENA_4BC:
		p := total - 4
		if p < 0 {
			p = 0
		}
		if 4+p > len(raw) {
			p = len(raw) - 4
		}
		return raw[4 : 4+p], false, nil
	}
	return raw, false, nil
}

// orphan：可选计数通道（v1.4.3 六审 B2）。外置指针存在但 toast==nil 时累加，
// 由 RowIter.ToastMissing 汇总——旧实现该路径静默降级 NULL、报告零计数。
// 探测/测试等无 RowIter 上下文的调用传 nil。
func decodeFields(fields []*[]byte, tm *TableMeta, toast *ToastFile, orphan *int64) []*string {
	values := make([]*string, 0, len(tm.Columns))
	// 注意：RoleMap 由 main.go 在解析开始前一次性 datatype.SetRoleMap 注入（并发解析期只读，不再此处写）
	for i, col := range tm.Columns {
		// v1.0.64 修复（E-1）：虚拟生成列无磁盘数据，不进 INSERT 值列
		if col.Dropped || col.AttGenerated == "v" {
			continue
		}
		if i >= len(fields) {
			values = append(values, nil)
			continue
		}
		raw := fields[i]
		if raw == nil {
			values = append(values, nil)
			continue
		}
		isVarCol := col.AttLen == -1 || varlenaTypes[col.TypeOID]
		rawB := *raw
		if isVarCol && len(rawB) > 0 {
			// ParseExternalPointer 会拒绝 valueid/toastrelid<100、尺寸为零或越界等
			// 损坏指针。此类指针不能再按普通内联 varlena 解码成空串；有 TOAST
			// 上下文时登记 CorruptCount，否则交给 DecodeValue 输出整值 hex。
			kind, _, _, _ := datatype.VarlenaParse(rawB, 0)
			if kind == datatype.VARLENA_EXTERNAL && datatype.ParseExternalPointer(rawB, 0) == nil && toast != nil {
				atomic.AddInt64(&toast.CorruptCount, 1)
				values = append(values, &toastCorruptPlaceholder)
				continue
			}
			_, isExt, ext := CheckExternal(rawB)
			if isExt && toast != nil {
				if tm.ToastRelID != 0 && ext.ToastRelID != tm.ToastRelID {
					atomic.AddInt64(&toast.CorruptCount, 1)
					values = append(values, &toastCorruptPlaceholder)
					continue
				}
				if toast.RequireDecryptor && toast.Decryptor == nil {
					atomic.AddInt64(&toast.KeyMissingCount, 1)
					values = append(values, &toastMissingPlaceholder)
					continue
				}
				// va_rawsize 含 4B varlena 头：未压缩外联值的重组长度是
				// RawSize-4；压缩外联值重组得到的字节流是 [4B tcinfo + 压缩流]，
				// 总长恰为 va_extsize。v1.4.3（五审 P0·PG18 实库复现）：旧实现
				// 按 ExtSize-4 取流长，把 tcinfo 也从长度里扣掉——但 toast 表里
				// 的 chunk 数据（含 tcinfo）总字节就是 ExtSize（PG toast_save_datum：
				// data_todo=VARSIZE-4 含 tcinfo，VARATT_EXTERNAL_SET_SIZE_AND_
				// COMPRESS_METHOD 以 data_todo 记 va_extsize），重组校验
				// total!=expected 必失败 → 所有压缩外联值（pglz/lz4 大字段）
				// 被当缺失导出 NULL。ToastDecompress 本就期望 tcinfo 前缀。
				expected := int(ext.RawSize) - 4
				reassembledSize := expected
				if ext.Compressed {
					reassembledSize = int(ext.ExtSize)
				}
				if expected <= 0 || reassembledSize <= 0 {
					atomic.AddInt64(&toast.MissingCount, 1)
					values = append(values, &toastMissingPlaceholder)
					continue
				}
				beforeReadErr := atomic.LoadInt64(&toast.readErrPages)
				reassembled := toast.FetchAndReassemble(ext.ValueID, reassembledSize)
				if reassembled == nil {
					// v1.4.3（三审 E4）：本次重组期间发生过页读取/解密失败
					// （CorruptCount 已在 loadPagePayloads 累加）时输出损坏占位符，
					// 不再伪装成"缺失"（后者只 warn，掩盖错密钥/坏页）。
					if atomic.LoadInt64(&toast.readErrPages) > beforeReadErr {
						values = append(values, &toastCorruptPlaceholder)
					} else {
						// v1.0.44 P2-3：TOAST 缺失计数（不再静默）
						atomic.AddInt64(&toast.MissingCount, 1)
						values = append(values, &toastMissingPlaceholder) // v1.2.28：哨兵指针（审计 #17b）
					}
					continue
				}
				if ext.Compressed {
					data := datatype.ToastDecompress(reassembled, expected, ext.Method)
					if data == nil {
						// v1.0.44 P2-3：TOAST 损坏计数（解压失败）
						atomic.AddInt64(&toast.CorruptCount, 1)
						values = append(values, &toastCorruptPlaceholder) // v1.2.28：哨兵指针（审计 #17b）
						continue
					}
					rawB = data
				} else if len(reassembled) != expected {
					// v1.0.44 P2-3：长度不符归入缺失计数
					atomic.AddInt64(&toast.MissingCount, 1)
					values = append(values, &toastMissingPlaceholder) // v1.2.28：哨兵指针（审计 #17b）
					continue
				} else {
					rawB = reassembled
				}
				rawB = datatype.RebuildVarlena(rawB)
			} else if isExt && toast == nil {
				// v1.4.3（六审 B2 / 七审修正）：只有目录本身不一致（外联列但
				// ToastRelID==0）才算孤指针缺失。--count 等有意不加载 TOAST 的
				// 路径（ToastRelID!=0、toast==nil）不解码值，不能虚报
				// toast_missing 告警（七审确认回归：count --report 恒告警）。
				if orphan != nil && tm.ToastRelID == 0 {
					atomic.AddInt64(orphan, 1)
				}
				values = append(values, &toastMissingPlaceholder) // v1.2.28：哨兵指针（审计 #17b）
				continue
			}
			// 非外联：rawB 保持完整 varlena（含头），decoder 内部自行解头
		}
		decoded := datatype.DecodeValue(col.TypeOID, rawB)
		values = append(values, &decoded)
	}
	return values
}

// isToastPlaceholder：TOAST 降级占位符判定（缺失 + 损坏统一按 NULL 语义输出）。
// v1.0.60 修复（P2-11）：__TOAST_CORRUPT__ 此前不在占位符清单里，被当真实列值
// 写进 SQL/CSV（回灌后产生字面 '__TOAST_CORRUPT__' 数据，与 MISSING→NULL 不一致）。
// v1.2.28 修复（审计 #17b）：判定改为**指针同一性**而非字符串值——旧实现任何
// 真实列值恰好等于 "__TOAST_MISSING__"/"__TOAST_CORRUPT__" 字面量都会被误判为
// 占位符、输出成 NULL。占位符只从包级哨兵取地址产生，真实数据不可能命中。
var (
	toastMissingPlaceholder = "__TOAST_MISSING__"
	toastCorruptPlaceholder = "__TOAST_CORRUPT__"
)

func isToastPlaceholder(v *string) bool {
	if v == nil {
		return false
	}
	return v == &toastMissingPlaceholder || v == &toastCorruptPlaceholder
}

// dumpRows：两阶段（标准 ItemId → 扫描回退）
type RowIter struct {
	TM          *TableMeta
	Toast       *ToastFile
	IncludeDel  bool
	OnlyDeleted bool
	// v1.4.3（六审 B2）：外置 TOAST 指针存在但无 TOAST 上下文（ToastRelID==0
	// 却有外联列，catalog 不一致）而降级为 NULL 的列数（atomic）。旧实现零
	// 计数——外置大字段静默变 NULL，报告 toast_missing=0 无任何证据。
	OrphanExtMissing int64
	// v1.2.30：count 模式审计拆分——本轮实际作为"删除行"输出的行数
	// （--deleted 下仅"确定已删除"行计入；--only-deleted 下所有 deleted 行计入；
	// 纯 --count 恒为 0，因为死行在导出前已被过滤）。atomic 并行安全。
	DeletedOut   int64
	Limit        int
	PageSize     int
	PGVersion    int
	IsKB         bool
	Path         string
	badPages     []int
	shortTails   map[int]bool // 已记账残页，避免预扫与正式扫描重复计数
	badMu        sync.Mutex   // v1.0.44 P2-2：保护 badPages 追加（并行 worker 安全）
	badTruncated bool         // v1.2.20：明细已达上限，后续坏页只计 BadCount（报告 bad_pages_truncated）
	BadCount     int64        // v1.0.38：坏页计数（atomic，并行 worker 安全；报告用）
	VerboseDebug bool
	Parallel     int           // 行解析 worker 数（>1 启用按页分片并发解析）
	Decryptor    PageDecryptor // v1.0.39 TDE：页读取后解密（offset64+ SM4-ECB；免费版为 nil）
	// v1.0.40 --progress：已处理页数/行数（原子，串并行通用；exportOneTable 的 progress goroutine 读取）
	ProgressDone int64
	ProgressRows int64
	// v1.0.62（P3）：预扫阶段已扫页数。预扫发生在正式输出之前，旧实现不计数
	// → 大表在真正开始输出前的整段时间进度恒为 0%（进度条"卡死"观感）。
	// 单独计数，进度行在 ProgressDone==0 时改显示"预扫 k/N"。
	ProbePages int64
	// v1.2.0：CLOG 复核（nil = 不做，等价 v1.1.x 行为）
	Clog *ClogReader
	// v1.2.0 自检：hint 缺失的元组数（可见性结论只能靠启发式）
	HintMissingTuples int64
	// v1.2.0 自检：CLOG 判死的元组数（hint-only 会多导这些行）
	ClogKilledTuples int64
	// v1.2.1 自检：结论来自启发式的元组数（hint 缺失且无 CLOG 可判）
	UncertainTuples int64
	// v1.2.13：列头越界/非法导致"该行部分列降级为 NULL"的行数。
	// 旧实现完全静默（无日志、报告 bad_blocks 仍为 0），回灌成功但值已丢。
	TruncRows     int64
	TruncFirstCol int32 // 首个降级列的逻辑列号；-1 表示尚未命中
	// v1.2.20：打不开的段文件（路径→错误）。open 失败属真实罕见错误
	// （EACCES/ESTALE），按需打开模式下该段全部页静默跳过，必须机读留痕
	// （报告 exports[].segments_unreadable），不能只靠 stderr 一次性告警。
	segErrMu        sync.Mutex
	segErrors       map[string]string
	segErrTruncated bool
}

// maxBadPagesDetail：bad_pages 明细上限（v1.2.20 缺陷 B）。
//
// 旧实现无条件 append，1TB 表（1.34 亿页）整表解密失败时报告 JSON 可达数 GB，
// BadPagesSnapshot 再整份复制一次 → 先 OOM 再谈导出。封顶后 BadCount 仍是真实
// 总数（bad_blocks），明细只保留前 1000 条供定位，并用 bad_pages_truncated 标记。
const maxBadPagesDetail = 1000

// addBadPage：记录坏页（v1.0.44 P2-2：原子计数 + 明细页号记录，报告输出 bad_pages 列表）
func (ri *RowIter) addBadPage(pageno int) {
	atomic.AddInt64(&ri.BadCount, 1)
	ri.badMu.Lock()
	if len(ri.badPages) < maxBadPagesDetail {
		ri.badPages = append(ri.badPages, pageno)
	} else {
		ri.badTruncated = true
	}
	ri.badMu.Unlock()
}

// BadPagesTruncated：明细是否被 maxBadPagesDetail 截断（v1.2.20）。
func (ri *RowIter) BadPagesTruncated() bool {
	ri.badMu.Lock()
	v := ri.badTruncated
	ri.badMu.Unlock()
	return v
}

// maxSegErrorsDetail：报告 segments_unreadable 明细上限（v1.2.20，按路径去重）。
// 段数 = 文件大小/1GB，正常不会超；封顶只为防御病态目录（如整目录无权限的
// 几百段大表），避免 report.json 膨胀——与 bad_pages 封顶（缺陷 B）同一思路。
const maxSegErrorsDetail = 50

// RecordSegError：记录打不开的段文件（并发安全；同一路径只记首条）。
func (ri *RowIter) RecordSegError(path string, errMsg string) {
	if ri == nil {
		return
	}
	ri.segErrMu.Lock()
	defer ri.segErrMu.Unlock()
	if ri.segErrors == nil {
		ri.segErrors = make(map[string]string)
	}
	if _, ok := ri.segErrors[path]; ok {
		return
	}
	if len(ri.segErrors) < maxSegErrorsDetail {
		ri.segErrors[path] = errMsg
	} else {
		ri.segErrTruncated = true
	}
}

// SegErrorsSnapshot：返回不可读段明细副本（报告用）。
func (ri *RowIter) SegErrorsSnapshot() (map[string]string, bool) {
	if ri == nil {
		return nil, false
	}
	ri.segErrMu.Lock()
	defer ri.segErrMu.Unlock()
	// v1.2.21：判空移进锁内，与 ToastFile.SegErrorsSnapshot 对齐（此前
	// len(segErrors) 在加锁前读取，依赖"只在流结束后调用"的隐含时序）。
	if len(ri.segErrors) == 0 {
		return nil, false
	}
	out := make(map[string]string, len(ri.segErrors))
	for k, v := range ri.segErrors {
		out[k] = v
	}
	return out, ri.segErrTruncated
}

// v1.2.20（缺陷 A / A2）：并行 worker 的系统性失败只提示一次。
//
// 三类失败的原因与处方不同，必须分开计数与告警，否则会把人往错方向带：
//   - 段打开失败（权限 / EIO / FD 上限）：一个段一旦打不开，该段全部页都跳过，
//     但**只应报一次**——按路径去重，跨 worker 也只一条；
//   - 单页读失败（坏扇区）：通常只影响个别页，进程级 once 足够；
//   - 解密失败（错 --enckey / --wallet-password）：会影响整表，必须单独文案。
var (
	segOpenWarned   sync.Map // key: 段路径
	pageReadWarned  sync.Once
	decryptWarned   sync.Once
	shortTailLogged sync.Map // key: 段路径，并行 worker 也只告警一次
)

func (ri *RowIter) recordShortTail(path string, pageno int) {
	if ri == nil {
		return
	}
	ri.badMu.Lock()
	if ri.shortTails == nil {
		ri.shortTails = map[int]bool{}
	}
	if ri.shortTails[pageno] {
		ri.badMu.Unlock()
		return
	}
	ri.shortTails[pageno] = true
	atomic.AddInt64(&ri.BadCount, 1)
	if len(ri.badPages) < maxBadPagesDetail {
		ri.badPages = append(ri.badPages, pageno)
	} else {
		ri.badTruncated = true
	}
	ri.badMu.Unlock()
	if _, loaded := shortTailLogged.LoadOrStore(path, struct{}{}); !loaded {
		logx.Logf("警告: 段文件 %s 第 %d 页为非零短尾残页，未扫描该页；已计入 bad_blocks/bad_pages", path, pageno)
	}
}

func (ri *RowIter) pageReadFailed(path string, pageno, n int, buf []byte, err error) {
	if err == io.EOF {
		return
	}
	if err == io.ErrUnexpectedEOF && n > 0 {
		if !ZeroPage(buf[:n]) {
			ri.recordShortTail(path, pageno)
		}
		return
	}
	ri.addBadPage(pageno)
	warnPageReadOnce(path, err)
}

// segErrRecorder：段打开失败记账接口（*RowIter 与 *ToastFile 均实现）。
// v1.2.20：open 失败从"stderr 一次性告警"升级为"告警 + 报告机读留痕"。
type segErrRecorder interface {
	RecordSegError(path string, errMsg string)
}

func warnSegOpenOnce(rec segErrRecorder, path string, err error) {
	if _, loaded := segOpenWarned.LoadOrStore(path, struct{}{}); !loaded {
		logx.Logf("警告: 段文件打开失败 %s: %v —— 该段全部页将跳过，导出会少行（请检查文件权限与 FD 上限 ulimit -n）", path, err)
	}
	if rec != nil {
		rec.RecordSegError(path, err.Error())
	}
}

func warnPageReadOnce(path string, err error) {
	pageReadWarned.Do(func() {
		logx.Logf("警告: 段文件读取失败 %s: %v —— 坏页已计入 bad_blocks/bad_pages，导出结果不完整（后续同类失败不再重复提示）", path, err)
	})
}

func warnDecryptOnce(err error) {
	decryptWarned.Do(func() {
		logx.Logf("警告: TDE 页解密失败: %v —— 该页已计入 bad_blocks/bad_pages；请核对 --enckey / --wallet-password 是否与源库密钥一致（错密钥会导致整表解密失败、导出 0 行）", err)
	})
}

// ---------- B12 修复：TDE 密文页轻量探测（不依赖 -tags tde 构建） ----------

// suspectCipherPage：单页密文启发式（v1.0.54 重写）。
//
// 旧判据「offset 64 起 16B 全 0 块 < 8 即密文」等价于「页内空闲 < 128B 即密文」，
// 而 fillfactor=100 的正常页填到装不下下一行为止、空闲常仅几十字节 —— 于是几乎
// 所有装满的表都被误报为「TDE 加密、输出不可信」（v1.0.53 实测：PG17 纯 ASCII 表
// 5/6 页误报、金仓 GBK 表 3/4 页误报）。
//
// 新判据以「数据区零字节密度」为主信号（实测标定）：
//   - 明文满页（8K，含 tuple 头/空值位图/空闲区）：零密度 0.07~0.31
//   - SM4 密文页：零密度 ≈ 0.004（1/256 随机分布）
//
// 并用「元组头可解析」排除明文低零密度页（bytea/压缩值等随机字节列），
// 避免把纯二进制内容的正常页误判成密文。
func suspectCipherPage(b []byte) bool {
	if len(b) < 80 {
		return false
	}
	// v1.0.49 修复（B1）：pd_lower/pd_upper 位于页头 offset 12/14，
	// 此前误读 offset 24/26（pd_prune_xid），导致真密文页漏报、静默导出垃圾。
	lower := int(b[12]) | int(b[13])<<8
	upper := int(b[14]) | int(b[15])<<8
	if ZeroPage(b) {
		return false // 空闲页/未初始化页：无数据也无密文
	}
	sane := (lower != 0 || upper != 0) && lower >= 28 && upper <= len(b) && lower <= upper
	var seg []byte
	if sane {
		// 有充足空闲区（≥128B）的页必然是明文：密文页整段数据都是随机字节，
		// 不会出现成片的 0 空闲区。
		if upper-lower >= 128 {
			return false
		}
		// PG 堆页元组自页尾向前存放：数据区为 [pd_upper, 页尾)，
		// 密文（offset 64 起加密）在该区间内表现为随机字节。
		start := upper
		if start < 64 {
			start = 64
		}
		seg = b[start:]
	} else {
		// 金仓 TDE 变体页头可为 0（pd_lower/pd_upper 均 0），整段都是密文。
		seg = b[64:]
	}
	if zeroRatio(seg) >= 0.02 {
		return false // 明文实测 ≥0.07，密文 ≈0.004，0.02 两侧各留 3.5x/5x 余量
	}
	// 低零密度但元组头自洽 → 明文（bytea/压缩列等随机字节内容），不是密文。
	if sane && hasSaneTuple(b, lower, upper) {
		return false
	}
	return true
}

// TupleSane：严格元组自洽性判定（错密钥/密文页检测用，不对数据放宽）。
// v1.0.54：从 tde_verify.go（-tags tde）下沉到公共文件——免费版的密文页探测同样需要。
// ncols < 0 表示列数未知；只有目录明确为零列时才接受 natts=0。
func TupleSane(raw []byte, ncols int) bool {
	if len(raw) < 24 {
		return false
	}
	// v1.4.3（六审 B3）：t_xmin=0（InvalidTransactionId）的"元组"在真实 heap
	// 中不存在——清空页碎片/损坏数据可能拼出自洽的假头。标准解析路径此前不
	// 拒绝，而 CLOG 又把 xid<3 当已提交 → 伪元组以活行导出（垃圾行混入）。
	// 零属性路径的 zeroAttrTupleSane 早有同一检查；回退线性扫描也显式跳过
	// txmin==0（v1.0.63 B-5），此处统一。
	if datatype.U32(raw, 0) == 0 {
		return false
	}
	infomask2 := datatype.U16(raw, 18)
	infomask := datatype.U16(raw, 20)
	natts := int(infomask2 & datatype.HEAP_NATTS_MASK)
	if ncols == 0 {
		if natts != 0 || !zeroAttrTupleSane(raw) {
			return false
		}
	} else if natts == 0 || natts > 1600 {
		return false
	}
	if ncols > 0 && natts > ncols+8 { // +8：ALTER TABLE 残留 att 容差
		return false
	}
	hoff := int(raw[22])
	bm := 0
	if infomask&0x0001 != 0 { // datatype.HEAP_HASNULL
		bm = (natts + 7) / 8
	}
	want := (23 + bm + 7) &^ 7
	if hoff < want || hoff > want+8 || hoff > len(raw) {
		return false
	}
	return true
}

func zeroAttrTupleSane(raw []byte) bool {
	if len(raw) < HEAP_TUPLE_HEADER_SIZE || datatype.U16(raw, 18)&datatype.HEAP_NATTS_MASK != 0 {
		return false
	}
	infomask := datatype.U16(raw, 20)
	return raw[22] == (HEAP_TUPLE_HEADER_SIZE+7)&^7 &&
		datatype.U32(raw, 0) != 0 && datatype.U16(raw, 16) != 0 &&
		datatype.U16(raw, 18)&^uint16(0x0600) == 0 &&
		infomask&^uint16(0xFF0F) == 0 && infomask&(0x0001|0x0008) == 0
}

// ZeroPage：整页是否全 0（未使用的页/损坏页）。
func ZeroPage(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// zeroRatio：切片内零字节占比。
func zeroRatio(b []byte) float64 {
	if len(b) == 0 {
		return 1
	}
	z := 0
	for _, c := range b {
		if c == 0 {
			z++
		}
	}
	return float64(z) / float64(len(b))
}

// hasSaneTuple：页内是否存在可解析的行（用于区分「密文」与「明文随机字节内容」）。
// 只看 item 指针对应的元组头自洽性，不做完整解码。
//
// 判据：≥2 个元组头自洽即认为明文（真密文页的乱码指针偶然命中 1 次的概率不低，
// 命中 2 次极低）；页内只有 1 个候选元组时，命中 1 次即可。
func hasSaneTuple(b []byte, lower, upper int) bool {
	if lower <= 0 || upper > len(b) || lower > upper {
		return false
	}
	sane, cand := 0, 0
	for i := 0; cand < 16 && lower >= 24+4*(i+1); i++ { // 最多看 16 个行指针，保持探测开销恒定
		raw := uint32(datatype.U16(b, 24+4*i)) | uint32(datatype.U16(b, 24+4*i+2))<<16
		if (raw>>15)&0x03 != ITEMID_NORMAL {
			continue
		}
		cand++
		off := int(raw & 0x7FFF)
		ln := int((raw >> 17) & 0x7FFF)
		if ln < 24 || off < 24 || off+ln > len(b) {
			continue
		}
		if TupleSane(b[off:off+ln], -1) {
			sane++
			if sane >= 2 {
				return true
			}
		}
	}
	return sane == 1 && cand == 1
}

// probeTableCipher：对表数据文件前 32 页采样，返回 (检查页数, 疑似密文页数)。
// path 支持多段文件（SegFiles 模式）与单文件。
func probeTableCipher(path string, pageSize int) (int, int) {
	if path == "" || pageSize < 1024 {
		return 0, 0
	}
	checked, suspect := 0, 0
	for _, seg := range SegFiles(path) {
		f, err := os.Open(seg)
		if err != nil {
			continue
		}
		buf := make([]byte, pageSize)
		for i := 0; i < 32; i++ {
			n, err := readFullPage(f, buf)
			if err != nil {
				break
			}
			if suspectCipherPage(buf[:n]) {
				suspect++
			}
			checked++
		}
		f.Close()
		if checked >= 32 {
			break
		}
	}
	return checked, suspect
}

// SuspectCipherTable：表数据文件是否呈密文特征（采样页过半可疑）。
// v1.2.7 导出（F2-1）：加密表（含表空间级透明加密）的页内容是密文，字节分布近似
// 随机，对它做编码投票没有意义——实测一页噪声即可命中 GBK 特征，把整表中文按 GBK
// 解码成乱码（md5 DIFF、退出码 0、无告警）。调用方据此跳过表级编码精化与库级采样。
// 阈值取「过半」而非「任一页」：普通表偶有一两页含二进制大字段，不应被误判为加密。
func SuspectCipherTable(path string, pageSize int) bool {
	checked, suspect := probeTableCipher(path, pageSize)
	return checked > 0 && suspect*2 >= checked
}

// WarnIfCipherPages：密文页告警（B12）。v1.0.46 从"仅 0 行"扩展到所有无解密器的输出场景
// （--count / --data / --sql），因为加密表解不出正确行结构时可能给出少量假行（实测金仓加密
// TOAST 表 10 行在无密钥时统计为 1 行、加密表错密钥时导出 2 行垃圾），静默比 0 行更危险。
func WarnIfCipherPages(ri *RowIter, ps int, dec PageDecryptor, rows int64) {
	if ri == nil || dec != nil || ri.Path == "" {
		return
	}
	checked, suspect := probeTableCipher(ri.Path, ps)
	if checked < 1 || suspect == 0 {
		return
	}
	name := ri.Path
	if ri.TM != nil {
		name = ri.TM.FullName()
	}
	if rows == 0 {
		// v1.0.62（P3）：免费版二进制 strings 审计要求 0 处 "TDE" 字面量，
		// 提示语改用"表/表空间透明加密"的中文表述（参数名本身不含该词，可保留）。
		logx.Logf("警告: 表 %s 导出 0 行但 %d/%d 个数据页呈密文特征——可能是透明加密表且未提供密钥/密钥无效（--enckey 或 --wallet-password），或表为空/全部已删除，请核实", name, suspect, checked)
		return
	}
	// v1.2.2 修复（BUG-7）：文案此前写「当前输出 %d 行不可信」，其中 %d 是
	// 密文被当明文解析出来的垃圾行数（实测 200 行的加密表只解析出 3 行），
	// 用户会误以为表里只有 3 行数据。改为明确说明这是「解析出的乱码行数」，
	// 并提示真实行数需解密后确认。
	logx.Logf("警告: 表 %s 有 %d/%d 个数据页呈密文特征（疑透明加密表且未提供密钥），"+
		"已解析出的 %d 行均为乱码、不可信（真实行数需解密后确认）；"+
		"请提供 --enckey/--wallet-password 或使用含离线解密能力的构建", name, suspect, checked, rows)
}

// BadPagesSnapshot：返回坏页明细副本（报告用）
func (ri *RowIter) BadPagesSnapshot() []int {
	ri.badMu.Lock()
	out := make([]int, len(ri.badPages))
	copy(out, ri.badPages)
	ri.badMu.Unlock()
	return out
}

// ToastMissing / ToastCorrupt：TOAST 损坏计数（v1.0.44 P2-3，报告用；无 TOAST 时为 0）
func (ri *RowIter) ToastMissing() int64 {
	n := atomic.LoadInt64(&ri.OrphanExtMissing) // v1.4.3（六审 B2）：孤外置指针缺失
	if ri.Toast == nil {
		return n
	}
	return n + atomic.LoadInt64(&ri.Toast.MissingCount)
}

func (ri *RowIter) ToastCorrupt() int64 {
	if ri.Toast == nil {
		return 0
	}
	return atomic.LoadInt64(&ri.Toast.CorruptCount)
}

func (ri *RowIter) HasExternalToast() bool {
	if ri.Toast == nil || !ri.Toast.RequireDecryptor {
		return false
	}
	atomic.StoreInt64(&ri.Toast.KeyMissingCount, 0)
	c := buildFmtCtx(ri.TM, fmtSQL, false, nil, ",")
	emit := func(string) bool { return atomic.LoadInt64(&ri.Toast.KeyMissingCount) == 0 }
	found, _ := ri.probeStandard()
	if found {
		if ri.Parallel > 1 {
			ri.streamStdParallel(c, emit)
		} else {
			ri.streamStdSerial(c, emit)
		}
	} else if ri.Parallel > 1 {
		ri.streamScanParallel(c, emit)
	} else {
		ri.streamScanSerial(c, emit)
	}
	return atomic.LoadInt64(&ri.Toast.KeyMissingCount) > 0
}

// iterTuples 返回 (元组列表, 页布局及 ItemId 结构是否合法)。
// v1.0.55（B1）：此前用 nil 同时表达三种含义——布局非法（真坏页）、全零页、
// 布局合法但页内无可见元组——调用点把 nil 一律记为坏页，导致 VACUUM 后的
// 合法空页（lower=24/upper=8192、行指针为 0，页头完全自洽）被误报
// 「损坏数据块」并拉低 verdict（实测 2 万行删半 + VACUUM 误报 102 坏页）。
// 现拆分为双返回值：布局非法且非全零页，或布局可识别但 ItemId/候选元组结构
// 非法，才算坏页；全零页、合法空页（含「有布局但 0 个 NORMAL 行指针」）以及
// 仅含合法死行/非 NORMAL ItemId 的页面都按正常页处理。
// 布局可识别但 NORMAL ItemId 越界/重叠，或候选元组解析失败时同样返回 false，
// 由实际扫描路径按页记账一次；预扫不得记账，避免与正式扫描重复计数。
func (ri *RowIter) IterTuples(pageno int, page []byte) ([][2]interface{}, bool) {
	lay := TryStandardLayout(page, ri.PageSize)
	if lay == nil {
		lay = TryAutoLayout(page, ri.PageSize)
	}
	if lay == nil {
		return nil, false
	}
	var out [][2]interface{}
	lower := int(lay.Lower)
	nExpected := physicalNatts(ri.TM)
	var occupied [][2]int
	structurallyBad := false
	for i := 0; lay.HeaderEnd+4*i+4 <= lower; i++ {
		rawID := uint32(datatype.U16(page, lay.HeaderEnd+4*i)) | uint32(datatype.U16(page, lay.HeaderEnd+4*i+2))<<16
		off := int(rawID & 0x7FFF)
		flags := (rawID >> 15) & 0x03
		ln := int((rawID >> 17) & 0x7FFF)
		end := off + ln
		// 非 NORMAL ItemId（重定向/未使用）没有可解析的元组载荷，不能因
		// 其偏移/长度为零而误报损坏。
		if flags != ITEMID_NORMAL {
			continue
		}
		if ln < HEAP_TUPLE_HEADER_SIZE || off < int(lay.Upper) || end > int(lay.Special) {
			structurallyBad = true
			continue
		}
		overlap := false
		for _, r := range occupied {
			if off < r[1] && end > r[0] {
				overlap = true
				break
			}
		}
		if overlap {
			structurallyBad = true
			continue
		}
		occupied = append(occupied, [2]int{off, end})
		tup := ParseTuple(page[off:end], ri.PGVersion)
		if tup == nil || !tup.admissionSane(nExpected) {
			structurallyBad = true
			continue
		}
		out = append(out, [2]interface{}{i, tup})
	}
	return out, !structurallyBad
}

// buildRow：把已解析的元组转成输出行。
//
// v1.0.62（P3）语义澄清：posTag 第二项有两种来源，输出格式相同但含义不同——
//   - ItemId 路径（streamStd*）：posTag[1] = line pointer 序号（1 基，与 PG 的
//     ctid 第二项一致，可直接用于 WHERE ctid='(p, n)'；v1.4.2 修正了此前输出
//     0 基下标导致首个 ItemId 显示为 (page,0) 的缺陷）；
//   - 线性扫描回退（streamScan*）：页布局不可识别，ItemId 数组不可用，
//     posTag[1] = 元组在页内的**字节偏移**，仅用于定位，不能当 itemid 查询。
//
// 两种形态都保留原输出格式（"-- DELETED ctid=(p,n)"），避免破坏既有解析脚本；
// 扫描回退首次触发时打一条提示，避免现场把字节偏移误当 itemid。
func (ri *RowIter) buildRow(tup *HeapTuple, posTag [2]int) *Row {
	// v1.2.1：审计模式（--deleted / --only-deleted）下 hint 缺失按宽口径算疑似死行
	audit := ri.IncludeDel || ri.OnlyDeleted
	deleted, certain := tup.IsDeletedCLog(ri.Clog)
	live := tup.IsLiveCLog(ri.Clog, audit)

	// "确定已删除" 才算真死行；certain=false 时 deleted 只是启发式猜测，
	// 只有审计模式才把它当死行候选。
	definitelyDeleted := deleted && certain
	// v1.2.2 修复（BUG-10）：疑似删除（deleted=true && certain=false）此前在
	// --only-deleted 下会被打上 "-- DELETED" 标记，而同样的行在默认/--deleted
	// 模式下却不打标记 —— 同一物理行在三种模式下标记不一致，下游按标记去重
	// 或判断死活就会出错。现单独建模，并与 definitelyDeleted 一起参与标记。
	suspectedDeleted := deleted && !certain

	if !live && !deleted {
		// 元组不可见且不算死行 = 回滚残留（插入已回滚），直接跳过。
		// v1.2.2 修复：原判据用 tup.IsLiveCLog(nil, false) 为真才计数，但该函数
		// 开头同样命中 isInsertAborted() 返回 false，两条路径互斥 → 计数器恒为 0，
		// 自检文案里的"剔除 hint-only 会误导的行"永远显示 0。
		// 正确语义：本分支被 CLOG 剔除，而若只看 hint（不看 CLOG）会把它当活行，
		// 即 Clog!=nil && Available() 且非插入回滚残留，就该计入。
		if ri.Clog != nil && ri.Clog.Available() && !tup.isInsertAborted() {
			atomic.AddInt64(&ri.ClogKilledTuples, 1)
		}
		return nil
	}
	// v1.2.1：hint 缺失 + 无 CLOG 可判 —— 结论来自启发式，计入不确定数
	if !certain {
		atomic.AddInt64(&ri.UncertainTuples, 1)
	}
	// 自检：hint 缺失意味着可见性结论来自启发式，统计占比供告警。
	if tup.HintMissing() {
		atomic.AddInt64(&ri.HintMissingTuples, 1)
	}
	// 只有「确定已删除」才在主导出路径被过滤掉；疑似删除按活行导出（防丢行）。
	if !ri.IncludeDel && definitelyDeleted {
		return nil
	}
	// --only-deleted：确定删除 + 疑似删除都输出（审计要宽口径）
	if ri.OnlyDeleted && !deleted {
		return nil
	}
	// 行内列数：金仓与 PG 均为 t_infomask2 低 11 位（PG 源码 HeapTupleHeaderGetNatts
	// = t_infomask2 & 0x07FF，实测 V8/V9/PG12-18 一致）。金仓 ALTER 残留幽灵 att 行
	// （attnum 超出数据行实际列数）时，行内列数 < catalog 列数，必须按行内列数截断，
	// 否则位图/值区错位导致丢行。
	natts := tup.NAttrs
	colLengths := buildColLengths(ri.TM)
	nulls := tup.GetNulls()
	var fields []*[]byte
	var badCol int
	if natts > 0 && natts < len(colLengths) {
		// v1.4.3（四审 P1）：PG11+ atthasmissing。ADD COLUMN ... DEFAULT 不重写旧行，
		// 旧行 natts 小于目录列数；尾列的值由 pg_attribute.attmissingval 的快照默认值
		// 决定（服务端读旧行时同样补该值），而非 NULL。先按行内布局解析前 natts 列，
		// 再把其后列按 Missing 补齐（无 Missing 的仍为 NULL）。金仓（PG9.6 内核）
		// 无此机制，Missing 恒 nil，行为与旧版一致。
		fields, badCol = datatype.ExtractFieldsDirectEx(tup.Raw, tup.THoff, nulls, colLengths[:natts])
		full := make([]*[]byte, len(colLengths))
		copy(full, fields)
		for i := natts; i < len(full) && i < len(ri.TM.Columns); i++ {
			if m := ri.TM.Columns[i].Missing; len(m) > 0 {
				full[i] = &m
			}
		}
		fields = full
	} else {
		fields, badCol = datatype.ExtractFieldsDirectEx(tup.Raw, tup.THoff, nulls, colLengths)
	}
	if badCol >= 0 {
		// v1.2.13：列头越界/非法 → 该列及后续列已降级为 NULL。旧实现此路径
		// 完全静默（无日志、report bad_blocks 仍为 0），回灌成功但值已丢失。
		// 这里按表计数，由导出收尾统一告警并计入报告。
		atomic.AddInt64(&ri.TruncRows, 1)
		for {
			old := atomic.LoadInt32(&ri.TruncFirstCol)
			if old >= 0 && int(old) <= badCol {
				break
			}
			if atomic.CompareAndSwapInt32(&ri.TruncFirstCol, old, int32(badCol)) {
				break
			}
		}
	}
	values := decodeFields(fields, ri.TM, ri.Toast, &ri.OrphanExtMissing)
	atomic.AddInt64(&ri.ProgressRows, 1) // v1.0.40 --progress
	// v1.2.2 修复（BUG-10）：标记规则按「模式族」统一，而非按 single flag 分裂。
	//
	// 旧实现的矛盾：默认/--deleted 下 certain=false 的行不打标记，而
	// --only-deleted 下同一物理行却打 "-- DELETED" → 同一行在同为审计语义的
	// 两个模式下标记不一致（实测 delt 表：--deleted 得 5 行全无标记、
	// --only-deleted 得 2 行带标记，下游按标记去重必错）。
	//
	// 现在的规则：
	//   主导出（audit=false）：一律不打标记。hint 缺失的行按活行导出，
	//     它是"可能是活行"的数据，标成死行会让用户误删（保持 v1.2.1 语义，
	//     单测 TestB19UncertainCount 亦锁定此行为）。
	//   审计（audit=true，即 --deleted / --only-deleted）：确定删除打
	//     "-- DELETED"，疑似删除打 "-- SUSPECTED_DELETED"，两模式完全一致。
	// 两者 Deleted 均为 true，旧解析脚本按 Deleted 处理仍然兼容。
	marked := audit && (definitelyDeleted || suspectedDeleted)
	return &Row{
		// v1.2.20（冗余清理）：删除手写 itoa，统一 strconv.Itoa
		CTID:    fmt.Sprintf("(%d,%d)", posTag[0], posTag[1]),
		Deleted: marked,
		Suspect: marked && suspectedDeleted,
		Values:  values,
	}
}

// ---------- 流式格式化输出（v1.0.30：worker 内 解析→转义→产出字符串 + 页序窗口转发） ----------
// 内存 O(窗口×并行度)，消除全量收集；输出行序=页序，与历史串行逐字节一致（md5 不变）

// fmtCtx：预计算的格式化上下文（只读，worker 共享安全）
type fmtMode int

const (
	fmtSQL fmtMode = iota
	fmtCSV
	fmtText // v1.1.1：COPY text 格式（制表符分隔 + 反斜杠转义 + \N 表 NULL）
)

type fmtCtx struct {
	mode     fmtMode
	complete bool
	delim    string
	liveCols []ColumnDef
	outIdx   []int
	target   string
	verb     string
	colStr   string
	// overriding：v1.0.63（B-8）表内含 GENERATED ALWAYS AS IDENTITY 列时必须带
	// `OVERRIDING SYSTEM VALUE`，否则显式导入主键值直接报
	// "cannot insert a non-DEFAULT value into column"。CSV/\copy 路径无需（COPY 不受限）。
	overriding string
	batch      bool // v1.0.38：多值 INSERT 模式，formatRow 输出 VALUES 元组（不含 INSERT 头）
	defaults   bool // 零列表必须逐行使用 DEFAULT VALUES，不能合成 VALUES 元组
}

// OrderedFields：把 --fields 的用户顺序归一为「实际存在且去重」的列名序列。
//
// v1.4.2（审计 P1-2）：数据输出（outIdx）、CSV 表头与导入脚本的 \copy 列清单
// 必须共用同一份有序投影，否则 --fields b,a 会让数据按 b,a 输出而脚本按
// (b,a) 却对不上表列顺序以外的场景产生错列。返回值 nil 表示未指定 --fields。
func OrderedFields(tm *TableMeta, fields []string) []string {
	if fields == nil || tm == nil {
		return nil
	}
	live := make(map[string]bool, len(tm.Columns))
	for _, c := range tm.Columns {
		if !c.Dropped && c.AttGenerated != "v" {
			live[c.Name] = true
		}
	}
	out := make([]string, 0, len(fields))
	seen := make(map[string]bool, len(fields))
	for _, f := range fields {
		if f == "" || seen[f] || !live[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	return out
}

func buildFmtCtx(tm *TableMeta, mode fmtMode, completeInsert bool, fields []string, delimiter string) *fmtCtx {
	liveCols := make([]ColumnDef, 0)
	for _, c := range tm.Columns {
		// v1.0.64 修复（E-1）：虚拟生成列不进 INSERT 列清单（无数据可插）
		if !c.Dropped && c.AttGenerated != "v" {
			liveCols = append(liveCols, c)
		}
	}
	outIdx := make([]int, 0)
	if fields != nil {
		// v1.4.2 修复（审计 P1-2）：旧实现按列集合过滤、始终按表顺序输出，而
		// 导入脚本按用户给定顺序生成列清单（--fields b,a → \copy t (b,a)），
		// 类型兼容时会静默灌错列。现按用户给定顺序投影。
		idxByName := make(map[string]int, len(liveCols))
		for i, c := range liveCols {
			if _, ok := idxByName[c.Name]; !ok {
				idxByName[c.Name] = i
			}
		}
		seen := make(map[int]bool, len(fields))
		for _, f := range fields {
			if i, ok := idxByName[f]; ok && !seen[i] {
				outIdx = append(outIdx, i)
				seen[i] = true
			}
		}
	} else {
		for i := range liveCols {
			outIdx = append(outIdx, i)
		}
	}
	c := &fmtCtx{mode: mode, complete: completeInsert, delim: delimiter, liveCols: liveCols, outIdx: outIdx}
	if mode == fmtSQL {
		c.verb = "INSERT INTO"
		c.target = QuoteName(tm.Schema) + "." + QuoteName(tm.RelName)
		c.defaults = len(liveCols) == 0 && len(outIdx) == 0
		if completeInsert && !c.defaults {
			quoted := make([]string, len(outIdx))
			for i, idx := range outIdx {
				quoted[i] = QuoteName(liveCols[idx].Name)
			}
			c.colStr = "(" + strings.Join(quoted, ", ") + ")"
		}
		for _, idx := range outIdx {
			if liveCols[idx].Identity == "a" {
				c.overriding = " OVERRIDING SYSTEM VALUE"
				break
			}
		}
	}
	return c
}

func (c *fmtCtx) headerLine() string {
	if c == nil || c.mode != fmtCSV {
		return ""
	}
	names := make([]string, len(c.outIdx))
	for i, idx := range c.outIdx {
		names[i] = csvField(c.liveCols[idx].Name, c.delim)
	}
	return strings.Join(names, c.delim)
}

// formatRow：把一行格式化为输出字符串（SQL INSERT 或 CSV 行），逻辑与 v1.0.29 ToSQL/ToData 逐字节一致
func (c *fmtCtx) formatRow(row *Row) string {
	if c.defaults {
		stmt := c.verb + " " + c.target + c.overriding + " DEFAULT VALUES;"
		if row.Deleted {
			stmt = delMark(row) + "\n" + stmt
		}
		return stmt
	}
	if c.mode == fmtCSV {
		parts := make([]string, len(c.outIdx))
		for i, idx := range c.outIdx {
			if row.Values[idx] == nil || isToastPlaceholder(row.Values[idx]) {
				parts[i] = "\\N"
			} else {
				v := *row.Values[idx]
				if datatype.MysqlBitOIDs[c.liveCols[idx].TypeOID] {
					v = datatype.BitBinToHex(v)
				}
				// v1.2.6（P2）：CSV 无法转义 "char" 的 NUL/高位字节，计数供收尾告警
				// v1.2.8（P2）：判定扩到 char 容器（数组元素/域/复合字段），否则这三类载体零告警
				if datatype.CharContainerRisk(c.liveCols[idx].TypeOID, v) {
					datatype.RecordCharHighByte()
				}
				parts[i] = csvField(v, c.delim)
			}
		}
		return strings.Join(parts, c.delim)
	}
	if c.mode == fmtText {
		// v1.1.1：COPY text 格式。与服务端 COPY ... FORMAT text 逐字节对齐：
		// 仅转义 \b \t \n \v \f \r 与反斜杠共 7 种（实测 PG17/金仓，其余控制字符原样输出），
		// 不加引号包裹，NULL 记作 \N（字面量 \N 因反斜杠双写而天然区分）。
		parts := make([]string, len(c.outIdx))
		for i, idx := range c.outIdx {
			if row.Values[idx] == nil || isToastPlaceholder(row.Values[idx]) {
				parts[i] = `\N`
			} else {
				v := *row.Values[idx]
				if datatype.MysqlBitOIDs[c.liveCols[idx].TypeOID] {
					v = datatype.BitBinToHex(v)
				}
				// v1.2.6（P2）：text 同 CSV——仅转义 7 种控制字符，NUL/高位字节无法表达
				// v1.2.8（P2）：判定扩到 char 容器（数组元素/域/复合字段）
				if datatype.CharContainerRisk(c.liveCols[idx].TypeOID, v) {
					datatype.RecordCharHighByte()
				}
				parts[i] = textField(v, c.delim)
			}
		}
		return strings.Join(parts, c.delim)
	}
	vals := make([]string, len(c.outIdx))
	for i, idx := range c.outIdx {
		if row.Values[idx] != nil {
			vals[i] = *row.Values[idx]
		}
	}
	sqlVals := make([]string, len(vals))
	for i, v := range vals {
		if row.Values[c.outIdx[i]] == nil || isToastPlaceholder(row.Values[c.outIdx[i]]) {
			sqlVals[i] = "NULL"
		} else {
			sqlVals[i] = sqlQuote(v, &c.liveCols[c.outIdx[i]])
		}
	}
	// v1.0.38：多值 INSERT 批模式——live 行输出 VALUES 元组，deleted 行输出完整单条
	// v1.2.2（BUG-10）：标记区分「确定删除」与「疑似删除」，避免把启发式猜测
	// 当成权威结论呈现给用户。
	if c.batch {
		if row.Deleted {
			return delMark(row) + "\n" + c.verb + " " + c.target + " " + c.colStr + c.overriding + " VALUES (" + strings.Join(sqlVals, ", ") + ");"
		}
		return "(" + strings.Join(sqlVals, ", ") + ")"
	}
	stmt := c.verb + " " + c.target + " " + c.colStr + c.overriding + " VALUES (" + strings.Join(sqlVals, ", ") + ");"
	if row.Deleted {
		stmt = delMark(row) + "\n" + stmt
	}
	return stmt
}

// delMark：死亡行注释前缀（v1.2.2）。
//
// 确定已删除沿用历史格式 "-- DELETED ctid=(p,n)"，不破坏既有解析脚本；
// 疑似已删除用 "-- SUSPECTED_DELETED ctid=(p,n)"，提示结论来自启发式
// （xmax!=0 但 hint 缺失、无 CLOG 可判），建议加 --clog 复核。
func delMark(row *Row) string {
	if row.Suspect {
		return "-- SUSPECTED_DELETED ctid=" + row.CTID
	}
	return "-- DELETED ctid=" + row.CTID
}

// pageCount：主表完整页数（多段文件总和，整除）
// v1.0.56（R3）：与 segReadAt/扫描 worker 共享按实际文件大小推导的段边界表
func (ri *RowIter) PageCount() int {
	return buildSegPageTableFromPaths(ri, SegFiles(ri.Path), ri.PageSize).Total
}

// ---------- 多段文件（>1GB 续段 .1/.2/...）支持（v1.0.30） ----------
// PG 单段文件字节上限恒为 1GB（RELSEG_SIZE = 0x40000000/BLCKSZ），
// 故每段页数随页大小变化：8K=131072 页、16K=65536 页、32K=32768 页。
// v1.0.49 修复：此前硬编码 131072（8K 页），16K/32K 页 + >1GB 表 + --parallel 时段映射错乱。
func relSegPagesOf(pageSize int) int {
	if pageSize <= 0 {
		return 131072
	}
	return 0x40000000 / pageSize
}

// SegFiles：主文件 + 续段文件列表（按目录项一次性枚举，含中间缺口检测）。
// v1.0.60 修复（P2-12）：旧实现遇第一个缺失段即 break —— 段文件中间缺失
// （取证拷贝不全/被裁剪）时后续段被静默忽略，导出静默截断且 exit 0。
// 现按目录项枚举全部 <base>.<N>，缺号即告警；结果按路径缓存（运行期目录不变，
// 而 SegFiles 被每个 worker 反复调用）。
var segFilesCache sync.Map // path → []string

// SegFiles 保留原有调用约定；底层错误由 SegFilesWithError 提供。兼容包装器
// 只记录告警并回退到主路径，避免大规模修改现有调用方。
func SegFiles(path string) []string {
	if v, ok := segFilesCache.Load(path); ok {
		return v.([]string)
	}
	files, err := SegFilesWithError(path)
	if err != nil {
		logx.Logf("警告: 枚举段文件失败 %s: %v —— 仅尝试主文件，导出可能不完整", path, err)
		return []string{path}
	}
	return files
}

// SegFilesWithError：主文件 + 续段文件列表，并传播 stat/readdir 错误。
func SegFilesWithError(path string) ([]string, error) {
	if v, ok := segFilesCache.Load(path); ok {
		return v.([]string), nil
	}
	files, err := buildSegFilesWithError(path)
	if err != nil {
		return nil, err
	}
	segFilesCache.Store(path, files)
	return files, nil
}

func buildSegFiles(path string) []string {
	files, err := SegFilesWithError(path)
	if err != nil {
		logx.Logf("警告: 枚举段文件失败 %s: %v", path, err)
	}
	return files
}

func buildSegFilesWithError(path string) ([]string, error) {
	segs := map[int]string{0: path}
	if fi, err := os.Stat(path); err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("stat 主文件 %s: %w", path, err)
		}
		delete(segs, 0)
	} else if !fi.Mode().IsRegular() {
		delete(segs, 0)
	}
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("readdir 段目录 %s: %w", dir, err)
	}
	for _, e := range ents {
		n := e.Name()
		if n == base || !strings.HasPrefix(n, base+".") {
			continue
		}
		suf := n[len(base)+1:]
		idx, err := strconv.Atoi(suf) // 排除 _fsm/_vm/_init 等非数字后缀
		if err != nil || idx <= 0 {
			continue
		}
		segs[idx] = filepath.Join(dir, n)
	}
	if len(segs) == 0 {
		return []string{path}, nil
	}
	maxIdx := 0
	for k := range segs {
		if k > maxIdx {
			maxIdx = k
		}
	}
	for i := 0; i <= maxIdx; i++ {
		if _, ok := segs[i]; !ok {
			// v1.2.20 修正（新发现 C）：旧文案说"从此处起数据不可读、导出会少行"，与实现
			// 不符——缺口之后的段仍会进 out 且能正常读出（buildSegPageTableFromPaths 按
			// 实际存在的段累加页号）。真实后果有两条：① 缺口段自身的数据丢失；
			// ② 缺口之后的全局页号整体前移，--deleted/--only-deleted 注释里的 CTID
			// 页号偏移（仅定位提示不准，数据本身正确）。
			logx.Logf("警告: 段文件缺失 %s.%d（后续段 .%d 存在）——缺口段自身数据丢失，缺口之后的行数据仍会正常读取，但总行数可能少于 catalog；缺口之后的 CTID 页号将整体前移（仅 --deleted/--only-deleted 注释受影响），请确认数据目录完整性", path, i, maxIdx)
			break
		}
	}
	out := make([]string, 0, len(segs))
	for i := 0; i <= maxIdx; i++ {
		if p, ok := segs[i]; ok {
			out = append(out, p)
		}
	}
	return out, nil
}

// segPos：全局页号 → (段索引, 段内页号)；段边界按实际页大小计算（v1.0.49）
// v1.0.56（R3）后仅作为 segPageTable 不可用时的兜底；主路径统一走按实际
// 文件大小推导的段边界表（见 segPageTable）。
func segPos(pageno, pageSize int) (int, int) {
	segPages := relSegPagesOf(pageSize)
	return pageno / segPages, pageno % segPages
}

// segPageTable：按【实际文件大小】累计的段边界表（v1.0.56 R3 修复）。
// 旧实现双套推导并存：pageCount 按各段实际文件大小求和，segPos 按均匀容量
// （RELSEG_SIZE/pageSize）映射全局页号。健康库两者一致（PG 段 N 写满才建
// 段 N+1），但段文件残缺/复制不完整/金仓变长段场景下两者错位——segPos 把
// 页号路由到错误的文件偏移，pageCount 却计入实际页数，出现错读或漏读。
// 统一为一张按实际大小累计的表，页号定位与页数统计共享同一推导。
// SegPageTable：多段文件（1GB 分段）的全局页号 → (段文件, 段内页号) 映射表。
type SegPageTable struct {
	Paths      []string
	Base       []int // 每段起始全局页号（按实际页数累计）
	Pages      []int // 每段实际完整页数
	Total      int
	ShortTails []ShortTailPage // 所有非零残页；不属于 Total，也不参与完整页扫描
}

// ShortTailPage 描述一个不能扫描的短尾残页。Page 是该段之后的全局页号，
// Path 用于告警定位。并行扫描为每项发送独立哨兵，避免多段残页相互覆盖。
type ShortTailPage struct {
	Page int
	Path string
}

func BuildSegPageTable(path string, pageSize int) *SegPageTable {
	return buildSegPageTableFromPaths(nil, SegFiles(path), pageSize)
}

func buildSegPageTableFromPaths(rec segErrRecorder, paths []string, pageSize int) *SegPageTable {
	st := &SegPageTable{}
	if pageSize <= 0 {
		return st
	}
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			// v1.2.20（T-2）：SegFiles 已滤掉 ENOENT，走到这里只剩 EACCES 父目录/
			// ESTALE/竞态删除等罕见错误。不能 continue——无法得知该段页数，跳过
			// 会让后续段 Base 前移：TOAST 指针错位读、主表静默漏段（比单段失败
			// 重一个量级）。宁可少读不可错读：记账（→ segments_unreadable →
			// verdict fail）后截断链。
			warnSegOpenOnce(rec, p, err)
			break
		}
		n := int(fi.Size() / int64(pageSize))
		// 零页段仍占位，保证 Paths/Base 下标与原始 segPaths 恒为 1:1。
		st.Paths = append(st.Paths, p)
		st.Base = append(st.Base, st.Total)
		st.Pages = append(st.Pages, n)
		st.Total += n
		if remainder := fi.Size() % int64(pageSize); remainder > 0 {
			tail := make([]byte, remainder)
			if f, err := os.Open(p); err == nil {
				read, rerr := f.ReadAt(tail, int64(n*pageSize))
				f.Close()
				if (rerr == nil || rerr == io.EOF) && read > 0 && !ZeroPage(tail[:read]) {
					st.ShortTails = append(st.ShortTails, ShortTailPage{
						Page: st.Base[len(st.Base)-1] + n,
						Path: p,
					})
				}
			}
		}
	}
	return st
}

// locate：全局页号 → (段索引, 段内页号)；pageno 超界时返回最后一段
func (st *SegPageTable) Locate(pageno int) (int, int) {
	if st == nil || len(st.Base) == 0 {
		return 0, pageno
	}
	for i := len(st.Base) - 1; i >= 0; i-- {
		if pageno >= st.Base[i] {
			return i, pageno - st.Base[i]
		}
	}
	return 0, pageno
}

// probeRowValid：轻量判定行是否含有效值（NULL/空串/TOAST 缺失列之外任一列有值）
// 与 rowHasValid(decodeFields 后) 语义一致：NULL→无效；空串("")→无效；__TOAST_MISSING__→无效
func (ri *RowIter) probeRowValid(tup *HeapTuple) bool {
	natts := tup.NAttrs
	expected := physicalNatts(ri.TM)
	colLengths := buildColLengths(ri.TM)
	if natts == 0 {
		return expected == 0 && zeroAttrTupleSane(tup.Raw)
	}
	if expected >= 0 && natts > expected {
		return false
	}
	if natts < len(colLengths) {
		colLengths = colLengths[:natts]
	}
	nulls := tup.GetNulls()
	raw := tup.Raw
	base := tup.THoff
	nraw := len(raw)
	pos := 0
	for i, item := range colLengths {
		align := datatype.LayoutAlign(item.AttLen, item.AttAlign)
		// v1.0.64 修复（E-1）：虚拟生成列不落盘，不消费字节（槽位保留对齐 nulls 下标）
		if item.Virtual {
			continue
		}
		if i < len(nulls) && nulls[i] {
			continue
		}
		if item.IsVarlena {
			kind0, _, _, _ := datatype.VarlenaParse(raw, base+pos)
			if kind0 == "" || ((kind0 == datatype.VARLENA_4B || kind0 == datatype.VARLENA_4BC) && align > 1 && (pos&(align-1)) != 0) {
				if align > 1 {
					pos = (pos + align - 1) &^ (align - 1)
				}
			}
			offset := base + pos
			if offset >= nraw {
				return false
			}
			kind, total, _, _ := datatype.VarlenaParse(raw, offset)
			switch kind {
			case datatype.VARLENA_EXTERNAL:
				if offset+datatype.KB_EXTERNAL_SIZE <= nraw {
					ext := datatype.ParseExternalPointer(raw, offset)
					if ext != nil && ri.Toast != nil {
						if _, ok := ri.Toast.PosIndex[ext.ValueID]; !ok {
							pos += datatype.KB_EXTERNAL_SIZE
							continue // TOAST 缺失 → 无效列
						}
					}
					return true
				}
				return false
			case datatype.VARLENA_1B:
				if offset+total > nraw {
					return false
				}
				pos += total
				if total > 1 {
					return true
				}
			case datatype.VARLENA_4B, datatype.VARLENA_4BC:
				if offset+total > nraw {
					return false
				}
				pos += total
				if total > 4 {
					return true
				}
			default:
				return false
			}
		} else {
			if align > 1 {
				pos = (pos + align - 1) &^ (align - 1)
			}
			offset := base + pos
			if offset+item.AttLen > nraw {
				return false
			}
			// v1.3.0（五审项5c）：删除死赋值 pos += item.AttLen——下一行立即 return，
			// pos 的推进只服务于循环内的列游标，此处推进后永不再读。
			return true // 定长非 NULL 即有值（decode 后必非空串）
		}
	}
	return false
}

// probeStandard：轻量预扫判定（第1遍），不构建行、不格式化（多段文件遍历）
func (ri *RowIter) probeStandard() (foundStandard, hasValid bool) {
	npages := ri.PageCount()
	if npages == 0 {
		return false, false
	}
	buf := make([]byte, ri.PageSize)
	count := 0
	base := 0
	for _, seg := range SegFiles(ri.Path) {
		f, err := os.Open(seg)
		if err != nil {
			// v1.2.20：此前这里连告警都没有——段打不开时该段全部页凭空消失，
			// 报告里既无 bad_pages 也无任何提示。按路径去重（与并行 worker 共用）。
			warnSegOpenOnce(ri, seg, err)
			// v1.2.20：段打不开但文件存在时按实际大小推进 base，后续段全局
			// 页号与并行版一致（旧实现前移，串行/并行 --deleted 注释 CTID 不同）。
			if fi, serr := os.Stat(seg); serr == nil {
				base += int(fi.Size()) / ri.PageSize
			}
			continue
		}
		pageno := base
		for {
			n, err := readFullPage(f, buf)
			if err != nil {
				ri.pageReadFailed(seg, pageno, n, buf, err)
				break
			}
			// v1.0.39 TDE：串行路径读页后解密
			if ri.Decryptor != nil {
				if _, derr := ri.Decryptor.DecryptPage(buf[:n]); derr != nil {
					// v1.0.60 修复（P2-11）：解密失败不再 break 丢剩余页，跳过本页继续
					//（预扫判定阶段，丢弃会导致标准布局误判/有效行误判，最终回退错路径）
					pageno++
					continue
				}
			}
			items, layOK := ri.IterTuples(pageno, buf)
			if len(items) > 0 {
				foundStandard = true
			}
			// 基本页布局可识别、但 ItemId/元组结构损坏时也必须留在标准路径，
			// 否则纯损坏页会因解析出 0 行而误走线性回退，绕过标准路径的坏页记账。
			// 预扫只用于选路，不直接记 BadCount；正式扫描每页记一次。
			if !layOK && (TryStandardLayout(buf, ri.PageSize) != nil || TryAutoLayout(buf, ri.PageSize) != nil) {
				foundStandard = true
			}
			for _, it := range items {
				tup := it[1].(*HeapTuple)
				if !hasValid && ri.probeRowValid(tup) {
					hasValid = true
				}
				count++
				if ri.Limit > 0 && count >= ri.Limit {
					f.Close()
					return foundStandard, hasValid
				}
			}
			// v1.0.62（P3）：两个判定都是"存在性"，一旦同时成立就再也不会翻转，
			// 立刻返回即可。旧实现固定扫完整个数据文件（大表等于把 IO 翻倍，
			// 且这段是"预扫"——真正输出还要再读一遍）。常见库首屏页就满足，
			// 命中时预扫 IO 从 O(表大小) 降到几页。
			if foundStandard && hasValid {
				f.Close()
				return true, true
			}
			atomic.AddInt64(&ri.ProbePages, 1) // v1.0.62：预扫进度（供 --progress 显示）
			pageno++
		}
		f.Close()
		if fi, err := os.Stat(seg); err == nil {
			base += int(fi.Size() / int64(ri.PageSize))
		}
	}
	return foundStandard, hasValid
}

// pageLinesResult：worker 产出一页的格式化行（保序归并单元）
type pageLinesResult struct {
	pageno  int
	lines   []string
	deleted []bool // 与 lines 一一对应；仅在归并 emit 成功后计数
}

// sendPageResult：向 results 发送页结果，阻塞期间轮询 stop；stop 置位立即返回 false，
// 避免主 goroutine 提前 return（--limit 达标）后 worker 永久阻塞在裸发送上（v1.0.35 修复）。
func sendPageResult(results chan pageLinesResult, pr pageLinesResult, stop *int32) bool {
	for {
		select {
		case results <- pr:
			return true
		default:
			if atomic.LoadInt32(stop) == 1 {
				return false
			}
			runtime.Gosched()
		}
	}
}

// sendJob：向 jobs 发送页号，阻塞期间轮询 stop；stop 置位立即返回 false（v1.0.35 修复：
// 消除生产者"发前检查 stop"竞态窗口导致的永久泄漏）。
func sendJob(jobs chan int, pageno int, stop *int32) bool {
	for {
		select {
		case jobs <- pageno:
			return true
		default:
			if atomic.LoadInt32(stop) == 1 {
				return false
			}
			runtime.Gosched()
		}
	}
}

// streamStdSerial：标准 ItemId 模式流式输出（串行，Parallel<=1；多段文件遍历）
func (ri *RowIter) streamStdSerial(c *fmtCtx, emit func(string) bool) {
	buf := make([]byte, ri.PageSize)
	count := 0
	base := 0
	for _, seg := range SegFiles(ri.Path) {
		f, err := os.Open(seg)
		if err != nil {
			// v1.2.20：此前这里连告警都没有——段打不开时该段全部页凭空消失，
			// 报告里既无 bad_pages 也无任何提示。按路径去重（与并行 worker 共用）。
			warnSegOpenOnce(ri, seg, err)
			// v1.2.20：段打不开但文件存在时按实际大小推进 base，后续段全局
			// 页号与并行版一致（旧实现前移，串行/并行 --deleted 注释 CTID 不同）。
			if fi, serr := os.Stat(seg); serr == nil {
				base += int(fi.Size()) / ri.PageSize
			}
			continue
		}
		pageno := base
		for {
			n, err := readFullPage(f, buf)
			if err != nil {
				ri.pageReadFailed(seg, pageno, n, buf, err)
				break
			}
			// v1.0.39 TDE：串行路径读页后解密
			if ri.Decryptor != nil {
				if _, derr := ri.Decryptor.DecryptPage(buf[:n]); derr != nil {
					// v1.0.60 修复（P2-11）：解密失败此前 break —— 该段剩余页全部
					// 静默丢弃（导出"成功"、行数凭空变少且无提示）。改记坏页后
					// 继续下一页，与坏页语义一致（bad_pages 进报告可追查）。
					ri.addBadPage(pageno)
					pageno++
					continue
				}
			}
			atomic.AddInt64(&ri.ProgressDone, 1) // v1.0.40 --progress
			items, layOK := ri.IterTuples(pageno, buf)
			if !layOK && !ZeroPage(buf) { // v1.0.55 B1：全零页与合法空页不算坏页
				ri.addBadPage(pageno)
			}
			for _, it := range items {
				tup := it[1].(*HeapTuple)
				idx := it[0].(int)
				// v1.4.2（审计 P3）：ItemId 下标 0 基，PostgreSQL CTID 的 offnum 从 1 开始。
				row := ri.buildRow(tup, [2]int{pageno, idx + 1})
				if row == nil {
					continue
				}
				var line string
				if c != nil {
					line = c.formatRow(row)
				}
				if !emit(line) {
					f.Close()
					return
				}
				ri.recordDeletedEmit(row)
				count++
				if ri.Limit > 0 && count >= ri.Limit {
					f.Close()
					return
				}
			}
			pageno++
		}
		f.Close()
		if fi, err := os.Stat(seg); err == nil {
			base += int(fi.Size() / int64(ri.PageSize))
		}
	}
}

// ctidOffsetNotice：扫描回退路径的 CTID 语义提示（进程内只打一次）
var ctidOffsetNotice sync.Once
var fallbackVisibilityWarned sync.Once

func noticeScanCTID() {
	ctidOffsetNotice.Do(func() {
		logx.Logf("提示: 部分数据页布局不可识别，已按元组头线性扫描恢复；该路径输出的 CTID 第二项是页内字节偏移（不是 line pointer 下标），仅用于定位，不能直接用于 WHERE ctid 查询")
	})
}

func (ri *RowIter) markUnhintedWithoutClog(pageno int) {
	ri.addBadPage(pageno)
	fallbackVisibilityWarned.Do(func() {
		logx.Logf("警告: 表 %s 回退扫描第 %d 页发现无可见性提示且未提供 CLOG 的元组，已跳过并计入 bad_blocks；请提供 --clog 以恢复，当前导出不完整", ri.TM.FullName(), pageno)
	})
}

// streamScanSerial：数据区扫描回退流式输出（串行；多段文件遍历）
func (ri *RowIter) streamScanSerial(c *fmtCtx, emit func(string) bool) {
	colLengths := buildColLengths(ri.TM)
	nExpected := physicalNatts(ri.TM)
	buf := make([]byte, ri.PageSize)
	count := 0
	base := 0
	for _, seg := range SegFiles(ri.Path) {
		f, err := os.Open(seg)
		if err != nil {
			// v1.2.20：此前这里连告警都没有——段打不开时该段全部页凭空消失，
			// 报告里既无 bad_pages 也无任何提示。按路径去重（与并行 worker 共用）。
			warnSegOpenOnce(ri, seg, err)
			// v1.2.20：段打不开但文件存在时按实际大小推进 base，后续段全局
			// 页号与并行版一致（旧实现前移，串行/并行 --deleted 注释 CTID 不同）。
			if fi, serr := os.Stat(seg); serr == nil {
				base += int(fi.Size()) / ri.PageSize
			}
			continue
		}
		pageno := base
		for {
			n, err := readFullPage(f, buf)
			if err != nil {
				ri.pageReadFailed(seg, pageno, n, buf, err)
				break
			}
			atomic.AddInt64(&ri.ProgressDone, 1) // v1.0.40 --progress
			// v1.0.60 修复（P2-11）：扫描回退路径此前完全没有解密分支——TDE 库
			// 一旦落到扫描回退，密文被当明文解析（垃圾行 / 静默 0 行）。补上
			// 与 streamStdSerial 同语义的解密步骤，失败记坏页继续。
			if ri.Decryptor != nil {
				if _, derr := ri.Decryptor.DecryptPage(buf[:n]); derr != nil {
					ri.addBadPage(pageno)
					pageno++
					continue
				}
			}
			lay := TryStandardLayout(buf, ri.PageSize)
			if lay == nil {
				lay = TryAutoLayout(buf, ri.PageSize)
			}
			if lay == nil {
				if !ZeroPage(buf) { // v1.0.55 B1：全零页不算坏页（但仍是"无布局"页，跳过元组扫描）
					ri.addBadPage(pageno)
				}
				pageno++
				continue
			}
			pos := int(lay.Upper)
			special := int(lay.Special)
			// v1.4.6（十二审 P2-11）：同页多个无 hint 元组只记一次坏页，
			// 避免 bad_blocks 按元组数虚高。
			unhintedMarked := false
			for pos+HEAP_TUPLE_HEADER_SIZE <= special {
				td := buf[pos:special]
				tHoff := int(td[22])
				infomask := datatype.U16(td, 20)
				nattrs := int(datatype.U16(td, 18) & datatype.HEAP_NATTS_MASK)
				if tHoff < HEAP_TUPLE_HEADER_SIZE || tHoff > 256 {
					pos += 4
					continue
				}
				if (nattrs == 0 && nExpected != 0) || nattrs > 1600 {
					pos += 4
					continue
				}
				if nattrs > nExpected {
					// v1.4.3（五审 P2）：旧实现要求 nattrs == nExpected，把
					// ADD COLUMN ... DEFAULT 之前写入的旧行（natts < 目录列数）
					// 静默跳过——与标准路径 buildRow 的 atthasmissing 补值语义
					// 不一致（admissionSane 本就允许 NAttrs <= expected）。
					// 上限仍由 admissionSane/TupleSane 把关，防线性扫描误命中。
					pos += 4
					continue
				}
				// v1.0.63 修复（B-5）：xid 是 32 位循环的，> 0x7FFFFFFF 完全合法
				// （实例累计事务超 2^31 后大量行都是"负数 xid"）。旧判据会把这些
				// 元组整片当垃圾丢掉（整页 0 行且无告警）。这里只排除 0（InvalidTransactionId），
				// 其余交给 infomask / headerConsistent 的自洽性校验。
				txmin := datatype.U32(td, 0)
				if txmin == 0 {
					pos += 4
					continue
				}
				// 无 hint 的普通元组在提供 CLOG 时仍可能是已提交/已回滚事务；
				// 只有完全未启用 CLOG 时才可按既有启发式跳过，避免全 NULL 行丢失。
				if ri.Clog == nil && infomask&0xFF00 == 0 {
					if !unhintedMarked {
						ri.markUnhintedWithoutClog(pageno)
						unhintedMarked = true
					}
					pos += 4
					continue
				}
				tup := ParseTuple(td, ri.PGVersion)
				if tup == nil || !tup.admissionSane(nExpected) {
					pos += 4
					continue
				}
				noticeScanCTID()
				row := ri.buildRow(tup, [2]int{pageno, pos})
				if row != nil {
					var line string
					if c != nil {
						line = c.formatRow(row)
					}
					if !emit(line) {
						f.Close()
						return
					}
					ri.recordDeletedEmit(row)
					count++
					if ri.Limit > 0 && count >= ri.Limit {
						f.Close()
						return
					}
				}
				// 行内列数小于目录列数（ADD COLUMN 旧行）时按行内布局计算长度，
				// 多出的目录列不在数据区，不能参与字节消费。
				calcN := tup.NAttrs
				if calcN < 0 || calcN > len(colLengths) {
					calcN = len(colLengths)
				}
				actualSize, overrun := calculateTupleSize(tup, colLengths[:calcN])
				if overrun {
					// v1.0.64 修复（E-10）：元组越界（本页剩余元组将被跳过）必须记账告警，
					// 不再静默——bad_pages 会进 report.json，现场可见
					ri.addBadPage(pageno)
					logx.Logf("警告: 表 %s 扫描回退第 %d 页 ctid=(%d,%d) 元组越界，该页剩余元组已跳过", ri.TM.FullName(), pageno, pageno, pos)
				}
				nextPos := (actualSize + 7) &^ 7
				if nextPos < 8 {
					nextPos = 8
				}
				pos += nextPos
			}
			pageno++
		}
		f.Close()
		if fi, err := os.Stat(seg); err == nil {
			base += int(fi.Size() / int64(ri.PageSize))
		}
	}
}

// streamStdParallel：标准 ItemId 模式流式输出（worker 池：worker 内解析+转义，页序窗口保序转发；多段文件支持）
func (ri *RowIter) streamStdParallel(c *fmtCtx, emit func(string) bool) {
	npages := ri.PageCount()
	workers := ri.Parallel
	if workers < 1 {
		workers = 1
	}
	if workers > 64 {
		workers = 64
	}
	jobs := make(chan int, workers*2)
	results := make(chan pageLinesResult, workers*2)
	var wg sync.WaitGroup
	var stop int32
	defer func() {
		atomic.StoreInt32(&stop, 1)
		wg.Wait()
	}()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			segPaths := SegFiles(ri.Path)
			segTab := buildSegPageTableFromPaths(ri, segPaths, ri.PageSize) // v1.0.56 R3
			// v1.2.20 修复（缺陷 A）：旧实现每个 worker 在进入时 os.Open 全部段并持有到
			// 流结束，峰值 FD = workers × 段数（--jobs 再乘一层）。1TB 表 1024 段 +
			// --parallel 8 = 8192 FD，远超默认 ulimit -n 1024 → 大面积 EMFILE →
			// segFs[seg]==nil → 静默空页：实测 6 段 × parallel 8 丢 58% 行、rc=0、
			// stderr 0 行。改为按需打开 + 每 worker 只缓存当前段：jobs 按页号递增分发，
			// 段切换频率约 段页数/workers 次一换，open/close 开销可忽略，峰值 FD = workers。
			failedSegs := make([]bool, len(segPaths))
			curSeg := -1
			var curFile *os.File
			defer func() {
				if curFile != nil {
					curFile.Close()
				}
			}()
			buf := make([]byte, ri.PageSize)
			for pageno := range jobs {
				if atomic.LoadInt32(&stop) == 1 {
					return
				}
				if pageno >= npages {
					if i := pageno - npages; i < len(segTab.ShortTails) {
						tail := segTab.ShortTails[i]
						ri.recordShortTail(tail.Path, tail.Page)
					}
					pr := pageLinesResult{pageno: pageno}
					if !sendPageResult(results, pr, &stop) {
						return
					}
					continue
				}
				seg, off := segTab.Locate(pageno)
				if seg != curSeg {
					if curFile != nil {
						curFile.Close()
						curFile = nil
					}
					curSeg = seg
					if seg < len(segPaths) && !failedSegs[seg] {
						f, err := os.Open(segPaths[seg])
						if err != nil {
							// 失败段缓存：同段后续页不再重复 open（否则 1GB 段 = 13 万次 EMFILE）
							failedSegs[seg] = true
							warnSegOpenOnce(ri, segPaths[seg], err)
						} else {
							curFile = f
						}
					}
				}
				if curFile == nil {
					// 段不可读：该段所有页跳过。此处不重复告警——原因已在 open 处
					// 按路径 once 报过；空结果仅用于维持页序窗口不卡住转发。
					pr := pageLinesResult{pageno: pageno}
					if !sendPageResult(results, pr, &stop) {
						return
					}
					continue
				}
				if _, err := curFile.ReadAt(buf, int64(off)*int64(ri.PageSize)); err != nil {
					// v1.2.20（A2）：串行 readFullPage 对短读有告警、TDE 解密失败记账，
					// 并行此前一律静默空页——同一文件 --parallel 1 与 8 的坏页数不一致。
					ri.addBadPage(pageno)
					warnPageReadOnce(segPaths[seg], err)
					pr := pageLinesResult{pageno: pageno}
					if !sendPageResult(results, pr, &stop) {
						return
					}
					continue
				}
				// v1.0.39 TDE：页读取后、行解析前解密
				if ri.Decryptor != nil {
					if _, derr := ri.Decryptor.DecryptPage(buf); derr != nil {
						// v1.2.20（A2）：错 --enckey 时此前整表静默 0 行 + rc=0，
						// verdict 只能靠 rows_check（未 analyze 时还是 unanalyzed）。
						ri.addBadPage(pageno)
						warnDecryptOnce(derr)
						pr := pageLinesResult{pageno: pageno}
						if !sendPageResult(results, pr, &stop) {
							return
						}
						continue
					}
				}
				atomic.AddInt64(&ri.ProgressDone, 1) // v1.0.40 --progress（v1.0.41 补：标准并行路径缺埋点致页进度恒 0）
				items, layOK := ri.IterTuples(pageno, buf)
				if !layOK && !ZeroPage(buf) { // v1.0.55 B1：全零页与合法空页不算坏页
					ri.addBadPage(pageno)
				}
				pr := pageLinesResult{pageno: pageno}
				for _, it := range items {
					tup := it[1].(*HeapTuple)
					idx := it[0].(int)
					// v1.4.2（审计 P3）：0 基下标 → 1 基 CTID offnum
					row := ri.buildRow(tup, [2]int{pageno, idx + 1})
					if row == nil {
						continue
					}
					var line string
					if c != nil {
						line = c.formatRow(row)
					}
					pr.lines = append(pr.lines, line)
					pr.deleted = append(pr.deleted, ri.deletedOutputRow(row))
				}
				if !sendPageResult(results, pr, &stop) {
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		segTab := buildSegPageTableFromPaths(ri, SegFiles(ri.Path), ri.PageSize)
		jobCount := npages + len(segTab.ShortTails) // 每个残页一个哨兵，只检测/记账，绝不扫描
		for pageno := 0; pageno < jobCount; pageno++ {
			if !sendJob(jobs, pageno, &stop) {
				break
			}
		}
		close(jobs)
	}()
	go func() {
		wg.Wait()
		close(results)
	}()
	// 页序滑动窗口归并 → 直接转发（不收集全量）
	// v1.0.56（R2）有界性保障：jobs/results 通道背压下 pending 上限 ≈ 5×workers
	// 页（jobs 2w + worker 持有 1w + results 2w），理论有界。此处加超限告警
	//（once）：超限说明流水线背压被破坏（如有人去掉通道缓冲），提示排查；
	// 不做丢页降级——保序正确性优先。
	pending := make(map[int]pageLinesResult)
	maxPending := ri.Parallel*5 + 64
	var pendingWarned int32
	next := 0
	count := 0
	for pr := range results {
		if atomic.LoadInt32(&stop) == 1 {
			continue
		}
		pending[pr.pageno] = pr
		if len(pending) > maxPending && atomic.CompareAndSwapInt32(&pendingWarned, 0, 1) {
			logx.Logf("警告: 页序归并窗口异常膨胀(%d 页，理论上限约 %d 页)，流水线背压可能失效，内存占用会随页数增长", len(pending), maxPending)
		}
		for {
			page, ok := pending[next]
			if !ok {
				break
			}
			for i, line := range page.lines {
				if !emit(line) {
					atomic.StoreInt32(&stop, 1)
					return
				}
				if i < len(page.deleted) && page.deleted[i] {
					atomic.AddInt64(&ri.DeletedOut, 1)
				}
				count++
				if ri.Limit > 0 && count >= ri.Limit {
					atomic.StoreInt32(&stop, 1)
					return
				}
			}
			delete(pending, next)
			next++
		}
	}
}

// streamScanParallel：数据区扫描回退流式输出（worker 池 + 页序窗口转发；多段文件支持）
func (ri *RowIter) streamScanParallel(c *fmtCtx, emit func(string) bool) {
	npages := ri.PageCount()
	colLengths := buildColLengths(ri.TM)
	nExpected := physicalNatts(ri.TM)
	workers := ri.Parallel
	if workers < 1 {
		workers = 1
	}
	if workers > 64 {
		workers = 64
	}
	jobs := make(chan int, workers*2)
	results := make(chan pageLinesResult, workers*2)
	var wg sync.WaitGroup
	var stop int32
	defer func() {
		atomic.StoreInt32(&stop, 1)
		wg.Wait()
	}()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			segPaths := SegFiles(ri.Path)
			segTab := buildSegPageTableFromPaths(ri, segPaths, ri.PageSize) // v1.0.56 R3
			// v1.2.20（缺陷 A）：按需打开 + 缓存当前段，峰值 FD 从 workers×段数 降到 workers。
			failedSegs := make([]bool, len(segPaths))
			curSeg := -1
			var curFile *os.File
			defer func() {
				if curFile != nil {
					curFile.Close()
				}
			}()
			buf := make([]byte, ri.PageSize)
			for pageno := range jobs {
				if atomic.LoadInt32(&stop) == 1 {
					return
				}
				if pageno >= npages {
					if i := pageno - npages; i < len(segTab.ShortTails) {
						tail := segTab.ShortTails[i]
						ri.recordShortTail(tail.Path, tail.Page)
					}
					pr := pageLinesResult{pageno: pageno}
					if !sendPageResult(results, pr, &stop) {
						return
					}
					continue
				}
				seg, off := segTab.Locate(pageno)
				if seg != curSeg {
					if curFile != nil {
						curFile.Close()
						curFile = nil
					}
					curSeg = seg
					if seg < len(segPaths) && !failedSegs[seg] {
						f, err := os.Open(segPaths[seg])
						if err != nil {
							failedSegs[seg] = true
							warnSegOpenOnce(ri, segPaths[seg], err)
						} else {
							curFile = f
						}
					}
				}
				if curFile == nil {
					pr := pageLinesResult{pageno: pageno}
					if !sendPageResult(results, pr, &stop) {
						return
					}
					continue
				}
				if _, err := curFile.ReadAt(buf, int64(off)*int64(ri.PageSize)); err != nil {
					// v1.2.20（A2）：与 streamStdParallel 同口径记账 + once 告警。
					ri.addBadPage(pageno)
					warnPageReadOnce(segPaths[seg], err)
					pr := pageLinesResult{pageno: pageno}
					if !sendPageResult(results, pr, &stop) {
						return
					}
					continue
				}
				// v1.0.39 TDE：串行路径同样解密
				if ri.Decryptor != nil {
					if _, derr := ri.Decryptor.DecryptPage(buf); derr != nil {
						ri.addBadPage(pageno)
						warnDecryptOnce(derr)
						pr := pageLinesResult{pageno: pageno}
						if !sendPageResult(results, pr, &stop) {
							return
						}
						continue
					}
				}
				atomic.AddInt64(&ri.ProgressDone, 1) // v1.0.40 --progress
				lay := TryStandardLayout(buf, ri.PageSize)
				if lay == nil {
					lay = TryAutoLayout(buf, ri.PageSize)
				}
				if lay == nil && !ZeroPage(buf) { // v1.0.55 B1：全零页不算坏页
					ri.addBadPage(pageno)
				}
				pr := pageLinesResult{pageno: pageno}
				if lay != nil {
					pos := int(lay.Upper)
					special := int(lay.Special)
					// v1.4.6（十二审 P2-11）：同页去重，见串行分支。
					unhintedMarked := false
					for pos+HEAP_TUPLE_HEADER_SIZE <= special {
						td := buf[pos:special]
						tHoff := int(td[22])
						infomask := datatype.U16(td, 20)
						nattrs := int(datatype.U16(td, 18) & datatype.HEAP_NATTS_MASK)
						if tHoff < HEAP_TUPLE_HEADER_SIZE || tHoff > 256 {
							pos += 4
							continue
						}
						if (nattrs == 0 && nExpected != 0) || nattrs > 1600 {
							pos += 4
							continue
						}
						if nattrs > nExpected {
							// v1.4.3（五审 P2）：同串行回退——允许 natts < nExpected
							// 的 ADD COLUMN 旧行进入 buildRow 补 Missing。
							pos += 4
							continue
						}
						// v1.0.63（B-5）：同上，xid 循环后 >0x7FFFFFFF 合法
						txmin := datatype.U32(td, 0)
						if txmin == 0 {
							pos += 4
							continue
						}
						// 有 CLOG 时必须解析无 hint 元组，否则已提交的全 NULL 行会被跳过。
						if ri.Clog == nil && infomask&0xFF00 == 0 {
							if !unhintedMarked {
								ri.markUnhintedWithoutClog(pageno)
								unhintedMarked = true
							}
							pos += 4
							continue
						}
						tup := ParseTuple(td, ri.PGVersion)
						if tup == nil || !tup.admissionSane(nExpected) {
							pos += 4
							continue
						}
						noticeScanCTID()
						row := ri.buildRow(tup, [2]int{pageno, pos})
						if row != nil {
							var line string
							if c != nil {
								line = c.formatRow(row)
							}
							pr.lines = append(pr.lines, line)
							pr.deleted = append(pr.deleted, ri.deletedOutputRow(row))
						}
						// 同串行回退：按行内列数（NAttrs）截断计算元组字节长度
						calcN := tup.NAttrs
						if calcN < 0 || calcN > len(colLengths) {
							calcN = len(colLengths)
						}
						actualSize, overrun := calculateTupleSize(tup, colLengths[:calcN])
						if overrun {
							// v1.0.64 修复（E-10）：元组越界记账告警（并行 worker 安全）
							ri.addBadPage(pageno)
							logx.Logf("警告: 表 %s 扫描回退第 %d 页 ctid=(%d,%d) 元组越界，该页剩余元组已跳过", ri.TM.FullName(), pageno, pageno, pos)
						}
						nextPos := (actualSize + 7) &^ 7
						if nextPos < 8 {
							nextPos = 8
						}
						pos += nextPos
					}
				}
				// 空页也发送 pr（lines 为空），保证页序窗口 next 指针正常推进
				if !sendPageResult(results, pr, &stop) {
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		segTab := buildSegPageTableFromPaths(ri, SegFiles(ri.Path), ri.PageSize)
		jobCount := npages + len(segTab.ShortTails) // 每个残页一个哨兵，只检测/记账，绝不扫描
		for pageno := 0; pageno < jobCount; pageno++ {
			if !sendJob(jobs, pageno, &stop) {
				break
			}
		}
		close(jobs)
	}()
	go func() {
		wg.Wait()
		close(results)
	}()
	// v1.0.56（R2）同上：归并窗口有界性告警
	pending := make(map[int]pageLinesResult)
	maxPending := ri.Parallel*5 + 64
	var pendingWarned int32
	next := 0
	count := 0
	for pr := range results {
		if atomic.LoadInt32(&stop) == 1 {
			continue
		}
		pending[pr.pageno] = pr
		if len(pending) > maxPending && atomic.CompareAndSwapInt32(&pendingWarned, 0, 1) {
			logx.Logf("警告: 页序归并窗口异常膨胀(%d 页，理论上限约 %d 页)，流水线背压可能失效，内存占用会随页数增长", len(pending), maxPending)
		}
		for {
			page, ok := pending[next]
			if !ok {
				break
			}
			for i, line := range page.lines {
				if !emit(line) {
					atomic.StoreInt32(&stop, 1)
					return
				}
				if i < len(page.deleted) && page.deleted[i] {
					atomic.AddInt64(&ri.DeletedOut, 1)
				}
				count++
				if ri.Limit > 0 && count >= ri.Limit {
					atomic.StoreInt32(&stop, 1)
					return
				}
			}
			delete(pending, next)
			next++
		}
	}
}

// StreamFormatted：主输出通道（预扫判定 → 标准流式 / 扫描回退流式）
func (ri *RowIter) StreamFormatted(c *fmtCtx) chan string {
	out := make(chan string, 256)
	go func() {
		defer close(out)
		emit := func(line string) bool {
			out <- line
			return true
		}
		found, _ := ri.probeStandard()
		if found {
			if ri.Parallel > 1 {
				ri.streamStdParallel(c, emit)
			} else {
				ri.streamStdSerial(c, emit)
			}
			return
		}
		if ri.Parallel > 1 {
			ri.streamScanParallel(c, emit)
		} else {
			ri.streamScanSerial(c, emit)
		}
	}()
	return out
}

// CountRows：流式行数统计（预扫判定 + 计数，不格式化）
func (ri *RowIter) CountRows() int {
	// v1.0.55 B3：--count 忽略 --limit。此前 limit 同时作用于导出与计数两条路径，
	// `--count --limit 10` 会把「前 10 行」当总行数输出（实测 5000 行表输出「总行数: 10」），
	// 行数统计语义上必须是全表，故计数前临时清零、结束恢复。
	saved := ri.Limit
	ri.Limit = 0
	defer func() { ri.Limit = saved }()
	n := 0
	emit := func(string) bool {
		n++
		return true
	}
	found, _ := ri.probeStandard()
	if found {
		if ri.Parallel > 1 {
			ri.streamStdParallel(nil, emit)
		} else {
			ri.streamStdSerial(nil, emit)
		}
		return n
	}
	if ri.Parallel > 1 {
		ri.streamScanParallel(nil, emit)
	} else {
		ri.streamScanSerial(nil, emit)
	}
	return n
}

// ---------- SQL/CSV 输出 ----------
// v1.0.47：移除 16(bool)/790(money)——两者输出格式对齐 PG 后不再是合法裸 SQL 字面量
// （bool→"t"/"f"、money→"$12,345.67"），须按字符串字面量输出（'t'、'$12,345.67' 回灌合法）。
var noQuoteOIDs = map[uint32]bool{
	20: true, 21: true, 23: true, 26: true, 700: true, 701: true, 1700: true,
}

func sqlQuote(value string, col *ColumnDef) string {
	// v1.2.6（P2）："char"(18) 高位字节/NUL → 负数 int 强转。decodeChar 按原始单字节
	// 透传（v1.0.65 F7），孤立 ≥0x80 字节（或 NUL）放进任何文本字面量（含 E'\xC3'）
	// 都会在服务端 escape 处理层被 mb 校验拒绝（实测 PG17：invalid byte sequence，
	// 显式 ::"char" cast 也拦在 charin 之前）——文本路径无法表达该字节。
	// 唯一可行形态是 int→"char" 强转（i4tochar 直接截断低字节、不做 mb 校验，
	// 接受 -128..127）：(B-256)::"char" 精确还原任意字节。实测 PG17：
	// (-61)::"char"→0xC3、(-128)::"char"→0x80、(-1)::"char"→0xFF 全部回灌一致。
	//
	// v1.2.8（P2）：判定从「标量 oid == 18」升级为「char 容器」——数组元素
	// （oid 1002 / 自定义 char 数组）、域基类型（domain over "char"）、复合类型
	// 字段（record 内 "char"）此前全部落进普通字面量，裸字节同样被 escape 层拒绝，
	// 整表 0 行入库且导出无告警。CharContainerExpr 内部重解析文本并按需重建
	// ARRAY[...] / ROW(...)::type；无高危字节时返回 ok=false，输出与 v1.2.7 一致。
	if col != nil {
		// v1.2.16 修复（回归报告 D6）：金仓 oracle 模式下空串字面量 '' 会被
		// ora_input_emptystr_isnull 变成 NULL，源库真空串回灌后静默变 NULL。
		// 改用 convert_from('\x'::bytea,'UTF8') 构造真值空串；非 oracle 模式
		// 与字符串类之外的类型不受影响（照旧输出 ''）。
		if value == "" {
			if expr, ok := datatype.OracleEmptyStringExpr(col.TypeOID); ok {
				return expr
			}
		}
		if expr, ok := datatype.CharContainerExpr(col.TypeOID, value); ok {
			return expr
		}
	}
	if col != nil && datatype.MysqlBitOIDs[col.TypeOID] {
		// 金仓 mysql BIT：SQL 导入必须 B'...' 位字面量（普通字符串走 varchar_bit cast 会失败）
		return "B'" + value + "'"
	}
	if col != nil && datatype.MysqlBinOIDs[col.TypeOID] && strings.HasPrefix(value, "0x") {
		// v1.0.47：CSV 解码对齐金仓 binary_out 后值为 "0x00FF…"（大写 hex）。
		// 这两个类型（oid 3383/3384）的 typinput=binaryin 没有 hex 文本格式，
		// 直接把 '0x…' 当字符串喂进去会被按【字面量字节】存入；
		// 也没有 "0x" 输入格式（实测 binary'0x00ff' 存成 ASCII）。
		// 转 \x 小写 hex 喂 bytea（hex 解析），再由 bytea→binary assignment cast 还原字节。
		hexPart := strings.ToLower(strings.TrimPrefix(value, "0x"))
		if len(hexPart)%2 != 0 {
			hexPart = "0" + hexPart
		}
		return "'" + "\\x" + hexPart + "'::bytea"
	}
	if col != nil && datatype.MysqlBinOIDs[col.TypeOID] && strings.HasPrefix(value, "\\x") {
		// v1.0.46 修复（金仓 mysql binary/varbinary 回灌被污染）：
		// 这两个类型（oid 3383/3384）的 typinput=binaryin 没有 hex 文本格式，
		// 直接把 '\x00ff…' 当字符串喂进去会被按【字面量字节】存入
		// （实测存成 0x5C7830306666… = '\','x','0','0',… 的 ASCII，并按 binary(n) 截断）。
		// 加 ::bytea 让 bytea 先按 hex 解析，再由 bytea→binary 的 assignment cast 还原字节。
		return datatype.SQLStringLiteral(value) + "::bytea"
	}
	if col != nil && noQuoteOIDs[col.TypeOID] {
		if value == "NaN" || value == "Infinity" || value == "-Infinity" {
			return datatype.SQLStringLiteral(value)
		}
		// v1.4.4（九审 P2）：损坏/短 datum 的 \x hex 兜底值不能裸输出——int/oid/
		// float/numeric 列的裸 \x… 是非法 SQL，会令整条 INSERT 语法错误而丢行。
		// 按字符串字面量输出（该值回灌仍会失败但已告警，不波及整条语句的语法）。
		if strings.HasPrefix(value, "\\x") {
			return datatype.SQLStringLiteral(value)
		}
		return value
	}
	return datatype.SQLStringLiteral(value)
}

// QuoteName：标识符加引号。v1.0.48 修复（P1-F2）：原实现直接 `"\"" + name + "\""`，
// 标识符内部的双引号未转义，`aud"it` 这种名字会拼出 `"aud"it"` —— 语法非法。
// 统一委托给 schema_ddl.go 的 quoteIdent（`"` → `""`），消除两套不一致实现。
func QuoteName(name string) string { return util.QuoteIdent(name) }

// csvField：CSV 字段转义（必要时加双引号）。
// v1.1.1 修复（B16）：值为 `\.` 时必须加引号。psql/ksql 的 \copy 在读文件时把
// 「整行恰为 \.」当作数据结束标记（COPY FROM STDIN 的 EOF 记号），与 CSV/text 格式无关；
// 单列且该列值恰为 `\.` 时，导出行就是 `\.` → 回灌在此截断，其余行静默丢失（实测 10 行只进 7 行）。
// 加引号后行变成 `"\."`，不匹配 EOF 标记，值按字面量还原。
func csvField(raw, delimiter string) string {
	needsQuote := strings.Contains(raw, delimiter) || strings.Contains(raw, "\n") ||
		strings.Contains(raw, "\r") || strings.Contains(raw, "\"") || raw == "\\N" || raw == `\.`
	if needsQuote {
		return "\"" + strings.ReplaceAll(raw, "\"", "\"\"") + "\""
	}
	return raw
}

// textNeedEscape：该字节在 COPY text 输出中是否需要转义。
// 服务端规则（copyto.c CopyAttributeOutText，实测 PG17/金仓一致）只处理 7 种：
// 反斜杠、\b、\t、\n、\v、\f、\r；其余控制字符原样输出（与 CSV 的八进制转义不同）。
// 自定义分隔符（非制表符）时，值内出现的分隔符也要前置反斜杠。
func textNeedEscape(c byte, delim byte) bool {
	switch c {
	case '\\', '\b', '\t', '\n', '\v', '\f', '\r':
		return true
	}
	return delim != 0 && delim != '\t' && c == delim
}

// textField 把已解码的字段文本转成 COPY text 格式的字段内容（v1.1.1）。
// 快路径：无需转义时直接返回原串（零分配），避免为绝大多数普通值做无谓拷贝。
func textField(raw, delim string) string {
	var d byte
	if delim != "" {
		d = delim[0]
	}
	i := 0
	for ; i < len(raw); i++ {
		if textNeedEscape(raw[i], d) {
			break
		}
	}
	if i == len(raw) {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw) + 8)
	b.WriteString(raw[:i])
	for ; i < len(raw); i++ {
		c := raw[i]
		switch c {
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\v':
			b.WriteString(`\v`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if textNeedEscape(c, d) {
				b.WriteByte('\\') // 自定义分隔符：反斜杠前缀使输入侧还原为字面量
			}
			b.WriteByte(c)
		}
	}
	return b.String()
}

// ToText 生成 PostgreSQL COPY text 格式数据行（v1.1.1）。
// 无表头（该格式不支持表头行）：每行 = 字段以 delim 连接，NULL 记作 \N，
// 字段内 \b\t\n\v\f\r 与反斜杠按服务端规则转义。
func ToText(ri *RowIter, delimiter string, fields []string) chan string {
	if delimiter == "" {
		delimiter = "\t"
	}
	c := buildFmtCtx(ri.TM, fmtText, false, fields, delimiter)
	out := make(chan string, 256)
	go func() {
		defer close(out)
		for line := range ri.StreamFormatted(c) {
			out <- line
		}
	}()
	return out
}

// ToSQL 生成 INSERT 语句（v1.0.30：worker 内转义，流式输出）
func ToSQL(ri *RowIter, completeInsert bool, fields []string) chan string {
	c := buildFmtCtx(ri.TM, fmtSQL, completeInsert, fields, ",")
	return ri.StreamFormatted(c)
}

// ToSQLBatch 多值 INSERT（v1.0.38）：每 batchN 行合并一条 INSERT ... VALUES (...),(...)
// live 行攒批输出；deleted 行单独输出完整单条（含 -- DELETED 注释，不破坏多值语法）。
// v1.2.11：SUSPECTED_DELETED 同样单独成条（emit 改按 "-- " 前缀识别，见 emit）。
// 与 --parallel 正交（各 worker 页序保序转发，批在 emit 层组装，顺序与单条一致）。
// rowCount 非空时累计实际数据行数（报告用；多值合并后语句数≠行数）。
func ToSQLBatch(ri *RowIter, completeInsert bool, fields []string, batchN int, rowCount *int64) chan string {
	c := buildFmtCtx(ri.TM, fmtSQL, completeInsert, fields, ",")
	c.batch = !c.defaults
	out := make(chan string, 16)
	go func() {
		defer close(out)
		var pending []string
		flush := func() {
			if len(pending) == 0 {
				return
			}
			out <- c.verb + " " + c.target + " " + c.colStr + c.overriding + " VALUES " + strings.Join(pending, ", ") + ";"
			pending = pending[:0]
		}
		emit := func(line string) bool {
			if line == "" {
				return true
			}
			if rowCount != nil {
				atomic.AddInt64(rowCount, 1)
			}
			if c.defaults {
				out <- line
				return true
			}
			// v1.2.11 修复（BUG-1）：此处只认 "-- DELETED" 前缀，而 delMark 自
			// v1.2.2 起还有 "-- SUSPECTED_DELETED"（hint 缺失的疑似删除行）。
			// 未命中即落入"live 元组"分支：delMark 返回的是【含换行的两行字符串】
			// （注释 + 完整 INSERT），被 append 进 pending 后由 flush 用 ", " 拼进
			// 同一条 INSERT 的 VALUES 列表 → 产出
			//   INSERT ... VALUES -- SUSPECTED_DELETED ctid=(0,1)
			//   INSERT ... VALUES (2,'b');, ...
			// 整文件无法被 psql 加载，且 exit 0、零告警。
			// 统一按"-- "注释前缀识别：元组行恒以 "(" 开头、语句行恒以 verb 开头，
			// 与 "-- " 不冲突；后续再加新标记也不会复发。
			if strings.HasPrefix(line, "-- ") {
				flush()
				out <- line
				return true
			}
			pending = append(pending, line)
			if len(pending) >= batchN {
				flush()
			}
			return true
		}
		found, _ := ri.probeStandard()
		if found {
			if ri.Parallel > 1 {
				ri.streamStdParallel(c, emit)
			} else {
				ri.streamStdSerial(c, emit)
			}
		} else {
			if ri.Parallel > 1 {
				ri.streamScanParallel(c, emit)
			} else {
				ri.streamScanSerial(c, emit)
			}
		}
		flush()
	}()
	return out
}

// ToData 生成 COPY CSV 格式数据行（v1.0.30：worker 内转义，流式输出）
func ToData(ri *RowIter, delimiter string, fields []string, header bool) chan string {
	c := buildFmtCtx(ri.TM, fmtCSV, false, fields, delimiter)
	out := make(chan string, 256)
	go func() {
		defer close(out)
		if header {
			out <- c.headerLine()
		}
		for line := range ri.StreamFormatted(c) {
			out <- line
		}
	}()
	return out
}

// ---- 兼容别名 ----
// v1.0.62（P3）：删除 extractFieldsDirect / layoutAlign 两个未被引用的
// 函数变量别名（v1.0.57 目录重构遗留的死代码，调用点已统一走 datatype.*）；
// ColLen 类型别名保留——它是对外契约（其他包可能按 engine.ColLen 书写）。
type ColLen = datatype.ColLen
