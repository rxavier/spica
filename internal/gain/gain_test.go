package gain

import (
	"testing"

	"github.com/rxavier/spica/internal/config"
)

func m(integrated, peak float64) *Measurement {
	return &Measurement{IntegratedLUFS: integrated, TruePeakDBTP: peak}
}

func setLoudness(t *testing.T, on bool, target, ceiling float64) {
	t.Helper()
	oldOn, oldTarget, oldCeiling := config.Loudness, config.LoudnessTargetLUFS, config.LoudnessPeakCeilingDB
	config.Loudness, config.LoudnessTargetLUFS, config.LoudnessPeakCeilingDB = on, target, ceiling
	t.Cleanup(func() {
		config.Loudness, config.LoudnessTargetLUFS, config.LoudnessPeakCeilingDB = oldOn, oldTarget, oldCeiling
	})
}

func TestIntegratedLoudnessAndTarget(t *testing.T) {
	setLoudness(t, true, -14, -1)
	if got := DB(m(-12, 0)); got == nil || *got != -2 {
		t.Fatalf("db at -12 LUFS: %v", got)
	}
	if got := DB(m(-4, 0)); got == nil || *got != -10 {
		t.Fatalf("db at -4 LUFS: %v", got)
	}
	if got := DB(nil); got != nil {
		t.Fatalf("db nil: %v", *got)
	}
}

func TestTruePeakHeadroom(t *testing.T) {
	setLoudness(t, true, -14, -1)
	// Quiet track wants +16 dB, but a -6 dBTP peak leaves only +5 dB headroom.
	if got := DB(m(-30, -6)); got == nil || *got != 5 {
		t.Fatalf("headroom cap: %v", got)
	}
	// A track already above the ceiling cannot be boosted at all.
	if got := DB(m(-30, 2)); got == nil || *got != -3 {
		t.Fatalf("over-ceiling cap: %v", got)
	}
	// Quiet track with plenty of headroom can take the full target lift.
	if got := DB(m(-20, -20)); got == nil || *got != 6 {
		t.Fatalf("unclamped lift: %v", got)
	}
	// Cuts are not clamped to 12 dB.
	if got := DB(m(5, 8)); got == nil || *got != -19 {
		t.Fatalf("cut: %v", got)
	}
}

func TestOffMeansNoGain(t *testing.T) {
	setLoudness(t, false, -14, -1)
	if got := DB(m(-12, 0)); got != nil {
		t.Fatalf("expected nil, got %v", *got)
	}
	if got := Annotate("http://navidrome/a", m(-12, 0)); got != "http://navidrome/a" {
		t.Fatalf("got %q", got)
	}
}

func TestAnnotationAndCue(t *testing.T) {
	setLoudness(t, true, -14, -1)
	annotated := `annotate:liq_amplify="-2.0 dB":http://navidrome/a`
	if got := Annotate("http://navidrome/a", m(-12, 0)); got != annotated {
		t.Fatalf("got %q", got)
	}
	if got := WithCue(annotated, 12.34); got !=
		`annotate:liq_cue_in=12.3,liq_amplify="-2.0 dB":http://navidrome/a` {
		t.Fatalf("got %q", got)
	}
	if got := WithCue("http://navidrome/a", 0); got != "annotate:liq_cue_in=0.0:http://navidrome/a" {
		t.Fatalf("got %q", got)
	}
	if got := WithCue("", 3); got != "" {
		t.Fatalf("got %q", got)
	}
	if got := WithHandoffCue(annotated, 12.34); got !=
		`annotate:liq_cue_in=12.3,liq_disable_autocue="1",liq_handoff="1",liq_amplify="-2.0 dB":http://navidrome/a` {
		t.Fatalf("handoff annotated got %q", got)
	}
	if got := WithHandoffCue("http://navidrome/a", 0); got !=
		`annotate:liq_cue_in=0.0,liq_disable_autocue="1",liq_handoff="1":http://navidrome/a` {
		t.Fatalf("handoff plain got %q", got)
	}
	if got := WithHandoffCue("", 3); got != "" {
		t.Fatalf("handoff empty got %q", got)
	}
	if got := WithoutAutocue(annotated); got !=
		`annotate:liq_disable_autocue="1",liq_amplify="-2.0 dB":http://navidrome/a` {
		t.Fatalf("without autocue annotated got %q", got)
	}
	if got := WithoutAutocue("http://navidrome/a"); got !=
		`annotate:liq_disable_autocue="1":http://navidrome/a` {
		t.Fatalf("without autocue plain got %q", got)
	}
	if got := WithoutAutocue(""); got != "" {
		t.Fatalf("without autocue empty got %q", got)
	}
	if got := WithoutAutocue(`annotate:liq_disable_autocue="1",liq_amplify="-2.0 dB":http://navidrome/a`); got !=
		`annotate:liq_disable_autocue="1",liq_amplify="-2.0 dB":http://navidrome/a` {
		t.Fatalf("without autocue should be idempotent, got %q", got)
	}
}

func TestBankersRoundingMatchesPython(t *testing.T) {
	setLoudness(t, true, -14, -1)
	cases := map[float64]float64{
		// gain = target - integratedLoudness, with target -14
		-16.25: 2.2, // round(2.25, 1) ties to even
		-16.35: 2.4, // round(2.35, 1) -> 2.4 (binary value above tie)
		-15.25: 1.2, // round(1.25, 1) -> 1.2
	}
	for input, want := range cases {
		got := DB(m(input, -20))
		if got == nil || *got != want {
			t.Fatalf("DB(%v)=%v want %v", input, got, want)
		}
	}
}
