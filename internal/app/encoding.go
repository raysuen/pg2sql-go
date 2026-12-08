// Author: raysuen
package app

import (
	"os"
	"path/filepath"
	"pg2sql/internal/catalog"
	"pg2sql/internal/charset"
	"pg2sql/internal/config"
	"pg2sql/internal/engine"
	"pg2sql/internal/logx"
	"strconv"
	"strings"
)

func currentTextEncoding() string { return charset.CurTextEncoding() }

// encName3state：内部编码名 → 三态探测名（utf8/gbk）；其余编码不参与表级覆盖。
func encName3state(enc string) string {
	switch normalizeEncoding(enc) {
	case "utf-8":
		return "utf8"
	case "gbk":
		return "gbk"
	}
	return ""
}

// refineTableEncoding：表级编码精化（v1.0.52 引入，v1.0.54 改为双向）。
// 缺陷背景：applyAutoEncoding 的库级 UTF8 回退（catalog.ProbeDirUtf8Ratio）只采样
// 全库最大的 3 个数据文件——同库的历史 GBK/UTF8 大表会挤占采样名额，导致
// 实存另一种编码的目标表按库级判定解码，整表中文乱码。
//
// v1.0.54 修复 C4：原实现只在「库级判 GBK、本表实存 UTF8」这一方向覆盖，
// 且库级一旦被判成 UTF8 就完全跳过精化——混合存储库（既有 UTF8 字节表又有真 GBK
// 表）里真 GBK 表会被整表解成 Latin-1 乱码，退出码 0 且无告警。现改为双向：
// 用目标表自身数据文件的「多页投票」判定（probeFileEncodingMajority），
// 只要与库级判定不一致就按表覆盖，并对两种方向都给出明确提示。
func refineTableEncoding(o *config.Options, dbDir string, tm *engine.TableMeta, tablePath string, ps int) {
	if tm.EncOverride != "" || o.EncBase == "" {
		return
	}
	if !(o.Encoding == "" || o.Encoding == "auto") || dbDir == "" || !catalog.IsKingbaseDatadir(dbDir) {
		return
	}
	base3 := encName3state(o.EncBase)
	if base3 == "" {
		return // 库级既非 utf8 也非 gbk（如 EUC_CN/LATIN1），不参与三态精化
	}
	fi, err := os.Stat(tablePath)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() < 1024 {
		return
	}
	// v1.2.7 修复（F2-1）：疑似加密表跳过表级精化。
	// 加密页（表级/表空间级透明加密）字节分布近似随机，投票结论无意义：实测一页
	// 噪声即可命中 GBK 特征，把 UTF8 表的中文整表按 GBK 解码成乱码，退出码 0 且
	// 无告警，只有 md5 比对才能发现。此处直接跳过并提示，交由 --encoding 显式决定。
	if engine.SuspectCipherTable(tablePath, ps) {
		logx.Logf("提示: 表 %s 数据页呈密文特征（疑透明加密表），已跳过表级编码精化；如导出中文乱码请用 --encoding 显式指定", tm.FullName())
		return
	}
	v := charset.ProbeFileEncodingVote(tablePath, ps)
	if v.Enc == "" {
		// v1.2.7（F2-2）：单票/占比不足不再覆盖库级判定，只提示人工确认。
		if v.WinEnc != "" && v.WinEnc != base3 {
			logx.Logf("警告: 表 %s 仅 %d/%d 页呈 %s 特征（库级判定 %s），证据不足未采用；如导出中文乱码请用 --encoding %s 强制",
				tm.FullName(), v.WinVotes, v.Total, strings.ToUpper(v.WinEnc), strings.ToUpper(base3), v.WinEnc)
		}
		return
	}
	if v.Enc == base3 {
		return
	}
	tm.EncOverride = v.Enc
	// v1.2.7：提示升级为警告——该判定会改变导出内容（整表解码方式），
	// 属于「静默改数据」级别，级别低于警告容易被日志淹没。
	logx.Logf("警告: 表 %s 数据字节呈 %s 特征（库级判定 %s，%d/%d 页），已按 %s 解码——该判定会改变导出内容，如非预期请用 --encoding 强制",
		tm.FullName(), strings.ToUpper(v.Enc), strings.ToUpper(base3), v.WinVotes, v.Total, strings.ToUpper(v.Enc))
}

// applyAutoEncoding：自动编码探测并使生效（v1.0.46 抽取为公共函数）。
//
// 旧实现只在"单表导出"主流程内做探测，而 --tables/--all-tables/--schema 批量导出、
// --full-schema、--large-objects 走各自的入口函数，从未设置库编码 → 非 UTF-8 库
// （EUC_CN/LATIN1/GBK...）在批量模式下按默认 UTF-8 解码失败后逐字节 latin-1 兜底，
// 中文全部变乱码（实测 PG17 EUC_CN 库 t_gbk 表：'金仓中文测试EUC编码' → '½ð²ÖÖÐÎĲâÊÔEUC±àÂë'）。
//
// 优先级：--encoding 显式指定（已在 main 提前 setTextEncoding）> 库声明编码 > 单文件字节特征兜底。
func applyAutoEncoding(o *config.Options, dbDir string) {
	if o.Encoding != "" && o.Encoding != "auto" {
		return
	}
	root, dboid := config.ResolveDataRootAndDBOID(o)
	if dboid == 0 {
		dboid = o.DBOID
	}
	if dbDir != "" {
		if v, err := strconv.Atoi(filepath.Base(dbDir)); err == nil {
			dboid = v // 位置参数 base/<oid> 模式以目录名优先
		}
	}
	enc := ""
	if root != "" && dboid != 0 {
		enc = catalog.DetectDatabaseEncoding(root, dboid)
	}
	if enc == "" && o.DataFile != "" {
		// v1.0.44 边界①：脱离数据根的单文件模式（拷出文件直接导出）——
		// 读不到 pg_database 声明，对该文件末尾一页做三态字节特征分类兜底，
		// 避免"无提示默认 UTF8 → GBK 库乱码"（V8 实存 UTF8 → utf8；V9 实存 GBK → gbk）。
		if fi, err := os.Stat(o.DataFile); err == nil && !fi.IsDir() {
			// v1.0.60 修复（P1-5）：ProbeFileEncoding 要求 pageSize>=8192，单文件模式
			// 默认 PageSize=0 → 恒返 "unknown"，v1.0.44 的自动识别特性实际失效，
			// 且 unknown 污染编码基线。先探页大小；unknown 不写入编码链（保持默认 UTF-8 + 告警）。
			ps := o.PageSize
			if ps <= 0 {
				ps = engine.ProbePageSize(o.DataFile)
			}
			pe := charset.ProbeFileEncoding(o.DataFile, ps)
			if pe == "utf8" || pe == "gbk" {
				charset.SetTextEncoding(pe)
				logx.Logf("提示: 无法读取库编码声明（单文件模式），按数据字节特征使用 %s（如非预期可用 --encoding 强制）", pe)
				enc = pe
			} else {
				logx.Logf("警告: 无法确认库编码（单文件模式），默认按 UTF-8 处理；如乱码请用 --encoding gbk/utf8 强制")
			}
		}
	}
	if enc == "" {
		// v1.4.3（五审 P1）：目录模式探测失败（只拷了 base/<oid>、global/1262 缺失，
		// 或 datadir 无 global/）时，旧实现静默按 UTF-8 导出——非 UTF-8 库
		// （GBK/EUC_CN/Latin1 等）整库乱码且无任何提示。与单文件模式口径对齐，
		// 至少给出告警让用户可用 --encoding 强制。位置参数是库目录时 DataFile
		// 保存的就是目录路径，不能只按 DataFile=="" 判定目录模式。
		isDir := o.DataFile == ""
		if !isDir {
			if fi, err := os.Stat(o.DataFile); err == nil && fi.IsDir() {
				isDir = true
			}
		}
		if isDir && (dbDir != "" || root != "") {
			where := "数据根目录"
			if root != "" {
				where = filepath.Join(root, "global")
			}
			logx.Logf("警告: 无法读取库编码声明（%s），默认按 UTF-8 处理；若目标库为 GBK/EUC_CN/Latin1 等编码，导出会乱码，请用 --encoding 强制", where)
		}
		return
	}
	// v1.0.42：声明非 UTF8 时做字节特征校验（金仓"标 GBK 实存 UTF8"场景自动回退）；
	// 该回退只对金仓有意义——PG 在写入时已按库编码转换，声明即真实，不应推翻。
	if enc != "utf8" && dbDir != "" && catalog.IsKingbaseDatadir(dbDir) {
		if catalog.ProbeDirUtf8Ratio(dbDir, o.PageSize) {
			logx.Logf("提示: 库声明编码 %s 但数据字节呈 UTF8 特征，已自动切换 UTF8（如非预期可用 --encoding %s 强制）", enc, enc)
			enc = "utf8"
		}
	}
	charset.SetTextEncoding(normalizeEncoding(enc))
	if o.Verbose {
		logx.Logf("库编码: %s", currentTextEncoding())
	}
}

func normalizeEncoding(enc string) string {
	// v1.2.6（P3）：委托 charset.NormalizeEncodingName（新增 euc_cn 等下划线别名），
	// 消除两处映射各自维护的漂移风险。
	return charset.NormalizeEncodingName(enc)
}
