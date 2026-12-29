package settings

import (
	"os"
	"strings"
	"testing"

	"github.com/rxavier/spica/internal/config"
)

func TestSettingsFileUsesSubsonicKey(t *testing.T) {
	oldState := config.StateDir
	config.StateDir = t.TempDir()
	ResetCache()
	t.Cleanup(func() {
		config.StateDir = oldState
		ResetCache()
	})
	if err := SetSubsonic(Subsonic{
		URL: "http://music:4533", Auth: AuthAPIKey, APIKey: "nds_test",
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(Path())
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, `"subsonic"`) || strings.Contains(text, `"navidrome"`) {
		t.Fatalf("settings JSON uses the wrong key: %s", text)
	}
	got, err := SubsonicSettings()
	if err != nil {
		t.Fatal(err)
	}
	if got.URL != "http://music:4533" || got.Auth != AuthAPIKey || got.APIKey != "nds_test" {
		t.Fatalf("round trip = %#v", got)
	}
}

func TestListenBrainzTokenRoundTrip(t *testing.T) {
	oldState := config.StateDir
	config.StateDir = t.TempDir()
	ResetCache()
	t.Cleanup(func() {
		config.StateDir = oldState
		ResetCache()
	})
	if token, err := ListenBrainzToken(); err != nil || token != "" {
		t.Fatalf("initial token = %q, %v", token, err)
	}
	changed, err := SetListenBrainzToken("  lb-token-123  ")
	if err != nil || !changed {
		t.Fatalf("set token = %v, %v", changed, err)
	}
	if token, err := ListenBrainzToken(); err != nil || token != "lb-token-123" {
		t.Fatalf("saved token = %q, %v", token, err)
	}
	changed, err = SetListenBrainzToken("lb-token-123")
	if err != nil || changed {
		t.Fatalf("same token = %v, %v", changed, err)
	}
	if _, err := SetListenBrainzToken("bad token"); err == nil {
		t.Fatal("token with whitespace accepted")
	}
	changed, err = SetListenBrainzToken("")
	if err != nil || !changed {
		t.Fatalf("clear token = %v, %v", changed, err)
	}
	if token, err := ListenBrainzToken(); err != nil || token != "" {
		t.Fatalf("cleared token = %q, %v", token, err)
	}
}
