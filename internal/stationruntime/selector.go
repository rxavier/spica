// Package stationruntime contains adapters between the station domain/runtime
// and the existing library, picker, ledger and mixer files.
package stationruntime

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/cues"
	"github.com/rxavier/spica/internal/directive"
	"github.com/rxavier/spica/internal/ledger"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/pool"
	"github.com/rxavier/spica/internal/queue"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/station"
)

// PickerSelector adapts the existing picker and fallback rotation to the
// station Runtime selector interface. Selection itself is read-only; pick
// ledger, pool and directive side effects happen only in CommitSelection after
// the runtime commits the slot, and are refunded on displacement.
type PickerSelector struct {
	Station *config.Station
	Logf    func(string)
	mu      sync.Mutex
	rng     *rand.Rand
}

func (s *PickerSelector) logf() func(string) {
	if s.Logf != nil {
		return s.Logf
	}
	return func(format string) { log.Print(format) }
}

// SetStation swaps the station config used for future selections.
func (s *PickerSelector) SetStation(st *config.Station) {
	s.mu.Lock()
	s.Station = st
	s.mu.Unlock()
}

func (s *PickerSelector) station() *config.Station {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Station
}

func (s *PickerSelector) random() *rand.Rand {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rng == nil {
		s.rng = rand.New(rand.NewSource(time.Now().UnixNano()))
	}
	return s.rng
}

func snapshotRecent(snap station.Snapshot) picker.Recent {
	selections := make(map[station.SlotID]station.Selection, len(snap.Selections))
	for _, sel := range snap.Selections {
		selections[sel.SlotID] = sel
	}
	plays := make([]map[string]any, 0, len(snap.Airings)+1)
	seen := make(map[station.SlotID]bool, len(snap.Airings)+1)
	add := func(slotID station.SlotID, trackID string, origin station.Origin, skipped bool) {
		if trackID == "" || seen[slotID] {
			return
		}
		seen[slotID] = true
		source := ledger.SourcePicker
		if origin == station.OriginRotation {
			source = ledger.SourceRotation
		}
		entry := map[string]any{
			"id":             trackID,
			"source":         source,
			"runtime_airing": true,
		}
		if skipped {
			entry["skipped"] = true
		}
		if sel, ok := selections[slotID]; ok {
			if sel.YearEscape {
				entry["year_escape"] = true
			}
			if sel.StyleEscape {
				entry["style_escape"] = true
			}
		}
		plays = append(plays, entry)
	}
	for _, a := range snap.Airings {
		add(a.SlotID, a.TrackID, a.Origin, a.Skipped)
	}
	if snap.Current != nil {
		add(snap.Current.ID, snap.Current.TrackID, snap.Current.Origin, false)
	}
	queued := make([]string, 0, len(snap.Queued))
	for _, slot := range snap.Queued {
		if slot.TrackID != "" {
			queued = append(queued, slot.TrackID)
		}
	}
	return picker.Recent{Plays: plays, Queued: queued}
}

// Select chooses one picker slot or a fallback rotation slot from the existing
// library using the runtime snapshot, without mutating persisted state.
func (s *PickerSelector) Select(ctx context.Context, in station.SelectionInput) (station.Slot, error) {
	if err := ctx.Err(); err != nil {
		return station.Slot{}, err
	}
	st := s.station()
	if st == nil {
		return station.Slot{}, errors.New("selector has no station")
	}
	lib, err := state.Library()
	if err != nil {
		return station.Slot{}, err
	}
	recent := snapshotRecent(in.Snapshot)
	if in.Plan.Effective == station.AuthorityRotation {
		ids, err := pool.RotationIDs(st)
		if err != nil {
			return station.Slot{}, err
		}
		if len(ids) == 0 {
			return station.Slot{}, errors.New("nothing playable in rotation")
		}
		rows, err := lib.TracksInOrder(ids)
		if err != nil {
			return station.Slot{}, err
		}
		shape, err := lib.ShapeOf(st)
		if err != nil {
			return station.Slot{}, err
		}
		track, err := picker.RotationTrack(lib, st, shape, rows, recent)
		if err != nil {
			return station.Slot{}, err
		}
		if track == nil {
			return station.Slot{}, errors.New("nothing playable in rotation")
		}
		slot := slotForTrack(st, track, "Rotation")
		slot.Origin = station.OriginRotation
		return slot, nil
	}

	var dir *directive.State
	if in.Plan.DirectiveActive {
		loaded, err := directive.Load(st)
		if err != nil {
			return station.Slot{}, err
		}
		if loaded != nil && loaded.Active() && loaded.Generation == in.Plan.DirectiveGeneration {
			dir = loaded
		}
	}
	opts := &picker.PickOptions{}
	if dir != nil {
		opts.Directive = dir
	}
	if in.SkipSlotID != "" && in.Snapshot.Current != nil && in.Snapshot.Current.ID == in.SkipSlotID {
		skipTrack := in.Snapshot.Current.TrackID
		if skipTrack != "" {
			opts.ExcludeIDs = map[string]bool{skipTrack: true}
			opts.SkipIDs = map[string]bool{skipTrack: true}
		}
	}
	pick, err := picker.PickNextWithOptions(lib, st, s.random(),
		recent.Plays, recent.Queued, true, s.logf(), opts)
	if err != nil {
		return station.Slot{}, err
	}
	if pick == nil || pick.Track == nil {
		return station.Slot{}, errors.New("picker returned no track")
	}
	slot := slotForTrack(st, pick.Track, pick.Reason)
	slot.YearEscape = pick.YearEscape
	slot.StyleEscape = pick.StyleEscape
	slot.ResetStyleAnchor = pick.ResetStyleAnchor
	switch {
	case pick.DirectiveUnusable && dir != nil:
		slot.Origin = station.OriginPicker
		slot.DirectiveUnusable = true
	case pick.DirectiveApplied && dir != nil:
		pick.DirectiveGeneration = dir.Generation
		slot.Origin = station.OriginDirective
		slot.DirectiveGeneration = dir.Generation
	default:
		slot.Origin = station.OriginPicker
	}
	slot.PickDetail = pick.Detail()
	return slot, nil
}

// CommitSelection records the picker ledger, advances the directive and rotates
// the fallback pool after a selection commits.
func (s *PickerSelector) CommitSelection(slot station.Slot) error {
	st := s.station()
	if st == nil {
		return nil
	}
	if slot.DirectiveUnusable {
		if err := directive.Clear(st); err != nil {
			return fmt.Errorf("clear unusable directive: %w", err)
		}
	}
	if slot.Origin == station.OriginDirective {
		if err := directive.Advance(st, slot.DirectiveGeneration, slot.TrackID, slot.ResetStyleAnchor); err != nil {
			return fmt.Errorf("advance directive: %w", err)
		}
	}
	if slot.PickDetail != nil && slot.Origin != station.OriginRotation {
		if err := queue.RecordPick(st, slot.TrackID, trackTitle(slot), trackArtist(slot),
			slot.Reason, "", slot.PickDetail); err != nil {
			return fmt.Errorf("pick ledger: %w", err)
		}
	}
	if err := pool.SkipPast([]*config.Station{st}, slot.TrackID, s.logf()); err != nil {
		return err
	}
	return nil
}

// RefundSelection removes/refunds persisted selection side effects when a
// committed slot is displaced before it starts.
func (s *PickerSelector) RefundSelection(slot station.Slot) error {
	st := s.station()
	if st == nil {
		return nil
	}
	if slot.Origin == station.OriginDirective {
		if err := directive.Refund(st, slot.DirectiveGeneration, slot.TrackID); err != nil {
			return fmt.Errorf("refund directive: %w", err)
		}
	}
	if slot.PickDetail != nil && slot.Origin != station.OriginRotation {
		if err := queue.UnrecordPick(st, slot.TrackID); err != nil {
			return fmt.Errorf("unrecord pick: %w", err)
		}
	}
	pool.RewindTo(st, slot.TrackID, s.logf())
	return nil
}

func trackTitle(slot station.Slot) string {
	if slot.PickDetail != nil {
		if value, ok := slot.PickDetail["title"].(string); ok {
			return value
		}
	}
	row, err := state.FindTrackByID(slot.TrackID)
	if err == nil && row != nil {
		return row.Title
	}
	return ""
}

func trackArtist(slot station.Slot) string {
	if slot.PickDetail != nil {
		if value, ok := slot.PickDetail["artist"].(string); ok {
			return value
		}
	}
	row, err := state.FindTrackByID(slot.TrackID)
	if err == nil && row != nil {
		return row.Artist
	}
	return ""
}

// SlotForTrack builds a frozen runtime slot for a selected track.
func SlotForTrack(st *config.Station, track *model.Track, reason string) station.Slot {
	return slotForTrack(st, track, reason)
}

func slotForTrack(st *config.Station, track *model.Track, reason string) station.Slot {
	return station.Slot{
		TrackID: track.ID,
		URI:     cues.ForQueueURI(st, track.ID, track.URI),
		BaseURI: track.URI,
		Reason:  reason,
		Cue:     cueSnapshot(st, track),
	}
}

func cueSnapshot(st *config.Station, track *model.Track) station.CueSnapshot {
	duration := time.Duration(track.Duration) * time.Second
	if duration <= 0 {
		duration = 180 * time.Second
	}
	snap := station.CueSnapshot{
		Preset:            st.CuePreset,
		EffectiveDuration: duration,
	}
	if c, ok := cues.CueFor(st, track.ID); ok {
		snap.HasCue = true
		snap.CueIn = ticks(c.CueIn)
		snap.CueOut = ticks(c.CueOut)
		snap.FadeIn = ticks(c.FadeIn)
		snap.FadeOut = ticks(c.FadeOut)
		snap.FadeOutStartNext = ticks(c.FadeOutStartNext)
		snap.FadeOutDelay = ticks(c.FadeOutDelay)
		if d := c.OnAirDuration(); d >= 1 {
			snap.EffectiveDuration = ticks(d)
		}
	}
	return snap
}

func ticks(seconds float64) time.Duration {
	if seconds <= 0 {
		return 0
	}
	return time.Duration(seconds * float64(time.Second))
}
