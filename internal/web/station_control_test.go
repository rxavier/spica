package web

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/directive"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/icecast"
	"github.com/rxavier/spica/internal/live"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/plays"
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
	setTestOnAir(t, map[string]int{"/example.mp3": 1, "/library.mp3": 1})
	config.LiqTelnet = startTelnet(t, map[string]string{"q_example.queue": " "})
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "One", "A", "Record", 2020, 200)
	featConn, err := features.Connect("", true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer featConn.Close()
	if err := features.SaveTags(featConn, "t1", [tags.TargetCount]float32{0.5, 0.5, 0.5, 0.5, 0.5, 0.5}, features.TagVersion("test")); err != nil {
		t.Fatal(err)
	}
	if err := features.SaveEmbedding(featConn, "t1", []float32{1, 0}, "test", 2020); err != nil {
		t.Fatal(err)
	}
	oldTagger, oldRanker := picker.TaggerModelID, picker.RankerModelID
	picker.TaggerModelID = func(string) (string, error) { return "test", nil }
	picker.RankerModelID = func(string) (string, error) { return "test", nil }
	t.Cleanup(func() {
		picker.TaggerModelID, picker.RankerModelID = oldTagger, oldRanker
	})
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
		"also skip current", "already queued track", "Active: Energy up", "A — One", "Clear directive"} {
		if !strings.Contains(page, want) {
			t.Fatalf("queue page missing %q", want)
		}
	}
	rec = e.do(http.MethodGet, "/admin/stations", "", "", cookie)
	list := rec.Body.String()
	for _, want := range []string{"Skip now", "Energy up", "Energy down", "Change style",
		"also skip current", "Directive: Energy up", "A — One"} {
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
	if dir.Remaining != picker.ContextSize {
		t.Fatalf("directive remaining before airing = %d, want %d", dir.Remaining, picker.ContextSize)
	}
	plays.Record(st, "ignored\t"+queuedID)
	dir, err = directive.Load(st)
	if err != nil || dir == nil || dir.Remaining != picker.ContextSize-1 {
		t.Fatalf("directive after airing = %+v, %v, want remaining %d", dir, err, picker.ContextSize-1)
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

func TestOffAirControlsAreRejectedWithoutMutation(t *testing.T) {
	e := setupWeb(t, twoStations)
	conn := e.conn(t)
	seedTrack(t, conn, "t0", "Zero", "Z", "Record", 2019, 200)
	seedTrack(t, conn, "t1", "One", "A", "Record", 2020, 200)
	seedTrack(t, conn, "t2", "Two", "B", "Record", 2021, 200)
	writeHistoryRows(t, e, "example", []map[string]any{
		{"t": "2026-11-24T18:05:00Z", "id": "t0", "title": "Zero", "artist": "Z", "source": "picker", "why": "Ranker"},
		{"t": "2026-11-24T18:10:00Z", "id": "t1", "title": "One", "artist": "A", "source": "picker", "why": "Ranker"},
	})
	stations, err := state.Stations()
	if err != nil {
		t.Fatal(err)
	}
	st := stations[0]
	live.Enter(st)
	if !live.IsSynthetic(st) {
		t.Fatal("station should be synthetic off air")
	}
	stationOnAirFn = func(s *config.Station) bool { return stationOnAirIn(s, nil) }
	if stationOnAir(st) {
		t.Fatal("off-air station reported on air")
	}
	historyPath := filepath.Join(e.state, "history", "example.jsonl")
	beforeHistory, err := os.ReadFile(historyPath)
	if err != nil {
		t.Fatal(err)
	}
	beforeNow, _ := os.ReadFile(st.NowFile())
	beforePicks, picksErr := os.ReadFile(st.PicksFile())
	if picksErr != nil && !os.IsNotExist(picksErr) {
		t.Fatal(picksErr)
	}
	cookie := e.login(t)
	requests := []struct {
		method, target, body, ct string
	}{
		{http.MethodPost, "/admin/api/skip/example", "", ""},
		{http.MethodPost, "/admin/api/pick/example", "", ""},
		{http.MethodPost, "/admin/api/directive/example", `{"kind":"energy","direction":"up"}`, "application/json"},
		{http.MethodPost, "/admin/api/directive/example", `{"kind":"energy","direction":"up","skip":true}`, "application/json"},
		{http.MethodPost, "/admin/api/directive/example", `{"kind":"clear"}`, "application/json"},
		{http.MethodPost, "/admin/stations/example/control", "action=skip", "application/x-www-form-urlencoded"},
		{http.MethodPost, "/admin/stations/example/control", "action=energy&direction=up", "application/x-www-form-urlencoded"},
		{http.MethodPost, "/admin/stations/example/control", "action=energy&direction=up&skip=1", "application/x-www-form-urlencoded"},
		{http.MethodPost, "/admin/stations/example/control", "action=style", "application/x-www-form-urlencoded"},
		{http.MethodPost, "/admin/stations/example/control", "action=clear", "application/x-www-form-urlencoded"},
	}
	for _, req := range requests {
		rec := e.do(req.method, req.target, req.body, req.ct, cookie)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s %s off air => %d %s, want 422", req.method, req.target, rec.Code, rec.Body.String())
		}
	}
	afterHistory, err := os.ReadFile(historyPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterHistory) != string(beforeHistory) {
		t.Fatalf("off-air controls mutated history:\nbefore=%s\nafter=%s", beforeHistory, afterHistory)
	}
	afterNow, _ := os.ReadFile(st.NowFile())
	if string(afterNow) != string(beforeNow) {
		t.Fatalf("off-air controls mutated the now file: before=%q after=%q", beforeNow, afterNow)
	}
	if dir, err := directive.Load(st); err != nil || dir != nil {
		t.Fatalf("off-air controls left a directive: %+v, %v", dir, err)
	}
	if got := queue.Queued(st); got != "" {
		t.Fatalf("off-air controls queued a track: %q", got)
	}
	afterPicks, picksErr := os.ReadFile(st.PicksFile())
	if picksErr != nil && !os.IsNotExist(picksErr) {
		t.Fatal(picksErr)
	}
	if string(afterPicks) != string(beforePicks) {
		t.Fatalf("off-air controls mutated the pick ledger: before=%s after=%s", beforePicks, afterPicks)
	}
	list := e.do(http.MethodGet, "/admin/partials/stations", "", "", cookie)
	if list.Code != 200 || !strings.Contains(list.Body.String(), "Off air — pick controls") ||
		!strings.Contains(list.Body.String(), " disabled>Skip now") {
		t.Fatalf("off-air station list not disabled: %d %s", list.Code, list.Body.String())
	}
	queuePage := e.do(http.MethodGet, "/admin/stations/example/queue", "", "", cookie)
	if queuePage.Code != 200 || !strings.Contains(queuePage.Body.String(), "Off air — pick controls") ||
		!strings.Contains(queuePage.Body.String(), " disabled>Skip now") {
		t.Fatalf("off-air queue page not disabled: %d %s", queuePage.Code, queuePage.Body.String())
	}
}

func TestStatusAndStationListShareOnAirSnapshot(t *testing.T) {
	e := setupWeb(t, `{"stations":[{"id":"multi","name":"Multi","streams":["mp3","opus"]}]}`)
	setTestOnAir(t, map[string]int{"/multi.mp3": 0, "/multi.opus": 2})
	cookie := e.login(t)
	rec := e.do(http.MethodGet, "/admin/api/status", "", "", cookie)
	if rec.Code != 200 {
		t.Fatalf("status => %d %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	st := body["stations"].(map[string]any)["multi"].(map[string]any)
	if intOrZero(st["listeners"]) != 2 || pyStr(st["on_air"]) != "Now Playing" {
		t.Fatalf("status snapshot mismatch: listeners=%v on_air=%q", st["listeners"], st["on_air"])
	}
	list := e.do(http.MethodGet, "/admin/partials/stations", "", "", cookie)
	if list.Code != 200 || !strings.Contains(list.Body.String(), `<span class="badge in">on air</span>`) ||
		!strings.Contains(list.Body.String(), `· 2 listeners`) {
		t.Fatalf("station list snapshot mismatch: %d %s", list.Code, list.Body.String())
	}
	queuePage := e.do(http.MethodGet, "/admin/stations/multi/queue", "", "", cookie)
	if queuePage.Code != 200 || strings.Contains(queuePage.Body.String(), "Off air — pick controls") ||
		!strings.Contains(queuePage.Body.String(), "already queued track") {
		t.Fatalf("queue view snapshot mismatch: %d %s", queuePage.Code, queuePage.Body.String())
	}
}

func TestStationOnAirRequiresLiveMountAndListener(t *testing.T) {
	setupWeb(t, twoStations)
	stations, err := state.Stations()
	if err != nil {
		t.Fatal(err)
	}
	st := stations[0]
	live.Reset()
	synthetic.Reset()
	if stationOnAirIn(st, nil) {
		t.Fatal("no mount reported on air")
	}
	states := map[string]icecast.MountState{
		"/example.mp3": {Mount: "/example.mp3", Listeners: 0},
	}
	if stationOnAirIn(st, states) {
		t.Fatal("live mount with zero listeners reported on air")
	}
	states["/example.mp3"] = icecast.MountState{Mount: "/example.mp3", Listeners: 2}
	if !stationOnAirIn(st, states) {
		t.Fatal("live mount with listeners not reported on air")
	}
	live.Enter(st)
	if stationOnAirIn(st, states) {
		t.Fatal("synthetic station reported on air despite stale mount")
	}
}

func TestLiveSkipPromotesQueuedTrackWithoutPicking(t *testing.T) {
	e := setupWeb(t, twoStations)
	addr, sent := startTelnetWithLog(t, map[string]string{
		"q_example.queue":        "42",
		"request.metadata 42":    `initial_uri="http://subsonic/rest/stream?id=tqueued"`,
		"out_example_mp3.status": "on",
		"out_example_mp3.skip":   "Done",
	})
	config.LiqTelnet = addr
	conn := e.conn(t)
	seedTrack(t, conn, "t0", "Zero", "Z", "Record", 2019, 200)
	seedTrack(t, conn, "t1", "One", "A", "Record", 2020, 200)
	seedTrack(t, conn, "tqueued", "Queued", "Q", "Record", 2021, 200)
	writeHistoryRows(t, e, "example", []map[string]any{
		{"t": "2026-11-24T18:00:00Z", "id": "t0", "title": "Zero", "artist": "Z", "source": "picker", "why": "Ranker"},
		{"t": "2026-11-24T18:05:00Z", "id": "t1", "title": "One", "artist": "A", "source": "picker", "why": "Ranker"},
	})
	cookie := e.login(t)
	rec := e.do(http.MethodPost, "/admin/api/skip/example", "", "", cookie)
	if rec.Code != 200 {
		t.Fatalf("skip => %d %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if pyStr(body["id"]) != "tqueued" || pyStr(body["why"]) != "Queued" || body["cut"] != true || body["queued"] != true {
		t.Fatalf("skip response = %v (%s)", body, rec.Body.String())
	}
	history := readHistoryLines(t, filepath.Join(e.state, "history", "example.jsonl"))
	if len(history) != 2 || history[1]["id"] != "t1" || history[1]["skipped"] != true {
		t.Fatalf("history after queued skip = %v", history)
	}
	if _, err := os.Stat(filepath.Join(e.state, "history", "example.picks.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("queued skip wrote a pick: %v", err)
	}
	for _, line := range sent() {
		if strings.HasPrefix(line, "q_example.remove") {
			t.Fatalf("queued skip removed the waiting request: %v", sent())
		}
	}
	foundSkip := false
	for _, line := range sent() {
		if line == "out_example_mp3.skip" {
			foundSkip = true
		}
	}
	if !foundSkip {
		t.Fatalf("mixer skip was not sent: %v", sent())
	}
}

func TestDirectiveWithSkipCutsToItsFirstPick(t *testing.T) {
	e := setupWeb(t, twoStations)
	queuePath := filepath.Join(e.state, "queue", "example.txt")
	addr := startTelnetFunc(t, func(line string) string {
		uri := ""
		if data, err := os.ReadFile(queuePath); err == nil {
			uri = strings.TrimSpace(string(data))
		}
		switch line {
		case "q_example.queue":
			if uri == "" {
				return " "
			}
			return "42"
		case "request.metadata 42":
			if uri == "" {
				return `initial_uri=""`
			}
			return `initial_uri="` + strings.ReplaceAll(uri, `"`, `\"`) + `"`
		case "q_example.remove 42":
			return "Done"
		case "out_example_mp3.status":
			return "on"
		case "out_example_mp3.skip":
			return "Done"
		}
		return "ERROR unknown"
	})
	config.LiqTelnet = addr
	conn := e.conn(t)
	ids := []string{"tprev", "t0", "tqueued"}
	energies := []float32{0.5, 0.10, 0.99}
	seedTrack(t, conn, "tprev", "Before", "P", "Record", 2014, 200)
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
		{"t": "2026-11-24T18:00:00Z", "id": "tprev", "title": "Before", "artist": "P", "source": "picker", "why": "Ranker"},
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
	rec := e.do(http.MethodPost, "/admin/stations/example/control",
		"action=energy&direction=up&skip=1", "application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Pick directive set and current track skipped.") ||
		!strings.Contains(rec.Body.String(), "4 picks left") {
		t.Fatalf("directive+skip => %d %s", rec.Code, rec.Body.String())
	}
	history := readHistoryLines(t, filepath.Join(e.state, "history", "example.jsonl"))
	if history[len(history)-1]["id"] != "t0" || history[len(history)-1]["skipped"] != true {
		t.Fatalf("history after directive+skip = %v", history)
	}
	picks, err := os.ReadFile(filepath.Join(e.state, "history", "example.picks.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	pickLines := strings.Split(strings.TrimSpace(string(picks)), "\n")
	if len(pickLines) != 1 {
		t.Fatalf("directive+skip wrote %d picks, want 1:\n%s", len(pickLines), picks)
	}
	var last map[string]any
	if err := json.Unmarshal([]byte(pickLines[0]), &last); err != nil {
		t.Fatal(err)
	}
	if last["reason"] != "Energy up" {
		t.Fatalf("directive pick reason = %v", last["reason"])
	}
	dir, err := directive.Load(st)
	if err != nil || dir == nil || dir.Remaining != picker.ContextSize || dir.ReferenceID != "t0" {
		t.Fatalf("directive before airing = %+v, %v", dir, err)
	}
	plays.Record(st, "ignored\t"+pyStr(last["id"]))
	dir, err = directive.Load(st)
	if err != nil || dir == nil || dir.Remaining != picker.ContextSize-1 || dir.ReferenceID != "t0" {
		t.Fatalf("directive after airing = %+v, %v", dir, err)
	}
}

func TestDirectiveWithSkipAPIReportsPostSkipDirective(t *testing.T) {
	e := setupWeb(t, twoStations)
	queuePath := filepath.Join(e.state, "queue", "example.txt")
	addr := startTelnetFunc(t, func(line string) string {
		uri := ""
		if data, err := os.ReadFile(queuePath); err == nil {
			uri = strings.TrimSpace(string(data))
		}
		switch line {
		case "q_example.queue":
			if uri == "" {
				return " "
			}
			return "42"
		case "request.metadata 42":
			if uri == "" {
				return `initial_uri=""`
			}
			return `initial_uri="` + strings.ReplaceAll(uri, `"`, `\"`) + `"`
		case "q_example.remove 42":
			return "Done"
		case "out_example_mp3.status":
			return "on"
		case "out_example_mp3.skip":
			return "Done"
		}
		return "ERROR unknown"
	})
	config.LiqTelnet = addr
	conn := e.conn(t)
	ids := []string{"tprev", "t0"}
	energies := []float32{0.5, 0.10}
	seedTrack(t, conn, "tprev", "Before", "P", "Record", 2014, 200)
	seedTrack(t, conn, "t0", "Call Me", "Metronomy", "Record", 2014, 200)
	for i := 0; i < 20; i++ {
		id := "cand" + string(rune('a'+i))
		ids = append(ids, id)
		energies = append(energies, float32(i+1)/21)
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
		{"t": "2026-11-24T18:00:00Z", "id": "tprev", "title": "Before", "artist": "P", "source": "picker", "why": "Ranker"},
		{"t": "2026-11-24T18:05:00Z", "id": "t0", "title": "Call Me", "artist": "Metronomy", "source": "picker", "why": "Ranker"},
	})
	cookie := e.login(t)
	rec := e.do(http.MethodPost, "/admin/api/directive/example",
		`{"kind":"energy","direction":"up","skip":true}`, "application/json", cookie)
	if rec.Code != 200 {
		t.Fatalf("directive+skip API => %d %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	dir, _ := body["directive"].(map[string]any)
	if body["cut"] != true || pyStr(body["why"]) != "Energy up" || pyStr(body["id"]) == "" {
		t.Fatalf("directive+skip API response = %v", body)
	}
	if dir == nil || pyStr(dir["reference_id"]) != "t0" || dir["remaining"] != float64(picker.ContextSize) {
		t.Fatalf("directive+skip API directive before airing = %v (want reference t0, remaining %d)", body["directive"], picker.ContextSize)
	}
	stations, err := state.Stations()
	if err != nil {
		t.Fatal(err)
	}
	st := stations[0]
	plays.Record(st, "ignored\t"+pyStr(body["id"]))
	loaded, err := directive.Load(st)
	if err != nil || loaded == nil || loaded.Remaining != picker.ContextSize-1 {
		t.Fatalf("directive after airing = %+v, %v", loaded, err)
	}
}

func TestFreshLiveSkipFailureRestoresQueueAndHistory(t *testing.T) {
	e := setupWeb(t, twoStations)
	queuePath := filepath.Join(e.state, "queue", "example.txt")
	addr := startTelnetFunc(t, func(line string) string {
		uri := ""
		if data, err := os.ReadFile(queuePath); err == nil {
			uri = strings.TrimSpace(string(data))
		}
		switch line {
		case "q_example.queue":
			if strings.Contains(uri, "id=t1") {
				return "42"
			}
			return " "
		case "request.metadata 42":
			if !strings.Contains(uri, "id=t1") {
				return `initial_uri=""`
			}
			return `initial_uri="` + strings.ReplaceAll(uri, `"`, `\"`) + `"`
		case "q_example.remove 42":
			return "Done"
		case "out_example_mp3.status":
			return "on"
		case "out_example_mp3.skip":
			return "ERROR cannot skip"
		case "stage_example.status":
			return "off"
		}
		return "ERROR unknown"
	})
	config.LiqTelnet = addr
	conn := e.conn(t)
	seedTrack(t, conn, "t0", "Zero", "Z", "Record", 2019, 200)
	seedTrack(t, conn, "told", "Old", "O", "Record", 2020, 200)
	seedTrack(t, conn, "t1", "One", "A", "Record", 2021, 200)
	writeHistoryRows(t, e, "example", []map[string]any{
		{"t": "2026-11-24T18:05:00Z", "id": "t0", "title": "Zero", "artist": "Z", "source": "picker", "why": "Ranker"},
	})
	stations, err := state.Stations()
	if err != nil {
		t.Fatal(err)
	}
	st := stations[0]
	if ok, err := queue.Push(st, "http://subsonic/rest/stream?id=told", "Old — Queued"); err != nil || !ok {
		t.Fatalf("seed old queue: ok=%v err=%v", ok, err)
	}
	cookie := e.login(t)
	rec := e.do(http.MethodPost, "/admin/api/skip/example", "", "", cookie)
	if rec.Code != 200 {
		t.Fatalf("skip failure response => %d %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["cut"] != false {
		t.Fatalf("failed skip cut = %v (%s)", body["cut"], rec.Body.String())
	}
	if got := queue.Queued(st); got != "Old — Queued" {
		t.Fatalf("failed skip queue = %q, want restored old track", got)
	}
	history := readHistoryLines(t, filepath.Join(e.state, "history", "example.jsonl"))
	if len(history) != 1 || history[0]["skipped"] != nil {
		t.Fatalf("failed skip mutated history: %v", history)
	}
	if _, err := os.Stat(filepath.Join(e.state, "history", "example.picks.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("failed skip left a pick-ledger entry: %v", err)
	}
}

func TestLiveDirectiveReplacementFailureRestoresDirectiveAndWaiting(t *testing.T) {
	e := setupWeb(t, twoStations)
	var mu sync.Mutex
	queueCalls := 0
	addr := startTelnetFunc(t, func(line string) string {
		switch line {
		case "q_example.queue":
			mu.Lock()
			queueCalls++
			n := queueCalls
			mu.Unlock()
			if n <= 2 {
				return "42"
			}
			return "ERROR mixer busy"
		case "request.metadata 42":
			return `initial_uri="http://subsonic/rest/stream?id=tpending"`
		case "q_example.remove 42":
			return "Done"
		}
		return "ERROR unknown"
	})
	config.LiqTelnet = addr
	conn := e.conn(t)
	seedTrack(t, conn, "t0", "Call Me", "Metronomy", "Record", 2014, 200)
	seedTrack(t, conn, "tpending", "Goats in Trees", "Foster the People", "Record", 2014, 200)
	energies := []float32{0.10, 0.99}
	candidates := make([]string, 0, 20)
	for i := 0; i < 20; i++ {
		id := "cand" + string(rune('a'+i))
		candidates = append(candidates, id)
		energies = append(energies, float32(i+1)/21)
		seedTrack(t, conn, id, "Song "+id, "Artist "+id, "Record", 2014, 200)
	}
	featConn, err := features.Connect("", true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer featConn.Close()
	version := features.TagVersion("test")
	for i, id := range append([]string{"t0", "tpending"}, candidates...) {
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
	previous, err := directive.Save(st, directive.State{
		Kind: directive.KindEnergy, Direction: directive.DirDown,
		ReferenceID: "t0", Remaining: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	cookie := e.login(t)
	rec := e.do(http.MethodPost, "/admin/api/directive/example",
		`{"kind":"energy","direction":"up"}`, "application/json", cookie)
	if rec.Code == 200 {
		t.Fatalf("directive replacement succeeded despite clear failure: %s", rec.Body.String())
	}
	got, err := directive.Load(st)
	if err != nil || got == nil {
		t.Fatalf("directive after rollback = %+v, %v", got, err)
	}
	if got.Generation != previous.Generation || got.Kind != previous.Kind ||
		got.Direction != previous.Direction || got.ReferenceID != previous.ReferenceID ||
		got.Remaining != previous.Remaining {
		t.Fatalf("directive after rollback = %+v, want %+v", got, previous)
	}
	if id := queue.QueuedID(st); id != "tpending" {
		t.Fatalf("waiting track after rollback = %q, want tpending", id)
	}
	if _, err := os.Stat(filepath.Join(e.state, "history", "example.picks.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("failed directive replacement left a pick-ledger entry: %v", err)
	}
}

func TestFreshLiveSkipChargesOnlyAiredDirectivePick(t *testing.T) {
	e := setupWeb(t, twoStations)
	queuePath := filepath.Join(e.state, "queue", "example.txt")
	addr := startTelnetFunc(t, func(line string) string {
		data, _ := os.ReadFile(queuePath)
		uri := strings.TrimSpace(string(data))
		switch line {
		case "q_example.queue":
			if uri == "" || strings.Contains(uri, "id=told") {
				return " "
			}
			return "42"
		case "request.metadata 42":
			if uri == "" || strings.Contains(uri, "id=told") {
				return `initial_uri=""`
			}
			return `initial_uri="` + strings.ReplaceAll(uri, `"`, `\"`) + `" status="ready"`
		case "q_example.remove 42":
			return "Done"
		case "out_example_mp3.status":
			return "on"
		case "out_example_mp3.skip":
			return "Done"
		}
		return "ERROR unknown"
	})
	config.LiqTelnet = addr
	conn := e.conn(t)
	ids := []string{"tref", "tprev", "t0", "told"}
	energies := []float32{0.10, 0.50, 0.50, 0.99}
	seedTrack(t, conn, "tref", "Reference", "R", "Record", 2010, 200)
	seedTrack(t, conn, "tprev", "Before", "P", "Record", 2011, 200)
	seedTrack(t, conn, "t0", "Zero", "Z", "Record", 2012, 200)
	seedTrack(t, conn, "told", "Old", "O", "Record", 2013, 200)
	for i := 0; i < 20; i++ {
		id := "cand" + string(rune('a'+i))
		ids = append(ids, id)
		energies = append(energies, float32(i+1)/21)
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
		{"t": "2026-11-24T18:00:00Z", "id": "tprev", "title": "Before", "artist": "P", "source": "picker", "why": "Ranker"},
		{"t": "2026-11-24T18:05:00Z", "id": "t0", "title": "Zero", "artist": "Z", "source": "picker", "why": "Ranker"},
	})
	stations, err := state.Stations()
	if err != nil {
		t.Fatal(err)
	}
	st := stations[0]
	saved, err := directive.Save(st, directive.State{
		Kind: directive.KindEnergy, Direction: directive.DirUp,
		ReferenceID: "tref", Remaining: picker.ContextSize,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.RecordPick(st, "told", "Old", "O", "Energy up", "",
		map[string]any{"directive_generation": saved.Generation}); err != nil {
		t.Fatal(err)
	}
	if ok, err := queue.Push(st, "http://subsonic/rest/stream?id=told", "Old — O"); err != nil || !ok {
		t.Fatalf("queue displaced track: ok=%v err=%v", ok, err)
	}
	cookie := e.login(t)
	rec := e.do(http.MethodPost, "/admin/api/skip/example", "", "", cookie)
	if rec.Code != 200 {
		t.Fatalf("skip => %d %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["cut"] != true || pyStr(body["id"]) == "" || pyStr(body["id"]) == "told" {
		t.Fatalf("skip response = %v", body)
	}
	dir, err := directive.Load(st)
	if err != nil || dir == nil {
		t.Fatalf("directive after skip = %+v, %v", dir, err)
	}
	if dir.Remaining != picker.ContextSize {
		t.Fatalf("directive remaining before airing = %d, want %d", dir.Remaining, picker.ContextSize)
	}
	history := readHistoryLines(t, filepath.Join(e.state, "history", "example.jsonl"))
	if history[len(history)-1]["id"] != "t0" || history[len(history)-1]["skipped"] != true {
		t.Fatalf("history after skip = %v", history)
	}
	plays.Record(st, "ignored\t"+pyStr(body["id"]))
	if dir, err = directive.Load(st); err != nil || dir == nil || dir.Remaining != picker.ContextSize-1 {
		t.Fatalf("directive after airing = %+v, %v, want remaining %d", dir, err, picker.ContextSize-1)
	}
}

func TestSkipToQueuedDirectivePickChargesOnAiring(t *testing.T) {
	e := setupWeb(t, twoStations)
	addr, _ := startTelnetWithLog(t, map[string]string{
		"q_example.queue":        "42",
		"request.metadata 42":    `initial_uri="http://subsonic/rest/stream?id=tqueued"`,
		"out_example_mp3.status": "on",
		"out_example_mp3.skip":   "Done",
	})
	config.LiqTelnet = addr
	conn := e.conn(t)
	seedTrack(t, conn, "t0", "Zero", "Z", "Record", 2019, 200)
	seedTrack(t, conn, "tqueued", "Queued", "Q", "Record", 2021, 200)
	writeHistoryRows(t, e, "example", []map[string]any{
		{"t": "2026-11-24T18:00:00Z", "id": "t0", "title": "Zero", "artist": "Z", "source": "picker", "why": "Ranker"},
	})
	stations, err := state.Stations()
	if err != nil {
		t.Fatal(err)
	}
	st := stations[0]
	saved, err := directive.Save(st, directive.State{
		Kind: directive.KindEnergy, Direction: directive.DirUp,
		ReferenceID: "tref", Remaining: picker.ContextSize,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.RecordPick(st, "tqueued", "Queued", "Q", "Energy up", "",
		map[string]any{"directive_generation": saved.Generation}); err != nil {
		t.Fatal(err)
	}
	cookie := e.login(t)
	rec := e.do(http.MethodPost, "/admin/api/skip/example", "", "", cookie)
	if rec.Code != 200 {
		t.Fatalf("skip => %d %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["cut"] != true || body["queued"] != true || pyStr(body["id"]) != "tqueued" {
		t.Fatalf("queued skip response = %v", body)
	}
	dir, err := directive.Load(st)
	if err != nil || dir == nil || dir.Remaining != picker.ContextSize {
		t.Fatalf("directive before queued pick airs = %+v, %v", dir, err)
	}
	plays.Record(st, "ignored\ttqueued")
	if dir, err = directive.Load(st); err != nil || dir == nil || dir.Remaining != picker.ContextSize-1 {
		t.Fatalf("directive after queued pick airs = %+v, %v", dir, err)
	}
}

func TestForcePickChargesOnlyAiredDirectivePick(t *testing.T) {
	e := setupWeb(t, twoStations)
	config.LiqTelnet = startTelnet(t, map[string]string{"q_example.queue": " "})
	conn := e.conn(t)
	ids := []string{"tref", "t0", "told"}
	energies := []float32{0.10, 0.50, 0.99}
	seedTrack(t, conn, "tref", "Reference", "R", "Record", 2010, 200)
	seedTrack(t, conn, "t0", "Zero", "Z", "Record", 2012, 200)
	seedTrack(t, conn, "told", "Old", "O", "Record", 2013, 200)
	for i := 0; i < 20; i++ {
		id := "cand" + string(rune('a'+i))
		ids = append(ids, id)
		energies = append(energies, float32(i+1)/21)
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
		{"t": "2026-11-24T18:05:00Z", "id": "t0", "title": "Zero", "artist": "Z", "source": "picker", "why": "Ranker"},
	})
	stations, err := state.Stations()
	if err != nil {
		t.Fatal(err)
	}
	st := stations[0]
	saved, err := directive.Save(st, directive.State{
		Kind: directive.KindEnergy, Direction: directive.DirUp,
		ReferenceID: "tref", Remaining: picker.ContextSize,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.RecordPick(st, "told", "Old", "O", "Energy up", "",
		map[string]any{"directive_generation": saved.Generation}); err != nil {
		t.Fatal(err)
	}
	if ok, err := queue.Push(st, "http://subsonic/rest/stream?id=told", "Old — O"); err != nil || !ok {
		t.Fatalf("queue displaced track: ok=%v err=%v", ok, err)
	}
	cookie := e.login(t)
	rec := e.do(http.MethodPost, "/admin/api/pick/example", "", "", cookie)
	if rec.Code != 200 {
		t.Fatalf("force pick => %d %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(pyStr(body["track"]), "Old") || pyStr(body["track"]) == "" {
		t.Fatalf("force pick response = %v", body)
	}
	dir, err := directive.Load(st)
	if err != nil || dir == nil {
		t.Fatalf("directive after force pick = %+v, %v", dir, err)
	}
	if dir.Remaining != picker.ContextSize {
		t.Fatalf("directive remaining before airing = %d, want %d", dir.Remaining, picker.ContextSize)
	}
	picks, err := os.ReadFile(st.PicksFile())
	if err != nil {
		t.Fatal(err)
	}
	pickLines := strings.Split(strings.TrimSpace(string(picks)), "\n")
	var last map[string]any
	if err := json.Unmarshal([]byte(pickLines[len(pickLines)-1]), &last); err != nil {
		t.Fatal(err)
	}
	plays.Record(st, "ignored\t"+pyStr(last["id"]))
	if dir, err = directive.Load(st); err != nil || dir == nil || dir.Remaining != picker.ContextSize-1 {
		t.Fatalf("directive after airing = %+v, %v, want remaining %d", dir, err, picker.ContextSize-1)
	}
}

func TestOffAirNowPlayingReadsSyntheticClock(t *testing.T) {
	e := setupWeb(t, twoStations)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "One", "A", "Record", 2020, 200)
	stations, err := state.Stations()
	if err != nil {
		t.Fatal(err)
	}
	st := stations[0]
	live.Enter(st)
	eCur, ok := synthetic.Current(st)
	if !ok || eCur.TrackID != "t1" {
		t.Fatalf("synthetic current = %+v, %v", eCur, ok)
	}
	if _, err := os.Stat(st.NowFile()); !os.IsNotExist(err) {
		t.Fatalf("synthetic clock created a mixer now file: %v", err)
	}
	now := NowPlaying(st)
	if pyStr(now["track_id"]) != "t1" || pyStr(now["artist"]) != "A" || pyStr(now["song"]) != "One" {
		t.Fatalf("off-air now playing = %v", now)
	}
	timing := buildNowTiming(st, now, nil)
	if intOrZero(timing["duration"]) != 200 || pyStr(timing["started_at"]) == "" {
		t.Fatalf("off-air timing = %v", timing)
	}
	history := queue.Recent(st, 1)
	if len(history) != 1 || history[0]["offair"] != true {
		t.Fatalf("off-air history = %v", history)
	}
}

func TestNowPlayingPrefersIDStampedNowLine(t *testing.T) {
	e := setupWeb(t, twoStations)
	conn := e.conn(t)
	seedTrack(t, conn, "dupid", "Actual Song", "Actual Artist", "Record", 2020, 200)
	stations, err := state.Stations()
	if err != nil {
		t.Fatal(err)
	}
	st := stations[0]
	if err := os.MkdirAll(filepath.Dir(st.NowFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.NowFile(), []byte("Old - Title\tdupid\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := buildNowPlaying(st, icecast.MountState{Title: "Old - Title"}, true, nil)
	if got := pyStr(now["track_id"]); got != "dupid" {
		t.Fatalf("track_id = %q, want exact id-stamped now line", got)
	}
}

func TestDirectiveRejectsMissingFeatureData(t *testing.T) {
	e := setupWeb(t, twoStations)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "One", "A", "Record", 2020, 200)
	writeHistoryRows(t, e, "example", []map[string]any{
		{"t": "2026-11-24T18:05:00Z", "id": "t1", "title": "One", "artist": "A", "source": "picker", "why": "Ranker"},
	})
	cookie := e.login(t)
	rec := e.do(http.MethodPost, "/admin/api/directive/example",
		`{"kind":"energy","direction":"up"}`, "application/json", cookie)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("energy without tags => %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(http.MethodPost, "/admin/api/directive/example", `{"kind":"style"}`, "application/json", cookie)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("style without embeddings => %d %s", rec.Code, rec.Body.String())
	}
}

func TestAdminFragmentRoutesAndHXRedirect(t *testing.T) {
	e := setupWeb(t, twoStations)
	cookie := e.login(t)
	page := e.do(http.MethodGet, "/admin/stations/example?tab=queue", "", "", cookie)
	if page.Code != 200 || !strings.Contains(page.Body.String(), `hx-get="/admin/stations/example/queue"`) ||
		!strings.Contains(page.Body.String(), `hx-preserve`) ||
		!strings.Contains(page.Body.String(), `hx-sync="body:queue last"`) {
		t.Fatalf("queue page missing polling/control wiring: %d %s", page.Code, page.Body.String())
	}
	rec := e.do(http.MethodGet, "/admin/stations/example/queue", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "queue-controls") ||
		strings.Contains(rec.Body.String(), "<!doctype html>") {
		t.Fatalf("queue fragment = %d %s", rec.Code, rec.Body.String())
	}
	list := e.do(http.MethodGet, "/admin/partials/stations", "", "", cookie)
	if list.Code != 200 || !strings.Contains(list.Body.String(), `id="station-list"`) ||
		!strings.Contains(list.Body.String(), `hx-get="/admin/partials/stations"`) {
		t.Fatalf("station list fragment = %d %s", list.Code, list.Body.String())
	}
	req := httptest.NewRequest(http.MethodGet, "/admin/partials/stations", nil)
	req.Header.Set("HX-Request", "true")
	anon := httptest.NewRecorder()
	e.h.ServeHTTP(anon, req)
	if anon.Code != http.StatusUnauthorized || anon.Header().Get("HX-Redirect") != "/admin/login" {
		t.Fatalf("expired htmx poll = %d redirect=%q", anon.Code, anon.Header().Get("HX-Redirect"))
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

func startTelnetFunc(t *testing.T, reply func(string) string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimRight(line, "\r\n")
					r := reply(line)
					if r == "" {
						r = "ERROR unknown"
					}
					if _, err := conn.Write([]byte(r + "\r\nEND\r\n")); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().String()
}
