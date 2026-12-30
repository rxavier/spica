package web

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/rxavier/spica/internal/genres"
	"github.com/rxavier/spica/internal/library"
	"github.com/rxavier/spica/internal/pool"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/store"
)

func genresPageRedirect(w http.ResponseWriter, message string) {
	q := url.Values{}
	q.Set("msg", message)
	redirectTo(w, "/admin/genres?"+q.Encode(), http.StatusSeeOther)
}

func adminGenresContext(conn *sql.DB, msg string) (map[string]any, error) {
	untagged, err := store.UntaggedCount(conn)
	if err != nil {
		return nil, fmt.Errorf("untagged count: %w", err)
	}
	counts, err := genreCounts(conn)
	if err != nil {
		return nil, err
	}
	operator := genres.OperatorAliases()
	total, err := store.LibrarySize(conn, false)
	if err != nil {
		return nil, fmt.Errorf("library size: %w", err)
	}
	return map[string]any{
		"msg":           msg,
		"untagged":      untagged,
		"counts":        counts,
		"operator":      operator,
		"builtin_count": len(genres.Builtin),
		"total_tracks":  total,
	}, nil
}

func isHTMXRequest(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("HX-Request")), "true")
}

func renderGenresUpdate(w http.ResponseWriter, r *http.Request, conn *sql.DB, msg string) {
	ctx, err := adminGenresContext(conn, msg)
	if err != nil {
		serverError(w, r, "could not load genre overview", err)
		return
	}
	if isHTMXRequest(r) {
		renderFragment(w, r, "_genre_admin.html", ctx)
		return
	}
	genresPageRedirect(w, msg)
}

func handleAdminGenres(w http.ResponseWriter, r *http.Request) {
	conn, ok := adminConn(w, r)
	if !ok {
		return
	}
	msg := queryFirst(r, "msg")
	merged := queryFirst(r, "merged")
	into := queryFirst(r, "into")
	if msg == "" && merged != "" && into != "" {
		msg = fmt.Sprintf("Merged %s label(s) into %s; the station rotations were rebuilt.", merged, into)
	}
	ctx, err := adminGenresContext(conn, msg)
	if err != nil {
		serverError(w, r, "could not load genre overview", err)
		return
	}
	renderPage(w, r, http.StatusOK, "admin_genres.html", ctx)
}

// rebuildPoolsAfterGenreChange rebuilds rotations after a committed genre
// mutation. A rebuild failure is returned as a warning message because the
// genre change itself already persisted.
func rebuildPoolsAfterGenreChange(conn *sql.DB) string {
	stations, err := state.Stations()
	if err != nil {
		return "The genre change was saved, but loading stations to rebuild rotations failed: " + err.Error()
	}
	if _, err := pool.WritePools(conn, stations, func(string) {}); err != nil {
		return "The genre change was saved, but rebuilding rotations failed: " + err.Error()
	}
	return ""
}

func nonEmptyLabels(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			out = append(out, value)
		}
	}
	return out
}

func handleAdminGenresMerge(w http.ResponseWriter, r *http.Request) {
	conn, ok := adminConn(w, r)
	if !ok {
		return
	}
	if !parseURLFormOK(w, r) {
		return
	}
	labels := nonEmptyLabels(postValues(r, "labels"))
	into := strings.TrimSpace(postValue(r, "into"))
	if len(labels) == 0 {
		renderGenresUpdate(w, r, conn, "Nothing was selected, so nothing changed.")
		return
	}
	if into == "" {
		renderGenresUpdate(w, r, conn, "Enter a genre to merge into; nothing changed.")
		return
	}
	covered, err := genres.MergeE(conn, labels, into)
	if err != nil {
		serverError(w, r, "could not update genres", err)
		return
	}
	if covered > 0 {
		if warn := rebuildPoolsAfterGenreChange(conn); warn != "" {
			renderGenresUpdate(w, r, conn, warn)
			return
		}
	}
	msg := ""
	if covered == 0 {
		msg = fmt.Sprintf("Everything selected was already called %s.", genres.Pretty(into))
	} else {
		plural, verb := "", "answers"
		if covered > 1 {
			plural, verb = "s", "answer"
		}
		msg = fmt.Sprintf("%d label%s now %s %s; the station rotations were rebuilt.",
			covered, plural, verb, genres.Pretty(into))
	}
	renderGenresUpdate(w, r, conn, msg)
}

func handleAdminGenresAdd(w http.ResponseWriter, r *http.Request) {
	conn, ok := adminConn(w, r)
	if !ok {
		return
	}
	if !parseURLFormOK(w, r) {
		return
	}
	source := strings.TrimSpace(postValue(r, "source"))
	targetRaw := strings.TrimSpace(postValue(r, "target"))
	if source == "" || targetRaw == "" {
		renderGenresUpdate(w, r, conn, "Enter both a source and a target genre; nothing changed.")
		return
	}
	target := genres.Pretty(targetRaw)
	if genres.Fold(genres.Canonical(source, false)) == genres.Fold(target) {
		renderGenresUpdate(w, r, conn,
			fmt.Sprintf("%s is already called %s; nothing changed.", source, target))
		return
	}
	if err := genres.AddAlias(source, target); err != nil {
		serverError(w, r, "could not update genres", err)
		return
	}
	if warn := rebuildPoolsAfterGenreChange(conn); warn != "" {
		renderGenresUpdate(w, r, conn, warn)
		return
	}
	renderGenresUpdate(w, r, conn,
		fmt.Sprintf("Mapped %s to %s; the station rotations were rebuilt.", source, target))
}

func handleAdminGenresDelete(w http.ResponseWriter, r *http.Request) {
	conn, ok := adminConn(w, r)
	if !ok {
		return
	}
	if !parseURLFormOK(w, r) {
		return
	}
	source := strings.TrimSpace(postValue(r, "source"))
	if source == "" {
		renderGenresUpdate(w, r, conn, "Enter a genre rule to delete; nothing changed.")
		return
	}
	removed, err := genres.RemoveAliasE(source)
	if err != nil {
		serverError(w, r, "could not update genres", err)
		return
	}
	if removed {
		if warn := rebuildPoolsAfterGenreChange(conn); warn != "" {
			renderGenresUpdate(w, r, conn, warn)
			return
		}
	}
	note := ""
	if !removed {
		note = " (there was no such rule)"
	}
	renderGenresUpdate(w, r, conn, fmt.Sprintf("Removed the rule for %s.%s", source, note))
}

func genreTracksContext(conn *sql.DB, labels []string) (map[string]any, error) {
	allLabels, err := store.DistinctLabels(conn)
	if err != nil {
		return nil, fmt.Errorf("distinct labels: %w", err)
	}
	explorer, err := library.LabelExplorer(conn, labels)
	if err != nil {
		return nil, fmt.Errorf("label explorer: %w", err)
	}
	tracks := make([]map[string]any, 0, len(explorer.Tracks))
	for _, track := range explorer.Tracks {
		genreList := track.Genres
		if genreList == nil {
			genreList = []string{}
		}
		tracks = append(tracks, map[string]any{
			"id":     track.ID,
			"artist": track.Artist,
			"album":  track.Album,
			"title":  track.Title,
			"genres": genreList,
		})
	}
	return map[string]any{
		"labels":     labels,
		"all_labels": allLabels,
		"tracks":     tracks,
		"total":      explorer.Total,
		"albums":     explorer.Albums,
	}, nil
}

func renderGenreTracks(w http.ResponseWriter, r *http.Request, conn *sql.DB, labels []string) {
	renderGenreTracksNote(w, r, conn, labels, "")
}

func renderGenreTracksNote(w http.ResponseWriter, r *http.Request, conn *sql.DB, labels []string, warning string) {
	ctx, err := genreTracksContext(conn, labels)
	if err != nil {
		serverError(w, r, "could not load genre tracks", err)
		return
	}
	if warning != "" {
		ctx["warning"] = warning
	}
	renderFragment(w, r, "_genre_tracks.html", ctx)
}

func handleAdminGenresTracks(w http.ResponseWriter, r *http.Request) {
	conn, ok := adminConn(w, r)
	if !ok {
		return
	}
	labels := r.URL.Query()["label"]
	renderGenreTracks(w, r, conn, labels)
}

func handleAdminGenresAssign(w http.ResponseWriter, r *http.Request) {
	conn, ok := adminConn(w, r)
	if !ok {
		return
	}
	if !parseURLFormOK(w, r) {
		return
	}
	tracks := postValues(r, "tracks")
	label := postValue(r, "label")
	labels := postValues(r, "labels")
	name := genres.Pretty(strings.TrimSpace(label))
	if len(tracks) > 0 && name != "" {
		target := genres.Fold(genres.Canonical(name, true))
		match := func(prev string) bool {
			return genres.Fold(genres.Canonical(prev, true)) == target
		}
		if err := store.AssignTrackLabelWithVetoMatch(conn, tracks, name, "manual", match); err != nil {
			serverError(w, r, "could not assign label", err)
			return
		}
		if warn := rebuildPoolsAfterGenreChange(conn); warn != "" {
			renderGenreTracksNote(w, r, conn, labels, warn)
			return
		}
	}
	renderGenreTracks(w, r, conn, labels)
}

func handleAdminGenresUnassign(w http.ResponseWriter, r *http.Request) {
	conn, ok := adminConn(w, r)
	if !ok {
		return
	}
	if !parseURLFormOK(w, r) {
		return
	}
	tracks := postValues(r, "tracks")
	label := postValue(r, "label")
	labels := postValues(r, "labels")
	name := genres.Pretty(strings.TrimSpace(label))
	if len(tracks) > 0 && name != "" {
		if err := store.UnassignTrackLabel(conn, tracks, name); err != nil {
			serverError(w, r, "could not remove label", err)
			return
		}
		if warn := rebuildPoolsAfterGenreChange(conn); warn != "" {
			renderGenreTracksNote(w, r, conn, labels, warn)
			return
		}
	}
	renderGenreTracks(w, r, conn, labels)
}
