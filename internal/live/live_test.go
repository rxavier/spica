package live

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
	"github.com/rxavier/spica/internal/ledger"
	"github.com/rxavier/spica/internal/library"
	"github.com/rxavier/spica/internal/mixer"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/queue"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/synthetic"
)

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
	t.Cleanup(func() {
		mixer.CloseSession()
		config.LiqTelnet = oldTelnet
		Reset()
	})
	Reset()
	st := &config.Station{ID: "s", Name: "S", StreamSet: []string{"mp3"}}
	if !GoLive(st, "mp3") {
		t.Fatal("GoLive did not start the encoder")
	}
	if !RecentlyLive(st, 5.0) {
		t.Fatal("a station GoLive just started is not marked recently live")
	}
	if IsSynthetic(st) {
		t.Fatal("live station marked synthetic after GoLive")
	}
}

func startHandoffTelnet(t *testing.T, st *config.Station, stageReply string, onEncoderStart func()) (string, func() []string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var mu sync.Mutex
	var lines []string
	pending := false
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
					case "q_s.queue":
						mu.Lock()
						has := pending
						mu.Unlock()
						if has {
							reply = "9"
						} else {
							reply = ""
						}
					case "q_s.remove 9":
						mu.Lock()
						pending = false
						mu.Unlock()
					case "stage_s.start":
						reply = stageReply
					case "live_line_s":
						reply = "A - One\tt1"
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
						mu.Lock()
						pending = true
						mu.Unlock()
					case "out_s_mp3.start":
						if onEncoderStart != nil {
							onEncoderStart()
						}
					}
					if _, err := c.Write([]byte(reply + "\r\nEND\r\n")); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().String(), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}
}

func setupLiveSynth(t *testing.T) *config.Station {
	t.Helper()
	dir := t.TempDir()
	oldState, oldConfig, oldAnalysis := config.StateDir, config.ConfigDir, config.Analysis
	oldTelnet := config.LiqTelnet
	config.StateDir = dir
	config.ConfigDir = filepath.Join(dir, "config")
	config.Analysis = false
	config.LiqTelnet = "bad"
	if err := os.MkdirAll(config.ConfigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	state.Reset()
	Reset()
	synthetic.Reset()
	t.Cleanup(func() {
		mixer.CloseSession()
		Reset()
		synthetic.Reset()
		state.Reset()
		config.StateDir, config.ConfigDir, config.Analysis = oldState, oldConfig, oldAnalysis
		config.LiqTelnet = oldTelnet
	})
	conn, err := library.Connect(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "t1", URI: "http://n/stream?id=t1", Title: "One", Artist: "A", AlbumArtist: "A", Duration: 300},
	}); err != nil {
		t.Fatal(err)
	}
	st := &config.Station{ID: "s", Name: "S", StreamSet: []string{"mp3"}}
	if err := os.MkdirAll(filepath.Dir(st.HistoryFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	row := `{"t":"` + ledger.UTCStamp(float64(time.Now().Unix())) +
		`","id":"t1","title":"One","artist":"A","source":"picker","why":"Ranker","offair":true}` + "\n"
	if err := os.WriteFile(st.HistoryFile(), []byte(row), 0o644); err != nil {
		t.Fatal(err)
	}
	Enter(st)
	if !IsSynthetic(st) || !synthetic.Active(st) {
		t.Fatal("station did not enter synthetic mode")
	}
	return st
}

func TestGoLiveClearsStaleSyntheticSourceBeforeHandoff(t *testing.T) {
	st := setupLiveSynth(t)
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
	current, ok := synthetic.Current(st)
	if !ok {
		t.Fatal("synthetic current missing before GoLive")
	}
	if !GoLive(st, "mp3") {
		t.Fatal("GoLive failed to take over after an idle stop")
	}
	if IsSynthetic(st) || synthetic.Active(st) {
		t.Fatal("station stayed synthetic after GoLive")
	}
	if !RecentlyLive(st, 5.0) {
		t.Fatal("station not marked recently live")
	}
	if got := mixer.NowTail(st); got != "A - One\tt1" {
		t.Fatalf("now tail after handoff = %q", got)
	}
	info, err := os.Stat(st.NowFile())
	if err != nil {
		t.Fatal(err)
	}
	if info.ModTime().Unix() != int64(current.StartedAt) {
		t.Fatalf("now start = %v, want %v", info.ModTime().Unix(), current.StartedAt)
	}
	rows, err := queue.RecentE(st, 1)
	if err != nil || len(rows) != 1 || rows[0]["boundary"] != true || rows[0]["source"] != "picker" {
		t.Fatalf("boundary history row = %v, %v", rows, err)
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

func TestEnterCarriesCurrentLiveTrackWithoutRecordingOffAir(t *testing.T) {
	st := setupLiveSynth(t)
	Reset()
	synthetic.Reset()
	conn, err := state.Conn()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "t1", URI: "http://n/stream?id=t1", Title: "One", Artist: "A", AlbumArtist: "A", Duration: 300},
		{ID: "t2", URI: "http://n/stream?id=t2", Title: "Two", Artist: "B", AlbumArtist: "B", Duration: 300},
	}); err != nil {
		t.Fatal(err)
	}
	if err := queue.RecordPick(st, "t2", "Two", "B", "Ranker", "", nil); err != nil {
		t.Fatal(err)
	}
	old := ledger.UTCStamp(float64(time.Now().Unix() - 1000))
	if err := os.WriteFile(st.HistoryFile(), []byte(
		`{"t":"`+old+`","id":"t1","title":"One","artist":"A","source":"picker","why":"Ranker","offair":true}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(st.NowFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.NowFile(), []byte("B - Two\tt2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	Enter(st)
	if !IsSynthetic(st) {
		t.Fatal("station did not enter synthetic mode")
	}
	e, ok := synthetic.Current(st)
	if !ok || e.TrackID != "t2" || e.URI != "http://n/stream?id=t2" || e.Duration != 300 ||
		e.Source != "picker" || e.Why != "Ranker" || e.Recorded {
		t.Fatalf("seeded synthetic state = %+v, %v", e, ok)
	}
	rows, err := queue.RecentE(st, 2)
	if err != nil || len(rows) != 2 || rows[1]["id"] != "t2" || rows[1]["offair"] != nil {
		t.Fatalf("history after enter = %v, %v", rows, err)
	}
}

func TestGoLiveStopsEncoderWhenMarkerRemovalFails(t *testing.T) {
	st := setupLiveSynth(t)
	addr, sent := startHandoffTelnet(t, st, "Done", func() {
		marker := st.HandoffFile()
		_ = os.Remove(marker)
		if err := os.Mkdir(marker, 0o755); err != nil {
			t.Errorf("replace marker with directory: %v", err)
			return
		}
		if err := os.WriteFile(filepath.Join(marker, "keep"), []byte("x"), 0o644); err != nil {
			t.Errorf("populate marker directory: %v", err)
		}
	})
	config.LiqTelnet = addr
	mixer.CloseSession()
	if GoLive(st, "mp3") {
		t.Fatal("GoLive succeeded despite unremovable handoff marker")
	}
	if !IsSynthetic(st) {
		t.Fatal("station left synthetic mode after failed handoff")
	}
	if e, ok := synthetic.Current(st); !ok || e.TrackID != "t1" {
		t.Fatalf("synthetic state after failed handoff = %+v, %v", e, ok)
	}
	startAt, stopAt := -1, -1
	for i, line := range sent() {
		switch line {
		case "out_s_mp3.start":
			startAt = i
		case "out_s_mp3.stop":
			stopAt = i
		}
	}
	if startAt < 0 || stopAt < 0 || stopAt < startAt {
		t.Fatalf("encoder was not stopped after failed handoff: %v", sent())
	}
	_ = os.RemoveAll(st.HandoffFile())
}

func TestGoLiveStageFailureCleansMarkerQueueAndWaiting(t *testing.T) {
	st := setupLiveSynth(t)
	addr, sent := startHandoffTelnet(t, st, "ERROR stage unavailable", nil)
	config.LiqTelnet = addr
	mixer.CloseSession()
	if GoLive(st, "mp3") {
		t.Fatal("GoLive succeeded despite staging failure")
	}
	if !IsSynthetic(st) {
		t.Fatal("station left synthetic mode after failed handoff")
	}
	if _, err := os.Stat(st.HandoffFile()); !os.IsNotExist(err) {
		t.Fatalf("handoff marker survived failed handoff: %v", err)
	}
	if label := queue.Queued(st); label != "" {
		t.Fatalf("queue slot survived failed handoff: %q", label)
	}
	removed, started := false, false
	for _, line := range sent() {
		switch line {
		case "q_s.remove 9":
			removed = true
		case "out_s_mp3.start":
			started = true
		}
	}
	if !removed {
		t.Fatalf("waiting handoff request was not removed: %v", sent())
	}
	if started {
		t.Fatalf("encoder started after staging failure: %v", sent())
	}
}
