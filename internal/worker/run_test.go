package worker

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/library"
	"github.com/rxavier/spica/internal/store"
)

func TestFollowupsQueueOnlyOnGrowthAndRetry(t *testing.T) {
	dir := t.TempDir()
	conn, err := library.Connect(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	calls := 0
	counter := func(*sql.DB) (int, error) {
		calls++
		if calls == 2 {
			return 2, nil
		}
		return 1, nil
	}
	oldFollow := Followups
	Followups = []followup{{kind: "years", counter: counter, label: "years"}}
	defer func() { Followups = oldFollow }()
	oldAnalysisFlag := config.Analysis
	config.Analysis = false
	defer func() { config.Analysis = oldAnalysisFlag }()
	seen := map[string]int{}
	if !QueueFollowups(conn, seen) {
		t.Fatal("initial backlog should queue")
	}
	if pending, _ := store.PendingJob(conn, "years"); pending == nil {
		t.Fatal("years job not queued")
	}
	// Finish the queued job; unchanged backlog must not requeue.
	job, _ := jobs.Claim(conn, "test")
	_ = jobs.Finish(conn, job.ID, "test", nil)
	calls = 0
	if QueueFollowups(conn, seen) {
		t.Fatal("unchanged backlog must not requeue")
	}
	calls = 1
	if !QueueFollowups(conn, seen) {
		t.Fatal("grown backlog should queue")
	}
}

func TestQueueFollowupsHonorsPopularityRefreshRequest(t *testing.T) {
	conn, err := library.Connect(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	oldFollow := Followups
	Followups = nil
	defer func() { Followups = oldFollow }()
	oldAnalysisFlag := config.Analysis
	config.Analysis = false
	defer func() { config.Analysis = oldAnalysisFlag }()
	if err := store.SetMeta(conn, store.PopularityRefreshMeta, "1"); err != nil {
		t.Fatal(err)
	}
	if !QueueFollowups(conn, map[string]int{}) {
		t.Fatal("refresh request did not queue a popularity job")
	}
	if pending, _ := store.PendingJob(conn, "popularity"); pending == nil {
		t.Fatal("popularity job not queued")
	}
	if QueueFollowups(conn, map[string]int{}) {
		t.Fatal("pending popularity job should prevent a duplicate queue")
	}
}
