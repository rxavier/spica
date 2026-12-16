package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/rxavier/spica/internal/db"
)

// MBGenreRow is the cached MusicBrainz genres payload for one artist key.
type MBGenreRow struct {
	ArtistKey string
	Genres    string
}

// PopularityRow is one stored popularity figure.
type PopularityRow struct {
	TrackID   string
	Playcount int
	Source    string
}

// PopularityEntry is one track_popularity write.
type PopularityEntry struct {
	TrackID   string
	Playcount int
	Users     int
	Source    string
	FetchedAt int64
}

// EnsureEnrichmentSchema creates the enrichment side tables if absent.
func EnsureEnrichmentSchema(conn *sql.DB) error {
	return withTx(conn, func(tx *sql.Tx) error {
		for _, stmt := range []string{
			`CREATE TABLE IF NOT EXISTS artist_mbids (
    name TEXT PRIMARY KEY,
    mbid TEXT NOT NULL,
    source TEXT NOT NULL,
    fetched_at INTEGER
)`,
			// Genre labels for a release group, same lifetime rule as the artist
			// cache: an empty answer is remembered so the job does not ask again.
			`CREATE TABLE IF NOT EXISTS mb_release_genres (
    release_id TEXT PRIMARY KEY,
    genres TEXT NOT NULL DEFAULT '[]',
    fetched_at INTEGER NOT NULL DEFAULT 0
)`,
			// One row per release or recording the years job has looked up. A row
			// with year = 0 is a checked miss, not an absence. `key` is the
			// album/recording identity, so a lookup survives a re-index.
			`CREATE TABLE IF NOT EXISTS year_lookups (
    key TEXT PRIMARY KEY,
    mbid TEXT NOT NULL DEFAULT '',
    year INTEGER NOT NULL DEFAULT 0,
    fetched_at INTEGER NOT NULL DEFAULT 0
)`,
		} {
			if _, err := tx.Exec(stmt); err != nil {
				return err
			}
		}
		return nil
	})
}

// CachedMBID returns the cached MusicBrainz artist id for a name, or nil when absent.
func CachedMBID(conn *sql.DB, name string) (*string, error) {
	var mbid string
	err := conn.QueryRow(
		"SELECT mbid FROM artist_mbids WHERE name = ?", name).Scan(&mbid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &mbid, nil
}

// RememberMBID caches a MusicBrainz artist id for a name.
func RememberMBID(conn *sql.DB, name, mbid, source string, fetchedAt int64) error {
	_, err := conn.Exec(
		"INSERT INTO artist_mbids (name, mbid, source, fetched_at) VALUES (?,?,?,?)"+
			" ON CONFLICT(name) DO UPDATE SET mbid=excluded.mbid, source=excluded.source,"+
			" fetched_at=excluded.fetched_at",
		name, mbid, source, fetchedAt)
	return err
}

// MBGenreRows returns every cached artist genre payload.
func MBGenreRows(conn *sql.DB) ([]MBGenreRow, error) {
	rows, err := conn.Query("SELECT artist_key, genres FROM mb_artist_genres")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]MBGenreRow, 0)
	for rows.Next() {
		var key, genres sql.NullString
		if err := rows.Scan(&key, &genres); err != nil {
			return nil, err
		}
		out = append(out, MBGenreRow{
			ArtistKey: textValue(key),
			Genres:    textValue(genres),
		})
	}
	return out, rows.Err()
}

// RememberMBGenres caches an artist's MusicBrainz genre answer.
func RememberMBGenres(conn *sql.DB, artistKey, mbid, genres string, fetchedAt int64) error {
	_, err := conn.Exec(
		"INSERT OR REPLACE INTO mb_artist_genres (artist_key, mbid, genres, fetched_at)"+
			" VALUES (?,?,?,?)",
		artistKey, mbid, genres, fetchedAt)
	return err
}

// CachedReleaseGenres returns a cached release group's genre entries, or nil
// when the release has not been looked up. An empty answer is a non-nil empty
// slice, distinct from a cache miss.
func CachedReleaseGenres(conn *sql.DB, releaseID string) ([]map[string]any, error) {
	var raw sql.NullString
	err := conn.QueryRow(
		"SELECT genres FROM mb_release_genres WHERE release_id = ?", releaseID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	text := textValue(raw)
	if strings.TrimSpace(text) == "null" {
		return nil, nil
	}
	entries := []map[string]any{}
	if err := json.Unmarshal([]byte(text), &entries); err != nil {
		return nil, err
	}
	if entries == nil {
		entries = []map[string]any{}
	}
	return entries, nil
}

// ReleaseGenresByID returns every cached release answer in one read.
func ReleaseGenresByID(conn *sql.DB) (map[string][]map[string]any, error) {
	rows, err := conn.Query("SELECT release_id, genres FROM mb_release_genres")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]map[string]any{}
	for rows.Next() {
		var id, raw sql.NullString
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		text := textValue(raw)
		if strings.TrimSpace(text) == "" {
			text = "[]"
		}
		entries := []map[string]any{}
		if err := json.Unmarshal([]byte(text), &entries); err != nil {
			out[textValue(id)] = []map[string]any{}
			continue
		}
		if entries == nil {
			entries = []map[string]any{}
		}
		out[textValue(id)] = entries
	}
	return out, rows.Err()
}

// RememberReleaseGenres caches a release group's genre answer.
func RememberReleaseGenres(conn *sql.DB, releaseID, genres string, fetchedAt int64) error {
	_, err := conn.Exec(
		"INSERT INTO mb_release_genres (release_id, genres, fetched_at) VALUES (?,?,?)"+
			" ON CONFLICT(release_id) DO UPDATE SET genres=excluded.genres,"+
			" fetched_at=excluded.fetched_at",
		releaseID, genres, fetchedAt)
	return err
}

// FreshReleaseGenreIDs returns releases looked up at or after cutoff.
func FreshReleaseGenreIDs(conn *sql.DB, cutoff int64) (map[string]struct{}, error) {
	rows, err := conn.Query(
		"SELECT release_id FROM mb_release_genres WHERE fetched_at >= ?", cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]struct{}{}
	for rows.Next() {
		var id sql.NullString
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[textValue(id)] = struct{}{}
	}
	return out, rows.Err()
}

// FreshMBGenreKeys returns artist keys looked up at or after cutoff.
func FreshMBGenreKeys(conn *sql.DB, cutoff int64) (map[string]struct{}, error) {
	rows, err := conn.Query(
		"SELECT artist_key FROM mb_artist_genres WHERE fetched_at >= ?", cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]struct{}{}
	for rows.Next() {
		var key sql.NullString
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		out[textValue(key)] = struct{}{}
	}
	return out, rows.Err()
}

// RememberYear caches one release/recording year lookup.
func RememberYear(conn *sql.DB, key, mbid string, year int, fetchedAt int64) error {
	_, err := conn.Exec(
		"INSERT INTO year_lookups (key, mbid, year, fetched_at) VALUES (?,?,?,?)"+
			" ON CONFLICT(key) DO UPDATE SET mbid=excluded.mbid, year=excluded.year,"+
			" fetched_at=excluded.fetched_at",
		key, mbid, year, fetchedAt)
	return err
}

// FreshYearKeys returns lookup keys checked at or after cutoff.
func FreshYearKeys(conn *sql.DB, cutoff int64) (map[string]struct{}, error) {
	rows, err := conn.Query(
		"SELECT key FROM year_lookups WHERE fetched_at >= ?", cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]struct{}{}
	for rows.Next() {
		var key sql.NullString
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		out[textValue(key)] = struct{}{}
	}
	return out, rows.Err()
}

// Popularity returns every stored popularity row.
func Popularity(conn *sql.DB) ([]PopularityRow, error) {
	rows, err := conn.Query(
		"SELECT track_id, playcount, source FROM track_popularity")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PopularityRow, 0)
	for rows.Next() {
		var (
			id        sql.NullString
			playcount sql.NullInt64
			source    sql.NullString
		)
		if err := rows.Scan(&id, &playcount, &source); err != nil {
			return nil, err
		}
		out = append(out, PopularityRow{
			TrackID:   textValue(id),
			Playcount: intValue(playcount),
			Source:    textValue(source),
		})
	}
	return out, rows.Err()
}

// ReplacePopularity writes a batch of popularity rows in one transaction.
func ReplacePopularity(conn *sql.DB, rows []PopularityEntry) error {
	if len(rows) == 0 {
		return nil
	}
	return withTx(conn, func(tx *sql.Tx) error {
		stmt, err := tx.Prepare(
			"INSERT OR REPLACE INTO track_popularity" +
				" (track_id, playcount, users, source, fetched_at) VALUES (?,?,?,?,?)")
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, row := range rows {
			if _, err := stmt.Exec(
				row.TrackID, row.Playcount, row.Users, row.Source, row.FetchedAt,
			); err != nil {
				return err
			}
		}
		return nil
	})
}

// MissingPopularity counts playable tracks with a recording MBID and no
// ListenBrainz figure yet.
func MissingPopularity(conn *sql.DB) (int, error) {
	var count int
	err := conn.QueryRow(
		"SELECT count(*) FROM tracks t" +
			" WHERE t." + db.Playable + " AND t.mbz_recording != '' AND NOT EXISTS" +
			" (SELECT 1 FROM track_popularity p WHERE p.track_id = t.id" +
			"  AND p.source = 'listenbrainz')").Scan(&count)
	return count, err
}
