// Package util 提供 pg2sql 各模块共用的小工具（文件、时间、时区、脱敏）。
// Author: raysuen
package util

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// FileExists 常规文件存在性判断（TDE 钱包/密钥文件探测用）。
func FileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

// StatSize 文件字节数（不存在/错误返回 0）。
func StatSize(p string) int64 {
	if p == "" {
		return 0
	}
	if fi, err := os.Stat(p); err == nil {
		return fi.Size()
	}
	return 0
}

// NowMs 当前毫秒时间戳。
func NowMs() int64 {
	return time.Now().UnixMilli()
}

// MaskKey 密钥脱敏（加密参数日志用）。
// v1.0.62 修复（P3）：旧实现按字节切 s[:2]，中文密钥（3 字节/字）会被切成
// 半截 UTF-8 序列，日志里出现非法字节（终端显示乱码，某些采集链路会截断/改写）。
func MaskKey(s string) string {
	r := []rune(s)
	if len(r) <= 2 {
		return "***"
	}
	return string(r[:2]) + "***"
}

// ParseTZOffset 解析时区表示为微秒偏移。支持 ±HH:MM / ±HHMM / ±HH、
// 常见 IANA 时区名表，其它 IANA 名用 zoneinfo 推算 2000-01-01 偏移（实例固定时区近似）。
func ParseTZOffset(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '+' || s[0] == '-') {
		sign := int64(1)
		if s[0] == '-' {
			sign = -1
		}
		body := s[1:]
		var h, m int
		var err error
		switch len(body) {
		case 5: // ±HH:MM
			// v1.0.49 修复（C1）：Atoi 错误此前被忽略，"+ab:cd" 被当 (0,0) 静默接受为 UTC
			h, err = strconv.Atoi(body[:2])
			if err != nil || body[2] != ':' {
				return 0, false
			}
			m, err = strconv.Atoi(body[3:])
			if err != nil {
				return 0, false
			}
		case 4: // ±HHMM
			h, err = strconv.Atoi(body[:2])
			if err != nil {
				return 0, false
			}
			m, err = strconv.Atoi(body[2:])
			if err != nil {
				return 0, false
			}
		case 1, 2: // ±HH
			h, err = strconv.Atoi(body)
			if err != nil {
				return 0, false
			}
		default:
			return 0, false
		}
		if h < 0 || h > 14 || m < 0 || m > 59 {
			return 0, false
		}
		return sign * int64(h*3600+m*60) * 1000000, true
	}
	// v1.0.62 修复（P3）：改为"先 zoneinfo 再固定表"。
	// 旧顺序是固定表优先，而表里的欧美/大洋洲区域写的是**标准时**偏移，
	// 夏季数据会整体偏 1 小时（且永远不会走到 LoadLocation 的 DST 计算）。
	// 现在优先用系统 zoneinfo 按**当前**时点取偏移（贴近取证/导出时点），
	// 固定表只在容器缺 tzdata、LoadLocation 失败时兜底。
	if loc, err := time.LoadLocation(s); err == nil {
		t := time.Now().In(loc)
		_, offSec := t.Zone()
		return int64(offSec) * 1000000, true
	}
	// 兜底：无 DST 的常用区域（这些值全年恒定，可安全硬编码）。
	// v1.3.0（五审项5b）：偏移单位统一为**秒**。原表混用两种单位——
	// Kolkata/Kathmandu 写的是秒（19800/20700），其余写的是小时（8/9/...），
	// 出口统一 `v * 3600 * 1000000` 把 Kolkata 放大 3600 倍（+5:30 变 +3.26 年），
	// mysql 模式 timestamp/7954 整体错位且不报错。现全部写秒，出口只乘 1e6 转微秒。
	known := map[string]int64{
		"UTC": 0, "GMT": 0, "Etc/UTC": 0, "Etc/GMT": 0,
		"Asia/Shanghai": 8 * 3600, "Asia/Singapore": 8 * 3600, "Asia/Hong_Kong": 8 * 3600, "Asia/Taipei": 8 * 3600,
		"Asia/Manila": 8 * 3600, "Asia/Perth": 8 * 3600, "Asia/Macau": 8 * 3600,
		"Asia/Tokyo": 9 * 3600, "Asia/Seoul": 9 * 3600, "Asia/Yakutsk": 9 * 3600,
		"Asia/Kolkata": 5*3600 + 30*60, "Asia/Kathmandu": 5*3600 + 45*60,
		"Asia/Jakarta": 7 * 3600, "Asia/Bangkok": 7 * 3600, "Asia/Ho_Chi_Minh": 7 * 3600, "Asia/Vientiane": 7 * 3600,
		"Asia/Dubai": 4 * 3600, "Asia/Riyadh": 3 * 3600, "Europe/Moscow": 3 * 3600,
		"America/Sao_Paulo": -3 * 3600, "Australia/Brisbane": 10 * 3600, "Australia/Perth": 8 * 3600,
		"Pacific/Honolulu": -10 * 3600,
	}
	if v, ok := known[s]; ok {
		return v * 1000000, true
	}
	// 兜底（含夏令时的区域，取值按标准时；缺 tzdata 时最多差 1 小时，
	// 比直接判定"无法解析"更有用，故保留但不再优先于 zoneinfo）
	dstFallback := map[string]int64{
		"Europe/London": 0, "Europe/Paris": 1 * 3600, "Europe/Berlin": 1 * 3600, "Europe/Rome": 1 * 3600,
		"America/New_York": -5 * 3600, "America/Chicago": -6 * 3600, "America/Denver": -7 * 3600,
		"America/Los_Angeles": -8 * 3600, "Australia/Sydney": 10 * 3600, "Pacific/Auckland": 12 * 3600,
	}
	if v, ok := dstFallback[s]; ok {
		return v * 1000000, true
	}
	return 0, false
}

// ParseConfTimezone 从数据目录 conf 读取 timezone 参数并解析为偏移。
//
// v1.0.46 修复：dbDir 常常是 <datadir>/base/<dboid>（位置参数 / --datadir+--db-oid 场景），
// 旧实现只在 dbDir 本级找 kingbase.conf/postgresql.conf → 永远找不到 → 退回默认 UTC+8，
// 实例实际为 UTC 时 mysql 模式 timestamp 整体偏移 8 小时（实测 2024-06-15 12:34:57 → 20:34:57）。
// 改为像 detectPgVersion 一样逐级向上回溯，并兼容单/双引号、大小写与注释行。
//
// v1.1.1 修复（B15）：同一 conf 内 timezone 可能被多次赋值（initdb 先写 UTC、运维再追加
// Asia/Shanghai，金仓镜像常见），PG 语义为「后出现的覆盖先出现的」，旧实现取首个匹配
// → 实测 V9R1C2B14(mysql 模式) timestamp 导出整体 -8 小时且不报错。
// 现改为取最后一个可解析的赋值；kingbase.auto.conf / postgresql.auto.conf（ALTER SYSTEM 落盘）
// 优先级高于主 conf，先查 auto.conf。
func ParseConfTimezone(dbDir string) (int64, bool) {
	d, _ := filepath.Abs(dbDir)
	for range 6 {
		for _, name := range []string{"kingbase.auto.conf", "postgresql.auto.conf"} {
			if off, ok := lastTimezoneInFile(filepath.Join(d, name)); ok {
				return off, true
			}
		}
		for _, name := range []string{"kingbase.conf", "postgresql.conf", "sys_kingbase.conf"} {
			if off, ok := lastTimezoneInFile(filepath.Join(d, name)); ok {
				return off, true
			}
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	return 0, false
}

// lastTimezoneInFile 取配置展开后最后一个可解析的 timezone 赋值（后值覆盖前值）。
func lastTimezoneInFile(path string) (int64, bool) {
	s := timezoneConfScanner{active: make(map[string]bool), validate: ParseTZOffset}
	name, ok := s.walk(path, 0)
	if !ok {
		return 0, false
	}
	return ParseTZOffset(name)
}

// lastTimezoneNameInFile 取配置展开后最后一个有效 timezone 赋值的原始名称。
// 名称保持原样以加载完整时区规则，只用 ParseTZOffset 验证其有效性。
// include/include_if_exists/include_dir 按出现位置展开，被包含文件中的赋值参与覆盖顺序。
// v1.1.1：用于按 IANA 时区名加载完整时区规则（历史 LMT/DST 偏移），
// 固定偏移在 1901 年前与 1986-1991 中国夏令时期间会差 1 小时以内。
func lastTimezoneNameInFile(path string) (string, bool) {
	s := timezoneConfScanner{active: make(map[string]bool), validate: ParseTZOffset}
	return s.walk(path, 0)
}

const maxConfIncludeDepth = 32

// timezoneConfScanner 只跟踪 timezone；active 用于符号链接归一后的循环检测。
// validate 非 nil 时只接受可解析的时区，避免末尾无效赋值遮蔽此前的有效值。
type timezoneConfScanner struct {
	active   map[string]bool
	validate func(string) (int64, bool)
}

func (s *timezoneConfScanner) walk(path string, depth int) (string, bool) {
	if depth > maxConfIncludeDepth {
		return "", false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	canonical, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", false
	}
	if s.active[canonical] {
		return "", false
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return "", false
	}
	s.active[canonical] = true
	defer delete(s.active, canonical)

	var latest string
	found := false
	for _, line := range strings.Split(string(data), "\n") {
		key, value, ok := parseConfAssignment(line)
		if !ok {
			continue
		}
		switch key {
		case "timezone":
			if s.validate == nil {
				latest, found = value, true
			} else if _, valid := s.validate(value); valid {
				latest, found = value, true
			}
		case "include", "include_if_exists", "include_dir":
			includePath := value
			if !filepath.IsAbs(includePath) {
				includePath = filepath.Join(filepath.Dir(abs), includePath)
			}
			if key == "include_dir" {
				// 目录形式等价于目录/*；通配符形式按 PostgreSQL 规则过滤。
				if fi, err := os.Stat(includePath); err == nil && fi.IsDir() {
					includePath = filepath.Join(includePath, "*")
				}
				// filepath.Glob 按字典序返回；PG 同样按文件名排序处理通配符。
				matches, err := filepath.Glob(includePath)
				if err != nil {
					continue
				}
				for _, match := range matches {
					name := filepath.Base(match)
					// PG include_dir 忽略隐藏文件，并且只纳入 .conf 后缀；
					// 通配符可以缩小匹配范围，但不能绕过这两条规则。
					if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".conf") {
						continue
					}
					fi, err := os.Stat(match)
					if err != nil || !fi.Mode().IsRegular() {
						continue
					}
					if v, ok := s.walk(match, depth+1); ok {
						latest, found = v, true
					}
				}
			} else if v, ok := s.walk(includePath, depth+1); ok {
				latest, found = v, true
			}
		}
	}
	return latest, found
}

// parseConfAssignment 去除引号外注释并拆出 parameter [=] value。
// PG 配置行的等号可省略；值支持单/双引号、引号内 #、doubled quote 与反斜杠转义。
func parseConfAssignment(line string) (string, string, bool) {
	var quote byte
	escaped := false
	end := len(line)
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if quote != 0 {
			if c == '\\' {
				escaped = true
			} else if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '#':
			end = i
		}
		if end != len(line) {
			break
		}
	}
	if quote != 0 {
		return "", "", false
	}
	line = strings.TrimSpace(line[:end])
	if line == "" {
		return "", "", false
	}
	sep := strings.IndexAny(line, "= \t\r")
	if sep < 0 {
		return "", "", false
	}
	key := strings.ToLower(line[:sep])
	valueText := strings.TrimSpace(line[sep:])
	if strings.HasPrefix(valueText, "=") {
		valueText = strings.TrimSpace(valueText[1:])
	}
	value, ok := parseConfValue(valueText)
	if !ok || value == "" {
		return "", "", false
	}
	return key, value, true
}

func parseConfValue(value string) (string, bool) {
	if value == "" {
		return "", false
	}
	if value[0] != '\'' && value[0] != '"' {
		return value, true
	}
	quote := value[0]
	var out strings.Builder
	for i := 1; i < len(value); i++ {
		c := value[i]
		if c == '\\' && i+1 < len(value) {
			i++
			out.WriteByte(value[i])
			continue
		}
		if c == quote {
			if i+1 < len(value) && value[i+1] == quote {
				out.WriteByte(quote)
				i++
				continue
			}
			if strings.TrimSpace(value[i+1:]) != "" {
				return "", false
			}
			return out.String(), true
		}
		out.WriteByte(c)
	}
	return "", false
}

// ParseConfTimezoneName 从数据目录 conf 读取最后一个 timezone 赋值（原始字符串）。
func ParseConfTimezoneName(dbDir string) (string, bool) {
	d, _ := filepath.Abs(dbDir)
	for range 6 {
		for _, name := range []string{"kingbase.auto.conf", "postgresql.auto.conf",
			"kingbase.conf", "postgresql.conf", "sys_kingbase.conf"} {
			if v, ok := lastTimezoneNameInFile(filepath.Join(d, name)); ok {
				return v, true
			}
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	return "", false
}
func QuoteIdent(name string) string {
	if name == "" {
		return `""`
	}
	return "\"" + strings.ReplaceAll(name, "\"", "\"\"") + "\""
}
