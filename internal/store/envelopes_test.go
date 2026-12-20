package store

import (
	"bytes"
	"testing"
)

func TestEnvelopeRoundTrip(t *testing.T) {
	conn := openAnalysis(t)
	row := EnvelopeRow{
		TrackID: "t1", AudioMD5: "abc", Version: "v1",
		Duration: 123.4, Integrated: -14.2, StepMS: 100,
		Momentary: []byte{1, 2, 3, 4}, UpdatedAt: 99,
	}
	if err := InsertEnvelope(conn, row); err != nil {
		t.Fatal(err)
	}
	got, err := EnvelopeRowByTrack(conn, "t1")
	if err != nil || got == nil {
		t.Fatalf("row = %v, err = %v", got, err)
	}
	if got.TrackID != "t1" || got.AudioMD5 != "abc" || got.Version != "v1" ||
		got.Duration != 123.4 || got.Integrated != -14.2 || got.StepMS != 100 ||
		!bytes.Equal(got.Momentary, row.Momentary) || got.UpdatedAt != 99 {
		t.Fatalf("roundtrip = %+v", got)
	}
	if missing, err := EnvelopeRowByTrack(conn, "nope"); err != nil || missing != nil {
		t.Fatalf("missing = %v, err = %v", missing, err)
	}
	versions, err := EnvelopeVersions(conn)
	if err != nil || versions["t1"] != "v1" {
		t.Fatalf("versions = %v, err = %v", versions, err)
	}
	// Replacing updates the row.
	row.Version = "v2"
	if err := InsertEnvelope(conn, row); err != nil {
		t.Fatal(err)
	}
	if versions, _ := EnvelopeVersions(conn); versions["t1"] != "v2" {
		t.Fatalf("replace failed: %v", versions)
	}
	integrated, err := EnvelopeIntegrated(conn, "v2")
	if err != nil || integrated["t1"] != -14.2 {
		t.Fatalf("integrated = %v, err = %v", integrated, err)
	}
	if old, err := EnvelopeIntegrated(conn, "v1"); err != nil || len(old) != 0 {
		t.Fatalf("old version integrated = %v, err = %v", old, err)
	}
}
