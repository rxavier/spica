package models

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	fsatomic "github.com/rxavier/spica/internal/atomic"
	"github.com/rxavier/spica/internal/config"
)

//go:embed model-pins.json
var embeddedPins []byte

// Model kinds and shared artifact file names.
const (
	KindRanker = "ranker"
	KindTagger = "tagger"

	ConfigFile  = "config.json"
	WeightsFile = "model.safetensors"

	RankerBaseRepo = "rxavier/spica-ranker"
	TaggerBaseRepo = "rxavier/spica-tagger"
)

// RankerFiles and TaggerFiles are the published artifact files for each kind.
var (
	RankerFiles = []string{ConfigFile, WeightsFile}
	TaggerFiles = []string{ConfigFile, WeightsFile}
)

// ModelError reports that the model set cannot be resolved or loaded.
type ModelError struct {
	msg string
}

func (e *ModelError) Error() string { return e.msg }

func modelErrorf(format string, args ...any) error {
	return &ModelError{msg: fmt.Sprintf(format, args...)}
}

// UnsupportedSchemaError reports an artifact contract this build does not know.
type UnsupportedSchemaError struct {
	ModelError
}

func (e *UnsupportedSchemaError) Error() string { return e.ModelError.Error() }

// Unwrap lets errors.As match a *ModelError as well.
func (e *UnsupportedSchemaError) Unwrap() error { return &e.ModelError }

// UnsupportedSchema is an alias kept for callers that mirror the Python name.
type UnsupportedSchema = UnsupportedSchemaError

// Pin is one model kind's manifest entry. Extra preserves unknown manifest keys
// across rollback rewrites.
type Pin struct {
	Repo     string                     `json:"repo,omitempty"`
	Revision string                     `json:"revision,omitempty"`
	SHA256   string                     `json:"sha256,omitempty"`
	Extra    map[string]json.RawMessage `json:"-"`
}

// MarshalJSON preserves unknown fields from the manifest entry.
func (p Pin) MarshalJSON() ([]byte, error) {
	out := make(map[string]json.RawMessage, len(p.Extra)+3)
	for k, v := range p.Extra {
		out[k] = v
	}
	put := func(key, value string) error {
		if value == "" {
			return nil
		}
		data, err := json.Marshal(value)
		if err != nil {
			return err
		}
		out[key] = data
		return nil
	}
	if err := put("repo", p.Repo); err != nil {
		return nil, err
	}
	if err := put("revision", p.Revision); err != nil {
		return nil, err
	}
	if err := put("sha256", p.SHA256); err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

// Manifest is the deployment's pins by model kind.
type Manifest map[string]Pin

// Manager owns the manifest, pin file, revision store, history and lock paths.
// Zero path fields derive from ModelsDir.
type Manager struct {
	ModelsDir    string
	ManifestPath string
	PinsPath     string // empty uses the embedded model-pins.json
	RevisionsDir string
	HistoryPath  string
	LockPath     string
	Open         OpenFunc
	Log          func(string)
	Now          func() time.Time
	LockTimeout  time.Duration
	LockPoll     time.Duration
}

// NewManager returns a manager rooted at modelsDir.
func NewManager(modelsDir string) *Manager {
	return &Manager{ModelsDir: modelsDir}
}

// DefaultManager returns the manager for the configured models directory.
func DefaultManager() *Manager {
	return NewManager(config.ModelsDir)
}

func (m *Manager) manifestFile() string {
	if m.ManifestPath != "" {
		return m.ManifestPath
	}
	return filepath.Join(m.ModelsDir, "manifest.json")
}

func (m *Manager) revisionsRoot() string {
	if m.RevisionsDir != "" {
		return m.RevisionsDir
	}
	return filepath.Join(m.ModelsDir, "revisions")
}

func (m *Manager) historyFile() string {
	if m.HistoryPath != "" {
		return m.HistoryPath
	}
	return filepath.Join(m.ModelsDir, "history.jsonl")
}

func (m *Manager) lockFile() string {
	if m.LockPath != "" {
		return m.LockPath
	}
	return filepath.Join(m.ModelsDir, ".sync.lock")
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) lockTimeout() time.Duration {
	if m.LockTimeout > 0 {
		return m.LockTimeout
	}
	return 600 * time.Second
}

func (m *Manager) lockPoll() time.Duration {
	if m.LockPoll > 0 {
		return m.LockPoll
	}
	return 500 * time.Millisecond
}

func (m *Manager) opener() OpenFunc {
	if m.Open != nil {
		return m.Open
	}
	return defaultOpen
}

func (m *Manager) logFor(log func(string)) func(string) {
	if log != nil {
		return log
	}
	return m.Log
}

// Current is the live model path for one kind.
func (m *Manager) Current(kind string) string {
	return filepath.Join(m.ModelsDir, kind)
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func statRegularFile(path string) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%s is not a regular file", path)
	}
	return true, nil
}

func parseManifest(data []byte, path string) (Manifest, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, modelErrorf("%s: expected an object of model pins", path)
	}
	var rawObj map[string]json.RawMessage
	if err := json.Unmarshal(data, &rawObj); err != nil {
		return nil, modelErrorf("%s: %v", path, err)
	}
	if rawObj == nil {
		return nil, modelErrorf("%s: expected an object of model pins", path)
	}
	out := make(Manifest, len(rawObj))
	for kind, rawEntry := range rawObj {
		var entry map[string]json.RawMessage
		if err := json.Unmarshal(rawEntry, &entry); err != nil || entry == nil {
			return nil, modelErrorf("%s: %s must be an object", path, kind)
		}
		pin := Pin{Extra: map[string]json.RawMessage{}}
		for key, rawValue := range entry {
			switch key {
			case "repo":
				if err := json.Unmarshal(rawValue, &pin.Repo); err != nil {
					return nil, modelErrorf("%s: %s.repo must be a string: %v", path, kind, err)
				}
			case "revision":
				if err := json.Unmarshal(rawValue, &pin.Revision); err != nil {
					return nil, modelErrorf("%s: %s.revision must be a string: %v", path, kind, err)
				}
			case "sha256":
				if err := json.Unmarshal(rawValue, &pin.SHA256); err != nil {
					return nil, modelErrorf("%s: %s.sha256 must be a string: %v", path, kind, err)
				}
			default:
				pin.Extra[key] = rawValue
			}
		}
		out[kind] = pin
	}
	return out, nil
}

func readManifestFile(path string) (Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, modelErrorf("%s: %v", path, err)
	}
	return parseManifest(data, path)
}

// EmbeddedPins parses the pins shipped with this build.
func EmbeddedPins() (Manifest, error) {
	return parseManifest(embeddedPins, "model-pins.json")
}

func (m *Manager) readPins() (Manifest, error) {
	if m.PinsPath != "" {
		ok, err := statRegularFile(m.PinsPath)
		if err != nil {
			return nil, modelErrorf("%s: %v", m.PinsPath, err)
		}
		if !ok {
			return Manifest{}, nil
		}
		return readManifestFile(m.PinsPath)
	}
	return parseManifest(embeddedPins, "model-pins.json")
}

// ReadManifest returns the deployment's pins, else the ones the image was built with.
func (m *Manager) ReadManifest(path string) (Manifest, error) {
	explicit := path != ""
	if !explicit {
		path = m.manifestFile()
	}
	ok, err := statRegularFile(path)
	if err != nil {
		return nil, modelErrorf("%s: %v", path, err)
	}
	if ok {
		return readManifestFile(path)
	}
	if !explicit || filepath.Clean(path) == filepath.Clean(m.manifestFile()) {
		return m.readPins()
	}
	return nil, modelErrorf("%s: manifest not found", path)
}

// ReadManifest is ReadManifest for the default manager.
func ReadManifest(path string) (Manifest, error) {
	return DefaultManager().ReadManifest(path)
}

// Entry returns one kind's manifest entry, empty when absent.
func (m *Manager) Entry(kind, path string) (Pin, error) {
	manifest, err := m.ReadManifest(path)
	if err != nil {
		return Pin{}, err
	}
	return manifest[kind], nil
}

// Entry is Entry for the default manager.
func Entry(kind, path string) (Pin, error) {
	return DefaultManager().Entry(kind, path)
}

// Revision returns the pinned revision, with the environment override winning.
func (m *Manager) Revision(kind, path string) (string, error) {
	if override := os.Getenv("SPICA_" + strings.ToUpper(kind) + "_REVISION"); override != "" {
		return override, nil
	}
	pin, err := m.Entry(kind, path)
	if err != nil {
		return "", err
	}
	return pin.Revision, nil
}

// Revision is Revision for the default manager.
func Revision(kind, path string) (string, error) {
	return DefaultManager().Revision(kind, path)
}

func writeManifestFile(manifest Manifest, path string) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(manifest); err != nil {
		return err
	}
	return fsatomic.WriteBytes(path, buf.Bytes(), nil)
}

func (m *Manager) writeManifest(manifest Manifest) error {
	return writeManifestFile(manifest, m.manifestFile())
}

// Schema contract handling.

func pyTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case json.Number:
		f, err := x.Float64()
		return err == nil && f != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	default:
		return true
	}
}

// DeclaredSchema is the contract an artifact config declares, or the one its
// shape implies.
func DeclaredSchema(kind string, cfg map[string]any) string {
	if v, ok := cfg["schema"]; ok && pyTruthy(v) {
		if s, ok := v.(string); ok {
			return s
		}
		return fmt.Sprint(v)
	}
	if v, ok := cfg["vector_columns"]; ok && pyTruthy(v) {
		return kind + "-2"
	}
	return kind + "-1"
}

func declaredSchema(kind, explicit string, hasVectorColumns bool) string {
	if explicit != "" {
		return explicit
	}
	if hasVectorColumns {
		return kind + "-2"
	}
	return kind + "-1"
}

func supportedSchemas(kind string) []string {
	switch kind {
	case KindRanker:
		return []string{"ranker-2"}
	case KindTagger:
		return []string{"tagger-1", "tagger-2"}
	}
	return nil
}

func requireSchemaValue(kind, schema string) error {
	for _, supported := range supportedSchemas(kind) {
		if schema == supported {
			return nil
		}
	}
	supports := supportedSchemas(kind)
	parts := make([]string, len(supports))
	for i, supported := range supports {
		parts[i] = "'" + supported + "'"
	}
	return &UnsupportedSchemaError{ModelError: ModelError{msg: fmt.Sprintf(
		"%s artifact declares '%s'; this build supports [%s]. Update the app or pin an older model revision.",
		kind, schema, strings.Join(parts, ", "))}}
}

// RequireSchema checks that this build can load the artifact's contract.
func RequireSchema(kind string, cfg map[string]any) (string, error) {
	schema := DeclaredSchema(kind, cfg)
	if err := requireSchemaValue(kind, schema); err != nil {
		return "", err
	}
	return schema, nil
}

// SchemaOfDirectory reads config.json and returns its declared contract.
func SchemaOfDirectory(kind, directory string) (string, error) {
	configPath := filepath.Join(directory, ConfigFile)
	data, err := os.ReadFile(configPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", modelErrorf("%s is missing", configPath)
		}
		return "", err
	}
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		return "", modelErrorf("%s: %v", configPath, err)
	}
	if cfg == nil {
		return "", modelErrorf("%s: expected a JSON object", configPath)
	}
	return DeclaredSchema(kind, cfg), nil
}

// FilesForKind returns the published artifact file list for a kind.
func FilesForKind(kind string) []string {
	switch kind {
	case KindRanker:
		return append([]string(nil), RankerFiles...)
	case KindTagger:
		return append([]string(nil), TaggerFiles...)
	}
	return nil
}

var sha256File = func(path string) (string, error) {
	digest := sha256.New()
	if err := sha256Into(digest, path); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func sha256Into(digest io.Writer, path string) error {
	handle, err := os.Open(path)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(digest, handle)
	closeErr := handle.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

type verifiedWeights struct {
	sha   string
	stamp string
}

var (
	verifiedMu     sync.Mutex
	verifiedSHA256 = map[string]verifiedWeights{}
)

// A file modified within the filesystem's timestamp granularity can have the
// same mtime and size as its previous contents, so only trust the metadata cache
// once the file has been stable long enough to rule out a same-tick rewrite.
const verifiedSettle = 2 * time.Second

func rememberVerified(path, sha string) {
	info, err := os.Stat(path)
	if err != nil {
		return
	}
	verifiedMu.Lock()
	verifiedSHA256[path] = verifiedWeights{sha: sha, stamp: weightsStamp(info)}
	verifiedMu.Unlock()
}

func fileMatchesSHA(path, expected string) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			verifiedMu.Lock()
			delete(verifiedSHA256, path)
			verifiedMu.Unlock()
			return false, nil
		}
		return false, err
	}
	stamp := weightsStamp(info)
	if time.Since(info.ModTime()) >= verifiedSettle {
		verifiedMu.Lock()
		if cached, ok := verifiedSHA256[path]; ok && cached.sha == expected && cached.stamp == stamp {
			verifiedMu.Unlock()
			return true, nil
		}
		verifiedMu.Unlock()
	}
	got, err := sha256File(path)
	if err != nil {
		return false, err
	}
	matches := got == expected
	verifiedMu.Lock()
	if matches {
		verifiedSHA256[path] = verifiedWeights{sha: expected, stamp: stamp}
	} else {
		delete(verifiedSHA256, path)
	}
	verifiedMu.Unlock()
	return matches, nil
}

func (m *Manager) withLock(log func(string), fn func() error) error {
	lockPath := m.lockFile()
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return err
	}
	handle, err := os.OpenFile(lockPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer handle.Close()
	deadline := m.now().Add(m.lockTimeout())
	waited := false
	for {
		err := syscall.Flock(int(handle.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return err
		}
		if m.now().After(deadline) {
			return modelErrorf("timed out after %.0fs waiting for the model sync lock",
				m.lockTimeout().Seconds())
		}
		if !waited {
			emitLog(log, "models: waiting for another sync to finish")
			waited = true
		}
		time.Sleep(m.lockPoll())
	}
	defer syscall.Flock(int(handle.Fd()), syscall.LOCK_UN)
	return fn()
}

func (m *Manager) filesReady(target string, files []string) bool {
	info, err := os.Stat(target)
	if err != nil || !info.IsDir() {
		return false
	}
	for _, name := range files {
		if !isRegularFile(filepath.Join(target, name)) {
			return false
		}
	}
	return true
}

func (m *Manager) revisionReady(target string, files []string, sha *string) (bool, error) {
	if !m.filesReady(target, files) {
		return false, nil
	}
	if sha == nil || *sha == "" {
		return true, nil
	}
	return fileMatchesSHA(filepath.Join(target, WeightsFile), *sha)
}

func (m *Manager) stance(kind, target string, files []string, sha *string,
	repo string, timeout time.Duration, log func(string)) (err error) {
	revision := filepath.Base(target)
	staging := filepath.Join(m.revisionsRoot(), kind,
		fmt.Sprintf(".tmp-%s-%d", revision, os.Getpid()))
	os.RemoveAll(staging)
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return err
	}
	success := false
	defer func() {
		if !success {
			os.RemoveAll(staging)
		}
	}()
	open := m.opener()
	for _, name := range files {
		emitLog(log, fmt.Sprintf("%s: downloading %s at %s", kind, name, revision))
		part := filepath.Join(staging, name+".part")
		url := fmt.Sprintf("https://huggingface.co/%s/resolve/%s/%s", repo, revision, name)
		if err := downloadTo(open, url, timeout, part); err != nil {
			return err
		}
		targetName := filepath.Join(staging, name)
		if err := os.Rename(part, targetName); err != nil {
			return err
		}
	}
	if sha != nil && *sha != "" {
		got, err := sha256File(filepath.Join(staging, WeightsFile))
		if err != nil {
			return err
		}
		if got != *sha {
			return modelErrorf("%s %s: model.safetensors sha256 %s does not match the pin's %s",
				kind, revision, got, *sha)
		}
	}
	if _, err := SchemaOfDirectory(kind, staging); err != nil {
		return err
	}
	backup := ""
	if _, err := os.Lstat(target); err == nil {
		backup = fmt.Sprintf("%s.old-%d", target, os.Getpid())
		_ = os.RemoveAll(backup)
		if err := os.Rename(target, backup); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(staging, target); err != nil {
		if backup != "" {
			_ = os.Rename(backup, target)
		}
		return err
	}
	if backup != "" {
		_ = os.RemoveAll(backup)
	}
	if sha != nil && *sha != "" {
		rememberVerified(filepath.Join(target, WeightsFile), *sha)
	}
	success = true
	return nil
}

func (m *Manager) legacyArchive(kind string) (string, error) {
	dir := filepath.Join(m.revisionsRoot(), kind)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	base := filepath.Join(dir, fmt.Sprintf("legacy-%d", m.now().Unix()))
	archive := base
	for n := 1; ; n++ {
		if _, err := os.Lstat(archive); os.IsNotExist(err) {
			return archive, nil
		} else if err != nil {
			return "", err
		}
		archive = fmt.Sprintf("%s-%d", base, n)
	}
}

func linkPath(directory, target string) error {
	parent := filepath.Dir(directory)
	base := filepath.Base(directory)
	tmp := filepath.Join(parent,
		fmt.Sprintf(".%s.tmp-%d", base, os.Getpid()))
	if _, err := os.Lstat(tmp); err == nil {
		if err := os.Remove(tmp); err != nil {
			return err
		}
	}
	rel, err := filepath.Rel(parent, target)
	if err != nil {
		return err
	}
	if err := os.Symlink(rel, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, directory); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func resolvePath(path string) (string, error) {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		abs, err := filepath.Abs(resolved)
		if err != nil {
			return "", err
		}
		return abs, nil
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		link, err := os.Readlink(path)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(link) {
			link = filepath.Join(filepath.Dir(path), link)
		}
		abs, err := filepath.Abs(filepath.Clean(link))
		if err != nil {
			return "", err
		}
		return abs, nil
	}
	abs, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	return abs, nil
}

// SyncOptions configures one model sync.
type SyncOptions struct {
	Repo         string
	Files        []string
	Log          func(string)
	ManifestPath string
	Timeout      time.Duration
}

func validRevision(revision string) bool {
	if revision == "" || revision == "." || revision == ".." {
		return false
	}
	if strings.ContainsAny(revision, "/\\\x00") {
		return false
	}
	return filepath.Base(revision) == revision
}

// Sync makes directory the pinned revision of kind. Returns the path.
func Sync(kind, directory string, opts SyncOptions) (string, error) {
	return DefaultManager().Sync(kind, directory, opts)
}

// Sync makes directory the pinned revision of kind. Returns the path.
func (m *Manager) Sync(kind, directory string, opts SyncOptions) (string, error) {
	return m.sync(kind, directory, opts, true)
}

func (m *Manager) sync(kind, directory string, opts SyncOptions, useLock bool) (string, error) {
	if kind != KindRanker && kind != KindTagger {
		return "", modelErrorf("unknown model kind '%s'; expected ['ranker', 'tagger']", kind)
	}
	pin, err := m.Entry(kind, opts.ManifestPath)
	if err != nil {
		return "", err
	}
	repo := pin.Repo
	if repo == "" {
		repo = opts.Repo
	}
	upper := strings.ToUpper(kind)
	override := os.Getenv("SPICA_" + upper + "_REVISION")
	var revision string
	var sha *string
	if override != "" {
		revision = override
		if value := os.Getenv("SPICA_" + upper + "_SHA256"); value != "" {
			v := value
			sha = &v
		}
	} else {
		revision = pin.Revision
		if pin.SHA256 != "" {
			v := pin.SHA256
			sha = &v
		}
		if revision != "" && sha == nil {
			return "", modelErrorf(
				"%s revision %s is pinned without a sha256; the weights cannot be verified",
				kind, revision)
		}
	}
	log := m.logFor(opts.Log)
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 300 * time.Second
	}
	if revision != "" && !validRevision(revision) {
		return "", modelErrorf("%s revision %q is not a safe revision name", kind, revision)
	}
	var result string
	run := func() error {
		prevLink := ""
		prevSymlink := false
		prevHad := false
		if info, lerr := os.Lstat(directory); lerr == nil {
			prevHad = true
			if info.Mode()&os.ModeSymlink != 0 {
				prevSymlink = true
				if resolved, rerr := resolvePath(directory); rerr == nil {
					prevLink = resolved
				}
			}
		}
		if revision == "" {
			base := fmt.Sprintf("https://huggingface.co/%s/resolve/main/", repo)
			if _, err := fetchWithOpen(directory, base, opts.Files, timeout, log, m.opener()); err != nil {
				return err
			}
			result = directory
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(directory), 0o755); err != nil {
			return err
		}
		target := filepath.Join(m.revisionsRoot(), kind, revision)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		ready, err := m.revisionReady(target, opts.Files, sha)
		if err != nil {
			return err
		}
		adopted := false
		validated := false
		if !ready {
			liveMatches := false
			if sha != nil && *sha != "" {
				if info, err := os.Stat(directory); err == nil && info.IsDir() {
					if linfo, lerr := os.Lstat(directory); lerr == nil &&
						linfo.Mode()&os.ModeSymlink == 0 {
						weightsPath := filepath.Join(directory, WeightsFile)
						if isRegularFile(weightsPath) {
							ok, err := fileMatchesSHA(weightsPath, *sha)
							if err != nil {
								return err
							}
							if ok {
								liveMatches = true
							}
						}
					}
				}
			}
			if liveMatches {
				raw, err := os.ReadFile(filepath.Join(directory, ConfigFile))
				if err != nil {
					return err
				}
				var cfg map[string]any
				if err := json.Unmarshal(raw, &cfg); err != nil {
					return err
				}
				if _, err := RequireSchema(kind, cfg); err != nil {
					return err
				}
				if err := os.Rename(directory, target); err != nil {
					return err
				}
				adopted = true
				validated = true
				rememberVerified(filepath.Join(target, WeightsFile), *sha)
				emitLog(log, fmt.Sprintf("%s: adopted the installed revision %s", kind, revision))
			} else {
				if err := m.stance(kind, target, opts.Files, sha, repo, timeout, log); err != nil {
					return err
				}
			}
		}
		if !validated {
			raw, err := os.ReadFile(filepath.Join(target, ConfigFile))
			if err != nil {
				return err
			}
			var cfg map[string]any
			if err := json.Unmarshal(raw, &cfg); err != nil {
				return err
			}
			if _, err := RequireSchema(kind, cfg); err != nil {
				return err
			}
		}
		archived := ""
		if info, err := os.Stat(directory); err == nil && info.IsDir() {
			if linfo, lerr := os.Lstat(directory); lerr == nil &&
				linfo.Mode()&os.ModeSymlink == 0 {
				archive, err := m.legacyArchive(kind)
				if err != nil {
					return err
				}
				if err := os.Rename(directory, archive); err != nil {
					return err
				}
				archived = archive
				emitLog(log, fmt.Sprintf("%s: moved the previous folder to %s", kind, archive))
			}
		}
		restoreArchived := func() {
			if archived == "" {
				return
			}
			_ = os.Remove(directory)
			if err := os.Rename(archived, directory); err != nil {
				emitLog(log, fmt.Sprintf("%s: restore archived folder %s: %v", kind, archived, err))
			}
		}
		restorePrevious := func() {
			if archived != "" {
				restoreArchived()
				return
			}
			if adopted {
				_ = os.Remove(directory)
				if err := os.Rename(target, directory); err != nil {
					emitLog(log, fmt.Sprintf("%s: restore adopted folder %s: %v", kind, directory, err))
				}
				return
			}
			if prevSymlink && prevLink != "" {
				if err := linkPath(directory, prevLink); err != nil {
					emitLog(log, fmt.Sprintf("%s: restore model link %s: %v", kind, directory, err))
				}
				return
			}
			if !prevHad {
				if err := os.Remove(directory); err != nil && !os.IsNotExist(err) {
					emitLog(log, fmt.Sprintf("%s: remove new model link %s: %v", kind, directory, err))
				}
			}
		}
		same := false
		if linfo, lerr := os.Lstat(directory); lerr == nil &&
			linfo.Mode()&os.ModeSymlink != 0 {
			resolvedDir, errDir := resolvePath(directory)
			resolvedTarget, errTarget := resolvePath(target)
			if errDir == nil && errTarget == nil && resolvedDir == resolvedTarget {
				same = true
			}
		}
		if !same {
			if err := linkPath(directory, target); err != nil {
				restorePrevious()
				return err
			}
		}
		revCopy := revision
		repoCopy := repo
		rows := make([]historyRow, 0, 2)
		if archived != "" {
			rows = append(rows, historyRow{At: m.now().Unix(), Kind: kind, Archived: archived})
		}
		rows = append(rows, historyRow{
			At: m.now().Unix(), Kind: kind, Revision: &revCopy, Repo: &repoCopy, SHA256: sha,
		})
		if err := m.appendHistoryRows(rows); err != nil {
			restorePrevious()
			return err
		}
		result = directory
		return nil
	}
	if useLock {
		err = m.withLock(log, run)
	} else {
		err = run()
	}
	return result, err
}

type historyRow struct {
	At       int64   `json:"at"`
	Kind     string  `json:"kind"`
	Revision *string `json:"revision"`
	Repo     *string `json:"repo"`
	SHA256   *string `json:"sha256"`
	Archived string  `json:"archived,omitempty"`
}

type historyEntry struct {
	At       int64   `json:"at"`
	Kind     string  `json:"kind"`
	Revision *string `json:"revision"`
	Repo     *string `json:"repo"`
	SHA256   *string `json:"sha256"`
	Archived *string `json:"archived"`
}

func (m *Manager) appendHistoryRows(rows []historyRow) error {
	if len(rows) == 0 {
		return nil
	}
	history := m.historyFile()
	if err := os.MkdirAll(filepath.Dir(history), 0o755); err != nil {
		return err
	}
	var data []byte
	for _, row := range rows {
		encoded, err := json.Marshal(row)
		if err != nil {
			return err
		}
		data = append(data, encoded...)
		data = append(data, '\n')
	}
	handle, err := os.OpenFile(history, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, writeErr := handle.Write(data)
	closeErr := handle.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func (m *Manager) previous(kind string) (*historyEntry, error) {
	data, err := os.ReadFile(m.historyFile())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var rows []historyEntry
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		var row historyEntry
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return nil, err
		}
		if row.Kind == kind && row.Revision != nil && *row.Revision != "" {
			rows = append(rows, row)
		}
	}
	if len(rows) == 0 {
		return nil, nil
	}
	latest := *rows[len(rows)-1].Revision
	for i := len(rows) - 2; i >= 0; i-- {
		if rows[i].Revision != nil && *rows[i].Revision != latest {
			return &rows[i], nil
		}
	}
	return nil, nil
}

// syncKind syncs one model kind into its live directory using its base repo
// and published file list.
func (m *Manager) syncKind(kind string, log func(string)) (string, error) {
	repo := RankerBaseRepo
	if kind == KindTagger {
		repo = TaggerBaseRepo
	}
	return m.Sync(kind, m.Current(kind), SyncOptions{
		Repo:  repo,
		Files: FilesForKind(kind),
		Log:   log,
	})
}

// SyncPinned fetches the pinned ranker and tagger revisions.
func SyncPinned(log func(string)) error {
	m := DefaultManager()
	for _, kind := range []string{KindRanker, KindTagger} {
		if _, err := m.syncKind(kind, log); err != nil {
			return err
		}
	}
	return nil
}

// Rollback pins the previous revision of kind and syncs it.
func Rollback(kind string, log func(string)) (string, error) {
	return DefaultManager().Rollback(kind, log)
}

// Rollback pins the previous revision of kind and syncs it.
func (m *Manager) Rollback(kind string, log func(string)) (string, error) {
	if kind != KindRanker && kind != KindTagger {
		return "", modelErrorf("unknown model kind '%s'", kind)
	}
	envKey := "SPICA_" + strings.ToUpper(kind) + "_REVISION"
	if os.Getenv(envKey) != "" {
		return "", modelErrorf(
			"%s is set; it wins over the manifest, so a rollback would be ignored. Unset it and pin in the manifest instead.",
			envKey)
	}
	log = m.logFor(log)
	var current string
	err := m.withLock(log, func() error {
		previous, err := m.previous(kind)
		if err != nil {
			return err
		}
		if previous == nil {
			return modelErrorf("no earlier %s revision in %s", kind, m.historyFile())
		}
		manifest, err := m.ReadManifest("")
		if err != nil {
			return err
		}
		pin := manifest[kind]
		if previous.Repo != nil && *previous.Repo != "" {
			pin.Repo = *previous.Repo
		}
		if !validRevision(*previous.Revision) {
			return modelErrorf("%s revision %q is not a safe revision name", kind, *previous.Revision)
		}
		pin.Revision = *previous.Revision
		sha := ""
		if previous.SHA256 != nil {
			sha = *previous.SHA256
		}
		if sha == "" {
			target := filepath.Join(m.revisionsRoot(), kind, pin.Revision)
			weightsPath := filepath.Join(target, WeightsFile)
			if !isRegularFile(weightsPath) {
				return modelErrorf(
					"the %s revision %s has no recorded sha256 and is not on disk; pin it manually",
					kind, pin.Revision)
			}
			sha, err = sha256File(weightsPath)
			if err != nil {
				return err
			}
		}
		pin.SHA256 = sha
		manifest[kind] = pin
		emitLog(log, fmt.Sprintf("%s: pinning back to %s", kind, pin.Revision))
		manifestPath := m.manifestFile()
		original, readErr := os.ReadFile(manifestPath)
		hadManifest := readErr == nil
		if readErr != nil && !os.IsNotExist(readErr) {
			return readErr
		}
		if err := os.MkdirAll(filepath.Dir(manifestPath), 0o755); err != nil {
			return err
		}
		if err := m.writeManifest(manifest); err != nil {
			return err
		}
		restoreManifest := func() error {
			if !hadManifest {
				if err := os.Remove(manifestPath); err != nil && !os.IsNotExist(err) {
					return err
				}
				return nil
			}
			mode := os.FileMode(0o644)
			return fsatomic.WriteBytes(manifestPath, original, &mode)
		}
		if _, err := m.sync(kind, m.Current(kind), SyncOptions{
			Repo:  pin.Repo,
			Files: FilesForKind(kind),
			Log:   log,
		}, false); err != nil {
			if restoreErr := restoreManifest(); restoreErr != nil {
				return fmt.Errorf("%w (restoring manifest failed: %v)", err, restoreErr)
			}
			return err
		}
		current = m.Current(kind)
		return nil
	})
	if err != nil {
		return "", err
	}
	return current, nil
}

// StatusItem is one row of the models status report.
type StatusItem struct {
	Kind           string  `json:"kind"`
	Revision       *string `json:"revision"`
	Path           string  `json:"path"`
	Link           *string `json:"link"`
	Schema         *string `json:"schema"`
	ModelID        *string `json:"model_id"`
	LinkMatchesPin *bool   `json:"link_matches_pin"`
	Error          string  `json:"error,omitempty"`
}

// Status reports what is pinned, what is on disk and the contract installed.
func Status() ([]StatusItem, error) {
	return DefaultManager().Status()
}

// Status reports what is pinned, what is on disk and the contract installed.
func (m *Manager) Status() ([]StatusItem, error) {
	out := make([]StatusItem, 0, 2)
	for _, kind := range []string{KindRanker, KindTagger} {
		rev, err := m.Revision(kind, "")
		if err != nil {
			return nil, err
		}
		directory := m.Current(kind)
		item := StatusItem{Kind: kind, Path: directory}
		if rev != "" {
			value := rev
			item.Revision = &value
		}
		if info, err := os.Lstat(directory); err == nil && info.Mode()&os.ModeSymlink != 0 {
			resolved, err := resolvePath(directory)
			if err != nil {
				resolved = directory
			}
			item.Link = &resolved
			matches := item.Revision != nil && filepath.Base(resolved) == *item.Revision
			item.LinkMatchesPin = &matches
		}
		schema, err := SchemaOfDirectory(kind, directory)
		if err != nil {
			item.Error = err.Error()
		} else {
			value := schema
			item.Schema = &value
			modelID, err := ModelID(directory, FilesForKind(kind))
			if err != nil {
				item.Error = err.Error()
			} else {
				value := modelID
				item.ModelID = &value
			}
		}
		out = append(out, item)
	}
	return out, nil
}
