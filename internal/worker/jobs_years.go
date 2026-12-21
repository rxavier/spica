package worker

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/enrich"
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/years"
)

func MissingYears(conn *sql.DB) (int, error) {
	return years.CountUnits(conn)
}

func yearForUnit(ctx context.Context, u years.Unit) (string, int, error) {
	switch u.Kind {
	case "release":
		if u.MBID != "" {
			return enrich.MBReleaseYearContext(ctx, u.MBID)
		}
		return enrich.MBSearchReleaseYearContext(ctx, u.Artist, u.Album)
	case "recording":
		if u.MBID != "" {
			year, err := enrich.MBRecordingYearContext(ctx, u.MBID)
			if err != nil {
				return "", 0, err
			}
			return u.MBID, year, nil
		}
		return enrich.MBSearchRecordingYearContext(ctx, u.Artist, u.Title)
	}
	return "", 0, nil
}

func RunYears(ctx context.Context, conn *sql.DB, jobID int64, log func(string)) (map[string]any, error) {
	if log == nil {
		log = func(string) {}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	todo, err := years.Units(conn)
	if err != nil {
		return nil, err
	}
	total := len(todo)
	batchSize := config.YearsSlice
	if batchSize < 1 {
		batchSize = 1
	}
	batch := todo
	if len(batch) > batchSize {
		batch = batch[:batchSize]
	}
	progressWarned := false
	progress := func(done int) {
		if err := jobs.Progress(conn, jobID, done, len(batch)); err != nil && !progressWarned {
			progressWarned = true
			log("years: progress: " + err.Error())
		}
	}
	progress(0)
	if total == 0 {
		return map[string]any{"units": 0, "filled": 0, "tracks": 0, "remaining": 0,
			"note": "every year is checked"}, nil
	}
	filledUnits, filledTracks, failures, requests, streak := 0, 0, 0, 0, 0
	aborted := false
	for i, unit := range batch {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if unit.Kind != "track" {
			requests++
		}
		mbid, year, err := yearForUnit(ctx, unit)
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		// A provider error means the question could not be asked; it is retried
		// by the next slice rather than cached as a miss.
		answer := err == nil
		if !answer {
			failures++
			streak++
		} else {
			streak = 0
			now := time.Now().Unix()
			if err := store.WithTx(conn, func(tx *sql.Tx) error {
				if err := store.RememberYearTx(tx, unit.Key, mbid, year, now); err != nil {
					return err
				}
				if year != 0 && unit.Kind != "track" {
					if _, err := store.SetMBZYearsTx(tx, unit.TrackIDs, year); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return nil, err
			}
			if year != 0 {
				filledUnits++
				filledTracks += len(unit.TrackIDs)
			}
		}
		progress(i + 1)
		if (i+1)%20 == 0 || i+1 == len(batch) {
			log(fmt.Sprintf("years %d/%d units (%d tracks, %d found)", i+1, len(batch), filledTracks, filledUnits))
		}
		if streak >= 5 || (requests >= 10 && failures*2 > requests) {
			aborted = true
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if aborted {
		return nil, fmt.Errorf("musicbrainz unavailable: %d of %d release year lookup(s) failed", failures, requests)
	}
	if filledTracks > 0 && config.Analysis {
		if _, err := jobs.Create(conn, "reembed"); err != nil {
			return nil, err
		}
	}
	remaining, err := years.Units(conn)
	if err != nil {
		return nil, err
	}
	return map[string]any{"units": len(batch), "filled": filledUnits, "tracks": filledTracks,
		"failed": failures, "remaining": len(remaining)}, nil
}
