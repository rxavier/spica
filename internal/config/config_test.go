package config

import (
	"encoding/json"
	"fmt"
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

func TestEmptyEnvUsesDefaultAndBadNumbersFallBack(t *testing.T) {
	t.Setenv("SPICA_TEST", "")
	if got := env("SPICA_TEST", "fallback"); got != "fallback" {
		t.Fatalf("empty env = %q", got)
	}
	t.Setenv("SPICA_TEST", "not-a-number")
	if got := envInt("SPICA_TEST", 7); got != 7 {
		t.Fatalf("bad int = %d", got)
	}
	if got := envFloat("SPICA_TEST", 1.5); got != 1.5 {
		t.Fatalf("bad float = %v", got)
	}
}

func TestStationParsingCoercionsAndDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stations.json")
	raw := map[string]any{"stations": []any{
		map[string]any{
			"id": "a", "name": "A",
			"always_pick": nil,
			"pick_k":      "7", "pick_temperature": "1.25",
			"streams":        []any{map[string]any{"codec": "opus"}, "mp3", "bogus"},
			"tags":           []any{" Indie ", nil, "indie", "Post-Punk"},
			"include_genres": []any{"Rock"}, "exclude_genres": []any{"Pop"},
			"include_artists": []any{"Alpha"}, "exclude_artists": []any{"Beta"},
			"include_albums": []any{"alb1", "alb2"}, "exclude_albums": []any{"alb2"},
			"year_from": "1990", "year_to": nil,
			"max_duration": 0, "min_duration": nil,
			"min_popularity": "10.5", "max_popularity": "90.25",
			"tag_ranges": map[string]any{
				"valence":  map[string]any{"min": "0.2", "max": 0.8},
				"loudness": map[string]any{"min": -3, "max": -10},
				"bogus":    map[string]any{"min": 0.1},
			},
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
	if st.AlwaysPickVal {
		t.Fatalf("null booleans must be false: always=%v", st.AlwaysPickVal)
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
	if fmt.Sprint(st.IncludeGenres) != "[Rock]" || fmt.Sprint(st.ExcludeGenres) != "[Pop]" ||
		fmt.Sprint(st.IncludeArtists) != "[Alpha]" || fmt.Sprint(st.ExcludeArtists) != "[Beta]" ||
		fmt.Sprint(st.IncludeAlbums) != "[alb1]" || fmt.Sprint(st.ExcludeAlbums) != "[alb2]" {
		t.Fatalf("genre/artist/album rules: genres=%v/%v artists=%v/%v albums=%v/%v",
			st.IncludeGenres, st.ExcludeGenres, st.IncludeArtists, st.ExcludeArtists,
			st.IncludeAlbums, st.ExcludeAlbums)
	}
	if st.YearFrom == nil || *st.YearFrom != 1990 || st.YearTo != nil {
		t.Fatalf("year coercion: %v %v", st.YearFrom, st.YearTo)
	}
	if st.MinDuration != nil || st.MaxDuration == nil || *st.MaxDuration != 0 {
		t.Fatalf("duration coercion: %v %v", st.MinDuration, st.MaxDuration)
	}
	if st.MinPopularity == nil || *st.MinPopularity != 10.5 || st.MaxPopularity == nil || *st.MaxPopularity != 90.25 {
		t.Fatalf("popularity coercion: %v %v", st.MinPopularity, st.MaxPopularity)
	}
	if r, ok := st.TagRanges["valence"]; !ok || r.Min == nil || *r.Min != 0.2 || r.Max == nil || *r.Max != 0.8 {
		t.Fatalf("valence range: %+v", st.TagRanges)
	}
	if r, ok := st.TagRanges["loudness"]; !ok || r.Min == nil || *r.Min != -10 || r.Max == nil || *r.Max != -3 {
		t.Fatalf("loudness range should swap bounds: %+v", st.TagRanges["loudness"])
	}
	if _, ok := st.TagRanges["bogus"]; ok {
		t.Fatalf("unknown tag range kept: %+v", st.TagRanges)
	}
	if len(st.IncludeTracks) != 2 || st.IncludeTracks[0] != "t1" || st.IncludeTracks[1] != "t3" {
		t.Fatalf("include_tracks normalize: %v", st.IncludeTracks)
	}
	if len(st.ExcludeTracks) != 1 || st.ExcludeTracks[0] != "t2" {
		t.Fatalf("exclude_tracks normalize: %v", st.ExcludeTracks)
	}
	legacy, err := StationFromMap(map[string]any{
		"id": "old", "name": "Old",
	})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(legacy.Streams) != "[mp3]" || fmt.Sprint(legacy.StreamSet) != "[mp3]" {
		t.Fatalf("missing streams should default to mp3: streams=%v stream_set=%v", legacy.Streams, legacy.StreamSet)
	}
	if got := (&Station{ID: "x"}).Mount(); got != "/x.mp3" {
		t.Fatalf("empty stream set Mount()=%q", got)
	}
}

func TestStyleAnchorDefaultsOnAndCanBeDisabled(t *testing.T) {
	on, err := StationFromMap(map[string]any{"id": "style-anchor"})
	if err != nil {
		t.Fatal(err)
	}
	if !on.PreventStyleAnchoringVal {
		t.Fatal("style anchoring should default on")
	}
	off, err := StationFromMap(map[string]any{"id": "style-anchor-off", "prevent_style_anchoring": false})
	if err != nil {
		t.Fatal(err)
	}
	if off.PreventStyleAnchoringVal {
		t.Fatal("explicit prevent_style_anchoring=false should disable it")
	}
}

func TestStationIDValidation(t *testing.T) {
	for _, id := range []string{"example", "a", "main", "synthetic-test", "a_b", "A1"} {
		if _, err := StationFromMap(map[string]any{"id": id}); err != nil {
			t.Errorf("valid station id %q rejected: %v", id, err)
		}
	}
	for _, id := range []string{"", "bad id", "x\"", "x\n", "../x", "x/y"} {
		if _, err := StationFromMap(map[string]any{"id": id}); err == nil {
			t.Errorf("unsafe station id %q accepted", id)
		}
	}
}

func TestCatalogArtistWeightDefaultsOffAndCanBeEnabled(t *testing.T) {
	off, err := StationFromMap(map[string]any{"id": "catalog-off"})
	if err != nil {
		t.Fatal(err)
	}
	if off.WeightArtistsByCatalogVal {
		t.Fatal("catalog artist weighting should default off")
	}
	on, err := StationFromMap(map[string]any{
		"id": "catalog-on", "weight_artists_by_catalog": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !on.WeightArtistsByCatalogVal {
		t.Fatal("explicit weight_artists_by_catalog=true should enable it")
	}
}
