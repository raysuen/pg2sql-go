// v1.4.6（十二审 P1-5）导入脚本引号回归：文件名含单引号时必须按 SQL
// 单引号字面量双写转义，且生成的 sh 脚本语法合法。
package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"pg2sql/internal/config"
	"pg2sql/internal/engine"
	"pg2sql/internal/integrity"
)

func assertShellSyntax(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("sh", "-n", path).CombinedOutput(); err != nil {
		t.Fatalf("生成的脚本语法非法: %v\n%s", err, out)
	}
}

func TestImportScriptQuotesSingleQuoteFilenames(t *testing.T) {
	dir := t.TempDir()
	o := &config.Options{ImportScript: "csv", Header: true}
	tm := &engine.TableMeta{Schema: "public", RelName: "t"}
	out := filepath.Join(dir, "o'brien.csv")
	if err := os.WriteFile(out, []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := makeImportScript(o, tm, out, "csv", nil, ""); err != nil {
		t.Fatalf("生成导入脚本失败: %v", err)
	}
	sh := filepath.Join(dir, "import_o'brien.sh")
	b, err := os.ReadFile(sh)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "o''brien.csv") {
		t.Fatalf("\\copy 文件名未按 SQL 字面量转义:\n%s", b)
	}
	assertShellSyntax(t, sh)
}

func TestImportAllScriptQuotesSingleQuoteFilenames(t *testing.T) {
	dir := t.TempDir()
	entries := []integrity.ExportReportEntry{
		{Table: "public.t", Format: "csv", File: filepath.Join(dir, "we'ird.csv")},
		{Table: "public.d", Format: "txt", File: filepath.Join(dir, "d'v.txt")},
	}
	if err := makeImportAllScript(dir, entries, true, ",", nil); err != nil {
		t.Fatalf("生成批量导入脚本失败: %v", err)
	}
	sh := filepath.Join(dir, "import_all.sh")
	b, err := os.ReadFile(sh)
	if err != nil {
		t.Fatal(err)
	}
	content := string(b)
	if !strings.Contains(content, "we''ird.csv") || !strings.Contains(content, "d''v.txt") {
		t.Fatalf("批量脚本文件名未按 SQL 字面量转义:\n%s", content)
	}
	assertShellSyntax(t, sh)
}
