package stationruntime

import (
	"fmt"
	"log"

	"github.com/rxavier/spica/internal/config"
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
}

func (e *LegacyEvents) logf() func(string) {
	if e.Logf != nil {
		return e.Logf
	}
	return func(message string) { log.Print(message) }
}

// SlotCommitted is a no-op: picker and directive selection side effects are
// written by PickerSelector when the slot is selected.
func (e *LegacyEvents) SlotCommitted(station.Slot) {}

// SlotStarted appends the mixer-style now line and history record for a newly
// started logical or observed airing.
func (e *LegacyEvents) SlotStarted(slot station.Slot, _ station.Airing) {
	if e.Station == nil {
		return
	}
	row, err := state.FindTrackByID(slot.TrackID)
	if err != nil || row == nil {
		e.logf()(fmt.Sprintf("[%s] runtime start lookup %s: %v", e.Station.ID, slot.TrackID, err))
		return
	}
	line := queue.NowLine(row.ID, row.Artist, row.Title)
	if _, err := mixer.WriteNow(e.Station, line); err != nil {
		e.logf()(fmt.Sprintf("[%s] runtime now write: %v", e.Station.ID, err))
	}
	source := ledger.SourcePicker
	why := slot.Reason
	if slot.Origin == station.OriginRotation {
		source = ledger.SourceRotation
		why = ""
	}
	if err := queue.Record(e.Station, row.ID, row.Title, row.Artist, source, why); err != nil {
		e.logf()(fmt.Sprintf("[%s] runtime history record: %v", e.Station.ID, err))
	}
}

// SlotSkipped marks the newest history entry for the skipped track.
func (e *LegacyEvents) SlotSkipped(slot station.Slot, _ station.Airing) {
	if e.Station == nil || slot.TrackID == "" {
		return
	}
	if err := queue.MarkSkipped(e.Station, slot.TrackID); err != nil {
		e.logf()(fmt.Sprintf("[%s] runtime mark skipped: %v", e.Station.ID, err))
	}
}

// SlotHeard marks a joined mid-track slot as a picker guard boundary.
func (e *LegacyEvents) SlotHeard(slot station.Slot, _ station.Airing) {
	if e.Station == nil {
		return
	}
	if err := queue.MarkBoundary(e.Station, slot.TrackID); err != nil {
		e.logf()(fmt.Sprintf("[%s] runtime boundary: %v", e.Station.ID, err))
	}
}
