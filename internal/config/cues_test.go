package config

import "testing"

func TestStationCuePolicyFields(t *testing.T) {
	st, err := StationFromMap(map[string]any{
		"id": "s", "name": "S",
	})
	if err != nil {
		t.Fatal(err)
	}
	if st.CuePreset != "standard" || st.CueMaxIntroTrim != 0 ||
		st.CueMaxOutroTrim != 0 || st.CueMaxOverlap != 0 {
		t.Fatalf("defaults: %+v", st)
	}
	st, err = StationFromMap(map[string]any{
		"id": "s", "name": "S",
		"cue_preset":         "aggressive",
		"cue_max_intro_trim": 12,
		"cue_max_outro_trim": 45.5,
		"cue_max_overlap":    9,
	})
	if err != nil {
		t.Fatal(err)
	}
	if st.CuePreset != "aggressive" || st.CueMaxIntroTrim != 12 ||
		st.CueMaxOutroTrim != 45.5 || st.CueMaxOverlap != 9 {
		t.Fatalf("parsed: %+v", st)
	}
}

func TestStationCuePolicyValidation(t *testing.T) {
	base := func(mut func(*Station)) error {
		st, err := StationFromMap(map[string]any{"id": "s", "name": "S"})
		if err != nil {
			return err
		}
		mut(st)
		return st.Validate()
	}
	if err := base(func(s *Station) { s.CuePreset = "wild" }); err == nil {
		t.Fatal("unknown preset accepted")
	}
	if err := base(func(s *Station) { s.CueMaxIntroTrim = -1 }); err == nil {
		t.Fatal("negative intro cap accepted")
	}
	if err := base(func(s *Station) { s.CueMaxOutroTrim = 9999 }); err == nil {
		t.Fatal("huge outro cap accepted")
	}
	if err := base(func(s *Station) { s.CueMaxOverlap = 61 }); err == nil {
		t.Fatal("huge overlap accepted")
	}
}
