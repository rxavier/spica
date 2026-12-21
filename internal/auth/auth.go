// Package auth implements the admin password cookie.
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/config"
)

const Cookie = "radio_admin"

var (
	secretMu          sync.Mutex
	cachedSecretPath  string
	cachedSecretMtime int64
	cachedSecretSize  int64
	cachedSecretKey   []byte
)

func secret() ([]byte, error) {
	path := config.SessionSecretFile
	info, statErr := os.Stat(path)
	secretMu.Lock()
	defer secretMu.Unlock()
	if statErr == nil && cachedSecretKey != nil && cachedSecretPath == path &&
		cachedSecretMtime == info.ModTime().UnixNano() &&
		cachedSecretSize == info.Size() {
		return cachedSecretKey, nil
	}
	if statErr != nil {
		if !os.IsNotExist(statErr) {
			cachedSecretKey = nil
			return nil, statErr
		}
		if err := createSecret(path); err != nil {
			cachedSecretKey = nil
			return nil, err
		}
		info, statErr = os.Stat(path)
		if statErr != nil {
			cachedSecretKey = nil
			return nil, statErr
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		cachedSecretKey = nil
		return nil, err
	}
	key := []byte(strings.TrimSpace(string(data)))
	if len(key) == 0 {
		cachedSecretKey = nil
		return nil, os.ErrInvalid
	}
	cachedSecretPath = path
	cachedSecretMtime = info.ModTime().UnixNano()
	cachedSecretSize = info.Size()
	cachedSecretKey = key
	return key, nil
}

func createSecret(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".session-secret-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(hex.EncodeToString(buf) + "\n"); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func sign(payload string) (string, error) {
	key, err := secret()
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// Issue creates a new admin session token.
func Issue() (string, error) {
	expiry := time.Now().Unix() + int64(config.SessionHours*3600)
	payload := "admin|" + strconv.FormatInt(expiry, 10)
	sig, err := sign(payload)
	if err != nil {
		return "", err
	}
	return payload + "|" + sig, nil
}

// Valid checks a session token.
func Valid(token string) bool {
	if token == "" {
		return false
	}
	parts := strings.Split(token, "|")
	if len(parts) != 3 {
		return false
	}
	kind, expiry, sig := parts[0], parts[1], parts[2]
	if kind != "admin" {
		return false
	}
	expected, err := sign(kind + "|" + expiry)
	if err != nil || subtle.ConstantTimeCompare([]byte(expected), []byte(sig)) != 1 {
		return false
	}
	exp, err := strconv.ParseInt(expiry, 10, 64)
	if err != nil {
		return false
	}
	return exp > time.Now().Unix()
}

func CheckPassword(candidate string) bool {
	expected := config.AdminPassword
	if expected == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(expected)) == 1
}

func IsAdmin(r *http.Request) bool {
	c, err := r.Cookie(Cookie)
	return err == nil && Valid(c.Value)
}

// RequireAdmin returns true when authorized; otherwise it writes the refusal.
func RequireAdmin(w http.ResponseWriter, r *http.Request) bool {
	if IsAdmin(r) {
		return true
	}
	http.Error(w, "admin login required", http.StatusUnauthorized)
	return false
}

// RequireAdminPage guards read pages: GET redirects to login, writes get 401.
func RequireAdminPage(w http.ResponseWriter, r *http.Request) bool {
	if IsAdmin(r) {
		return true
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
		return false
	}
	http.Error(w, "admin login required", http.StatusUnauthorized)
	return false
}
