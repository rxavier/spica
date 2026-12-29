package worker

import (
	"context"
	"database/sql"
	"strconv"
	"time"

	"github.com/rxavier/spica/internal/enrich"
	"github.com/rxavier/spica/internal/store"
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

	anchors, err := store.ArtistsMissingPopularity(conn)
	if err != nil {
		return nil, err
	}
	artistPeaks := 0
	anchorReporter := newProgressReporter(conn, jobID, len(anchors), log)
	anchorReporter.report(0)
	for i, item := range anchors {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		mbid := item.MBID
		if mbid == "" && item.ArtistID != "" {
			mbid, err = enrich.SubsonicArtistMBIDContext(ctx, item.ArtistID)
			if err != nil {
				return nil, err
			}
			if mbid != "" {
				if err := enrich.RememberMBID(conn, item.Artist, mbid, "subsonic"); err != nil {
					return nil, err
				}
			}
		}
		peak := 0
		if mbid != "" {
			peak, err = enrich.LBArtistTopContext(ctx, mbid)
			if err != nil {
				return nil, err
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry := store.ArtistPopularityEntry{
			Artist: item.Artist, MBID: mbid, Playcount: peak,
			Source: "listenbrainz", FetchedAt: time.Now().Unix(),
		}
		if err := store.ReplaceArtistPopularity(conn, []store.ArtistPopularityEntry{entry}); err != nil {
			return nil, err
		}
		if peak > 0 {
			artistPeaks++
		}
		anchorReporter.report(i + 1)
		if (i+1)%20 == 0 || i+1 == len(anchors) {
			log("popularity artists: " + strconv.Itoa(i+1) + "/" + strconv.Itoa(len(anchors)) +
				" (" + strconv.Itoa(artistPeaks) + " with a peak)")
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := map[string]any{
		"tracks": total, "stored": stored,
		"artists": len(anchors), "artist_peaks": artistPeaks,
	}
	if total == 0 && len(anchors) == 0 {
		result["note"] = "every track with an id has a popularity figure and every artist a peak"
	}
	return result, nil
}
