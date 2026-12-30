package library

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/genres"
	"github.com/rxavier/spica/internal/jsonval"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/names"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/subsonic"
	"golang.org/x/text/cases"
)

var foldCaser = cases.Fold()

// IndexResult is what one API paging pass produced: tracks, albums, failures
// and whether the library content actually moved.
type IndexResult struct {
	Tracks  int  `json:"tracks"`
	Albums  int  `json:"albums"`
	Failed  int  `json:"failed"`
	Changed bool `json:"changed"`

	previousMeta map[string]string
}

// RollbackIndexMeta restores the durability markers RebuildIndex advanced when
// a later prune or pool rebuild fails, so the next attempt sees the change.
func RollbackIndexMeta(conn *sql.DB, result IndexResult) error {
	if result.previousMeta == nil {
		return nil
	}
	return store.WithTx(conn, func(tx *sql.Tx) error {
		for _, key := range []string{"digest", "last_scan", "scan_failed", "scan_retry_after"} {
			if err := store.SetMetaTx(tx, key, result.previousMeta[key]); err != nil {
				return err
			}
		}
		return nil
	})
}

type trackMeta struct {
	ID     string
	Album  string
	Artist string
}

// inheritedLabels fills a track's missing genre from the level above, but only
// when that level agrees strongly: the label must cover at least half the tagged
// tracks of the album (preferred) or the artist, and at most three labels are
// taken.
func inheritedLabels(meta []trackMeta, native map[string][]string) []store.GenreLabel {
	albumFreq := map[string]map[string]int{}
	artistFreq := map[string]map[string]int{}
	albumTagged := map[string]int{}
	artistTagged := map[string]int{}
	albumTotal := map[string]int{}
	artistTotal := map[string]int{}
	for _, m := range meta {
		albumTotal[m.Album]++
		artistTotal[m.Artist]++
		labels := native[m.ID]
		if len(labels) == 0 {
			continue
		}
		albumTagged[m.Album]++
		artistTagged[m.Artist]++
		if albumFreq[m.Album] == nil {
			albumFreq[m.Album] = map[string]int{}
		}
		if artistFreq[m.Artist] == nil {
			artistFreq[m.Artist] = map[string]int{}
		}
		for _, label := range labels {
			albumFreq[m.Album][label]++
			artistFreq[m.Artist][label]++
		}
	}

	out := make([]store.GenreLabel, 0)
	for _, m := range meta {
		if len(native[m.ID]) > 0 {
			continue // never override a real tag
		}
		type sourceSpec struct {
			source string
			freq   map[string]int
			tagged map[string]int
			totals map[string]int
			key    string
		}
		specs := []sourceSpec{
			{"album", albumFreq[m.Album], albumTagged, albumTotal, m.Album},
			{"artist", artistFreq[m.Artist], artistTagged, artistTotal, m.Artist},
		}
		for _, sp := range specs {
			total := sp.tagged[sp.key]
			if total == 0 {
				continue
			}
			if float64(total)/float64(sp.totals[sp.key]) < GenreFillMinCoverage {
				continue // too thinly tagged at this level to characterise it
			}
			picks := genres.DominantLabels(sp.freq, total, GenreFillMinShare, GenreFillMax)
			if len(picks) > 0 {
				for _, label := range picks {
					out = append(out, store.GenreLabel{TrackID: m.ID, Label: label, Source: sp.source})
				}
				break
			}
		}
	}
	return out
}

// pythonStr renders a row value the way Python's str() would for the digest
// (floats keep a trailing .0 when integral; nil renders as empty).
func pythonStr(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		if x == float64(int64(x)) && x < 1e16 && x > -1e16 {
			return strconv.FormatFloat(x, 'f', 1, 64)
		}
		return strconv.FormatFloat(x, 'g', -1, 64)
	case *float64:
		if x == nil {
			return ""
		}
		return pythonStr(*x)
	case *int:
		if x == nil {
			return ""
		}
		return strconv.Itoa(*x)
	case bool:
		if x {
			return "True"
		}
		return "False"
	default:
		return fmt.Sprint(x)
	}
}

// LibraryDigest is a stable hash of what the API returned.
//
// fetched_at is the row index the rebuild stamps with its own clock, so it is
// skipped. Rows and labels are sorted so a changed page order is not a change.
func LibraryDigest(rows []model.Track, labels []store.GenreLabel) string {
	sortedRows := append([]model.Track(nil), rows...)
	sort.SliceStable(sortedRows, func(i, j int) bool { return sortedRows[i].ID < sortedRows[j].ID })
	h := sha256.New()
	for _, t := range sortedRows {
		content := []any{
			t.ID, t.URI, t.Title, t.Artist, t.Album, t.AlbumID,
			t.TrackNo, t.Year, t.Genre, t.Duration,
			// fetched_at skipped
			t.MbzAlbum, t.MbzRecording, t.ArtistID, t.AlbumArtist,
			t.AlbumArtistID, t.AlbumArtistKey, t.ReplayGainGain,
			t.ReplayGainPeak, t.Suffix,
		}
		parts := make([]string, len(content))
		for i, value := range content {
			parts[i] = pythonStr(value)
		}
		h.Write([]byte(strings.Join(parts, "\x1f")))
		h.Write([]byte{0x1e})
	}
	sortedLabels := append([]store.GenreLabel(nil), labels...)
	sort.SliceStable(sortedLabels, func(i, j int) bool {
		a, b := sortedLabels[i], sortedLabels[j]
		if a.TrackID != b.TrackID {
			return a.TrackID < b.TrackID
		}
		if a.Label != b.Label {
			return a.Label < b.Label
		}
		return a.Source < b.Source
	})
	for _, label := range sortedLabels {
		h.Write([]byte(strings.Join([]string{label.TrackID, label.Label, label.Source}, "\x1f")))
		h.Write([]byte{0x1e})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// RebuildIndex pages the whole library out of the API and rebuilds the
// projection. logf may be nil; pageError controls whether a failed album is
// logged (it is always counted).
func RebuildIndex(ctx context.Context, conn *sql.DB, logf func(string), pageError bool) (IndexResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if logf == nil {
		logf = func(string) {}
	}
	now := time.Now().Unix()
	var err error
	previousMeta := map[string]string{}
	for _, key := range []string{"digest", "last_scan", "scan_failed", "scan_retry_after"} {
		var value string
		value, err = store.Meta(conn, key, "")
		if err != nil {
			return IndexResult{}, err
		}
		previousMeta[key] = value
	}
	previous := previousMeta["digest"]
	scanMark := ""
	if status, serr := subsonic.ScanStatus(ctx); serr == nil {
		// The mark is taken before paging: a scan that finishes mid-rebuild has
		// a newer one, so the next check runs again instead of missing changes.
		scanMark = jsonval.PyString(status["lastScan"])
	}

	rows := make([]model.Track, 0)
	labels := make([]store.GenreLabel, 0)
	raws := make([]store.RawGenre, 0)
	meta := make([]trackMeta, 0)
	native := map[string][]string{}
	albums := 0
	failed := 0
	replaygain := 0
	albumArt := make([]store.AlbumArtEntry, 0)

	err = subsonic.IterAlbums(ctx, 0, func(album map[string]any) error {
		albums++
		// Subsonic serves covers under a derived id (al-<id>_<hash>), not the
		// album id: asking for the album id returns the server's placeholder.
		cover := jsonval.PyString(album["coverArt"])
		if jsonval.Truthy(album["id"]) && cover != "" {
			albumArt = append(albumArt, store.AlbumArtEntry{
				AlbumID: jsonval.PyString(album["id"]),
				CoverID: cover,
			})
		}
		albumID := jsonval.PyString(orValue(album["id"], ""))
		songs, err := subsonic.AlbumSongs(ctx, albumID)
		if err != nil {
			// one bad album must not lose the library
			failed++
			if pageError {
				logf(fmt.Sprintf("album %q: %v", jsonval.PyString(album["name"]), err))
			}
			return nil
		}
		albumArtists := asSlice(album["albumArtists"])
		for _, song := range songs {
			trackID := jsonval.PyString(song["id"])
			if trackID == "" {
				continue
			}
			// The record's artist, always, and the track credit only when the
			// record has none: that is what makes "L’Impératrice & Fabiana
			// Martone" one artist with the rest of the album instead of a
			// sixth spelling of the band.
			songArtists := asSlice(song["albumArtists"])
			var own map[string]any
			if len(songArtists) > 0 {
				own = asObject(songArtists[0])
			} else if len(albumArtists) > 0 {
				own = asObject(albumArtists[0])
			}
			if own == nil {
				own = map[string]any{}
			}
			albumArtist := orString(
				own["name"],
				song["displayAlbumArtist"],
				album["displayAlbumArtist"],
				song["artist"],
				album["artist"],
			)
			albumArtistID := orString(own["id"], song["artistId"])

			canon := make([]string, 0)
			seenRaw := map[string]bool{}
			seenCanon := map[string]bool{}
			for _, raw := range subsonic.SongGenres(song) {
				name := strings.TrimSpace(raw)
				if name != "" {
					key := foldCaser.String(name)
					if !seenRaw[key] {
						seenRaw[key] = true
						raws = append(raws, store.RawGenre{TrackID: trackID, Raw: name})
					}
				}
				for _, label := range genres.LabelsOf(raw, false) {
					key := foldCaser.String(label)
					if !seenCanon[key] {
						seenCanon[key] = true
						canon = append(canon, label)
					}
				}
			}
			rg := map[string]any{}
			if parsed := asObject(song["replayGain"]); parsed != nil {
				rg = parsed
			}
			tagGain := tagNumber(rg["trackGain"])
			if tagGain != nil {
				replaygain++
			}
			streamURL, err := subsonic.StreamURL(trackID)
			if err != nil {
				return err
			}
			row := model.Track{
				ID:             trackID,
				URI:            streamURL,
				Title:          orString(song["title"]),
				Artist:         orString(song["artist"], album["artist"]),
				Album:          orString(song["album"], album["name"]),
				AlbumID:        orString(song["albumId"], album["id"]),
				TrackNo:        looseInt(orValue(song["track"], 0)),
				Year:           looseInt(orValue(song["year"], album["year"], 0)),
				Genre:          firstOrEmpty(canon),
				Duration:       looseInt(orValue(song["duration"], 0)),
				FetchedAt:      now,
				MbzAlbum:       orString(album["musicBrainzId"]),
				MbzRecording:   orString(song["musicBrainzId"]),
				ArtistID:       orString(song["artistId"], album["artistId"]),
				AlbumArtist:    albumArtist,
				AlbumArtistID:  albumArtistID,
				AlbumArtistKey: names.NameKey(albumArtist),
				ReplayGainGain: tagGain,
				ReplayGainPeak: tagNumber(rg["trackPeak"]),
				Suffix:         config.SafeSuffix(orString(song["suffix"])),
			}
			rows = append(rows, row)
			native[trackID] = canon
			meta = append(meta, trackMeta{
				ID:     trackID,
				Album:  orString(song["albumId"], album["id"]),
				Artist: albumArtist,
			})
			for _, label := range canon {
				labels = append(labels, store.GenreLabel{
					TrackID: trackID,
					Label:   label,
					Source:  "tag",
				})
			}
		}
		return nil
	})
	if err != nil {
		return IndexResult{}, err
	}

	orphans := map[string]int{}
	merged := 0
	var digest string
	err = store.WithTx(conn, func(tx *sql.Tx) error {
		if err := store.ReplaceTracksTx(tx, rows); err != nil {
			return err
		}
		labels = append(labels, inheritedLabels(meta, native)...)
		if err := store.ReplaceFileLabelsTx(tx, labels); err != nil {
			return err
		}
		if err := store.ReplaceAlbumArtTx(tx, albumArt); err != nil {
			return err
		}
		if _, err := ApplyGenrePrecedenceTx(tx, logf); err != nil {
			return err
		}
		var uerr error
		merged, uerr = genres.UnifySpellingsTx(tx)
		if uerr != nil {
			return uerr
		}
		if err := store.ReplaceRawGenresTx(tx, raws); err != nil {
			return err
		}
		if failed == 0 {
			var oerr error
			orphans, oerr = store.DeleteOrphanTrackRowsTx(tx)
			if oerr != nil {
				return oerr
			}
		}
		digest = LibraryDigest(rows, labels)
		if err := store.SetMetaTx(tx, "digest", digest); err != nil {
			return err
		}
		if scanMark != "" {
			// Advance the mark even when an album failed: the partial projection is
			// not pruned and a retry is scheduled below, so one unreadable album does
			// not rebuild the library on every check.
			if err := store.SetMetaTx(tx, "last_scan", scanMark); err != nil {
				return err
			}
		}
		if err := store.SetMetaTx(tx, "scan_failed", boolFlag(failed != 0)); err != nil {
			return err
		}
		retryAfter := ""
		if failed != 0 {
			retryAfter = strconv.FormatInt(time.Now().Unix()+IndexRetryS, 10)
		}
		return store.SetMetaTx(tx, "scan_retry_after", retryAfter)
	})
	if err != nil {
		return IndexResult{}, err
	}
	if merged > 0 {
		logf(fmt.Sprintf("genres: %d spelling variant(s) merged", merged))
	}

	bySource := map[string]int{}
	for _, label := range labels {
		bySource[label.Source]++
	}
	sourceKeys := make([]string, 0, len(bySource))
	for key := range bySource {
		sourceKeys = append(sourceKeys, key)
	}
	sort.Strings(sourceKeys)
	sourceParts := make([]string, 0, len(sourceKeys))
	for _, key := range sourceKeys {
		sourceParts = append(sourceParts, fmt.Sprintf("%s %d", key, bySource[key]))
	}
	msg := fmt.Sprintf("indexed %d tracks from %d albums via the API", len(rows), albums)
	if failed > 0 {
		msg += fmt.Sprintf(" (%d album(s) failed)", failed)
	}
	msg += fmt.Sprintf(" — %d genre labels (%s) · %d with ReplayGain",
		len(labels), strings.Join(sourceParts, ", "), replaygain)
	logf(msg)

	pruned := 0
	for _, count := range orphans {
		pruned += count
	}
	if pruned > 0 {
		tableKeys := make([]string, 0, len(orphans))
		for table, count := range orphans {
			if count > 0 {
				tableKeys = append(tableKeys, table)
			}
		}
		sort.Strings(tableKeys)
		details := make([]string, 0, len(tableKeys))
		for _, table := range tableKeys {
			details = append(details, fmt.Sprintf("%s %d", table, orphans[table]))
		}
		logf(fmt.Sprintf("pruned %d orphan row(s) for tracks that left (%s)",
			pruned, strings.Join(details, ", ")))
	}
	return IndexResult{
		Tracks:       len(rows),
		Albums:       albums,
		Failed:       failed,
		Changed:      digest != previous,
		previousMeta: previousMeta,
	}, nil
}

func boolFlag(v bool) string {
	if v {
		return "1"
	}
	return ""
}

func firstOrEmpty(values []string) string {
	if len(values) > 0 {
		return values[0]
	}
	return ""
}
