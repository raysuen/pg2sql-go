// Author: raysuen
package app

import (
	"fmt"
	"os"
	"path/filepath"
	"pg2sql/internal/config"
	"pg2sql/internal/engine"
	"pg2sql/internal/integrity"
	"pg2sql/internal/logx"
	"sort"
	"strings"
)

// makeImportScript：生成单表导入辅助脚本（--import-script 非 none 时调用）
// sql → psql/ksql -f；csv → \copy（--fields 联动列清单）；auto 按导出类型决定
func makeImportScript(o *config.Options, tm *engine.TableMeta, outPath, fileType string, fields []string, ddlFile string) error {
	mode := o.ImportScript
	// v1.0.64 修复（E-4）：加括号明确优先级（语义不变）；csv 模式只对 .csv 产物生效、
	// sql 模式只对 .sql 产物生效——旧实现 `--import-script csv` 遇到 .sql 产物
	// 会生成对 SQL 文本做 \copy 的非法脚本。
	// v1.1.1：--text 产物（.txt）走 \copy 路径，与 csv 同属"按行灌数据"；COPY 选项按格式区分
	if mode == "none" || (mode == "auto" && fileType != "sql" && fileType != "csv" && fileType != "txt") {
		return nil
	}
	// B1 修复：auto 按实际导出类型选择导入方式（csv/txt→\copy、sql→psql -f），
	// 避免对 CSV 生成 psql -f 脚本（CSV 被当 SQL 执行必然失败）
	if mode == "auto" {
		if fileType == "csv" || fileType == "txt" {
			mode = "csv"
		} else {
			mode = "sql"
		}
	}
	if mode == "csv" && fileType != "csv" && fileType != "txt" {
		logx.Logf("警告: --import-script csv 与导出类型 %s 不匹配，跳过该表导入脚本", fileType)
		return nil
	}
	if mode == "sql" && fileType != "sql" {
		logx.Logf("警告: --import-script sql 与导出类型 %s 不匹配，跳过该表导入脚本", fileType)
		return nil
	}
	db := "postgres"
	name := filepath.Base(outPath)
	base := strings.TrimSuffix(name, "."+fileType)
	if base == "" {
		base = strings.ReplaceAll(tm.FullName(), ".", "_")
	}
	sh := filepath.Join(filepath.Dir(outPath), "import_"+base+".sh")
	// v1.0.48：DDL 独立成 .ddl 后，导入脚本需先建表再灌数据
	ddlStep := ""
	if ddlFile != "" {
		ddlStep = "\"$PSQL\" -d \"$DB\" -v ON_ERROR_STOP=1 -f '" + shellSQEscape(filepath.Base(ddlFile)) + "'\n"
	}
	// v1.0.64 修复（E-5）：\copy 的 DELIMITER 与导出时 --delimiter 联动
	//（旧实现硬编码 ','，--delimiter '|' 导出后一键导入必然错位/失败）
	// v1.1.1：delim 经 ResolveDelimiter 归一——CSV 默认 ','、COPY text 默认制表符
	delim := o.ResolveDelimiter()
	// v1.1.1：COPY 选项按格式拼装。
	//   csv → FORMAT csv + HEADER + DELIMITER + NULL '\N'（--data 输出把 NULL 记作 \N，
	//         必须显式声明，否则服务端按默认 NULL='' 解析会造成 NULL 与空串互换）
	//   txt → FORMAT text（该格式 NULL 默认即 \N、分隔符默认即制表符，无需额外参数；
	//         仅当用户自定义分隔符时才显式 DELIMITER）
	copyOpts := ""
	switch fileType {
	case "txt":
		copyOpts = "FORMAT text, ENCODING 'UTF8'"
		if delim != "\t" {
			copyOpts += fmt.Sprintf(", DELIMITER '%s'", progDelim(delim))
		}
	default:
		copyOpts = fmt.Sprintf("FORMAT csv, HEADER %t, DELIMITER '%s', ENCODING 'UTF8', NULL '\\N'", o.Header, progDelim(delim))
	}
	// B2/B3 修复：导出文件恒为 UTF-8（ToData/SQL 输出均为 UTF-8），
	// 脚本 PGCLIENTENCODING 默认与文件一致（用户可覆盖），避免源库编码（GBK/EUC_CN 等）注入造成双重转换
	// v1.0.64 修复（E-7）：确保目标库存在的前置段（消除"首轮导入全 FAIL"假象）。
	// MAINTDB 可覆盖维护库（金仓常为 kingbase）；GBK 等特殊编码目标库请预建。
	ensureDB := `# 确保目标库存在（v1.0.64 起；特殊编码目标库请用 CREATE DATABASE ... ENCODING 预建后设 DB）
if ! "$PSQL" -d "${MAINTDB:-postgres}" -v db="$DB" -At -f - <<'SQL' | grep -qx 1
SELECT 1 FROM pg_database WHERE datname=:'db';
SQL
then
  echo "目标库 $DB 不存在，自动创建（默认编码；GBK 等请预建）..."
  "$PSQL" -d "${MAINTDB:-postgres}" -v db="$DB" -v ON_ERROR_STOP=1 -f - <<'SQL'
CREATE DATABASE :"db";
SQL
fi
`
	var body string
	if mode == "sql" {
		body = fmt.Sprintf(`#!/bin/sh
# pg2sql 导入辅助脚本 (v1.1.1) — 自动生成，勿手改
# 用法: sh %[1]s [数据库名]
# 环境变量可覆盖: PSQL(默认 psql，金仓设 PSQL=ksql)  DB  MAINTDB(维护库，默认 postgres)  PGCLIENTENCODING
DB=${DB:-${1:-%[2]s}}
PSQL=${PSQL:-psql}
SCRIPT_DIR=$(CDPATH= cd "$(dirname "$0")" && pwd)
cd "$SCRIPT_DIR"
set -e
export PGCLIENTENCODING=${PGCLIENTENCODING:-%[3]s}
%[6]s%[5]s"$PSQL" -d "$DB" -v ON_ERROR_STOP=1 -f '%[4]s'
`, filepath.Base(sh), db, "UTF8", shellSQEscape(name), ensureDB+ddlStep, importScriptTZExport())
	} else {
		cols := copyColumns(fields)
		body = fmt.Sprintf(`#!/bin/sh
# pg2sql 导入辅助脚本 (v1.1.1) — 自动生成，勿手改
# 用法: sh %[1]s [数据库名]
# 环境变量可覆盖: PSQL(默认 psql，金仓设 PSQL=ksql)  DB  MAINTDB(维护库，默认 postgres)  PGCLIENTENCODING
DB=${DB:-${1:-%[2]s}}
PSQL=${PSQL:-psql}
SCRIPT_DIR=$(CDPATH= cd "$(dirname "$0")" && pwd)
cd "$SCRIPT_DIR"
set -e
export PGCLIENTENCODING=${PGCLIENTENCODING:-%[3]s}
%[9]s%[8]s"$PSQL" -d "$DB" -c "\copy %[4]s%[5]s FROM '%[6]s' WITH (%[7]s)"
`, filepath.Base(sh), db, "UTF8", shellDQLEscape(quoteTableName(tm)), cols, shellSQLDQEscape(name), copyOpts, ensureDB+ddlStep, importScriptTZExport())
	}
	if err := writeFileAtomic(sh, []byte(body), 0755); err != nil {
		return fmt.Errorf("导入脚本生成失败: %w", err)
	}
	logx.Logf("导入辅助脚本: %s", sh)
	return nil
}

func quoteTableName(tm *engine.TableMeta) string {
	return engine.QuoteName(tm.Schema) + "." + engine.QuoteName(tm.RelName)
}

// quotedFullName：将 "schema.table" 全名各段加引号（v1.0.56 P3-G9）。
// \copy 等脚本场景只有全名字符串可用；大写/空格/保留字表名不加引号回灌必失败。
func quotedFullName(full string) string {
	if i := strings.Index(full, "."); i >= 0 {
		return engine.QuoteName(full[:i]) + "." + engine.QuoteName(full[i+1:])
	}
	return engine.QuoteName(full)
}

// progDelim：把 --delimiter 安全嵌入 \copy 的 SQL 单引号字面量（v1.4.2，审计 P3）。
// 旧实现只做 shell 双引号转义，--delimiter "'" 会生成非法 SQL（引号提前闭合）。
func progDelim(s string) string {
	return shellSQLDQEscape(s)
}

func shellSQLDQEscape(s string) string {
	return shellDQLEscape(strings.ReplaceAll(s, "'", "''"))
}

func copyColumns(fields []string) string {
	if len(fields) == 0 {
		return ""
	}
	q := make([]string, len(fields))
	for i, f := range fields {
		// 列名经 QuoteName 后仍处 shell 双引号上下文，必须再 escaping。
		q[i] = shellDQLEscape(engine.QuoteName(f))
	}
	return " (" + strings.Join(q, ", ") + ")"
}

// shellDQLEscape：把文本安全嵌入 sh 双引号字符串（v1.0.60 P2-12）。
// 表名来自目标库目录（可被构造）：含 `"` 可提前闭合双引号、`$(...)`/反引号
// 会被 shell 执行 → 生成的 import 脚本变成命令注入载体。
func shellDQLEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '\\', '"', '`', '$':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// shellSQEscape：把文本安全嵌入 sh 单引号字符串。
func shellSQEscape(s string) string {
	return strings.ReplaceAll(s, "'", `'\''`)
}

// makeImportAllScript：批量导出结束时生成 import_all.sh（含全部成功导出表）
// B3 修复：header 参数联动 CSV 是否含表头（--header），避免 HEADER true 误吞首行数据
// v1.0.64 修复（E-6）：条目按文件名排序（旧实现按 --jobs 并发完成顺序排列，
// set -e 下首错中止余下全部）；DELIMITER 与导出联动；
// \copy 的文件名改 shellDQLEscape（单引号在双引号上下文内无保护，$(...) 照样执行）
// v1.0.65 修复（F14）：排序改为【任务依赖序】——order 传入 exportTasks 之后的
// 任务名序列（已按分区深度稳定排序，父表在前）。旧实现纯按文件名排序，
// 子表 "2024_sales.csv" 字典序小于父表 "sales.csv" 时 PARTITION OF 先于父表
// 执行，set -e 下首轮即失败。order 为空（单表/测试路径）时回退文件名排序。
func makeImportAllScript(outDir string, entries []integrity.ExportReportEntry, header bool, delimiter string, order []string) error {
	if len(entries) == 0 {
		return writeFailedImportAllScript(outDir)
	}
	sorted := make([]integrity.ExportReportEntry, len(entries))
	copy(sorted, entries)
	rank := make(map[string]int, len(order)+1)
	// v1.4.4（八审 P1·Docker 实库）：角色 DDL 必须先于表 DDL 执行。表/序列的
	// OWNER TO、schema_objects 的 GRANT 权限委派都依赖角色已存在；旧实现角色条目
	// （Table=pg_catalog.pg_authid）不在 taskOrder（仅用户表）里 → 被排到所有表之后
	// → 空库回灌首条引用角色的语句即报 role "..." does not exist（set -e 中止）。
	// 给角色负 rank，稳定排在所有表任务（rank>=0）之前。schema_objects 主体是表后
	// 对象（视图/触发器/外键/函数），仍排表后；其 schema/序列由表 DDL 自带 IF NOT EXISTS。
	rank["pg_catalog.pg_authid"] = -1
	for i, n := range order {
		if _, ok := rank[n]; !ok {
			rank[n] = i
		}
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		ri, iok := rank[sorted[i].Table]
		rj, jok := rank[sorted[j].Table]
		if iok && jok && ri != rj {
			return ri < rj
		}
		if iok != jok {
			return iok
		}
		return sorted[i].File < sorted[j].File
	})
	if delimiter == "" {
		delimiter = ","
	}
	var lines []string
	lines = append(lines, "#!/bin/sh",
		"# pg2sql 批量导入辅助脚本 (v1.1.1) — 自动生成，勿手改",
		"# 用法: sh import_all.sh [数据库名]",
		"# 环境变量可覆盖: PSQL(默认 psql，金仓设 PSQL=ksql)  DB  MAINTDB(维护库，默认 postgres)  PGCLIENTENCODING",
		"DB=${DB:-${1:-postgres}}",
		"PSQL=${PSQL:-psql}",
		`SCRIPT_DIR=$(CDPATH= cd "$(dirname "$0")" && pwd)`,
		`cd "$SCRIPT_DIR"`,
		"set -e",
		"export PGCLIENTENCODING=${PGCLIENTENCODING:-UTF8}")
	// v1.2.18：mysql 模式的 csv/txt 无会话头，必须靠 PGTZ 钉时区（见 importScriptTZExport）。
	// tz 含多行注释，按行展开而不是整体 append，避免 headerLen 计数失真。
	if tz := importScriptTZExport(); tz != "" {
		lines = append(lines, strings.Split(strings.TrimSuffix(tz, "\n"), "\n")...)
	}
	lines = append(lines,
		// v1.0.64 修复（E-7）：目标库不存在时自动创建（特殊编码目标库请预建后设 DB）
		`if ! "$PSQL" -d "${MAINTDB:-postgres}" -v db="$DB" -At -f - <<'SQL' | grep -qx 1`,
		`SELECT 1 FROM pg_database WHERE datname=:'db';`,
		`SQL`,
		`then`,
		`  echo "目标库 $DB 不存在，自动创建（默认编码；GBK 等请预建）..."`,
		`  "$PSQL" -d "${MAINTDB:-postgres}" -v db="$DB" -v ON_ERROR_STOP=1 -f - <<'SQL'`,
		`CREATE DATABASE :"db";`,
		`SQL`,
		`fi`)
	headerLen := len(lines) // v1.2.12（A4）：固定头部行数，用于判断有无数据步骤
	for _, e := range sorted {
		if e.Error != "" || e.File == "" {
			continue
		}
		base := filepath.Base(e.File)
		// CopyColumns 是 COPY 专用别名；旧报告只有 Fields 时仍可生成正确脚本。
		fields := e.CopyColumns
		if len(fields) == 0 {
			fields = e.Fields
		}
		cols := copyColumns(fields)
		// 只执行报告明确记录的 DDL；不能按数据文件名猜测并误跑遗留 .ddl。
		ddlFn := e.DDLFile
		if ddlFn != "" {
			ddlFn = shellSQEscape(filepath.Base(ddlFn))
			lines = append(lines, fmt.Sprintf(`if [ ! -f '%s' ]; then echo "错误：DDL 文件缺失：%s" >&2; exit 1; fi`, ddlFn, ddlFn))
			lines = append(lines, fmt.Sprintf(`"$PSQL" -d "$DB" -v ON_ERROR_STOP=1 -f '%s'`, ddlFn))
		}
		// SQLName 保留 schema/table 各自的点号结构；Table 仅作为旧报告兼容回退。
		table := e.SQLName
		if table == "" {
			table = quotedFullName(e.Table)
		}
		if e.Format == "ddl" {
			lines = append(lines, fmt.Sprintf(`"$PSQL" -d "$DB" -v ON_ERROR_STOP=1 -f '%s'`, shellSQEscape(base)))
		} else if e.Format == "txt" {
			// v1.1.1：COPY text 产物。默认分隔符制表符、NULL 记 \N，与格式默认值天然一致
			opts := "FORMAT text, ENCODING 'UTF8'"
			if delimiter != "\t" {
				opts += fmt.Sprintf(", DELIMITER '%s'", shellSQLDQEscape(delimiter))
			}
			lines = append(lines, fmt.Sprintf(`"$PSQL" -d "$DB" -c "\copy %s%s FROM '%s' WITH (%s)"`,
				shellDQLEscape(table), cols, shellSQLDQEscape(base), opts))
		} else if e.Format == "csv" {
			lines = append(lines, fmt.Sprintf(`"$PSQL" -d "$DB" -c "\copy %s%s FROM '%s' WITH (FORMAT csv, HEADER %t, DELIMITER '%s', ENCODING 'UTF8', NULL '\N')"`,
				shellDQLEscape(table), cols, shellSQLDQEscape(base), header, shellSQLDQEscape(delimiter)))
		} else if e.Format == "sql" {
			lines = append(lines, fmt.Sprintf(`"$PSQL" -d "$DB" -v ON_ERROR_STOP=1 -f '%s'`, shellSQEscape(base)))
		}
	}
	// v1.2.12 修复（A4）：固定头部含完整 ensureDB 段；旧阈值会漏判空导入脚本。
	// 按头行数动态判断，只把存在数据步骤的脚本视为有效导入脚本。
	if len(lines) <= headerLen { // 只有固定头部 = 没有任何数据步骤，不生成
		return writeFailedImportAllScript(outDir)
	}
	sh := filepath.Join(outDir, "import_all.sh")
	if err := writeFileAtomic(sh, []byte(strings.Join(lines, "\n")+"\n"), 0755); err != nil {
		return fmt.Errorf("import_all.sh 生成失败: %w", err)
	}
	logx.Logf("批量导入辅助脚本: %s", sh)
	return nil
}

func writeFailedImportAllScript(outDir string) error {
	body := "#!/bin/sh\n# 本次导出没有可导入的成功条目；旧脚本已失效。\necho '错误：本次 pg2sql 导出没有可导入的成功条目，请先修复导出错误。' >&2\nexit 1\n"
	sh := filepath.Join(outDir, "import_all.sh")
	if err := writeFileAtomic(sh, []byte(body), 0755); err != nil {
		return fmt.Errorf("失败标记脚本 import_all.sh 生成失败: %w", err)
	}
	logx.Logf("批量导出无成功条目，已将 import_all.sh 替换为失败标记")
	return nil
}

func invalidateExistingImportScripts(outDir string) error {
	entries, err := os.ReadDir(outDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name != "import_all.sh" && !strings.HasPrefix(name, "import_") || !strings.HasSuffix(name, ".sh") {
			continue
		}
		path := filepath.Join(outDir, name)
		if err := guardOutputAgainstSource(path); err != nil {
			return err
		}
		body := "#!/bin/sh\n# 本次导出尚未成功，旧导入脚本已失效。\necho '错误：本次 pg2sql 导出尚未成功，禁止执行旧导入脚本。' >&2\nexit 1\n"
		if err := writeFileAtomic(path, []byte(body), 0755); err != nil {
			return fmt.Errorf("失效旧导入脚本 %s 失败: %w", name, err)
		}
	}
	return nil
}
