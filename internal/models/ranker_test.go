package models

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func rankerInputs(seed uint64) (*Matrix, *Matrix) {
	const lowDim, vecDim, rows = 377, 133, 14
	rng := newTestRNG(seed)
	lowData := make([]float32, rows*lowDim)
	for i := range lowData {
		lowData[i] = rng.sym(2.0)
	}
	vecData := make([]float32, rows*vecDim)
	for i := range vecData {
		vecData[i] = rng.sym(2.0)
	}
	return &Matrix{Rows: rows, Cols: lowDim, Data: lowData},
		&Matrix{Rows: rows, Cols: vecDim, Data: vecData}
}

func TestRankerMatchesNumPyFixture(t *testing.T) {
	model := syntheticRanker(t)
	low, vec := rankerInputs(5)
	years := make([]int, low.Rows)
	for i := range years {
		years[i] = 1990 + i
	}
	emb, err := model.EncodeBatch(low, years, vec)
	if err != nil {
		t.Fatalf("EncodeBatch: %v", err)
	}
	wantEmb := readFloat32File(t, testFixture(t, "ranker_embeddings.f32"))
	if len(emb.Data) != len(wantEmb) {
		t.Fatalf("embeddings size = %d, want %d", len(emb.Data), len(wantEmb))
	}
	if diff := maxAbsDiff(emb.Data, wantEmb); diff > 1e-4 {
		t.Fatalf("embeddings max abs diff = %g, want <= 1e-4", diff)
	} else {
		t.Logf("embeddings max abs diff = %g", diff)
	}

	context := &Matrix{Rows: NCtx, Cols: DModel, Data: emb.Data[:NCtx*DModel]}
	candidates := &Matrix{Rows: 8, Cols: DModel, Data: emb.Data[NCtx*DModel:]}
	logits, err := model.Score(context, candidates)
	if err != nil {
		t.Fatalf("Score: %v", err)
	}
	wantLogits := readFloat32File(t, testFixture(t, "ranker_logits.f32"))
	if len(logits) != len(wantLogits) {
		t.Fatalf("logits size = %d, want %d", len(logits), len(wantLogits))
	}
	if diff := maxAbsDiff(logits, wantLogits); diff > 1e-4 {
		t.Fatalf("logits max abs diff = %g, want <= 1e-4", diff)
	} else {
		t.Logf("logits max abs diff = %g", diff)
	}
}

func TestEncodeOneAndMany(t *testing.T) {
	model := syntheticRanker(t)
	rng := newTestRNG(1)
	low := make([]float32, model.LowDim())
	for i := range low {
		low[i] = rng.sym(2.0)
	}
	vec := make([]float32, model.VectorDim())
	one, err := model.Encode(low, 1999, vec)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if len(one) != DModel {
		t.Fatalf("one embedding length = %d, want %d", len(one), DModel)
	}
	for i, v := range one {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			t.Fatalf("embedding[%d] is not finite: %v", i, v)
		}
	}
	lowRows := [][]float32{low, low, low}
	vecRows := [][]float32{vec, vec, vec}
	lowMatrix, err := MatrixFromRows(lowRows)
	if err != nil {
		t.Fatal(err)
	}
	vecMatrix, err := MatrixFromRows(vecRows)
	if err != nil {
		t.Fatal(err)
	}
	many, err := model.EncodeBatch(lowMatrix, []int{1999, 0, 2004}, vecMatrix)
	if err != nil {
		t.Fatalf("EncodeBatch: %v", err)
	}
	if many.Rows != 3 || many.Cols != DModel {
		t.Fatalf("many shape = (%d, %d), want (3, %d)", many.Rows, many.Cols, DModel)
	}
	for _, v := range many.Data {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			t.Fatalf("batch embedding is not finite: %v", v)
		}
	}
}

func TestStandardiseClips(t *testing.T) {
	model := syntheticRanker(t)
	cfg := syntheticRankerConfig()
	rawHigh := make([]float32, len(cfg.LowlevelMean))
	rawLow := make([]float32, len(cfg.LowlevelMean))
	for i := range rawHigh {
		rawHigh[i] = cfg.LowlevelMean[i] + 100*cfg.LowlevelStd[i]
		rawLow[i] = cfg.LowlevelMean[i] - 100*cfg.LowlevelStd[i]
	}
	high, err := model.Standardise(rawHigh)
	if err != nil {
		t.Fatalf("Standardise: %v", err)
	}
	low, err := model.Standardise(rawLow)
	if err != nil {
		t.Fatalf("Standardise: %v", err)
	}
	for i := range high {
		if high[i] != 10 || low[i] != -10 {
			t.Fatalf("clip[%d] = %v / %v, want 10 / -10", i, high[i], low[i])
		}
	}
	vecHigh := make([]float32, len(cfg.VectorMean))
	vecLow := make([]float32, len(cfg.VectorMean))
	for i := range vecHigh {
		vecHigh[i] = cfg.VectorMean[i] + 100*cfg.VectorStd[i]
		vecLow[i] = cfg.VectorMean[i] - 100*cfg.VectorStd[i]
	}
	vh, err := model.StandardiseVectors(vecHigh)
	if err != nil {
		t.Fatalf("StandardiseVectors: %v", err)
	}
	vl, err := model.StandardiseVectors(vecLow)
	if err != nil {
		t.Fatalf("StandardiseVectors: %v", err)
	}
	for i := range vh {
		if vh[i] != 10 || vl[i] != -10 {
			t.Fatalf("vector clip[%d] = %v / %v, want 10 / -10", i, vh[i], vl[i])
		}
	}
}

func randomEmbeddingMatrix(rng *testRNG, rows, cols int) *Matrix {
	data := make([]float32, rows*cols)
	for i := range data {
		data[i] = rng.sym(2.0)
	}
	return &Matrix{Rows: rows, Cols: cols, Data: data}
}

func TestScoreIsDeterministicAndShaped(t *testing.T) {
	model := syntheticRanker(t)
	rng := newTestRNG(2)
	context := randomEmbeddingMatrix(rng, 3, DModel)
	candidates := randomEmbeddingMatrix(rng, 7, DModel)
	a, err := model.Score(context, candidates)
	if err != nil {
		t.Fatalf("Score: %v", err)
	}
	b, err := model.Score(context, candidates)
	if err != nil {
		t.Fatalf("Score: %v", err)
	}
	if len(a) != 7 {
		t.Fatalf("logits length = %d, want 7", len(a))
	}
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("score not deterministic at %d: %v != %v", i, a[i], b[i])
		}
	}
}

func TestOnlyNewestSixContextTracksCount(t *testing.T) {
	model := syntheticRanker(t)
	rng := newTestRNG(4)
	context := randomEmbeddingMatrix(rng, 7, DModel)
	candidates := randomEmbeddingMatrix(rng, 5, DModel)
	full, err := model.Score(context, candidates)
	if err != nil {
		t.Fatalf("Score: %v", err)
	}
	lastSix := &Matrix{Rows: NCtx, Cols: DModel, Data: context.Data[(7-NCtx)*DModel:]}
	truncated, err := model.Score(lastSix, candidates)
	if err != nil {
		t.Fatalf("Score truncated: %v", err)
	}
	for i := range full {
		if full[i] != truncated[i] {
			t.Fatalf("logit %d differs: %v != %v", i, full[i], truncated[i])
		}
	}
}

func TestEmptyContextRaisesNoContext(t *testing.T) {
	model := syntheticRanker(t)
	empty := &Matrix{Rows: 0, Cols: DModel}
	candidates := &Matrix{Rows: 2, Cols: DModel, Data: make([]float32, 2*DModel)}
	_, err := model.Score(empty, candidates)
	if err == nil {
		t.Fatal("expected NoContext")
	}
	if !errors.Is(err, ErrNoContext) {
		t.Fatalf("error = %v, want ErrNoContext", err)
	}
	var noContext *NoContextError
	if !errors.As(err, &noContext) {
		t.Fatalf("error %T is not NoContext", err)
	}
	var rankerErr *RankerError
	if !errors.As(err, &rankerErr) {
		t.Fatalf("NoContext does not unwrap to RankerError")
	}
}

func TestChunkingIsExact(t *testing.T) {
	model := syntheticRanker(t)
	rng := newTestRNG(5)
	context := randomEmbeddingMatrix(rng, 2, DModel)
	candidates := randomEmbeddingMatrix(rng, 11, DModel)
	whole, err := model.ScoreChunk(context, candidates, 1000)
	if err != nil {
		t.Fatalf("ScoreChunk whole: %v", err)
	}
	chunked, err := model.ScoreChunk(context, candidates, 3)
	if err != nil {
		t.Fatalf("ScoreChunk chunked: %v", err)
	}
	if diff := maxAbsDiff(whole, chunked); diff > 1e-5 {
		t.Fatalf("chunking max abs diff = %g, want <= 1e-5", diff)
	}
}

func TestFloat16CandidatesAreAccepted(t *testing.T) {
	model := syntheticRanker(t)
	rng := newTestRNG(6)
	context := randomEmbeddingMatrix(rng, 4, DModel)
	candidates := randomEmbeddingMatrix(rng, 9, DModel)
	exact, err := model.Score(context, candidates)
	if err != nil {
		t.Fatalf("Score: %v", err)
	}
	bits := Float16FromFloat32(candidates.Data)
	half, err := MatrixFromFloat16(candidates.Rows, candidates.Cols, bits)
	if err != nil {
		t.Fatalf("MatrixFromFloat16: %v", err)
	}
	approx, err := model.Score(context, half)
	if err != nil {
		t.Fatalf("Score float16: %v", err)
	}
	if diff := maxAbsDiff(exact, approx); diff > 5e-3 {
		t.Fatalf("float16 max abs diff = %g, want <= 5e-3", diff)
	}
}

func TestVectorBlockChangesEmbedding(t *testing.T) {
	model := syntheticRanker(t)
	low := make([]float32, model.LowDim())
	zeroVec := make([]float32, model.VectorDim())
	oneVec := make([]float32, model.VectorDim())
	for i := range oneVec {
		oneVec[i] = 1
	}
	zero, err := model.Encode(low, 2000, zeroVec)
	if err != nil {
		t.Fatalf("Encode zero: %v", err)
	}
	one, err := model.Encode(low, 2000, oneVec)
	if err != nil {
		t.Fatalf("Encode one: %v", err)
	}
	if diff := maxAbsDiff(zero, one); diff == 0 {
		t.Fatal("changing the vector block did not change the embedding")
	}
}

func TestRankerShapeChecks(t *testing.T) {
	model := syntheticRanker(t)
	if _, err := model.Encode(make([]float32, model.LowDim()), 2000,
		make([]float32, model.VectorDim()-1)); err == nil {
		t.Fatal("wrong vector width did not raise")
	} else {
		var rankerErr *RankerError
		if !errors.As(err, &rankerErr) {
			t.Fatalf("wrong vector width error type = %T", err)
		}
	}
	low, err := NewMatrix(2, model.LowDim(), make([]float32, 2*model.LowDim()))
	if err != nil {
		t.Fatal(err)
	}
	vec, err := NewMatrix(1, model.VectorDim(), make([]float32, model.VectorDim()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := model.EncodeBatch(low, []int{2000, 2001}, vec); err == nil {
		t.Fatal("mismatched vector rows did not raise")
	} else {
		var rankerErr *RankerError
		if !errors.As(err, &rankerErr) {
			t.Fatalf("mismatched rows error type = %T", err)
		}
	}
	badContext := &Matrix{Rows: 1, Cols: 3, Data: []float32{1, 2, 3}}
	candidates := &Matrix{Rows: 1, Cols: DModel}
	if _, err := model.Score(badContext, candidates); err == nil {
		t.Fatal("bad context shape did not raise")
	} else {
		var rankerErr *RankerError
		if !errors.As(err, &rankerErr) {
			t.Fatalf("bad context error type = %T", err)
		}
	}
	if _, err := model.Encode(make([]float32, model.LowDim()-1), 2000,
		make([]float32, model.VectorDim())); err == nil {
		t.Fatal("bad lowlevel width did not raise")
	}
}

func TestLoadRanker(t *testing.T) {
	dir := t.TempDir()
	if _, err := LoadRanker(dir); err == nil {
		t.Fatal("LoadRanker on an empty directory did not fail")
	} else {
		var missing *MissingWeightsError
		if !errors.As(err, &missing) {
			t.Fatalf("missing ranker error type = %T: %v", err, err)
		}
	}

	badDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badDir, ConfigFile),
		[]byte(`{"schema":"ranker-9"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	writeSafetensors(t, filepath.Join(badDir, WeightsFile), map[string]*Tensor{
		"dummy": {Shape: []int{1}, Data: []float32{0}},
	}, "F32")
	if _, err := LoadRanker(badDir); err == nil {
		t.Fatal("unsupported ranker schema did not fail")
	} else {
		var unsupported *UnsupportedSchemaError
		if !errors.As(err, &unsupported) {
			t.Fatalf("unsupported ranker error type = %T: %v", err, err)
		}
	}

	goodDir := t.TempDir()
	cfg := `{
		"model": {"n_ctx": 6, "d_model": 256, "nhead": 4, "low_dim": 2, "vector_dim": 1},
		"lowlevel_mean": [0, 0], "lowlevel_std": [1, 1],
		"vector_mean": [0], "vector_std": [1],
		"vector_columns": ["v0"], "lowlevel_columns": ["a", "b"],
		"year_mean": 2000, "year_std": 15
	}`
	if err := os.WriteFile(filepath.Join(goodDir, ConfigFile), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	writeSafetensors(t, filepath.Join(goodDir, WeightsFile), map[string]*Tensor{
		"pos_emb.weight": {Shape: []int{NCtx, DModel}, Data: make([]float32, NCtx*DModel)},
	}, "F32")
	loaded, err := LoadRanker(goodDir)
	if err != nil {
		t.Fatalf("LoadRanker valid: %v", err)
	}
	if loaded.LowDim() != 2 || loaded.VectorDim() != 1 {
		t.Fatalf("loaded dims = %d/%d, want 2/1", loaded.LowDim(), loaded.VectorDim())
	}
	if fmt.Sprint(loaded.VectorColumns()) != "[v0]" {
		t.Fatalf("loaded vector columns = %v", loaded.VectorColumns())
	}
}

func BenchmarkRankerScore(b *testing.B) {
	model, err := NewRanker(syntheticRankerConfig(), syntheticRankerWeights())
	if err != nil {
		b.Fatal(err)
	}
	rng := newTestRNG(42)
	context := randomEmbeddingMatrix(rng, NCtx, DModel)
	candidates := randomEmbeddingMatrix(rng, 64, DModel)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := model.Score(context, candidates); err != nil {
			b.Fatal(err)
		}
	}
}
