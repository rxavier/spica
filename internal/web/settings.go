package web

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/rxavier/spica/internal/auth"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/library"
	"github.com/rxavier/spica/internal/mixer"
	"github.com/rxavier/spica/internal/queue"
	"github.com/rxavier/spica/internal/settings"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/stationruntime"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/subsonic"
)

func subsonicConfigured() (bool, error) {
	n, err := settings.SubsonicSettings()
	if err != nil {
		return false, err
	}
	return settings.Configured(n), nil
}

func subsonicAPIFields(n settings.Subsonic, configured bool) map[string]any {
	authMode := n.Auth
	if authMode == "" {
		authMode = settings.AuthAPIKey
	}
	return map[string]any{
		"url":          n.URL,
		"auth":         authMode,
		"username":     n.Username,
		"api_key_set":  n.APIKey != "",
		"password_set": n.Password != "",
		"configured":   configured,
	}
}

func subsonicView(n settings.Subsonic, configured bool) map[string]any {
	v := subsonicAPIFields(n, configured)
	v["has_api_key"] = v["api_key_set"]
	v["has_password"] = v["password_set"]
	return v
}

type subsonicPayload struct {
	URL      string `json:"url"`
	Auth     string `json:"auth"`
	APIKey   string `json:"api_key"`
	Username string `json:"username"`
	Password string `json:"password"`
}

func mergeSubsonicPayload(current settings.Subsonic, p subsonicPayload) settings.Subsonic {
	cfg := settings.Subsonic{
		URL:  strings.TrimSpace(p.URL),
		Auth: strings.ToLower(strings.TrimSpace(p.Auth)),
	}
	if cfg.URL == "" {
		cfg.URL = current.URL
	}
	if cfg.Auth == "" {
		cfg.Auth = current.Auth
	}
	if cfg.Auth == "" {
		cfg.Auth = settings.AuthAPIKey
	}
	switch cfg.Auth {
	case settings.AuthAPIKey:
		cfg.APIKey = strings.TrimSpace(p.APIKey)
		if cfg.APIKey == "" && current.Auth == settings.AuthAPIKey {
			cfg.APIKey = current.APIKey
		}
	case settings.AuthPassword:
		cfg.Username = strings.TrimSpace(p.Username)
		if cfg.Username == "" && current.Auth == settings.AuthPassword {
			cfg.Username = current.Username
		}
		cfg.Password = p.Password
		if cfg.Password == "" && current.Auth == settings.AuthPassword {
			cfg.Password = current.Password
		}
	}
	return settings.NormalizeSubsonic(cfg)
}

func subsonicFormPayload(r *http.Request) subsonicPayload {
	return subsonicPayload{
		URL:      postValue(r, "url"),
		Auth:     postValue(r, "auth"),
		APIKey:   postValue(r, "api_key"),
		Username: postValue(r, "username"),
		Password: postValue(r, "password"),
	}
}

func settingsPageData(override *settings.Subsonic, errorMsg, notice string) (map[string]any, error) {
	nav, err := settings.SubsonicSettings()
	if err != nil {
		return nil, err
	}
	configured := settings.Configured(nav)
	viewCfg := nav
	if override != nil {
		viewCfg = *override
	}
	view := subsonicView(viewCfg, configured)
	// The placeholder says whether a secret is actually saved, not merely typed
	// into the form that failed validation.
	view["has_api_key"] = nav.APIKey != ""
	view["has_password"] = nav.Password != ""
	lbToken, err := settings.ListenBrainzToken()
	if err != nil {
		return nil, err
	}
	username, err := auth.CurrentUsername()
	if err != nil {
		return nil, err
	}
	conn, err := state.Conn()
	if err != nil {
		return nil, fmt.Errorf("load index: %w", err)
	}
	libraryTracks, err := store.LibrarySize(conn, true)
	if err != nil {
		return nil, fmt.Errorf("library size: %w", err)
	}
	data := map[string]any{
		"subsonic":       view,
		"listenbrainz":   map[string]any{"token_set": lbToken != ""},
		"admin_username": username,
		"configured":     configured,
		"tested":         override != nil && errorMsg == "" && notice != "",
		"error":          errorMsg,
		"notice":         notice,
		"library_tracks": libraryTracks,
	}
	return data, nil
}

func renderSettingsPage(w http.ResponseWriter, r *http.Request, status int, override *settings.Subsonic, errorMsg, notice string) {
	data, err := settingsPageData(override, errorMsg, notice)
	if err != nil {
		serverError(w, r, "could not load settings", err)
		return
	}
	if q := queryMap(r); q != nil {
		data["query"] = q
		if q["connected"] == "1" {
			data["connected"] = true
		}
		if q["setup"] == "1" {
			data["setup"] = true
		}
		if q["saved"] == "admin" {
			data["saved_admin"] = true
		}
		if q["saved"] == "listenbrainz" {
			data["saved_listenbrainz"] = true
		}
		if q["saved"] == "listenbrainz_removed" {
			data["saved_listenbrainz_removed"] = true
		}
	}
	renderPage(w, r, status, "admin_settings.html", data)
}

func handleAdminSettings(w http.ResponseWriter, r *http.Request) {
	renderSettingsPage(w, r, http.StatusOK, nil, "", "")
}

func validateSubsonicCandidate(current settings.Subsonic, p subsonicPayload) (settings.Subsonic, error) {
	candidate := mergeSubsonicPayload(current, p)
	if err := settings.ValidateSubsonic(candidate); err != nil {
		return candidate, err
	}
	return candidate, nil
}

func handleAdminSettingsSubsonic(w http.ResponseWriter, r *http.Request) {
	if !parseURLFormOK(w, r) {
		return
	}
	action := postValue(r, "action")
	if action == "test" {
		testSubsonicForm(w, r)
		return
	}
	current, err := settings.SubsonicSettings()
	if err != nil {
		serverError(w, r, "could not load settings", err)
		return
	}
	candidate, err := validateSubsonicCandidate(current, subsonicFormPayload(r))
	if err != nil {
		renderSettingsPage(w, r, http.StatusOK, &candidate, err.Error(), "")
		return
	}
	if _, err := subsonic.TestConnection(r.Context(), candidate); err != nil {
		renderSettingsPage(w, r, http.StatusOK, &candidate, err.Error(), "")
		return
	}
	indexed, counts, pruned, err := reconnectSubsonic(r.Context(), candidate)
	if err != nil {
		renderSettingsPage(w, r, http.StatusOK, &candidate, err.Error(), "")
		return
	}
	log.Printf("web: Subsonic server connection saved: %s", rebuildMessage(indexed, counts, pruned))
	redirectTo(w, "/admin/settings?connected=1", http.StatusSeeOther)
}

func handleAdminSettingsListenBrainz(w http.ResponseWriter, r *http.Request) {
	if !parseURLFormOK(w, r) {
		return
	}
	current, err := settings.ListenBrainzToken()
	if err != nil {
		serverError(w, r, "could not load settings", err)
		return
	}
	token := strings.TrimSpace(postValue(r, "token"))
	if postValue(r, "action") == "clear" {
		token = ""
	} else if token == "" {
		token = current
	}
	changed, err := settings.SetListenBrainzToken(token)
	if err != nil {
		renderSettingsPage(w, r, http.StatusOK, nil, err.Error(), "")
		return
	}
	if changed {
		restoreToken := func() {
			if _, rerr := settings.SetListenBrainzToken(current); rerr != nil {
				log.Printf("web: restore previous ListenBrainz token: %v", rerr)
			}
		}
		conn, err := state.Conn()
		if err != nil {
			restoreToken()
			serverError(w, r, "could not load index", err)
			return
		}
		tracks, err := store.LibrarySize(conn, true)
		if err != nil {
			restoreToken()
			serverError(w, r, "could not count the library", err)
			return
		}
		if tracks > 0 {
			denominator := store.ArtistDenominatorTotal
			if token != "" {
				denominator = store.ArtistDenominatorPeak
			}
			if err := store.ResetArtistPopularity(conn, denominator); err != nil {
				restoreToken()
				serverError(w, r, "could not reset popularity figures", err)
				return
			}
			if _, err := jobs.Create(conn, "popularity"); err != nil {
				restoreToken()
				serverError(w, r, "could not queue the popularity refresh", err)
				return
			}
		}
	}
	saved := "listenbrainz"
	if token == "" {
		saved = "listenbrainz_removed"
	}
	q := url.Values{"saved": {saved}}
	if postValue(r, "setup") == "1" {
		q.Set("setup", "1")
	}
	redirectTo(w, "/admin/settings?"+q.Encode(), http.StatusSeeOther)
}

func testSubsonicForm(w http.ResponseWriter, r *http.Request) {
	current, err := settings.SubsonicSettings()
	if err != nil {
		serverError(w, r, "could not load settings", err)
		return
	}
	candidate, err := validateSubsonicCandidate(current, subsonicFormPayload(r))
	if err != nil {
		renderSettingsPage(w, r, http.StatusOK, &candidate, err.Error(), "")
		return
	}
	info, err := subsonic.TestConnection(r.Context(), candidate)
	if err != nil {
		renderSettingsPage(w, r, http.StatusOK, &candidate, err.Error(), "")
		return
	}
	renderSettingsPage(w, r, http.StatusOK, &candidate, "", connectionNotice(info))
}

func connectionNotice(info subsonic.ServerInfo) string {
	name := info.Type
	if name == "" {
		name = "the server"
	}
	switch {
	case name == "navidrome" && info.ServerVersion != "":
		return fmt.Sprintf("Connected to Navidrome %s.", info.ServerVersion)
	case info.ServerVersion != "":
		return fmt.Sprintf("Connected to %s %s.", name, info.ServerVersion)
	default:
		return "Connection works."
	}
}

func handleAdminSettingsAdmin(w http.ResponseWriter, r *http.Request) {
	if !parseURLFormOK(w, r) {
		return
	}
	currentUsername, err := auth.CurrentUsername()
	if err != nil {
		serverError(w, r, "could not load settings", err)
		return
	}
	username := strings.TrimSpace(postValue(r, "username"))
	if username == "" {
		username = currentUsername
	}
	_, err = auth.ChangeAdmin(postValue(r, "current_password"), username, postValue(r, "new_password"))
	if err != nil {
		renderSettingsPage(w, r, http.StatusOK, nil, err.Error(), "")
		return
	}
	token, err := auth.Issue()
	if err != nil {
		http.Error(w, "admin session unavailable", http.StatusInternalServerError)
		return
	}
	setAdminCookie(w, r, token)
	redirectTo(w, "/admin/settings?saved=admin", http.StatusSeeOther)
}

// reconnectSubsonic persists the new connection, re-pages the library
// synchronously (rewriting pools), then drops queued tracks whose embedded auth
// is now stale. A failed rebuild restores the previous connection. Once a
// library is indexed, the initial analysis jobs are queued if none have ever
// been queued for this installation.
var subsonicReconnectMu sync.Mutex

func reconnectSubsonic(ctx context.Context, cfg settings.Subsonic) (library.IndexResult, map[string]int, int, error) {
	subsonicReconnectMu.Lock()
	defer subsonicReconnectMu.Unlock()
	conn, err := state.Conn()
	if err != nil {
		return library.IndexResult{}, nil, 0, err
	}
	previous, err := settings.SubsonicSettings()
	if err != nil {
		return library.IndexResult{}, nil, 0, err
	}
	if err := settings.SetSubsonic(cfg); err != nil {
		return library.IndexResult{}, nil, 0, err
	}
	logf := func(msg string) { log.Printf("subsonic: %s", msg) }
	indexed, counts, pruned, err := runRebuild(ctx, conn, logf)
	if err != nil {
		firstErr := err
		if restoreErr := settings.Update(func(f *settings.File) error {
			f.Subsonic = previous
			return nil
		}); restoreErr != nil {
			log.Printf("web: restore previous Subsonic settings: %v", restoreErr)
		}
		if _, _, _, restoreErr := runRebuild(ctx, conn, logf); restoreErr != nil {
			log.Printf("web: re-index with restored connection failed: %v", restoreErr)
			return indexed, counts, pruned, fmt.Errorf(
				"re-indexing failed; the connection was not saved, and the library index may reflect the trial connection (restore rebuild failed: %v): %w",
				restoreErr, firstErr)
		}
		return indexed, counts, pruned, fmt.Errorf("re-indexing failed; the connection was not saved: %w", firstErr)
	}
	stations, err := state.Stations()
	if err != nil {
		log.Printf("web: load stations to clear stale queues: %v", err)
	} else {
		for _, st := range stations {
			unlock := state.LockStation(st.ID)
			if mgr := stationruntime.DefaultManager(); mgr != nil && mgr.Runtime(st.ID) != nil {
				if err := mgr.ReplaceNext(st.ID); err != nil {
					log.Printf("web: replace queued next for %s: %v", st.ID, err)
				}
			} else {
				if !mixer.ClearWaiting(st) {
					log.Printf("web: clear mixer waiting requests for %s failed", st.ID)
				}
			}
			if err := queue.Clear(st); err != nil {
				log.Printf("web: clear queue for %s: %v", st.ID, err)
			}
			unlock()
		}
	}
	if indexed.Tracks > 0 {
		queued, err := initialJobsPresent(conn)
		if err != nil {
			log.Printf("web: check initial analysis jobs: %v", err)
		} else if !queued {
			queueInitialLibraryJobs(conn)
		}
	}
	return indexed, counts, pruned, nil
}

func initialJobsPresent(conn *sql.DB) (bool, error) {
	var n int
	err := conn.QueryRow(
		`SELECT COUNT(*) FROM jobs WHERE kind IN ('years','musicbrainz','popularity','analysis')`,
	).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func queueInitialLibraryJobs(conn *sql.DB) {
	for _, kind := range []string{"years", "musicbrainz", "popularity"} {
		if _, err := jobs.Create(conn, kind); err != nil {
			log.Printf("web: queue initial %s job: %v", kind, err)
		}
	}
	if config.Analysis {
		if _, err := jobs.Create(conn, "analysis"); err != nil {
			log.Printf("web: queue initial analysis job: %v", err)
		}
	}
}

func handleSubsonicSettingsGetAPI(w http.ResponseWriter, r *http.Request) {
	nav, err := settings.SubsonicSettings()
	if err != nil {
		apiServerError(w, r, "could not load settings", err)
		return
	}
	writeJSON(w, http.StatusOK, subsonicAPIFields(nav, settings.Configured(nav)))
}

func decodeSubsonicPayload(w http.ResponseWriter, r *http.Request) (subsonicPayload, bool) {
	var p subsonicPayload
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		fastAPIError(w, http.StatusUnprocessableEntity, "invalid request body")
		return p, false
	}
	return p, true
}

func handleSubsonicSettingsPutAPI(w http.ResponseWriter, r *http.Request) {
	p, ok := decodeSubsonicPayload(w, r)
	if !ok {
		return
	}
	current, err := settings.SubsonicSettings()
	if err != nil {
		apiServerError(w, r, "could not load settings", err)
		return
	}
	candidate, err := validateSubsonicCandidate(current, p)
	if err != nil {
		fastAPIError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if _, err := subsonic.TestConnection(r.Context(), candidate); err != nil {
		fastAPIError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	indexed, counts, pruned, err := reconnectSubsonic(r.Context(), candidate)
	if err != nil {
		apiServerError(w, r, "could not reconnect the Subsonic server", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"subsonic": subsonicAPIFields(candidate, true),
		"rebuild": map[string]any{
			"tracks":  indexed.Tracks,
			"pools":   counts,
			"pruned":  pruned,
			"changed": indexed.Changed,
			"failed":  indexed.Failed,
		},
	})
}

func handleSubsonicSettingsTestAPI(w http.ResponseWriter, r *http.Request) {
	p, ok := decodeSubsonicPayload(w, r)
	if !ok {
		return
	}
	current, err := settings.SubsonicSettings()
	if err != nil {
		apiServerError(w, r, "could not load settings", err)
		return
	}
	candidate, err := validateSubsonicCandidate(current, p)
	if err != nil {
		fastAPIError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	info, err := subsonic.TestConnection(r.Context(), candidate)
	if err != nil {
		fastAPIError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"server": map[string]any{
			"type":           info.Type,
			"version":        info.Version,
			"server_version": info.ServerVersion,
			"open_subsonic":  info.OpenSubsonic,
			"api_key_auth":   info.APIKeyAuth,
		},
	})
}

func handleAdminSettingsGetAPI(w http.ResponseWriter, r *http.Request) {
	username, err := auth.CurrentUsername()
	if err != nil {
		apiServerError(w, r, "could not load settings", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"username": username,
	})
}

func handleAdminSettingsPutAPI(w http.ResponseWriter, r *http.Request) {
	var p struct {
		CurrentPassword string `json:"current_password"`
		Username        string `json:"username"`
		NewPassword     string `json:"new_password"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		fastAPIError(w, http.StatusUnprocessableEntity, "invalid request body")
		return
	}
	username := strings.TrimSpace(p.Username)
	if username == "" {
		currentUsername, err := auth.CurrentUsername()
		if err != nil {
			apiServerError(w, r, "could not load settings", err)
			return
		}
		username = currentUsername
	}
	newUsername, err := auth.ChangeAdmin(p.CurrentPassword, username, p.NewPassword)
	if err != nil {
		fastAPIError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	token, err := auth.Issue()
	if err != nil {
		apiServerError(w, r, "could not issue admin session", err)
		return
	}
	setAdminCookie(w, r, token)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "username": newUsername})
}
