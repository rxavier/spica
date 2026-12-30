package store

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/rxavier/spica/internal/db"
)

// The collapsing/folding helpers that turn stored labels into the operator's
// shelves depend on the genres package and are deferred to that package (to keep
// the import graph acyclic): collapsed, members_by_rollup, member_labels and
// genre_counts. Everything below is pure SQL.

// LabelPair is a (track id, label) pair.
type LabelPair struct {
	TrackID string
	Label   string
}

// LabelRow is one track_genres row's key columns.
type LabelRow struct {
	TrackID string
	Label   string
}

// LabelCount is a stored label with its track count.
type LabelCount struct {
	Label string
	Count int
}

// RawGenreCount is a raw library spelling with its track count.
type RawGenreCount struct {
	Genre string
	Count int
}

// LabelSourceCount is a per-source rollup of labels and distinct tracks.
type LabelSourceCount struct {
	Source string
	Tracks int
	Labels int
}

// AlbumGenreSource is one stored label with its album id and source.
type AlbumGenreSource struct {
	Label   string
	AlbumID string
	Source  string
}

// ExplorerTrack is one track in the label explorer.
type ExplorerTrack struct {
	ID     string
	Artist string
	Album  string
	Title  string
	Year   int
}

// TrackGenreSources is one track label with its concatenated sources.
type TrackGenreSources struct {
	TrackID string
	Label   string
	Sources string
}

// LabelsByTrack returns every track's stored labels in one pass.
func LabelsByTrack(conn *sql.DB) (map[string][]string, error) {
	pairs, err := queryRows(conn, "SELECT track_id, label FROM track_genres",
		func(rows *sql.Rows) (LabelRow, error) {
			var trackID, label sql.NullString
			if err := rows.Scan(&trackID, &label); err != nil {
				return LabelRow{}, err
			}
			return LabelRow{TrackID: textValue(trackID), Label: textValue(label)}, nil
		})
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, pair := range pairs {
		out[pair.TrackID] = append(out[pair.TrackID], pair.Label)
	}
	return out, nil
}

// LabelCounts returns one row per stored label with its track count.
func LabelCounts(conn *sql.DB) ([]LabelCount, error) {
	return txValue(conn, LabelCountsTx)
}

// LabelCountsByTracks returns label counts, most-carrying first.
func LabelCountsByTracks(conn *sql.DB) ([]LabelCount, error) {
	return queryRows(conn,
		"SELECT label, COUNT(*) c FROM track_genres"+
			" GROUP BY label ORDER BY c DESC, label",
		func(rows *sql.Rows) (LabelCount, error) {
			var label sql.NullString
			var count int
			if err := rows.Scan(&label, &count); err != nil {
				return LabelCount{}, err
			}
			return LabelCount{Label: textValue(label), Count: count}, nil
		})
}

// DistinctLabels returns stored labels in sorted order.
func DistinctLabels(conn *sql.DB) ([]string, error) {
	return queryStrings(conn,
		"SELECT label FROM track_genres GROUP BY label ORDER BY label")
}

// KnownLabels returns every distinct stored label, unordered.
func KnownLabels(conn *sql.DB) ([]string, error) {
	return queryStrings(conn, "SELECT DISTINCT label FROM track_genres")
}

// AllLabelRows returns every (track_id, label) row.
func AllLabelRows(conn *sql.DB) ([]LabelRow, error) {
	return txValue(conn, AllLabelRowsTx)
}

// RawGenreCounts returns raw genre counts, most common first.
func RawGenreCounts(conn *sql.DB) ([]RawGenreCount, error) {
	return queryRows(conn,
		"SELECT raw AS genre, COUNT(*) c FROM track_raw_genres"+
			" GROUP BY raw ORDER BY c DESC",
		func(rows *sql.Rows) (RawGenreCount, error) {
			var genre sql.NullString
			var count int
			if err := rows.Scan(&genre, &count); err != nil {
				return RawGenreCount{}, err
			}
			return RawGenreCount{Genre: textValue(genre), Count: count}, nil
		})
}

// LabelSourceCounts rolls up tracks and labels per label source.
func LabelSourceCounts(conn *sql.DB) ([]LabelSourceCount, error) {
	return queryRows(conn,
		"SELECT source, COUNT(DISTINCT track_id) tracks, COUNT(*) labels"+
			" FROM track_genres GROUP BY source ORDER BY tracks DESC",
		func(rows *sql.Rows) (LabelSourceCount, error) {
			var source sql.NullString
			var tracks, labels int
			if err := rows.Scan(&source, &tracks, &labels); err != nil {
				return LabelSourceCount{}, err
			}
			return LabelSourceCount{
				Source: textValue(source),
				Tracks: tracks,
				Labels: labels,
			}, nil
		})
}

// Vetoes returns every manual label veto.
func Vetoes(conn *sql.DB) ([]LabelPair, error) {
	return txValue(conn, VetoesTx)
}

// AlbumGenreSources returns label, album id and source for every stored label.
func AlbumGenreSources(conn *sql.DB) ([]AlbumGenreSource, error) {
	return queryRows(conn,
		"SELECT g.label AS label, t.album_id AS album_id, g.source AS source"+
			" FROM track_genres g JOIN tracks t ON t.id = g.track_id",
		func(rows *sql.Rows) (AlbumGenreSource, error) {
			var label, albumID, source sql.NullString
			if err := rows.Scan(&label, &albumID, &source); err != nil {
				return AlbumGenreSource{}, err
			}
			return AlbumGenreSource{
				Label:   textValue(label),
				AlbumID: textValue(albumID),
				Source:  textValue(source),
			}, nil
		})
}

// ExplorerTotal counts distinct tracks carrying any of the labels.
func ExplorerTotal(conn *sql.DB, labels []string) (int, error) {
	where, args := db.WhereIn("label", labels)
	var count sql.NullInt64
	err := conn.QueryRow(
		fmt.Sprintf("SELECT COUNT(DISTINCT track_id) c FROM track_genres WHERE %s", where),
		args...).Scan(&count)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	return intValue(count), nil
}

// ExplorerAlbums counts distinct albums carrying any of the labels.
func ExplorerAlbums(conn *sql.DB, labels []string) (int, error) {
	where, args := db.WhereIn("g.label", labels)
	var count sql.NullInt64
	err := conn.QueryRow(fmt.Sprintf(
		`SELECT COUNT(DISTINCT t.album_id) c FROM track_genres g
                JOIN tracks t ON t.id = g.track_id WHERE %s`, where),
		args...).Scan(&count)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	return intValue(count), nil
}

// ExplorerRows returns tracks carrying any of the labels, up to limit.
func ExplorerRows(conn *sql.DB, labels []string, limit int) ([]ExplorerTrack, error) {
	where, args := db.WhereIn("label", labels)
	artist := db.ArtistExpr("t")
	return queryRows(conn, fmt.Sprintf(
		`SELECT t.id AS id, %s AS artist,
                   t.album AS album, t.title AS title, t.year AS year
            FROM tracks t
            WHERE t.id IN (SELECT track_id FROM track_genres WHERE %s)
            ORDER BY %s, t.album, t.track_no
            LIMIT ?`, artist, where, artist),
		func(rows *sql.Rows) (ExplorerTrack, error) {
			var id, artistName, album, title sql.NullString
			var year sql.NullInt64
			if err := rows.Scan(&id, &artistName, &album, &title, &year); err != nil {
				return ExplorerTrack{}, err
			}
			return ExplorerTrack{
				ID:     textValue(id),
				Artist: textValue(artistName),
				Album:  textValue(album),
				Title:  textValue(title),
				Year:   intValue(year),
			}, nil
		}, append(args, limit)...)
}

// GenresForTracks returns each track's labels with their sources, batched to
// keep IN bounded.
func GenresForTracks(conn *sql.DB, ids []string) ([]TrackGenreSources, error) {
	out := make([]TrackGenreSources, 0)
	for start := 0; start < len(ids); start += 400 {
		end := start + 400
		if end > len(ids) {
			end = len(ids)
		}
		where, args := db.WhereIn("track_id", ids[start:end])
		found, err := queryRows(conn, fmt.Sprintf(
			`SELECT track_id, label, GROUP_CONCAT(DISTINCT source) AS sources
                FROM track_genres WHERE %s
                GROUP BY track_id, label`, where),
			func(rows *sql.Rows) (TrackGenreSources, error) {
				var trackID, label, sources sql.NullString
				if err := rows.Scan(&trackID, &label, &sources); err != nil {
					return TrackGenreSources{}, err
				}
				return TrackGenreSources{
					TrackID: textValue(trackID),
					Label:   textValue(label),
					Sources: textValue(sources),
				}, nil
			}, args...)
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	return out, nil
}

// InsertLabels inserts (track, label, source) rows, ignoring duplicates.
func InsertLabels(conn *sql.DB, pairs []LabelPair, source string) error {
	return withTx(conn, func(tx *sql.Tx) error {
		return InsertLabelsTx(tx, pairs, source)
	})
}

// AssignTrackLabel adds one label to tracks with the given source.
func AssignTrackLabel(conn *sql.DB, trackIDs []string, label, source string) error {
	return AssignTrackLabelWithVetoMatch(conn, trackIDs, label, source, nil)
}

// AssignTrackLabelWithVetoMatch adds one label and clears vetoes that match the
// assigned label according to the caller's normalization.
func AssignTrackLabelWithVetoMatch(conn *sql.DB, trackIDs []string, label, source string, match func(string) bool) error {
	pairs := make([]LabelPair, 0, len(trackIDs))
	trackSet := make(map[string]bool, len(trackIDs))
	for _, trackID := range trackIDs {
		pairs = append(pairs, LabelPair{TrackID: trackID, Label: label})
		trackSet[trackID] = true
	}
	return withTx(conn, func(tx *sql.Tx) error {
		if match != nil {
			vetoes, err := VetoesTx(tx)
			if err != nil {
				return err
			}
			doomed := make([]LabelPair, 0)
			for _, veto := range vetoes {
				if trackSet[veto.TrackID] && match(veto.Label) {
					doomed = append(doomed, veto)
				}
			}
			if err := DeleteVetoesTx(tx, doomed); err != nil {
				return err
			}
		}
		return InsertLabelsTx(tx, pairs, source)
	})
}

// UnassignTrackLabel removes one label from tracks and records the veto in the
// same transaction.
func UnassignTrackLabel(conn *sql.DB, trackIDs []string, label string) error {
	pairs := make([]LabelPair, 0, len(trackIDs))
	for _, trackID := range trackIDs {
		pairs = append(pairs, LabelPair{TrackID: trackID, Label: label})
	}
	return withTx(conn, func(tx *sql.Tx) error {
		if err := VetoLabelsTx(tx, pairs); err != nil {
			return err
		}
		return DeleteLabelsForTracksTx(tx, trackIDs, label)
	})
}

// DeleteLabels deletes the given (track, label) rows, returning rows removed.
func DeleteLabels(conn *sql.DB, pairs []LabelPair) (int, error) {
	return txValue(conn, func(tx *sql.Tx) (int, error) {
		return DeleteLabelsTx(tx, pairs)
	})
}

// DeleteLabelsForTracks deletes a label from tracks, matching case-insensitively.
func DeleteLabelsForTracks(conn *sql.DB, trackIDs []string, label string) error {
	return withTx(conn, func(tx *sql.Tx) error {
		return DeleteLabelsForTracksTx(tx, trackIDs, label)
	})
}

// VetoLabels records manual label vetoes.
func VetoLabels(conn *sql.DB, pairs []LabelPair) error {
	return withTx(conn, func(tx *sql.Tx) error {
		return VetoLabelsTx(tx, pairs)
	})
}

// DeleteNonTagLabels drops provider labels for many tracks, keeping tags and
// manual rows.
func DeleteNonTagLabels(conn *sql.DB, trackIDs []string) error {
	return withTx(conn, func(tx *sql.Tx) error {
		return DeleteNonTagLabelsTx(tx, trackIDs)
	})
}

// CountWithSource counts how many of the tracks carry a label from source.
func CountWithSource(conn *sql.DB, source string, trackIDs []string) (int, error) {
	return txValue(conn, func(tx *sql.Tx) (int, error) {
		return CountWithSourceTx(tx, source, trackIDs)
	})
}

// Relabel moves every row spelled source onto target, then drops the old
// spelling.
func Relabel(conn *sql.DB, target, source string) error {
	return withTx(conn, func(tx *sql.Tx) error {
		return RelabelTx(tx, target, source)
	})
}
