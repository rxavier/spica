package auth

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/settings"
)

func setupAuth(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	oldState, oldSecret := config.StateDir, config.SessionSecretFile
	config.StateDir = dir
	config.SessionSecretFile = filepath.Join(dir, ".session-secret")
	settings.ResetCache()
	t.Cleanup(func() {
		config.StateDir, config.SessionSecretFile = oldState, oldSecret
		settings.ResetCache()
	})
	return dir
}

func TestFirstRunCreateAndLogin(t *testing.T) {
	setupAuth(t)
	if HasAdmin() {
		t.Fatal("fresh state must have no admin")
	}
	created, err := CreateAdmin("rafael", "let-me-in")
	if err != nil || !created {
		t.Fatalf("create: created=%v err=%v", created, err)
	}
	if again, err := CreateAdmin("other", "nope"); err != nil || again {
		t.Fatalf("second create: created=%v err=%v", again, err)
	}
	if !CheckPassword("rafael", "let-me-in") || CheckPassword("rafael", "wrong") ||
		CheckPassword("other", "let-me-in") {
		t.Fatal("password check")
	}
	info, err := os.Stat(settings.Path())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("settings mode %v", info.Mode().Perm())
	}
}

func TestCookieIssueValidateTamperAndEpoch(t *testing.T) {
	setupAuth(t)
	if _, err := CreateAdmin("rafael", "let-me-in"); err != nil {
		t.Fatal(err)
	}
	token, err := Issue()
	if err != nil || token == "" {
		t.Fatalf("issue: %q %v", token, err)
	}
	if !Valid(token) {
		t.Fatal("issued token invalid")
	}
	if Valid(token+"x") || Valid("admin|1|99999999999|deadbeef") {
		t.Fatal("tampered token accepted")
	}
	if NeedsRenewal(token) {
		t.Fatal("fresh token should not need renewal")
	}
	info, err := os.Stat(config.SessionSecretFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("secret mode %v", info.Mode().Perm())
	}

	// Changing the password invalidates sessions issued before it.
	if _, err := ChangeAdmin("let-me-in", "rafael", "new-pass"); err != nil {
		t.Fatal(err)
	}
	if Valid(token) {
		t.Fatal("old session survived a password change")
	}
	if !CheckPassword("rafael", "new-pass") {
		t.Fatal("new password rejected")
	}

	if err := os.WriteFile(config.SessionSecretFile, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Issue(); err == nil {
		t.Fatal("empty secret file must not sign tokens")
	}
	if Valid(token) {
		t.Fatal("token must not validate with empty secret")
	}
}

func TestNeedsRenewal(t *testing.T) {
	setupAuth(t)
	if _, err := CreateAdmin("rafael", "let-me-in"); err != nil {
		t.Fatal(err)
	}
	payload := fmt.Sprintf("admin|1|%d", time.Now().Unix()+3600)
	sig, err := sign(payload)
	if err != nil {
		t.Fatal(err)
	}
	old := payload + "|" + sig
	if !Valid(old) {
		t.Fatal("old token invalid")
	}
	if !NeedsRenewal(old) {
		t.Fatal("a session with an hour left should renew")
	}
	fresh, err := Issue()
	if err != nil {
		t.Fatal(err)
	}
	if NeedsRenewal(fresh) {
		t.Fatal("a fresh 30-day session should not renew immediately")
	}
}

func TestResetAndChangeValidation(t *testing.T) {
	setupAuth(t)
	if _, err := CreateAdmin("rafael", "let-me-in"); err != nil {
		t.Fatal(err)
	}
	if _, err := ChangeAdmin("wrong", "rafael", "next"); err == nil {
		t.Fatal("wrong current password accepted")
	}
	if _, err := ChangeAdmin("let-me-in", "rafael", ""); err == nil {
		t.Fatal("no-op change accepted")
	}
	if err := ResetAdmin(); err != nil {
		t.Fatal(err)
	}
	if HasAdmin() {
		t.Fatal("reset left an admin behind")
	}
}
