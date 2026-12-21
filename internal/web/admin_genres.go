package web

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/rxavier/spica/internal/genres"
	"github.com/rxavier/spica/internal/navidrome"
	"github.com/rxavier/spica/internal/pool"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/store"
)

func genresPageRedirect(w http.ResponseWriter, message string) {
	q := url.Values{}
	q.Set("msg", message)
	redirectTo(w, "/admin/genres?"+q.Encode(), http.StatusSeeOther)
}

func adminGenresContext(conn *sql.DB, msg string) map[string]any {
	untagged, _ := store.UntaggedCount(conn)
	counts := genreCounts(conn)
	operator := genres.OperatorAliases()
	total, _ := store.LibrarySize(conn, false)
	return map[string]any{
		"msg":           msg,
		"untagged":      untagged,
		"counts":        counts,
		"operator":      operator,
		"builtin_count": len(genres.Builtin),
		"total_tracks":  total,
	}
}

func isHTMXRequest(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("HX-Request")), "true")
}

func renderGenresUpdate(w http.ResponseWriter, r *http.Request, conn *sql.DB, msg string) {
	ctx := adminGenresContext(conn, msg)
	if isHTMXRequest(r) {
		renderFragment(w, r, "_genre_admin.html", ctx)
		return
	}
	genresPageRedirect(w, msg)
}

func handleAdminGenres(w http.ResponseWriter, r *http.Request) {
	conn, err := state.Conn()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	msg := queryFirst(r, "msg")
	merged := queryFirst(r, "merged")
	into := queryFirst(r, "into")
	if msg == "" && merged != "" && into != "" {
		msg = fmt.Sprintf("Merged %s label(s) into %s; the station rotations were rebuilt.", merged, into)
	}
	renderPage(w, r, http.StatusOK, "admin_genres.html", adminGenresContext(conn, msg))
}

func rebuildPoolsAfterGenreChange(w http.ResponseWriter, conn *sql.DB) bool {
	stations, err := state.Stations()
	if err != nil {
		http.Error(w, "could not load stations: "+err.Error(), http.StatusInternalServerError)
		return false
	}
	if _, err := pool.WritePools(conn, stations, func(string) {}); err != nil {
		http.Error(w, "could not rebuild pools: "+err.Error(), http.StatusInternalServerError)
		return false
	}
	return true
}

func handleAdminGenresMerge(w http.ResponseWriter, r *http.Request) {
	conn, err := state.Conn()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := parseURLForm(r); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	labels := postValues(r, "labels")
	into := postValue(r, "into")
	covered := 0
	if len(labels) > 0 && strings.TrimSpace(into) != "" {
		covered, err = genres.MergeE(conn, labels, into)
		if err != nil {
			http.Error(w, "could not update genres: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if covered > 0 && !rebuildPoolsAfterGenreChange(w, conn) {
			return
		}
	}
	msg := ""
	if len(labels) == 0 {
		msg = "Nothing was selected, so nothing changed."
	} else if covered == 0 {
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
	conn, err := state.Conn()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := parseURLForm(r); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	source := postValue(r, "source")
	target := postValue(r, "target")
	if _, err := genres.MergeE(conn, []string{source}, target); err != nil {
		http.Error(w, "could not update genres: "+err.Error(), http.StatusInternalServerError)
		return
	}
	renderGenresUpdate(w, r, conn, fmt.Sprintf("Mapped %s to %s.", source, genres.Pretty(target)))
}

func handleAdminGenresDelete(w http.ResponseWriter, r *http.Request) {
	conn, err := state.Conn()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := parseURLForm(r); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	source := postValue(r, "source")
	removed := genres.RemoveAlias(source)
	if removed && !rebuildPoolsAfterGenreChange(w, conn) {
		return
	}
	note := ""
	if !removed {
		note = " (there was no such rule)"
	}
	renderGenresUpdate(w, r, conn, fmt.Sprintf("Removed the rule for %s.%s", source, note))
}

func genreTracksContext(conn *sql.DB, labels []string) map[string]any {
	allLabels, _ := store.DistinctLabels(conn)
	explorer, _ := navidrome.LabelExplorer(conn, labels)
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
	}
}

func handleAdminGenresTracks(w http.ResponseWriter, r *http.Request) {
	conn, err := state.Conn()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	labels := r.URL.Query()["label"]
	renderFragment(w, r, "_genre_tracks.html", genreTracksContext(conn, labels))
}

func handleAdminGenresAssign(w http.ResponseWriter, r *http.Request) {
	conn, err := state.Conn()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := parseURLForm(r); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	tracks := postValues(r, "tracks")
	label := postValue(r, "label")
	labels := postValues(r, "labels")
	name := genres.Pretty(strings.TrimSpace(label))
	if len(tracks) > 0 && name != "" {
		pairs := make([]store.LabelPair, 0, len(tracks))
		for _, trackID := range tracks {
			pairs = append(pairs, store.LabelPair{TrackID: trackID, Label: name})
		}
		if err := store.InsertLabels(conn, pairs, "manual"); err != nil {
			http.Error(w, "could not assign label: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if !rebuildPoolsAfterGenreChange(w, conn) {
			return
		}
	}
	renderFragment(w, r, "_genre_tracks.html", genreTracksContext(conn, labels))
}

func handleAdminGenresUnassign(w http.ResponseWriter, r *http.Request) {
	conn, err := state.Conn()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := parseURLForm(r); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	tracks := postValues(r, "tracks")
	label := postValue(r, "label")
	labels := postValues(r, "labels")
	name := genres.Pretty(strings.TrimSpace(label))
	if len(tracks) > 0 && name != "" {
		pairs := make([]store.LabelPair, 0, len(tracks))
		for _, trackID := range tracks {
			pairs = append(pairs, store.LabelPair{TrackID: trackID, Label: name})
		}
		if err := store.WithTx(conn, func(tx *sql.Tx) error {
			if err := store.VetoLabelsTx(tx, pairs); err != nil {
				return err
			}
			return store.DeleteLabelsForTracksTx(tx, tracks, name)
		}); err != nil {
			http.Error(w, "could not remove label: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if !rebuildPoolsAfterGenreChange(w, conn) {
			return
		}
	}
	renderFragment(w, r, "_genre_tracks.html", genreTracksContext(conn, labels))
}
