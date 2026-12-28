package web

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"

	"github.com/rxavier/spica/internal/auth"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/navidrome"
	"github.com/rxavier/spica/internal/queue"
	"github.com/rxavier/spica/internal/settings"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/subsonic"
)

func navidromeConfigured() bool {
	n, err := settings.NavidromeSettings()
	return err == nil && settings.Configured(n)
}

func navidromeView(n settings.Navidrome, configured bool) map[string]any {
	authMode := n.Auth
	if authMode == "" {
		authMode = settings.AuthAPIKey
	}
	return map[string]any{
		"url":          n.URL,
		"auth":         authMode,
		"username":     n.Username,
		"has_api_key":  n.APIKey != "",
		"has_password": n.Password != "",
		"configured":   configured,
	}
}

type navidromePayload struct {
	URL      string `json:"url"`
	Auth     string `json:"auth"`
	APIKey   string `json:"api_key"`
	Username string `json:"username"`
	Password string `json:"password"`
}

func mergeNavidromePayload(current settings.Navidrome, p navidromePayload) settings.Navidrome {
	cfg := settings.Navidrome{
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
	return settings.NormalizeNavidrome(cfg)
}

func navidromeFormPayload(r *http.Request) navidromePayload {
	return navidromePayload{
		URL:      postValue(r, "url"),
		Auth:     postValue(r, "auth"),
		APIKey:   postValue(r, "api_key"),
		Username: postValue(r, "username"),
		Password: postValue(r, "password"),
	}
}

func settingsPageData(override *settings.Navidrome, errorMsg, notice string) (map[string]any, error) {
	nav, err := settings.NavidromeSettings()
	if err != nil {
		return nil, err
	}
	configured := settings.Configured(nav)
	viewCfg := nav
	if override != nil {
		viewCfg = *override
	}
	view := navidromeView(viewCfg, configured)
	// The placeholder says whether a secret is actually saved, not merely typed
	// into the form that failed validation.
	view["has_api_key"] = nav.APIKey != ""
	view["has_password"] = nav.Password != ""
	data := map[string]any{
		"navidrome":      view,
		"admin_username": auth.CurrentUsername(),
		"configured":     configured,
		"error":          errorMsg,
		"notice":         notice,
		"library_tracks": 0,
	}
	if conn, err := state.Conn(); err == nil {
		if n, err := store.LibrarySize(conn, true); err == nil {
			data["library_tracks"] = n
		}
	}
	return data, nil
}

func renderSettingsPage(w http.ResponseWriter, r *http.Request, status int, override *settings.Navidrome, errorMsg, notice string) {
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
		if q["error"] != "" && errorMsg == "" {
			data["error"] = q["error"]
		}
	}
	renderPage(w, r, status, "admin_settings.html", data)
}

func handleAdminSettings(w http.ResponseWriter, r *http.Request) {
	renderSettingsPage(w, r, http.StatusOK, nil, "", "")
}

func validateNavidromeCandidate(current settings.Navidrome, p navidromePayload) (settings.Navidrome, error) {
	candidate := mergeNavidromePayload(current, p)
	if err := settings.ValidateNavidrome(candidate); err != nil {
		return candidate, err
	}
	return candidate, nil
}

func handleAdminSettingsNavidrome(w http.ResponseWriter, r *http.Request) {
	if !parseURLFormOK(w, r) {
		return
	}
	action := postValue(r, "action")
	if action == "test" {
		handleAdminSettingsNavidromeTest(w, r)
		return
	}
	current, err := settings.NavidromeSettings()
	if err != nil {
		serverError(w, r, "could not load settings", err)
		return
	}
	candidate, err := validateNavidromeCandidate(current, navidromeFormPayload(r))
	if err != nil {
		renderSettingsPage(w, r, http.StatusOK, &candidate, err.Error(), "")
		return
	}
	if _, err := subsonic.TestConnection(r.Context(), candidate); err != nil {
		renderSettingsPage(w, r, http.StatusOK, &candidate, err.Error(), "")
		return
	}
	indexed, counts, pruned, err := reconnectNavidrome(r.Context(), candidate)
	if err != nil {
		renderSettingsPage(w, r, http.StatusOK, &candidate, err.Error(), "")
		return
	}
	log.Printf("web: Navidrome connection saved: %s", rebuildMessage(indexed, counts, pruned))
	redirectTo(w, "/admin/settings?connected=1", http.StatusSeeOther)
}

func handleAdminSettingsNavidromeTest(w http.ResponseWriter, r *http.Request) {
	if !parseURLFormOK(w, r) {
		return
	}
	current, err := settings.NavidromeSettings()
	if err != nil {
		serverError(w, r, "could not load settings", err)
		return
	}
	candidate, err := validateNavidromeCandidate(current, navidromeFormPayload(r))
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
	currentUsername := auth.CurrentUsername()
	username := strings.TrimSpace(postValue(r, "username"))
	if username == "" {
		username = currentUsername
	}
	_, err := auth.ChangeAdmin(postValue(r, "current_password"), username, postValue(r, "new_password"))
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

// reconnectNavidrome persists the new connection, drops queued tracks whose
// embedded auth is now stale, re-pages the library synchronously (rewriting
// pools) and on a first connection queues the initial analysis jobs.
func reconnectNavidrome(ctx context.Context, cfg settings.Navidrome) (navidrome.IndexResult, map[string]int, int, error) {
	conn, err := state.Conn()
	if err != nil {
		return navidrome.IndexResult{}, nil, 0, err
	}
	wasEmpty := false
	if n, err := store.LibrarySize(conn, true); err == nil && n == 0 {
		wasEmpty = true
	}
	if err := settings.SetNavidrome(cfg); err != nil {
		return navidrome.IndexResult{}, nil, 0, err
	}
	if stations, err := state.Stations(); err == nil {
		for _, st := range stations {
			queue.Clear(st)
		}
	}
	logf := func(msg string) { log.Printf("navidrome: %s", msg) }
	indexed, counts, pruned, err := runRebuild(ctx, conn, logf)
	if err != nil {
		return indexed, counts, pruned, fmt.Errorf("connection saved, but re-indexing failed: %w", err)
	}
	if wasEmpty && indexed.Tracks > 0 {
		queueInitialLibraryJobs(conn)
	}
	return indexed, counts, pruned, nil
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

func handleNavidromeSettingsGetAPI(w http.ResponseWriter, r *http.Request) {
	nav, err := settings.NavidromeSettings()
	if err != nil {
		apiServerError(w, r, "could not load settings", err)
		return
	}
	view := navidromeView(nav, settings.Configured(nav))
	writeJSON(w, http.StatusOK, map[string]any{
		"url":          nav.URL,
		"auth":         view["auth"],
		"username":     nav.Username,
		"api_key_set":  nav.APIKey != "",
		"password_set": nav.Password != "",
		"configured":   view["configured"],
	})
}

func decodeNavidromePayload(w http.ResponseWriter, r *http.Request) (navidromePayload, bool) {
	var p navidromePayload
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		fastAPIError(w, http.StatusUnprocessableEntity, "invalid request body")
		return p, false
	}
	return p, true
}

func handleNavidromeSettingsPutAPI(w http.ResponseWriter, r *http.Request) {
	p, ok := decodeNavidromePayload(w, r)
	if !ok {
		return
	}
	current, err := settings.NavidromeSettings()
	if err != nil {
		apiServerError(w, r, "could not load settings", err)
		return
	}
	candidate, err := validateNavidromeCandidate(current, p)
	if err != nil {
		fastAPIError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if _, err := subsonic.TestConnection(r.Context(), candidate); err != nil {
		fastAPIError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	indexed, counts, pruned, err := reconnectNavidrome(r.Context(), candidate)
	if err != nil {
		apiServerError(w, r, "could not reconnect Navidrome", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"navidrome": map[string]any{
			"url":          candidate.URL,
			"auth":         candidate.Auth,
			"username":     candidate.Username,
			"api_key_set":  candidate.APIKey != "",
			"password_set": candidate.Password != "",
			"configured":   true,
		},
		"rebuild": map[string]any{
			"tracks":  indexed.Tracks,
			"pools":   counts,
			"pruned":  pruned,
			"changed": indexed.Changed,
			"failed":  indexed.Failed,
		},
	})
}

func handleNavidromeSettingsTestAPI(w http.ResponseWriter, r *http.Request) {
	p, ok := decodeNavidromePayload(w, r)
	if !ok {
		return
	}
	current, err := settings.NavidromeSettings()
	if err != nil {
		apiServerError(w, r, "could not load settings", err)
		return
	}
	candidate, err := validateNavidromeCandidate(current, p)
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
	writeJSON(w, http.StatusOK, map[string]any{
		"username": auth.CurrentUsername(),
	})
}

func handleAdminSettingsPutAPI(w http.ResponseWriter, r *http.Request) {
	var p struct {
		CurrentPassword string `json:"current_password"`
		Username        string `json:"username"`
		NewPassword     string `json:"new_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		fastAPIError(w, http.StatusUnprocessableEntity, "invalid request body")
		return
	}
	username := strings.TrimSpace(p.Username)
	if username == "" {
		username = auth.CurrentUsername()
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
