package queue

import (
	"testing"
)

func TestMarkSkippedAndLatestUnskipped(t *testing.T) {
	st := setupStation(t)
	if err := Record(st, "t1", "One", "A", "dj", "Ranker"); err != nil {
		t.Fatal(err)
	}
	if err := Record(st, "t2", "Two", "B", "dj", "Ranker"); err != nil {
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
