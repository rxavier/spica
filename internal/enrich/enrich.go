// Package enrich holds the optional provider clients and caches: MusicBrainz
// ids/genres/years and ListenBrainz popularity.
//
// Names are the baseline — every library has them. IDs are a cache: each
// provider fills what it can, and anything it cannot answer stays unresolved
// without breaking a pick.
package enrich

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/cases"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/genres"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/subsonic"
)

const (
	// MB is the MusicBrainz web service base.
	MB = "https://musicbrainz.org/ws/2"
	// LB is the ListenBrainz labs base.
	LB = "https://labs.api.listenbrainz.org"

	// NameMatchScore is the minimum MusicBrainz search score accepted as a
	// match. A name search is a guess; below this it is probably somebody
	// else's record. Artist resolution and year searches share it.
	NameMatchScore = 85

	artistIDsFile = "artist-mbids.json"
	vocabFile     = "mb-genres.json"
)

// Mutable endpoints for tests.
var (
	MBBaseURL                 = MB
	ListenBrainzPopularityURL = "https://api.listenbrainz.org/1/popularity/recording"
)

// Seams for tests: replace Client/Sleep/Now/MBGet to keep tests hermetic.
var (
	HTTPClient = &http.Client{}
	Sleep      = time.Sleep
	Now        = time.Now

	// MBGet fetches one MusicBrainz JSON document with the standard three
	// attempts. Tests may replace it; context-aware callers still use the
	// replacement when it differs from the default.
	MBGet = defaultMBGet

	// SubsonicGetArtist is the Navidrome lookup used for artist MBIDs.
	SubsonicGetArtist = subsonic.GetArtist

	// ArtistPause is the courtesy delay between MusicBrainz artist calls.
	ArtistPause = 1100 * time.Millisecond
)

var (
	throttleMu   sync.Mutex
	lastCall     = map[string]time.Time{}
	retryableSet = map[int]bool{429: true, 500: true, 502: true, 503: true, 504: true}
)

// sleepCtx waits for d, returning early with the context error if it is
// cancelled. Background contexts keep using the Sleep seam tests control.
func sleepCtx(ctx context.Context, d time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	if ctx.Done() == nil {
		Sleep(d)
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func throttleContext(ctx context.Context, bucket string, minInterval time.Duration) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	throttleMu.Lock()
	now := Now()
	if last, ok := lastCall[bucket]; ok {
		if wait := minInterval - now.Sub(last); wait > 0 {
			throttleMu.Unlock()
			if err := sleepCtx(ctx, wait); err != nil {
				return err
			}
			throttleMu.Lock()
		}
	}
	lastCall[bucket] = Now()
	throttleMu.Unlock()
	return nil
}

// ResetThrottle forgets the rate-limiter's last-call stamps. Tests move between
// fake clocks; production never needs this.
func ResetThrottle() {
	throttleMu.Lock()
	lastCall = map[string]time.Time{}
	throttleMu.Unlock()
}

// HTTPError is a non-retryable (or exhausted) provider status response.
type HTTPError struct {
	StatusCode int
	URL        string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("HTTP %d for %s", e.StatusCode, e.URL)
}

// RequestOptions describes one provider HTTP call.
type RequestOptions struct {
	Headers  map[string]string
	Data     []byte
	Timeout  time.Duration
	Attempts int
}

// HTTPJSON performs one provider HTTP call: JSON out, retries only on transient
// failures. Retryable statuses and network/parse errors wait 2s, then 6s, then
// give up with the last error. Throttling stays with the caller because each
// provider has its own rate.
func HTTPJSON(rawURL string, opts RequestOptions) (any, error) {
	return HTTPJSONContext(context.Background(), rawURL, opts)
}

// HTTPJSONContext is HTTPJSON with the caller's context: cancellation stops an
// in-flight request or retry wait promptly.
func HTTPJSONContext(ctx context.Context, rawURL string, opts RequestOptions) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	attempts := opts.Attempts
	if attempts <= 0 {
		attempts = 1
	}
	method := http.MethodGet
	var body []byte
	if opts.Data != nil {
		method = http.MethodPost
		body = opts.Data
	}
	var last error
	for attempt := 0; attempt < attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(reqCtx, method, rawURL, reader)
		if err != nil {
			cancel()
			return nil, err
		}
		for key, value := range opts.Headers {
			req.Header.Set(key, value)
		}
		resp, err := HTTPClient.Do(req)
		if err != nil {
			cancel()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			last = err
		} else {
			data, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			cancel()
			if readErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, ctxErr
				}
				last = readErr
			} else if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				last = &HTTPError{StatusCode: resp.StatusCode, URL: rawURL}
				if !retryableSet[resp.StatusCode] {
					return nil, last
				}
			} else {
				dec := json.NewDecoder(bytes.NewReader(data))
				dec.UseNumber()
				var parsed any
				if err := dec.Decode(&parsed); err != nil {
					last = err
				} else {
					return parsed, nil
				}
			}
		}
		if attempt+1 < attempts {
			if err := sleepCtx(ctx, time.Duration(2+attempt*4)*time.Second); err != nil {
				return nil, err
			}
		}
	}
	if last == nil {
		last = errors.New("no provider response")
	}
	return nil, last
}

func httpJSONDefaultContext(ctx context.Context, rawURL string, headers map[string]string, data []byte, timeout time.Duration) (any, error) {
	return HTTPJSONContext(ctx, rawURL, RequestOptions{Headers: headers, Data: data, Timeout: timeout, Attempts: 1})
}

func getJSON(rawURL string, headers map[string]string, timeout time.Duration) (any, error) {
	return httpJSONDefaultContext(context.Background(), rawURL, headers, nil, timeout)
}

func postJSON(rawURL string, payload any, headers map[string]string, timeout time.Duration) (any, error) {
	return postJSONContext(context.Background(), rawURL, payload, headers, timeout)
}

func postJSONContext(ctx context.Context, rawURL string, payload any, headers map[string]string, timeout time.Duration) (any, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	merged := map[string]string{"Content-Type": "application/json"}
	for k, v := range headers {
		merged[k] = v
	}
	return httpJSONDefaultContext(ctx, rawURL, merged, data, timeout)
}

func defaultMBGet(rawURL string) (any, error) {
	return mbGetContext(context.Background(), rawURL, 3)
}

func isDefaultMBGet() bool {
	return MBGet == nil || reflect.ValueOf(MBGet).Pointer() == reflect.ValueOf(defaultMBGet).Pointer()
}

func mbGetContext(ctx context.Context, rawURL string, attempts int) (any, error) {
	return HTTPJSONContext(ctx, rawURL, RequestOptions{
		Headers:  map[string]string{"User-Agent": config.MBUserAgent},
		Timeout:  25 * time.Second,
		Attempts: attempts,
	})
}

func fetchMB(ctx context.Context, rawURL string) (any, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if !isDefaultMBGet() {
		return MBGet(rawURL)
	}
	return mbGetContext(ctx, rawURL, 3)
}

// ---------------------------------------------------------------- JSON helpers

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func asSlice(v any) []any {
	if s, ok := v.([]any); ok {
		return s
	}
	return nil
}

func pyTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		f, err := x.Float64()
		return err != nil || f != 0
	case float64:
		return x != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	default:
		return true
	}
}

func pyString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case json.Number:
		return x.String()
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	default:
		return fmt.Sprint(x)
	}
}

// strOrEmpty mirrors str(v or ""): falsey values (None, "", 0, false) become "".
func strOrEmpty(v any) string {
	if !pyTruthy(v) {
		return ""
	}
	return pyString(v)
}

func intVal(v any) int {
	switch x := v.(type) {
	case nil:
		return 0
	case bool:
		if x {
			return 1
		}
		return 0
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		if err != nil {
			return 0
		}
		return n
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n)
		}
		if f, err := x.Float64(); err == nil {
			return int(f)
		}
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	}
	return 0
}

// encodeOrdered mirrors urllib.parse.urlencode over an ordered mapping.
func encodeOrdered(pairs ...string) string {
	var b strings.Builder
	for i := 0; i+1 < len(pairs); i += 2 {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(pairs[i]))
		b.WriteByte('=')
		b.WriteString(url.QueryEscape(pairs[i+1]))
	}
	return b.String()
}

// ---------------------------------------------------------------- providers

// MBReleaseArtist maps an album MBID to its (artist MBID, artist name). One
// call per album, not per track. Returns empty strings on any failure.
func MBReleaseArtist(mbzAlbumID string) (string, string) {
	id, name, err := MBReleaseArtistE(mbzAlbumID)
	if err != nil {
		return "", ""
	}
	return id, name
}

// MBReleaseArtistE is MBReleaseArtist with the provider error intact.
func MBReleaseArtistE(mbzAlbumID string) (string, string, error) {
	return mbReleaseArtistContext(context.Background(), mbzAlbumID)
}

func mbReleaseArtistContext(ctx context.Context, mbzAlbumID string) (string, string, error) {
	if mbzAlbumID == "" {
		return "", "", nil
	}
	if err := throttleContext(ctx, "mb", 1100*time.Millisecond); err != nil {
		return "", "", err
	}
	rawURL := fmt.Sprintf("%s/release/%s?inc=artist-credits&fmt=json", MBBaseURL, mbzAlbumID)
	data, err := fetchMB(ctx, rawURL)
	if err != nil {
		return "", "", err
	}
	credits := asSlice(asMap(data)["artist-credit"])
	for _, item := range credits {
		credit := asMap(item)
		artist := asMap(credit["artist"])
		if id := strOrEmpty(artist["id"]); id != "" {
			return id, strOrEmpty(artist["name"]), nil
		}
	}
	return "", "", nil
}

// MBRecordingYear returns the earliest official release year for a recording.
//
// 0 means MusicBrainz has no release date for it; a non-nil error means the
// request failed, which must not be cached as a miss.
func MBRecordingYear(mbzRecordingID string) (int, error) {
	return mbRecordingYearContext(context.Background(), mbzRecordingID)
}

func mbRecordingYearContext(ctx context.Context, mbzRecordingID string) (int, error) {
	if mbzRecordingID == "" {
		return 0, nil
	}
	if err := throttleContext(ctx, "mb", 1100*time.Millisecond); err != nil {
		return 0, err
	}
	rawURL := fmt.Sprintf("%s/recording/%s?inc=releases&fmt=json", MBBaseURL, mbzRecordingID)
	data, err := fetchMB(ctx, rawURL)
	if err != nil {
		return 0, err
	}
	type releaseYear struct {
		year   int
		status string
	}
	var years []releaseYear
	for _, item := range asSlice(asMap(data)["releases"]) {
		release := asMap(item)
		date := strOrEmpty(release["date"])
		if year := dateYear(date); year >= 0 {
			years = append(years, releaseYear{year, strOrEmpty(release["status"])})
		}
	}
	if len(years) == 0 {
		return 0, nil
	}
	official := make([]int, 0, len(years))
	all := make([]int, 0, len(years))
	for _, ry := range years {
		all = append(all, ry.year)
		if ry.status == "Official" {
			official = append(official, ry.year)
		}
	}
	pick := official
	if len(pick) == 0 {
		pick = all
	}
	best := pick[0]
	for _, y := range pick[1:] {
		if y < best {
			best = y
		}
	}
	return best, nil
}

// dateYear parses the leading four-digit year, returning -1 when absent.
func dateYear(text string) int {
	runes := []rune(text)
	if len(runes) < 4 {
		return -1
	}
	prefix := string(runes[:4])
	for _, r := range prefix {
		if r < '0' || r > '9' {
			return -1
		}
	}
	n, err := strconv.Atoi(prefix)
	if err != nil {
		return -1
	}
	return n
}

// phrase quotes one Lucene phrase the way the search parser expects.
func phrase(text string) string {
	text = strings.ReplaceAll(text, "\\", "\\\\")
	return strings.ReplaceAll(text, `"`, `\"`)
}

// MBReleaseYear returns (release-group id, first-release year) for a release.
// The release's own date is the edition we own; the release group's
// first-release-date is the album's original year. ("", 0, nil) is a working
// request with no date; a non-nil error is a failed request.
func MBReleaseYear(releaseMBID string) (string, int, error) {
	return mbReleaseYearContext(context.Background(), releaseMBID)
}

func mbReleaseYearContext(ctx context.Context, releaseMBID string) (string, int, error) {
	if releaseMBID == "" {
		return "", 0, nil
	}
	if err := throttleContext(ctx, "mb", 1100*time.Millisecond); err != nil {
		return "", 0, err
	}
	rawURL := fmt.Sprintf("%s/release/%s?inc=release-groups&fmt=json", MBBaseURL, releaseMBID)
	data, err := fetchMB(ctx, rawURL)
	if err != nil {
		return "", 0, err
	}
	root := asMap(data)
	group := asMap(root["release-group"])
	date := group["first-release-date"]
	if !pyTruthy(date) {
		date = root["date"]
	}
	year := dateYear(strOrEmpty(date))
	if year < 0 {
		year = 0
	}
	return strOrEmpty(group["id"]), year, nil
}

// GenreVote is one MusicBrainz genre label with its vote count.
type GenreVote struct {
	Name  string `json:"name"`
	Votes int    `json:"votes"`
}

// MBReleaseGenres returns (name, votes) genre labels for a release's group, or
// a non-nil error when unreachable. The group's own genres are preferred; tags
// are used when nobody filed genres.
func MBReleaseGenres(releaseMBID string) ([]GenreVote, error) {
	return MBReleaseGenresContext(context.Background(), releaseMBID)
}

// MBReleaseGenresContext is MBReleaseGenres with caller cancellation.
func MBReleaseGenresContext(ctx context.Context, releaseMBID string) ([]GenreVote, error) {
	if releaseMBID == "" {
		return []GenreVote{}, nil
	}
	if err := throttleContext(ctx, "mb", 1100*time.Millisecond); err != nil {
		return nil, err
	}
	rawURL := fmt.Sprintf("%s/release/%s?inc=release-groups+genres+tags&fmt=json", MBBaseURL, releaseMBID)
	data, err := fetchMB(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	group := asMap(asMap(data)["release-group"])
	found := asSlice(group["genres"])
	if len(found) == 0 {
		found = asSlice(group["tags"])
	}
	out := make([]GenreVote, 0)
	seen := map[string]bool{}
	for _, item := range found {
		m := asMap(item)
		name := strings.TrimSpace(strOrEmpty(m["name"]))
		key := cases.Fold().String(name)
		if name == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, GenreVote{Name: name, Votes: intVal(m["count"])})
	}
	return out, nil
}

// MBSearchReleaseYear finds a release by artist and album name, then takes its
// release-group year. Only a strong hit (NameMatchScore) is allowed to become a
// year. (\"\", 0, nil) means a working search with no confident hit; an error
// means a failed request.
func MBSearchReleaseYear(artist, album string) (string, int, error) {
	return mbSearchReleaseYearContext(context.Background(), artist, album)
}

func mbSearchReleaseYearContext(ctx context.Context, artist, album string) (string, int, error) {
	if artist == "" || album == "" {
		return "", 0, nil
	}
	if err := throttleContext(ctx, "mb", 1100*time.Millisecond); err != nil {
		return "", 0, err
	}
	query := encodeOrdered(
		"query", fmt.Sprintf(`release:"%s" AND artist:"%s"`, phrase(album), phrase(artist)),
		"fmt", "json", "limit", "5",
	)
	data, err := fetchMB(ctx, fmt.Sprintf("%s/release?%s", MBBaseURL, query))
	if err != nil {
		return "", 0, err
	}
	for _, item := range asSlice(asMap(data)["releases"]) {
		hit := asMap(item)
		if intVal(hit["score"]) >= NameMatchScore {
			return mbReleaseYearContext(ctx, strOrEmpty(hit["id"]))
		}
	}
	return "", 0, nil
}

// MBSearchRecordingYear finds a recording by artist and title, then takes its
// earliest release year.
func MBSearchRecordingYear(artist, title string) (string, int, error) {
	return mbSearchRecordingYearContext(context.Background(), artist, title)
}

func mbSearchRecordingYearContext(ctx context.Context, artist, title string) (string, int, error) {
	if artist == "" || title == "" {
		return "", 0, nil
	}
	if err := throttleContext(ctx, "mb", 1100*time.Millisecond); err != nil {
		return "", 0, err
	}
	query := encodeOrdered(
		"query", fmt.Sprintf(`recording:"%s" AND artist:"%s"`, phrase(title), phrase(artist)),
		"fmt", "json", "limit", "5",
	)
	data, err := fetchMB(ctx, fmt.Sprintf("%s/recording?%s", MBBaseURL, query))
	if err != nil {
		return "", 0, err
	}
	for _, item := range asSlice(asMap(data)["recordings"]) {
		hit := asMap(item)
		if intVal(hit["score"]) >= NameMatchScore {
			mbid := strOrEmpty(hit["id"])
			year, err := mbRecordingYearContext(ctx, mbid)
			if err != nil {
				return "", 0, err
			}
			return mbid, year, nil
		}
	}
	return "", 0, nil
}

// ------------------------------------------------------------------- store

// EnsureSchema creates the enrichment side tables in index.db.
func EnsureSchema(conn *sql.DB) error {
	return store.EnsureEnrichmentSchema(conn)
}

// CachedMBID returns the cached MusicBrainz id for an artist name, if any.
func CachedMBID(conn *sql.DB, name string) (string, bool) {
	mbid, err := store.CachedMBID(conn, name)
	if err != nil || mbid == nil {
		return "", false
	}
	return *mbid, true
}

// RememberMBID stores an artist name -> MusicBrainz id mapping.
func RememberMBID(conn *sql.DB, name, mbid, source string) error {
	return RememberMBIDAt(conn, name, mbid, source, Now().Unix())
}

// RememberMBIDAt is RememberMBID with an explicit fetched_at timestamp.
func RememberMBIDAt(conn *sql.DB, name, mbid, source string, fetchedAt int64) error {
	return store.RememberMBID(conn, name, mbid, source, fetchedAt)
}

// NavidromeArtistMBID returns the artist's MusicBrainz id straight out of
// Navidrome, or "". Most libraries already carry this on getArtist.
func NavidromeArtistMBID(artistID string) string {
	mbid, err := NavidromeArtistMBIDContext(context.Background(), artistID)
	if err != nil {
		return ""
	}
	return mbid
}

// NavidromeArtistMBIDContext is NavidromeArtistMBID with caller cancellation.
func NavidromeArtistMBIDContext(ctx context.Context, artistID string) (string, error) {
	if artistID == "" {
		return "", nil
	}
	artist, err := SubsonicGetArtist(ctx, artistID)
	if err != nil {
		return "", err
	}
	return strOrEmpty(artist["musicBrainzId"]), nil
}

// ListenCount is one recording's ListenBrainz popularity figures.
type ListenCount struct {
	Playcount int    `json:"playcount"`
	Users     int    `json:"users"`
	Source    string `json:"source"`
}

// LBPopularity returns ListenBrainz listen counts for a batch of recordings,
// keyed by recording MBID. A failed request returns the provider error so the
// caller retries the job instead of caching a batch with zero rows.
func LBPopularity(mbids []string) (map[string]ListenCount, error) {
	return LBPopularityContext(context.Background(), mbids)
}

// LBPopularityContext is LBPopularity with caller cancellation.
func LBPopularityContext(ctx context.Context, mbids []string) (map[string]ListenCount, error) {
	out := map[string]ListenCount{}
	if len(mbids) == 0 {
		return out, nil
	}
	raw, err := postJSONContext(ctx, ListenBrainzPopularityURL,
		map[string]any{"recording_mbids": mbids}, nil, 40*time.Second)
	if err != nil {
		return out, err
	}
	for _, item := range asSlice(raw) {
		row := asMap(item)
		rec := strOrEmpty(row["recording_mbid"])
		if rec == "" {
			continue
		}
		out[rec] = ListenCount{
			Playcount: intVal(row["total_listen_count"]),
			Users:     intVal(row["total_user_count"]),
			Source:    "listenbrainz",
		}
	}
	return out, nil
}

// ArtistGenres is one MusicBrainz artist answer. Genres is sorted most-voted
// first (ties by name).
type ArtistGenres struct {
	MBID   string      `json:"mbid"`
	Name   string      `json:"name"`
	Genres []GenreVote `json:"genres"`
}

var (
	overridesMu    sync.Mutex
	overridesPath  string
	overridesMtime int64
	overridesSize  int64
	overridesCache map[string]string
)

func cloneOverrides(src map[string]string) map[string]string {
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// ArtistOverrides reads operator pins ($SPICA_CONFIG/artist-mbids.json):
// folded artist name -> MusicBrainz id. The parsed map is cached by file
// identity so lookups do not reread the file per artist.
func ArtistOverrides() map[string]string {
	path := filepath.Join(config.ConfigDir, artistIDsFile)
	info, err := os.Stat(path)
	if err != nil {
		return map[string]string{}
	}
	overridesMu.Lock()
	if overridesCache != nil && overridesPath == path &&
		overridesMtime == info.ModTime().UnixNano() && overridesSize == info.Size() {
		out := cloneOverrides(overridesCache)
		overridesMu.Unlock()
		return out
	}
	overridesMu.Unlock()
	data, err := os.ReadFile(path)
	if err != nil {
		return map[string]string{}
	}
	out := map[string]string{}
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return out
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return out
	}
	for k, v := range obj {
		if !pyTruthy(v) {
			continue
		}
		out[genres.Fold(k)] = strings.TrimSpace(pyString(v))
	}
	overridesMu.Lock()
	overridesPath = path
	overridesMtime = info.ModTime().UnixNano()
	overridesSize = info.Size()
	overridesCache = cloneOverrides(out)
	overridesMu.Unlock()
	return out
}

func releaseTitles(ctx context.Context, mbid string) map[string]bool {
	rawURL := fmt.Sprintf("%s/artist/%s?inc=release-groups&limit=100&fmt=json", MBBaseURL, mbid)
	data, err := fetchMB(ctx, rawURL)
	if err != nil {
		return map[string]bool{}
	}
	out := map[string]bool{}
	for _, item := range asSlice(asMap(data)["release-groups"]) {
		group := asMap(item)
		title := group["title"]
		if pyTruthy(title) {
			out[genres.Fold(pyString(title))] = true
		}
	}
	return out
}

// MBArtistGenres returns MusicBrainz genres for an artist, most voted first.
//
// With mbid — the id Navidrome already carries for the artist — this is one
// lookup instead of a search. nil result means the question could not be asked
// (timeout, limiter outage); an empty Genres slice is a definitive answer.
func MBArtistGenres(artist string, albums []string, mbid string) (*ArtistGenres, error) {
	return MBArtistGenresContext(context.Background(), artist, albums, mbid)
}

// MBArtistGenresContext is MBArtistGenres with caller cancellation.
func MBArtistGenresContext(ctx context.Context, artist string, albums []string, mbid string) (*ArtistGenres, error) {
	if artist == "" {
		return nil, nil
	}
	override := ArtistOverrides()[genres.Fold(artist)]
	name := artist
	if override != "" {
		mbid = override
	}
	if mbid != "" {
		if err := sleepCtx(ctx, ArtistPause); err != nil {
			return nil, err
		}
	} else {
		query := encodeOrdered(
			"query", fmt.Sprintf(`artist:"%s"`, phrase(artist)),
			"fmt", "json", "limit", "5",
		)
		data, err := fetchMB(ctx, fmt.Sprintf("%s/artist?%s", MBBaseURL, query))
		if err != nil {
			return nil, err
		}
		hits := make([]map[string]any, 0)
		for _, item := range asSlice(asMap(data)["artists"]) {
			hit := asMap(item)
			if intVal(hit["score"]) >= NameMatchScore {
				hits = append(hits, hit)
			}
		}
		if len(hits) > 5 {
			hits = hits[:5]
		}
		if len(hits) == 0 {
			return &ArtistGenres{MBID: "", Name: artist, Genres: []GenreVote{}}, nil
		}
		chosen := hits[0]
		if len(hits) > 1 && len(albums) > 0 {
			wanted := map[string]bool{}
			for _, a := range albums {
				if a != "" {
					wanted[genres.Fold(a)] = true
				}
			}
			var best map[string]any
			bestOverlap := 0
			for _, hit := range hits {
				if err := sleepCtx(ctx, ArtistPause); err != nil {
					return nil, err
				}
				titles := releaseTitles(ctx, strOrEmpty(hit["id"]))
				overlap := 0
				for title := range wanted {
					if titles[title] {
						overlap++
					}
				}
				if overlap > bestOverlap {
					best = hit
					bestOverlap = overlap
				}
			}
			if best == nil {
				return &ArtistGenres{MBID: "", Name: artist, Genres: []GenreVote{}}, nil
			}
			chosen = best
		} else if len(hits) > 1 {
			return &ArtistGenres{MBID: "", Name: artist, Genres: []GenreVote{}}, nil
		}
		mbid = strOrEmpty(chosen["id"])
		if chosenName := strOrEmpty(chosen["name"]); chosenName != "" {
			name = chosenName
		} else {
			name = artist
		}
		if err := sleepCtx(ctx, ArtistPause); err != nil {
			return nil, err
		}
	}

	rawURL := fmt.Sprintf("%s/artist/%s?inc=genres+tags&fmt=json", MBBaseURL, mbid)
	data, err := fetchMB(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	ranked := make([]GenreVote, 0)
	for _, item := range asSlice(asMap(data)["genres"]) {
		g := asMap(item)
		ranked = append(ranked, GenreVote{
			Name:  pyString(g["name"]),
			Votes: intVal(g["count"]),
		})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].Votes != ranked[j].Votes {
			return ranked[i].Votes > ranked[j].Votes
		}
		return ranked[i].Name < ranked[j].Name
	})
	return &ArtistGenres{MBID: mbid, Name: name, Genres: ranked}, nil
}
