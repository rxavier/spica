package worker

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"time"

	"github.com/rxavier/spica/internal/enrich"
	"github.com/rxavier/spica/internal/settings"
	"github.com/rxavier/spica/internal/store"
)

const (
	popularityArtistBatch = 50
	popularityTotalBatch  = 100
	popularityFailStreak  = 5
)

func popularityDenominator() (denominator, token string, err error) {
	token, err = settings.ListenBrainzToken()
	if err != nil {
		return "", "", fmt.Errorf("load ListenBrainz token: %w", err)
	}
	if token != "" {
		return store.ArtistDenominatorPeak, token, nil
	}
	return store.ArtistDenominatorTotal, "", nil
}

func MissingPopularity(conn *sql.DB) (int, error) {
	denominator, _, err := popularityDenominator()
	if err != nil {
		return 0, err
	}
	return store.MissingPopularity(conn, denominator)
}

func RunPopularity(ctx context.Context, conn *sql.DB, jobID int64, log func(string)) (map[string]any, error) {
	if log == nil {
		log = func(string) {}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	denominator, token, err := popularityDenominator()
	if err != nil {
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

	artists, err := store.ArtistsMissingPopularity(conn, denominator)
	if err != nil {
		return nil, err
	}
	if len(artists) > 0 {
		reporter = newProgressReporter(conn, jobID, total+len(artists), log)
		reporter.report(total)
	}
	var artistFigures int
	if token != "" {
		artistFigures, err = runArtistPeaks(ctx, conn, artists, total, reporter, log, token)
	} else {
		artistFigures, err = runArtistTotals(ctx, conn, artists, total, reporter, log)
	}
	if err != nil {
		return nil, err
	}
	result := map[string]any{
		"tracks": total, "stored": stored,
		"artists": len(artists), "artist_figures": artistFigures,
	}
	if total == 0 && len(artists) == 0 {
		result["note"] = "every track with an id has a popularity figure and every artist a denominator"
	}
	return result, nil
}

func resolveArtistMBID(ctx context.Context, conn *sql.DB, need store.ArtistPopularityNeed) (string, error) {
	if need.MBID != "" || need.ArtistID == "" {
		return need.MBID, nil
	}
	mbid, err := enrich.SubsonicArtistMBIDContext(ctx, need.ArtistID)
	if err != nil || mbid == "" {
		return mbid, err
	}
	if err := enrich.RememberMBID(conn, need.Artist, mbid, "subsonic"); err != nil {
		return "", err
	}
	return mbid, nil
}

func runArtistPeaks(ctx context.Context, conn *sql.DB, artists []store.ArtistPopularityNeed,
	total int, reporter *progressReporter, log func(string), token string) (int, error) {
	figures, failed, requests, streak := 0, 0, 0, 0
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
			return 0, err
		}
		requests++
		mbid, err := resolveArtistMBID(ctx, conn, need)
		if err == nil && mbid != "" {
			var peak int
			peak, err = enrich.LBArtistTopContext(ctx, mbid, token)
			if err == nil {
				streak = 0
				pending = append(pending, store.ArtistPopularityEntry{
					Artist: need.Artist, MBID: mbid, Denominator: store.ArtistDenominatorPeak,
					Playcount: peak, Source: "listenbrainz", FetchedAt: time.Now().Unix(),
				})
				if peak > 0 {
					figures++
				}
			}
		} else if err == nil {
			// No MBID even after Subsonic: store a checked miss.
			streak = 0
			pending = append(pending, store.ArtistPopularityEntry{
				Artist: need.Artist, MBID: "", Denominator: store.ArtistDenominatorPeak,
				Playcount: 0, Source: "listenbrainz", FetchedAt: time.Now().Unix(),
			})
		}
		reporter.report(total + i + 1)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return 0, ctxErr
			}
			failed++
			streak++
			log("popularity: artist " + need.Artist + ": " + err.Error())
			if streak >= popularityFailStreak || (requests >= 10 && failed*2 > requests) {
				break
			}
			continue
		}
		if len(pending) >= popularityArtistBatch {
			if err := flush(); err != nil {
				return 0, err
			}
		}
		if (i+1)%20 == 0 || i+1 == len(artists) {
			log("popularity artists: " + strconv.Itoa(i+1) + "/" + strconv.Itoa(len(artists)) +
				" (" + strconv.Itoa(figures) + " with a peak)")
		}
	}
	if err := flush(); err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if failed > 0 {
		return figures, fmt.Errorf("popularity: %d of %d artist peak lookup(s) failed", failed, requests)
	}
	return figures, nil
}

func runArtistTotals(ctx context.Context, conn *sql.DB, artists []store.ArtistPopularityNeed,
	total int, reporter *progressReporter, log func(string)) (int, error) {
	type resolved struct {
		need   store.ArtistPopularityNeed
		mbid   string
		failed bool
	}
	items := make([]resolved, len(artists))
	failed, streak := 0, 0
	for i, need := range artists {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		mbid, err := resolveArtistMBID(ctx, conn, need)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return 0, ctxErr
			}
			failed++
			streak++
			log("popularity: artist " + need.Artist + ": " + err.Error())
			items[i] = resolved{need: need, failed: true}
		} else {
			streak = 0
			items[i] = resolved{need: need, mbid: mbid}
		}
		if streak >= popularityFailStreak {
			for j := i + 1; j < len(items); j++ {
				items[j] = resolved{need: artists[j], failed: true}
			}
			break
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return 0, ctxErr
	}

	seen := map[string]bool{}
	mbids := make([]string, 0, len(items))
	for _, item := range items {
		if item.failed || item.mbid == "" || seen[item.mbid] {
			continue
		}
		seen[item.mbid] = true
		mbids = append(mbids, item.mbid)
	}
	totals := map[string]enrich.ListenCount{}
	for i := 0; i < len(mbids); i += popularityTotalBatch {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		end := i + popularityTotalBatch
		if end > len(mbids) {
			end = len(mbids)
		}
		found, err := enrich.LBArtistTotalsContext(ctx, mbids[i:end])
		if err != nil {
			return 0, err
		}
		for mbid, row := range found {
			totals[mbid] = row
		}
	}

	figures := 0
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
	for i, item := range items {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		reporter.report(total + i + 1)
		if item.failed {
			continue
		}
		entry := store.ArtistPopularityEntry{
			Artist: item.need.Artist, MBID: item.mbid,
			Denominator: store.ArtistDenominatorTotal,
			Source:      "listenbrainz", FetchedAt: time.Now().Unix(),
		}
		if item.mbid != "" {
			row, ok := totals[item.mbid]
			if !ok {
				continue
			}
			entry.Playcount = row.Playcount
			if row.Playcount > 0 {
				figures++
			}
		}
		pending = append(pending, entry)
		if len(pending) >= popularityArtistBatch {
			if err := flush(); err != nil {
				return 0, err
			}
		}
		if (i+1)%20 == 0 || i+1 == len(artists) {
			log("popularity artists: " + strconv.Itoa(i+1) + "/" + strconv.Itoa(len(artists)) +
				" (" + strconv.Itoa(figures) + " with a total)")
		}
	}
	if err := flush(); err != nil {
		return 0, err
	}
	if failed > 0 {
		return figures, fmt.Errorf("popularity: %d of %d artist lookup(s) failed", failed, len(artists))
	}
	return figures, nil
}
