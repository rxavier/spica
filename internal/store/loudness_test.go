package store

import (
	"bytes"
	"math"
	"testing"
)

func TestLoudnessRoundTrip(t *testing.T) {
	conn := openAnalysis(t)
	row := LoudnessRow{
		TrackID: "t1", AudioMD5: "abc", Version: "v1",
		Duration: 123.4, Integrated: -14.2, TruePeak: -1.3, StepMS: 100,
		Momentary: []byte{1, 2, 3, 4}, Timestamps: []byte{5, 6, 7, 8}, UpdatedAt: 99,
	}
	if err := InsertLoudness(conn, row); err != nil {
		t.Fatal(err)
	}
	got, err := LoudnessRowByTrack(conn, "t1")
	if err != nil || got == nil {
		t.Fatalf("row = %v, err = %v", got, err)
	}
	if got.TrackID != "t1" || got.AudioMD5 != "abc" || got.Version != "v1" ||
		got.Duration != 123.4 || got.Integrated != -14.2 || got.TruePeak != -1.3 ||
		got.StepMS != 100 || !bytes.Equal(got.Momentary, row.Momentary) ||
		!bytes.Equal(got.Timestamps, row.Timestamps) || got.UpdatedAt != 99 {
		t.Fatalf("roundtrip = %+v", got)
	}
	if missing, err := LoudnessRowByTrack(conn, "nope"); err != nil || missing != nil {
		t.Fatalf("missing = %v, err = %v", missing, err)
	}
	states, err := LoudnessStates(conn)
	if err != nil || states["t1"].Version != "v1" || states["t1"].AudioMD5 != "abc" {
		t.Fatalf("states = %v, err = %v", states, err)
	}
	// Unknown measurements round-trip as NaN rather than a fake number.
	unknown := LoudnessRow{
		TrackID: "t2", Version: "v1", Integrated: math.NaN(), TruePeak: math.Inf(1),
		Momentary: []byte{1, 2},
	}
	if err := InsertLoudness(conn, unknown); err != nil {
		t.Fatal(err)
	}
	u, err := LoudnessRowByTrack(conn, "t2")
	if err != nil || u == nil || !math.IsNaN(u.Integrated) || !math.IsNaN(u.TruePeak) {
		t.Fatalf("unknown row = %+v, %v", u, err)
	}
	rows, err := LoudnessRows(conn, "v1")
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows = %v, err = %v", rows, err)
	}
	// Replacing updates the row and version lookup.
	row.Version = "v2"
	if err := InsertLoudness(conn, row); err != nil {
		t.Fatal(err)
	}
	if states, _ := LoudnessStates(conn); states["t1"].Version != "v2" {
		t.Fatalf("replace failed: %v", states)
	}
	if old, err := LoudnessRows(conn, "v1"); err != nil || len(old) != 1 {
		t.Fatalf("old version rows = %v, err = %v", old, err)
	}
}
