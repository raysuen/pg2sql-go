// Author: raysuen
package app

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"pg2sql/internal/config"
	"pg2sql/internal/engine"
	"pg2sql/internal/integrity"
	"pg2sql/internal/logx"
	"sort"
	"strconv"
	"strings"
)

// singleFileArg：位置参数是否为"单文件"（裸数据文件）而非数据库目录。
// 目录 → false（可走 --full-schema/--large-objects 独立分支）；文件 → true（需 --table-name 解析列信息）。
// v1.0.55 B2：路径不存在此前无条件按"单文件"处理（注释声称按扩展形态兜底，实现并未判断），
// 结合 --datadir 时 catalog 解析成功但表文件路径错 → 静默导出 0 行、退出码 0（实测 fsm 文件
// 与无效位置参数两种场景均复现）。不存在的路径没有任何合法解释，直接硬报错（对齐 --schema
// 等参数错误的"硬报错"语义）。
func singleFileArg(o *config.Options) bool {
	if o.DataFile == "" {
		return false
	}
	if fi, err := os.Stat(o.DataFile); err == nil {
		return !fi.IsDir()
	}
	logx.ErrorExit(fmt.Sprintf("位置参数路径不存在: %s（若为数据库目录请检查拼写；单文件模式请指向 base/<oid>/<relfilenode> 表数据文件；fsm/vm 为辅助文件不能作为输入）", o.DataFile))
	return true
}

func resolveClusterRoot(o *config.Options) string {
	if o == nil {
		return ""
	}
	if o.Datadir != "" {
		return o.Datadir
	}
	if o.DataFile == "" {
		return ""
	}
	if root, _, ok := config.ParseTblspcPath(o.DataFile); ok && root != "" {
		return root
	}
	cur := o.DataFile
	if fi, err := os.Stat(cur); err != nil || !fi.IsDir() {
		cur = filepath.Dir(cur)
	}
	for range 6 {
		if fi, err := os.Stat(cur); err == nil && fi.IsDir() {
			if _, err := os.Stat(filepath.Join(cur, "PG_VERSION")); err == nil {
				return cur
			}
			if _, err := os.Stat(filepath.Join(cur, "base")); err == nil {
				for _, marker := range []string{"global/pg_filenode.map", "global/sys_filenode.map"} {
					if _, err := os.Stat(filepath.Join(cur, marker)); err == nil {
						return cur
					}
				}
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return ""
}

func resolveDbDir(o *config.Options) string {
	if o.Datadir != "" {
		if o.DBOID != 0 {
			return filepath.Join(o.Datadir, "base", strconv.Itoa(o.DBOID))
		}
		return o.Datadir
	}
	if o.DataFile != "" {
		// 表空间路径（pg_tblspc/sys_tblspc 前缀）→ 数据根 + dboid，自动发现 catalog
		// v1.0.62 修复（P2-3）：不再回写 o.DBOID（批量 --jobs 共享 Options，写 = 数据竞态），
		// 直接用解析出的 dboid 拼库目录。
		if root, dboid, ok := config.ParseTblspcPath(o.DataFile); ok && root != "" {
			return filepath.Join(root, "base", strconv.Itoa(dboid))
		}
		// 数据文件可能是 base/<dboid>/<rel> 或 base/<dboid> 或 datadir
		d := filepath.Dir(o.DataFile)
		if fi, err := os.Stat(o.DataFile); err == nil && fi.IsDir() {
			return o.DataFile
		}
		if fi, err := os.Stat(d); err == nil && fi.IsDir() {
			// 检查 d 是否为数据库目录（含 1247/1259）
			if _, err := os.Stat(filepath.Join(d, "1259")); err == nil {
				return d
			}
			if _, err := os.Stat(filepath.Join(d, "1247")); err == nil {
				return d
			}
			// 可能是 datadir/base/<dboid> 的父级
			if _, err := os.Stat(filepath.Join(d, "global")); err == nil {
				return d
			}
		}
		// 向上找
		cur := filepath.Dir(o.DataFile)
		for range 4 {
			if _, err := os.Stat(filepath.Join(cur, "1259")); err == nil {
				return cur
			}
			if _, err := os.Stat(filepath.Join(cur, "PG_VERSION")); err == nil {
				return filepath.Join(cur, "base", strconv.Itoa(o.DBOID))
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	return ""
}

// sanitizeFileComponent：把标识符（schema/表名）转成安全的单层文件名组件。
// v1.0.60 修复（P2-12）：schema/表名来自目标库目录（可被构造），此前直接拼进
// 输出路径，名称里带 "/" 或 ".." 时可写出 -o 目录之外（甚至覆盖数据目录文件）。
func sanitizeFileComponent(s string) string {
	if s == "" {
		return "_"
	}
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '%', '.', '/', '\\', 0:
			// 百分号本身也必须编码，保证编码结果可逆且不会与字面 %2E 等碰撞。
			b.WriteByte('%')
			b.WriteByte(hexDigits[byte(r)>>4])
			b.WriteByte(hexDigits[byte(r)&0x0f])
		default:
			if r < 0x20 || r == 0x7f {
				b.WriteByte('%')
				b.WriteByte(hexDigits[byte(r)>>4])
				b.WriteByte(hexDigits[byte(r)&0x0f])
			} else {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

// resolveOutputPath：解析 --output 目标路径（对齐 Python _resolve_output_path）
//   - output 以 / 结尾或已是目录 → <目录>/<schema>.<table>.<ext>
//   - output 带任意扩展名 → 视为完整文件路径直接使用
//   - 否则 → 视为文件前缀，追加 .<ext>
func resolveOutputPath(output string, tm *engine.TableMeta, fileType string) string {
	ext := "txt"
	switch fileType {
	case "sql":
		ext = "sql"
	case "ddl":
		ext = "ddl"
	case "csv":
		ext = "csv"
	}
	// v1.0.60（P2-12）：文件名组件消毒，防 ../ 穿越
	base := sanitizeFileComponent(tm.Schema) + "." + sanitizeFileComponent(tm.RelName) + "." + ext
	if strings.HasSuffix(output, "/") {
		return filepath.Join(output, base)
	}
	if fi, err := os.Stat(output); err == nil && fi.IsDir() {
		return filepath.Join(output, base)
	}
	if filepath.Ext(output) != "" {
		return output
	}
	return output + "." + ext
}

// dedupAndCheckTasks：批量任务按 OID/名称去重，并预检主产物与独立 DDL 产物路径。
// 必须在派发 goroutine 前完成，避免 --jobs 并发写同一文件。
func dedupAndCheckTasks(o *config.Options, tasks []*engine.TableMeta) ([]*engine.TableMeta, error) {
	tasks = dedupeTableTasks(tasks)
	if len(tasks) > 1 && o.Toast != "" {
		return nil, fmt.Errorf("--toast 只能用于单表导出；批量模式会自动按各表的 reltoastrelid 定位 TOAST，不能共用同一文件")
	}
	if err := validateTaskOutputs(o, tasks); err != nil {
		return nil, err
	}
	return tasks, nil
}

func dedupeTableTasks(tasks []*engine.TableMeta) []*engine.TableMeta {
	seen := make(map[string]bool, len(tasks))
	out := make([]*engine.TableMeta, 0, len(tasks))
	for _, tm := range tasks {
		if tm == nil {
			continue
		}
		key := tableMetaKey(tm)
		if tm.OID != 0 {
			key = fmt.Sprintf("oid:%d", tm.OID)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, tm)
	}
	return out
}

func validateTaskOutputs(o *config.Options, tasks []*engine.TableMeta) error {
	if o.Output == "" {
		return nil
	}
	fileType := "sql"
	if o.Data {
		fileType = "csv"
		if o.TextFormat {
			fileType = "txt"
		}
	} else if o.DDL && !o.SQL && !o.Count && !o.Deleted && !o.OnlyDeleted {
		fileType = "ddl"
	}
	used := make(map[string]string, len(tasks)*2)
	for _, tm := range tasks {
		if tm == nil {
			continue
		}
		paths := []string{resolveOutputPath(o.Output, tm, fileType)}
		if o.DDL && (o.SQL || o.Data || o.Count || o.Deleted || o.OnlyDeleted) {
			paths = append(paths, resolveOutputPath(o.Output, tm, "ddl"))
		}
		for _, path := range paths {
			abs, err := filepath.Abs(path)
			if err != nil {
				abs = path
			}
			if prev, ok := used[abs]; ok {
				return fmt.Errorf("输出路径冲突: %s 与 %s 都写入 %s", prev, tm.FullName(), path)
			}
			used[abs] = tm.FullName()
		}
	}
	return nil
}

// ddlOutputPath：根据数据文件路径推导 DDL 独立文件路径，保证与数据文件不碰撞。
//   - 常规：同主名换 .ddl 后缀（x.csv → x.ddl）
//   - v1.0.49 修复（G2）：-o x.ddl 且 --ddl --data 时 outPath 本身就是 .ddl，
//     兜底路径再次碰撞 → DDL 与数据写同一文件互相覆盖。改用 x.schema.ddl。
func ddlOutputPath(outPath string) string {
	ddlPath := strings.TrimSuffix(outPath, filepath.Ext(outPath)) + ".ddl"
	if ddlPath == outPath {
		ddlPath = strings.TrimSuffix(outPath, ".ddl") + ".schema.ddl"
	}
	return ddlPath
}

// 系统 schema 前缀（错误提示时过滤，避免刷屏）
// v1.0.62（P3）：口径统一到 integrity.IsSystemSchemaTable，避免"批量过滤"
// 与"坏块归属统计"用两套名单（系统表坏块被算到用户 verdict → 假阳性 fail）。
func isSystemSchema(name string) bool {
	if strings.IndexByte(name, '.') < 0 {
		return true // 无 schema 前缀（如 relfilenode 数字键）视为系统
	}
	return integrity.IsSystemSchemaTable(name)
}

func listTableNames(tables map[string]*engine.TableMeta) string {
	names := make([]string, 0)
	user := make([]string, 0)
	for n := range tables {
		if isSystemSchema(n) {
			names = append(names, n)
		} else {
			user = append(user, n)
		}
	}
	sort.Strings(user)
	sort.Strings(names)
	if len(user) > 0 {
		return strings.Join(user, ", ") + " (另有 " + strconv.Itoa(len(names)) + " 张系统表)"
	}
	return strings.Join(names, ", ")
}

// ensureOutDir：为输出文件创建父目录（-o 深路径场景）。
// v1.2.20（冗余清理）：此前同样的 `filepath.Dir + 判空 + MkdirAll` 在 export/
// objects/schema/report 共 7 处重复。创建失败保持静默——真正的失败会在写文件
// 时报错（与原各处行为一致，不改变错误路径）。
func ensureOutDir(path string) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		os.MkdirAll(dir, 0755)
	}
}

// createOutputTemp：在目标同目录创建临时文件（v1.4.2，审计 P2-14）。
// 同目录才能保证 rename 原子（跨文件系统 rename 会失败）。
// writeStreamAtomic：以「同目录临时文件 → fsync → rename」方式写出辅助产物
// （v1.4.2，审计 P2-14）。fn 返回写入字节数；失败时临时文件被清理，目标文件
// 保持不变。
func writeStreamAtomic(path string, mode os.FileMode, fn func(io.Writer) (int64, error)) (int64, error) {
	registerExportOutput(path)
	if outputIsSpecial(path) {
		// 设备、FIFO 等特殊文件只能直接写；rename 会替换设备节点或破坏管道语义。
		f, err := os.OpenFile(path, os.O_WRONLY, mode)
		if err != nil {
			return 0, err
		}
		n, werr := fn(f)
		cerr := f.Close()
		if werr != nil {
			return n, werr
		}
		if cerr != nil {
			return n, cerr
		}
		return n, nil
	}
	f, tmp, err := createOutputTemp(path)
	if err != nil {
		return 0, err
	}
	n, werr := fn(f)
	if werr != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return n, werr
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return n, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return n, err
	}
	finalMode := mode
	if fi, err := os.Stat(path); err == nil && fi.Mode().IsRegular() {
		finalMode = fi.Mode().Perm()
	}
	if err := os.Chmod(tmp, finalMode); err != nil {
		_ = os.Remove(tmp)
		return n, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return n, err
	}
	return n, nil
}

// writeFileAtomic：字节切片的原子写封装；所有写出路径统一登记供报告冲突守卫使用。
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	_, err := writeStreamAtomic(path, mode, func(w io.Writer) (int64, error) {
		n, err := w.Write(data)
		return int64(n), err
	})
	return err
}

// outputIsSpecial：目标已存在且不是普通文件（/dev/null、FIFO 等）。
func outputIsSpecial(outPath string) bool {
	fi, err := os.Stat(outPath)
	return err == nil && !fi.Mode().IsRegular()
}

func createOutputTemp(outPath string) (*os.File, string, error) {
	dir := filepath.Dir(outPath)
	if dir == "" {
		dir = "."
	}
	f, err := os.CreateTemp(dir, ".pg2sql-out-*")
	if err != nil {
		return nil, "", err
	}
	return f, f.Name(), nil
}
