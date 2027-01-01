package stationruntime

import (
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/air"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/icecast"
	"github.com/rxavier/spica/internal/ledger"
	"github.com/rxavier/spica/internal/mixer"
	"github.com/rxavier/spica/internal/queue"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/station"
)

// LegacyEvents writes runtime timeline events into the existing now file,
// history ledger and boundary markers so the current web read paths keep
// working during the migration.
type LegacyEvents struct {
	Station *config.Station
	Logf    func(string)
	mu      sync.Mutex
}

// SetStation swaps the station config used for future event writes.
func (e *LegacyEvents) SetStation(st *config.Station) {
	e.mu.Lock()
	e.Station = st
	e.mu.Unlock()
}

func (e *LegacyEvents) station() *config.Station {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.Station
}

func (e *LegacyEvents) logf() func(string) {
	if e.Logf != nil {
		return e.Logf
	}
	return func(message string) { log.Print(message) }
}

// SlotCommitted refreshes the last-airing summary used by the admin status
// endpoint. Selection ledger/pool/directive side effects are written only after
// commit by PickerSelector.
func (e *LegacyEvents) SlotCommitted(slot station.Slot) {
	st := e.station()
	if st == nil || slot.TrackID == "" {
		return
	}
	row, err := state.FindTrackByID(slot.TrackID)
	if err != nil || row == nil {
		return
	}
	states := icecast.ListenStates()
	listeners := icecast.TotalListeners(states, st)
	now := time.Now()
	air.Last.Set(st.ID, map[string]any{
		"listeners": listeners,
		"pushed":    float64(now.UnixNano()) / 1e9,
		"queued":    row.AsLine(),
		"why":       slot.Reason,
		"at":        now.UTC().Format("15:04:05"),
	})
}

func (e *LegacyEvents) recordPending(st *config.Station, raw string) {
	id, artist, title := queue.SplitNowLine(raw)
	if id != "" {
		if row, err := state.FindTrackByID(id); err == nil && row != nil {
			title, artist = row.Title, row.Artist
		}
	} else if artist != "" && title != "" {
		if row, err := state.FindTrack(artist, title); err == nil && row != nil {
			id, title, artist = row.ID, row.Title, row.Artist
		}
	}
	if id == "" {
		return
	}
	if err := queue.Record(st, id, title, artist, ledger.SourcePicker, ""); err != nil {
		e.logf()(fmt.Sprintf("[%s] runtime pending history record: %v", st.ID, err))
	}
}

// SlotStarted appends the mixer-style now line and history record for a newly
// started logical or observed airing.
func (e *LegacyEvents) SlotStarted(slot station.Slot, _ station.Airing) {
	st := e.station()
	if st == nil {
		return
	}
	row, err := state.FindTrackByID(slot.TrackID)
	if err != nil || row == nil {
		e.logf()(fmt.Sprintf("[%s] runtime start lookup %s: %v", st.ID, slot.TrackID, err))
		return
	}
	line := queue.NowLine(row.ID, row.Artist, row.Title)
	pending, err := mixer.WriteNow(st, line)
	if err != nil {
		e.logf()(fmt.Sprintf("[%s] runtime now write: %v", st.ID, err))
	}
	for _, raw := range pending {
		e.recordPending(st, raw)
	}
	source := ledger.SourcePicker
	why := slot.Reason
	if slot.Origin == station.OriginRotation {
		source = ledger.SourceRotation
		why = ""
	}
	if err := queue.Record(st, row.ID, row.Title, row.Artist, source, why); err != nil {
		e.logf()(fmt.Sprintf("[%s] runtime history record: %v", st.ID, err))
	}
}

// SlotSkipped marks the newest history entry for the skipped track.
func (e *LegacyEvents) SlotSkipped(slot station.Slot, _ station.Airing) {
	st := e.station()
	if st == nil || slot.TrackID == "" {
		return
	}
	if err := queue.MarkSkipped(st, slot.TrackID); err != nil {
		e.logf()(fmt.Sprintf("[%s] runtime mark skipped: %v", st.ID, err))
	}
}

// SlotHeard marks a listener joining an off-air track as a picker guard
// boundary. Routine observed transitions to slots that started attached are
// exposure records, not listener-join boundaries.
func (e *LegacyEvents) SlotHeard(slot station.Slot, airing station.Airing) {
	st := e.station()
	if st == nil || !airing.OffAir {
		return
	}
	if err := queue.MarkBoundary(st, slot.TrackID); err != nil {
		e.logf()(fmt.Sprintf("[%s] runtime boundary: %v", st.ID, err))
	}
}
