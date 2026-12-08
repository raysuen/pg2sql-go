// v1.4.3（三审 E3）：verdict=fail 必须驱动进程退出码（Run 返回 1）。
package app

import (
	"path/filepath"
	"testing"

	"pg2sql/internal/config"
	"pg2sql/internal/integrity"
)

func TestV143VerdictFailSetsExitCodeFlag(t *testing.T) {
	resetRunState()
	reportSink.add(integrity.ExportReportEntry{Table: "public.t", Format: "error", Error: "boom"})
	writeReport(&config.Options{Report: true, ReportPath: filepath.Join(t.TempDir(), "report.json")})
	if !verdictFailed.Load() {
		t.Fatal("verdict=fail 未置位退出码标志")
	}

	resetRunState()
	reportSink.add(integrity.ExportReportEntry{Table: "public.t", Format: "sql", Rows: 1})
	writeReport(&config.Options{Report: true, ReportPath: filepath.Join(t.TempDir(), "report.json")})
	if verdictFailed.Load() {
		t.Fatal("verdict!=fail 不得置位退出码标志")
	}
	resetRunState()
}

// TestV143VerdictFailWithoutReport：v1.4.3（六审 C1）。未开 --report 时
// fail 级证据（坏页/TOAST 损坏/失败条目）同样必须反映到退出码；正常导出
// 不得误置位（空集 fail 分支仅对导出模式生效——本测试用正常条目验证）。
func TestV143VerdictFailWithoutReport(t *testing.T) {
	resetRunState()
	reportSink.add(integrity.ExportReportEntry{Table: "public.t", Format: "sql", Rows: 1, BadBlocks: 2})
	writeReport(&config.Options{})
	if !verdictFailed.Load() {
		t.Fatal("无 --report 时坏页应置位退出码标志（数据不完整不得 rc=0）")
	}

	resetRunState()
	reportSink.add(integrity.ExportReportEntry{Table: "public.t", Format: "sql", Rows: 1})
	writeReport(&config.Options{})
	if verdictFailed.Load() {
		t.Fatal("无 --report 时正常导出不得置位退出码标志")
	}
	resetRunState()
}
