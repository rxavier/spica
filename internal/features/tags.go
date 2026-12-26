package features

import (
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/tags"
)

// TagVersion is the tag table version for an installed tagger model id.
func TagVersion(modelID string) string {
	return "rxavier/spica-tagger/" + modelID
}

func SaveTags(conn *sql.DB, trackID string, values [tags.TargetCount]float32, version string) error {
	return store.InsertTag(conn, store.TagRow{
		TrackID: trackID, Version: version, Values: values, TaggedAt: time.Now().Unix(),
	})
}

func TagsByTrack(conn *sql.DB, version string) (map[string][tags.TargetCount]float32, error) {
	return store.TagsByTrack(conn, version)
}

const currentTagsTTL = time.Minute

var currentTagsCache struct {
	sync.Mutex
	loaded bool
	key    string
	at     time.Time
	data   map[string][]float32
}

func featureStoreStamp() string {
	path := StorePath()
	info, err := os.Stat(path)
	if err != nil {
		return path + "|missing"
	}
	stamp := path + "|" + strconv.FormatInt(info.ModTime().UnixNano(), 10) + ":" + strconv.FormatInt(info.Size(), 10)
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		stamp += ":" + strconv.FormatUint(st.Ino, 10) + ":" +
			strconv.FormatInt(st.Ctim.Sec, 10) + ":" + strconv.FormatInt(st.Ctim.Nsec, 10)
	}
	return stamp
}

// CurrentTags returns every track's tag vector for the installed tagger model
// id. Errors are discarded; callers that need them should use CurrentTagsE.
func CurrentTags(modelID string) map[string][]float32 {
	data, _ := CurrentTagsE(modelID)
	return data
}

// CurrentTagsE returns every track's tag vector for the installed tagger model
// id. The result is cached for a minute and keyed by the feature-store file
// stamp and model id. The map and its slices are shared; callers must treat
// them as read-only.
func CurrentTagsE(modelID string) (map[string][]float32, error) {
	if modelID == "" {
		return nil, nil
	}
	key := featureStoreStamp() + "|" + modelID
	now := time.Now()
	currentTagsCache.Lock()
	if currentTagsCache.loaded && currentTagsCache.key == key && now.Sub(currentTagsCache.at) <= currentTagsTTL {
		data := currentTagsCache.data
		currentTagsCache.Unlock()
		return data, nil
	}
	currentTagsCache.Unlock()

	conn, err := Connect("", false, true)
	if err != nil {
		return nil, err
	}
	if conn == nil {
		return nil, nil
	}
	raw, err := TagsByTrack(conn, TagVersion(modelID))
	_ = conn.Close()
	if err != nil {
		return nil, err
	}
	out := make(map[string][]float32, len(raw))
	for trackID, vals := range raw {
		slice := make([]float32, len(vals))
		copy(slice, vals[:])
		out[trackID] = slice
	}

	if featureStoreStamp()+"|"+modelID != key {
		return out, nil
	}
	currentTagsCache.Lock()
	if currentTagsCache.loaded && currentTagsCache.key == key && time.Since(currentTagsCache.at) <= currentTagsTTL {
		out = currentTagsCache.data
	} else {
		currentTagsCache.loaded = true
		currentTagsCache.key = key
		currentTagsCache.at = time.Now()
		currentTagsCache.data = out
	}
	currentTagsCache.Unlock()
	return out, nil
}

func PendingTags(conn *sql.DB, version string) (int, error) {
	return store.PendingTagCount(conn, version)
}

// ScoreRows scores selected tagger input rows, returning one tag array per row.
type ScoreRows func(selected [][]float32) ([][tags.TargetCount]float32, error)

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
		// selectBatch maps each row's columns through the package-level
		// SelectRows hook; score then receives the already-selected rows.
		selected, err := selectBatch(batch, dims, vecDims)
		if err != nil {
			return done, err
		}
		values, err := score(selected)
		if err != nil {
			return done, err
		}
		if len(values) < len(batch) {
			return done, &FeatureError{fmt.Sprintf(
				"tagger returned %d values for a batch of %d tracks", len(values), len(batch))}
		}
		tagRows := make([]store.TagRow, 0, len(batch))
		now := time.Now().Unix()
		for i, row := range batch {
			tagRows = append(tagRows, store.TagRow{
				TrackID: row.TrackID, Version: version, Values: values[i], TaggedAt: now,
			})
		}
		if err := store.InsertTags(conn, tagRows); err != nil {
			return done, err
		}
		done += len(batch)
	}
	log("tagger: tagged " + strconv.Itoa(done) + " track(s)")
	return done, nil
}

// SelectRows maps a feature row's low-level and vector columns to the tagger
// inputs. The worker wires it to the active tagger's Select.
var SelectRows func(lowlevel []float32, dims []string, vectors []float32, vectorDims []string) ([]float32, error)

func selectBatch(batch []store.PendingTagRow, dims, vecDims []string) ([][]float32, error) {
	if SelectRows == nil {
		return nil, &FeatureError{"tagger selection hook is not configured"}
	}
	out := make([][]float32, 0, len(batch))
	for _, row := range batch {
		low := DecodeF32(row.Lowlevel)
		vecs := DecodeF32(row.Vectors)
		selected, err := SelectRows(low, dims, vecs, vecDims)
		if err != nil {
			return nil, err
		}
		out = append(out, selected)
	}
	return out, nil
}
