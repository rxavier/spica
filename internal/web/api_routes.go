package web

import (
	"context"
	"encoding/json"
	"log"
	"math"
	"math/rand"
	"net/http"
	"os"
	"time"

	"github.com/rxavier/spica/internal/air"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/enrich"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/genres"
	"github.com/rxavier/spica/internal/icecast"
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/liqgen"
	"github.com/rxavier/spica/internal/navidrome"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/pool"
	"github.com/rxavier/spica/internal/presence"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/store"
)

func handleHealth(w http.ResponseWriter, r *http.Request) {
	stations, err := state.Stations()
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
		"analysis": config.Analysis,
		"stations": ids,
	})
}

func handleStatus(w http.ResponseWriter, r *http.Request) {
	stations, err := state.Stations()
	if err != nil {
		fastAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	states := icecast.ListenStates()
	base := PublicBase(r)
	out := map[string]any{}
	for _, st := range stations {
		_, mountState, live := icecast.LiveMount(states, st)
		now := NowPlaying(st, states)
		timing := NowTiming(st, now)
		history := HistoryItems(st, 10, pyStr(now["track_id"]), timingStartedPtr(timing))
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
			"pool":        PoolSize(st),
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
	lib, err := state.Library()
	if err != nil {
		fastAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	p, err := picker.PickNext(lib, st, rng, nil, nil, nil, true, nil)
	if err != nil {
		fastAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if p == nil {
		fastAPIError(w, http.StatusUnprocessableEntity, "pick failed (nothing playable)")
		return
	}
	aired := air.AirPick(st, air.Pick{
		Track: p.Track, Reason: p.Reason, Detail: p.Detail(),
	}, true, func(s string) { log.Printf("%s", s) })
	if !aired.OK {
		fastAPIError(w, http.StatusConflict, aired.Why)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"station": st.ID,
		"track":   p.Track.AsLine(),
		"why":     p.Reason,
	})
}

func handleRebuild(w http.ResponseWriter, r *http.Request) {
	conn, err := state.Conn()
	if err != nil {
		fastAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	logf := func(msg string) { log.Printf("rebuild: %s", msg) }
	indexed, err := navidrome.RebuildIndex(context.Background(), conn, logf, true)
	if err != nil {
		fastAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	safe := indexed.Changed && indexed.Failed == 0
	pruned := 0
	counts := map[string]int{}
	if safe {
		pruned, _ = features.PruneLibrary(conn, logf)
		stations, err := state.Stations()
		if err != nil {
			fastAPIError(w, http.StatusInternalServerError, err.Error())
			return
		}
		counts, err = pool.WritePools(conn, stations, logf)
		if err != nil {
			fastAPIError(w, http.StatusInternalServerError, err.Error())
			return
		}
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
	password := os.Getenv("ICECAST_SOURCE_PASSWORD")
	if password == "" {
		fastAPIError(w, http.StatusInternalServerError, "ICECAST_SOURCE_PASSWORD not set in the picker env")
		return
	}
	stations, err := state.Stations()
	if err != nil {
		fastAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	path, err := liqgen.Write(stations, password)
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
	conn, err := state.Conn()
	if err != nil {
		fastAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	limit := queryInt(r, "limit", 0)
	outstanding, _ := store.ArtistsMissingMBID(conn)
	if limit > 0 && len(outstanding) > limit {
		outstanding = outstanding[:limit]
	}
	resolved := 0
	for _, row := range outstanding {
		if mbid := enrich.NavidromeArtistMBID(row.ArtistID); mbid != "" {
			_ = enrich.RememberMBID(conn, row.Artist, mbid, "navidrome")
			resolved++
		}
	}
	todo, _ := store.ArtistsMissingMBIDWithAlbum(conn)
	if limit > 0 && len(todo) > limit {
		todo = todo[:limit]
	}
	ok := 0
	for _, row := range todo {
		if mbid, _ := enrich.MBReleaseArtist(row.Album); mbid != "" {
			_ = enrich.RememberMBID(conn, row.Artist, mbid, "musicbrainz-release")
			ok++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"from_navidrome":       resolved,
		"musicbrainz_resolved": ok,
		"requested":            len(todo),
	})
}

func handleGenresAPI(w http.ResponseWriter, r *http.Request) {
	conn, err := state.Conn()
	if err != nil {
		fastAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	report, err := navidrome.GenreReport(conn)
	if err != nil {
		fastAPIError(w, http.StatusInternalServerError, err.Error())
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
	conn, err := state.Conn()
	if err != nil {
		fastAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, CoverageContext(conn))
}

func handleJobsCreate(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&body); err != nil {
		fastAPIError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	conn, err := state.Conn()
	if err != nil {
		fastAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	kind := pyStr(body["kind"])
	jobID, err := jobs.Create(conn, kind)
	if err != nil {
		fastAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	job, _ := jobs.Get(conn, jobID)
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
	conn, err := state.Conn()
	if err != nil {
		fastAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	limit := queryInt(r, "limit", 10)
	recent, err := jobs.Recent(conn, limit)
	if err != nil {
		fastAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": recent})
}
