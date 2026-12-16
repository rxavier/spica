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
	untagged, _ := store.UntaggedCount(conn)
	counts := genreCounts(conn)
	operator := genres.OperatorAliases()
	total, _ := store.LibrarySize(conn, false)
	renderPage(w, r, http.StatusOK, "admin_genres.html", map[string]any{
		"msg":           msg,
		"untagged":      untagged,
		"counts":        counts,
		"operator":      operator,
		"builtin_count": len(genres.Builtin),
		"total_tracks":  total,
	})
}

func handleAdminGenresMerge(w http.ResponseWriter, r *http.Request) {
	conn, err := state.Conn()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	parseURLForm(r)
	labels := postValues(r, "labels")
	into := postValue(r, "into")
	relabel := postValue(r, "relabel")
	covered := 0
	if len(labels) > 0 && strings.TrimSpace(into) != "" {
		var err error
		covered, err = genres.MergeE(conn, labels, into, relabel != "")
		if err != nil {
			http.Error(w, "could not update genres: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if covered > 0 {
			if stations, err := state.Stations(); err == nil {
				pool.WritePools(conn, stations, func(string) {})
			}
		}
	}
	if len(labels) == 0 {
		genresPageRedirect(w, "Nothing was selected, so nothing changed.")
		return
	}
	if covered == 0 {
		genresPageRedirect(w, fmt.Sprintf("Everything selected was already called %s.", genres.Pretty(into)))
		return
	}
	verb := "now answers"
	if relabel != "" {
		verb = "relabelled and folded into"
	}
	plural := ""
	if covered > 1 {
		plural = "s"
	}
	genresPageRedirect(w, fmt.Sprintf("%d label%s %s %s; the station rotations were rebuilt.",
		covered, plural, verb, genres.Pretty(into)))
}

func handleAdminGenresAdd(w http.ResponseWriter, r *http.Request) {
	conn, err := state.Conn()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	parseURLForm(r)
	source := postValue(r, "source")
	target := postValue(r, "target")
	if _, err := genres.MergeE(conn, []string{source}, target, false); err != nil {
		http.Error(w, "could not update genres: "+err.Error(), http.StatusInternalServerError)
		return
	}
	genresPageRedirect(w, fmt.Sprintf("Mapped %s to %s.", source, genres.Pretty(target)))
}

func handleAdminGenresDelete(w http.ResponseWriter, r *http.Request) {
	conn, err := state.Conn()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	parseURLForm(r)
	source := postValue(r, "source")
	removed := genres.RemoveAlias(source)
	if removed {
		if stations, err := state.Stations(); err == nil {
			pool.WritePools(conn, stations, func(string) {})
		}
	}
	note := ""
	if !removed {
		note = " (there was no such rule)"
	}
	genresPageRedirect(w, fmt.Sprintf("Removed the rule for %s.%s", source, note))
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
	parseURLForm(r)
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
		if stations, err := state.Stations(); err == nil {
			pool.WritePools(conn, stations, func(string) {})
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
	parseURLForm(r)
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
		if stations, err := state.Stations(); err == nil {
			pool.WritePools(conn, stations, func(string) {})
		}
	}
	renderFragment(w, r, "_genre_tracks.html", genreTracksContext(conn, labels))
}
