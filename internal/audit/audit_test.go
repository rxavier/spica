package audit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadRecordsReportsCorruptLines(t *testing.T) {
	dir := t.TempDir()
	if _, err := loadRecords(dir); err == nil {
		t.Fatal("reading a directory succeeded")
	}
	path := filepath.Join(dir, "history.jsonl")
	if err := os.WriteFile(path, []byte("{\"id\":\"ok\"}\n{broken\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadRecords(path); err == nil || !strings.Contains(err.Error(), ":2:") {
		t.Fatalf("corrupt line error = %v", err)
	}
	if records, err := loadRecords(filepath.Join(dir, "missing.jsonl")); err != nil || len(records) != 0 {
		t.Fatalf("missing file = %v, %v", records, err)
	}
}
