package enrich

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/db"
	"github.com/rxavier/spica/internal/genres"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// isolate saves and restores the package seams plus config dirs for one test.
func isolate(t *testing.T) {
	t.Helper()
	oldMB := MBBaseURL
	oldLB := ListenBrainzPopularityURL
	oldLBTop := ListenBrainzArtistTopURL
	oldLBTotal := ListenBrainzArtistTotalURL
	oldClient := HTTPClient
	oldSleep := Sleep
	oldNow := Now
	oldMBGet := MBGet
	oldSubsonic := SubsonicGetArtist
	oldPause := ArtistPause
	oldConfigDir := config.ConfigDir
	oldStateDir := config.StateDir
	config.ConfigDir = t.TempDir()
	config.StateDir = t.TempDir()
	HTTPClient = &http.Client{}
	Sleep = func(time.Duration) {}
	ArtistPause = 0
	ResetThrottle()
	genres.ResetCache()
	t.Cleanup(func() {
		MBBaseURL = oldMB
		ListenBrainzPopularityURL = oldLB
		ListenBrainzArtistTopURL = oldLBTop
		ListenBrainzArtistTotalURL = oldLBTotal
		HTTPClient = oldClient
		Sleep = oldSleep
		Now = oldNow
		MBGet = oldMBGet
		SubsonicGetArtist = oldSubsonic
		ArtistPause = oldPause
		config.ConfigDir = oldConfigDir
		config.StateDir = oldStateDir
		ResetThrottle()
		genres.ResetCache()
	})
}

func fakeMB(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	isolate(t)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	MBBaseURL = srv.URL
	ListenBrainzPopularityURL = srv.URL + "/1/popularity/recording"
	ListenBrainzArtistTopURL = srv.URL + "/1/popularity/top-recordings-for-artist"
	ListenBrainzArtistTotalURL = srv.URL + "/1/popularity/artist"
	return srv
}

func TestHTTPJSONRetriesTransientStatuses(t *testing.T) {
	isolate(t)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"ok": true}`))
	}))
	defer srv.Close()
	var sleeps []time.Duration
	Sleep = func(d time.Duration) { sleeps = append(sleeps, d) }
	out, err := HTTPJSONContext(context.Background(), srv.URL, RequestOptions{Attempts: 3})
	if err != nil {
		t.Fatalf("HTTPJSON: %v", err)
	}
	if calls != 3 {
		t.Fatalf("calls = %d", calls)
	}
	if !reflect.DeepEqual(sleeps, []time.Duration{2 * time.Second, 6 * time.Second}) {
		t.Fatalf("sleeps = %v", sleeps)
	}
	if m, ok := out.(map[string]any); !ok || m["ok"] != true {
		t.Fatalf("out = %#v", out)
	}
}

func TestHTTPJSONDoesNotRetryClientErrors(t *testing.T) {
	isolate(t)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	_, err := HTTPJSONContext(context.Background(), srv.URL, RequestOptions{Attempts: 3})
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("err = %v, want HTTPError", err)
	}
	if httpErr.StatusCode != 404 {
		t.Fatalf("status = %d", httpErr.StatusCode)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
}

func TestHTTPJSONRetriesNetworkAndDecodeErrors(t *testing.T) {
	isolate(t)
	calls := 0
	HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("reset")
		}
		if calls == 2 {
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(strings.NewReader("not json")),
				Header:     http.Header{},
			}, nil
		}
		return &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(strings.NewReader(`{"ok": 1}`)),
			Header:     http.Header{},
		}, nil
	})}
	var sleeps int
	Sleep = func(time.Duration) { sleeps++ }
	out, err := HTTPJSONContext(context.Background(), "https://provider/x", RequestOptions{Attempts: 3})
	if err != nil {
		t.Fatalf("HTTPJSON: %v", err)
	}
	if calls != 3 || sleeps != 2 {
		t.Fatalf("calls=%d sleeps=%d", calls, sleeps)
	}
	if m := out.(map[string]any); m["ok"].(json.Number).String() != "1" {
		t.Fatalf("out = %#v", out)
	}
}

func TestHTTPJSONContextCancelsRequest(t *testing.T) {
	isolate(t)
	started := make(chan struct{})
	var once sync.Once
	HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		once.Do(func() { close(started) })
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() {
		_, err := HTTPJSONContext(ctx, "https://provider/x", RequestOptions{Attempts: 3, Timeout: time.Minute})
		errc <- err
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("request never started")
	}
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("HTTPJSONContext did not return after cancellation")
	}
}

func TestHTTPJSONContextCancelsRetryWait(t *testing.T) {
	isolate(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		cancel()
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Body:       io.NopCloser(strings.NewReader("")),
			Header:     http.Header{},
		}, nil
	})}
	start := time.Now()
	_, err := HTTPJSONContext(ctx, "https://provider/x", RequestOptions{Attempts: 3})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("retry wait was not cancelled promptly: %v", elapsed)
	}
}

func TestHTTPJSONContextPreCancelledSkipsRequest(t *testing.T) {
	isolate(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		called = true
		return nil, errors.New("unexpected request")
	})}
	if _, err := HTTPJSONContext(ctx, "https://provider/x", RequestOptions{Attempts: 3}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if called {
		t.Fatal("pre-cancelled context issued a request")
	}
}

func TestProviderContextCancellation(t *testing.T) {
	isolate(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	MBGet = func(string) (any, error) {
		t.Fatal("unexpected MB Get call")
		return nil, nil
	}
	if info, err := MBArtistGenresContext(ctx, "Band", nil, "artist-1"); info != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("MBArtistGenresContext = %#v, %v; want context.Canceled", info, err)
	}
	if _, err := LBPopularityContext(ctx, []string{"a"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("LBPopularityContext err = %v, want context.Canceled", err)
	}
	if _, _, err := MBReleaseYearContext(ctx, "rel-1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("MBReleaseYearContext err = %v, want context.Canceled", err)
	}
	if _, _, err := MBSearchReleaseYearContext(ctx, "Band", "Record"); !errors.Is(err, context.Canceled) {
		t.Fatalf("MBSearchReleaseYearContext err = %v, want context.Canceled", err)
	}
	if _, err := MBRecordingYearContext(ctx, "rec-1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("MBRecordingYearContext err = %v, want context.Canceled", err)
	}
	if _, _, err := MBSearchRecordingYearContext(ctx, "Band", "Song"); !errors.Is(err, context.Canceled) {
		t.Fatalf("MBSearchRecordingYearContext err = %v, want context.Canceled", err)
	}
}

func TestYearContextCancelsInFlight(t *testing.T) {
	started := make(chan struct{})
	var once sync.Once
	fakeMB(t, func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		<-r.Context().Done()
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() {
		_, _, err := MBReleaseYearContext(ctx, "rel-1")
		errc <- err
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("year request never started")
	}
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("MBReleaseYearContext did not return after cancellation")
	}
}

func TestMBReleaseArtistEError(t *testing.T) {
	fakeMB(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	id, name, err := MBReleaseArtistE("rel-bad")
	if err == nil || id != "" || name != "" {
		t.Fatalf("MBReleaseArtistE = %q, %q, %v; want error", id, name, err)
	}
}

func TestMBReleaseArtist(t *testing.T) {
	var sawUA, sawPath, sawQuery string
	fakeMB(t, func(w http.ResponseWriter, r *http.Request) {
		sawUA = r.Header.Get("User-Agent")
		sawPath = r.URL.Path
		sawQuery = r.URL.Query().Get("inc")
		_, _ = w.Write([]byte(`{"artist-credit":[{"artist":{"id":"artist-1","name":"Band"}}]}`))
	})
	id, name, err := MBReleaseArtistE("rel-1")
	if err != nil || id != "artist-1" || name != "Band" {
		t.Fatalf("= %q, %q, %v", id, name, err)
	}
	if sawUA != config.MBUserAgent || sawPath != "/release/rel-1" || sawQuery != "artist-credits" {
		t.Fatalf("request ua=%q path=%q inc=%q", sawUA, sawPath, sawQuery)
	}
	if id, name, err := MBReleaseArtistE(""); err != nil || id != "" || name != "" {
		t.Fatalf("empty = %q %q %v", id, name, err)
	}
}

func TestMBRecordingYear(t *testing.T) {
	fakeMB(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/recording/rec-1":
			_, _ = w.Write([]byte(`{"releases":[
				{"date":"2004-02-01","status":"Official"},
				{"date":"1991","status":"Official"},
				{"date":"1985","status":"Bootleg"}]}`))
		case "/recording/rec-2":
			_, _ = w.Write([]byte(`{"releases":[
				{"date":"2000","status":"Bootleg"},
				{"date":"1985"}]}`))
		case "/recording/rec-none":
			_, _ = w.Write([]byte(`{"releases":[{"date":"unknown"}]}`))
		case "/recording/rec-fail":
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	year, err := MBRecordingYearContext(context.Background(), "rec-1")
	if err != nil || year != 1991 {
		t.Fatalf("official = %d %v", year, err)
	}
	year, err = MBRecordingYearContext(context.Background(), "rec-2")
	if err != nil || year != 1985 {
		t.Fatalf("bootleg fallback = %d %v", year, err)
	}
	year, err = MBRecordingYearContext(context.Background(), "rec-none")
	if err != nil || year != 0 {
		t.Fatalf("none = %d %v", year, err)
	}
	if year, err = MBRecordingYearContext(context.Background(), "rec-fail"); err == nil || year != 0 {
		t.Fatalf("failure = %d %v", year, err)
	}
	if year, err = MBRecordingYearContext(context.Background(), ""); err != nil || year != 0 {
		t.Fatalf("empty = %d %v", year, err)
	}
}

func TestMBReleaseYearAndDateHelpers(t *testing.T) {
	fakeMB(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/release/rel-1":
			_, _ = w.Write([]byte(`{"date":"2011-05-01","release-group":{"id":"rg-1","first-release-date":"1997-03-04"}}`))
		case "/release/rel-2":
			_, _ = w.Write([]byte(`{"date":"2004","release-group":{"id":"rg-1"}}`))
		case "/release/rel-3":
			_, _ = w.Write([]byte(`{"date":"unknown","release-group":{}}`))
		case "/release/rel-fail":
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	rg, year, err := MBReleaseYearContext(context.Background(), "rel-1")
	if err != nil || rg != "rg-1" || year != 1997 {
		t.Fatalf("group date = %q %d %v", rg, year, err)
	}
	rg, year, err = MBReleaseYearContext(context.Background(), "rel-2")
	if err != nil || rg != "rg-1" || year != 2004 {
		t.Fatalf("edition fallback = %q %d %v", rg, year, err)
	}
	rg, year, err = MBReleaseYearContext(context.Background(), "rel-3")
	if err != nil || rg != "" || year != 0 {
		t.Fatalf("no date = %q %d %v", rg, year, err)
	}
	if _, _, err = MBReleaseYearContext(context.Background(), "rel-fail"); err == nil {
		t.Fatal("failure should return an error")
	}
	if rg, year, err = MBReleaseYearContext(context.Background(), ""); err != nil || rg != "" || year != 0 {
		t.Fatalf("empty = %q %d %v", rg, year, err)
	}
	if dateYear("1999") != 1999 || dateYear("19") != -1 || dateYear("abcd") != -1 {
		t.Fatal("dateYear mismatch")
	}
	if phrase(`a\b"c`) != `a\\b\"c` {
		t.Fatalf("phrase = %q", phrase(`a\b"c`))
	}
}

func TestMBSearchReleaseAndRecordingYears(t *testing.T) {
	var releaseQueries []string
	var mu sync.Mutex
	fakeMB(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/release" && r.Method == http.MethodGet:
			mu.Lock()
			releaseQueries = append(releaseQueries, r.URL.Query().Get("query"))
			mu.Unlock()
			if strings.Contains(r.URL.Query().Get("query"), "Fail") {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			if strings.Contains(r.URL.Query().Get("query"), "Weak") {
				_, _ = w.Write([]byte(`{"releases":[{"id":"rel-1","score":60}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"releases":[{"id":"rel-1","score":60},{"id":"rel-9","score":85}]}`))
		case r.URL.Path == "/release/rel-9":
			_, _ = w.Write([]byte(`{"release-group":{"id":"rg-9","first-release-date":"1999"}}`))
		case r.URL.Path == "/recording":
			_, _ = w.Write([]byte(`{"recordings":[{"id":"rec-1","score":95}]}`))
		case r.URL.Path == "/recording/rec-1":
			_, _ = w.Write([]byte(`{"releases":[
				{"date":"2004","status":"Official"},
				{"date":"1991","status":"Official"},
				{"date":"1985","status":"Bootleg"}]}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusNotFound)
		}
	})
	rg, year, err := MBSearchReleaseYearContext(context.Background(), "Band", "Record")
	if err != nil || rg != "rg-9" || year != 1999 {
		t.Fatalf("release search = %q %d %v", rg, year, err)
	}
	if len(releaseQueries) == 0 || releaseQueries[0] != `release:"Record" AND artist:"Band"` {
		t.Fatalf("queries = %#v", releaseQueries)
	}
	if rg, year, err = MBSearchReleaseYearContext(context.Background(), "Band", "Weak"); err != nil || rg != "" || year != 0 {
		t.Fatalf("weak = %q %d %v", rg, year, err)
	}
	if _, _, err = MBSearchReleaseYearContext(context.Background(), "Band", "Fail"); err == nil {
		t.Fatal("failed search should error")
	}
	if rg, year, err = MBSearchReleaseYearContext(context.Background(), "", "Record"); err != nil || rg != "" || year != 0 {
		t.Fatalf("missing artist = %q %d %v", rg, year, err)
	}
	mbid, year, err := MBSearchRecordingYearContext(context.Background(), "Band", "Song")
	if err != nil || mbid != "rec-1" || year != 1991 {
		t.Fatalf("recording search = %q %d %v", mbid, year, err)
	}
}

func TestMBReleaseGenres(t *testing.T) {
	fakeMB(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/release/rel-g":
			_, _ = w.Write([]byte(`{"release-group":{"genres":[
				{"name":"Rock","count":3},{"name":"rock","count":1},{"name":" Post Punk ","count":2}],
				"tags":[{"name":"Ignored","count":9}]}}`))
		case "/release/rel-t":
			_, _ = w.Write([]byte(`{"release-group":{"genres":[],"tags":[{"name":"Jazz","count":2}]}}`))
		case "/release/rel-fail":
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	got, err := MBReleaseGenresContext(context.Background(), "rel-g")
	if err != nil {
		t.Fatal(err)
	}
	want := []GenreVote{{"Rock", 3}, {"Post Punk", 2}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("genres = %#v", got)
	}
	got, err = MBReleaseGenresContext(context.Background(), "rel-t")
	if err != nil || len(got) != 1 || got[0].Name != "Jazz" || got[0].Votes != 2 {
		t.Fatalf("tags fallback = %#v %v", got, err)
	}
	if got, err = MBReleaseGenresContext(context.Background(), "rel-fail"); err == nil || got != nil {
		t.Fatalf("failure = %#v %v", got, err)
	}
	if got, err = MBReleaseGenresContext(context.Background(), ""); err != nil || len(got) != 0 {
		t.Fatalf("empty = %#v %v", got, err)
	}
}

func TestMBArtistGenresPaths(t *testing.T) {
	isolate(t)
	t.Run("known id skips search", func(t *testing.T) {
		isolate(t)
		var urls []string
		MBGet = func(url string) (any, error) {
			urls = append(urls, url)
			if strings.Contains(url, "/artist/abc?") {
				return map[string]any{
					"genres": []any{map[string]any{"name": "indie rock", "count": json.Number("4")}},
				}, nil
			}
			return nil, errors.New("name search on a known id: " + url)
		}
		info, err := MBArtistGenresContext(context.Background(), "Some Name", nil, "abc")
		if err != nil || info == nil {
			t.Fatalf("info=%#v err=%v", info, err)
		}
		if !reflect.DeepEqual(info.Genres, []GenreVote{{"indie rock", 4}}) {
			t.Fatalf("genres = %#v", info.Genres)
		}
		if len(urls) != 1 || !strings.Contains(urls[0], "/artist/abc?") {
			t.Fatalf("urls = %v", urls)
		}
	})
	t.Run("no hits is an empty answer", func(t *testing.T) {
		isolate(t)
		MBGet = func(url string) (any, error) { return map[string]any{"artists": []any{}}, nil }
		info, err := MBArtistGenresContext(context.Background(), "Nobody At All", nil, "")
		if err != nil || info == nil {
			t.Fatalf("info=%#v err=%v", info, err)
		}
		if info.MBID != "" || info.Name != "Nobody At All" || len(info.Genres) != 0 {
			t.Fatalf("info = %#v", info)
		}
	})
	t.Run("failure is nil", func(t *testing.T) {
		isolate(t)
		MBGet = func(url string) (any, error) { return nil, errors.New("down") }
		info, err := MBArtistGenresContext(context.Background(), "Some Name", nil, "")
		if info != nil || err == nil {
			t.Fatalf("info=%#v err=%v", info, err)
		}
	})
	t.Run("ambiguous name uses album titles and sorts genres", func(t *testing.T) {
		isolate(t)
		var looked []string
		MBGet = func(url string) (any, error) {
			looked = append(looked, url)
			switch {
			case strings.Contains(url, "/artist?"):
				return map[string]any{"artists": []any{
					map[string]any{"id": "a1", "name": "Band", "score": json.Number("95")},
					map[string]any{"id": "a2", "name": "Band", "score": json.Number("90")},
				}}, nil
			case strings.Contains(url, "/artist/a1?") && strings.Contains(url, "release-groups"):
				return map[string]any{"release-groups": []any{map[string]any{"title": "Record One"}}}, nil
			case strings.Contains(url, "/artist/a2?") && strings.Contains(url, "release-groups"):
				return map[string]any{"release-groups": []any{map[string]any{"title": "Other"}}}, nil
			case strings.Contains(url, "/artist/a2?") && strings.Contains(url, "genres+tags"):
				return map[string]any{"genres": []any{
					map[string]any{"name": "zeta", "count": json.Number("2")},
					map[string]any{"name": "alpha", "count": json.Number("2")},
					map[string]any{"name": "beta", "count": json.Number("5")},
				}}, nil
			}
			return nil, errors.New("unexpected " + url)
		}
		info, err := MBArtistGenresContext(context.Background(), "Band", []string{"Other"}, "")
		if err != nil || info == nil {
			t.Fatalf("info=%#v err=%v", info, err)
		}
		if info.MBID != "a2" || info.Name != "Band" {
			t.Fatalf("chosen = %#v", info)
		}
		want := []GenreVote{{"beta", 5}, {"alpha", 2}, {"zeta", 2}}
		if !reflect.DeepEqual(info.Genres, want) {
			t.Fatalf("genres = %#v", info.Genres)
		}
		// With no album titles a shared name gets no opinion.
		MBGet = func(url string) (any, error) {
			return map[string]any{"artists": []any{
				map[string]any{"id": "a1", "name": "Band", "score": json.Number("95")},
				map[string]any{"id": "a2", "name": "Band", "score": json.Number("90")},
			}}, nil
		}
		info, err = MBArtistGenresContext(context.Background(), "Band", nil, "")
		if err != nil || info == nil || info.MBID != "" || info.Name != "Band" || len(info.Genres) != 0 {
			t.Fatalf("ambiguous = %#v %v", info, err)
		}
		_ = looked
	})
	t.Run("escapes artist name in search query", func(t *testing.T) {
		isolate(t)
		var captured string
		MBGet = func(rawURL string) (any, error) {
			if strings.Contains(rawURL, "/artist?") {
				captured = rawURL
				return map[string]any{"artists": []any{}}, nil
			}
			return nil, errors.New("unexpected " + rawURL)
		}
		if _, err := MBArtistGenresContext(context.Background(), `A\B"C`, nil, ""); err != nil {
			t.Fatalf("MBArtistGenres: %v", err)
		}
		if captured == "" {
			t.Fatal("artist search was not issued")
		}
		parsed, err := url.Parse(captured)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := parsed.Query().Get("query"), `artist:"A\\B\"C"`; got != want {
			t.Fatalf("query = %q, want %q", got, want)
		}
	})
	t.Run("operator pin beats provided mbid", func(t *testing.T) {
		isolate(t)
		pins := `{"Frost*":"frost-id","AC/DC":"acdc-id"}`
		if err := os.WriteFile(filepath.Join(config.ConfigDir, "artist-mbids.json"), []byte(pins), 0o644); err != nil {
			t.Fatal(err)
		}
		overrides, err := ArtistOverrides()
		if err != nil {
			t.Fatal(err)
		}
		if overrides[genres.Fold("Frost*")] != "frost-id" ||
			overrides[genres.Fold("AC/DC")] != "acdc-id" ||
			overrides[genres.Fold("frost*")] != "frost-id" {
			t.Fatalf("overrides = %v", overrides)
		}
		var urls []string
		MBGet = func(url string) (any, error) {
			urls = append(urls, url)
			if strings.Contains(url, "/artist/frost-id?") {
				return map[string]any{"genres": []any{}}, nil
			}
			return nil, errors.New("unexpected " + url)
		}
		info, err := MBArtistGenresContext(context.Background(), "Frost*", nil, "ignored-id")
		if err != nil || info == nil || info.MBID != "frost-id" {
			t.Fatalf("pinned = %#v %v", info, err)
		}
		if len(urls) != 1 || !strings.Contains(urls[0], "/artist/frost-id?") {
			t.Fatalf("urls = %v", urls)
		}
	})
}

func TestReleaseTitlesDoesNotRetryAtopMBGet(t *testing.T) {
	isolate(t)
	calls := 0
	MBGet = func(string) (any, error) {
		calls++
		return nil, errors.New("down")
	}
	if got, err := releaseTitles(context.Background(), "artist-id"); err == nil || len(got) != 0 {
		t.Fatalf("releaseTitles = %v, %v", got, err)
	}
	if calls != 1 {
		t.Fatalf("releaseTitles made %d calls, want 1", calls)
	}
}

func TestArtistGenresDisambiguationFetchErrorIsNotDefinitiveEmpty(t *testing.T) {
	isolate(t)
	MBGet = func(rawURL string) (any, error) {
		switch {
		case strings.Contains(rawURL, "/artist?"):
			return map[string]any{"artists": []any{
				map[string]any{"id": "a1", "name": "Band", "score": json.Number("95")},
				map[string]any{"id": "a2", "name": "Band", "score": json.Number("90")},
			}}, nil
		case strings.Contains(rawURL, "release-groups"):
			return nil, errors.New("release lookup failed")
		}
		return nil, errors.New("unexpected " + rawURL)
	}
	if info, err := MBArtistGenresContext(context.Background(), "Band", []string{"Record"}, ""); err == nil || info != nil {
		t.Fatalf("ambiguous fetch error returned %#v, %v", info, err)
	}
}

func TestCorruptArtistOverridesFailsClosed(t *testing.T) {
	isolate(t)
	path := filepath.Join(config.ConfigDir, "artist-mbids.json")
	if err := os.WriteFile(path, []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ArtistOverrides(); err == nil {
		t.Fatal("corrupt artist-mbids.json was treated as no pins")
	}
	if info, err := MBArtistGenresContext(context.Background(), "Band", nil, "mbid"); err == nil || info != nil {
		t.Fatalf("corrupt pins returned %#v, %v", info, err)
	}
}

func TestSubsonicArtistMBID(t *testing.T) {
	isolate(t)
	called := ""
	SubsonicGetArtist = func(ctx context.Context, artistID string) (map[string]any, error) {
		called = artistID
		if artistID == "bad" {
			return nil, errors.New("nope")
		}
		return map[string]any{"musicBrainzId": "mbid-1"}, nil
	}
	if got, err := SubsonicArtistMBIDContext(context.Background(), "a1"); err != nil || got != "mbid-1" || called != "a1" {
		t.Fatalf("got %q err %v called %q", got, err, called)
	}
	if got, err := SubsonicArtistMBIDContext(context.Background(), "bad"); err == nil || got != "" {
		t.Fatalf("bad = %q %v", got, err)
	}
	called = ""
	if got, err := SubsonicArtistMBIDContext(context.Background(), ""); err != nil || got != "" || called != "" {
		t.Fatalf("empty = %q %v called %q", got, err, called)
	}
}

func TestLBPopularity(t *testing.T) {
	sawBody := map[string]any{}
	sawCT := ""
	fakeMB(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/1/popularity/recording" || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		sawCT = r.Header.Get("Content-Type")
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &sawBody)
		_, _ = w.Write([]byte(`[
			{"recording_mbid":"a","total_listen_count":10,"total_user_count":2},
			{"recording_mbid":"","total_listen_count":5},
			{"recording_mbid":"b","total_listen_count":"7","total_user_count":null}
		]`))
	})
	got, err := LBPopularityContext(context.Background(), []string{"a", "b"})
	if err != nil {
		t.Fatalf("LBPopularity: %v", err)
	}
	if sawCT != "application/json" {
		t.Fatalf("content-type = %q", sawCT)
	}
	ids, _ := sawBody["recording_mbids"].([]any)
	if len(ids) != 2 || ids[0] != "a" || ids[1] != "b" {
		t.Fatalf("payload = %#v", sawBody)
	}
	want := map[string]ListenCount{
		"a": {Playcount: 10, Users: 2, Source: "listenbrainz"},
		"b": {Playcount: 7, Users: 0, Source: "listenbrainz"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got = %#v", got)
	}
	if got, err := LBPopularityContext(context.Background(), nil); err != nil || len(got) != 0 {
		t.Fatalf("empty = %#v, %v", got, err)
	}

	// A failed request reports the provider error instead of an empty success.
	fail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer fail.Close()
	ListenBrainzPopularityURL = fail.URL
	if got, err := LBPopularityContext(context.Background(), []string{"a"}); err == nil || len(got) != 0 {
		t.Fatalf("failure = %#v, %v", got, err)
	}
}

func TestLBArtistTop(t *testing.T) {
	calls := 0
	sawAuth := ""
	fakeMB(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/1/popularity/top-recordings-for-artist/artist-1" || r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		sawAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`[
			{"recording_mbid":"a","total_listen_count":40},
			{"recording_mbid":"b","total_listen_count":120},
			{"recording_mbid":"c","total_listen_count":80}
		]`))
	})
	got, err := LBArtistTopContext(context.Background(), "artist-1", "lb-token")
	if err != nil || got != 120 {
		t.Fatalf("LBArtistTop = %d, %v; want 120", got, err)
	}
	if sawAuth != "Token lb-token" {
		t.Fatalf("Authorization = %q", sawAuth)
	}
	empty, err := LBArtistTopContext(context.Background(), "", "lb-token")
	if err != nil || empty != 0 || calls != 1 {
		t.Fatalf("empty mbid = %d, %v calls=%d", empty, err, calls)
	}
	if got, err := LBArtistTopContext(context.Background(), "artist-1", ""); err == nil || got != 0 {
		t.Fatalf("missing token = %d, %v", got, err)
	}

	// A malformed 200 must be an error, not a cached zero peak.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"error":"bad shape"}`))
	}))
	defer bad.Close()
	ListenBrainzArtistTopURL = bad.URL
	if got, err := LBArtistTopContext(context.Background(), "artist-1", "lb-token"); err == nil || got != 0 {
		t.Fatalf("object payload = %d, %v", got, err)
	}
	badItem := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"recording_mbid":"a"}]`))
	}))
	defer badItem.Close()
	ListenBrainzArtistTopURL = badItem.URL
	if got, err := LBArtistTopContext(context.Background(), "artist-1", "lb-token"); err == nil || got != 0 {
		t.Fatalf("missing count = %d, %v", got, err)
	}

	ListenBrainzArtistTopURL = "http://127.0.0.1:1/unreachable"
	if got, err := LBArtistTopContext(context.Background(), "artist-1", "lb-token"); err == nil || got != 0 {
		t.Fatalf("failure = %d, %v", got, err)
	}
}

func TestLBArtistTotals(t *testing.T) {
	var payload []string
	fakeMB(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/1/popularity/artist" || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req struct {
			MBIDs []string `json:"artist_mbids"`
		}
		_ = json.Unmarshal(body, &req)
		payload = req.MBIDs
		_, _ = w.Write([]byte(`[
			{"artist_mbid":"a","total_listen_count":1000,"total_user_count":10},
			{"artist_mbid":"b","total_listen_count":null,"total_user_count":null}
		]`))
	})
	got, err := LBArtistTotalsContext(context.Background(), []string{"a", "b"})
	if err != nil {
		t.Fatalf("LBArtistTotals: %v", err)
	}
	if len(payload) != 2 || payload[0] != "a" || payload[1] != "b" {
		t.Fatalf("payload = %v", payload)
	}
	if got["a"].Playcount != 1000 || got["b"].Playcount != 0 {
		t.Fatalf("totals = %#v", got)
	}
	if out, err := LBArtistTotalsContext(context.Background(), nil); err != nil || len(out) != 0 {
		t.Fatalf("empty = %#v, %v", out, err)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"error":"bad shape"}`))
	}))
	defer bad.Close()
	ListenBrainzArtistTotalURL = bad.URL
	if got, err := LBArtistTotalsContext(context.Background(), []string{"a"}); err == nil || len(got) != 0 {
		t.Fatalf("bad payload = %#v, %v", got, err)
	}
}

func TestSchemaAndMBIDCache(t *testing.T) {
	isolate(t)
	path := filepath.Join(t.TempDir(), "index.db")
	conn, err := db.OpenDB(path, false, 5)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := EnsureSchema(conn); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := CachedMBID(conn, "Band"); err != nil || ok {
		t.Fatalf("unexpected cached mbid: ok=%v err=%v", ok, err)
	}
	if err := RememberMBIDAt(conn, "Band", "mbid-1", "subsonic", 123); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := CachedMBID(conn, "Band"); err != nil || !ok || got != "mbid-1" {
		t.Fatalf("cached = %q %v %v", got, ok, err)
	}
	if err := RememberMBID(conn, "Band", "mbid-2", "musicbrainz"); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := CachedMBID(conn, "Band"); err != nil || !ok || got != "mbid-2" {
		t.Fatalf("upserted = %q %v %v", got, ok, err)
	}
}
