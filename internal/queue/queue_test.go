package queue

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/ledger"
	"github.com/rxavier/spica/internal/subsonic"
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

func TestRecordHistoryCarriesPickEscapeFlags(t *testing.T) {
	st := setupStation(t)
	if err := RecordPick(st, "t1", "Title", "Artist", "Ranker", "", map[string]any{
		"year_escape": true, "style_escape": true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := Record(st, "t1", "Title", "Artist", "picker", "Ranker"); err != nil {
		t.Fatal(err)
	}
	if err := Record(st, "t2", "Other", "Artist", "fallback_rotation", ""); err != nil {
		t.Fatal(err)
	}
	rows := readJSONLines(t, st.HistoryFile())
	if len(rows) != 2 {
		t.Fatalf("rows=%v", rows)
	}
	if rows[0]["year_escape"] != true || rows[0]["style_escape"] != true {
		t.Fatalf("pick airing lost escape flags: %v", rows[0])
	}
	if _, ok := rows[1]["year_escape"]; ok {
		t.Fatalf("rotation airing inherited escape flags: %v", rows[1])
	}
}

func TestRecordOffAirAndRecentOffAirFilter(t *testing.T) {
	st := setupStation(t)
	if err := Record(st, "t1", "One", "A", "picker", "Ranker"); err != nil {
		t.Fatal(err)
	}
	if err := RecordOffAir(st, "t2", "Two", "B", "fallback_rotation", "", true, false); err != nil {
		t.Fatal(err)
	}
	if err := RecordOffAir(st, "t3", "Three", "C", "picker", "Ranker", false, true); err != nil {
		t.Fatal(err)
	}
	if err := MarkBoundary(st, "t3"); err != nil {
		t.Fatal(err)
	}
	if err := Record(st, "t4", "Four", "D", "picker", "Ranker"); err != nil {
		t.Fatal(err)
	}
	rows := readJSONLines(t, st.HistoryFile())
	if len(rows) != 4 || rows[0]["offair"] != nil || rows[1]["offair"] != true ||
		rows[1]["year_escape"] != true || rows[1]["style_escape"] != nil ||
		rows[2]["offair"] != true || rows[2]["boundary"] != true {
		t.Fatalf("history rows = %v", rows)
	}
	offAir, err := RecentOffAirE(st, 10)
	if err != nil || len(offAir) != 2 || offAir[0]["id"] != "t2" || offAir[1]["id"] != "t3" {
		t.Fatalf("off-air recent = %v, %v", offAir, err)
	}
	live, err := RecentLiveE(st, 10)
	if err != nil || len(live) != 3 || live[0]["id"] != "t1" ||
		live[1]["id"] != "t3" || live[2]["id"] != "t4" {
		t.Fatalf("live recent = %v, %v", live, err)
	}
	if recent := Recent(st, 10); len(recent) != 4 {
		t.Fatalf("combined recent = %v", recent)
	}
}

func TestPushAfterClearReusesTheEmptySlot(t *testing.T) {
	st := setupStation(t)
	if ok, err := Push(st, "http://subsonic/rest/stream?id=abc123", "Artist - Title"); err != nil || !ok {
		t.Fatalf("first push: ok=%v err=%v", ok, err)
	}
	if err := Clear(st); err != nil {
		t.Fatal(err)
	}
	if got := Queued(st); got != "" {
		t.Fatalf("cleared queue label = %q", got)
	}
	if ok, err := Push(st, "http://subsonic/rest/stream?id=def456", "Next"); err != nil || !ok {
		t.Fatalf("push after clear: ok=%v err=%v", ok, err)
	}
	if got := Queued(st); got != "Next" {
		t.Fatalf("queued label after clear = %q", got)
	}
}

func TestPushFirstWriterWinsAndLabelExistsFirst(t *testing.T) {
	st := setupStation(t)
	uri := "http://subsonic/rest/stream?id=abc123"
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
	old := "annotate:liq_amplify=\"-2.0 dB\":http://subsonic/rest/stream?id=oldid"
	if _, err := Push(st, old, "Old"); err != nil {
		t.Fatal(err)
	}
	displaced, err := Replace(st, "http://subsonic/rest/stream?id=newid", "New")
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
	line := NowLine("track-id", "Artist", "Song")
	if id, a, s := SplitNowLine(line); id != "track-id" || a != "Artist" || s != "Song" {
		t.Fatalf("SplitNowLine(%q) = %q %q %q", line, id, a, s)
	}
	if a, s := SplitTitle(line); a != "Artist" || s != "Song" {
		t.Fatalf("SplitTitle with id = %q %q", a, s)
	}
}

func TestRecordWritesHistoryAndTrimKeepsTail(t *testing.T) {
	st := setupStation(t)
	if err := Record(st, "id1", "Title", "Artist", "picker", "why"); err != nil {
		t.Fatal(err)
	}
	rows := readJSONLines(t, st.HistoryFile())
	if len(rows) != 1 {
		t.Fatalf("rows=%v", rows)
	}
	row := rows[0]
	if row["id"] != "id1" || row["title"] != "Title" || row["artist"] != "Artist" ||
		row["source"] != "picker" || row["why"] != "why" {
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
		"style_escape":   true,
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
	if entry["style_escape"] != true {
		t.Errorf("style_escape=%v", entry["style_escape"])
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
		{"t": ledger.UTCStamp(1700000000), "id": "a", "artist": "A", "title": "same", "source": "picker"},
		{"t": ledger.UTCStamp(1700000030), "id": "a", "artist": "A", "title": "same", "source": "picker"},
	})
	got := Recent(st, 2)
	if len(got) != 1 || got[0]["id"] != "a" {
		t.Fatalf("reannounce not collapsed: %v", got)
	}
	// Distinct ids with the same artist/title are two plays, not a reannounce.
	write([]map[string]any{
		{"t": ledger.UTCStamp(1700000000), "id": "a1", "artist": "A", "title": "same", "source": "picker"},
		{"t": ledger.UTCStamp(1700000010), "id": "a2", "artist": "A", "title": "same", "source": "picker"},
	})
	got = Recent(st, 2)
	if len(got) != 2 || got[0]["id"] != "a1" || got[1]["id"] != "a2" {
		t.Fatalf("distinct duplicate rows collapsed: %v", got)
	}
	// A boundary flag on a collapsed reannounce survives on the kept entry.
	write([]map[string]any{
		{"t": ledger.UTCStamp(1700000000), "id": "a", "artist": "A", "title": "same", "source": "fallback_rotation"},
		{"t": ledger.UTCStamp(1700000010), "id": "a", "artist": "A", "title": "same", "source": "fallback_rotation", "boundary": true},
	})
	got = Recent(st, 2)
	if len(got) != 1 || got[0]["boundary"] != true {
		t.Fatalf("boundary lost on collapse: %v", got)
	}
	// Far enough apart are two real plays.
	write([]map[string]any{
		{"t": ledger.UTCStamp(1700000000), "id": "a", "artist": "A", "title": "same", "source": "picker"},
		{"t": ledger.UTCStamp(1700000300), "id": "a", "artist": "A", "title": "same", "source": "picker"},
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
				"artist": "A", "title": title, "source": "picker",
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

func TestConcurrentPushHasOneWinner(t *testing.T) {
	st := setupStation(t)
	const writers = 32
	start := make(chan struct{})
	var wg sync.WaitGroup
	okCh := make(chan string, writers)
	errCh := make(chan error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			id := fmt.Sprintf("id-%02d", i)
			label := fmt.Sprintf("Label %02d", i)
			ok, err := Push(st, "http://n/rest/stream?id="+id, label)
			if err != nil {
				errCh <- err
				return
			}
			if ok {
				okCh <- id
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(okCh)
	close(errCh)
	for err := range errCh {
		t.Fatalf("push: %v", err)
	}
	if len(okCh) != 1 {
		t.Fatalf("expected exactly one winning push, got %d", len(okCh))
	}
	winner := <-okCh
	body, err := os.ReadFile(st.QueueFile())
	if err != nil {
		t.Fatal(err)
	}
	if got := subsonic.SongID(strings.TrimSpace(string(body))); got != winner {
		t.Fatalf("queue id = %q, want %q", got, winner)
	}
	label, err := os.ReadFile(st.QueueLabelFile())
	if err != nil {
		t.Fatal(err)
	}
	wantLabel := "Label " + strings.TrimPrefix(winner, "id-")
	if got := strings.TrimSpace(string(label)); got != wantLabel {
		t.Fatalf("queue label = %q, want %q", got, wantLabel)
	}
}

func TestConcurrentSlotOperationsStayConsistent(t *testing.T) {
	st := setupStation(t)
	labels := map[string]string{}
	const workers = 40
	var wg sync.WaitGroup
	start := make(chan struct{})
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			id := fmt.Sprintf("id-%02d", i)
			label := fmt.Sprintf("Label %02d", i)
			uri := "http://n/rest/stream?id=" + id
			switch i % 5 {
			case 0, 1:
				if _, err := Push(st, uri, label); err != nil {
					errCh <- err
				}
			case 2, 3:
				if _, err := Replace(st, uri, label); err != nil {
					errCh <- err
				}
			case 4:
				Clear(st)
			}
			_ = Queued(st)
		}(i)
	}
	for i := 0; i < workers; i++ {
		labels[fmt.Sprintf("id-%02d", i)] = fmt.Sprintf("Label %02d", i)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("slot operation: %v", err)
	}
	body, err := os.ReadFile(st.QueueFile())
	if err != nil {
		t.Fatal(err)
	}
	id := subsonic.SongID(strings.TrimSpace(string(body)))
	if id == "" {
		if _, err := os.Stat(st.QueueLabelFile()); !os.IsNotExist(err) {
			t.Fatalf("empty slot left a label file: %v", err)
		}
		return
	}
	label, err := os.ReadFile(st.QueueLabelFile())
	if err != nil {
		t.Fatalf("queue has %s but label: %v", id, err)
	}
	if got := strings.TrimSpace(string(label)); got != labels[id] {
		t.Fatalf("queue label = %q, want %q for %s", got, labels[id], id)
	}
}
