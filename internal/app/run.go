// pg2sql Go 版：离线解析 PostgreSQL/KingbaseES 堆文件 → DDL/INSERT/CSV + deleted 审计
// 对应 Python 版 main.py（v1.29），CLI 与输出行为逐条对齐
// Author: raysuen
package app

import (
	"fmt"
	"os"
	"path/filepath"
	"pg2sql/internal/catalog"
	"pg2sql/internal/charset"
	"pg2sql/internal/cli"
	"pg2sql/internal/config"
	"pg2sql/internal/datatype"
	"pg2sql/internal/ddl"
	"pg2sql/internal/engine"
	"pg2sql/internal/integrity"
	"pg2sql/internal/logx"
	"strconv"
	"strings"
)

// init：包级依赖注入（v1.0.57 目录重构）——datatype 通过回调获取目录扫描能力，
// 避免 datatype ↔ catalog/engine 循环依赖。TDE/免费版共用。
func init() {
	datatype.DynamicScanner = catalog.ScanDynamic
	datatype.PostScanHook = func(dbDir string, version int, isKB bool) {
		ddl.SetDomainChecks(ddl.BuildDomainChecks(dbDir, version, isKB))
	}
}

// runPostExportSteps：表导出后的 Schema DDL / 大对象 / 角色 DDL 后置步骤。
// v1.0.59 修复（P1-4）：收口为唯一实现，批量、多表、单表、分区展开各路径
// 共用——旧实现分区父表两条提前 return 分支漏掉 writeReport 且跳过这三步。
// v1.4.2 修复（审计 P2）：失败返回给调用方并登记失败条目，不再在辅助导出
// 内部直接 ErrorExit，确保 --report 开启时本次失败也能落盘。
func runPostExportSteps(o *config.Options) error {
	steps := []struct {
		table   string
		enabled bool
		run     func() error
	}{
		{"pg_catalog.schema_objects", o.FullSchema, func() error { _, err := exportSchemaObjects(o); return err }},
		{"pg_catalog.large_objects", o.LargeObjects, func() error { _, err := exportLargeObjects(o); return err }},
		{"pg_catalog.pg_authid", o.Roles, func() error { _, err := exportRoles(o); return err }},
	}
	for _, step := range steps {
		if !step.enabled {
			continue
		}
		if err := step.run(); err != nil {
			reportSink.add(integrity.ExportReportEntry{
				Table: step.table, Format: "error", Error: err.Error(),
			})
			return err
		}
	}
	return nil
}

// runPostExportStepsAndReportOnError：辅助导出失败时先写本次 fail 报告再退出。
// 成功路径仍由主流程统一 writeReport，避免重复写入。
func runPostExportStepsAndReportOnError(o *config.Options) error {
	if err := runPostExportSteps(o); err != nil {
		writeReport(o)
		return err
	}
	return nil
}

// ---------- 主流程 ----------
func resetRunState() {
	charset.SetTextEncoding("")
	reportSink.reset()
	resetExportPathRegistry()
	batchExportActive = false
	integrity.ResetSkip()
	integrity.ResetTypeCoverage()
	resetCLOGCache()
	engine.TakeSysScanErrors()
	verdictFailed.Store(false)
}

func recordRunFailure(o *config.Options, err error) {
	if err != nil {
		reportSink.add(integrity.ExportReportEntry{Table: "pg_catalog.export", Format: "error", Error: err.Error()})
	}
	writeReport(o)
}

func exitRunFailure(o *config.Options, err error) {
	recordRunFailure(o, err)
	logx.ErrorExit(err.Error())
}

func exportMeta(o *config.Options, dbDir string, pageSize int) error {
	outPath := o.Output
	if outPath != "" {
		// v1.4.3（四审 P2）：-o 目录（已存在或以 / 结尾）与数据导出语义一致——
		// 写入 <dir>/meta.json，而不是把目录当文件 open 直接 EISDIR。
		dirMode := strings.HasSuffix(outPath, "/")
		if fi, err := os.Stat(outPath); err == nil && fi.IsDir() {
			dirMode = true
		}
		if dirMode {
			if err := os.MkdirAll(outPath, 0o755); err != nil {
				return fmt.Errorf("创建输出目录失败: %w", err)
			}
			outPath = filepath.Join(outPath, "meta.json")
		}
		// v1.4.3（三审 A5）：补集群根与 catalog-json，防止 -o 指向
		// <cluster>/global/pg_control 等源文件时被 meta.json 覆盖。
		if err := guardOutputAgainstSource(outPath, o.DataFile, o.Datadir, dbDir, o.CatalogJSON, resolveClusterRoot(o)); err != nil {
			return err
		}
	}
	data, err := catalog.BuildMetaJSON(dbDir, pageSize)
	if err != nil {
		return err
	}
	if outPath == "" {
		fmt.Println(string(data))
		return nil
	}
	return writeFileAtomic(outPath, data, 0o644)
}

func findTableByDataFile(tables map[string]*engine.TableMeta, path string) *engine.TableMeta {
	base := filepath.Base(path)
	for _, tm := range tables {
		if tm != nil && tm.RelFileNode != 0 && strconv.FormatUint(uint64(tm.RelFileNode), 10) == base {
			return tm
		}
	}
	return nil
}

func resolveSingleTargetTable(tables map[string]*engine.TableMeta, dataFile, tableName string) (*engine.TableMeta, error) {
	if tableName != "" {
		tm := findTableByName(tables, tableName)
		if tm == nil {
			return nil, fmt.Errorf("显式 --table-name %q 未匹配到表 (可用: %s)", tableName, listTableNames(tables))
		}
		return tm, nil
	}
	if tm := findTableByDataFile(tables, dataFile); tm != nil {
		return tm, nil
	}
	if len(tables) == 1 {
		for _, tm := range tables {
			// v1.4.3（三审 A1）：唯一表兜底前校验身份。文件名是数字（可带段号
			// 后缀 12345.1）而该表 relfilenode 明确不匹配时，说明目录扫描不完整
			// 或文件不属于该表；用错表元数据会列错位/静默导出垃圾，必须 fail closed。
			main := strings.SplitN(filepath.Base(dataFile), ".", 2)[0]
			if cli.IsNumericStr(main) && tm != nil && tm.RelFileNode != 0 &&
				strconv.FormatUint(uint64(tm.RelFileNode), 10) != main {
				return nil, fmt.Errorf("数据文件 %s 的 relfilenode %s 与目录中唯一表 %s (relfilenode=%d) 不符，拒绝用错表元数据导出；请用 --table-name 显式指定，或提供 --datadir/--dboid 做完整目录扫描",
					dataFile, main, tm.FullName(), tm.RelFileNode)
			}
			return tm, nil
		}
	}
	return nil, nil
}

func run(args []string) {
	o := cli.ParseArgs(args)
	resetRunState()

	// B9 修复：--tz 显式指定 mysql 实例时区（优先于 conf 推导）
	// v1.1.1（B17）：IANA 名（Asia/Shanghai 等）加载完整时区规则，数值偏移走固定偏移
	if o.MysqlTZ != "" {
		if !datatype.SetMysqlTZByName(o.MysqlTZ) {
			logx.ErrorExit("--tz 无法解析（支持 ±HH:MM/±HHMM/±HH 或 IANA 时区名，如 Asia/Shanghai、+09:00、UTC）: " + o.MysqlTZ)
		}
	}

	// v1.0.40：--full-schema 必须搭配 --ddl
	if o.FullSchema && !o.DDL {
		logx.ErrorExit("--full-schema 需要 --ddl（生成 DDL 模式）")
	}

	// v1.0.42：--deleted 与 --only-deleted 语义互斥
	if o.Deleted && o.OnlyDeleted {
		logx.ErrorExit("--deleted 与 --only-deleted 不能同时使用（语义互斥，请二选一）")
	}
	// v1.0.60 修复（P2-12）：--page-size 只接受 PG 合法页大小。
	// 旧行为：负值进入读取路径 → make([]byte, 负数) panic；非标准值（如 1234）
	// 让所有页读取 < PageSize 判断恒真 → 静默 0 行且 verdict=ok。
	if o.PageSize != 0 {
		switch o.PageSize {
		case 1024, 2048, 4096, 8192, 16384, 32768:
		default:
			logx.ErrorExit("--page-size 非法: " + strconv.Itoa(o.PageSize) + "（PG 合法范围 1024/2048/4096/8192/16384/32768，金仓为 8192/16384/32768；留空为自动探测）")
		}
	}
	// v1.0.42：--batch-rows 仅 SQL 模式生效，非 SQL 模式给出提示
	if o.BatchRows > 1 && (o.Data || (o.DDL && !o.SQL)) {
		logx.Logf("提示: --batch-rows 仅 SQL 模式生效，当前模式已忽略该参数")
	}

	// 编码处理
	if o.Encoding != "" && o.Encoding != "auto" {
		charset.SetTextEncoding(normalizeEncoding(o.Encoding))
	}

	// ---- 列表类操作 ----
	if o.ListDB {
		listDatabases(o)
		return
	}
	if o.ListTablesDB {
		listTablesInDB(o, false)
		return
	}
	if o.ListTablesAll {
		listTablesInDB(o, true)
		return
	}
	if o.ExportMeta {
		dbDir := resolveDbDir(o)
		if dbDir == "" {
			logx.ErrorExit("--export-meta 需要数据库目录 (位置参数或 --datadir+--db-oid)")
		}
		ps := o.PageSize
		if err := exportMeta(o, dbDir, ps); err != nil {
			logx.ErrorExit("导出 meta 失败: " + err.Error())
		}
		logx.Logf("元数据已导出到: %s", o.Output)
		return
	}

	if o.DataFile == "" && o.Datadir == "" {
		logx.ErrorExit("需要指定数据文件路径 (或使用 --list-db / --export-meta / --list-tables-db / --list-tables-all)")
	}
	if err := preflightAuxiliaryOutputs(o); err != nil {
		exitRunFailure(o, err)
	}

	// ---- 批量导出模式（--tables 用户表 / --all-tables 全部表 / --schema 指定模式）----
	// --schema NAME 独立使用等价于 --tables --schema NAME（批量导出该模式下的用户表）
	// v1.0.56 修复（P3-G10）：本分支先于 --table-name 解析执行，与 --table-name
	// 同用时后者被静默忽略（导出全模式表但报告仍记录指定表名）。互斥参数显式报错。
	if o.TableName != "" && (o.Tables || o.AllTables || o.Schema != "") {
		logx.ErrorExit("--table-name 与 --tables/--all-tables/--schema 互斥，不能同时指定")
	}
	if o.Tables || o.AllTables || o.Schema != "" {
		// v1.0.60 修复（P1-6）：批量模式 + 单文件位置参数 → exportOneTable 会把
		// 同一个数据文件套用到所有表（按各表布局重复解释同一份字节），静默产出错行。
		// 单文件只可能承载一张表的数据，多表任务直接硬报错并给出正确用法。
		if singleFileArg(o) {
			logx.ErrorExit("--tables/--all-tables/--schema 批量模式不支持单文件位置参数（一个数据文件只属于一张表）；请指定数据库目录、或 --datadir+--db-oid 后重试")
		}
		var taskOrder []string
		if err := runAllTablesInternal(o, &taskOrder); err != nil {
			// 预检失败时不得通过报告逻辑创建非法输出目录或写出无错误原因的空报告。
			if o.ReportPath != "" {
				reportSink.add(integrity.ExportReportEntry{Table: "pg_catalog.batch", Error: err.Error()})
				writeReport(o)
			} else if fi, statErr := os.Stat(o.Output); statErr == nil && fi.IsDir() {
				reportSink.add(integrity.ExportReportEntry{Table: "pg_catalog.batch", Error: err.Error()})
				writeReport(o)
			}
			logx.ErrorExit(err.Error())
		}
		// v1.0.40：批量模式后的 Schema DDL / 大对象（独立于表导出，可同时指定）
		if err := runPostExportStepsAndReportOnError(o); err != nil {
			logx.ErrorExit(err.Error())
		}
		if o.ImportScript != "none" {
			if err := makeImportAllScript(o.Output, reportSink.snapshot(), o.Header, o.ResolveDelimiter(), taskOrder); err != nil {
				reportSink.add(integrity.ExportReportEntry{Table: "pg_catalog.import_script", Format: "error", File: filepath.Join(o.Output, "import_all.sh"), Error: err.Error()})
				writeReport(o)
				logx.ErrorExit(err.Error())
			}
		}
		writeReport(o)
		return
	}

	// ---- v1.0.40：仅 Schema DDL / 仅大对象导出（--full-schema / --large-objects，无表名/批量标志时独立运行）----
	// v1.0.46 修复：位置参数为【数据库目录】时也应走此分支。旧判断用 `o.DataFile == ""` 区分
	// 单文件模式，但目录同样是写给 DataFile 的 → `pg2sql <dbdir> --ddl --full-schema -o x.ddl`
	// （README 示例写法）会落到"定位目标表"分支报 "未找到目标表，请用 --table-name 指定"。
	if o.TableName == "" && !singleFileArg(o) && !o.Tables && !o.AllTables && o.Schema == "" {
		// v1.4.1：--full-schema/--large-objects/--roles 可同时指定。旧实现三个 if
		// 各自 return，只执行第一个、其余静默丢弃（exit 0）。改为与表导出后的
		// runPostExportSteps 同口径：三项顺序全部执行，仅写一次报告。
		if o.FullSchema || o.LargeObjects || o.Roles {
			if err := runPostExportStepsAndReportOnError(o); err != nil {
				logx.ErrorExit(err.Error())
			}
			writeReport(o)
			return
		}
	}

	// ---- 解析元数据 ----
	var tables map[string]*engine.TableMeta
	var dbDir string
	if o.CatalogJSON != "" {
		// v1.2.20（A4）：此前丢弃 err，文件不可读与 JSON 语法错都只落到下面那句
		// "未能解析表结构"，真实原因（路径不存在 / 权限 / 第几行 JSON 错）全部丢失。
		// 另注：首个返回值（库名/目录）仍不使用——该模式本就没有库编码基线可用。
		_, t, err := catalog.LoadMetaJSON(o.CatalogJSON)
		if err != nil {
			exitRunFailure(o, fmt.Errorf("解析 --catalog-json 失败: %w", err))
		}
		tables = t
	} else {
		dbDir = resolveDbDir(o)
		if dbDir == "" {
			logx.ErrorExit("自动发现需要数据库目录 (位置参数目录或 --datadir+--db-oid)")
		}
		ps := o.PageSize
		_, tableList := catalog.AutoDiscoverAllTables(dbDir, ps)
		tables = map[string]*engine.TableMeta{}
		for _, t := range tableList {
			tables[tableMetaKey(t)] = t
		}
		// 方案 C：目录动态类型解码器（v1.0.16）
		ver := catalog.DetectPgVersion(dbDir)
		if ver == 0 {
			ver = 12
		}
		kb := catalog.IsKingbaseDatadir(dbDir)
		if n := datatype.InitDynamicDecodersOnce(dbDir, ver, kb); o.Verbose {
			if n >= 0 {
				logx.Logf("动态类型映射: %d 个 (目录 1247)", n)
			}
		}
	}
	if tables == nil || len(tables) == 0 {
		exitRunFailure(o, fmt.Errorf("未能解析表结构"))
	}
	// 自动编码探测（需要数据根目录：global/1262 在数据根下）
	applyAutoEncoding(o, dbDir)
	o.EncBase = currentTextEncoding()

	// ---- 定位目标表 ----
	// --table-name 支持逗号分隔多表 + 双引号包裹（多表走批量导出，需 -o 目录 + --sql/--data）
	names, err := splitTableNameSpecs(o.TableName)
	if err != nil {
		exitRunFailure(o, err)
	}
	if len(names) > 1 {
		// v1.0.60 修复（P1-6）：--table-name a,b + 单文件位置参数 → b 的文件名下
		// 装的是 a 的行、按 b 的布局解释，静默产出错行。单文件只服务单表任务。
		if singleFileArg(o) {
			logx.ErrorExit("多表 --table-name 不支持单文件位置参数（一个数据文件只属于一张表）；请指定数据库目录、或 --datadir+--db-oid 后重试")
		}
		if err := runNamedTables(o, names, tables); err != nil {
			// v1.0.64 修复（E-9）：失败路径也先写报告（保留部分结果）——
			// B-13 只补了批量分支，--table-name a,b 失败此前连 exports[].error 都没有
			writeReport(o)
			logx.ErrorExit(err.Error())
		}
		// v1.0.40：多表模式后的 Schema DDL / 大对象 / 角色 DDL
		if err := runPostExportStepsAndReportOnError(o); err != nil {
			logx.ErrorExit(err.Error())
		}
		writeReport(o)
		return
	}
	// 单表：优先用解析后的表名（去引号/trim）；未传 --table-name 时保持原兜底链
	target := o.TableName
	if len(names) == 1 {
		target = names[0]
	}
	tm, err := resolveSingleTargetTable(tables, o.DataFile, target)
	if err != nil {
		exitRunFailure(o, err)
	}
	if tm == nil {
		msg := "未找到目标表，请用 --table-name 指定 (可用: " + listTableNames(tables) + ")。提示: 若数据库实例在线且最近写入未 CHECKPOINT，磁盘 sys_class 可能与数据文件 relfilenode 不一致，建议先 CHECKPOINT、指定 --table-name，或使用 --tables/--all-tables/--schema 批量导出"
		// 目标文件存在但未解析到表：可能是 pg_attribute 损坏导致该表属性读取失败
		base := filepath.Base(o.DataFile)
		if _, err := os.Stat(o.DataFile); err == nil && cli.IsNumericStr(base) {
			msg += "。注意: 目标文件存在但未在解析结果中，其表属性可能因 pg_attribute 读取失败(文件损坏/未落盘)而缺失"
		}
		exitRunFailure(o, fmt.Errorf("%s", msg))
	}
	if o.Verbose {
		ncol := 0
		for _, c := range tm.Columns {
			if !c.Dropped {
				ncol++
			}
		}
		logx.Logf("自动发现表结构: %s (%d 列)", tm.FullName(), ncol)
	}

	// ---- v1.0.36: 分区父表自动展开为叶子子分区 ----
	// 单表模式指定声明式分区父表（relkind='p'）时，递归展开其全部叶子子分区（relkind='r'）：
	// 单个叶子保持单表语义（不强制 -o 目录）；多个叶子走批量导出（需 -o 目录 + --sql/--data）。
	// 空分区父表（无子分区）保持原行为（导出 0 行），verbose 下提示。
	// v1.0.52：纯 --ddl 模式不展开——直接输出父表 DDL（含 PARTITION BY），
	// 展开.只能拿到子表 PARTITION OF 而丢失父表定义。
	// v1.0.54 修复 C1：单表导出分区父表时，父表 DDL 必须一并输出。
	// 旧实现只把叶子子分区交给导出流程，子表 DDL 又是 PARTITION OF 挂靠语句，
	// 回灌时必然报 relation "schema.parent" does not exist（数据全丢）。
	// 现在与批量模式统一：多叶子走 runNamedTables（其内部对分区父表在 --ddl 时
	// 以 DDL-only 纳入任务集），单叶子在 exportOneTable 内前置父表 DDL。
	var parentsForDDL []*engine.TableMeta
	if tm.RelKind == "p" && len(tm.ChildOIDs) > 0 && (o.SQL || o.Data || o.Count || o.OnlyDeleted || o.Deleted || o.DDL) {
		parent := tm
		leaves, err := expandParentToLeaves(tables, tm)
		if err != nil {
			recordFailure(tm, err)
			writeReport(o)
			logx.ErrorExit(err.Error())
		}
		// v1.2.16 修复（回归报告附注）：纯 --ddl 模式同样必须展开子分区。
		// v1.0.52 当年"纯 DDL 不展开"的理由是展开后只有子表 PARTITION OF、
		// 丢了父表定义；该问题在 v1.0.54 已修（父表 DDL 前置输出），理由不再成立。
		// 现状：`--table-name <分区父表> --ddl` 只输出一个空壳父表（PARTITION BY
		// 但没有任何分区），回灌后数据无处可去，且日志误报"无子分区"。
		// 多叶子时需 -o 目录（每表一个 .ddl）；无 -o 时顺序写 stdout。
		if o.DDL && !o.SQL && !o.Data && !o.Count && !o.Deleted && !o.OnlyDeleted && len(leaves) > 0 {
			if err := exportPartitionTreeDDL(o, tables, parent, leaves); err != nil {
				// v1.4.1：中途失败也先落盘报告，保留已成功导出的分区结果（与批量/
				// 多表失败路径一致），避免 exports[] 记录整体丢失。
				writeReport(o)
				logx.ErrorExit(err.Error())
			}
			if err := runPostExportStepsAndReportOnError(o); err != nil {
				logx.ErrorExit(err.Error())
			}
			writeReport(o)
			return
		}
		if err := singleFilePartitionGuard(o, parent, leaves); err != nil {
			recordFailure(parent, err)
			writeReport(o)
			logx.ErrorExit(err.Error())
		}
		if len(leaves) == 1 {
			tm = leaves[0]
			if o.DDL {
				// v1.4.1：多级分区（年→月→日）且仅 1 个叶子时，叶子 DDL 的
				// PARTITION OF 指向【直接父表】而非根。必须按深度补齐 root..直接父
				// 的整条祖先链，否则中间层父表 DDL 缺失，空库回灌必报 does not exist。
				parentsForDDL = partitionAncestorChain(buildOIDIndex(tables), parent, leaves[0])
			}
		} else if len(leaves) > 1 {
			// v1.0.56 修复（P2-G4）：--count/--deleted/--only-deleted 属数据类
			// 模式，命中上方展开分支，但 runNamedTables 硬性要求 --sql/--data，
			// 导致"分区父表 + 纯 --count"多叶子时必然 errorExit（单叶子正常）。
			// 纯 --count 只统计行数、不写批量文件，改为逐叶子调用 exportOneTable
			// 统计（无 -o 时逐叶输出到 stdout，有 -o 时按 schema.table.sql 落盘）。
			// v1.2.30：--count 与审计旗标组合不支持多叶子展开（逐叶合计行无法
			// 携带活/死拆分），此前会落到 runNamedTables 报"必须指定 --sql/--data"，
			// 与用户意图无关，改为明确提示。
			if o.Count && (o.Deleted || o.OnlyDeleted) {
				logx.ErrorExit(fmt.Sprintf("--count 与 --deleted/--only-deleted 组合暂不支持多叶子分区父表 %s（合计行无法携带活/死拆分）：请改用 --sql --deleted 导出删除行，或逐个叶子分区执行 --count --deleted", tm.FullName()))
			}
			if o.Count && !o.SQL && !o.Data && !o.DDL && !o.Deleted && !o.OnlyDeleted {
				// v1.4.3（三审 A3）：多叶子共用 -o 单文件（完整路径或无扩展名前缀）
				// 时，逐叶导出各自建临时文件再 rename，后叶覆盖前叶、各叶均报成功。
				// 批量模式经 dedupAndCheckTasks 预检，此前这条逐叶分支漏检。
				if err := validateTaskOutputs(o, leaves); err != nil {
					recordFailure(parent, err)
					writeReport(o)
					logx.ErrorExit(err.Error())
				}
				// v1.2.13：逐叶统计时每行标注表名，并在末尾给出合计——
				// 旧版只输出 N 行 "-- 总行数: x"，用户既不知道归属，也拿不到父表总数。
				o.CountTableLabels = true
				before := len(reportSink.snapshot())
				for _, l := range leaves {
					// v1.2.11 修复（BUG-2a）：此处原为裸 exportOneTable，是全代码库
					// 唯一没有 panic 隔离的导出调用点（其余走 safeExportOneTable）。
					// 坏页/畸形 varlena 触发的解码 panic 会直接终止整个进程，
					// 既无表名定位也无已完成分区的结果说明；分区表又恰恰是最容易
					// 出现半损坏文件的场景。改走 safeExportOneTable 与其它路径一致。
					if err := safeExportOneTable(o, l, nil, true); err != nil {
						// v1.4.2：逐叶失败同样先写报告，保留已完成分区的计数结果。
						recordFailure(l, err)
						writeReport(o)
						logx.ErrorExit(err.Error())
					}
				}
				var sum int64
				for _, e := range reportSink.snapshot()[before:] {
					if e.Format == "count" {
						sum += e.Rows
					}
				}
				// 合计行保留 "-- 总行数: " 前缀（父表信息放在括号里），使既有的
				// `grep '总行数: *[0-9]*'` 解析脚本在分区父表下依然拿到正确总数。
				fmt.Printf("-- 总行数: %d（父表 %s，%d 个分区）\n", sum, parent.FullName(), len(leaves))
				// v1.0.59 修复（P1-4）：此分支原先直接 return，漏 writeReport
				if err := runPostExportStepsAndReportOnError(o); err != nil {
					logx.ErrorExit(err.Error())
				}
				writeReport(o)
				return
			}
			names := make([]string, 0, len(leaves))
			for _, l := range leaves {
				names = append(names, l.FullName())
			}
			logx.Logf("分区父表 %s 展开为 %d 个子分区: %s", tm.FullName(), len(leaves), strings.Join(names, ", "))
			// 只传父表名：runNamedTables 内部会展开叶子，并在 --ddl 时把父表
			// 以 DDL-only 纳入任务集（与批量模式同一条路径，避免重复导出）。
			if err := runNamedTables(o, []string{parent.FullName()}, tables); err != nil {
				// v1.4.2：分区展开转批量导出时同样保留部分结果并写 fail 报告。
				writeReport(o)
				logx.ErrorExit(err.Error())
			}
			// v1.0.59 修复（P1-4）：此分支原先直接 return，漏 writeReport
			// 且跳过 Schema DDL / 大对象 / 角色 DDL
			if err := runPostExportStepsAndReportOnError(o); err != nil {
				logx.ErrorExit(err.Error())
			}
			writeReport(o)
			return
		}
	} else if tm.RelKind == "p" && o.Verbose {
		// v1.2.16：区分"真无子分区"与"有子分区但当前模式未请求展开"——
		// 旧实现一律报"无子分区"，与 catalog 里实际存在的子表矛盾，误导排查。
		if len(tm.ChildOIDs) == 0 {
			logx.Logf("分区父表 %s 无子分区，无独立数据文件，导出 0 行", tm.FullName())
		} else {
			logx.Logf("分区父表 %s 有 %d 个子分区，但当前模式未请求 DDL/数据/行数，未展开",
				tm.FullName(), len(tm.ChildOIDs))
		}
	}

	if err := safeExportOneTable(o, tm, parentsForDDL, true); err != nil {
		recordFailure(tm, err)
		writeReport(o)
		logx.ErrorExit(err.Error())
	}
	// v1.0.40：单表模式后的 Schema DDL / 大对象 / 角色 DDL
	if err := runPostExportStepsAndReportOnError(o); err != nil {
		logx.ErrorExit(err.Error())
	}
	writeReport(o)
}

// exportPartitionTreeDDL：纯 --ddl 模式下输出整棵分区树的 DDL（v1.2.16）。
//
// 顺序必须是「父表按分区深度升序 → 叶子」，否则叶子 DDL 的
// PARTITION OF <父表> 在回灌时会找不到父表（与 runNamedTables 同一约束）。
// 输出目标：
//   - 未指定 -o：按上述顺序写 stdout；
//   - -o 为目录（存在且是目录，或以 / 结尾）：每表一个 <schema>.<table>.ddl；
//   - -o 为文件且树内多于一张表：拒绝执行（否则后一张覆盖前一张，静默丢 DDL）。
func exportPartitionTreeDDL(o *config.Options, tables map[string]*engine.TableMeta,
	parent *engine.TableMeta, leaves []*engine.TableMeta) error {
	var parents []*engine.TableMeta
	seen := map[uint32]bool{}
	// v1.2.20（冗余清理）：oidMeta 线性扫全表 map 的 O(n) 查找改为预建 OID 索引
	oidMap := buildOIDIndex(tables)
	var walk func(x *engine.TableMeta)
	walk = func(x *engine.TableMeta) {
		if x == nil || seen[x.OID] || x.RelKind != "p" {
			return
		}
		seen[x.OID] = true
		parents = append(parents, x) // 先父后子 = 深度升序
		for _, cid := range x.ChildOIDs {
			walk(oidMap[cid])
		}
	}
	walk(parent)
	tasks := append(parents, leaves...)
	if len(tasks) > 1 && isFileOutput(o.Output) {
		return fmt.Errorf("分区父表 %s 含 %d 个子分区，纯 DDL 模式需 -o 指定目录（或用 --ddl --sql 走批量导出）",
			parent.FullName(), len(leaves))
	}
	if o.Verbose {
		logx.Logf("分区父表 %s 展开为 %d 个子分区（纯 DDL 模式）", parent.FullName(), len(leaves))
	}
	for _, t := range tasks {
		if err := safeExportOneTable(o, t, nil, true); err != nil {
			recordFailure(t, err)
			return err
		}
	}
	return nil
}

// buildOIDIndex：按 OID 预建表元数据索引（v1.2.20 从三处内联重复抽出一）。
func buildOIDIndex(tables map[string]*engine.TableMeta) map[uint32]*engine.TableMeta {
	oidMap := map[uint32]*engine.TableMeta{}
	for _, t := range tables {
		if t != nil && t.OID != 0 {
			oidMap[t.OID] = t
		}
	}
	return oidMap
}

// partitionLeaves：在给定 OID 索引下递归收集 root 的全部叶子子分区（relkind='r'）。
// 支持多级分区；root 非"有子分区的父表"返回 nil。
// v1.2.20（冗余清理）：run.go expandParentToLeaves 与 batch.go expandLeaf 两份
// 相同的递归合一；oidMap 由调用方持有（batch 多表循环复用一份索引）。
func partitionLeaves(oidMap map[uint32]*engine.TableMeta, root *engine.TableMeta) ([]*engine.TableMeta, error) {
	if root == nil || root.RelKind != "p" || len(root.ChildOIDs) == 0 {
		return nil, nil
	}
	var leaves []*engine.TableMeta
	onPath := map[uint32]bool{}
	visited := map[uint32]bool{}
	var rec func(t *engine.TableMeta) error
	rec = func(t *engine.TableMeta) error {
		if t == nil {
			return fmt.Errorf("分区子表元数据缺失，拒绝导出不完整的分区树")
		}
		if onPath[t.OID] {
			return fmt.Errorf("分区树存在环：%s（OID %d）在同一递归路径重复出现，拒绝导出", t.FullName(), t.OID)
		}
		if visited[t.OID] {
			return nil
		}
		onPath[t.OID] = true
		defer delete(onPath, t.OID)
		if len(t.ChildOIDs) == 0 {
			if t.RelKind == "r" {
				leaves = append(leaves, t)
			}
			visited[t.OID] = true
			return nil
		}
		if t.RelKind != "p" {
			return fmt.Errorf("分区父表 %s 的子表 %s 类型异常 (relkind=%q)，拒绝继续导出", root.FullName(), t.FullName(), t.RelKind)
		}
		for _, cid := range t.ChildOIDs {
			child := oidMap[cid]
			if child == nil {
				return fmt.Errorf("分区父表 %s 引用子表 OID %d，但目录中缺少该子表元数据，拒绝导出不完整的分区树", t.FullName(), cid)
			}
			if err := rec(child); err != nil {
				return err
			}
		}
		visited[t.OID] = true
		return nil
	}
	if err := rec(root); err != nil {
		return nil, err
	}
	return leaves, nil
}

// partitionAncestorChain：返回从 root 到 leaf 路径上的全部分区父表（RelKind='p'），
// 按分区深度升序（root 在最前），不含 leaf 自身。单叶子展开 + --ddl 时用于补齐
// 中间层父表 DDL——叶子 DDL 是 PARTITION OF <直接父表>，任一祖先缺失都会让回灌
// 在建叶子时找不到父表。找不到路径返回 nil。
func partitionAncestorChain(oidMap map[uint32]*engine.TableMeta, root, leaf *engine.TableMeta) []*engine.TableMeta {
	if root == nil || leaf == nil || root.RelKind != "p" {
		return nil
	}
	var path []*engine.TableMeta
	var dfs func(x *engine.TableMeta, seen map[uint32]bool) bool
	dfs = func(x *engine.TableMeta, seen map[uint32]bool) bool {
		if x == nil || seen[x.OID] {
			return false
		}
		if x.OID == leaf.OID {
			return true
		}
		seen[x.OID] = true
		isParent := x.RelKind == "p"
		if isParent {
			path = append(path, x)
		}
		for _, cid := range x.ChildOIDs {
			if dfs(oidMap[cid], seen) {
				return true
			}
		}
		if isParent {
			path = path[:len(path)-1]
		}
		return false
	}
	if !dfs(root, map[uint32]bool{}) {
		return nil
	}
	return path
}

// isFileOutput：-o 是否被解析成"单个文件"。
//
// v1.2.18 修复（P3）：旧实现用 `filepath.Ext(output) != ""` 判文件，而
// resolveOutputPath（paths.go）对"不存在且无扩展名"的路径按 `前缀.ext` 单文件处理。
// 两者判定相反 → `--table-name <分区父表> --ddl -o /tmp/out`（多叶子）不触发拒绝，
// 三张表全写 /tmp/out.ddl，后一张静默覆盖前一张，最终只剩最后一张 DDL，
// 回灌时其余子分区不存在、数据无处可去，而产物文件存在、大小正常、退出码 0。
//
// 现改为与 resolveOutputPath 严格对齐：除"空串 / 以 / 结尾 / 已是目录"三种之外
// 一律视为文件（无扩展名也会被补成 <path>.ddl，所以它同样是单文件目标）。
func isFileOutput(output string) bool {
	if output == "" || strings.HasSuffix(output, "/") {
		return false
	}
	if fi, err := os.Stat(output); err == nil && fi.IsDir() {
		return false
	}
	return true
}

// expandParentToLeaves 递归展开分区父表（relkind='p'）的全部叶子子分区（relkind='r'）。
// 支持多级分区（子分区再分区）；非父表 / 无子分区返回 nil。
// v1.2.20（冗余清理）：递归体抽到 partitionLeaves，与 batch.go 共用。
func expandParentToLeaves(tables map[string]*engine.TableMeta, tm *engine.TableMeta) ([]*engine.TableMeta, error) {
	if tm == nil || tm.RelKind != "p" || len(tm.ChildOIDs) == 0 {
		return nil, nil
	}
	return partitionLeaves(buildOIDIndex(tables), tm)
}

// singleFilePartitionGuard：位置参数是单文件时，分区父表只能展开为单个叶子。
// 多个叶子共用同一个位置参数文件会让每张叶子都按该文件解析，导出重复/错行数据。
func singleFilePartitionGuard(o *config.Options, parent *engine.TableMeta, leaves []*engine.TableMeta) error {
	if o == nil || parent == nil || len(leaves) <= 1 || !singleFileArg(o) {
		return nil
	}
	return fmt.Errorf("位置参数是单文件 (%s)，但分区父表 %s 展开出 %d 个叶子分区：单文件不能同时作为多个分区表的数据源；请改用数据库目录（位置参数指向 datadir/base/<dboid>，或用 --datadir），或 --table-name 直接指定单个叶子分区", o.DataFile, parent.FullName(), len(leaves))
}

// Run：cmd/pg2sql 的唯一入口——解析参数并执行，返回进程退出码。
// 具体失败路径统一走 logx.ErrorExit（内部 os.Exit(1)）；正常返回时若
// --report 判定 verdict=fail（数据不完整/损坏），返回 1 供脚本感知。
func Run(args []string) int {
	run(args)
	if verdictFailed.Load() {
		return 1
	}
	return 0
}
