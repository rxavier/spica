package store

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"

	"github.com/rxavier/spica/internal/model"
)

// TrackColumns is the full track projection, in the order replace_tracks writes.
// mbz_year is deliberately absent: it is knowledge about the recording, preserved
// across a rebuild rather than projected from the API.
const TrackColumns = "id,uri,title,artist,album,album_id,track_no,year,genre,duration,fetched_at,mbz_album,mbz_recording,artist_id,album_artist,album_artist_id,album_artist_key,replaygain_gain,replaygain_peak,suffix"

// GenreLabel is one (track, canonical label, source) row.
type GenreLabel struct {
	TrackID string
	Label   string
	Source  string
}

// AlbumArtEntry is one album's Subsonic cover id.
type AlbumArtEntry struct {
	AlbumID string
	CoverID string
}

// RawGenre is one raw genre spelling reported by the library.
type RawGenre struct {
	TrackID string
	Raw     string
}

// Paths already migrated in this process: connect opens often enough that the
// PRAGMA scans are pure overhead after the first one.
var (
	indexReadyMu sync.Mutex
	indexReady   = map[string]bool{}
)

func resolveStorePath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return abs
}

// EnsureIndexSchema creates or migrates index.db's schema.
func EnsureIndexSchema(conn *sql.DB, dbPath string) error {
	key := ""
	if dbPath != "" {
		key = resolveStorePath(dbPath)
		indexReadyMu.Lock()
		defer indexReadyMu.Unlock()
		if indexReady[key] {
			return nil
		}
	}
	if err := migrateIndexSchema(conn); err != nil {
		return err
	}
	if key != "" {
		indexReady[key] = true
	}
	return nil
}

func indexTableColumns(tx *sql.Tx) (map[string]bool, error) {
	rows, err := tx.Query("PRAGMA table_info(tracks)")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns := map[string]bool{}
	for rows.Next() {
		var (
			cid     int
			name    string
			typ     string
			notnull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		columns[name] = true
	}
	return columns, rows.Err()
}

func migrateIndexSchema(conn *sql.DB) error {
	return withTx(conn, func(tx *sql.Tx) error {
		// Indexes built before the API rewrite stored a filesystem path. The track
		// index is a rebuildable projection, so an old shape is dropped rather than
		// migrated: POST /rebuild repopulates it from the API.
		have, err := indexTableColumns(tx)
		if err != nil {
			return err
		}
		if len(have) > 0 && !have["uri"] {
			for _, stmt := range []string{
				"DROP TABLE tracks",
				"DROP TABLE IF EXISTS track_genres",
				"DROP TABLE IF EXISTS track_raw_genres",
			} {
				if _, err := tx.Exec(stmt); err != nil {
					return err
				}
			}
			have = map[string]bool{}
		}
		if _, err := tx.Exec(`
			CREATE TABLE IF NOT EXISTS tracks (
			    id TEXT PRIMARY KEY,
			    uri TEXT NOT NULL,
			    title TEXT,
			    artist TEXT,
			    album TEXT,
			    album_id TEXT,
			    track_no INTEGER DEFAULT 0,
			    year INTEGER DEFAULT 0,
			    genre TEXT DEFAULT '',
			    duration INTEGER DEFAULT 0,
			    fetched_at INTEGER,
			    mbz_album TEXT DEFAULT '',
			    mbz_recording TEXT DEFAULT '',
			    mbz_year INTEGER DEFAULT 0,
			    artist_id TEXT DEFAULT '',
			    album_artist TEXT DEFAULT '',
			    album_artist_id TEXT DEFAULT '',
			    album_artist_key TEXT DEFAULT '',
			    replaygain_gain REAL,
			    replaygain_peak REAL,
			    suffix TEXT DEFAULT ''
			)`); err != nil {
			return err
		}
		// `artist_id` is Navidrome's own handle for the artist, which is what turns a
		// name into a MusicBrainz id without guessing. Older indexes get the column
		// rather than a rebuild, so manual labels and cached provider answers survive.
		columns, err := indexTableColumns(tx)
		if err != nil {
			return err
		}
		alter := []struct {
			name string
			ddl  string
		}{
			{"artist_id", "ALTER TABLE tracks ADD COLUMN artist_id TEXT DEFAULT ''"},
			{"album_artist", "ALTER TABLE tracks ADD COLUMN album_artist TEXT DEFAULT ''"},
			{"album_artist_id", "ALTER TABLE tracks ADD COLUMN album_artist_id TEXT DEFAULT ''"},
			{"album_artist_key", "ALTER TABLE tracks ADD COLUMN album_artist_key TEXT DEFAULT ''"},
			{"replaygain_gain", "ALTER TABLE tracks ADD COLUMN replaygain_gain REAL"},
			{"replaygain_peak", "ALTER TABLE tracks ADD COLUMN replaygain_peak REAL"},
			{"mbz_year", "ALTER TABLE tracks ADD COLUMN mbz_year INTEGER DEFAULT 0"},
			{"suffix", "ALTER TABLE tracks ADD COLUMN suffix TEXT DEFAULT ''"},
		}
		for _, col := range alter {
			if !columns[col.name] {
				if _, err := tx.Exec(col.ddl); err != nil {
					return err
				}
			}
		}
		for _, stmt := range []string{
			"CREATE INDEX IF NOT EXISTS tracks_genre ON tracks(genre)",
			"CREATE INDEX IF NOT EXISTS tracks_year ON tracks(year)",
			"CREATE INDEX IF NOT EXISTS tracks_artist ON tracks(artist)",
			"CREATE INDEX IF NOT EXISTS tracks_album_artist ON tracks(album_artist)",
			"CREATE INDEX IF NOT EXISTS tracks_album_artist_key ON tracks(album_artist_key)",
			"CREATE INDEX IF NOT EXISTS tracks_album_id ON tracks(album_id)",
			// Canonical genre labels, one row per (track, label). `source` records
			// where the label came from: tag, album/artist inheritance, or a provider.
			`CREATE TABLE IF NOT EXISTS track_genres (
			    track_id TEXT NOT NULL,
			    label    TEXT NOT NULL,
			    source   TEXT NOT NULL DEFAULT 'tag',
			    PRIMARY KEY (track_id, label)
			)`,
			"CREATE INDEX IF NOT EXISTS track_genres_label ON track_genres(label)",
			// Raw labels as the library spells them, kept for the merge audit and UI.
			`CREATE TABLE IF NOT EXISTS track_raw_genres (
			    track_id TEXT NOT NULL,
			    raw      TEXT NOT NULL,
			    PRIMARY KEY (track_id, raw)
			)`,
			// How well known a track is, from ListenBrainz; source is stored so a
			// different provider cannot silently mix its scale into the ranks.
			`CREATE TABLE IF NOT EXISTS track_popularity (
			    track_id   TEXT PRIMARY KEY,
			    playcount  INTEGER DEFAULT 0,
			    users      INTEGER DEFAULT 0,
			    source     TEXT NOT NULL,
			    fetched_at INTEGER
			)`,
			// A label the operator removed by hand, which a rebuild must not put back.
			`CREATE TABLE IF NOT EXISTS track_genre_veto (
			    track_id TEXT NOT NULL,
			    label    TEXT NOT NULL,
			    PRIMARY KEY (track_id, label)
			)`,
			// MusicBrainz genres are per artist, cached per artist rather than copied.
			`CREATE TABLE IF NOT EXISTS mb_artist_genres (
			    artist_key TEXT PRIMARY KEY,
			    mbid       TEXT,
			    genres     TEXT,
			    fetched_at INTEGER
			)`,
			// Subsonic serves art under its own cover id, not the album id.
			`CREATE TABLE IF NOT EXISTS album_art (
			    album_id TEXT PRIMARY KEY,
			    cover_id TEXT NOT NULL
			)`,
			// What the last rebuild saw: scan mark and content digest.
			`CREATE TABLE IF NOT EXISTS index_meta (
			    key   TEXT PRIMARY KEY,
			    value TEXT NOT NULL
			)`,
		} {
			if _, err := tx.Exec(stmt); err != nil {
				return err
			}
		}
		return nil
	})
}

// ReplaceTracks replaces the whole tracks projection, preserving fetched
// MusicBrainz years for ids that survive the rebuild.
func ReplaceTracks(conn *sql.DB, rows []model.Track) error {
	return withTx(conn, func(tx *sql.Tx) error {
		// The MusicBrainz year is knowledge about the recording, fetched a request at
		// a time; a projection of the library must not throw it away.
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
			if _, err := insert.Exec(
				row.ID, row.URI, row.Title, row.Artist, row.Album, row.AlbumID,
				row.TrackNo, row.Year, row.Genre, row.Duration, row.FetchedAt,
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
	})
}

// ReplaceFileLabels recomputes file-derived labels, keeping provider labels and
// manual vetoes.
func ReplaceFileLabels(conn *sql.DB, labels []GenreLabel) error {
	return withTx(conn, func(tx *sql.Tx) error {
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
	})
}

// ReplaceAlbumArt replaces the album cover-id projection.
func ReplaceAlbumArt(conn *sql.DB, rows []AlbumArtEntry) error {
	return withTx(conn, func(tx *sql.Tx) error {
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
	})
}

// ReplaceRawGenres replaces the raw genre spellings projection.
func ReplaceRawGenres(conn *sql.DB, rows []RawGenre) error {
	return withTx(conn, func(tx *sql.Tx) error {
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
	})
}

// DeleteOrphanTrackRows drops track-keyed rows whose track is no longer in the
// rebuilt library, returning the deleted count per table.
func DeleteOrphanTrackRows(conn *sql.DB) (map[string]int, error) {
	counts := map[string]int{}
	err := withTx(conn, func(tx *sql.Tx) error {
		for _, table := range []string{
			"track_genres", "track_raw_genres", "track_popularity", "track_genre_veto",
		} {
			res, err := tx.Exec(fmt.Sprintf(
				"DELETE FROM %s WHERE track_id NOT IN (SELECT id FROM tracks)", table))
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n < 0 {
				n = 0
			}
			counts[table] = int(n)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return counts, nil
}

// Meta reads one index_meta fact, returning def when absent.
func Meta(conn *sql.DB, key, def string) (string, error) {
	var value string
	err := conn.QueryRow("SELECT value FROM index_meta WHERE key = ?", key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return def, nil
	}
	if err != nil {
		return "", err
	}
	return value, nil
}

// SetMeta writes one index_meta fact. The caller owns any surrounding transaction
// it needs across several facts.
func SetMeta(conn *sql.DB, key, value string) error {
	_, err := conn.Exec(
		"INSERT INTO index_meta (key, value) VALUES (?, ?)"+
			" ON CONFLICT(key) DO UPDATE SET value = excluded.value",
		key, value)
	return err
}
