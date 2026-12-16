package auth

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rxavier/spica/internal/config"
)

func TestCookieIssueValidateTamperAndEmptySecret(t *testing.T) {
	dir := t.TempDir()
	oldSecret := config.SessionSecretFile
	oldPass := config.AdminPassword
	config.SessionSecretFile = filepath.Join(dir, ".session-secret")
	config.AdminPassword = "let-me-in"
	defer func() {
		config.SessionSecretFile = oldSecret
		config.AdminPassword = oldPass
	}()
	token, err := Issue()
	if err != nil || token == "" {
		t.Fatalf("issue: %q %v", token, err)
	}
	if !Valid(token) {
		t.Fatal("issued token invalid")
	}
	if Valid(token+"x") || Valid("admin|99999999999|deadbeef") {
		t.Fatal("tampered token accepted")
	}
	info, err := os.Stat(config.SessionSecretFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("secret mode %v", info.Mode().Perm())
	}
	if !CheckPassword("let-me-in") || CheckPassword("wrong") {
		t.Fatal("password check")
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
