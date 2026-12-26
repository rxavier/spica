package simulate

import (
	"path/filepath"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/navidrome"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/tags"
)

type constantScorer struct{}

func (constantScorer) Score(context [][]float32, candidates [][]float32, chunk int) ([]float32, error) {
	out := make([]float32, len(candidates))
	for i := range out {
		out[i] = 1
	}
	return out, nil
}

func TestRunReportsStyleMetricsWithSeededHistory(t *testing.T) {
	dir := t.TempDir()
	oldState, oldAnalysis := config.StateDir, config.Analysis
	oldRankerModel, oldTaggerModel, oldLoadRanker := picker.RankerModelID, picker.TaggerModelID, picker.LoadRanker
	config.StateDir = dir
	config.Analysis = true
	picker.RankerModelID = func(string) (string, error) { return "rank-model", nil }
	picker.TaggerModelID = func(string) (string, error) { return "tag-model", nil }
	picker.LoadRanker = func(string) (picker.Scorer, error) { return constantScorer{}, nil }
	t.Cleanup(func() {
		config.StateDir, config.Analysis = oldState, oldAnalysis
		picker.RankerModelID, picker.TaggerModelID, picker.LoadRanker = oldRankerModel, oldTaggerModel, oldLoadRanker
	})

	conn, err := navidrome.Connect(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	rows := make([]model.Track, 12)
	for i := range rows {
		rows[i] = model.Track{
			ID: "t" + string(rune('a'+i)), URI: "http://n/" + string(rune('a'+i)),
			Title: "Title " + string(rune('a'+i)), Artist: "Artist " + string(rune('a'+i)),
			AlbumArtist: "Artist " + string(rune('a'+i)), AlbumID: "al" + string(rune('a'+i)),
			Genre: "Test", Year: 2000 + i%2, Duration: 200,
		}
	}
	if err := store.ReplaceTracks(conn, rows); err != nil {
		t.Fatal(err)
	}
	feat, err := features.Connect(filepath.Join(dir, "analysis.db"), true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer feat.Close()
	for _, row := range rows {
		if err := features.SaveEmbedding(feat, row.ID, []float32{1, 0.5}, "rank-model", row.Year); err != nil {
			t.Fatal(err)
		}
		if err := features.SaveTags(feat, row.ID, [tags.TargetCount]float32{
			0.5, 0.5, 0.5, 0.1, 0.5, 0.5,
		}, features.TagVersion("tag-model")); err != nil {
			t.Fatal(err)
		}
	}

	station := &config.Station{
		ID: "s", Name: "S", PickMode: "topk", PickK: 4, PickTemperature: 0.5,
		IncludeGenres: []string{"Test"}, PenalizeArtistVal: true, PreventStyleAnchoringVal: true,
	}
	result, err := Run(station, picker.NewLibrary(conn), options{
		steps: 20, seed: 7, start: []string{"ta", "tb"}, chain: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result["steps"] != 20 {
		t.Fatalf("steps = %v", result["steps"])
	}
	for _, key := range []string{
		"tag_movement_consecutive", "year_movement_consecutive",
		"style_penalized_picks", "year_penalized_picks",
		"style_escape_fires", "year_escape_fires",
	} {
		if _, ok := result[key]; !ok {
			t.Fatalf("missing %s in report", key)
		}
	}
	if result["year_penalized_picks"].(int) == 0 {
		t.Fatal("year budget should penalize seeded repeats")
	}
}
