package cues

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/gain"
	"github.com/rxavier/spica/internal/store"
)

type loudnessFixture struct {
	Duration   float64 `json:"duration"`
	Integrated float64 `json:"integrated"`
	TruePeak   float64 `json:"true_peak"`
	StepMS     int     `json:"step_ms"`
	Momentary  string  `json:"momentary_b64"`
}

func loadFixture(t *testing.T, name string) *Loudness {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var f loudnessFixture
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	blob, err := base64.StdEncoding.DecodeString(f.Momentary)
	if err != nil {
		t.Fatal(err)
	}
	return &Loudness{
		Duration: f.Duration, Integrated: f.Integrated, TruePeak: f.TruePeak,
		StepMS: f.StepMS, Momentary: DecodeMomentary(blob),
	}
}

func near(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

func TestComputeMatchesLiquidsoapAutocue(t *testing.T) {
	aladdin := loadFixture(t, "aladdin")
	nightOwl := loadFixture(t, "night_owl")
	standard := StandardPolicy()
	aggressive := PresetPolicy(PresetAggressive)

	cases := []struct {
		name                     string
		scan                     *Loudness
		policy                   Policy
		in, out, fadeIn, fadeOut float64
		onAir                    float64
		tolerance                float64
	}{
		// Liquidsoap 2.4.6 autocue default on this host's loudness scan: cue_in=8.7,
		// cue_out=246.6, fade_out=3.7. One ffmpeg frame of tail differs slightly
		// between ffmpeg builds; the cross point/on-air time matches exactly.
		{"aladdin standard", aladdin, standard, 8.7, 246.6, 0.2, 3.7, 234.2, 0.25},
		{"night owl standard", nightOwl, standard, 6.4, 261.5, 0.2, 6.0, 249.1, 0.05},
		{"aladdin aggressive", aladdin, aggressive, 14.2, 225.7, 0.2, 8.0, 203.5, 0.3},
		{"night owl aggressive", nightOwl, aggressive, 11.5, 259.8, 0.2, 7.8, 240.5, 0.3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, ok := Compute(tc.scan, tc.policy)
			if !ok {
				t.Fatal("Compute returned not ok")
			}
			if !near(c.CueIn, tc.in, tc.tolerance) || !near(c.CueOut, tc.out, tc.tolerance) ||
				!near(c.FadeIn, tc.fadeIn, tc.tolerance) || !near(c.FadeOut, tc.fadeOut, tc.tolerance) {
				t.Fatalf("got in=%.2f out=%.2f fade_in=%.2f fade_out=%.2f; want in=%.2f out=%.2f fade_in=%.2f fade_out=%.2f",
					c.CueIn, c.CueOut, c.FadeIn, c.FadeOut, tc.in, tc.out, tc.fadeIn, tc.fadeOut)
			}
			if !near(c.OnAirDuration(), tc.onAir, 0.25) {
				t.Fatalf("on-air %.2f, want %.2f", c.OnAirDuration(), tc.onAir)
			}
			if !near(c.MaxStart, c.CueOut-c.CueIn-c.FadeOut, 0.001) {
				t.Fatalf("max start %.2f does not match cue span", c.MaxStart)
			}
		})
	}
}

func TestCapsAndOffPolicy(t *testing.T) {
	aladdin := loadFixture(t, "aladdin")
	standard := StandardPolicy()
	base, ok := Compute(aladdin, standard)
	if !ok {
		t.Fatal("baseline failed")
	}
	p := standard
	p.MaxIntroTrim = 3
	p.MaxOutroTrim = 2
	c, ok := Compute(aladdin, p)
	if !ok {
		t.Fatal("capped failed")
	}
	if !near(c.CueIn, 3, 0.001) {
		t.Fatalf("intro cap: got %.2f", c.CueIn)
	}
	if !near(c.CueOut, aladdin.Duration-2, 0.001) {
		t.Fatalf("outro cap: got %.2f want %.2f", c.CueOut, aladdin.Duration-2)
	}
	if c.CueIn > base.CueIn || c.CueOut < base.CueOut {
		t.Fatalf("caps moved the wrong way: base=%+v capped=%+v", base, c)
	}
	off := PresetPolicy(PresetOff)
	if _, ok := Compute(aladdin, off); ok {
		t.Fatal("off preset should not compute cues")
	}
}

func TestPolicyForStation(t *testing.T) {
	st := &config.Station{ID: "s", Name: "S"}
	p := PolicyFor(st)
	if p.Preset != PresetStandard || p.CueInThreshold != -34 || p.MaxOverlap != 6 {
		t.Fatalf("default policy = %+v", p)
	}
	st.CuePreset = PresetGentle
	st.CueMaxOutroTrim = 12
	st.CueMaxOverlap = 4.5
	p = PolicyFor(st)
	if p.CueInThreshold != -40 || p.CueOutThreshold != -50 || p.CrossThreshold != -9 {
		t.Fatalf("gentle policy = %+v", p)
	}
	if p.MaxOutroTrim != 12 || p.MaxOverlap != 4.5 {
		t.Fatalf("overrides not applied: %+v", p)
	}
	st.CuePreset = PresetOff
	if !PolicyFor(st).Disabled() {
		t.Fatal("off preset not disabled")
	}
}

func TestLoudnessEncodingRoundTrip(t *testing.T) {
	values := []float32{-120.691, -8.391, 0, 3.5, -400, float32(math.NaN())}
	blob := EncodeMomentary(values)
	got := DecodeMomentary(blob)
	if len(got) != len(values) {
		t.Fatalf("len %d != %d", len(got), len(values))
	}
	if !near(float64(got[0]), -120.691, 0.011) || !near(float64(got[1]), -8.391, 0.011) {
		t.Fatalf("roundtrip = %v", got)
	}
	if got[4] > -327 || got[5] > -119 {
		t.Fatalf("clamps = %v", got)
	}
	times := []float64{0, 0.1, 0.2, 0.3, 0.4, 0.5}
	decoded := DecodeTimes(EncodeTimes(times))
	if len(decoded) != len(times) || !near(decoded[5], 0.5, 0.001) {
		t.Fatalf("times = %v", decoded)
	}
}

func TestParseFFmpegMetadata(t *testing.T) {
	meta := strings.Join([]string{
		"frame:0 pts:0 pts_time:0",
		"lavfi.r128.M=-120.000",
		"lavfi.r128.I=-70.000",
		"frame:1 pts:4410 pts_time:0.1",
		"lavfi.r128.M=-20.500",
		"lavfi.r128.I=-20.000",
		"frame:2 pts:8820 pts_time:0.2",
		"lavfi.r128.M=-10.250",
		"lavfi.r128.I=-18.500",
		"lavfi.r128.true_peaks_ch0=0.400",
		"lavfi.r128.true_peaks_ch1=0.500",
		"lavfi.r128.true_peak=0.500",
	}, "\n")
	scan, err := ParseFFmpeg([]byte(meta), "  Duration: 00:01:02.25, start: 0.0, bitrate: 100 kb/s")
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Momentary) != 3 || scan.StepMS != 100 {
		t.Fatalf("scan = %+v", scan)
	}
	if !near(float64(scan.Momentary[1]), -20.5, 0.001) || !near(scan.Integrated, -18.5, 0.001) {
		t.Fatalf("parsed = %+v", scan)
	}
	if len(scan.Times) != 3 || !near(scan.Times[2], 0.2, 0.001) {
		t.Fatalf("times = %v", scan.Times)
	}
	if !near(scan.Duration, 62.25, 0.001) {
		t.Fatalf("duration = %v", scan.Duration)
	}
	// Linear true peak 0.5 -> about -6.02 dBTP.
	if !near(scan.TruePeak, -6.0206, 0.001) {
		t.Fatalf("true peak = %v", scan.TruePeak)
	}
}

func TestParseFFmpegUnknownMeasurementsAndNonUniformTimes(t *testing.T) {
	meta := strings.Join([]string{
		"frame:0 pts:0 pts_time:0",
		"lavfi.r128.M=-120.000",
		"frame:1 pts:1102 pts_time:0.0999546",
		"lavfi.r128.M=nan",
		"frame:2 pts:2204 pts_time:0.199909",
		"lavfi.r128.M=-20.500",
		"frame:3 pts:3306 pts_time:0.299864",
		"lavfi.r128.M=-21.000",
	}, "\n")
	scan, err := ParseFFmpeg([]byte(meta), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Times) != 4 || !near(scan.Times[1], 0.09995, 0.001) {
		t.Fatalf("times = %v", scan.Times)
	}
	if !math.IsNaN(float64(scan.Momentary[1])) {
		t.Fatalf("nan frame should stay nan: %v", scan.Momentary)
	}
	if !math.IsNaN(scan.Integrated) || !math.IsNaN(scan.TruePeak) {
		t.Fatalf("missing measurements should be unknown: I=%v P=%v", scan.Integrated, scan.TruePeak)
	}
	if _, ok := Compute(scan, StandardPolicy()); ok {
		t.Fatal("unknown integrated loudness must not produce cues")
	}
}

func TestGainFromParsedLoudness(t *testing.T) {
	oldOn, oldTarget, oldCeiling := config.Loudness, config.LoudnessTargetLUFS, config.LoudnessPeakCeilingDB
	config.Loudness, config.LoudnessTargetLUFS, config.LoudnessPeakCeilingDB = true, -14, -1
	defer func() {
		config.Loudness, config.LoudnessTargetLUFS, config.LoudnessPeakCeilingDB = oldOn, oldTarget, oldCeiling
	}()
	meta := strings.Join([]string{
		"frame:0 pts:0 pts_time:0",
		"lavfi.r128.M=-20.000",
		"lavfi.r128.I=-18.500",
		"frame:1 pts:4410 pts_time:0.1",
		"lavfi.r128.M=-20.000",
		"lavfi.r128.I=-18.500",
		"lavfi.r128.true_peaks_ch0=0.400",
		"lavfi.r128.true_peak=0.500",
	}, "\n")
	scan, err := ParseFFmpeg([]byte(meta), "")
	if err != nil {
		t.Fatal(err)
	}
	m := &gain.Measurement{IntegratedLUFS: scan.Integrated, TruePeakDBTP: scan.TruePeak}
	got := gain.DB(m)
	// Wants +4.5 dB; headroom below -1 dBTP from -6.02 dBTP is +5.02 dB.
	if got == nil || !near(*got, 4.5, 0.001) {
		t.Fatalf("gain = %v", got)
	}
	// Unknown integrated loudness gives no gain; unknown peak only forbids boost.
	scan2, _ := ParseFFmpeg([]byte("frame:0 pts_time:0\nlavfi.r128.M=-20\nframe:1 pts_time:0.1\nlavfi.r128.M=-20\n"), "")
	if g := gain.DB(&gain.Measurement{IntegratedLUFS: scan2.Integrated, TruePeakDBTP: -3}); g != nil {
		t.Fatalf("unknown integrated gain = %v", *g)
	}
	if g := gain.DB(&gain.Measurement{IntegratedLUFS: -30, TruePeakDBTP: scan2.TruePeak}); g == nil || *g != 0 {
		t.Fatalf("unknown peak gain = %v", g)
	}
}

func TestMetadataFormatting(t *testing.T) {
	c := Cue{CueIn: 6.4, CueOut: 261.5, FadeIn: 0.2, FadeOut: 6, MaxStart: 249.1}
	want := `liq_autocue="picker",liq_cue_in=6.4,liq_cue_out=261.5,liq_cross_start_duration=0.2,` +
		"liq_cross_end_duration=6,liq_cross_max_start_duration=249.1," +
		"liq_fade_in=0.2,liq_fade_out=6,liq_fade_out_start_next=0,liq_fade_out_delay=0"
	if got := c.Metadata(); got != want {
		t.Fatalf("metadata:\n got %s\nwant %s", got, want)
	}
	handoff := c.HandoffMetadata(16.4)
	if !strings.Contains(handoff, "liq_cue_in=16.4") ||
		!strings.Contains(handoff, `liq_handoff="1"`) ||
		!strings.Contains(handoff, `liq_disable_autocue="1"`) {
		t.Fatalf("handoff metadata = %s", handoff)
	}
	if !HasCues(c.Metadata()) || HasCues("http://subsonic/rest/stream?id=x") {
		t.Fatal("HasCues wrong")
	}
}

func TestURIsWithStoredLoudness(t *testing.T) {
	oldState, oldAnalysis := config.StateDir, config.Analysis
	config.StateDir = t.TempDir()
	config.Analysis = true
	defer func() {
		ResetStore()
		config.StateDir, config.Analysis = oldState, oldAnalysis
	}()
	ResetStore()
	conn, err := features.Connect("", true, false)
	if err != nil || conn == nil {
		t.Fatal(err)
	}
	defer conn.Close()
	nightOwl := loadFixture(t, "night_owl")
	aladdin := loadFixture(t, "aladdin")
	if err := store.InsertLoudness(conn, ToRow("night-owl", "", nightOwl, time.Now().Unix())); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertLoudness(conn, ToRow("aladdin", "", aladdin, time.Now().Unix())); err != nil {
		t.Fatal(err)
	}
	st := &config.Station{ID: "s", Name: "S", CuePreset: PresetStandard}
	base := `http://subsonic/rest/stream?id=night-owl`

	got := ForQueueURI(st, "night-owl", base)
	for _, part := range []string{
		"annotate:", "liq_cue_in=6.4", "liq_cue_out=261.5",
		"liq_cross_start_duration=0.2", "liq_fade_out=6",
	} {
		if !strings.Contains(got, part) {
			t.Fatalf("queue URI missing %q: %s", part, got)
		}
	}
	if !strings.HasSuffix(got, ":"+base) {
		t.Fatalf("base URI not preserved: %s", got)
	}
	// A scanned track carries Liquidsoap's autocue marker so cross uses the
	// autocue adjustment path.
	if !strings.Contains(got, `liq_autocue="picker"`) {
		t.Fatalf("queue URI missing autocue marker: %s", got)
	}
	// Unknown track on the queue and fallback rotation opts out of live autocue
	// so the mixer does not decode it and the synthetic timeline stays raw.
	queueUnknown := ForQueueURI(st, "unknown", base)
	if !strings.Contains(queueUnknown, `liq_disable_autocue="1"`) || HasCues(queueUnknown) {
		t.Fatalf("unknown queue URI = %s", queueUnknown)
	}
	poolUnknown := ForPoolURI(st, "unknown", base)
	if !strings.Contains(poolUnknown, `liq_disable_autocue="1"`) {
		t.Fatalf("unknown pool URI = %s", poolUnknown)
	}
	// Disabled station explicitly opts out on the picker queue too.
	off := &config.Station{ID: "s", Name: "S", CuePreset: PresetOff}
	if got := ForQueueURI(off, "night-owl", base); !strings.Contains(got, `liq_disable_autocue="1"`) {
		t.Fatalf("off queue URI = %s", got)
	}
	poolRow := ToRow("night-owl", "", nightOwl, time.Now().Unix())
	if gotPool := ForPoolURIWithRow(st, base, &poolRow); gotPool != got {
		t.Fatalf("pool row URI = %s, want queue URI %s", gotPool, got)
	}
	if gotOff := ForPoolURIWithRow(off, base, &poolRow); !strings.Contains(gotOff, `liq_disable_autocue="1"`) || HasCues(gotOff) {
		t.Fatalf("off pool row URI = %s", gotOff)
	}
	// Handoff starts at cue_in+elapsed, keeps cue-out, and marks the handoff.
	ho := ForHandoffURI(st, "night-owl", base, 10)
	if !strings.Contains(ho, "liq_cue_in=16.4") || !strings.Contains(ho, "liq_cue_out=261.5") ||
		!strings.Contains(ho, `liq_handoff="1"`) ||
		!strings.Contains(ho, `liq_disable_autocue="1"`) {
		t.Fatalf("handoff URI = %s", ho)
	}
	// Without a scan the handoff position is the raw elapsed position, matching
	// the unscanned live queue request that autocue leaves untouched.
	hoUnknown := ForHandoffURI(st, "unknown", base, 10)
	if !strings.Contains(hoUnknown, "liq_cue_in=10.0") ||
		!strings.Contains(hoUnknown, `liq_disable_autocue="1"`) {
		t.Fatalf("unknown handoff URI = %s", hoUnknown)
	}
	// Cue positions use ffmpeg frame timestamps rather than assuming 100 ms
	// frames, so non-integral sample rates stay aligned.
	nonUniform := &Loudness{
		Duration: 1, Integrated: -14, TruePeak: -1, StepMS: 100,
		Momentary: []float32{-60, -60, -60, -60, -60, -60, -10, -10, -10, -10},
		Times:     []float64{0, 0.101, 0.202, 0.303, 0.404, 0.505, 0.606, 0.707, 0.808, 0.909},
	}
	c, ok := Compute(nonUniform, StandardPolicy())
	if !ok || !near(c.CueIn, 0.205, 0.01) || !near(c.FadeIn, 0.2, 0.01) {
		t.Fatalf("timestamped cue = %+v ok=%v", c, ok)
	}
	if d := OnAirDuration(st, "night-owl", 268); d != 249 {
		t.Fatalf("on-air duration = %d, want 249", d)
	}
	if d := OnAirDuration(st, "unknown", 268); d != 268 {
		t.Fatalf("fallback duration = %d, want 268", d)
	}
	if d := OnAirDuration(off, "night-owl", 268); d != 268 {
		t.Fatalf("off duration = %d, want 268", d)
	}
}

func TestLoudnessStoreErrorIsReported(t *testing.T) {
	oldState, oldAnalysis := config.StateDir, config.Analysis
	config.StateDir = t.TempDir()
	config.Analysis = true
	ResetStore()
	t.Cleanup(func() {
		ResetStore()
		config.StateDir, config.Analysis = oldState, oldAnalysis
	})
	if err := os.WriteFile(features.StorePath(), []byte("not a sqlite database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoudnessForE("track"); err == nil {
		t.Fatal("LoudnessForE hid the store read error")
	}
	if scan := LoudnessFor("track"); scan != nil {
		t.Fatalf("LoudnessFor returned %#v for a broken store", scan)
	}
}

func TestExtractSkipsWhenFFmpegMissing(t *testing.T) {
	// Available is host-dependent; only assert the error contract when missing.
	if Available() {
		t.Skip("ffmpeg is installed")
	}
	if _, err := Extract(context.Background(), "/nonexistent"); err != ErrNoFFmpeg {
		t.Fatalf("err = %v, want ErrNoFFmpeg", err)
	}
}
