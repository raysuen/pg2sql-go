// pg2sql 大对象导出（--large-objects / --large-object-oids，v1.0.40）
// 从 pg_largeobject(2613) 读取大对象分页数据（含 TOAST 外联解析），
// 从 pg_largeobject_metadata(2614) 读取 owner 元数据，输出可导入 SQL。
// 导入语句采用 pg_catalog.lo_from_bytea(loid, '\x...')：单语句原子写入整个大对象
// （PG 9.4+ 与金仓 V8/V9 均支持；lowrite 多块方案需跨语句 fd，psql 单语句自动提交下不可靠）。
package objects

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"pg2sql/internal/catalog"
	"pg2sql/internal/config"
	"pg2sql/internal/datatype"
	"pg2sql/internal/engine"
	"pg2sql/internal/integrity"
	"pg2sql/internal/logx"
	"pg2sql/internal/paid"
	"sort"
	"strconv"
	"strings"
)

// loPageRef：一页 hex 正文在共享溢写文件中的位置。
// v1.0.63 修复（B-2）：聚合阶段只保留这个 16 字节的索引，正文一律落临时文件。
type loPageRef struct {
	pageno uint32
	off    int64
	hexLen int32
}

// loSpill：所有大对象共用同一个溢写文件（避免上千个临时文件）。
// 单线程写入，偏移由写入方记录，读回时用 ReadAt 精确取页。
type loSpill struct {
	f    *os.File
	path string
}

func newLoSpill() (*loSpill, error) {
	f, err := os.CreateTemp("", "pg2sql-lo-*.hex")
	if err != nil {
		return nil, err
	}
	return &loSpill{f: f, path: f.Name()}, nil
}

func (s *loSpill) appendHex(hex string) (int64, error) {
	off, err := s.f.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, err
	}
	if _, err := s.f.WriteString(hex); err != nil {
		return 0, err
	}
	return off, nil
}

func (s *loSpill) close() {
	if s == nil {
		return
	}
	if s.f != nil {
		s.f.Close()
		s.f = nil
	}
	if s.path != "" {
		os.Remove(s.path)
		s.path = ""
	}
}

// LargeObjectEntry：单个大对象。
// v1.0.62 引入溢写；v1.0.63（B-2）改为【页索引 + 共享溢写文件】：
// 聚合期不再把所有页的 hex 攒在 rows 切片里（4GB 对象要 30GB 峰值），
// 边扫边写临时文件，内存只剩 16B/页。DataHex 仅在临时文件创建失败时启用。
type LargeObjectEntry struct {
	OID      uint32
	OwnerOID uint32             // 0=未知
	ACL      []LargeObjectGrant // nil=lomacl NULL（默认 ACL）；空切片=显式空 ACL
	ACLNull  bool
	DataHex  string // 降级路径：无法创建临时文件时的内存正文
	ByteLen  int64  // 大对象真实字节数
	pages    []loPageRef
	spill    *loSpill
}

// LargeObjectGrant：lomacl 中一条可回灌授权。GranteeOID=0 表示 PUBLIC。
type LargeObjectGrant struct {
	GranteeOID   uint32
	Privileges   []string
	GrantOptions []string
}

// LargeObjectMetadata：pg_largeobject_metadata 的完整可信元数据。
// Complete=false 表示该行损坏，不能据此伪造空对象或 ACL。
type LargeObjectMetadata struct {
	OwnerOID uint32
	ACL      []LargeObjectGrant
	ACLNull  bool
	Complete bool
}

// LoSpillThreshold：保留常量供调用方/文档引用（v1.0.63 起正文一律溢写）
const LoSpillThreshold = 64 << 20

// PostgreSQL 大对象上限 4GiB；异常 pageno/页长在补零前拒绝，避免构造巨量零页。
const maxLargeObjectBytes = int64(4 << 30)

// CleanupLargeObjectSpill：关闭并删除共享溢写文件（调用方 defer 即可，失败无副作用）
func CleanupLargeObjectSpill(entries []*LargeObjectEntry) {
	seen := map[*loSpill]bool{}
	for _, e := range entries {
		if e == nil || e.spill == nil || seen[e.spill] {
			continue
		}
		seen[e.spill] = true
		e.spill.close()
	}
}

// largeObjectRows：从 pg_largeobject 扫描全部 (loid, pageno, dataHex) 行。
// 行级 TOAST/解码失败通过 fail 标记到具体 loid；文件级失败返回错误，禁止输出部分对象。
func scanLargeObjectRows(ri *engine.RowIter, emit func(loid uint32, pageno uint32, dataHex string) bool, fail func(loid uint32, reason, detail string)) (bool, error) {
	segs, err := engine.SegFilesWithError(ri.Path)
	if err != nil {
		return false, fmt.Errorf("枚举大对象数据段失败: %w", err)
	}
	// engine 的段枚举会跳过缺口并告警；大对象必须失败关闭，不能把缺段后的页号
	// 前移后当作完整对象导出。
	segComplete, segDetail := largeObjectSegmentsComplete(ri.Path, segs)
	buf := make([]byte, ri.PageSize)
	base := 0
	for _, seg := range segs {
		f, err := os.Open(seg)
		if err != nil {
			return false, fmt.Errorf("打开大对象数据文件 %s 失败: %w", seg, err)
		}
		pageno := base
		for {
			n, rerr := io.ReadFull(f, buf)
			if rerr == io.EOF && n == 0 {
				break
			}
			if rerr == io.ErrUnexpectedEOF || (rerr == nil && n < ri.PageSize) {
				f.Close()
				return false, fmt.Errorf("大对象数据文件 %s 存在截断页（%d/%d 字节）", seg, n, ri.PageSize)
			}
			if rerr != nil {
				f.Close()
				return false, fmt.Errorf("读取大对象数据文件 %s 失败: %w", seg, rerr)
			}
			if ri.Decryptor != nil {
				if _, derr := ri.Decryptor.DecryptPage(buf[:n]); derr != nil {
					f.Close()
					return false, fmt.Errorf("解密大对象数据文件 %s 页失败: %w", seg, derr)
				}
			}
			if engine.ZeroPage(buf[:n]) {
				pageno++
				continue
			}
			items, ok := ri.IterTuples(pageno, buf)
			if !ok {
				f.Close()
				return false, fmt.Errorf("大对象数据文件 %s 页 %d 布局无法识别", seg, pageno)
			}
			for _, it := range items {
				tup := it[1].(*engine.HeapTuple)
				if !tup.IsLiveCLog(ri.Clog, false) {
					continue
				}
				// 固定三列直解；金仓可能把 oid 系统列登记为普通列。
				diskCols := largeObjectDiskColumns(ri.TM)
				base := tup.THoff
				if len(diskCols) == 4 {
					base += 4
				}
				nulls := tup.GetNulls()
				if len(diskCols) == 4 {
					nulls = append([]bool{false}, nulls...)
				}
				fields, _ := datatype.ExtractFieldsDirectEx(tup.Raw, base, nulls, diskCols[len(diskCols)-3:])
				if len(fields) < 1 || fields[0] == nil {
					continue // 连 loid 都无法确认，不能把错误归到具体对象
				}
				loid := datatype.U32(*fields[0], 0)
				rowFail := func(reason, detail string) {
					if fail != nil {
						fail(loid, reason, detail)
					}
				}
				if len(fields) < 2 || fields[1] == nil {
					rowFail("lo_page_decode", "pageno 字段缺失")
					continue
				}
				pno := datatype.U32(*fields[1], 0)
				if len(fields) < 3 || fields[2] == nil {
					rowFail("lo_page_decode", fmt.Sprintf("pageno=%d 数据字段缺失", pno))
					continue
				}
				data, decodeErr := decodeLargeObjectPage(*fields[2], ri.Toast)
				if decodeErr != nil {
					rowFail("lo_toast_decode", fmt.Sprintf("pageno=%d: %v", pno, decodeErr))
					continue
				}
				if !strings.HasPrefix(data, `\x`) {
					rowFail("lo_page_decode", fmt.Sprintf("pageno=%d bytea 解码结果非法", pno))
					continue
				}
				if !emit(loid, pno, data[2:]) {
					f.Close()
					return segComplete, nil
				}
			}
			pageno++
		}
		if err := f.Close(); err != nil {
			return false, fmt.Errorf("关闭大对象数据文件 %s 失败: %w", seg, err)
		}
		base = pageno
	}
	if !segComplete {
		logx.Logf("警告: 大对象关系段文件不完整（%s），本次对象均拒绝输出", segDetail)
	}
	return segComplete, nil
}

// largeObjectSegmentsComplete 独立检查数字段是否连续；engine 的宽松枚举会跳过缺口。
func largeObjectSegmentsComplete(path string, segs []string) (bool, string) {
	if len(segs) == 0 {
		return false, "未发现任何数据段"
	}
	base := filepath.Base(path)
	for i, seg := range segs {
		want := base
		if i > 0 {
			want += "." + strconv.Itoa(i)
		}
		if filepath.Base(seg) != want {
			return false, fmt.Sprintf("缺少 %s.%d", want, i)
		}
	}
	return true, ""
}

// decodeLargeObjectPage 将 pg_largeobject.data 的 bytea datum 还原为 hex 字符串。
// TOAST 缺块/解压失败/长度不符均返回错误，由调用方按 loid 拒绝整个对象。
func decodeLargeObjectPage(rawB []byte, toast *engine.ToastFile) (string, error) {
	if len(rawB) > 0 {
		kind, _, _, _ := datatype.VarlenaParse(rawB, 0)
		if kind == datatype.VARLENA_EXTERNAL {
			ext := datatype.ParseExternalPointer(rawB, 0)
			if ext == nil {
				return "", fmt.Errorf("TOAST 外联指针损坏")
			}
			if toast == nil {
				return "", fmt.Errorf("bytea 外联但无可用 TOAST 关联")
			}
			if toast.ToastRelID != 0 && ext.ToastRelID != toast.ToastRelID {
				return "", fmt.Errorf("TOAST 关系标识不符: 指针=%d 实际=%d", ext.ToastRelID, toast.ToastRelID)
			}
			reassembled := toast.FetchAndReassemble(ext.ValueID, 0)
			if reassembled == nil {
				return "", fmt.Errorf("TOAST value_id=%d 重组失败（缺块或页损坏）", ext.ValueID)
			}
			expected := int(ext.RawSize) - 4
			if expected < 0 {
				return "", fmt.Errorf("TOAST value_id=%d RawSize 非法", ext.ValueID)
			}
			if ext.Compressed {
				data := datatype.ToastDecompress(reassembled, expected, ext.Method)
				if data == nil {
					return "", fmt.Errorf("TOAST value_id=%d 解压失败", ext.ValueID)
				}
				rawB = data
			} else if len(reassembled) != expected {
				return "", fmt.Errorf("TOAST value_id=%d 长度不符: 实得 %d 期望 %d", ext.ValueID, len(reassembled), expected)
			} else {
				rawB = reassembled
			}
			rawB = datatype.RebuildVarlena(rawB)
		}
	}
	return datatype.DecodeValue(17, rawB), nil
}

// validateLargeObjectPages 校验页号单调无重复，并返回合法稀疏空洞数量。
// PostgreSQL 大对象允许中间页缺失；缺失页在读取时按零页呈现，不能误判为损坏。
// fullHexLen 为整块 LOBLKSIZE 的 hex 字符数（ps/2）；非末页必须恒等于整块。
func validateLargeObjectPages(pages []loPageRef, fullHexLen int) (holes int64, reason, detail string) {
	if len(pages) == 0 {
		return 0, "lo_page_empty", "无有效数据页"
	}
	var expect uint32
	for i, p := range pages {
		if p.pageno < expect {
			return 0, "lo_page_dup", fmt.Sprintf("pageno=%d 重复或乱序", p.pageno)
		}
		if p.pageno > expect {
			holes += int64(p.pageno - expect)
		}
		// v1.4.4（十审 P2）：PG inv_write 保证非末页恒为整块 LOBLKSIZE。中间页
		// 因坏页/撕裂写变短时，按序拼接会使后续所有字节整体错位、导出"看似成功"
		// 的错内容；非末页长度≠整块即拒绝该对象（与既有 LO fail-closed 策略一致）。
		if i < len(pages)-1 && fullHexLen > 0 && int(p.hexLen) != fullHexLen {
			return 0, "lo_page_short", fmt.Sprintf("pageno=%d 非末页长度 %d 字节≠整块 %d 字节", p.pageno, p.hexLen/2, fullHexLen/2)
		}
		expect = p.pageno + 1
	}
	return holes, "", ""
}

// LargeObjectEncryptionCandidate 是一组实际数据文件/关系密钥元数据路径。
// RelFileNode 仅从实际文件名回填，供诊断展示；探测和密钥解析均以 RelationPath 为准。
type LargeObjectEncryptionCandidate struct {
	RelationPath string
	MetadataPath string
	RelFileNode  uint32
}

// ProbeLargeObjectRelationEncryption 枚举数据库目录中的关系 _enc 元数据及对应数据文件。
// 不读取 pg_class、不假定 2613；主线程可先探测，再用实际路径构建/验证解密器。
func ProbeLargeObjectRelationEncryption(dbDir string, pageSize int) ([]LargeObjectEncryptionCandidate, error) {
	entries, err := os.ReadDir(dbDir)
	if err != nil {
		return nil, fmt.Errorf("枚举大对象加密元数据失败: %w", err)
	}
	var out []LargeObjectEncryptionCandidate
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), "_enc") {
			continue
		}
		stem := strings.TrimSuffix(ent.Name(), "_enc")
		rel, err := strconv.ParseUint(stem, 10, 32)
		if err != nil || rel == 0 {
			continue // 关系数据文件使用数字文件名；跳过无关元数据。
		}
		path := filepath.Join(dbDir, stem)
		fi, err := os.Stat(path)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if pageSize > 0 && fi.Size() < int64(pageSize) {
			continue
		}
		out = append(out, LargeObjectEncryptionCandidate{
			RelationPath: path, MetadataPath: filepath.Join(dbDir, ent.Name()), RelFileNode: uint32(rel),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RelFileNode < out[j].RelFileNode })
	return out, nil
}

// probePlaintextLargeObjectRelation 用 pg_largeobject 的三列形状辨认非标准文件号关系。
// 只接受至少一行 loid/pageno/bytea 均合法的元组，避免把普通加密/明文表误认成大对象。
func probePlaintextLargeObjectRelation(path string, ps int) bool {
	if ps <= 0 {
		ps = engine.ProbePageSize(path)
	}
	if ps <= 0 {
		return false
	}
	// v1.4.3（六审 D1 / 七审 P3）：兼容两种物理布局——PG 标准三列
	// （loid,pageno,data）与带 oid 普通列的四属性布局（金仓；
	// largeObjectDiskColumns 读取侧本就两种都支持）。固定三列时对
	// natts=4 的目录 admissionSane 直接拒绝 → 假阴性。
	return probePlaintextLargeObjectLayout(path, ps, false) ||
		probePlaintextLargeObjectLayout(path, ps, true)
}

// probePlaintextLargeObjectLayout：按指定布局扫描前 4 页，至少一行
// loid/pageno/bytea 均合法才认为是大对象关系文件（防误认普通表）。
func probePlaintextLargeObjectLayout(path string, ps int, withOID bool) bool {
	var cols []datatype.ColLen
	var tmCols []engine.ColumnDef
	if withOID {
		cols = append(cols, datatype.ColLen{AttLen: 4, IsVarlena: false, AttAlign: "i"})
		tmCols = append(tmCols, engine.ColumnDef{Name: "oid", AttNum: 1, TypeOID: 26, AttLen: 4, AttAlign: "i", AttByVal: true})
	}
	base := len(tmCols)
	cols = append(cols,
		datatype.ColLen{AttLen: 4, IsVarlena: false, AttAlign: "i"},
		datatype.ColLen{AttLen: 4, IsVarlena: false, AttAlign: "i"},
		datatype.ColLen{AttLen: 0, IsVarlena: true, AttAlign: "i"},
	)
	tmCols = append(tmCols,
		engine.ColumnDef{Name: "loid", AttNum: base + 1, TypeOID: 26, AttLen: 4, AttAlign: "i", AttByVal: true},
		engine.ColumnDef{Name: "pageno", AttNum: base + 2, TypeOID: 23, AttLen: 4, AttAlign: "i", AttByVal: true},
		engine.ColumnDef{Name: "data", AttNum: base + 3, TypeOID: 17, AttLen: -1, AttAlign: "i"},
	)
	ri := &engine.RowIter{Path: path, PageSize: ps, PGVersion: 16, TM: &engine.TableMeta{Columns: tmCols}}
	buf := make([]byte, ps)
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	loidIdx, pagenoIdx, dataIdx := base, base+1, base+2
	for page := 0; page < 4; page++ {
		n, err := io.ReadFull(f, buf)
		if err != nil || n != ps || engine.ZeroPage(buf[:n]) {
			continue
		}
		items, ok := ri.IterTuples(page, buf)
		if !ok {
			continue
		}
		for _, it := range items {
			tup, ok := it[1].(*engine.HeapTuple)
			if !ok || !tup.IsLive() {
				continue
			}
			fields, bad := datatype.ExtractFieldsDirectEx(tup.Raw, tup.THoff, tup.GetNulls(), cols)
			if bad >= 0 || len(fields) != len(cols) ||
				fields[loidIdx] == nil || fields[pagenoIdx] == nil || fields[dataIdx] == nil ||
				len(*fields[loidIdx]) < 4 || len(*fields[pagenoIdx]) < 4 {
				continue
			}
			loid, pageno := datatype.U32(*fields[loidIdx], 0), datatype.U32(*fields[pagenoIdx], 0)
			if loid == 0 || validateLargeObjectPageShape(pageno, len(*fields[dataIdx]), ps) != nil {
				continue
			}
			data, err := decodeLargeObjectPage(*fields[dataIdx], nil)
			if err == nil && strings.HasPrefix(data, `\x`) {
				return true
			}
		}
	}
	return false
}

// DetectLargeObjectRelationPath 定位实际大对象数据文件。标准文件号仅作为优先候选，
// 缺失时按真实三列形状扫描数字文件，不把标准 relfilenode 当作唯一前提。
func DetectLargeObjectRelationPath(dbDir string, pageSize int) (string, error) {
	if path, err := engine.DetectSysFileWithError(dbDir, 2613,
		map[string]bool{"pg_largeobject": true, "sys_largeobject": true}, pageSize); err != nil {
		return "", err
	} else if path != "" {
		return path, nil
	}
	entries, err := os.ReadDir(dbDir)
	if err != nil {
		return "", fmt.Errorf("枚举大对象关系候选失败: %w", err)
	}
	var matches []string
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		if _, err := strconv.ParseUint(ent.Name(), 10, 32); err != nil {
			continue
		}
		path := filepath.Join(dbDir, ent.Name())
		if probePlaintextLargeObjectRelation(path, pageSize) {
			matches = append(matches, path)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("发现多个符合 pg_largeobject 布局的数据文件，无法唯一确定")
	}
	return "", nil
}

// PreflightLargeObjectRelationDecryptor 是 app/objects.go 中原 preflight 的对象包替代 API。
// 它使用实际数据路径构建/初始化解密器；标准文件号缺失时逐个验证 _enc 候选的强布局证据。
// 主线程可将 preflightLargeObjectRelationDecryptor 替换为该函数调用。
func PreflightLargeObjectRelationDecryptor(o *config.Options, dbDir string, pageSize int) error {
	path, err := DetectLargeObjectRelationPath(dbDir, pageSize)
	if err != nil {
		return fmt.Errorf("探测大对象关系文件失败: %w", err)
	}
	if path != "" {
		return preflightLargeObjectDecryptorPath(o, dbDir, path, pageSize, true)
	}
	candidates, err := ProbeLargeObjectRelationEncryption(dbDir, pageSize)
	if err != nil {
		return err
	}
	if len(candidates) == 0 {
		return nil
	}
	var failures []string
	for _, c := range candidates {
		if err := preflightLargeObjectDecryptorPath(o, dbDir, c.RelationPath, pageSize, false); err == nil {
			return nil
		} else {
			failures = append(failures, fmt.Sprintf("%s: %v", c.RelationPath, err))
		}
	}
	return fmt.Errorf("发现关系 _enc 候选，但未能验证出 pg_largeobject 解密器: %s", strings.Join(failures, "; "))
}

func preflightLargeObjectDecryptorPath(o *config.Options, dbDir, path string, pageSize int, allowUnverified bool) error {
	_, hasEncErr := os.Stat(path + "_enc")
	hasEnc := hasEncErr == nil
	if hasEncErr != nil && !os.IsNotExist(hasEncErr) {
		return fmt.Errorf("探测大对象关系密钥元数据失败: %w", hasEncErr)
	}
	if !hasEnc && (o == nil || (o.EncKey == "" && o.WalletPassword == "" && o.WalletDir == "")) {
		return nil
	}
	if o == nil {
		return fmt.Errorf("检测到 %s_enc，但未提供解密参数", path)
	}
	dec, _, err := paid.BuildPaidDecryptorsChecked(o, &engine.TableMeta{}, dbDir, path)
	if err != nil {
		return fmt.Errorf("大对象解密器构建失败: %w", err)
	}
	if dec == nil {
		return fmt.Errorf("检测到 pg_largeobject 关系密钥元数据 %s_enc，但未能构建解密器；拒绝把密文当明文导出", path)
	}
	if err := dec.Init(); err != nil {
		return fmt.Errorf("大对象解密初始化失败: %w", err)
	}
	ps := pageSize
	if ps <= 0 {
		ps = engine.ProbePageSize(path)
	}
	layout := largeObjectDiskColumns(nil)
	if err := paid.VerifyDecryptorKeyWithLayout(dec, path, ps, len(layout), layout); err != nil {
		if allowUnverified && errors.Is(err, paid.ErrKeyUnverified) {
			logx.Logf("警告: 大对象关系 %s 密钥校验样本不足: %v", path, err)
			return nil
		}
		return fmt.Errorf("大对象关系 %s 密钥/布局验证失败: %w", path, err)
	}
	return nil
}

// largeObjectDiskColumns 返回 pg_largeobject 的固定三列磁盘布局；金仓把 oid 系统列
// 登记为普通列时需要额外前置 4B 槽。
func largeObjectDiskColumns(tm *engine.TableMeta) []datatype.ColLen {
	var cols []datatype.ColLen
	if tm != nil {
		for _, c := range tm.Columns {
			if c.Name == "oid" {
				cols = append(cols, datatype.ColLen{AttLen: 4, IsVarlena: false, AttAlign: "i"})
				break
			}
		}
	}
	return append(cols,
		datatype.ColLen{AttLen: 4, IsVarlena: false, AttAlign: "i"},
		datatype.ColLen{AttLen: 4, IsVarlena: false, AttAlign: "i"},
		datatype.ColLen{AttLen: 0, IsVarlena: true, AttAlign: "i"},
	)
}

func validateLargeObjectPageShape(pageno uint32, dataLen, pageSize int) error {
	loBlkSize := int64(pageSize) / 4
	if loBlkSize <= 0 {
		return fmt.Errorf("页大小不足以构成大对象零页")
	}
	if int64(pageno) >= maxLargeObjectBytes/loBlkSize {
		return fmt.Errorf("pageno=%d 超出 4GiB 大对象范围", pageno)
	}
	if dataLen < 0 || dataLen%2 != 0 || int64(dataLen/2) > loBlkSize {
		return fmt.Errorf("页数据长度 %d 非法（上限 %d 字节）", dataLen/2, loBlkSize)
	}
	return nil
}

// largeObjectClogReader 按主导出相同的开关和可用性契约加载 CLOG。
// objects 不能依赖 app（app 已依赖 objects），故在此独立构造并注册系统目录 reader，
// 使 pg_largeobject 数据页和 pg_largeobject_metadata 都能使用同一份 CLOG。
func largeObjectClogReader(o *config.Options, dbDir string, pageSize int) *engine.ClogReader {
	if o == nil || !o.Clog {
		return nil
	}
	if o.Datadir == "" {
		logx.Logf("警告: 已指定 --clog 但未提供 --datadir，大对象继续使用既有 hint-bit 启发式")
		return nil
	}
	reader := engine.NewClogReader(o.Datadir)
	if !reader.Available() {
		logx.Logf("警告: CLOG 目录不可用（%s），大对象继续使用既有 hint-bit 启发式", o.Datadir)
		return nil
	}
	ps := catalog.ProbeDirPageSize(dbDir)
	if ps <= 0 {
		ps = pageSize
	}
	reader.SetPageSize(ps)
	engine.SetCatalogClogReader(o.Datadir, reader)
	engine.SetCatalogClogReader(dbDir, reader)
	return reader
}

// CollectLargeObjects：收集大对象（按 loid 聚合、pageno 排序；filter 为空=全部）
func CollectLargeObjects(o *config.Options, dbDir string, version int, isKB bool, pageSize int, filter map[uint32]bool) ([]*LargeObjectEntry, error) {
	_, tables := catalog.AutoDiscoverAllTables(dbDir, pageSize)
	var loTM *engine.TableMeta
	var metaTM *engine.TableMeta
	for _, tm := range tables {
		if tm.RelName == "pg_largeobject" || tm.RelName == "sys_largeobject" {
			loTM = tm
		}
		// v1.0.63（B-1）：owner 元数据表按 pg_class 实际 relfilenode 兜底定位
		if tm.RelName == "pg_largeobject_metadata" || tm.RelName == "sys_largeobject_metadata" {
			metaTM = tm
		}
	}
	metaPathHint := ""
	if metaTM != nil {
		metaPathHint = config.ResolveTableFilePath(o, dbDir, metaTM.RelFileNode, metaTM.TableSpace)
	}
	if loTM == nil {
		return nil, fmt.Errorf("未发现 pg_largeobject 系统目录")
	}
	// PG 标准物理文件名恒为 2613（pg_largeobject 的 relfilenode）。
	// 金仓 V8/V9 的 pg_class.relfilenode 存的是 OID（12031）而非 relfilenode，
	// config.ResolveTableFilePath 会指向空文件 → 优先内容探测 2613，失败再回退 relfilenode 路径。
	//
	// v1.4.3（七审确认 D1）：与 PreflightLargeObjectRelationDecryptor 同口径——
	// 先用「标准文件号 + 三/四列形状兜底」定位，再回退 relfilenode。旧实现只做
	// DetectSysFile(2613)，形状兜底仅存在于预检：预检通过的库在正式收集时仍可能
	// 报「无法定位」或打开与预检不同的文件。
	path, derr := DetectLargeObjectRelationPath(dbDir, pageSize)
	if derr != nil {
		return nil, fmt.Errorf("探测大对象关系文件失败: %w", derr)
	}
	if path == "" {
		path = config.ResolveTableFilePath(o, dbDir, loTM.RelFileNode, loTM.TableSpace)
	}
	if path == "" {
		return nil, fmt.Errorf("无法定位 pg_largeobject 数据文件")
	}
	ps := pageSize
	if ps == 0 {
		ps = engine.ProbePageSize(path)
	}
	if ps == 0 {
		return nil, fmt.Errorf("无法探测 pg_largeobject 页大小")
	}
	dec, toastDec, buildErr := paid.BuildPaidDecryptorsChecked(o, loTM, dbDir, path)
	if buildErr != nil {
		return nil, fmt.Errorf("大对象解密器构建失败: %w", buildErr)
	}
	if dec == nil && (o.EncKey != "" || o.WalletPassword != "" || o.WalletDir != "") {
		return nil, fmt.Errorf("已指定加密参数但未能构建大对象解密器，拒绝把密文当明文导出")
	}
	if dec != nil {
		if err := dec.Init(); err != nil {
			return nil, fmt.Errorf("表解密初始化失败: %w", err)
		}
		loLayout := largeObjectDiskColumns(loTM)
		if verr := paid.VerifyDecryptorKeyWithLayout(dec, path, ps, len(loLayout), loLayout); verr != nil {
			if errors.Is(verr, paid.ErrKeyUnverified) {
				logx.Logf("警告: 大对象密钥校验样本不足: %v", verr)
			} else {
				return nil, verr
			}
		}
	}
	if dec != nil && (loTM.ToastRelFile != 0 || loTM.ToastRelID != 0) && toastDec == nil {
		return nil, fmt.Errorf("大对象 TOAST 关系密钥缺失，拒绝继续导出")
	}
	if toastDec != nil {
		if err := toastDec.Init(); err != nil {
			return nil, fmt.Errorf("大对象 TOAST 解密初始化失败: %w", err)
		}
	}
	clog := largeObjectClogReader(o, dbDir, ps)
	// 元数据关系缺失、不可读或遍历失败时不能把空 map 当作“没有 owner/ACL”。
	// 在扫描/输出前失败关闭，并登记完整性证据。
	metadata, err := collectLargeObjectMetadataChecked(dbDir, version, isKB, ps, metaPathHint)
	if err != nil {
		integrity.AddSkip(integrity.SkipEntry{
			Table: "pg_catalog.pg_largeobject_metadata", Schema: "pg_catalog", RelKind: "r",
			Reason: "lo_metadata_unavailable",
			Detail: err.Error(),
		})
		return nil, fmt.Errorf("pg_largeobject_metadata 不可用，拒绝导出大对象: %w", err)
	}
	ri := &engine.RowIter{
		TM: loTM, PageSize: ps, PGVersion: version, IsKB: isKB, Path: path,
		VerboseDebug: o.Verbose, Parallel: o.Parallel,
		Decryptor: dec, Clog: clog,
	}
	// TOAST 关联（bytea 大块数据外联到 pg_toast_2613）
	if loTM.ToastRelFile != 0 {
		ts := loTM.ToastTableSpace
		if ts == 0 {
			ts = loTM.TableSpace
		}
		tp := config.ResolveTableFilePath(o, dbDir, loTM.ToastRelFile, ts)
		if tp != "" {
			tf := &engine.ToastFile{
				ToastRelID: loTM.ToastRelID,
				Path:       tp, PageSize: ps, PageCache: map[int]map[int][]byte{}, CacheMax: 64,
				PgVersion: version, IsKB: isKB, Decryptor: toastDec,
			}
			if fi, err := os.Stat(tp); err == nil && fi.Size() > 0 {
				tf.PageSize = engine.ProbePageSize(tp)
			}
			if toastDec != nil {
				toastLayout := []datatype.ColLen{
					{AttLen: 4, AttAlign: "i"},
					{AttLen: 4, AttAlign: "i"},
					{AttLen: 0, IsVarlena: true, AttAlign: "i"},
				}
				if verr := paid.VerifyDecryptorKeyWithLayout(toastDec, tp, tf.PageSize, len(toastLayout), toastLayout); verr != nil {
					if errors.Is(verr, paid.ErrKeyUnverified) {
						logx.Logf("警告: 大对象 TOAST 密钥校验样本不足: %v", verr)
					} else {
						return nil, fmt.Errorf("大对象 TOAST 密钥校验失败: %w", verr)
					}
				}
			}
			tf.BuildIndex(o.Verbose)
			ri.Toast = tf
			// v1.2.22（T-1）：大对象 TOAST 段句柄随本函数结束释放（旧实现不关闭）
			defer tf.Close()
		}
	}
	// 扫描并按 loid 聚合
	//
	// v1.0.63 修复（B-2）：旧实现先把所有页的 hex 全量 append 进 rows 切片，
	// 聚合/溢写发生在其后 —— 4GB 对象峰值仍是 rows(8GB) + builder(8GB) ≈ 16GB，
	// v1.0.62 报告里"内存上限降到 32MB 级"不成立。现在改为边扫边写：
	//   * 打开一个【共享】溢写文件，每页 hex 追加进去，只留 16B 的页索引；
	//   * 按 loid 维护累加器（物理页序与 loid 交错，不能只保留一个当前对象）；
	//   * 全部扫描结束后，每个对象按 pageno 排序 + 连续性校验，再决定输出/拒绝。
	// 内存占用从 O(对象总字节) 降到 O(页数)，4GB 对象约 32MB 索引。
	type loMemPage struct {
		pageno uint32
		hex    string
	}
	type loAccum struct {
		oid   uint32
		pages []loPageRef
		bytes int64
		ok    bool
		fail  string
		// 降级：临时文件创建失败时退回内存聚合（不能因为 /tmp 不可写就导不出）。
		// v1.0.65 修复（P0-3）：不再边扫边拼接——物理扫描序 ≠ pageno 序
		//（VACUUM FULL/CLUSTER 重写、页更新迁移都会打乱物理序），先按页缓存，
		// 输出前统一按 pageno 排序后拼接，与溢写路径同一条排序校验链。
		memPages []loMemPage
	}
	var spill *loSpill
	if s, err := newLoSpill(); err == nil {
		spill = s
	} else {
		logx.Logf("警告: 无法创建大对象溢写临时文件: %v（退回内存聚合，超大对象可能耗尽内存）", err)
	}
	// 调用方只能通过返回 entries 找到 spill；若最终零输出，必须在本函数清理。
	keepSpill := false
	defer func() {
		if !keepSpill && spill != nil {
			spill.close()
		}
	}()
	accs := map[uint32]*loAccum{}
	loSkipped := 0
	failed := map[uint32]bool{}
	scanComplete, scanErr := scanLargeObjectRows(ri, func(loid, pageno uint32, data string) bool {
		if len(filter) > 0 && !filter[loid] {
			return true
		}
		a := accs[loid]
		if a == nil {
			a = &loAccum{oid: loid, ok: true}
			accs[loid] = a
		}
		if !a.ok {
			return true
		}
		if err := validateLargeObjectPageShape(pageno, len(data), ps); err != nil {
			a.ok, a.fail = false, "lo_page_invalid: "+err.Error()
			return true
		}
		if a.bytes > maxLargeObjectBytes-int64(len(data)/2) {
			a.ok, a.fail = false, "lo_page_invalid: 大对象总大小超过 4GiB"
			return true
		}
		if data == "" {
			a.ok, a.fail = false, "空数据页（无法区分合法零页与解码失败）"
			return true
		}
		if spill != nil {
			off, err := spill.appendHex(data)
			if err != nil {
				logx.Logf("警告: 大对象 %d 溢写临时文件失败: %v（该对象拒绝输出）", loid, err)
				a.ok, a.fail = false, "溢写临时文件写入失败"
				return true
			}
			a.pages = append(a.pages, loPageRef{pageno: pageno, off: off, hexLen: int32(len(data))})
		} else {
			a.memPages = append(a.memPages, loMemPage{pageno: pageno, hex: data})
			a.pages = append(a.pages, loPageRef{pageno: pageno, off: -1, hexLen: int32(len(data))})
		}
		a.bytes += int64(len(data) / 2)
		return true
	}, func(loid uint32, reason, detail string) {
		if len(filter) > 0 && !filter[loid] {
			return
		}
		a := accs[loid]
		if a == nil {
			a = &loAccum{oid: loid}
			accs[loid] = a
		}
		a.ok = false
		a.fail = reason + ": " + detail
	})
	if scanErr != nil {
		return nil, scanErr
	}
	if !scanComplete {
		for _, a := range accs {
			a.ok = false
			if a.fail == "" {
				a.fail = "lo_segment_missing: pg_largeobject 数据段不完整"
			}
		}
	}
	// 对象顺序保持 loid 升序（与旧实现的全局排序结果一致）
	oids := make([]uint32, 0, len(accs))
	for k := range accs {
		oids = append(oids, k)
	}
	sort.Slice(oids, func(i, j int) bool { return oids[i] < oids[j] })
	// v1.0.65 修复（F11）：filter 非空却 0 命中时显式告警，杜绝"导出 0 个对象但 exit 0"
	if len(filter) > 0 && len(accs) == 0 {
		logx.Logf("警告: --large-object-oids 指定的 OID 在 pg_largeobject 中无一命中（OID 不存在或未写入过数据），本次导出 0 个大对象")
	}
	var out []*LargeObjectEntry
	for _, loid := range oids {
		a := accs[loid]
		sort.Slice(a.pages, func(i, j int) bool { return a.pages[i].pageno < a.pages[j].pageno })
		if a.ok {
			holes, reason, detail := validateLargeObjectPages(a.pages, ps/2)
			if reason != "" {
				a.ok, a.fail = false, reason+": "+detail
			} else if holes > 0 {
				loBlkSize := int(ps) / 4
				if loBlkSize <= 0 {
					a.ok, a.fail = false, "lo_page_gap: 页大小不足以构成大对象零页"
				} else {
					zeroHex := strings.Repeat("00", loBlkSize)
					zeroRefs := make([]loPageRef, 0)
					var zeroMem []loMemPage
					expect := uint32(0)
					fillFailed := false
					for _, p := range a.pages {
						for q := expect; q < p.pageno; q++ {
							if spill != nil {
								off, err := spill.appendHex(zeroHex)
								if err != nil {
									logx.Logf("警告: 大对象 %d 稀疏页溢写失败: %v（该对象拒绝输出）", loid, err)
									a.fail = "稀疏页溢写失败"
									fillFailed = true
									break
								}
								zeroRefs = append(zeroRefs, loPageRef{pageno: q, off: off, hexLen: int32(len(zeroHex))})
							} else {
								zeroMem = append(zeroMem, loMemPage{pageno: q, hex: zeroHex})
								zeroRefs = append(zeroRefs, loPageRef{pageno: q, off: -1, hexLen: int32(len(zeroHex))})
							}
						}
						if fillFailed {
							break
						}
						expect = p.pageno + 1
					}
					if fillFailed {
						a.ok = false
					} else {
						a.pages = append(a.pages, zeroRefs...)
						a.memPages = append(a.memPages, zeroMem...)
						a.bytes += holes * int64(loBlkSize)
						sort.Slice(a.pages, func(i, j int) bool { return a.pages[i].pageno < a.pages[j].pageno })
						logx.Logf("提示: 大对象 %d 含 %d 个合法稀疏页，已按 PostgreSQL 语义补零", loid, holes)
					}
				}
			}
		}
		// v1.4.3（四审 P2）：大对象没有独立长度元数据，末页恰好写满时确实无法区分
		// "合法整块结尾"与"尾页被摘"。但把末页写满一律拒绝会误伤所有 LOBLKSIZE
		// 整数倍长度的合法对象（2KB/1MB 等极常见），而"尾页被摘"与中间页被摘
		// （PG 稀疏语义补零）一样本质上不可探测——拒绝换不来可靠性，只制造丢对象。
		// 因此接受整块结尾并完整输出，仅在 --verbose 下提示局限。
		if a.ok && len(a.pages) > 0 && int64(a.pages[len(a.pages)-1].hexLen) == int64(ps)/2 && o.Verbose {
			logx.Logf("提示: 大对象 %d 末页写满，若尾页因故障丢失则无法探测（按现有页完整输出）", loid)
		}
		if !a.ok {
			failed[loid] = true
			loSkipped++
			detail := a.fail
			if detail == "" {
				detail = "无有效数据页或页号重复"
			}
			reason := "lo_page_incomplete"
			if i := strings.IndexByte(detail, ':'); i > 0 && strings.HasPrefix(detail, "lo_") {
				reason = detail[:i]
			}
			integrity.AddSkip(integrity.SkipEntry{
				Table:  fmt.Sprintf("large_object.%d", loid),
				Reason: reason,
				Detail: detail + "，已拒绝输出该大对象",
			})
			logx.Logf("警告: 大对象 %d 页数据不完整（%s），拒绝输出该大对象", loid, detail)
			continue
		}
		e := &LargeObjectEntry{OID: loid, ByteLen: a.bytes, spill: spill, pages: a.pages}
		if spill == nil {
			// v1.0.65 修复（P0-3）：内存路径按 pageno 排序后拼接（此前按物理扫描序
			// 直接拼接，页乱序时产出"校验通过但内容错位"的 SQL，绕过 P0-4 防线）
			sort.Slice(a.memPages, func(i, j int) bool { return a.memPages[i].pageno < a.memPages[j].pageno })
			var sb strings.Builder
			sb.Grow(int(a.bytes) * 2)
			for _, mp := range a.memPages {
				sb.WriteString(mp.hex)
			}
			e.DataHex = sb.String()
			e.pages = nil
		}
		out = append(out, e)
	}
	accs = nil // 及时释放
	if loSkipped > 0 {
		logx.Logf("大对象导出: %d 个因页序列不完整被拒绝（详见 report skipped 清单）", loSkipped)
	}
	// owner/ACL 元数据（pg_largeobject_metadata relfilenode 2995：元组 OID 即 loid）。
	// collectLargeObjectMetadataChecked 已在数据扫描前验证关系可读。
	exported := make(map[uint32]bool, len(out))
	kept := out[:0]
	for _, e := range out {
		m, ok := metadata[e.OID]
		if !ok {
			failed[e.OID] = true
			integrity.AddSkip(integrity.SkipEntry{Table: fmt.Sprintf("large_object.%d", e.OID), Reason: "lo_metadata_missing", Detail: "pg_largeobject_metadata 无对应行，拒绝丢失 owner/ACL 的输出"})
			logx.Logf("警告: 大对象 %d 缺少元数据，拒绝输出", e.OID)
			continue
		}
		if !m.Complete {
			failed[e.OID] = true
			integrity.AddSkip(integrity.SkipEntry{Table: fmt.Sprintf("large_object.%d", e.OID), Reason: "lo_metadata_invalid", Detail: "pg_largeobject_metadata 行损坏，拒绝输出"})
			logx.Logf("警告: 大对象 %d 元数据损坏，拒绝输出", e.OID)
			continue
		}
		e.OwnerOID, e.ACL, e.ACLNull = m.OwnerOID, m.ACL, m.ACLNull
		exported[e.OID] = true
		kept = append(kept, e)
	}
	out = kept
	// metadata 差集只在整个 pg_largeobject 扫描完整且 metadata 行可信时才能补空对象。
	// 缺段的对象已进入 failed，绝不会复活为 lo_create(0)；有数据页的对象已在
	// exported 中，天然跳过。
	emptyN := 0
	for loid, m := range metadata {
		if exported[loid] || failed[loid] {
			continue
		}
		if len(filter) > 0 && !filter[loid] {
			continue
		}
		if !m.Complete || !scanComplete {
			failed[loid] = true
			integrity.AddSkip(integrity.SkipEntry{Table: fmt.Sprintf("large_object.%d", loid), Reason: "lo_page_incomplete", Detail: "无法确认空对象完整导出，拒绝伪造 lo_create(0)"})
			logx.Logf("警告: 大对象 %d 仅有 metadata 且数据完整性不可确认，拒绝伪造空对象", loid)
			continue
		}
		out = append(out, &LargeObjectEntry{OID: loid, OwnerOID: m.OwnerOID, ACL: m.ACL, ACLNull: m.ACLNull})
		emptyN++
	}
	if emptyN > 0 {
		sort.Slice(out, func(i, j int) bool { return out[i].OID < out[j].OID })
		logx.Logf("大对象导出: %d 个空对象（仅 metadata 无数据页）已补 lo_create", emptyN)
	}
	keepSpill = len(out) > 0
	if o.Verbose {
		logx.Logf("大对象扫描完成: %d 个", len(out))
	}
	return out, nil
}

// CollectLargeObjectMetadata 读取 owner 与 lomacl。布局为 oid(4B)+lomowner(4B)+
// lomacl(aclitem[] varlena)。损坏行保留 Complete=false，供收集器拒绝空对象补造。
// 新调用方应使用 collectLargeObjectMetadataChecked，避免把缺失/不可读关系统治成空 map。
func CollectLargeObjectMetadata(dbDir string, version int, isKB bool, pageSize int, pathHint string) map[uint32]LargeObjectMetadata {
	out, err := collectLargeObjectMetadataChecked(dbDir, version, isKB, pageSize, pathHint)
	if err != nil {
		logx.Logf("警告: pg_largeobject_metadata 读取失败: %v", err)
		return map[uint32]LargeObjectMetadata{}
	}
	return out
}

func collectLargeObjectMetadataChecked(dbDir string, version int, isKB bool, pageSize int, pathHint string) (map[uint32]LargeObjectMetadata, error) {
	out := map[uint32]LargeObjectMetadata{}
	ps := pageSize
	if ps == 0 {
		ps = engine.ProbePageSize(filepath.Join(dbDir, strconv.Itoa(catalog.PG_TYPE_RELFILE)))
	}
	metaPath, err := engine.DetectSysFileWithError(dbDir, 2995, map[string]bool{"pg_largeobject_metadata": true, "sys_largeobject_metadata": true}, ps)
	if err != nil {
		return nil, fmt.Errorf("定位 pg_largeobject_metadata 失败: %w", err)
	}
	if metaPath == "" {
		metaPath = pathHint
	}
	if metaPath == "" {
		return nil, fmt.Errorf("未发现 pg_largeobject_metadata 系统目录")
	}
	fi, err := os.Stat(metaPath)
	if err != nil {
		return nil, fmt.Errorf("stat pg_largeobject_metadata %s: %w", metaPath, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("pg_largeobject_metadata 不是普通文件: %s", metaPath)
	}
	// 零字节普通文件是合法空表；只有定位/打开/遍历失败才拒绝，不能把空表当损坏。
	if fi.Size() == 0 {
		return out, nil
	}
	userCols := []datatype.ColLen{
		{AttLen: 4, IsVarlena: false, AttAlign: "i"},
		{AttLen: 4, IsVarlena: false, AttAlign: "i"},
		{AttLen: 0, IsVarlena: true, AttAlign: "i"},
	}
	var iterErr error
	for tup := range engine.IterSysTuplesWithError(metaPath, version, isKB, func(err error) {
		iterErr = err
	}) {
		if !tup.IsLive() || tup.THoff+4 > len(tup.Raw) {
			continue
		}
		loid := datatype.U32(tup.Raw, tup.THoff)
		m := LargeObjectMetadata{}
		nulls := tup.GetNulls()
		fields, badCol := datatype.ExtractFieldsDirectEx(tup.Raw, tup.THoff, nulls, userCols)
		if len(fields) < 3 || fields[0] == nil || len(*fields[0]) < 4 {
			logx.Logf("警告: pg_largeobject_metadata loid=%d OID 字段损坏", loid)
			out[loid] = m
			continue
		}
		if fields[1] == nil || len(*fields[1]) < 4 || badCol == 1 {
			logx.Logf("警告: pg_largeobject_metadata loid=%d owner 字段损坏", loid)
			out[loid] = m
			continue
		}
		m.OwnerOID = datatype.U32(*fields[1], 0)
		if len(nulls) > 2 && nulls[2] {
			m.ACLNull = true
		} else if fields[2] == nil || badCol == 2 {
			logx.Logf("警告: pg_largeobject_metadata loid=%d ACL 字段损坏", loid)
			out[loid] = m
			continue
		} else {
			acl, err := parseLargeObjectACL(*fields[2], version)
			if err != nil {
				logx.Logf("警告: pg_largeobject_metadata loid=%d lomacl 损坏: %v", loid, err)
				out[loid] = m
				continue
			}
			m.ACL = acl
		}
		m.Complete = true
		out[loid] = m
	}
	if iterErr != nil {
		return nil, fmt.Errorf("遍历 pg_largeobject_metadata %s: %w", metaPath, iterErr)
	}
	return out, nil
}

// CollectLargeObjectOwners 保留旧 API；只返回完整元数据行的 owner。
func CollectLargeObjectOwners(dbDir string, version int, isKB bool, pageSize int, pathHint string) map[uint32]uint32 {
	all := CollectLargeObjectMetadata(dbDir, version, isKB, pageSize, pathHint)
	out := make(map[uint32]uint32, len(all))
	for loid, m := range all {
		if m.Complete {
			out[loid] = m.OwnerOID
		}
	}
	return out
}

// parseLargeObjectACL 严格解析一维 text[] 之外的 aclitem[] 磁盘布局。
func parseLargeObjectACL(raw []byte, version int) ([]LargeObjectGrant, error) {
	kind, total, _, _ := datatype.VarlenaParse(raw, 0)
	if kind == "" || total != len(raw) || kind == datatype.VARLENA_EXTERNAL {
		return nil, fmt.Errorf("varlena 头非法")
	}
	payload := datatype.VarlenaPayloadBytes(raw)
	if len(payload) < 12 {
		return nil, fmt.Errorf("数组头截断")
	}
	ndim := int(int32(binary.LittleEndian.Uint32(payload)))
	flags := binary.LittleEndian.Uint32(payload[4:])
	elemType := binary.LittleEndian.Uint32(payload[8:])
	if ndim < 0 || ndim > 1 || flags > 1 || elemType != 1033 && elemType != 0 {
		return nil, fmt.Errorf("数组维数/元素类型非法")
	}
	acl := make([]LargeObjectGrant, 0)
	if ndim == 0 {
		return acl, nil
	}
	if len(payload) < 16 {
		return nil, fmt.Errorf("数组维度截断")
	}
	n := int(int32(binary.LittleEndian.Uint32(payload[12:])))
	if n < 0 || n > 4096 {
		return nil, fmt.Errorf("ACL 元素数非法: %d", n)
	}
	elemLen := 12
	if version >= 17 {
		elemLen = 16
	}
	bitmapLen := 0
	if flags&1 != 0 {
		bitmapLen = (n + 7) / 8
	}
	bitmapOff := 16 + 4*ndim
	dataOff := bitmapOff + bitmapLen
	if rem := dataOff % 4; rem != 0 {
		dataOff += 4 - rem
	}
	if dataOff+n*elemLen > len(payload) {
		return nil, fmt.Errorf("ACL 数据越界")
	}
	for i := 0; i < n; i++ {
		if flags&1 != 0 && payload[bitmapOff+i/8]&(1<<uint(i%8)) != 0 {
			return nil, fmt.Errorf("ACL 含 NULL 元素")
		}
		e := payload[dataOff+i*elemLen:]
		grantee := binary.LittleEndian.Uint32(e)
		privs := binary.LittleEndian.Uint32(e[8:])
		var gopts uint32
		if elemLen == 16 {
			gopts = binary.LittleEndian.Uint32(e[12:])
			if privs&^0x0f != 0 || gopts&^0x0f != 0 {
				return nil, fmt.Errorf("ACL 含大对象不支持的权限位")
			}
		} else {
			if privs&^0x000f000f != 0 {
				return nil, fmt.Errorf("ACL 含大对象不支持的权限位")
			}
			gopts = privs >> 16
			privs &= 0x0f
		}
		g := LargeObjectGrant{GranteeOID: grantee}
		// PG acl.h 的 AclMode 位序为 INSERT、SELECT、UPDATE、DELETE
		// （ACL_ALL_RIGHTS_STR = "arwd..."），不是 SQL 权限的书写顺序。
		for bit, name := range []string{"INSERT", "SELECT", "UPDATE", "DELETE"} {
			if privs&(1<<uint(bit)) != 0 {
				g.Privileges = append(g.Privileges, name)
			}
			if gopts&(1<<uint(bit)) != 0 {
				g.GrantOptions = append(g.GrantOptions, name)
			}
		}
		acl = append(acl, g)
	}
	return acl, nil
}

// WriteLargeObjectsSQL：写出大对象 SQL（lo_from_bytea + owner 授权）
// ownerNames 为 oid→角色名（可空）；返回写入的大对象数
// LoChunkBytes：单条 SQL 语句携带的大对象二进制上限（16MB）。
// v1.0.56 修复（P3-G15）：旧版单条 lo_from_bytea 内嵌全对象 hex，PG text/bytea
// 入参上限 1GB —— 超过 ~512MB 的大对象生成必然导入失败的语句且无告警。
// 大对象改 lo_create + 分块 lo_put(loid, offset, decode(hex))，每块 16MB
// （hex 32MB 字面量，远低于上限），任意大小均可导入。
const LoChunkBytes = 16 << 20

func ValidateLargeObjectAccess(entries []*LargeObjectEntry, ownerNames map[uint32]string) error {
	for _, e := range entries {
		if e == nil {
			return fmt.Errorf("大对象条目为 nil")
		}
		if e.OwnerOID != 0 {
			if name := ownerNames[e.OwnerOID]; name == "" {
				return fmt.Errorf("大对象 %d owner oid=%d 的角色名不可解析，拒绝导出以避免丢失所有权", e.OID, e.OwnerOID)
			}
		}
		if e.ACL == nil || e.ACLNull {
			continue
		}
		for _, g := range e.ACL {
			if g.GranteeOID != 0 && ownerNames[g.GranteeOID] == "" {
				return fmt.Errorf("大对象 %d ACL grantee oid=%d 的角色名不可解析，拒绝导出以避免丢失权限", e.OID, g.GranteeOID)
			}
		}
	}
	return nil
}

func WriteLargeObjectsSQL(w io.Writer, entries []*LargeObjectEntry, ownerNames map[uint32]string) (int, error) {
	if err := ValidateLargeObjectAccess(entries, ownerNames); err != nil {
		return 0, err
	}
	writef := func(format string, args ...any) error {
		return writeLargeObjectStatement(w, format, args...)
	}
	if len(entries) == 0 {
		if err := writef("-- pg2sql 大对象导出：无大对象\n"); err != nil {
			return 0, err
		}
		return 0, nil
	}
	if err := writef("-- pg2sql 大对象导出（%d 个，v1.0.40）\n", len(entries)); err != nil {
		return 0, err
	}
	if err := writef("-- 导入: psql -f large_objects.sql <数据库>\n\n"); err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		if e == nil {
			return n, fmt.Errorf("大对象条目为 nil")
		}
		if e.ByteLen == 0 && len(e.DataHex) > 0 {
			e.ByteLen = int64(len(e.DataHex) / 2)
		}
		chunked := e.ByteLen > LoChunkBytes
		if chunked {
			if err := writef("BEGIN;\n"); err != nil {
				return n, err
			}
		}
		if e.ByteLen == 0 && len(e.DataHex) == 0 {
			if err := writef("SELECT pg_catalog.lo_create(%d);\n", e.OID); err != nil {
				return n, err
			}
		} else if !chunked {
			hexs, err := e.readHex()
			if err != nil {
				return n, err
			}
			if err := writef("SELECT pg_catalog.lo_from_bytea(%d, decode('%s','hex'));\n", e.OID, hexs); err != nil {
				return n, err
			}
		} else {
			logx.Logf("提示: 大对象 %d 体积超过单语句上限（%.1f MB），已分块为 lo_put 导入",
				e.OID, float64(e.ByteLen)/1024/1024)
			if err := writef("SELECT pg_catalog.lo_create(%d);\n", e.OID); err != nil {
				return n, err
			}
			if e.ByteLen > 2<<30 {
				logx.Logf("提示: 大对象 %d 超过 2GB（%.2f GB）—— 目标端需 PG 9.4+ 的 lo_put(offset int8)；如导入报 offset 越界，请改用 psql 的 \\lo_import 导入原始文件",
					e.OID, float64(e.ByteLen)/1024/1024/1024)
			}
			if err := writeLoPutChunks(w, e); err != nil {
				return n, err
			}
		}
		// 分块数据、owner 与 ACL 在同一事务提交，避免导入中断留下半对象/错权限。
		if err := writeLargeObjectAccessSQL(writef, e, ownerNames); err != nil {
			return n, err
		}
		if chunked {
			if err := writef("COMMIT;\n"); err != nil {
				return n, err
			}
		}
		n++
	}
	return n, nil
}

func writeLargeObjectStatement(w io.Writer, format string, args ...any) error {
	stmt := fmt.Sprintf(format, args...)
	n, err := io.WriteString(w, stmt)
	if err != nil {
		return fmt.Errorf("写入大对象 SQL 失败: %w", err)
	}
	if n != len(stmt) {
		return fmt.Errorf("写入大对象 SQL 失败: %w", io.ErrShortWrite)
	}
	return nil
}

func writeLargeObjectAccessSQL(writef func(string, ...any) error, e *LargeObjectEntry, ownerNames map[uint32]string) error {
	ownerName := ""
	if e.OwnerOID != 0 {
		if nm, ok := ownerNames[e.OwnerOID]; ok && nm != "" {
			ownerName = nm
			if err := writef("ALTER LARGE OBJECT %d OWNER TO %s;\n", e.OID, quoteRoleName(nm)); err != nil {
				return err
			}
		} else {
			return fmt.Errorf("大对象 %d owner oid=%d 的角色名不可解析", e.OID, e.OwnerOID)
		}
	}
	if e.ACL == nil || e.ACLNull {
		return nil // NULL=数据库默认 ACL
	}
	// 新建对象默认 owner 全部权限；先收回再按源 ACL 重放，才能保留 owner 的撤销。
	targets := "PUBLIC"
	if ownerName != "" {
		targets += ", " + quoteRoleName(ownerName)
	}
	if err := writef("REVOKE ALL ON LARGE OBJECT %d FROM %s;\n", e.OID, targets); err != nil {
		return err
	}
	for _, g := range e.ACL {
		grantee := "PUBLIC"
		if g.GranteeOID != 0 {
			nm, ok := ownerNames[g.GranteeOID]
			if !ok || nm == "" {
				return fmt.Errorf("大对象 %d ACL grantee oid=%d 的角色名不可解析", e.OID, g.GranteeOID)
			}
			grantee = quoteRoleName(nm)
		}
		if len(g.Privileges) > 0 {
			if err := writef("GRANT %s ON LARGE OBJECT %d TO %s;\n", strings.Join(g.Privileges, ", "), e.OID, grantee); err != nil {
				return err
			}
		}
		for _, priv := range g.GrantOptions {
			if err := writef("GRANT %s ON LARGE OBJECT %d TO %s WITH GRANT OPTION;\n", priv, e.OID, grantee); err != nil {
				return err
			}
		}
	}
	return nil
}

// readHex：按 pageno 顺序读回整个对象的 hex 正文（内存对象直接返回）。
// 仅用于 <= LoChunkBytes 的小对象，内存上界 = 2×LoChunkBytes。
func (e *LargeObjectEntry) readHex() (string, error) {
	if e.spill == nil || len(e.pages) == 0 {
		return e.DataHex, nil
	}
	if e.spill.f == nil {
		return "", fmt.Errorf("读取大对象 %d 溢写页失败: 文件已关闭", e.OID)
	}
	var sb strings.Builder
	sb.Grow(int(e.ByteLen) * 2)
	for _, p := range e.pages {
		if p.hexLen < 0 || p.off < 0 {
			return "", fmt.Errorf("读取大对象 %d 溢写页失败: 页索引非法", e.OID)
		}
		buf := make([]byte, p.hexLen)
		if _, err := e.spill.f.ReadAt(buf, p.off); err != nil {
			return "", fmt.Errorf("读取大对象 %d 溢写页失败: %v", e.OID, err)
		}
		sb.Write(buf)
	}
	return sb.String(), nil
}

// writeLoPutChunks：按 LoChunkBytes 分段输出 lo_put 语句（内存对象与溢写对象统一路径）
func writeLoPutChunks(w io.Writer, e *LargeObjectEntry) error {
	if e.spill == nil || len(e.pages) == 0 {
		for start := 0; start < len(e.DataHex); start += LoChunkBytes * 2 {
			end := start + LoChunkBytes*2
			if end > len(e.DataHex) {
				end = len(e.DataHex)
			}
			if err := writeLargeObjectStatement(w, "SELECT pg_catalog.lo_put(%d, %d, decode('%s','hex'));\n",
				e.OID, start/2, e.DataHex[start:end]); err != nil {
				return fmt.Errorf("写入大对象 %d SQL 失败: %w", e.OID, err)
			}
		}
		return nil
	}
	// v1.0.63（B-2）：逐页从共享溢写文件读回，攒满 LoChunkBytes 再写一条 lo_put。
	// offset 累加的是【数据字节】（hexLen/2），不是 hex 字符数。
	// e.ByteLen 决定分块上限；单页异常超长也必须切碎，不能生成 >16MB 的语句。
	if e.spill.f == nil {
		return fmt.Errorf("读取大对象 %d 溢写页失败: 文件已关闭", e.OID)
	}
	buf := make([]byte, 0, LoChunkBytes*2)
	var off int64
	flush := func() error {
		if len(buf) == 0 {
			return nil
		}
		if err := writeLargeObjectStatement(w, "SELECT pg_catalog.lo_put(%d, %d, decode('%s','hex'));\n",
			e.OID, off, string(buf)); err != nil {
			return fmt.Errorf("写入大对象 %d SQL 失败: %w", e.OID, err)
		}
		off += int64(len(buf) / 2)
		buf = buf[:0]
		return nil
	}
	for _, p := range e.pages {
		if p.hexLen <= 0 {
			continue
		}
		if p.off < 0 {
			return fmt.Errorf("读取大对象 %d 溢写页失败: 页偏移非法", e.OID)
		}
		read := int64(0)
		for read < int64(p.hexLen) {
			if len(buf) == cap(buf) {
				if err := flush(); err != nil {
					return err
				}
			}
			want := int64(cap(buf) - len(buf))
			if want > int64(p.hexLen)-read {
				want = int64(p.hexLen) - read
			}
			page := make([]byte, int(want))
			if _, err := e.spill.f.ReadAt(page, p.off+read); err != nil {
				return fmt.Errorf("读取大对象 %d 溢写页失败: %v", e.OID, err)
			}
			buf = append(buf, page...)
			read += want
		}
	}
	return flush()
}

func quoteRoleName(name string) string {
	if name == "postgres" || name == "sysdba" || name == "public" {
		return name
	}
	return "\"" + strings.ReplaceAll(name, "\"", "\"\"") + "\""
}

// ParseLargeObjectOIDs：解析 --large-object-oids 逗号列表（空=全部）
func ParseLargeObjectOIDs(s string) map[uint32]bool {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	out := map[uint32]bool{}
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if v, err := strconv.ParseUint(p, 10, 32); err == nil {
			out[uint32(v)] = true
		} else {
			// v1.0.65 修复（F11）：非法项此前静默丢弃——"12345 67890"（漏逗号）
			// 全部拼错时导出 0 个对象且无任何告警
			logx.Logf("警告: --large-object-oids 含非法项 %q（应为数字 OID，多个用英文逗号分隔），已忽略", p)
		}
	}
	return out
}
