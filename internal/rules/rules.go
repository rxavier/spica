// Package rules evaluates a station's line-up.
//
// A station is the tracks in its explicit line-up. Empty include_tracks means
// the whole playable library; once any track is included, only included tracks
// play. exclude_tracks subtracts in both modes and always wins.
//
// The same predicate is shared by the picker, the fallback rotation, the console
// and the API: a track the table says is playing is a track the station can air.
package rules

import (
	"database/sql"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/store"
)

// Matcher decides whether a track may play on a station.
type Matcher func(*model.Track) bool

// Warnf receives warnings. It remains for callers and tests that silence logs.
var Warnf = func(format string, args ...any) {}

// Lineup is a station's track include/exclude sets, pre-keyed for the per-row
// check.
type Lineup struct {
	Include     map[string]bool
	Exclude     map[string]bool
	HasIncludes bool
}

// NewLineup builds a Lineup from station track lists. Excludes win.
func NewLineup(include, exclude []string) Lineup {
	l := Lineup{Include: map[string]bool{}, Exclude: map[string]bool{}}
	for _, id := range include {
		if id != "" {
			l.Include[id] = true
			l.HasIncludes = true
		}
	}
	for _, id := range exclude {
		if id != "" {
			l.Exclude[id] = true
		}
	}
	return l
}

// LineupFor builds a station's Lineup.
func LineupFor(st *config.Station) Lineup {
	if st == nil {
		return NewLineup(nil, nil)
	}
	return NewLineup(st.IncludeTracks, st.ExcludeTracks)
}

// Direct reports the explicit row state: included, excluded or neutral.
func (l Lineup) Direct(id string) string {
	if l.Exclude[id] {
		return "excluded"
	}
	if l.Include[id] {
		return "included"
	}
	return ""
}

// Plays reports whether a track id is in the line-up.
func (l Lineup) Plays(id string) bool {
	if l.Exclude[id] {
		return false
	}
	if l.HasIncludes && !l.Include[id] {
		return false
	}
	return true
}

// Usable reports whether a library track can air: it has a stream URI and is
// long enough to be music rather than a gap.
func Usable(row *model.Track) bool {
	if row == nil || row.URI == "" {
		return false
	}
	if config.MinTrackS != 0 && row.Duration != 0 && row.Duration < config.MinTrackS {
		return false
	}
	return true
}

// StationMatcherWith builds the station's predicate. The extra arguments remain
// for callers from the old rule matcher; they are not used by the line-up.
func StationMatcherWith(db *sql.DB, st *config.Station, byTrack ...map[string][]string) (Matcher, error) {
	lineup := LineupFor(st)
	return func(row *model.Track) bool {
		return Usable(row) && lineup.Plays(row.ID)
	}, nil
}

// StationMatcher is StationMatcherWith without the error return.
func StationMatcher(db *sql.DB, st *config.Station, byTrack ...map[string][]string) Matcher {
	m, _ := StationMatcherWith(db, st, byTrack...)
	return m
}

// StationMatchWith returns the station's playable rows. The second result is
// always false: a line-up that resolves to nothing stays empty and the console
// refuses to save it.
func StationMatchWith(db *sql.DB, st *config.Station, matcher ...Matcher) ([]*model.Track, bool, error) {
	rows, err := store.PlayableTracks(db)
	if err != nil {
		return nil, false, err
	}
	var ok Matcher
	if len(matcher) > 0 && matcher[0] != nil {
		ok = matcher[0]
	} else {
		ok, err = StationMatcherWith(db, st)
		if err != nil {
			return nil, false, err
		}
	}
	picked := make([]*model.Track, 0, len(rows))
	for i := range rows {
		row := &rows[i]
		if ok(row) {
			picked = append(picked, row)
		}
	}
	return picked, false, nil
}

// StationMatch is StationMatchWith returning just (rows, fallback).
func StationMatch(db *sql.DB, st *config.Station, matcher ...Matcher) ([]*model.Track, bool) {
	rows, fallback, err := StationMatchWith(db, st, matcher...)
	if err != nil {
		return nil, fallback
	}
	return rows, fallback
}

// RowsForStation returns the station's playable rows.
func RowsForStation(db *sql.DB, st *config.Station, matcher ...Matcher) []*model.Track {
	rows, _ := StationMatch(db, st, matcher...)
	return rows
}
