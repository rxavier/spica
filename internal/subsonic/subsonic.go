// Package subsonic is the Subsonic/OpenSubsonic API client.
//
// The radio treats the music server as a service, not as a set of files: the
// index is paged out of getAlbumList2 + getAlbum, and tracks are played by
// handing Liquidsoap a rest/stream?id=... URL. Nothing here needs the server's
// database, its storage layout, or a mount of the music tree.
//
// The connection (URL and credentials) is configured in the console and kept in
// state/settings.json. Two auth modes are supported: an OpenSubsonic API key
// (apiKey=nds_..., the apiKeyAuthentication extension; Navidrome 0.65+) and the
// classic username with a salted-md5 token. The password or key never appears
// in a request URL for the token auth path, but API-key stream URLs carry the
// key because Liquidsoap fetches them directly; keys are revocable per player.
package subsonic

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/atomic"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/jsonval"
	"github.com/rxavier/spica/internal/settings"
)

const (
	APIVersion = "1.16.1"
	Client     = "radio"
	AlbumPage  = 500
)

// ErrNotConfigured means the operator has not saved a Subsonic server
// connection yet.
var ErrNotConfigured = errors.New("Subsonic server connection is not configured")

// retryable statuses mean "later".
var retryable = map[int]bool{429: true, 500: true, 502: true, 503: true, 504: true}

// ErrCoverUnavailable means the server could not answer for this cover. It
// says nothing about the artwork itself.
var ErrCoverUnavailable = errors.New("cover unavailable")

// HTTPError is a non-2xx response from the server.
type HTTPError struct {
	StatusCode int
	URL        string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("HTTP %d", e.StatusCode)
}

// APIError is a Subsonic error document (HTTP 200, status "failed").
type APIError struct {
	Code    string
	Message string
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("Subsonic error %s", e.Code)
	}
	return fmt.Sprintf("Subsonic error %s: %s", e.Code, e.Message)
}

// authKeysFor returns the query keys used by one auth map, in wire order.
func authKeysFor(auth map[string]string) []string {
	if _, ok := auth["apiKey"]; ok {
		return []string{"apiKey", "v", "c", "f"}
	}
	return []string{"u", "t", "s", "v", "c", "f"}
}

// Seams for tests (kept private; tests live in this package).
var (
	httpClient = &http.Client{}
	sleep      = time.Sleep
)

// ---------------------------------------------------------------- salt and auth

var (
	saltMu     sync.Mutex
	cachedSalt string
)

// SaltFile is where the one-per-installation salt lives.
func SaltFile() string {
	return filepath.Join(config.StateDir, ".subsonic-salt")
}

// ResetSalt forgets the in-memory salt cache. Tests move the state dir between
// temporary states; production never needs this.
func ResetSalt() {
	saltMu.Lock()
	cachedSalt = ""
	saltMu.Unlock()
}

func randomSalt() (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

// Salt returns the one salt per installation, kept on disk so URLs stay valid
// across restarts.
//
// Cached in memory: it is read off disk on every API call and every stream URL
// otherwise. Creation publishes a complete file atomically with a hard link, so
// processes that start together agree on one salt instead of each writing its
// own or reading a half-created empty file.
func Salt() (string, error) {
	saltMu.Lock()
	defer saltMu.Unlock()
	if cachedSalt != "" {
		return cachedSalt, nil
	}
	path := SaltFile()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	salt, err := randomSalt()
	if err != nil {
		return "", err
	}
	created, err := createSaltFile(path, salt)
	if err != nil {
		return "", err
	}
	if created {
		cachedSalt = salt
		return cachedSalt, nil
	}
	// Somebody else won the creation. A complete file is published by link;
	// a short bounded read loop also covers an older writer mid-write.
	existing, readErr := waitForSalt(path)
	if existing != "" {
		cachedSalt = existing
		return cachedSalt, nil
	}
	if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) {
		return "", readErr
	}
	// The file exists but stayed empty: give it one and keep the mode tight.
	mode := fs.FileMode(0o600)
	if err := atomic.Write(path, salt+"\n", &mode); err != nil {
		return "", err
	}
	cachedSalt = salt
	return cachedSalt, nil
}

func createSaltFile(path, salt string) (bool, error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".subsonic-salt-*")
	if err != nil {
		return false, err
	}
	tmpPath := tmp.Name()
	removeTmp := func() { _ = os.Remove(tmpPath) }
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		removeTmp()
		return false, err
	}
	_, werr := tmp.WriteString(salt + "\n")
	cerr := tmp.Close()
	if werr != nil {
		removeTmp()
		return false, werr
	}
	if cerr != nil {
		removeTmp()
		return false, cerr
	}
	err = os.Link(tmpPath, path)
	removeTmp()
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	return false, err
}

func waitForSalt(path string) (string, error) {
	var lastErr error
	for attempt := 0; attempt < 10; attempt++ {
		raw, err := os.ReadFile(path)
		if err == nil {
			if salt := strings.TrimSpace(string(raw)); salt != "" {
				return salt, nil
			}
			lastErr = nil
		} else {
			lastErr = err
		}
		if attempt+1 < 10 {
			sleep(3 * time.Millisecond)
		}
	}
	return "", lastErr
}

func resolveConfig(cfg settings.Subsonic) (settings.Subsonic, string, error) {
	cfg = settings.NormalizeSubsonic(cfg)
	if strings.TrimSpace(cfg.URL) == "" {
		return cfg, "", ErrNotConfigured
	}
	if err := settings.ValidateSubsonic(cfg); err != nil {
		return cfg, "", err
	}
	return cfg, strings.TrimRight(strings.TrimSpace(cfg.URL), "/"), nil
}

func authForResolved(cfg settings.Subsonic) (map[string]string, error) {
	switch cfg.Auth {
	case settings.AuthAPIKey:
		return map[string]string{
			"apiKey": cfg.APIKey,
			"v":      APIVersion,
			"c":      Client,
			"f":      "json",
		}, nil
	default:
		salt, err := Salt()
		if err != nil {
			return nil, err
		}
		sum := md5.Sum([]byte(cfg.Password + salt))
		return map[string]string{
			"u": cfg.Username,
			"t": hex.EncodeToString(sum[:]),
			"s": salt,
			"v": APIVersion,
			"c": Client,
			"f": "json",
		}, nil
	}
}

func authForConfig(cfg settings.Subsonic) (map[string]string, error) {
	cfg, _, err := resolveConfig(cfg)
	if err != nil {
		return nil, err
	}
	return authForResolved(cfg)
}

func loadConnection() (string, map[string]string, error) {
	cfg, err := settings.SubsonicSettings()
	if err != nil {
		return "", nil, err
	}
	cfg, base, err := resolveConfig(cfg)
	if err != nil {
		return "", nil, err
	}
	auth, err := authForResolved(cfg)
	if err != nil {
		return "", nil, err
	}
	return base, auth, nil
}

// encodeOrdered mirrors Python's urllib.parse.urlencode over an ordered mapping
// (space -> '+', same escaping as url.QueryEscape, no sorting).
func encodeOrdered(pairs [][2]string) string {
	var b strings.Builder
	for i, kv := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(kv[0]))
		b.WriteByte('=')
		b.WriteString(url.QueryEscape(kv[1]))
	}
	return b.String()
}

// ---------------------------------------------------------------- HTTP transport

// response pairs the HTTP response with the per-request cancel func so closing
// the body releases the timeout context.
type response struct {
	*http.Response
	cancel context.CancelFunc
}

func (r *response) Close() error {
	err := r.Response.Body.Close()
	r.cancel()
	return err
}

// sanitizeTransportError drops the request URL from *url.Error values: API-key
// and token-auth URLs carry credentials in their query string.
func sanitizeTransportError(err error) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if urlErr.Err == nil {
			return errors.New("server request failed")
		}
		return fmt.Errorf("%s: %w", urlErr.Op, urlErr.Err)
	}
	return err
}

func safeURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// open requests url, retrying only the statuses that mean "later" and transport
// errors/timeouts. The caller must close the returned response.
func open(ctx context.Context, rawURL string, timeout time.Duration, attempts int) (*response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if attempts < 1 {
		attempts = 1
	}
	var last error
	for attempt := 0; attempt < attempts; attempt++ {
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			cancel()
			return nil, errors.New("invalid request URL")
		}
		resp, err := httpClient.Do(req)
		if err == nil {
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return &response{Response: resp, cancel: cancel}, nil
			}
			_ = resp.Body.Close()
			cancel()
			last = &HTTPError{StatusCode: resp.StatusCode, URL: safeURL(rawURL)}
			if !retryable[resp.StatusCode] {
				return nil, last
			}
		} else {
			cancel()
			clean := sanitizeTransportError(err)
			if ctx.Err() != nil {
				// The caller cancelled: do not keep retrying.
				return nil, clean
			}
			last = clean
		}
		if attempt+1 < attempts {
			sleep(time.Duration(2+attempt*4) * time.Second)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
	}
	if last == nil {
		last = errors.New("no server response")
	}
	return nil, last
}

func readAllAndClose(resp *response) ([]byte, error) {
	data, err := io.ReadAll(resp.Response.Body)
	cerr := resp.Close()
	if err != nil {
		return nil, err
	}
	if cerr != nil {
		return nil, cerr
	}
	return data, nil
}

const maxCoverBytes = 8 << 20

func readAllAndCloseLimit(resp *response, max int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(resp.Response.Body, max+1))
	cerr := resp.Close()
	if err != nil {
		return nil, err
	}
	if cerr != nil {
		return nil, cerr
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("response exceeds %d bytes", max)
	}
	return data, nil
}

// ---------------------------------------------------------------- JSON helpers

// parseObject decodes a JSON object with numbers as float64 (Python's json
// module gives int for integer literals and float for fractional ones; callers
// coerce loosely). Numbers may also arrive as strings, which are left alone.
func parseObject(data []byte) (map[string]any, error) {
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}

func asObject(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asSlice(v any) []any {
	if s, ok := v.([]any); ok {
		return s
	}
	return nil
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return x != ""
	case bool:
		return x
	case float64:
		return x != 0
	case int:
		return x != 0
	default:
		return true
	}
}

// ---------------------------------------------------------------- API calls

func authPairs(auth map[string]string, keys []string, params map[string]string) [][2]string {
	pairs := make([][2]string, 0, len(keys)+len(params))
	for _, key := range keys {
		val, ok := params[key]
		if !ok {
			val = auth[key]
		}
		pairs = append(pairs, [2]string{key, val})
	}
	extra := make([]string, 0, len(params))
	for key := range params {
		known := false
		for _, k := range keys {
			if k == key {
				known = true
				break
			}
		}
		if !known {
			extra = append(extra, key)
		}
	}
	sort.Strings(extra)
	for _, key := range extra {
		pairs = append(pairs, [2]string{key, params[key]})
	}
	return pairs
}

func callWith(ctx context.Context, base string, auth map[string]string, method string, params map[string]string) (map[string]any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	keys := authKeysFor(auth)
	pairs := authPairs(auth, keys, params)
	rawURL := fmt.Sprintf("%s/rest/%s?%s", base, method, encodeOrdered(pairs))
	resp, err := open(ctx, rawURL, 30*time.Second, 3)
	if err != nil {
		var httpErr *HTTPError
		if errors.As(err, &httpErr) {
			return nil, fmt.Errorf("%s: HTTP %d", method, httpErr.StatusCode)
		}
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	data, err := readAllAndClose(resp)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	body, err := parseObject(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	payload := asObject(body["subsonic-response"])
	if jsonval.PyString(payload["status"]) != "ok" {
		errObj := asObject(payload["error"])
		return nil, fmt.Errorf("%s: %w", method, &APIError{
			Code:    jsonval.PyString(errObj["code"]),
			Message: jsonval.PyString(errObj["message"]),
		})
	}
	return payload, nil
}

// Call performs one API call, returning the `subsonic-response` body. It
// returns an error on failure (including a Subsonic error document).
func Call(ctx context.Context, method string, params map[string]string) (map[string]any, error) {
	base, auth, err := loadConnection()
	if err != nil {
		return nil, err
	}
	return callWith(ctx, base, auth, method, params)
}

// IterAlbums yields every album, paged. Album first, because Subsonic has no
// "all songs" call. page <= 0 means AlbumPage.
func IterAlbums(ctx context.Context, page int, yield func(album map[string]any) error) error {
	if page <= 0 {
		page = AlbumPage
	}
	offset := 0
	for {
		payload, err := Call(ctx, "getAlbumList2", map[string]string{
			"type":   "alphabeticalByName",
			"size":   strconv.Itoa(page),
			"offset": strconv.Itoa(offset),
		})
		if err != nil {
			return err
		}
		list := asObject(payload["albumList2"])
		rawAlbums := asSlice(list["album"])
		albums := make([]map[string]any, 0, len(rawAlbums))
		for _, item := range rawAlbums {
			if m := asObject(item); m != nil {
				albums = append(albums, m)
			}
		}
		for _, album := range albums {
			if err := yield(album); err != nil {
				return err
			}
		}
		if len(albums) < page {
			return nil
		}
		offset += page
	}
}

// AlbumSongs returns one album's songs.
func AlbumSongs(ctx context.Context, albumID string) ([]map[string]any, error) {
	payload, err := Call(ctx, "getAlbum", map[string]string{"id": albumID})
	if err != nil {
		return nil, err
	}
	album := asObject(payload["album"])
	rawSongs := asSlice(album["song"])
	if rawSongs == nil {
		if single := asObject(album["song"]); single != nil {
			rawSongs = []any{single}
		}
	}
	out := make([]map[string]any, 0, len(rawSongs))
	for _, item := range rawSongs {
		if m := asObject(item); m != nil {
			out = append(out, m)
		}
	}
	return out, nil
}

// GetArtist returns one artist, including the `musicBrainzId` the server holds
// for it.
func GetArtist(ctx context.Context, artistID string) (map[string]any, error) {
	payload, err := Call(ctx, "getArtist", map[string]string{"id": artistID})
	if err != nil {
		return nil, err
	}
	artist := asObject(payload["artist"])
	if artist == nil {
		artist = map[string]any{}
	}
	return artist, nil
}

// SongGenres extracts a song's genre names: OpenSubsonic gives a `genres`
// array; stock Subsonic gives one string.
func SongGenres(song map[string]any) []string {
	out := make([]string, 0)
	for _, item := range asSlice(song["genres"]) {
		var name any
		if m, ok := item.(map[string]any); ok {
			name = m["name"]
		} else {
			name = item
		}
		if truthy(name) {
			out = append(out, jsonval.PyString(name))
		}
	}
	if len(out) == 0 && truthy(song["genre"]) {
		out = append(out, jsonval.PyString(song["genre"]))
	}
	return out
}

// StreamURL is a URL Liquidsoap can play directly. In password mode it uses
// token auth, so no password appears; in API-key mode the key is the auth.
func StreamURL(songID string) (string, error) {
	base, auth, err := loadConnection()
	if err != nil {
		return "", err
	}
	keys := authKeysFor(auth)
	pairs := make([][2]string, 0, len(keys)+1)
	for _, key := range keys {
		pairs = append(pairs, [2]string{key, auth[key]})
	}
	pairs = append(pairs, [2]string{"id", songID})
	return fmt.Sprintf("%s/rest/stream?%s", base, encodeOrdered(pairs)), nil
}

var schemeRe = regexp.MustCompile(`https?://`)

// SongID returns the id inside a stream URL this module produced, or "".
//
// Pool files, the queue file and Liquidsoap's own request metadata all hand back
// these URLs, and the id is the only part anyone needs from them. A request can
// arrive wrapped in Liquidsoap's annotate:key="value": prefix (the per-track gain
// lives there), so the target URL is found before it is parsed.
func SongID(rawURL string) string {
	if strings.HasPrefix(rawURL, "annotate:") {
		if loc := schemeRe.FindStringIndex(rawURL); loc != nil {
			rawURL = rawURL[loc[0]:]
		}
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	values, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		// urllib.parse.parse_qs is tolerant; fall back to scanning the query.
		for _, part := range strings.Split(u.RawQuery, "&") {
			kv := strings.SplitN(part, "=", 2)
			if len(kv) != 2 {
				continue
			}
			key, kerr := url.QueryUnescape(kv[0])
			if kerr != nil {
				continue
			}
			if key == "id" {
				val, verr := url.QueryUnescape(kv[1])
				if verr != nil {
					return ""
				}
				return val
			}
		}
		return ""
	}
	ids := values["id"]
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

// ScanStatus returns the server's own view of the library: cheap proof that
// the index is stale. It returns an error when the server cannot answer; an
// outage is not the same fact as "no scan running".
func ScanStatus(ctx context.Context) (map[string]any, error) {
	payload, err := Call(ctx, "getScanStatus", nil)
	if err != nil {
		return nil, err
	}
	status := asObject(payload["scanStatus"])
	if status == nil {
		status = map[string]any{}
	}
	return status, nil
}

// CoverArt returns album cover bytes, or an empty slice when the album
// genuinely has none.
//
// A failed request is not a cover-less album, and the caller caches "no cover" on
// disk for a day — so a timeout returns ErrCoverUnavailable instead of returning
// nothing.
func CoverArt(ctx context.Context, coverID string, size int) ([]byte, error) {
	if coverID == "" {
		return []byte{}, nil
	}
	base, auth, err := loadConnection()
	if err != nil {
		return nil, err
	}
	keys := authKeysFor(auth)
	pairs := make([][2]string, 0, len(keys)+2)
	for _, key := range keys {
		pairs = append(pairs, [2]string{key, auth[key]})
	}
	pairs = append(pairs, [2]string{"id", coverID}, [2]string{"size", strconv.Itoa(size)})
	rawURL := fmt.Sprintf("%s/rest/getCoverArt?%s", base, encodeOrdered(pairs))
	resp, err := open(ctx, rawURL, 15*time.Second, 2)
	if err != nil {
		var httpErr *HTTPError
		if errors.As(err, &httpErr) {
			if httpErr.StatusCode == 404 {
				return []byte{}, nil
			}
			return nil, fmt.Errorf("%w: HTTP %d", ErrCoverUnavailable, httpErr.StatusCode)
		}
		return nil, fmt.Errorf("%w: %v", ErrCoverUnavailable, err)
	}
	data, err := readAllAndCloseLimit(resp, maxCoverBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCoverUnavailable, err)
	}
	// A bad credential or an unknown album comes back as 200 and a Subsonic error
	// document, not as an image. Cached as art, that poisons the album until the
	// file is deleted, so treat it like any other unavailable cover.
	trimmed := bytes.TrimLeft(data, " \t\n\r\v\f")
	if len(trimmed) > 0 && trimmed[0] == '{' {
		return nil, fmt.Errorf("%w: subsonic error document", ErrCoverUnavailable)
	}
	return data, nil
}

func streamErrorDocument(data []byte) error {
	body, err := parseObject(data)
	if err != nil {
		return errors.New("stream returned a JSON document instead of audio")
	}
	payload := asObject(body["subsonic-response"])
	errObj := asObject(payload["error"])
	if jsonval.PyString(payload["status"]) == "failed" || len(errObj) > 0 {
		return &APIError{
			Code:    jsonval.PyString(errObj["code"]),
			Message: jsonval.PyString(errObj["message"]),
		}
	}
	return errors.New("stream returned JSON instead of audio")
}

func copyStream(ctx context.Context, rawURL, target string, timeout time.Duration, attempts int) (string, error) {
	resp, err := open(ctx, rawURL, timeout, attempts)
	if err != nil {
		return "", err
	}
	br := bufio.NewReader(resp.Body)
	var first byte
	for {
		b, rerr := br.ReadByte()
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			_ = resp.Close()
			return "", rerr
		}
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' {
			continue
		}
		first = b
		if err := br.UnreadByte(); err != nil {
			_ = resp.Close()
			return "", err
		}
		break
	}
	if first == '{' {
		raw, rerr := io.ReadAll(io.LimitReader(br, 64<<10))
		_ = resp.Close()
		if rerr != nil {
			return "", rerr
		}
		return "", streamErrorDocument(raw)
	}
	fh, err := os.Create(target)
	if err != nil {
		_ = resp.Close()
		return "", err
	}
	_, copyErr := io.Copy(fh, br)
	closeErr := fh.Close()
	bodyErr := resp.Close()
	if copyErr != nil {
		_ = os.Remove(target)
		return "", copyErr
	}
	if closeErr != nil {
		_ = os.Remove(target)
		return "", closeErr
	}
	if bodyErr != nil {
		_ = os.Remove(target)
		return "", bodyErr
	}
	return target, nil
}

// Download fetches a track to disk, for anything that needs the bytes rather than
// a stream.
func Download(ctx context.Context, songID, target string) (string, error) {
	streamURL, err := StreamURL(songID)
	if err != nil {
		return "", err
	}
	return copyStream(ctx, streamURL, target, 120*time.Second, 2)
}

// DownloadTranscoded fetches a track for analysis rather than for listening.
//
// Analysis works at 16 kHz mono, so asking the server for a small MP3 costs a
// fraction of the bytes of the original FLAC and changes nothing the models see.
// bitrate <= 0 and an empty format use the Python defaults (96, "mp3").
func DownloadTranscoded(ctx context.Context, songID, target string, bitrate int, format string) (string, error) {
	if format == "" {
		format = "mp3"
	}
	if bitrate <= 0 {
		bitrate = 96
	}
	base, auth, err := loadConnection()
	if err != nil {
		return "", err
	}
	keys := authKeysFor(auth)
	pairs := make([][2]string, 0, len(keys)+3)
	for _, key := range keys {
		pairs = append(pairs, [2]string{key, auth[key]})
	}
	pairs = append(pairs,
		[2]string{"id", songID},
		[2]string{"format", format},
		[2]string{"maxBitRate", strconv.Itoa(bitrate)},
	)
	rawURL := fmt.Sprintf("%s/rest/stream?%s", base, encodeOrdered(pairs))
	return copyStream(ctx, rawURL, target, 120*time.Second, 2)
}

// ServerInfo is what a connection test learned about the server.
type ServerInfo struct {
	Type          string `json:"type,omitempty"`
	Version       string `json:"version,omitempty"`
	ServerVersion string `json:"server_version,omitempty"`
	OpenSubsonic  bool   `json:"open_subsonic"`
	APIKeyAuth    bool   `json:"api_key_auth"`
}

// TestConnection validates a candidate connection without saving it. It checks
// the OpenSubsonic API-key extension when relevant and pings with the
// candidate credentials, giving a readable error for the common failures.
func TestConnection(ctx context.Context, cfg settings.Subsonic) (ServerInfo, error) {
	cfg, base, err := resolveConfig(cfg)
	if err != nil {
		return ServerInfo{}, err
	}
	auth, err := authForResolved(cfg)
	if err != nil {
		return ServerInfo{}, err
	}
	var info ServerInfo
	supported, reachable := probeAPIKeyExtension(ctx, base)
	info.APIKeyAuth = supported
	payload, err := callWith(ctx, base, auth, "ping", nil)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			switch apiErr.Code {
			case "44":
				return info, errors.New("invalid or revoked API key (error 44)")
			case "40":
				return info, errors.New("wrong username or password, or too many failed logins (error 40)")
			}
		}
		if cfg.Auth == settings.AuthAPIKey && reachable && !supported {
			return info, errors.New("this server does not advertise OpenSubsonic API key login (apiKeyAuthentication; Navidrome 0.65+ supports it)")
		}
		return info, err
	}
	info.Type = jsonval.PyString(payload["type"])
	info.Version = jsonval.PyString(payload["version"])
	info.ServerVersion = jsonval.PyString(payload["serverVersion"])
	info.OpenSubsonic = jsonval.Truthy(payload["openSubsonic"])
	if cfg.Auth == settings.AuthAPIKey && reachable && !supported {
		return info, errors.New("this server does not advertise OpenSubsonic API key login (apiKeyAuthentication; Navidrome 0.65+ supports it)")
	}
	return info, nil
}

func probeAPIKeyExtension(ctx context.Context, base string) (supported, reachable bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	q := encodeOrdered([][2]string{
		{"v", APIVersion},
		{"c", Client},
		{"f", "json"},
	})
	rawURL := fmt.Sprintf("%s/rest/getOpenSubsonicExtensions?%s", base, q)
	resp, err := open(ctx, rawURL, 10*time.Second, 1)
	if err != nil {
		return false, false
	}
	data, err := readAllAndClose(resp)
	if err != nil {
		return false, false
	}
	body, err := parseObject(data)
	if err != nil {
		return false, false
	}
	payload := asObject(body["subsonic-response"])
	if jsonval.PyString(payload["status"]) != "ok" {
		return false, false
	}
	for _, raw := range asSlice(payload["openSubsonicExtensions"]) {
		ext := asObject(raw)
		if jsonval.PyString(ext["name"]) == "apiKeyAuthentication" {
			return true, true
		}
	}
	return false, true
}
