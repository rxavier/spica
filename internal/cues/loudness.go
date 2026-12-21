// Package cues turns a track's compact loudness scan into Liquidsoap cue
// points, following the same algorithm and defaults as Liquidsoap's built-in
// autocue resolver. Loudness scans are computed once by the worker (ffmpeg
// ebur128) and stored in analysis.db, so station policies can change without
// decoding audio again and the mixer does not have to analyse every play.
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

// LoudnessVersion changes when the stored loudness representation or the
// extraction settings change; stale rows are rescanned by the worker.
const LoudnessVersion = "ebur128-ffmpeg-3"

// Loudness is a track's loudness scan. Momentary holds one momentary loudness
// value (LUFS) per frame, in time order; Times holds each frame's timestamp in
// seconds when ffmpeg reported one. Integrated (LUFS) and TruePeak (dBTP) may be
// NaN when the scan could not determine them.
type Loudness struct {
	Duration   float64
	Integrated float64
	TruePeak   float64
	StepMS     int
	Momentary  []float32
	Times      []float64
}

func (e *Loudness) stepSeconds() float64 {
	if e == nil || e.StepMS <= 0 {
		return 0.1
	}
	return float64(e.StepMS) / 1000
}

// nanMomentary is the int16 sentinel for a skipped/nan momentary frame.
const nanSentinel = math.MinInt16

// EncodeMomentary stores loudness at 0.01 LU precision as little-endian int16.
// Values below -327.67 LUFS clamp; NaN is reserved as "no valid measurement"
// and round-trips as NaN.
func EncodeMomentary(values []float32) []byte {
	out := make([]byte, len(values)*2)
	for i, v := range values {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			binary.LittleEndian.PutUint16(out[i*2:], 0x8000)
			continue
		}
		scaled := math.Round(float64(v) * 100)
		if scaled > math.MaxInt16 {
			scaled = math.MaxInt16
		}
		if scaled < math.MinInt16+1 {
			scaled = math.MinInt16 + 1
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
		if v == nanSentinel {
			out[i] = float32(math.NaN())
			continue
		}
		out[i] = float32(v) / 100.0
	}
	return out
}

// EncodeTimes stores frame timestamps as little-endian uint32 milliseconds.
func EncodeTimes(times []float64) []byte {
	if len(times) == 0 {
		return nil
	}
	out := make([]byte, len(times)*4)
	for i, t := range times {
		ms := math.Round(t * 1000)
		if ms < 0 {
			ms = 0
		}
		if ms > math.MaxUint32 {
			ms = math.MaxUint32
		}
		binary.LittleEndian.PutUint32(out[i*4:], uint32(ms))
	}
	return out
}

// DecodeTimes reverses EncodeTimes.
func DecodeTimes(blob []byte) []float64 {
	n := len(blob) / 4
	if n == 0 {
		return nil
	}
	out := make([]float64, n)
	for i := 0; i < n; i++ {
		out[i] = float64(binary.LittleEndian.Uint32(blob[i*4:])) / 1000
	}
	return out
}

// FromRow decodes a stored loudness scan. It returns nil when the row is absent
// or from another scan version.
func FromRow(row *store.LoudnessRow) *Loudness {
	if row == nil || row.Version != LoudnessVersion || len(row.Momentary) < 4 {
		return nil
	}
	step := row.StepMS
	if step <= 0 {
		step = 100
	}
	momentary := DecodeMomentary(row.Momentary)
	times := DecodeTimes(row.Timestamps)
	if len(times) != len(momentary) {
		times = nil
	}
	return &Loudness{
		Duration:   row.Duration,
		Integrated: row.Integrated,
		TruePeak:   row.TruePeak,
		StepMS:     step,
		Momentary:  momentary,
		Times:      times,
	}
}

// ToRow encodes a loudness scan for insertion into analysis.db.
func ToRow(trackID, md5 string, scan *Loudness, updatedAt int64) store.LoudnessRow {
	step := scan.StepMS
	if step <= 0 {
		step = 100
	}
	return store.LoudnessRow{
		TrackID:    trackID,
		AudioMD5:   md5,
		Version:    LoudnessVersion,
		Duration:   scan.Duration,
		Integrated: scan.Integrated,
		TruePeak:   scan.TruePeak,
		StepMS:     step,
		Momentary:  EncodeMomentary(scan.Momentary),
		Timestamps: EncodeTimes(scan.Times),
		UpdatedAt:  updatedAt,
	}
}

// ErrNoFFmpeg is returned when the host has no ffmpeg binary to scan loudness
// with. Tracks without a scan use the fixed crossfade and no gain.
var ErrNoFFmpeg = errors.New("ffmpeg is not available for loudness scanning")

// Available reports whether ffmpeg is on PATH.
func Available() bool {
	_, err := exec.LookPath("ffmpeg")
	return err == nil
}

var durationRe = regexp.MustCompile(`Duration:\s*(\d+):(\d+):(\d+(?:\.\d+)?)`)

// Extract runs ffmpeg's EBU R128 filter over path and returns the loudness
// scan, including integrated loudness and true peak.
func Extract(ctx context.Context, path string) (*Loudness, error) {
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
func ParseFFmpeg(metadata []byte, stderr string) (*Loudness, error) {
	scan := &Loudness{StepMS: 100, Integrated: math.NaN(), TruePeak: math.NaN()}
	scanner := bufio.NewScanner(bytes.NewReader(metadata))
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	maxPeak := 0.0
	peakSeen := false
	frameTime := 0.0
	haveTime := false
	nextTime := 0.0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case strings.HasPrefix(line, "frame:"):
			if idx := strings.Index(line, "pts_time:"); idx >= 0 {
				fields := strings.Fields(line[idx+len("pts_time:"):])
				if len(fields) == 0 {
					break
				}
				if v, err := strconv.ParseFloat(fields[0], 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
					frameTime = v
					haveTime = true
				}
			}
		case strings.HasPrefix(line, "lavfi.r128.M="):
			raw := strings.TrimPrefix(line, "lavfi.r128.M=")
			v, err := strconv.ParseFloat(raw, 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
				v = math.NaN()
			}
			scan.Momentary = append(scan.Momentary, float32(v))
			if haveTime {
				scan.Times = append(scan.Times, frameTime)
				nextTime = frameTime + 0.1
			} else {
				scan.Times = append(scan.Times, nextTime)
				nextTime += 0.1
			}
		case strings.HasPrefix(line, "lavfi.r128.I="):
			raw := strings.TrimPrefix(line, "lavfi.r128.I=")
			if v, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
				scan.Integrated = v
			}
		case strings.HasPrefix(line, "lavfi.r128.true_peak=") ||
			strings.HasPrefix(line, "lavfi.r128.true_peaks_ch"):
			raw := line[strings.IndexByte(line, '=')+1:]
			if v, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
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
	if len(scan.Momentary) < 2 {
		return nil, errors.New("ffmpeg produced no loudness scan")
	}
	switch {
	case !peakSeen:
		scan.TruePeak = math.NaN()
	case maxPeak <= 0:
		scan.TruePeak = -120
	default:
		scan.TruePeak = 20 * math.Log10(maxPeak)
	}
	if m := durationRe.FindStringSubmatch(stderr); m != nil {
		h, _ := strconv.Atoi(m[1])
		mm, _ := strconv.Atoi(m[2])
		ss, _ := strconv.ParseFloat(m[3], 64)
		scan.Duration = float64(h)*3600 + float64(mm)*60 + ss
	}
	if scan.Duration <= 0 {
		if n := len(scan.Times); n > 0 {
			scan.Duration = scan.Times[n-1] + 0.1
		} else {
			scan.Duration = float64(len(scan.Momentary)) * 0.1
		}
	}
	return scan, nil
}
