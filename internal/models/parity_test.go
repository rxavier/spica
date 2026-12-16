package models

import (
	"encoding/json"
	"os"
	"testing"
)

type parityFixture struct {
	Low      []float32   `json:"low"`
	Vec      []float32   `json:"vec"`
	Year     int         `json:"year"`
	Emb      []float32   `json:"emb"`
	Ctx      [][]float32 `json:"ctx"`
	Cands    [][]float32 `json:"cands"`
	Logits   []float32   `json:"logits"`
	TagDims  []string    `json:"tag_dims"`
	TagVDims []string    `json:"tag_vdims"`
	TagLow   []float32   `json:"tag_low"`
	TagVec   []float32   `json:"tag_vec"`
	Tags     []float32   `json:"tags"`
}

// TestRealModelParity compares Go inference against a fixture produced by the
// Python reference on the published checkpoints. Set SPICA_PARITY_FIXTURE,
// SPICA_RANKER_DIR and SPICA_TAGGER_DIR to run it.
func TestRealModelParity(t *testing.T) {
	fixturePath := os.Getenv("SPICA_PARITY_FIXTURE")
	rankerDir := os.Getenv("SPICA_RANKER_DIR")
	taggerDir := os.Getenv("SPICA_TAGGER_DIR")
	if fixturePath == "" || rankerDir == "" || taggerDir == "" {
		t.Skip("parity fixture/model dirs not set")
	}
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	var fx parityFixture
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}
	ranker, err := LoadRanker(rankerDir)
	if err != nil {
		t.Fatal(err)
	}
	emb, err := ranker.Encode(fx.Low, fx.Year, fx.Vec)
	if err != nil {
		t.Fatal(err)
	}
	if d := maxAbsDiff(emb, fx.Emb); d > 1e-4 {
		t.Fatalf("embedding max abs diff %.6g", d)
	} else {
		t.Logf("emb diff %g", d)
	}
	ctx, err := MatrixFromRows(fx.Ctx)
	if err != nil {
		t.Fatal(err)
	}
	cands, err := MatrixFromRows(fx.Cands)
	if err != nil {
		t.Fatal(err)
	}
	logits, err := ranker.Score(ctx, cands)
	if err != nil {
		t.Fatal(err)
	}
	if d := maxAbsDiff(logits, fx.Logits); d > 1e-4 {
		t.Fatalf("logits max abs diff %.6g", d)
	} else {
		t.Logf("logits diff %g", d)
	}
	tagger, err := LoadTagger(taggerDir)
	if err != nil {
		t.Fatal(err)
	}
	tags, err := tagger.ScoreLow(fx.TagLow, fx.TagDims, fx.TagVec, fx.TagVDims)
	if err != nil {
		t.Fatal(err)
	}
	if d := maxAbsDiff(tags, fx.Tags); d > 1e-4 {
		t.Fatalf("tags max abs diff %.6g", d)
	} else {
		t.Logf("tags diff %g", d)
	}
	t.Logf("parity ok")
}

// BenchmarkRealRankerScore measures the published ranker on 100 candidates.
// Run with SPICA_PARITY_FIXTURE, SPICA_RANKER_DIR and SPICA_TAGGER_DIR set.
func BenchmarkRealRankerScore(b *testing.B) {
	rankerDir := os.Getenv("SPICA_RANKER_DIR")
	if rankerDir == "" {
		b.Skip("SPICA_RANKER_DIR not set")
	}
	ranker, err := LoadRanker(rankerDir)
	if err != nil {
		b.Fatal(err)
	}
	fixturePath := os.Getenv("SPICA_PARITY_FIXTURE")
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		b.Fatal(err)
	}
	var fx parityFixture
	if err := json.Unmarshal(raw, &fx); err != nil {
		b.Fatal(err)
	}
	ctx, _ := MatrixFromRows(fx.Ctx)
	cands, _ := MatrixFromRows(fx.Cands)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ranker.Score(ctx, cands); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRealRankerScore8192(b *testing.B) {
	rankerDir := os.Getenv("SPICA_RANKER_DIR")
	if rankerDir == "" {
		b.Skip("SPICA_RANKER_DIR not set")
	}
	ranker, err := LoadRanker(rankerDir)
	if err != nil {
		b.Fatal(err)
	}
	raw, err := os.ReadFile(os.Getenv("SPICA_PARITY_FIXTURE"))
	if err != nil {
		b.Fatal(err)
	}
	var fx parityFixture
	if err := json.Unmarshal(raw, &fx); err != nil {
		b.Fatal(err)
	}
	ctx, _ := MatrixFromRows(fx.Ctx)
	rows := make([][]float32, 0, 8192)
	for len(rows) < 8192 {
		rows = append(rows, fx.Cands...)
	}
	rows = rows[:8192]
	cands, _ := MatrixFromRows(rows)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ranker.Score(ctx, cands); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRealRankerEncode(b *testing.B) {
	rankerDir := os.Getenv("SPICA_RANKER_DIR")
	if rankerDir == "" {
		b.Skip("SPICA_RANKER_DIR not set")
	}
	ranker, err := LoadRanker(rankerDir)
	if err != nil {
		b.Fatal(err)
	}
	raw, err := os.ReadFile(os.Getenv("SPICA_PARITY_FIXTURE"))
	if err != nil {
		b.Fatal(err)
	}
	var fx parityFixture
	if err := json.Unmarshal(raw, &fx); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ranker.Encode(fx.Low, fx.Year, fx.Vec); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRealTaggerScore(b *testing.B) {
	taggerDir := os.Getenv("SPICA_TAGGER_DIR")
	if taggerDir == "" {
		b.Skip("SPICA_TAGGER_DIR not set")
	}
	tagger, err := LoadTagger(taggerDir)
	if err != nil {
		b.Fatal(err)
	}
	raw, err := os.ReadFile(os.Getenv("SPICA_PARITY_FIXTURE"))
	if err != nil {
		b.Fatal(err)
	}
	var fx parityFixture
	if err := json.Unmarshal(raw, &fx); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := tagger.ScoreLow(fx.TagLow, fx.TagDims, fx.TagVec, fx.TagVDims); err != nil {
			b.Fatal(err)
		}
	}
}
