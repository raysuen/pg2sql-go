// pg2sql CLOG（事务状态日志）离线读取：v1.2.0 新增。
//
// 背景：堆元组的 t_infomask 里有 HEAP_XMIN_COMMITTED / HEAP_XMIN_INVALID 这类
// 「hint bit」，但 hint bit 只是缓存、不是权威状态。PG 只在需要时才回填
// （lazy），崩溃恢复中断的事务、物理拷贝/裸设备导出的文件、被第三方工具复制
// 过的堆文件都可能存在「hint 从未被写过」的元组。此时仅凭 hint 判定会把回滚
// 残留的行当成活行导出（实测可多导 50/150 = 33%）。
//
// 权威来源是 CLOG：<datadir>/pg_xact/XXXX（金仓为 <datadir>/sys_xact/XXXX），
// 每个事务占 2 bit，4 个事务/pg 1 字节，段文件 262144 字节（= 2^18，容纳 2^20
// 个事务）。状态：0=IN_PROGRESS 1=COMMITTED 2=ABORTED 3=SUB_COMMITTED。
//
// 重要限制（务必在文档中保留）：CLOG 是延迟落盘的。事务 commit/abort 之后状态
// 可能仍停留在共享缓冲区，磁盘上的 pg_xact 还读不到。因此本功能：
//   - 只作为 --clog 显式开启的复核手段，不改变默认行为；
//   - 读到 IN_PROGRESS 时一律按「活」处理并计数告警，绝不据此判死（宁可多导
//     不可丢行）；
//   - 段文件缺失（xid 太老已被 truncate，或太新）同样按「不可判」处理。
//
// Author: raysuen
package engine

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

// ---------- CLOG 状态码 ----------
const (
	ClogInProgress   = 0
	ClogCommitted    = 1
	ClogAborted      = 2
	ClogSubCommitted = 3
)

const (
	// v1.4.1：clogSegBytes/clogXactsPerS 仅代表 8K 页的默认值（保留给既有单测引用），
	// 生产路径一律走 segBytes()/xactsPerSeg() 按实际页大小派生。
	clogSegBytes  = 262144           // 8K 页段文件大小 2^18
	clogXactsPerS = clogSegBytes * 4 // 8K 页每段事务数 2^20
	clogCtlOffset = 64               // pg_control 中 nextXid 的偏移（实测 PG12~18 / 金仓 V8R6 / V9 一致）
)

// TransactionIdPrecedes 与 PostgreSQL transam.h 的循环 XID 比较语义一致：
// 差值按 int32 解释，因此 0xfffffff0 先于回绕后的 nextXid=100。
func TransactionIdPrecedes(a, b uint32) bool {
	return int32(a-b) < 0
}

// segBytes：段文件字节数 = 32×BLCKSZ（8K=262144 / 16K=524288 / 32K=1048576）。
func (c *ClogReader) segBytes() int { return slruPagesPerSegment * c.pageSize }

// xactsPerSeg：每段容纳事务数 = 段字节数×4（每事务 2bit）。
// 16K=2^21、32K=2^22——固定 2^20 会在 xid≥2^20 时算错段号/偏移。
func (c *ClogReader) xactsPerSeg() uint32 { return uint32(c.segBytes() * 4) }

// ClogReader：CLOG 段文件读取器（并发安全）。
//
// 段文件按需 mmap 级别的整段读入（262144B，体积很小），用 map 缓存；
// xid → 状态的结果也做一层缓存——同一张表里同一事务往往覆盖成千上万个元组，
// 缓存命中率通常 >99%。
type ClogReader struct {
	dir  string // <datadir>/pg_xact 或 <datadir>/sys_xact
	name string // "pg_xact" / "sys_xact"（错误信息用）
	// pageSize：SLRU 页大小 = BLCKSZ（8K/16K/32K）。段字节数、每段事务数均由它派生
	//（v1.4.1：此前 CLOG 固定按 8K 推导，16K/32K 实例上段边界与读长全部错位）。
	pageSize int

	// nextXid：实例的分配水位（pg_control offset 64）。0 = 未知，不做水位校验。
	//
	// v1.2.2 修复（BUG-3）：旧实现从不校验 xid 与 nextXid 的关系。当元组头里的
	// xmin/xmax 是垃圾值（页损坏、非本表数据混入）或指向「本实例尚未分配」的
	// 未来 xid 时，代码照样按 segno/offset 去 CLOG 里取 2 bit——而那片区域要么
	// 不存在（返回 -1 尚可），要么是 [[已分配但未被该 xid 使用]] 的邻接字节，
	// 读出来的 1/2 会被当成 COMMITTED/ABORTED 这种**强结论**，直接把行判成
	// 活行或死行。xid 等于 nextXid 或按循环顺序位于其后时不可能是已结束事务，正确做法是
	// 一律报「不可判」（-1），让上层按保守策略处理。
	NextXid uint32

	segMu    sync.Mutex
	segCache map[uint32][]byte // segno → 段内容（nil 表示读取失败）

	// pg_subtrans/sys_subtrans：每槽一个 uint32 父 xid，物理布局为 32 页/段。
	subDir   string
	subMu    sync.Mutex
	subCache map[uint32][]byte

	resMu    sync.Mutex
	resCache map[uint32]uint8 // xid → 原始 CLOG 状态（0..3），缺失不缓存

	// 统计（atomic，并行 worker 安全）
	Queries   int64 // 查 CLOG 次数
	Committed int64 // 判为已提交
	Aborted   int64 // 判为已回滚
	Unknown   int64 // 段缺失/不可判
	NoXactDir int64 // xact 目录整体不可用（首次告警用）

	// mx：multixact 离线解析器（v1.3.0，五审项4）。目录不可用时为不可用状态，
	// judgeXmax 的 multi 分支回退 v1.2.29 启发式。MX() 取用。
	mx *MultiXactReader
}

// MX 返回 multixact 解析器（可能不可用，先判 Available()）。
func (c *ClogReader) MX() *MultiXactReader {
	if c == nil {
		return nil
	}
	return c.mx
}

// SetPageSize 设置本实例页大小（BLCKSZ，8K/16K/32K）。CLOG 段大小、每段事务数、
// multixact 页密度全部由它派生——16K/32K 实例若沿用 8K 默认，段边界与读长会错位。
// 必须在首次读取前调用（会清空 CLOG 与 multixact 的全部缓存）。
func (c *ClogReader) SetPageSize(ps int) {
	if c == nil || ps <= 0 {
		return
	}
	c.pageSize = ps
	c.segMu.Lock()
	c.segCache = map[uint32][]byte{}
	c.segMu.Unlock()
	c.resMu.Lock()
	c.resCache = map[uint32]uint8{}
	c.resMu.Unlock()
	c.subMu.Lock()
	c.subCache = map[uint32][]byte{}
	c.subMu.Unlock()
	if c.mx != nil {
		// v1.4.6（十二审 P2-5）：缓存清空必须持对应段锁，与 loadSeg 的并发读
		// 互斥；此前直接重建 map，若与首次读取交叠会造成数据竞争。
		c.mx.offMu.Lock()
		c.mx.pageSize = ps
		c.mx.offSeg = map[uint32][]byte{}
		c.mx.offMu.Unlock()
		c.mx.memMu.Lock()
		c.mx.memSeg = map[uint32][]byte{}
		c.mx.memMu.Unlock()
	}
}

// NewClogReader 依据 datadir 自动定位 CLOG 目录。
// PG：<datadir>/pg_xact；金仓：<datadir>/sys_xact。两者都试，先命中者用。
func NewClogReader(datadir string) *ClogReader {
	c := &ClogReader{segCache: map[uint32][]byte{}, subCache: map[uint32][]byte{}, resCache: map[uint32]uint8{}, pageSize: 8192}
	if datadir == "" {
		return c
	}
	// v1.2.2 修复（BUG-3）：顺带取 nextXid 作为水位。读不到就留 0（不校验），
	// 不影响原有判定能力——宁可不校验，也不能因为控制文件缺失而整体降级。
	if nx, err := ReadNextXid(datadir); err == nil {
		c.NextXid = nx
	}
	// v1.3.0（五审项4）：顺带挂载 multixact 解析器。目录缺失不影响 CLOG 本职，
	// judgeXmax 的 multi 分支按不可判回退启发式。
	c.mx = NewMultiXactReader(datadir, 0)
	for _, n := range []string{"pg_xact", "sys_xact"} {
		p := filepath.Join(datadir, n)
		if fi, err := os.Stat(p); err == nil && fi.IsDir() {
			c.dir = p
			c.name = n
			break
		}
	}
	for _, n := range []string{"pg_subtrans", "sys_subtrans"} {
		p := filepath.Join(datadir, n)
		if fi, err := os.Stat(p); err == nil && fi.IsDir() {
			c.subDir = p
			break
		}
	}
	return c
}

// Available：CLOG 目录是否可用（不可用时所有查询返回「不可判」）
func (c *ClogReader) Available() bool { return c != nil && c.dir != "" }

// Dir 返回实际使用的 CLOG 目录（空=不可用）
func (c *ClogReader) Dir() string {
	if c == nil {
		return ""
	}
	return c.dir
}

// loadSeg：读取段文件（带缓存）。返回 nil 表示该段不存在/读取失败。
//
// v1.2.2 修复（BUG-2）：旧实现只调用一次 f.Read(buf)，Go 的 Read 不保证读满，
// 短读（n < clogSegBytes 且 err==nil）后 buf 被截成 buf[:n] 存入缓存；
// 之后同段的其他 xid 若落在 n 之后，会因 int(byteNo) >= len(buf) 被误判为
// 「段缺失」，把本可判定的元组归入 Unknown（不可判）。现改为循环读满。
func (c *ClogReader) loadSeg(segno uint32) []byte {
	c.segMu.Lock()
	defer c.segMu.Unlock()
	if c.segCache == nil {
		c.segCache = map[uint32][]byte{}
	}
	if v, ok := c.segCache[segno]; ok {
		return v
	}
	segBytes := c.segBytes()
	buf := make([]byte, segBytes)
	p := filepath.Join(c.dir, fmt.Sprintf("%04X", segno))
	f, err := os.Open(p)
	if err != nil {
		c.segCache[segno] = nil
		return nil
	}
	defer f.Close()
	n, err := io.ReadFull(f, buf)
	if n == 0 {
		c.segCache[segno] = nil
		return nil
	}
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		c.segCache[segno] = nil
		return nil
	}
	if n < segBytes {
		// 段文件按页惰性扩展，尾部短读属正常（本段尚未写满）；保留可用前缀，
		// 越界访问按「不可判」处理（Status 里有 len 检查）。
		buf = buf[:n]
	}
	c.segCache[segno] = buf
	return buf
}

// Status 返回可用于可见性判断的 xid 状态；-1 表示不可判。
// SUB_COMMITTED 必须沿 pg_subtrans 父链解析：父提交才算提交，父回滚则回滚，
// 父仍在执行或父链缺失/成环/超过深度上限时不可判。
// 每次外层查询只计一次统计，父链内部读取不重复放大 Queries。
func (c *ClogReader) Status(xid uint32) int {
	if c == nil || c.dir == "" {
		return -1
	}
	st := c.resolveStatus(xid, make(map[uint32]bool), 0)
	atomic.AddInt64(&c.Queries, 1)
	switch st {
	case ClogCommitted:
		atomic.AddInt64(&c.Committed, 1)
	case ClogAborted:
		atomic.AddInt64(&c.Aborted, 1)
	default:
		atomic.AddInt64(&c.Unknown, 1)
	}
	return st
}

const maxSubtransDepth = 64

func (c *ClogReader) resolveStatus(xid uint32, seen map[uint32]bool, depth int) int {
	if depth >= maxSubtransDepth || seen[xid] {
		return -1
	}
	seen[xid] = true
	st := c.rawStatus(xid)
	if st != ClogSubCommitted {
		return st
	}
	parent := c.parentXid(xid)
	if parent < 3 {
		return -1
	}
	parentStatus := c.resolveStatus(parent, seen, depth+1)
	if parentStatus == ClogInProgress {
		return -1
	}
	return parentStatus
}

// rawStatus 只读 CLOG 的原始 2-bit 状态，不解释 SUB_COMMITTED。
func (c *ClogReader) rawStatus(xid uint32) int {
	// 1=BootstrapTransactionId、2=FrozenTransactionId 恒视为已提交；
	// 0=InvalidTransactionId 不是有效事务，按不可判处理（v1.4.3 六审 B3：
	// 旧实现把 0 也当已提交，与 PG TransactionIdDidCommit(Invalid)=false 相悖）。
	if xid < 3 {
		if xid == 0 {
			return -1
		}
		return ClogCommitted
	}
	// nextXid 是分配水位；相等或按循环顺序位于其后都表示未来 XID。
	if c.NextXid != 0 && !TransactionIdPrecedes(xid, c.NextXid) {
		return -1
	}
	c.resMu.Lock()
	if v, ok := c.resCache[xid]; ok {
		c.resMu.Unlock()
		return int(v)
	}
	c.resMu.Unlock()

	perSeg := c.xactsPerSeg()
	segno := xid / perSeg
	off := xid % perSeg
	byteNo := off / 4
	shift := (off % 4) * 2
	buf := c.loadSeg(segno)
	if buf == nil || int(byteNo) >= len(buf) {
		return -1
	}
	st := int((buf[byteNo] >> shift) & 0x03)
	c.resMu.Lock()
	if c.resCache == nil {
		c.resCache = map[uint32]uint8{}
	}
	c.resCache[xid] = uint8(st)
	c.resMu.Unlock()
	return st
}

// parentXid 按 SUBTRANS SLRU 物理布局读取父事务：每页 pageSize/4 个 uint32，
// 每段 32 页，段内不额外保留页头（与 CLOG/multixact SLRU 一致）。
func (c *ClogReader) parentXid(xid uint32) uint32 {
	if c.subDir == "" || c.pageSize <= 0 {
		return 0
	}
	perPage := uint32(c.pageSize / 4)
	perSeg := perPage * slruPagesPerSegment
	segno := xid / perSeg
	entry := xid % perSeg
	off := entry * 4
	buf := c.loadSubSeg(segno)
	if buf == nil || int(off)+4 > len(buf) {
		return 0
	}
	return binary.LittleEndian.Uint32(buf[off : off+4])
}

func (c *ClogReader) loadSubSeg(segno uint32) []byte {
	c.subMu.Lock()
	defer c.subMu.Unlock()
	if v, ok := c.subCache[segno]; ok {
		return v
	}
	segBytes := c.segBytes()
	buf := make([]byte, segBytes)
	f, err := os.Open(filepath.Join(c.subDir, fmt.Sprintf("%04X", segno)))
	if err != nil {
		if c.subCache == nil {
			c.subCache = map[uint32][]byte{}
		}
		c.subCache[segno] = nil
		return nil
	}
	defer f.Close()
	n, err := io.ReadFull(f, buf)
	if n == 0 || (err != nil && err != io.EOF && err != io.ErrUnexpectedEOF) {
		if c.subCache == nil {
			c.subCache = map[uint32][]byte{}
		}
		c.subCache[segno] = nil
		return nil
	}
	buf = buf[:n]
	if c.subCache == nil {
		c.subCache = map[uint32][]byte{}
	}
	c.subCache[segno] = buf
	return buf
}

// Stats 返回统计快照
func (c *ClogReader) Stats() (queries, committed, aborted, unknown int64) {
	if c == nil {
		return
	}
	return atomic.LoadInt64(&c.Queries), atomic.LoadInt64(&c.Committed),
		atomic.LoadInt64(&c.Aborted), atomic.LoadInt64(&c.Unknown)
}

// ---------- pg_control 解析 ----------

// ReadNextXid 从 pg_control（金仓 sys_control）读取 nextXid。
//
// 布局（实测，PG 12~18 与金仓 V8R6C9B14 / V9R1C2B14 一致）：
//
//	offset  0  pg_control_version  uint32
//	...
//	offset 24  checkPoint LSN...
//	offset 64  nextXid             uint32  ← 本函数目标
//
// 金仓把文件名改成了 global/sys_control，内容布局未变。
func ReadNextXid(datadir string) (uint32, error) {
	if datadir == "" {
		return 0, fmt.Errorf("未指定数据目录")
	}
	var lastErr error
	for _, n := range []string{"pg_control", "sys_control"} {
		p := filepath.Join(datadir, "global", n)
		b, err := os.ReadFile(p)
		if err != nil {
			lastErr = err
			continue
		}
		if len(b) < clogCtlOffset+4 {
			lastErr = fmt.Errorf("%s 长度不足（%d 字节）", p, len(b))
			continue
		}
		return binary.LittleEndian.Uint32(b[clogCtlOffset : clogCtlOffset+4]), nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("未找到 pg_control / sys_control")
	}
	return 0, lastErr
}
