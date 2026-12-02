// v1.3.0（五审项1+3）：默认模式 o.SQL 归一化单测。
// 默认模式（未给格式旗标）产物是 SQL INSERT，解析尾必须归一化 o.SQL=true，
// 使分区父表展开分支与删除行标记提示对齐显式 --sql；纯 --ddl / --count /
// csv / text 保持各自的专属路径不受归一化影响。
package cli

import (
	"os"
	"path/filepath"
	"testing"
)

// stubPositional：ParseArgs 要求一个位置参数（数据目录）。
func stubPositional(t *testing.T) string {
	t.Helper()
	d := filepath.Join(t.TempDir(), "data")
	os.MkdirAll(d, 0755)
	return d
}

func TestV130DefaultModeNormalizesSQL(t *testing.T) {
	o := ParseArgs([]string{stubPositional(t)})
	if !o.SQL {
		t.Fatal("默认模式应归一化 o.SQL=true（产物本来就是 INSERT）")
	}
}

func TestV130DeletedDefaultNormalizesSQL(t *testing.T) {
	o := ParseArgs([]string{stubPositional(t), "--deleted"})
	if !o.SQL {
		t.Fatal("默认模式 + --deleted 应归一化 o.SQL=true（删除行走 SQL 标记通道）")
	}
}

func TestV130DataTextCsvNotNormalized(t *testing.T) {
	cases := [][]string{
		{stubPositional(t), "--data"},
		{stubPositional(t), "--text"},
		{stubPositional(t), "--format", "csv"},
		{stubPositional(t), "--format", "text"},
	}
	for _, args := range cases {
		o := ParseArgs(args)
		if o.SQL {
			t.Fatalf("%v 不应归一化 o.SQL（数据格式专属路径）", args)
		}
	}
}

func TestV130PureDDLNotNormalized(t *testing.T) {
	o := ParseArgs([]string{stubPositional(t), "--ddl"})
	if o.SQL {
		t.Fatal("纯 --ddl 走 ddl 专属分支（fileType=ddl），不应归一化 o.SQL")
	}
}

func TestV130PureCountNotNormalized(t *testing.T) {
	o := ParseArgs([]string{stubPositional(t), "--count"})
	if o.SQL {
		t.Fatal("纯 --count 走多叶子逐叶统计分支，不应归一化 o.SQL")
	}
}

func TestV130FormatSQLExplicit(t *testing.T) {
	o := ParseArgs([]string{stubPositional(t), "--format", "sql"})
	if !o.SQL {
		t.Fatal("--format sql 应 o.SQL=true")
	}
}

func TestV143NumericArgumentBounds(t *testing.T) {
	for _, tc := range []struct {
		flag string
		val  string
		want string
	}{
		{"--db-oid", "0", "--db-oid"},
		{"--db-oid", "4294967296", "--db-oid"},
		{"--limit", "-1", "--limit"},
		{"--page-size", "12288", "--page-size"},
		{"--parallel", "1000000000", "--parallel"},
		{"--batch-rows", "0", "--batch-rows"},
		{"--jobs", "-2", "--jobs"},
		{"--delimiter", `\n`, "换行或回车"},
		{"--delimiter", `\r`, "换行或回车"},
		{"--delimiter", "\n", "换行或回车"},
		{"--delimiter", "\r", "换行或回车"},
	} {
		t.Run(tc.flag+tc.val, func(t *testing.T) {
			mustExit(t, []string{"f", tc.flag, tc.val}, tc.want)
		})
	}
	mustNotExit(t, []string{"f", "--db-oid", "16385", "--limit", "0", "--page-size", "32768", "--parallel", "1", "--batch-rows", "1000000", "--jobs", "1024"})
}
