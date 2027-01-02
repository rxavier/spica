package synthetic

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/ledger"
	"github.com/rxavier/spica/internal/library"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/queue"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/store"
)

func setupSynthetic(t *testing.T) *config.Station {
	t.Helper()
	dir := t.TempDir()
	oldState, oldConfig, oldAnalysis := config.StateDir, config.ConfigDir, config.Analysis
	oldNow := nowFn
	config.StateDir = dir
	config.ConfigDir = filepath.Join(dir, "config")
	config.Analysis = false
	if err := os.MkdirAll(config.ConfigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config.ConfigDir, "stations.json"),
		[]byte(`{"stations":[{"id":"s","name":"S","always_pick":false}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	state.Reset()
	Reset()
	t.Cleanup(func() {
		Reset()
		state.Reset()
		config.StateDir, config.ConfigDir, config.Analysis = oldState, oldConfig, oldAnalysis
		nowFn = oldNow
	})
	conn, err := library.Connect(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "t0", URI: "http://n/rest/stream?id=t0", Title: "Zero", Artist: "Z", AlbumArtist: "Z", AlbumID: "alb-z", Duration: 100},
		{ID: "tA", URI: "http://n/rest/stream?id=tA", Title: "Old A", Artist: "A", AlbumArtist: "A", AlbumID: "alb-a0", Duration: 100},
		{ID: "t1", URI: "http://n/rest/stream?id=t1", Title: "One", Artist: "A", AlbumArtist: "A", AlbumID: "alb-a1", Duration: 100},
		{ID: "t2", URI: "http://n/rest/stream?id=t2", Title: "Two", Artist: "A", AlbumArtist: "A", AlbumID: "alb-a2", Duration: 100},
		{ID: "t3", URI: "http://n/rest/stream?id=t3", Title: "Three", Artist: "B", AlbumArtist: "B", AlbumID: "alb-b", Duration: 100},
	}); err != nil {
		t.Fatal(err)
	}
	return &config.Station{ID: "s", Name: "S", StreamSet: []string{"mp3"}}
}

func TestSyntheticRotationUsesOffAirGuardHistory(t *testing.T) {
	st := setupSynthetic(t)
	st.AlwaysPickVal = false
	if err := os.MkdirAll(filepath.Dir(st.PoolFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.PoolFile(), []byte(
		"http://n/rest/stream?id=t1\nhttp://n/rest/stream?id=t2\nhttp://n/rest/stream?id=t3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(st.HistoryFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.HistoryFile(), []byte(
		`{"t":"2026-01-01T00:00:00Z","id":"t3","title":"Three","artist":"B","source":"picker","why":"Ranker"}`+"\n"+
			`{"t":"2026-01-01T00:00:00Z","id":"tA","title":"Old A","artist":"A","source":"fallback_rotation","why":"","offair":true}`+"\n"+
			`{"t":"2026-01-01T00:03:00Z","id":"t0","title":"Zero","artist":"Z","source":"fallback_rotation","why":"","offair":true}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	lib, err := state.Library()
	if err != nil {
		t.Fatal(err)
	}
	history, err := guardHistory(st, lib)
	if err != nil {
		t.Fatal(err)
	}
	chosen, err := choose(st, lib, history)
	if err != nil {
		t.Fatal(err)
	}
	if chosen == nil || chosen.Track == nil || chosen.Track.ID != "t3" {
		t.Fatalf("rotation choice = %+v, want t3 after off-air artist guard skipped t1/t2", chosen)
	}
	if chosen.Reason != "Rotation" || chosen.Strategy != "random" {
		t.Fatalf("rotation pick metadata = %+v", chosen)
	}
}

func TestTickAdvancesWritesOffAirHistoryOnly(t *testing.T) {
	st := setupSynthetic(t)
	st.AlwaysPickVal = false
	if err := os.MkdirAll(filepath.Dir(st.PoolFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	poolText := "http://n/rest/stream?id=t1\nhttp://n/rest/stream?id=t2\n"
	if err := os.WriteFile(st.PoolFile(), []byte(poolText), 0o644); err != nil {
		t.Fatal(err)
	}
	storeState(st.ID, TrackState{
		TrackID:   "t0",
		URI:       "http://n/rest/stream?id=t0",
		Line:      "Z - Zero",
		StartedAt: 800,
		Duration:  100,
		Recorded:  true,
	})
	nowFn = func() time.Time { return time.Unix(1000, 0) }
	TickAll()
	history, err := queue.RecentE(st, 1)
	if err != nil || len(history) != 1 {
		t.Fatalf("history after tick = %v, %v", history, err)
	}
	if history[0]["id"] != "t1" || history[0]["source"] != "fallback_rotation" ||
		history[0]["offair"] != true {
		t.Fatalf("off-air history row = %v", history[0])
	}
	if _, err := os.Stat(st.NowFile()); !os.IsNotExist(err) {
		t.Fatalf("synthetic wrote the mixer now file: %v", err)
	}
	if _, err := os.Stat(st.PicksFile()); !os.IsNotExist(err) {
		t.Fatalf("synthetic wrote the pick ledger: %v", err)
	}
	if data, err := os.ReadFile(st.PoolFile()); err != nil || string(data) != poolText {
		t.Fatalf("synthetic mutated the rotation pool: %q %v", data, err)
	}
	e, ok := loadState(st.ID)
	if !ok || e.TrackID != "t1" || e.StartedAt != 1000 || !e.Recorded {
		t.Fatalf("state after tick = %+v", e)
	}
}

func TestEnterLockedSeedsFromHistory(t *testing.T) {
	st := setupSynthetic(t)
	st.AlwaysPickVal = true
	if err := os.MkdirAll(filepath.Dir(st.HistoryFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.HistoryFile(), []byte(
		`{"t":"1970-01-01T00:15:50Z","id":"t1","title":"One","artist":"A","source":"picker","why":"Ranker","offair":true}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	nowFn = func() time.Time { return time.Unix(1000, 0) }
	EnterLocked(st)
	e, ok := loadState(st.ID)
	if !ok || e.TrackID != "t1" || e.StartedAt != 950 || e.Duration != 100 || !e.Recorded {
		t.Fatalf("seeded state = %+v, %v", e, ok)
	}
	nowFn = func() time.Time { return time.Unix(2000, 0) }
	EnterLocked(st)
	e, ok = loadState(st.ID)
	if !ok || e.TrackID == "t1" || !e.Recorded {
		t.Fatalf("expired seed was not advanced: %+v, %v", e, ok)
	}
	rows, err := queue.RecentE(st, 2)
	if err != nil || len(rows) != 2 || rows[1]["offair"] != true {
		t.Fatalf("history after expired seed = %v, %v", rows, err)
	}
}

func TestEnterLockedCarriesLiveTrackButSyntheticGuardsIgnoreOtherLiveHistory(t *testing.T) {
	st := setupSynthetic(t)
	st.AlwaysPickVal = true
	if err := os.MkdirAll(filepath.Dir(st.HistoryFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	old := now.Add(-300 * time.Second).UTC().Format("2006-01-02T15:04:05Z")
	cur := now.UTC().Format("2006-01-02T15:04:05Z")
	if err := os.WriteFile(st.HistoryFile(), []byte(
		`{"t":"`+old+`","id":"t3","title":"Three","artist":"B","source":"picker","why":"Ranker"}`+"\n"+
			`{"t":"`+cur+`","id":"t1","title":"One","artist":"A","source":"fallback_rotation","why":""}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	nowFn = func() time.Time { return now }
	EnterLocked(st)
	e, ok := loadState(st.ID)
	if !ok || e.TrackID != "t1" || e.Recorded || e.Source != "fallback_rotation" {
		t.Fatalf("state from live row = %+v, %v", e, ok)
	}
	lib, err := state.Library()
	if err != nil {
		t.Fatal(err)
	}
	history, err := guardHistory(st, lib)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 || history[0]["id"] != "t1" || history[0]["offair"] != true {
		t.Fatalf("synthetic guard history = %v, want only the carried current track", history)
	}
	guards, err := picker.GuardsFor(lib, st, nil, nil, true, picker.Recent{
		Plays: history, Queued: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if guards.Allows(&model.Track{ID: "t1", Artist: "A", AlbumArtist: "A", AlbumID: "alb-a1"}) {
		t.Fatal("carried live current track is not guarded")
	}
	if !guards.Allows(&model.Track{ID: "t3", Artist: "B", AlbumArtist: "B", AlbumID: "alb-b"}) {
		t.Fatal("older live history leaked into the synthetic guards")
	}
}

func TestOffAirPickerRecordsPickLedger(t *testing.T) {
	st := setupSynthetic(t)
	st.AlwaysPickVal = true
	if err := os.MkdirAll(filepath.Dir(st.HistoryFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	old := ledger.UTCStamp(800)
	if err := os.WriteFile(st.HistoryFile(), []byte(
		`{"t":"`+old+`","id":"t0","title":"Zero","artist":"Z","source":"picker","why":"Ranker","offair":true}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	nowFn = func() time.Time { return time.Unix(1000, 0) }
	if !EnterLocked(st) {
		t.Fatal("EnterLocked failed")
	}
	e, ok := loadState(st.ID)
	if !ok || e.TrackID == "" {
		t.Fatalf("state after advance = %+v, %v", e, ok)
	}
	picks, err := ledger.RecentPicksE(st, 1)
	if err != nil || len(picks) != 1 {
		t.Fatalf("pick ledger = %v, %v", picks, err)
	}
	pick := picks[0]
	if pick["id"] != e.TrackID || pick["offair"] != true || pick["reason"] == "" {
		t.Fatalf("off-air pick = %v", pick)
	}
	if _, ok := pick["candidates"]; !ok {
		t.Fatalf("off-air pick lost diagnostics: %v", pick)
	}
	history, err := queue.RecentE(st, 1)
	if err != nil || len(history) != 1 || history[0]["offair"] != true ||
		history[0]["id"] != e.TrackID {
		t.Fatalf("history after advance = %v, %v", history, err)
	}
}

func TestEnterLockedReportsLibraryFailure(t *testing.T) {
	st := setupSynthetic(t)
	state.Reset()
	bad := filepath.Join(t.TempDir(), "state-file")
	if err := os.WriteFile(bad, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldState := config.StateDir
	config.StateDir = bad
	t.Cleanup(func() {
		state.Reset()
		config.StateDir = oldState
	})
	if EnterLocked(st) {
		t.Fatal("EnterLocked succeeded without a usable index")
	}
	if Active(st) {
		t.Fatal("EnterLocked installed state after a library failure")
	}
}

func TestTickAllBacksOffAfterAdvanceFailure(t *testing.T) {
	st := setupSynthetic(t)
	st.AlwaysPickVal = false
	if err := os.MkdirAll(filepath.Dir(st.PoolFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.PoolFile(), []byte("http://n/rest/stream?id=t1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(st.HistoryFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(st.HistoryFile(), 0o755); err != nil {
		t.Fatal(err)
	}
	storeState(st.ID, TrackState{
		TrackID: "t0", URI: "http://n/rest/stream?id=t0", Line: "Z - Zero",
		StartedAt: 800, Duration: 100, Recorded: true,
	})
	nowFn = func() time.Time { return time.Unix(1000, 0) }
	TickAll()
	e, ok := loadState(st.ID)
	if !ok || e.RetryAt != 1030 {
		t.Fatalf("retry after failed advance = %+v", e)
	}
	if err := os.RemoveAll(st.HistoryFile()); err != nil {
		t.Fatal(err)
	}
	nowFn = func() time.Time { return time.Unix(1005, 0) }
	TickAll()
	e, _ = loadState(st.ID)
	if e.RetryAt != 1030 || e.StartedAt != 800 {
		t.Fatalf("tick retried during backoff: %+v", e)
	}
	nowFn = func() time.Time { return time.Unix(1035, 0) }
	TickAll()
	e, _ = loadState(st.ID)
	if e.RetryAt != 0 || e.StartedAt != 1035 || e.TrackID != "t1" {
		t.Fatalf("tick after backoff = %+v", e)
	}
	if rows, err := queue.RecentE(st, 1); err != nil || len(rows) != 1 || rows[0]["offair"] != true {
		t.Fatalf("history after recovered tick = %v, %v", rows, err)
	}
}

func TestEnsureCurrentLockedRespectsBackoff(t *testing.T) {
	st := setupSynthetic(t)
	storeState(st.ID, TrackState{RetryAt: 1030})
	if _, ok := EnsureCurrentLocked(st, 1000); ok {
		t.Fatal("EnsureCurrentLocked advanced while backing off")
	}
	e, _ := loadState(st.ID)
	if e.RetryAt != 1030 || e.TrackID != "" {
		t.Fatalf("state after backed-off ensure = %+v", e)
	}
}
