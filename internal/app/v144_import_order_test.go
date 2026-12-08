// v1.4.4（八审 P1）：import_all.sh 角色 DDL 必须先于表 DDL。
//
// Docker 实库复现：角色条目（Table=pg_catalog.pg_authid）不在 taskOrder（仅用户表）
// 里，旧实现把它排到所有表之后 → 表/序列 OWNER TO、schema_objects GRANT 引用角色时
// 报 role does not exist（set -e 中止，rc!=0）。修复后角色负 rank 排首位。
package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pg2sql/internal/integrity"
)

func TestV144ImportAllRolesBeforeTables(t *testing.T) {
	dir := t.TempDir()
	entries := []integrity.ExportReportEntry{
		{Table: "s.t", File: filepath.Join(dir, "t.sql"), DDLFile: filepath.Join(dir, "t.ddl"), Format: "sql"},
		{Table: "pg_catalog.pg_authid", File: filepath.Join(dir, "roles.ddl"), Format: "ddl"},
		{Table: "pg_catalog.schema_objects", File: filepath.Join(dir, "schema_objects.ddl"), Format: "ddl"},
	}
	if err := makeImportAllScript(dir, entries, true, ",", []string{"s.t"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "import_all.sh"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	ir := strings.Index(s, "roles.ddl")
	it := strings.Index(s, "t.ddl")
	is := strings.Index(s, "schema_objects.ddl")
	if ir < 0 || it < 0 || is < 0 {
		t.Fatalf("脚本缺少必要导入行:\n%s", s)
	}
	if ir > it {
		t.Fatalf("角色 DDL 必须先于表 DDL（否则 OWNER/GRANT 报 role does not exist）:\n%s", s)
	}
	if it > is {
		t.Fatalf("schema_objects（视图/触发器/外键）应排表后:\n%s", s)
	}
}
