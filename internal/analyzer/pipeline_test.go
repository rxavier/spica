package analyzer

import (
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/features"
)

type fakeRanker struct {
	encodeCalls int
}

func (f *fakeRanker) Encode(low []float32, year int, vectors []float32) ([]float32, error) {
	f.encodeCalls++
	out := make([]float32, 256)
	for i := range out {
		out[i] = low[i%len(low)] + float32(year)
	}
	return out, nil
}
func (f *fakeRanker) LowlevelColumns() []string { return []string{"ll_lowlevel_f000"} }
func (f *fakeRanker) VectorColumns() []string   { return []string{"mfcc_00"} }

type fakeTagger struct{}

func (fakeTagger) ScoreLow(low []float32, dims []string, vec []float32, vectorDims []string) ([]float32, error) {
	return []float32{0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8, 0.9}, nil
}

func testDoc() map[string]any {
	vectors := map[string]any{}
	for group, n := range map[string]int{"mfcc": 13, "gfcc": 13, "barkbands": 27, "erbbands": 40, "melbands": 40} {
		arr := make([]any, n)
		for i := range arr {
			arr[i] = float64(i)
		}
		vectors[group] = map[string]any{"mean": arr}
	}
	low := map[string]any{}
	for i := 0; i < 377; i++ {
		low["f"+pad3(i)] = float64(i)
	}
	for k, v := range vectors {
		low[k] = v
	}
	return map[string]any{
		"lowlevel": low,
		"rhythm":   map[string]any{"bpm": 120.0},
		"metadata": map[string]any{
			"audio_properties": map[string]any{"length": 200.0, "replay_gain": -7.5},
			"version":          map[string]any{"extractor": "music 1.0", "essentia": "2.1-beta2"},
		},
	}
}

func pad3(i int) string {
	s := "000" + itoa(i)
	return s[len(s)-3:]
}

func TestAnalyzeStoresFeatureTagsAndEmbedding(t *testing.T) {
	dir := t.TempDir()
	oldState, oldExtract := config.StateDir, config.ExtractDir
	config.StateDir = dir
	config.ExtractDir = filepath.Join(dir, "extract")
	defer func() { config.StateDir, config.ExtractDir = oldState, oldExtract }()
	storeConn, err := features.Connect(filepath.Join(dir, "analysis.db"), true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer storeConn.Close()
	source := filepath.Join(dir, "track.bin")
	if err := os.WriteFile(source, []byte("audio bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	extractCalls := 0
	ranker := &fakeRanker{}
	an := &Analyzer{
		Binary: "fake", Ranker: ranker, Tagger: fakeTagger{}, Model: "model-1",
		TaggerVersion: "v1",
		RunExtractor: func(binary, audio, output string) (map[string]any, error) {
			extractCalls++
			return testDoc(), nil
		},
	}
	feature, err := an.Analyze(storeConn, TrackInfo{ID: "t1", Year: 1999}, source)
	if err != nil {
		t.Fatal(err)
	}
	if feature.TrackID != "t1" || feature.Year != 1999 || feature.ReplayGain == nil {
		t.Fatalf("bad feature %+v", feature)
	}
	if len(feature.Lowlevel) != 380 {
		t.Fatalf("lowlevel len %d", len(feature.Lowlevel))
	}
	stored, _ := features.Get(storeConn, "t1")
	if stored == nil || len(stored.Lowlevel) != 380 {
		t.Fatal("stored feature missing")
	}
	emb, err := features.EmbeddingsFor(storeConn, "model-1")
	if err != nil || len(emb.IDs) != 1 || emb.Width != 256 {
		t.Fatalf("embeddings %+v %v", emb, err)
	}
	// Duplicate audio reuses stored features without running the extractor again.
	if _, err := an.Analyze(storeConn, TrackInfo{ID: "t2", Year: 2004}, source); err != nil {
		t.Fatal(err)
	}
	if extractCalls != 1 {
		t.Fatalf("extractor ran %d times", extractCalls)
	}
	ranker2 := &fakeRanker{}
	if err := features.SaveEmbedding(storeConn, "t1", make([]float32, 256), "old", 1999); err != nil {
		t.Fatal(err)
	}
	n, err := EmbedPending(storeConn, ranker2, "model-1", 0)
	if err != nil || n != 1 {
		t.Fatalf("t1 needs re-embedding: n=%d err=%v", n, err)
	}
	if n, err := EmbedPending(storeConn, ranker2, "model-1", 0); err != nil || n != 0 {
		t.Fatalf("second pass should be empty: n=%d err=%v", n, err)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func TestDumpRawWritesGzipAndCleansUpFailure(t *testing.T) {
	oldExtract := config.ExtractDir
	config.ExtractDir = t.TempDir()
	defer func() { config.ExtractDir = oldExtract }()

	md5Hex := "abcdef0123456789"
	if err := dumpRaw(md5Hex, map[string]any{"ok": true}); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(config.ExtractDir, md5Hex[:2], md5Hex+".json.gz")
	f, err := os.Open(target)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.NewDecoder(gz).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got["ok"] != true {
		t.Fatalf("gzip payload = %#v", got)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	// A marshal failure must surface and leave no temp file behind.
	bad := "1234567890abcdef"
	if err := dumpRaw(bad, map[string]any{"bad": make(chan int)}); err == nil {
		t.Fatal("unexpected success for an unencodable document")
	}
	entries, err := os.ReadDir(filepath.Join(config.ExtractDir, bad[:2]))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp-") {
			t.Fatalf("temp dump left behind: %s", entry.Name())
		}
	}
}
