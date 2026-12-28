// Package auth implements the admin account and signed session cookie.
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rxavier/spica/internal/atomic"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/settings"
	"golang.org/x/crypto/bcrypt"
)

const (
	Cookie         = "radio_admin"
	MinPasswordLen = 8
	setupTokenFile = "setup-token"
)

var (
	secretMu          sync.Mutex
	cachedSecretPath  string
	cachedSecretMtime int64
	cachedSecretSize  int64
	cachedSecretIno   uint64
	cachedSecretKey   []byte

	setupTokenMu sync.Mutex

	dummyHashOnce sync.Once
	dummyHash     []byte
)

func secretInode(info os.FileInfo) uint64 {
	if info != nil {
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			return st.Ino
		}
	}
	return 0
}

func secret() ([]byte, error) {
	path := config.SessionSecretFile
	info, statErr := os.Stat(path)
	secretMu.Lock()
	defer secretMu.Unlock()
	if statErr == nil && cachedSecretKey != nil && cachedSecretPath == path &&
		cachedSecretMtime == info.ModTime().UnixNano() &&
		cachedSecretSize == info.Size() && cachedSecretIno == secretInode(info) {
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
	cachedSecretIno = secretInode(info)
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
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	err = os.Link(tmpPath, path)
	if err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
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

func currentAdmin() (settings.Admin, bool, error) {
	f, err := settings.Load()
	if err != nil {
		return settings.Admin{}, false, err
	}
	a := f.Admin
	ok := a.Username != "" && a.PasswordHash != ""
	return a, ok, nil
}

// HasAdmin reports whether the first-run admin account has been created.
func HasAdmin() (bool, error) {
	_, ok, err := currentAdmin()
	return ok, err
}

// CurrentUsername returns the stored admin username, or "".
func CurrentUsername() (string, error) {
	a, ok, err := currentAdmin()
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil
	}
	return a.Username, nil
}

func validUsername(username string) error {
	username = strings.TrimSpace(username)
	if username == "" {
		return errors.New("username is required")
	}
	if utf8.RuneCountInString(username) > 64 {
		return errors.New("username must be 64 characters or fewer")
	}
	for _, r := range username {
		if unicode.IsControl(r) {
			return errors.New("username contains invalid characters")
		}
	}
	return nil
}

func hashPassword(password string) (string, error) {
	if password == "" {
		return "", errors.New("password is required")
	}
	if utf8.RuneCountInString(password) < MinPasswordLen {
		return "", fmt.Errorf("password must be at least %d characters", MinPasswordLen)
	}
	if len(password) > 72 {
		return "", errors.New("password must be 72 bytes or fewer")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(hash), nil
}

// CreateAdmin creates the first admin account. It returns false when one
// already exists.
func CreateAdmin(username, password string) (bool, error) {
	username = strings.TrimSpace(username)
	if err := validUsername(username); err != nil {
		return false, err
	}
	hash, err := hashPassword(password)
	if err != nil {
		return false, err
	}
	return settings.CreateAdmin(username, hash)
}

// ChangeAdmin verifies the current password and updates the username and/or
// password. An empty newPassword keeps the current hash. The session epoch is
// bumped, so callers should issue a fresh cookie.
func ChangeAdmin(currentPassword, newUsername, newPassword string) (string, error) {
	a, ok, err := currentAdmin()
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errors.New("no admin account")
	}
	if currentPassword == "" {
		return "", errors.New("current password is required")
	}
	if bcrypt.CompareHashAndPassword([]byte(a.PasswordHash), []byte(currentPassword)) != nil {
		return "", errors.New("current password is wrong")
	}
	newUsername = strings.TrimSpace(newUsername)
	if err := validUsername(newUsername); err != nil {
		return "", err
	}
	hash := a.PasswordHash
	if newPassword != "" {
		hash, err = hashPassword(newPassword)
		if err != nil {
			return "", err
		}
	}
	if newUsername == a.Username && hash == a.PasswordHash {
		return "", errors.New("nothing changed")
	}
	if _, err := settings.SetAdmin(newUsername, hash); err != nil {
		return "", err
	}
	return newUsername, nil
}

// SetupTokenPath is the one-time first-run setup token file in the state dir.
func SetupTokenPath() string {
	return filepath.Join(config.StateDir, setupTokenFile)
}

// EnsureSetupToken returns the first-run setup token, creating one when the
// state directory has none yet.
func EnsureSetupToken() (string, error) {
	setupTokenMu.Lock()
	defer setupTokenMu.Unlock()
	path := SetupTokenPath()
	data, err := os.ReadFile(path)
	if err == nil {
		token := strings.TrimSpace(string(data))
		if token == "" {
			return "", os.ErrInvalid
		}
		return token, nil
	}
	if !os.IsNotExist(err) {
		return "", err
	}
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	token := hex.EncodeToString(buf)
	mode := os.FileMode(0o600)
	if err := atomic.Write(path, token+"\n", &mode); err != nil {
		return "", err
	}
	return token, nil
}

// SetupTokenValid reports whether candidate matches the stored setup token.
func SetupTokenValid(candidate string) (bool, error) {
	token, err := EnsureSetupToken()
	if err != nil {
		return false, err
	}
	candidate = strings.TrimSpace(candidate)
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(token)) == 1, nil
}

// ClearSetupToken removes the first-run setup token (after setup succeeds).
func ClearSetupToken() error {
	setupTokenMu.Lock()
	defer setupTokenMu.Unlock()
	err := os.Remove(SetupTokenPath())
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// ResetAdmin removes the admin account, so the next visit to /admin/login
// creates a new one with a fresh setup token.
func ResetAdmin() error {
	if err := ClearSetupToken(); err != nil {
		return err
	}
	return settings.ClearAdmin()
}

// RevokeSessions invalidates every issued admin cookie (used by logout).
func RevokeSessions() error {
	return settings.BumpSessionEpoch()
}

// Issue creates a new admin session token.
func Issue() (string, error) {
	a, ok, err := currentAdmin()
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errors.New("no admin account")
	}
	expiry := time.Now().Unix() + int64(config.SessionHours*3600)
	payload := fmt.Sprintf("admin|%d|%d", a.SessionEpoch, expiry)
	sig, err := sign(payload)
	if err != nil {
		return "", err
	}
	return payload + "|" + sig, nil
}

type tokenParts struct {
	epoch  int64
	expiry int64
	sig    string
}

func parseToken(token string) (tokenParts, bool) {
	parts := strings.Split(token, "|")
	if len(parts) != 4 || parts[0] != "admin" {
		return tokenParts{}, false
	}
	epoch, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return tokenParts{}, false
	}
	expiry, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return tokenParts{}, false
	}
	return tokenParts{epoch: epoch, expiry: expiry, sig: parts[3]}, true
}

// Valid checks a session token.
func Valid(token string) bool {
	if token == "" {
		return false
	}
	parts, ok := parseToken(token)
	if !ok {
		return false
	}
	expected, err := sign(fmt.Sprintf("admin|%d|%d", parts.epoch, parts.expiry))
	if err != nil || subtle.ConstantTimeCompare([]byte(expected), []byte(parts.sig)) != 1 {
		return false
	}
	a, hasAdmin, err := currentAdmin()
	if err != nil || !hasAdmin || a.SessionEpoch != parts.epoch {
		return false
	}
	return parts.expiry > time.Now().Unix()
}

// NeedsRenewal reports whether a valid session is old enough to refresh the
// rolling 30-day cookie. A session used at least once a day stays alive.
func NeedsRenewal(token string) bool {
	parts, ok := parseToken(token)
	if !ok {
		return false
	}
	total := int64(config.SessionHours * 3600)
	remaining := parts.expiry - time.Now().Unix()
	renewAfter := total - 24*3600
	if total <= 2*86400 {
		renewAfter = total / 2
	}
	return remaining < renewAfter
}

// CheckPassword verifies the admin username and password. A settings read
// error is returned separately from a wrong credential. The bcrypt work runs
// even when the username does not match, so login latency does not reveal
// whether the guessed username exists.
func CheckPassword(username, password string) (bool, error) {
	a, ok, err := currentAdmin()
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	userOK := subtle.ConstantTimeCompare([]byte(strings.TrimSpace(username)), []byte(a.Username)) == 1
	hash := []byte(a.PasswordHash)
	if !userOK {
		dummyHashOnce.Do(func() {
			dummyHash, _ = bcrypt.GenerateFromPassword([]byte("spica-invalid-user"), bcrypt.DefaultCost)
		})
		hash = dummyHash
	}
	passOK := bcrypt.CompareHashAndPassword(hash, []byte(password)) == nil
	return userOK && passOK, nil
}

func IsAdmin(r *http.Request) bool {
	c, err := r.Cookie(Cookie)
	return err == nil && Valid(c.Value)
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
