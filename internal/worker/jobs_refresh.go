package worker

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/library"
	"github.com/rxavier/spica/internal/pool"
)

// Handler runs one job kind.
type Handler func(ctx context.Context, conn *sql.DB, jobID int64, log func(string)) (map[string]any, error)

func RunRefresh(ctx context.Context, conn *sql.DB, jobID int64, log func(string)) (map[string]any, error) {
	if log == nil {
		log = func(string) {}
	}
	reporter := newProgressReporter(ctx, conn, jobID, 2, log)
	reporter.report(0)
	log("refresh: indexing the library")
	indexed, err := library.RebuildIndex(ctx, conn, log, true)
	if err != nil {
		return nil, err
	}
	reporter.report(1)
	safe := indexed.Changed && indexed.Failed == 0
	rollback := func(err error) (map[string]any, error) {
		if safe {
			if rerr := library.RollbackIndexMeta(conn, indexed); rerr != nil {
				return nil, fmt.Errorf("%w (rollback index metadata: %v)", err, rerr)
			}
		}
		return nil, err
	}
	pruned := 0
	if indexed.Failed != 0 {
		log("refresh: " + strconv.Itoa(indexed.Failed) + " album(s) failed; keeping the analysis store and rotations")
	} else if !indexed.Changed {
		log("refresh: library unchanged — keeping the analysis store and rotations")
	} else {
		pruned, err = features.PruneLibrary(conn, func(s string) { log(s) })
		if err != nil {
			return rollback(err)
		}
	}
	if pruned != 0 {
		log("refresh: pruned " + strconv.Itoa(pruned) + " analysis row(s) for tracks that left")
	}
	if safe {
		log("refresh: " + strconv.Itoa(indexed.Tracks) + " tracks indexed, rewriting pools")
	} else {
		log("refresh: " + strconv.Itoa(indexed.Tracks) + " tracks indexed")
	}
	stations, err := config.LoadStations("")
	if err != nil {
		return rollback(err)
	}
	counts := map[string]int{}
	if safe {
		counts, err = pool.WritePools(conn, stations, log)
		if err != nil {
			return rollback(err)
		}
	}
	reporter.report(2)
	return map[string]any{
		"tracks": indexed.Tracks, "pools": counts, "pruned": pruned,
		"changed": indexed.Changed, "failed": indexed.Failed,
	}, nil
}
