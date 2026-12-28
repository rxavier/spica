package subsonic

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/settings"
)

func setSubsonic(t *testing.T, baseURL, user, pass string) {
	t.Helper()
	if err := settings.SetSubsonic(settings.Subsonic{
		URL: baseURL, Auth: settings.AuthPassword, Username: user, Password: pass,
	}); err != nil {
		t.Fatal(err)
	}
}

func setupConfig(t *testing.T, baseURL string) {
	t.Helper()
	oldDir := config.StateDir
	oldSleep := sleep
	t.Cleanup(func() {
		config.StateDir = oldDir
		sleep = oldSleep
		ResetSalt()
		settings.ResetCache()
	})
	config.StateDir = t.TempDir()
	settings.ResetCache()
	if baseURL != "" {
		setSubsonic(t, baseURL, "u", "p")
	}
	ResetSalt()
}

func TestSaltCreatedOnceAndReused(t *testing.T) {
	setupConfig(t, "http://example")
	first, err := Salt()
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 16 {
		t.Fatalf("salt length = %d, want 16", len(first))
	}
	info, err := os.Stat(filepath.Join(config.StateDir, ".subsonic-salt"))
	if err != nil {
		t.Fatal(err)
	}
	if fs.FileMode(info.Mode().Perm()) != 0o600 {
		t.Fatalf("salt mode = %o, want 600", info.Mode().Perm())
	}
	ResetSalt()
	again, err := Salt()
	if err != nil {
		t.Fatal(err)
	}
	if again != first {
		t.Fatalf("salt changed: %q != %q", again, first)
	}
}

func TestEmptySaltFileReplaced(t *testing.T) {
	setupConfig(t, "http://example")
	path := filepath.Join(config.StateDir, ".subsonic-salt")
	if err := os.WriteFile(path, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	salt, err := Salt()
	if err != nil {
		t.Fatal(err)
	}
	if len(salt) != 16 {
		t.Fatalf("salt length = %d", len(salt))
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(raw)) != salt {
		t.Fatalf("file = %q, salt = %q", string(raw), salt)
	}
}

func TestAuthTokenIsSaltedMD5(t *testing.T) {
	setupConfig(t, "http://example")
	setSubsonic(t, "http://example", "u", "secret")
	cfg, err := settings.SubsonicSettings()
	if err != nil {
		t.Fatal(err)
	}
	auth, err := authForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	sum := md5.Sum([]byte("secret" + auth["s"]))
	if auth["t"] != hex.EncodeToString(sum[:]) {
		t.Fatalf("token = %q, want md5(password+salt)", auth["t"])
	}
	want := map[string]string{"u": "u", "v": APIVersion, "c": Client, "f": "json"}
	for k, v := range want {
		if auth[k] != v {
			t.Errorf("auth[%q] = %q, want %q", k, auth[k], v)
		}
	}
}

func TestSongID(t *testing.T) {
	setupConfig(t, "http://subsonic:4533")
	url, err := StreamURL("song-1")
	if err != nil {
		t.Fatal(err)
	}
	if got := SongID(url); got != "song-1" {
		t.Fatalf("SongID(stream_url) = %q", got)
	}
	if got := SongID("http://subsonic/rest/stream?id=abc&foo=bar"); got != "abc" {
		t.Fatalf("plain = %q", got)
	}
	annotated := `annotate:liq_amplify="-2.0 dB":http://subsonic/rest/stream?id=abc`
	if got := SongID(annotated); got != "abc" {
		t.Fatalf("annotated = %q", got)
	}
	if got := SongID("http://subsonic/rest/stream?foo=bar"); got != "" {
		t.Fatalf("missing id = %q", got)
	}
	if got := SongID(""); got != "" {
		t.Fatalf("empty = %q", got)
	}
	if got := SongID("http://subsonic/rest/stream?id=a%20b"); got != "a b" {
		t.Fatalf("encoded = %q", got)
	}
	if got := SongID("annotate:title=\"x\":not-a-url"); got != "" {
		t.Fatalf("annotated non-url = %q", got)
	}
}

func TestStreamURLParams(t *testing.T) {
	setupConfig(t, "http://subsonic:4533/")
	raw, err := StreamURL("id with space")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if u.Path != "/rest/stream" {
		t.Fatalf("path = %q", u.Path)
	}
	q := u.Query()
	for _, key := range []string{"u", "t", "s", "v", "c", "f", "id"} {
		if q.Get(key) == "" {
			t.Errorf("missing %q in %s", key, raw)
		}
	}
	if q.Get("id") != "id with space" {
		t.Fatalf("id = %q", q.Get("id"))
	}
	// Auth parameters come first in Python order, then id.
	if !strings.HasPrefix(u.RawQuery, "u=u&t=") || !strings.HasSuffix(u.RawQuery, "&id=id+with+space") {
		t.Fatalf("query encoding changed: %s", u.RawQuery)
	}
}

func TestSongGenres(t *testing.T) {
	song := map[string]any{
		"genres": []any{
			map[string]any{"name": "Post-Rock"},
			"Indie",
			map[string]any{"name": ""},
		},
	}
	got := SongGenres(song)
	if strings.Join(got, "|") != "Post-Rock|Indie" {
		t.Fatalf("genres = %v", got)
	}
	got = SongGenres(map[string]any{"genre": "Rock"})
	if len(got) != 1 || got[0] != "Rock" {
		t.Fatalf("fallback genre = %v", got)
	}
	if got := SongGenres(map[string]any{}); len(got) != 0 {
		t.Fatalf("empty = %v", got)
	}
}

func TestTransientStatusRetried(t *testing.T) {
	setupConfig(t, "")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"subsonic-response": map[string]any{"status": "ok", "scanStatus": map[string]any{}},
		})
	}))
	defer srv.Close()
	setSubsonic(t, srv.URL, "u", "p")
	sleep = func(time.Duration) {}

	status, err := ScanStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(status) != 0 {
		t.Fatalf("status = %v", status)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3", calls.Load())
	}
}

func TestClientErrorNotRetried(t *testing.T) {
	setupConfig(t, "")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	setSubsonic(t, srv.URL, "u", "p")
	sleep = func(time.Duration) {}

	_, err := Call(context.Background(), "getScanStatus", nil)
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("err = %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
}

func TestErrorDocumentRaises(t *testing.T) {
	setupConfig(t, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"subsonic-response": map[string]any{
				"status": "failed",
				"error":  map[string]any{"code": 40, "message": "bad creds"},
			},
		})
	}))
	defer srv.Close()
	setSubsonic(t, srv.URL, "u", "p")

	_, err := Call(context.Background(), "getScanStatus", nil)
	if err == nil || !strings.Contains(err.Error(), "40") || !strings.Contains(err.Error(), "bad creds") {
		t.Fatalf("err = %v", err)
	}
}

func TestCoverArtErrorDocumentIsUnavailable(t *testing.T) {
	setupConfig(t, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"subsonic-response": {"status": "failed", "error": {"code": 10}}}`))
	}))
	defer srv.Close()
	setSubsonic(t, srv.URL, "u", "p")

	_, err := CoverArt(context.Background(), "an-album", 300)
	if !errors.Is(err, ErrCoverUnavailable) {
		t.Fatalf("err = %v, want ErrCoverUnavailable", err)
	}
}

func TestCoverArt404IsEmpty(t *testing.T) {
	setupConfig(t, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	setSubsonic(t, srv.URL, "u", "p")

	data, err := CoverArt(context.Background(), "missing", 300)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 0 {
		t.Fatalf("data = %q, want empty", data)
	}
	data, err = CoverArt(context.Background(), "", 300)
	if err != nil || len(data) != 0 {
		t.Fatalf("empty id: data=%q err=%v", data, err)
	}
}

func TestCallParsesLooseTypesAndRetainsPayload(t *testing.T) {
	setupConfig(t, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rest/getScanStatus" {
			t.Errorf("path = %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok","scanStatus":{"scanning":"false","count":"12"}}}`))
	}))
	defer srv.Close()
	setSubsonic(t, srv.URL, "u", "p")

	status, err := ScanStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status["count"] != "12" || status["scanning"] != "false" {
		t.Fatalf("status = %#v", status)
	}
}

func TestIterAlbumsPaging(t *testing.T) {
	setupConfig(t, "")
	var offsets []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rest/getAlbumList2" {
			t.Errorf("path = %q", r.URL.Path)
		}
		offset := r.URL.Query().Get("offset")
		offsets = append(offsets, offset)
		var albums []map[string]any
		switch offset {
		case "0":
			albums = []map[string]any{{"id": "a"}, {"id": "b"}}
		case "2":
			albums = []map[string]any{{"id": "c"}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"subsonic-response": map[string]any{
				"status":     "ok",
				"albumList2": map[string]any{"album": albums},
			},
		})
	}))
	defer srv.Close()
	setSubsonic(t, srv.URL, "u", "p")

	var seen []string
	err := IterAlbums(context.Background(), 2, func(album map[string]any) error {
		seen = append(seen, album["id"].(string))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(seen, ",") != "a,b,c" {
		t.Fatalf("albums = %v", seen)
	}
	if strings.Join(offsets, ",") != "0,2" {
		t.Fatalf("offsets = %v", offsets)
	}
}

func TestAlbumSongsAndGetArtist(t *testing.T) {
	setupConfig(t, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/getAlbum":
			_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok","album":{"song":[{"id":"t1","track":"3"},{"id":"t2","track":4}]}}}`))
		case "/rest/getArtist":
			_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok","artist":{"id":"ar1","musicBrainzId":"mb-1"}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	setSubsonic(t, srv.URL, "u", "p")

	songs, err := AlbumSongs(context.Background(), "al1")
	if err != nil {
		t.Fatal(err)
	}
	if len(songs) != 2 || songs[0]["id"] != "t1" || songs[1]["track"] != float64(4) {
		t.Fatalf("songs = %#v", songs)
	}
	artist, err := GetArtist(context.Background(), "ar1")
	if err != nil {
		t.Fatal(err)
	}
	if artist["musicBrainzId"] != "mb-1" {
		t.Fatalf("artist = %#v", artist)
	}
}

func TestDownloadAndTranscoded(t *testing.T) {
	setupConfig(t, "")
	var seenQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenQuery = r.URL.Query()
		_, _ = w.Write([]byte("audio-bytes"))
	}))
	defer srv.Close()
	setSubsonic(t, srv.URL, "u", "p")

	target := filepath.Join(t.TempDir(), "track.mp3")
	got, err := Download(context.Background(), "song-1", target)
	if err != nil {
		t.Fatal(err)
	}
	if got != target {
		t.Fatalf("returned path = %q", got)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "audio-bytes" {
		t.Fatalf("data = %q", data)
	}
	if seenQuery.Get("id") != "song-1" {
		t.Fatalf("id = %q", seenQuery.Get("id"))
	}

	target2 := filepath.Join(t.TempDir(), "analysis.mp3")
	if _, err := DownloadTranscoded(context.Background(), "song-2", target2, 64, "ogg"); err != nil {
		t.Fatal(err)
	}
	if seenQuery.Get("id") != "song-2" || seenQuery.Get("format") != "ogg" || seenQuery.Get("maxBitRate") != "64" {
		t.Fatalf("transcoded query = %v", seenQuery)
	}
}

func TestDownloadRejectsSubsonicErrorDocument(t *testing.T) {
	setupConfig(t, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"subsonic-response": {"status": "failed", "error": {"code": 40, "message": "bad creds"}}}`))
	}))
	defer srv.Close()
	setSubsonic(t, srv.URL, "u", "p")
	target := filepath.Join(t.TempDir(), "track.flac")
	_, err := Download(context.Background(), "song-1", target)
	if err == nil || !strings.Contains(err.Error(), "40") || !strings.Contains(err.Error(), "bad creds") {
		t.Fatalf("err = %v, want APIError", err)
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("error document was written to %s: %v", target, statErr)
	}
}

func TestSaltCreateDoesNotOverwriteExisting(t *testing.T) {
	setupConfig(t, "http://example")
	path := filepath.Join(config.StateDir, ".subsonic-salt")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	created, err := createSaltFile(path, "loser")
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Fatal("createSaltFile reported creating over an existing path")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 0 {
		t.Fatalf("loser overwrote existing file: %q", raw)
	}
}

func TestAPIKeyAuthAndStreamURL(t *testing.T) {
	setupConfig(t, "")
	var gotQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok","scanStatus":{}}}`))
	}))
	defer srv.Close()
	if err := settings.SetSubsonic(settings.Subsonic{
		URL: srv.URL, Auth: settings.AuthAPIKey, APIKey: "nds_testkey",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ScanStatus(context.Background()); err != nil {
		t.Fatal(err)
	}
	if gotQuery.Get("apiKey") != "nds_testkey" {
		t.Fatalf("apiKey = %q", gotQuery.Get("apiKey"))
	}
	for _, forbidden := range []string{"u", "t", "s", "p"} {
		if gotQuery.Has(forbidden) {
			t.Fatalf("api key request also sent %q: %v", forbidden, gotQuery)
		}
	}
	raw, err := StreamURL("song-1")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("apiKey") != "nds_testkey" || q.Get("id") != "song-1" {
		t.Fatalf("stream query = %v", q)
	}
	if q.Has("u") || q.Has("t") || q.Has("s") {
		t.Fatalf("stream URL mixes API key with token auth: %s", raw)
	}
	if _, err := os.Stat(SaltFile()); !os.IsNotExist(err) {
		t.Fatalf("API key mode should not create a token salt: %v", err)
	}
}

func TestTestConnectionAPIKey(t *testing.T) {
	setupConfig(t, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/getOpenSubsonicExtensions":
			_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok","openSubsonicExtensions":[{"name":"apiKeyAuthentication","versions":[1]}]}}`))
		case "/rest/ping":
			if r.URL.Query().Get("apiKey") != "nds_good" {
				_, _ = w.Write([]byte(`{"subsonic-response":{"status":"failed","error":{"code":44,"message":"invalid key"}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok","type":"navidrome","version":"1.16.1","serverVersion":"0.65.0","openSubsonic":true}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	info, err := TestConnection(context.Background(), settings.Subsonic{
		URL: srv.URL, Auth: settings.AuthAPIKey, APIKey: "nds_good",
	})
	if err != nil {
		t.Fatal(err)
	}
	if info.Type != "navidrome" || info.ServerVersion != "0.65.0" || !info.APIKeyAuth || !info.OpenSubsonic {
		t.Fatalf("info = %#v", info)
	}
	_, err = TestConnection(context.Background(), settings.Subsonic{
		URL: srv.URL, Auth: settings.AuthAPIKey, APIKey: "nds_bad",
	})
	if err == nil || !strings.Contains(err.Error(), "44") {
		t.Fatalf("bad key err = %v", err)
	}
}

func TestTestConnectionRejectsOldServerForAPIKey(t *testing.T) {
	setupConfig(t, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/getOpenSubsonicExtensions":
			_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok","openSubsonicExtensions":[]}}`))
		case "/rest/ping":
			_, _ = w.Write([]byte(`{"subsonic-response":{"status":"failed","error":{"code":10,"message":"missing u"}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	_, err := TestConnection(context.Background(), settings.Subsonic{
		URL: srv.URL, Auth: settings.AuthAPIKey, APIKey: "nds_good",
	})
	if err == nil || !strings.Contains(err.Error(), "0.65") {
		t.Fatalf("old server err = %v", err)
	}
}

func TestTransportErrorsDoNotLeakCredentials(t *testing.T) {
	setupConfig(t, "")
	sleep = func(time.Duration) {}
	if err := settings.SetSubsonic(settings.Subsonic{
		URL: "http://127.0.0.1:1", Auth: settings.AuthAPIKey, APIKey: "nds_secret_key",
	}); err != nil {
		t.Fatal(err)
	}
	_, err := ScanStatus(context.Background())
	if err == nil {
		t.Fatal("expected connection error")
	}
	if msg := err.Error(); strings.Contains(msg, "nds_secret_key") || strings.Contains(msg, "apiKey") {
		t.Fatalf("API key leaked in error: %s", msg)
	}

	if err := settings.SetSubsonic(settings.Subsonic{
		URL: "http://127.0.0.1:1", Auth: settings.AuthPassword, Username: "u", Password: "pw-secret",
	}); err != nil {
		t.Fatal(err)
	}
	cfg, _ := settings.SubsonicSettings()
	auth, err := authForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = ScanStatus(context.Background())
	if err == nil {
		t.Fatal("expected connection error")
	}
	msg := err.Error()
	if strings.Contains(msg, auth["s"]) || strings.Contains(msg, auth["t"]) || strings.Contains(msg, "t=") {
		t.Fatalf("token/salt leaked in error: %s", msg)
	}
}
