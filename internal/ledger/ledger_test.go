package ledger

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/config"
)

func tempStation(t *testing.T) *config.Station {
	t.Helper()
	dir := t.TempDir()
	old := config.StateDir
	config.StateDir = dir
	t.Cleanup(func() { config.StateDir = old })
	return &config.Station{ID: "example", Name: "Example"}
}

func stamp(secondsAgo float64) string {
	return UTCStamp(float64(time.Now().UnixNano())/1e9 - secondsAgo)
}

func writeLines(t *testing.T, path string, rows []map[string]any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, row := range rows {
		data, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(data)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestStampsRoundTripInUTC(t *testing.T) {
	raw := UTCStamp(1700000000)
	if raw != "2023-11-14T22:13:20Z" {
		t.Fatalf("unexpected stamp %q", raw)
	}
	if got := ParseStamp(raw); got == nil || *got != 1700000000 {
		t.Fatalf("round trip failed: %v", got)
	}
	if got := ParseStamp("2023-11-14T23:13:20+01:00"); got == nil || *got != 1700000000 {
		t.Fatalf("offset failed: %v", got)
	}
	if got := ParseStamp("not a stamp"); got != nil {
		t.Fatalf("expected nil, got %v", *got)
	}
	if got := ParseStamp(""); got != nil {
		t.Fatalf("expected nil, got %v", *got)
	}
}

func TestReadTailBackwardsAndPartialLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tail.txt")
	if lines, err := ReadTail(path, 5); err != nil || len(lines) != 0 {
		t.Fatalf("missing file: %v %v", lines, err)
	}
	content := strings.Join([]string{"l1", "l2", "l3", "l4", "l5"}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	lines, err := ReadTail(path, 2, 5)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(lines, ",") != "l4,l5" {
		t.Fatalf("got %v", lines)
	}
	// A trailing partial line is a record still being written.
	if err := os.WriteFile(path, []byte(content+"partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	lines, err = ReadTail(path, 2)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(lines, ",") != "l4,l5" {
		t.Fatalf("got %v", lines)
	}
	// Blank lines are skipped.
	if err := os.WriteFile(path, []byte("a\n\nb\n\nc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	lines, _ = ReadTail(path, 10)
	if strings.Join(lines, ",") != "a,b,c" {
		t.Fatalf("got %v", lines)
	}
}

func TestRecentPicksAndPickFor(t *testing.T) {
	st := tempStation(t)
	writeLines(t, PicksPath(st), []map[string]any{
		{"t": stamp(9000), "id": strings.Repeat("a", 22), "title": "x", "reason": "old"},
		{"t": stamp(6000), "id": strings.Repeat("b", 22), "title": "y", "reason": "middle"},
		{"t": stamp(60), "id": strings.Repeat("c", 22), "title": "Time Flies", "reason": "new"},
	})
	recent := RecentPicks(st, 2)
	if len(recent) != 2 || recent[0]["reason"] != "middle" || recent[1]["reason"] != "new" {
		t.Fatalf("unexpected picks %v", recent)
	}
	if got := PickFor(st, strings.Repeat("c", 22), ""); got["reason"] != "new" {
		t.Fatalf("id pick failed: %v", got)
	}
	if got := ReasonFor(st, "", "time flies"); got != "new" {
		t.Fatalf("title reason failed: %q", got)
	}
	if got := ReasonFor(st, "", "something else"); got != "" {
		t.Fatalf("unexpected reason %q", got)
	}
	if got := PickFor(st, strings.Repeat("b", 22), "time flies"); len(got) != 0 {
		t.Fatalf("different id with same title should not match: %v", got)
	}
}

func TestReadRecordsSkipsCorruptLines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.jsonl")
	content := "{\"a\":1}\nnot json\n{\"a\":2}\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	records := ReadRecords(path, 10)
	if len(records) != 2 || records[0]["a"].(float64) != 1 || records[1]["a"].(float64) != 2 {
		t.Fatalf("got %v", records)
	}
}

func TestReadRecordsEReportsReadErrors(t *testing.T) {
	dir := t.TempDir()
	if _, err := ReadRecordsE(dir, 10); err == nil {
		t.Fatal("reading a directory as a ledger succeeded")
	}
	if got := ReadRecords(dir, 10); len(got) != 0 {
		t.Fatalf("wrapper returned %v", got)
	}
}

func TestUTCStampTruncatesTowardFloor(t *testing.T) {
	if got := UTCStamp(1700000000.9); got != "2023-11-14T22:13:20Z" {
		t.Fatalf("got %q", got)
	}
	if got := UTCStamp(-0.1); got != "1969-12-31T23:59:59Z" {
		t.Fatalf("got %q", got)
	}
}
