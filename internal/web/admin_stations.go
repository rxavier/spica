package web

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/icecast"
	"github.com/rxavier/spica/internal/rules"
	"github.com/rxavier/spica/internal/settings"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/store"
)

const maxLogoBytes = 2 * 1024 * 1024

func parseAnyFormOK(w http.ResponseWriter, r *http.Request) bool {
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	var err error
	if strings.HasPrefix(ct, "multipart/form-data") {
		err = r.ParseMultipartForm(32 << 20)
	} else {
		err = r.ParseForm()
	}
	if err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return false
	}
	return true
}

func stationLogoTag(item map[string]any) string {
	logo := strings.TrimSpace(pyStr(item["logo"]))
	if logo == "" {
		sum := sha256.Sum256([]byte(normalizeLogoName(pyStr(item["name"]))))
		return "brand-" + hex.EncodeToString(sum[:4])
	}
	last := logo
	if idx := strings.LastIndex(logo, "/"); idx >= 0 {
		last = logo[idx+1:]
	}
	tag := last
	if idx := strings.Index(tag, "."); idx >= 0 {
		tag = tag[:idx]
	}
	if tag == "" {
		tag = "brand"
	}
	return tag
}

func handleAdminStations(w http.ResponseWriter, r *http.Request) {
	items, err := stationListItems()
	if err != nil {
		serverError(w, r, "could not load stations", err)
		return
	}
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

type tagRuleView struct {
	Name, Label, Unit string
	Step, Min, Max    string
}

func formatOptionalFloat(v *float64) string {
	if v == nil {
		return ""
	}
	return strconv.FormatFloat(*v, 'g', -1, 64)
}

func stationTagRuleViews(st *config.Station) []tagRuleView {
	out := make([]tagRuleView, 0, len(libTagSpecs))
	for _, spec := range libTagSpecs {
		row := tagRuleView{
			Name: spec.Name, Label: spec.Label, Unit: spec.Unit,
			Step: strconv.FormatFloat(spec.Step, 'g', -1, 64),
		}
		if st != nil {
			if rng, ok := st.TagRanges[spec.Name]; ok {
				row.Min = formatOptionalFloat(rng.Min)
				row.Max = formatOptionalFloat(rng.Max)
			}
		}
		out = append(out, row)
	}
	return out
}

// stationRuleOptions returns one option per canonical genre rollup, counting
// distinct tracks that carry any raw label mapped to it. The station selects
// the canonical name; track-side matching applies the same mapping.
func stationRuleOptions(conn *sql.DB) ([]map[string]any, error) {
	labels, err := store.AllLabelRows(conn)
	if err != nil {
		return nil, fmt.Errorf("label rows: %w", err)
	}
	type group struct {
		tracks  map[string]bool
		members map[string]bool
	}
	groups := map[string]*group{}
	for _, row := range labels {
		name := canonicalGenreLabel(row.Label)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		g := groups[key]
		if g == nil {
			g = &group{tracks: map[string]bool{}, members: map[string]bool{}}
			groups[key] = g
		}
		if row.TrackID != "" {
			g.tracks[row.TrackID] = true
		}
		g.members[strings.TrimSpace(row.Label)] = true
	}
	type option struct {
		name    string
		count   int
		members []string
	}
	ordered := make([]option, 0, len(groups))
	for _, g := range groups {
		members := make([]string, 0, len(g.members))
		for raw := range g.members {
			if raw != "" {
				members = append(members, raw)
			}
		}
		sort.SliceStable(members, func(i, j int) bool {
			return strings.ToLower(members[i]) < strings.ToLower(members[j])
		})
		name := ""
		if len(members) > 0 {
			name = canonicalGenreLabel(members[0])
		}
		ordered = append(ordered, option{name: name, count: len(g.tracks), members: members})
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].count != ordered[j].count {
			return ordered[i].count > ordered[j].count
		}
		return strings.ToLower(ordered[i].name) < strings.ToLower(ordered[j].name)
	})
	out := make([]map[string]any, 0, len(ordered))
	for _, entry := range ordered {
		out = append(out, map[string]any{
			"label": entry.name, "n": entry.count,
			"members": strings.Join(entry.members, ", "),
		})
	}
	return out, nil
}

func stationTab(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "tracks", "picker", "queue":
		return strings.ToLower(strings.TrimSpace(value))
	}
	return "general"
}

func compactList(values []string, max int) string {
	if len(values) <= max {
		return strings.Join(values, ", ")
	}
	return strings.Join(values[:max], ", ") + fmt.Sprintf(" +%d", len(values)-max)
}

func stationRulesText(st *config.Station) string {
	parts := []string{}
	if len(st.IncludeGenres) > 0 {
		parts = append(parts, "plays "+compactList(st.IncludeGenres, 3))
	}
	if len(st.ExcludeGenres) > 0 {
		parts = append(parts, "never "+compactList(st.ExcludeGenres, 3))
	}
	overrides := len(st.IncludeArtists) + len(st.ExcludeArtists) +
		len(st.IncludeAlbums) + len(st.ExcludeAlbums) +
		len(st.IncludeTracks) + len(st.ExcludeTracks)
	if overrides > 0 {
		parts = append(parts, plural(overrides, "override"))
	}
	filters := []string{}
	switch {
	case st.YearFrom != nil && st.YearTo != nil:
		filters = append(filters, fmt.Sprintf("years %d–%d", *st.YearFrom, *st.YearTo))
	case st.YearFrom != nil:
		filters = append(filters, fmt.Sprintf("from %d", *st.YearFrom))
	case st.YearTo != nil:
		filters = append(filters, fmt.Sprintf("to %d", *st.YearTo))
	}
	if st.MinDuration != nil || st.MaxDuration != nil {
		filters = append(filters, "duration")
	}
	if st.MinPopularity != nil || st.MaxPopularity != nil {
		filters = append(filters, "popularity")
	}
	if len(st.TagRanges) > 0 {
		filters = append(filters, plural(len(st.TagRanges), "tag range"))
	}
	if len(filters) > 0 {
		parts = append(parts, strings.Join(filters, ", "))
	}
	if len(parts) == 0 {
		return "whole library"
	}
	return strings.Join(parts, " · ")
}

func stationPickerText(st *config.Station) string {
	if st.PickMode == "argmax" {
		return "always the best match"
	}
	return fmt.Sprintf("samples top %d (temp %g)", st.PickK, st.PickTemperature)
}

func stationStreamsText(st *config.Station) string {
	streams := st.StreamSet
	if len(streams) == 0 {
		streams = config.DefaultCodecs
	}
	labels := make([]string, 0, len(streams))
	for _, codec := range streams {
		if label, ok := config.CodecLabel[codec]; ok {
			labels = append(labels, label)
		} else {
			labels = append(labels, codec)
		}
	}
	return strings.Join(labels, " · ")
}

func handleStationListFragment(w http.ResponseWriter, r *http.Request) {
	items, err := stationListItems()
	if err != nil {
		serverError(w, r, "could not load stations", err)
		return
	}
	renderFragment(w, r, "_station_list.html", map[string]any{"items": items})
}

func stationListItems() ([]map[string]any, error) {
	raw, err := rawStations()
	if err != nil {
		return nil, err
	}
	stations, err := state.Stations()
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*config.Station, len(stations))
	for _, st := range stations {
		byID[st.ID] = st
	}
	states := icecast.ListenStates()
	usedNames := stationNameSet(raw)
	usedIDs := stationIDSet(raw)
	items := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		id := pyStr(item["id"])
		st := byID[id]
		if st == nil {
			parsed, parseErr := config.StationFromMap(item)
			if parseErr != nil {
				log.Printf("web: station %s config invalid: %v", id, parseErr)
				items = append(items, map[string]any{
					"id":            id,
					"name":          pyStr(item["name"]),
					"tagline":       pyStr(item["tagline"]),
					"logo_tag":      stationLogoTag(item),
					"copy_name":     nextStationCopyName(usedNames, pyStr(item["name"])),
					"copy_id":       nextStationCopyID(usedIDs, id),
					"live":          false,
					"on_air":        false,
					"listeners":     0,
					"now":           "",
					"tracks":        0,
					"artists":       0,
					"albums":        0,
					"streams":       "invalid configuration",
					"rules":         "invalid configuration: " + parseErr.Error(),
					"picker":        "invalid configuration",
					"preview_error": "Station configuration is invalid: " + parseErr.Error(),
				})
				continue
			}
			st = parsed
		}
		_, _, live := icecast.LiveMount(states, st)
		listeners := icecast.TotalListeners(states, st)
		onAir := stationOnAir(st)
		now := NowPlaying(st, states)
		artist, song := pyStr(now["artist"]), pyStr(now["song"])
		if song == "" {
			song = pyStr(now["title"])
		}
		nowText := ""
		switch {
		case artist != "" && song != "":
			nowText = artist + " — " + song
		case artist != "":
			nowText = artist
		case song != "":
			nowText = song
		}
		tracks, artists, albums := PoolSize(st), 0, 0
		previewError := ""
		if preview, previewErr := poolPreview(st); previewErr != nil {
			log.Printf("web: station %s preview: %v", id, previewErr)
			previewError = "Preview unavailable: " + previewErr.Error()
		} else {
			tracks = intOrZero(preview["tracks"])
			artists = intOrZero(preview["artists"])
			albums = intOrZero(preview["albums"])
		}
		items = append(items, map[string]any{
			"id":            id,
			"name":          pyStr(item["name"]),
			"tagline":       pyStr(item["tagline"]),
			"logo_tag":      stationLogoTag(item),
			"copy_name":     nextStationCopyName(usedNames, pyStr(item["name"])),
			"copy_id":       nextStationCopyID(usedIDs, id),
			"live":          live,
			"on_air":        onAir,
			"listeners":     listeners,
			"now":           nowText,
			"tracks":        tracks,
			"artists":       artists,
			"albums":        albums,
			"streams":       stationStreamsText(st),
			"rules":         stationRulesText(st),
			"picker":        stationPickerText(st),
			"directive":     currentDirectiveView(st),
			"preview_error": previewError,
		})
	}
	return items, nil
}

func popularityMeasure() (map[string]any, error) {
	token, err := settings.ListenBrainzToken()
	if err != nil {
		return nil, err
	}
	if token != "" {
		return map[string]any{
			"mode":    "peak",
			"short":   "the artist's top recording",
			"summary": "Track ListenBrainz plays as a percentage of the artist's most played recording across the catalogue (100% = the artist's biggest song).",
			"note":    "Using your ListenBrainz token.",
		}, nil
	}
	return map[string]any{
		"mode":    "total",
		"short":   "the artist's total listens",
		"summary": "Track ListenBrainz plays as a percentage of the artist's total ListenBrainz listens across the catalogue (100% = every listen for the artist went to this track).",
		"note":    "Using artist totals because no ListenBrainz token is set; add one to measure against each artist's top recording instead.",
	}, nil
}

func stationFormContext(item map[string]any, st *config.Station) (map[string]any, error) {
	copied := make(map[string]any, len(item)+2)
	for k, v := range item {
		copied[k] = v
	}
	copied["tags"] = config.ParseTags(item["tags"])
	sets := lineupFromItem(item)
	itemWith := itemWithLineup(copied, sets)
	// Old configs may still name a raw label that an alias now maps; show the
	// canonical option checked so saving keeps the rule.
	itemWith["include_genres"] = canonicalGenreLabels(anyStringSlice(item["include_genres"]))
	itemWith["exclude_genres"] = canonicalGenreLabels(anyStringSlice(item["exclude_genres"]))
	conn, err := state.Conn()
	if err != nil {
		return nil, fmt.Errorf("index unavailable: %w", err)
	}
	allLabels, err := stationRuleOptions(conn)
	if err != nil {
		return nil, err
	}
	view, err := buildLibrary(conn, st.ID, st, sets, url.Values{})
	if err != nil {
		return nil, err
	}
	preview, err := poolPreview(st)
	if err != nil {
		return nil, err
	}
	measure, err := popularityMeasure()
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"item":               itemWith,
		"station":            stationToMap(st),
		"preview":            preview,
		"lineup":             lineupSummaryFor(sets),
		"library":            view,
		"all_labels":         allLabels,
		"tag_rules":          stationTagRuleViews(st),
		"popularity_measure": measure,
		"codecs":             config.Codecs,
		"labels":             config.CodecLabel,
		"extensions":         config.CodecExt,
		"queue":              stationQueueView(st),
	}, nil
}

func handleAdminStationForm(w http.ResponseWriter, r *http.Request) {
	stationID := r.PathValue("station_id")
	raw, err := rawStations()
	if err != nil {
		serverError(w, r, "could not load stations", err)
		return
	}
	item := stationByID(raw, stationID)
	if item == nil {
		fastAPIError(w, http.StatusNotFound, "no such station")
		return
	}
	st, ok := StationOr404(w, stationID)
	if !ok {
		return
	}
	ctx, err := stationFormContext(item, st)
	if err != nil {
		serverError(w, r, "could not load station form", err)
		return
	}
	ctx["base"] = PublicBase(r)
	ctx["logo_tag"] = stationLogoTag(item)
	ctx["active_tab"] = stationTab(queryFirst(r, "tab"))
	ctx["query"] = queryMap(r)
	renderPage(w, r, http.StatusOK, "admin_station.html", ctx)
}

type stationFormData struct {
	name                   string
	tagline                string
	tags                   string
	language               string
	country                string
	genres                 []string
	excludeGenres          []string
	pickMode               string
	pickK                  string
	pickTemperature        string
	alwaysPick             string
	penalizeArtist         string
	penalizeTransition     string
	preventStyleAnchoring  string
	weightArtistsByCatalog string
	cuePreset              string
	cueMaxIntroTrim        string
	cueMaxOutroTrim        string
	cueMaxOverlap          string
	yearFrom               string
	yearTo                 string
	minDuration            string
	maxDuration            string
	minPopularity          string
	maxPopularity          string
	tagRanges              map[string]config.TagRange
	streamCodec            []string
}

func parseOptionalFloat(value string) *float64 {
	raw := strings.TrimSpace(value)
	if raw == "" {
		return nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	return &v
}

func parseStationTagRanges(r *http.Request) map[string]config.TagRange {
	out := map[string]config.TagRange{}
	for _, spec := range libTagSpecs {
		lo := parseOptionalFloat(postValue(r, "tag_min_"+spec.Name))
		hi := parseOptionalFloat(postValue(r, "tag_max_"+spec.Name))
		if lo == nil && hi == nil {
			continue
		}
		if lo != nil && hi != nil && *lo > *hi {
			*lo, *hi = *hi, *lo
		}
		out[spec.Name] = config.TagRange{Min: lo, Max: hi}
	}
	return out
}

func stationFormFromRequest(r *http.Request) stationFormData {
	return stationFormData{
		name:                   postValue(r, "name"),
		tagline:                postValue(r, "tagline"),
		tags:                   postValue(r, "tags"),
		language:               postValue(r, "language"),
		country:                postValue(r, "country"),
		genres:                 postValues(r, "genres"),
		excludeGenres:          postValues(r, "exclude_genres"),
		pickMode:               postValue(r, "pick_mode"),
		pickK:                  postValue(r, "pick_k"),
		pickTemperature:        postValue(r, "pick_temperature"),
		alwaysPick:             postValue(r, "always_pick"),
		penalizeArtist:         postValue(r, "penalize_artist"),
		penalizeTransition:     postValue(r, "penalize_transition"),
		preventStyleAnchoring:  postValue(r, "prevent_style_anchoring"),
		weightArtistsByCatalog: postValue(r, "weight_artists_by_catalog"),
		cuePreset:              postValue(r, "cue_preset"),
		cueMaxIntroTrim:        postValue(r, "cue_max_intro_trim"),
		cueMaxOutroTrim:        postValue(r, "cue_max_outro_trim"),
		cueMaxOverlap:          postValue(r, "cue_max_overlap"),
		yearFrom:               postValue(r, "year_from"),
		yearTo:                 postValue(r, "year_to"),
		minDuration:            postValue(r, "min_duration"),
		maxDuration:            postValue(r, "max_duration"),
		minPopularity:          postValue(r, "min_popularity"),
		maxPopularity:          postValue(r, "max_popularity"),
		tagRanges:              parseStationTagRanges(r),
		streamCodec:            postValues(r, "stream_codec"),
	}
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

func cuePreset(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "off", "gentle", "standard", "aggressive":
		return strings.ToLower(strings.TrimSpace(value))
	}
	return "standard"
}

func cueSeconds(value string, max float64) any {
	f := parseOptionalFloat(value)
	if f == nil {
		return nil
	}
	v := *f
	if v < 0 {
		v = 0
	}
	if v > max {
		v = max
	}
	if v == 0 {
		return nil
	}
	return v
}

func flagValue(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "0", "false", "no", "off":
		return false
	}
	return true
}

func durationsForm(minimum, maximum string) (*int, *int) {
	low, high := intOrNone(minimum), intOrNone(maximum)
	if low != nil && *low < 0 {
		low = nil
	}
	if high != nil && *high < 0 {
		high = nil
	}
	if low != nil && high != nil && *low > *high {
		v := *low
		*low = *high
		*high = v
	}
	return low, high
}

func popularityBand(minimum, maximum string) (*float64, *float64) {
	low, high := parseOptionalFloat(minimum), parseOptionalFloat(maximum)
	clamp := func(v *float64) *float64 {
		if v == nil {
			return nil
		}
		n := *v
		if n < 0 {
			n = 0
		}
		if n > 100 {
			n = 100
		}
		return &n
	}
	low, high = clamp(low), clamp(high)
	if low != nil && high != nil && *low > *high {
		v := *low
		*low = *high
		*high = v
	}
	return low, high
}

func intValueOrNil(v *int) any {
	if v == nil {
		return nil
	}
	return *v
}

func floatValueOrNil(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

func tagRangesToMap(ranges map[string]config.TagRange) map[string]any {
	out := map[string]any{}
	for _, spec := range libTagSpecs {
		rng, ok := ranges[spec.Name]
		if !ok || (rng.Min == nil && rng.Max == nil) {
			continue
		}
		entry := map[string]any{}
		if rng.Min != nil {
			entry["min"] = *rng.Min
		}
		if rng.Max != nil {
			entry["max"] = *rng.Max
		}
		out[spec.Name] = entry
	}
	return out
}

func applyStationForm(item map[string]any, stationID string, f stationFormData, sets lineupSets) (bool, error) {
	includeGenres, err := KnownLabels(f.genres)
	if err != nil {
		return false, err
	}
	excludeGenres, err := KnownLabels(f.excludeGenres)
	if err != nil {
		return false, err
	}
	wantedStreams := config.ParseCodecs(f.streamCodec)
	beforeStreams := config.ParseCodecs(item["streams"])
	beforeName := pyStr(item["name"])
	beforeTagline := pyStr(item["tagline"])
	beforeTags := config.ParseTags(item["tags"])

	for _, key := range []string{
		"description", "popularity", "saved_at",
	} {
		delete(item, key)
	}

	durationMin, durationMax := durationsForm(f.minDuration, f.maxDuration)
	popMin, popMax := popularityBand(f.minPopularity, f.maxPopularity)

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
	item["include_genres"] = includeGenres
	item["exclude_genres"] = excludeGenres
	item["include_artists"] = append([]string{}, sets.IncludeArtists...)
	item["exclude_artists"] = append([]string{}, sets.ExcludeArtists...)
	item["include_albums"] = append([]string{}, sets.IncludeAlbums...)
	item["exclude_albums"] = append([]string{}, sets.ExcludeAlbums...)
	item["year_from"] = intValueOrNil(intOrNone(f.yearFrom))
	item["year_to"] = intValueOrNil(intOrNone(f.yearTo))
	item["min_duration"] = intValueOrNil(durationMin)
	item["max_duration"] = intValueOrNil(durationMax)
	item["min_popularity"] = floatValueOrNil(popMin)
	item["max_popularity"] = floatValueOrNil(popMax)
	if ranges := tagRangesToMap(f.tagRanges); len(ranges) > 0 {
		item["tag_ranges"] = ranges
	} else {
		delete(item, "tag_ranges")
	}
	item["include_tracks"] = append([]string{}, sets.Include...)
	item["exclude_tracks"] = append([]string{}, sets.Exclude...)
	item["pick_mode"] = pickMode(f.pickMode)
	item["pick_k"] = pickK(f.pickK)
	item["pick_temperature"] = pickTemperature(f.pickTemperature)
	item["always_pick"] = flagValue(f.alwaysPick)
	item["penalize_artist"] = flagValue(f.penalizeArtist)
	item["penalize_transition"] = flagValue(f.penalizeTransition)
	item["prevent_style_anchoring"] = flagValue(f.preventStyleAnchoring)
	item["weight_artists_by_catalog"] = flagValue(f.weightArtistsByCatalog)
	item["cue_preset"] = cuePreset(f.cuePreset)
	item["cue_max_intro_trim"] = cueSeconds(f.cueMaxIntroTrim, 3600)
	item["cue_max_outro_trim"] = cueSeconds(f.cueMaxOutroTrim, 3600)
	item["cue_max_overlap"] = cueSeconds(f.cueMaxOverlap, 60)

	afterTags := config.ParseTags(cleanTags)
	return !slices.Equal(beforeStreams, wantedStreams) ||
		beforeName != cleanName || beforeTagline != cleanTagline ||
		!slices.Equal(beforeTags, afterTags), nil
}

func copyItemMap(item map[string]any) map[string]any {
	out := make(map[string]any, len(item))
	for k, v := range item {
		out[k] = v
	}
	return out
}

func cloneStationItem(item map[string]any) (map[string]any, error) {
	data, err := json.Marshal(item)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func stationNameSet(raw []map[string]any) map[string]bool {
	used := make(map[string]bool, len(raw))
	for _, item := range raw {
		used[strings.ToLower(strings.TrimSpace(pyStr(item["name"])))] = true
	}
	return used
}

func stationIDSet(raw []map[string]any) map[string]bool {
	used := make(map[string]bool, len(raw))
	for _, item := range raw {
		used[pyStr(item["id"])] = true
	}
	return used
}

func nextStationCopyName(used map[string]bool, base string) string {
	base = strings.TrimSpace(base)
	if base == "" {
		base = "Station"
	}
	candidate := base + " copy"
	if !used[strings.ToLower(candidate)] {
		return candidate
	}
	for n := 2; ; n++ {
		candidate = fmt.Sprintf("%s copy %d", base, n)
		if !used[strings.ToLower(candidate)] {
			return candidate
		}
	}
}

func nextStationCopyID(used map[string]bool, base string) string {
	base = slugify(base)
	if base == "" {
		base = "station"
	}
	for n := 1; ; n++ {
		suffix := "-copy"
		if n > 1 {
			suffix = fmt.Sprintf("-copy-%d", n)
		}
		stem := base
		if max := 32 - len(suffix); len(stem) > max {
			stem = strings.TrimRight(stem[:max], "-")
		}
		candidate := stem + suffix
		if !used[candidate] {
			return candidate
		}
	}
}

// stationFromRequest evaluates the rules currently in the station form (the
// draft values, not the saved station). Table actions and filters post the whole
// form, so the table previews rule edits before Save.
func stationFromRequest(r *http.Request, item map[string]any, sets lineupSets) (*config.Station, error) {
	stationID := pyStr(item["id"])
	candidate := copyItemMap(item)
	if _, err := applyStationForm(candidate, stationID, stationFormFromRequest(r), sets); err != nil {
		return nil, err
	}
	candidate["id"] = stationID
	st, err := config.StationFromMap(candidate)
	if err != nil {
		return nil, fmt.Errorf("parse station draft: %w", err)
	}
	st.IncludeTracks = sets.Include
	st.ExcludeTracks = sets.Exclude
	return st, nil
}

func renameStation(raw []map[string]any, stationID, newID string) ([]map[string]any, string, string) {
	wantedID := slugify(newID)
	if wantedID == "" {
		wantedID = stationID
	}
	if wantedID == stationID {
		return raw, stationID, ""
	}
	if stationByID(raw, wantedID) != nil {
		return raw, stationID, fmt.Sprintf("There is already a station called “%s”. Nothing was saved.", wantedID)
	}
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
	return renamed, wantedID, ""
}

func handleAdminStationSave(w http.ResponseWriter, r *http.Request) {
	if !parseAnyFormOK(w, r) {
		return
	}
	unlock := lockStations()
	defer unlock()
	originalID := r.PathValue("station_id")
	rawBefore, err := rawStations()
	if err != nil {
		serverError(w, r, "could not load stations", err)
		return
	}
	rollbackRaw, err := cloneStationList(rawBefore)
	if err != nil {
		serverError(w, r, "could not copy station configuration", err)
		return
	}
	baseItem := stationByID(rawBefore, originalID)
	if baseItem == nil {
		fastAPIError(w, http.StatusNotFound, "no such station")
		return
	}
	sets := lineupFromRequest(r, baseItem)
	form := stationFormFromRequest(r)

	raw, stationID, errMsg := renameStation(rawBefore, originalID, postValue(r, "new_id"))
	if errMsg != "" {
		renderFragment(w, r, "_saved.html", map[string]any{
			"message":    errMsg,
			"station_id": originalID,
			"error":      true,
		})
		return
	}
	item := stationByID(raw, stationID)
	if item == nil {
		fastAPIError(w, http.StatusNotFound, "no such station")
		return
	}
	scriptChanged, err := applyStationForm(item, stationID, form, sets)
	if err != nil {
		serverError(w, r, "could not resolve station genres", err)
		return
	}

	// Rules that resolve to nothing would put a silent station on air; refuse
	// them before anything is written or state files move. A failed validation
	// read fails the save closed instead of silently passing.
	conn, err := state.Conn()
	if err != nil {
		serverError(w, r, "could not validate station rules", err)
		return
	}
	rows, err := store.PlayableTracks(conn)
	if err != nil {
		serverError(w, r, "could not validate station rules", err)
		return
	}
	playable := 0
	for i := range rows {
		if rules.Usable(&rows[i]) {
			playable++
		}
	}
	candidate, err := config.StationFromMap(item)
	if err != nil {
		serverError(w, r, "could not validate station rules", err)
		return
	}
	matches, err := rules.PlayableMatches(conn, candidate)
	if err != nil {
		serverError(w, r, "could not validate station rules", err)
		return
	}
	if playable > 0 && len(matches) == 0 {
		renderFragment(w, r, "_saved.html", map[string]any{
			"message":    "Nothing would play: these rules match no playable tracks. Nothing was saved.",
			"station_id": originalID,
			"error":      true,
		})
		return
	}

	if err := writeStations(raw); err != nil {
		serverError(w, r, "could not save stations", err)
		return
	}
	note := ""
	if stationID != originalID {
		moved, err := moveState(originalID, stationID)
		if err != nil {
			restoreStations(rollbackRaw)
			serverError(w, r, "could not move station state", err)
			return
		}
		if len(moved) > 0 {
			note = " Moved " + strings.Join(moved, ", ") + "."
		}
	}
	counts, err := rebuildPools()
	if err != nil {
		var rollbackErrs []error
		if stationID != originalID {
			if _, rerr := moveState(stationID, originalID); rerr != nil {
				log.Printf("web: rollback station state failed: %v", rerr)
				rollbackErrs = append(rollbackErrs, fmt.Errorf("rollback station state: %w", rerr))
			}
		}
		if rerr := restoreStations(rollbackRaw); rerr != nil {
			log.Printf("web: rollback station config failed: %v", rerr)
			rollbackErrs = append(rollbackErrs, fmt.Errorf("rollback stations.json: %w", rerr))
		}
		serverError(w, r, "could not rebuild pools", errors.Join(append([]error{err}, rollbackErrs...)...))
		return
	}
	if stationID != originalID || note != "" || scriptChanged {
		note += " " + restartMixerNote("saving station")
	}
	message := fmt.Sprintf("Saved. Rotation: %d tracks.%s", counts[stationID], note)
	if stationID != originalID {
		q := url.Values{"saved": {message}}
		if tab := stationTab(postValue(r, "tab")); tab != "general" {
			q.Set("tab", tab)
		}
		w.Header().Set("HX-Redirect", "/admin/stations/"+stationID+"?"+q.Encode())
	}
	// Everything below is read-only presentation after the save has committed;
	// failures are logged and the save still returns success.
	var savedSt *config.Station
	if stations, loadErr := state.Stations(); loadErr != nil {
		log.Printf("web: load stations after save: %v", loadErr)
	} else {
		for _, st := range stations {
			if st.ID == stationID {
				savedSt = st
				break
			}
		}
	}
	var preview map[string]any
	var libraryCtx map[string]any
	if savedSt != nil {
		if p, previewErr := poolPreview(savedSt); previewErr != nil {
			log.Printf("web: station %s preview after save: %v", stationID, previewErr)
		} else {
			preview = p
		}
		if conn, connErr := state.Conn(); connErr != nil {
			log.Printf("web: index after station save: %v", connErr)
		} else {
			itemCtx := copyItemMap(item)
			itemCtx["id"] = stationID
			itemCtx = itemWithLineup(itemCtx, sets)
			if view, viewErr := buildLibrary(conn, stationID, savedSt, sets, requestParams(r)); viewErr != nil {
				log.Printf("web: station %s library after save: %v", stationID, viewErr)
			} else {
				libraryCtx = map[string]any{
					"item":    itemCtx,
					"library": view,
					"lineup":  lineupSummaryFor(sets),
					"oob":     false,
				}
			}
		}
	}
	renderFragment(w, r, "_saved.html", map[string]any{
		"message":     message,
		"station_id":  stationID,
		"preview":     preview,
		"library_ctx": libraryCtx,
		"oob":         true,
	})
}

func handleAdminStationCreate(w http.ResponseWriter, r *http.Request) {
	if !parseAnyFormOK(w, r) {
		return
	}
	unlock := lockStations()
	defer unlock()
	name := postValue(r, "name")
	newID := postValue(r, "new_id")
	raw, err := rawStations()
	if err != nil {
		serverError(w, r, "could not load stations", err)
		return
	}
	before, err := cloneStationList(raw)
	if err != nil {
		serverError(w, r, "could not copy station configuration", err)
		return
	}
	stationID := slugify(newID)
	if stationID == "" {
		stationID = slugify(name)
	}
	if stationID == "" {
		redirectTo(w, "/admin/stations?error="+pyQuote("A station needs an id: letters, digits and dashes."), http.StatusSeeOther)
		return
	}
	if stationByID(raw, stationID) != nil {
		redirectTo(w, "/admin/stations?error="+pyQuote(fmt.Sprintf("“%s” already exists.", stationID)), http.StatusSeeOther)
		return
	}
	cleanName := strings.TrimSpace(name)
	if cleanName == "" {
		cleanName = stationID
	}
	raw = append(raw, map[string]any{
		"id":                        stationID,
		"name":                      cleanName,
		"tagline":                   "",
		"tags":                      []string{},
		"language":                  "",
		"country":                   "",
		"logo":                      "",
		"include_genres":            []string{},
		"exclude_genres":            []string{},
		"include_artists":           []string{},
		"exclude_artists":           []string{},
		"include_tracks":            []string{},
		"exclude_tracks":            []string{},
		"pick_mode":                 "topk",
		"pick_k":                    config.DefaultPickK,
		"pick_temperature":          config.DefaultPickTemperature,
		"always_pick":               true,
		"penalize_artist":           true,
		"penalize_transition":       false,
		"prevent_style_anchoring":   true,
		"weight_artists_by_catalog": false,
		"cue_preset":                "standard",
		"year_from":                 nil,
		"year_to":                   nil,
		"min_duration":              nil,
		"max_duration":              nil,
		"min_popularity":            nil,
		"max_popularity":            nil,
	})
	if err := writeStations(raw); err != nil {
		serverError(w, r, "could not save stations", err)
		return
	}
	if _, err := rebuildPools(); err != nil {
		restoreStations(before)
		serverError(w, r, "could not rebuild pools", err)
		return
	}
	restartMixerNote("creating station")
	redirectTo(w, "/admin/stations/"+stationID+"?made=1", http.StatusSeeOther)
}

func handleAdminStationCopy(w http.ResponseWriter, r *http.Request) {
	if !parseAnyFormOK(w, r) {
		return
	}
	unlock := lockStations()
	defer unlock()
	stationID := r.PathValue("station_id")
	raw, err := rawStations()
	if err != nil {
		serverError(w, r, "could not load stations", err)
		return
	}
	before, err := cloneStationList(raw)
	if err != nil {
		serverError(w, r, "could not copy station configuration", err)
		return
	}
	source := stationByID(raw, stationID)
	if source == nil {
		fastAPIError(w, http.StatusNotFound, "no such station")
		return
	}
	copied, err := cloneStationItem(source)
	if err != nil {
		serverError(w, r, "could not copy station", err)
		return
	}
	usedNames := stationNameSet(raw)
	usedIDs := stationIDSet(raw)
	name := strings.TrimSpace(postValue(r, "name"))
	if name == "" {
		name = nextStationCopyName(usedNames, pyStr(source["name"]))
	}
	newID := slugify(postValue(r, "new_id"))
	if newID == "" {
		newID = nextStationCopyID(usedIDs, stationID)
	} else if usedIDs[newID] {
		redirectTo(w, "/admin/stations?error="+pyQuote(fmt.Sprintf("“%s” already exists.", newID)), http.StatusSeeOther)
		return
	}
	copied["id"] = newID
	copied["name"] = name
	raw = append(raw, copied)
	if err := writeStations(raw); err != nil {
		serverError(w, r, "could not save stations", err)
		return
	}
	if _, err := rebuildPools(); err != nil {
		restoreStations(before)
		serverError(w, r, "could not rebuild pools", err)
		return
	}
	restartMixerNote("copying station")
	redirectTo(w, "/admin/stations?copied="+pyQuote(newID), http.StatusSeeOther)
}

func logoBack(w http.ResponseWriter, stationID, message string, isError bool) {
	key := "saved"
	if isError {
		key = "error"
	}
	redirectTo(w, "/admin/stations/"+stationID+"?"+key+"="+pyQuote(message), http.StatusSeeOther)
}

func handleAdminStationLogo(w http.ResponseWriter, r *http.Request) {
	unlock := lockStations()
	defer unlock()
	stationID := r.PathValue("station_id")
	raw, err := rawStations()
	if err != nil {
		serverError(w, r, "could not load stations", err)
		return
	}
	before, err := cloneStationList(raw)
	if err != nil {
		serverError(w, r, "could not copy station configuration", err)
		return
	}
	target := stationByID(raw, stationID)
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
	} else if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form data", http.StatusBadRequest)
		return
	}
	action := postValue(r, "action")
	if action == "" {
		action = "upload"
	}
	note := ""
	newLogoPath := ""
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
		newLogoPath = filepath.Join(config.ConfigDir, "logos", name)
		if err := writeLogo(newLogoPath, data); err != nil {
			log.Printf("web: save station logo failed: %v", err)
			logoBack(w, stationID, "Could not save that image.", true)
			return
		}
		target["logo"] = "logos/" + name
		note = "Logo updated."
	}
	if err := writeStations(raw); err != nil {
		if newLogoPath != "" {
			_ = os.Remove(newLogoPath)
		}
		log.Printf("web: save stations failed: %v", err)
		logoBack(w, stationID, "Could not save stations.", true)
		return
	}
	if _, err := state.ReloadStations(); err != nil {
		restoreStations(before)
		pruneLogos(before)
		log.Printf("web: reload stations failed: %v", err)
		logoBack(w, stationID, "Could not reload stations.", true)
		return
	}
	pruneLogos(raw)
	logoBack(w, stationID, note, false)
}

func handleAdminStationDelete(w http.ResponseWriter, r *http.Request) {
	unlock := lockStations()
	defer unlock()
	stationID := r.PathValue("station_id")
	before, err := rawStations()
	if err != nil {
		serverError(w, r, "could not load stations", err)
		return
	}
	rollbackRaw, err := cloneStationList(before)
	if err != nil {
		serverError(w, r, "could not copy station configuration", err)
		return
	}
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
		serverError(w, r, "could not save stations", err)
		return
	}
	if _, err := rebuildPools(); err != nil {
		restoreStations(rollbackRaw)
		serverError(w, r, "could not rebuild pools", err)
		return
	}
	pruneLogos(raw)
	for _, pair := range stationStatePairs {
		if pair.folder == "history" {
			continue
		}
		stray := stationStatePath(stationID, pair)
		if err := os.Remove(stray); err != nil && !os.IsNotExist(err) {
			log.Printf("web: could not remove stray file %s: %v", stray, err)
		}
	}
	restartMixerNote("deleting station")
	redirectTo(w, "/admin/stations?deleted="+stationID, http.StatusSeeOther)
}
