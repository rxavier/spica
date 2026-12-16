package store

import (
	"database/sql"
	"errors"
	"strings"
	"sync"
)

// FeatureSchema is the analysis.db schema, matching the Python query module.
const FeatureSchema = `
CREATE TABLE IF NOT EXISTS feature_dims (
    kind    TEXT NOT NULL,
    name    TEXT NOT NULL,
    ordinal INTEGER NOT NULL,
    PRIMARY KEY (kind, name)
);
CREATE TABLE IF NOT EXISTS track_features (
    track_id    TEXT PRIMARY KEY,
    audio_md5   TEXT NOT NULL DEFAULT '',
    extractor   TEXT NOT NULL DEFAULT '',
    version     TEXT NOT NULL,
    lowlevel    BLOB NOT NULL,
    vectors     BLOB NOT NULL,
    replay_gain REAL,
    year        INTEGER NOT NULL DEFAULT 0,
    analyzed_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS track_features_md5 ON track_features(audio_md5);
CREATE INDEX IF NOT EXISTS track_features_version ON track_features(version);
CREATE TABLE IF NOT EXISTS track_embeddings (
    track_id   TEXT PRIMARY KEY,
    model      TEXT NOT NULL,
    year       INTEGER NOT NULL DEFAULT 0,
    vector     BLOB NOT NULL,
    updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS track_embeddings_model ON track_embeddings(model);
CREATE TABLE IF NOT EXISTS analysis_skips (
    track_id   TEXT PRIMARY KEY,
    version    TEXT NOT NULL,
    reason     TEXT NOT NULL DEFAULT '',
    skipped_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS analysis_skips_version ON analysis_skips(version);
CREATE TABLE IF NOT EXISTS track_tags (
    track_id        TEXT PRIMARY KEY,
    version         TEXT NOT NULL,
    valence         REAL,
    energy          REAL,
    danceability    REAL,
    instrumentalness REAL,
    acousticness    REAL,
    speechiness     REAL,
    liveness        REAL,
    tempo           REAL,
    loudness        REAL,
    tagged_at       INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS track_tags_version ON track_tags(version);
`

// FeatureColumns is the track_features projection in schema order.
const FeatureColumns = "track_id, audio_md5, extractor, version, lowlevel, vectors," +
	" replay_gain, year, analyzed_at"

// Feature is one track_features row. Lowlevel and Vectors are raw float32 blobs.
type Feature struct {
	TrackID    string
	AudioMD5   string
	Extractor  string
	Version    string
	Lowlevel   []byte
	Vectors    []byte
	ReplayGain *float64
	Year       int
	AnalyzedAt int64
}

// SkipEntry is one analysis_skips row.
type SkipEntry struct {
	TrackID   string
	Version   string
	Reason    string
	SkippedAt int64
}

// FeatureYear is a track id with its stored feature year.
type FeatureYear struct {
	TrackID string
	Year    int
}

// EmbeddingEntry is one track_embeddings write.
type EmbeddingEntry struct {
	TrackID   string
	Model     string
	Year      int
	Vector    []byte
	UpdatedAt int64
}

// EmbeddingRow is one stored embedding, preserving rowid order.
type EmbeddingRow struct {
	RowID   int64
	TrackID string
	Vector  []byte
}

// EmbeddingTodoRow is a feature row waiting for an embedding.
type EmbeddingTodoRow struct {
	TrackID  string
	Lowlevel []byte
	Vectors  []byte
	Year     int
}

// EnsureFeatureSchema creates the analysis.db schema if it is absent.
func EnsureFeatureSchema(conn *sql.DB) error {
	return withTx(conn, func(tx *sql.Tx) error {
		for _, stmt := range strings.Split(FeatureSchema, ";") {
			stmt = strings.TrimSpace(stmt)
			if stmt == "" {
				continue
			}
			if _, err := tx.Exec(stmt); err != nil {
				return err
			}
		}
		// A store from before the vector block has no vectors column; add it empty
		// so old rows stay readable until re-analysis replaces them.
		hasVectors := false
		rows, err := tx.Query("PRAGMA table_info(track_features)")
		if err != nil {
			return err
		}
		for rows.Next() {
			var cid, notnull int
			var name, ctype sql.NullString
			var dflt any
			var pk int
			if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
				rows.Close()
				return err
			}
			if name.String == "vectors" {
				hasVectors = true
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if !hasVectors {
			if _, err := tx.Exec("ALTER TABLE track_features ADD COLUMN vectors BLOB NOT NULL DEFAULT x''"); err != nil {
				return err
			}
		}
		return nil
	})
}

// Dims are memoized per *sql.DB (the file identity is the pool's identity for its
// lifetime), invalidated by SetDims. The lock is held across a cache miss so a
// concurrent SetDims cannot race a stale read into the cache.
var (
	dimsMu    sync.RWMutex
	dimsCache = map[*sql.DB]map[string][]string{}
)

// StoreFile returns the file this connection points at; "" for an in-memory db.
func StoreFile(conn *sql.DB) (string, error) {
	rows, err := conn.Query("PRAGMA database_list")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	if !rows.Next() {
		return "", rows.Err()
	}
	var (
		seq  int
		name string
		file sql.NullString
	)
	if err := rows.Scan(&seq, &name, &file); err != nil {
		return "", err
	}
	return textValue(file), rows.Err()
}

func dimsLookupLocked(conn *sql.DB, kind string) ([]string, bool) {
	byKind, ok := dimsCache[conn]
	if !ok {
		return nil, false
	}
	names, ok := byKind[kind]
	return names, ok
}

// Dims returns the registered dimension names for kind in ordinal order.
func Dims(conn *sql.DB, kind string) ([]string, error) {
	dimsMu.RLock()
	if names, ok := dimsLookupLocked(conn, kind); ok {
		out := append([]string(nil), names...)
		dimsMu.RUnlock()
		return out, nil
	}
	dimsMu.RUnlock()

	dimsMu.Lock()
	defer dimsMu.Unlock()
	if names, ok := dimsLookupLocked(conn, kind); ok {
		return append([]string(nil), names...), nil
	}
	rows, err := conn.Query(
		"SELECT name FROM feature_dims WHERE kind = ? ORDER BY ordinal", kind)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0)
	for rows.Next() {
		var name sql.NullString
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, textValue(name))
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	byKind := dimsCache[conn]
	if byKind == nil {
		byKind = map[string][]string{}
		dimsCache[conn] = byKind
	}
	byKind[kind] = names
	return append([]string(nil), names...), nil
}

// SetDims records dimension names in order, inserting missing rows and
// invalidating the in-process cache for this connection and kind.
func SetDims(conn *sql.DB, kind string, names []string) error {
	err := withTx(conn, func(tx *sql.Tx) error {
		stmt, err := tx.Prepare(
			"INSERT OR IGNORE INTO feature_dims (kind, name, ordinal) VALUES (?,?,?)")
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i, name := range names {
			if _, err := stmt.Exec(kind, name, i); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	dimsMu.Lock()
	if byKind, ok := dimsCache[conn]; ok {
		delete(byKind, kind)
		if len(byKind) == 0 {
			delete(dimsCache, conn)
		}
	}
	dimsMu.Unlock()
	return nil
}

// InsertFeature replaces one track_features row.
func InsertFeature(conn *sql.DB, feature Feature) error {
	_, err := conn.Exec(
		"INSERT OR REPLACE INTO track_features ("+FeatureColumns+")"+
			" VALUES (?,?,?,?,?,?,?,?,?)",
		feature.TrackID, feature.AudioMD5, feature.Extractor, feature.Version,
		feature.Lowlevel, feature.Vectors, nullableFloat(feature.ReplayGain),
		feature.Year, feature.AnalyzedAt)
	return err
}

func scanFeature(scanner interface{ Scan(...any) error }) (*Feature, error) {
	var (
		trackID, audioMD5, extractor, version sql.NullString
		lowlevel, vectors                     []byte
		replayGain                            sql.NullFloat64
		year                                  sql.NullInt64
		analyzedAt                            sql.NullInt64
	)
	if err := scanner.Scan(
		&trackID, &audioMD5, &extractor, &version, &lowlevel, &vectors,
		&replayGain, &year, &analyzedAt,
	); err != nil {
		return nil, err
	}
	return &Feature{
		TrackID:    textValue(trackID),
		AudioMD5:   textValue(audioMD5),
		Extractor:  textValue(extractor),
		Version:    textValue(version),
		Lowlevel:   lowlevel,
		Vectors:    vectors,
		ReplayGain: floatPtr(replayGain),
		Year:       intValue(year),
		AnalyzedAt: analyzedAt.Int64,
	}, nil
}

// FeatureRow reads one track's feature row, or nil when absent.
func FeatureRow(conn *sql.DB, trackID string) (*Feature, error) {
	row := conn.QueryRow(
		"SELECT "+FeatureColumns+" FROM track_features WHERE track_id = ?", trackID)
	feature, err := scanFeature(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return feature, err
}

// RowForMD5 finds the first feature row for an audio md5 and version.
func RowForMD5(conn *sql.DB, md5, version string) (*Feature, error) {
	row := conn.QueryRow(
		"SELECT "+FeatureColumns+" FROM track_features"+
			" WHERE audio_md5 = ? AND version = ? LIMIT 1", md5, version)
	feature, err := scanFeature(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return feature, err
}

// FeatureIDs returns the track ids with features for one version.
func FeatureIDs(conn *sql.DB, version string) (map[string]struct{}, error) {
	rows, err := conn.Query(
		"SELECT track_id FROM track_features WHERE version = ?", version)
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

// SkipIDs returns the track ids with skip entries for one version.
func SkipIDs(conn *sql.DB, version string) (map[string]struct{}, error) {
	rows, err := conn.Query(
		"SELECT track_id FROM analysis_skips WHERE version = ?", version)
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

// InsertSkip records one track that has no usable audio.
func InsertSkip(conn *sql.DB, skip SkipEntry) error {
	_, err := conn.Exec(
		"INSERT OR REPLACE INTO analysis_skips"+
			" (track_id, version, reason, skipped_at) VALUES (?,?,?,?)",
		skip.TrackID, skip.Version, skip.Reason, skip.SkippedAt)
	return err
}

// FeatureRows returns every feature row for one version.
func FeatureRows(conn *sql.DB, version string) ([]Feature, error) {
	rows, err := conn.Query(
		"SELECT "+FeatureColumns+" FROM track_features WHERE version = ?", version)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Feature, 0)
	for rows.Next() {
		feature, err := scanFeature(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *feature)
	}
	return out, rows.Err()
}

// FeatureYears returns track id/year pairs for one feature version.
func FeatureYears(conn *sql.DB, version string) ([]FeatureYear, error) {
	rows, err := conn.Query(
		"SELECT track_id, year FROM track_features WHERE version = ?", version)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]FeatureYear, 0)
	for rows.Next() {
		var id sql.NullString
		var year sql.NullInt64
		if err := rows.Scan(&id, &year); err != nil {
			return nil, err
		}
		out = append(out, FeatureYear{TrackID: textValue(id), Year: intValue(year)})
	}
	return out, rows.Err()
}

// SetYears updates stored feature years in one transaction.
func SetYears(conn *sql.DB, updates []FeatureYear) error {
	if len(updates) == 0 {
		return nil
	}
	return withTx(conn, func(tx *sql.Tx) error {
		stmt, err := tx.Prepare("UPDATE track_features SET year = ? WHERE track_id = ?")
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, update := range updates {
			if _, err := stmt.Exec(update.Year, update.TrackID); err != nil {
				return err
			}
		}
		return nil
	})
}

// InsertEmbedding replaces one track_embeddings row.
func InsertEmbedding(conn *sql.DB, embedding EmbeddingEntry) error {
	_, err := conn.Exec(
		"INSERT OR REPLACE INTO track_embeddings"+
			" (track_id, model, year, vector, updated_at) VALUES (?,?,?,?,?)",
		embedding.TrackID, embedding.Model, embedding.Year, embedding.Vector,
		embedding.UpdatedAt)
	return err
}

// ReplayGains returns every feature row's replay gain, preserving NULL as nil.
func ReplayGains(conn *sql.DB) (map[string]*float64, error) {
	rows, err := conn.Query("SELECT track_id, replay_gain FROM track_features")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*float64{}
	for rows.Next() {
		var id sql.NullString
		var gain sql.NullFloat64
		if err := rows.Scan(&id, &gain); err != nil {
			return nil, err
		}
		out[textValue(id)] = floatPtr(gain)
	}
	return out, rows.Err()
}

// EmbeddingRows returns embeddings for one model in rowid order.
func EmbeddingRows(conn *sql.DB, model string) ([]EmbeddingRow, error) {
	rows, err := conn.Query(
		"SELECT rowid, track_id, vector FROM track_embeddings"+
			" WHERE model = ? ORDER BY rowid", model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]EmbeddingRow, 0)
	for rows.Next() {
		var row EmbeddingRow
		var id sql.NullString
		if err := rows.Scan(&row.RowID, &id, &row.Vector); err != nil {
			return nil, err
		}
		row.TrackID = textValue(id)
		out = append(out, row)
	}
	return out, rows.Err()
}

// EmbeddingIDs returns the track ids with an embedding for one model.
func EmbeddingIDs(conn *sql.DB, model string) (map[string]struct{}, error) {
	rows, err := conn.Query(
		"SELECT track_id FROM track_embeddings WHERE model = ?", model)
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

// CountEmbeddingTodo counts feature rows still needing an embedding (no blobs).
func CountEmbeddingTodo(conn *sql.DB, model, version string) (int, error) {
	var count int
	err := conn.QueryRow(
		"SELECT count(*) FROM track_features f"+
			" LEFT JOIN track_embeddings e ON e.track_id = f.track_id"+
			"   AND e.model = ? AND e.year = f.year"+
			" WHERE f.version = ? AND e.track_id IS NULL", model, version).Scan(&count)
	return count, err
}

// EmbeddingTodo returns feature rows with no current embedding: missing, old
// model or old year.
func EmbeddingTodo(conn *sql.DB, model, version string) ([]EmbeddingTodoRow, error) {
	rows, err := conn.Query(
		"SELECT f.track_id, f.lowlevel, f.vectors, f.year"+
			" FROM track_features f"+
			" LEFT JOIN track_embeddings e ON e.track_id = f.track_id"+
			"   AND e.model = ? AND e.year = f.year"+
			" WHERE f.version = ? AND e.track_id IS NULL", model, version)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]EmbeddingTodoRow, 0)
	for rows.Next() {
		var (
			id                sql.NullString
			lowlevel, vectors []byte
			year              sql.NullInt64
		)
		if err := rows.Scan(&id, &lowlevel, &vectors, &year); err != nil {
			return nil, err
		}
		out = append(out, EmbeddingTodoRow{
			TrackID:  textValue(id),
			Lowlevel: lowlevel,
			Vectors:  vectors,
			Year:     intValue(year),
		})
	}
	return out, rows.Err()
}

// StoredIDs returns every track id with an analysis row across all versions and
// skip entries.
func StoredIDs(conn *sql.DB) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	for _, table := range []string{
		"track_features", "track_embeddings", "track_tags", "analysis_skips",
	} {
		rows, err := conn.Query("SELECT DISTINCT track_id FROM " + table)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id sql.NullString
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			out[textValue(id)] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// DeleteTracks deletes every analysis row for a batch of tracks in one
// transaction, returning how many ids were processed.
func DeleteTracks(conn *sql.DB, trackIDs []string) (int, error) {
	if len(trackIDs) == 0 {
		return 0, nil
	}
	err := withTx(conn, func(tx *sql.Tx) error {
		for _, table := range []string{
			"track_features", "track_embeddings", "track_tags", "analysis_skips",
		} {
			stmt, err := tx.Prepare("DELETE FROM " + table + " WHERE track_id = ?")
			if err != nil {
				return err
			}
			for _, id := range trackIDs {
				if _, err := stmt.Exec(id); err != nil {
					stmt.Close()
					return err
				}
			}
			stmt.Close()
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return len(trackIDs), nil
}
