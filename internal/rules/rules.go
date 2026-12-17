// Package rules evaluates a station's rules: what may play, what is vetoed, and
// what is too short to be music.
//
// Raw membership is decided by specificity: explicit track overrides beat artist
// rules, which beat genre rules; within one level exclude beats include. When no
// raw rule matches, a station with no include rules plays the whole library and
// a station with include rules does not include the track. Year, duration,
// popularity and tag ranges are post-hoc filters applied afterwards; unknown
// values pass. Explicit track include/exclude overrides ignore everything else.
package rules

import (
	"database/sql"
	"fmt"
	"math"
	"strings"

	"golang.org/x/text/cases"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/genres"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/models"
	"github.com/rxavier/spica/internal/navidrome"
	"github.com/rxavier/spica/internal/popularity"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/tags"
)

// Matcher decides whether a track may play on a station.
type Matcher func(*model.Track) bool

// Data holds the lookup tables needed to evaluate a station against tracks.
type Data struct {
	Labels map[string][]string
	Pops   map[string]float64
	Tags   map[string][]float32
}

// Decision explains one track's state on a station.
type Decision struct {
	Plays      bool
	Direct     string // track override: included, excluded or empty
	Winner     string // track, artist, genre, filter or default
	Action     string // include or exclude
	Reason     string
	Overridden []string
}

// Warnf receives the "rules match no tracks" warning. Tests may silence it.
var Warnf = func(format string, args ...any) {
	fmt.Printf(format, args...)
}

// TaggerModelID resolves the installed tagger model id; tests may replace it.
var TaggerModelID = models.TaggerModelID

var foldCase = cases.Fold().String

func foldArtist(name string) string {
	return foldCase(strings.TrimSpace(name))
}

func uniqueTrimmed(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// Lineup is a station's explicit track overrides, pre-keyed for the per-row check.
type Lineup struct {
	Include     map[string]bool
	Exclude     map[string]bool
	HasIncludes bool
}

// NewLineup builds a Lineup from track override lists.
func NewLineup(include, exclude []string) Lineup {
	include, exclude = config.NormalizeLineup(include, exclude)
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

// LineupFor builds a station's track overrides.
func LineupFor(st *config.Station) Lineup {
	if st == nil {
		return NewLineup(nil, nil)
	}
	return NewLineup(st.IncludeTracks, st.ExcludeTracks)
}

// Direct reports the explicit track override for an id, if any.
func (l Lineup) Direct(id string) string {
	if l.Exclude[id] {
		return "excluded"
	}
	if l.Include[id] {
		return "included"
	}
	return ""
}

// ArtistKey folds an artist name the way station rules match it.
func ArtistKey(name string) string { return foldArtist(name) }

// AlbumKey identifies the album a track belongs to. It prefers the Navidrome
// album id and falls back to the record artist plus album title for tracks that
// lack one.
func AlbumKey(row *model.Track) string {
	if row == nil {
		return ""
	}
	if id := strings.TrimSpace(row.AlbumID); id != "" {
		return id
	}
	album := strings.TrimSpace(row.Album)
	if album == "" {
		return ""
	}
	artist := strings.TrimSpace(row.AlbumArtist)
	if artist == "" {
		artist = strings.TrimSpace(row.Artist)
	}
	return foldArtist(artist) + "::" + strings.ToLower(album)
}

func albumLabel(row *model.Track) string {
	artist := strings.TrimSpace(row.AlbumArtist)
	if artist == "" {
		artist = strings.TrimSpace(row.Artist)
	}
	album := strings.TrimSpace(row.Album)
	if album == "" {
		return AlbumKey(row)
	}
	if artist == "" {
		return album
	}
	return artist + " — " + album
}

// Usable reports whether a library track can air at all.
func Usable(row *model.Track) bool {
	if row == nil || row.URI == "" {
		return false
	}
	if config.MinTrackS != 0 && row.Duration != 0 && row.Duration < config.MinTrackS {
		return false
	}
	return true
}

// Evaluator is a station and its lookup data prepared for many rows.
type Evaluator struct {
	station        *config.Station
	data           Data
	includeTracks  map[string]bool
	excludeTracks  map[string]bool
	includeArtists map[string]string // folded key -> display value
	excludeArtists map[string]string
	includeAlbums  map[string]bool
	excludeAlbums  map[string]bool
	includeGenres  map[string]string // folded canonical -> display value
	excludeGenres  map[string]string
	hasIncludes    bool
}

// NewEvaluator prepares rule sets and lookup maps for st.
func NewEvaluator(st *config.Station, data Data) *Evaluator {
	if st == nil {
		st = &config.Station{}
	}
	e := &Evaluator{station: st, data: data}
	e.includeTracks, e.excludeTracks = map[string]bool{}, map[string]bool{}
	for _, id := range st.IncludeTracks {
		if id = strings.TrimSpace(id); id != "" {
			e.includeTracks[id] = true
		}
	}
	for _, id := range st.ExcludeTracks {
		if id = strings.TrimSpace(id); id != "" {
			e.excludeTracks[id] = true
		}
	}
	e.includeArtists = artistMap(st.IncludeArtists)
	e.excludeArtists = artistMap(st.ExcludeArtists)
	e.includeAlbums = albumMap(st.IncludeAlbums)
	e.excludeAlbums = albumMap(st.ExcludeAlbums)
	e.includeGenres = genreMap(st.IncludeGenres)
	e.excludeGenres = genreMap(st.ExcludeGenres)
	e.hasIncludes = len(e.includeAlbums) > 0 || len(e.includeArtists) > 0 || len(e.includeGenres) > 0
	return e
}

func albumMap(values []string) map[string]bool {
	out := map[string]bool{}
	for _, v := range uniqueTrimmed(values) {
		out[v] = true
	}
	return out
}

func artistMap(values []string) map[string]string {
	out := map[string]string{}
	for _, v := range uniqueTrimmed(values) {
		key := foldArtist(v)
		if key != "" {
			if _, ok := out[key]; !ok {
				out[key] = v
			}
		}
	}
	return out
}

func genreMap(values []string) map[string]string {
	out := map[string]string{}
	for _, v := range uniqueTrimmed(values) {
		canon := genres.Canonical(v, true)
		key := genres.Fold(canon)
		if key != "" {
			display := genres.Pretty(canon)
			if _, ok := out[key]; !ok {
				out[key] = display
			}
		}
	}
	return out
}

func matchArtistMap(row *model.Track, m map[string]string) string {
	if len(m) == 0 || row == nil {
		return ""
	}
	for _, name := range []string{row.Artist, row.AlbumArtist} {
		if name == "" {
			continue
		}
		if display, ok := m[foldArtist(name)]; ok {
			return display
		}
	}
	return ""
}

func matchGenreMap(labels []string, m map[string]string) string {
	if len(m) == 0 || len(labels) == 0 {
		return ""
	}
	for _, label := range labels {
		forms := []string{
			genres.Fold(label),
			genres.Fold(genres.Canonical(label, true)),
		}
		for _, form := range forms {
			if form == "" {
				continue
			}
			if display, ok := m[form]; ok {
				return display
			}
		}
	}
	return ""
}

func filterReason(st *config.Station, row *model.Track, data Data) string {
	if st == nil || row == nil {
		return ""
	}
	if row.Year != 0 {
		if st.YearFrom != nil && *st.YearFrom != 0 && row.Year < *st.YearFrom {
			return fmt.Sprintf("year %d below %d", row.Year, *st.YearFrom)
		}
		if st.YearTo != nil && *st.YearTo != 0 && row.Year > *st.YearTo {
			return fmt.Sprintf("year %d above %d", row.Year, *st.YearTo)
		}
	}
	if row.Duration != 0 {
		if st.MinDuration != nil && *st.MinDuration > 0 && row.Duration < *st.MinDuration {
			return fmt.Sprintf("length %s below %s", lengthText(row.Duration), lengthText(*st.MinDuration))
		}
		if st.MaxDuration != nil && *st.MaxDuration > 0 && row.Duration > *st.MaxDuration {
			return fmt.Sprintf("length %s above %s", lengthText(row.Duration), lengthText(*st.MaxDuration))
		}
	}
	if st.MinPopularity != nil || st.MaxPopularity != nil {
		if p, ok := data.Pops[row.ID]; ok {
			if st.MinPopularity != nil && p < float64(*st.MinPopularity) {
				return fmt.Sprintf("popularity %.0f below %d", p, *st.MinPopularity)
			}
			if st.MaxPopularity != nil && p > float64(*st.MaxPopularity) {
				return fmt.Sprintf("popularity %.0f above %d", p, *st.MaxPopularity)
			}
		}
	}
	if len(st.TagRanges) > 0 {
		vals, haveTags := data.Tags[row.ID]
		if haveTags {
			for _, name := range tags.ReliableTargets {
				rng, ok := st.TagRanges[name]
				if !ok || (rng.Min == nil && rng.Max == nil) {
					continue
				}
				idx, ok := tags.Target[name]
				if !ok || idx >= len(vals) {
					continue
				}
				v := float64(vals[idx])
				if math.IsNaN(v) || math.IsInf(v, 0) {
					continue
				}
				if rng.Min != nil && v < *rng.Min {
					return fmt.Sprintf("%s %.2f below %.2f", name, v, *rng.Min)
				}
				if rng.Max != nil && v > *rng.Max {
					return fmt.Sprintf("%s %.2f above %.2f", name, v, *rng.Max)
				}
			}
		}
	}
	return ""
}

func lengthText(seconds int) string {
	if seconds < 0 {
		seconds = 0
	}
	return fmt.Sprintf("%d:%02d", seconds/60, seconds%60)
}

func appendIf(out []string, value string) []string {
	if value != "" {
		return append(out, value)
	}
	return out
}

// Decide evaluates one track against the station.
func (e *Evaluator) Decide(row *model.Track) Decision {
	if !Usable(row) {
		return Decision{Plays: false, Winner: "filter", Action: "exclude", Reason: "not playable"}
	}
	labels := e.data.Labels[row.ID]
	albumKey := AlbumKey(row)
	albumInclude := albumKey != "" && e.includeAlbums[albumKey]
	albumExclude := albumKey != "" && e.excludeAlbums[albumKey]
	artistInclude := matchArtistMap(row, e.includeArtists)
	artistExclude := matchArtistMap(row, e.excludeArtists)
	genreInclude := matchGenreMap(labels, e.includeGenres)
	genreExclude := matchGenreMap(labels, e.excludeGenres)
	albumReason := albumLabel(row)

	overrideMatches := make([]string, 0, 7)
	if albumExclude {
		overrideMatches = append(overrideMatches, "album exclude: "+albumReason)
	}
	if albumInclude {
		overrideMatches = append(overrideMatches, "album include: "+albumReason)
	}
	if artistExclude != "" {
		overrideMatches = append(overrideMatches, "artist exclude: "+artistExclude)
	}
	if artistInclude != "" {
		overrideMatches = append(overrideMatches, "artist include: "+artistInclude)
	}
	if genreExclude != "" {
		overrideMatches = append(overrideMatches, "genre exclude: "+genreExclude)
	}
	if genreInclude != "" {
		overrideMatches = append(overrideMatches, "genre include: "+genreInclude)
	}
	artistGenreMatches := make([]string, 0, 4)
	if artistExclude != "" {
		artistGenreMatches = append(artistGenreMatches, "artist exclude: "+artistExclude)
	}
	if artistInclude != "" {
		artistGenreMatches = append(artistGenreMatches, "artist include: "+artistInclude)
	}
	if genreExclude != "" {
		artistGenreMatches = append(artistGenreMatches, "genre exclude: "+genreExclude)
	}
	if genreInclude != "" {
		artistGenreMatches = append(artistGenreMatches, "genre include: "+genreInclude)
	}
	posthoc := filterReason(e.station, row, e.data)

	// Track overrides are absolute and ignore rules and post-hoc filters.
	if e.excludeTracks[row.ID] {
		over := append([]string{}, overrideMatches...)
		if posthoc != "" {
			over = append(over, "filter: "+posthoc)
		}
		return Decision{
			Plays: false, Direct: "excluded", Winner: "track", Action: "exclude",
			Reason: "track exclude override", Overridden: over,
		}
	}
	if e.includeTracks[row.ID] {
		over := append([]string{}, overrideMatches...)
		if posthoc != "" {
			over = append(over, "filter: "+posthoc)
		}
		return Decision{
			Plays: true, Direct: "included", Winner: "track", Action: "include",
			Reason: "track include override", Overridden: over,
		}
	}

	// Album tier beats artist and genre; exclude beats include at the same tier.
	if albumExclude {
		over := append([]string{}, artistGenreMatches...)
		if albumInclude {
			over = append(over, "album include: "+albumReason)
		}
		return Decision{
			Plays: false, Winner: "album", Action: "exclude",
			Reason: "album exclude: " + albumReason, Overridden: over,
		}
	}
	if albumInclude {
		if posthoc != "" {
			over := append(append([]string{}, artistGenreMatches...), "album include: "+albumReason)
			return Decision{
				Plays: false, Winner: "filter", Action: "exclude", Reason: posthoc,
				Overridden: over,
			}
		}
		return Decision{
			Plays: true, Winner: "album", Action: "include",
			Reason: "album include: " + albumReason, Overridden: artistGenreMatches,
		}
	}

	// Artist tier beats genre tier; exclude beats include at the same tier.
	if artistExclude != "" {
		over := make([]string, 0, 3)
		over = appendIf(over, prefixReason("artist include", artistInclude))
		over = appendIf(over, prefixReason("genre exclude", genreExclude))
		over = appendIf(over, prefixReason("genre include", genreInclude))
		return Decision{
			Plays: false, Winner: "artist", Action: "exclude",
			Reason: "artist exclude: " + artistExclude, Overridden: over,
		}
	}
	if artistInclude != "" {
		over := make([]string, 0, 2)
		over = appendIf(over, prefixReason("genre exclude", genreExclude))
		over = appendIf(over, prefixReason("genre include", genreInclude))
		if posthoc != "" {
			return Decision{
				Plays: false, Winner: "filter", Action: "exclude", Reason: posthoc,
				Overridden: append(over, "artist include: "+artistInclude),
			}
		}
		return Decision{
			Plays: true, Winner: "artist", Action: "include",
			Reason: "artist include: " + artistInclude, Overridden: over,
		}
	}
	if genreExclude != "" {
		over := make([]string, 0, 1)
		over = appendIf(over, prefixReason("genre include", genreInclude))
		return Decision{
			Plays: false, Winner: "genre", Action: "exclude",
			Reason: "genre exclude: " + genreExclude, Overridden: over,
		}
	}
	if genreInclude != "" {
		if posthoc != "" {
			return Decision{
				Plays: false, Winner: "filter", Action: "exclude", Reason: posthoc,
				Overridden: []string{"genre include: " + genreInclude},
			}
		}
		return Decision{
			Plays: true, Winner: "genre", Action: "include",
			Reason: "genre include: " + genreInclude,
		}
	}
	if e.hasIncludes {
		return Decision{
			Plays: false, Winner: "default", Action: "exclude",
			Reason: "no include rule matched",
		}
	}
	if posthoc != "" {
		return Decision{
			Plays: false, Winner: "filter", Action: "exclude", Reason: posthoc,
			Overridden: []string{"whole library"},
		}
	}
	return Decision{
		Plays: true, Winner: "default", Action: "include",
		Reason: "whole library",
	}
}

func prefixReason(prefix, value string) string {
	if value == "" {
		return ""
	}
	return prefix + ": " + value
}

// Evaluate is the single-track convenience wrapper.
func Evaluate(st *config.Station, row *model.Track, data Data) Decision {
	return NewEvaluator(st, data).Decide(row)
}

// MatchRows filters rows by the station rules.
func MatchRows(rows []*model.Track, st *config.Station, data Data) []*model.Track {
	e := NewEvaluator(st, data)
	out := make([]*model.Track, 0, len(rows))
	for _, row := range rows {
		if e.Decide(row).Plays {
			out = append(out, row)
		}
	}
	return out
}

// LoadData builds the lookup tables for a station evaluation. When labels is
// nil they are loaded from db; popularity and current tags are best effort.
func LoadData(db *sql.DB, labels map[string][]string) (Data, error) {
	if labels == nil {
		loaded, err := navidrome.LabelsByTrack(db)
		if err != nil {
			return Data{}, err
		}
		labels = loaded
	}
	pops, _ := popularity.Profiles(db)
	return Data{Labels: labels, Pops: pops, Tags: loadCurrentTags()}, nil
}

var currentTags = func() (string, map[string][]float32) {
	if TaggerModelID == nil {
		return "", nil
	}
	id, err := TaggerModelID(config.TaggerDir)
	if err != nil || id == "" {
		return "", nil
	}
	conn, err := features.Connect("", false, true)
	if err != nil || conn == nil {
		return id, nil
	}
	defer conn.Close()
	raw, err := features.TagsByTrack(conn, features.TagVersion(id))
	if err != nil {
		return id, nil
	}
	out := make(map[string][]float32, len(raw))
	for trackID, vals := range raw {
		slice := make([]float32, len(vals))
		copy(slice, vals[:])
		out[trackID] = slice
	}
	return id, out
}

func loadCurrentTags() map[string][]float32 {
	_, data := currentTags()
	return data
}

// StationMatcherWith builds the station's predicate, returning an error when
// the label map cannot be read. Passing byTrack reuses a caller's cached label
// map; a nil/omitted map loads it from the index.
func StationMatcherWith(db *sql.DB, st *config.Station, byTrack ...map[string][]string) (Matcher, error) {
	var labels map[string][]string
	if len(byTrack) > 0 && byTrack[0] != nil {
		labels = byTrack[0]
	}
	data, err := LoadData(db, labels)
	if err != nil {
		return nil, err
	}
	evaluator := NewEvaluator(st, data)
	return func(row *model.Track) bool { return evaluator.Decide(row).Plays }, nil
}

// StationMatcher is StationMatcherWith without the error return.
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
		return picked, false, nil
	}
	// A station whose rules match nothing must never go on air empty: say so
	// loudly and fall back to the whole library.
	Warnf("WARNING station %s: rules (genres %v, artists %v) match no tracks (%d candidates) — falling back to the whole library\n",
		st.ID, st.IncludeGenres, st.IncludeArtists, len(tracks))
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

// PlayableMatches returns the playable rows the station rules actually select,
// without the empty-station fallback. The console uses it for previews and save
// validation.
func PlayableMatches(db *sql.DB, st *config.Station) ([]*model.Track, error) {
	rows, err := store.PlayableTracks(db)
	if err != nil {
		return nil, err
	}
	data, err := LoadData(db, nil)
	if err != nil {
		return nil, err
	}
	evaluator := NewEvaluator(st, data)
	out := make([]*model.Track, 0, len(rows))
	for i := range rows {
		if evaluator.Decide(&rows[i]).Plays {
			out = append(out, &rows[i])
		}
	}
	return out, nil
}
