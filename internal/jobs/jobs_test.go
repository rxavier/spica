package jobs

import (
	"testing"

	"github.com/rxavier/spica/internal/store"
)

func TestJobNotesMatchPythonFormatting(t *testing.T) {
	cases := []struct {
		result  string
		message string
		want    string
	}{
		{`{"tracks":5489,"pools":{},"pruned":0,"changed":false,"failed":0}`, "", "5,489 tracks"},
		{`{"artists":200,"found":31,"releases":0,"release_found":0,"tracks_from_release":0,"inferred":0,"failed":0,"remaining":4800}`, "",
			"200 artists · 31 with genres · 4,800 remaining"},
		{`{"artists":0,"found":0,"releases":200,"release_found":40,"tracks_from_release":600,"inferred":0,"failed":0,"remaining":1200}`, "",
			"200 releases · 40 releases found · 600 tracks from release · 1,200 remaining"},
		{"", "boom", "boom"},
		{"", "", "3 of 10"},
	}
	for _, tc := range cases {
		row := store.Job{Result: tc.result, Message: tc.message, Done: 3, Total: 10}
		if got := note(row); got != tc.want {
			t.Errorf("note(%q,%q)=%q want %q", tc.result, tc.message, got, tc.want)
		}
	}
}

func TestKindRegistryConsistent(t *testing.T) {
	for _, k := range Kinds {
		if KindLabels[k] == "" {
			t.Fatalf("kind %s has no label", k)
		}
	}
	for k := range Sliced {
		if _, ok := KindLabels[k]; !ok {
			t.Fatalf("sliced kind %s not registered", k)
		}
	}
	if _, err := Create(nil, "bogus"); err == nil {
		t.Fatal("unknown kind must be rejected")
	}
}
