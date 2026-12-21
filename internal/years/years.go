// Package years holds the first-release-year work list and per-track wait.
//
// The ranker's year input is a MusicBrainz first-release year, with the album
// year as the fallback. One lookup covers a whole release, so the job works in
// units:
//
//	release:<release-mbid>            a tagged release id, one call per album
//	release-name:<artist>|<album>     the same, resolved by name search
//	recording:<recording-mbid>        a compilation track, or a track with no album
//	recording-name:<artist>|<title>   the same, resolved by name search
//	track:<id>                        nothing to search with
//
// A unit is done when year_lookups has a fresh row, whether it found a year or
// not. Analysis holds back only tracks whose year is still pending.
package years

import (
	"database/sql"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/genres"
	"github.com/rxavier/spica/internal/store"
)

// Now is the clock seam for tests.
var Now = time.Now

// Unit is one MusicBrainz question: a release, a lone recording, or a dead end.
type Unit struct {
	Kind     string // "release", "recording" or "track"
	Key      string // the year_lookups key
	MBID     string // known MusicBrainz id; empty when a search is needed
	Artist   string
	Album    string
	Title    string
	TrackIDs []string
}

// UnitFor returns (kind, cache key, known mbid) for a track that needs a year.
func UnitFor(row store.TrackMissingYear) (string, string, string) {
	album := strings.TrimSpace(row.Album)
	artist := strings.TrimSpace(row.Artist)
	recordArtistRaw := row.Artist
	if row.AlbumArtist != "" {
		recordArtistRaw = row.AlbumArtist
	}
	recordArtist := strings.TrimSpace(recordArtistRaw)
	albumMBID := strings.TrimSpace(row.MbzAlbum)
	recordingMBID := strings.TrimSpace(row.MbzRecording)
	if albumMBID != "" {
		return "release", "release:" + albumMBID, albumMBID
	}
	// A compilation's release year is not the song's year, so its tracks go
	// through the recording instead of the album. A normal album shares the
	// track artist.
	if album != "" && recordArtist != "" && genres.Fold(recordArtist) == genres.Fold(artist) {
		return "release",
			"release-name:" + genres.Fold(recordArtist) + "|" + genres.Fold(album), ""
	}
	if recordingMBID != "" {
		return "recording", "recording:" + recordingMBID, recordingMBID
	}
	title := strings.TrimSpace(row.Title)
	if artist != "" && title != "" {
		return "recording",
			"recording-name:" + genres.Fold(artist) + "|" + genres.Fold(title), ""
	}
	return "track", "track:" + row.ID, ""
}

// Units returns every lookup the years job still has to make, largest group
// first.
func Units(db *sql.DB) ([]Unit, error) {
	cutoff := Now().Unix() - int64(config.MBYearsTTLS)
	fresh, err := store.FreshYearKeys(db, cutoff)
	if err != nil {
		return nil, err
	}
	missing, err := store.TracksMissingYear(db)
	if err != nil {
		return nil, err
	}
	type group struct {
		unit Unit
	}
	groups := map[string]*group{}
	for _, row := range missing {
		kind, key, mbid := UnitFor(row)
		if _, ok := fresh[key]; ok {
			continue
		}
		g, ok := groups[key]
		if !ok {
			g = &group{unit: Unit{
				Kind:   kind,
				Key:    key,
				MBID:   mbid,
				Artist: strings.TrimSpace(row.Artist),
				Album:  strings.TrimSpace(row.Album),
				Title:  strings.TrimSpace(row.Title),
			}}
			groups[key] = g
		}
		g.unit.TrackIDs = append(g.unit.TrackIDs, row.ID)
	}
	ordered := make([]Unit, 0, len(groups))
	for _, g := range groups {
		ordered = append(ordered, g.unit)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if len(ordered[i].TrackIDs) != len(ordered[j].TrackIDs) {
			return len(ordered[i].TrackIDs) > len(ordered[j].TrackIDs)
		}
		return ordered[i].Key < ordered[j].Key
	})
	return ordered, nil
}

// CountUnits returns how many pending lookup units Units would return, without
// grouping TrackIDs or sorting them.
func CountUnits(db *sql.DB) (int, error) {
	cutoff := Now().Unix() - int64(config.MBYearsTTLS)
	fresh, err := store.FreshYearKeys(db, cutoff)
	if err != nil {
		return 0, err
	}
	missing, err := store.TracksMissingYear(db)
	if err != nil {
		return 0, err
	}
	keys := make(map[string]struct{})
	for _, row := range missing {
		_, key, _ := UnitFor(row)
		if _, ok := fresh[key]; ok {
			continue
		}
		keys[key] = struct{}{}
	}
	return len(keys), nil
}

// PendingTrackIDs returns tracks the years job has not looked up yet: not ready
// to be embedded.
func PendingTrackIDs(db *sql.DB) (map[string]struct{}, error) {
	units, err := Units(db)
	if err != nil {
		return nil, err
	}
	out := map[string]struct{}{}
	for _, unit := range units {
		for _, id := range unit.TrackIDs {
			out[id] = struct{}{}
		}
	}
	return out, nil
}

// StatusSummary is the library page's year numbers.
type StatusSummary struct {
	Known    int     `json:"known"`
	Fallback int     `json:"fallback"`
	Unknown  int     `json:"unknown"`
	Total    int     `json:"total"`
	Percent  float64 `json:"percent"`
	Pending  int     `json:"pending"`
}

// Status reports the library page's year numbers.
func Status(db *sql.DB) (StatusSummary, error) {
	counts, err := store.YearCounts(db)
	if err != nil {
		return StatusSummary{}, err
	}
	total := counts.Total
	percent := 0.0
	if total != 0 {
		percent = math.Floor(float64(counts.First)*1000.0/float64(total)) / 10.0
	}
	pending, err := CountUnits(db)
	if err != nil {
		return StatusSummary{}, err
	}
	return StatusSummary{
		Known:    counts.First,
		Fallback: counts.Fallback,
		Unknown:  counts.Unknown,
		Total:    total,
		Percent:  percent,
		Pending:  pending,
	}, nil
}
