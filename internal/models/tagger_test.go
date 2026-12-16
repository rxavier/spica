package models

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func baseTaggerConfig() TaggerConfig {
	targetMean := make([]float32, len(Targets))
	targetStd := make([]float32, len(Targets))
	for i := range targetStd {
		targetStd[i] = 1
	}
	return TaggerConfig{
		FeatureColumns: []string{"a"},
		Targets:        append([]string(nil), Targets...),
		FeatureMean:    []float32{0},
		FeatureStd:     []float32{1},
		TargetMean:     targetMean,
		TargetStd:      targetStd,
	}
}

func TestTaggerMatchesNumPyFixture(t *testing.T) {
	model := syntheticTagger(t)
	rng := newTestRNG(8)
	data := make([]float32, 5*7)
	for i := range data {
		data[i] = rng.sym(8.0)
	}
	features, err := NewMatrix(5, 7, data)
	if err != nil {
		t.Fatal(err)
	}
	scores, err := model.Score(features)
	if err != nil {
		t.Fatalf("Score: %v", err)
	}
	want := readFloat32File(t, testFixture(t, "tagger_scores.f32"))
	if len(scores.Data) != len(want) {
		t.Fatalf("scores size = %d, want %d", len(scores.Data), len(want))
	}
	if diff := maxAbsDiff(scores.Data, want); diff > 1e-4 {
		t.Fatalf("tagger scores max abs diff = %g, want <= 1e-4", diff)
	} else {
		t.Logf("tagger scores max abs diff = %g", diff)
	}
	for i := 0; i < scores.Rows; i++ {
		row := scores.Row(i)
		for j := 0; j < len(Targets); j++ {
			if math.IsNaN(float64(row[j])) || math.IsInf(float64(row[j]), 0) {
				t.Fatalf("tag[%d,%d] is not finite", i, j)
			}
			if UnitTargets[Targets[j]] && (row[j] < 0 || row[j] > 1) {
				t.Fatalf("unit tag %s = %v outside [0,1]", Targets[j], row[j])
			}
		}
	}
}

func TestTaggerOneReadsOnlyTheScalarBlock(t *testing.T) {
	model, err := NewTagger(baseTaggerConfig(), Weights{})
	if err != nil {
		t.Fatalf("NewTagger: %v", err)
	}
	out, err := model.Select([]float32{2}, []string{"ll_a"},
		[]float32{9}, []string{"v0"})
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if len(out) != 1 || out[0] != 2 {
		t.Fatalf("Select = %v, want [2]", out)
	}
}

func TestTaggerTwoRequiresAndAppendsVectorBlock(t *testing.T) {
	cfg := baseTaggerConfig()
	cfg.VectorColumns = []string{"v0"}
	cfg.VectorMean = []float32{0}
	cfg.VectorStd = []float32{1}
	model, err := NewTagger(cfg, Weights{})
	if err != nil {
		t.Fatalf("NewTagger: %v", err)
	}
	if _, err := model.Select([]float32{2}, []string{"ll_a"}, nil, nil); err == nil {
		t.Fatal("tagger-2 select without vectors did not fail")
	}
	if _, err := model.Select([]float32{2}, []string{"ll_a"},
		[]float32{3}, nil); err == nil {
		t.Fatal("tagger-2 select without vector_dims did not fail")
	}
	out, err := model.Select([]float32{2}, []string{"ll_a"},
		[]float32{3}, []string{"v0"})
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if len(out) != 2 || out[0] != 2 || out[1] != 3 {
		t.Fatalf("Select = %v, want [2 3]", out)
	}
}

func TestDeclaredSchemaMustMatchConfigShape(t *testing.T) {
	cfg := baseTaggerConfig()
	cfg.Schema = "tagger-1"
	cfg.VectorColumns = []string{"v0"}
	cfg.VectorMean = []float32{0}
	cfg.VectorStd = []float32{1}
	if _, err := NewTagger(cfg, Weights{}); err == nil {
		t.Fatal("tagger-1 with vector_columns did not fail")
	} else {
		var unsupported *UnsupportedSchemaError
		if errors.As(err, &unsupported) {
			t.Fatalf("expected a shape mismatch, got UnsupportedSchema: %v", err)
		}
	}
	cfg = baseTaggerConfig()
	cfg.Schema = "tagger-2"
	if _, err := NewTagger(cfg, Weights{}); err == nil {
		t.Fatal("tagger-2 without vector_columns did not fail")
	}
}

func TestTaggerWeightsWidthMustMatchColumns(t *testing.T) {
	cfg := baseTaggerConfig()
	cfg.VectorColumns = []string{"v0"}
	cfg.VectorMean = []float32{0}
	cfg.VectorStd = []float32{1}
	bad := Weights{"net.0.weight": &Tensor{Shape: []int{4, 3}, Data: make([]float32, 12)}}
	if _, err := NewTagger(cfg, bad); err == nil {
		t.Fatal("weights with the wrong input width did not fail")
	}
	good := Weights{"net.0.weight": &Tensor{Shape: []int{4, 2}, Data: make([]float32, 8)}}
	if _, err := NewTagger(cfg, good); err != nil {
		t.Fatalf("weights with the right width failed: %v", err)
	}
}

func TestUnknownTaggerContractIsRefused(t *testing.T) {
	cfg := baseTaggerConfig()
	cfg.Schema = "tagger-9"
	if _, err := NewTagger(cfg, Weights{}); err == nil {
		t.Fatal("unknown tagger contract did not fail")
	} else {
		var unsupported *UnsupportedSchemaError
		if !errors.As(err, &unsupported) {
			t.Fatalf("unknown tagger contract error type = %T: %v", err, err)
		}
	}
	if _, err := RequireSchema(KindRanker, map[string]any{"schema": "ranker-9"}); err == nil {
		t.Fatal("unknown ranker contract did not fail")
	} else {
		var unsupported *UnsupportedSchemaError
		if !errors.As(err, &unsupported) {
			t.Fatalf("unknown ranker contract error type = %T: %v", err, err)
		}
	}
}

func TestTaggerSelectErrors(t *testing.T) {
	cfg := baseTaggerConfig()
	cfg.VectorColumns = []string{"v0"}
	cfg.VectorMean = []float32{0}
	cfg.VectorStd = []float32{1}
	model, err := NewTagger(cfg, Weights{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := model.Select([]float32{1}, []string{"nope"}, nil, nil); err == nil {
		t.Fatal("missing scalar descriptor did not fail")
	}
	if _, err := model.Select([]float32{1}, []string{"ll_a"},
		[]float32{1}, []string{"nope"}); err == nil {
		t.Fatal("missing vector descriptor did not fail")
	}
	if _, err := model.Score(&Matrix{Rows: 1, Cols: 1, Data: []float32{1}}); err == nil {
		t.Fatal("score with the wrong column count did not fail")
	}
}

func TestScoreLowMatchesSelectAndScore(t *testing.T) {
	model := syntheticTagger(t)
	lowlevel := []float32{1, 2, 3, 4, 5}
	dims := []string{"x", "ll_d", "ll_a", "ll_c", "ll_b"}
	vectors := []float32{6, 7, 8, 9}
	vectorDims := []string{"z", "v2", "v0", "v1"}
	got, err := model.ScoreLow(lowlevel, dims, vectors, vectorDims)
	if err != nil {
		t.Fatalf("ScoreLow: %v", err)
	}
	selected, err := model.Select(lowlevel, dims, vectors, vectorDims)
	if err != nil {
		t.Fatal(err)
	}
	wantOrder := []float32{3, 5, 4, 2, 8, 9, 7}
	for i := range wantOrder {
		if selected[i] != wantOrder[i] {
			t.Fatalf("selected[%d] = %v, want %v", i, selected[i], wantOrder[i])
		}
	}
	m, err := NewMatrix(1, len(selected), selected)
	if err != nil {
		t.Fatal(err)
	}
	want, err := model.Score(m)
	if err != nil {
		t.Fatal(err)
	}
	for i := range got {
		if got[i] != want.Data[i] {
			t.Fatalf("ScoreLow[%d] = %v, want %v", i, got[i], want.Data[i])
		}
	}
}

func TestLoadTagger(t *testing.T) {
	dir := t.TempDir()
	if _, err := LoadTagger(dir); err == nil {
		t.Fatal("LoadTagger on an empty directory did not fail")
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LoadTagger missing error %v does not wrap os.ErrNotExist", err)
	}

	goodDir := t.TempDir()
	cfg := `{
		"schema": "tagger-1",
		"feature_columns": ["a"],
		"targets": ["valence", "energy", "danceability", "instrumentalness",
			"acousticness", "speechiness", "liveness", "tempo", "loudness"],
		"feature_mean": [0], "feature_std": [1],
		"target_mean": [0,0,0,0,0,0,0,0,0],
		"target_std": [1,1,1,1,1,1,1,1,1]
	}`
	if err := os.WriteFile(filepath.Join(goodDir, ConfigFile), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	writeSafetensors(t, filepath.Join(goodDir, WeightsFile), map[string]*Tensor{
		"net.0.weight": {Shape: []int{2, 1}, Data: []float32{1, 2}},
	}, "F32")
	loaded, err := LoadTagger(goodDir)
	if err != nil {
		t.Fatalf("LoadTagger valid: %v", err)
	}
	if loaded.Schema != "tagger-1" || len(loaded.FeatureColumns) != 1 ||
		loaded.FeatureColumns[0] != "a" {
		t.Fatalf("unexpected loaded tagger: schema=%q columns=%v",
			loaded.Schema, loaded.FeatureColumns)
	}
}

func BenchmarkTaggerScore(b *testing.B) {
	tagger := syntheticTaggerForBenchmark()
	rng := newTestRNG(43)
	data := make([]float32, 512*7)
	for i := range data {
		data[i] = rng.sym(2.0)
	}
	features, err := NewMatrix(512, 7, data)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := tagger.Score(features); err != nil {
			b.Fatal(err)
		}
	}
}

func syntheticTaggerForBenchmark() *Tagger {
	check := func(err error) {
		if err != nil {
			panic(err)
		}
	}
	wrng := newTestRNG(6)
	weights := Weights{}
	addLinear(wrng, weights, "net.0", 5, 7)
	addLinear(wrng, weights, "net.3", 4, 5)
	addLinear(wrng, weights, "net.6", 9, 4)
	srng := newTestRNG(7)
	featureMean := make([]float32, 4)
	for i := range featureMean {
		featureMean[i] = srng.sym(0.5)
	}
	featureStd := make([]float32, 4)
	for i := range featureStd {
		featureStd[i] = srng.std()
	}
	vectorMean := make([]float32, 3)
	for i := range vectorMean {
		vectorMean[i] = srng.sym(0.5)
	}
	vectorStd := make([]float32, 3)
	for i := range vectorStd {
		vectorStd[i] = srng.std()
	}
	targetMean := make([]float32, 9)
	for i := range targetMean {
		targetMean[i] = srng.sym(0.5)
	}
	targetStd := make([]float32, 9)
	for i := range targetStd {
		targetStd[i] = srng.std()
	}
	clip := 2.5
	tagger, err := NewTagger(TaggerConfig{
		Schema:         "tagger-2",
		FeatureColumns: []string{"a", "b", "c", "d"},
		VectorColumns:  []string{"v0", "v1", "v2"},
		Targets:        append([]string(nil), Targets...),
		FeatureMean:    featureMean,
		FeatureStd:     featureStd,
		VectorMean:     vectorMean,
		VectorStd:      vectorStd,
		Clip:           &clip,
		TargetMean:     targetMean,
		TargetStd:      targetStd,
	}, weights)
	check(err)
	return tagger
}
