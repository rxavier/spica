package app

import (
	"strings"
	"testing"
)

func TestStaleScriptWarnings(t *testing.T) {
	current := "enable_autocue_metadata()\nmarker = list.assoc.mem(\"liq_handoff\", b.metadata)\ncross(duration=3.0, transition_s, s_s)\n"
	if got := staleScriptWarnings(current); len(got) != 0 {
		t.Fatalf("current script warned: %v", got)
	}
	old := "crossfade(duration=3.0, s)\noutput.dummy(id=\"clock_s\", s)\n"
	got := staleScriptWarnings(old)
	if len(got) != 3 {
		t.Fatalf("old script warnings = %v", got)
	}
	if !strings.Contains(strings.Join(got, "\n"), "autocue") {
		t.Fatalf("missing autocue warning: %v", got)
	}
}
