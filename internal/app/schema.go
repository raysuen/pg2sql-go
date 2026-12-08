// Author: raysuen
package app

import (
	"fmt"
	"io"
	"os"
	"pg2sql/internal/catalog"
	"pg2sql/internal/config"
	"pg2sql/internal/datatype"
	"pg2sql/internal/ddl"
	"pg2sql/internal/integrity"
	"pg2sql/internal/logx"
	"pg2sql/internal/util"
)

// exportSchemaObjects：--full-schema 入口（main 集成；输出 schema_objects.ddl）
// 无 -o 时追加 stdout；-o 目录/文件时写 <dir>/schema_objects.ddl
// 返回写入字节数；report 加条目。
func exportSchemaObjects(o *config.Options) (int64, error) {
	if !o.DDL {
		return 0, fmt.Errorf("--full-schema 需要 --ddl（生成 DDL 模式）")
	}
	dbDir := resolveDbDir(o)
	if dbDir == "" {
		return 0, fmt.Errorf("--full-schema 需要数据库目录（位置参数目录或 --datadir+--db-oid）")
	}
	applyAutoEncoding(o, dbDir) // v1.0.46：schema DDL 文本同样依赖库编码
	version := catalog.DetectPgVersion(dbDir)
	if version == 0 {
		version = 12
	}
	isKB := catalog.IsKingbaseDatadir(dbDir)
	datatype.InitDynamicDecodersOnce(dbDir, version, isKB)
	sc, err := ddl.OpenSchemaCatalog(dbDir, version, isKB)
	if err != nil {
		return 0, err
	}
	// full-schema 独立运行时不会经过普通表导出的动态类型初始化；在节点树反解前
	// 再次明确注入函数 namespace，避免用户 numeric(x,2) 等调用被误判为系统 CAST。
	sc.SetProcNamespaces()
	sc.BatchMode = o.Tables || o.AllTables || o.Schema != ""
	filter := map[string]bool{}
	if o.SchemaObjects != "" {
		// v1.0.56 修复（P3-G10）：旧版对 --schema-objects 的取值不做合法性校验，
		// 拼写错误（如复数 "views"）时 filter 非空但所有分段判断全部落空，
		// 静默输出仅剩头注释且 exit 0（与 B2 同族问题）。非法 key 直接报错。
		filter, err = ddl.ParseSchemaObjectFilter(o.SchemaObjects, filter)
		if err != nil {
			return 0, err
		}
	}
	startMs := util.NowMs()
	sc.CollectProcs()
	sc.CollectTriggers()
	sc.CollectConstraints()
	sc.CollectViews()
	sc.CollectSequences()
	body := ddl.GenFullSchemaDDL(sc, filter)
	if o.Verbose {
		logx.Logf("Schema DDL 生成完成: 序列 %d, 函数 %d, 触发器 %d, 约束 %d, 视图 %d",
			len(sc.SeqRows), len(sc.ProcRows), len(sc.TrigRows), len(sc.ConstrRows), len(sc.ViewRows))
	}
	header := "-- pg2sql 完整 Schema DDL 导出（--full-schema，v1.0.40）\n" +
		"-- 覆盖: 序列/函数/触发器/外键/CHECK/视图（视图与 CHECK 为占位+依赖清单）\n" +
		// v1.0.62（P3）：函数体/注释/默认值都含单引号字符串字面量，
		// 钉住会话编码与反斜杠语义，否则回灌时 \ 可能被当转义序列
		// v1.2.18：统一走 sqlSessionHeader（含 mysql 模式的 SET TIME ZONE）
		sqlSessionHeader() + "\n" +
		// v1.2.17：非默认 schema 先建。空库回灌时 schema_objects.ddl 里的
		// CREATE SEQUENCE "My Sch".s / CREATE FUNCTION "My Sch".f 都需要
		// 目标端已有该 schema，否则第一条就报 does not exist。
		ddl.CreateSchemaStatements(sc)
	// 写盘
	if o.Output == "" {
		n, err := writeSchemaDDL(os.Stdout, header, body)
		if err != nil {
			return n, fmt.Errorf("写入 stdout 失败: %w", err)
		}
		if o.Verbose {
			logx.Logf("Schema DDL 输出完成")
		}
		reportSink.add(integrity.ExportReportEntry{
			Table: "pg_catalog.schema_objects", Format: "ddl", Rows: 0, BadBlocks: 0,
			File: "", Bytes: n, Checksum: "",
			ElapsedMs: util.NowMs() - startMs, PageSize: o.PageSize, Encoding: currentTextEncoding(),
		})
		return n, nil
	}
	// v1.0.59 修复（P0-2）：o.Output 为具体文件时是数据导出保留路径，
	// 辅助 DDL 一律落到其所在目录下的固定文件名，不再 O_TRUNC 覆盖数据文件
	outPath := auxOutputPath(o, "schema_objects.ddl")
	if err := guardOutputAgainstSource(outPath, auxOutputSources(o, outPath)...); err != nil {
		return 0, err
	}
	ensureOutDir(outPath)
	// v1.4.2 修复（审计 P2-14）：辅助产物同样走临时文件 + rename 原子写。
	nn, err := writeStreamAtomic(outPath, 0644, func(w io.Writer) (int64, error) {
		c, werr := io.WriteString(w, header+body)
		return int64(c), werr
	})
	if err != nil {
		return 0, fmt.Errorf("写入输出文件失败: %v", err)
	}
	n := int(nn)
	if o.Verbose {
		logx.Logf("输出到: %s", outPath)
	}
	reportSink.add(integrity.ExportReportEntry{
		Table: "pg_catalog.schema_objects", Format: "ddl", Rows: 0, BadBlocks: 0,
		File: outPath, Bytes: int64(n), Checksum: "",
		ElapsedMs: util.NowMs() - startMs, PageSize: o.PageSize, Encoding: currentTextEncoding(),
	})
	return int64(n), nil
}

// writeSchemaDDL 分别检查 header/body 的写入错误与短写；header 失败时不继续
// 写 body，返回值始终是实际已写入字节数。
func writeSchemaDDL(w io.Writer, header, body string) (int64, error) {
	n, err := io.WriteString(w, header)
	if err != nil {
		return int64(n), err
	}
	if n != len(header) {
		return int64(n), io.ErrShortWrite
	}
	m, err := io.WriteString(w, body)
	n += m
	if err != nil {
		return int64(n), err
	}
	if m != len(body) {
		return int64(n), io.ErrShortWrite
	}
	return int64(n), nil
}
