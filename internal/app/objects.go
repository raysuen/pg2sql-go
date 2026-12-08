// Author: raysuen
package app

import (
	"fmt"
	"io"
	"os"
	"pg2sql/internal/catalog"
	"pg2sql/internal/config"
	"pg2sql/internal/engine"
	"pg2sql/internal/integrity"
	"pg2sql/internal/logx"
	"pg2sql/internal/objects"
	"pg2sql/internal/util"
	"strings"
)

// exportRoles：--roles 主流程（独立运行或与批量导出并行调用）
func exportRoles(o *config.Options) (int64, error) {
	dbDir := resolveDbDir(o)
	if dbDir == "" {
		return 0, fmt.Errorf("--roles 需要数据库目录（位置参数目录或 --datadir+--db-oid）")
	}
	// v1.4.1：角色名（pg_authid.rolname）按集群编码存储，需先探测库编码，
	// 与 exportLargeObjects/exportSchemaObjects 对齐；否则非 UTF-8 集群中文角色名乱码。
	applyAutoEncoding(o, dbDir)
	root := integrity.DatadirRoot(dbDir)
	version := catalog.DetectPgVersion(dbDir)
	if version == 0 {
		version = 12
	}
	isKB := catalog.IsKingbaseDatadir(dbDir)
	startMs := util.NowMs()
	rs, err := objects.LoadRoles(dbDir, root, version, isKB, o.PageSize)
	if err != nil {
		return 0, err
	}
	body, notes := objects.GenRolesDDL(rs, !o.RolesNoPassword)
	for _, n := range notes {
		logx.Logf("角色导出: %s", n)
	}
	nRoles := 0
	for _, r := range rs.Roles {
		if !objects.IsSystemRole(r) {
			nRoles++
		}
	}
	if o.Verbose {
		logx.Logf("角色导出: %d 个角色, %d 条成员关系（布局 %s）", nRoles, len(rs.Members), rs.Layout)
		// 逐条打印解析结果（OID/属性），便于现场核对布局是否匹配
		for _, r := range rs.Roles {
			kind := "用户"
			if objects.IsSystemRole(r) {
				kind = "内置"
			}
			logx.Logf("  角色[%s] %s oid=%d login=%v super=%v createrole=%v createdb=%v repl=%v bypassrls=%v connlimit=%d pwd=%v valid=%q",
				kind, r.Name, r.OID, r.CanLogin, r.Super, r.CreateRole, r.CreateDB,
				r.Replication, r.BypassRLS, r.ConnLimit, r.HasPassword, r.ValidUntil)
		}
	}
	// 输出：目录 → roles.ddl；无 -o → stdout
	// v1.0.59 修复（P0-2）：o.Output 为具体文件时是数据导出保留路径，
	// 角色 DDL 一律落到其所在目录下的固定文件名，不再 O_TRUNC 覆盖数据文件
	if o.Output == "" {
		n, err := os.Stdout.WriteString(body)
		if err != nil {
			return 0, fmt.Errorf("写入角色 DDL 到 stdout 失败: %w", err)
		}
		if n != len(body) {
			return 0, fmt.Errorf("写入角色 DDL 到 stdout 失败: %w", io.ErrShortWrite)
		}
		reportSink.add(integrity.ExportReportEntry{
			Table: "pg_catalog.pg_authid", Format: "ddl", Rows: int64(nRoles),
			File: "", Bytes: int64(len(body)), ElapsedMs: util.NowMs() - startMs,
			PageSize: o.PageSize, Encoding: currentTextEncoding(),
		})
		return int64(len(body)), nil
	}
	outPath := auxOutputPath(o, "roles.ddl")
	// v1.0.59 修复（P0-3）：输出路径与源数据文件 / 数据保留路径冲突即拒绝
	if err := guardOutputAgainstSource(outPath, auxOutputSources(o, outPath)...); err != nil {
		return 0, err
	}
	ensureOutDir(outPath)
	if err := writeFileAtomic(outPath, []byte(body), 0644); err != nil {
		return 0, fmt.Errorf("写入角色 DDL 失败: %v", err)
	}
	logx.Logf("角色 DDL 输出: %s（%d 个角色）", outPath, nRoles)
	reportSink.add(integrity.ExportReportEntry{
		Table: "pg_catalog.pg_authid", Format: "ddl", Rows: int64(nRoles),
		File: outPath, Bytes: util.StatSize(outPath), ElapsedMs: util.NowMs() - startMs,
		PageSize: o.PageSize, Encoding: currentTextEncoding(),
	})
	return int64(len(body)), nil
}

// exportLargeObjects：main 集成入口——校验、收集、写盘（-o 目录/文件；无 -o 走 stdout）
// 返回大对象数；同时写 report 条目与导入脚本（import_lob.sh）
func exportLargeObjects(o *config.Options) (int, error) {
	dbDir := resolveDbDir(o)
	if dbDir == "" {
		return 0, fmt.Errorf("--large-objects 需要数据库目录（位置参数目录或 --datadir+--db-oid）")
	}
	applyAutoEncoding(o, dbDir) // v1.0.46：大对象文本按库编码解码
	version := catalog.DetectPgVersion(dbDir)
	if version == 0 {
		version = 12
	}
	isKB := catalog.IsKingbaseDatadir(dbDir)
	filter := objects.ParseLargeObjectOIDs(o.LargeObjectOIDs)
	// v1.2.28 修复（审计 #10）：输入非空但没有任何合法项（如 "12345 67890" 漏
	// 逗号）时 ParseLargeObjectOIDs 返回空 map，而过滤条件 `len(filter) > 0 &&
	// !filter[loid]` 对空 map 等价于「不过滤」→ 反而导出全部大对象，与注释
	// 「全部拼错时导出 0 个对象」相反。显式报错中止。
	if strings.TrimSpace(o.LargeObjectOIDs) != "" && len(filter) == 0 {
		return 0, fmt.Errorf("--large-object-oids %q 没有任何合法 OID（多个用英文逗号分隔），拒绝导出以避免意外导出全部大对象", o.LargeObjectOIDs)
	}
	if err := objects.PreflightLargeObjectRelationDecryptor(o, dbDir, o.PageSize); err != nil {
		return 0, err
	}
	entries, err := objects.CollectLargeObjects(o, dbDir, version, isKB, o.PageSize, filter)
	if err != nil {
		return 0, err
	}
	// v1.0.62（P2-7）：超限对象的 hex 正文溢写在临时文件里，收尾即删
	defer objects.CleanupLargeObjectSpill(entries)
	roleNames := catalog.BuildRoleNameMap(dbDir)
	startMs := util.NowMs()
	outPath := ""
	var n int
	if o.Output != "" {
		// v1.0.59 修复（P0-2）：o.Output 为具体文件时是数据导出保留路径，
		// 大对象 SQL 一律落到其所在目录下的固定文件名，不再 O_TRUNC 覆盖数据文件
		outPath = auxOutputPath(o, "large_objects.sql")
		// v1.0.59 修复（P0-3）：输出路径与数据保留路径冲突即拒绝
		if err := guardOutputAgainstSource(outPath, auxOutputSources(o, outPath)...); err != nil {
			return 0, err
		}
		ensureOutDir(outPath)
		// v1.4.2 修复（审计 P2-14）：辅助产物同样原子写。
		var werr error
		var nn int64
		nn, werr = writeStreamAtomic(outPath, 0644, func(w io.Writer) (int64, error) {
			c, werr := objects.WriteLargeObjectsSQL(w, entries, roleNames)
			return int64(c), werr
		})
		n = int(nn)
		if werr != nil {
			return 0, fmt.Errorf("写入输出文件失败: %v", werr)
		}
		if o.Verbose {
			logx.Logf("输出到: %s", outPath)
		}
	} else {
		var werr error
		n, werr = objects.WriteLargeObjectsSQL(os.Stdout, entries, roleNames)
		if werr != nil {
			return 0, werr
		}
	}
	if o.Verbose {
		logx.Logf("完成，共输出 %d 个大对象", n)
	}
	// report 条目 + 导入脚本
	reportSink.add(integrity.ExportReportEntry{
		Table: "pg_catalog.large_objects", Format: "sql", Rows: int64(n), BadBlocks: 0,
		File: outPath, Bytes: util.StatSize(outPath), Checksum: "",
		ElapsedMs: util.NowMs() - startMs, PageSize: o.PageSize, Encoding: currentTextEncoding(),
	})
	if o.ImportScript != "none" && outPath != "" {
		if err := makeImportScript(o, &engine.TableMeta{Schema: "pg_catalog", RelName: "large_objects"}, outPath, "sql", nil, ""); err != nil {
			return 0, err
		}
	}
	return n, nil
}
