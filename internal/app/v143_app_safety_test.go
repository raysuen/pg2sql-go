package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"pg2sql/internal/config"
	"pg2sql/internal/integrity"
)

func TestV143CatalogJSONCannotBeOutputOrReport(t *testing.T) {
	dir := t.TempDir()
	catalog := filepath.Join(dir, "meta.json")
	if err := os.WriteFile(catalog, []byte("catalog-source"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := guardOutputAgainstSource(catalog, catalog); err == nil {
		t.Fatal("catalog JSON accepted as data/DDL output")
	}
	resetExportPathRegistry()
	t.Cleanup(resetExportPathRegistry)
	if err := guardReportPath(catalog, &config.Options{CatalogJSON: catalog}); err == nil {
		t.Fatal("catalog JSON accepted as report output")
	}
	b, err := os.ReadFile(catalog)
	if err != nil || string(b) != "catalog-source" {
		t.Fatalf("catalog source changed: %q, %v", b, err)
	}
}

func TestV143AtomicOutputPreservesPrivateMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.sql")
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(path, []byte("new"), 0644); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0600 {
		t.Fatalf("existing private output mode widened to %o", got)
	}
}

func TestV143EmptyExportInvalidatesStaleImportScript(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "import_all.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho stale\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := makeImportAllScript(dir, nil, false, ",", nil); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "echo stale") || !strings.Contains(string(b), "exit 1") {
		t.Fatalf("stale success script remains: %s", b)
	}
	if err := exec.Command("/bin/sh", path).Run(); err == nil {
		t.Fatal("empty export script must fail")
	}
}

func TestV143DecodeDegradationAndAllMissingAffectVerdict(t *testing.T) {
	skips := []integrity.SkipEntry{{Reason: "value_decode_degraded"}}
	if got := integrity.BuildVerdict(integrity.ReportSummary{TablesTotal: 1}, nil, nil, skips); got.Level != "warn" {
		t.Fatalf("decode degradation verdict = %+v", got)
	}
	skips = []integrity.SkipEntry{{Reason: "named_missing"}}
	if got := integrity.BuildVerdict(integrity.ReportSummary{TablesSkipped: 2}, nil, nil, skips); got.Level != "fail" {
		t.Fatalf("all-missing export verdict = %+v", got)
	}
	if got := integrity.BuildVerdict(integrity.ReportSummary{TablesTotal: 1, TablesSkipped: 1}, nil, nil, skips); got.Level != "warn" {
		t.Fatalf("partial named export verdict = %+v", got)
	}
}

func TestV143FailedEntriesDoNotProduceSuccessScript(t *testing.T) {
	dir := t.TempDir()
	entries := []integrity.ExportReportEntry{{Table: "t", File: filepath.Join(dir, "t.sql"), Format: "sql", Error: "bad page"}}
	if err := makeImportAllScript(dir, entries, false, ",", nil); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "import_all.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "exit 1") || strings.Contains(string(b), "t.sql") {
		t.Fatalf("failed entry produced import step: %s", b)
	}
}
