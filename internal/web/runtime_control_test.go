package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/directive"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/station"
	"github.com/rxavier/spica/internal/stationruntime"
	"github.com/rxavier/spica/internal/tags"
)

type webTestPort struct{}

func (webTestPort) Attach(context.Context, station.AttachRequest) station.AttachResult {
	return station.AttachResult{Dirty: true, DirtyReason: "test port"}
}
func (webTestPort) Detach(_ context.Context, req station.DetachRequest) station.DetachResult {
	return station.DetachResult{BootID: req.BootID, Generation: req.Generation, Clean: true}
}

type fixedEffectsSelector struct {
	tracks  []string
	effects *stationruntime.PickerSelector
	index   int
}

func (s *fixedEffectsSelector) Select(_ context.Context, _ station.SelectionInput) (station.Slot, error) {
	if s.index >= len(s.tracks) {
		return station.Slot{}, errors.New("no tracks")
	}
	id := s.tracks[s.index]
	s.index++
	row, err := state.FindTrackByID(id)
	if err != nil || row == nil {
		return station.Slot{}, errors.New("missing track")
	}
	slot := stationruntime.SlotForTrack(s.effects.Station, row, "Test")
	slot.Cue.EffectiveDuration = 200 * time.Second
	return slot, nil
}

func (s *fixedEffectsSelector) CommitSelection(slot station.Slot) error {
	return s.effects.CommitSelection(slot)
}

func (s *fixedEffectsSelector) RefundSelection(slot station.Slot) error {
	return s.effects.RefundSelection(slot)
}

func installTestManager(t *testing.T, tracks []string) *stationruntime.Manager {
	t.Helper()
	stations, err := config.LoadStations("")
	if err != nil {
		t.Fatal(err)
	}
	specs := make([]stationruntime.Spec, 0, len(stations))
	for _, st := range stations {
		sel := &fixedEffectsSelector{
			tracks:  tracks,
			effects: &stationruntime.PickerSelector{Station: st, Logf: func(string) {}},
		}
		specs = append(specs, stationruntime.Spec{
			Station:  st,
			Port:     webTestPort{},
			BootID:   "boot-1",
			Selector: sel,
		})
	}
	mgr, err := stationruntime.NewManager(specs, nil)
	if err != nil {
		t.Fatal(err)
	}
	stationruntime.SetDefaultManager(mgr)
	t.Cleanup(func() {
		stationruntime.SetDefaultManager(nil)
		mgr.Close()
	})
	return mgr
}

func TestForcePickRuntimeConsumesFinalDirectiveStepAtomically(t *testing.T) {
	e := setupWeb(t, twoStations)
	conn := e.conn(t)
	ids := []string{"t1", "t0"}
	energies := []float32{0.2, 0.3}
	seedTrack(t, conn, "t1", "Current", "ArtistA", "Record", 2020, 200)
	seedTrack(t, conn, "t0", "Queued", "ArtistB", "Record", 2020, 200)
	for i := 0; i < 30; i++ {
		id := "cand" + string(rune('a'+i))
		ids = append(ids, id)
		energies = append(energies, float32(i+1)/31)
		seedTrack(t, conn, id, "Song "+id, "Artist "+id, "Record", 2020, 200)
	}
	featConn, err := features.Connect("", true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer featConn.Close()
	version := features.TagVersion("test")
	for i, id := range ids {
		vec := [tags.TargetCount]float32{energies[i], 0.5, 0.5, 0.5, 0.5, 0.5}
		if err := features.SaveTags(featConn, id, vec, version); err != nil {
			t.Fatal(err)
		}
	}
	oldTagger, oldRanker := picker.TaggerModelID, picker.RankerModelID
	picker.TaggerModelID = func(string) (string, error) { return "test", nil }
	picker.RankerModelID = func(string) (string, error) { return "test", nil }
	t.Cleanup(func() { picker.TaggerModelID, picker.RankerModelID = oldTagger, oldRanker })

	mgr := installTestManager(t, []string{"t1", "t0", "canda", "candb"})
	rt := mgr.Runtime("example")
	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	snap, _ := rt.Snapshot()
	if snap.Current == nil || snap.Queued == nil || len(snap.Queued) != 1 {
		t.Fatalf("initial runtime state current=%+v queued=%+v", snap.Current, snap.Queued)
	}
	st, _ := state.Stations()
	var example *config.Station
	for _, one := range st {
		if one.ID == "example" {
			example = one
		}
	}
	saved, err := directive.Save(example, directive.State{Kind: directive.KindEnergy, Direction: directive.DirUp, ReferenceID: "t1", Remaining: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.SetDirective("example", stationruntime.ConvertDirective(&saved)); err != nil {
		t.Fatal(err)
	}
	cookie := e.login(t)
	rec := e.do(http.MethodPost, "/admin/api/pick/example", "", "", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("force pick => %d body=%s", rec.Code, rec.Body.String())
	}
	if got, err := directive.Load(example); err != nil || got != nil {
		t.Fatalf("directive after final forced step = %+v, %v", got, err)
	}
	snap, _ = rt.Snapshot()
	if len(snap.Queued) != 1 || snap.Queued[0].Origin != station.OriginDirective {
		t.Fatalf("queued after force pick = %+v", snap.Queued)
	}
}

func TestHealthReportsDirtyStationNotOK(t *testing.T) {
	e := setupWeb(t, twoStations)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "One", "A", "Record", 2020, 200)
	seedTrack(t, conn, "t2", "Two", "B", "Record", 2020, 200)
	mgr := installTestManager(t, []string{"t1", "t2", "t3"})
	if err := mgr.Listen("example", true); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Tick(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		d, _ := mgr.Diagnostics("example")
		if d.Transport.DirtyReason != "" || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	rec := httptestRequest(t, "/health")
	if rec.Code != http.StatusOK {
		t.Fatalf("/health status = %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if ok, _ := body["ok"].(bool); ok {
		t.Fatalf("/health reported ok with dirty station: %s body=%s", rec.Body.String(), rec.Body.String())
	}
}

func httptestRequest(t *testing.T, target string) *httptest.ResponseRecorder {
	t.Helper()
	eReq := setupRequest(target)
	return eReq
}

func setupRequest(target string) *httptest.ResponseRecorder {
	// SetupWeb installs config dirs and handler; this helper is only used after
	// setupWeb in the same test, so use the package handler with a fresh request.
	req, _ := http.NewRequest(http.MethodGet, target, nil)
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, req)
	return rec
}

func TestStationControlClearSyncsRuntimeDirective(t *testing.T) {
	e := setupWeb(t, twoStations)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "One", "A", "Record", 2020, 200)
	seedTrack(t, conn, "t2", "Two", "B", "Record", 2020, 200)
	mgr := installTestManager(t, []string{"t1", "t2", "t1"})
	if err := mgr.Runtime("example").Tick(); err != nil {
		t.Fatal(err)
	}
	stations, _ := state.Stations()
	var st *config.Station
	for _, one := range stations {
		if one.ID == "example" {
			st = one
		}
	}
	saved, err := directive.Save(st, directive.State{Kind: directive.KindEnergy, Direction: directive.DirUp, ReferenceID: "t1", Remaining: 3})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.SetDirective("example", stationruntime.ConvertDirective(&saved)); err != nil {
		t.Fatal(err)
	}
	cookie := e.login(t)
	rec := e.do(http.MethodPost, "/admin/stations/example/control", "action=clear", "application/x-www-form-urlencoded", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("control clear => %d %s", rec.Code, rec.Body.String())
	}
	diag, _ := mgr.Diagnostics("example")
	if diag.Directive != nil {
		t.Fatalf("runtime directive survived control clear: %+v", diag.Directive)
	}
	if got, _ := directive.Load(st); got != nil {
		t.Fatalf("persisted directive survived control clear: %+v", got)
	}
}
