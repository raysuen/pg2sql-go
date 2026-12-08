// pg2sql MultiXact（pg_multixact/sys_multixact）离线解析：v1.3.0 新增（五审项4）。
//
// 背景：heapam.h 的 HEAP_XMAX_IS_MULTI 表示 xmax 是一个 multixact——多个事务
// 对同一元组「加锁 + 可选的更新」的集合。离线可见性判定必须回答的问题是：
// 该 multi 里有没有 updater（更新成员）？updater 的事务最终提交了没有？
// 权威语义（heapam_visibility.c HeapTupleSatisfiesMVCC，PG12 源码 1085-1112 行）：
//
//   - multi 里没有 updater（纯锁）                  → 行可见
//   - updater 事务已提交                             → 行不可见（旧版本已死）
//   - updater 事务已回滚 / 崩溃残留（in-progress）    → 行可见
//
// v1.2.29 及之前的启发式（IS_MULTI 且 hint 未置 LOCK_ONLY → 一律判删）在
// 「updater 未提交即宕机、INVALID hint 未物化」时会把活行判成死行。
// 本文件彻底解决：直接解析 <PGDATA>/pg_multixact（金仓 sys_multixact）下的
// offsets/members 文件找到 updater 成员，再用 ClogReader 查其 CLOG 状态。
// 目录/成员不可用时回退 v1.2.29 启发式，行为不劣化。
//
// 文件布局（以下每一条都以源码/实测双重核对，勿凭记忆改动）：
//
//	offsets：每条 4 字节（MultiXactOffset = uint32，见 multixact.h
//	  MaxMultiXactOffset=0xFFFFFFFF），条目下标 = multi id（下标 0 未使用），
//	  值 = 该 multi 成员在 members 空间的起始 offset。无页头。
//	  每页 MULTIXACT_OFFSETS_PER_PAGE = BLCKSZ/4 条；每段 SLRU_PAGES_PER_SEGMENT=32 页。
//	  实测（2026-11-26，PG12.22/PG18.7 本地 docker）：multi 1 的 offsets 条目在
//	  文件字节 4 处（01 00 00 00），无任何页头。
//
//	members：分离存储的「组」结构（multixact.c MULTIXACT_MEMBERGROUP_SIZE）：
//	  每组 20 字节 = 4 字节 status flags + 4×4 字节 xid，每组容纳 4 个成员；
//	  每页 MULTIXACT_MEMBERGROUPS_PER_PAGE = BLCKSZ/20 组（8k 页 = 409 组，页尾
//	  浪费 12 字节）；每页成员数 = 409×4 = 1636。成员 offset i 定位：
//	    groupOff = ((i/4) % groupsPerPage) * 20
//	    status   = page[groupOff + (i%4)]          ← 1 字节，bitShift=(i%4)*8
//	    xid      = LE32(page[groupOff+4+(i%4)*4])
//	  status 枚举（multixact.h，PG12 起 0 起步，勿与旧资料 0x01 起步混淆）：
//	    0=ForKeyShare 1=ForShare 2=ForNoKeyUpdate 3=ForUpdate
//	    4=NoKeyUpdate 5=Update；ISUPDATE_from_mxstatus = status > 3。
//	  实测（2026-11-26）：PG12.22 / PG18.7 / 金仓 V9R1C10 三环境布局一致；
//	  WAL 对照：CREATE_ID 1 offset 1 nmembers 2: 544(keysh) 545(nokeyupd) →
//	  文件字节 1=0x00(keysh)、字节 2=0x04(nokeyupd)、字节 8=544、字节 12=545，逐一吻合。
//
// 已知限制（与 CLOG 同源，务必保留在文档中）：
//   - members/offsets 同为 SLRU 延迟落盘，导出前应 CHECKPOINT 或停机；
//   - multi 是实例最新一个（offsets[m+1] 尚未写）或段文件缺失时「成员数不可判」，
//     回退 v1.2.29 启发式（判删）；
//   - 页大小（BLCKSZ）支持 8K/16K/32K：生产路径由 app 层从 pg_control 探测后显式
//     传入；未传入时按 offsets 段文件尺寸启发式（单页段可判定），否则回落 8K。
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

// ---------- MultiXactStatus（PG12+ 枚举值，multixact.h） ----------
const (
	mxStatusForKeyShare    = 0x00
	mxStatusForShare       = 0x01
	mxStatusForNoKeyUpdate = 0x02
	mxStatusForUpdate      = 0x03
	mxStatusNoKeyUpdate    = 0x04
	mxStatusUpdate         = 0x05
)

// mxStatusIsUpdate：仅 PostgreSQL 已定义的 NoKeyUpdate/Update 是更新成员。
// 损坏成员状态不得因“大于 ForUpdate”而被解释为 updater。
func mxStatusIsUpdate(s uint8) bool {
	return s == mxStatusNoKeyUpdate || s == mxStatusUpdate
}

// ---------- 布局常量（multixact.c，按 BLCKSZ=8192 推导、运行时按页大小缩放） ----------
const (
	mxFlagBytesPerGroup = 4
	mxMembersPerGroup   = 4
	mxMemberGroupSize   = 20 // 4×4B xid + 4B flags
	slruPagesPerSegment = 32 // slru.c SLRU_PAGES_PER_SEGMENT
)

// mxMember：一个 multi 的成员（xid + 加锁/更新状态）。
type mxMember struct {
	Xid    uint32
	Status uint8
}

// MultiXactReader：pg_multixact/sys_multixact 离线读取器（并发安全）。
type MultiXactReader struct {
	offDir   string // <PGDATA>/pg_multixact/offsets 或 sys_multixact/offsets
	memDir   string // <PGDATA>/pg_multixact/members  或 sys_multixact/members
	name     string // "pg_multixact" / "sys_multixact"（日志用）
	pageSize int    // SLRU 页大小（BLCKSZ），8K=8192 / 16K=16384 / 32K=32768
	datadir  string // PGDATA 根（pg_control nextMultiOffset 兜底用）

	offMu  sync.Mutex
	offSeg map[uint32][]byte // offsets 段缓存
	memMu  sync.Mutex
	memSeg map[uint32][]byte // members 段缓存

	// 统计（atomic）
	Queries      int64 // 解析过成员的 multi 个数
	Unresolved   int64 // offsets/成员不可判（回退启发式）
	PureLock     int64 // 无 updater 成员（纯锁）
	UpdCommitted int64 // updater 已提交 → 死行
	UpdAborted   int64 // updater 已回滚 → 活行
	UpdUnknown   int64 // updater CLOG 不可判
}

// NewMultiXactReader 依据 datadir 定位 multixact 目录（PG pg_multixact / 金仓 sys_multixact）。
// pageSize 传 0 时按 offsets 目录段文件尺寸启发式探测（8K/16K/32K），探测不出按
// 8192 处理；生产路径应由 app 层传入 pg_control 探测到的权威 BLCKSZ。
// 目录不存在返回 dir 为空的 reader（不可用）。
func NewMultiXactReader(datadir string, pageSize int) *MultiXactReader {
	mx := &MultiXactReader{
		offSeg:  map[uint32][]byte{},
		memSeg:  map[uint32][]byte{},
		datadir: datadir,
	}
	if datadir == "" {
		return mx
	}
	for _, n := range []string{"pg_multixact", "sys_multixact"} {
		off := filepath.Join(datadir, n, "offsets")
		mem := filepath.Join(datadir, n, "members")
		if fi, err := os.Stat(off); err == nil && fi.IsDir() {
			if fi2, err2 := os.Stat(mem); err2 == nil && fi2.IsDir() {
				mx.offDir = off
				mx.memDir = mem
				mx.name = n
				break
			}
		}
	}
	if mx.offDir == "" {
		return mx
	}
	mx.pageSize = mx.detectPageSize(pageSize)
	return mx
}

// Available：multixact 目录是否可用。
func (mx *MultiXactReader) Available() bool { return mx != nil && mx.offDir != "" && mx.memDir != "" }

// Name 返回实际使用的目录名（日志用）。
func (mx *MultiXactReader) Name() string {
	if mx == nil {
		return ""
	}
	return mx.name
}

// detectPageSize：显式指定优先（调用方应传 BLCKSZ，权威值）；缺省时取 offsets
// 目录最小段文件尺寸做启发式——段文件按页惰性扩展，若恰好 1 页则可直接判定页大小
// （8K/16K/32K）；多页段无法从文件大小唯一反推，回落 8192 并在 Available 处按
// 8K 处理（生产路径由 app 层注入显式页大小，不依赖此启发式）。
func (mx *MultiXactReader) detectPageSize(explicit int) int {
	for _, s := range knownPageSizes {
		if explicit == int(s) {
			return explicit
		}
	}
	ents, err := os.ReadDir(mx.offDir)
	if err != nil || len(ents) == 0 {
		return 8192
	}
	min := int64(0)
	for _, e := range ents {
		fi, err := e.Info()
		if err != nil || fi.IsDir() || fi.Size() == 0 {
			continue
		}
		s := fi.Size()
		if min == 0 || s < min {
			min = s
		}
	}
	switch min {
	case 8192:
		return 8192
	case 16384:
		return 16384
	case 32768:
		return 32768
	}
	return 8192
}

// loadSeg：读段文件整段进缓存（SLRU 文件按页延展，可能不足满段 32 页）。
// 返回 nil 表示不存在/读取失败。
func (mx *MultiXactReader) loadSeg(dir string, cache map[uint32][]byte, mu *sync.Mutex, segno uint32) []byte {
	mu.Lock()
	defer mu.Unlock()
	if v, ok := cache[segno]; ok {
		return v
	}
	p := filepath.Join(dir, fmt.Sprintf("%04X", segno))
	f, err := os.Open(p)
	if err != nil {
		cache[segno] = nil
		return nil
	}
	defer f.Close()
	// 段文件尺寸不定（1~32 页），整文件读入
	buf, err := io.ReadAll(f)
	if err != nil || len(buf) == 0 {
		cache[segno] = nil
		return nil
	}
	cache[segno] = buf
	return buf
}

// offsetsPerPage / membersPerPage / groupsPerPage 按页大小派生。
func (mx *MultiXactReader) offsetsPerPage() int { return mx.pageSize / 4 }
func (mx *MultiXactReader) groupsPerPage() int  { return mx.pageSize / mxMemberGroupSize }
func (mx *MultiXactReader) membersPerPage() int { return mx.groupsPerPage() * mxMembersPerGroup }

// OffsetEntry：读 offsets[m]（multi m 的成员起始 offset）。返回 (值, 是否可判)。
func (mx *MultiXactReader) OffsetEntry(m uint32) (uint32, bool) {
	if !mx.Available() {
		return 0, false
	}
	opp := mx.offsetsPerPage()
	page := m / uint32(opp)
	seg := page / slruPagesPerSegment
	segOff := (page % slruPagesPerSegment) * uint32(mx.pageSize)
	idx := m % uint32(opp)
	buf := mx.loadSeg(mx.offDir, mx.offSeg, &mx.offMu, seg)
	if buf == nil {
		return 0, false
	}
	off := int(segOff) + int(idx)*4
	if off+4 > len(buf) {
		return 0, false
	}
	return binary.LittleEndian.Uint32(buf[off : off+4]), true
}

// MemberAt：读 members 空间 offset=i 处的成员。返回 (成员, 是否可判)。
func (mx *MultiXactReader) MemberAt(i uint32) (mxMember, bool) {
	if !mx.Available() {
		return mxMember{}, false
	}
	mpp := mx.membersPerPage()
	page := i / uint32(mpp)
	seg := page / slruPagesPerSegment
	segOff := (page % slruPagesPerSegment) * uint32(mx.pageSize)
	groupIdx := (i / mxMembersPerGroup) % uint32(mx.groupsPerPage())
	groupOff := int(segOff) + int(groupIdx)*mxMemberGroupSize
	buf := mx.loadSeg(mx.memDir, mx.memSeg, &mx.memMu, seg)
	if buf == nil {
		return mxMember{}, false
	}
	slot := int(i % mxMembersPerGroup)
	stOff := groupOff + slot
	xidOff := groupOff + mxFlagBytesPerGroup + slot*4
	if xidOff+4 > len(buf) || stOff >= len(buf) {
		return mxMember{}, false
	}
	return mxMember{
		Xid:    binary.LittleEndian.Uint32(buf[xidOff : xidOff+4]),
		Status: buf[stOff],
	}, true
}

// pg_control 偏移（CheckPoint 段从 24 起，32 位字实测锚定，PG12.22/PG18.7 双版本核对：
// 64=nextXid（clog.go 同源）、72=nextOid、76=nextMulti、80=nextMultiOffset。
// 2026-11-26 本地 docker 对照 pg_controldata：PG12 NextXID 550@64/NextOID 34665@72/
// NextMultiXactId 3@76/NextMultiOffset 5@80，PG18（815/34659/2/3）同布局一致）。
const (
	pgCtlNextMulti       = 76
	pgCtlNextMultiOffset = 80
)

// ReadNextMultiOffset：从 pg_control/sys_control 读 (nextMulti, nextMultiOffset)。
// 用于 members 成员数兜底——multi 是实例最新一个时 offsets[m+1] 尚未写
// （SLRU 页预清零，读到 0），服务端语义即以 nextOffset 为端点
// （multixact.c GetMultiXactIdMembers 情形 1）。
func ReadNextMultiOffset(datadir string) (uint32, uint32, bool) {
	if datadir == "" {
		return 0, 0, false
	}
	var lastErr error
	for _, n := range []string{"pg_control", "sys_control"} {
		p := filepath.Join(datadir, "global", n)
		b, err := os.ReadFile(p)
		if err != nil {
			lastErr = err
			continue
		}
		if len(b) < pgCtlNextMultiOffset+4 {
			lastErr = fmt.Errorf("%s 长度不足（%d 字节）", p, len(b))
			continue
		}
		return binary.LittleEndian.Uint32(b[pgCtlNextMulti : pgCtlNextMulti+4]),
			binary.LittleEndian.Uint32(b[pgCtlNextMultiOffset : pgCtlNextMultiOffset+4]), true
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("未找到 pg_control / sys_control")
	}
	return 0, 0, false
}

// Members：取 multi m 的全部成员。成员数推导两级：
//
//	① offsets[m+1] - offsets[m]（常规情形）；
//	② offsets[m+1] 缺失/为 0（m 是实例最新 multi，SLRU 页预清零）→
//	   端点取 pg_control 的 nextMultiOffset（服务端 GetMultiXactIdMembers 同款兜底）。
//
// 返回 (nil, false) 表示不可判。空成员集物理上不存在，按不可判处理。
func (mx *MultiXactReader) Members(m uint32) ([]mxMember, bool) {
	start, ok := mx.OffsetEntry(m)
	if !ok || start == 0 {
		return nil, false
	}
	next, ok := mx.OffsetEntry(m + 1)
	if !ok || next == 0 {
		// 情形②：pg_control nextMultiOffset 兜底
		ctlNextMulti, ctlNext, ctlOK := ReadNextMultiOffset(mx.datadir)
		if !ctlOK || m+1 != ctlNextMulti || ctlNext <= start {
			return nil, false
		}
		next = ctlNext
	}
	if next < start {
		return nil, false
	}
	count := next - start
	// 成员数合理性闸门：出现超大值几乎必然是 offsets 段错位/写了一半，
	// 按不可判处理。
	if count == 0 || count > 1<<20 {
		return nil, false
	}
	members := make([]mxMember, 0, count)
	for i := start; i < next; i++ {
		mm, ok := mx.MemberAt(i)
		if !ok || mm.Status > mxStatusUpdate || mm.Xid == 0 {
			// 成员 xid=0（InvalidTransactionId）物理上不存在，属目录损坏信号：
			// 继续解析可能把“updater xid 0”送进 CLOG 得到不可信结论，按不可判
			// 回退启发式。（v1.4.6 十二审 S3）
			return nil, false // 任一成员非法即无法证明纯锁/updater 结论
		}
		members = append(members, mm)
	}
	return members, true
}

// PageDebugSize：当前页大小（日志用）。
func (mx *MultiXactReader) PageDebugSize() int {
	if mx == nil {
		return 0
	}
	return mx.pageSize
}

// Stats 返回 multixact 解析统计快照。
func (mx *MultiXactReader) Stats() (queries, unresolved, pureLock, updCommitted, updAborted, updUnknown int64) {
	if mx == nil {
		return
	}
	return atomic.LoadInt64(&mx.Queries), atomic.LoadInt64(&mx.Unresolved),
		atomic.LoadInt64(&mx.PureLock), atomic.LoadInt64(&mx.UpdCommitted),
		atomic.LoadInt64(&mx.UpdAborted), atomic.LoadInt64(&mx.UpdUnknown)
}

// UpdateXid：找出 multi m 的 updater 成员（NoKeyUpdate/Update）。
// 返回 (updaterXid, 是否有 updater, 是否可判)。不可判时 found=false、det=false，
// 调用方回退启发式。统计在此处记账（一次 Members 调用记一次）。
func (mx *MultiXactReader) UpdateXid(m uint32) (uint32, bool, bool) {
	if !mx.Available() {
		return 0, false, false
	}
	atomic.AddInt64(&mx.Queries, 1)
	members, ok := mx.Members(m)
	if !ok {
		atomic.AddInt64(&mx.Unresolved, 1)
		return 0, false, false
	}
	for _, mm := range members {
		if mxStatusIsUpdate(mm.Status) {
			return mm.Xid, true, true
		}
	}
	atomic.AddInt64(&mx.PureLock, 1)
	return 0, false, true
}
