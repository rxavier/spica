// Package tags defines the tagger target columns and constants.
package tags

// Targets is the fixed order of tagger outputs stored in track_tags.
var Targets = []string{
	"valence", "energy", "danceability", "instrumentalness",
	"acousticness", "speechiness", "liveness", "tempo", "loudness",
}

// ReliableTargets are the tagger outputs that transfer well enough to filter on.
var ReliableTargets = []string{
	"valence", "energy", "danceability", "instrumentalness",
	"acousticness", "speechiness", "loudness",
}

// Target maps a target name to its column index.
var Target = map[string]int{
	"valence": 0, "energy": 1, "danceability": 2, "instrumentalness": 3,
	"acousticness": 4, "speechiness": 5, "liveness": 6, "tempo": 7, "loudness": 8,
}

const InstrumentalMax = 0.8

// Instrumental reports whether values clear the fixed instrumental cutoff.
func Instrumental(values []float32) bool {
	return values != nil && len(values) > Target["instrumentalness"] &&
		values[Target["instrumentalness"]] >= InstrumentalMax
}
