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
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/pool"
	"github.com/rxavier/spica/internal/queue"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/station"
)

// PickerSelector adapts the existing picker and fallback rotation to the
// station Runtime selector interface, preserving the current pick ledger, pool
// order and directive files during the migration.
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

func (s *PickerSelector) random() *rand.Rand {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rng == nil {
		s.rng = rand.New(rand.NewSource(time.Now().UnixNano()))
	}
	return s.rng
}

// Select chooses a picker slot or a fallback rotation slot from the existing
// library and writes the legacy selection side effects.
func (s *PickerSelector) Select(ctx context.Context, in station.SelectionInput) (station.Slot, error) {
	if err := ctx.Err(); err != nil {
		return station.Slot{}, err
	}
	if s.Station == nil {
		return station.Slot{}, errors.New("selector has no station")
	}
	lib, err := state.Library()
	if err != nil {
		return station.Slot{}, err
	}
	if in.Plan.Effective == station.AuthorityRotation {
		track, err := pool.SelectRotation(s.Station, lib)
		if err != nil {
			return station.Slot{}, err
		}
		if track == nil {
			return station.Slot{}, errors.New("nothing playable in rotation")
		}
		if err := pool.SkipPast([]*config.Station{s.Station}, track.ID, s.logf()); err != nil {
			s.logf()(err.Error())
		}
		return slotForTrack(s.Station, track, "Rotation"), nil
	}

	var dir *directive.State
	if in.Plan.DirectiveActive {
		loaded, err := directive.Load(s.Station)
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
	queued := make([]string, 0, len(in.Snapshot.Queued))
	for _, slot := range in.Snapshot.Queued {
		if slot.TrackID != "" {
			queued = append(queued, slot.TrackID)
		}
	}
	pick, err := picker.PickNextWithOptions(lib, s.Station, s.random(), nil, queued, true, s.logf(), opts)
	if err != nil {
		return station.Slot{}, err
	}
	if pick == nil || pick.Track == nil {
		return station.Slot{}, errors.New("picker returned no track")
	}
	if pick.DirectiveUnusable && dir != nil {
		if err := directive.Clear(s.Station); err != nil {
			s.logf()(fmt.Sprintf("[%s] clear unusable directive: %v", s.Station.ID, err))
		}
	} else if pick.DirectiveApplied && dir != nil {
		pick.DirectiveGeneration = dir.Generation
		if err := directive.Advance(s.Station, dir.Generation, pick.Track.ID, pick.ResetStyleAnchor); err != nil {
			s.logf()(fmt.Sprintf("[%s] advance directive: %v", s.Station.ID, err))
		}
	}
	if err := queue.RecordPick(s.Station, pick.Track.ID, pick.Track.Title, pick.Track.Artist,
		pick.Reason, "", pick.Detail()); err != nil {
		s.logf()(fmt.Sprintf("[%s] pick ledger: %v", s.Station.ID, err))
	}
	if err := pool.SkipPast([]*config.Station{s.Station}, pick.Track.ID, s.logf()); err != nil {
		s.logf()(err.Error())
	}
	return slotForTrack(s.Station, pick.Track, pick.Reason), nil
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
	snap := station.CueSnapshot{
		Preset:            st.CuePreset,
		EffectiveDuration: duration,
	}
	if c, ok := cues.CueFor(st, track.ID); ok {
		snap.CueIn = ticks(c.CueIn)
		snap.CueOut = ticks(c.CueOut)
		snap.FadeIn = ticks(c.FadeIn)
		snap.FadeOut = ticks(c.FadeOut)
		if d := c.OnAirDuration(); d > 0 {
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
