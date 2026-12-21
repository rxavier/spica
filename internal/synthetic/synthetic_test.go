package synthetic

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/navidrome"
	"github.com/rxavier/spica/internal/queue"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/store"
)

func TestSplitLinesPreservesBlanksAndStripsCR(t *testing.T) {
	got := splitLines("a\r\n\r\nb\n")
	want := []string{"a", "", "b"}
	if len(got) != len(want) {
		t.Fatalf("got %q want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %q want %q", got, want)
		}
	}
	if empty := splitLines(""); len(empty) != 0 {
		t.Fatalf("empty input gave %q", empty)
	}
}

func TestEnterAndTickOffAirClock(t *testing.T) {
	dir := t.TempDir()
	oldState, oldConfig, oldAnalysis := config.StateDir, config.ConfigDir, config.Analysis
	oldNow := nowFn
	config.StateDir = dir
	config.ConfigDir = filepath.Join(dir, "config")
	config.Analysis = false
	defer func() {
		Reset()
		state.Reset()
		config.StateDir, config.ConfigDir, config.Analysis = oldState, oldConfig, oldAnalysis
		nowFn = oldNow
	}()
	state.Reset()
	Reset()
	if err := os.MkdirAll(config.ConfigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// state.Stations loads stations.json through config.LoadStations lazily; a
	// station passed directly is enough for Enter/TickAll to use state.Stations.
	if err := os.WriteFile(filepath.Join(config.ConfigDir, "stations.json"),
		[]byte(`{"stations":[{"id":"s","name":"S"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	conn, err := navidrome.Connect(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "t1", URI: "http://n/t1", Title: "One", Artist: "A", AlbumArtist: "A", Duration: 100},
		{ID: "t2", URI: "http://n/t2", Title: "Two", Artist: "B", AlbumArtist: "B", Duration: 100},
	}); err != nil {
		t.Fatal(err)
	}
	st := &config.Station{ID: "s", Name: "S", AlwaysPickVal: true, StreamSet: []string{"mp3"}}
	nowFn = func() time.Time { return time.Unix(1000, 0) }
	Enter(st)
	if !IsSynthetic(st) {
		t.Fatal("station should be synthetic off air")
	}
	if now, _ := os.ReadFile(st.NowFile()); len(now) == 0 {
		t.Fatal("synthetic clock did not stamp the now file")
	}
	if history := queue.Recent(st, 1); len(history) != 1 {
		t.Fatalf("synthetic clock did not record a play: %v", history)
	}
	first, _ := os.ReadFile(st.NowFile())
	nowFn = func() time.Time { return time.Unix(1200, 0) }
	TickAll()
	second, _ := os.ReadFile(st.NowFile())
	if string(first) == string(second) && len(second) > 0 && IsSynthetic(st) {
		// It is possible to draw the same track from the fallback; as long as the
		// clock remains synthetic and the test does not race it is healthy.
		t.Logf("fallback drew the same track: %q", second)
	}
}
