package worker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/enrich"
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/library"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/store"
)

func TestRunPopularityStoresTrackFiguresAndArtistPeaks(t *testing.T) {
	var mu sync.Mutex
	seenArtists := []string{}
	subsonicCalls := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1/popularity/recording":
			body, _ := io.ReadAll(r.Body)
			var payload struct {
				MBIDs []string `json:"recording_mbids"`
			}
			_ = json.Unmarshal(body, &payload)
			out := make([]map[string]any, 0, len(payload.MBIDs))
			for i, mbid := range payload.MBIDs {
				out = append(out, map[string]any{
					"recording_mbid": mbid, "total_listen_count": 100 * (i + 1), "total_user_count": 10,
				})
			}
			_ = json.NewEncoder(w).Encode(out)
		case "/1/popularity/top-recordings-for-artist/hits-mbid":
			mu.Lock()
			seenArtists = append(seenArtists, "hits-mbid")
			mu.Unlock()
			_, _ = w.Write([]byte(`[{"recording_mbid":"rec-1","total_listen_count":500000},
				{"recording_mbid":"rec-2","total_listen_count":1000000}]`))
		case "/1/popularity/top-recordings-for-artist/pinned-mbid":
			mu.Lock()
			seenArtists = append(seenArtists, "pinned-mbid")
			mu.Unlock()
			_, _ = w.Write([]byte(`[{"recording_mbid":"rec-3","total_listen_count":400}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	oldRecURL := enrich.ListenBrainzPopularityURL
	oldTopURL := enrich.ListenBrainzArtistTopURL
	oldClient := enrich.HTTPClient
	oldGetArtist := enrich.SubsonicGetArtist
	enrich.ListenBrainzPopularityURL = srv.URL + "/1/popularity/recording"
	enrich.ListenBrainzArtistTopURL = srv.URL + "/1/popularity/top-recordings-for-artist"
	enrich.HTTPClient = &http.Client{Timeout: 5 * time.Second}
	enrich.SubsonicGetArtist = func(ctx context.Context, artistID string) (map[string]any, error) {
		mu.Lock()
		subsonicCalls = append(subsonicCalls, artistID)
		mu.Unlock()
		return map[string]any{"musicBrainzId": "hits-mbid"}, nil
	}
	defer func() {
		enrich.ListenBrainzPopularityURL = oldRecURL
		enrich.ListenBrainzArtistTopURL = oldTopURL
		enrich.HTTPClient = oldClient
		enrich.SubsonicGetArtist = oldGetArtist
	}()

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
	peaks, err := store.ArtistPopularity(conn)
	if err != nil {
		t.Fatal(err)
	}
	if peaks["Hits"] != 1000000 || peaks["Pinned"] != 400 {
		t.Fatalf("peaks = %v", peaks)
	}
	if missing, err := MissingPopularity(conn); err != nil || missing != 0 {
		t.Fatalf("missing after run = %d, %v", missing, err)
	}
}

func TestRunPopularityMissingMBIDStoresCheckedMiss(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"recording_mbid":"rec-1","total_listen_count":100}]`))
	}))
	defer srv.Close()
	oldRecURL := enrich.ListenBrainzPopularityURL
	oldTopURL := enrich.ListenBrainzArtistTopURL
	oldClient := enrich.HTTPClient
	oldGetArtist := enrich.SubsonicGetArtist
	enrich.ListenBrainzPopularityURL = srv.URL + "/recording"
	enrich.ListenBrainzArtistTopURL = srv.URL + "/top"
	enrich.HTTPClient = &http.Client{Timeout: 5 * time.Second}
	// A missing MBID with no Subsonic answer is a checked miss, not a repeat job.
	enrich.SubsonicGetArtist = func(ctx context.Context, artistID string) (map[string]any, error) {
		return map[string]any{}, nil
	}
	defer func() {
		enrich.ListenBrainzPopularityURL = oldRecURL
		enrich.ListenBrainzArtistTopURL = oldTopURL
		enrich.HTTPClient = oldClient
		enrich.SubsonicGetArtist = oldGetArtist
	}()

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
	peaks, err := store.ArtistPopularity(conn)
	if err != nil {
		t.Fatal(err)
	}
	if peak, ok := peaks["Band"]; !ok || peak != 0 {
		t.Fatalf("stored miss = %v", peaks)
	}
	if missing, err := MissingPopularity(conn); err != nil || missing != 0 {
		t.Fatalf("missing after checked miss = %d, %v", missing, err)
	}

	// Learning an MBID later invalidates the miss; the next pass fetches the peak.
	if err := store.RememberMBID(conn, "Band", "band-mbid", "subsonic", 2); err != nil {
		t.Fatal(err)
	}
	need, err := store.ArtistsMissingPopularity(conn)
	if err != nil || len(need) != 1 || need[0].MBID != "band-mbid" {
		t.Fatalf("missing after new mbid = %+v, %v", need, err)
	}
	if _, err := RunPopularity(context.Background(), conn, job.ID, nil); err != nil {
		t.Fatalf("RunPopularity retry: %v", err)
	}
	peaks, err = store.ArtistPopularity(conn)
	if err != nil {
		t.Fatal(err)
	}
	if peak, ok := peaks["Band"]; !ok || peak != 100 {
		t.Fatalf("peak after new mbid = %v", peaks)
	}
}
