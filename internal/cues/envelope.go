// Package cues turns a track's compact loudness envelope into Liquidsoap cue
// points, following the same algorithm and defaults as Liquidsoap's built-in
// autocue resolver. Envelopes are computed once by the worker (ffmpeg ebur128)
// and stored in analysis.db, so station policies can change without decoding
// audio again and the mixer does not have to analyse every play.
package cues

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/rxavier/spica/internal/store"
)

// EnvelopeVersion changes when the stored envelope representation or the
// extraction settings change; stale rows are backfilled by the worker.
const EnvelopeVersion = "ebur128-ffmpeg-2"

// Envelope is a track's loudness curve. Momentary holds one momentary loudness
// value (LUFS) per StepMS, in time order.
type Envelope struct {
	Duration   float64
	Integrated float64
	TruePeak   float64
	StepMS     int
	Momentary  []float32
}

func (e *Envelope) stepSeconds() float64 {
	if e == nil || e.StepMS <= 0 {
		return 0.1
	}
	return float64(e.StepMS) / 1000
}

// EncodeMomentary stores loudness at 0.01 LU precision as little-endian int16.
// Values below -327.68 LUFS clamp, which is far below any cue threshold.
func EncodeMomentary(values []float32) []byte {
	out := make([]byte, len(values)*2)
	for i, v := range values {
		if math.IsNaN(float64(v)) {
			v = -120
		}
		scaled := math.Round(float64(v) * 100)
		if scaled > math.MaxInt16 {
			scaled = math.MaxInt16
		}
		if scaled < math.MinInt16 {
			scaled = math.MinInt16
		}
		binary.LittleEndian.PutUint16(out[i*2:], uint16(int16(scaled)))
	}
	return out
}

// DecodeMomentary reverses EncodeMomentary.
func DecodeMomentary(blob []byte) []float32 {
	n := len(blob) / 2
	out := make([]float32, n)
	for i := 0; i < n; i++ {
		v := int16(binary.LittleEndian.Uint16(blob[i*2:]))
		out[i] = float32(v) / 100.0
	}
	return out
}

// FromRow decodes a stored envelope. It returns nil when the row is absent or
// from another envelope version.
func FromRow(row *store.EnvelopeRow) *Envelope {
	if row == nil || row.Version != EnvelopeVersion || len(row.Momentary) < 4 {
		return nil
	}
	step := row.StepMS
	if step <= 0 {
		step = 100
	}
	return &Envelope{
		Duration:   row.Duration,
		Integrated: row.Integrated,
		TruePeak:   row.TruePeak,
		StepMS:     step,
		Momentary:  DecodeMomentary(row.Momentary),
	}
}

// ToRow encodes an envelope for insertion into analysis.db.
func ToRow(trackID, md5 string, env *Envelope, updatedAt int64) store.EnvelopeRow {
	step := env.StepMS
	if step <= 0 {
		step = 100
	}
	return store.EnvelopeRow{
		TrackID:    trackID,
		AudioMD5:   md5,
		Version:    EnvelopeVersion,
		Duration:   env.Duration,
		Integrated: env.Integrated,
		TruePeak:   env.TruePeak,
		StepMS:     step,
		Momentary:  EncodeMomentary(env.Momentary),
		UpdatedAt:  updatedAt,
	}
}

// ErrNoFFmpeg is returned when the host has no ffmpeg binary to extract
// envelopes with. The picker keeps using the mixer's automatic cueing then.
var ErrNoFFmpeg = errors.New("ffmpeg is not available for loudness envelope extraction")

// Available reports whether ffmpeg is on PATH.
func Available() bool {
	_, err := exec.LookPath("ffmpeg")
	return err == nil
}

var durationRe = regexp.MustCompile(`Duration:\s*(\d+):(\d+):(\d+(?:\.\d+)?)`)

// Extract runs ffmpeg's EBU R128 filter over path and returns the loudness
// envelope. The mixer's autocue uses the same ffmpeg filter, so the momentary
// loudness values line up with its cue calculation.
func Extract(ctx context.Context, path string) (*Envelope, error) {
	if !Available() {
		return nil, ErrNoFFmpeg
	}
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-nostats", "-nostdin",
		"-i", path,
		"-vn", "-map", "0:a:0",
		"-af", "ebur128=metadata=1:peak=true,ametadata=mode=print:file=-",
		"-f", "null", "-")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 300 {
			msg = msg[len(msg)-300:]
		}
		return nil, fmt.Errorf("ffmpeg ebur128: %w: %s", err, msg)
	}
	return ParseFFmpeg(stdout.Bytes(), stderr.String())
}

// ParseFFmpeg parses the metadata stream produced by
// ebur128=metadata=1,ametadata=mode=print:file=- and the ffmpeg stderr that
// carries the input duration.
func ParseFFmpeg(metadata []byte, stderr string) (*Envelope, error) {
	env := &Envelope{StepMS: 100}
	scanner := bufio.NewScanner(bytes.NewReader(metadata))
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	integratedSet := false
	maxPeak := 0.0
	peakSeen := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case strings.HasPrefix(line, "lavfi.r128.M="):
			raw := strings.TrimPrefix(line, "lavfi.r128.M=")
			v, err := strconv.ParseFloat(raw, 64)
			if err != nil || math.IsNaN(v) {
				v = -120
			}
			env.Momentary = append(env.Momentary, float32(v))
		case strings.HasPrefix(line, "lavfi.r128.I="):
			raw := strings.TrimPrefix(line, "lavfi.r128.I=")
			if v, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(v) {
				env.Integrated = v
				integratedSet = true
			}
		case strings.HasPrefix(line, "lavfi.r128.true_peak=") ||
			strings.HasPrefix(line, "lavfi.r128.true_peaks_ch"):
			raw := line[strings.IndexByte(line, '=')+1:]
			if v, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(v) {
				if v > maxPeak {
					maxPeak = v
				}
				peakSeen = true
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(env.Momentary) < 2 {
		return nil, errors.New("ffmpeg produced no loudness envelope")
	}
	if !integratedSet {
		env.Integrated = -70
	}
	switch {
	case !peakSeen:
		// No true-peak metadata: play it safe and do not allow a boost.
		env.TruePeak = 0
	case maxPeak <= 0:
		env.TruePeak = -120
	default:
		env.TruePeak = 20 * math.Log10(maxPeak)
	}
	if m := durationRe.FindStringSubmatch(stderr); m != nil {
		h, _ := strconv.Atoi(m[1])
		mm, _ := strconv.Atoi(m[2])
		ss, _ := strconv.ParseFloat(m[3], 64)
		env.Duration = float64(h)*3600 + float64(mm)*60 + ss
	}
	if env.Duration <= 0 {
		env.Duration = float64(len(env.Momentary)) * 0.1
	}
	return env, nil
}
