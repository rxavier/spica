package models

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/rxavier/spica/internal/tags"
)

// The nine audio attributes in the tag table's fixed order.
const (
	TargetValence          = tags.TargetValence
	TargetEnergy           = tags.TargetEnergy
	TargetDanceability     = tags.TargetDanceability
	TargetInstrumentalness = tags.TargetInstrumentalness
	TargetAcousticness     = tags.TargetAcousticness
	TargetSpeechiness      = tags.TargetSpeechiness
	TargetLiveness         = tags.TargetLiveness
	TargetTempo            = tags.TargetTempo
	TargetLoudness         = tags.TargetLoudness
)

// Targets is the ordered list of tagger outputs.
var Targets = append([]string(nil), tags.Targets...)

// UnitTargets are the attributes clipped to [0, 1].
var UnitTargets = map[string]bool{
	"valence": true, "energy": true, "danceability": true,
	"instrumentalness": true, "acousticness": true, "speechiness": true,
	"liveness": true,
}

// Target maps each output name to its column index.
var Target = func() map[string]int {
	out := make(map[string]int, len(tags.Target))
	for name, index := range tags.Target {
		out[name] = index
	}
	return out
}()

// TaggerConfig is the published config.json of a tagger artifact.
type TaggerConfig struct {
	Schema         string    `json:"schema"`
	FeatureColumns []string  `json:"feature_columns"`
	VectorColumns  []string  `json:"vector_columns"`
	Targets        []string  `json:"targets"`
	FeatureMean    []float32 `json:"feature_mean"`
	FeatureStd     []float32 `json:"feature_std"`
	VectorMean     []float32 `json:"vector_mean"`
	VectorStd      []float32 `json:"vector_std"`
	Clip           *float64  `json:"clip"`
	TargetMean     []float32 `json:"target_mean"`
	TargetStd      []float32 `json:"target_std"`
}

// Tagger scores scalar (and, for tagger-2, vector) descriptors into nine tags.
type Tagger struct {
	Config         TaggerConfig
	Weights        Weights
	Schema         string
	FeatureColumns []string
	VectorColumns  []string
	Targets        []string
	TargetIndex    map[string]int
	mean           []float32
	std            []float32
	clip           float32
	targetMean     []float32
	targetStd      []float32
	vectorMean     []float32
	vectorStd      []float32
	mu             sync.RWMutex
	indicesCache   map[string][]int
	vectorIdxCache map[string][]int
}

// NewTagger builds a tagger from its config and tensors.
func NewTagger(config TaggerConfig, weights Weights) (*Tagger, error) {
	schema := declaredSchema(KindTagger, config.Schema, len(config.VectorColumns) > 0)
	if err := requireSchemaValue(KindTagger, schema); err != nil {
		return nil, err
	}
	featureColumns := append([]string(nil), config.FeatureColumns...)
	var vectorColumns []string
	switch schema {
	case "tagger-2":
		if len(config.VectorColumns) == 0 {
			return nil, fmt.Errorf("tagger-2 artifact carries no vector_columns")
		}
		vectorColumns = append([]string(nil), config.VectorColumns...)
	default:
		if len(config.VectorColumns) > 0 {
			return nil, fmt.Errorf("tagger-1 artifact carries vector_columns; schema and config disagree")
		}
	}

	targets := append([]string(nil), config.Targets...)
	if len(targets) != len(Targets) {
		return nil, fmt.Errorf("tagger target order does not match the tag table")
	}
	for i := range Targets {
		if targets[i] != Targets[i] {
			return nil, fmt.Errorf("tagger target order does not match the tag table")
		}
	}
	targetIndex := make(map[string]int, len(targets))
	for i, name := range targets {
		targetIndex[name] = i
	}

	if len(config.FeatureMean) != len(featureColumns) ||
		len(config.FeatureStd) != len(featureColumns) {
		return nil, fmt.Errorf("feature_mean/std do not match feature_columns")
	}
	clip := float32(10.0)
	if config.Clip != nil {
		clip = float32(*config.Clip)
	}
	var vectorMean, vectorStd []float32
	if len(vectorColumns) > 0 {
		if len(config.VectorMean) != len(vectorColumns) ||
			len(config.VectorStd) != len(vectorColumns) {
			return nil, fmt.Errorf("vector_mean/std do not match vector_columns")
		}
		vectorMean = append([]float32(nil), config.VectorMean...)
		vectorStd = append([]float32(nil), config.VectorStd...)
	}

	if len(weights) > 0 {
		net0, ok := weights["net.0.weight"]
		if !ok || net0 == nil || len(net0.Shape) < 2 {
			return nil, fmt.Errorf("tagger weights have no usable net.0.weight")
		}
		width := net0.Shape[1]
		described := len(featureColumns) + len(vectorColumns)
		if width != described {
			return nil, fmt.Errorf("tagger weights take %d inputs but the config describes %d columns",
				width, described)
		}
	}

	return &Tagger{
		Config:         config,
		Weights:        weights,
		Schema:         schema,
		FeatureColumns: featureColumns,
		VectorColumns:  vectorColumns,
		Targets:        targets,
		TargetIndex:    targetIndex,
		mean:           append([]float32(nil), config.FeatureMean...),
		std:            append([]float32(nil), config.FeatureStd...),
		clip:           clip,
		targetMean:     append([]float32(nil), config.TargetMean...),
		targetStd:      append([]float32(nil), config.TargetStd...),
		vectorMean:     vectorMean,
		vectorStd:      vectorStd,
		indicesCache:   map[string][]int{},
		vectorIdxCache: map[string][]int{},
	}, nil
}

// LoadTagger reads config.json and model.safetensors from a directory.
func LoadTagger(directory string) (*Tagger, error) {
	configPath := filepath.Join(directory, ConfigFile)
	weightsPath := filepath.Join(directory, WeightsFile)
	if !isRegularFile(configPath) || !isRegularFile(weightsPath) {
		return nil, fmt.Errorf("%s must hold %s and %s: %w",
			directory, ConfigFile, WeightsFile, os.ErrNotExist)
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return nil, err
	}
	var configMap map[string]any
	if err := json.Unmarshal(raw, &configMap); err != nil {
		return nil, err
	}
	if _, err := RequireSchema(KindTagger, configMap); err != nil {
		return nil, err
	}
	var config TaggerConfig
	if err := json.Unmarshal(raw, &config); err != nil {
		return nil, err
	}
	weights, err := LoadSafetensors(weightsPath)
	if err != nil {
		return nil, err
	}
	return NewTagger(config, weights)
}

// Indices maps the tagger's columns onto the store's ll_ descriptor names.
func (t *Tagger) Indices(dims []string) ([]int, error) {
	where := make(map[string]int, len(dims))
	for i, name := range dims {
		where[name] = i
	}
	out := make([]int, len(t.FeatureColumns))
	for i, name := range t.FeatureColumns {
		key := "ll_" + name
		idx, ok := where[key]
		if !ok {
			return nil, fmt.Errorf("the store has no descriptor '%s'", key)
		}
		out[i] = idx
	}
	return out, nil
}

// VectorIndices maps the tagger's vector columns onto the store's vector dims.
func (t *Tagger) VectorIndices(dims []string) ([]int, error) {
	where := make(map[string]int, len(dims))
	for i, name := range dims {
		where[name] = i
	}
	out := make([]int, len(t.VectorColumns))
	for i, name := range t.VectorColumns {
		idx, ok := where[name]
		if !ok {
			return nil, fmt.Errorf("the store has no vector descriptor '%s'", name)
		}
		out[i] = idx
	}
	return out, nil
}

func dimsKey(dims []string) string {
	var b strings.Builder
	for i, name := range dims {
		if i > 0 {
			b.WriteByte(0)
		}
		b.WriteString(name)
	}
	return b.String()
}

func (t *Tagger) cachedIndices(dims []string) ([]int, error) {
	key := dimsKey(dims)
	t.mu.RLock()
	indices, ok := t.indicesCache[key]
	t.mu.RUnlock()
	if ok {
		return indices, nil
	}
	computed, err := t.Indices(dims)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	if t.indicesCache == nil {
		t.indicesCache = map[string][]int{}
	}
	if existing, ok := t.indicesCache[key]; ok {
		indices = existing
	} else {
		t.indicesCache[key] = computed
		indices = computed
	}
	t.mu.Unlock()
	return indices, nil
}

func (t *Tagger) cachedVectorIndices(dims []string) ([]int, error) {
	key := dimsKey(dims)
	t.mu.RLock()
	indices, ok := t.vectorIdxCache[key]
	t.mu.RUnlock()
	if ok {
		return indices, nil
	}
	computed, err := t.VectorIndices(dims)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	if t.vectorIdxCache == nil {
		t.vectorIdxCache = map[string][]int{}
	}
	if existing, ok := t.vectorIdxCache[key]; ok {
		indices = existing
	} else {
		t.vectorIdxCache[key] = computed
		indices = computed
	}
	t.mu.Unlock()
	return indices, nil
}

// Select maps raw lowlevel values (and, for tagger-2, vector values) into the
// tagger's input columns.
func (t *Tagger) Select(lowlevel []float32, dims []string, vectors []float32,
	vectorDims []string) ([]float32, error) {
	indices, err := t.cachedIndices(dims)
	if err != nil {
		return nil, err
	}
	out := make([]float32, 0, len(indices)+len(t.VectorColumns))
	for _, idx := range indices {
		if idx < 0 || idx >= len(lowlevel) {
			return nil, fmt.Errorf("lowlevel has %d values, descriptor index %d out of range",
				len(lowlevel), idx)
		}
		out = append(out, lowlevel[idx])
	}
	if len(t.VectorColumns) == 0 {
		return out, nil
	}
	if vectors == nil {
		return nil, fmt.Errorf("this tagger takes the vector block; no vectors were passed")
	}
	if len(vectorDims) == 0 {
		return nil, fmt.Errorf("vector_dims are required by this tagger")
	}
	vectorIndices, err := t.cachedVectorIndices(vectorDims)
	if err != nil {
		return nil, err
	}
	for _, idx := range vectorIndices {
		if idx < 0 || idx >= len(vectors) {
			return nil, fmt.Errorf("vectors have %d values, descriptor index %d out of range",
				len(vectors), idx)
		}
		out = append(out, vectors[idx])
	}
	return out, nil
}

// Score maps selected input rows (n x 377 [+ 133]) to (n, 9) tags.
func (t *Tagger) Score(features *Matrix) (*Matrix, error) {
	if features == nil {
		return nil, fmt.Errorf("features is nil")
	}
	nScalar := len(t.FeatureColumns)
	nVec := len(t.VectorColumns)
	expected := nScalar + nVec
	if nVec == 0 {
		if features.Cols < nScalar {
			return nil, fmt.Errorf("features must have at least %d columns, got %d",
				nScalar, features.Cols)
		}
	} else if features.Cols != expected {
		return nil, fmt.Errorf("features must have %d columns, got %d", expected, features.Cols)
	}

	z := &Matrix{Rows: features.Rows, Cols: expected, Data: make([]float32, features.Rows*expected)}
	for i := 0; i < features.Rows; i++ {
		src := features.Data[i*features.Cols : (i+1)*features.Cols]
		dst := z.Data[i*expected : (i+1)*expected]
		for j := 0; j < nScalar; j++ {
			v := (src[j] - t.mean[j]) / t.std[j]
			if v > t.clip {
				v = t.clip
			} else if v < -t.clip {
				v = -t.clip
			}
			dst[j] = v
		}
		for j := 0; j < nVec; j++ {
			v := (src[nScalar+j] - t.vectorMean[j]) / t.vectorStd[j]
			if v > t.clip {
				v = t.clip
			} else if v < -t.clip {
				v = -t.clip
			}
			dst[nScalar+j] = v
		}
	}

	h, err := linear(t.Weights, z, "net.0")
	if err != nil {
		return nil, err
	}
	geluInPlace(h.Data)
	h, err = linear(t.Weights, h, "net.3")
	if err != nil {
		return nil, err
	}
	geluInPlace(h.Data)
	y, err := linear(t.Weights, h, "net.6")
	if err != nil {
		return nil, err
	}
	if y.Cols != len(t.Targets) {
		return nil, fmt.Errorf("tagger weights produce %d outputs, expected %d", y.Cols, len(t.Targets))
	}
	if len(t.targetMean) != len(t.Targets) || len(t.targetStd) != len(t.Targets) {
		return nil, fmt.Errorf("target_mean/std do not match targets")
	}
	for i := 0; i < y.Rows; i++ {
		row := y.Data[i*y.Cols : (i+1)*y.Cols]
		for j := 0; j < len(t.Targets); j++ {
			v := row[j]*t.targetStd[j] + t.targetMean[j]
			if UnitTargets[t.Targets[j]] {
				if v < 0 {
					v = 0
				} else if v > 1 {
					v = 1
				}
			}
			row[j] = v
		}
	}
	return y, nil
}

// ScoreLow selects one track's raw features and scores them into nine tags.
func (t *Tagger) ScoreLow(lowlevel []float32, dims []string, vectors []float32,
	vectorDims []string) ([]float32, error) {
	selected, err := t.Select(lowlevel, dims, vectors, vectorDims)
	if err != nil {
		return nil, err
	}
	m := &Matrix{Rows: 1, Cols: len(selected), Data: selected}
	out, err := t.Score(m)
	if err != nil {
		return nil, err
	}
	result := make([]float32, out.Cols)
	copy(result, out.Row(0))
	return result, nil
}

// FetchTagger makes directory the pinned tagger revision.
func FetchTagger(directory string, log func(string)) (string, error) {
	return Sync(KindTagger, directory, SyncOptions{
		Repo:  TaggerBaseRepo,
		Files: TaggerFiles,
		Log:   log,
	})
}

// TaggerModelID is a short id for the tagger checkpoint and its preprocessing.
func TaggerModelID(directory string) (string, error) {
	return ModelID(directory, TaggerFiles)
}
