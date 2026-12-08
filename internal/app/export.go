// Author: raysuen
package app

import (
	"bufio"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"pg2sql/internal/catalog"
	"pg2sql/internal/charset"
	"pg2sql/internal/config"
	"pg2sql/internal/datatype"
	"pg2sql/internal/engine"
	"pg2sql/internal/integrity"
	"pg2sql/internal/logx"
	"pg2sql/internal/paid"
	"pg2sql/internal/util"
	"strconv"
	"strings"
	"sync/atomic"
)

func resolveTableVersion(o *config.Options, tm *engine.TableMeta) (int, bool) {
	if tm.PgVersion != 0 {
		return tm.PgVersion, tm.IsKB
	}
	probeRoots := []string{o.Datadir}
	if o.DataFile != "" {
		if alt := filepath.Dir(filepath.Dir(o.DataFile)); alt != o.Datadir {
			probeRoots = append(probeRoots, alt)
		}
	}
	for _, root := range probeRoots {
		if version := catalog.DetectPgVersion(root); version != 0 {
			return version, catalog.IsKingbaseDatadir(root)
		}
	}
	return 12, false
}

func exportOneTable(o *config.Options, tm *engine.TableMeta, parents []*engine.TableMeta, collectDecodeWarnings bool) error {
	// ---- 定位表文件（支持目录 + --table-name）----
	tablePath := o.DataFile
	dbDir := resolveDbDir(o)
	if tablePath == "" {
		// --datadir + --db-oid 模式：以数据库目录为基准
		tablePath = dbDir
	}
	if fi, err := os.Stat(tablePath); err == nil && fi.IsDir() && tm.RelFileNode != 0 {
		cand := config.ResolveTableFilePath(o, dbDir, tm.RelFileNode, tm.TableSpace)
		if cand != "" {
			if fi2, err := os.Stat(cand); err == nil && fi2.Mode().IsRegular() {
				tablePath = cand
			} else if tm.TableSpace != 0 {
				// v1.2.2 修复（BUG-8）：金仓的表空间目录为 sys_tblspc，文案写死
				// pg_tblspc 会误导排查方向。改为两者都提示。
				return fmt.Errorf("表 %s 位于表空间 %d，但数据文件不存在: %s（pg_tblspc/sys_tblspc 软链接可能悬空或目录缺失，v1.0.34；金仓为 sys_tblspc）", tm.FullName(), tm.TableSpace, cand)
			}
		} else if tm.TableSpace != 0 {
			// v1.2.2 修复（BUG-8）：同上一处，兼顾金仓 sys_tblspc。
			return fmt.Errorf("表 %s 位于表空间 %d，但未找到表空间数据目录 pg_tblspc/%d 或 sys_tblspc/%d"+
				"（软链接悬空或目录缺失，v1.0.34；金仓为 <数据目录>/sys_tblspc，PG 为 pg_tblspc）", tm.FullName(), tm.TableSpace, tm.TableSpace, tm.TableSpace)
		}
	}

	// ---- v1.0.55 B2：表数据文件最终校验（此前缺失 → 静默导出 0 行、退出码 0）----
	// 两种实测静默场景：① 输入为 fsm/vm 辅助文件（被当堆页解析 → 0 行）；②
	// --datadir 模式下无效位置参数被当作 tablePath（stat 失败后一路走到探测失败或 0 行）。
	// 修法：fsm/vm 后缀自动纠正到真实数据文件（纠正不了则报错）；文件不存在时按
	// relfilenode 重定位；重定位仍失败 → 硬报错。分区父表（relkind='p'）无独立
	// 数据文件，不在此列。
	if tm.RelKind != "p" {
		base := filepath.Base(tablePath)
		isAuxFile := strings.HasSuffix(base, "_fsm") || strings.HasSuffix(base, "_vm") || strings.HasSuffix(base, "_init")
		if isAuxFile && tm.RelFileNode != 0 && dbDir != "" {
			if cand := config.ResolveTableFilePath(o, dbDir, tm.RelFileNode, tm.TableSpace); cand != "" {
				if fi2, err := os.Stat(cand); err == nil && fi2.Mode().IsRegular() {
					logx.Logf("提示: 输入为 FSM/VM 辅助文件（非表数据文件），已自动改用真实数据文件 %s", cand)
					tablePath = cand
					isAuxFile = false
				}
			}
		}
		if isAuxFile {
			return fmt.Errorf("输入文件是 FSM/VM 辅助文件，不是表数据文件: %s（请改用不带后缀的 relfilenode 数据文件，或用 --datadir + --db-oid + --table-name 指定）", tablePath)
		}
		if tm.RelFileNode != 0 {
			if fi, err := os.Stat(tablePath); err != nil || !fi.Mode().IsRegular() {
				if dbDir != "" {
					if cand := config.ResolveTableFilePath(o, dbDir, tm.RelFileNode, tm.TableSpace); cand != "" {
						if fi2, err := os.Stat(cand); err == nil && fi2.Mode().IsRegular() {
							logx.Logf("提示: 指定路径不存在或不可读（%s），已按 relfilenode %d 自动改用 %s", tablePath, tm.RelFileNode, cand)
							tablePath = cand
						}
					}
				}
				if fi2, err := os.Stat(tablePath); err != nil || !fi2.Mode().IsRegular() {
					return fmt.Errorf("表 %s 数据文件不存在或不可读: %s（请核实 --table-name/--db-oid 与数据目录；数据库实例在线时新写入可能未 CHECKPOINT，relfilenode 可能尚未落盘）", tm.FullName(), tablePath)
				}
			}
		}
	}

	// ---- v1.2.20（A1 收窄）：位置参数 + --datadir 并存时，无法自证读的是哪份数据 ----
	// help.go:21 与手册 9.2 把「真实路径 + --datadir/--db-oid」列为表空间软链接悬空时的
	// 标准兜底用法，所以**不能**改成互斥报错（会打断文档路径）。这里只做"疑似误传"提示：
	//   - tablePath == o.DataFile：已发生 FSM/VM 纠正或 relfilenode 重定位时，位置参数
	//     根本不是数据源，上面各自已提示过，再报一句是纯噪声；
	//   - RelKind != "p"：分区父表 relfilenode=0 会被 catalog 回填成父表 OID
	//     （catalog.go:505-506），不排除会误报；
	//   - basename 与 relfilenode 不符：位置参数多半不是该表的数据文件
	//     （典型误用：`--report /tmp/x.json` 的路径被收成位置参数）；
	//   - 父目录与 --db-oid 不符：文件属于另一个库目录（base/<其它 oid>/<rel>）。
	// 只看名字与目录，不做内容校验（避免在读路径上额外 IO）。
	if o.Datadir != "" && o.DataFile != "" && tm.RelKind != "p" && tm.RelFileNode != 0 && tablePath == o.DataFile {
		rfn := strconv.FormatUint(uint64(tm.RelFileNode), 10)
		base := filepath.Base(o.DataFile)
		sameName := base == rfn || strings.HasPrefix(base, rfn+".")
		// v1.2.20：裸相对文件名（Dir == "."）无从推断所属库目录，不做父目录
		// 校验（旧实现会把 filepath.Dir 的 "." 当目录名比对 --db-oid 而误报）。
		dir := filepath.Dir(o.DataFile)
		sameDB := o.DBOID == 0 || dir == "." || filepath.Base(dir) == strconv.Itoa(o.DBOID)
		if !sameName || !sameDB {
			// 两种不一致要说清是哪一种，否则用户看到"basename 与 relfilenode 不符"
			// 而文件名其实正确（错在父目录）时会以为提示有 bug。
			why := "该文件 basename 与 relfilenode " + rfn + " 不符"
			if sameName {
				why = "该文件所在目录与 --db-oid " + strconv.Itoa(o.DBOID) + " 不符（疑似另一个库的数据文件）"
			}
			logx.Logf("提示: 数据源=位置参数 %s，catalog 来自 %s（--db-oid %d）；%s，若为误传将导出错误数据。确认无误可忽略（表空间兜底时路径应为 .../<dboid>/<relfilenode>）",
				o.DataFile, o.Datadir, o.DBOID, why)
		}
	}

	// ---- v1.0.60 修复（P2-12）：主段 0 字节 → Total=0、0 行、exit 0 ----
	// 表的数据文件存在但为空，通常是拷贝不全/被截断；导出会"成功"产出 0 行，
	// 对取证与迁移都是静默错误。给出明确告警（表本可空，故不硬失败）。
	if fi, err := os.Stat(tablePath); err == nil && fi.Mode().IsRegular() && fi.Size() == 0 && tm.RelKind != "p" {
		logx.Logf("警告: 表 %s 的主数据文件为 0 字节: %s —— 若该表本应有数据，说明文件被截断/未落盘，导出将得到 0 行", tm.FullName(), tablePath)
	}

	// ---- 页大小 ----
	ps := o.PageSize
	if ps == 0 {
		// v1.4.3（回归 N-PG12-8K 实测）：--datadir + --db-oid 目录模式下分区父表
		// （relkind='p'，无数据文件）的 tablePath 停在库目录。对目录做页大小探测会
		// 报「不是普通文件」并被记入 sys_catalog_io_error，最终把 verdict 拉成
		// fail、整个导出退出 1。只有 regular file 才探测。
		if fi, err := os.Stat(tablePath); err == nil && fi.Mode().IsRegular() {
			ps = engine.ProbePageSize(tablePath)
		}
	}
	if ps == 0 {
		// v1.0.52：分区父表（relkind='p'）无独立数据文件，页大小仅占位
		if tm.RelKind == "p" {
			ps = 8192
		} else {
			return fmt.Errorf("页大小探测失败，请用 --page-size 指定")
		}
	}

	// ---- v1.0.52 编码：先复位库级基线，再做表级精化 ----
	// 批量模式各表依次进入本函数，前一张表的表级覆盖不能泄漏到本表。
	if o.EncBase != "" {
		charset.SetTextEncoding(o.EncBase)
	}
	refineTableEncoding(o, dbDir, tm, tablePath, ps)
	if tm.EncOverride != "" {
		charset.SetTextEncoding(normalizeEncoding(tm.EncOverride))
	}

	// ---- TOAST ----
	toastPath := o.Toast
	if toastPath == "" && tm.ToastRelID != 0 {
		dbDir := resolveDbDir(o)
		// reltoastrelid 是 OID；TRUNCATE/重建过的表其 relfilenode != OID，
		// 磁盘文件按 relfilenode 命名。优先用 ToastRelFile（自动发现已解析），
		// catalog-json 旧文件无该字段时回退 OID（原逻辑）。
		rf := tm.ToastRelFile
		if rf == 0 {
			rf = tm.ToastRelID
		}
		// toast 与主表同表空间；ToastTableSpace 解析失败时回退主表表空间（v1.0.34）
		ts := tm.ToastTableSpace
		if ts == 0 {
			ts = tm.TableSpace
		}
		if dbDir != "" {
			if cand := config.ResolveTableFilePath(o, dbDir, rf, ts); cand != "" {
				if fi, err := os.Stat(cand); err == nil && fi.Mode().IsRegular() {
					toastPath = cand
				}
			}
		}
		// v1.2.26（FIX-1）：主链（表空间软链接/base 目录）解析失败时，统一回退
		// 「主表数据文件所在目录 + <toastrelfilenode>」。此前该回退只在 dbDir==""
		// （v1.2.25 纯单文件模式）生效；兜底模式（真实路径 + --datadir）下表空间
		// 软链接悬空、或经 /proc/<pid>/root 跨命名空间访问时 ResolveTableFilePath
		// 拼出的路径不存在，TOAST 外置列会静默导 NULL。与 paid 层 toastDataPath
		// 的回退语义对齐。
		if toastPath == "" && tablePath != "" {
			dir := tablePath
			if fi, err := os.Stat(tablePath); err == nil && fi.Mode().IsRegular() {
				dir = filepath.Dir(tablePath)
			}
			if cand := filepath.Join(dir, strconv.FormatUint(uint64(rf), 10)); cand != "" {
				if fi, err := os.Stat(cand); err == nil && fi.Mode().IsRegular() {
					toastPath = cand
					logx.Logf("提示: 按主表同目录定位 TOAST 文件: %s", cand)
				}
			}
		}
	}
	// v1.4.2（审计 P1-1）：登记本表实际读取的源文件，供报告路径守卫比对，
	// 避免 --report-file 指向 heap/TOAST/续段文件时被 JSON 截断。
	registerExportSources(tablePath, toastPath, o.DataFile)
	// v1.2.25：verbose 打印最终解析结果（表空间/重定位排查高频需要）
	if o.Verbose && tm != nil {
		logx.Logf("数据文件解析: 主表 relfilenode=%d tablespace=%d path=%s | TOAST relfilenode=%d(relid=%d) path=%s",
			tm.RelFileNode, tm.TableSpace, tablePath, tm.ToastRelFile, tm.ToastRelID, toastPath)
	}
	// v1.2.20（P3）：旧实现先探 Dir(Dir(DataFile))——DataFile 为空时 Dir(Dir(""))=="." ，
	// 而 DetectPgVersion 内部 filepath.Abs("") 就是 cwd，等于在探**当前工作目录**；
	// 且 pgVersion 是"0 才重试"、isKB 是"false 才重试"，两者口径不对称（cwd 探到版本
	// 后不再看 --datadir）。改为候选根序列逐个探测，以 DetectPgVersion 成功为锚点、
	// 同源确定 isKB —— 避免出现 ver 来自 PG 根、isKB 来自金仓根的混搭组合。
	pgVersion, isKB := resolveTableVersion(o, tm)
	tm.PgVersion, tm.IsKB = pgVersion, isKB
	// 方案 C：目录动态类型解码器（v1.0.16）。
	// v1.4.3（三审 M2）：--catalog-json 已由 LoadMetaJSON 安装完整类型/reg* 映射，
	// 不能再执行目录扫描——目录缺 1247/不可读时 ScanDynamic 返回空 TypeDefs，
	// RebuildDynamicDecoders 会把 meta 解码器清空，域/复合列退化成 \x 且 rc=0。
	if dbDir := resolveDbDir(o); dbDir != "" && o.CatalogJSON == "" {
		datatype.InitDynamicDecodersOnce(dbDir, pgVersion, isKB)
	}

	// v1.0.39 TDE：构造页解密器（--enckey / --wallet-password）
	// v1.0.56 修复（P3-G11）：本块原在输出文件 os.Create 之后——错密钥时旧版
	// 先把上一次的正确导出文件截断为空再报错退出，用户损失既有成果。
	// 校验只读 tablePath/ps，提前到建文件之前执行。
	// v1.2.25：主表与 TOAST 可能使用不同密钥（TOAST 逐关系随机），分别构造。
	dec, toastDec, buildErr := paid.BuildPaidDecryptorsChecked(o, tm, resolveDbDir(o), tablePath)
	if buildErr != nil {
		return fmt.Errorf("TDE 解密器构建失败: %w", buildErr)
	}
	if dec != nil {
		if err := dec.Init(); err != nil {
			return fmt.Errorf("表 %s 解密初始化失败: %w（已提供加密配置，拒绝按明文导出乱码数据；请核对 --enckey/--wallet-dir/--wallet-password）", tm.FullName(), err)
		} else if verr := paid.VerifyDecryptorKey(dec, tablePath, ps, len(tm.Columns)); verr != nil {
			// v1.0.46 修复：错密钥不再静默输出乱码行（旧行为：解出 2 行垃圾数据、exit=0）
			// v1.2.2（BUG-6）：密钥"无法验证"（空表/全删表，无行指针）不是错密钥，
			// 降级为告警继续导出；只有「确有行指针但无合法元组」才是真错密钥。
			if errors.Is(verr, paid.ErrKeyUnverified) {
				logx.Logf("警告: %v", verr)
			} else {
				return verr
			}
		}
	} else if o.EncKey != "" || o.WalletPassword != "" || o.WalletDir != "" ||
		hasRelationKeyMetadata(tablePath) || hasRelationKeyMetadata(toastPath) {
		return fmt.Errorf("TDE 解密器未能初始化，拒绝按明文继续解析")
	}
	toastKeyUnavailable := dec != nil && toastDec == nil && (tm.ToastRelFile != 0 || tm.ToastRelID != 0)
	if toastKeyUnavailable && !o.Count && (o.SQL || o.Data || o.TextFormat || o.Deleted || o.OnlyDeleted) {
		probe := &engine.RowIter{
			TM: tm, IncludeDel: o.Deleted || o.OnlyDeleted, OnlyDeleted: o.OnlyDeleted,
			PageSize: ps, PGVersion: pgVersion, IsKB: isKB, Path: tablePath,
			Decryptor: dec, Clog: clogReaderFor(o),
			Toast: &engine.ToastFile{ToastRelID: tm.ToastRelID, RequireDecryptor: true},
		}
		if probe.HasExternalToast() {
			return fmt.Errorf("TDE TOAST 关系密钥缺失，拒绝继续导出（主表存在外置列，缺少对应 TOAST 密钥会丢失数据）")
		}
	}
	if toastDec != nil {
		if err := toastDec.Init(); err != nil {
			return fmt.Errorf("表 %s TOAST 解密初始化失败: %w（拒绝导出 NULL 外置列）", tm.FullName(), err)
		}
		if toastPath != "" {
			toastLayout := []datatype.ColLen{
				{AttLen: 4, AttAlign: "i"},
				{AttLen: 4, AttAlign: "i"},
				{AttLen: 0, IsVarlena: true, AttAlign: "i"},
			}
			if verr := paid.VerifyDecryptorKeyWithLayout(toastDec, toastPath, engine.ProbePageSize(toastPath), len(toastLayout), toastLayout); verr != nil {
				if errors.Is(verr, paid.ErrKeyUnverified) {
					logx.Logf("警告: 表 %s TOAST 密钥校验未取得足够证据: %v", tm.FullName(), verr)
				} else {
					return fmt.Errorf("表 %s TOAST 密钥校验失败: %w", tm.FullName(), verr)
				}
			}
		}
	}
	// 主表无解密器时 TOAST 也不应单独解密（同一关系的一致性），保持 v1.2.24 语义
	if dec == nil {
		toastDec = nil
	}

	// 幽灵列截断必须先完成页解密；无可靠行头证据时保留目录列定义。
	// v1.4.4（八审 P1·Docker 实库）：仅当 catalog 未取到权威 relnatts（RelNatts<=0）
	// 时才按数据行最大 natts 截断。relnatts>0 时 catalog.ScanDynamic 已按权威列数过滤
	// 金仓 ALTER 残留幽灵 att 行，此处再按行截断会误删真实的 ADD COLUMN 可空尾列
	// （无默认、旧行不重写 → 行内 natts 天然 < 目录列数，Docker 实证 note 列整列丢失）。
	if tm.RelNatts <= 0 && (!o.DDL || o.SQL || o.Data || o.Count) && (dec != nil || !hasRelationKeyMetadata(tablePath)) {
		maxn, reliable := engine.MaxRowNattsChecked(tablePath, ps, isKB, dec)
		if reliable && maxn > 0 && maxn < len(tm.Columns) {
			kept := make([]engine.ColumnDef, 0, maxn)
			// v1.4.3（四审 P1）：PG11+ atthasmissing 列的行内列号可能 > maxn——旧行
			// natts 小于目录列数正是 ADD COLUMN ... DEFAULT 的结果。这些列的值由
			// attmissingval 快照补齐（buildRow），必须保留；否则丢列，NOT NULL 列
			// 回灌时 INSERT 列数不匹配直接失败。
			for _, c := range tm.Columns {
				if c.AttNum <= maxn || len(c.Missing) > 0 {
					kept = append(kept, c)
				}
			}
			if len(kept) > 0 && len(kept) < len(tm.Columns) {
				if o.Verbose {
					logx.Logf("按数据行列数截断幽灵列: %d -> %d 列", len(tm.Columns), len(kept))
				}
				tm.Columns = kept
			}
		}
	}

	// ---- 输出 ----
	var outFile io.Writer = os.Stdout
	var writer *bufio.Writer
	// v1.4.2（审计 P2-14）：临时文件句柄与最终化状态（rename 成功才置 true）
	var outTmpFile *os.File
	var outTmpName string
	outFinalized := false
	outDirect := false // 目标为特殊文件（如 /dev/null），不能走 rename
	// v1.4.6（十二审 P2-4）：独立 .ddl 延迟到数据扫描成功后再 rename。旧实现
	// 在建表段就整文件覆盖，后续数据扫描失败会留下「新 DDL + 旧数据」混合代际。
	var ddlTmpFile *os.File
	var ddlTmpName string
	ddlCommitted := false
	defer func() {
		if ddlTmpFile != nil {
			ddlTmpFile.Close()
		}
		if ddlTmpName != "" && !ddlCommitted {
			os.Remove(ddlTmpName)
		}
	}()
	outPath := "" // 文件模式输出路径（报告/导入脚本用，v1.0.38）
	ddlPath := "" // v1.0.48：DDL 独立文件路径（非空时 DDL 不再写入数据文件）
	var hashH hash.Hash
	ddlChecksum := "" // v1.0.64（E-14）：纯 DDL 模式对 .ddl 实际内容计算的校验和
	if o.Checksum != "" {
		switch o.Checksum {
		case "crc32":
			hashH = crc32.NewIEEE()
		case "md5":
			hashH = md5.New()
		}
	}
	startMs := util.NowMs()
	fileType := "sql"
	if o.Data {
		fileType = "csv"
		if o.TextFormat {
			fileType = "txt" // v1.1.1：COPY text 独立后缀，避免与 .csv 混淆
		}
	} else if o.DDL && !o.SQL && !o.Count && !o.Deleted && !o.OnlyDeleted {
		fileType = "ddl" // 纯 DDL 模式独立后缀，避免覆盖同名 .sql
	}
	// v1.4.3（六审 C2）：分区父表（relkind='p'）没有自己的数据，恒走 DDL-only
	// 收尾。要求数据格式时旧实现仍创建只含会话头/注释的空壳 .sql/.csv
	// （--data 时是空文件），报告却按 Format=ddl 记账，通配导入还会执行
	// 无意义文件。现改为不创建数据文件：有 --ddl 时唯一产物是其 .ddl，
	// 无 --ddl 时无文件、报告 File 留空（import_all.sh 跳过 File=="" 条目）。
	suppressDataFile := o.Output != "" && tm.RelKind == "p" &&
		(o.SQL || o.Data || o.Count || o.Deleted || o.OnlyDeleted)
	if o.Output != "" {
		// 对齐 Python _resolve_output_path：
		//   目录或以 / 结尾 → 目录/schema.table.ext；带扩展名 → 完整路径；否则 → 前缀 + .ext
		if !suppressDataFile {
			outPath = resolveOutputPath(o.Output, tm, fileType)
		}
		// v1.0.48（P3）：--ddl 与其它输出同时开启时，DDL 独立成 .ddl 文件，
		// 数据文件（.sql/.csv/.txt）保持纯净。原实现把 DDL 拼在数据文件头部，
		// CSV 模式下直接产生非法文件（psql 执行报 `syntax error at or near "id"`）。
		if o.DDL && (o.SQL || o.Data || o.Count || o.Deleted || o.OnlyDeleted) {
			ddlPath = resolveOutputPath(o.Output, tm, "ddl")
			if ddlPath == outPath {
				ddlPath = ddlOutputPath(outPath)
				logx.Logf("警告: -o 路径 %s 与 DDL 文件冲突，DDL 改输出到 %s", outPath, ddlPath)
			}
		}
		// 所有目标先过源保护，再创建父目录或临时文件，避免失败时已改动源目录。
		if outPath != "" {
			if err := guardOutputAgainstSource(outPath, tablePath, toastPath, o.DataFile, o.Datadir, o.CatalogJSON, resolveClusterRoot(o)); err != nil {
				return err
			}
		}
		if ddlPath != "" {
			if err := guardOutputAgainstSource(ddlPath, tablePath, toastPath, o.DataFile, o.Datadir, o.CatalogJSON, resolveClusterRoot(o)); err != nil {
				return err
			}
		}
		if outPath != "" {
			ensureOutDir(outPath)
			registerExportOutput(outPath)
		}
		if ddlPath != "" {
			ensureOutDir(ddlPath)
			registerExportOutput(ddlPath)
		}
		// v1.4.2 修复（审计 P2-14）：先写同目录临时文件，成功后 rename。
		// 旧实现 os.Create 直接截断目标文件，后续失败会留下未标记的部分文件，
		// 且原有正确产物也无法恢复。
		if outPath != "" {
			var f *os.File
			var tmpName string
			var err error
			if outputIsSpecial(outPath) {
				// /dev/null 等特殊文件：直接打开写，绝不能在同目录建临时文件再 rename
				// （否则会用普通文件替换设备节点）。
				f, err = os.OpenFile(outPath, os.O_WRONLY, 0644)
				outDirect = true
			} else {
				f, tmpName, err = createOutputTemp(outPath)
			}
			if err != nil {
				return fmt.Errorf("无法创建输出文件: " + err.Error())
			}
			outTmpFile, outTmpName = f, tmpName
			defer func() {
				if outTmpFile != nil {
					outTmpFile.Close()
				}
				if !outFinalized {
					os.Remove(outTmpName)
				}
			}()
			if hashH != nil {
				outFile = io.MultiWriter(f, hashH)
			} else {
				outFile = f
			}
			if o.Verbose {
				logx.Logf("输出到: %s", outPath)
			}
		}
	} else if o.Output == "" && hashH != nil {
		logx.Logf("--checksum 仅对文件输出生效（无 -o 时忽略）")
		hashH = nil
	}
	if suppressDataFile && ddlPath == "" && hashH != nil {
		// 无任何文件产物时不能留下空数据流的哈希（md5 of empty）当校验和。
		hashH = nil
	}
	if outPath == "" && o.Output != "" {
		// 分区父表 + -o + 无 --ddl：没有数据文件可写，会话头/注释直接丢弃，
		// 不能漏到终端（-o 模式本应静默写文件）。
		writer = bufio.NewWriter(io.Discard)
	} else {
		writer = bufio.NewWriterSize(outFile, 1<<20)
	}
	defer writer.Flush()
	// finalizeOutput：flush → fsync → close → rename。成功返回 nil 并把
	// outFinalized 置 true（defer 不再删除临时文件）。
	finalizeOutput := func() error {
		if outTmpFile == nil {
			return nil
		}
		if err := writer.Flush(); err != nil {
			return err
		}
		if outDirect {
			outFinalized = true
			return nil
		}
		if err := outTmpFile.Sync(); err != nil {
			return err
		}
		if err := outTmpFile.Close(); err != nil {
			return err
		}
		outTmpFile = nil
		finalMode := os.FileMode(0644)
		if fi, err := os.Stat(outPath); err == nil && fi.Mode().IsRegular() {
			finalMode = fi.Mode().Perm()
		}
		if err := os.Chmod(outTmpName, finalMode); err != nil {
			return err
		}
		if err := os.Rename(outTmpName, outPath); err != nil {
			return err
		}
		outFinalized = true
		return nil
	}
	// commitDDL：落定延迟写入的 .ddl（fsync → close → chmod → rename）。
	commitDDL := func() error {
		if ddlTmpName == "" {
			return nil
		}
		if ddlTmpFile != nil {
			if err := ddlTmpFile.Sync(); err != nil {
				return err
			}
			if err := ddlTmpFile.Close(); err != nil {
				return err
			}
			ddlTmpFile = nil
		}
		finalMode := os.FileMode(0644)
		if fi, err := os.Stat(ddlPath); err == nil && fi.Mode().IsRegular() {
			finalMode = fi.Mode().Perm()
		}
		if err := os.Chmod(ddlTmpName, finalMode); err != nil {
			return err
		}
		if err := os.Rename(ddlTmpName, ddlPath); err != nil {
			return err
		}
		ddlCommitted = true
		return nil
	}
	// v1.0.52：分区父表（relkind='p'）无独立数据文件 → 强制按 DDL-only 收尾。
	// 不改动共享 o（批量 --jobs 并发下多个表共用 o），用局部布尔参与后续判定。
	isPartParent := tm.RelKind == "p"
	// v1.2.19：mysql 模式 + csv/txt + 无 --import-script 时，timestamptz / timestamp(7954)
	// 的本地时间字面量没有时区载体，手工回灌会静默平移。只提示一次，不改变输出字节。
	// 分区父表不出数据（isPartParent 走 DDL-only 收尾），跳过以免误导。
	if !isPartParent {
		warnMysqlTZHintIfNeeded(o, tm)
	}
	// v1.0.35：写盘错误检测——磁盘满/IO 失败时返回错误而非静默截断输出
	writeErr := error(nil)
	write := func(s string) {
		if writeErr != nil {
			return
		}
		if _, err := writer.WriteString(s); err != nil {
			writeErr = err
		}
	}

	// v1.0.54 修复 C2：SQL 数据文件恒为 UTF-8 字节，必须显式声明 client_encoding。
	// 否则目标库（GBK/GB18030/EUC_CN 等）会按自身编码解释 UTF-8 字节：轻则报
	// invalid byte sequence 中途中断，重则静默双重编码（v1.0.53 实测 200 行全进、
	// 退出码 0、md5 与源库不一致）。pg_dump 亦以 SET 语句开头，此处对齐。
	// v1.0.62 修复（P3）：同时钉住 standard_conforming_strings。QuoteSQLLiteral
	// 按"反斜杠即普通字符"生成字面量（不双写 \），该语义依赖会话设置；
	// 目标端若为 off（PG 9.1 前的默认值、或被 ALTER DATABASE 改过），
	// 含 \ 的文本回灌后会被当转义序列改写。显式 SET 比依赖默认值可靠。
	sqlDataOut := !o.Data && !o.Count && (o.SQL || !o.DDL)
	// v1.1.1 修复（B14）：DDL 独立成 .ddl 后，数据流里不能再写 SQL 会话头。
	// 旧判据 `sqlDataOut || o.DDL` 使 `--ddl --data` 把两行 SET 塞进 .csv/.txt 头部：
	// CSV 首行变成 "SET client_encoding..." → \copy 报列数不符/整表失败；
	// --text 更明显（同一文件里 SQL 与制表符数据混杂）。纯 DDL 模式（无独立 .ddl）仍需声明。
	if sqlDataOut || (o.DDL && ddlPath == "") {
		write(sqlSessionHeader())
	}

	// DDL（基础 CREATE TABLE + 扩展：索引/序列默认值/注释）
	if o.DDL {
		var dsb strings.Builder
		// v1.0.54 修复 C1：分区子表的 DDL 是 PARTITION OF 挂靠语句，父表必须先建。
		// 单表模式指定分区父表时，父表 DDL 在此前置输出（批量模式由任务集纳入）。
		// v1.4.1：单叶多级分区需按深度升序补出【全部】祖先父表 DDL。旧实现只补一个
		// parent（根），当拓扑为 年(p)→月(p)→日(r) 且仅 1 叶时，叶子的
		// PARTITION OF <月> 缺 <月> 的 DDL，空库回灌报 relation "月" does not exist。
		if len(parents) > 0 {
			dsb.WriteString("-- 分区父表（子表 PARTITION OF 依赖，v1.4.1 自动补出）\n")
		}
		for _, parent := range parents {
			if parent == nil || parent.RelKind != "p" {
				continue
			}
			dsb.WriteString(generateDDL(parent) + "\n")
			if dbDir := resolveDbDir(o); dbDir != "" {
				if pstmts, _, _ := catalog.BuildDdlStatements(dbDir, parent, pgVersion, isKB); len(pstmts) > 0 {
					for _, s := range pstmts {
						dsb.WriteString(s + "\n")
					}
				}
			}
		}
		dsb.WriteString(generateDDL(tm) + "\n")
		if dbDir := resolveDbDir(o); dbDir != "" {
			ddlStmts, _, ddlWarn := catalog.BuildDdlStatements(dbDir, tm, pgVersion, isKB)
			if ddlWarn != "" {
				// v1.0.44 P2-4：目录缺失不再静默，给出 DDL 扩展不完整提示
				logx.Logf("警告: %s", ddlWarn)
			}
			registerCheckSkip(tm, ddlWarn)
			for _, s := range ddlStmts {
				dsb.WriteString(s + "\n")
			}
		}
		if ddlPath != "" {
			// v1.0.48：DDL 独立成文件，数据文件不再掺杂建表语句
			// v1.0.59 修复（P0-3）：DDL 文件同样不得指向源数据文件
			if err := guardOutputAgainstSource(ddlPath, tablePath, toastPath, o.DataFile, o.Datadir, o.CatalogJSON, resolveClusterRoot(o)); err != nil {
				return err
			}
			// v1.0.62（P3）：独立 .ddl 文件同样需要钉住会话编码与字符串语义
			// v1.4.6（十二审 P2-4）：写临时文件，成功路径统一由 commitDDL 落定
			ddlBody := sqlSessionHeader() + dsb.String()
			if outputIsSpecial(ddlPath) {
				if err := writeFileAtomic(ddlPath, []byte(ddlBody), 0644); err != nil {
					return fmt.Errorf("无法创建 DDL 输出文件: " + err.Error())
				}
			} else {
				f, tname, terr := createOutputTemp(ddlPath)
				if terr != nil {
					return fmt.Errorf("无法创建 DDL 输出文件: " + terr.Error())
				}
				if _, werr := f.WriteString(ddlBody); werr != nil {
					f.Close()
					os.Remove(tname)
					return fmt.Errorf("无法写入 DDL 输出文件: " + werr.Error())
				}
				ddlTmpFile, ddlTmpName = f, tname
			}
			// v1.0.64 修复（E-14）：纯 DDL 模式下数据文件只有两行 SET 头，旧实现
			// --checksum 哈希的正是这两行——报告里的校验和与 DDL 内容无关（假值）。
			// 现改为对 .ddl 文件实际内容计算校验和。
			if hashH != nil {
				if h2 := newHash(o); h2 != nil {
					h2.Write([]byte(ddlBody))
					ddlChecksum = o.Checksum + ":" + hex.EncodeToString(h2.Sum(nil))
				}
			}
			if o.Verbose {
				logx.Logf("DDL 输出到: %s", ddlPath)
			}
			if o.SQL && !o.Data {
				write("-- 建表 DDL 已单独输出到 " + filepath.Base(ddlPath) + "，请先执行该文件再执行本文件\n")
			}
		} else {
			write(dsb.String())
		}
		if o.Verbose {
			logx.Logf("DDL 输出完成")
		}
		// v1.0.54：直接点名分区子表导出时父表 DDL 不在本次输出内，回灌必失败 → 明确提示
		// 批量导出（含单表展开后的批量路径）里父表 DDL 已由任务集带出，不再提示。
		if len(parents) == 0 && tm.PartParent != 0 && tm.PartParentQual != "" && !batchExportActive {
			logx.Logf("提示: %s 是分区子表，其 DDL 为 PARTITION OF %s，回灌前需先建父表（可用 --table-name %s 自动带出父表 DDL）",
				tm.FullName(), tm.PartParentQual, tm.PartParentQual)
		}
	}
	if (o.DDL && !o.SQL && !o.Data && !o.Count && !o.Deleted && !o.OnlyDeleted) || isPartParent {
		if err := writer.Flush(); err != nil && writeErr == nil {
			writeErr = err
		}
		if writeErr != nil {
			return fmt.Errorf("写入输出文件失败: %v", writeErr)
		}
		if err := finalizeOutput(); err != nil {
			return fmt.Errorf("写入输出文件失败: %v", err)
		}
		if err := commitDDL(); err != nil {
			return fmt.Errorf("写入 DDL 输出文件失败: %v", err)
		}
		reportPath, reportFormat := outPath, fileType
		if ddlPath != "" {
			reportPath, reportFormat = ddlPath, "ddl"
		}
		if isPartParent {
			// 分区父表即使随 --data/--sql 任务收集，也只产出 DDL；不能把数据格式
			// 写进报告，否则 import_all.sh 会试图对 DDL 文件执行 \copy。
			reportFormat = "ddl"
		}
		e := integrity.ExportReportEntry{
			Table: tm.FullName(), Format: reportFormat, Rows: 0, BadBlocks: 0,
			SQLName: quoteTableName(tm), File: reportPath, Bytes: util.StatSize(reportPath),
			ElapsedMs: util.NowMs() - startMs, PageSize: ps, Encoding: currentTextEncoding(),
		}
		if !isPartParent && ddlPath != "" {
			e.DDLFile = ddlPath
		}
		// v1.0.64 修复（E-14）：优先用 .ddl 实际内容的校验和
		if ddlChecksum != "" {
			e.Checksum = ddlChecksum
			e.DDLChecksum = ddlChecksum
		} else {
			e.Checksum = hashSum(o, hashH)
		}
		fillEvidence(&e, tm, o, tablePath, ps, dbDir, nil)
		reportSink.add(e)
		if o.ImportScript != "none" && outPath != "" && !isPartParent {
			if err := makeImportScript(o, tm, outPath, fileType, nil, ""); err != nil {
				return err
			}
		}
		return nil
	}

	// 一次性注入角色映射（解析前单线程阶段；并发解析期只读，避免 data race）
	if tm.RoleMap != nil {
		datatype.SetRoleMap(tm.RoleMap)
	}

	// 构造 engine.RowIter
	ri := &engine.RowIter{
		TM:            tm,
		IncludeDel:    o.Deleted || o.OnlyDeleted,
		OnlyDeleted:   o.OnlyDeleted,
		Limit:         o.Limit,
		PageSize:      ps,
		PGVersion:     pgVersion,
		IsKB:          isKB,
		Path:          tablePath,
		VerboseDebug:  o.Verbose,
		Parallel:      o.Parallel,
		Decryptor:     dec,
		Clog:          clogReaderFor(o),
		TruncFirstCol: -1, // v1.2.13：列头降级首个列号的初值（0 是合法列号，不能用零值）
	}
	// v1.0.40 --progress：数据扫描进度与 ETA（stderr；TTY \r 覆盖，管道换行）
	if o.Progress {
		totalPages := ri.PageCount()
		stop := startProgressReporter(ri, totalPages, startMs)
		defer stop()
	}
	// TOAST 关联
	// v1.0.56 修复（P3-G16）：--count 只统计行数、不解码字段值，外置 TOAST
	// 不参与计数。旧版在 count 分支之前无条件构建 TOAST 索引（大 TOAST 数十
	// GB 白扫一遍），count 模式直接跳过。
	if toastPath != "" && !o.Count && !toastKeyUnavailable {
		tf := &engine.ToastFile{
			ToastRelID:       tm.ToastRelID,
			Path:             toastPath,
			PageSize:         ps,
			PageCache:        map[int]map[int][]byte{},
			CacheMax:         64,
			PgVersion:        pgVersion,
			IsKB:             isKB,
			Decryptor:        toastDec,
			RequireDecryptor: dec != nil && toastDec == nil,
		}
		if fi, err := os.Stat(toastPath); err == nil && fi.Size() > 0 {
			tps := engine.ProbePageSize(toastPath)
			tf.PageSize = tps
		}
		idxStart := util.NowMs()
		if o.Parallel > 1 {
			// 并行预建索引（goroutine 分页）
			tf.BuildIndexParallel(o.Parallel, o.Verbose)
		} else {
			tf.BuildIndex(o.Verbose)
		}
		if o.Verbose {
			logx.Logf("TOAST 索引预建完成: %d 个 valueid, 耗时 %.1fs", len(tf.PosIndex), float64(util.NowMs()-idxStart)/1000.0)
		}
		if len(tf.PosIndex) == 0 {
			// v1.4.3（六审 B1）：判据从"文件 >8192"扩展为"文件 >8192 或索引
			// 预建期有解密失败"。旧判据在单页/全失败文件（≤8192B）上不置位
			// EncIndexEmpty，TDE TOAST 全解不开 → 外置列全 NULL 仍 rc=0。
			if fi, err := os.Stat(toastPath); err == nil && (fi.Size() > 8192 || tf.ReadErrPages() > 0) {
				if tf.Decryptor != nil {
					// v1.2.20：加密表 + TOAST 索引为空是确定性缺陷，不是"没 CHECKPOINT"。
					// 实测（金仓 V9R1C10）：主表页用 --enckey 可解（元组结构完整），
					// TOAST 页解后仍是随机字节 —— TOAST 使用独立于表密钥的密钥。
					// 外置列因此必然全部为 NULL，必须判 fail（见 toast_undecryptable）。
					// v1.2.25：TOAST 独立密钥已可由 <relfilenode>_enc 离线推出（关系级
					// 密钥模式）。此处仍为空，说明该 TOAST 关系的 _enc 缺失/过期（例如
					// 只拷了数据文件没拷钱包目录），或仍在用 --enckey 单密钥模式。
					tf.EncIndexEmpty = true
					// 注：文案刻意不含付费功能的专有名词（免费版二进制字符串审计约束），
					// 具体到钱包/关系密钥元数据的处置指引见 TDE 版 --verbose 日志与用户手册第 8 章。
					logx.Logf("警告: 加密表 TOAST 索引为空（文件 %d 字节）—— 该 TOAST 关系使用独立于表密钥的密钥，需对应的关系密钥元数据文件才能离线解出；该表所有外置列（大字段）将导出为 NULL，报告判 fail", fi.Size())
				} else {
					logx.Logf("警告: TOAST 文件非空(%d 字节)但索引中未找到任何 valueid。可能数据库实例在线且最近写入尚未 CHECKPOINT，磁盘 TOAST 索引页未完整落盘，外置列数据可能不完整。建议先对实例执行 CHECKPOINT 后再导出（若上方日志存在「段文件打开失败」告警，则以该告警原因为准）。", fi.Size())
				}
			}
		}
		ri.Toast = tf
	} else if tm.ToastRelID != 0 && !o.Count {
		// v1.0.44 P2-3：TOAST 文件缺失仍建空索引对象，decodeFields 走缺失计数（toast_missing）
		// 并保持 SQL 输出 NULL（可导入）；不静默丢失——报告/警告体现。
		ri.Toast = &engine.ToastFile{
			ToastRelID:       tm.ToastRelID,
			Path:             "",
			PageSize:         ps,
			PageCache:        map[int]map[int][]byte{},
			CacheMax:         64,
			PgVersion:        pgVersion,
			IsKB:             isKB,
			Decryptor:        toastDec,
			RequireDecryptor: dec != nil && toastDec == nil,
		}
		if o.Verbose {
			logx.Logf("警告: TOAST 文件不存在(relfilenode 缺失)，外置列将导出为 NULL 并在报告中计数 toast_missing")
		}
	}
	// v1.2.22（T-1）：本表导出结束即释放 TOAST 段句柄。旧实现从不关闭、靠进程退出回收，
	// 多表连续导出时按表累积（每表一组 FD），正是 TOAST 侧 FD 耗尽的来源。
	if ri.Toast != nil {
		defer ri.Toast.Close()
	}

	// count 模式（v1.0.30：流式计数，无全量收集）
	if o.Count {
		if o.Limit > 0 { // v1.0.55 B3：明确语义，计数不受 limit 影响
			logx.Logf("提示: --count 统计全表行数，--limit %d 不影响计数（仅数据导出生效）", o.Limit)
		}
		count := ri.CountRows()
		// v1.2.13：分区父表展开后逐叶统计，每行标注归属表名（旧版 N 行数字无表名，
		// 用户无法判断哪个数对应哪个分区）。单表路径保持原格式，兼容既有解析脚本。
		//
		// 逐叶行刻意**不用** "-- 总行数: " 前缀：合计行（run.go）要保留这个前缀，
		// 这样用户既有的 `grep '总行数: *[0-9]*' | awk '{s+=$1}'` 求和脚本在分区
		// 父表下仍然得到正确答案（只命中合计一行），不会把逐叶数与合计重复累加。
		//
		// v1.2.30：审计旗标下标签随口径正名——v1.2.29 及之前 `--count --only-deleted`
		// 把死行数标成"总行数"（自相矛盾）、`--count --deleted` 无任何拆分披露。
		// 默认与 --deleted 模式保留 "-- 总行数: " 前缀（既有 grep 求和脚本不受影响），
		// 拆分放括号内追加。
		if o.CountTableLabels {
			write(fmt.Sprintf("-- 分区[%s]: %d\n", tm.FullName(), count))
		} else if o.OnlyDeleted {
			write(fmt.Sprintf("-- 已删除行数: %d\n", count))
		} else if o.Deleted {
			write(fmt.Sprintf("-- 总行数: %d（含已删除 %d）\n", count, atomic.LoadInt64(&ri.DeletedOut)))
		} else {
			write(fmt.Sprintf("-- 总行数: %d\n", count))
		}
		if err := writer.Flush(); err != nil && writeErr == nil {
			writeErr = err
		}
		if o.Verbose {
			logx.Logf("统计完成: %d 行", count)
		}
		// v1.0.46：--count 同样要对密文页告警。加密表在无密钥下页结构被打乱，
		// 行数统计会给出随机值（实测金仓加密 TOAST 表 10 行 → 统计为 1），不能静默。
		engine.WarnIfCipherPages(ri, ps, dec, int64(count))
		// v1.2.0：--count 同样需要 CLOG 复核结果（最常见的误判场景就是数行数）
		emitClogSelfCheck(tm.FullName(), ri)
		if writeErr != nil {
			return fmt.Errorf("写入输出文件失败: %v", writeErr)
		}
		if err := finalizeOutput(); err != nil {
			return fmt.Errorf("写入输出文件失败: %v", err)
		}
		if err := commitDDL(); err != nil {
			return fmt.Errorf("写入 DDL 输出文件失败: %v", err)
		}
		e := integrity.ExportReportEntry{
			Table: tm.FullName(), Format: "count", Rows: int64(count),
			BadBlocks: atomic.LoadInt64(&ri.BadCount), BadPages: ri.BadPagesSnapshot(),
			ToastMissing: ri.ToastMissing(), ToastCorrupt: ri.ToastCorrupt(),
			File: outPath, Bytes: util.StatSize(outPath),
			Checksum: hashSum(o, hashH), ElapsedMs: util.NowMs() - startMs,
			PageSize: ps, Encoding: currentTextEncoding(),
		}
		fillEvidence(&e, tm, o, tablePath, ps, dbDir, ri)
		reportSink.add(e)
		return nil
	}

	// SQL / DATA 输出
	fields := []string(nil)
	if o.Fields != "" {
		fields = strings.Split(o.Fields, ",")
		for i := range fields {
			fields[i] = strings.TrimSpace(fields[i])
		}
		// v1.0.42：未命中字段给出警告（防笔误静默丢列）
		known := map[string]bool{}
		for _, c := range tm.Columns {
			if !c.Dropped && c.AttGenerated != "v" {
				known[c.Name] = true
			}
		}
		for _, fn := range fields {
			if fn != "" && !known[fn] {
				logx.Logf("警告: 字段 %q 不存在于表 %s，已忽略（可用 --schema-objects 或 DDL 查看字段清单）", fn, tm.FullName())
			}
		}
		// v1.2.28 修复（审计 #9）：--fields 全部未命中时旧实现仅告警不中止，
		// 空裁剪列表落进 ToSQL 产出非法 `INSERT INTO t () VALUES ();`（且
		// 退出码 0）。全不命中是明确的用户失误，报错中止并给出自查方法；
		// 部分命中维持旧行为（合法裁剪）。
		valid := 0
		for _, fn := range fields {
			if fn != "" && known[fn] {
				valid++
			}
		}
		if valid == 0 {
			return fmt.Errorf("--fields 未命中表 %s 的任何列（请求的 %d 个列全部无效），中止导出；请用 --ddl 查看实际列名", tm.FullName(), len(fields))
		}
		// v1.4.2 修复（审计 P1-2）：统一有序投影——数据、CSV 表头、\copy 列清单
		// 与 import_all.sh 均使用同一序列（用户给定顺序，去重并剔除未知列）。
		fields = engine.OrderedFields(tm, fields)
	}
	nWritten := 0
	if o.TextFormat {
		// v1.1.1：COPY text —— 无表头，直接逐行输出（headerPending 恒 false）
		for line := range engine.ToText(ri, o.ResolveDelimiter(), fields) {
			write(line + "\n")
			nWritten++
			if nWritten%10000 == 0 && o.Verbose {
				logx.Logf("已输出 %d 行...", nWritten)
			}
		}
	} else if o.Data {
		// v1.0.46 修复：CSV 表头不计入数据行（旧实现把表头算 1 行，导致
		// ① 报告 Rows +1；② 加密表导出 0 行时 nWritten==1，B12 密文告警永不触发）
		headerPending := o.Header
		for line := range engine.ToData(ri, o.ResolveDelimiter(), fields, o.Header) {
			write(line + "\n")
			if headerPending {
				headerPending = false
				continue
			}
			nWritten++
			if nWritten%10000 == 0 && o.Verbose {
				logx.Logf("已输出 %d 行...", nWritten)
			}
		}
	} else if o.SQL || !o.DDL {
		// v1.0.38：--batch-rows N>1 时多值 INSERT 合并输出（默认 1=逐行单条，输出不变）
		if o.BatchRows > 1 {
			var batchRows int64
			for stmt := range engine.ToSQLBatch(ri, o.CompleteInsert, fields, o.BatchRows, &batchRows) {
				write(stmt + "\n")
				nWritten++
				if nWritten%10000 == 0 && o.Verbose {
					logx.Logf("已输出 %d 条...", nWritten)
				}
			}
			// 报告行数用实际数据行数（多值合并后语句数≠行数）
			if batchRows > 0 {
				nWritten = int(batchRows)
			}
		} else {
			for stmt := range engine.ToSQL(ri, o.CompleteInsert, fields) {
				write(stmt + "\n")
				nWritten++
				if nWritten%10000 == 0 && o.Verbose {
					logx.Logf("已输出 %d 行...", nWritten)
				}
			}
		}
		// 序列同步：setval 在数据之后执行（DDL 与 SQL 分开导入时自增列仍从最大值继续）
		if o.SQL && fields == nil {
			if dbDir := resolveDbDir(o); dbDir != "" {
				_, seqSync, ddlWarn := catalog.BuildDdlStatements(dbDir, tm, pgVersion, isKB)
				if ddlWarn != "" {
					// v1.0.44 P2-4：目录缺失不再静默
					logx.Logf("警告: %s", ddlWarn)
				}
				registerCheckSkip(tm, ddlWarn)
				for _, s := range seqSync {
					write(s + "\n")
				}
			}
		}
	}
	if ri.Toast != nil && atomic.LoadInt64(&ri.Toast.KeyMissingCount) > 0 {
		return fmt.Errorf("TDE TOAST 关系密钥缺失，拒绝继续导出（主表存在外置列，缺少对应 TOAST 密钥会丢失数据）")
	}
	if err := writer.Flush(); err != nil && writeErr == nil {
		writeErr = err
	}
	if writeErr != nil {
		return fmt.Errorf("写入输出文件失败: %v", writeErr)
	}
	if err := finalizeOutput(); err != nil {
		return fmt.Errorf("写入输出文件失败: %v", err)
	}
	if err := commitDDL(); err != nil {
		return fmt.Errorf("写入 DDL 输出文件失败: %v", err)
	}
	// B12 修复：导出 0 行时探测表数据页是否疑似 TDE 密文，
	// 消除"无密钥/错密钥导出 0 行、exit=0、零告警"的静默失败
	engine.WarnIfCipherPages(ri, ps, ri.Decryptor, int64(nWritten))
	if collectDecodeWarnings {
		warnings := decodingWarnings(o.Jobs > 1)
		for _, warning := range warnings {
			logx.Logf("%s", warning)
		}
		if len(warnings) > 0 {
			integrity.AddSkip(integrity.SkipEntry{Table: tm.FullName(), Schema: tm.Schema, RelKind: tm.RelKind,
				Reason: "value_decode_degraded", Detail: strings.Join(warnings, "; ")})
		}
	}
	// v1.2.13：列头越界/非法导致部分列降级为 NULL（旧版完全静默，报告仍显示全绿）。
	truncRows := atomic.LoadInt64(&ri.TruncRows)
	if truncRows > 0 {
		colName, colIdx := "?", atomic.LoadInt32(&ri.TruncFirstCol)
		if int(colIdx) >= 0 && int(colIdx) < len(tm.Columns) {
			colName = tm.Columns[colIdx].Name
		} else if int(colIdx) >= 0 {
			colName = fmt.Sprintf("#%d", colIdx+1)
		}
		logx.Logf("警告: 表 %s 有 %d 行的列头越界/非法，该列及之后的列已降级为 NULL（首个坏列: %s）"+
			"——这些行的数据不完整，请核对源数据文件是否损坏/被截断（导出内容不可作为完整取证）",
			tm.FullName(), truncRows, colName)
	}
	// CLOG 复核 / hint 缺失自检结果
	emitClogSelfCheck(tm.FullName(), ri)
	if o.Verbose {
		logx.Logf("完成，共输出 %d 行", nWritten)
	}
	// v1.0.38 收尾：导入辅助脚本 + 报告条目
	if o.ImportScript != "none" && outPath != "" {
		if err := makeImportScript(o, tm, outPath, fileType, fields, ddlPath); err != nil {
			return err
		}
	}
	e := integrity.ExportReportEntry{
		Table: tm.FullName(), Format: fileType, Rows: int64(nWritten),
		BadBlocks: atomic.LoadInt64(&ri.BadCount), BadPages: ri.BadPagesSnapshot(),
		ToastMissing: ri.ToastMissing(), ToastCorrupt: ri.ToastCorrupt(),
		TruncRows: truncRows, // v1.2.13：列降级为 NULL 的行数（0 = 完好）
		File:      outPath, DDLFile: ddlPath, SQLName: quoteTableName(tm),
		Fields: fields, CopyColumns: fields,
		Bytes:    util.StatSize(outPath),
		Checksum: hashSum(o, hashH), DDLChecksum: ddlChecksum, ElapsedMs: util.NowMs() - startMs,
		PageSize: ps, Encoding: currentTextEncoding(),
	}
	fillEvidence(&e, tm, o, tablePath, ps, dbDir, ri)
	reportSink.add(e)
	// v1.0.53：类型解码覆盖度登记（每表一次，报告聚合为 unknown_types）
	integrity.CollectTypeCoverage(tm)
	return nil
}

func hasRelationKeyMetadata(tablePath string) bool {
	if tablePath == "" {
		return false
	}
	fi, err := os.Stat(tablePath + "_enc")
	return err == nil && fi.Mode().IsRegular()
}

// fillEvidence：为报告条目补齐完整性证据（行数/页数对照 + 表级编码覆盖）。
// 判定失败只降级为缺省，不影响导出结果。
// v1.2.20：新增 source_file / catalog_dir（事后自证读的是哪份数据）与
// bad_pages_truncated（明细封顶标记）。tablePath 是**重定位后的最终路径**，
// 不是 o.DataFile —— 位置参数被 FSM/VM 纠正或按 relfilenode 重定位时两者不同。
func fillEvidence(e *integrity.ExportReportEntry, tm *engine.TableMeta, o *config.Options, tablePath string, ps int, catalogDir string, ri *engine.RowIter) {
	if e == nil || tm == nil {
		return
	}
	e.SourceFile = tablePath
	e.CatalogDir = catalogDir
	if ri != nil {
		e.BadPagesTruncated = ri.BadPagesTruncated()
		// v1.2.20：不可读段机读记账（主表 + TOAST 合并；TOAST 段失败最终
		// 表现为 toast_missing，根因随宿主表条目留痕）。
		// v1.2.20：加密表 TOAST 解不开 → 外置列全 NULL，必须进报告并判 fail
		if ri.Toast != nil && ri.Toast.EncIndexEmpty {
			e.ToastUndecryptable = true
			e.ToastUndecryptableReason = "加密表的 TOAST 使用独立于表密钥的密钥，--enckey 无法解密；该表外置列（大字段）已导出为 NULL"
		}
		m, trunc := ri.SegErrorsSnapshot()
		if ri.Toast != nil {
			tm2, ttrunc := ri.Toast.SegErrorsSnapshot()
			if len(tm2) > 0 {
				if m == nil {
					m = map[string]string{}
				}
				for k, v := range tm2 {
					if _, ok := m[k]; !ok {
						m[k] = v
					}
				}
			}
			trunc = trunc || ttrunc
		}
		e.SegmentsUnreadable = m
		e.SegUnreadTruncated = trunc
	}
	ddlOnly := e.Format == "ddl"
	est, chk := integrity.RowsVerdict(e.Rows, tm.RelTuples, o.Limit > 0 && !o.Count, o.Deleted || o.OnlyDeleted, ddlOnly)
	e.RowsEstimate = est
	e.RowsCheck = chk
	if !ddlOnly {
		e.PagesExpected = tm.RelPages
		e.PagesActual = integrity.MainForkPages(tablePath, ps)
		e.PagesCheck = integrity.PagesVerdict(tm.RelPages, e.PagesActual)
		// v1.2.20：末段缺失零信号的唯一弱信号——末段恰好写满 1GB 段上限。
		// 正常表末段一般不满；表大小恰为 N GB 也会命中（误报），故仅在
		// --verbose 下提示，不进 verdict，且 relpages>0 时 pages_check 已覆盖。
		if o.Verbose && tm.RelPages <= 0 && e.PagesActual > 0 && integrity.LastSegExactlyFull(tablePath, ps) {
			logx.Logf("提示: %s 末段恰好写满 1GB 段上限，且该表无 relpages 统计——不能排除末尾段缺失（正常表末段一般不满 1GB），建议核对 catalog relpages 或文件字节数", tablePath)
		}
	}
	e.EncOverride = tm.EncOverride
}

// hashSum：checksum 十六进制串（未启用返回 ""）
func hashSum(o *config.Options, h hash.Hash) string {
	if h == nil {
		return ""
	}
	return o.Checksum + ":" + hex.EncodeToString(h.Sum(nil))
}

// newHash：按 --checksum 配置新建哈希器（未启用/未知算法返回 nil）
func newHash(o *config.Options) hash.Hash {
	switch o.Checksum {
	case "crc32":
		return crc32.NewIEEE()
	case "md5":
		return md5.New()
	}
	return nil
}

// registerCheckSkip（v1.4.0 六审 N3）：CHECK 约束反解失败时登记 integrity 跳过项，
// verdict 据此 warn——与分区边界降级同一披露口径，杜绝"表级校验静默消失"。
// 识别串与 catalog.go 的专项告警文案耦合（追加式 warn，非 collectWarn 首条）。
func registerCheckSkip(tm *engine.TableMeta, ddlWarn string) {
	if ddlWarn == "" {
		return
	}
	if strings.Contains(ddlWarn, "CHECK 约束") {
		integrity.AddSkip(integrity.SkipEntry{
			Table:   tm.FullName(),
			Schema:  tm.Schema,
			RelKind: tm.RelKind,
			Reason:  "check_constraint_undecoded",
			Detail:  ddlWarn,
		})
	}
	if strings.Contains(ddlWarn, "外键约束未导出") {
		integrity.AddSkip(integrity.SkipEntry{Table: tm.FullName(), Schema: tm.Schema, RelKind: tm.RelKind,
			Reason: "foreign_key_unresolved", Detail: ddlWarn})
	}
	if strings.Contains(ddlWarn, "系统目录缺失/不可读") ||
		strings.Contains(ddlWarn, "属性不可用") || strings.Contains(ddlWarn, "完整属性不可用") {
		integrity.AddSkip(integrity.SkipEntry{
			Table:   tm.FullName(),
			Schema:  tm.Schema,
			RelKind: tm.RelKind,
			Reason:  "sys_catalog_io_error",
			Detail:  ddlWarn,
		})
	}
}

func decodingWarnings(snapshot bool) []string {
	var out []string
	if snapshot {
		for _, warning := range []string{datatype.DefaultHitSnapshot(), datatype.CharHighByteSnapshot(),
			datatype.TypeChainUnresolvedSnapshot(), datatype.ShortDatumSnapshot(), charset.SingleByteUndefSnapshot(), charset.MultiByteInvalidSnapshot()} {
			if warning != "" {
				out = append(out, warning)
			}
		}
		return out
	}
	for _, warning := range []string{datatype.DefaultHitSummary(), datatype.CharHighByteSummary(),
		datatype.TypeChainUnresolvedSummary(), datatype.ShortDatumSummary(), charset.SingleByteUndefSummary(), charset.MultiByteInvalidSummary()} {
		if warning != "" {
			out = append(out, warning)
		}
	}
	return out
}
