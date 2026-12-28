package web

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rxavier/spica/internal/atomic"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/subsonic"
)

const placeholderMD5 = "83d193cefca2810f217cffd533241508"

const missingTTLS = 3600

func oneLine(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func writeMedia(w http.ResponseWriter, contentType, cacheControl, body string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cacheControl)
	if config.PublicURL == "" {
		w.Header().Add("Vary", "Host")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

func m3uBody(base string, stations []*config.Station, extended bool) string {
	lines := []string{"#EXTM3U"}
	for _, st := range stations {
		name := strings.ReplaceAll(oneLine(st.Name), `"`, "")
		if extended {
			group := "Spica"
			if len(st.Tags) > 0 {
				group = st.Tags[0]
			}
			group = strings.ReplaceAll(oneLine(group), `"`, "")
			lines = append(lines, fmt.Sprintf(
				`#EXTINF:-1 tvg-id="%s" tvg-name="%s" tvg-logo="%s" group-title="%s" radio="true",%s`,
				st.ID, name, StationLogoURL(base, st), group, name,
			))
		} else {
			lines = append(lines, "#EXTINF:-1,"+name)
		}
		lines = append(lines, StationStreamURL(base, st, ""))
	}
	return strings.Join(lines, "\n") + "\n"
}

func plsBody(base string, station *config.Station) string {
	name := oneLine(station.Name)
	return strings.Join([]string{
		"[playlist]",
		"Version=2",
		"NumberOfEntries=1",
		"File1=" + StationStreamURL(base, station, ""),
		"Title1=" + name,
		"Length1=-1",
	}, "\n") + "\n"
}

func xmlEscape(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}

func xspfBody(base string, stations []*config.Station) string {
	var tracks strings.Builder
	for _, st := range stations {
		title := xmlEscape(oneLine(st.Name))
		image := xmlEscape(StationLogoURL(base, st))
		info := xmlEscape(base + "/s/" + st.ID)
		annotation := ""
		if st.Tagline != "" {
			annotation = "<annotation>" + xmlEscape(oneLine(st.Tagline)) + "</annotation>"
		}
		fmt.Fprintf(&tracks,
			"<track><location>%s</location><title>%s</title><image>%s</image><info>%s</info>%s</track>",
			xmlEscape(StationStreamURL(base, st, "")), title, image, info, annotation,
		)
	}
	return `<?xml version="1.0" encoding="UTF-8"?>` + "\n" +
		`<playlist version="1" xmlns="http://xspf.org/ns/0/">` + "\n" +
		"<title>Spica</title>\n" +
		"<trackList>" + tracks.String() + "</trackList>\n" +
		"</playlist>\n"
}

func handleAllPlaylist(w http.ResponseWriter, r *http.Request) {
	stations, err := state.Stations()
	if err != nil {
		apiServerError(w, r, "could not load stations", err)
		return
	}
	writeMedia(w, "audio/x-mpegurl", "public, max-age=60",
		m3uBody(PublicBase(r), stations, true))
}

func handleAllPlaylistXSPF(w http.ResponseWriter, r *http.Request) {
	stations, err := state.Stations()
	if err != nil {
		apiServerError(w, r, "could not load stations", err)
		return
	}
	writeMedia(w, "application/xspf+xml", "public, max-age=60",
		xspfBody(PublicBase(r), stations))
}

func handleMediaFile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	switch {
	case strings.HasSuffix(name, ".m3u"):
		stationPlaylist(w, r, strings.TrimSuffix(name, ".m3u"))
	case strings.HasSuffix(name, ".pls"):
		stationPlaylistPLS(w, r, strings.TrimSuffix(name, ".pls"))
	case strings.HasSuffix(name, ".xspf"):
		stationPlaylistXSPF(w, r, strings.TrimSuffix(name, ".xspf"))
	default:
		http.NotFound(w, r)
	}
}

func stationPlaylist(w http.ResponseWriter, r *http.Request, stationID string) {
	st, ok := StationOr404(w, stationID)
	if !ok {
		return
	}
	writeMedia(w, "audio/x-mpegurl", "public, max-age=60",
		m3uBody(PublicBase(r), []*config.Station{st}, false))
}

func stationPlaylistPLS(w http.ResponseWriter, r *http.Request, stationID string) {
	st, ok := StationOr404(w, stationID)
	if !ok {
		return
	}
	writeMedia(w, "audio/x-scpls", "public, max-age=60",
		plsBody(PublicBase(r), st))
}

func stationPlaylistXSPF(w http.ResponseWriter, r *http.Request, stationID string) {
	st, ok := StationOr404(w, stationID)
	if !ok {
		return
	}
	writeMedia(w, "application/xspf+xml", "public, max-age=60",
		xspfBody(PublicBase(r), []*config.Station{st}))
}

func imageType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	default:
		return "image/png"
	}
}

func serveImage(w http.ResponseWriter, r *http.Request, data []byte, contentType, cacheControl string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func withinDir(root, target string) bool {
	rootResolved := root
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		rootResolved = resolved
	}
	targetResolved := target
	if resolved, err := filepath.EvalSymlinks(target); err == nil {
		targetResolved = resolved
	}
	rel, err := filepath.Rel(rootResolved, targetResolved)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func handleLogo(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	if !strings.HasSuffix(name, ".png") {
		http.NotFound(w, r)
		return
	}
	stationID := strings.TrimSuffix(name, ".png")
	st, ok := StationOr404(w, stationID)
	if !ok {
		return
	}
	logo := strings.TrimSpace(st.Logo)
	if strings.HasPrefix(logo, "http://") || strings.HasPrefix(logo, "https://") {
		redirectTo(w, logo, http.StatusFound)
		return
	}
	if logo != "" {
		rootAbs, err := filepath.Abs(config.ConfigDir)
		if err == nil {
			target := logo
			if !filepath.IsAbs(target) {
				target = filepath.Join(rootAbs, target)
			}
			if targetAbs, err := filepath.Abs(target); err == nil && withinDir(rootAbs, targetAbs) {
				if info, err := os.Stat(targetAbs); err == nil && info.Mode().IsRegular() {
					if data, err := os.ReadFile(targetAbs); err == nil {
						serveImage(w, r, data, imageType(targetAbs), "public, max-age=300")
						return
					}
				}
			}
		}
	}
	data, err := defaultStationLogo(st.Name)
	if err != nil {
		data, err = staticFS.ReadFile("static/logo-300.png")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		serveImage(w, r, data, "image/png", "public, max-age=300")
		return
	}
	serveImage(w, r, data, "image/png", "public, max-age=300")
}

func handleArt(w http.ResponseWriter, r *http.Request) {
	albumID := r.PathValue("album_id")
	if !albumIDRe.MatchString(albumID) {
		fastAPIError(w, http.StatusNotFound, "no cover")
		return
	}
	px := CoverSize
	if raw := queryFirst(r, "size"); raw != "" {
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			fastAPIError(w, http.StatusUnprocessableEntity, "size must be an integer")
			return
		}
		if n < 32 {
			n = 32
		}
		if n > CoverSize {
			n = CoverSize
		}
		px = n
	}
	cover := state.CoverForKnown(albumID)
	if cover == "" {
		fastAPIErrorHeaders(w, http.StatusNotFound, "no cover",
			map[string]string{"Cache-Control": "no-store"})
		return
	}
	dir := artDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		apiServerError(w, r, "could not serve cover art", err)
		return
	}
	coverHash := md5.Sum([]byte(cover))
	cached := filepath.Join(dir, fmt.Sprintf("%s-%x-%d.jpg", albumID, coverHash[:4], px))
	if info, err := os.Stat(cached); err == nil && info.Size() > 0 {
		if data, err := os.ReadFile(cached); err == nil {
			if !bytes.HasPrefix(bytes.TrimLeft(data, " \t\n\r\v\f"), []byte("{")) {
				serveImage(w, r, data, "image/jpeg", "public, max-age=300")
				return
			}
			_ = os.Remove(cached)
		}
	}

	missing := filepath.Join(dir, fmt.Sprintf("%s-%x.none", albumID, coverHash[:4]))
	if info, err := os.Stat(missing); err == nil {
		stale := time.Since(info.ModTime()) > time.Duration(missingTTLS)*time.Second
		if !stale {
			fastAPIErrorHeaders(w, http.StatusNotFound, "no cover",
				map[string]string{"Cache-Control": "public, max-age=86400"})
			return
		}
		_ = os.Remove(missing)
	}

	data, err := subsonic.CoverArt(r.Context(), cover, px)
	if err != nil {
		fastAPIErrorHeaders(w, http.StatusServiceUnavailable, "cover art unavailable",
			map[string]string{"Retry-After": "30"})
		return
	}
	sum := md5.Sum(data)
	if len(data) == 0 || hex.EncodeToString(sum[:]) == placeholderMD5 {
		if err := atomic.WriteBytes(missing, nil, nil); err != nil {
			log.Printf("web: write missing-cover marker failed: %v", err)
		}
		fastAPIErrorHeaders(w, http.StatusNotFound, "no cover",
			map[string]string{"Cache-Control": "public, max-age=86400"})
		return
	}
	if err := atomic.WriteBytes(cached, data, nil); err != nil {
		apiServerError(w, r, "could not cache cover art", err)
		return
	}
	_ = os.Remove(missing)
	serveImage(w, r, data, "image/jpeg", "public, max-age=300")
}
