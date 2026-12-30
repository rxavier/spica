package plays

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/queue"
)

func setupStation(t *testing.T) *config.Station {
	t.Helper()
	dir := t.TempDir()
	old := config.StateDir
	config.StateDir = dir
	t.Cleanup(func() { config.StateDir = old })
	ResetObserved()
	SetLookup(nil)
	t.Cleanup(func() {
		SetLookup(nil)
		ResetObserved()
	})
	return &config.Station{ID: "example", Name: "Example"}
}

func lines(t *testing.T, st *config.Station) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(st.HistoryFile())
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
			t.Fatal(err)
		}
		out = append(out, entry)
	}
	return out
}

func titleLookup(fn func(artist, title string) (TrackInfo, bool)) LookupFuncs {
	return LookupFuncs{
		ByTitle: func(artist, title string) (TrackInfo, bool, error) {
			row, ok := fn(artist, title)
			return row, ok, nil
		},
		ByID: func(string) (TrackInfo, bool, error) {
			return TrackInfo{}, false, nil
		},
	}
}

func TestEachMixerLineIsOneAiringEvenWhenRepeated(t *testing.T) {
	st := setupStation(t)
	Record(st, "Roosevelt - Getaway")
	Record(st, "Roosevelt - Getaway")
	if got := lines(t, st); len(got) != 2 {
		t.Fatalf("want 2, got %d", len(got))
	}
}

func TestObserveOncePerChangeAndSeedsFromLedger(t *testing.T) {
	st := setupStation(t)
	Observe(st, "Roosevelt - Getaway")
	Observe(st, "Roosevelt - Getaway")
	if got := lines(t, st); len(got) != 1 {
		t.Fatalf("want 1, got %d", len(got))
	}
	Observe(st, "Incubus - Pendulous Threads")
	if got := lines(t, st); len(got) != 2 {
		t.Fatalf("want 2, got %d", len(got))
	}

	// Restart: observed is forgotten; the last ledger entry seeds it.
	ResetObserved()
	Observe(st, "Incubus - Pendulous Threads")
	if got := lines(t, st); len(got) != 2 {
		t.Fatalf("restart re-recorded current title: %v", got)
	}
}

func TestRotationPlayKeepsTrackID(t *testing.T) {
	st := setupStation(t)
	SetLookup(titleLookup(func(artist, title string) (TrackInfo, bool) {
		if artist == "Roosevelt" && title == "Getaway" {
			return TrackInfo{ID: "track-1", Title: "Getaway", Artist: "Roosevelt"}, true
		}
		return TrackInfo{}, false
	}))
	Record(st, "Roosevelt - Getaway")
	got := lines(t, st)
	if len(got) != 1 {
		t.Fatalf("got %v", got)
	}
	entry := got[0]
	if entry["id"] != "track-1" || entry["source"] != "fallback_rotation" {
		t.Fatalf("entry=%v", entry)
	}
}

func TestNowLineIDWinsOverDuplicateTitleLookup(t *testing.T) {
	st := setupStation(t)
	if err := os.MkdirAll(filepath.Dir(st.HistoryFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := queue.RecordPick(st, "row-2", "Dust on the Ground", "Bombay Bicycle Club", "Ranker", "", nil); err != nil {
		t.Fatal(err)
	}
	SetLookup(LookupFuncs{
		ByTitle: func(artist, title string) (TrackInfo, bool, error) {
			return TrackInfo{ID: "row-1", Title: title, Artist: artist}, true, nil
		},
		ByID: func(id string) (TrackInfo, bool, error) {
			if id != "row-2" {
				return TrackInfo{}, false, nil
			}
			return TrackInfo{ID: "row-2", Title: "Dust on the Ground", Artist: "Bombay Bicycle Club"}, true, nil
		},
	})
	Record(st, queue.NowLine("row-2", "Bombay Bicycle Club", "Dust on the Ground"))
	got := lines(t, st)
	entry := got[len(got)-1]
	if entry["id"] != "row-2" || entry["source"] != "picker" || entry["why"] != "Ranker" {
		t.Fatalf("entry=%v", entry)
	}
}

func TestNowLineIDMissDoesNotFallBackToTitle(t *testing.T) {
	st := setupStation(t)
	SetLookup(LookupFuncs{
		ByTitle: func(artist, title string) (TrackInfo, bool, error) {
			return TrackInfo{ID: "row-1", Title: title, Artist: artist}, true, nil
		},
		ByID: func(string) (TrackInfo, bool, error) {
			return TrackInfo{}, false, nil
		},
	})
	Record(st, queue.NowLine("row-2", "Bombay Bicycle Club", "Dust on the Ground"))
	got := lines(t, st)
	entry := got[len(got)-1]
	if entry["id"] != "row-2" || entry["source"] != "fallback_rotation" {
		t.Fatalf("entry=%v", entry)
	}
}

func TestLookupErrorSkipsHistoryWrite(t *testing.T) {
	st := setupStation(t)
	SetLookup(LookupFuncs{
		ByTitle: func(string, string) (TrackInfo, bool, error) {
			return TrackInfo{}, false, nil
		},
		ByID: func(string) (TrackInfo, bool, error) {
			return TrackInfo{}, false, errors.New("index unavailable")
		},
	})
	var reported error
	oldOnError := OnError
	OnError = func(err error) { reported = err }
	defer func() { OnError = oldOnError }()
	Record(st, queue.NowLine("row-2", "Bombay Bicycle Club", "Dust on the Ground"))
	if reported == nil {
		t.Fatal("lookup error was not reported")
	}
	if _, err := os.Stat(st.HistoryFile()); !os.IsNotExist(err) {
		t.Fatalf("history written despite lookup error: %v", err)
	}
}

func TestPickerPickKeepsItsLine(t *testing.T) {
	st := setupStation(t)
	if err := os.MkdirAll(filepath.Dir(st.HistoryFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := queue.RecordPick(st, "track-1", "Getaway", "Roosevelt", "Same line", "", nil); err != nil {
		t.Fatal(err)
	}
	SetLookup(titleLookup(func(artist, title string) (TrackInfo, bool) {
		return TrackInfo{ID: "track-1", Title: "Getaway", Artist: "Roosevelt"}, true
	}))
	Record(st, "Roosevelt - Getaway")
	got := lines(t, st)
	entry := got[len(got)-1]
	if entry["source"] != "picker" || entry["why"] != "Same line" {
		t.Fatalf("entry=%v", entry)
	}
}

func TestObserveRetriesAfterFailedLedgerWrite(t *testing.T) {
	st := setupStation(t)
	SetLookup(titleLookup(func(artist, title string) (TrackInfo, bool) {
		return TrackInfo{}, false
	}))
	if err := os.MkdirAll(st.HistoryFile(), 0o755); err != nil {
		t.Fatal(err)
	}
	var reported error
	oldOnError := OnError
	OnError = func(err error) { reported = err }
	defer func() { OnError = oldOnError }()
	Observe(st, "Roosevelt - Getaway")
	if reported == nil {
		t.Fatal("failed history write was not reported")
	}
	if err := os.RemoveAll(st.HistoryFile()); err != nil {
		t.Fatal(err)
	}
	reported = nil
	Observe(st, "Roosevelt - Getaway")
	if reported != nil {
		t.Fatalf("retry failed: %v", reported)
	}
	if got := lines(t, st); len(got) != 1 {
		t.Fatalf("retried observation was lost: %v", got)
	}
}

func TestRecordTrackExplicitAndAutoSource(t *testing.T) {
	st := setupStation(t)
	if err := queue.RecordPick(st, "t1", "Song", "Artist", "Ranker", "", nil); err != nil {
		t.Fatal(err)
	}
	RecordTrack(st, "t1", "Song", "Artist", nil, "")
	explicit := "fallback_rotation"
	RecordTrack(st, "t1", "Song", "Artist", &explicit, "")
	got := lines(t, st)
	if got[0]["source"] != "picker" || got[0]["why"] != "Ranker" {
		t.Fatalf("auto source entry=%v", got[0])
	}
	if got[1]["source"] != "fallback_rotation" || got[1]["why"] != "" {
		t.Fatalf("explicit source entry=%v", got[1])
	}
}
