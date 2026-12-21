package cues

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Cue is one track's computed Liquidsoap cue metadata.
type Cue struct {
	CueIn            float64
	CueOut           float64
	FadeIn           float64
	FadeOut          float64
	MaxStart         float64
	FadeOutStartNext float64
	FadeOutDelay     float64
}

// Compute ports Liquidsoap 2.4.6's internal autocue algorithm to Go. Keeping the
// exact step semantics matters: it is what makes the picker-side cues match the
// numbers the mixer's autocue produced.
func Compute(scan *Loudness, p Policy) (Cue, bool) {
	if scan == nil || len(scan.Momentary) < 2 || p.Disabled() || math.IsNaN(scan.Integrated) {
		return Cue{}, false
	}
	m := scan.Momentary
	n := len(m)
	step := scan.stepSeconds()
	ts := func(i int) float64 {
		if len(scan.Times) == n {
			return scan.Times[i]
		}
		return float64(i) * step
	}

	lufs := scan.Integrated
	inThr := lufs + p.CueInThreshold
	outThr := lufs + p.CueOutThreshold
	crossThr := lufs + p.CrossThreshold

	// Forward pass: first frame above the cue-in threshold.
	cueIn := 0.0
	lastTS := 0.0
	for i := 0; i < n; i++ {
		v := float64(m[i])
		if math.IsNaN(v) {
			continue
		}
		cur := ts(i)
		if v > inThr {
			cueIn = lastTS
			break
		}
		lastTS = cur
	}

	// Reverse pass: cue-out and the crossfade point.
	cueOut := 0.0
	crossCue := 0.0
	cueFound := false
	crossStartIdx := 0.0
	crossStopIdx := 0.0
	lastTS = 0.0
	frameIdx := float64(n - 1)
	for i := n - 1; i >= 0; i-- {
		v := float64(m[i])
		if math.IsNaN(v) {
			continue
		}
		cur := ts(i)
		if v > outThr && !cueFound {
			cueOut = lastTS
			crossStopIdx = frameIdx
			cueFound = true
		} else if v > crossThr {
			crossCue = lastTS
			crossStartIdx = frameIdx
			break
		}
		frameIdx--
		lastTS = cur
	}

	// Sustained-ending detection and recalculation.
	if p.SustainedEndings {
		cs := crossStartIdx + 5
		ce := crossStopIdx - 5
		length := ce - cs
		mid := ce - length/2
		endingFst := 0.0
		endingSnd := 0.0
		frameIdx = float64(n - 1)
		for i := n - 1; i >= 0; i-- {
			v := float64(m[i])
			if math.IsNaN(v) {
				continue
			}
			if frameIdx < cs || length < p.SustainedMinDuration*10 {
				break
			}
			if frameIdx < ce && frameIdx > mid {
				if endingSnd < 0 {
					endingSnd = (endingSnd + v) / 2
				} else {
					endingSnd = v
				}
			}
			if frameIdx > cs && frameIdx < mid {
				if endingFst < 0 {
					endingFst = (endingFst + v) / 2
				} else {
					endingFst = v
				}
			}
			frameIdx--
		}
		if endingFst < 0 {
			slope := 0.0
			if endingSnd < 0 {
				slope = endingFst / endingSnd
			}
			detectSlope := slope > 1.0-p.SustainedSlope/100.0
			detectDropoff := endingFst > crossThr*(p.SustainedDropoff/100.0+1.0)
			if detectSlope || detectDropoff {
				crossThrS := 0.0
				if detectSlope {
					crossThrS = math.Max(crossThr*p.SustainedThresholdLimit, endingSnd-0.5)
				} else {
					crossThrS = math.Max(crossThr*p.SustainedThresholdLimit, endingFst-0.5)
				}
				outThrS := math.Max(outThr*p.SustainedThresholdLimit,
					outThr+(crossThrS-crossThr))
				cueOut = 0
				crossCue = 0
				cueFound = false
				lastTS = 0
				for i := n - 1; i >= 0; i-- {
					v := float64(m[i])
					if math.IsNaN(v) {
						continue
					}
					cur := ts(i)
					if v > outThrS && !cueFound {
						cueOut = lastTS
						cueFound = true
					}
					if v > crossThrS {
						crossCue = cur
						break
					}
					lastTS = cur
				}
			}
		}
	}

	duration := scan.Duration
	if duration <= 0 {
		duration = ts(n-1) + step
	}
	if cueOut == 0 {
		cueOut = duration
	}
	fadeOut := 0.0
	if crossCue+0.1 < cueOut {
		fadeOut = cueOut - crossCue
	}

	cueIn -= 0.1
	fadeIn := 0.0
	if cueIn > 0.2 {
		fadeIn = 0.2
		cueIn -= 0.2
	}
	if cueIn <= 0.2 {
		fadeIn = 0
		cueIn = 0
	}
	if p.MaxOverlap < fadeIn {
		fadeIn = p.MaxOverlap
	}
	if p.MaxOverlap < fadeOut {
		shift := fadeOut - p.MaxOverlap
		cueOut -= shift
		fadeOut = p.MaxOverlap
	}

	// Optional station caps. They are no-ops at zero (the standard preset), so
	// stations with no caps get exactly Liquidsoap's numbers.
	if p.MaxIntroTrim > 0 && cueIn > p.MaxIntroTrim {
		cueIn = p.MaxIntroTrim
	}
	if p.MaxOutroTrim > 0 && duration-cueOut > p.MaxOutroTrim {
		cueOut = duration - p.MaxOutroTrim
	}
	if cueIn < 0 {
		cueIn = 0
	}
	if cueOut < cueIn {
		cueOut = cueIn
	}
	available := cueOut - cueIn
	if fadeOut > available {
		fadeOut = math.Max(0, available)
	}
	if fadeIn > available {
		fadeIn = math.Max(0, available)
	}
	maxStart := cueOut - cueIn - fadeOut
	if maxStart < 0 {
		maxStart = 0
	}
	return Cue{
		CueIn:    cueIn,
		CueOut:   cueOut,
		FadeIn:   fadeIn,
		FadeOut:  fadeOut,
		MaxStart: maxStart,
	}, true
}

func fmtNum(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "0"
	}
	v = math.Round(v*1000) / 1000
	if v == 0 {
		v = 0 // turn -0 into 0
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func (c Cue) metadata(cueIn float64) string {
	maxStart := c.CueOut - cueIn - c.FadeOut
	if maxStart < 0 {
		maxStart = 0
	}
	parts := []string{
		`liq_autocue="picker"`,
		"liq_cue_in=" + fmtNum(cueIn),
		"liq_cue_out=" + fmtNum(c.CueOut),
		"liq_cross_start_duration=" + fmtNum(c.FadeIn),
		"liq_cross_end_duration=" + fmtNum(c.FadeOut),
		"liq_cross_max_start_duration=" + fmtNum(maxStart),
		"liq_fade_in=" + fmtNum(c.FadeIn),
		"liq_fade_out=" + fmtNum(c.FadeOut),
		"liq_fade_out_start_next=" + fmtNum(c.FadeOutStartNext),
		"liq_fade_out_delay=" + fmtNum(c.FadeOutDelay),
	}
	return strings.Join(parts, ",")
}

// Metadata returns the annotate: metadata fragment for this cue.
func (c Cue) Metadata() string {
	return c.metadata(c.CueIn)
}

// HandoffMetadata returns the metadata fragment for a synthetic handoff that
// begins at rawStart seconds into the file. It keeps the cue-out and fades and
// marks the request as an off-air handoff that skips the parked old track.
func (c Cue) HandoffMetadata(rawStart float64) string {
	return c.metadata(rawStart) + `,liq_disable_autocue="1",liq_handoff="1"`
}

// OnAirDuration is how long the track holds the air before the next track's
// metadata is stamped, in seconds: the effective clip minus the outgoing fade
// that overlaps the next track. It mirrors what the live mixer produces.
func (c Cue) OnAirDuration() float64 {
	d := c.CueOut - c.CueIn - c.FadeOut
	if d < 0 {
		d = c.CueOut - c.CueIn
	}
	if d < 0 {
		d = 0
	}
	return d
}

// HasCues reports whether a request URI already carries picker cue metadata.
func HasCues(uri string) bool {
	return strings.Contains(uri, "liq_cue_in=")
}

// Describe is a small diagnostic helper used by tests and scripts.
func (c Cue) Describe() string {
	return fmt.Sprintf("in=%.1f out=%.1f fade_in=%.1f fade_out=%.1f next_at=%.1f",
		c.CueIn, c.CueOut, c.FadeIn, c.FadeOut, c.OnAirDuration())
}
