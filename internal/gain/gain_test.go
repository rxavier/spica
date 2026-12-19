package gain

import (
	"testing"

	"github.com/rxavier/spica/internal/config"
)

func ptr(v float64) *float64 { return &v }

func setLoudness(t *testing.T, on bool, target, boost, cut float64) {
	t.Helper()
	oldOn, oldTarget, oldBoost, oldCut := config.Loudness, config.LoudnessTargetLUFS, config.LoudnessMaxBoostDB, config.LoudnessMaxCutDB
	config.Loudness, config.LoudnessTargetLUFS, config.LoudnessMaxBoostDB, config.LoudnessMaxCutDB = on, target, boost, cut
	t.Cleanup(func() {
		config.Loudness, config.LoudnessTargetLUFS, config.LoudnessMaxBoostDB, config.LoudnessMaxCutDB = oldOn, oldTarget, oldBoost, oldCut
	})
}

func TestLUFSAndTarget(t *testing.T) {
	setLoudness(t, true, -14, 6, 12)
	if got := LUFS(ptr(-6)); got == nil || *got != -12 {
		t.Fatalf("lufs: %v", got)
	}
	if got := DB(ptr(-6)); got == nil || *got != -2 {
		t.Fatalf("db -6: %v", got)
	}
	if got := DB(ptr(0)); got == nil || *got != 4 {
		t.Fatalf("db 0: %v", got)
	}
	if got := DB(nil); got != nil {
		t.Fatalf("db nil: %v", *got)
	}
}

func TestBoostAndCutClamped(t *testing.T) {
	setLoudness(t, true, -14, 6, 12)
	if got := DB(ptr(20)); got == nil || *got != 6 {
		t.Fatalf("boost: %v", got)
	}
	if got := DB(ptr(-30)); got == nil || *got != -12 {
		t.Fatalf("cut: %v", got)
	}
}

func TestOffMeansNoGain(t *testing.T) {
	setLoudness(t, false, -14, 6, 12)
	if got := DB(ptr(-6)); got != nil {
		t.Fatalf("expected nil, got %v", *got)
	}
	if got := Annotate("http://navidrome/a", ptr(-6)); got != "http://navidrome/a" {
		t.Fatalf("got %q", got)
	}
}

func TestAnnotationAndCue(t *testing.T) {
	setLoudness(t, true, -14, 6, 12)
	annotated := `annotate:liq_amplify="-2.0 dB":http://navidrome/a`
	if got := Annotate("http://navidrome/a", ptr(-6)); got != annotated {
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
	setLoudness(t, true, -14, 6, 12)
	cases := map[float64]float64{
		// gain = 4 + replayGain with target -14
		-1.75: 2.2, // round(2.25, 1) ties to even
		-1.65: 2.4, // round(2.35, 1) -> 2.4 (binary value above tie)
		-2.75: 1.2, // round(1.25, 1) -> 1.2
	}
	for input, want := range cases {
		got := DB(ptr(input))
		if got == nil || *got != want {
			t.Fatalf("DB(%v)=%v want %v", input, got, want)
		}
	}
}
