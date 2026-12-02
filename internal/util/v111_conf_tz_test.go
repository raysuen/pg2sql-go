// Author: raysuen
package util

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestV111ConfTimezoneLastWins：B15 回归——同一 conf 内 timezone 多次赋值时，
// PG 语义为「后出现的覆盖先出现的」。金仓镜像常见 initdb 写 UTC + 运维追加 Asia/Shanghai，
// 旧实现取首个匹配 → mysql 模式 timestamp 导出整体 -8 小时且静默。
func TestV111ConfTimezoneLastWins(t *testing.T) {
	dir := t.TempDir()
	conf := "" +
		"#timezone = 'Europe/London'\n" +
		"log_timezone = 'UTC'\n" +
		"timezone = 'UTC'\n" +
		"timezone = 'Asia/Shanghai'\n"
	if err := os.WriteFile(filepath.Join(dir, "kingbase.conf"), []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	off, ok := ParseConfTimezone(dir)
	if !ok {
		t.Fatal("ParseConfTimezone 未解析出 timezone")
	}
	if want := int64(8 * 3600 * 1000000); off != want {
		t.Errorf("offset = %d, want %d（应取最后一个赋值 Asia/Shanghai，而非首个 UTC）", off, want)
	}
}

// TestV111ConfTimezoneAutoOverride：kingbase.auto.conf（ALTER SYSTEM）优先级高于主 conf。
func TestV111ConfTimezoneAutoOverride(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "kingbase.conf"), []byte("timezone = 'UTC'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "kingbase.auto.conf"), []byte("timezone = 'Asia/Tokyo'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	off, ok := ParseConfTimezone(dir)
	if !ok {
		t.Fatal("ParseConfTimezone 未解析出 timezone")
	}
	if want := int64(9 * 3600 * 1000000); off != want {
		t.Errorf("offset = %d, want %d（auto.conf 覆盖主 conf）", off, want)
	}
}

// TestV111ConfTimezoneFromSubdir：dbDir 为 <datadir>/base/<oid> 时需向上回溯找到 conf。
func TestV111ConfTimezoneFromSubdir(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "base", "16069")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "kingbase.conf"), []byte("timezone = 'UTC'\ntimezone = 'Asia/Shanghai'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	off, ok := ParseConfTimezone(sub)
	if !ok {
		t.Fatal("ParseConfTimezone 未能从 base/<oid> 向上回溯到 conf")
	}
	if want := int64(8 * 3600 * 1000000); off != want {
		t.Errorf("offset = %d, want %d", off, want)
	}
}

func writeConfTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertConfTimezone(t *testing.T, dir, wantName string, wantOffset int64) {
	t.Helper()
	name, ok := ParseConfTimezoneName(dir)
	if !ok || name != wantName {
		t.Fatalf("ParseConfTimezoneName = %q, %v; want %q", name, ok, wantName)
	}
	off, ok := ParseConfTimezone(dir)
	if !ok || off != wantOffset {
		t.Fatalf("ParseConfTimezone = %d, %v; want %d", off, ok, wantOffset)
	}
}

func TestConfTimezoneIncludeOverridesMain(t *testing.T) {
	dir := t.TempDir()
	writeConfTestFile(t, filepath.Join(dir, "kingbase.conf"), "timezone = 'Asia/Tokyo'\ninclude = 'timezone.conf'\n")
	writeConfTestFile(t, filepath.Join(dir, "timezone.conf"), "timezone = 'UTC'\n")
	assertConfTimezone(t, dir, "UTC", 0)
}

func TestConfTimezoneIncludeUsesInlineOrder(t *testing.T) {
	dir := t.TempDir()
	writeConfTestFile(t, filepath.Join(dir, "kingbase.conf"),
		"timezone = 'UTC'\ninclude = 'child.conf'\ntimezone = 'Asia/Shanghai'\n")
	writeConfTestFile(t, filepath.Join(dir, "child.conf"),
		"timezone = 'Asia/Tokyo'\ntimezone = 'Europe/London'\n")
	assertConfTimezone(t, dir, "Asia/Shanghai", 8*3600*1000000)
}

func TestConfTimezoneIncludeDirLexicalOrder(t *testing.T) {
	dir := t.TempDir()
	writeConfTestFile(t, filepath.Join(dir, "kingbase.conf"), "timezone = 'Asia/Shanghai'\ninclude_dir = 'conf.d/*'\n")
	writeConfTestFile(t, filepath.Join(dir, "conf.d", "10-first.conf"), "timezone = 'Asia/Tokyo'\n")
	writeConfTestFile(t, filepath.Join(dir, "conf.d", "20-second.conf"), "timezone = 'UTC'\n")
	writeConfTestFile(t, filepath.Join(dir, "conf.d", "ignored.txt"), "timezone = 'Asia/Seoul'\n")
	writeConfTestFile(t, filepath.Join(dir, "conf.d", ".00-hidden.conf"), "timezone = 'Asia/Seoul'\n")
	writeConfTestFile(t, filepath.Join(dir, "conf.d", "15-directory.conf", "nested.conf"), "timezone = 'Asia/Seoul'\n")
	assertConfTimezone(t, dir, "UTC", 0)
}

func TestConfTimezoneIncludeDirWithoutWildcard(t *testing.T) {
	dir := t.TempDir()
	writeConfTestFile(t, filepath.Join(dir, "kingbase.conf"), "timezone = 'Asia/Tokyo'\ninclude_dir = 'conf.d'\n")
	writeConfTestFile(t, filepath.Join(dir, "conf.d", "10-first.conf"), "timezone = 'UTC'\n")
	writeConfTestFile(t, filepath.Join(dir, "conf.d", ".hidden.conf"), "timezone = 'Asia/Seoul'\n")
	assertConfTimezone(t, dir, "UTC", 0)
}

func TestConfTimezoneNestedIncludeRelativeToContainingFile(t *testing.T) {
	dir := t.TempDir()
	writeConfTestFile(t, filepath.Join(dir, "kingbase.conf"), "include 'nested dir/first.conf'\n")
	writeConfTestFile(t, filepath.Join(dir, "nested dir", "first.conf"), "include 'second#file.conf'\n")
	writeConfTestFile(t, filepath.Join(dir, "nested dir", "second#file.conf"), "TIMEZONE \"Asia/Tokyo\" # inline comment\n")
	assertConfTimezone(t, dir, "Asia/Tokyo", 9*3600*1000000)
}

func TestConfTimezoneMissingIncludePreservesLastValid(t *testing.T) {
	dir := t.TempDir()
	writeConfTestFile(t, filepath.Join(dir, "kingbase.conf"),
		"timezone = 'Asia/Tokyo'\ninclude = 'missing.conf'\ninclude_if_exists = 'also-missing.conf'\ninclude_dir = 'no-match/*.conf'\ntimezone = 'Not/A_Timezone'\n")
	assertConfTimezone(t, dir, "Asia/Tokyo", 9*3600*1000000)
	name, ok := lastTimezoneNameInFile(filepath.Join(dir, "kingbase.conf"))
	if !ok || name != "Asia/Tokyo" {
		t.Fatalf("lastTimezoneNameInFile = %q, %v", name, ok)
	}
	if got, ok := lastTimezoneInFile(filepath.Join(dir, "kingbase.conf")); !ok || got != 9*3600*1000000 {
		t.Fatalf("lastTimezoneInFile = %d, %v", got, ok)
	}
}

func TestConfTimezoneIncludeCycleDoesNotHang(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "kingbase.conf")
	writeConfTestFile(t, main, "timezone = 'Asia/Tokyo'\ninclude = 'child.conf'\n")
	writeConfTestFile(t, filepath.Join(dir, "child.conf"), "timezone = 'UTC'\ninclude = 'kingbase.conf'\n")

	type result struct {
		name string
		off  int64
		ok   bool
	}
	done := make(chan result, 1)
	go func() {
		name, ok := ParseConfTimezoneName(dir)
		off, _ := ParseConfTimezone(dir)
		done <- result{name, off, ok}
	}()
	select {
	case got := <-done:
		if !got.ok || got.name != "UTC" || got.off != 0 {
			t.Fatalf("cyclic include result = %+v; want UTC", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cyclic include did not terminate")
	}
}

func TestConfTimezoneIncludeDepthLimit(t *testing.T) {
	dir := t.TempDir()
	writeConfTestFile(t, filepath.Join(dir, "kingbase.conf"), "timezone = 'Asia/Tokyo'\ninclude = 'chain/0.conf'\n")
	for i := 0; i < 40; i++ {
		writeConfTestFile(t, filepath.Join(dir, "chain", fmt.Sprintf("%d.conf", i)),
			fmt.Sprintf("include = '%d.conf'\n", i+1))
	}
	writeConfTestFile(t, filepath.Join(dir, "chain", "40.conf"), "timezone = 'UTC'\n")
	assertConfTimezone(t, dir, "Asia/Tokyo", 9*3600*1000000)
}
