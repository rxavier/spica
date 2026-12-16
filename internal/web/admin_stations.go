package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/rules"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/store"
)

const maxLogoBytes = 2 * 1024 * 1024

func parseAnyForm(r *http.Request) {
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "multipart/form-data") {
		_ = r.ParseMultipartForm(32 << 20)
		return
	}
	_ = r.ParseForm()
}

func handleAdminStations(w http.ResponseWriter, r *http.Request) {
	items := rawStations()
	renderPage(w, r, http.StatusOK, "admin_stations.html", map[string]any{
		"items": items,
		"query": queryMap(r),
	})
}

func imageExt(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return "png"
	case bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		return "jpg"
	case len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) &&
		bytes.Equal(data[8:12], []byte("WEBP")):
		return "webp"
	}
	return ""
}

func writeLogo(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func pruneLogos(raw []map[string]any) {
	root := filepath.Join(config.ConfigDir, "logos")
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return
	}
	keep := map[string]bool{}
	for _, item := range raw {
		keep[pyStr(item["logo"])] = true
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			continue
		}
		if !entry.Type().IsRegular() {
			if fi, err := entry.Info(); err != nil || !fi.Mode().IsRegular() {
				continue
			}
		}
		if !keep["logos/"+entry.Name()] {
			_ = os.Remove(filepath.Join(root, entry.Name()))
		}
	}
}

func stationFormContext(item map[string]any, st *config.Station) map[string]any {
	copied := make(map[string]any, len(item)+2)
	for k, v := range item {
		copied[k] = v
	}
	copied["tags"] = config.ParseTags(item["tags"])
	sets := lineupFromItem(item)
	itemWith := itemWithLineup(copied, sets)
	conn, _ := state.Conn()
	view := buildLibrary(conn, st.ID, itemWith, url.Values{}, sets)
	return map[string]any{
		"item":       itemWith,
		"station":    stationToMap(st),
		"preview":    poolPreview(st),
		"lineup":     lineupSummaryFor(sets),
		"library":    view,
		"codecs":     config.Codecs,
		"labels":     config.CodecLabel,
		"extensions": config.CodecExt,
	}
}

func handleAdminStationForm(w http.ResponseWriter, r *http.Request) {
	stationID := r.PathValue("station_id")
	var item map[string]any
	for _, candidate := range rawStations() {
		if pyStr(candidate["id"]) == stationID {
			item = candidate
			break
		}
	}
	if item == nil {
		fastAPIError(w, http.StatusNotFound, "no such station")
		return
	}
	st, ok := StationOr404(w, stationID)
	if !ok {
		return
	}
	ctx := stationFormContext(item, st)
	ctx["base"] = PublicBase(r)
	logo := strings.TrimSpace(pyStr(item["logo"]))
	last := logo
	if idx := strings.LastIndex(logo, "/"); idx >= 0 {
		last = logo[idx+1:]
	}
	logoTag := last
	if idx := strings.Index(logoTag, "."); idx >= 0 {
		logoTag = logoTag[:idx]
	}
	if logoTag == "" {
		logoTag = "brand"
	}
	ctx["logo_tag"] = logoTag
	ctx["query"] = queryMap(r)
	renderPage(w, r, http.StatusOK, "admin_station.html", ctx)
}

type stationFormData struct {
	name               string
	tagline            string
	tags               string
	language           string
	country            string
	pickMode           string
	pickK              string
	pickTemperature    string
	alwaysPick         string
	penalizeGenre      string
	penalizeYear       string
	penalizeArtist     string
	penalizeTransition string
	streamCodec        []string
}

func sliceEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func pickMode(value string) string {
	if value == "topk" || value == "argmax" {
		return value
	}
	return "topk"
}

func pickK(value string) int {
	n := intOrNone(value)
	if n != nil && *n >= 1 && *n <= 500 {
		return *n
	}
	return config.DefaultPickK
}

func pickTemperature(value string) float64 {
	number, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil || math.IsNaN(number) {
		return config.DefaultPickTemperature
	}
	if number < 0.05 {
		return 0.05
	}
	if number > 5.0 {
		return 5.0
	}
	return number
}

func flagValue(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "0", "false", "no", "off":
		return false
	}
	return true
}

func applyStationForm(item map[string]any, stationID string, f stationFormData, sets lineupSets) bool {
	wantedStreams := config.ParseCodecs(f.streamCodec)
	beforeStreams := config.ParseCodecs(item["streams"])
	beforeName := pyStr(item["name"])
	beforeTagline := pyStr(item["tagline"])
	beforeTags := config.ParseTags(item["tags"])

	for _, key := range []string{
		"description", "popularity", "include_genres", "exclude_genres",
		"include_artists", "exclude_artists", "include_albums", "exclude_albums",
		"year_from", "year_to", "min_duration", "max_duration",
		"min_popularity", "max_popularity", "exclude_instrumental",
	} {
		delete(item, key)
	}

	cleanName := strings.TrimSpace(f.name)
	if cleanName == "" {
		cleanName = stationID
	}
	cleanTagline := strings.TrimSpace(f.tagline)
	cleanTags := config.ParseTags(f.tags)

	item["streams"] = wantedStreams
	item["name"] = cleanName
	item["tagline"] = cleanTagline
	item["tags"] = cleanTags
	item["language"] = strings.TrimSpace(f.language)
	item["country"] = strings.ToUpper(strings.TrimSpace(f.country))
	item["include_tracks"] = append([]string{}, sets.Include...)
	item["exclude_tracks"] = append([]string{}, sets.Exclude...)
	item["saved_at"] = time.Now().Unix()
	item["pick_mode"] = pickMode(f.pickMode)
	item["pick_k"] = pickK(f.pickK)
	item["pick_temperature"] = pickTemperature(f.pickTemperature)
	item["always_pick"] = flagValue(f.alwaysPick)
	item["penalize_genre"] = flagValue(f.penalizeGenre)
	item["penalize_year"] = flagValue(f.penalizeYear)
	item["penalize_artist"] = flagValue(f.penalizeArtist)
	item["penalize_transition"] = flagValue(f.penalizeTransition)

	afterTags := config.ParseTags(cleanTags)
	return !sliceEqual(beforeStreams, wantedStreams) ||
		beforeName != cleanName || beforeTagline != cleanTagline ||
		!sliceEqual(beforeTags, afterTags)
}

func renameStation(raw []map[string]any, stationID, newID string) ([]map[string]any, string, string, string) {
	wantedID := slugify(newID)
	if wantedID == "" {
		wantedID = stationID
	}
	if wantedID == stationID {
		return raw, stationID, "", ""
	}
	for _, item := range raw {
		if pyStr(item["id"]) == wantedID {
			return raw, stationID, "", fmt.Sprintf("There is already a station called “%s”. Nothing was saved.", wantedID)
		}
	}
	moved := moveState(stationID, wantedID)
	renamed := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if pyStr(item["id"]) == stationID {
			next := make(map[string]any, len(item))
			for k, v := range item {
				next[k] = v
			}
			next["id"] = wantedID
			renamed = append(renamed, next)
		} else {
			renamed = append(renamed, item)
		}
	}
	note := ""
	if len(moved) > 0 {
		note = " Moved " + strings.Join(moved, ", ") + "."
	}
	return renamed, wantedID, note, ""
}

func handleAdminStationSave(w http.ResponseWriter, r *http.Request) {
	parseAnyForm(r)
	originalID := r.PathValue("station_id")
	rawBefore := rawStations()
	var baseItem map[string]any
	for _, item := range rawBefore {
		if pyStr(item["id"]) == originalID {
			baseItem = item
			break
		}
	}
	if baseItem == nil {
		fastAPIError(w, http.StatusNotFound, "no such station")
		return
	}
	sets := lineupFromRequest(r, baseItem)
	form := stationFormData{
		name:               postValue(r, "name"),
		tagline:            postValue(r, "tagline"),
		tags:               postValue(r, "tags"),
		language:           postValue(r, "language"),
		country:            postValue(r, "country"),
		pickMode:           postValue(r, "pick_mode"),
		pickK:              postValue(r, "pick_k"),
		pickTemperature:    postValue(r, "pick_temperature"),
		alwaysPick:         postValue(r, "always_pick"),
		penalizeGenre:      postValue(r, "penalize_genre"),
		penalizeYear:       postValue(r, "penalize_year"),
		penalizeArtist:     postValue(r, "penalize_artist"),
		penalizeTransition: postValue(r, "penalize_transition"),
		streamCodec:        postValues(r, "stream_codec"),
	}

	// A non-empty line-up that resolves to nothing would put a silent station on
	// air; refuse it before a rename can move any state files.
	if conn, err := state.Conn(); err == nil {
		playable := 0
		if rows, err := store.PlayableTracks(conn); err == nil {
			for i := range rows {
				if rules.Usable(&rows[i]) {
					playable++
				}
			}
		}
		candidate := &config.Station{
			ID: originalID, Name: originalID,
			IncludeTracks: sets.Include, ExcludeTracks: sets.Exclude,
		}
		if playable > 0 && len(rules.RowsForStation(conn, candidate)) == 0 {
			renderFragment(w, r, "_saved.html", map[string]any{
				"message":    "Nothing would play: this line-up matches no playable tracks. Nothing was saved.",
				"station_id": originalID,
				"error":      true,
			})
			return
		}
	}

	raw, stationID, note, errMsg := renameStation(rawBefore, originalID, postValue(r, "new_id"))
	if errMsg != "" {
		renderFragment(w, r, "_saved.html", map[string]any{
			"message":    errMsg,
			"station_id": originalID,
			"error":      true,
		})
		return
	}
	scriptChanged := false
	for _, item := range raw {
		if pyStr(item["id"]) == stationID {
			scriptChanged = applyStationForm(item, stationID, form, sets)
			break
		}
	}
	if err := writeStations(raw); err != nil {
		http.Error(w, "could not save stations: "+err.Error(), http.StatusInternalServerError)
		return
	}
	counts := rebuildPools()
	if note != "" || scriptChanged {
		note += " " + applyStationScript()
	}
	message := fmt.Sprintf("Saved. Rotation: %d tracks.%s", counts[stationID], note)
	if stationID != originalID {
		w.Header().Set("HX-Redirect", "/admin/stations/"+stationID+"?saved="+pyQuote(message))
	}
	preview := poolPreview(&config.Station{
		ID: stationID, Name: stationID,
		IncludeTracks: sets.Include, ExcludeTracks: sets.Exclude,
	})
	renderFragment(w, r, "_saved.html", map[string]any{
		"message":    message,
		"station_id": stationID,
		"preview":    preview,
		"oob":        true,
	})
}

func handleAdminStationCreate(w http.ResponseWriter, r *http.Request) {
	parseAnyForm(r)
	name := postValue(r, "name")
	newID := postValue(r, "new_id")
	raw := rawStations()
	stationID := slugify(newID)
	if stationID == "" {
		stationID = slugify(name)
	}
	if stationID == "" {
		redirectTo(w, "/admin/stations?error="+pyQuote("A station needs an id: letters, digits and dashes."), http.StatusSeeOther)
		return
	}
	for _, item := range raw {
		if pyStr(item["id"]) == stationID {
			redirectTo(w, "/admin/stations?error="+pyQuote(fmt.Sprintf("“%s” already exists.", stationID)), http.StatusSeeOther)
			return
		}
	}
	cleanName := strings.TrimSpace(name)
	if cleanName == "" {
		cleanName = stationID
	}
	raw = append(raw, map[string]any{
		"id":                  stationID,
		"name":                cleanName,
		"tagline":             "",
		"tags":                []string{},
		"language":            "",
		"country":             "",
		"logo":                "",
		"include_tracks":      []string{},
		"exclude_tracks":      []string{},
		"saved_at":            time.Now().Unix(),
		"pick_mode":           "topk",
		"pick_k":              config.DefaultPickK,
		"pick_temperature":    config.DefaultPickTemperature,
		"always_pick":         true,
		"penalize_genre":      false,
		"penalize_year":       true,
		"penalize_artist":     true,
		"penalize_transition": false,
	})
	if err := writeStations(raw); err != nil {
		http.Error(w, "could not save stations: "+err.Error(), http.StatusInternalServerError)
		return
	}
	rebuildPools()
	applyStationScript()
	redirectTo(w, "/admin/stations/"+stationID+"?made=1", http.StatusSeeOther)
}

func logoBack(w http.ResponseWriter, stationID, message string, isError bool) {
	key := "saved"
	if isError {
		key = "error"
	}
	redirectTo(w, "/admin/stations/"+stationID+"?"+key+"="+pyQuote(message), http.StatusSeeOther)
}

func handleAdminStationLogo(w http.ResponseWriter, r *http.Request) {
	stationID := r.PathValue("station_id")
	raw := rawStations()
	var target map[string]any
	for _, item := range raw {
		if pyStr(item["id"]) == stationID {
			target = item
			break
		}
	}
	if target == nil {
		fastAPIError(w, http.StatusNotFound, "no such station")
		return
	}
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "multipart/form-data") {
		r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			logoBack(w, stationID, "That image is over 2 MB.", true)
			return
		}
	} else {
		_ = r.ParseForm()
	}
	action := postValue(r, "action")
	if action == "" {
		action = "upload"
	}
	note := ""
	if action == "delete" {
		target["logo"] = ""
		note = "Logo removed."
	} else {
		file, _, err := r.FormFile("logo")
		if err != nil {
			logoBack(w, stationID, "Choose an image first.", true)
			return
		}
		data, readErr := io.ReadAll(io.LimitReader(file, maxLogoBytes+1))
		_ = file.Close()
		if readErr != nil {
			logoBack(w, stationID, "Choose an image first.", true)
			return
		}
		if len(data) == 0 {
			logoBack(w, stationID, "That file was empty.", true)
			return
		}
		if len(data) > maxLogoBytes {
			logoBack(w, stationID, "That image is over 2 MB.", true)
			return
		}
		ext := imageExt(data)
		if ext == "" {
			logoBack(w, stationID, "Use a PNG, JPEG or WebP image.", true)
			return
		}
		sum := sha256.Sum256(data)
		name := hex.EncodeToString(sum[:])[:16] + "." + ext
		if err := writeLogo(filepath.Join(config.ConfigDir, "logos", name), data); err != nil {
			logoBack(w, stationID, "Could not save that image: "+err.Error(), true)
			return
		}
		target["logo"] = "logos/" + name
		note = "Logo updated."
	}
	if err := writeStations(raw); err != nil {
		logoBack(w, stationID, "Could not save stations: "+err.Error(), true)
		return
	}
	pruneLogos(raw)
	if _, err := state.ReloadStations(); err != nil {
		logoBack(w, stationID, "Could not reload stations: "+err.Error(), true)
		return
	}
	logoBack(w, stationID, note, false)
}

func handleAdminStationDelete(w http.ResponseWriter, r *http.Request) {
	stationID := r.PathValue("station_id")
	before := rawStations()
	raw := make([]map[string]any, 0, len(before))
	for _, item := range before {
		if pyStr(item["id"]) != stationID {
			raw = append(raw, item)
		}
	}
	if len(raw) == len(before) {
		redirectTo(w, "/admin/stations?error="+pyQuote("No such station."), http.StatusSeeOther)
		return
	}
	if len(raw) == 0 {
		redirectTo(w, "/admin/stations/"+stationID+"?error="+
			pyQuote("The last station cannot be deleted — the site needs one to land on."),
			http.StatusSeeOther)
		return
	}
	if err := writeStations(raw); err != nil {
		http.Error(w, "could not save stations: "+err.Error(), http.StatusInternalServerError)
		return
	}
	pruneLogos(raw)
	for _, stray := range []string{
		filepath.Join(config.StateDir, "pools", stationID+".m3u"),
		filepath.Join(config.StateDir, "queue", stationID+".txt"),
	} {
		if err := os.Remove(stray); err != nil && !os.IsNotExist(err) {
			// A stray file that cannot be removed does not block the delete.
		}
	}
	rebuildPools()
	applyStationScript()
	redirectTo(w, "/admin/stations?deleted="+stationID, http.StatusSeeOther)
}
