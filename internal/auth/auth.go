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
	"strconv"
	"strings"
	"time"

	"github.com/rxavier/spica/internal/config"
)

const Cookie = "radio_admin"

func secret() []byte {
	path := config.SessionSecretFile
	_ = os.MkdirAll(dirOf(path), 0o755)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		buf := make([]byte, 32)
		_, _ = rand.Read(buf)
		_, _ = f.WriteString(hex.EncodeToString(buf) + "\n")
		f.Close()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return []byte(strings.TrimSpace(string(data)))
}

func dirOf(path string) string {
	idx := strings.LastIndex(path, "/")
	if idx <= 0 {
		return "."
	}
	return path[:idx]
}

func sign(payload string) string {
	mac := hmac.New(sha256.New, secret())
	mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil))
}

// Issue creates a new admin session token.
func Issue() string {
	expiry := time.Now().Unix() + int64(config.SessionHours*3600)
	payload := "admin|" + strconv.FormatInt(expiry, 10)
	return payload + "|" + sign(payload)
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
	expected := sign(kind + "|" + expiry)
	if subtle.ConstantTimeCompare([]byte(expected), []byte(sig)) != 1 {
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
