// Package settings stores the operator's settings in state/settings.json:
// the admin account and the Navidrome connection. index.db is disposable, so
// nothing that must survive a rebuild lives there.
package settings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/rxavier/spica/internal/atomic"
	"github.com/rxavier/spica/internal/config"
)

const (
	AuthAPIKey   = "api_key"
	AuthPassword = "password"
)

// Admin is the single operator account. SessionEpoch is bumped on every
// credential change so old cookies stop working.
type Admin struct {
	Username     string `json:"username,omitempty"`
	PasswordHash string `json:"password_hash,omitempty"`
	SessionEpoch int64  `json:"session_epoch,omitempty"`
}

// Navidrome is the Subsonic server connection. Secrets are write-only in the
// UI and API, never returned.
type Navidrome struct {
	URL      string `json:"url,omitempty"`
	Auth     string `json:"auth,omitempty"`
	APIKey   string `json:"api_key,omitempty"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

// File is the whole settings document.
type File struct {
	Admin     Admin     `json:"admin"`
	Navidrome Navidrome `json:"navidrome"`
}

// Path is state/settings.json for the current state directory.
func Path() string {
	return filepath.Join(config.StateDir, "settings.json")
}

var (
	cacheMu     sync.Mutex
	cachedPath  string
	cachedMtime int64
	cachedSize  int64
	cached      File
	haveCache   bool
	writeMu     sync.Mutex
)

// ResetCache drops the in-memory copy; tests use it when moving state dirs.
func ResetCache() {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	cachedPath = ""
	cachedMtime = 0
	cachedSize = 0
	cached = File{}
	haveCache = false
}

func decode(data []byte) (File, error) {
	var f File
	if len(bytes.TrimSpace(data)) == 0 {
		return f, nil
	}
	if err := json.Unmarshal(data, &f); err != nil {
		return File{}, err
	}
	return f, nil
}

// Load reads the settings file, caching by path, mtime and size.
func Load() (File, error) {
	path := Path()
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		ResetCache()
		return File{}, nil
	}
	if err != nil {
		return File{}, err
	}
	cacheMu.Lock()
	if haveCache && cachedPath == path &&
		cachedMtime == info.ModTime().UnixNano() && cachedSize == info.Size() {
		f := cached
		cacheMu.Unlock()
		return f, nil
	}
	cacheMu.Unlock()

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			ResetCache()
			return File{}, nil
		}
		return File{}, err
	}
	f, err := decode(data)
	if err != nil {
		return File{}, err
	}
	cacheMu.Lock()
	cachedPath = path
	cachedMtime = info.ModTime().UnixNano()
	cachedSize = info.Size()
	cached = f
	haveCache = true
	cacheMu.Unlock()
	return f, nil
}

// Update applies fn to the latest settings and writes them atomically. Only
// this process writes; the worker only reads.
func Update(fn func(*File) error) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	var f File
	data, err := os.ReadFile(Path())
	if err == nil {
		f, err = decode(data)
		if err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := fn(&f); err != nil {
		return err
	}
	data, err = json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	mode := os.FileMode(0o600)
	if err := atomic.WriteBytes(Path(), data, &mode); err != nil {
		return err
	}
	info, err := os.Stat(Path())
	if err != nil {
		ResetCache()
		return nil
	}
	cacheMu.Lock()
	cachedPath = Path()
	cachedMtime = info.ModTime().UnixNano()
	cachedSize = info.Size()
	cached = f
	haveCache = true
	cacheMu.Unlock()
	return nil
}

// NormalizeNavidrome trims the fields and normalizes the auth method.
func NormalizeNavidrome(n Navidrome) Navidrome {
	n.URL = strings.TrimRight(strings.TrimSpace(n.URL), "/")
	n.Auth = strings.ToLower(strings.TrimSpace(n.Auth))
	n.APIKey = strings.TrimSpace(n.APIKey)
	n.Username = strings.TrimSpace(n.Username)
	return n
}

// ValidateNavidrome checks the connection settings are complete and usable.
func ValidateNavidrome(n Navidrome) error {
	if n.URL == "" {
		return errors.New("Navidrome URL is required")
	}
	u, err := url.Parse(n.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("Navidrome URL must be an http:// or https:// address, for example http://navidrome:4533")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return errors.New("Navidrome URL must not have a query string or fragment")
	}
	switch n.Auth {
	case AuthAPIKey:
		if n.APIKey == "" {
			return errors.New("Navidrome API key is required")
		}
	case AuthPassword:
		if n.Username == "" {
			return errors.New("Navidrome username is required")
		}
		if n.Password == "" {
			return errors.New("Navidrome password is required")
		}
	default:
		return fmt.Errorf("unknown Navidrome auth method %q", n.Auth)
	}
	return nil
}

// Configured reports whether Navidrome has a complete connection.
func Configured(n Navidrome) bool {
	return ValidateNavidrome(NormalizeNavidrome(n)) == nil
}

// Navidrome returns the current connection settings.
func NavidromeSettings() (Navidrome, error) {
	f, err := Load()
	if err != nil {
		return Navidrome{}, err
	}
	return f.Navidrome, nil
}

// SetNavidrome validates and saves the connection settings.
func SetNavidrome(n Navidrome) error {
	n = NormalizeNavidrome(n)
	if err := ValidateNavidrome(n); err != nil {
		return err
	}
	return Update(func(f *File) error {
		f.Navidrome = n
		return nil
	})
}

// AdminAccount returns the current admin account.
func AdminAccount() (Admin, error) {
	f, err := Load()
	if err != nil {
		return Admin{}, err
	}
	return f.Admin, nil
}

// CreateAdmin stores the first admin account, failing if one already exists.
// The bool reports whether the account was created.
func CreateAdmin(username, passwordHash string) (bool, error) {
	username = strings.TrimSpace(username)
	if username == "" || passwordHash == "" {
		return false, errors.New("username and password are required")
	}
	created := false
	err := Update(func(f *File) error {
		if f.Admin.Username != "" && f.Admin.PasswordHash != "" {
			return nil
		}
		f.Admin = Admin{Username: username, PasswordHash: passwordHash, SessionEpoch: 1}
		created = true
		return nil
	})
	return created, err
}

// SetAdmin replaces the admin username and hash and bumps the session epoch.
func SetAdmin(username, passwordHash string) (int64, error) {
	username = strings.TrimSpace(username)
	if username == "" || passwordHash == "" {
		return 0, errors.New("username and password are required")
	}
	var epoch int64
	err := Update(func(f *File) error {
		f.Admin.Username = username
		f.Admin.PasswordHash = passwordHash
		f.Admin.SessionEpoch++
		if f.Admin.SessionEpoch <= 0 {
			f.Admin.SessionEpoch = 1
		}
		epoch = f.Admin.SessionEpoch
		return nil
	})
	return epoch, err
}

// ClearAdmin removes the admin account, sending the console back to first-run
// setup and invalidating existing sessions.
func ClearAdmin() error {
	return Update(func(f *File) error {
		f.Admin = Admin{}
		return nil
	})
}
