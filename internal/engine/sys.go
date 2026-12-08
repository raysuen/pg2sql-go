// Author: raysuen
package engine

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"pg2sql/internal/datatype"
	"pg2sql/internal/logx"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// ---------- v1.4.2（审计 P2-11）：系统目录 I/O 错误留痕 ----------
//
// 旧实现把 os.Open 失败当成"空目录"返回 (true,0)，页读取失败直接 break 后仍
// 返回成功，调用方无法区分"正常无数据"与"权限不足/文件损坏/IO 错误"，可能
// 静默遗漏表、列或对象定义。这里把非 ENOENT 的错误集中登记，由报告层披露。
var (
	sysScanErrMu sync.Mutex
	sysScanErrs  []string
)

// 系统目录复用主线程已构造的 CLOG reader。键可以是 PGDATA，也可以是单个
// 数据库目录；遍历时同时匹配路径本身及其祖先，覆盖 base/<oid> 与 global。
var (
	catalogClogMu sync.RWMutex
	catalogClog   = map[string]*ClogReader{}
)

func catalogDirKey(path string) string {
	if path == "" {
		return ""
	}
	if abs, err := filepath.Abs(path); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(path)
}

// SetCatalogClogReader 注册系统目录使用的 CLOG reader；传 nil 清除该目录。
func SetCatalogClogReader(dbDir string, reader *ClogReader) {
	key := catalogDirKey(dbDir)
	if key == "" {
		return
	}
	catalogClogMu.Lock()
	if reader == nil {
		delete(catalogClog, key)
	} else {
		catalogClog[key] = reader
	}
	catalogClogMu.Unlock()
}

// ClearCatalogClogReaders 清除全部系统目录 CLOG 注册（导出收尾时调用）。
func ClearCatalogClogReaders() {
	catalogClogMu.Lock()
	catalogClog = map[string]*ClogReader{}
	catalogClogMu.Unlock()
}

func catalogClogForPath(path string) *ClogReader {
	key := catalogDirKey(path)
	catalogClogMu.RLock()
	defer catalogClogMu.RUnlock()
	for {
		if reader := catalogClog[key]; reader != nil {
			return reader
		}
		parent := filepath.Dir(key)
		if parent == key {
			return nil
		}
		key = parent
	}
}

func noteSysScanErr(path string, err error) {
	if err == nil {
		return
	}
	sysScanErrMu.Lock()
	sysScanErrs = append(sysScanErrs, path+": "+err.Error())
	sysScanErrMu.Unlock()
}

// TakeSysScanErrors：取出并清空已登记的系统目录 I/O 错误（单次运行收尾用）。
func TakeSysScanErrors() []string {
	sysScanErrMu.Lock()
	defer sysScanErrMu.Unlock()
	out := sysScanErrs
	sysScanErrs = nil
	return out
}

// ---------- 系统表元组遍历 ----------
// v1.0.49 修复（E1）：由 chan 改为 range-over-func（Go 1.23）。
// 原 chan 版本在消费者提前 break 时（如 OID 查找路径只取第一条），
// 生产者 goroutine 永久阻塞在 out <- 上，泄漏 goroutine + 文件句柄；
// 且 2019-2027 索引查找 O(N²) 调用点反复触发。改用 yield 后，
// break 即返回 false，遍历立即退出并释放 fd。签名对 `for range` 调用点完全兼容。
func IterSysTuples(path string, pgVersion int, isKB bool) func(yield func(*HeapTuple) bool) {
	// ENOENT 仍是可选系统目录的合法缺省；其它错误同时告警并进入全局报告收集器。
	return IterSysTuplesWithError(path, pgVersion, isKB, func(err error) {
		reportLegacySysError(path, err)
	})
}

// IterSysTuplesWithError：遍历系统目录元组，并通过 onError 传播 open/stat/read/
// readdir 错误。正常空目录/空文件不会调用 onError。遍历器保持 range-over-func
// 形态，现有 `for tup := range ...` 调用方式不变。
func IterSysTuplesWithError(path string, pgVersion int, isKB bool, onError func(error)) func(yield func(*HeapTuple) bool) {
	if onError == nil {
		onError = func(error) {}
	}
	return func(yield func(*HeapTuple) bool) {
		clog := catalogClogForPath(path)
		// v1.0.56 修复（P3-G12）：系统目录（pg_attribute/pg_class 等）超过 1GB
		// 存在 .1/.2 续段文件，旧版单文件顺序读会静默丢失后半段表/列。
		//
		// v1.2.22：pageBase 累计段页数，使 SelfTID 的 block 与磁盘全局页号一致
		// （t_ctid 里的 block 也是全局口径；若按段内页号回填，跨段时会误判自指）。
		segs, err := SegFilesWithError(path)
		if err != nil {
			onError(err)
			return
		}
		pageBase := uint32(0)
		for _, seg := range segs {
			ok, npages, err := iterSysTuplesOneWithClog(seg, pgVersion, isKB, pageBase, yield, clog)
			if err != nil {
				onError(fmt.Errorf("系统表段 %s: %w", seg, err))
				return
			}
			if !ok {
				return
			}
			pageBase += npages
		}
	}
}

// reportLegacySysError：旧 API 无错误返回值，必须同时告警并保留全局报告收集。
func reportLegacySysError(path string, err error) {
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return
	}
	noteSysScanErr(path, err)
	logx.Logf("警告: 系统表遍历失败 %s: %v", path, err)
}

// IterSysTuplesOne：扫描单个段文件；yield 返回 false 时 ok=false 终止整体遍历。
// 返回 (ok, npages)：npages 供调用方累计全局页基址。错误通过兼容包装器告警；
// 新调用方使用 IterSysTuplesOneWithError。
func IterSysTuplesOne(path string, pgVersion int, isKB bool, pageBase uint32, yield func(*HeapTuple) bool) (bool, uint32) {
	ok, npages, err := IterSysTuplesOneWithError(path, pgVersion, isKB, pageBase, yield)
	if err != nil {
		reportLegacySysError(path, err)
	}
	return ok, npages
}

// IterSysTuplesOneWithError：扫描单个段文件并传播底层错误。
// 返回 (ok, npages, err)：yield 返回 false 时 ok=false、err=nil。
func IterSysTuplesOneWithError(path string, pgVersion int, isKB bool, pageBase uint32, yield func(*HeapTuple) bool) (ok bool, npages uint32, err error) {
	return iterSysTuplesOneWithClog(path, pgVersion, isKB, pageBase, yield, nil)
}

func iterSysTuplesOneWithClog(path string, pgVersion int, isKB bool, pageBase uint32, yield func(*HeapTuple) bool, clog *ClogReader) (ok bool, npages uint32, err error) {
	f, err := os.Open(path)
	if err != nil {
		return false, 0, fmt.Errorf("open: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return false, 0, fmt.Errorf("stat: %w", err)
	}
	if fi.Mode().IsRegular() {
		// 继续按堆页读取。
	} else if fi.IsDir() {
		// 目录本身没有系统表元组；正常空目录与 open/stat 失败必须区分。
		return true, 0, nil
	} else {
		return false, 0, fmt.Errorf("不是普通文件: %s", path)
	}
	if fi.Size() == 0 {
		return true, 0, nil
	}
	ps := 8192
	buf := make([]byte, 130)
	// v1.3.0（五审项5c）：压平嵌套的 `ps=8192` 兜底赋值（原 else 分支回写初始值，
	// 语义冗余且易误读为死代码）。行为等价：探测成功用探测值；探测失败且文件
	// 不大于 32MB 时整文件当单页；其余保持 8192。
	n, rerr := io.ReadFull(f, buf)
	if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
		return false, 0, fmt.Errorf("read 页头: %w", rerr)
	}
	if n >= 130 {
		if d := detectPageSize(buf[:n]); d > 0 {
			ps = d
		} else if fi.Size() <= 32768 {
			ps = int(fi.Size())
		}
	} else if fi.Size() <= 32768 {
		ps = int(fi.Size())
	}
	if ps <= 0 {
		return false, 0, fmt.Errorf("无法确定页大小")
	}
	npages = uint32(fi.Size() / int64(ps))
	pageBuf := make([]byte, ps)
	if _, err := f.Seek(0, 0); err != nil {
		return false, 0, fmt.Errorf("seek: %w", err)
	}
	for pageno := 0; pageno < int(npages); pageno++ {
		// v1.0.63（C-4）：短读不再当 EOF（见 readFullPage）
		if _, err := readFullPage(f, pageBuf); err != nil {
			return false, npages, fmt.Errorf("read 页 %d: %w", pageno, err)
		}
		lay := TryStandardLayout(pageBuf, ps)
		if lay == nil {
			lay = TryAutoLayout(pageBuf, ps)
		}
		if lay == nil {
			continue
		}
		lower := int(lay.Lower)
		for i := 0; lay.HeaderEnd+4*i+4 <= lower; i++ {
			rawID := uint32(datatype.U16(pageBuf, lay.HeaderEnd+4*i)) | uint32(datatype.U16(pageBuf, lay.HeaderEnd+4*i+2))<<16
			off := int(rawID & 0x7FFF)
			flags := (rawID >> 15) & 0x03
			ln := int((rawID >> 17) & 0x7FFF)
			if flags != ITEMID_NORMAL || off >= ps || ln > ps || off+ln > ps {
				continue
			}
			tup := ParseTuple(append([]byte(nil), pageBuf[off:off+ln]...), pgVersion)
			if tup == nil {
				continue
			}
			if clog != nil {
				// 与主导出一致：CLOG 不可判时保留元组，不能把 uncertain 当成确定删除。
				if !tup.IsLiveCLog(clog, false) {
					continue
				}
			} else if !tup.IsLive() {
				continue
			}
			// v1.2.22：回填物理位置（全局页号 + 行指针序号，行指针从 1 开始计）
			tup.SelfTID = PackTID(pageBase+uint32(pageno), uint16(i+1))
			if !yield(tup) {
				return false, npages, nil
			}
		}
	}
	// 整除页数不能掩盖文件尾部的非零残页。残页不是完整堆页，绝不扫描，
	// 但必须与普通表的坏页一样告警并进入系统目录 I/O 报告。
	if remainder := fi.Size() % int64(ps); remainder > 0 {
		tail := make([]byte, remainder)
		n, rerr := io.ReadFull(f, tail)
		if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
			return true, npages, fmt.Errorf("read 残页: %w", rerr)
		}
		if n > 0 && !ZeroPage(tail[:n]) {
			terr := fmt.Errorf("第 %d 页为非零短尾残页（%d/%d 字节），未扫描", npages, n, ps)
			logx.Logf("警告: 系统表 %s %v", path, terr)
			return true, npages, terr
		}
	}
	return true, npages, nil
}

func ProbePageSize(path string) int {
	ps, err := ProbePageSizeWithError(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			noteSysScanErr(path, err)
			logx.Logf("警告: 探测页大小失败 %s: %v（回退 8192）", path, err)
		}
		return 8192
	}
	return ps
}

// ProbePageSizeWithError：探测页大小，并传播 open/stat/read 错误。
func ProbePageSizeWithError(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("open: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return 0, fmt.Errorf("不是普通文件: %s", path)
	}
	buf := make([]byte, 130)
	n, rerr := io.ReadFull(f, buf)
	if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
		return 0, fmt.Errorf("read: %w", rerr)
	}
	if n < 130 {
		if fi.Size() > 0 && fi.Size() <= 32768 {
			return int(fi.Size()), nil
		}
		return 8192, nil
	}
	ps := detectPageSize(buf)
	if ps > 0 {
		return ps, nil
	}
	if fi.Size() > 0 && fi.Size() <= 32768 {
		return int(fi.Size()), nil
	}
	return 8192, nil
}
func AttrFields(tup *HeapTuple, version int, isKB bool) *datatype.AttrRow {
	layout := pgAttributeLayout(version, isKB)
	nulls := tup.GetNulls()
	fields := datatype.ExtractFieldsDirect(tup.Raw, tup.THoff, nulls, layout)
	if len(fields) < 9 {
		return nil
	}
	idx := attrIdx(version, isKB)
	// 语义校验 attalign/attstorage
	aalign := fields[idx["attalign"]]
	astorage := fields[idx["attstorage"]]
	if aalign == nil || len(*aalign) < 1 {
		return nil
	}
	ac := (*aalign)[0]
	if ac != 'c' && ac != 's' && ac != 'i' && ac != 'd' {
		return nil
	}
	if astorage == nil || len(*astorage) < 1 {
		return nil
	}
	sc := (*astorage)[0]
	if sc != 'p' && sc != 'e' && sc != 'm' && sc != 'x' {
		return nil
	}
	u32f := func(i int) uint32 {
		f := fields[i]
		if f != nil && len(*f) >= 4 {
			return binary.LittleEndian.Uint32(*f)
		}
		return 0
	}
	i16f := func(i int) int {
		f := fields[i]
		if f != nil && len(*f) >= 2 {
			return int(int16(binary.LittleEndian.Uint16(*f)))
		}
		return 0
	}
	i32f := func(i int) int {
		f := fields[i]
		if f != nil && len(*f) >= 4 {
			return int(int32(binary.LittleEndian.Uint32(*f)))
		}
		return -1
	}
	c1f := func(i int) string {
		if i < 0 || i >= len(fields) {
			return ""
		}
		f := fields[i]
		if f != nil && len(*f) >= 1 {
			return string((*f)[0])
		}
		return ""
	}
	b1f := func(i int) bool {
		f := fields[i]
		if f == nil || len(*f) == 0 {
			return false
		}
		v := (*f)[0]
		// 0x74 与 't' 同为 116，去掉重复判据；v==1 为部分内核变体兼容保留。
		return v == 1 || v == 't'
	}
	aname := fields[idx["attname"]]
	name := ""
	if aname != nil {
		name = datatype.CString(*aname, 0)
	}
	tx := uint32(0)
	if len(tup.Raw) >= 4 {
		tx = binary.LittleEndian.Uint32(tup.Raw[0:4])
	}
	return &datatype.AttrRow{
		AttRelID:     u32f(idx["attrelid"]),
		AttName:      name,
		AttTypID:     u32f(idx["atttypid"]),
		AttLen:       i16f(idx["attlen"]),
		AttNum:       i16f(idx["attnum"]),
		AttTypMod:    i32f(idx["atttypmod"]),
		AttByVal:     b1f(idx["attbyval"]),
		AttAlign:     c1f(idx["attalign"]),
		AttStorage:   c1f(idx["attstorage"]),
		AttNotNull:   b1f(idx["attnotnull"]),
		AttIsDropped: b1f(idx["attisdropped"]),
		AttGenerated: func() string {
			// 's'=存储生成列（PG12+）、'v'=虚拟生成列（PG18+，不落盘）；
			// 普通列该字节为 '\x00'，归一化为空串
			switch g := c1f(idx["attgenerated"]); g {
			case "s", "v":
				return g
			}
			return ""
		}(),
		// v1.0.63（B-8）：attidentity 'a'/'d' 原样保留（'' 普通列）。
		// 只接受这两个合法值：金仓 V8（PG9.6 内核）目录无 attidentity 列，
		// 硬编码布局在该位置读到的是别的字节，必须过滤掉否则会输出伪 IDENTITY。
		AttIdentity: func() string {
			switch v := c1f(idx["attidentity"]); v {
			case "a", "d":
				return v
			}
			return ""
		}(),
		AttCollation: u32f(idx["attcollation"]),
		// v1.4.3（四审 P1）：快速默认值采集。attmissingval 只在 atthasmissing
		// 为真时有意义（其余情况可能残留上轮 ALTER 的旧值），一并带上真值位。
		AttHasMissing: b1f(idx["atthasmissing"]),
		AttMissingVal: func() []byte {
			f := fields[idx["attmissingval"]]
			if f == nil || len(*f) == 0 {
				return nil
			}
			return *f
		}(),
		TXmin: tx,
	}
}

// ---------- 系统文件探测 ----------
func DetectSysFile(directory string, standardOID int, knownNames map[string]bool, pageSize int) string {
	path, err := DetectSysFileWithError(directory, standardOID, knownNames, pageSize)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		noteSysScanErr(directory, err)
		logx.Logf("警告: 探测系统表失败 %s: %v", directory, err)
	}
	return path
}

// DetectSysFileWithError：探测系统表，并传播 stat/readdir/open/read 错误。
// 正常但未匹配到候选时返回空路径和 nil。
func DetectSysFileWithError(directory string, standardOID int, knownNames map[string]bool, pageSize int) (string, error) {
	if pageSize <= 0 {
		pageSize = 8192 // v1.0.44：调用方未传页大小时用默认，避免候选文件扫描时 0 长度 buf 越界 panic
	}
	stdPath := filepath.Join(directory, strconv.Itoa(standardOID))
	fi, err := os.Stat(stdPath)
	if err == nil {
		if fi.Mode().IsRegular() {
			return stdPath, nil
		}
		return "", fmt.Errorf("系统表候选不是普通文件: %s", stdPath)
	}
	if !os.IsNotExist(err) {
		return "", fmt.Errorf("stat %s: %w", stdPath, err)
	}
	fi, err = os.Stat(directory)
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", directory, err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("不是目录: %s", directory)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return "", fmt.Errorf("readdir %s: %w", directory, err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		if strings.HasSuffix(name, "_fsm") || strings.HasSuffix(name, "_vm") || strings.HasSuffix(name, "_init") {
			continue
		}
		if _, err := strconv.Atoi(name); err != nil {
			continue
		}
		fpath := filepath.Join(directory, name)
		fi, err := os.Stat(fpath)
		if err != nil {
			return "", fmt.Errorf("stat %s: %w", fpath, err)
		}
		if !fi.Mode().IsRegular() || fi.Size() < int64(pageSize) {
			continue
		}
		// 内容检查：前 2 页，第一列 name 是否含已知名称。
		// f 在循环内打开；所有提前 return 分支都必须先 Close。
		f, err := os.Open(fpath)
		if err != nil {
			return "", fmt.Errorf("open %s: %w", fpath, err)
		}
		match, checked := 0, 0
		buf := make([]byte, pageSize)
		var readErr error
		for range 2 {
			n, rerr := io.ReadFull(f, buf)
			if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
				readErr = fmt.Errorf("read %s: %w", fpath, rerr)
				break
			}
			if n < pageSize {
				break
			}
			lay := TryStandardLayout(buf, pageSize)
			if lay == nil {
				lay = TryAutoLayout(buf, pageSize)
			}
			if lay == nil {
				continue
			}
			lower := int(lay.Lower)
			for i := 0; lay.HeaderEnd+4*i+4 <= lower; i++ {
				rawID := uint32(datatype.U16(buf, lay.HeaderEnd+4*i)) | uint32(datatype.U16(buf, lay.HeaderEnd+4*i+2))<<16
				off := int(rawID & 0x7FFF)
				flags := (rawID >> 15) & 0x03
				ln := int((rawID >> 17) & 0x7FFF)
				if flags != ITEMID_NORMAL || off >= pageSize || ln > pageSize || off+ln > pageSize {
					continue
				}
				tup := ParseTuple(buf[off:off+ln], 12)
				if tup == nil || !tup.IsLive() {
					continue
				}
				nulls := tup.GetNulls()
				fields := datatype.ExtractFieldsDirect(tup.Raw, tup.THoff, nulls, []datatype.ColLen{{AttLen: 64, IsVarlena: false, AttAlign: "c"}})
				if len(fields) == 0 || fields[0] == nil {
					continue
				}
				nm := datatype.CString(*fields[0], 0)
				checked++
				if knownNames[nm] {
					match++
				}
				if match >= 2 {
					f.Close()
					return fpath, nil
				}
				if checked > 50 {
					break
				}
			}
		}
		closeErr := f.Close()
		if readErr != nil {
			return "", readErr
		}
		if closeErr != nil {
			return "", fmt.Errorf("close %s: %w", fpath, closeErr)
		}
	}
	return "", nil
}

// pg_attribute 全列布局（版本感知）
//
// 尾部 4 个 varlena 槽（attacl/attoptions/attfdwoptions/attmissingval）都是数组
// 类型（aclitem[]/text[]/text[]/anyarray），PG 中数组 typalign 恒为 'd'——
// v1.4.3（四审 P1）起按 'd' 对齐，attmissingval 的探测/提取依赖该对齐正确落位。
func pgAttributeLayout(version int, isKB bool) []datatype.ColLen {
	if isKB {
		// v1.2.17 修复（P2·金仓 COLLATE 全丢）：末三列的注释与宽度取自实测，
		// 不是照抄 PG —— 金仓的 attinhcount 是 **int4**（PG 是 int2）。
		// 旧布局按 PG 写成 {2,s}，少算 2 字节，紧随其后的 attcollation 就被读到
		// attinhcount 的槽位（普通列恒 0）→ Collation=0 → DDL 里
		// `text COLLATE "C"` 的 COLLATE 整段消失，回灌后排序规则回到库默认。
		// 实测 V8R6C9B14 / V9R1C10B4（pg / oracle / mysql 三种模式一致）：
		//   attnum 26 attinhcount  atttypid=23(int4) len=4
		//   attnum 27 attcollation atttypid=26(oid)  len=4
		// 注：金仓把 tableoid/cmax/xmax/cmin/xmin/ctid 登记为正 attnum 1-6，
		// 但它们不落盘，物理元组仍从 attrelid 开始，故下面 0 号位对应 attrelid。
		fixed := []datatype.ColLen{
			{AttLen: 4, IsVarlena: false, AttAlign: "i"}, {AttLen: 64, IsVarlena: false, AttAlign: "c"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, // relid name typid
			{AttLen: 4, IsVarlena: false, AttAlign: "i"}, {AttLen: 2, IsVarlena: false, AttAlign: "s"}, {AttLen: 2, IsVarlena: false, AttAlign: "s"}, // stattarg len num
			{AttLen: 4, IsVarlena: false, AttAlign: "i"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, // ndims(int4!) cacheoff typmod
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // byval storage align
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // notnull hasdef hasmissing
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // identity generated isdropped
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, // islocal inhcount(int4!) collation
		}
		return append(fixed, []datatype.ColLen{{AttLen: 0, IsVarlena: true, AttAlign: "d"}, {AttLen: 0, IsVarlena: true, AttAlign: "d"}, {AttLen: 0, IsVarlena: true, AttAlign: "d"}, {AttLen: 0, IsVarlena: true, AttAlign: "d"}}...)
	}
	if version == 11 {
		// PG11 FormData_pg_attribute：attidentity 之后直接是 attisdropped，
		// 没有 PG12 才新增的 attgenerated。attinhcount 为 int2，按 2 字节对齐。
		fixed := []datatype.ColLen{
			{AttLen: 4, IsVarlena: false, AttAlign: "i"}, {AttLen: 64, IsVarlena: false, AttAlign: "c"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, // relid name typid
			{AttLen: 4, IsVarlena: false, AttAlign: "i"}, {AttLen: 2, IsVarlena: false, AttAlign: "s"}, {AttLen: 2, IsVarlena: false, AttAlign: "s"}, // stattarg len num
			{AttLen: 2, IsVarlena: false, AttAlign: "s"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, // ndims cacheoff typmod
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // byval storage align
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // notnull hasdef hasmissing
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // identity isdropped islocal
			{AttLen: 2, IsVarlena: false, AttAlign: "s"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, // inhcount(int2) collation
		}
		return append(fixed, []datatype.ColLen{{AttLen: 0, IsVarlena: true, AttAlign: "d"}, {AttLen: 0, IsVarlena: true, AttAlign: "d"}, {AttLen: 0, IsVarlena: true, AttAlign: "d"}, {AttLen: 0, IsVarlena: true, AttAlign: "d"}}...)
	}
	if version >= 18 {
		fixed := []datatype.ColLen{
			{AttLen: 4, IsVarlena: false, AttAlign: "i"}, {AttLen: 64, IsVarlena: false, AttAlign: "c"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, // relid name typid
			{AttLen: 2, IsVarlena: false, AttAlign: "s"}, {AttLen: 2, IsVarlena: false, AttAlign: "s"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, // len num typmod
			{AttLen: 2, IsVarlena: false, AttAlign: "s"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // ndims byval align
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // storage compression notnull
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // hasdef hasmissing identity
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // generated isdropped islocal
			{AttLen: 2, IsVarlena: false, AttAlign: "s"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, {AttLen: 2, IsVarlena: false, AttAlign: "s"}, // inhcount collation stattarg
		}
		return append(fixed, []datatype.ColLen{{AttLen: 0, IsVarlena: true, AttAlign: "d"}, {AttLen: 0, IsVarlena: true, AttAlign: "d"}, {AttLen: 0, IsVarlena: true, AttAlign: "d"}, {AttLen: 0, IsVarlena: true, AttAlign: "d"}}...)
	}
	if version == 17 {
		fixed := []datatype.ColLen{
			{AttLen: 4, IsVarlena: false, AttAlign: "i"}, {AttLen: 64, IsVarlena: false, AttAlign: "c"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, // relid name typid
			{AttLen: 2, IsVarlena: false, AttAlign: "s"}, {AttLen: 2, IsVarlena: false, AttAlign: "s"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, // len num cacheoff
			{AttLen: 4, IsVarlena: false, AttAlign: "i"}, {AttLen: 2, IsVarlena: false, AttAlign: "s"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // typmod ndims byval
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // align storage compression
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // notnull hasdef hasmissing
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // identity generated isdropped
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 2, IsVarlena: false, AttAlign: "s"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, // islocal inhcount collation
			{AttLen: 2, IsVarlena: false, AttAlign: "s"}, // stattarg
		}
		return append(fixed, []datatype.ColLen{{AttLen: 0, IsVarlena: true, AttAlign: "d"}, {AttLen: 0, IsVarlena: true, AttAlign: "d"}, {AttLen: 0, IsVarlena: true, AttAlign: "d"}, {AttLen: 0, IsVarlena: true, AttAlign: "d"}}...)
	}
	if version >= 16 {
		fixed := []datatype.ColLen{
			{AttLen: 4, IsVarlena: false, AttAlign: "i"}, {AttLen: 64, IsVarlena: false, AttAlign: "c"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, // relid name typid
			{AttLen: 2, IsVarlena: false, AttAlign: "s"}, {AttLen: 2, IsVarlena: false, AttAlign: "s"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, // len num cacheoff
			{AttLen: 4, IsVarlena: false, AttAlign: "i"}, {AttLen: 2, IsVarlena: false, AttAlign: "s"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // typmod ndims byval
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // align storage compression
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // notnull hasdef hasmissing
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // identity generated isdropped
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 2, IsVarlena: false, AttAlign: "s"}, {AttLen: 2, IsVarlena: false, AttAlign: "s"}, // islocal inhcount stattarg
			{AttLen: 4, IsVarlena: false, AttAlign: "i"}, // collation
		}
		return append(fixed, []datatype.ColLen{{AttLen: 0, IsVarlena: true, AttAlign: "d"}, {AttLen: 0, IsVarlena: true, AttAlign: "d"}, {AttLen: 0, IsVarlena: true, AttAlign: "d"}, {AttLen: 0, IsVarlena: true, AttAlign: "d"}}...)
	}
	if version >= 14 {
		fixed := []datatype.ColLen{
			{AttLen: 4, IsVarlena: false, AttAlign: "i"}, {AttLen: 64, IsVarlena: false, AttAlign: "c"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, // relid name typid
			{AttLen: 4, IsVarlena: false, AttAlign: "i"}, {AttLen: 2, IsVarlena: false, AttAlign: "s"}, {AttLen: 2, IsVarlena: false, AttAlign: "s"}, // stattarg len num
			{AttLen: 2, IsVarlena: false, AttAlign: "s"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, // ndims cacheoff typmod
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // byval align storage
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // compression notnull hasdef
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // hasmissing identity generated
			{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, // isdropped islocal inhcount(int4!)
			{AttLen: 4, IsVarlena: false, AttAlign: "i"}, // collation
		}
		return append(fixed, []datatype.ColLen{{AttLen: 0, IsVarlena: true, AttAlign: "d"}, {AttLen: 0, IsVarlena: true, AttAlign: "d"}, {AttLen: 0, IsVarlena: true, AttAlign: "d"}, {AttLen: 0, IsVarlena: true, AttAlign: "d"}}...)
	}
	// version >= 12（PG12/13）
	fixed := []datatype.ColLen{
		{AttLen: 4, IsVarlena: false, AttAlign: "i"}, {AttLen: 64, IsVarlena: false, AttAlign: "c"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, // relid name typid
		{AttLen: 4, IsVarlena: false, AttAlign: "i"}, {AttLen: 2, IsVarlena: false, AttAlign: "s"}, {AttLen: 2, IsVarlena: false, AttAlign: "s"}, // stattarg len num
		{AttLen: 2, IsVarlena: false, AttAlign: "s"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, // ndims cacheoff typmod
		{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // byval storage align
		{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // notnull hasdef hasmissing
		{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 1, IsVarlena: false, AttAlign: "c"}, // identity generated isdropped
		// v1.4.0（六审 N8 实测修正）：PG12/13 的 attinhcount 物理占 **4 字节**（实测
		// PG12.22 note 列元组 attcollation=950 落在 +106，若 inhcount 按 int2 读则
		// attcollation 错位恒 0 → COLLATE 全静默丢失；与金仓分支同病，v1.2.17 只修了
		// 金仓没修 PG）。旧注释写 int4 但宽度抄成 int2，属复制粘贴错误。
		{AttLen: 1, IsVarlena: false, AttAlign: "c"}, {AttLen: 4, IsVarlena: false, AttAlign: "i"}, // islocal inhcount(int4)
		{AttLen: 4, IsVarlena: false, AttAlign: "i"}, // collation
	}
	return append(fixed, []datatype.ColLen{{AttLen: 0, IsVarlena: true, AttAlign: "d"}, {AttLen: 0, IsVarlena: true, AttAlign: "d"}, {AttLen: 0, IsVarlena: true, AttAlign: "d"}, {AttLen: 0, IsVarlena: true, AttAlign: "d"}}...)
}

// 字段索引（版本感知）
func attrIdx(version int, isKB bool) map[string]int {
	if isKB {
		return map[string]int{"attrelid": 0, "attname": 1, "atttypid": 2, "attstattarget": 3, "attlen": 4, "attnum": 5, "attndims": 6, "attcacheoff": 7, "atttypmod": 8, "attbyval": 9, "attstorage": 10, "attalign": 11, "attnotnull": 12, "attisdropped": 17, "attcollation": 20, "attgenerated": 16, "attidentity": 15, "atthasmissing": 14, "attmissingval": 24}
	}
	if version == 11 {
		return map[string]int{"attrelid": 0, "attname": 1, "atttypid": 2, "attstattarget": 3, "attlen": 4, "attnum": 5, "attndims": 6, "attcacheoff": 7, "atttypmod": 8, "attbyval": 9, "attstorage": 10, "attalign": 11, "attnotnull": 12, "attisdropped": 16, "attcollation": 19, "attgenerated": -1, "attidentity": 15, "atthasmissing": 14, "attmissingval": 23}
	}
	if version >= 18 {
		return map[string]int{"attrelid": 0, "attname": 1, "atttypid": 2, "attlen": 3, "attnum": 4, "atttypmod": 5, "attndims": 6, "attbyval": 7, "attalign": 8, "attstorage": 9, "attnotnull": 11, "attisdropped": 16, "attstattarget": 20, "attcollation": 19, "attgenerated": 15, "attidentity": 14, "atthasmissing": 13, "attmissingval": 24}
	}
	if version == 17 {
		return map[string]int{"attrelid": 0, "attname": 1, "atttypid": 2, "attlen": 3, "attnum": 4, "attcacheoff": 5, "atttypmod": 6, "attndims": 7, "attbyval": 8, "attalign": 9, "attstorage": 10, "attnotnull": 12, "attisdropped": 17, "attstattarget": 21, "attcollation": 20, "attgenerated": 16, "attidentity": 15, "atthasmissing": 14, "attmissingval": 25}
	}
	if version >= 16 {
		return map[string]int{"attrelid": 0, "attname": 1, "atttypid": 2, "attlen": 3, "attnum": 4, "attcacheoff": 5, "atttypmod": 6, "attndims": 7, "attbyval": 8, "attalign": 9, "attstorage": 10, "attnotnull": 12, "attisdropped": 17, "attstattarget": 20, "attcollation": 21, "attgenerated": 16, "attidentity": 15, "atthasmissing": 14, "attmissingval": 25}
	}
	if version >= 14 {
		return map[string]int{"attrelid": 0, "attname": 1, "atttypid": 2, "attstattarget": 3, "attlen": 4, "attnum": 5, "attndims": 6, "attcacheoff": 7, "atttypmod": 8, "attbyval": 9, "attalign": 10, "attstorage": 11, "attnotnull": 13, "attisdropped": 18, "attcollation": 21, "attgenerated": 17, "attidentity": 16, "atthasmissing": 15, "attmissingval": 25}
	}
	return map[string]int{"attrelid": 0, "attname": 1, "atttypid": 2, "attstattarget": 3, "attlen": 4, "attnum": 5, "attndims": 6, "attcacheoff": 7, "atttypmod": 8, "attbyval": 9, "attstorage": 10, "attalign": 11, "attnotnull": 12, "attisdropped": 17, "attcollation": 20, "attgenerated": 16, "attidentity": 15, "atthasmissing": 14, "attmissingval": 24}
}
