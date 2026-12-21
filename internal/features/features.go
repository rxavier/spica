// Package features is the high-level analysis feature store (analysis.db).
package features

import (
	"database/sql"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/db"
	"github.com/rxavier/spica/internal/models"
	"github.com/rxavier/spica/internal/store"
)

const (
	Extractor      = "essentia 2.1-beta2 / music 1.0 / lowlevel"
	FeatureVersion = "ab-music-1.0/lowlevel/2"
	Low            = "low"
	VEC            = "vectors"
)

type FeatureError struct{ Msg string }

func (e *FeatureError) Error() string { return e.Msg }

type Feature struct {
	TrackID    string
	Lowlevel   []float32
	Vectors    []float32
	Year       int
	ReplayGain *float64
	MD5        string
	Extractor  string
	Version    string
	AnalyzedAt int64
}

type Embeddings struct {
	IDs     []string
	Rows    map[string]int
	Vectors []float32
	Width   int
}

func (e *Embeddings) Len() int    { return len(e.IDs) }
func (e *Embeddings) Empty() bool { return e == nil || len(e.IDs) == 0 }
func (e *Embeddings) Has(id string) bool {
	if e == nil {
		return false
	}
	_, ok := e.Rows[id]
	return ok
}
func (e *Embeddings) Vector(id string) []float32 {
	if e == nil {
		return nil
	}
	idx, ok := e.Rows[id]
	if !ok {
		return nil
	}
	return e.Vectors[idx*e.Width : (idx+1)*e.Width]
}
func (e *Embeddings) Row(idx int) []float32 {
	return e.Vectors[idx*e.Width : (idx+1)*e.Width]
}

func StorePath() string { return filepath.Join(config.StateDir, "analysis.db") }

// EnsureExistingStore migrates an analysis.db that is already on disk, so later
// read-only opens see the current schema. It never creates a store.
func EnsureExistingStore() error {
	if _, err := os.Stat(StorePath()); err != nil {
		return nil
	}
	conn, err := Connect("", false, false)
	if err != nil || conn == nil {
		return err
	}
	return conn.Close()
}

// Connect opens the optional feature store: nil when absent and create is false.
func Connect(path string, create, readonly bool) (*sql.DB, error) {
	if path == "" {
		path = StorePath()
	}
	timeout := 30.0
	if readonly {
		timeout = 10.0
	}
	return db.OpenStore(path, create, readonly, timeout, store.EnsureFeatureSchema)
}

// DecodeF32 decodes a little-endian float32 blob from the feature store.
func DecodeF32(blob []byte) ([]float32, error) { return decodeF32(blob) }

// EncodeF32 encodes float32 values as a little-endian blob.
func EncodeF32(values []float32) []byte { return encodeF32(values) }

// EncodeF16 encodes float32 values as an IEEE-754 float16 blob.
func EncodeF16(values []float32) []byte { return encodeF16(values) }

// DecodeF16 decodes an IEEE-754 float16 blob into float32 values.
func DecodeF16(blob []byte) []float32 { return decodeF16(blob) }

func encodeF32(values []float32) []byte {
	out := make([]byte, len(values)*4)
	for i, v := range values {
		binary.LittleEndian.PutUint32(out[i*4:], math.Float32bits(v))
	}
	return out
}

func decodeF32(blob []byte) ([]float32, error) {
	n := len(blob) / 4
	out := make([]float32, n)
	for i := 0; i < n; i++ {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(blob[i*4:]))
	}
	return out, nil
}

func encodeF16(values []float32) []byte {
	return models.EncodeFloat16LE(values)
}

func decodeF16(blob []byte) []float32 {
	out, err := models.DecodeFloat16LE(blob)
	if err != nil {
		return []float32{}
	}
	return out
}

func Dimensions(conn *sql.DB, kind string) ([]string, error) {
	if kind == "" {
		kind = Low
	}
	return store.Dims(conn, kind)
}

func RegisterDimensions(conn *sql.DB, lowNames, vectorNames []string) error {
	seen := map[string]bool{}
	for _, n := range lowNames {
		if seen[n] {
			return &FeatureError{"duplicate low dimensions"}
		}
		seen[n] = true
	}
	existing, err := store.Dims(conn, Low)
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		if !equalStrings(existing, lowNames) {
			return &FeatureError{"low dimensions changed; bump FEATURE_VERSION and re-analyse"}
		}
	} else if err := store.SetDims(conn, Low, lowNames); err != nil {
		return err
	}
	if vectorNames == nil {
		return nil
	}
	seen = map[string]bool{}
	for _, n := range vectorNames {
		if seen[n] {
			return &FeatureError{"duplicate vector dimensions"}
		}
		seen[n] = true
	}
	existingVec, err := store.Dims(conn, VEC)
	if err != nil {
		return err
	}
	if len(existingVec) > 0 {
		if !equalStrings(existingVec, vectorNames) {
			return &FeatureError{"vector dimensions changed; bump FEATURE_VERSION and re-analyse"}
		}
	} else if err := store.SetDims(conn, VEC, vectorNames); err != nil {
		return err
	}
	return nil
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func Save(conn *sql.DB, f Feature) error {
	lowDims, err := store.Dims(conn, Low)
	if err != nil {
		return err
	}
	if len(lowDims) == 0 || len(f.Lowlevel) != len(lowDims) {
		return &FeatureError{fmt.Sprintf("low-level vector has %d values, store expects %d", len(f.Lowlevel), len(lowDims))}
	}
	vecDims, err := store.Dims(conn, VEC)
	if err != nil {
		return err
	}
	if len(vecDims) == 0 || len(f.Vectors) != len(vecDims) {
		return &FeatureError{fmt.Sprintf("vector block has %d values, store expects %d", len(f.Vectors), len(vecDims))}
	}
	extractor := f.Extractor
	if extractor == "" {
		extractor = Extractor
	}
	version := f.Version
	if version == "" {
		version = FeatureVersion
	}
	analyzed := f.AnalyzedAt
	if analyzed == 0 {
		analyzed = time.Now().Unix()
	}
	return store.InsertFeature(conn, store.Feature{
		TrackID:    f.TrackID,
		AudioMD5:   f.MD5,
		Extractor:  extractor,
		Version:    version,
		Lowlevel:   encodeF32(f.Lowlevel),
		Vectors:    encodeF32(f.Vectors),
		ReplayGain: f.ReplayGain,
		Year:       f.Year,
		AnalyzedAt: analyzed,
	})
}

func featureFromStore(row *store.Feature) (*Feature, error) {
	if row == nil {
		return nil, nil
	}
	low, err := decodeF32(row.Lowlevel)
	if err != nil {
		return nil, err
	}
	vec, err := decodeF32(row.Vectors)
	if err != nil {
		return nil, err
	}
	return &Feature{
		TrackID:    row.TrackID,
		Lowlevel:   low,
		Vectors:    vec,
		Year:       row.Year,
		ReplayGain: row.ReplayGain,
		MD5:        row.AudioMD5,
		Extractor:  row.Extractor,
		Version:    row.Version,
		AnalyzedAt: row.AnalyzedAt,
	}, nil
}

func Get(conn *sql.DB, trackID string) (*Feature, error) {
	row, err := store.FeatureRow(conn, trackID)
	if err != nil {
		return nil, err
	}
	return featureFromStore(row)
}

func SaveSkip(conn *sql.DB, trackID, reason, version string) error {
	if version == "" {
		version = FeatureVersion
	}
	return store.InsertSkip(conn, store.SkipEntry{
		TrackID: trackID, Version: version, Reason: reason, SkippedAt: time.Now().Unix(),
	})
}

func FindMD5(conn *sql.DB, md5, version string) (*Feature, error) {
	if md5 == "" {
		return nil, nil
	}
	if version == "" {
		version = FeatureVersion
	}
	row, err := store.RowForMD5(conn, md5, version)
	if err != nil {
		return nil, err
	}
	return featureFromStore(row)
}

// Todo returns playable tracks without current features or skips, newest first.
func Todo(indexConn, conn *sql.DB, limit int, version string, skip map[string]struct{}) ([]store.PlayableRow, error) {
	if version == "" {
		version = FeatureVersion
	}
	if limit == 0 {
		return []store.PlayableRow{}, nil
	}
	analyzed, err := store.FeatureIDs(conn, version)
	if err != nil {
		return nil, err
	}
	skipped, err := store.SkipIDs(conn, version)
	if err != nil {
		return nil, err
	}
	for id := range skip {
		skipped[id] = struct{}{}
	}
	rows, err := store.PlayableRows(indexConn)
	if err != nil {
		return nil, err
	}
	out := make([]store.PlayableRow, 0)
	for _, row := range rows {
		if _, ok := analyzed[row.ID]; ok {
			continue
		}
		if _, ok := skipped[row.ID]; ok {
			continue
		}
		out = append(out, row)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// LoudnessTodo returns playable tracks with current features but no current
// loudness scan (wrong version or changed audio md5). A negative limit means
// all matching rows.
func LoudnessTodo(indexConn, conn *sql.DB, limit int, version string) ([]store.PlayableRow, error) {
	if limit == 0 {
		return []store.PlayableRow{}, nil
	}
	analyzed, err := store.FeatureIDs(conn, FeatureVersion)
	if err != nil {
		return nil, err
	}
	md5s, err := store.FeatureMD5s(conn, FeatureVersion)
	if err != nil {
		return nil, err
	}
	states, err := store.LoudnessStates(conn)
	if err != nil {
		return nil, err
	}
	skipped, err := store.SkipIDs(conn, FeatureVersion)
	if err != nil {
		return nil, err
	}
	if version != "" && version != FeatureVersion {
		extra, err := store.SkipIDs(conn, version)
		if err != nil {
			return nil, err
		}
		for id := range extra {
			skipped[id] = struct{}{}
		}
	}
	rows, err := store.PlayableRows(indexConn)
	if err != nil {
		return nil, err
	}
	out := make([]store.PlayableRow, 0)
	for _, row := range rows {
		if _, ok := analyzed[row.ID]; !ok {
			continue
		}
		if _, ok := skipped[row.ID]; ok {
			continue
		}
		if state, ok := states[row.ID]; ok && state.Version == version {
			storedMD5, featureMD5 := state.AudioMD5, md5s[row.ID]
			if storedMD5 == "" || featureMD5 == "" || storedMD5 == featureMD5 {
				continue
			}
		}
		out = append(out, row)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func selectValues(all []float32, dims []string, names []string) ([]float32, error) {
	where := map[string]int{}
	for i, name := range dims {
		where[name] = i
	}
	out := make([]float32, len(names))
	for i, name := range names {
		idx, ok := where[name]
		if !ok {
			return nil, &FeatureError{fmt.Sprintf("the store has no descriptor %s", name)}
		}
		if idx >= len(all) {
			return nil, &FeatureError{fmt.Sprintf("descriptor %s out of range", name)}
		}
		out[i] = all[idx]
	}
	return out, nil
}

func Select(conn *sql.DB, f Feature, names []string) ([]float32, error) {
	dims, err := store.Dims(conn, Low)
	if err != nil {
		return nil, err
	}
	return selectValues(f.Lowlevel, dims, names)
}

func SelectVectors(conn *sql.DB, f Feature, names []string) ([]float32, error) {
	return SelectBlock(conn, f.Vectors, names, VEC)
}

func SelectBlock(conn *sql.DB, values []float32, names []string, kind string) ([]float32, error) {
	dims, err := store.Dims(conn, kind)
	if err != nil {
		return nil, err
	}
	return selectValues(values, dims, names)
}

func SelectValues(conn *sql.DB, lowlevel []float32, names []string) ([]float32, error) {
	dims, err := store.Dims(conn, Low)
	if err != nil {
		return nil, err
	}
	return selectValues(lowlevel, dims, names)
}

func ScalarByTrack(conn *sql.DB, name string) (map[string]float64, error) {
	dims, err := store.Dims(conn, Low)
	if err != nil {
		return nil, err
	}
	index := -1
	for i, d := range dims {
		if d == name {
			index = i
			break
		}
	}
	if index < 0 {
		return map[string]float64{}, nil
	}
	rows, err := store.FeatureRows(conn, FeatureVersion)
	if err != nil {
		return nil, err
	}
	out := map[string]float64{}
	for _, row := range rows {
		values, err := decodeF32(row.Lowlevel)
		if err != nil {
			return nil, err
		}
		if index < len(values) {
			out[row.TrackID] = float64(values[index])
		}
	}
	return out, nil
}

func SaveEmbedding(conn *sql.DB, trackID string, vector []float32, model string, year int) error {
	if len(vector) == 0 {
		return &FeatureError{"empty embedding"}
	}
	return store.InsertEmbedding(conn, store.EmbeddingEntry{
		TrackID: trackID, Model: model, Year: year,
		Vector: encodeF16(vector), UpdatedAt: time.Now().Unix(),
	})
}

func EmbeddingsFor(conn *sql.DB, model string) (*Embeddings, error) {
	rows, err := store.EmbeddingRows(conn, model)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return &Embeddings{Rows: map[string]int{}, Width: 0}, nil
	}
	width := len(rows[0].Vector) / 2
	ids := make([]string, 0, len(rows))
	index := map[string]int{}
	vectors := make([]float32, len(rows)*width)
	for i, row := range rows {
		vec := decodeF16(row.Vector)
		if len(vec) != width {
			return nil, &FeatureError{"embeddings disagree about their width"}
		}
		copy(vectors[i*width:(i+1)*width], vec)
		ids = append(ids, row.TrackID)
		index[row.TrackID] = i
	}
	return &Embeddings{IDs: ids, Rows: index, Vectors: vectors, Width: width}, nil
}

func EmbeddingTodo(conn *sql.DB, model, version string) ([]store.EmbeddingTodoRow, error) {
	if version == "" {
		version = FeatureVersion
	}
	return store.EmbeddingTodo(conn, model, version)
}

func CountEmbeddingTodo(conn *sql.DB, model, version string) (int, error) {
	if version == "" {
		version = FeatureVersion
	}
	return store.CountEmbeddingTodo(conn, model, version)
}

// SyncYears copies model years from the index into stored feature rows.
func SyncYears(indexConn, conn *sql.DB, version string) (int, error) {
	if version == "" {
		version = FeatureVersion
	}
	rows, err := store.FeatureYears(conn, version)
	if err != nil {
		return 0, err
	}
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.TrackID
	}
	years, err := store.YearsByIDs(indexConn, ids)
	if err != nil {
		return 0, err
	}
	updates := make([]store.FeatureYear, 0)
	for _, row := range rows {
		year := years[row.TrackID]
		if year != row.Year {
			updates = append(updates, store.FeatureYear{TrackID: row.TrackID, Year: year})
		}
	}
	if len(updates) > 0 {
		if err := store.SetYears(conn, updates); err != nil {
			return 0, err
		}
	}
	return len(updates), nil
}

func Coverage(indexConn, conn *sql.DB) (map[string]any, error) {
	playable, err := store.PlayableIDs(indexConn)
	if err != nil {
		return nil, err
	}
	ids, err := store.FeatureIDs(conn, FeatureVersion)
	if err != nil {
		return nil, err
	}
	known := 0
	for id := range ids {
		if _, ok := playable[id]; ok {
			known++
		}
	}
	return db.Coverage(known, len(playable)), nil
}

func EmbeddingCoverage(indexConn, conn *sql.DB, model string) (map[string]any, error) {
	playable, err := store.PlayableIDs(indexConn)
	if err != nil {
		return nil, err
	}
	ids, err := store.EmbeddingIDs(conn, model)
	if err != nil {
		return nil, err
	}
	known := 0
	for id := range ids {
		if _, ok := playable[id]; ok {
			known++
		}
	}
	return db.Coverage(known, len(playable)), nil
}

var (
	covMu    sync.Mutex
	covConn  *sql.DB
	covAt    time.Time
	covValue map[string]any
)

// CoverageFor returns feature/embedding coverage for the console, or nil when analysis is off.
// modelID is a callback so this package does not import the model loader.
func CoverageFor(indexConn *sql.DB, modelID func(string) (string, error)) map[string]any {
	if !config.Analysis {
		return nil
	}
	covMu.Lock()
	if covConn == indexConn && time.Since(covAt) < 5*time.Second {
		out := covValue
		covMu.Unlock()
		return out
	}
	covMu.Unlock()
	conn, err := Connect("", false, true)
	if err != nil || conn == nil {
		return nil
	}
	defer conn.Close()
	out := map[string]any{}
	featuresCov, err := Coverage(indexConn, conn)
	if err != nil {
		return nil
	}
	out["features"] = featuresCov
	model, err := modelID(config.RankerDir)
	if err == nil && model != "" {
		if emb, err := EmbeddingCoverage(indexConn, conn, model); err == nil {
			out["embeddings"] = emb
		}
	} else {
		out["embeddings"] = nil
	}
	covMu.Lock()
	covConn, covAt, covValue = indexConn, time.Now(), out
	covMu.Unlock()
	return out
}

const (
	PruneKeep        = 0.9
	PruneBackupMin   = 500
	PruneBackupShare = 0.01
)

func Prune(indexConn, conn *sql.DB, log func(string)) (int, error) {
	if log == nil {
		log = func(string) {}
	}
	known, err := store.PlayableIDs(indexConn)
	if err != nil {
		return 0, err
	}
	stored, err := store.StoredIDs(conn)
	if err != nil {
		return 0, err
	}
	if len(stored) == 0 || len(known) == 0 {
		return 0, nil
	}
	inBoth := 0
	for id := range stored {
		if _, ok := known[id]; ok {
			inBoth++
		}
	}
	if float64(inBoth) < float64(len(stored))*PruneKeep {
		return 0, nil
	}
	stale := make([]string, 0)
	for id := range stored {
		if _, ok := known[id]; !ok {
			stale = append(stale, id)
		}
	}
	threshold := int(float64(len(stored)) * PruneBackupShare)
	if threshold < PruneBackupMin {
		threshold = PruneBackupMin
	}
	if len(stale) >= threshold {
		ok, err := backupStore(conn, log)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, nil
		}
	}
	return store.DeleteTracks(conn, stale)
}

func backupStore(conn *sql.DB, log func(string)) (bool, error) {
	source, err := store.StoreFile(conn)
	if err != nil {
		return false, err
	}
	if source == "" || source == ":memory:" {
		return true, nil
	}
	target := source + ".bak"
	part := target + ".part"
	_ = os.Remove(part)
	escaped := strings.ReplaceAll(filepath.ToSlash(part), "'", "''")
	if _, err := conn.Exec("VACUUM INTO '" + escaped + "'"); err != nil {
		_ = os.Remove(part)
		log(fmt.Sprintf("analysis: could not back up the store (%v); not pruning", err))
		return false, nil
	}
	if err := os.Rename(part, target); err != nil {
		_ = os.Remove(part)
		log(fmt.Sprintf("analysis: could not back up the store (%v); not pruning", err))
		return false, nil
	}
	return true, nil
}

func PruneLibrary(indexConn *sql.DB, log func(string)) (int, error) {
	s, err := Connect("", false, false)
	if err != nil || s == nil {
		return 0, err
	}
	defer s.Close()
	if err := store.EnsureFeatureSchema(s); err != nil {
		return 0, err
	}
	return Prune(indexConn, s, log)
}
