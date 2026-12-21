package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/enrich"
	"github.com/rxavier/spica/internal/genres"
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/store"
)

func artistsWithoutMBGenres(conn *sql.DB) ([]store.ArtistCount, error) {
	cutoff := time.Now().Unix() - int64(config.MBGenresTTLS)
	fresh, err := store.FreshMBGenreKeys(conn, cutoff)
	if err != nil {
		return nil, err
	}
	rows, err := store.RecordArtistCounts(conn)
	if err != nil {
		return nil, err
	}
	out := make([]store.ArtistCount, 0, len(rows))
	for _, row := range rows {
		if _, ok := fresh[genres.Fold(row.Artist)]; !ok {
			out = append(out, row)
		}
	}
	return out, nil
}

func MissingMusicbrainz(conn *sql.DB) (int, error) {
	artists, err := artistsWithoutMBGenres(conn)
	if err != nil {
		return 0, err
	}
	untagged, err := store.UntaggedTracks(conn)
	if err != nil {
		return 0, err
	}
	releases := map[string]bool{}
	for _, row := range untagged {
		if row.MbzAlbum != "" {
			releases[row.MbzAlbum] = true
		}
	}
	return len(artists) + len(releases), nil
}

func canonicalLabels(entries []enrich.GenreVote) []string {
	labels := make([]string, 0, 3)
	for _, entry := range entries {
		name := entry.Name
		if name == "" || !genres.IsGenreLike(name) {
			continue
		}
		label := genres.Canonical(name, false)
		if label == "" {
			continue
		}
		dup := false
		for _, existing := range labels {
			if strings.EqualFold(existing, label) {
				dup = true
				break
			}
		}
		if !dup {
			labels = append(labels, label)
		}
		if len(labels) >= 3 {
			break
		}
	}
	return labels
}

func inferFromArtist(conn *sql.DB) (int, error) {
	untagged, err := store.UntaggedTracks(conn)
	if err != nil || len(untagged) == 0 {
		return 0, err
	}
	rows, err := store.ArtistLabels(conn)
	if err != nil {
		return 0, err
	}
	counts := map[string]map[string]int{}
	totals := map[string]int{}
	for _, row := range rows {
		if counts[row.Artist] == nil {
			counts[row.Artist] = map[string]int{}
		}
		counts[row.Artist][row.Label] += row.Count
		totals[row.Artist] += row.Count
	}
	pairs := make([]store.LabelPair, 0)
	filled := 0
	for _, row := range untagged {
		counter := counts[row.Artist]
		if len(counter) == 0 {
			continue
		}
		labels := genres.DominantLabelsMin(counter, totals[row.Artist], 2, 0.25, 3)
		if len(labels) == 0 {
			continue
		}
		for _, label := range labels {
			pairs = append(pairs, store.LabelPair{TrackID: row.ID, Label: label})
		}
		filled++
	}
	if len(pairs) > 0 {
		if err := store.InsertLabels(conn, pairs, "inferred"); err != nil {
			return 0, err
		}
	}
	return filled, nil
}

func fillArtist(ctx context.Context, conn *sql.DB, row store.ArtistCount, albums map[string][]string, log func(string)) (bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	artist := row.Artist
	mbid, _ := enrich.CachedMBID(conn, artist)
	info, err := enrich.MBArtistGenres(artist, albums[artist], mbid)
	if err != nil {
		if log != nil {
			log("musicbrainz: artist " + artist + ": " + err.Error())
		}
		return false, false, nil
	}
	if info == nil {
		return false, false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	genresJSON, err := json.Marshal(info.Genres)
	if err != nil {
		return false, false, err
	}
	if err := store.RememberMBGenres(conn, genres.Fold(artist), info.MBID, string(genresJSON), time.Now().Unix()); err != nil {
		return false, false, err
	}
	return true, len(info.Genres) > 0, nil
}

func mbPending(conn *sql.DB) (int, error) {
	cutoff := time.Now().Unix() - int64(config.MBGenresTTLS)
	fresh, err := store.FreshReleaseGenreIDs(conn, cutoff)
	if err != nil {
		return 0, err
	}
	cached, err := store.ReleaseGenresByID(conn)
	if err != nil {
		return 0, err
	}
	untagged, err := store.UntaggedTracks(conn)
	if err != nil {
		return 0, err
	}
	releases := map[string]bool{}
	for _, row := range untagged {
		releaseID := row.MbzAlbum
		if releaseID == "" {
			continue
		}
		_, isFresh := fresh[releaseID]
		var cachedLabels []string
		if entries, ok := cached[releaseID]; ok {
			votes := make([]enrich.GenreVote, 0, len(entries))
			for _, e := range entries {
				name, _ := e["name"].(string)
				votes = append(votes, enrich.GenreVote{Name: name, Votes: intFromAny(e["votes"])})
			}
			cachedLabels = canonicalLabels(votes)
		}
		if !isFresh || len(cachedLabels) > 0 {
			releases[releaseID] = true
		}
	}
	artists, err := artistsWithoutMBGenres(conn)
	if err != nil {
		return 0, err
	}
	return len(artists) + len(releases), nil
}

func intFromAny(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	}
	return 0
}

func votesFromMaps(entries []map[string]any) []enrich.GenreVote {
	out := make([]enrich.GenreVote, 0, len(entries))
	for _, e := range entries {
		name, _ := e["name"].(string)
		out = append(out, enrich.GenreVote{Name: name, Votes: intFromAny(e["votes"])})
	}
	return out
}

func fillRelease(ctx context.Context, conn *sql.DB, releaseID string, trackIDs []string, fresh map[string]struct{}, log func(string)) (bool, []string, bool, error) {
	if err := ctx.Err(); err != nil {
		return false, nil, false, err
	}
	cached, err := store.CachedReleaseGenres(conn, releaseID)
	if err != nil {
		return false, nil, false, err
	}
	if cached != nil {
		if _, ok := fresh[releaseID]; ok {
			labels := canonicalLabels(votesFromMaps(cached))
			if len(labels) > 0 {
				pairs := make([]store.LabelPair, 0, len(trackIDs)*len(labels))
				for _, tid := range trackIDs {
					for _, label := range labels {
						pairs = append(pairs, store.LabelPair{TrackID: tid, Label: label})
					}
				}
				if err := store.InsertLabels(conn, pairs, "release-group"); err != nil {
					return false, nil, false, err
				}
			}
			return true, labels, false, nil
		}
	}
	entries, err := enrich.MBReleaseGenres(releaseID)
	if err != nil {
		if log != nil {
			log("musicbrainz: release " + releaseID + ": " + err.Error())
		}
		return false, nil, true, nil
	}
	if err := ctx.Err(); err != nil {
		return false, nil, true, err
	}
	labels := canonicalLabels(entries)
	data, _ := json.Marshal(entries)
	if err := store.WithTx(conn, func(tx *sql.Tx) error {
		if err := store.RememberReleaseGenresTx(tx, releaseID, string(data), time.Now().Unix()); err != nil {
			return err
		}
		if len(labels) > 0 {
			pairs := make([]store.LabelPair, 0, len(trackIDs)*len(labels))
			for _, tid := range trackIDs {
				for _, label := range labels {
					pairs = append(pairs, store.LabelPair{TrackID: tid, Label: label})
				}
			}
			if err := store.InsertLabelsTx(tx, pairs, "release-group"); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return false, nil, true, err
	}
	return true, labels, true, nil
}

type releaseUnit struct {
	releaseID string
	trackIDs  []string
}

func RunMusicbrainz(ctx context.Context, conn *sql.DB, jobID int64, log func(string)) (map[string]any, error) {
	if log == nil {
		log = func(string) {}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	todo, err := artistsWithoutMBGenres(conn)
	if err != nil {
		return nil, err
	}
	albumsByArtist := map[string][]string{}
	artistAlbums, err := store.RecordArtistAlbums(conn)
	if err != nil {
		return nil, err
	}
	for _, row := range artistAlbums {
		albumsByArtist[row.Artist] = append(albumsByArtist[row.Artist], row.Album)
	}
	untagged, err := store.UntaggedTracks(conn)
	if err != nil {
		return nil, err
	}
	byRelease := map[string][]string{}
	for _, row := range untagged {
		if row.MbzAlbum != "" {
			byRelease[row.MbzAlbum] = append(byRelease[row.MbzAlbum], row.ID)
		}
	}
	cutoff := time.Now().Unix() - int64(config.MBGenresTTLS)
	fresh, err := store.FreshReleaseGenreIDs(conn, cutoff)
	if err != nil {
		return nil, err
	}
	type workItem struct {
		kind    string
		artist  *store.ArtistCount
		release string
	}
	work := make([]workItem, 0, len(todo)+len(byRelease))
	for i := range todo {
		work = append(work, workItem{kind: "artist", artist: &todo[i]})
	}
	releaseIDs := make([]string, 0, len(byRelease))
	for id := range byRelease {
		releaseIDs = append(releaseIDs, id)
	}
	sort.Strings(releaseIDs)
	for _, id := range releaseIDs {
		work = append(work, workItem{kind: "release", release: id})
	}
	batchSize := config.MBSlice
	if batchSize < 1 {
		batchSize = 1
	}
	batch := work
	if len(batch) > batchSize {
		batch = batch[:batchSize]
	}
	_ = jobs.Progress(conn, jobID, 0, len(batch))
	found, releaseFound, releaseTracks := 0, 0, 0
	artistsDone, releasesDone, failures, requests, streak := 0, 0, 0, 0, 0
	aborted := false
	for i, item := range batch {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var answered bool
		var requested bool
		var labels []string
		var hadGenres bool
		if item.kind == "artist" {
			artistsDone++
			var err error
			answered, hadGenres, err = fillArtist(ctx, conn, *item.artist, albumsByArtist, log)
			if err != nil {
				return nil, err
			}
			requested = true
		} else {
			releasesDone++
			var err error
			answered, labels, requested, err = fillRelease(ctx, conn, item.release, byRelease[item.release], fresh, log)
			if err != nil {
				return nil, err
			}
		}
		if requested {
			requests++
		}
		if !answered {
			failures++
			streak++
		} else {
			streak = 0
			if item.kind == "artist" {
				if hadGenres {
					found++
				}
			} else if len(labels) > 0 {
				releaseFound++
				releaseTracks += len(byRelease[item.release])
			}
		}
		_ = jobs.Progress(conn, jobID, i+1, len(batch))
		if (i+1)%20 == 0 || i+1 == len(batch) {
			log(fmt.Sprintf("musicbrainz %d/%d units (%d artists, %d releases with genres)", i+1, len(batch), found, releaseFound))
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
		return nil, fmt.Errorf("musicbrainz unavailable: %d of %d lookup(s) failed", failures, requests)
	}
	remaining, err := mbPending(conn)
	if err != nil {
		return nil, err
	}
	inferred := 0
	if remaining == 0 {
		inferred, err = inferFromArtist(conn)
		if err != nil {
			return nil, err
		}
		if inferred > 0 {
			log("musicbrainz inferred " + strconv.Itoa(inferred) + " track(s) from their artist")
		}
	}
	return map[string]any{"artists": artistsDone, "found": found, "releases": releasesDone,
		"release_found": releaseFound, "tracks_from_release": releaseTracks,
		"inferred": inferred, "failed": failures, "remaining": remaining}, nil
}
