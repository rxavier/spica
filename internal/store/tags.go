package store

import (
	"database/sql"
	"errors"
	"math"
	"strings"

	"github.com/rxavier/spica/internal/tags"
)

// Targets is the fixed tagger output order, matching track_tags columns.
var Targets = func() [tags.TargetCount]string {
	var out [tags.TargetCount]string
	if copy(out[:], tags.Targets) != len(out) {
		panic("store: tag target list does not match target count")
	}
	return out
}()

// TargetCount is the number of tagger targets.
const TargetCount = tags.TargetCount

// TagColumns is the SQL column list for Targets.
var TagColumns = strings.Join(Targets[:], ", ")

// TagRow is one track_tags row.
type TagRow struct {
	TrackID  string
	Version  string
	Values   [tags.TargetCount]float32
	TaggedAt int64
}

// PendingTagRow is a feature row with no tags for the current tagger version.
type PendingTagRow struct {
	TrackID  string
	Lowlevel []byte
	Vectors  []byte
}

func tagInsertArgs(row TagRow) []any {
	args := make([]any, 0, len(row.Values)+3)
	args = append(args, row.TrackID, row.Version)
	for _, v := range row.Values {
		args = append(args, float64(v))
	}
	args = append(args, row.TaggedAt)
	return args
}

var tagInsertSQL = "INSERT OR REPLACE INTO track_tags" +
	" (track_id, version, " + TagColumns + ", tagged_at)" +
	" VALUES (" + strings.TrimSuffix(strings.Repeat("?,", TargetCount+3), ",") + ")"

func scanTagValues(scanner interface{ Scan(...any) error }, prefix ...any) ([tags.TargetCount]float32, error) {
	var raw [tags.TargetCount]sql.NullFloat64
	dest := make([]any, 0, len(prefix)+len(raw))
	dest = append(dest, prefix...)
	for i := range raw {
		dest = append(dest, &raw[i])
	}
	var out [tags.TargetCount]float32
	if err := scanner.Scan(dest...); err != nil {
		return out, err
	}
	for i, v := range raw {
		// SQLite REAL columns are nullable; NULL becomes NaN like numpy's float32
		// conversion of None.
		if v.Valid {
			out[i] = float32(v.Float64)
		} else {
			out[i] = float32(math.NaN())
		}
	}
	return out, nil
}

// InsertTag replaces one track_tags row.
func InsertTag(conn *sql.DB, row TagRow) error {
	_, err := conn.Exec(tagInsertSQL, tagInsertArgs(row)...)
	return err
}

// InsertTags replaces many track_tags rows in one transaction.
func InsertTags(conn *sql.DB, rows []TagRow) error {
	if len(rows) == 0 {
		return nil
	}
	return withTx(conn, func(tx *sql.Tx) error {
		stmt, err := tx.Prepare(tagInsertSQL)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, row := range rows {
			if _, err := stmt.Exec(tagInsertArgs(row)...); err != nil {
				return err
			}
		}
		return nil
	})
}

// TagForTrack returns a track's stored tags for one version, or nil when absent.
func TagForTrack(conn *sql.DB, trackID, version string) (*[tags.TargetCount]float32, error) {
	row := conn.QueryRow(
		"SELECT "+TagColumns+" FROM track_tags WHERE track_id = ? AND version = ?",
		trackID, version)
	values, err := scanTagValues(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &values, nil
}

// TagsByTrack returns all stored tags for one version keyed by track id.
func TagsByTrack(conn *sql.DB, version string) (map[string][tags.TargetCount]float32, error) {
	type row struct {
		id     string
		values [tags.TargetCount]float32
	}
	found, err := queryRows(conn,
		"SELECT track_id, "+TagColumns+" FROM track_tags WHERE version = ?",
		func(rows *sql.Rows) (row, error) {
			var id sql.NullString
			values, err := scanTagValues(rows, &id)
			if err != nil {
				return row{}, err
			}
			return row{id: textValue(id), values: values}, nil
		}, version)
	if err != nil {
		return nil, err
	}
	out := map[string][tags.TargetCount]float32{}
	for _, r := range found {
		out[r.id] = r.values
	}
	return out, nil
}

// PendingTagRows returns feature rows that have no tags for the version. A
// positive limit is applied in SQL so callers do not load the whole backlog.
func PendingTagRows(conn *sql.DB, version string, limit ...int) ([]PendingTagRow, error) {
	query := "SELECT f.track_id, f.lowlevel, f.vectors FROM track_features f" +
		" LEFT JOIN track_tags t ON t.track_id = f.track_id AND t.version = ?" +
		" WHERE t.track_id IS NULL AND length(f.vectors) > 0 ORDER BY f.track_id"
	args := []any{version}
	if len(limit) > 0 && limit[0] > 0 {
		query += " LIMIT ?"
		args = append(args, limit[0])
	}
	return queryRows(conn, query,
		func(rows *sql.Rows) (PendingTagRow, error) {
			var id sql.NullString
			var row PendingTagRow
			if err := rows.Scan(&id, &row.Lowlevel, &row.Vectors); err != nil {
				return PendingTagRow{}, err
			}
			row.TrackID = textValue(id)
			return row, nil
		}, args...)
}

// PendingTagCount counts feature rows with no tags for the version.
func PendingTagCount(conn *sql.DB, version string) (int, error) {
	var count int
	err := conn.QueryRow(
		"SELECT count(*) FROM track_features f"+
			" LEFT JOIN track_tags t ON t.track_id = f.track_id AND t.version = ?"+
			" WHERE t.track_id IS NULL AND length(f.vectors) > 0", version).Scan(&count)
	return count, err
}
