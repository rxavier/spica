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
	if has, err := HasAdmin(); err != nil || has {
		t.Fatalf("fresh state hasAdmin=%v err=%v", has, err)
	}
	created, err := CreateAdmin("rafael", "let-me-in")
	if err != nil || !created {
		t.Fatalf("create: created=%v err=%v", created, err)
	}
	if again, err := CreateAdmin("other", "unused-pass"); err != nil || again {
		t.Fatalf("second create: created=%v err=%v", again, err)
	}
	ok, err := CheckPassword("rafael", "let-me-in")
	if err != nil || !ok {
		t.Fatalf("password check: ok=%v err=%v", ok, err)
	}
	for _, pair := range [][2]string{{"rafael", "wrong"}, {"other", "let-me-in"}} {
		if ok, err := CheckPassword(pair[0], pair[1]); err != nil || ok {
			t.Fatalf("CheckPassword(%q,%q) = %v, %v", pair[0], pair[1], ok, err)
		}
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
	if ok, err := CheckPassword("rafael", "new-pass"); err != nil || !ok {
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

func TestResetDoesNotResurrectOldCookie(t *testing.T) {
	setupAuth(t)
	if _, err := CreateAdmin("rafael", "let-me-in"); err != nil {
		t.Fatal(err)
	}
	oldToken, err := Issue()
	if err != nil {
		t.Fatal(err)
	}
	if err := ResetAdmin(); err != nil {
		t.Fatal(err)
	}
	if has, err := HasAdmin(); err != nil || has {
		t.Fatalf("after reset hasAdmin=%v err=%v", has, err)
	}
	if _, err := CreateAdmin("someone", "other-pass"); err != nil {
		t.Fatal(err)
	}
	if Valid(oldToken) {
		t.Fatal("pre-reset cookie validated for the new admin")
	}
	newToken, err := Issue()
	if err != nil || !Valid(newToken) {
		t.Fatalf("new token invalid: %q %v", newToken, err)
	}
}

func TestRevokeSessionsInvalidatesCookies(t *testing.T) {
	setupAuth(t)
	if _, err := CreateAdmin("rafael", "let-me-in"); err != nil {
		t.Fatal(err)
	}
	token, err := Issue()
	if err != nil {
		t.Fatal(err)
	}
	if err := RevokeSessions(); err != nil {
		t.Fatal(err)
	}
	if Valid(token) {
		t.Fatal("session survived logout revocation")
	}
	if username, err := CurrentUsername(); err != nil || username != "rafael" {
		t.Fatalf("account lost after revoke: %q %v", username, err)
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

func TestSetupTokenGeneratedValidatedAndCleared(t *testing.T) {
	setupAuth(t)
	token, err := EnsureSetupToken()
	if err != nil || len(token) != 48 {
		t.Fatalf("token=%q err=%v", token, err)
	}
	info, err := os.Stat(SetupTokenPath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("setup token mode=%v", info.Mode().Perm())
	}
	again, err := EnsureSetupToken()
	if err != nil || again != token {
		t.Fatalf("token changed: %q vs %q, err=%v", again, token, err)
	}
	if ok, err := SetupTokenValid(token); err != nil || !ok {
		t.Fatalf("valid token rejected: %v %v", ok, err)
	}
	for _, bad := range []string{"", "wrong", token + "x"} {
		if ok, err := SetupTokenValid(bad); err != nil || ok {
			t.Fatalf("bad token %q accepted: %v %v", bad, ok, err)
		}
	}
	if err := ClearSetupToken(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(SetupTokenPath()); !os.IsNotExist(err) {
		t.Fatalf("clear left setup token: %v", err)
	}
	if _, err := EnsureSetupToken(); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateAdmin("rafael", "let-me-in"); err != nil {
		t.Fatal(err)
	}
	if err := ResetAdmin(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(SetupTokenPath()); !os.IsNotExist(err) {
		t.Fatalf("reset left setup token: %v", err)
	}
}

func TestShortPasswordRejected(t *testing.T) {
	setupAuth(t)
	if _, err := CreateAdmin("rafael", "short"); err == nil {
		t.Fatal("short password accepted")
	}
	if _, err := CreateAdmin("rafael", "let-me-in"); err != nil {
		t.Fatal(err)
	}
	if _, err := ChangeAdmin("let-me-in", "rafael", "short"); err == nil {
		t.Fatal("short replacement password accepted")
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
	if has, err := HasAdmin(); err != nil || has {
		t.Fatalf("reset left an admin behind: %v %v", has, err)
	}
}
