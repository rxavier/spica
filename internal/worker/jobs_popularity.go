package worker

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/enrich"
	"github.com/rxavier/spica/internal/settings"
	"github.com/rxavier/spica/internal/store"
)

const (
	popularityArtistBatch = 50
	popularityTotalBatch  = 100
	popularityFailStreak  = 5
	popularityPeakWorkers = 4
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
	if err := store.SetMeta(conn, store.PopularityRefreshMeta, ""); err != nil {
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
		result["note"] = "every track with an id has a popularity figure and every artist a popularity figure"
	}
	return result, nil
}

type artistLookupFailures struct {
	failed, requests, streak int
}

func (f *artistLookupFailures) ok() { f.streak = 0 }

func (f *artistLookupFailures) fail() {
	f.failed++
	f.streak++
}

func (f *artistLookupFailures) shouldAbort() bool {
	return f.streak >= popularityFailStreak || (f.requests >= 10 && f.failed*2 > f.requests)
}

func (f *artistLookupFailures) err() error {
	if f.failed == 0 {
		return nil
	}
	return fmt.Errorf("popularity: %d of %d artist lookup(s) failed", f.failed, f.requests)
}

type artistEntryWriter struct {
	conn    *sql.DB
	pending []store.ArtistPopularityEntry
}

func newArtistEntryWriter(conn *sql.DB) *artistEntryWriter {
	return &artistEntryWriter{conn: conn, pending: make([]store.ArtistPopularityEntry, 0, popularityArtistBatch)}
}

func (w *artistEntryWriter) add(entry store.ArtistPopularityEntry) error {
	w.pending = append(w.pending, entry)
	if len(w.pending) < popularityArtistBatch {
		return nil
	}
	return w.flush()
}

func (w *artistEntryWriter) flush() error {
	if len(w.pending) == 0 {
		return nil
	}
	if err := store.ReplaceArtistPopularity(w.conn, w.pending); err != nil {
		return err
	}
	w.pending = w.pending[:0]
	return nil
}

func lookupArtistMBID(ctx context.Context, need store.ArtistPopularityNeed) (string, error) {
	if need.MBID != "" || need.ArtistID == "" {
		return need.MBID, nil
	}
	return enrich.SubsonicArtistMBIDContext(ctx, need.ArtistID)
}

func resolveArtistMBID(ctx context.Context, conn *sql.DB, need store.ArtistPopularityNeed) (string, error) {
	mbid, err := lookupArtistMBID(ctx, need)
	if err != nil || mbid == "" || need.MBID != "" {
		return mbid, err
	}
	if err := enrich.RememberMBID(conn, need.Artist, mbid, "subsonic"); err != nil {
		return "", err
	}
	return mbid, nil
}

func runArtistPeaks(ctx context.Context, conn *sql.DB, artists []store.ArtistPopularityNeed,
	total int, reporter *progressReporter, log func(string), token string) (int, error) {
	if len(artists) == 0 {
		return 0, nil
	}
	type peakResult struct {
		need store.ArtistPopularityNeed
		mbid string
		peak int
		err  error
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan int)
	results := make(chan peakResult, len(artists))
	var wg sync.WaitGroup
	workers := popularityPeakWorkers
	if workers > len(artists) {
		workers = len(artists)
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if runCtx.Err() != nil {
					return
				}
				need := artists[idx]
				res := peakResult{need: need}
				res.mbid, res.err = lookupArtistMBID(runCtx, need)
				if res.err == nil && res.mbid != "" {
					res.peak, res.err = enrich.LBArtistTopContext(runCtx, res.mbid, token)
				}
				results <- res
			}
		}()
	}
	go func() {
		defer close(jobs)
		for idx := range artists {
			select {
			case jobs <- idx:
			case <-runCtx.Done():
				return
			}
		}
	}()
	go func() {
		wg.Wait()
		close(results)
	}()

	figures := 0
	processed := 0
	aborted := false
	var fatalErr error
	failures := &artistLookupFailures{}
	writer := newArtistEntryWriter(conn)
	for res := range results {
		if aborted {
			continue
		}
		if err := ctx.Err(); err != nil {
			fatalErr = err
			aborted = true
			cancel()
			continue
		}
		failures.requests++
		processed++
		if res.mbid != "" && res.need.MBID == "" {
			if err := enrich.RememberMBID(conn, res.need.Artist, res.mbid, "subsonic"); err != nil {
				fatalErr = err
				aborted = true
				cancel()
				continue
			}
		}
		if res.err != nil {
			failures.fail()
			log("popularity: artist " + res.need.Artist + ": " + res.err.Error())
			reporter.report(total + processed)
			if failures.shouldAbort() {
				aborted = true
				cancel()
			}
			continue
		}
		failures.ok()
		entry := store.ArtistPopularityEntry{
			Artist: res.need.Artist, MBID: res.mbid, Denominator: store.ArtistDenominatorPeak,
			Playcount: res.peak, Source: "listenbrainz", FetchedAt: time.Now().Unix(),
		}
		if res.peak > 0 {
			figures++
		}
		if err := writer.add(entry); err != nil {
			fatalErr = err
			aborted = true
			cancel()
			continue
		}
		reporter.report(total + processed)
		if processed%20 == 0 || processed == len(artists) {
			log("popularity artists: " + strconv.Itoa(processed) + "/" + strconv.Itoa(len(artists)) +
				" (" + strconv.Itoa(figures) + " with a peak)")
		}
	}
	if err := writer.flush(); err != nil {
		return 0, err
	}
	if fatalErr != nil {
		return figures, fatalErr
	}
	if err := ctx.Err(); err != nil {
		return figures, err
	}
	if err := failures.err(); err != nil {
		return figures, err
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
	items := make([]resolved, 0, len(artists))
	failures := &artistLookupFailures{}
	for _, need := range artists {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		failures.requests++
		mbid, err := resolveArtistMBID(ctx, conn, need)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return 0, ctxErr
			}
			failures.fail()
			log("popularity: artist " + need.Artist + ": " + err.Error())
			items = append(items, resolved{need: need, failed: true})
			if failures.shouldAbort() {
				break
			}
			continue
		}
		failures.ok()
		items = append(items, resolved{need: need, mbid: mbid})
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
	writer := newArtistEntryWriter(conn)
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
			if row, ok := totals[item.mbid]; ok {
				entry.Playcount = row.Playcount
				if row.Playcount > 0 {
					figures++
				}
			}
		}
		if err := writer.add(entry); err != nil {
			return 0, err
		}
		if (i+1)%20 == 0 || i+1 == len(items) {
			log("popularity artists: " + strconv.Itoa(i+1) + "/" + strconv.Itoa(len(items)) +
				" (" + strconv.Itoa(figures) + " with a total)")
		}
	}
	if err := writer.flush(); err != nil {
		return 0, err
	}
	if err := failures.err(); err != nil {
		return figures, err
	}
	return figures, nil
}
