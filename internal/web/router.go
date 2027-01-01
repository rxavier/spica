package web

import (
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"strings"

	"github.com/rxavier/spica/internal/auth"
)

type cacheWriter struct {
	http.ResponseWriter
	r     *http.Request
	wrote bool
}

func (c *cacheWriter) applyCachePolicy() {
	ctype := c.Header().Get("Content-Type")
	path := c.r.URL.Path
	if strings.HasPrefix(ctype, "text/html") ||
		(strings.HasPrefix(path, "/static/") &&
			(strings.HasSuffix(path, ".js") || strings.HasSuffix(path, ".css"))) {
		c.Header().Set("Cache-Control", "no-store")
	}
}

func (c *cacheWriter) WriteHeader(status int) {
	if c.wrote {
		return
	}
	c.wrote = true
	c.applyCachePolicy()
	c.ResponseWriter.WriteHeader(status)
}

func (c *cacheWriter) Write(p []byte) (int, error) {
	if !c.wrote {
		c.WriteHeader(http.StatusOK)
	}
	return c.ResponseWriter.Write(p)
}

func (c *cacheWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (c *cacheWriter) Unwrap() http.ResponseWriter {
	return c.ResponseWriter
}

// cacheControl applies the no-store policy to HTML and JS/CSS assets.
func cacheControl(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cw := &cacheWriter{ResponseWriter: w, r: r}
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("web: panic serving %s %s: %v", r.Method, r.URL.Path, rec)
				if !cw.wrote {
					http.Error(cw, "internal server error", http.StatusInternalServerError)
				}
			}
		}()
		next.ServeHTTP(cw, r)
	})
}

func isUnsafeMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// sameOriginRequest rejects browser cross-site unsafe requests. Browsers send
// Origin/Sec-Fetch-Site on cross-site form/fetch POSTs; non-browser API clients
// that send neither header are allowed (they cannot ride an ambient cookie
// cross-site without the browser attaching it).
func sameOriginRequest(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" &&
		site != "same-origin" && site != "none" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

// requireAdmin gates the admin subtree: API calls get a JSON 401, pages
// redirect to login on GET and get a 401 on writes. Unsafe requests must also
// be same-origin.
func requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth.IsAdmin(r) {
			if isUnsafeMethod(r.Method) && !sameOriginRequest(r) {
				if strings.HasPrefix(r.URL.Path, "/admin/api/") {
					fastAPIError(w, http.StatusForbidden, "cross-site request rejected")
				} else {
					http.Error(w, "cross-site request rejected", http.StatusForbidden)
				}
				return
			}
			renewAdminCookie(w, r)
			next.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/admin/api/") {
			fastAPIError(w, http.StatusUnauthorized, "admin login required")
			return
		}
		if r.Header.Get("HX-Request") == "true" {
			w.Header().Set("HX-Redirect", "/admin/login")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if !auth.RequireAdminPage(w, r) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Handler returns the complete web surface in one mux, with the cache-control
// middleware applied. Public routes are registered on the root mux; everything
// under /admin/ goes through one auth gate.
func Handler() http.Handler {
	mux := http.NewServeMux()

	// Listener pages and fragments.
	mux.HandleFunc("GET /{$}", handleIndex)
	mux.HandleFunc("GET /s/{station_id}", handleStationPage)
	mux.HandleFunc("GET /s/{station_id}/body", handleStationBody)
	mux.HandleFunc("GET /s/{station_id}/live", handleStationLive)
	mux.HandleFunc("GET /s/{station_id}/history", handleStationHistory)
	mux.HandleFunc("GET /s/{station_id}/streaminfo.json", handleStationStreamInfo)
	mux.HandleFunc("GET /s/{station_id}/state", handleStationState)
	mux.HandleFunc("POST /s/{station_id}/hear", handleHear)
	mux.HandleFunc("POST /s/{station_id}/stop", handleStop)
	mux.HandleFunc("POST /s/{station_id}/start", handleStationStart)

	// Stream relay.
	mux.HandleFunc("GET /listen/{station_id}", handleListen)
	mux.HandleFunc("OPTIONS /listen/{station_id}", handleListenOptions)
	mux.HandleFunc("GET /listen/{station_id}/{codec}", handleListenCodec)
	mux.HandleFunc("OPTIONS /listen/{station_id}/{codec}", handleListenOptions)

	// Playlists, logos and cover art.
	mux.HandleFunc("GET /stations.m3u", handleAllPlaylist)
	mux.HandleFunc("GET /stations.xspf", handleAllPlaylistXSPF)
	mux.HandleFunc("GET /logo/{file}", handleLogo)
	mux.HandleFunc("GET /art/{album_id}", handleArt)
	mux.HandleFunc("GET /{file}", handleMediaFile)

	// Read-only compatibility API and liveness.
	mux.HandleFunc("GET /api/nowplaying", handleNowPlayingAll)
	mux.HandleFunc("GET /api/nowplaying/{station_id}", handleNowPlayingStation)
	mux.HandleFunc("GET /health", handleHealth)

	// Login, first-run setup and logout are the only public admin paths.
	limiter := newLoginLimiter()
	mux.HandleFunc("GET /admin/login", handleLoginForm)
	mux.HandleFunc("POST /admin/login", func(w http.ResponseWriter, r *http.Request) {
		handleLogin(w, r, limiter)
	})
	mux.HandleFunc("POST /admin/setup", func(w http.ResponseWriter, r *http.Request) {
		handleSetup(w, r, limiter)
	})
	mux.HandleFunc("POST /admin/logout", handleLogout)

	// Operator console and process API: one fail-closed subtree.
	adminMux := http.NewServeMux()
	adminMux.HandleFunc("GET /admin/jobs", handleAdminJobsPage)
	adminMux.HandleFunc("GET /admin/jobs/recent", handleAdminJobsRecent)
	adminMux.HandleFunc("POST /admin/jobs", handleAdminJobsCreate)
	adminMux.HandleFunc("POST /admin/rebuild", handleAdminRebuild)
	adminMux.HandleFunc("POST /admin/reload", handleAdminReload)
	adminMux.HandleFunc("GET /admin/settings", handleAdminSettings)
	adminMux.HandleFunc("POST /admin/settings/subsonic", handleAdminSettingsSubsonic)
	adminMux.HandleFunc("POST /admin/settings/listenbrainz", handleAdminSettingsListenBrainz)
	adminMux.HandleFunc("POST /admin/settings/admin", handleAdminSettingsAdmin)
	adminMux.HandleFunc("GET /admin/partials/stations", handleStationListFragment)
	adminMux.HandleFunc("GET /admin/stations", handleAdminStations)
	adminMux.HandleFunc("POST /admin/new-station", handleAdminStationCreate)
	adminMux.HandleFunc("GET /admin/stations/{station_id}/queue", handleStationQueueFragment)
	adminMux.HandleFunc("GET /admin/stations/{station_id}/library", handleAdminStationLibraryGet)
	adminMux.HandleFunc("POST /admin/stations/{station_id}/library", handleAdminStationLibraryAction)
	adminMux.HandleFunc("POST /admin/stations/{station_id}/library/options", handleAdminStationLibraryOptions)
	adminMux.HandleFunc("GET /admin/stations/{station_id}", handleAdminStationForm)
	adminMux.HandleFunc("POST /admin/stations/{station_id}", handleAdminStationSave)
	adminMux.HandleFunc("POST /admin/stations/{station_id}/copy", handleAdminStationCopy)
	adminMux.HandleFunc("POST /admin/stations/{station_id}/logo", handleAdminStationLogo)
	adminMux.HandleFunc("POST /admin/stations/{station_id}/delete", handleAdminStationDelete)
	adminMux.HandleFunc("POST /admin/stations/{station_id}/control", handleStationControl)
	adminMux.HandleFunc("GET /admin/genres", handleAdminGenres)
	adminMux.HandleFunc("POST /admin/genres/merge", handleAdminGenresMerge)
	adminMux.HandleFunc("POST /admin/genres/add", handleAdminGenresAdd)
	adminMux.HandleFunc("POST /admin/genres/delete", handleAdminGenresDelete)
	adminMux.HandleFunc("POST /admin/genres/unassign", handleAdminGenresUnassign)
	adminMux.HandleFunc("GET /admin/genres/tracks", handleAdminGenresTracks)
	adminMux.HandleFunc("POST /admin/genres/assign", handleAdminGenresAssign)

	// JSON operator API.
	adminMux.HandleFunc("GET /admin/api/status", handleStatus)
	adminMux.HandleFunc("POST /admin/api/pick/{station_id}", handleForcePick)
	adminMux.HandleFunc("POST /admin/api/skip/{station_id}", handleSkipNow)
	adminMux.HandleFunc("POST /admin/api/directive/{station_id}", handleSetDirective)
	adminMux.HandleFunc("POST /admin/api/rebuild", handleRebuild)
	adminMux.HandleFunc("POST /admin/api/liq", handleLiq)
	adminMux.HandleFunc("POST /admin/api/enrich", handleEnrich)
	adminMux.HandleFunc("GET /admin/api/genres", handleGenresAPI)
	adminMux.HandleFunc("GET /admin/api/aliases", handleAliases)
	adminMux.HandleFunc("GET /admin/api/coverage", handleCoverage)
	adminMux.HandleFunc("POST /admin/api/jobs", handleJobsCreate)
	adminMux.HandleFunc("GET /admin/api/jobs", handleJobsList)
	adminMux.HandleFunc("GET /admin/api/settings/subsonic", handleSubsonicSettingsGetAPI)
	adminMux.HandleFunc("PUT /admin/api/settings/subsonic", handleSubsonicSettingsPutAPI)
	adminMux.HandleFunc("POST /admin/api/settings/subsonic/test", handleSubsonicSettingsTestAPI)
	adminMux.HandleFunc("GET /admin/api/settings/admin", handleAdminSettingsGetAPI)
	adminMux.HandleFunc("PUT /admin/api/settings/admin", handleAdminSettingsPutAPI)

	mux.Handle("GET /admin", requireAdmin(http.HandlerFunc(handleAdminHome)))
	mux.Handle("/admin/", requireAdmin(adminMux))

	// Embedded static assets.
	staticRoot, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(err)
	}
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticRoot))))

	return securityHeaders(cacheControl(mux))
}

// securityHeaders adds baseline browser hardening headers.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy", "frame-ancestors 'none'; object-src 'none'; base-uri 'self'")
		next.ServeHTTP(w, r)
	})
}
