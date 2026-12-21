// Package gain turns a track's loudness measurement (EBU R128 integrated
// loudness and true peak from the worker's ffmpeg loudness scan) into one
// static gain toward the station target and writes it onto a request URI as
// Liquidsoap's liq_amplify annotation.
package gain

import (
	"math"
	"strconv"
	"strings"

	"github.com/rxavier/spica/internal/config"
)

// Measurement is a track's measured loudness: integrated LUFS and true peak
// in dBTP.
type Measurement struct {
	IntegratedLUFS float64
	TruePeakDBTP   float64
}

// Annotation is the Liquidsoap metadata key the mixer amplifies by.
const Annotation = "liq_amplify"

// DB returns the gain to add for a measurement. A positive gain is capped by
// the true-peak headroom below config.LoudnessPeakCeilingDB; cuts are not
// clamped and the target loudness decides them.
func DB(m *Measurement) *float64 {
	if !config.Loudness || m == nil ||
		math.IsNaN(m.IntegratedLUFS) || math.IsInf(m.IntegratedLUFS, 0) {
		return nil
	}
	gain := config.LoudnessTargetLUFS - m.IntegratedLUFS
	if math.IsNaN(m.TruePeakDBTP) || math.IsInf(m.TruePeakDBTP, 0) {
		// Unknown true peak: allow cuts, never a boost.
		if gain > 0 {
			gain = 0
		}
	} else {
		headroom := config.LoudnessPeakCeilingDB - m.TruePeakDBTP
		if gain > headroom {
			gain = headroom
		}
	}
	gain = round1(gain)
	return &gain
}

// Annotate puts the gain for a loudness measurement on a request URI in
// Liquidsoap's annotate format.
func Annotate(uri string, m *Measurement) string {
	gain := DB(m)
	if uri == "" || gain == nil {
		return uri
	}
	return "annotate:" + Annotation + `="` + format1(*gain) + ` dB":` + uri
}

// HandoffAnnotation marks a cue-in request as a synthetic off-air handoff so
// Liquidsoap can skip the crossfade from the parked old track.
const HandoffAnnotation = "liq_handoff"

// AutocueDisableAnnotation tells Liquidsoap's autocue resolver to skip a
// request. Fallback rotation tracks and synthetic handoffs carry it: a station
// that is off air must not decode audio to analyse a playlist it is not
// playing, and a listener joining an empty station must not wait for analysis.
const AutocueDisableAnnotation = "liq_disable_autocue"

func hasAnnotation(uri, key string) bool {
	if !strings.HasPrefix(uri, "annotate:") {
		return false
	}
	body := uri[len("annotate:"):]
	idx := strings.IndexByte(body, ':')
	if idx < 0 {
		return false
	}
	meta := body[:idx]
	return strings.HasPrefix(meta, key+"=") || strings.Contains(meta, ","+key+"=")
}

// WithAnnotations merges an annotate: metadata fragment into uri. The fragment
// is already in Liquidsoap's comma-separated key=value form (no quotes needed
// for bare floats; quote string values).
func WithAnnotations(uri, extra string) string {
	if uri == "" || extra == "" {
		return uri
	}
	return withAnnotations(uri, extra)
}

func withAnnotations(uri, extra string) string {
	if uri == "" {
		return uri
	}
	if strings.HasPrefix(uri, "annotate:") {
		body := uri[len("annotate:"):]
		if idx := strings.IndexByte(body, ':'); idx >= 0 {
			meta, rest := body[:idx], body[idx+1:]
			return "annotate:" + extra + "," + meta + ":" + rest
		}
	}
	return "annotate:" + extra + ":" + uri
}

// WithCue starts a request seconds into the track using liquidsoap's
// liq_cue_in annotation, merging into an existing annotate prefix when present.
func WithCue(uri string, seconds float64) string {
	if uri == "" {
		return uri
	}
	if seconds < 0 {
		seconds = 0
	}
	return withAnnotations(uri, "liq_cue_in="+format1(seconds))
}

// WithoutAutocue marks a request so Liquidsoap's autocue resolver leaves it
// alone. The fallback rotation keeps the fixed crossfade; the picker queue is
// where cue points and outro-aware crossfades apply.
func WithoutAutocue(uri string) string {
	if uri == "" || hasAnnotation(uri, AutocueDisableAnnotation) {
		return uri
	}
	return withAnnotations(uri, AutocueDisableAnnotation+`="1"`)
}

// WithHandoffCue is WithCue plus the handoff marker used by the mixer
// transition to cut straight to the new track instead of crossfading from the
// track that was parked while the station was off air. It also disables
// autocue explicitly: the handoff has to start immediately at the synthetic
// position and must not wait for a loudness analysis of the file.
func WithHandoffCue(uri string, seconds float64) string {
	if uri == "" {
		return uri
	}
	if seconds < 0 {
		seconds = 0
	}
	return withAnnotations(uri, "liq_cue_in="+format1(seconds)+","+
		AutocueDisableAnnotation+`="1",`+HandoffAnnotation+`="1"`)
}

// round1 mirrors Python's round(value, 1): correctly round the exact binary value
// to one decimal place, ties to even, and return the resulting float.
func round1(value float64) float64 {
	text := strconv.FormatFloat(value, 'f', 1, 64)
	rounded, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return value
	}
	return rounded
}

// format1 mirrors Python's f"{value:.1f}".
func format1(value float64) string {
	return strconv.FormatFloat(value, 'f', 1, 64)
}
