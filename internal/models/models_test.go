package models

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/config"
)

var supportedRankerConfig = []byte(`{"vector_columns": ["v0"]}`)

func shaHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func newTestManager(t *testing.T) *Manager {
	t.Helper()
	dir := t.TempDir()
	return &Manager{
		ModelsDir: dir,
		PinsPath:  filepath.Join(dir, "model-pins.json"),
		LockPoll:  5 * time.Millisecond,
		Log:       func(string) {},
	}
}

type fakeServer struct {
	mu    sync.Mutex
	files map[string][]byte
	calls []string
}

func (s *fakeServer) open(url string, timeout time.Duration) (io.ReadCloser, error) {
	s.mu.Lock()
	s.calls = append(s.calls, url)
	s.mu.Unlock()
	parts := strings.Split(url, "/")
	key := parts[len(parts)-2] + "/" + parts[len(parts)-1]
	data, ok := s.files[key]
	if !ok {
		return nil, fmt.Errorf("file not found: %s", url)
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (s *fakeServer) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

func (s *fakeServer) clearCalls() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = nil
}

func writeManifestEntries(t *testing.T, m *Manager, entries Manifest) {
	t.Helper()
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(m.manifestFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.manifestFile(), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func setPin(t *testing.T, m *Manager, kind, revision string, data []byte, sha string) Pin {
	t.Helper()
	if sha == "" {
		sha = shaHex(data)
	}
	pin := Pin{Repo: "r/x", Revision: revision, SHA256: sha}
	writeManifestEntries(t, m, Manifest{kind: pin})
	return pin
}

func resolveBase(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("EvalSymlinks(%s): %v", path, err)
	}
	return filepath.Base(resolved)
}

func TestEmbeddedPins(t *testing.T) {
	pins, err := EmbeddedPins()
	if err != nil {
		t.Fatalf("EmbeddedPins: %v", err)
	}
	ranker := pins[KindRanker]
	if ranker.Repo != "rxavier/spica-ranker" || ranker.Revision != "5fb2f96a" ||
		ranker.SHA256 != "c3dec77f5d10fc787f63c5c56af05009458918012da2dbd1ae634bb381ae5486" {
		t.Fatalf("unexpected ranker pin: %+v", ranker)
	}
	tagger := pins[KindTagger]
	if tagger.Repo != "rxavier/spica-tagger" || tagger.Revision != "bcd896ac" ||
		tagger.SHA256 != "c7adf352829e26262515ac94def2919680640779b619282f14339d212d28628a" {
		t.Fatalf("unexpected tagger pin: %+v", tagger)
	}
}

func TestSyncDownloadsPinnedRevisionAndLinksIt(t *testing.T) {
	m := newTestManager(t)
	setPin(t, m, KindRanker, "v1", []byte("weights-v1"), "")
	server := &fakeServer{files: map[string][]byte{
		"v1/config.json":       supportedRankerConfig,
		"v1/model.safetensors": []byte("weights-v1"),
	}}
	m.Open = server.open
	live := filepath.Join(m.ModelsDir, "live")
	opts := SyncOptions{Repo: "r/x", Files: []string{ConfigFile, WeightsFile}}
	if _, err := m.Sync(KindRanker, live, opts); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	info, err := os.Lstat(live)
	if err != nil {
		t.Fatalf("Lstat live: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("live is not a symlink")
	}
	link, err := os.Readlink(live)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.IsAbs(link) {
		t.Fatalf("symlink %q is absolute, want relative", link)
	}
	if data, err := os.ReadFile(filepath.Join(live, ConfigFile)); err != nil ||
		!bytes.Equal(data, supportedRankerConfig) {
		t.Fatalf("live config = %q, %v", data, err)
	}
	if info, err := os.Stat(filepath.Join(m.ModelsDir, "revisions", KindRanker, "v1")); err != nil || !info.IsDir() {
		t.Fatalf("revision store missing: %v", err)
	}
	if server.callCount() != 2 {
		t.Fatalf("calls = %d, want 2", server.callCount())
	}
	server.clearCalls()
	if _, err := m.Sync(KindRanker, live, opts); err != nil {
		t.Fatalf("second Sync: %v", err)
	}
	if server.callCount() != 0 {
		t.Fatalf("second sync calls = %d, want 0", server.callCount())
	}
}

func TestSyncCachesVerifiedWeightsUntilChanged(t *testing.T) {
	m := newTestManager(t)
	setPin(t, m, KindRanker, "v1", []byte("weights-v1"), "")
	server := &fakeServer{files: map[string][]byte{
		"v1/config.json":       supportedRankerConfig,
		"v1/model.safetensors": []byte("weights-v1"),
	}}
	m.Open = server.open
	live := m.Current(KindRanker)
	opts := SyncOptions{Repo: "r/x", Files: []string{ConfigFile, WeightsFile}}
	if _, err := m.Sync(KindRanker, live, opts); err != nil {
		t.Fatalf("first Sync: %v", err)
	}
	targetWeights := filepath.Join(m.revisionsRoot(), KindRanker, "v1", WeightsFile)
	// Age the file past the settle window so metadata caching is eligible.
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(targetWeights, old, old); err != nil {
		t.Fatal(err)
	}
	calls := 0
	oldHash := sha256File
	sha256File = func(path string) (string, error) {
		calls++
		return oldHash(path)
	}
	defer func() { sha256File = oldHash }()
	// Repopulate the cache after the timestamp change (this pass rehashes).
	if _, err := m.Sync(KindRanker, live, opts); err != nil {
		t.Fatalf("settle Sync: %v", err)
	}
	if calls != 1 {
		t.Fatalf("settle Sync hashed %d time(s), want 1", calls)
	}
	calls = 0
	server.clearCalls()
	if _, err := m.Sync(KindRanker, live, opts); err != nil {
		t.Fatalf("second Sync: %v", err)
	}
	if calls != 0 {
		t.Fatalf("ready revision rehashed weights %d time(s), want 0", calls)
	}
	if server.callCount() != 0 {
		t.Fatalf("second Sync downloaded %d file(s), want 0", server.callCount())
	}
	if err := os.WriteFile(targetWeights, []byte("weights-v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Sync(KindRanker, live, opts); err != nil {
		t.Fatalf("Sync after tampering: %v", err)
	}
	if calls == 0 {
		t.Fatal("changed weights were not rehashed")
	}
	if got := server.callCount(); got != 2 {
		t.Fatalf("re-download calls = %d, want 2", got)
	}
	if data, err := os.ReadFile(filepath.Join(live, WeightsFile)); err != nil ||
		string(data) != "weights-v1" {
		t.Fatalf("live weights = %q, %v", data, err)
	}
}

func TestFailedHashLeavesLiveUntouched(t *testing.T) {
	m := newTestManager(t)
	live := filepath.Join(m.ModelsDir, "live")
	if err := os.MkdirAll(live, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(live, ConfigFile), supportedRankerConfig, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(live, WeightsFile), []byte("installed"), 0o644); err != nil {
		t.Fatal(err)
	}
	setPin(t, m, KindRanker, "v1", nil, strings.Repeat("0", 64))
	server := &fakeServer{files: map[string][]byte{
		"v1/config.json":       supportedRankerConfig,
		"v1/model.safetensors": []byte("weights-v1"),
	}}
	m.Open = server.open
	_, err := m.Sync(KindRanker, live, SyncOptions{
		Repo: "r/x", Files: []string{ConfigFile, WeightsFile}})
	if err == nil {
		t.Fatal("Sync with a bad hash did not fail")
	}
	var modelErr *ModelError
	if !errors.As(err, &modelErr) {
		t.Fatalf("bad hash error type = %T: %v", err, err)
	}
	info, err := os.Lstat(live)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("live was modified: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(live, WeightsFile)); err != nil ||
		string(data) != "installed" {
		t.Fatalf("live weights = %q, %v", data, err)
	}
}

func TestFailedReplacementKeepsOldRevisionDir(t *testing.T) {
	m := newTestManager(t)
	setPin(t, m, KindRanker, "v1", []byte("weights-v1"), "")
	oldTarget := filepath.Join(m.revisionsRoot(), KindRanker, "v1")
	if err := os.MkdirAll(oldTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldTarget, WeightsFile), []byte("old-weights"), 0o644); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(m.ModelsDir, "live")
	if err := os.MkdirAll(filepath.Dir(live), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(oldTarget, live); err != nil {
		t.Fatal(err)
	}
	server := &fakeServer{files: map[string][]byte{
		"v1/config.json": supportedRankerConfig,
	}}
	m.Open = server.open
	if _, err := m.Sync(KindRanker, live, SyncOptions{
		Repo: "r/x", Files: []string{ConfigFile, WeightsFile}}); err == nil {
		t.Fatal("Sync with missing weights succeeded")
	}
	data, err := os.ReadFile(filepath.Join(oldTarget, WeightsFile))
	if err != nil || string(data) != "old-weights" {
		t.Fatalf("old revision dir was removed or changed: %q %v", data, err)
	}
}

func TestLegacyArchivesAreKindScoped(t *testing.T) {
	m := newTestManager(t)
	setPin(t, m, KindRanker, "v1", []byte("weights-v1"), "")
	t.Setenv("SPICA_RANKER_REVISION", "v2")
	now := time.Unix(1234, 0)
	m.Now = func() time.Time { return now }
	server := &fakeServer{files: map[string][]byte{
		"v2/config.json":       supportedRankerConfig,
		"v2/model.safetensors": []byte("weights-v2"),
	}}
	m.Open = server.open
	live := m.Current(KindRanker)
	if err := os.MkdirAll(live, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(live, ConfigFile), supportedRankerConfig, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(live, WeightsFile), []byte("legacy"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Sync(KindRanker, live, SyncOptions{
		Repo: "r/x", Files: []string{ConfigFile, WeightsFile}}); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	archive := filepath.Join(m.revisionsRoot(), KindRanker, "legacy-1234")
	if _, err := os.Stat(archive); err != nil {
		t.Fatalf("kind-scoped archive missing: %v", err)
	}
}

func TestFailedDownloadLeavesLiveUntouched(t *testing.T) {
	m := newTestManager(t)
	live := filepath.Join(m.ModelsDir, "live")
	if err := os.MkdirAll(live, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(live, ConfigFile), supportedRankerConfig, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(live, WeightsFile), []byte("installed"), 0o644); err != nil {
		t.Fatal(err)
	}
	setPin(t, m, KindRanker, "v1", []byte("weights-v1"), "")
	server := &fakeServer{files: map[string][]byte{
		"v1/model.safetensors": []byte("weights-v1"),
	}}
	m.Open = server.open
	if _, err := m.Sync(KindRanker, live, SyncOptions{
		Repo: "r/x", Files: []string{ConfigFile, WeightsFile}}); err == nil {
		t.Fatal("Sync with a missing config did not fail")
	}
	if data, err := os.ReadFile(filepath.Join(live, WeightsFile)); err != nil ||
		string(data) != "installed" {
		t.Fatalf("live weights = %q, %v", data, err)
	}
	matches, err := filepath.Glob(filepath.Join(m.ModelsDir, "revisions", KindRanker, ".tmp-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("staging leftovers: %v", matches)
	}
}

func TestSyncAdoptsExistingFolderWithSameWeights(t *testing.T) {
	m := newTestManager(t)
	live := filepath.Join(m.ModelsDir, "live")
	if err := os.MkdirAll(live, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(live, ConfigFile), supportedRankerConfig, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(live, WeightsFile), []byte("weights-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	setPin(t, m, KindRanker, "v1", []byte("weights-v1"), "")
	server := &fakeServer{files: map[string][]byte{}}
	m.Open = server.open
	if _, err := m.Sync(KindRanker, live, SyncOptions{
		Repo: "r/x", Files: []string{ConfigFile, WeightsFile}}); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if server.callCount() != 0 {
		t.Fatalf("adoption made %d calls, want 0", server.callCount())
	}
	info, err := os.Lstat(live)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("live is not a symlink after adoption")
	}
	target := filepath.Join(m.ModelsDir, "revisions", KindRanker, "v1", WeightsFile)
	if data, err := os.ReadFile(target); err != nil || string(data) != "weights-v1" {
		t.Fatalf("adopted weights = %q, %v", data, err)
	}
}

func TestSyncWithoutPinKeepsDownloadIfMissing(t *testing.T) {
	m := newTestManager(t)
	server := &fakeServer{files: map[string][]byte{
		"main/config.json":       supportedRankerConfig,
		"main/model.safetensors": []byte("weights-v1"),
	}}
	m.Open = server.open
	live := filepath.Join(m.ModelsDir, "live")
	if _, err := m.Sync(KindRanker, live, SyncOptions{
		Repo: "r/x", Files: []string{ConfigFile, WeightsFile}}); err != nil {
		t.Fatalf("Sync without pin: %v", err)
	}
	server.mu.Lock()
	calls := append([]string(nil), server.calls...)
	server.mu.Unlock()
	if len(calls) != 2 {
		t.Fatalf("calls = %v, want 2", calls)
	}
	for _, call := range calls {
		if !strings.HasPrefix(call, "https://huggingface.co/r/x/resolve/main/") {
			t.Fatalf("unexpected URL %q", call)
		}
	}
	if data, err := os.ReadFile(filepath.Join(live, WeightsFile)); err != nil ||
		string(data) != "weights-v1" {
		t.Fatalf("downloaded weights = %q, %v", data, err)
	}
}

func TestPinnedRevisionRequiresSha(t *testing.T) {
	m := newTestManager(t)
	writeManifestEntries(t, m, Manifest{
		KindRanker: {Repo: "r/x", Revision: "v1"},
	})
	_, err := m.Sync(KindRanker, filepath.Join(m.ModelsDir, "live"), SyncOptions{
		Repo: "r/x", Files: []string{ConfigFile, WeightsFile}})
	if err == nil {
		t.Fatal("a pin without sha256 did not fail")
	}
	var modelErr *ModelError
	if !errors.As(err, &modelErr) {
		t.Fatalf("error type = %T: %v", err, err)
	}
}

func TestEnvOverrideIgnoresManifestSha(t *testing.T) {
	m := newTestManager(t)
	setPin(t, m, KindRanker, "v1", []byte("one"), "")
	t.Setenv("SPICA_RANKER_REVISION", "v2")
	server := &fakeServer{files: map[string][]byte{
		"v2/config.json":       supportedRankerConfig,
		"v2/model.safetensors": []byte("two"),
	}}
	m.Open = server.open
	live := filepath.Join(m.ModelsDir, "live")
	if _, err := m.Sync(KindRanker, live, SyncOptions{
		Repo: "r/x", Files: []string{ConfigFile, WeightsFile}}); err != nil {
		t.Fatalf("Sync env override: %v", err)
	}
	if base := resolveBase(t, live); base != "v2" {
		t.Fatalf("live resolves to %q, want v2", base)
	}
}

func TestEnvOverrideCanPinSha(t *testing.T) {
	m := newTestManager(t)
	t.Setenv("SPICA_RANKER_REVISION", "v2")
	t.Setenv("SPICA_RANKER_SHA256", strings.Repeat("0", 64))
	server := &fakeServer{files: map[string][]byte{
		"v2/config.json":       supportedRankerConfig,
		"v2/model.safetensors": []byte("two"),
	}}
	m.Open = server.open
	_, err := m.Sync(KindRanker, filepath.Join(m.ModelsDir, "live"), SyncOptions{
		Repo: "r/x", Files: []string{ConfigFile, WeightsFile}})
	if err == nil {
		t.Fatal("env override sha mismatch did not fail")
	}
	var modelErr *ModelError
	if !errors.As(err, &modelErr) {
		t.Fatalf("error type = %T: %v", err, err)
	}
}

func TestSchemasDeclaredOrDerived(t *testing.T) {
	if got := DeclaredSchema(KindRanker, map[string]any{}); got != "ranker-1" {
		t.Fatalf("declared ranker empty = %q", got)
	}
	if got := DeclaredSchema(KindTagger, map[string]any{}); got != "tagger-1" {
		t.Fatalf("declared tagger empty = %q", got)
	}
	withVector := map[string]any{"vector_columns": []any{"a"}}
	if got := DeclaredSchema(KindRanker, withVector); got != "ranker-2" {
		t.Fatalf("declared ranker vector = %q", got)
	}
	if got := DeclaredSchema(KindTagger, withVector); got != "tagger-2" {
		t.Fatalf("declared tagger vector = %q", got)
	}
	if got, err := RequireSchema(KindRanker, withVector); err != nil || got != "ranker-2" {
		t.Fatalf("RequireSchema ranker vector = %q, %v", got, err)
	}
	var unsupported *UnsupportedSchemaError
	if _, err := RequireSchema(KindRanker, map[string]any{"schema": "ranker-9"}); err == nil {
		t.Fatal("ranker-9 was accepted")
	} else if !errors.As(err, &unsupported) {
		t.Fatalf("ranker-9 error type = %T", err)
	}
	if _, err := RequireSchema(KindRanker, map[string]any{}); err == nil {
		t.Fatal("pre-vector ranker was accepted")
	} else if !errors.As(err, &unsupported) {
		t.Fatalf("pre-vector ranker error type = %T", err)
	}
}

func TestSyncRefusesUnsupportedContractBeforeTouchingLive(t *testing.T) {
	m := newTestManager(t)
	live := filepath.Join(m.ModelsDir, "live")
	if err := os.MkdirAll(live, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(live, ConfigFile), supportedRankerConfig, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(live, WeightsFile), []byte("installed"), 0o644); err != nil {
		t.Fatal(err)
	}
	setPin(t, m, KindRanker, "v1", []byte("weights-v1"), "")
	server := &fakeServer{files: map[string][]byte{
		"v1/config.json":       []byte(`{"schema": "ranker-9"}`),
		"v1/model.safetensors": []byte("weights-v1"),
	}}
	m.Open = server.open
	_, err := m.Sync(KindRanker, live, SyncOptions{
		Repo: "r/x", Files: []string{ConfigFile, WeightsFile}})
	if err == nil {
		t.Fatal("unsupported contract did not fail")
	}
	var unsupported *UnsupportedSchemaError
	if !errors.As(err, &unsupported) {
		t.Fatalf("error type = %T: %v", err, err)
	}
	info, err := os.Lstat(live)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		t.Fatal("live folder was modified")
	}
	if data, err := os.ReadFile(filepath.Join(live, WeightsFile)); err != nil ||
		string(data) != "installed" {
		t.Fatalf("live weights = %q, %v", data, err)
	}
}

func TestMalformedManifestIsNamedError(t *testing.T) {
	cases := []struct {
		body string
		want string
	}{
		{"[]", ""},
		{`{"ranker": 3}`, "ranker must be an object"},
		{`{"ranker": {"revision": 3}}`, "ranker.revision must be a string"},
		{`{"ranker": {"repo": false}}`, "ranker.repo must be a string"},
		{`{"ranker": {"sha256": []}}`, "ranker.sha256 must be a string"},
		{`{"tagger": {"repo": 1, "revision": "v1", "sha256": "abc"}}`, "tagger.repo must be a string"},
	}
	for _, c := range cases {
		m := newTestManager(t)
		if err := os.WriteFile(m.manifestFile(), []byte(c.body), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := m.ReadManifest("")
		if err == nil {
			t.Fatalf("manifest %s was accepted", c.body)
		}
		var modelErr *ModelError
		if !errors.As(err, &modelErr) {
			t.Fatalf("manifest %s error type = %T: %v", c.body, err, err)
		}
		if c.want != "" && !strings.Contains(err.Error(), c.want) {
			t.Fatalf("manifest %s error = %q, want context %q", c.body, err.Error(), c.want)
		}
	}
}

func TestConcurrentSyncDownloadsOnce(t *testing.T) {
	m := newTestManager(t)
	setPin(t, m, KindRanker, "v1", []byte("weights-v1"), "")
	server := &fakeServer{files: map[string][]byte{
		"v1/config.json":       supportedRankerConfig,
		"v1/model.safetensors": []byte("weights-v1"),
	}}
	m.Open = server.open
	live := filepath.Join(m.ModelsDir, "live")
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := m.Sync(KindRanker, live, SyncOptions{
				Repo: "r/x", Files: []string{ConfigFile, WeightsFile}})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Sync: %v", err)
		}
	}
	if got := server.callCount(); got != 2 {
		t.Fatalf("calls = %d, want 2", got)
	}
	if data, err := os.ReadFile(filepath.Join(live, WeightsFile)); err != nil ||
		string(data) != "weights-v1" {
		t.Fatalf("live weights = %q, %v", data, err)
	}
}

func TestRollbackPinsPreviousRevisionWithItsOwnSha(t *testing.T) {
	m := newTestManager(t)
	sha1 := shaHex([]byte("one"))
	sha2 := shaHex([]byte("two"))
	writeManifestEntries(t, m, Manifest{
		KindRanker: {Repo: "r/x", Revision: "v1", SHA256: sha1},
	})
	server := &fakeServer{files: map[string][]byte{
		"v1/config.json":       supportedRankerConfig,
		"v1/model.safetensors": []byte("one"),
		"v2/config.json":       supportedRankerConfig,
		"v2/model.safetensors": []byte("two"),
	}}
	m.Open = server.open
	live := m.Current(KindRanker)
	opts := SyncOptions{Repo: "r/x", Files: []string{ConfigFile, WeightsFile}}
	if _, err := m.Sync(KindRanker, live, opts); err != nil {
		t.Fatalf("sync v1: %v", err)
	}
	writeManifestEntries(t, m, Manifest{
		KindRanker: {Repo: "r/x", Revision: "v2", SHA256: sha2},
	})
	if _, err := m.Sync(KindRanker, live, opts); err != nil {
		t.Fatalf("sync v2: %v", err)
	}
	if base := resolveBase(t, live); base != "v2" {
		t.Fatalf("live resolves to %q, want v2", base)
	}
	if _, err := m.Rollback(KindRanker, nil); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	pin, err := m.Entry(KindRanker, "")
	if err != nil {
		t.Fatal(err)
	}
	if pin.Revision != "v1" || pin.SHA256 != sha1 {
		t.Fatalf("rollback pin = %+v, want v1/%s", pin, sha1)
	}
	if base := resolveBase(t, live); base != "v1" {
		t.Fatalf("live resolves to %q, want v1", base)
	}
}

func TestRollbackRefusesUnderEnvOverride(t *testing.T) {
	m := newTestManager(t)
	setPin(t, m, KindRanker, "v1", []byte("one"), "")
	t.Setenv("SPICA_RANKER_REVISION", "v2")
	if _, err := m.Rollback(KindRanker, nil); err == nil {
		t.Fatal("Rollback under an env override did not fail")
	} else {
		var modelErr *ModelError
		if !errors.As(err, &modelErr) {
			t.Fatalf("error type = %T: %v", err, err)
		}
	}
}

func TestPinsFileFallback(t *testing.T) {
	dir := t.TempDir()
	pinsPath := filepath.Join(dir, "model-pins.json")
	pinsBody := `{"ranker":{"repo":"r/y","revision":"abc","sha256":"def"}}`
	if err := os.WriteFile(pinsPath, []byte(pinsBody), 0o644); err != nil {
		t.Fatal(err)
	}
	m := &Manager{ModelsDir: dir, PinsPath: pinsPath, Log: func(string) {}}
	pin, err := m.Entry(KindRanker, "")
	if err != nil {
		t.Fatal(err)
	}
	if pin.Repo != "r/y" || pin.Revision != "abc" || pin.SHA256 != "def" {
		t.Fatalf("fallback pin = %+v", pin)
	}
	if _, err := m.Entry(KindTagger, ""); err != nil {
		t.Fatal(err)
	}
}

func TestStatusAndCLIStatus(t *testing.T) {
	m := newTestManager(t)
	setPin(t, m, KindRanker, "v1", []byte("weights-v1"), "")
	server := &fakeServer{files: map[string][]byte{
		"v1/config.json":       supportedRankerConfig,
		"v1/model.safetensors": []byte("weights-v1"),
	}}
	m.Open = server.open
	if _, err := m.Sync(KindRanker, m.Current(KindRanker), SyncOptions{
		Repo: "r/x", Files: []string{ConfigFile, WeightsFile}}); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	items, err := m.Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(items) != 2 || items[0].Kind != KindRanker || items[1].Kind != KindTagger {
		t.Fatalf("unexpected status order: %+v", items)
	}
	ranker := items[0]
	if ranker.Revision == nil || *ranker.Revision != "v1" ||
		ranker.Link == nil || !*ranker.LinkMatchesPin ||
		ranker.Schema == nil || *ranker.Schema != "ranker-2" ||
		ranker.ModelID == nil || ranker.Error != "" {
		t.Fatalf("unexpected ranker status: %+v", ranker)
	}
	tagger := items[1]
	if tagger.Revision != nil || tagger.Link != nil || tagger.Schema != nil ||
		tagger.ModelID != nil || tagger.LinkMatchesPin != nil || tagger.Error == "" {
		t.Fatalf("unexpected tagger status: %+v", tagger)
	}
	data, err := json.Marshal(tagger)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"link":null`, `"schema":null`, `"model_id":null`,
		`"link_matches_pin":null`, `"error":`} {
		if !strings.Contains(string(data), field) {
			t.Fatalf("tagger status JSON %s missing %s", data, field)
		}
	}

	oldModelsDir := config.ModelsDir
	config.ModelsDir = m.ModelsDir
	defer func() { config.ModelsDir = oldModelsDir }()
	var out, errOut bytes.Buffer
	if code := CLI([]string{"status"}, &out, &errOut); code != 0 {
		t.Fatalf("CLI status exit = %d, stderr=%s", code, errOut.String())
	}
	dec := json.NewDecoder(&out)
	for i := 0; i < 2; i++ {
		var decoded map[string]any
		if err := dec.Decode(&decoded); err != nil {
			t.Fatalf("decode status object %d: %v", i, err)
		}
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		t.Fatalf("expected EOF after status objects, got %v", err)
	}
	out.Reset()
	errOut.Reset()
	if code := CLI(nil, &out, &errOut); code != 2 {
		t.Fatalf("CLI with no args exit = %d, want 2", code)
	}
	if code := CLI([]string{"rollback", "bogus"}, &out, &errOut); code != 2 {
		t.Fatalf("CLI rollback bogus exit = %d, want 2", code)
	}
	if code := CLI([]string{"sync", "bogus"}, &out, &errOut); code != 2 {
		t.Fatalf("CLI sync bogus exit = %d, want 2", code)
	}
	if code := CLI([]string{"sync", "ranker", "extra"}, &out, &errOut); code != 2 {
		t.Fatalf("CLI sync extra arg exit = %d, want 2", code)
	}
	if code := CLI([]string{"unknown"}, &out, &errOut); code != 2 {
		t.Fatalf("CLI unknown exit = %d, want 2", code)
	}
}
