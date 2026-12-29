package worker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/enrich"
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/library"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/settings"
	"github.com/rxavier/spica/internal/store"
)

func isolatePopularitySettings(t *testing.T) {
	t.Helper()
	oldState := config.StateDir
	config.StateDir = t.TempDir()
	settings.ResetCache()
	t.Cleanup(func() {
		config.StateDir = oldState
		settings.ResetCache()
	})
}

func isolatePopularityProviders(t *testing.T, srvURL string) func() {
	t.Helper()
	oldRecURL := enrich.ListenBrainzPopularityURL
	oldTopURL := enrich.ListenBrainzArtistTopURL
	oldTotalURL := enrich.ListenBrainzArtistTotalURL
	oldClient := enrich.HTTPClient
	oldSleep := enrich.Sleep
	oldGetArtist := enrich.SubsonicGetArtist
	enrich.ListenBrainzPopularityURL = srvURL + "/1/popularity/recording"
	enrich.ListenBrainzArtistTopURL = srvURL + "/1/popularity/top-recordings-for-artist"
	enrich.ListenBrainzArtistTotalURL = srvURL + "/1/popularity/artist"
	enrich.HTTPClient = &http.Client{Timeout: 5 * time.Second}
	enrich.Sleep = func(time.Duration) {}
	enrich.ResetThrottle()
	return func() {
		enrich.ListenBrainzPopularityURL = oldRecURL
		enrich.ListenBrainzArtistTopURL = oldTopURL
		enrich.ListenBrainzArtistTotalURL = oldTotalURL
		enrich.HTTPClient = oldClient
		enrich.Sleep = oldSleep
		enrich.SubsonicGetArtist = oldGetArtist
		enrich.ResetThrottle()
	}
}

func recordingResponse(mbids []string) []map[string]any {
	out := make([]map[string]any, 0, len(mbids))
	for i, mbid := range mbids {
		out = append(out, map[string]any{
			"recording_mbid": mbid, "total_listen_count": 100 * (i + 1), "total_user_count": 10,
		})
	}
	return out
}

func TestRunPopularityStoresTrackFiguresAndArtistPeaks(t *testing.T) {
	isolatePopularitySettings(t)
	if _, err := settings.SetListenBrainzToken("lb-token"); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	seenArtists := []string{}
	seenAuth := map[string]string{}
	subsonicCalls := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1/popularity/recording":
			body, _ := io.ReadAll(r.Body)
			var payload struct {
				MBIDs []string `json:"recording_mbids"`
			}
			_ = json.Unmarshal(body, &payload)
			_ = json.NewEncoder(w).Encode(recordingResponse(payload.MBIDs))
		case "/1/popularity/top-recordings-for-artist/hits-mbid":
			mu.Lock()
			seenArtists = append(seenArtists, "hits-mbid")
			seenAuth["hits-mbid"] = r.Header.Get("Authorization")
			mu.Unlock()
			_, _ = w.Write([]byte(`[{"recording_mbid":"rec-1","total_listen_count":500000},
				{"recording_mbid":"rec-2","total_listen_count":1000000}]`))
		case "/1/popularity/top-recordings-for-artist/pinned-mbid":
			mu.Lock()
			seenArtists = append(seenArtists, "pinned-mbid")
			seenAuth["pinned-mbid"] = r.Header.Get("Authorization")
			mu.Unlock()
			_, _ = w.Write([]byte(`[{"recording_mbid":"rec-3","total_listen_count":400}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	defer isolatePopularityProviders(t, srv.URL)()
	enrich.SubsonicGetArtist = func(ctx context.Context, artistID string) (map[string]any, error) {
		mu.Lock()
		subsonicCalls = append(subsonicCalls, artistID)
		mu.Unlock()
		return map[string]any{"musicBrainzId": "hits-mbid"}, nil
	}

	conn, err := library.Connect(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "t1", URI: "http://n/stream?id=t1", Title: "Hit", Artist: "Hits",
			AlbumArtist: "Hits", AlbumArtistID: "artist-hits", MbzRecording: "rec-1"},
		{ID: "t2", URI: "http://n/stream?id=t2", Title: "Deep cut", Artist: "Hits",
			AlbumArtist: "Hits", AlbumArtistID: "artist-hits", MbzRecording: "rec-2"},
		{ID: "t3", URI: "http://n/stream?id=t3", Title: "Other", Artist: "Pinned",
			AlbumArtist: "Pinned", MbzRecording: "rec-3"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.RememberMBID(conn, "Pinned", "pinned-mbid", "test", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.Create(conn, "popularity"); err != nil {
		t.Fatal(err)
	}
	job, err := jobs.Claim(conn)
	if err != nil || job == nil {
		t.Fatalf("claim: %v %v", job, err)
	}
	if _, err := RunPopularity(context.Background(), conn, job.ID, nil); err != nil {
		t.Fatalf("RunPopularity: %v", err)
	}
	if len(subsonicCalls) != 1 || subsonicCalls[0] != "artist-hits" {
		t.Fatalf("subsonic calls = %v", subsonicCalls)
	}
	if len(seenArtists) != 2 {
		t.Fatalf("artist top calls = %v", seenArtists)
	}
	for mbid, auth := range seenAuth {
		if auth != "Token lb-token" {
			t.Fatalf("%s auth = %q", mbid, auth)
		}
	}
	peaks, err := store.ArtistPopularity(conn, store.ArtistDenominatorPeak)
	if err != nil {
		t.Fatal(err)
	}
	if peaks["Hits"].Playcount != 1000000 || peaks["Hits"].Denominator != store.ArtistDenominatorPeak ||
		peaks["Pinned"].Playcount != 400 || peaks["Pinned"].Denominator != store.ArtistDenominatorPeak {
		t.Fatalf("peaks = %v", peaks)
	}
	if missing, err := MissingPopularity(conn); err != nil || missing != 0 {
		t.Fatalf("missing after run = %d, %v", missing, err)
	}
}

func TestRunPopularityUsesArtistTotalsWithoutTokenThenUpgradesToPeaks(t *testing.T) {
	isolatePopularitySettings(t)
	var mu sync.Mutex
	totalCalls := 0
	topCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1/popularity/recording":
			body, _ := io.ReadAll(r.Body)
			var payload struct {
				MBIDs []string `json:"recording_mbids"`
			}
			_ = json.Unmarshal(body, &payload)
			_ = json.NewEncoder(w).Encode(recordingResponse(payload.MBIDs))
		case "/1/popularity/artist":
			body, _ := io.ReadAll(r.Body)
			var payload struct {
				MBIDs []string `json:"artist_mbids"`
			}
			_ = json.Unmarshal(body, &payload)
			if len(payload.MBIDs) != 2 || !strings.Contains(strings.Join(payload.MBIDs, ","), "hits-mbid") {
				t.Errorf("artist total payload = %v", payload.MBIDs)
			}
			mu.Lock()
			totalCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`[
				{"artist_mbid":"hits-mbid","total_listen_count":5000000,"total_user_count":100},
				{"artist_mbid":"pinned-mbid","total_listen_count":1000,"total_user_count":5}
			]`))
		case "/1/popularity/top-recordings-for-artist/hits-mbid":
			mu.Lock()
			topCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`[{"recording_mbid":"rec-1","total_listen_count":900000}]`))
		case "/1/popularity/top-recordings-for-artist/pinned-mbid":
			mu.Lock()
			topCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`[{"recording_mbid":"rec-3","total_listen_count":250}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	defer isolatePopularityProviders(t, srv.URL)()
	enrich.SubsonicGetArtist = func(ctx context.Context, artistID string) (map[string]any, error) {
		return map[string]any{"musicBrainzId": "hits-mbid"}, nil
	}

	conn, err := library.Connect(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "t1", URI: "http://n/stream?id=t1", Title: "Hit", Artist: "Hits",
			AlbumArtist: "Hits", AlbumArtistID: "artist-hits", MbzRecording: "rec-1"},
		{ID: "t2", URI: "http://n/stream?id=t2", Title: "Other", Artist: "Pinned",
			AlbumArtist: "Pinned", MbzRecording: "rec-2"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.RememberMBID(conn, "Pinned", "pinned-mbid", "test", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.Create(conn, "popularity"); err != nil {
		t.Fatal(err)
	}
	job, err := jobs.Claim(conn)
	if err != nil || job == nil {
		t.Fatalf("claim: %v %v", job, err)
	}
	if _, err := RunPopularity(context.Background(), conn, job.ID, nil); err != nil {
		t.Fatalf("RunPopularity totals: %v", err)
	}
	if totalCalls != 1 || topCalls != 0 {
		t.Fatalf("calls total=%d top=%d", totalCalls, topCalls)
	}
	denoms, err := store.ArtistPopularity(conn, store.ArtistDenominatorTotal)
	if err != nil {
		t.Fatal(err)
	}
	if denoms["Hits"].Playcount != 5000000 || denoms["Hits"].Denominator != store.ArtistDenominatorTotal ||
		denoms["Pinned"].Playcount != 1000 || denoms["Pinned"].Denominator != store.ArtistDenominatorTotal {
		t.Fatalf("totals = %v", denoms)
	}

	// Adding a token drops totals and the next pass stores peaks instead.
	if _, err := settings.SetListenBrainzToken("lb-token"); err != nil {
		t.Fatal(err)
	}
	if err := store.ResetArtistPopularity(conn, store.ArtistDenominatorPeak); err != nil {
		t.Fatal(err)
	}
	if _, err := RunPopularity(context.Background(), conn, job.ID, nil); err != nil {
		t.Fatalf("RunPopularity peaks: %v", err)
	}
	if topCalls != 2 {
		t.Fatalf("top calls after token = %d", topCalls)
	}
	denoms, err = store.ArtistPopularity(conn, store.ArtistDenominatorPeak)
	if err != nil {
		t.Fatal(err)
	}
	if denoms["Hits"].Playcount != 900000 || denoms["Hits"].Denominator != store.ArtistDenominatorPeak ||
		denoms["Pinned"].Playcount != 250 || denoms["Pinned"].Denominator != store.ArtistDenominatorPeak {
		t.Fatalf("peaks after token = %v", denoms)
	}
}

func TestRunPopularityTotalsOmittedMBIDStoresCheckedMiss(t *testing.T) {
	isolatePopularitySettings(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1/popularity/recording":
			_, _ = w.Write([]byte(`[{"recording_mbid":"rec-1","total_listen_count":100}]`))
		case "/1/popularity/artist":
			_, _ = w.Write([]byte(`[]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	defer isolatePopularityProviders(t, srv.URL)()

	conn, err := library.Connect(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "t1", URI: "http://n/stream?id=t1", Title: "Song", Artist: "Ghost",
			AlbumArtist: "Ghost", MbzRecording: "rec-1"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.RememberMBID(conn, "Ghost", "ghost-mbid", "test", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.Create(conn, "popularity"); err != nil {
		t.Fatal(err)
	}
	job, err := jobs.Claim(conn)
	if err != nil || job == nil {
		t.Fatalf("claim: %v %v", job, err)
	}
	if _, err := RunPopularity(context.Background(), conn, job.ID, nil); err != nil {
		t.Fatalf("RunPopularity: %v", err)
	}
	denoms, err := store.ArtistPopularity(conn, store.ArtistDenominatorTotal)
	if err != nil {
		t.Fatal(err)
	}
	if entry, ok := denoms["Ghost"]; !ok || entry.Playcount != 0 {
		t.Fatalf("omitted MBID miss = %v", denoms)
	}
	if missing, err := MissingPopularity(conn); err != nil || missing != 0 {
		t.Fatalf("missing after omitted MBID = %d, %v", missing, err)
	}
}

func TestRunPopularityMissingMBIDStoresCheckedMiss(t *testing.T) {
	isolatePopularitySettings(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1/popularity/recording":
			_, _ = w.Write([]byte(`[{"recording_mbid":"rec-1","total_listen_count":100}]`))
		case "/1/popularity/artist":
			_, _ = w.Write([]byte(`[{"artist_mbid":"band-mbid","total_listen_count":1000,"total_user_count":5}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	defer isolatePopularityProviders(t, srv.URL)()
	// A missing MBID with no Subsonic answer is a checked miss, not a repeat job.
	enrich.SubsonicGetArtist = func(ctx context.Context, artistID string) (map[string]any, error) {
		return map[string]any{}, nil
	}

	conn, err := library.Connect(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "t1", URI: "http://n/stream?id=t1", Title: "Song", Artist: "Band",
			AlbumArtist: "Band", AlbumArtistID: "artist-band", MbzRecording: "rec-1"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.Create(conn, "popularity"); err != nil {
		t.Fatal(err)
	}
	job, err := jobs.Claim(conn)
	if err != nil || job == nil {
		t.Fatalf("claim: %v %v", job, err)
	}
	if _, err := RunPopularity(context.Background(), conn, job.ID, nil); err != nil {
		t.Fatalf("RunPopularity: %v", err)
	}
	denoms, err := store.ArtistPopularity(conn, store.ArtistDenominatorTotal)
	if err != nil {
		t.Fatal(err)
	}
	if entry, ok := denoms["Band"]; !ok || entry.Playcount != 0 || entry.Denominator != store.ArtistDenominatorTotal {
		t.Fatalf("stored miss = %v", denoms)
	}
	if missing, err := MissingPopularity(conn); err != nil || missing != 0 {
		t.Fatalf("missing after checked miss = %d, %v", missing, err)
	}

	// Learning an MBID later invalidates the miss; the next pass fetches the total.
	if err := store.RememberMBID(conn, "Band", "band-mbid", "subsonic", 2); err != nil {
		t.Fatal(err)
	}
	need, err := store.ArtistsMissingPopularity(conn, store.ArtistDenominatorTotal)
	if err != nil || len(need) != 1 || need[0].MBID != "band-mbid" {
		t.Fatalf("missing after new mbid = %+v, %v", need, err)
	}
	if _, err := RunPopularity(context.Background(), conn, job.ID, nil); err != nil {
		t.Fatalf("RunPopularity retry: %v", err)
	}
	denoms, err = store.ArtistPopularity(conn, store.ArtistDenominatorTotal)
	if err != nil {
		t.Fatal(err)
	}
	if entry, ok := denoms["Band"]; !ok || entry.Playcount != 1000 || entry.Denominator != store.ArtistDenominatorTotal {
		t.Fatalf("total after new mbid = %v", denoms)
	}
}
