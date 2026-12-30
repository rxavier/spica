package worker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/enrich"
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/library"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/store"
)

func TestReportProgressLogsError(t *testing.T) {
	conn, err := library.Connect(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	var logs []string
	reporter := newProgressReporter(context.Background(), conn, 1, 2, func(s string) { logs = append(logs, s) })
	reporter.report(1)
	reporter.report(2)
	if len(logs) != 1 || !strings.Contains(logs[0], "progress:") {
		t.Fatalf("progress failure was not logged once: %v", logs)
	}
	// A nil logger must not panic when progress cannot be written.
	newProgressReporter(context.Background(), conn, 1, 2, nil).report(1)
}

func TestRunPopularityProviderErrorFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	oldURL := enrich.ListenBrainzPopularityURL
	oldClient := enrich.HTTPClient
	oldSleep := enrich.Sleep
	enrich.ListenBrainzPopularityURL = srv.URL
	enrich.HTTPClient = &http.Client{}
	enrich.Sleep = func(time.Duration) {}
	defer func() {
		enrich.ListenBrainzPopularityURL = oldURL
		enrich.HTTPClient = oldClient
		enrich.Sleep = oldSleep
		enrich.ResetThrottle()
	}()

	conn, err := library.Connect(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := store.ReplaceTracks(conn, []model.Track{{
		ID: "t1", URI: "http://n/rest/stream?id=t1", Title: "Song", Artist: "Band",
		MbzRecording: "rec-1", FetchedAt: 1,
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.Create(conn, "popularity"); err != nil {
		t.Fatal(err)
	}
	job, err := jobs.Claim(conn)
	if err != nil || job == nil {
		t.Fatalf("claim: %v %v", job, err)
	}
	if _, err := RunPopularity(context.Background(), conn, job.ID, nil); err == nil {
		t.Fatal("provider failure must fail the job instead of reporting success")
	}
}
