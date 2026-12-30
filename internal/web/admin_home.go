package web

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/library"
	"github.com/rxavier/spica/internal/pool"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/subsonic"
)

func handleAdminHome(w http.ResponseWriter, r *http.Request) {
	configured, err := subsonicConfigured()
	if err != nil {
		serverError(w, r, "could not load settings", err)
		return
	}
	if !configured {
		redirectTo(w, "/admin/settings", http.StatusSeeOther)
		return
	}
	redirectTo(w, "/admin/stations", http.StatusSeeOther)
}

func renderJobs(w http.ResponseWriter, r *http.Request, errMsg string) {
	conn, err := state.Conn()
	var recent []map[string]any
	if err == nil {
		recent, err = jobs.Recent(conn, 10)
	}
	if err != nil {
		log.Printf("web: load jobs failed: %v", err)
		if errMsg == "" {
			errMsg = "Could not load jobs; check the server logs."
		}
	}
	data := map[string]any{"jobs": recent}
	if errMsg != "" {
		data["error"] = errMsg
	}
	renderFragment(w, r, "_jobs.html", data)
}

func handleAdminJobsRecent(w http.ResponseWriter, r *http.Request) {
	renderJobs(w, r, "")
}

func handleAdminJobsCreate(w http.ResponseWriter, r *http.Request) {
	if !parseURLFormOK(w, r) {
		return
	}
	conn, err := state.Conn()
	if err != nil {
		log.Printf("web: jobs index unavailable: %v", err)
		renderJobs(w, r, "index unavailable")
		return
	}
	kind := postValue(r, "kind")
	if _, ok := jobs.KindLabels[kind]; !ok {
		renderJobs(w, r, fmt.Sprintf("unknown job kind %q", kind))
		return
	}
	if _, err := jobs.Create(conn, kind); err != nil {
		log.Printf("web: queue job %q failed: %v", kind, err)
		renderJobs(w, r, "could not queue job")
		return
	}
	renderJobs(w, r, "")
}

func jobsContext(ctx context.Context) (map[string]any, error) {
	conn, err := state.Conn()
	if err != nil {
		return nil, err
	}
	scan := ""
	var libraryTracks any
	libraryError := ""
	configured, err := subsonicConfigured()
	if err != nil {
		return nil, err
	}
	if !configured {
		libraryError = "Subsonic server is not connected yet. Configure it in Settings."
	} else {
		status, scanErr := subsonic.ScanStatus(ctx)
		if scanErr != nil {
			libraryTracks = nil
			log.Printf("web: Subsonic scan status failed: %v", scanErr)
			libraryError = "The Subsonic server did not answer."
		} else {
			lastScan := truncRunes(pyStr(status["lastScan"]), 16)
			scan = strings.ReplaceAll(lastScan, "T", " ")
			libraryTracks = status["count"]
		}
	}
	recent, err := jobs.Recent(conn, 10)
	if err != nil {
		return nil, fmt.Errorf("load jobs: %w", err)
	}
	indexTracks, err := store.LibrarySize(conn, true)
	if err != nil {
		return nil, err
	}
	coverage, err := CoverageContext(conn)
	if err != nil {
		return nil, err
	}
	checkMinutes := config.RefreshCheckS / 60
	if checkMinutes < 1 {
		checkMinutes = 1
	}
	return map[string]any{
		"coverage":         coverage,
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

func handleAdminJobsPage(w http.ResponseWriter, r *http.Request) {
	ctx, err := jobsContext(r.Context())
	if err != nil {
		serverError(w, r, "could not load jobs overview", err)
		return
	}
	renderPage(w, r, http.StatusOK, "admin_jobs.html", ctx)
}

func rebuildMessage(indexed library.IndexResult, counts map[string]int, pruned int) string {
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

// runRebuild is the shared rebuild pipeline for the admin form and the JSON
// operator API: re-index, invalidate cached tracks, and when the index changed
// cleanly, prune analysis rows and rebuild every station rotation.
func runRebuild(ctx context.Context, conn *sql.DB, logf func(string)) (library.IndexResult, map[string]int, int, error) {
	indexed, err := library.RebuildIndex(ctx, conn, logf, true)
	if err != nil {
		return indexed, nil, 0, err
	}
	state.ForgetTracks()
	safe := indexed.Changed && indexed.Failed == 0
	rollback := func(message string, err error) (library.IndexResult, map[string]int, int, error) {
		if safe {
			if rerr := library.RollbackIndexMeta(conn, indexed); rerr != nil {
				return indexed, nil, 0, fmt.Errorf("%s: %w (rollback index metadata: %v)", message, err, rerr)
			}
		}
		return indexed, nil, 0, fmt.Errorf("%s: %w", message, err)
	}
	pruned := 0
	counts := map[string]int{}
	if safe {
		pruned, err = features.PruneLibrary(conn, logf)
		if err != nil {
			return rollback("prune library", err)
		}
		stations, err := state.ReloadStations()
		if err != nil {
			return rollback("load stations", err)
		}
		counts, err = pool.WritePools(conn, stations, logf)
		if err != nil {
			return rollback("rebuild pools", err)
		}
	}
	return indexed, counts, pruned, nil
}

func handleAdminRebuild(w http.ResponseWriter, r *http.Request) {
	conn, ok := adminConn(w, r)
	if !ok {
		return
	}
	logf := func(msg string) { log.Printf("rebuild: %s", msg) }
	indexed, counts, pruned, err := runRebuild(r.Context(), conn, logf)
	if err != nil {
		serverError(w, r, "could not rebuild library", err)
		return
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
