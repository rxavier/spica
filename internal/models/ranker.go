package models

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

const (
	NCtx      = 6
	DModel    = 256
	NHead     = 4
	HeadDim   = DModel / NHead
	AttnScale = float32(0.125)
	// LayerNormEps is the epsilon inside every layer norm.
	LayerNormEps = float32(1e-5)
	// RankerClip is the standardisation clip for ranker inputs.
	RankerClip   = float32(10.0)
	rankerLayers = 2
)

// RankerError reports that the ranker cannot run: missing weights, bad config
// or a shape mismatch.
type RankerError struct {
	msg string
}

func (e *RankerError) Error() string { return e.msg }

func rankerErrorf(format string, args ...any) error {
	return &RankerError{msg: fmt.Sprintf(format, args...)}
}

// NoContextError says the ranker needs at least one aired track; use the
// fallback draw instead.
type NoContextError struct {
	*RankerError
}

func (e *NoContextError) Error() string {
	if e.RankerError != nil {
		return e.RankerError.msg
	}
	return "the ranker needs at least one aired track"
}

// Unwrap lets errors.As match a *RankerError as well.
func (e *NoContextError) Unwrap() error { return e.RankerError }

// NoContext is an alias kept for callers that mirror the Python name.
type NoContext = NoContextError

// ErrNoContext is the sentinel returned for an empty context.
var ErrNoContext = &NoContextError{
	RankerError: &RankerError{msg: "the ranker needs at least one aired track"},
}

// RankerModelConfig is the "model" block of a ranker config.json.
type RankerModelConfig struct {
	NCtx      int     `json:"n_ctx"`
	DModel    int     `json:"d_model"`
	NHead     int     `json:"nhead"`
	Hidden    int     `json:"hidden"`
	FF        int     `json:"ff"`
	Layers    int     `json:"layers"`
	Dropout   float64 `json:"dropout"`
	YearDim   int     `json:"year_dim"`
	LowDim    int     `json:"low_dim"`
	VectorDim int     `json:"vector_dim"`
}

// RankerConfig is the published config.json of a ranker artifact.
type RankerConfig struct {
	Model           RankerModelConfig `json:"model"`
	LowlevelMean    []float32         `json:"lowlevel_mean"`
	LowlevelStd     []float32         `json:"lowlevel_std"`
	LowlevelColumns []string          `json:"lowlevel_columns"`
	VectorMean      []float32         `json:"vector_mean"`
	VectorStd       []float32         `json:"vector_std"`
	VectorColumns   []string          `json:"vector_columns"`
	YearMean        float64           `json:"year_mean"`
	YearStd         float64           `json:"year_std"`
	Schema          string            `json:"schema"`
}

// Ranker is the encoder, the context transformer and the scoring head.
type Ranker struct {
	Config  RankerConfig
	Weights Weights

	lowDim   int
	vecDim   int
	vecMean  []float32
	vecStd   []float32
	lowMean  []float32
	lowStd   []float32
	yearMean float32
	yearStd  float32
}

// NewRanker builds a ranker from its config and tensors. The dims are fixed by
// the release and checked on load.
func NewRanker(config RankerConfig, weights Weights) (*Ranker, error) {
	model := config.Model
	if model.NCtx != NCtx {
		return nil, rankerErrorf("expected n_ctx=%d, got %d", NCtx, model.NCtx)
	}
	if model.DModel != DModel {
		return nil, rankerErrorf("expected d_model=%d, got %d", DModel, model.DModel)
	}
	if model.NHead != NHead {
		return nil, rankerErrorf("expected nhead=%d, got %d", NHead, model.NHead)
	}
	lowDim := model.LowDim
	vecDim := model.VectorDim
	if len(config.VectorMean) != vecDim || len(config.VectorStd) != vecDim {
		return nil, rankerErrorf("vector_mean/std do not match vector_dim")
	}
	if len(config.VectorColumns) != vecDim {
		return nil, rankerErrorf("vector_columns do not match vector_dim")
	}
	if len(config.LowlevelMean) != lowDim || len(config.LowlevelStd) != lowDim {
		return nil, rankerErrorf("lowlevel_mean/std do not match low_dim")
	}
	if len(config.LowlevelColumns) != lowDim {
		return nil, rankerErrorf("lowlevel_columns do not match low_dim")
	}
	if model.Layers != 0 && model.Layers != rankerLayers {
		return nil, rankerErrorf("expected layers=%d, got %d", rankerLayers, model.Layers)
	}
	return &Ranker{
		Config:   config,
		Weights:  weights,
		lowDim:   lowDim,
		vecDim:   vecDim,
		vecMean:  append([]float32(nil), config.VectorMean...),
		vecStd:   append([]float32(nil), config.VectorStd...),
		lowMean:  append([]float32(nil), config.LowlevelMean...),
		lowStd:   append([]float32(nil), config.LowlevelStd...),
		yearMean: float32(config.YearMean),
		yearStd:  float32(config.YearStd),
	}, nil
}

// LoadRanker reads config.json and model.safetensors from a directory.
func LoadRanker(directory string) (*Ranker, error) {
	configPath := filepath.Join(directory, ConfigFile)
	weightsPath := filepath.Join(directory, WeightsFile)
	if !isRegularFile(configPath) || !isRegularFile(weightsPath) {
		return nil, missingWeightsf("%s must hold %s and %s", directory, ConfigFile, WeightsFile)
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return nil, err
	}
	var configMap map[string]any
	if err := json.Unmarshal(raw, &configMap); err != nil {
		return nil, err
	}
	if _, err := RequireSchema(KindRanker, configMap); err != nil {
		return nil, err
	}
	var config RankerConfig
	if err := json.Unmarshal(raw, &config); err != nil {
		return nil, err
	}
	weights, err := LoadSafetensors(weightsPath)
	if err != nil {
		return nil, err
	}
	return NewRanker(config, weights)
}

// LowDim is the number of scalar descriptors the encoder reads.
func (r *Ranker) LowDim() int { return r.lowDim }

// VectorDim is the number of vector means the encoder reads.
func (r *Ranker) VectorDim() int { return r.vecDim }

// LowlevelColumns returns the model's scalar descriptor names in order.
func (r *Ranker) LowlevelColumns() []string {
	return append([]string(nil), r.Config.LowlevelColumns...)
}

// VectorColumns returns the model's vector-block names in order.
func (r *Ranker) VectorColumns() []string { return append([]string(nil), r.Config.VectorColumns...) }

func standardiseMatrix(x *Matrix, mean, std []float32, clip float32) (*Matrix, error) {
	if x == nil || len(mean) != x.Cols || len(std) != x.Cols {
		return nil, rankerErrorf("cannot standardise %d columns with %d means/%d stds",
			x.Cols, len(mean), len(std))
	}
	out := &Matrix{Rows: x.Rows, Cols: x.Cols, Data: make([]float32, len(x.Data))}
	for i := 0; i < x.Rows; i++ {
		row := x.Data[i*x.Cols : (i+1)*x.Cols]
		dst := out.Data[i*x.Cols : (i+1)*x.Cols]
		for j, v := range row {
			z := (v - mean[j]) / std[j]
			if z > clip {
				z = clip
			} else if z < -clip {
				z = -clip
			}
			dst[j] = z
		}
	}
	return out, nil
}

// Standardise returns the selected descriptors standardised and clipped to ±10.
func (r *Ranker) Standardise(lowlevel []float32) ([]float32, error) {
	if len(lowlevel) != r.lowDim {
		return nil, rankerErrorf("expected %d low-level values, got %d", r.lowDim, len(lowlevel))
	}
	out := make([]float32, len(lowlevel))
	for i, v := range lowlevel {
		z := (v - r.lowMean[i]) / r.lowStd[i]
		if z > RankerClip {
			z = RankerClip
		} else if z < -RankerClip {
			z = -RankerClip
		}
		out[i] = z
	}
	return out, nil
}

// StandardiseVectors returns the vector block standardised and clipped to ±10.
func (r *Ranker) StandardiseVectors(vectors []float32) ([]float32, error) {
	if len(vectors) != r.vecDim {
		return nil, rankerErrorf("expected %d vector values, got %d", r.vecDim, len(vectors))
	}
	out := make([]float32, len(vectors))
	for i, v := range vectors {
		z := (v - r.vecMean[i]) / r.vecStd[i]
		if z > RankerClip {
			z = RankerClip
		} else if z < -RankerClip {
			z = -RankerClip
		}
		out[i] = z
	}
	return out, nil
}

func (r *Ranker) yearFeatures(years []int) *Matrix {
	out := &Matrix{Rows: len(years), Cols: 2, Data: make([]float32, len(years)*2)}
	for i, year := range years {
		if year > 0 {
			out.Data[i*2] = (float32(year) - r.yearMean) / r.yearStd
			out.Data[i*2+1] = 1
		}
	}
	return out
}

func getNorm(weights Weights, prefix string, dim int) (*Tensor, *Tensor, error) {
	weight, err := tensorNorm(weights, prefix, dim, ".weight")
	if err != nil {
		return nil, nil, err
	}
	bias, err := tensorNorm(weights, prefix, dim, ".bias")
	if err != nil {
		return nil, nil, err
	}
	return weight, bias, nil
}

// Encode maps one track's features to a 256-d float32 vector.
func (r *Ranker) Encode(lowlevel []float32, year int, vectors []float32) ([]float32, error) {
	low := &Matrix{Rows: 1, Cols: len(lowlevel), Data: lowlevel}
	vec := &Matrix{Rows: 1, Cols: len(vectors), Data: vectors}
	out, err := r.encodeBatch(low, []int{year}, vec)
	if err != nil {
		return nil, err
	}
	result := make([]float32, DModel)
	copy(result, out.Row(0))
	return result, nil
}

// EncodeBatch maps a batch of rows to 256-d float32 vectors.
func (r *Ranker) EncodeBatch(lowlevel *Matrix, years []int, vectors *Matrix) (*Matrix, error) {
	return r.encodeBatch(lowlevel, years, vectors)
}

func (r *Ranker) encodeBatch(lowlevel *Matrix, years []int, vectors *Matrix) (*Matrix, error) {
	if lowlevel == nil {
		return nil, rankerErrorf("expected %d low-level values, got 0", r.lowDim)
	}
	if lowlevel.Cols != r.lowDim {
		return nil, rankerErrorf("expected %d low-level values, got %d", r.lowDim, lowlevel.Cols)
	}
	if len(years) != lowlevel.Rows {
		return nil, rankerErrorf("lowlevel and year rows differ")
	}
	if vectors == nil {
		return nil, rankerErrorf("expected %d vector values, got 0", r.vecDim)
	}
	if vectors.Cols != r.vecDim {
		return nil, rankerErrorf("expected %d vector values, got %d", r.vecDim, vectors.Cols)
	}
	if vectors.Rows != lowlevel.Rows {
		return nil, rankerErrorf("lowlevel and vectors rows differ")
	}

	lowStd, err := standardiseMatrix(lowlevel, r.lowMean, r.lowStd, RankerClip)
	if err != nil {
		return nil, err
	}
	lo, err := linear(r.Weights, lowStd, "encoder.lowlevel_net.0")
	if err != nil {
		return nil, err
	}
	geluInPlace(lo.Data)
	loNormW, loNormB, err := getNorm(r.Weights, "encoder.lowlevel_net.3", DModel)
	if err != nil {
		return nil, err
	}
	lo, err = layerNorm(lo, loNormW, loNormB)
	if err != nil {
		return nil, err
	}

	vecStd, err := standardiseMatrix(vectors, r.vecMean, r.vecStd, RankerClip)
	if err != nil {
		return nil, err
	}
	ve, err := linear(r.Weights, vecStd, "encoder.vectors_net.0")
	if err != nil {
		return nil, err
	}
	geluInPlace(ve.Data)
	veNormW, veNormB, err := getNorm(r.Weights, "encoder.vectors_net.3", DModel)
	if err != nil {
		return nil, err
	}
	ve, err = layerNorm(ve, veNormW, veNormB)
	if err != nil {
		return nil, err
	}

	yrFeatures := r.yearFeatures(years)
	yr, err := linear(r.Weights, yrFeatures, "encoder.year_net.0")
	if err != nil {
		return nil, err
	}
	geluInPlace(yr.Data)

	rows := lowlevel.Rows
	concatCols := lo.Cols + ve.Cols + yr.Cols
	concat := &Matrix{Rows: rows, Cols: concatCols, Data: make([]float32, rows*concatCols)}
	for i := 0; i < rows; i++ {
		dst := concat.Data[i*concatCols : (i+1)*concatCols]
		copy(dst[:lo.Cols], lo.Row(i))
		copy(dst[lo.Cols:lo.Cols+ve.Cols], ve.Row(i))
		copy(dst[lo.Cols+ve.Cols:], yr.Row(i))
	}

	z, err := linear(r.Weights, concat, "encoder.proj.0")
	if err != nil {
		return nil, err
	}
	projW, projB, err := getNorm(r.Weights, "encoder.proj.1", DModel)
	if err != nil {
		return nil, err
	}
	z, err = layerNorm(z, projW, projB)
	if err != nil {
		return nil, err
	}
	geluInPlace(z.Data)
	return z, nil
}

func (r *Ranker) selfAttention(x *Matrix, mask []bool, prefix string) (*Matrix, error) {
	norm1W, norm1B, err := getNorm(r.Weights, prefix+".norm1", DModel)
	if err != nil {
		return nil, err
	}
	normed, err := layerNorm(x, norm1W, norm1B)
	if err != nil {
		return nil, err
	}
	attended, err := attention(normed, normed, mask, prefix+".self_attn", r.Weights)
	if err != nil {
		return nil, err
	}
	x, err = addMatrices(x, attended)
	if err != nil {
		return nil, err
	}
	norm2W, norm2B, err := getNorm(r.Weights, prefix+".norm2", DModel)
	if err != nil {
		return nil, err
	}
	ff, err := layerNorm(x, norm2W, norm2B)
	if err != nil {
		return nil, err
	}
	ff, err = linear(r.Weights, ff, prefix+".linear1")
	if err != nil {
		return nil, err
	}
	geluInPlace(ff.Data)
	ff, err = linear(r.Weights, ff, prefix+".linear2")
	if err != nil {
		return nil, err
	}
	return addMatrices(x, ff)
}

type rankerContext struct {
	out     *Matrix
	summary []float32
	mask    []bool
}

func (r *Ranker) buildContext(embeddings *Matrix) (*rankerContext, error) {
	k := embeddings.Rows
	if k < 1 || k > NCtx {
		return nil, rankerErrorf("context must hold 1..%d rows, got %d", NCtx, k)
	}
	padded := &Matrix{Rows: NCtx, Cols: DModel, Data: make([]float32, NCtx*DModel)}
	copy(padded.Data[:k*DModel], embeddings.Data[:k*DModel])
	pos, err := getTensor(r.Weights, "pos_emb.weight")
	if err != nil {
		return nil, err
	}
	if len(pos.Shape) != 2 || pos.Shape[0] != NCtx || pos.Shape[1] != DModel {
		return nil, missingWeightsf("pos_emb.weight: expected (%d, %d), got %v",
			NCtx, DModel, pos.Shape)
	}
	for i := range padded.Data {
		padded.Data[i] += pos.Data[i]
	}
	mask := make([]bool, NCtx)
	for i := 0; i < k; i++ {
		mask[i] = true
	}
	x := padded
	for layer := 0; layer < rankerLayers; layer++ {
		x, err = r.selfAttention(x, mask, fmt.Sprintf("ctx_enc.layers.%d", layer))
		if err != nil {
			return nil, err
		}
	}
	normW, normB, err := getNorm(r.Weights, "ctx_norm", DModel)
	if err != nil {
		return nil, err
	}
	x, err = layerNorm(x, normW, normB)
	if err != nil {
		return nil, err
	}
	summary := make([]float32, DModel)
	for i := 0; i < k; i++ {
		row := x.Data[i*DModel : (i+1)*DModel]
		for j, v := range row {
			summary[j] += v
		}
	}
	denom := float32(k)
	if denom < 1 {
		denom = 1
	}
	for j := range summary {
		summary[j] /= denom
	}
	return &rankerContext{out: x, summary: summary, mask: mask}, nil
}

func (r *Ranker) head(cand, ctx *Matrix, summary []float32, mask []bool) ([]float32, error) {
	attended, err := attention(cand, ctx, mask, "cross", r.Weights)
	if err != nil {
		return nil, err
	}
	joined, err := addMatrices(cand, attended)
	if err != nil {
		return nil, err
	}
	crossW, crossB, err := getNorm(r.Weights, "cross_norm", DModel)
	if err != nil {
		return nil, err
	}
	candNorm, err := layerNorm(joined, crossW, crossB)
	if err != nil {
		return nil, err
	}
	n := candNorm.Rows
	// head.0 reads [cand, summary, cand*summary]. summary is constant across
	// candidates, so its contribution (and the bias) is computed once instead of
	// once per candidate, and the 768-wide concatenation buffer is avoided.
	headW, err := getTensor(r.Weights, "head.0.weight")
	if err != nil {
		return nil, err
	}
	headB, err := getTensor(r.Weights, "head.0.bias")
	if err != nil {
		return nil, err
	}
	if len(headW.Shape) != 2 || headW.Shape[0] != DModel || headW.Shape[1] != 3*DModel {
		return nil, missingWeightsf("head.0.weight: expected (%d, %d), got %v",
			DModel, 3*DModel, headW.Shape)
	}
	if len(headB.Shape) != 1 || headB.Shape[0] != DModel {
		return nil, missingWeightsf("head.0.bias: expected (%d,), got %v", DModel, headB.Shape)
	}
	constTerm := make([]float32, DModel)
	for j := 0; j < DModel; j++ {
		wRow := headW.Data[j*3*DModel : (j+1)*3*DModel]
		constTerm[j] = dot32(summary, wRow[DModel:2*DModel]) + headB.Data[j]
	}
	h := &Matrix{Rows: n, Cols: DModel, Data: make([]float32, n*DModel)}
	prodBuf := make([]float32, DModel)
	var a4, b4 [4]float32
	for i := 0; i < n; i++ {
		candRow := candNorm.Row(i)
		outRow := h.Data[i*DModel : (i+1)*DModel]
		for j := 0; j < DModel; j++ {
			prodBuf[j] = candRow[j] * summary[j]
		}
		for j := 0; j < DModel; j += 4 {
			w0 := headW.Data[(j+0)*3*DModel : (j+1)*3*DModel]
			w1 := headW.Data[(j+1)*3*DModel : (j+2)*3*DModel]
			w2 := headW.Data[(j+2)*3*DModel : (j+3)*3*DModel]
			w3 := headW.Data[(j+3)*3*DModel : (j+4)*3*DModel]
			gemm1x4Impl(candRow, w0[:DModel], w1[:DModel], w2[:DModel], w3[:DModel], a4[:])
			gemm1x4Impl(prodBuf, w0[2*DModel:], w1[2*DModel:], w2[2*DModel:], w3[2*DModel:], b4[:])
			for k := 0; k < 4; k++ {
				outRow[j+k] = a4[k] + b4[k] + constTerm[j+k]
			}
		}
	}
	geluInPlace(h.Data)
	logits, err := linear(r.Weights, h, "head.3")
	if err != nil {
		return nil, err
	}
	if logits.Cols != 1 {
		return nil, rankerErrorf("head.3 must produce one logit per candidate, got %d", logits.Cols)
	}
	return logits.Data, nil
}

func matrixShape(m *Matrix) string {
	if m == nil {
		return "()"
	}
	return fmt.Sprintf("(%d, %d)", m.Rows, m.Cols)
}

// Score returns logits for each candidate, given up to six context embeddings.
func (r *Ranker) Score(context, candidates *Matrix) ([]float32, error) {
	return r.ScoreChunk(context, candidates, 8192)
}

// ScoreChunk is Score with an explicit candidate batch size.
func (r *Ranker) ScoreChunk(context, candidates *Matrix, chunk int) ([]float32, error) {
	if context == nil || context.Cols != DModel {
		return nil, rankerErrorf("context must be (k, %d), got %s", DModel, matrixShape(context))
	}
	if context.Rows == 0 {
		return nil, ErrNoContext
	}
	if candidates == nil || candidates.Cols != DModel {
		return nil, rankerErrorf("candidates must be (n, %d), got %s", DModel, matrixShape(candidates))
	}
	if chunk <= 0 {
		return nil, rankerErrorf("chunk must be positive, got %d", chunk)
	}
	ctx := context
	if context.Rows > NCtx {
		data := make([]float32, NCtx*DModel)
		copy(data, context.Data[(context.Rows-NCtx)*DModel:])
		ctx = &Matrix{Rows: NCtx, Cols: DModel, Data: data}
	}
	state, err := r.buildContext(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]float32, candidates.Rows)
	for start := 0; start < candidates.Rows; start += chunk {
		end := start + chunk
		if end > candidates.Rows {
			end = candidates.Rows
		}
		block := &Matrix{
			Rows: end - start,
			Cols: DModel,
			Data: candidates.Data[start*DModel : end*DModel],
		}
		logits, err := r.head(block, state.out, state.summary, state.mask)
		if err != nil {
			return nil, err
		}
		if len(logits) != end-start {
			return nil, rankerErrorf("head returned %d logits for %d candidates", len(logits), end-start)
		}
		copy(out[start:end], logits)
	}
	return out, nil
}

// FetchRanker makes directory the pinned ranker revision.
func FetchRanker(directory string, log func(string)) (string, error) {
	return Sync(KindRanker, directory, SyncOptions{
		Repo:  RankerBaseRepo,
		Files: RankerFiles,
		Log:   log,
	})
}

// RankerModelID is a short id for the ranker checkpoint and its preprocessing.
func RankerModelID(directory string) (string, error) {
	return ModelID(directory, RankerFiles)
}
