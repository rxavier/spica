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
	"github.com/rxavier/spica/internal/ledger"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/synthetic"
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
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "One", "A", "Record", 2020, 200)
	writeHistoryRows(t, e, "example", []map[string]any{
		{"t": "2026-11-24T18:05:00Z", "id": "t1", "title": "One", "artist": "A", "source": "dj", "why": "Ranker"},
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

func TestSyntheticSkipNowReplacesPickAndReanchorsDirective(t *testing.T) {
	e := setupWeb(t, twoStations)
	conn := e.conn(t)
	seedTrack(t, conn, "t0", "Zero", "Z", "Record", 2019, 200)
	seedTrack(t, conn, "t1", "One", "A", "Record", 2020, 200)
	seedTrack(t, conn, "t2", "Two", "B", "Record", 2021, 200)
	seedTrack(t, conn, "t3", "Three", "C", "Record", 2022, 200)
	stamp := time.Now().UTC().Format(ledger.StampFormat)
	writeHistoryRows(t, e, "example", []map[string]any{
		{"t": stamp, "id": "t0", "title": "Zero", "artist": "Z", "source": "dj", "why": "Ranker"},
		{"t": stamp, "id": "t1", "title": "One", "artist": "A", "source": "dj", "why": "Ranker"},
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
		{"t": "2026-11-24T18:00:00Z", "id": "t0", "title": "Zero", "artist": "Z", "source": "dj", "why": "Ranker"},
		{"t": "2026-11-24T18:05:00Z", "id": "t1", "title": "One", "artist": "A", "source": "dj", "why": "Ranker"},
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
