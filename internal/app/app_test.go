package app

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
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
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/station"
	"github.com/rxavier/spica/internal/stationruntime"
	"github.com/rxavier/spica/internal/store"
)

func TestPickerSelectorRotationUsesGuardHistory(t *testing.T) {
	dir := t.TempDir()
	oldState, oldConfig, oldAnalysis := config.StateDir, config.ConfigDir, config.Analysis
	config.StateDir = dir
	config.ConfigDir = filepath.Join(dir, "config")
	config.Analysis = false
	defer func() {
		state.Reset()
		config.StateDir, config.ConfigDir, config.Analysis = oldState, oldConfig, oldAnalysis
	}()
	state.Reset()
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
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "t0", URI: "http://n/rest/stream?id=t0", Title: "Zero", Artist: "Z", AlbumArtist: "Z", AlbumID: "alb-z", Duration: 100},
		{ID: "tA", URI: "http://n/rest/stream?id=tA", Title: "Old A", Artist: "A", AlbumArtist: "A", AlbumID: "alb-a0", Duration: 100},
		{ID: "t1", URI: "http://n/rest/stream?id=t1", Title: "One", Artist: "A", AlbumArtist: "A", AlbumID: "alb-a1", Duration: 100},
		{ID: "t2", URI: "http://n/rest/stream?id=t2", Title: "Two", Artist: "B", AlbumArtist: "B", AlbumID: "alb-b", Duration: 100},
	}); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	state.Reset()
	st := &config.Station{ID: "s", Name: "S", StreamSet: []string{"mp3"}}
	if err := os.MkdirAll(filepath.Dir(st.PoolFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.PoolFile(), []byte(
		"http://n/rest/stream?id=t1\nhttp://n/rest/stream?id=t2\n"), 0o644); err != nil {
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
	sel := &stationruntime.PickerSelector{Station: st, Logf: func(string) {}}
	snap := station.Snapshot{Airings: []station.Airing{
		{SlotID: "s-1", TrackID: "tA", Origin: station.OriginRotation, EndedAt: time.Now()},
		{SlotID: "s-2", TrackID: "t0", Origin: station.OriginRotation},
	}}
	got, err := sel.Select(context.Background(), station.SelectionInput{
		StationID: "s",
		Plan: station.SelectionPlan{
			Authority: station.AuthorityRotation,
			Effective: station.AuthorityRotation,
		},
		Snapshot: snap,
		At:       time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.TrackID != "t2" {
		t.Fatalf("selected %q, want t2 (t1 blocked by rotation artist guard)", got.TrackID)
	}
	if picks, err := os.ReadFile(st.PicksFile()); err == nil && len(strings.TrimSpace(string(picks))) > 0 {
		t.Fatalf("rotation wrote pick ledger: %s", picks)
	}
}

func TestStaleScriptWarnings(t *testing.T) {
	current := "enable_autocue_metadata()\nmarker = list.assoc.mem(\"liq_handoff\", b.metadata)\ncross(duration=3.0, transition_s, s_s)\n"
	if got := staleScriptWarnings(current); len(got) != 0 {
		t.Fatalf("current script warned: %v", got)
	}
	old := "crossfade(duration=3.0, s)\noutput.dummy(id=\"clock_s\", s)\n"
	got := staleScriptWarnings(old)
	if len(got) != 3 {
		t.Fatalf("old script warnings = %v", got)
	}
	if !strings.Contains(strings.Join(got, "\n"), "autocue") {
		t.Fatalf("missing autocue warning: %v", got)
	}
}

func startupControlReply(code string, gen int, boot, token, slot, obsToken, obsSlot, last string, qlen int, current bool, elapsed float64, reason string) string {
	b := func(v string) string { return base64.StdEncoding.EncodeToString([]byte(v)) }
	cur := "0"
	if current {
		cur = "1"
	}
	return fmt.Sprintf("%s|%d|%s|%s|%s|%s|%s|%s|%d|%s|%g|%s",
		code, gen, b(boot), b(token), b(slot), b(obsToken), b(obsSlot), b(last), qlen, cur, elapsed, b(reason))
}

func TestStartupAdoptionReconstructsLiveMixerSource(t *testing.T) {
	dir := t.TempDir()
	oldState, oldConfig, oldTelnet, oldAnalysis := config.StateDir, config.ConfigDir, config.LiqTelnet, config.Analysis
	config.StateDir, config.ConfigDir, config.Analysis = dir, filepath.Join(dir, "config"), false
	t.Cleanup(func() {
		mixer.CloseSession()
		state.Reset()
		config.StateDir, config.ConfigDir, config.LiqTelnet, config.Analysis = oldState, oldConfig, oldTelnet, oldAnalysis
	})
	if err := os.MkdirAll(config.ConfigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config.ConfigDir, "stations.json"),
		[]byte(`{"stations":[{"id":"s","name":"S"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	state.Reset()
	conn, err := library.Connect(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "t1", URI: "http://n/rest/stream?id=t1", Title: "One", Artist: "A", AlbumArtist: "A", AlbumID: "alb1", Duration: 200},
	}); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	_ = conn.Close()
	state.Reset()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var mu sync.Mutex
	var lines []string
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
					var reply string
					switch {
					case strings.HasPrefix(line, "ctl_s status"):
						reply = startupControlReply("ok", 5, "boot-1", "ctl-tok", "s-1", "ctl-tok", "s-1", "A - One\tt1", 1, true, 6.5, "")
					case strings.HasPrefix(line, "ctl_s clear_waiting|6|"):
						reply = startupControlReply("ok", 6, "boot-1", "ctl-tok", "s-1", "ctl-tok", "s-1", "A - One\tt1", 0, true, 6.5, "")
					default:
						reply = startupControlReply("error", 0, "", "", "", "", "", "", 0, false, 0, "unexpected")
					}
					_, _ = c.Write([]byte(reply + "\r\nEND\r\n"))
				}
			}(conn)
		}
	}()
	config.LiqTelnet = ln.Addr().String()
	mixer.CloseSession()

	stations, err := config.LoadStations(filepath.Join(config.ConfigDir, "stations.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(2000, 0)
	adopted, boot := startupAdoption(stations, now)
	if boot != "boot-1" {
		t.Fatalf("bootID = %q", boot)
	}
	ad := adopted["s"]
	if ad == nil {
		t.Fatalf("no adoption built; control lines = %v", lines)
	}
	if ad.Generation != 6 || ad.Token != "ctl-tok" || ad.Slot.TrackID != "t1" || ad.Slot.ID != "s-1" {
		t.Fatalf("adoption = %+v", ad)
	}
	if ad.Offset != 6500*time.Millisecond || !ad.StartedAt.Equal(now.Add(-6500*time.Millisecond)) {
		t.Fatalf("adoption position = offset %s started %s", ad.Offset, ad.StartedAt)
	}
	mu.Lock()
	got := append([]string(nil), lines...)
	mu.Unlock()
	foundClear := false
	for _, line := range got {
		if strings.HasPrefix(line, "ctl_s clear_waiting|6|") {
			foundClear = true
		}
	}
	if !foundClear {
		t.Fatalf("startup did not clear stale waiting queue: %v", got)
	}
}
