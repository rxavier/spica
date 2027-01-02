package web

import (
	"log"
	"net/http"
	"sort"
	"strings"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/icecast"
	"github.com/rxavier/spica/internal/ledger"
	"github.com/rxavier/spica/internal/live"
	"github.com/rxavier/spica/internal/mixer"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/presence"
	"github.com/rxavier/spica/internal/queue"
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
	if live.IsSynthetic(station) {
		return map[string]any{}
	}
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
			"rotation":       false,
			"offair":         macroTruthy(entry["offair"]),
			"source":         ledger.SourcePicker,
			"source_label":   sourceLabel(ledger.SourcePicker),
		})
	}
	return picks
}

// rotationRows returns fallback-rotation airings from the play ledger so the
// queue view can show them behind its off-by-default toggle.
func rotationRows(station *config.Station) []map[string]any {
	entries, err := queue.RecentE(station, queueRows)
	if err != nil {
		log.Printf("web: load rotation history for %s: %v", station.ID, err)
		return nil
	}
	out := make([]map[string]any, 0)
	for _, entry := range entries {
		if pyStr(entry["source"]) != ledger.SourceRotation {
			continue
		}
		stamp := pyStr(entry["t"])
		out = append(out, map[string]any{
			"at":           utcDisplay(stamp),
			"t":            stamp,
			"id":           pyStr(entry["id"]),
			"title":        pyStr(entry["title"]),
			"artist":       pyStr(entry["artist"]),
			"year":         "",
			"why":          "",
			"rotation":     true,
			"source":       ledger.SourceRotation,
			"source_label": sourceLabel(ledger.SourceRotation),
		})
	}
	return out
}

func queueEventRows(station *config.Station) []map[string]any {
	rows := append(pickRows(station), rotationRows(station)...)
	sort.SliceStable(rows, func(i, j int) bool {
		a := ledger.ParseStamp(pyStr(rows[i]["t"]))
		b := ledger.ParseStamp(pyStr(rows[j]["t"]))
		if a == nil {
			return false
		}
		if b == nil {
			return true
		}
		return *a > *b
	})
	return rows
}

func stationQueueView(st *config.Station) map[string]any {
	return buildStationQueueView(st, icecast.ListenStates())
}

func handleStationQueueFragment(w http.ResponseWriter, r *http.Request) {
	st, ok := StationOr404(w, r.PathValue("station_id"))
	if !ok {
		return
	}
	renderFragment(w, r, "_station_queue.html", map[string]any{"queue": stationQueueView(st)})
}

func buildStationQueueView(st *config.Station, states map[string]icecast.MountState) map[string]any {
	listeners := icecast.TotalListeners(states, st)
	return map[string]any{
		"station": map[string]any{
			"id":   st.ID,
			"name": st.Name,
		},
		"now":            NowPlaying(st, states),
		"next":           queueNextTrack(st),
		"listeners":      listeners,
		"on_air":         stationOnAirIn(st, states),
		"present_reason": presence.Reason(st.ID, listeners),
		"directive":      currentDirectiveView(st),
		"stick_picks":    picker.ContextSize,
		"picks":          queueEventRows(st),
	}
}
