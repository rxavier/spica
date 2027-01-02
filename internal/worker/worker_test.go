package worker

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/enrich"
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/years"
)

func TestEveryJobKindHasAHandler(t *testing.T) {
	if len(Handlers) != len(jobs.Kinds) {
		t.Fatalf("handlers %d kinds %d", len(Handlers), len(jobs.Kinds))
	}
	for _, kind := range jobs.Kinds {
		if Handlers[kind] == nil {
			t.Fatalf("job kind %s has no handler", kind)
		}
		if jobs.KindLabels[kind] == "" {
			t.Fatalf("job kind %s has no label", kind)
		}
	}
	for _, f := range Followups {
		if Handlers[f.kind] == nil {
			t.Fatalf("followup kind %s has no handler", f.kind)
		}
	}
}

func TestMainContextFailsWhenStateNotWritable(t *testing.T) {
	oldState, oldConfig := config.StateDir, config.ConfigDir
	t.Cleanup(func() { config.StateDir, config.ConfigDir = oldState, oldConfig })
	if os.Geteuid() == 0 {
		config.StateDir = "/proc/spica-worker-test"
		config.ConfigDir = t.TempDir()
	} else {
		dir := t.TempDir()
		config.StateDir = dir
		config.ConfigDir = filepath.Join(dir, "config")
		art := filepath.Join(dir, "art")
		if err := os.MkdirAll(art, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(art, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(art, 0o755) })
	}
	if code := MainContext(context.Background()); code != 1 {
		t.Fatalf("MainContext with unwritable state = %d, want 1", code)
	}
}

func TestRunTaskRecoversPanic(t *testing.T) {
	err := runTask(func() error { panic("boom") })
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("panic not converted: %v", err)
	}
}

func TestCancelledJobsReturnContextError(t *testing.T) {
	oldAnalysis := config.Analysis
	config.Analysis = true
	defer func() { config.Analysis = oldAnalysis }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	handlers := map[string]Handler{
		"reembed":     RunReembed,
		"retag":       RunRetag,
		"popularity":  RunPopularity,
		"years":       RunYears,
		"musicbrainz": RunMusicbrainz,
	}
	for name, handler := range handlers {
		var conn *sql.DB
		if _, err := handler(ctx, conn, 1, nil); !errors.Is(err, context.Canceled) {
			t.Errorf("%s err = %v, want context.Canceled", name, err)
		}
	}
}

func TestYearForUnitRespectsContext(t *testing.T) {
	oldGet := enrich.MBGet
	enrich.MBGet = func(string) (any, error) {
		t.Fatal("unexpected provider call for cancelled context")
		return nil, nil
	}
	t.Cleanup(func() {
		enrich.MBGet = oldGet
		enrich.ResetThrottle()
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	units := []years.Unit{
		{Kind: "release", MBID: "rel-1"},
		{Kind: "release", Artist: "Band", Album: "Record"},
		{Kind: "recording", MBID: "rec-1"},
		{Kind: "recording", Artist: "Band", Title: "Song"},
	}
	for _, unit := range units {
		if _, _, err := yearForUnit(ctx, unit); !errors.Is(err, context.Canceled) {
			t.Errorf("yearForUnit(%+v) err = %v, want context.Canceled", unit, err)
		}
	}
}
