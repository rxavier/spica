package web

import (
	"io/fs"
	"log"
	"net/http"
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

func admin(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !auth.RequireAdminPage(w, r) {
			return
		}
		handler(w, r)
	}
}

// Handler returns the complete web surface in one mux, with the cache-control
// middleware applied.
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

	// Compatibility API.
	mux.HandleFunc("GET /api/nowplaying", handleNowPlayingAll)
	mux.HandleFunc("GET /api/nowplaying/{station_id}", handleNowPlayingStation)

	// Login/logout are public.
	mux.HandleFunc("GET /admin/login", handleLoginForm)
	mux.HandleFunc("POST /admin/login", handleLogin)
	mux.HandleFunc("POST /admin/logout", handleLogout)

	// Admin console (protected).
	mux.HandleFunc("GET /admin", admin(handleAdminHome))
	mux.HandleFunc("GET /admin/jobs", admin(handleAdminJobsGet))
	mux.HandleFunc("POST /admin/jobs", admin(handleAdminJobsCreate))
	mux.HandleFunc("GET /admin/library", admin(handleAdminLibrary))
	mux.HandleFunc("POST /admin/rebuild", admin(handleAdminRebuild))
	mux.HandleFunc("POST /admin/reload", admin(handleAdminReload))
	mux.HandleFunc("GET /admin/queue", admin(handleAdminQueue))
	mux.HandleFunc("GET /admin/stations", admin(handleAdminStations))
	mux.HandleFunc("POST /admin/new-station", admin(handleAdminStationCreate))
	mux.HandleFunc("GET /admin/stations/{station_id}/library", admin(handleAdminStationLibraryGet))
	mux.HandleFunc("POST /admin/stations/{station_id}/library", admin(handleAdminStationLibraryAction))
	mux.HandleFunc("POST /admin/stations/{station_id}/library/options", admin(handleAdminStationLibraryOptions))
	mux.HandleFunc("GET /admin/stations/{station_id}", admin(handleAdminStationForm))
	mux.HandleFunc("POST /admin/stations/{station_id}", admin(handleAdminStationSave))
	mux.HandleFunc("POST /admin/stations/{station_id}/logo", admin(handleAdminStationLogo))
	mux.HandleFunc("POST /admin/stations/{station_id}/delete", admin(handleAdminStationDelete))
	mux.HandleFunc("GET /admin/genres", admin(handleAdminGenres))
	mux.HandleFunc("POST /admin/genres/merge", admin(handleAdminGenresMerge))
	mux.HandleFunc("POST /admin/genres/add", admin(handleAdminGenresAdd))
	mux.HandleFunc("POST /admin/genres/delete", admin(handleAdminGenresDelete))
	mux.HandleFunc("POST /admin/genres/unassign", admin(handleAdminGenresUnassign))
	mux.HandleFunc("GET /admin/genres/tracks", admin(handleAdminGenresTracks))
	mux.HandleFunc("POST /admin/genres/assign", admin(handleAdminGenresAssign))

	// Process API routes from app.py.
	mux.HandleFunc("GET /health", handleHealth)
	mux.HandleFunc("GET /status", handleStatus)
	mux.HandleFunc("POST /pick/{station_id}", handleForcePick)
	mux.HandleFunc("POST /rebuild", handleRebuild)
	mux.HandleFunc("POST /liq", handleLiq)
	mux.HandleFunc("POST /enrich", handleEnrich)
	mux.HandleFunc("GET /genres", handleGenresAPI)
	mux.HandleFunc("GET /aliases", handleAliases)
	mux.HandleFunc("GET /coverage", handleCoverage)
	mux.HandleFunc("POST /jobs", handleJobsCreate)
	mux.HandleFunc("GET /jobs", handleJobsList)

	// Embedded static assets.
	staticRoot, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(err)
	}
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticRoot))))

	return cacheControl(mux)
}
