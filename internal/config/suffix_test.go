package config

import "testing"

func TestSafeSuffix(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"flac", "flac"}, {".mp3", "mp3"}, {"  ogg ", "ogg"}, {"", ""},
		{"../../etc/passwd", ""}, {"mp3/../../x", ""}, {"toolongextension", ""},
	} {
		if got := SafeSuffix(tc.in); got != tc.want {
			t.Fatalf("SafeSuffix(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
