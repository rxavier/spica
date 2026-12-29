// Package settings stores the operator's settings in state/settings.json:
// the admin account, the Subsonic server connection and the optional
// ListenBrainz token. index.db is disposable, so nothing that must survive a
// rebuild lives there.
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
	"syscall"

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

// Subsonic holds the Subsonic/OpenSubsonic server connection settings. Secrets
// are write-only in the UI and API, never returned.
type Subsonic struct {
	URL      string `json:"url,omitempty"`
	Auth     string `json:"auth,omitempty"`
	APIKey   string `json:"api_key,omitempty"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

// ListenBrainz holds the optional personal user token for artist popularity
// lookups. Empty means use anonymous artist totals instead of top recordings.
type ListenBrainz struct {
	Token string `json:"token,omitempty"`
}

// File is the whole settings document.
type File struct {
	Admin        Admin        `json:"admin"`
	Subsonic     Subsonic     `json:"subsonic"`
	ListenBrainz ListenBrainz `json:"listenbrainz"`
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
	cachedIno   uint64
	cached      File
	haveCache   bool
	writeMu     sync.Mutex
)

func inodeOf(info os.FileInfo) uint64 {
	if info != nil {
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			return st.Ino
		}
	}
	return 0
}

// ResetCache drops the in-memory copy; tests use it when moving state dirs.
func ResetCache() {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	cachedPath = ""
	cachedMtime = 0
	cachedSize = 0
	cachedIno = 0
	cached = File{}
	haveCache = false
}

func decode(data []byte) (File, error) {
	var f File
	if len(bytes.TrimSpace(data)) == 0 {
		return File{}, errors.New("settings file is empty")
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
	ino := inodeOf(info)
	cacheMu.Lock()
	if haveCache && cachedPath == path &&
		cachedMtime == info.ModTime().UnixNano() && cachedSize == info.Size() &&
		cachedIno == ino {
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
	cachedIno = ino
	cached = f
	haveCache = true
	cacheMu.Unlock()
	return f, nil
}

func lockUpdate() (*os.File, error) {
	dir := filepath.Dir(Path())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, ".settings.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func unlockUpdate(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
}

// Update applies fn to the latest settings and writes them atomically. Both
// the in-process mutex and a file lock serialize the read-modify-write across
// the picker and CLI processes sharing the state directory.
func Update(fn func(*File) error) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	lock, err := lockUpdate()
	if err != nil {
		return err
	}
	defer unlockUpdate(lock)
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
	cachedIno = inodeOf(info)
	cached = f
	haveCache = true
	cacheMu.Unlock()
	return nil
}

// NormalizeSubsonic trims the fields and normalizes the auth method.
func NormalizeSubsonic(n Subsonic) Subsonic {
	n.URL = strings.TrimRight(strings.TrimSpace(n.URL), "/")
	n.Auth = strings.ToLower(strings.TrimSpace(n.Auth))
	n.APIKey = strings.TrimSpace(n.APIKey)
	n.Username = strings.TrimSpace(n.Username)
	return n
}

// ValidateSubsonic checks the connection settings are complete and usable.
func ValidateSubsonic(n Subsonic) error {
	if n.URL == "" {
		return errors.New("Subsonic server URL is required")
	}
	u, err := url.Parse(n.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("Subsonic server URL must be an http:// or https:// address, for example http://host:4533")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return errors.New("Subsonic server URL must not have a query string or fragment")
	}
	switch n.Auth {
	case AuthAPIKey:
		if n.APIKey == "" {
			return errors.New("API key is required")
		}
	case AuthPassword:
		if n.Username == "" {
			return errors.New("username is required")
		}
		if n.Password == "" {
			return errors.New("password is required")
		}
	default:
		return fmt.Errorf("unknown auth method %q", n.Auth)
	}
	return nil
}

// Configured reports whether the Subsonic server connection is complete.
func Configured(n Subsonic) bool {
	return ValidateSubsonic(NormalizeSubsonic(n)) == nil
}

// SubsonicSettings returns the current Subsonic server connection settings.
func SubsonicSettings() (Subsonic, error) {
	f, err := Load()
	if err != nil {
		return Subsonic{}, err
	}
	return f.Subsonic, nil
}

// SetSubsonic validates and saves the Subsonic server connection settings.
func SetSubsonic(n Subsonic) error {
	n = NormalizeSubsonic(n)
	if err := ValidateSubsonic(n); err != nil {
		return err
	}
	return Update(func(f *File) error {
		f.Subsonic = n
		return nil
	})
}

// ListenBrainzToken returns the saved ListenBrainz user token, if any.
func ListenBrainzToken() (string, error) {
	f, err := Load()
	if err != nil {
		return "", err
	}
	return f.ListenBrainz.Token, nil
}

// SetListenBrainzToken validates and saves the optional ListenBrainz token,
// reporting whether it changed. An empty token clears it.
func SetListenBrainzToken(token string) (bool, error) {
	token = strings.TrimSpace(token)
	if strings.ContainsAny(token, " \t\r\n") {
		return false, errors.New("ListenBrainz token must be a single value with no spaces")
	}
	changed := false
	err := Update(func(f *File) error {
		if f.ListenBrainz.Token == token {
			return nil
		}
		f.ListenBrainz.Token = token
		changed = true
		return nil
	})
	return changed, err
}

// CreateAdmin stores the first admin account, failing if one already exists.
// The bool reports whether the account was created. The session epoch advances
// across resets instead of restarting at 1, so pre-reset cookies stay invalid.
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
		epoch := f.Admin.SessionEpoch + 1
		if epoch <= 0 {
			epoch = 1
		}
		f.Admin = Admin{Username: username, PasswordHash: passwordHash, SessionEpoch: epoch}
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

// BumpSessionEpoch invalidates every existing admin cookie while keeping the
// account itself (used by logout).
func BumpSessionEpoch() error {
	return Update(func(f *File) error {
		if f.Admin.Username == "" && f.Admin.PasswordHash == "" {
			return nil
		}
		f.Admin.SessionEpoch++
		if f.Admin.SessionEpoch <= 0 {
			f.Admin.SessionEpoch = 1
		}
		return nil
	})
}

// ClearAdmin removes the admin account, sending the console back to first-run
// setup and invalidating existing sessions. The epoch is kept so that creating
// a new account later does not reuse an old cookie's epoch.
func ClearAdmin() error {
	return Update(func(f *File) error {
		f.Admin.Username = ""
		f.Admin.PasswordHash = ""
		return nil
	})
}
