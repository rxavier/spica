package jobs

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/rxavier/spica/internal/db"
	"github.com/rxavier/spica/internal/store"
)

func TestJobNotesMatchPythonFormatting(t *testing.T) {
	cases := []struct {
		result  string
		message string
		want    string
	}{
		{`{"tracks":5489,"pools":{},"pruned":0,"changed":false,"failed":0}`, "", "5,489 tracks"},
		{`{"artists":200,"found":31,"releases":0,"release_found":0,"tracks_from_release":0,"inferred":0,"failed":0,"remaining":4800}`, "",
			"200 artists · 31 with genres · 4,800 remaining"},
		{`{"artists":0,"found":0,"releases":200,"release_found":40,"tracks_from_release":600,"inferred":0,"failed":0,"remaining":1200}`, "",
			"200 releases · 40 releases found · 600 tracks from release · 1,200 remaining"},
		{"", "boom", "boom"},
		{"", "", "3 of 10"},
	}
	for _, tc := range cases {
		row := store.Job{Result: tc.result, Message: tc.message, Done: 3, Total: 10}
		if got := note(row); got != tc.want {
			t.Errorf("note(%q,%q)=%q want %q", tc.result, tc.message, got, tc.want)
		}
	}
}

func TestKindRegistryConsistent(t *testing.T) {
	for _, k := range Kinds {
		if KindLabels[k] == "" {
			t.Fatalf("kind %s has no label", k)
		}
	}
	for k := range Sliced {
		if _, ok := KindLabels[k]; !ok {
			t.Fatalf("sliced kind %s not registered", k)
		}
	}
	if _, err := Create(nil, "bogus"); err == nil {
		t.Fatal("unknown kind must be rejected")
	}
}

func TestCreateIsAtomicAcrossConnections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	conn1, err := db.OpenDB(path, false, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer conn1.Close()
	conn2, err := db.OpenDB(path, false, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	if err := store.EnsureJobSchema(conn1); err != nil {
		t.Fatal(err)
	}
	const workers = 24
	start := make(chan struct{})
	ids := make(chan int64, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			conn := conn1
			if i%2 == 1 {
				conn = conn2
			}
			id, err := Create(conn, "analysis")
			if err != nil {
				errs <- err
				return
			}
			ids <- id
		}(i)
	}
	close(start)
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Fatalf("Create: %v", err)
	}
	var want int64
	for id := range ids {
		if want == 0 {
			want = id
		} else if id != want {
			t.Fatalf("Create returned ids %d and %d", want, id)
		}
	}
	if want == 0 {
		t.Fatal("no job id returned")
	}
	var pending int
	if err := conn1.QueryRow(
		"SELECT COUNT(*) FROM jobs WHERE kind = 'analysis' AND status IN ('queued','running')",
	).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 1 {
		t.Fatalf("pending jobs = %d, want 1", pending)
	}
	if _, err := conn1.Exec("UPDATE jobs SET status = 'done' WHERE id = ?", want); err != nil {
		t.Fatal(err)
	}
	next, err := Create(conn2, "analysis")
	if err != nil || next == want {
		t.Fatalf("Create after finish = %d, %v; want a new id", next, err)
	}
}

func TestEnsureSchemaCollapsesDuplicatePendingJobs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	conn, err := db.OpenDB(path, false, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec(`CREATE TABLE jobs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		kind TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'queued',
		total INTEGER NOT NULL DEFAULT 0,
		done INTEGER NOT NULL DEFAULT 0,
		message TEXT NOT NULL DEFAULT '',
		result TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		started_at INTEGER,
		finished_at INTEGER
	)`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`INSERT INTO jobs (kind, status, created_at) VALUES
		('years', 'queued', 1), ('years', 'running', 2), ('years', 'done', 3),
		('analysis', 'queued', 4), ('analysis', 'queued', 5)`); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureJobSchema(conn); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"years", "analysis"} {
		var pending int
		if err := conn.QueryRow(
			"SELECT COUNT(*) FROM jobs WHERE kind = ? AND status IN ('queued','running')", kind,
		).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		if pending != 1 {
			t.Fatalf("%s pending jobs = %d, want 1", kind, pending)
		}
	}
	var kept int64
	if err := conn.QueryRow(
		"SELECT id FROM jobs WHERE kind = 'years' AND status IN ('queued','running')",
	).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept != 1 {
		t.Fatalf("kept job id = %d, want oldest id 1", kept)
	}
}
