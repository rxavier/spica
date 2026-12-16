package store

import (
	"database/sql"

	"github.com/rxavier/spica/internal/db"
	"github.com/rxavier/spica/internal/model"
)

// WithTx runs fn in one transaction, rolling back on error.
func WithTx(conn *sql.DB, fn func(*sql.Tx) error) error { return withTx(conn, fn) }

// SetMetaTx writes one index_meta fact inside tx.
func SetMetaTx(tx *sql.Tx, key, value string) error {
	_, err := tx.Exec(
		"INSERT INTO index_meta (key, value) VALUES (?, ?)"+
			" ON CONFLICT(key) DO UPDATE SET value = excluded.value", key, value)
	return err
}

// ReplaceTracksTx replaces tracks inside tx, preserving stored mbz_year values
// and the first-seen fetched_at of tracks that were already in the index.
func ReplaceTracksTx(tx *sql.Tx, rows []model.Track) error {
	fetched := map[string]int64{}
	fetchedRows, err := tx.Query("SELECT id, COALESCE(fetched_at, 0) FROM tracks WHERE fetched_at IS NOT NULL AND fetched_at != 0")
	if err != nil {
		return err
	}
	for fetchedRows.Next() {
		var id string
		var at int64
		if err := fetchedRows.Scan(&id, &at); err != nil {
			fetchedRows.Close()
			return err
		}
		fetched[id] = at
	}
	if err := fetchedRows.Err(); err != nil {
		fetchedRows.Close()
		return err
	}
	fetchedRows.Close()
	years := make([]struct {
		year int64
		id   string
	}, 0)
	yearRows, err := tx.Query("SELECT id, mbz_year FROM tracks WHERE mbz_year != 0")
	if err != nil {
		return err
	}
	for yearRows.Next() {
		var (
			id   string
			year int64
		)
		if err := yearRows.Scan(&id, &year); err != nil {
			yearRows.Close()
			return err
		}
		years = append(years, struct {
			year int64
			id   string
		}{year, id})
	}
	if err := yearRows.Err(); err != nil {
		yearRows.Close()
		return err
	}
	yearRows.Close()
	if _, err := tx.Exec("DELETE FROM tracks"); err != nil {
		return err
	}
	insert, err := tx.Prepare(
		"INSERT INTO tracks (" + TrackColumns +
			") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)")
	if err != nil {
		return err
	}
	defer insert.Close()
	for _, row := range rows {
		firstSeen := row.FetchedAt
		if previous := fetched[row.ID]; previous != 0 {
			firstSeen = previous
		}
		if _, err := insert.Exec(
			row.ID, row.URI, row.Title, row.Artist, row.Album, row.AlbumID,
			row.TrackNo, row.Year, row.Genre, row.Duration, firstSeen,
			row.MbzAlbum, row.MbzRecording, row.ArtistID, row.AlbumArtist,
			row.AlbumArtistID, row.AlbumArtistKey, nullableFloat(row.ReplayGainGain),
			nullableFloat(row.ReplayGainPeak), row.Suffix,
		); err != nil {
			return err
		}
	}
	if len(years) > 0 {
		update, err := tx.Prepare("UPDATE tracks SET mbz_year = ? WHERE id = ?")
		if err != nil {
			return err
		}
		defer update.Close()
		for _, y := range years {
			if _, err := update.Exec(y.year, y.id); err != nil {
				return err
			}
		}
	}
	return nil
}

func ReplaceFileLabelsTx(tx *sql.Tx, labels []GenreLabel) error {
	if _, err := tx.Exec(
		"DELETE FROM track_genres WHERE source IN ('tag', 'artist', 'album')"); err != nil {
		return err
	}
	if len(labels) == 0 {
		return nil
	}
	stmt, err := tx.Prepare(
		"INSERT OR IGNORE INTO track_genres (track_id, label, source) VALUES (?,?,?)")
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, label := range labels {
		if _, err := stmt.Exec(label.TrackID, label.Label, label.Source); err != nil {
			return err
		}
	}
	return nil
}

func ReplaceAlbumArtTx(tx *sql.Tx, rows []AlbumArtEntry) error {
	if _, err := tx.Exec("DELETE FROM album_art"); err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	stmt, err := tx.Prepare("INSERT OR REPLACE INTO album_art (album_id, cover_id) VALUES (?,?)")
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, row := range rows {
		if _, err := stmt.Exec(row.AlbumID, row.CoverID); err != nil {
			return err
		}
	}
	return nil
}

func ReplaceRawGenresTx(tx *sql.Tx, rows []RawGenre) error {
	if _, err := tx.Exec("DELETE FROM track_raw_genres"); err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	stmt, err := tx.Prepare("INSERT OR IGNORE INTO track_raw_genres (track_id, raw) VALUES (?,?)")
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, row := range rows {
		if _, err := stmt.Exec(row.TrackID, row.Raw); err != nil {
			return err
		}
	}
	return nil
}

func DeleteOrphanTrackRowsTx(tx *sql.Tx) (map[string]int, error) {
	counts := map[string]int{}
	for _, table := range []string{
		"track_genres", "track_raw_genres", "track_popularity", "track_genre_veto",
	} {
		res, err := tx.Exec(
			"DELETE FROM " + table + " WHERE track_id NOT IN (SELECT id FROM tracks)")
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n < 0 {
			n = 0
		}
		counts[table] = int(n)
	}
	return counts, nil
}

func InsertLabelsTx(tx *sql.Tx, pairs []LabelPair, source string) error {
	if len(pairs) == 0 {
		return nil
	}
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
}

func DeleteLabelsTx(tx *sql.Tx, pairs []LabelPair) (int, error) {
	if len(pairs) == 0 {
		return 0, nil
	}
	stmt, err := tx.Prepare("DELETE FROM track_genres WHERE track_id = ? AND label = ?")
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	total := 0
	for _, pair := range pairs {
		res, err := stmt.Exec(pair.TrackID, pair.Label)
		if err != nil {
			return 0, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		total += int(n)
	}
	return total, nil
}

func DeleteLabelsForTracksTx(tx *sql.Tx, trackIDs []string, label string) error {
	if len(trackIDs) == 0 {
		return nil
	}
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
}

func VetoLabelsTx(tx *sql.Tx, pairs []LabelPair) error {
	if len(pairs) == 0 {
		return nil
	}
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
}

func DeleteNonTagLabelsTx(tx *sql.Tx, trackIDs []string) error {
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
}

func CountWithSourceTx(tx *sql.Tx, source string, trackIDs []string) (int, error) {
	total := 0
	for start := 0; start < len(trackIDs); start += 400 {
		end := start + 400
		if end > len(trackIDs) {
			end = len(trackIDs)
		}
		where, args := db.WhereIn("track_id", trackIDs[start:end])
		var count sql.NullInt64
		err := tx.QueryRow(
			"SELECT COUNT(DISTINCT track_id) c FROM track_genres"+
				" WHERE source = ? AND "+where,
			append([]any{source}, args...)...).Scan(&count)
		if err != nil {
			return 0, err
		}
		total += intValue(count)
	}
	return total, nil
}

func MBGenreRowsTx(tx *sql.Tx) ([]MBGenreRow, error) {
	rows, err := tx.Query("SELECT artist_key, genres FROM mb_artist_genres")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]MBGenreRow, 0)
	for rows.Next() {
		var artistKey, genres sql.NullString
		if err := rows.Scan(&artistKey, &genres); err != nil {
			return nil, err
		}
		out = append(out, MBGenreRow{ArtistKey: textValue(artistKey), Genres: textValue(genres)})
	}
	return out, rows.Err()
}

func RecordArtistsTx(tx *sql.Tx) ([]RecordArtistRow, error) {
	artist := db.ArtistExpr("")
	rows, err := tx.Query("SELECT id, " + artist + " AS artist FROM tracks")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]RecordArtistRow, 0)
	for rows.Next() {
		var id, ar sql.NullString
		if err := rows.Scan(&id, &ar); err != nil {
			return nil, err
		}
		out = append(out, RecordArtistRow{ID: textValue(id), Artist: textValue(ar)})
	}
	return out, rows.Err()
}

func VetoesTx(tx *sql.Tx) ([]LabelPair, error) {
	rows, err := tx.Query("SELECT track_id, label FROM track_genre_veto")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]LabelPair, 0)
	for rows.Next() {
		var id, label sql.NullString
		if err := rows.Scan(&id, &label); err != nil {
			return nil, err
		}
		out = append(out, LabelPair{TrackID: textValue(id), Label: textValue(label)})
	}
	return out, rows.Err()
}

func AllLabelRowsTx(tx *sql.Tx) ([]LabelRow, error) {
	rows, err := tx.Query("SELECT track_id, label FROM track_genres")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]LabelRow, 0)
	for rows.Next() {
		var id, label sql.NullString
		if err := rows.Scan(&id, &label); err != nil {
			return nil, err
		}
		out = append(out, LabelRow{TrackID: textValue(id), Label: textValue(label)})
	}
	return out, rows.Err()
}

func LabelCountsTx(tx *sql.Tx) ([]LabelCount, error) {
	rows, err := tx.Query("SELECT label, COUNT(*) c FROM track_genres GROUP BY label")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]LabelCount, 0)
	for rows.Next() {
		var label sql.NullString
		var c sql.NullInt64
		if err := rows.Scan(&label, &c); err != nil {
			return nil, err
		}
		out = append(out, LabelCount{Label: textValue(label), Count: intValue(c)})
	}
	return out, rows.Err()
}

func RelabelTx(tx *sql.Tx, target, source string) error {
	if _, err := tx.Exec(
		"INSERT OR IGNORE INTO track_genres (track_id, label, source)"+
			" SELECT track_id, ?, source FROM track_genres WHERE label = ?",
		target, source); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM track_genres WHERE label = ?", source)
	return err
}

func RememberYearTx(tx *sql.Tx, key, mbid string, year int, fetchedAt int64) error {
	_, err := tx.Exec(
		"INSERT INTO year_lookups (key, mbid, year, fetched_at) VALUES (?,?,?,?)"+
			" ON CONFLICT(key) DO UPDATE SET mbid=excluded.mbid, year=excluded.year,"+
			" fetched_at=excluded.fetched_at", key, mbid, year, fetchedAt)
	return err
}

func RememberReleaseGenresTx(tx *sql.Tx, releaseID, genres string, fetchedAt int64) error {
	_, err := tx.Exec(
		"INSERT INTO mb_release_genres (release_id, genres, fetched_at) VALUES (?,?,?)"+
			" ON CONFLICT(release_id) DO UPDATE SET genres=excluded.genres,"+
			" fetched_at=excluded.fetched_at", releaseID, genres, fetchedAt)
	return err
}

func SetMBZYearsTx(tx *sql.Tx, trackIDs []string, year int) (int, error) {
	written := 0
	for start := 0; start < len(trackIDs); start += 500 {
		end := start + 500
		if end > len(trackIDs) {
			end = len(trackIDs)
		}
		batch := make([]string, 0, end-start)
		for _, id := range trackIDs[start:end] {
			if id != "" {
				batch = append(batch, id)
			}
		}
		if len(batch) == 0 {
			continue
		}
		where, args := db.WhereIn("id", batch)
		res, err := tx.Exec(
			"UPDATE tracks SET mbz_year = ? WHERE "+where+
				" AND (mbz_year IS NULL OR mbz_year = 0)",
			append([]any{year}, args...)...)
		if err != nil {
			return written, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return written, err
		}
		written += int(n)
	}
	return written, nil
}
