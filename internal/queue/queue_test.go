package queue

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/ledger"
)

func setupStation(t *testing.T) *config.Station {
	t.Helper()
	dir := t.TempDir()
	old := config.StateDir
	config.StateDir = dir
	t.Cleanup(func() { config.StateDir = old })
	return &config.Station{ID: "example", Name: "Example"}
}

func readJSONLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]map[string]any, 0)
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("bad json line %q: %v", line, err)
		}
		out = append(out, entry)
	}
	return out
}

func TestPushFirstWriterWinsAndLabelExistsFirst(t *testing.T) {
	st := setupStation(t)
	uri := "http://navidrome/rest/stream?id=abc123"
	ok, err := Push(st, uri, "  Artist - Title  ")
	if err != nil || !ok {
		t.Fatalf("first push: ok=%v err=%v", ok, err)
	}
	label, _ := os.ReadFile(st.QueueLabelFile())
	if string(label) != "Artist - Title\n" {
		t.Fatalf("label=%q", label)
	}
	body, _ := os.ReadFile(st.QueueFile())
	if string(body) != uri+"\n" {
		t.Fatalf("queue=%q", body)
	}
	ok, err = Push(st, "other", "Other")
	if err != nil || ok {
		t.Fatalf("second push should be refused: ok=%v err=%v", ok, err)
	}
	if got := Queued(st); got != "Artist - Title" {
		t.Fatalf("queued=%q", got)
	}
}

func TestReplaceDisplacesAndClear(t *testing.T) {
	st := setupStation(t)
	old := "annotate:liq_amplify=\"-2.0 dB\":http://navidrome/rest/stream?id=oldid"
	if _, err := Push(st, old, "Old"); err != nil {
		t.Fatal(err)
	}
	displaced, err := Replace(st, "http://navidrome/rest/stream?id=newid", "New")
	if err != nil {
		t.Fatal(err)
	}
	if displaced != "oldid" {
		t.Fatalf("displaced=%q", displaced)
	}
	if got := Queued(st); got != "New" {
		t.Fatalf("queued=%q", got)
	}
	Clear(st)
	if _, err := os.Stat(st.QueueFile()); err != nil {
		t.Fatalf("clear should overwrite, not unlink: %v", err)
	}
	body, _ := os.ReadFile(st.QueueFile())
	if len(body) != 0 {
		t.Fatalf("queue body=%q", body)
	}
	if _, err := os.Stat(st.QueueLabelFile()); !os.IsNotExist(err) {
		t.Fatalf("label should be removed")
	}
	if got := Queued(st); got != "" {
		t.Fatalf("queued after clear=%q", got)
	}
	Clear(st) // no-op when absent
}

func TestSplitTitle(t *testing.T) {
	if a, s := SplitTitle("  Artist - Song - Extended  "); a != "Artist" || s != "Song - Extended" {
		t.Fatalf("got %q %q", a, s)
	}
	if a, s := SplitTitle("  Just a title  "); a != "" || s != "Just a title" {
		t.Fatalf("got %q %q", a, s)
	}
	if a, s := SplitTitle(""); a != "" || s != "" {
		t.Fatalf("got %q %q", a, s)
	}
}

func TestRecordWritesHistoryAndTrimKeepsTail(t *testing.T) {
	st := setupStation(t)
	if err := Record(st, "id1", "Title", "Artist", "dj", "why"); err != nil {
		t.Fatal(err)
	}
	rows := readJSONLines(t, st.HistoryFile())
	if len(rows) != 1 {
		t.Fatalf("rows=%v", rows)
	}
	row := rows[0]
	if row["id"] != "id1" || row["title"] != "Title" || row["artist"] != "Artist" ||
		row["source"] != "dj" || row["why"] != "why" {
		t.Fatalf("row=%v", row)
	}
	if _, ok := row["t"].(string); !ok {
		t.Fatalf("missing timestamp")
	}
	// Trim with tiny limits keeps only the newest lines.
	path := filepath.Join(t.TempDir(), "trim.jsonl")
	content := "t1\nt2\nt3\nt4\nt5\nt6\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	trim(path, 3, 10)
	got, _ := os.ReadFile(path)
	if string(got) != "t4\nt5\nt6\n" {
		t.Fatalf("trimmed=%q", got)
	}
	// Under the byte cap it is left alone.
	if err := os.WriteFile(path, []byte("a\nb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	trim(path, 1, 100)
	got, _ = os.ReadFile(path)
	if string(got) != "a\nb\n" {
		t.Fatalf("unexpected rewrite=%q", got)
	}
}

func TestRecordPickDetailAndOmission(t *testing.T) {
	st := setupStation(t)
	longStrategy := strings.Repeat("x", 30)
	top := make([]map[string]any, 70)
	for i := range top {
		top[i] = map[string]any{"id": i}
	}
	penalties := make([]string, 15)
	for i := range penalties {
		penalties[i] = "p"
	}
	err := RecordPick(st, "a", "x", "One", "the ranker", "listening (page open)", map[string]any{
		"strategy":       longStrategy,
		"coverage":       0.81,
		"score":          2.8,
		"post":           2.1,
		"ceiling":        3.0,
		"year":           2003,
		"artist_rank":    3,
		"candidates":     120,
		"penalty_detail": map[string]any{"year": 0.6004, "transition": 0.1},
		"year_escape":    true,
		"penalties":      penalties,
		"top":            top,
	})
	if err != nil {
		t.Fatal(err)
	}
	rows := readJSONLines(t, st.PicksFile())
	if len(rows) != 1 {
		t.Fatalf("rows=%v", rows)
	}
	entry := rows[0]
	if entry["strategy"] != strings.Repeat("x", 24) {
		t.Errorf("strategy=%v", entry["strategy"])
	}
	if entry["coverage"] != 0.81 || entry["score"] != 2.8 || entry["post"] != 2.1 ||
		entry["ceiling"] != 3.0 || entry["year"].(float64) != 2003 ||
		entry["artist_rank"].(float64) != 3 || entry["candidates"].(float64) != 120 {
		t.Errorf("numeric fields wrong: %v", entry)
	}
	pd := entry["penalty_detail"].(map[string]any)
	if pd["year"] != 0.6 || pd["transition"] != 0.1 {
		t.Errorf("penalty_detail=%v", pd)
	}
	if entry["year_escape"] != true {
		t.Errorf("year_escape=%v", entry["year_escape"])
	}
	if len(entry["penalties"].([]any)) != 12 {
		t.Errorf("penalties not truncated: %d", len(entry["penalties"].([]any)))
	}
	if len(entry["top"].([]any)) != 64 {
		t.Errorf("top not truncated: %d", len(entry["top"].([]any)))
	}

	// Without detail only the pick itself is logged.
	if err := RecordPick(st, "b", "y", "Two", "random", "", nil); err != nil {
		t.Fatal(err)
	}
	rows = readJSONLines(t, st.PicksFile())
	second := rows[len(rows)-1]
	for _, key := range []string{"strategy", "coverage", "score", "top"} {
		if _, ok := second[key]; ok {
			t.Errorf("unexpected key %q in %v", key, second)
		}
	}
	if len(second) != 6 {
		t.Errorf("entry keys=%v", second)
	}
}

func TestRecentCollapsesReannounceAndGrowsTail(t *testing.T) {
	st := setupStation(t)
	write := func(rows []map[string]any) {
		path := st.HistoryFile()
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		var b strings.Builder
		for _, row := range rows {
			data, _ := json.Marshal(row)
			b.Write(data)
			b.WriteByte('\n')
		}
		if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write([]map[string]any{
		{"t": ledger.UTCStamp(1700000000), "id": "a", "artist": "A", "title": "same", "source": "dj"},
		{"t": ledger.UTCStamp(1700000030), "id": "a", "artist": "A", "title": "same", "source": "dj"},
	})
	got := Recent(st, 2)
	if len(got) != 1 || got[0]["id"] != "a" {
		t.Fatalf("reannounce not collapsed: %v", got)
	}
	// Far enough apart are two real plays.
	write([]map[string]any{
		{"t": ledger.UTCStamp(1700000000), "id": "a", "artist": "A", "title": "same", "source": "dj"},
		{"t": ledger.UTCStamp(1700000300), "id": "a", "artist": "A", "title": "same", "source": "dj"},
	})
	got = Recent(st, 2)
	if len(got) != 2 {
		t.Fatalf("far reannounce should remain: %v", got)
	}

	// Growth: each title appears twice close together, so the last 10 lines only
	// hold 5 real plays; recent(6) must widen the tail to find 6.
	rows := make([]map[string]any, 0, 12)
	for i := 0; i < 6; i++ {
		title := "T" + string(rune('0'+i))
		for j := 0; j < 2; j++ {
			rows = append(rows, map[string]any{
				"t": ledger.UTCStamp(1700000000 + float64(i*40+j*20)), "id": title,
				"artist": "A", "title": title, "source": "dj",
			})
		}
	}
	write(rows)
	got = Recent(st, 6)
	if len(got) != 6 || got[0]["id"] != "T0" || got[5]["id"] != "T5" {
		t.Fatalf("growth failed: %v", got)
	}
	ids := RecentIDs(st, 6)
	if len(ids) != 6 {
		t.Fatalf("ids=%v", ids)
	}
	if _, ok := ids["T0"]; !ok {
		t.Fatalf("ids=%v", ids)
	}
}
