package worker

import (
	"context"
	"database/sql"
	"time"

	"github.com/rxavier/spica/internal/enrich"
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/store"
)

func MissingPopularity(conn *sql.DB) (int, error) {
	return store.MissingPopularity(conn)
}

func RunPopularity(ctx context.Context, conn *sql.DB, jobID int64, log func(string)) (map[string]any, error) {
	_ = ctx
	if log == nil {
		log = func(string) {}
	}
	todo, err := store.TracksMissingPopularity(conn)
	if err != nil {
		return nil, err
	}
	total := len(todo)
	_ = jobs.Progress(conn, jobID, 0, total)
	if total == 0 {
		return map[string]any{"tracks": 0, "note": "every track with an id has a popularity figure"}, nil
	}
	stored := 0
	for i := 0; i < len(todo); i += 100 {
		end := i + 100
		if end > len(todo) {
			end = len(todo)
		}
		batch := todo[i:end]
		mbids := make([]string, len(batch))
		for j, r := range batch {
			mbids[j] = r.MbzRecording
		}
		found := enrich.LBPopularity(mbids)
		now := time.Now().Unix()
		rows := make([]store.PopularityEntry, 0, len(batch))
		for _, r := range batch {
			if row, ok := found[r.MbzRecording]; ok {
				rows = append(rows, store.PopularityEntry{
					TrackID: r.ID, Playcount: row.Playcount, Users: row.Users,
					Source: "listenbrainz", FetchedAt: now,
				})
			}
		}
		if len(rows) > 0 {
			if err := store.ReplacePopularity(conn, rows); err != nil {
				return nil, err
			}
			stored += len(rows)
		}
		done := i + 100
		if done > total {
			done = total
		}
		_ = jobs.Progress(conn, jobID, done, total)
		log("popularity: " + itoa(done) + "/" + itoa(total) + " (" + itoa(stored) + " stored)")
	}
	return map[string]any{"tracks": total, "stored": stored}, nil
}
