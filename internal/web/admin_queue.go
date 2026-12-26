package web

import (
	"net/http"
	"strings"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/icecast"
	"github.com/rxavier/spica/internal/ledger"
	"github.com/rxavier/spica/internal/mixer"
	"github.com/rxavier/spica/internal/presence"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/subsonic"
)

const queueRows = 100

func utcDisplay(stamp string) string {
	if stamp == "" {
		return ""
	}
	return strings.ReplaceAll(slice16(stamp), "T", " ")
}

func macroTruthy(v any) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x != ""
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	case []any:
		return len(x) > 0
	case []string:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	case map[string]float64:
		return len(x) > 0
	default:
		return true
	}
}

func queueNextTrack(station *config.Station) map[string]any {
	uris := mixer.PendingURIs(station)
	trackID := ""
	if len(uris) > 0 {
		trackID = subsonic.SongID(uris[0])
	}
	if trackID == "" {
		return map[string]any{}
	}
	conn, err := state.Conn()
	if err != nil {
		return map[string]any{}
	}
	rows, err := store.TracksByIDs(conn, []string{trackID})
	if err != nil || len(rows) == 0 {
		return map[string]any{}
	}
	row := rows[0]
	year := any(row.Year)
	if row.Year == 0 {
		year = ""
	}
	return map[string]any{
		"artist": row.Artist,
		"title":  row.Title,
		"album":  row.Album,
		"year":   year,
	}
}

func pickRows(station *config.Station) []map[string]any {
	entries := ledger.RecentPicks(station, queueRows)
	picks := make([]map[string]any, 0, len(entries))
	for i := len(entries) - 1; i >= 0; i-- {
		entry := entries[i]
		var penaltyDetail map[string]float64
		if raw, ok := entry["penalty_detail"].(map[string]any); ok {
			penaltyDetail = make(map[string]float64, len(raw))
			for name, value := range raw {
				if f, ok := asFloat(value); ok {
					penaltyDetail[name] = f
				}
			}
		} else if raw, ok := entry["penalty_detail"].(map[string]float64); ok {
			penaltyDetail = raw
		}
		var artistRank any
		if raw, ok := entry["artist_rank"]; ok && raw != nil {
			if n, ok := asInt(raw); ok {
				artistRank = n
			}
		}
		yearVal := any("")
		if v, ok := entry["year"]; ok && v != nil {
			yearVal = v
		}
		penalties := any([]any{})
		if v, ok := entry["penalties"]; ok && v != nil {
			penalties = v
		}
		top := any([]any{})
		if v, ok := entry["top"]; ok && v != nil {
			top = v
		}
		picks = append(picks, map[string]any{
			"at":             utcDisplay(pyStr(entry["t"])),
			"t":              pyStr(entry["t"]),
			"id":             pyStr(entry["id"]),
			"title":          pyStr(entry["title"]),
			"artist":         pyStr(entry["artist"]),
			"year":           yearVal,
			"why":            pyStr(entry["reason"]),
			"strategy":       pyStr(entry["strategy"]),
			"score":          entry["score"],
			"post":           entry["post"],
			"ceiling":        entry["ceiling"],
			"penalty_detail": penaltyDetail,
			"year_escape":    macroTruthy(entry["year_escape"]),
			"style_escape":   macroTruthy(entry["style_escape"]),
			"artist_rank":    artistRank,
			"penalties":      penalties,
			"top":            top,
		})
	}
	return picks
}

func stationsQueueView() ([]map[string]any, error) {
	states := icecast.ListenStates()
	stations, err := state.Stations()
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(stations))
	for _, st := range stations {
		_, mountState, live := icecast.LiveMount(states, st)
		listeners := 0
		if live {
			listeners = mountState.Listeners
		}
		out = append(out, map[string]any{
			"station": map[string]any{
				"id":   st.ID,
				"name": st.Name,
			},
			"now":            NowPlaying(st, states),
			"next":           queueNextTrack(st),
			"listeners":      listeners,
			"present_reason": presence.Reason(st.ID, listeners),
			"picks":          pickRows(st),
		})
	}
	return out, nil
}

func handleAdminQueue(w http.ResponseWriter, r *http.Request) {
	views, err := stationsQueueView()
	if err != nil {
		serverError(w, r, "could not load stations", err)
		return
	}
	wanted := strings.TrimSpace(queryFirst(r, "station"))
	var selected map[string]any
	for _, view := range views {
		station, _ := view["station"].(map[string]any)
		if pyStr(station["id"]) == wanted {
			selected = view
			break
		}
	}
	if selected == nil && len(views) > 0 {
		selected = views[0]
	}
	renderPage(w, r, http.StatusOK, "admin_queue.html", map[string]any{
		"views": views,
		"view":  selected,
		"rows":  queueRows,
	})
}
