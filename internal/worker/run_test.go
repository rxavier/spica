package worker

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/navidrome"
	"github.com/rxavier/spica/internal/store"
)

func TestFollowupsQueueOnlyOnGrowthAndRetry(t *testing.T) {
	dir := t.TempDir()
	conn, err := navidrome.Connect(filepath.Join(dir, "index.db"))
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
	job, _ := jobs.Claim(conn)
	_ = jobs.Finish(conn, job.ID, nil)
	calls = 0
	if QueueFollowups(conn, seen) {
		t.Fatal("unchanged backlog must not requeue")
	}
	calls = 1
	if !QueueFollowups(conn, seen) {
		t.Fatal("grown backlog should queue")
	}
}
