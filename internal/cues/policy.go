package cues

import (
	"strings"

	"github.com/rxavier/spica/internal/config"
)

// Cue presets exposed to station admins.
const (
	PresetOff        = "off"
	PresetGentle     = "gentle"
	PresetStandard   = "standard"
	PresetAggressive = "aggressive"
)

// Presets are accepted cue_preset values. An empty value means standard.
var Presets = []string{PresetOff, PresetGentle, PresetStandard, PresetAggressive}

// Policy is the complete set of cue thresholds and limits for one station.
// The default standard preset mirrors Liquidsoap 2.4.6 autocue's internal
// defaults, so stations with no policy set keep the current cue points.
type Policy struct {
	Preset string

	CueInThreshold  float64
	CueOutThreshold float64
	CrossThreshold  float64
	MaxOverlap      float64

	SustainedEndings        bool
	SustainedDropoff        float64
	SustainedSlope          float64
	SustainedMinDuration    float64
	SustainedThresholdLimit float64

	// Optional caps in seconds; 0 means no cap beyond the algorithm.
	MaxIntroTrim float64
	MaxOutroTrim float64
}

// StandardPolicy is Liquidsoap autocue's internal default policy.
func StandardPolicy() Policy {
	return Policy{
		Preset:                  PresetStandard,
		CueInThreshold:          -34.0,
		CueOutThreshold:         -42.0,
		CrossThreshold:          -7.0,
		MaxOverlap:              6.0,
		SustainedEndings:        true,
		SustainedDropoff:        15.0,
		SustainedSlope:          20.0,
		SustainedMinDuration:    1.0,
		SustainedThresholdLimit: 2.0,
	}
}

// PresetPolicy returns the named preset, falling back to standard.
func PresetPolicy(name string) Policy {
	p := StandardPolicy()
	switch strings.ToLower(strings.TrimSpace(name)) {
	case PresetOff:
		p.Preset = PresetOff
	case PresetGentle:
		p.Preset = PresetGentle
		p.CueInThreshold = -40.0
		p.CueOutThreshold = -50.0
		p.CrossThreshold = -9.0
	case PresetAggressive:
		p.Preset = PresetAggressive
		p.CueInThreshold = -24.0
		p.CueOutThreshold = -30.0
		p.CrossThreshold = -5.0
		p.MaxOverlap = 8.0
		p.SustainedEndings = false
	default:
		p.Preset = PresetStandard
	}
	return p
}

// PolicyFor resolves a station's preset plus its optional caps.
func PolicyFor(st *config.Station) Policy {
	if st == nil {
		return StandardPolicy()
	}
	p := PresetPolicy(st.CuePreset)
	if st.CueMaxOverlap > 0 {
		p.MaxOverlap = st.CueMaxOverlap
	}
	if st.CueMaxIntroTrim > 0 {
		p.MaxIntroTrim = st.CueMaxIntroTrim
	}
	if st.CueMaxOutroTrim > 0 {
		p.MaxOutroTrim = st.CueMaxOutroTrim
	}
	return p
}

// Disabled reports whether cueing is turned off for the station.
func (p Policy) Disabled() bool { return p.Preset == PresetOff }
