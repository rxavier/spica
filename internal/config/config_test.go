package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestEnvTruthyMatchesPythonForms(t *testing.T) {
	for _, v := range []string{"1", "true", "on", "yes", ""} {
		t.Setenv("SPICA_TEST", v)
		if !envTruthy("SPICA_TEST", "1", true) {
			t.Fatalf("truthy %q", v)
		}
	}
	for _, v := range []string{"0", "false", "no", "off", " FALSE "} {
		t.Setenv("SPICA_TEST", v)
		if envTruthy("SPICA_TEST", "1", true) {
			t.Fatalf("falsy %q", v)
		}
		if envTruthy("SPICA_TEST", "0", false) {
			t.Fatalf("indexable truthy %q", v)
		}
	}
	t.Setenv("SPICA_TEST", "")
	if envTruthy("SPICA_TEST", "0", false) {
		t.Fatal("indexable empty must be false")
	}
}

func TestStationParsingCoercionsAndDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stations.json")
	raw := map[string]any{"stations": []any{
		map[string]any{
			"id": "a", "name": "A",
			"always_pick": nil, "penalize_year": nil,
			"pick_k": "7", "pick_temperature": "1.25",
			"streams":        []any{map[string]any{"codec": "opus"}, "mp3", "bogus"},
			"tags":           []any{" Indie ", nil, "indie", "Post-Punk"},
			"include_tracks": []any{" t1 ", "", "t1", "t2", "t3"},
			"exclude_tracks": []any{"t2", "t2"},
		},
	}}
	data, _ := json.Marshal(raw)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	stations, err := LoadStations(path)
	if err != nil {
		t.Fatal(err)
	}
	st := stations[0]
	if st.AlwaysPickVal || st.PenalizeYearVal {
		t.Fatalf("null booleans must be false: always=%v year=%v", st.AlwaysPickVal, st.PenalizeYearVal)
	}
	if st.PickK != 7 || st.PickTemperature != 1.25 {
		t.Fatalf("numeric coercion: k=%d temp=%v", st.PickK, st.PickTemperature)
	}
	if len(st.Streams) != 2 || st.Streams[0] != "mp3" || st.Streams[1] != "opus" {
		t.Fatalf("streams: %v", st.Streams)
	}
	if len(st.Tags) != 2 || st.Tags[0] != "Indie" || st.Tags[1] != "Post-Punk" {
		t.Fatalf("tags: %v", st.Tags)
	}
	if len(st.IncludeTracks) != 2 || st.IncludeTracks[0] != "t1" || st.IncludeTracks[1] != "t3" {
		t.Fatalf("include_tracks normalize: %v", st.IncludeTracks)
	}
	if len(st.ExcludeTracks) != 1 || st.ExcludeTracks[0] != "t2" {
		t.Fatalf("exclude_tracks normalize: %v", st.ExcludeTracks)
	}
	if got := (&Station{ID: "x"}).Mount(); got != "/x.mp3" {
		t.Fatalf("empty stream set Mount()=%q", got)
	}
}
