package mixer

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
)

func resetMixerState() {
	sessionMu.Lock()
	dropSession()
	sessionMu.Unlock()
	nowLock.Lock()
	nowOffsets = make(map[string]int64)
	nowLock.Unlock()
}

func setNowOffset(id string, value int64) {
	nowLock.Lock()
	nowOffsets[id] = value
	nowLock.Unlock()
}

func setupStation(t *testing.T) *config.Station {
	t.Helper()
	dir := t.TempDir()
	old := config.StateDir
	config.StateDir = dir
	resetMixerState()
	t.Cleanup(func() {
		resetMixerState()
		config.StateDir = old
	})
	return &config.Station{ID: "synthetic-test", Name: "S"}
}

type telnetFake struct {
	mu      sync.Mutex
	conns   int
	lines   []string
	handler func(connID int, line string) (reply string, closeConn bool)
}

func startTelnet(t *testing.T, handler func(connID int, line string) (string, bool)) (*telnetFake, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fake := &telnetFake{handler: handler}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			fake.mu.Lock()
			fake.conns++
			id := fake.conns
			fake.mu.Unlock()
			go func(conn net.Conn, id int) {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimRight(line, "\r\n")
					fake.mu.Lock()
					fake.lines = append(fake.lines, line)
					fake.mu.Unlock()
					reply, closeConn := fake.handler(id, line)
					if reply != "" {
						if _, err := conn.Write([]byte(reply + "\r\nEND\r\n")); err != nil {
							return
						}
					}
					if closeConn {
						return
					}
				}
			}(conn, id)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return fake, ln.Addr().String()
}

func setTelnet(t *testing.T, addr string) {
	t.Helper()
	old := config.LiqTelnet
	config.LiqTelnet = addr
	resetMixerState()
	t.Cleanup(func() {
		resetMixerState()
		config.LiqTelnet = old
	})
}

func TestNowTailReturnsWholeLine(t *testing.T) {
	st := setupStation(t)
	content := "short\n" + strings.Repeat("x", 5000) + "\nlast line\n"
	if err := os.MkdirAll(filepath.Dir(st.NowFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.NowFile(), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := NowTail(st); got != "last line" {
		t.Fatalf("got %q", got)
	}
	if err := os.WriteFile(st.NowFile(), []byte("first\nsecond partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := NowTail(st); got != "first" {
		t.Fatalf("got %q", got)
	}
}

func TestWriteNowAdvancesAndHandsBackLiveLines(t *testing.T) {
	st := setupStation(t)
	st.ID = "synthetic-test"
	if err := os.MkdirAll(filepath.Dir(st.NowFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.NowFile(), []byte("Old - Song\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	NowTail(st)
	if _, err := WriteNow(st, "New - Track"); err != nil {
		t.Fatal(err)
	}
	if got := NowLines(st); len(got) != 0 {
		t.Fatalf("now lines=%v", got)
	}
	if got := NowTail(st); got != "New - Track" {
		t.Fatalf("tail=%q", got)
	}

	// With an offset file at 0, the unread live line is handed back.
	resetMixerState()
	if err := os.WriteFile(st.NowFile(), []byte("Live - Aired\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(strings.TrimSuffix(st.NowFile(), filepath.Ext(st.NowFile()))+".offset",
		[]byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pending, err := WriteNow(st, "Synthetic - Next")
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0] != "Live - Aired" {
		t.Fatalf("pending=%v", pending)
	}
	if got := NowTail(st); got != "Synthetic - Next" {
		t.Fatalf("tail=%q", got)
	}
}

func TestRotationKeepsCurrentLineAndMTimes(t *testing.T) {
	st := setupStation(t)
	st.ID = "rotation-test"
	if err := os.MkdirAll(filepath.Dir(st.NowFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	content := strings.Repeat("A - B\n", 100_000) + "C - D\n"
	if err := os.WriteFile(st.NowFile(), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	oldMtime := time.Unix(1_000_000, 0)
	if err := os.Chtimes(st.NowFile(), oldMtime, oldMtime); err != nil {
		t.Fatal(err)
	}
	setNowOffset(st.ID, 0)
	lines := NowLines(st)
	if len(lines) == 0 || lines[0] != "A - B" || lines[len(lines)-1] != "C - D" {
		t.Fatalf("lines: len=%d first=%q last=%q", len(lines), lines[0], lines[len(lines)-1])
	}
	if got := NowTail(st); got != "C - D" {
		t.Fatalf("tail=%q", got)
	}
	info, err := os.Stat(st.NowFile())
	if err != nil {
		t.Fatal(err)
	}
	if info.ModTime().Unix() != oldMtime.Unix() {
		t.Fatalf("mtime=%v want %v", info.ModTime(), oldMtime)
	}
	if got := NowLines(st); len(got) != 0 {
		t.Fatalf("second read=%v", got)
	}
}

func TestPendingURIsUnwrapsGainAnnotation(t *testing.T) {
	fake, addr := startTelnet(t, func(_ int, line string) (string, bool) {
		switch line {
		case "q_example.queue":
			return "28", false
		case "request.metadata 28":
			return "status=\"ready\"\n" +
				"initial_uri=\"annotate:liq_amplify=\\\"-10.9 dB\\\":http://host/rest/stream?id=abc123\"\n" +
				"rid=\"28\"", false
		}
		return "ERROR unknown", false
	})
	_ = fake
	setTelnet(t, addr)
	st := &config.Station{ID: "example", Name: "Example"}
	uris := PendingURIs(st)
	want := `annotate:liq_amplify="-10.9 dB":http://host/rest/stream?id=abc123`
	if len(uris) != 1 || uris[0] != want {
		t.Fatalf("uris=%v", uris)
	}
	ids := QueuedIDs(st)
	if len(ids) != 1 || ids[0] != "abc123" {
		t.Fatalf("ids=%v", ids)
	}
	if got := InitialURI(`initial_uri="a\"b"`); got != `a"b` {
		t.Fatalf("initial uri=%q", got)
	}
}

func TestWaitNewRequestMatchesPushedURI(t *testing.T) {
	_, addr := startTelnet(t, func(_ int, line string) (string, bool) {
		switch line {
		case "request.all":
			return "1 2", false
		case "request.metadata 1":
			return "status=\"ready\"\ninitial_uri=\"http://old\"", false
		case "request.metadata 2":
			return "status=\"ready\"\ninitial_uri=\"http://new\"", false
		}
		return "ERROR", false
	})
	setTelnet(t, addr)
	before := map[int]struct{}{1: {}}
	if rid, ok := WaitNewRequest(before, "http://new", 0.5); !ok || rid != 2 {
		t.Fatalf("rid=%d ok=%v", rid, ok)
	}
	if _, ok := WaitNewRequest(before, "http://missing", 0.05); ok {
		t.Fatalf("missing uri should time out")
	}
}

func TestStaleControlSessionReturnsNil(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	setTelnet(t, addr)
	if got := AllRIDs(); got != nil {
		t.Fatalf("AllRIDs=%v", got)
	}
	if _, ok := WaitNewRequest(map[int]struct{}{}, "annotate:liq_cue_in=1:http://x", 0.01); ok {
		t.Fatalf("should fail")
	}
}

func TestCommandsShareOneConnectionAndReopenOnce(t *testing.T) {
	fake, addr := startTelnet(t, func(_ int, line string) (string, bool) {
		if line == "q_example.queue" {
			return "28", false
		}
		return "784", false
	})
	setTelnet(t, addr)
	reply, err := Command("q_example.queue", 2.0)
	if err != nil || reply != "28" {
		t.Fatalf("reply=%q err=%v", reply, err)
	}
	reply, err = Command("request.metadata 28", 2.0)
	if err != nil || reply != "784" {
		t.Fatalf("reply=%q err=%v", reply, err)
	}
	fake.mu.Lock()
	conns := fake.conns
	sent := append([]string(nil), fake.lines...)
	fake.mu.Unlock()
	if conns != 1 {
		t.Fatalf("connections=%d want 1", conns)
	}
	if strings.Join(sent, "|") != "q_example.queue|request.metadata 28" {
		t.Fatalf("sent=%v", sent)
	}

	// A closed connection after a write is not replayed (the command may have
	// executed); the next command reconnects.
	resetMixerState()
	brokenFake, brokenAddr := startTelnet(t, func(connID int, line string) (string, bool) {
		if connID == 1 {
			return "28", true // close after reply
		}
		return "784", false
	})
	setTelnet(t, brokenAddr)
	if reply, err := Command("q_example.queue"); err != nil || reply != "28" {
		t.Fatalf("first: %q %v", reply, err)
	}
	if _, err := Command("q_example.queue"); err == nil {
		t.Fatal("command after closed connection was replayed")
	}
	if reply, err := Command("q_example.queue"); err != nil || reply != "784" {
		t.Fatalf("after reconnect: %q %v", reply, err)
	}
	brokenFake.mu.Lock()
	if brokenFake.conns != 2 {
		t.Fatalf("reconnect connections=%d want 2", brokenFake.conns)
	}
	brokenFake.mu.Unlock()
}

func TestCommandRejectsControlCharsAndSwitchesOnlyKnownCodecs(t *testing.T) {
	fake, addr := startTelnet(t, func(_ int, _ string) (string, bool) {
		return "Done", false
	})
	setTelnet(t, addr)
	if _, err := Command("out_test_mp3.start\nshutdown"); err == nil {
		t.Fatal("Command accepted a newline")
	}
	st := &config.Station{ID: "test", Name: "Test", StreamSet: []string{"mp3"}}
	if Start(st, "opus") {
		t.Fatal("Start accepted an unpublished codec")
	}
	if Start(st, "mp3\nshutdown") {
		t.Fatal("Start accepted a newline codec")
	}
	if !Stop(st, "mp3") {
		t.Fatal("Stop mp3 failed")
	}
	fake.mu.Lock()
	sent := strings.Join(fake.lines, ",")
	fake.mu.Unlock()
	if sent != "out_test_mp3.stop" {
		t.Fatalf("sent=%q", sent)
	}
}

func TestCommandTimeoutDoesNotReplay(t *testing.T) {
	release := make(chan struct{})
	fake, addr := startTelnet(t, func(_ int, line string) (string, bool) {
		if line == "hang" {
			<-release
			return "", false
		}
		return "ok", false
	})
	setTelnet(t, addr)
	if reply, err := Command("ok", 1.0); err != nil || reply != "ok" {
		t.Fatalf("first command: %q %v", reply, err)
	}
	if _, err := Command("hang", 0.05); err == nil {
		t.Fatal("timed-out command succeeded")
	}
	fake.mu.Lock()
	conns := fake.conns
	lines := append([]string(nil), fake.lines...)
	fake.mu.Unlock()
	close(release)
	if conns != 1 {
		t.Fatalf("timeout opened %d connections, want 1 (no replay)", conns)
	}
	if strings.Join(lines, ",") != "ok,hang" {
		t.Fatalf("sent lines = %v", lines)
	}
}

func TestClearWaitingContinuesPastConsumedRequest(t *testing.T) {
	fake, addr := startTelnet(t, func(_ int, line string) (string, bool) {
		switch line {
		case "q_example.queue":
			return "12 13", false
		case "q_example.remove 12":
			return "ERROR no such request", false
		case "q_example.remove 13":
			return "Done", false
		}
		return "ERROR unknown", false
	})
	setTelnet(t, addr)
	st := &config.Station{ID: "example", Name: "Example"}
	if !ClearWaiting(st) {
		t.Fatal("ClearWaiting failed after a per-request ERROR")
	}
	fake.mu.Lock()
	lines := strings.Join(fake.lines, ",")
	fake.mu.Unlock()
	if lines != "q_example.queue,q_example.remove 12,q_example.remove 13" {
		t.Fatalf("lines=%q", lines)
	}
}

func TestWriteNowReportsWriteErrors(t *testing.T) {
	st := setupStation(t)
	if err := os.MkdirAll(filepath.Dir(st.NowFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(st.NowFile(), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteNow(st, "A - B"); err == nil {
		t.Fatal("WriteNow succeeded when the now path is a directory")
	}
}

func TestSwitchesAndSkip(t *testing.T) {
	fake, addr := startTelnet(t, func(_ int, line string) (string, bool) {
		switch line {
		case "out_test_mp3.status":
			return "on", false
		case "stage_test.status", "out_test_opus.status":
			return "off", false
		}
		return "Done", false
	})
	setTelnet(t, addr)
	st := &config.Station{ID: "test", Name: "Test", StreamSet: []string{"mp3", "opus"}}
	if !Skip(st) {
		t.Fatalf("skip failed")
	}
	if !Start(st) {
		t.Fatalf("start failed")
	}
	if !Stop(st, "mp3") {
		t.Fatalf("stop mp3 failed")
	}
	fake.mu.Lock()
	got := strings.Join(fake.lines, ",")
	fake.mu.Unlock()
	want := "out_test_mp3.status,out_test_mp3.skip,out_test_mp3.start,out_test_opus.start,out_test_mp3.stop"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestSkipStageSkipsWithoutWaitingForStatus(t *testing.T) {
	fake, addr := startTelnet(t, func(_ int, line string) (string, bool) {
		if line != "stage_test.skip" {
			t.Errorf("unexpected command %q", line)
		}
		return "Done", false
	})
	setTelnet(t, addr)
	st := &config.Station{ID: "test", Name: "Test", StreamSet: []string{"mp3"}}
	if !SkipStage(st) {
		t.Fatalf("skip stage failed")
	}
	fake.mu.Lock()
	got := strings.Join(fake.lines, ",")
	fake.mu.Unlock()
	if got != "stage_test.skip" {
		t.Fatalf("got %q want %q", got, "stage_test.skip")
	}
}

func TestSkipUsesStagingClockDuringHandoff(t *testing.T) {
	fake, addr := startTelnet(t, func(_ int, line string) (string, bool) {
		switch line {
		case "stage_test.status":
			return "on", false
		case "out_test_mp3.status":
			return "off", false
		}
		return "Done", false
	})
	setTelnet(t, addr)
	st := &config.Station{ID: "test", Name: "Test", StreamSet: []string{"mp3"}}
	if !Skip(st) {
		t.Fatalf("skip failed")
	}
	fake.mu.Lock()
	got := strings.Join(fake.lines, ",")
	fake.mu.Unlock()
	want := "out_test_mp3.status,stage_test.status,stage_test.skip"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}
