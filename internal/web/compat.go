package web

import (
	"net/http"
	"strings"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/icecast"
	"github.com/rxavier/spica/internal/state"
)

func nowPlayingShape() map[string]any {
	return map[string]any{
		"playlist":        "",
		"playlist_chain":  nil,
		"playlist_source": nil,
		"streamer":        "",
		"is_request":      false,
	}
}

func timingStartedPtr(timing map[string]any) *float64 {
	if timing == nil {
		return nil
	}
	v, ok := timing["started_epoch"]
	if !ok || v == nil {
		return nil
	}
	n, ok := asInt(v)
	if !ok {
		return nil
	}
	f := float64(n)
	return &f
}

func compatMounts(st *config.Station, states map[string]icecast.MountState, base string) []map[string]any {
	out := []map[string]any{}
	for index, row := range StreamStates(st, states) {
		codec := pyStr(row["codec"])
		out = append(out, map[string]any{
			"id":         index,
			"name":       strings.ToUpper(codec),
			"path":       st.MountFor(codec),
			"url":        StationStreamURL(base, st, codec),
			"is_default": codec == st.StreamSet[0],
			"bitrate":    config.CodecBitrate[codec],
			"format":     codec,
			"listeners":  row["listeners"],
		})
	}
	return out
}

func compatHistoryRow(row map[string]any, base string) map[string]any {
	out := nowPlayingShape()
	out["sh_id"] = 0
	out["song"] = ApiSong(row, base)
	out["duration"] = intOrZero(row["duration"])
	var playedAt any
	if v := row["played_at"]; v != nil {
		if f, ok := asFloat(v); ok && f != 0 {
			playedAt = int(f)
		}
	}
	out["played_at"] = playedAt
	return out
}

func compatStation(st *config.Station, states map[string]icecast.MountState, base string) map[string]any {
	return compatStationSnapshot(st, states, buildStationSnapshot(st, states, false), base)
}

func compatStationSnapshot(st *config.Station, states map[string]icecast.MountState, snap stationSnapshot, base string) map[string]any {
	now := snap.Now
	timing := snap.Timing
	history := snap.History
	var queued map[string]any
	if raw, ok := now["queued_track"].(map[string]any); ok {
		queued = raw
	}
	listeners := icecast.TotalListeners(states, st)
	onAir := snap.Live

	current := ApiSong(map[string]any{
		"id":       now["track_id"],
		"artist":   now["artist"],
		"title":    now["song"],
		"album":    now["album"],
		"album_id": now["album_id"],
		"duration": timing["duration"],
	}, base)
	var following map[string]any
	if queued != nil {
		following = ApiSong(queued, base)
	}
	elapsed := timing["elapsed"]
	duration := intOrZero(timing["duration"])
	var remaining any
	if duration != 0 && elapsed != nil {
		if e, ok := asInt(elapsed); ok {
			remaining = duration - e
		}
	}

	songHistory := make([]map[string]any, 0, len(history))
	for _, row := range history {
		songHistory = append(songHistory, compatHistoryRow(row, base))
	}

	var playingNext any
	if following != nil {
		next := nowPlayingShape()
		next["sh_id"] = 0
		next["song"] = following
		next["elapsed"] = 0
		next["duration"] = following["duration"]
		playingNext = next
	}

	np := nowPlayingShape()
	np["sh_id"] = 0
	np["song"] = current
	np["elapsed"] = elapsed
	np["duration"] = duration
	np["remaining"] = remaining
	np["played_at"] = timing["started_epoch"]
	np["is_live"] = false

	return map[string]any{
		"station": map[string]any{
			"id":                st.ID,
			"name":              st.Name,
			"shortcode":         st.ID,
			"description":       st.Tagline,
			"genres":            copyStrings(st.Tags),
			"language":          st.Language,
			"country":           st.Country,
			"url":               base + "/s/" + st.ID,
			"listen_url":        StationStreamURL(base, st, ""),
			"public_player_url": base + "/s/" + st.ID,
			"playlist_pls_url":  base + "/" + st.ID + ".pls",
			"playlist_m3u_url":  base + "/" + st.ID + ".m3u",
			"logo":              StationLogoURL(base, st),
			"is_public":         true,
			"mounts":            compatMounts(st, states, base),
			"hls_url":           nil,
			"hls_enabled":       false,
		},
		"listeners": map[string]any{
			"current": listeners,
			"unique":  listeners,
			"total":   listeners,
		},
		"live": map[string]any{
			"is_live":         false,
			"streamer_name":   "",
			"broadcast_start": nil,
			"art":             nil,
		},
		"now_playing":  np,
		"playing_next": playingNext,
		"song_history": songHistory,
		"is_online":    onAir,
	}
}

func handleNowPlayingAll(w http.ResponseWriter, r *http.Request) {
	stations, err := state.Stations()
	if err != nil {
		apiServerError(w, r, "could not load stations", err)
		return
	}
	states := icecast.ListenStates()
	base := PublicBase(r)
	payloads := make([]map[string]any, 0, len(stations))
	for _, st := range stations {
		payloads = append(payloads, compatStation(st, states, base))
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, payloads)
}

func handleNowPlayingStation(w http.ResponseWriter, r *http.Request) {
	st, ok := StationOr404(w, r.PathValue("station_id"))
	if !ok {
		return
	}
	states := icecast.ListenStates()
	payload := compatStation(st, states, PublicBase(r))
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, payload)
}
