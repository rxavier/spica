package queue

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMarkSkippedAndLatestUnskipped(t *testing.T) {
	st := setupStation(t)
	if err := Record(st, "t1", "One", "A", "picker", "Ranker"); err != nil {
		t.Fatal(err)
	}
	if err := Record(st, "t2", "Two", "B", "picker", "Ranker"); err != nil {
		t.Fatal(err)
	}
	if err := MarkSkipped(st, "t2"); err != nil {
		t.Fatal(err)
	}
	rows := readJSONLines(t, st.HistoryFile())
	if len(rows) != 2 || rows[0]["skipped"] != nil || rows[1]["skipped"] != true {
		t.Fatalf("rows = %v", rows)
	}
	if got := LatestUnskippedID(st); got != "t1" {
		t.Fatalf("latest unskipped = %q", got)
	}
	if err := MarkSkipped(st, "missing"); err != nil {
		t.Fatal(err)
	}
	if got := LatestUnskippedID(st); got != "t1" {
		t.Fatalf("missing id changed latest unskipped: %q", got)
	}
}

func TestMarkSkippedMalformedTimestampOnlyMarksLatest(t *testing.T) {
	st := setupStation(t)
	if err := os.MkdirAll(filepath.Dir(st.HistoryFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	content := `{"t":"2026-01-01T00:00:00Z","id":"t1","title":"One","artist":"A","source":"picker"}` + "\n" +
		`{"t":"not-a-timestamp","id":"t1","title":"One","artist":"A","source":"picker"}` + "\n"
	if err := os.WriteFile(st.HistoryFile(), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := MarkSkipped(st, "t1"); err != nil {
		t.Fatal(err)
	}
	rows := readJSONLines(t, st.HistoryFile())
	if len(rows) != 2 {
		t.Fatalf("rows=%v", rows)
	}
	if rows[0]["skipped"] != nil || rows[1]["skipped"] != true {
		t.Fatalf("malformed timestamp rewrote older rows: %v", rows)
	}
}
