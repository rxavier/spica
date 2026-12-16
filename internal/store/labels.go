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
	rows, err := conn.Query("SELECT track_id, label FROM track_genres")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var trackID, label sql.NullString
		if err := rows.Scan(&trackID, &label); err != nil {
			return nil, err
		}
		id := textValue(trackID)
		out[id] = append(out[id], textValue(label))
	}
	return out, rows.Err()
}

// LabelCounts returns one row per stored label with its track count.
func LabelCounts(conn *sql.DB) ([]LabelCount, error) {
	rows, err := conn.Query(
		"SELECT label, COUNT(*) c FROM track_genres GROUP BY label")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]LabelCount, 0)
	for rows.Next() {
		var label sql.NullString
		var count int
		if err := rows.Scan(&label, &count); err != nil {
			return nil, err
		}
		out = append(out, LabelCount{Label: textValue(label), Count: count})
	}
	return out, rows.Err()
}

// LabelCountsByTracks returns label counts, most-carrying first.
func LabelCountsByTracks(conn *sql.DB) ([]LabelCount, error) {
	rows, err := conn.Query(
		"SELECT label, COUNT(*) c FROM track_genres" +
			" GROUP BY label ORDER BY c DESC, label")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]LabelCount, 0)
	for rows.Next() {
		var label sql.NullString
		var count int
		if err := rows.Scan(&label, &count); err != nil {
			return nil, err
		}
		out = append(out, LabelCount{Label: textValue(label), Count: count})
	}
	return out, rows.Err()
}

// DistinctLabels returns stored labels in sorted order.
func DistinctLabels(conn *sql.DB) ([]string, error) {
	rows, err := conn.Query(
		"SELECT label FROM track_genres GROUP BY label ORDER BY label")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var label sql.NullString
		if err := rows.Scan(&label); err != nil {
			return nil, err
		}
		out = append(out, textValue(label))
	}
	return out, rows.Err()
}

// KnownLabels returns every distinct stored label, unordered.
func KnownLabels(conn *sql.DB) ([]string, error) {
	rows, err := conn.Query("SELECT DISTINCT label FROM track_genres")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var label sql.NullString
		if err := rows.Scan(&label); err != nil {
			return nil, err
		}
		out = append(out, textValue(label))
	}
	return out, rows.Err()
}

// AllLabelRows returns every (track_id, label) row.
func AllLabelRows(conn *sql.DB) ([]LabelRow, error) {
	rows, err := conn.Query("SELECT track_id, label FROM track_genres")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]LabelRow, 0)
	for rows.Next() {
		var trackID, label sql.NullString
		if err := rows.Scan(&trackID, &label); err != nil {
			return nil, err
		}
		out = append(out, LabelRow{
			TrackID: textValue(trackID),
			Label:   textValue(label),
		})
	}
	return out, rows.Err()
}

// RawGenreCounts returns raw genre counts, most common first.
func RawGenreCounts(conn *sql.DB) ([]RawGenreCount, error) {
	rows, err := conn.Query(
		"SELECT raw AS genre, COUNT(*) c FROM track_raw_genres" +
			" GROUP BY raw ORDER BY c DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]RawGenreCount, 0)
	for rows.Next() {
		var genre sql.NullString
		var count int
		if err := rows.Scan(&genre, &count); err != nil {
			return nil, err
		}
		out = append(out, RawGenreCount{Genre: textValue(genre), Count: count})
	}
	return out, rows.Err()
}

// LabelSourceCounts rolls up tracks and labels per label source.
func LabelSourceCounts(conn *sql.DB) ([]LabelSourceCount, error) {
	rows, err := conn.Query(
		"SELECT source, COUNT(DISTINCT track_id) tracks, COUNT(*) labels" +
			" FROM track_genres GROUP BY source ORDER BY tracks DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]LabelSourceCount, 0)
	for rows.Next() {
		var source sql.NullString
		var tracks, labels int
		if err := rows.Scan(&source, &tracks, &labels); err != nil {
			return nil, err
		}
		out = append(out, LabelSourceCount{
			Source: textValue(source),
			Tracks: tracks,
			Labels: labels,
		})
	}
	return out, rows.Err()
}

// Vetoes returns every manual label veto.
func Vetoes(conn *sql.DB) ([]LabelPair, error) {
	rows, err := conn.Query("SELECT track_id, label FROM track_genre_veto")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]LabelPair, 0)
	for rows.Next() {
		var trackID, label sql.NullString
		if err := rows.Scan(&trackID, &label); err != nil {
			return nil, err
		}
		out = append(out, LabelPair{
			TrackID: textValue(trackID),
			Label:   textValue(label),
		})
	}
	return out, rows.Err()
}

// AlbumGenreSources returns label, album id and source for every stored label.
func AlbumGenreSources(conn *sql.DB) ([]AlbumGenreSource, error) {
	rows, err := conn.Query(
		"SELECT g.label AS label, t.album_id AS album_id, g.source AS source" +
			" FROM track_genres g JOIN tracks t ON t.id = g.track_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AlbumGenreSource, 0)
	for rows.Next() {
		var label, albumID, source sql.NullString
		if err := rows.Scan(&label, &albumID, &source); err != nil {
			return nil, err
		}
		out = append(out, AlbumGenreSource{
			Label:   textValue(label),
			AlbumID: textValue(albumID),
			Source:  textValue(source),
		})
	}
	return out, rows.Err()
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
	rows, err := conn.Query(fmt.Sprintf(
		`SELECT t.id AS id, %s AS artist,
                   t.album AS album, t.title AS title, t.year AS year
            FROM tracks t
            WHERE t.id IN (SELECT track_id FROM track_genres WHERE %s)
            ORDER BY %s, t.album, t.track_no
            LIMIT ?`, artist, where, artist),
		append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ExplorerTrack, 0)
	for rows.Next() {
		var id, artistName, album, title sql.NullString
		var year sql.NullInt64
		if err := rows.Scan(&id, &artistName, &album, &title, &year); err != nil {
			return nil, err
		}
		out = append(out, ExplorerTrack{
			ID:     textValue(id),
			Artist: textValue(artistName),
			Album:  textValue(album),
			Title:  textValue(title),
			Year:   intValue(year),
		})
	}
	return out, rows.Err()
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
		rows, err := conn.Query(fmt.Sprintf(
			`SELECT track_id, label, GROUP_CONCAT(DISTINCT source) AS sources
                FROM track_genres WHERE %s
                GROUP BY track_id, label`, where), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var trackID, label, sources sql.NullString
			if err := rows.Scan(&trackID, &label, &sources); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, TrackGenreSources{
				TrackID: textValue(trackID),
				Label:   textValue(label),
				Sources: textValue(sources),
			})
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// InsertLabels inserts (track, label, source) rows, ignoring duplicates.
func InsertLabels(conn *sql.DB, pairs []LabelPair, source string) error {
	if len(pairs) == 0 {
		return nil
	}
	return withTx(conn, func(tx *sql.Tx) error {
		stmt, err := tx.Prepare(
			"INSERT OR IGNORE INTO track_genres (track_id, label, source) VALUES (?,?,?)")
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, pair := range pairs {
			if _, err := stmt.Exec(pair.TrackID, pair.Label, source); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteLabels deletes the given (track, label) rows, returning rows removed.
func DeleteLabels(conn *sql.DB, pairs []LabelPair) (int, error) {
	if len(pairs) == 0 {
		return 0, nil
	}
	total := 0
	err := withTx(conn, func(tx *sql.Tx) error {
		stmt, err := tx.Prepare(
			"DELETE FROM track_genres WHERE track_id = ? AND label = ?")
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, pair := range pairs {
			res, err := stmt.Exec(pair.TrackID, pair.Label)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			total += int(n)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}

// DeleteLabelsForTracks deletes a label from tracks, matching case-insensitively.
func DeleteLabelsForTracks(conn *sql.DB, trackIDs []string, label string) error {
	if len(trackIDs) == 0 {
		return nil
	}
	return withTx(conn, func(tx *sql.Tx) error {
		stmt, err := tx.Prepare(
			"DELETE FROM track_genres WHERE track_id = ? AND lower(label) = lower(?)")
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, trackID := range trackIDs {
			if _, err := stmt.Exec(trackID, label); err != nil {
				return err
			}
		}
		return nil
	})
}

// VetoLabels records manual label vetoes.
func VetoLabels(conn *sql.DB, pairs []LabelPair) error {
	if len(pairs) == 0 {
		return nil
	}
	return withTx(conn, func(tx *sql.Tx) error {
		stmt, err := tx.Prepare(
			"INSERT OR IGNORE INTO track_genre_veto (track_id, label) VALUES (?,?)")
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, pair := range pairs {
			if _, err := stmt.Exec(pair.TrackID, pair.Label); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteNonTagLabels drops provider labels for many tracks, keeping tags and
// manual rows.
func DeleteNonTagLabels(conn *sql.DB, trackIDs []string) error {
	if len(trackIDs) == 0 {
		return nil
	}
	return withTx(conn, func(tx *sql.Tx) error {
		for start := 0; start < len(trackIDs); start += 400 {
			end := start + 400
			if end > len(trackIDs) {
				end = len(trackIDs)
			}
			where, args := db.WhereIn("track_id", trackIDs[start:end])
			if _, err := tx.Exec(
				"DELETE FROM track_genres WHERE "+where+
					" AND source NOT IN ('tag', 'manual')", args...); err != nil {
				return err
			}
		}
		return nil
	})
}

// CountWithSource counts how many of the tracks carry a label from source.
func CountWithSource(conn *sql.DB, source string, trackIDs []string) (int, error) {
	total := 0
	for start := 0; start < len(trackIDs); start += 400 {
		end := start + 400
		if end > len(trackIDs) {
			end = len(trackIDs)
		}
		where, args := db.WhereIn("track_id", trackIDs[start:end])
		var count sql.NullInt64
		err := conn.QueryRow(fmt.Sprintf(
			"SELECT COUNT(DISTINCT track_id) c FROM track_genres"+
				" WHERE source = ? AND %s", where),
			append([]any{source}, args...)...).Scan(&count)
		if err != nil {
			return 0, err
		}
		total += intValue(count)
	}
	return total, nil
}

// Relabel moves every row spelled source onto target, then drops the old
// spelling.
func Relabel(conn *sql.DB, target, source string) error {
	return withTx(conn, func(tx *sql.Tx) error {
		if _, err := tx.Exec(
			"INSERT OR IGNORE INTO track_genres (track_id, label, source)"+
				" SELECT track_id, ?, source FROM track_genres WHERE label = ?",
			target, source); err != nil {
			return err
		}
		_, err := tx.Exec("DELETE FROM track_genres WHERE label = ?", source)
		return err
	})
}
