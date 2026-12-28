package pool

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/cues"
	"github.com/rxavier/spica/internal/db"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/library"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/subsonic"
)

func TestOrderKeepsAlbumAndArtistSpacing(t *testing.T) {
	rows := make([]*model.Track, 0, 12)
	for i := 0; i < 12; i++ {
		rows = append(rows, &model.Track{
			ID: string(rune('a' + i)), Artist: string(rune('A' + i%6)),
			AlbumArtist: string(rune('A' + i%6)),
			AlbumID:     string(rune('x' + i%4)),
			URI:         "http://n/" + string(rune('a'+i)),
		})
	}
	st := &config.Station{ID: "s", Name: "S"}
	got := Order(st, rows, 42, nil, "", 3)
	if len(got) != len(rows) {
		t.Fatalf("got %d rows", len(got))
	}
	lastAlbum, lastArtist := "", ""
	for _, r := range got {
		if r.AlbumID != "" && r.AlbumID == lastAlbum {
			t.Fatalf("same album adjacent: %s", r.AlbumID)
		}
		if r.AlbumArtist != "" && r.AlbumArtist == lastArtist {
			t.Fatalf("same artist adjacent: %s", r.AlbumArtist)
		}
		lastAlbum, lastArtist = r.AlbumID, r.AlbumArtist
	}
	again := Order(st, rows, 42, nil, "", 3)
	for i := range got {
		if got[i].ID != again[i].ID {
			t.Fatalf("order not deterministic for salt")
		}
	}
}

func TestApplyCuesRebuildsStalePoolAnnotations(t *testing.T) {
	oldState, oldAnalysis := config.StateDir, config.Analysis
	config.StateDir = t.TempDir()
	config.Analysis = true
	defer func() {
		cues.ResetStore()
		config.StateDir, config.Analysis = oldState, oldAnalysis
	}()
	cues.ResetStore()
	conn, err := features.Connect("", true, false)
	if err != nil || conn == nil {
		t.Fatal(err)
	}
	defer conn.Close()
	scan := &cues.Loudness{
		Duration: 100, Integrated: -12, TruePeak: -1, StepMS: 100,
		Momentary: []float32{-10, -10},
	}
	if err := store.InsertLoudness(conn, cues.ToRow("one", "md5", scan, time.Now().Unix())); err != nil {
		t.Fatal(err)
	}
	st := &config.Station{ID: "s", Name: "S"}
	if err := os.MkdirAll(filepath.Dir(st.PoolFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`annotate:liq_amplify="-5.0 dB",liq_cue_in=99:http://n/rest/stream?id=one`,
		`annotate:liq_disable_autocue="1":http://n/rest/stream?id=two`,
	}
	if err := os.WriteFile(st.PoolFile(), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ApplyCues([]*config.Station{st}, nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(st.PoolFile())
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(got) != 2 {
		t.Fatalf("got %d lines: %v", len(got), got)
	}
	if subsonic.SongID(got[0]) != "one" || subsonic.SongID(got[1]) != "two" {
		t.Fatalf("ids changed: %v", got)
	}
	if !strings.Contains(got[0], `liq_autocue="picker"`) ||
		!strings.Contains(got[0], "liq_cue_out=6") ||
		!strings.Contains(got[0], `liq_amplify="-2.0 dB"`) ||
		strings.Contains(got[0], `"-5.0 dB"`) ||
		strings.Contains(got[0], "liq_cue_in=99") {
		t.Fatalf("scanned line not rebuilt: %q", got[0])
	}
	if !strings.HasSuffix(got[0], ":http://n/rest/stream?id=one") {
		t.Fatalf("raw uri changed: %q", got[0])
	}
	if !strings.Contains(got[1], `liq_disable_autocue="1"`) ||
		strings.Contains(got[1], "liq_amplify") || cues.HasCues(got[1]) {
		t.Fatalf("unscanned line = %q", got[1])
	}
	before := string(data)
	if err := ApplyCues([]*config.Station{st}, nil); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(st.PoolFile())
	if string(after) != before {
		t.Fatalf("second pass changed the pool:\n%s", after)
	}
	// A policy change made outside the admin save path takes effect on restart.
	st.CuePreset = cues.PresetOff
	if err := ApplyCues([]*config.Station{st}, nil); err != nil {
		t.Fatal(err)
	}
	after, _ = os.ReadFile(st.PoolFile())
	got = strings.Split(strings.TrimSpace(string(after)), "\n")
	if cues.HasCues(got[0]) || !strings.Contains(got[0], `liq_disable_autocue="1"`) ||
		!strings.Contains(got[0], `liq_amplify="-2.0 dB"`) {
		t.Fatalf("off-policy line = %q", got[0])
	}
}

func TestLoudnessStoreErrorsDoNotStripPoolAnnotations(t *testing.T) {
	oldState, oldAnalysis := config.StateDir, config.Analysis
	config.StateDir = t.TempDir()
	config.Analysis = true
	defer func() {
		cues.ResetStore()
		config.StateDir, config.Analysis = oldState, oldAnalysis
	}()
	if err := os.WriteFile(features.StorePath(), []byte("not a sqlite database"), 0o600); err != nil {
		t.Fatal(err)
	}
	st := &config.Station{ID: "s", Name: "S"}
	if err := os.MkdirAll(filepath.Dir(st.PoolFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	initial := `annotate:liq_amplify="-2.0 dB",liq_cue_in=8.7:http://n/rest/stream?id=one` + "\n"
	if err := os.WriteFile(st.PoolFile(), []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ApplyCues([]*config.Station{st}, nil); err == nil {
		t.Fatal("ApplyCues hid the loudness-store read error")
	}
	after, err := os.ReadFile(st.PoolFile())
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != initial {
		t.Fatalf("failed loudness read rewrote the pool: %q", after)
	}
}

func TestRecentContextReturnsArtistsOldestFirst(t *testing.T) {
	oldState := config.StateDir
	config.StateDir = t.TempDir()
	defer func() { config.StateDir = oldState }()
	conn, err := library.Connect(filepath.Join(config.StateDir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "t1", URI: "http://n/t1", Title: "One", Artist: "Alpha", AlbumArtist: "Alpha", AlbumID: "al1"},
		{ID: "t2", URI: "http://n/t2", Title: "Two", Artist: "Beta", AlbumArtist: "Beta", AlbumID: "al2"},
	}); err != nil {
		t.Fatal(err)
	}
	st := &config.Station{ID: "s", Name: "S"}
	if err := os.MkdirAll(filepath.Dir(st.HistoryFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	history := `{"t":"2026-01-01T00:00:00Z","id":"t1","title":"One","artist":"Alpha","source":"picker"}` + "\n" +
		`{"t":"2026-01-01T00:03:00Z","id":"t2","title":"Two","artist":"Beta","source":"picker"}` + "\n"
	if err := os.WriteFile(st.HistoryFile(), []byte(history), 0o644); err != nil {
		t.Fatal(err)
	}
	_, artists, album, err := recentContext(conn, st, picker.Shape{TrackWindow: 10, ArtistWindow: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(artists) != 2 || artists[0] != "Alpha" || artists[1] != "Beta" {
		t.Fatalf("seed artists newest-first: %v", artists)
	}
	if album != "al2" {
		t.Fatalf("last album = %q", album)
	}
}

func TestPoolWriteErrorsAreReturned(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: read-only directory does not block writes")
	}
	oldState := config.StateDir
	config.StateDir = t.TempDir()
	defer func() { config.StateDir = oldState }()

	st := &config.Station{ID: "s", Name: "S"}
	dir := filepath.Dir(st.PoolFile())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.PoolFile(), []byte(
		"http://n/rest/stream?id=one\nhttp://n/rest/stream?id=two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Pre-create the lock file, then make the directory read-only so the pool
	// can still be read and locked but the atomic rewrite cannot create a temp.
	if err := os.WriteFile(lockPath(st), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if rotated, err := rotateAfter(st, "one"); err == nil || rotated {
		t.Fatalf("rotateAfter = %v, %v; want false, error", rotated, err)
	}
	if rotated, err := rotateTo(st, "two"); err == nil || rotated {
		t.Fatalf("rotateTo = %v, %v; want false, error", rotated, err)
	}
	var logs []string
	logf := func(s string) { logs = append(logs, s) }
	if err := SkipPast([]*config.Station{st}, "one", logf); err == nil {
		t.Fatal("SkipPast swallowed the write error")
	}
	if RewindTo(st, "two", logf) {
		t.Fatal("RewindTo reported success after a failed write")
	}
	if err := ApplyCues([]*config.Station{st}, logf); err == nil {
		t.Fatal("ApplyCues swallowed the write error")
	}
	for _, line := range logs {
		if strings.Contains(line, "skipped past") || strings.Contains(line, "back at the head") {
			t.Fatalf("logged success after failed write: %q", line)
		}
	}
}

func TestPoolQueryErrorsPreserveExistingPool(t *testing.T) {
	oldState, oldAnalysis := config.StateDir, config.Analysis
	config.StateDir = t.TempDir()
	config.Analysis = false
	defer func() { config.StateDir, config.Analysis = oldState, oldAnalysis }()

	st := &config.Station{ID: "s", Name: "S"}
	if err := os.MkdirAll(filepath.Dir(st.PoolFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	initial := "http://n/rest/stream?id=one\nhttp://n/rest/stream?id=two\n"
	if err := os.WriteFile(st.PoolFile(), []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}
	conn, err := db.OpenDB(filepath.Join(t.TempDir(), "index.db"), false, 5)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	var logs []string
	logf := func(s string) { logs = append(logs, s) }
	counts, err := WritePools(conn, []*config.Station{st}, logf)
	if err == nil {
		t.Fatal("WritePools reported success on a query failure")
	}
	if len(counts) != 0 {
		t.Fatalf("WritePools counts = %v on query failure", counts)
	}
	data, readErr := os.ReadFile(st.PoolFile())
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(data) != initial {
		t.Fatalf("failed query rewrote pool: %q", data)
	}
	if err := ResumeAfterNowPlaying(conn, []*config.Station{st}, logf); err == nil {
		t.Fatal("ResumeAfterNowPlaying reported success on a query failure")
	}
	data, readErr = os.ReadFile(st.PoolFile())
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(data) != initial {
		t.Fatalf("failed resume rewrote pool: %q", data)
	}
	for _, line := range logs {
		if strings.Contains(line, "tracks") || strings.Contains(line, "resumed") {
			t.Fatalf("logged pool success after query failure: %q", line)
		}
	}
}

func TestPoolLockFailurePreservesPool(t *testing.T) {
	oldState := config.StateDir
	config.StateDir = t.TempDir()
	defer func() { config.StateDir = oldState }()

	st := &config.Station{ID: "s", Name: "S"}
	if err := os.MkdirAll(filepath.Dir(st.PoolFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	initial := "http://n/rest/stream?id=one\nhttp://n/rest/stream?id=two\n"
	if err := os.WriteFile(st.PoolFile(), []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(lockPath(st), 0o755); err != nil {
		t.Fatal(err)
	}
	if rotated, err := rotateAfter(st, "one"); err == nil || rotated {
		t.Fatalf("rotateAfter = %v, %v; want lock error", rotated, err)
	}
	data, err := os.ReadFile(st.PoolFile())
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != initial {
		t.Fatalf("lock failure rewrote pool: %q", data)
	}
}

func TestPoolFlockSerializesAcrossFileDescriptions(t *testing.T) {
	oldState, oldAnalysis := config.StateDir, config.Analysis
	config.StateDir = t.TempDir()
	config.Analysis = false
	defer func() { config.StateDir, config.Analysis = oldState, oldAnalysis }()

	st := &config.Station{ID: "s", Name: "S"}
	if err := os.MkdirAll(filepath.Dir(st.PoolFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	initial := "http://n/rest/stream?id=one\nhttp://n/rest/stream?id=two\n"
	if err := os.WriteFile(st.PoolFile(), []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(lockPath(st), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := rotateAfter(st, "one")
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("rotateAfter did not wait for the file lock: %v", err)
	case <-time.After(250 * time.Millisecond):
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("rotateAfter did not proceed after the file lock was released")
	}
	lines, err := readPool(st)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 || subsonic.SongID(lines[0]) != "two" || subsonic.SongID(lines[1]) != "one" {
		t.Fatalf("rotated pool = %v", lines)
	}
}

func TestConcurrentPoolMutationsSerialize(t *testing.T) {
	oldState, oldAnalysis := config.StateDir, config.Analysis
	config.StateDir = t.TempDir()
	config.Analysis = false
	defer func() {
		cues.ResetStore()
		config.StateDir, config.Analysis = oldState, oldAnalysis
	}()
	st := &config.Station{ID: "s", Name: "S"}
	if err := os.MkdirAll(filepath.Dir(st.PoolFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	initial := []string{
		"http://n/rest/stream?id=one",
		"http://n/rest/stream?id=two",
		"http://n/rest/stream?id=three",
	}
	if err := os.WriteFile(st.PoolFile(), []byte(strings.Join(initial, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const workers = 48
	start := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			switch i % 4 {
			case 0:
				if _, err := rotateAfter(st, "one"); err != nil {
					errCh <- err
				}
			case 1:
				if _, err := rotateTo(st, "two"); err != nil {
					errCh <- err
				}
			case 2:
				if err := ApplyCues([]*config.Station{st}, nil); err != nil {
					errCh <- err
				}
			case 3:
				if err := SkipPast([]*config.Station{st}, "three", nil); err != nil {
					errCh <- err
				}
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent pool mutation: %v", err)
	}
	lines, err := readPool(st)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != len(initial) {
		t.Fatalf("pool has %d lines, want %d: %v", len(lines), len(initial), lines)
	}
	seen := map[string]bool{}
	for _, line := range lines {
		id := subsonic.SongID(line)
		if id == "" || seen[id] {
			t.Fatalf("bad pool line %q in %v", line, lines)
		}
		seen[id] = true
	}
	if _, err := os.Stat(st.PoolFile() + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temporary pool file left behind: %v", err)
	}
	temps, err := filepath.Glob(filepath.Join(filepath.Dir(st.PoolFile()),
		"."+filepath.Base(st.PoolFile())+".tmp-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(temps) != 0 {
		t.Fatalf("temporary pool files left behind: %v", temps)
	}
}
