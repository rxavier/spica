// Package tags defines the tagger target columns and constants.
package tags

// Target indexes in Targets and the track_tags columns.
const (
	TargetValence = iota
	TargetEnergy
	TargetDanceability
	TargetInstrumentalness
	TargetAcousticness
	TargetLoudness
	TargetCount
)

// Targets is the fixed order of tagger outputs stored in track_tags.
var Targets = func() []string {
	out := make([]string, TargetCount)
	out[TargetValence] = "valence"
	out[TargetEnergy] = "energy"
	out[TargetDanceability] = "danceability"
	out[TargetInstrumentalness] = "instrumentalness"
	out[TargetAcousticness] = "acousticness"
	out[TargetLoudness] = "loudness"
	return out
}()

// ReliableTargets are the tagger outputs exposed as station filters.
var ReliableTargets = []string{
	"valence", "energy", "danceability", "instrumentalness",
	"acousticness", "loudness",
}

// Target maps a target name to its column index.
var Target = func() map[string]int {
	out := make(map[string]int, len(Targets))
	for i, name := range Targets {
		out[name] = i
	}
	return out
}()

const InstrumentalMax = 0.8

// Instrumental reports whether values clear the fixed instrumental cutoff.
func Instrumental(values []float32) bool {
	return values != nil && len(values) > Target["instrumentalness"] &&
		values[Target["instrumentalness"]] >= InstrumentalMax
}
