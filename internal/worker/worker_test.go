package worker

import (
	"strings"
	"testing"

	"github.com/rxavier/spica/internal/jobs"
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

func TestRunTaskRecoversPanic(t *testing.T) {
	err := runTask(func() error { panic("boom") })
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("panic not converted: %v", err)
	}
}
