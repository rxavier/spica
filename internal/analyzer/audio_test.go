package analyzer

import (
	"os"
	"testing"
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
