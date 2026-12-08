package ddl

import (
	"strings"
	"testing"
)

// v1.4.7 修复（B5-1）：CHECK 的 BatchMode DO 块曾用固定 $pg2sql$ 标签，
// 表达式里出现同名字面量时 DO 体被提前截断（PG18 实测报 unterminated
// quoted string）。标签必须按 body 内容避让。
func TestV147DollarQuoteAvoidsCollision(t *testing.T) {
	if got := dollarQuote("plain body"); got != "$pg2sql$" {
		t.Errorf("无冲突时应回退默认标签, got %q", got)
	}
	for _, body := range []string{
		"CHECK (v <> '$pg2sql$')",
		"$pg2sql$ $pg2sql1$ $pg2sql2$",
	} {
		tag := dollarQuote(body)
		if strings.Contains(body, tag) {
			t.Errorf("标签 %q 仍出现在 body %q 中", tag, body)
		}
	}
}
