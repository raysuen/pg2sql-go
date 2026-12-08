// Author: raysuen
package cli

import (
	"errors"
	"fmt"
	"os"
	"pg2sql/internal/charset"
	"pg2sql/internal/config"
	"pg2sql/internal/logx"
	"pg2sql/internal/paid"
	"strconv"
	"strings"
)

// IsNumericStr 判断字符串是否全为数字（用于 relfilenode 文件名校验）
func IsNumericStr(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func ParseArgs(args []string) *config.Options {
	o := &config.Options{DBOID: 5, CompleteInsert: true, Delimiter: "", Encoding: "auto", BatchRows: 1, Jobs: 1, ImportScript: "none"}
	// v1.2.5：显式记录旧三旗标是否出现（--text 会隐含置位 o.Data，运行后无法区分，
	// 互斥校验必须依赖解析期的显式出现标记）
	sawSQL, sawData, sawText := false, false, false
	i := 0
	for i < len(args) {
		a := args[i]
		next := func() string {
			i++
			if i >= len(args) {
				logx.ErrorExit("参数 " + a + " 缺少值")
			}
			return args[i]
		}
		switch a {
		case "--catalog-json":
			o.CatalogJSON = next()
		case "--datadir":
			o.Datadir = next()
		case "--db-oid":
			o.DBOID = boundedInt("--db-oid", next(), 1, int(^uint(0)>>1))
			if uint64(o.DBOID) > 4294967295 {
				logx.ErrorExit("--db-oid 必须在 1 到 4294967295 之间")
			}
		case "--table-name":
			o.TableName = next()
		case "--ddl":
			o.DDL = true
		case "--sql":
			o.SQL = true
			sawSQL = true
		case "--data":
			o.Data = true
			sawData = true
		case "--text":
			// v1.1.1：COPY text 格式（制表符分隔 + 反斜杠转义 + \N 表 NULL）。
			// 复用数据导出链路，仅格式不同；-o 产物后缀为 .txt。
			o.Data = true
			o.TextFormat = true
			sawText = true
		case "--format":
			// v1.2.5：--format 值参数收口数据格式（sql/csv/text），替代 --sql/--data/--text 三旗标。
			// 只能出现一次，且不能与旧三旗标混用（见下方统一校验块）。
			if o.Format != "" {
				logx.ErrorExit("--format 只能指定一次")
			}
			o.Format = next()
		case "--clog":
			// v1.2.0：读 CLOG（pg_xact/sys_xact）复核元组可见性。
			// 仅对「hint bit 缺失」的元组生效，常规库行为不变。
			o.Clog = true
		case "--deleted":
			o.Deleted = true
		case "--only-deleted":
			o.OnlyDeleted = true
		case "--count":
			o.Count = true
		case "--list-db":
			o.ListDB = true
		case "--list-tables-db":
			o.ListTablesDB = true
		case "--list-tables-all":
			o.ListTablesAll = true
		case "--tables":
			o.Tables = true
		case "--all-tables":
			o.AllTables = true
		case "--schema":
			o.Schema = next()
		case "--export-meta":
			o.ExportMeta = true
		case "--output", "-o":
			o.Output = next()
		case "--limit":
			o.Limit = boundedInt("--limit", next(), 0, int(^uint(0)>>1))
		case "--fields":
			o.Fields = next()
		case "--header":
			o.Header = true
		case "--complete-insert":
			o.CompleteInsert = true
		case "--no-complete-insert":
			o.CompleteInsert = false
		case "--delimiter":
			o.Delimiter = next()
		case "--toast":
			o.Toast = next()
		case "--page-size":
			o.PageSize = boundedInt("--page-size", next(), 1024, 32768)
			if o.PageSize&(o.PageSize-1) != 0 {
				logx.ErrorExit("--page-size 必须是 1024 到 32768 之间的 2 的幂")
			}
		case "--parallel":
			o.Parallel = boundedInt("--parallel", next(), 1, 1024)
		case "--batch-rows":
			o.BatchRows = boundedInt("--batch-rows", next(), 1, 1000000)
		case "--jobs":
			o.Jobs = boundedInt("--jobs", next(), 1, 1024)
		case "--report":
			o.Report = true
		case "--report-file":
			// v1.0.53：报告落盘路径可指定（默认 <输出目录>/report.json）
			o.Report = true
			o.ReportPath = next()
		case "--roles":
			o.Roles = true
		case "--roles-nopassword":
			o.Roles = true
			o.RolesNoPassword = true
		case "--checksum":
			o.Checksum = next()
			if o.Checksum != "crc32" && o.Checksum != "md5" {
				logx.ErrorExit("--checksum 仅支持 crc32 或 md5")
			}
		case "--import-script":
			o.ImportScript = next()
			switch o.ImportScript {
			case "none", "auto", "sql", "csv":
			default:
				logx.ErrorExit("--import-script 仅支持 none/auto/sql/csv")
			}
		case "--tz":
			o.MysqlTZ = next()
		case "--enckey", "--wallet-password", "--wallet-dir":
			paid.ParsePaidArg(a, o, next)
		case "--full-schema":
			o.FullSchema = true
		case "--schema-objects":
			o.SchemaObjects = next()
		case "--large-objects":
			o.LargeObjects = true
		case "--large-object-oids":
			o.LargeObjectOIDs = next()
		case "--progress":
			o.Progress = true
		case "--encoding":
			o.Encoding = next()
		case "--verbose":
			o.Verbose = true
		case "--version":
			fmt.Println("pg2sql " + Version + paid.PaidVersionSuffix())
			os.Exit(0)
		case "--help", "-h":
			PrintHelp()
			os.Exit(0)
		default:
			if strings.HasPrefix(a, "-") {
				logx.ErrorExit("未知参数: " + a)
			}
			if err := SetPositional(o, a); err != nil {
				logx.ErrorExit(err.Error())
			}
		}
		i++
	}
	// v1.2.5：数据格式统一收口（--format 值参数 + 旧三旗标互斥 + --header 仅限 csv）。
	// 背景：v1.2.4 及之前 --sql 与 --data 同现时 --data 静默优先（export.go 分支顺序），
	// --text 与 --header 报错但 --sql 与 --header 静默忽略，语义不统一。全部改为解析期显式报错。
	if o.Format != "" {
		if o.Format != "sql" && o.Format != "csv" && o.Format != "text" {
			logx.ErrorExit("--format 仅支持 sql/csv/text")
		}
		if o.SQL || o.Data || o.TextFormat {
			logx.ErrorExit("--format 与 --sql/--data/--text 不能混用（新写法 --format 与旧旗标二选一）")
		}
	}
	// 旧三旗标互斥：按解析期显式出现计数（--text 隐含的 Data 位不算独立格式）
	nFmt := 0
	for _, saw := range []bool{sawSQL, sawData, sawText} {
		if saw {
			nFmt++
		}
	}
	if nFmt > 1 {
		logx.ErrorExit("--sql / --data / --text 互斥，最多指定一个（sql=INSERT，data=CSV，text=COPY text；或用 --format）")
	}
	// 归一化 --format → 内部三旗标（下游判断逻辑零改动）
	if o.Format != "" {
		o.SQL = o.Format == "sql"
		o.Data = o.Format != "sql"
		o.TextFormat = o.Format == "text"
	}
	// v1.1.1：--text 的互斥与无意义组合在解析期拦下，避免产出歧义内容或非法文件
	if o.TextFormat {
		if o.SQL {
			logx.ErrorExit("--text 与 --sql 不能同时使用（数据格式二选一：--sql 输出 INSERT，--text 输出 COPY text）")
		}
	}
	// v1.2.5：--header 仅限 csv 格式（--format csv 或旧写法 --data）。
	// 原实现 --sql/--header 静默忽略、--text/--header 报错，现统一为非 csv 一律报错。
	fmtIsCsv := o.Format == "csv" || (o.Format == "" && o.Data && !o.TextFormat)
	if o.Header && !fmtIsCsv {
		logx.ErrorExit("--header 仅适用于 csv 格式（--format csv 或 --data）；sql/text 格式不含表头行")
	}
	// v1.2.6（P3）：--encoding 白名单校验。原实现未知名（如老文档写法 euc_cn、
	// 拼写错误 win1252）原样穿透 → DecodeBytes 落 default 分支 → 非 UTF-8 字节
	// 逐字节 Latin-1 静默乱码、无告警。现解析期显式报错（下划线别名已在
	// charset.NormalizeEncodingName 归一，euc_cn 等合法写法不受影响）。
	if o.Encoding != "" && o.Encoding != "auto" && !charset.IsSupportedEncoding(o.Encoding) {
		logx.ErrorExit("--encoding 不支持 \"" + o.Encoding + "\"（支持：auto、utf8/utf-8、gbk/gb2312、gb18030、" +
			"euc-cn/euc_cn、euc-jp、euc-kr、euc-tw、latin1、sql_ascii、sjis、big5、uhc、johab、mule-internal、shift-jis-2004）")
	}
	o.Delimiter = NormalizeDelimiter(o.Delimiter)
	// v1.2.12 修复（A3）：--fields 裁剪列 + 关闭列清单 → INSERT 的 VALUES 个数
	// 与表列数不符（`--fields a,b --no-complete-insert` 对 3 列表产出 2 值），
	// 回灌必然报错。与 --header/--delimiter 同口径，在解析期拦下并给出改法。
	// v1.2.28 修复（审计 #9 后半）：校验原先只看 o.SQL，漏掉**默认模式**（未显式
	// 给 --sql，但输出同样是 INSERT）——`--fields a,b --no-complete-insert` 不带
	// --sql 时绕过校验产出列数不匹配的 INSERT。默认模式与显式 --sql 同口径拦截。
	fmtIsSql := o.SQL || (o.Format == "" && !o.Data && !o.TextFormat)
	if o.Fields != "" && !o.CompleteInsert && fmtIsSql {
		logx.ErrorExit("--fields 与 --no-complete-insert 不能同时使用：裁剪列后必须保留 INSERT 列清单（省略 --no-complete-insert），否则 VALUES 个数与表列数不符，回灌必然报错")
	}
	// v1.2.28 修复（审计 #7）：--count 是独立模式（仅输出「-- 总行数: N」注释，
	// 不产出数据文件）。旧实现未纳入互斥校验：`--format csv --count -o out.csv`
	// 会把注释写进 .csv（非法 CSV）；`--sql --count` 的 .sql 只有一行注释、
	// INSERT 全被跳过。帮助文本本就声明 --ddl/--sql/--data/--count 互斥，解析期拦截。
	if o.Count && (o.DDL || o.SQL || o.Data || o.Format != "") {
		logx.ErrorExit("--count 是独立模式，与 --ddl/--sql/--data/--format 互斥（--count 仅输出总行数注释，不产出数据文件）")
	}
	// v1.2.28 修复（审计 #8）：纯 DDL 与 --deleted/--only-deleted 组合落不进任何
	// 数据输出分支（sqlDataOut 恒 false）→ .sql 为 0 字节、删除行全丢且退出码 0。
	// v1.2.29 收窄（回归修复）：审计 #8 要拒的是「纯 DDL」（无 --sql/--data 等
	// 数据格式）——DDL+数据格式组合是合法用法（DDL 写 .ddl、删除行 INSERT 写
	// 数据文件，见 export.go 组合分支），v1.2.28 的宽条件把 --ddl --sql --deleted
	// 一并误拒了。
	if o.DDL && !o.SQL && !o.Data && (o.Deleted || o.OnlyDeleted) {
		logx.ErrorExit("--ddl 与 --deleted/--only-deleted 同时使用时必须搭配数据格式（如 --sql/--csv/--text）：DDL 写 .ddl 文件，删除行写数据文件；纯 --ddl 无删除行语义，请用 --sql --deleted")
	}
	// v1.2.30：删除行标记（"-- DELETED ctid" 注释）只有 SQL 格式能承载——text 是
	// 制表符分隔的数据行、csv 是逗号分隔的数据行、data 是二进制 COPY，都没有行级
	// 注释通道，删除行将不带任何标记混入产物。此前完全静默（stderr 无提示、文档
	// 未声明），现场容易把含死行的产物直接回灌。此处非拦截，仅给提示。
	// v1.3.0（五审项3）+ v1.4.1 修复：提示判据用上方已求值的 fmtIsSql（是否为
	// SQL 产物），不能用 !o.SQL——o.SQL 要到本函数末尾才归一化，默认模式此时
	// 仍为 false，会导致默认 SQL 模式（产物本就是带标记的 INSERT）误打本提示。
	// fmtIsSql 不依赖归一化：默认模式与显式 --sql 均为 true，仅 --data/--text/csv 为 false。
	if (o.Deleted || o.OnlyDeleted) && !fmtIsSql {
		logx.Logf("提示: --deleted/--only-deleted 的删除行标记（-- DELETED ctid 注释）仅 SQL 格式输出；当前数据格式的删除行不带任何标记混入产物，回灌/对账前请结合行数与 report.json 甄别")
	}
	// v1.3.0（五审项1+3）：默认模式（未给任何格式旗标）的产物本来就是 SQL INSERT
	//（export.go sqlDataOut 判据 `o.SQL || !o.DDL`），但 o.SQL 恒 false，引发两类问题：
	//  ① run.go 分区父表展开分支（要求 o.SQL||o.Data||... 之一）在默认模式不进入，
	//     多叶子分区父表静默产出空壳文件（实测 68B）；纯 --deleted/--only-deleted 同样丢展开。
	//  ② 上方删除行标记提示（判据 !o.SQL）在默认 SQL 模式误报。
	// 解析尾把「确为 SQL 产物的默认模式」归一化为 o.SQL=true，下游全部对齐显式 --sql；
	// 纯 --ddl（export.go fileType=ddl 专属分支）与 --count（run.go 多叶子逐叶统计分支）
	// 依赖 o.SQL=false 走专属路径，归一化显式排除。
	if !o.Data && !o.TextFormat && !o.DDL && !o.Count {
		o.SQL = true
	}
	// v1.4.3（六审 C3）：--count 产物是行数统计文本，没有可导入的数据步骤。
	// 批量模式下 makeImportAllScript 的格式分派只认 ddl/txt/csv/sql，count 条目
	// 全落空 → 生成 exit 1 的失败桩 import_all.sh；单表模式下 makeImportScript
	// 会把它当成 SQL 文件执行（psql 对行数文本报语法错误）。解析期直接互斥。
	if o.Count && o.ImportScript != "" && o.ImportScript != "none" {
		logx.ErrorExit("--count 与 --import-script 不能同时使用：行数统计没有可导入的数据步骤")
	}
	return o
}

// NormalizeDelimiter 归一化 --delimiter 取值（v1.1.1）。
// shell 里 `--delimiter '\t'` 传进来是「反斜杠 + t」两个字符，直接当分隔符会静默
// 产出错位文件（旧实现 csvField 只比较首字节，两个字符的分隔符实际只认反斜杠）。
// 单字符直接放行；已知转义写法归一；其余多字符报错并给出写法提示。
func NormalizeDelimiter(s string) string {
	switch s {
	case "", "\t":
		return s
	case `\t`, "tab", "TAB":
		return "\t"
	case `\n`:
		logx.ErrorExit("--delimiter 不能是换行或回车")
		return ""
	case `\r`, "\n", "\r":
		logx.ErrorExit("--delimiter 不能是换行或回车")
		return ""
	}
	if len(s) != 1 {
		logx.ErrorExit("--delimiter 只支持单字节字符（制表符写 --delimiter '\\t'）: " + s)
	}
	return s
}

// SetPositional：登记唯一的位置参数（数据文件或数据库目录）。
// v1.0.53 修复：旧实现"后者覆盖前者"，`--report /path/report.json` 这类把路径误当参数值的
// 写法会静默把数据目录替换成该路径，批量导出退化为"0 表 0 行"——必须在解析期报错。
func SetPositional(o *config.Options, a string) error {
	if o.DataFile != "" && o.DataFile != a {
		return errors.New("只允许一个位置参数（数据文件或数据库目录），多余参数: " + a +
			"\n  提示: --report 是开关（不需要跟路径），报告固定写入 <输出目录>/report.json；" +
			"要指定路径请用 --report-file <路径>")
	}
	o.DataFile = a
	return nil
}

func boundedInt(flag, s string, min, max int) int {
	v, err := strconv.Atoi(s)
	if err != nil || v < min || v > max {
		logx.ErrorExit(fmt.Sprintf("%s 必须是 %d 到 %d 之间的整数: %s", flag, min, max, s))
		return 0
	}
	return v
}
