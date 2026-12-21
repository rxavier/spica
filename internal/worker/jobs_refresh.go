package worker

import (
	"context"
	"database/sql"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/navidrome"
	"github.com/rxavier/spica/internal/pool"
)

// Handler runs one job kind.
type Handler func(ctx context.Context, conn *sql.DB, jobID int64, log func(string)) (map[string]any, error)

func RunRefresh(ctx context.Context, conn *sql.DB, jobID int64, log func(string)) (map[string]any, error) {
	if log == nil {
		log = func(string) {}
	}
	_ = jobs.Progress(conn, jobID, 0, 2)
	log("refresh: indexing the library")
	indexed, err := navidrome.RebuildIndex(ctx, conn, log, true)
	if err != nil {
		return nil, err
	}
	_ = jobs.Progress(conn, jobID, 1, 2)
	safe := indexed.Changed && indexed.Failed == 0
	pruned := 0
	if indexed.Failed != 0 {
		log("refresh: " + itoa(indexed.Failed) + " album(s) failed; keeping the analysis store and rotations")
	} else if !indexed.Changed {
		log("refresh: library unchanged — keeping the analysis store and rotations")
	} else {
		pruned, err = features.PruneLibrary(conn, func(s string) { log(s) })
		if err != nil {
			return nil, err
		}
	}
	if pruned != 0 {
		log("refresh: pruned " + itoa(pruned) + " analysis row(s) for tracks that left")
	}
	if safe {
		log("refresh: " + itoa(indexed.Tracks) + " tracks indexed, rewriting pools")
	} else {
		log("refresh: " + itoa(indexed.Tracks) + " tracks indexed")
	}
	stations, err := config.LoadStations("")
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	if safe {
		counts, err = pool.WritePools(conn, stations, log)
		if err != nil {
			return nil, err
		}
	}
	_ = jobs.Progress(conn, jobID, 2, 2)
	pools := map[string]int{}
	for k, v := range counts {
		pools[k] = v
	}
	return map[string]any{
		"tracks": indexed.Tracks, "pools": pools, "pruned": pruned,
		"changed": indexed.Changed, "failed": indexed.Failed,
	}, nil
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
