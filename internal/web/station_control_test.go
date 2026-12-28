package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/directive"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/ledger"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/queue"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/synthetic"
	"github.com/rxavier/spica/internal/tags"
)

func readHistoryLines(t *testing.T, path string) []map[string]any {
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
			t.Fatal(err)
		}
		out = append(out, entry)
	}
	return out
}

func writeHistoryRows(t *testing.T, e *env, stationID string, rows []map[string]any) {
	t.Helper()
	path := filepath.Join(e.state, "history", stationID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	for _, row := range rows {
		data, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(data)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAdminDirectiveAPIAndQueueControls(t *testing.T) {
	e := setupWeb(t, twoStations)
	config.LiqTelnet = startTelnet(t, map[string]string{"q_example.queue": " "})
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "One", "A", "Record", 2020, 200)
	writeHistoryRows(t, e, "example", []map[string]any{
		{"t": "2026-11-24T18:05:00Z", "id": "t1", "title": "One", "artist": "A", "source": "picker", "why": "Ranker"},
	})
	cookie := e.login(t)

	rec := e.do(http.MethodPost, "/admin/api/directive/example",
		`{"kind":"energy","direction":"up"}`, "application/json", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"label":"Energy up"`) ||
		!strings.Contains(rec.Body.String(), `"remaining":4`) {
		t.Fatalf("set energy => %d %s", rec.Code, rec.Body.String())
	}
	dir, err := directive.Load(&config.Station{ID: "example"})
	if err != nil || dir == nil || dir.ReferenceID != "t1" || dir.Kind != directive.KindEnergy {
		t.Fatalf("stored directive = %+v, %v", dir, err)
	}

	rec = e.do(http.MethodGet, "/admin/stations/example?tab=queue", "", "", cookie)
	page := rec.Body.String()
	for _, want := range []string{"Skip now", "Energy up", "Energy down", "Change style",
		"Active: Energy up", "A — One", "Clear directive"} {
		if !strings.Contains(page, want) {
			t.Fatalf("queue page missing %q", want)
		}
	}
	rec = e.do(http.MethodGet, "/admin/stations", "", "", cookie)
	list := rec.Body.String()
	for _, want := range []string{"Skip now", "Energy up", "Energy down", "Change style",
		"Directive: Energy up", "A — One"} {
		if !strings.Contains(list, want) {
			t.Fatalf("stations page missing %q", want)
		}
	}
	rec = e.do(http.MethodPost, "/admin/stations/example/control",
		"action=energy&direction=down&surface=list", "application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Directive: Energy down") ||
		!strings.Contains(rec.Body.String(), `id="station-list"`) {
		t.Fatalf("list control energy down => %d %s", rec.Code, rec.Body.String())
	}

	rec = e.do(http.MethodPost, "/admin/stations/example/control",
		"action=energy&direction=down", "application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Active: Energy down") {
		t.Fatalf("control energy down => %d %s", rec.Code, rec.Body.String())
	}

	rec = e.do(http.MethodPost, "/admin/api/directive/example", `{"kind":"style"}`, "application/json", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"label":"Style change"`) {
		t.Fatalf("set style => %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(http.MethodPost, "/admin/api/directive/example",
		`{"kind":"energy","direction":"sideways"}`, "application/json", cookie)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad direction => %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(http.MethodPost, "/admin/api/directive/example", `{"kind":"clear"}`, "application/json", cookie)
	if rec.Code != 200 {
		t.Fatalf("clear => %d %s", rec.Code, rec.Body.String())
	}
	if dir, err := directive.Load(&config.Station{ID: "example"}); err != nil || dir != nil {
		t.Fatalf("directive survived clear: %+v, %v", dir, err)
	}
	rec = e.do(http.MethodPost, "/admin/stations/example/control",
		"action=clear", "application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "No active directive") {
		t.Fatalf("control clear => %d %s", rec.Code, rec.Body.String())
	}

	rec = e.do(http.MethodPost, "/admin/api/directive/example", `{"kind":"style"}`, "application/json")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth directive => %d", rec.Code)
	}
}

func TestDirectiveReplacesAlreadyQueuedNextTrack(t *testing.T) {
	e := setupWeb(t, twoStations)
	config.LiqTelnet = startTelnet(t, map[string]string{"q_example.queue": " "})
	conn := e.conn(t)
	ids := []string{"t0", "tqueued"}
	energies := []float32{0.10, 0.99}
	seedTrack(t, conn, "t0", "Call Me", "Metronomy", "Record", 2014, 200)
	seedTrack(t, conn, "tqueued", "Goats in Trees", "Foster the People", "Record", 2014, 200)
	for i := 0; i < 30; i++ {
		id := "cand" + string(rune('a'+i))
		ids = append(ids, id)
		energies = append(energies, float32(i+1)/31)
		seedTrack(t, conn, id, "Song "+id, "Artist "+id, "Record", 2014, 200)
	}
	featConn, err := features.Connect("", true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer featConn.Close()
	version := features.TagVersion("test")
	for i, id := range ids {
		var values [tags.TargetCount]float32
		values[tags.TargetEnergy] = energies[i]
		values[tags.TargetValence] = 0.5
		values[tags.TargetDanceability] = 0.5
		if err := features.SaveTags(featConn, id, values, version); err != nil {
			t.Fatal(err)
		}
	}
	oldTagger := picker.TaggerModelID
	picker.TaggerModelID = func(string) (string, error) { return "test", nil }
	t.Cleanup(func() { picker.TaggerModelID = oldTagger })

	writeHistoryRows(t, e, "example", []map[string]any{
		{"t": "2026-11-24T18:05:00Z", "id": "t0", "title": "Call Me", "artist": "Metronomy", "source": "picker", "why": "Ranker"},
	})
	stations, err := state.Stations()
	if err != nil {
		t.Fatal(err)
	}
	st := stations[0]
	if ok, err := queue.Push(st, "http://subsonic/rest/stream?id=tqueued", "Goats in Trees — Foster the People"); err != nil || !ok {
		t.Fatalf("queue waiting track: ok=%v err=%v", ok, err)
	}

	cookie := e.login(t)
	rec := e.do(http.MethodPost, "/admin/api/directive/example",
		`{"kind":"energy","direction":"up"}`, "application/json", cookie)
	if rec.Code != 200 {
		t.Fatalf("set energy => %d %s", rec.Code, rec.Body.String())
	}
	if got := queue.Queued(st); got == "" || strings.Contains(got, "Goats in Trees") {
		t.Fatalf("old waiting label survived: %q", got)
	}
	picks, err := os.ReadFile(filepath.Join(e.state, "history", "example.picks.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(picks)), "\n")
	var last map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil {
		t.Fatal(err)
	}
	queuedID := pyStr(last["id"])
	if queuedID == "" || queuedID == "tqueued" || queuedID == "t0" {
		t.Fatalf("waiting track was not replaced: %q picks=%s", queuedID, picks)
	}
	if last["reason"] != "Energy up" {
		t.Fatalf("replacement pick reason = %v", last["reason"])
	}
	dir, err := directive.Load(st)
	if err != nil || dir == nil {
		t.Fatalf("directive after replacement = %+v, %v", dir, err)
	}
	if dir.Remaining != picker.ContextSize-1 {
		t.Fatalf("directive remaining = %d, want %d", dir.Remaining, picker.ContextSize-1)
	}
}

func TestDirectiveReplacesMixerPendingTrack(t *testing.T) {
	e := setupWeb(t, twoStations)
	addr, sent := startTelnetWithLog(t, map[string]string{
		"q_example.queue":     "42",
		"request.metadata 42": `initial_uri="http://subsonic/rest/stream?id=tpending"`,
		"q_example.remove 42": "Done",
	})
	config.LiqTelnet = addr
	conn := e.conn(t)
	ids := []string{"t0", "tpending"}
	energies := []float32{0.10, 0.99}
	seedTrack(t, conn, "t0", "Call Me", "Metronomy", "Record", 2014, 200)
	seedTrack(t, conn, "tpending", "Goats in Trees", "Foster the People", "Record", 2014, 200)
	for i := 0; i < 30; i++ {
		id := "cand" + string(rune('a'+i))
		ids = append(ids, id)
		energies = append(energies, float32(i+1)/31)
		seedTrack(t, conn, id, "Song "+id, "Artist "+id, "Record", 2014, 200)
	}
	featConn, err := features.Connect("", true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer featConn.Close()
	version := features.TagVersion("test")
	for i, id := range ids {
		var values [tags.TargetCount]float32
		values[tags.TargetEnergy] = energies[i]
		values[tags.TargetValence] = 0.5
		values[tags.TargetDanceability] = 0.5
		if err := features.SaveTags(featConn, id, values, version); err != nil {
			t.Fatal(err)
		}
	}
	oldTagger := picker.TaggerModelID
	picker.TaggerModelID = func(string) (string, error) { return "test", nil }
	t.Cleanup(func() { picker.TaggerModelID = oldTagger })
	writeHistoryRows(t, e, "example", []map[string]any{
		{"t": "2026-11-24T18:05:00Z", "id": "t0", "title": "Call Me", "artist": "Metronomy", "source": "picker", "why": "Ranker"},
	})
	cookie := e.login(t)
	rec := e.do(http.MethodPost, "/admin/api/directive/example",
		`{"kind":"energy","direction":"up"}`, "application/json", cookie)
	if rec.Code != 200 {
		t.Fatalf("set energy => %d %s", rec.Code, rec.Body.String())
	}
	foundRemove := false
	for _, line := range sent() {
		if line == "q_example.remove 42" {
			foundRemove = true
		}
	}
	if !foundRemove {
		t.Fatalf("waiting mixer request was not removed: %v", sent())
	}
	picks, err := os.ReadFile(filepath.Join(e.state, "history", "example.picks.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(picks)), "\n")
	var last map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil {
		t.Fatal(err)
	}
	if id := pyStr(last["id"]); id == "" || id == "tpending" || id == "t0" {
		t.Fatalf("pending track was not excluded: %v", last)
	}
	if last["reason"] != "Energy up" {
		t.Fatalf("replacement pick reason = %v", last["reason"])
	}
}

func TestDirectiveFailsWhenWaitingQueueUnreadable(t *testing.T) {
	e := setupWeb(t, twoStations)
	conn := e.conn(t)
	seedTrack(t, conn, "t0", "Call Me", "Metronomy", "Record", 2014, 200)
	writeHistoryRows(t, e, "example", []map[string]any{
		{"t": "2026-11-24T18:05:00Z", "id": "t0", "title": "Call Me", "artist": "Metronomy", "source": "picker", "why": "Ranker"},
	})
	cookie := e.login(t)
	rec := e.do(http.MethodPost, "/admin/api/directive/example",
		`{"kind":"energy","direction":"up"}`, "application/json", cookie)
	if rec.Code == 200 {
		t.Fatalf("directive set succeeded without mixer queue: %s", rec.Body.String())
	}
	if dir, err := directive.Load(&config.Station{ID: "example"}); err != nil || dir != nil {
		t.Fatalf("directive saved despite failure: %+v, %v", dir, err)
	}
}

func TestSyntheticSkipNowReplacesPickAndReanchorsDirective(t *testing.T) {
	e := setupWeb(t, twoStations)
	conn := e.conn(t)
	seedTrack(t, conn, "t0", "Zero", "Z", "Record", 2019, 200)
	seedTrack(t, conn, "t1", "One", "A", "Record", 2020, 200)
	seedTrack(t, conn, "t2", "Two", "B", "Record", 2021, 200)
	seedTrack(t, conn, "t3", "Three", "C", "Record", 2022, 200)
	stamp := time.Now().UTC().Format(ledger.StampFormat)
	writeHistoryRows(t, e, "example", []map[string]any{
		{"t": stamp, "id": "t0", "title": "Zero", "artist": "Z", "source": "picker", "why": "Ranker"},
		{"t": stamp, "id": "t1", "title": "One", "artist": "A", "source": "picker", "why": "Ranker"},
	})
	stations, err := state.Stations()
	if err != nil {
		t.Fatal(err)
	}
	st := stations[0]
	synthetic.Enter(st)
	if !synthetic.IsSynthetic(st) || synthetic.CurrentTrackID(st) != "t1" {
		t.Fatalf("synthetic setup = %q", synthetic.CurrentTrackID(st))
	}
	cookie := e.login(t)

	rec := e.do(http.MethodPost, "/admin/api/directive/example",
		`{"kind":"energy","direction":"up"}`, "application/json", cookie)
	if rec.Code != 200 {
		t.Fatalf("set energy => %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(http.MethodPost, "/admin/api/skip/example", "", "", cookie)
	if rec.Code != 200 {
		t.Fatalf("skip => %d %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	picked := pyStr(body["id"])
	if picked == "" || picked == "t1" || picked == "t0" {
		t.Fatalf("skip pick = %q (%s)", picked, rec.Body.String())
	}
	if got := synthetic.CurrentTrackID(st); got != picked {
		t.Fatalf("synthetic current = %q, picked = %q", got, picked)
	}
	history := readHistoryLines(t, filepath.Join(e.state, "history", "example.jsonl"))
	marked := false
	for _, row := range history {
		if row["id"] == "t1" {
			marked = row["skipped"] == true
		}
	}
	if !marked {
		t.Fatalf("history after skip = %v", history)
	}
	dir, err := directive.Load(&config.Station{ID: "example"})
	if err != nil || dir == nil {
		t.Fatalf("directive after skip = %+v, %v", dir, err)
	}
	if dir.ReferenceID != "t0" {
		t.Fatalf("directive after skip = %+v", dir)
	}
}

func TestLiveSkipFailureLeavesHistoryUntouched(t *testing.T) {
	e := setupWeb(t, twoStations)
	conn := e.conn(t)
	seedTrack(t, conn, "t0", "Zero", "Z", "Record", 2019, 200)
	seedTrack(t, conn, "t1", "One", "A", "Record", 2020, 200)
	seedTrack(t, conn, "t2", "Two", "B", "Record", 2021, 200)
	writeHistoryRows(t, e, "example", []map[string]any{
		{"t": "2026-11-24T18:00:00Z", "id": "t0", "title": "Zero", "artist": "Z", "source": "picker", "why": "Ranker"},
		{"t": "2026-11-24T18:05:00Z", "id": "t1", "title": "One", "artist": "A", "source": "picker", "why": "Ranker"},
	})
	cookie := e.login(t)
	rec := e.do(http.MethodPost, "/admin/api/skip/example", "", "", cookie)
	if rec.Code == 200 {
		t.Fatalf("skip without mixer should fail: %s", rec.Body.String())
	}
	history := readHistoryLines(t, filepath.Join(e.state, "history", "example.jsonl"))
	if len(history) != 2 || history[1]["skipped"] != nil {
		t.Fatalf("failed skip mutated history: %v", history)
	}
	if _, err := os.Stat(filepath.Join(e.state, "queue", "example.txt")); !os.IsNotExist(err) {
		t.Fatalf("failed skip queued a track: %v", err)
	}
}
