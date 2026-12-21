package web

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/navidrome"
	"github.com/rxavier/spica/internal/pool"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/subsonic"
)

func handleAdminHome(w http.ResponseWriter, r *http.Request) {
	redirectTo(w, "/admin/stations", http.StatusSeeOther)
}

func renderJobs(w http.ResponseWriter, r *http.Request, errMsg string) {
	conn, err := state.Conn()
	var recent []map[string]any
	if err == nil {
		recent, _ = jobs.Recent(conn, 10)
	}
	data := map[string]any{"jobs": recent}
	if errMsg != "" {
		data["error"] = errMsg
	}
	renderFragment(w, r, "_jobs.html", data)
}

func handleAdminJobsGet(w http.ResponseWriter, r *http.Request) {
	renderJobs(w, r, "")
}

func handleAdminJobsCreate(w http.ResponseWriter, r *http.Request) {
	if err := parseURLForm(r); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	conn, err := state.Conn()
	if err != nil {
		renderJobs(w, r, err.Error())
		return
	}
	kind := postValue(r, "kind")
	if _, err := jobs.Create(conn, kind); err != nil {
		renderJobs(w, r, err.Error())
		return
	}
	renderJobs(w, r, "")
}

func libraryContext() (map[string]any, error) {
	conn, err := state.Conn()
	if err != nil {
		return nil, err
	}
	scan := ""
	var libraryTracks any
	libraryError := ""
	status, scanErr := subsonic.ScanStatus(context.Background())
	if scanErr != nil {
		libraryTracks = nil
		libraryError = "Navidrome did not answer: " + scanErr.Error()
	} else {
		lastScan := truncRunes(pyStr(status["lastScan"]), 16)
		scan = strings.ReplaceAll(lastScan, "T", " ")
		libraryTracks = status["count"]
	}
	recent, _ := jobs.Recent(conn, 10)
	indexTracks, _ := store.LibrarySize(conn, true)
	checkMinutes := config.RefreshCheckS / 60
	if checkMinutes < 1 {
		checkMinutes = 1
	}
	return map[string]any{
		"coverage":         CoverageContext(conn),
		"coverage_floor":   int(config.AnalysisCoverageFloor * 100),
		"analysis_enabled": config.Analysis,
		"jobs":             recent,
		"index_tracks":     indexTracks,
		"library_tracks":   libraryTracks,
		"library_scan":     scan,
		"library_error":    libraryError,
		"check_minutes":    checkMinutes,
	}, nil
}

func handleAdminLibrary(w http.ResponseWriter, r *http.Request) {
	ctx, err := libraryContext()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	renderPage(w, r, http.StatusOK, "admin_library.html", ctx)
}

func rebuildMessage(indexed navidrome.IndexResult, counts map[string]int, pruned int) string {
	message := fmt.Sprintf("Index: %d tracks.", indexed.Tracks)
	if len(counts) > 0 {
		parts := []string{}
		seen := map[string]bool{}
		if stations, err := state.Stations(); err == nil {
			for _, st := range stations {
				if v, ok := counts[st.ID]; ok {
					parts = append(parts, fmt.Sprintf("%s %d", st.ID, v))
					seen[st.ID] = true
				}
			}
		}
		extra := make([]string, 0, len(counts))
		for id := range counts {
			if !seen[id] {
				extra = append(extra, id)
			}
		}
		sort.Strings(extra)
		for _, id := range extra {
			parts = append(parts, fmt.Sprintf("%s %d", id, counts[id]))
		}
		message += " Station rotations: " + strings.Join(parts, ", ") + "."
	}
	if indexed.Failed > 0 {
		message += fmt.Sprintf(" %d album(s) failed — analysis and rotation kept.", indexed.Failed)
	} else if !indexed.Changed {
		message += " No library changes — analysis and rotation kept."
	} else if len(counts) == 0 {
		message += " Rotation kept."
	}
	if pruned > 0 {
		message += fmt.Sprintf(" Pruned %d analysis row(s).", pruned)
	}
	return message
}

func handleAdminRebuild(w http.ResponseWriter, r *http.Request) {
	conn, err := state.Conn()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	indexed, err := navidrome.RebuildIndex(context.Background(), conn, func(string) {}, true)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	state.ForgetTracks()
	safe := indexed.Changed && indexed.Failed == 0
	pruned := 0
	counts := map[string]int{}
	if safe {
		pruned, _ = features.PruneLibrary(conn, func(string) {})
		stations, err := state.ReloadStations()
		if err != nil {
			http.Error(w, "could not load stations: "+err.Error(), http.StatusInternalServerError)
			return
		}
		counts, err = pool.WritePools(conn, stations, func(string) {})
		if err != nil {
			http.Error(w, "could not rebuild pools: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	message := rebuildMessage(indexed, counts, pruned)
	renderFragment(w, r, "_saved.html", map[string]any{
		"message":    message,
		"station_id": "",
	})
}

func handleAdminReload(w http.ResponseWriter, r *http.Request) {
	message := applyStationScript()
	renderFragment(w, r, "_saved.html", map[string]any{
		"message":    message,
		"station_id": "",
	})
}
