package features

import (
	"database/sql"
	"time"

	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/tags"
)

// TagVersion is the tag table version for an installed tagger model id.
func TagVersion(modelID string) string {
	return "rxavier/spica-tagger/" + modelID
}

func SaveTags(conn *sql.DB, trackID string, values [9]float32, version string) error {
	return store.InsertTag(conn, store.TagRow{
		TrackID: trackID, Version: version, Values: values, TaggedAt: time.Now().Unix(),
	})
}

func TagsForTrack(conn *sql.DB, trackID, version string) (*[9]float32, error) {
	return store.TagForTrack(conn, trackID, version)
}

func TagsByTrack(conn *sql.DB, version string) (map[string][9]float32, error) {
	return store.TagsByTrack(conn, version)
}

func PendingTags(conn *sql.DB, version string) (int, error) {
	return store.PendingTagCount(conn, version)
}

// ScoreRows scores selected tagger input rows, returning one 9-value array per row.
type ScoreRows func(selected [][]float32) ([][9]float32, error)

// EnsureTags tags every feature row that has no current tags, batching rows per
// score call.
func EnsureTags(conn *sql.DB, version string, limit int, log func(string), score ScoreRows) (int, error) {
	if log == nil {
		log = func(string) {}
	}
	rows, err := store.PendingTagRows(conn, version)
	if err != nil {
		return 0, err
	}
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	if len(rows) == 0 {
		return 0, nil
	}
	dims, err := store.Dims(conn, Low)
	if err != nil {
		return 0, err
	}
	vecDims, err := store.Dims(conn, VEC)
	if err != nil {
		return 0, err
	}
	done := 0
	for start := 0; start < len(rows); start += 512 {
		end := start + 512
		if end > len(rows) {
			end = len(rows)
		}
		batch := rows[start:end]
		// Select each row's columns by calling a small selector closure from the
		// caller-provided scorer; to keep this package model-free, we use the
		// tagger's Select via the callback shape below.
		selected, err := selectBatch(conn, batch, dims, vecDims)
		if err != nil {
			return done, err
		}
		values, err := score(selected)
		if err != nil {
			return done, err
		}
		tagRows := make([]store.TagRow, 0, len(batch))
		now := time.Now().Unix()
		for i, row := range batch {
			if i >= len(values) {
				return done, nil
			}
			tagRows = append(tagRows, store.TagRow{
				TrackID: row.TrackID, Version: version, Values: values[i], TaggedAt: now,
			})
		}
		if err := store.InsertTags(conn, tagRows); err != nil {
			return done, err
		}
		done += len(batch)
	}
	log("tagger: tagged " + itoa(done) + " track(s)")
	return done, nil
}

// selectBatch needs the tagger's column mapping, which lives in the model
// package. Rather than duplicating it, callers pre-select via SelectRows; this
// default hook is wired by the worker.
var SelectRows func(lowlevel []float32, dims []string, vectors []float32, vectorDims []string) ([]float32, error)

func selectBatch(conn *sql.DB, batch []store.PendingTagRow, dims, vecDims []string) ([][]float32, error) {
	if SelectRows == nil {
		return nil, &FeatureError{"tagger selection hook is not configured"}
	}
	out := make([][]float32, 0, len(batch))
	for _, row := range batch {
		low, err := decodeF32(row.Lowlevel)
		if err != nil {
			return nil, err
		}
		vecs, err := decodeF32(row.Vectors)
		if err != nil {
			return nil, err
		}
		selected, err := SelectRows(low, dims, vecs, vecDims)
		if err != nil {
			return nil, err
		}
		out = append(out, selected)
	}
	return out, nil
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func IsInstrumental(values *[9]float32) bool {
	if values == nil {
		return false
	}
	slice := values[:]
	return tags.Instrumental(slice)
}
