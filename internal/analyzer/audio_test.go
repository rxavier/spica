package analyzer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFlattenScalars(t *testing.T) {
	doc := map[string]any{
		"lowlevel": map[string]any{
			"barkbands_crest": map[string]any{"dmean": 1.5},
		},
		"rhythm": map[string]any{"bpm": 120.0},
		"tag":    "not a number",
		"flag":   true,
		"vector": []any{1.0, 2.0},
	}
	names, values, err := Flatten(doc)
	if err != nil {
		t.Fatal(err)
	}
	wantNames := []string{"ll_lowlevel_barkbands_crest_dmean", "ll_rhythm_bpm"}
	if len(names) != 2 || names[0] != wantNames[0] || names[1] != wantNames[1] {
		t.Fatalf("names %v", names)
	}
	if values[0] != 1.5 || values[1] != 120.0 {
		t.Fatalf("values %v", values)
	}
}

func TestVectorNames(t *testing.T) {
	names := VectorNames()
	if len(names) != 133 {
		t.Fatalf("got %d", len(names))
	}
	if names[0] != "mfcc_00" || names[len(names)-1] != "melbands_39" {
		t.Fatalf("bad bounds %s %s", names[0], names[len(names)-1])
	}
}

func TestCheckVersion(t *testing.T) {
	doc := map[string]any{"metadata": map[string]any{
		"version": map[string]any{"extractor": "music 1.0", "essentia": "2.1-beta2"},
	}}
	if err := CheckVersion(doc); err != nil {
		t.Fatal(err)
	}
	doc["metadata"].(map[string]any)["version"].(map[string]any)["essentia"] = "2.0"
	if err := CheckVersion(doc); err == nil {
		t.Fatal("expected version error")
	}
}

func TestPrepareAudioRejectsTraversalSuffix(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "track.bin")
	if err := os.WriteFile(path, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := PrepareAudio(path, "../../escape")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(got) != dir {
		t.Fatalf("PrepareAudio escaped the directory: %q", got)
	}
}

func TestDownloadHonoursContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	target := filepath.Join(t.TempDir(), "extractor.tar.gz")
	err := download(ctx, "http://127.0.0.1:1/unused", target, time.Second)
	if err == nil {
		t.Fatal("download with a cancelled context succeeded")
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("cancelled download left %s: %v", target, statErr)
	}
	entries, _ := os.ReadDir(filepath.Dir(target))
	if len(entries) != 0 {
		t.Fatalf("cancelled download left temp files: %v", entries)
	}
}

func TestDownloadHandlesServerErrorCleanly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusNotFound)
	}))
	defer srv.Close()
	target := filepath.Join(t.TempDir(), "extractor.tar.gz")
	if err := download(context.Background(), srv.URL, target, time.Second); err == nil {
		t.Fatal("404 download succeeded")
	}
	entries, _ := os.ReadDir(filepath.Dir(target))
	if len(entries) != 0 {
		t.Fatalf("failed download left temp files: %v", entries)
	}
}

func TestPrepareAudioSuffixAndID3(t *testing.T) {
	dir := t.TempDir()
	flacPath := dir + "/track.bin"
	// fLaC magic
	if err := os.WriteFile(flacPath, []byte("fLaCxxxx"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := PrepareAudio(flacPath, "")
	if err != nil || got != dir+"/track.flac" {
		t.Fatalf("got %q %v", got, err)
	}
	// ID3v2 header (size 3) followed by fLaC
	id3 := append([]byte{'I', 'D', '3', 4, 0, 0, 0, 0, 0, 3}, []byte("abc")...)
	id3 = append(id3, []byte("fLaCpayload")...)
	tagged := dir + "/tagged.flac"
	if err := os.WriteFile(tagged, id3, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = PrepareAudio(tagged, ".flac")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(got)
	if string(data) != "fLaCpayload" {
		t.Fatalf("stripped data %q at %s", data, got)
	}
}
