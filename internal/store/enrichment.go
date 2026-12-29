package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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

// Artist popularity denominators: the artist's top recording listen count
// (requires a ListenBrainz token) or the artist's total listen count
// (anonymous).
const (
	ArtistDenominatorPeak  = "peak"
	ArtistDenominatorTotal = "total"

	// PopularityRefreshMeta asks the worker to queue a popularity job when the
	// mode changes while a job is already running.
	PopularityRefreshMeta = "popularity_refresh_requested"
)

// ArtistPopularityEntry is one artist_popularity write. Playcount is the
// denominator listen count for Denominator; zero is a checked miss.
type ArtistPopularityEntry struct {
	Artist      string
	MBID        string
	Denominator string
	Playcount   int
	Source      string
	FetchedAt   int64
}

// ArtistDenominator is one artist's stored popularity denominator.
type ArtistDenominator struct {
	Artist      string
	Playcount   int
	Denominator string
}

func normalizeArtistDenominator(value string) string {
	if value == ArtistDenominatorPeak {
		return ArtistDenominatorPeak
	}
	return ArtistDenominatorTotal
}

func validateArtistDenominator(value string) (string, error) {
	switch value {
	case "", ArtistDenominatorTotal:
		return ArtistDenominatorTotal, nil
	case ArtistDenominatorPeak:
		return ArtistDenominatorPeak, nil
	}
	return "", fmt.Errorf("unknown artist popularity denominator %q", value)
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
			// The artist's popularity denominator, keyed by the same record-artist
			// name the popularity profiles group by. denominator says whether
			// playcount is the artist's top recording (peak) or total listens
			// (total). A zero count is a checked miss and falls back to the
			// owned-track percentile.
			`CREATE TABLE IF NOT EXISTS artist_popularity (
    artist TEXT PRIMARY KEY,
    mbid TEXT NOT NULL DEFAULT '',
    playcount INTEGER NOT NULL DEFAULT 0,
    denominator TEXT NOT NULL DEFAULT 'total',
    source TEXT NOT NULL DEFAULT 'listenbrainz',
    fetched_at INTEGER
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

// RememberMBID caches a MusicBrainz artist id for a name. A new id invalidates
// a stored popularity miss (or peak from a different id) so the next popularity
// pass asks ListenBrainz again.
func RememberMBID(conn *sql.DB, name, mbid, source string, fetchedAt int64) error {
	return withTx(conn, func(tx *sql.Tx) error {
		_, err := tx.Exec(
			"INSERT INTO artist_mbids (name, mbid, source, fetched_at) VALUES (?,?,?,?)"+
				" ON CONFLICT(name) DO UPDATE SET mbid=excluded.mbid, source=excluded.source,"+
				" fetched_at=excluded.fetched_at",
			name, mbid, source, fetchedAt)
		if err != nil {
			return err
		}
		if mbid == "" {
			return nil
		}
		_, err = tx.Exec(
			"DELETE FROM artist_popularity WHERE artist = ? AND source = 'listenbrainz' AND mbid != ?",
			name, mbid)
		return err
	})
}

// MBGenreRows returns every cached artist genre payload.
func MBGenreRows(conn *sql.DB) ([]MBGenreRow, error) {
	return txValue(conn, MBGenreRowsTx)
}

// RememberMBGenres caches an artist's MusicBrainz genre answer.
func RememberMBGenres(conn *sql.DB, artistKey, mbid, genres string, fetchedAt int64) error {
	_, err := conn.Exec(
		"INSERT OR REPLACE INTO mb_artist_genres (artist_key, mbid, genres, fetched_at)"+
			" VALUES (?,?,?,?)",
		artistKey, mbid, genres, fetchedAt)
	return err
}

func parseReleaseGenres(releaseID, raw string) ([]map[string]any, error) {
	text := strings.TrimSpace(raw)
	if text == "" || text == "null" || text[0] != '[' {
		return nil, fmt.Errorf("mb_release_genres %s: expected a JSON array", releaseID)
	}
	entries := []map[string]any{}
	if err := json.Unmarshal([]byte(text), &entries); err != nil {
		return nil, fmt.Errorf("mb_release_genres %s: %w", releaseID, err)
	}
	if entries == nil {
		entries = []map[string]any{}
	}
	return entries, nil
}

// CachedReleaseGenres returns a cached release group's genre entries, or nil
// when the release has not been looked up. An empty answer is a non-nil empty
// slice, distinct from a cache miss. A corrupt cache row is an error, never a
// silent empty answer.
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
	return parseReleaseGenres(releaseID, textValue(raw))
}

// ReleaseGenresByID returns every cached release answer in one read. A corrupt
// row fails the read with its release id instead of looking like an empty set.
func ReleaseGenresByID(conn *sql.DB) (map[string][]map[string]any, error) {
	type row struct {
		id  sql.NullString
		raw sql.NullString
	}
	found, err := queryRows(conn, "SELECT release_id, genres FROM mb_release_genres",
		func(rows *sql.Rows) (row, error) {
			var r row
			if err := rows.Scan(&r.id, &r.raw); err != nil {
				return row{}, err
			}
			return r, nil
		})
	if err != nil {
		return nil, err
	}
	out := map[string][]map[string]any{}
	for _, r := range found {
		releaseID := textValue(r.id)
		entries, err := parseReleaseGenres(releaseID, textValue(r.raw))
		if err != nil {
			return nil, err
		}
		out[releaseID] = entries
	}
	return out, nil
}

// RememberReleaseGenres caches a release group's genre answer.
func RememberReleaseGenres(conn *sql.DB, releaseID, genres string, fetchedAt int64) error {
	return withTx(conn, func(tx *sql.Tx) error {
		return RememberReleaseGenresTx(tx, releaseID, genres, fetchedAt)
	})
}

// FreshReleaseGenreIDs returns releases looked up at or after cutoff.
func FreshReleaseGenreIDs(conn *sql.DB, cutoff int64) (map[string]struct{}, error) {
	ids, err := queryStrings(conn,
		"SELECT release_id FROM mb_release_genres WHERE fetched_at >= ?", cutoff)
	if err != nil {
		return nil, err
	}
	return stringSet(ids), nil
}

// FreshMBGenreKeys returns artist keys looked up at or after cutoff.
func FreshMBGenreKeys(conn *sql.DB, cutoff int64) (map[string]struct{}, error) {
	keys, err := queryStrings(conn,
		"SELECT artist_key FROM mb_artist_genres WHERE fetched_at >= ?", cutoff)
	if err != nil {
		return nil, err
	}
	return stringSet(keys), nil
}

// RememberYear caches one release/recording year lookup.
func RememberYear(conn *sql.DB, key, mbid string, year int, fetchedAt int64) error {
	return withTx(conn, func(tx *sql.Tx) error {
		return RememberYearTx(tx, key, mbid, year, fetchedAt)
	})
}

// FreshYearKeys returns lookup keys checked at or after cutoff.
func FreshYearKeys(conn *sql.DB, cutoff int64) (map[string]struct{}, error) {
	keys, err := queryStrings(conn,
		"SELECT key FROM year_lookups WHERE fetched_at >= ?", cutoff)
	if err != nil {
		return nil, err
	}
	return stringSet(keys), nil
}

// Popularity returns every stored popularity row.
func Popularity(conn *sql.DB) ([]PopularityRow, error) {
	return queryRows(conn,
		"SELECT track_id, playcount, source FROM track_popularity",
		func(rows *sql.Rows) (PopularityRow, error) {
			var (
				id        sql.NullString
				playcount sql.NullInt64
				source    sql.NullString
			)
			if err := rows.Scan(&id, &playcount, &source); err != nil {
				return PopularityRow{}, err
			}
			return PopularityRow{
				TrackID:   textValue(id),
				Playcount: intValue(playcount),
				Source:    textValue(source),
			}, nil
		})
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

// ArtistPopularity returns the stored ListenBrainz denominator by artist name
// for one mode only; rows from the other mode are never returned.
func ArtistPopularity(conn *sql.DB, desired string) (map[string]ArtistDenominator, error) {
	rows, err := queryRows(conn,
		"SELECT artist, playcount, denominator FROM artist_popularity"+
			" WHERE source = 'listenbrainz' AND denominator = ?",
		func(rows *sql.Rows) (ArtistDenominator, error) {
			var artist, denominator sql.NullString
			var playcount sql.NullInt64
			if err := rows.Scan(&artist, &playcount, &denominator); err != nil {
				return ArtistDenominator{}, err
			}
			return ArtistDenominator{
				Artist: textValue(artist), Playcount: intValue(playcount),
				Denominator: textValue(denominator),
			}, nil
		}, normalizeArtistDenominator(desired))
	if err != nil {
		return nil, err
	}
	out := make(map[string]ArtistDenominator, len(rows))
	for _, row := range rows {
		out[row.Artist] = row
	}
	return out, nil
}

// ReplaceArtistPopularity writes artist denominator rows in one transaction.
func ReplaceArtistPopularity(conn *sql.DB, rows []ArtistPopularityEntry) error {
	if len(rows) == 0 {
		return nil
	}
	return withTx(conn, func(tx *sql.Tx) error {
		stmt, err := tx.Prepare(
			"INSERT OR REPLACE INTO artist_popularity" +
				" (artist, mbid, playcount, denominator, source, fetched_at) VALUES (?,?,?,?,?,?)")
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, row := range rows {
			denominator, err := validateArtistDenominator(row.Denominator)
			if err != nil {
				return err
			}
			if _, err := stmt.Exec(
				row.Artist, row.MBID, row.Playcount,
				denominator, row.Source, row.FetchedAt,
			); err != nil {
				return err
			}
		}
		return nil
	})
}

// ResetArtistPopularity drops rows from the other denominator mode and marks a
// refresh request so the popularity job reruns with the new mode.
func ResetArtistPopularity(conn *sql.DB, desired string) error {
	desired = normalizeArtistDenominator(desired)
	return withTx(conn, func(tx *sql.Tx) error {
		if _, err := tx.Exec(
			"DELETE FROM artist_popularity WHERE source = 'listenbrainz' AND denominator != ?",
			desired); err != nil {
			return err
		}
		return SetMetaTx(tx, PopularityRefreshMeta, "1")
	})
}

// MissingPopularity counts playable tracks with a recording MBID and no
// ListenBrainz figure yet, plus artists with ListenBrainz tracks but no
// denominator matching desired (nor a checked miss) yet.
func MissingPopularity(conn *sql.DB, desired string) (int, error) {
	var tracks, artists int
	err := conn.QueryRow(
		"SELECT count(*) FROM tracks t" +
			" WHERE t." + db.Playable + " AND t.mbz_recording != '' AND NOT EXISTS" +
			" (SELECT 1 FROM track_popularity p WHERE p.track_id = t.id" +
			"  AND p.source = 'listenbrainz')").Scan(&tracks)
	if err != nil {
		return 0, err
	}
	from, args := missingArtistPopularityFrom(desired)
	err = conn.QueryRow(
		"SELECT COUNT(DISTINCT "+db.ArtistExpr("t")+")"+from, args...).Scan(&artists)
	return tracks + artists, err
}

// ArtistPopularityNeed is an artist that has ListenBrainz track figures but no
// stored denominator yet.
type ArtistPopularityNeed struct {
	Artist   string
	ArtistID string
	MBID     string
}

func missingArtistPopularityFrom(desired string) (string, []any) {
	artist := db.ArtistExpr("t")
	desired = normalizeArtistDenominator(desired)
	return fmt.Sprintf(` FROM tracks t
		LEFT JOIN artist_mbids a ON a.name = %s
		WHERE t.%s
		  AND %s != ''
		  AND EXISTS (SELECT 1 FROM track_popularity p
		              WHERE p.track_id = t.id AND p.source = 'listenbrainz')
		  AND NOT EXISTS (SELECT 1 FROM artist_popularity ap
		                  WHERE ap.artist = %s AND ap.source = 'listenbrainz'
		                    AND ap.denominator = ?)`,
		artist, db.Playable, artist, artist), []any{desired}
}

// ArtistsMissingPopularity returns artists with ListenBrainz track figures and
// no stored denominator matching desired yet, with their best available
// MusicBrainz id or Subsonic artist id.
func ArtistsMissingPopularity(conn *sql.DB, desired string) ([]ArtistPopularityNeed, error) {
	artist := db.ArtistExpr("t")
	from, args := missingArtistPopularityFrom(desired)
	return queryRows(conn,
		"SELECT "+artist+fmt.Sprintf(` AS artist,
			MIN(COALESCE(NULLIF(t.album_artist_id, ''), t.artist_id)) AS artist_id,
			COALESCE(MAX(a.mbid), '') AS mbid`)+
			from+" GROUP BY 1 ORDER BY 1",
		func(rows *sql.Rows) (ArtistPopularityNeed, error) {
			var artistName, artistID, mbid sql.NullString
			if err := rows.Scan(&artistName, &artistID, &mbid); err != nil {
				return ArtistPopularityNeed{}, err
			}
			return ArtistPopularityNeed{
				Artist:   textValue(artistName),
				ArtistID: textValue(artistID),
				MBID:     textValue(mbid),
			}, nil
		}, args...)
}
