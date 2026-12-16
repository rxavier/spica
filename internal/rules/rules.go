// Package rules evaluates a station's rules: what may play, what is vetoed, and
// what is too short to be music.
//
// The predicate is shared by the picker, the fallback rotation, the console
// preview and the API: a track that does not match here cannot play anywhere on
// that station.
package rules

import (
	"database/sql"
	"fmt"
	"strings"

	"golang.org/x/text/cases"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/genres"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/navidrome"
	"github.com/rxavier/spica/internal/popularity"
	"github.com/rxavier/spica/internal/store"
)

// Matcher decides whether a track may play on a station.
type Matcher func(*model.Track) bool

// Warnf receives the "rules match no tracks" warning. Tests may silence it.
var Warnf = func(format string, args ...any) {
	fmt.Printf(format, args...)
}

var foldCase = cases.Fold().String

func keysetIntersects(a, b map[string]bool) bool {
	if len(a) > len(b) {
		a, b = b, a
	}
	for k := range a {
		if b[k] {
			return true
		}
	}
	return false
}

// StationMatcherWith builds the station's predicate, returning an error when
// the label map cannot be read. Passing byTrack reuses a caller's cached label
// map (the picker caches it); a nil/omitted map loads navidrome.LabelsByTrack.
func StationMatcherWith(db *sql.DB, st *config.Station, byTrack ...map[string][]string) (Matcher, error) {
	var labelsMap map[string][]string
	if len(byTrack) > 0 && byTrack[0] != nil {
		labelsMap = byTrack[0]
	} else {
		loaded, err := navidrome.LabelsByTrack(db)
		if err != nil {
			return nil, err
		}
		labelsMap = loaded
	}

	// A station picks labels from the vocabulary, so this is set membership: no
	// substring guessing about what a genre name might have meant.
	//
	// The operator's aliases are a station-selection rollup and they act HERE,
	// at match time: a track stored under its fine label ("Nu Disco") also
	// answers the rollup the operator filed it under ("Electronic"). Only the
	// track side is rolled up — the station's own words keep their spelling
	// (builtin spelling fixes aside).
	canon := map[string]string{}
	for _, trackLabels := range labelsMap {
		for _, label := range trackLabels {
			if _, ok := canon[label]; !ok {
				canon[label] = genres.Fold(genres.Canonical(label, true))
			}
		}
	}
	forms := func(labels []string) map[string]bool {
		out := make(map[string]bool, len(labels)*2)
		for _, label := range labels {
			out[genres.Fold(label)] = true
			c, ok := canon[label]
			if !ok || c == "" {
				c = genres.Fold(genres.Canonical(label, true))
			}
			out[c] = true
		}
		return out
	}

	include := map[string]bool{}
	for _, g := range st.Genres {
		if genres.Fold(g) != "" {
			include[genres.Fold(genres.Canonical(g, false))] = true
		}
	}
	exclude := map[string]bool{}
	for _, g := range st.ExcludeGenres {
		if genres.Fold(g) != "" {
			exclude[genres.Fold(genres.Canonical(g, false))] = true
		}
	}
	wanted := map[string]bool{}
	for _, a := range st.Artists {
		if t := strings.TrimSpace(a); t != "" {
			wanted[foldCase(t)] = true
		}
	}
	unwanted := map[string]bool{}
	for _, a := range st.ExcludeArtists {
		if t := strings.TrimSpace(a); t != "" {
			unwanted[foldCase(t)] = true
		}
	}

	ok := func(row *model.Track) bool {
		if row == nil || row.URI == "" {
			return false
		}
		// A four-second gap between songs is a track to the index, not a track
		// to a station: it airs as dead air. Unknown duration is left alone —
		// no data is not a veto.
		duration := row.Duration
		if config.MinTrackS != 0 && duration != 0 && duration < config.MinTrackS {
			return false
		}
		if st.MinDuration != nil && *st.MinDuration > 0 && duration != 0 && duration < *st.MinDuration {
			return false
		}
		if st.MaxDuration != nil && *st.MaxDuration > 0 && duration != 0 && duration > *st.MaxDuration {
			return false
		}
		year := row.Year
		if st.YearFrom != nil && *st.YearFrom != 0 && year != 0 && year < *st.YearFrom {
			return false
		}
		if st.YearTo != nil && *st.YearTo != 0 && year != 0 && year > *st.YearTo {
			return false
		}
		// Both names count as "this artist": a station that includes the act
		// should catch its tracks with guests, and one that excludes it should
		// not let them in through the credit.
		names := map[string]bool{}
		if artist := foldCase(row.Artist); artist != "" {
			names[artist] = true
		}
		if recordArtist := foldCase(row.AlbumArtist); recordArtist != "" {
			names[recordArtist] = true
		}
		// An excluded artist is the most specific rule there is, so it wins outright.
		if len(unwanted) > 0 && keysetIntersects(names, unwanted) {
			return false
		}
		// Genres and artists are both ways in: a track plays if it matches a
		// ticked genre OR belongs to a named artist.
		byArtist := len(wanted) > 0 && keysetIntersects(names, wanted)
		var labels map[string]bool
		if len(include) > 0 || len(wanted) > 0 || len(exclude) > 0 {
			labels = forms(labelsMap[row.ID])
		}
		if len(include) > 0 || len(wanted) > 0 {
			byGenre := len(include) > 0 && keysetIntersects(labels, include)
			if !(byGenre || byArtist) {
				return false
			}
		}
		// A named artist is an exception the other way too: naming it is the
		// deliberate act, so it plays even when its genre is vetoed.
		if len(exclude) > 0 && !byArtist {
			if keysetIntersects(labels, exclude) {
				return false
			}
		}
		return true
	}
	return ok, nil
}

// StationMatcher is StationMatcherWith without the error return: a label read
// failure leaves the label map empty (station rules then fall back to the whole
// library, as for a typo).
func StationMatcher(db *sql.DB, st *config.Station, byTrack ...map[string][]string) Matcher {
	matcher, err := StationMatcherWith(db, st, byTrack...)
	if err != nil {
		return func(*model.Track) bool { return false }
	}
	return matcher
}

// StationMatchWith returns the station's playable rows and whether its rules
// matched nothing.
//
// true means the rows are the whole library because the rules were empty or a
// typo: callers that ask "may this track play?" have to allow anything, the
// same way the pool and the tools do.
func StationMatchWith(db *sql.DB, st *config.Station, matcher ...Matcher) ([]*model.Track, bool, error) {
	rows, err := store.PlayableTracks(db)
	if err != nil {
		return nil, false, err
	}
	tracks := make([]*model.Track, len(rows))
	for i := range rows {
		tracks[i] = &rows[i]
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
	picked := make([]*model.Track, 0, len(tracks))
	for _, row := range tracks {
		if ok(row) {
			picked = append(picked, row)
		}
	}
	if len(picked) > 0 {
		// The relative-popularity band is a refinement, not a rule: when it
		// would empty an otherwise valid station it is ignored.
		return popularity.FilterRows(db, picked, st), false, nil
	}
	// A station whose rules match nothing must never go on air empty: say so
	// loudly and fall back to the whole library.
	Warnf("WARNING station %s: rules (genres %v) match no tracks (%d candidates) — falling back to the whole library\n",
		st.ID, st.Genres, len(tracks))
	return tracks, true, nil
}

// StationMatch is StationMatchWith returning just (rows, fallback).
func StationMatch(db *sql.DB, st *config.Station, matcher ...Matcher) ([]*model.Track, bool) {
	rows, fallback, err := StationMatchWith(db, st, matcher...)
	if err != nil {
		Warnf("WARNING station %s: %v\n", st.ID, err)
		return nil, fallback
	}
	return rows, fallback
}

// RowsForStation returns the station's playable rows.
func RowsForStation(db *sql.DB, st *config.Station, matcher ...Matcher) []*model.Track {
	rows, _ := StationMatch(db, st, matcher...)
	return rows
}
