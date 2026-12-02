// v1.4.3（六审 C3）：--count 与 --import-script 互斥。
package cli

import "testing"

func TestV143CountImportScriptExclusive(t *testing.T) {
	mustExit(t, []string{"--count", "--import-script", "auto", "-o", "/tmp/x"}, "--import-script")
	mustExit(t, []string{"--count", "--import-script", "sql", "-o", "/tmp/x"}, "--import-script")
	mustExit(t, []string{"--count", "--import-script", "csv", "-o", "/tmp/x"}, "--import-script")
	// 单独使用均合法；显式 none 不触发。
	mustNotExit(t, []string{"--count", "-o", "/tmp/x"})
	mustNotExit(t, []string{"--count", "--import-script", "none", "-o", "/tmp/x"})
	mustNotExit(t, []string{"--sql", "--import-script", "auto", "-o", "/tmp/x"})
}
