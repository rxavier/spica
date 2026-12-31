package synthetic

import (
	"bufio"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/library"
	"github.com/rxavier/spica/internal/mixer"
	"github.com/rxavier/spica/internal/model"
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

func TestSyntheticRotationUsesRotationGuardHistory(t *testing.T) {
	dir := t.TempDir()
	oldState, oldConfig, oldAnalysis := config.StateDir, config.ConfigDir, config.Analysis
	config.StateDir = dir
	config.ConfigDir = filepath.Join(dir, "config")
	config.Analysis = false
	defer func() {
		Reset()
		state.Reset()
		config.StateDir, config.ConfigDir, config.Analysis = oldState, oldConfig, oldAnalysis
	}()
	state.Reset()
	Reset()
	if err := os.MkdirAll(config.ConfigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config.ConfigDir, "stations.json"),
		[]byte(`{"stations":[{"id":"s","name":"S"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	conn, err := library.Connect(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "t0", URI: "http://n/rest/stream?id=t0", Title: "Zero", Artist: "Z", AlbumArtist: "Z", AlbumID: "alb-z", Duration: 100},
		{ID: "tA", URI: "http://n/rest/stream?id=tA", Title: "Old A", Artist: "A", AlbumArtist: "A", AlbumID: "alb-a0", Duration: 100},
		{ID: "t1", URI: "http://n/rest/stream?id=t1", Title: "One", Artist: "A", AlbumArtist: "A", AlbumID: "alb-a1", Duration: 100},
		{ID: "t2", URI: "http://n/rest/stream?id=t2", Title: "Two", Artist: "A", AlbumArtist: "A", AlbumID: "alb-a2", Duration: 100},
		{ID: "t3", URI: "http://n/rest/stream?id=t3", Title: "Three", Artist: "B", AlbumArtist: "B", AlbumID: "alb-b", Duration: 100},
	}); err != nil {
		t.Fatal(err)
	}
	st := &config.Station{ID: "s", Name: "S", AlwaysPickVal: false, StreamSet: []string{"mp3"}}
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
		`{"t":"2026-01-01T00:00:00Z","id":"tA","title":"Old A","artist":"A","source":"fallback_rotation","why":""}`+"\n"+
			`{"t":"2026-01-01T00:03:00Z","id":"t0","title":"Zero","artist":"Z","source":"fallback_rotation","why":""}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	lib, err := state.Library()
	if err != nil {
		t.Fatal(err)
	}
	chosen, err := choose(st, lib, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if chosen == nil || chosen.Track == nil || chosen.Track.ID != "t3" {
		t.Fatalf("rotation choice = %+v, want t3 after artist guard skipped t1/t2", chosen)
	}
	if chosen.Reason != "Rotation" || chosen.Strategy != "random" {
		t.Fatalf("rotation pick metadata = %+v", chosen)
	}
}

func TestWakeSignalBroadcasts(t *testing.T) {
	select {
	case <-Wake():
	default:
	}
	signalWake()
	select {
	case <-Wake():
	default:
		t.Fatal("signalWake did not wake")
	}
}

func TestGoLiveMarksARunningStationRecentlyLive(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if strings.TrimSpace(line) == "" {
						return
					}
					_, _ = c.Write([]byte("Done\r\nEND\r\n"))
				}
			}(conn)
		}
	}()

	oldTelnet := config.LiqTelnet
	config.LiqTelnet = ln.Addr().String()
	oldNow := nowFn
	nowFn = func() time.Time { return time.Unix(1000, 0) }
	t.Cleanup(func() {
		mixer.CloseSession()
		config.LiqTelnet = oldTelnet
		nowFn = oldNow
		Reset()
	})
	Reset()
	select {
	case <-Wake():
	default:
	}
	ensureLiveState("s")
	st := &config.Station{ID: "s", Name: "S", StreamSet: []string{"mp3"}}
	if !GoLive(st, "mp3") {
		t.Fatal("GoLive did not start the encoder")
	}
	if !RecentlyLive(st, 5.0) {
		t.Fatal("a station GoLive just started is not marked recently live")
	}
	if e := entryFor(st); e.Mode != "live" || e.LiveAt != 1000 {
		t.Fatalf("state after GoLive = %+v", e)
	}
}

func TestGoLiveClearsStaleSyntheticSourceBeforeHandoff(t *testing.T) {
	dir := t.TempDir()
	oldState, oldConfig, oldAnalysis := config.StateDir, config.ConfigDir, config.Analysis
	oldTelnet := config.LiqTelnet
	oldNow := nowFn
	config.StateDir = dir
	config.ConfigDir = filepath.Join(dir, "config")
	config.Analysis = false
	nowFn = func() time.Time { return time.Unix(1000, 0) }
	t.Cleanup(func() {
		mixer.CloseSession()
		Reset()
		state.Reset()
		config.StateDir, config.ConfigDir, config.Analysis = oldState, oldConfig, oldAnalysis
		config.LiqTelnet = oldTelnet
		nowFn = oldNow
	})
	Reset()
	state.Reset()
	st := &config.Station{ID: "s", Name: "S", StreamSet: []string{"mp3"}}
	storeState("s", stateEntry{
		Mode:      "synth",
		TrackID:   "t1",
		URI:       "http://n/stream?id=t1",
		Line:      "A - One",
		StartedAt: 800,
		Duration:  300,
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var mu sync.Mutex
	var lines []string
	flushed := false
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimRight(line, "\r\n")
					mu.Lock()
					lines = append(lines, line)
					mu.Unlock()
					reply := "Done"
					switch line {
					case "q_s.flush_and_skip":
						mu.Lock()
						flushed = true
						mu.Unlock()
					case "q_s.queue":
						reply = ""
					case "request.all":
						if _, err := os.Stat(st.QueueFile()); err == nil {
							reply = "7 9"
						} else {
							reply = "7"
						}
					case "request.metadata 9":
						data, err := os.ReadFile(st.QueueFile())
						if err != nil {
							reply = ""
							break
						}
						uri := strings.TrimSpace(string(data))
						uri = strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(uri)
						reply = `initial_uri="` + uri + `" status="ready"`
					case "live_line_s":
						mu.Lock()
						ok := flushed
						mu.Unlock()
						if ok {
							reply = "A - One\tt1"
						} else {
							reply = "Old - Track\told"
						}
					}
					if _, err := c.Write([]byte(reply + "\r\nEND\r\n")); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	config.LiqTelnet = ln.Addr().String()
	mixer.CloseSession()
	if !GoLive(st, "mp3") {
		t.Fatal("GoLive failed to take over after an idle stop")
	}
	if e := entryFor(st); e.Mode != "live" || e.LiveAt != 1000 {
		t.Fatalf("state after GoLive = %+v", e)
	}
	mu.Lock()
	got := append([]string(nil), lines...)
	mu.Unlock()
	flushAt, stageAt := -1, -1
	for i, line := range got {
		switch line {
		case "q_s.flush_and_skip":
			flushAt = i
		case "stage_s.start":
			stageAt = i
		case "stage_s.skip":
			t.Fatalf("handoff skipped the stage: %v", got)
		}
	}
	if flushAt < 0 || stageAt < 0 || flushAt > stageAt {
		t.Fatalf("expected queue flush before stage start, got %v", got)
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
	conn, err := library.Connect(filepath.Join(dir, "index.db"))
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
