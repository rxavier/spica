// Package analyzer wraps the AcousticBrainz Essentia extractor and its output.
package analyzer

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

const (
	ExtractorVersion = "music 1.0"
	EssentiaVersion  = "2.1-beta2"
	baseURL          = "https://data.metabrainz.org/pub/musicbrainz/acousticbrainz/extractors/"
	BinaryName       = "streaming_extractor_music"
)

type archiveSpec struct{ name, sha1 string }

var archives = map[string]archiveSpec{
	"x86_64": {"essentia-extractor-v2.1_beta2-linux-x86_64.tar.gz", "2413b637c49421fbb417db8987dc4badac443dab"},
	"amd64":  {"essentia-extractor-v2.1_beta2-linux-x86_64.tar.gz", "2413b637c49421fbb417db8987dc4badac443dab"},
	"i686":   {"essentia-extractor-v2.1_beta2-linux-i686.tar.gz", "0239c6af06cac710eb41ab22a3295f7ca7de6f2b"},
	"i386":   {"essentia-extractor-v2.1_beta2-linux-i686.tar.gz", "0239c6af06cac710eb41ab22a3295f7ca7de6f2b"},
	"386":    {"essentia-extractor-v2.1_beta2-linux-i686.tar.gz", "0239c6af06cac710eb41ab22a3295f7ca7de6f2b"},
}

type ExtractorError struct{ Msg string }

func (e *ExtractorError) Error() string { return e.Msg }

// ExtractorUnavailableError reports a binary/startup problem rather than a
// per-track audio failure.
type ExtractorUnavailableError struct{ Msg string }

func (e *ExtractorUnavailableError) Error() string { return e.Msg }

type SilentAudioError struct{ Msg string }

func (e *SilentAudioError) Error() string { return e.Msg }

func machine() (string, error) {
	m := strings.ToLower(runtime.GOARCH)
	if _, ok := archives[m]; !ok {
		if m == "" {
			m = "this platform"
		}
		return "", &ExtractorError{fmt.Sprintf("AcousticBrainz publishes no prebuilt extractor for %s; use the worker image (arm64 support is experimental) or set SPICA_EXTRACTOR", m)}
	}
	return m, nil
}

// Available reports whether this host can obtain an extractor without a platform error.
func Available(override string, bundled string) bool {
	if strings.TrimSpace(override) != "" {
		info, err := os.Stat(override)
		return err == nil && !info.IsDir()
	}
	if bundled != "" {
		info, err := os.Stat(bundled)
		if err == nil && !info.IsDir() {
			return true
		}
	}
	_, err := machine()
	return err == nil
}

func sha1File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha1.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func download(ctx context.Context, url, target string, timeout time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, err := os.Stat(target); err == nil {
		return nil
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	part, err := os.CreateTemp(dir, "."+filepath.Base(target)+".part-*")
	if err != nil {
		return err
	}
	partName := part.Name()
	cleanup := func() {
		_ = part.Close()
		_ = os.Remove(partName)
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		cleanup()
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cleanup()
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		cleanup()
		return fmt.Errorf("download %s: HTTP %d", url, resp.StatusCode)
	}
	if _, err := io.Copy(part, resp.Body); err != nil {
		cleanup()
		return err
	}
	if err := part.Close(); err != nil {
		_ = os.Remove(partName)
		return err
	}
	if err := os.Rename(partName, target); err != nil {
		_ = os.Remove(partName)
		return err
	}
	return nil
}

// Fetch downloads and verifies the extractor binary on first use.
func Fetch(directory string, log func(string)) (string, error) {
	return FetchContext(context.Background(), directory, log)
}

// FetchContext is Fetch with caller cancellation.
func FetchContext(ctx context.Context, directory string, log func(string)) (string, error) {
	if log == nil {
		log = func(string) {}
	}
	binary := filepath.Join(directory, BinaryName)
	if info, err := os.Stat(binary); err == nil && !info.IsDir() &&
		info.Size() > 0 && info.Mode()&0o111 != 0 {
		return binary, nil
	}
	m, err := machine()
	if err != nil {
		return "", err
	}
	spec := archives[m]
	archive := filepath.Join(directory, spec.name)
	log("extractor: downloading " + spec.name)
	if err := download(ctx, baseURL+spec.name, archive, 120*time.Second); err != nil {
		return "", &ExtractorError{err.Error()}
	}
	actual, err := sha1File(archive)
	if err != nil {
		return "", &ExtractorError{err.Error()}
	}
	if actual != spec.sha1 {
		os.Remove(archive)
		return "", &ExtractorError{fmt.Sprintf("%s: sha1 %s, expected %s", spec.name, actual, spec.sha1)}
	}
	staging, err := os.MkdirTemp(directory, ".extract-*")
	if err != nil {
		return "", &ExtractorError{err.Error()}
	}
	defer os.RemoveAll(staging)
	if err := extractTarGz(archive, staging); err != nil {
		return "", &ExtractorError{err.Error()}
	}
	staged := filepath.Join(staging, BinaryName)
	info, err := os.Stat(staged)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return "", &ExtractorError{fmt.Sprintf("%s did not contain %s", spec.name, BinaryName)}
	}
	os.Remove(archive)
	if err := os.Chmod(staged, 0o755); err != nil {
		return "", &ExtractorError{err.Error()}
	}
	if err := os.Rename(staged, binary); err != nil {
		return "", &ExtractorError{err.Error()}
	}
	return binary, nil
}

type tailBuffer struct {
	max int
	buf []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if n >= b.max {
		b.buf = append(b.buf[:0], p[n-b.max:]...)
		return n, nil
	}
	if overflow := len(b.buf) + n - b.max; overflow > 0 {
		b.buf = append(b.buf[:0], b.buf[overflow:]...)
	}
	b.buf = append(b.buf, p...)
	return n, nil
}

func (b *tailBuffer) Bytes() []byte { return b.buf }

func CheckVersion(doc map[string]any) error {
	metadata, _ := doc["metadata"].(map[string]any)
	version, _ := metadata["version"].(map[string]any)
	extractor, _ := version["extractor"].(string)
	essentia, _ := version["essentia"].(string)
	if extractor != ExtractorVersion || !strings.HasPrefix(essentia, "2.1") {
		return &ExtractorError{fmt.Sprintf("extractor reports %q / essentia %q; expected %q / %s", extractor, essentia, ExtractorVersion, EssentiaVersion)}
	}
	return nil
}

// Run executes one track and returns the parsed JSON document.
func Run(binary, audio, output string, timeout time.Duration) (map[string]any, error) {
	return RunContext(context.Background(), binary, audio, output, timeout)
}

// RunContext is Run with cancellation from the caller.
func RunContext(parent context.Context, binary, audio, output string, timeout time.Duration) (map[string]any, error) {
	if timeout <= 0 {
		timeout = 900 * time.Second
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, audio, output)
	cmd.WaitDelay = 5 * time.Second
	stdout := &tailBuffer{max: 8192}
	stderr := &tailBuffer{max: 8192}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	exitCode := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		} else {
			return nil, &ExtractorUnavailableError{fmt.Sprintf("extractor failed to start: %v", err)}
		}
	}
	if _, statErr := os.Stat(output); statErr != nil || exitCode != 0 {
		raw := stderr.Bytes()
		if len(raw) == 0 {
			raw = stdout.Bytes()
		}
		if len(raw) > 400 {
			raw = raw[len(raw)-400:]
		}
		detail := fmt.Sprintf("extractor exited %d: %s", exitCode, strings.TrimSpace(string(raw)))
		if exitCode == 4 || exitCode == 5 || strings.Contains(string(raw), "completely silent") {
			return nil, &SilentAudioError{detail}
		}
		return nil, &ExtractorError{detail}
	}
	data, err := os.ReadFile(output)
	if err != nil {
		return nil, &ExtractorError{err.Error()}
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, &ExtractorError{err.Error()}
	}
	if err := CheckVersion(doc); err != nil {
		return nil, err
	}
	return doc, nil
}

func descriptorName(path string) string {
	path = strings.TrimLeft(path, ".")
	return "ll_" + strings.ReplaceAll(path, ".", "_")
}

// Flatten returns the 443 scalar leaves, sorted by descriptor name.
func Flatten(doc map[string]any) ([]string, []float32, error) {
	scalars := map[string]float64{}
	seenPath := map[string]string{}
	var collision error
	var walk func(node any, path string)
	walk = func(node any, path string) {
		switch v := node.(type) {
		case map[string]any:
			for key, child := range v {
				walk(child, path+"."+key)
			}
		case bool:
			return
		case float64:
			name := descriptorName(path)
			if prev, ok := seenPath[name]; ok && prev != path {
				collision = &ExtractorError{fmt.Sprintf("extractor descriptor names collide: %s and %s -> %s", prev, path, name)}
				return
			}
			seenPath[name] = path
			scalars[name] = v
		}
	}
	walk(doc, "")
	if collision != nil {
		return nil, nil, collision
	}
	names := make([]string, 0, len(scalars))
	for n := range scalars {
		names = append(names, n)
	}
	sort.Strings(names)
	values := make([]float32, len(names))
	for i, n := range names {
		values[i] = float32(scalars[n])
	}
	return names, values, nil
}

var vectorGroups = []struct {
	group  string
	length int
}{
	{"mfcc", 13}, {"gfcc", 13}, {"barkbands", 27}, {"erbbands", 40}, {"melbands", 40},
}

func VectorNames() []string {
	out := make([]string, 0, 133)
	for _, g := range vectorGroups {
		for i := 0; i < g.length; i++ {
			out = append(out, fmt.Sprintf("%s_%02d", g.group, i))
		}
	}
	return out
}

// FlattenVectors returns the 133 vector means in model order.
func FlattenVectors(doc map[string]any) ([]string, []float32, error) {
	low, _ := doc["lowlevel"].(map[string]any)
	values := make([]float32, 0, 133)
	names := make([]string, 0, 133)
	for _, g := range vectorGroups {
		node, _ := low[g.group].(map[string]any)
		arr, _ := node["mean"].([]any)
		if arr == nil || len(arr) != g.length {
			got := "nil"
			if arr != nil {
				got = fmt.Sprintf("%d values", len(arr))
			}
			return nil, nil, &ExtractorError{fmt.Sprintf("expected lowlevel.%s.mean with %d values, got %s", g.group, g.length, got)}
		}
		for i, raw := range arr {
			f, ok := raw.(float64)
			if !ok {
				return nil, nil, &ExtractorError{fmt.Sprintf("lowlevel.%s.mean[%d] is not numeric", g.group, i)}
			}
			names = append(names, fmt.Sprintf("%s_%02d", g.group, i))
			values = append(values, float32(f))
		}
	}
	return names, values, nil
}

func AudioMD5(doc map[string]any) string {
	meta, _ := doc["metadata"].(map[string]any)
	props, _ := meta["audio_properties"].(map[string]any)
	if v, ok := props["md5_encoded"].(string); ok {
		return v
	}
	return ""
}

func ReplayGain(doc map[string]any) *float64 {
	meta, _ := doc["metadata"].(map[string]any)
	props, _ := meta["audio_properties"].(map[string]any)
	if v, ok := props["replay_gain"].(float64); ok {
		return &v
	}
	return nil
}
