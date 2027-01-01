package web

import (
	"encoding/json"
	"errors"
	"log"
	"math"
	"math/rand"
	"net/http"
	"time"

	"github.com/rxavier/spica/internal/air"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/directive"
	"github.com/rxavier/spica/internal/enrich"
	"github.com/rxavier/spica/internal/genres"
	"github.com/rxavier/spica/internal/icecast"
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/ledger"
	"github.com/rxavier/spica/internal/library"
	"github.com/rxavier/spica/internal/liqgen"
	"github.com/rxavier/spica/internal/mixer"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/plays"
	"github.com/rxavier/spica/internal/presence"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/station"
	"github.com/rxavier/spica/internal/stationruntime"
	"github.com/rxavier/spica/internal/store"
)

func mustDirective(st *config.Station) *directive.State {
	d, _ := directive.Load(st)
	return d
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	stations, err := state.Stations()
	if err != nil {
		apiServerError(w, r, "could not load stations", err)
		return
	}
	ids := make([]string, 0, len(stations))
	for _, st := range stations {
		ids = append(ids, st.ID)
	}
	ok := true
	runtime := map[string]any{}
	if mgr := stationruntime.DefaultManager(); mgr != nil {
		for _, st := range stations {
			if mgr.Runtime(st.ID) == nil {
				runtime[st.ID] = map[string]any{"ok": false, "error": "station runtime missing"}
				ok = false
				continue
			}
			d, derr := mgr.Diagnostics(st.ID)
			if derr != nil {
				runtime[st.ID] = map[string]any{"ok": false, "error": derr.Error()}
				ok = false
				continue
			}
			healthy := d.Transport.DirtyReason == "" && d.Transport.LastError == ""
			entry := map[string]any{
				"transport": string(d.Transport.Phase),
				"dirty":     d.Transport.DirtyReason != "",
				"error":     d.Transport.LastError,
				"pick":      d.Product.Pick,
				"listening": d.Product.Listening,
				"ok":        healthy,
			}
			if !healthy {
				entry["dirty_reason"] = d.Transport.DirtyReason
				ok = false
			}
			runtime[st.ID] = entry
		}
	}
	if len(runtime) == 0 {
		ok = true
	}
	body := map[string]any{
		"ok":       ok,
		"analysis": config.Analysis,
		"stations": ids,
	}
	if len(runtime) > 0 {
		body["runtime"] = runtime
	}
	writeJSON(w, http.StatusOK, body)
}

func handleStatus(w http.ResponseWriter, r *http.Request) {
	stations, err := state.Stations()
	if err != nil {
		apiServerError(w, r, "could not load stations", err)
		return
	}
	states := icecast.ListenStates()
	base := PublicBase(r)
	out := map[string]any{}
	for _, st := range stations {
		snap := buildStationSnapshot(st, states, true)
		now := snap.Now
		timing := snap.Timing
		history := snap.History
		mountState, live := snap.Mount, snap.Live
		var queued map[string]any
		if m, ok := now["queued_track"].(map[string]any); ok && m != nil {
			queued = m
		}
		current := ApiSong(map[string]any{
			"id":       now["track_id"],
			"artist":   now["artist"],
			"title":    now["song"],
			"album":    now["album"],
			"album_id": now["album_id"],
			"duration": timing["duration"],
		}, base)
		streams := make([]map[string]any, 0, len(st.StreamSet))
		for _, row := range StreamStates(st, states) {
			item := make(map[string]any, len(row)+1)
			for k, v := range row {
				item[k] = v
			}
			item["url"] = StationStreamURL(base, st, pyStr(row["codec"]))
			streams = append(streams, item)
		}
		histOut := make([]map[string]any, 0, len(history))
		for _, row := range history {
			item := ApiSong(row, base)
			item["played_at"] = pyStr(row["played_at_iso"])
			item["source"] = pyStr(row["source_label"])
			histOut = append(histOut, item)
		}
		listeners := 0
		onAir := ""
		if live {
			listeners = mountState.Listeners
			onAir = mountState.Title
		}
		var next any
		if queued != nil {
			next = ApiSong(queued, base)
		}
		summary := presence.RelaySummary(st.ID)
		heartbeatAge := math.RoundToEven(presence.HeartbeatAge(st.ID)*10) / 10
		out[st.ID] = map[string]any{
			"name":        st.Name,
			"description": st.Tagline,
			"genres":      copyStrings(st.Tags),
			"language":    st.Language,
			"country":     st.Country,
			"mount":       st.Mount(),
			"streams":     streams,
			"listeners":   listeners,
			"on_air":      onAir,
			"artist":      current["artist"],
			"title":       current["title"],
			"album":       current["album"],
			"source":      now["source_label"],
			"art":         current["art"],
			"logo":        StationLogoURL(base, st),
			"queued":      pyStr(now["queued"]),
			"next":        next,
			"elapsed":     timing["elapsed"],
			"duration":    timing["duration"],
			"started_at":  timing["started_at"],
			"history":     histOut,
			"pool":        snap.Pool,
			"last":        air.LastGet(st.ID),
			"presence": map[string]any{
				"all":           summary.All,
				"reading":       summary.Reading,
				"players":       summary.Players,
				"heartbeat_age": heartbeatAge,
				"listening":     presence.Listening(st.ID, listeners),
			},
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"stations": out,
		"icecast":  config.IcecastURL,
	})
}

func handleForcePick(w http.ResponseWriter, r *http.Request) {
	st, ok := StationOr404(w, r.PathValue("station_id"))
	if !ok {
		return
	}
	unlock := state.LockStation(st.ID)
	defer unlock()
	if mgr := stationruntime.DefaultManager(); mgr != nil && mgr.Runtime(st.ID) != nil {
		handleForcePickRuntime(w, r, st, mgr)
		return
	}
	if err := plays.SyncNow(st); err != nil {
		apiServerError(w, r, "could not read play history", err)
		return
	}
	lib, err := state.Library()
	if err != nil {
		apiServerError(w, r, "index unavailable", err)
		return
	}
	pending := mixer.PendingURIs(st)
	if pending == nil {
		apiServerError(w, r, "could not read the waiting mixer queue", errors.New("mixer did not answer"))
		return
	}
	localURI, localLabel := localQueueSnapshot(st)
	waitingBefore := append([]string(nil), pending...)
	excluded, displacedID := exclusionState(st, "", pending)
	if id, err := currentTrackID(st); err != nil {
		apiServerError(w, r, "could not read current track", err)
		return
	} else if id != "" {
		excluded[id] = true
	}
	dir, err := directive.Load(st)
	if err != nil {
		log.Printf("web: load directive for %s: %v", st.ID, err)
	}
	var displacedDirectiveGen int64
	if displacedID != "" && dir != nil {
		entries, pickErr := ledger.RecentPicksE(st, 1)
		if pickErr != nil {
			log.Printf("web: read last pick for %s: %v", st.ID, pickErr)
		} else if len(entries) > 0 && pyStr(entries[len(entries)-1]["id"]) == displacedID {
			if gen, ok := asInt(entries[len(entries)-1]["directive_generation"]); ok {
				displacedDirectiveGen = int64(gen)
			}
		}
	}
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	var opts *picker.PickOptions
	if dir != nil || len(excluded) > 0 {
		opts = &picker.PickOptions{Directive: dir, ExcludeIDs: excluded}
	}
	p, err := picker.PickNextWithOptions(lib, st, rng, nil, []string{}, true, nil, opts)
	if err != nil {
		apiServerError(w, r, "could not pick a track", err)
		return
	}
	if p == nil {
		fastAPIError(w, http.StatusUnprocessableEntity, "pick failed (nothing playable)")
		return
	}
	if !mixer.ClearWaiting(st) {
		restoreWaiting(st, localURI, localLabel, waitingBefore)
		fastAPIError(w, http.StatusConflict, "could not clear the waiting mixer queue")
		return
	}
	aired := air.AirPick(st, air.Pick{
		Track: p.Track, Reason: p.Reason, Detail: p.Detail(),
	}, true, func(s string) { log.Printf("%s", s) })
	if !aired.OK {
		restoreWaiting(st, localURI, localLabel, waitingBefore)
		fastAPIError(w, http.StatusConflict, aired.Why)
		return
	}
	if dir != nil {
		if p.DirectiveUnusable {
			if err := directive.Clear(st); err != nil {
				log.Printf("web: clear unusable directive for %s: %v", st.ID, err)
			}
		} else {
			if displacedID != "" && displacedDirectiveGen == dir.Generation &&
				dir.Remaining < picker.ContextSize {
				if err := directive.Refund(st, dir.Generation, displacedID); err != nil {
					log.Printf("web: refund displaced directive step for %s: %v", st.ID, err)
				}
			}
			if p.DirectiveApplied {
				if err := directive.Advance(st, dir.Generation, p.Track.ID, p.ResetStyleAnchor); err != nil {
					log.Printf("web: advance directive for %s: %v", st.ID, err)
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"station":   st.ID,
		"track":     p.Track.AsLine(),
		"why":       p.Reason,
		"directive": currentDirectiveView(st),
	})
}

func handleForcePickRuntime(w http.ResponseWriter, r *http.Request, st *config.Station, mgr *stationruntime.Manager) {
	rt := mgr.Runtime(st.ID)
	snap, err := rt.Snapshot()
	if err != nil {
		apiServerError(w, r, "could not read station runtime", err)
		return
	}
	lib, err := state.Library()
	if err != nil {
		apiServerError(w, r, "index unavailable", err)
		return
	}
	excluded := map[string]bool{}
	queuedIDs := make([]string, 0, len(snap.Queued)+1)
	if snap.Current != nil && snap.Current.TrackID != "" {
		excluded[snap.Current.TrackID] = true
	}
	for _, q := range snap.Queued {
		if q.TrackID != "" {
			excluded[q.TrackID] = true
			queuedIDs = append(queuedIDs, q.TrackID)
		}
	}
	dir, err := directive.Load(st)
	if err != nil {
		log.Printf("web: load directive for %s: %v", st.ID, err)
	}
	if err := mgr.SetDirective(st.ID, stationruntime.ConvertDirective(dir)); err != nil {
		apiServerError(w, r, "could not synchronize directive", err)
		return
	}
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	opts := &picker.PickOptions{Directive: dir, ExcludeIDs: excluded}
	p, err := picker.PickNextWithOptions(lib, st, rng, nil, queuedIDs, true, nil, opts)
	if err != nil {
		apiServerError(w, r, "could not pick a track", err)
		return
	}
	if p == nil {
		fastAPIError(w, http.StatusUnprocessableEntity, "pick failed (nothing playable)")
		return
	}
	slot := stationruntime.SlotForTrack(st, p.Track, p.Reason)
	slot.YearEscape = p.YearEscape
	slot.StyleEscape = p.StyleEscape
	slot.ResetStyleAnchor = p.ResetStyleAnchor
	slot.Origin = station.OriginOperator
	if p.DirectiveApplied && dir != nil {
		p.DirectiveGeneration = dir.Generation
		slot.Origin = station.OriginDirective
		slot.DirectiveGeneration = dir.Generation
	}
	if p.DirectiveUnusable && dir != nil {
		slot.DirectiveUnusable = true
	}
	slot.PickDetail = p.Detail()
	if err := mgr.ReplaceNextWith(st.ID, slot); err != nil {
		fastAPIError(w, http.StatusConflict, "could not replace next pick")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"station":   st.ID,
		"track":     p.Track.AsLine(),
		"why":       p.Reason,
		"directive": currentDirectiveView(st),
	})
}

func handleRebuild(w http.ResponseWriter, r *http.Request) {
	conn, ok := apiConn(w, r)
	if !ok {
		return
	}
	logf := func(msg string) { log.Printf("rebuild: %s", msg) }
	indexed, counts, pruned, err := runRebuild(r.Context(), conn, logf)
	if err != nil {
		apiServerError(w, r, "could not rebuild library", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tracks":  indexed.Tracks,
		"pools":   counts,
		"pruned":  pruned,
		"changed": indexed.Changed,
		"failed":  indexed.Failed,
	})
}

func handleLiq(w http.ResponseWriter, r *http.Request) {
	stations, err := state.Stations()
	if err != nil {
		apiServerError(w, r, "could not load stations", err)
		return
	}
	path, err := liqgen.Write(stations, "")
	if err != nil {
		fastAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	ids := make([]string, 0, len(stations))
	for _, st := range stations {
		ids = append(ids, st.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"path":     path,
		"stations": ids,
	})
}

func handleEnrich(w http.ResponseWriter, r *http.Request) {
	conn, ok := apiConn(w, r)
	if !ok {
		return
	}
	limit := queryInt(r, "limit", 0)
	outstanding, err := store.ArtistsMissingMBID(conn)
	if err != nil {
		apiServerError(w, r, "could not look up artists", err)
		return
	}
	if limit > 0 && len(outstanding) > limit {
		outstanding = outstanding[:limit]
	}
	resolved := 0
	failed := 0
	for _, row := range outstanding {
		mbid, err := enrich.SubsonicArtistMBIDContext(r.Context(), row.ArtistID)
		if err != nil {
			log.Printf("web: lookup Subsonic artist MBID for %q failed: %v", row.Artist, err)
			failed++
			continue
		}
		if mbid != "" {
			if err := enrich.RememberMBID(conn, row.Artist, mbid, "subsonic"); err != nil {
				log.Printf("web: remember MBID for %q failed: %v", row.Artist, err)
				failed++
				continue
			}
			resolved++
		}
	}
	todo, err := store.ArtistsMissingMBIDWithAlbum(conn)
	if err != nil {
		apiServerError(w, r, "could not look up album artists", err)
		return
	}
	if limit > 0 && len(todo) > limit {
		todo = todo[:limit]
	}
	resolvedRelease := 0
	for _, row := range todo {
		mbid, _, err := enrich.MBReleaseArtistE(row.Album)
		if err != nil {
			log.Printf("web: lookup release artist MBID for %q failed: %v", row.Artist, err)
			failed++
			continue
		}
		if mbid != "" {
			if err := enrich.RememberMBID(conn, row.Artist, mbid, "musicbrainz-release"); err != nil {
				log.Printf("web: remember release artist MBID for %q failed: %v", row.Artist, err)
				failed++
				continue
			}
			resolvedRelease++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"from_subsonic":        resolved,
		"musicbrainz_resolved": resolvedRelease,
		"requested":            len(todo),
		"failed":               failed,
	})
}

func handleGenresAPI(w http.ResponseWriter, r *http.Request) {
	conn, ok := apiConn(w, r)
	if !ok {
		return
	}
	report, err := library.GenreReport(conn)
	if err != nil {
		apiServerError(w, r, "could not load genre report", err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func handleAliases(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"file":     genres.AliasPath(),
		"operator": genres.OperatorAliases(),
		"builtin":  genres.Builtin,
	})
}

func handleCoverage(w http.ResponseWriter, r *http.Request) {
	conn, ok := apiConn(w, r)
	if !ok {
		return
	}
	coverage, err := CoverageContext(conn)
	if err != nil {
		apiServerError(w, r, "could not load coverage", err)
		return
	}
	writeJSON(w, http.StatusOK, coverage)
}

func handleJobsCreate(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&body); err != nil {
		log.Printf("web: decode job request failed: %v", err)
		fastAPIError(w, http.StatusUnprocessableEntity, "invalid request body")
		return
	}
	conn, ok := apiConn(w, r)
	if !ok {
		return
	}
	kind := pyStr(body["kind"])
	if _, ok := jobs.KindLabels[kind]; !ok {
		fastAPIError(w, http.StatusBadRequest, "invalid job kind")
		return
	}
	jobID, err := jobs.Create(conn, kind)
	if err != nil {
		apiServerError(w, r, "could not queue job", err)
		return
	}
	job, err := jobs.Get(conn, jobID)
	if err != nil {
		log.Printf("web: load queued job %d failed: %v", jobID, err)
	}
	var jobVal any
	if job != nil {
		jobVal = job
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":  true,
		"id":  jobID,
		"job": jobVal,
	})
}

func handleJobsList(w http.ResponseWriter, r *http.Request) {
	conn, ok := apiConn(w, r)
	if !ok {
		return
	}
	limit := queryInt(r, "limit", 10)
	recent, err := jobs.Recent(conn, limit)
	if err != nil {
		apiServerError(w, r, "could not load jobs", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": recent})
}
