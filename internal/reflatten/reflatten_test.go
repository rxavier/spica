package reflatten

import (
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/store"
)

func TestMissingExtractDirFailsBeforeResettingDims(t *testing.T) {
	oldState, oldExtract := config.StateDir, config.ExtractDir
	config.StateDir = t.TempDir()
	config.ExtractDir = filepath.Join(config.StateDir, "missing-extract")
	t.Cleanup(func() {
		config.StateDir, config.ExtractDir = oldState, oldExtract
	})
	conn, err := features.Connect("", true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := features.RegisterDimensions(conn, []string{"ll_x"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(0, true, nil); err == nil {
		t.Fatal("missing extract dir succeeded")
	}
	dims, err := store.Dims(conn, features.Low)
	if err != nil || len(dims) != 1 || dims[0] != "ll_x" {
		t.Fatalf("dimensions after failed reset-dims = %v, %v", dims, err)
	}
}

func writeDump(t *testing.T, dir, md5 string, replayGain float64) {
	t.Helper()
	lowlevel := map[string]any{
		"rhythm":    map[string]any{"bpm": 120.0},
		"mfcc":      map[string]any{"mean": floatArray(13)},
		"gfcc":      map[string]any{"mean": floatArray(13)},
		"barkbands": map[string]any{"mean": floatArray(27)},
		"erbbands":  map[string]any{"mean": floatArray(40)},
		"melbands":  map[string]any{"mean": floatArray(40)},
	}
	doc := map[string]any{
		"lowlevel": lowlevel,
		"metadata": map[string]any{"audio_properties": map[string]any{"replay_gain": replayGain}},
	}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, md5[:2]), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, md5[:2], md5+".json.gz"))
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	if _, err := gz.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func floatArray(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = float64(i)
	}
	return out
}

func TestReplayGainSurvivesRebuild(t *testing.T) {
	oldState, oldExtract := config.StateDir, config.ExtractDir
	config.StateDir = t.TempDir()
	config.ExtractDir = filepath.Join(config.StateDir, "extract")
	t.Cleanup(func() {
		config.StateDir, config.ExtractDir = oldState, oldExtract
	})
	conn, err := features.Connect("", true, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InsertFeature(conn, store.Feature{
		TrackID: "t1", AudioMD5: "abcdef01", Version: features.FeatureVersion,
		Lowlevel: []byte{0, 0, 0, 0}, Vectors: []byte{0, 0, 0, 0},
	}); err != nil {
		t.Fatal(err)
	}
	writeDump(t, config.ExtractDir, "abcdef01", -7.5)
	result, err := rebuildFeatures(conn, 0, false, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if result.Features != 1 {
		t.Fatalf("features rebuilt = %d, want 1", result.Features)
	}
	row, err := store.FeatureRow(conn, "t1")
	if err != nil || row == nil {
		t.Fatalf("feature row = %v, %v", row, err)
	}
	if row.ReplayGain == nil || *row.ReplayGain != -7.5 {
		t.Fatalf("replay gain = %v, want -7.5", row.ReplayGain)
	}
	_ = conn.Close()
}
