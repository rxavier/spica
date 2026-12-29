package worker

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"time"

	"github.com/rxavier/spica/internal/enrich"
	"github.com/rxavier/spica/internal/store"
)

const (
	popularityArtistBatch = 50
	popularityFailStreak  = 5
)

func MissingPopularity(conn *sql.DB) (int, error) {
	return store.MissingPopularity(conn)
}

func RunPopularity(ctx context.Context, conn *sql.DB, jobID int64, log func(string)) (map[string]any, error) {
	if log == nil {
		log = func(string) {}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	todo, err := store.TracksMissingPopularity(conn)
	if err != nil {
		return nil, err
	}
	total := len(todo)
	reporter := newProgressReporter(conn, jobID, total, log)
	reporter.report(0)
	stored := 0
	for i := 0; i < len(todo); i += 100 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := i + 100
		if end > total {
			end = total
		}
		batch := todo[i:end]
		mbids := make([]string, len(batch))
		for j, r := range batch {
			mbids[j] = r.MbzRecording
		}
		found, err := enrich.LBPopularityContext(ctx, mbids)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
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
		reporter.report(end)
		log("popularity: " + strconv.Itoa(end) + "/" + strconv.Itoa(total) + " (" + strconv.Itoa(stored) + " stored)")
	}

	artists, err := store.ArtistsMissingPopularity(conn)
	if err != nil {
		return nil, err
	}
	if len(artists) > 0 {
		reporter = newProgressReporter(conn, jobID, total+len(artists), log)
		reporter.report(total)
	}
	artistPeaks := 0
	failed, requests, streak := 0, 0, 0
	pending := make([]store.ArtistPopularityEntry, 0, popularityArtistBatch)
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		if err := store.ReplaceArtistPopularity(conn, pending); err != nil {
			return err
		}
		pending = pending[:0]
		return nil
	}
	for i, need := range artists {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		requests++
		peak, mbid, err := artistPeakFor(ctx, conn, need)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			failed++
			streak++
			log("popularity: artist " + need.Artist + ": " + err.Error())
		} else {
			streak = 0
			pending = append(pending, store.ArtistPopularityEntry{
				Artist: need.Artist, MBID: mbid, Playcount: peak,
				Source: "listenbrainz", FetchedAt: time.Now().Unix(),
			})
			if peak > 0 {
				artistPeaks++
			}
			if len(pending) >= popularityArtistBatch {
				if err := flush(); err != nil {
					return nil, err
				}
			}
		}
		reporter.report(total + i + 1)
		if (i+1)%20 == 0 || i+1 == len(artists) {
			log("popularity artists: " + strconv.Itoa(i+1) + "/" + strconv.Itoa(len(artists)) +
				" (" + strconv.Itoa(artistPeaks) + " with a peak)")
		}
		if streak >= popularityFailStreak || (requests >= 10 && failed*2 > requests) {
			break
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if failed > 0 {
		return nil, fmt.Errorf("popularity: %d of %d artist peak lookup(s) failed", failed, requests)
	}
	result := map[string]any{
		"tracks": total, "stored": stored,
		"artists": len(artists), "artist_peaks": artistPeaks,
	}
	if total == 0 && len(artists) == 0 {
		result["note"] = "every track with an id has a popularity figure and every artist a peak"
	}
	return result, nil
}

// artistPeakFor resolves the artist's MusicBrainz id (from cache or Subsonic)
// and asks ListenBrainz for its top recording. An artist with no id at all is a
// zero peak without a provider call; RememberMBID invalidates that miss when an
// id is learned later.
func artistPeakFor(ctx context.Context, conn *sql.DB, need store.ArtistPopularityNeed) (int, string, error) {
	mbid := need.MBID
	if mbid == "" && need.ArtistID != "" {
		var err error
		mbid, err = enrich.SubsonicArtistMBIDContext(ctx, need.ArtistID)
		if err != nil {
			return 0, "", err
		}
		if mbid != "" {
			if err := enrich.RememberMBID(conn, need.Artist, mbid, "subsonic"); err != nil {
				return 0, "", err
			}
		}
	}
	if mbid == "" {
		return 0, "", nil
	}
	peak, err := enrich.LBArtistTopContext(ctx, mbid)
	if err != nil {
		return 0, mbid, err
	}
	return peak, mbid, nil
}
