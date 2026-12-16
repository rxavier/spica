package web

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/genres"
	"github.com/rxavier/spica/internal/names"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/popularity"
	"github.com/rxavier/spica/internal/rules"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/store"
	tagpkg "github.com/rxavier/spica/internal/tags"
)

const stationLibraryPageSize = 50

type libTagSpec struct {
	Name, Label, Unit, Format string
	Step                      float64
}

var libTagSpecs = []libTagSpec{
	{"valence", "Valence", "", "float2", 0.01},
	{"energy", "Energy", "", "float2", 0.01},
	{"danceability", "Dance", "", "float2", 0.01},
	{"instrumentalness", "Instr.", "", "float2", 0.01},
	{"acousticness", "Acoustic", "", "float2", 0.01},
	{"speechiness", "Speech", "", "float2", 0.01},
	{"loudness", "Loudness", "dB", "float1", 0.1},
}

type lineupSets struct {
	Include []string
	Exclude []string
}

type stationLineupSummary struct {
	IncludeTracks []string
	ExcludeTracks []string
	IncludeJSON   string
	ExcludeJSON   string
	HasIncludes   bool
	IncludeCount  int
	ExcludeCount  int
	IncludeText   string
	ExcludeText   string
}

func (s stationLineupSummary) HasRules() bool {
	return s.IncludeCount > 0 || s.ExcludeCount > 0
}

type libOption struct {
	Value string
	Label string
	Count string
}

type libRange struct {
	Key, Label, Unit, Format             string
	Min, Max, Lo, Hi, Step               float64
	LoInput, HiInput, MinInput, MaxInput string
	StepInput, LoText, HiText            string
	Enabled, Active                      bool
}

type libTagColumn struct {
	Key   string
	Label string
	Unit  string
}

type libTagCell struct {
	Key, Label, Text, Title, Style string
	Value, Pct                     float64
	Has                            bool
}

type libRow struct {
	ID, Title, Artist, Album, AlbumID string
	ArtistKey, AlbumKey               string
	Year, Duration                    int
	DurationText                      string
	Genres                            []string
	GenreText                         string
	GenreForms                        map[string]bool
	Tags                              map[string]float64
	HasTags                           bool
	Pop                               *float64
	Direct                            string
	Plays                             bool
	Reason                            string
	Overridden                        []string
	Search                            string
	TagCells                          []libTagCell
}

type libFilterChip struct {
	Key, Label, Value string
}

type libStats struct {
	Tracks, Artists, Albums, YearFrom, YearTo int
}

type libView struct {
	StationID string

	Rows   []*libRow
	Total  int
	Page   int
	Pages  int
	Sort   string
	Dir    string
	Q      string
	Status string

	GenreOptions  []libOption
	ArtistOptions []libOption
	AlbumOptions  []libOption
	TrackOptions  []libOption

	SelectedGenres  []string
	SelectedArtists []string
	SelectedAlbums  []string
	SelectedTracks  []string

	Ranges        []*libRange
	TagColumns    []libTagColumn
	ActiveFilters []libFilterChip

	DraftStats  libStats
	Tagged      int
	TrackTotal  int
	TagPercent  float64
	TagsEnabled bool
	Stale       []string
	FacetJSON   string

	matchingIDs []string
}

func (l libView) SortPost(key string, numeric bool) string {
	next := "asc"
	if l.Sort == key {
		if l.Dir == "asc" {
			next = "desc"
		}
	} else if numeric {
		next = "desc"
	}
	return fmt.Sprintf("/admin/stations/%s/library?sort=%s&dir=%s&page=1",
		url.PathEscape(l.StationID), url.QueryEscape(key), next)
}

func (l libView) SortArrow(key string) string {
	if l.Sort != key {
		return ""
	}
	if l.Dir == "asc" {
		return "↑"
	}
	return "↓"
}

func plural(n int, word string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", word)
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func lineupSummaryFor(sets lineupSets) stationLineupSummary {
	incJSON, _ := json.Marshal(sets.Include)
	excJSON, _ := json.Marshal(sets.Exclude)
	return stationLineupSummary{
		IncludeTracks: sets.Include,
		ExcludeTracks: sets.Exclude,
		IncludeJSON:   string(incJSON),
		ExcludeJSON:   string(excJSON),
		HasIncludes:   len(sets.Include) > 0,
		IncludeCount:  len(sets.Include),
		ExcludeCount:  len(sets.Exclude),
		IncludeText:   plural(len(sets.Include), "track") + " included",
		ExcludeText:   plural(len(sets.Exclude), "track") + " excluded",
	}
}

func parseIDList(values []string) []string {
	out := make([]string, 0)
	for _, raw := range values {
		text := strings.TrimSpace(raw)
		if text == "" {
			continue
		}
		if strings.HasPrefix(text, "[") {
			var arr []string
			if err := json.Unmarshal([]byte(text), &arr); err == nil {
				out = append(out, arr...)
				continue
			}
			var anyArr []any
			if err := json.Unmarshal([]byte(text), &anyArr); err == nil {
				for _, item := range anyArr {
					out = append(out, pyStr(item))
				}
				continue
			}
		}
		if strings.ContainsAny(text, "\r\n") {
			out = append(out, strings.FieldsFunc(text, func(r rune) bool { return r == '\r' || r == '\n' })...)
			continue
		}
		out = append(out, text)
	}
	return out
}

func lineupFromItem(item map[string]any) lineupSets {
	inc, exc := config.NormalizeLineup(
		anyStringSlice(item["include_tracks"]),
		anyStringSlice(item["exclude_tracks"]),
	)
	return lineupSets{Include: inc, Exclude: exc}
}

func lineupFromValues(includeVals, excludeVals []string, fallback map[string]any) lineupSets {
	var inc, exc []string
	if len(includeVals) > 0 || len(excludeVals) > 0 {
		inc, exc = config.NormalizeLineup(parseIDList(includeVals), parseIDList(excludeVals))
		return lineupSets{Include: inc, Exclude: exc}
	}
	return lineupFromItem(fallback)
}

func lineupFromRequest(r *http.Request, fallback map[string]any) lineupSets {
	return lineupFromValues(postValues(r, "include_tracks"), postValues(r, "exclude_tracks"), fallback)
}

func itemWithLineup(item map[string]any, sets lineupSets) map[string]any {
	out := make(map[string]any, len(item)+2)
	for k, v := range item {
		out[k] = v
	}
	out["include_tracks"] = append([]string{}, sets.Include...)
	out["exclude_tracks"] = append([]string{}, sets.Exclude...)
	return out
}

func requestParams(r *http.Request) url.Values {
	out := url.Values{}
	if r.PostForm != nil {
		for k, vs := range r.PostForm {
			out[k] = append([]string(nil), vs...)
		}
	}
	if r.MultipartForm != nil {
		for k, vs := range r.MultipartForm.Value {
			if _, ok := out[k]; !ok {
				out[k] = append([]string(nil), vs...)
			}
		}
	}
	for k, vs := range r.URL.Query() {
		out[k] = append([]string(nil), vs...)
	}
	return out
}

func selectedList(params url.Values, key string) []string {
	seen := map[string]bool{}
	out := make([]string, 0)
	for _, raw := range params[key] {
		for _, part := range strings.Split(raw, ",") {
			value := strings.TrimSpace(part)
			if value != "" && !seen[value] {
				seen[value] = true
				out = append(out, value)
			}
		}
	}
	return out
}

func selectedSet(values []string, fold bool) map[string]bool {
	out := make(map[string]bool, len(values))
	for _, v := range values {
		if fold {
			out[names.NameKey(v)] = true
		} else {
			out[v] = true
		}
	}
	return out
}

func truncate(s string, n int) string {
	runes := []rune(s)
	if len(runes) > n {
		return string(runes[:n])
	}
	return s
}

var libTagCache struct {
	sync.Mutex
	key  string
	at   time.Time
	data map[string][9]float32
}

func currentTagMap() map[string][9]float32 {
	if picker.TaggerModelID == nil {
		return nil
	}
	id, err := picker.TaggerModelID(config.TaggerDir)
	if err != nil || id == "" {
		return nil
	}
	path := features.StorePath()
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	key := fmt.Sprintf("%s|%d|%d|%s", path, info.ModTime().UnixNano(), info.Size(), id)
	now := time.Now()
	libTagCache.Lock()
	if libTagCache.data != nil && libTagCache.key == key && now.Sub(libTagCache.at) < 5*time.Second {
		data := libTagCache.data
		libTagCache.Unlock()
		return data
	}
	libTagCache.Unlock()

	conn, err := features.Connect("", false, true)
	if err != nil || conn == nil {
		return nil
	}
	defer conn.Close()
	data, err := features.TagsByTrack(conn, features.TagVersion(id))
	if err != nil {
		return nil
	}
	libTagCache.Lock()
	libTagCache.key, libTagCache.at, libTagCache.data = key, now, data
	libTagCache.Unlock()
	return data
}

func formatRangeValue(value float64, format string) string {
	switch format {
	case "int":
		return strconv.Itoa(int(math.Round(value)))
	case "duration":
		seconds := int(math.Round(value))
		if seconds < 0 {
			seconds = 0
		}
		return fmt.Sprintf("%d:%02d", seconds/60, seconds%60)
	case "percent":
		return fmt.Sprintf("%d%%", int(math.Round(value)))
	case "float1":
		return fmt.Sprintf("%.1f", value)
	default:
		return fmt.Sprintf("%.2f", value)
	}
}

func parseFloatParam(params url.Values, key string, def float64) float64 {
	raw := strings.TrimSpace(params.Get(key))
	if raw == "" {
		return def
	}
	raw = strings.TrimSuffix(raw, "%")
	if strings.Contains(raw, ":") {
		parts := strings.SplitN(raw, ":", 2)
		if len(parts) == 2 {
			m, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
			s, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
			if err1 == nil && err2 == nil {
				return float64(m*60 + s)
			}
		}
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return def
	}
	return f
}

func buildRange(params url.Values, key, label, unit, format string, min, max, step float64, enabled bool) *libRange {
	lo := parseFloatParam(params, key+"_min", min)
	hi := parseFloatParam(params, key+"_max", max)
	if lo < min {
		lo = min
	}
	if lo > max {
		lo = max
	}
	if hi < min {
		hi = min
	}
	if hi > max {
		hi = max
	}
	if lo > hi {
		lo, hi = hi, lo
	}
	eps := 1e-9
	active := enabled && (lo > min+eps || hi < max-eps)
	return &libRange{
		Key: key, Label: label, Unit: unit, Format: format,
		Min: min, Max: max, Lo: lo, Hi: hi, Step: step,
		MinInput:  strconv.FormatFloat(min, 'g', -1, 64),
		MaxInput:  strconv.FormatFloat(max, 'g', -1, 64),
		LoInput:   strconv.FormatFloat(lo, 'g', -1, 64),
		HiInput:   strconv.FormatFloat(hi, 'g', -1, 64),
		StepInput: strconv.FormatFloat(step, 'g', -1, 64),
		LoText:    formatRangeValue(lo, format), HiText: formatRangeValue(hi, format),
		Enabled: enabled, Active: active,
	}
}

func rangeByKey(ranges []*libRange, key string) *libRange {
	for _, r := range ranges {
		if r.Key == key {
			return r
		}
	}
	return nil
}

func sortOptions(options []libOption) {
	sort.SliceStable(options, func(i, j int) bool {
		return names.NameKey(options[i].Label) < names.NameKey(options[j].Label)
	})
}

func buildLibrary(conn *sql.DB, stationID string, st *config.Station, sets lineupSets, params url.Values) *libView {
	q := truncate(strings.TrimSpace(params.Get("q")), 80)
	selectedGenres := selectedList(params, "genre")
	selectedArtists := selectedList(params, "artist")
	selectedAlbums := selectedList(params, "album")
	selectedTracks := selectedList(params, "track")
	status := strings.ToLower(strings.TrimSpace(params.Get("status")))
	if status != "included" && status != "excluded" {
		status = "all"
	}
	sortKey := strings.ToLower(strings.TrimSpace(params.Get("sort")))
	allowedSort := map[string]bool{
		"title": true, "artist": true, "album": true, "year": true,
		"duration": true, "state": true,
	}
	for _, spec := range libTagSpecs {
		allowedSort[spec.Name] = true
	}
	if !allowedSort[sortKey] {
		sortKey = "artist"
	}
	dir := strings.ToLower(strings.TrimSpace(params.Get("dir")))
	if dir != "desc" {
		dir = "asc"
	}

	labelsByTrack, _ := store.LabelsByTrack(conn)
	tagsByTrack := currentTagMap()
	tagData := make(map[string][]float32, len(tagsByTrack))
	for id, vals := range tagsByTrack {
		slice := make([]float32, len(vals))
		copy(slice, vals[:])
		tagData[id] = slice
	}
	pops, _ := popularity.Profiles(conn)
	evalStation := config.Station{}
	if st != nil {
		evalStation = *st
	}
	evalStation.ID = stationID
	evalStation.IncludeTracks = sets.Include
	evalStation.ExcludeTracks = sets.Exclude
	evaluator := rules.NewEvaluator(&evalStation, rules.Data{
		Labels: labelsByTrack, Pops: pops, Tags: tagData,
	})

	rawRows, err := store.PlayableTracks(conn)
	if err != nil {
		rawRows = nil
	}
	artistLabels := map[string]string{}
	albumLabels := map[string]string{}
	trackLabels := map[string]string{}
	existingIDs := map[string]bool{}

	rows := make([]*libRow, 0, len(rawRows))
	for i := range rawRows {
		t := &rawRows[i]
		if !rules.Usable(t) {
			continue
		}
		existingIDs[t.ID] = true
		artist := strings.TrimSpace(t.AlbumArtist)
		if artist == "" {
			artist = strings.TrimSpace(t.Artist)
		}
		if artist == "" {
			artist = "?"
		}
		album := strings.TrimSpace(t.Album)
		if album == "" {
			album = "?"
		}
		artistKey := names.NameKey(artist)
		albumKey := t.AlbumID
		if albumKey == "" {
			albumKey = artistKey + "::" + names.NameKey(album)
		}
		trackLabels[t.ID] = artist + " — " + t.Title + " (" + album + ")"
		if _, ok := artistLabels[artistKey]; !ok {
			artistLabels[artistKey] = artist
		}
		if _, ok := albumLabels[albumKey]; !ok {
			albumLabels[albumKey] = artist + " — " + album
		}

		labels := labelsByTrack[t.ID]
		genreText := ""
		if len(labels) > 0 {
			shown := labels
			if len(shown) > 4 {
				shown = shown[:4]
			}
			genreText = strings.Join(shown, " · ")
		}
		genreForms := map[string]bool{}
		for _, label := range labels {
			form := genres.Fold(genres.Canonical(label, true))
			if form != "" {
				genreForms[form] = true
			}
		}
		tagValues := map[string]float64{}
		hasTags := false
		if vals, ok := tagsByTrack[t.ID]; ok {
			hasTags = true
			for _, spec := range libTagSpecs {
				idx, ok := tagpkg.Target[spec.Name]
				if !ok {
					continue
				}
				v := float64(vals[idx])
				if !math.IsNaN(v) && !math.IsInf(v, 0) {
					tagValues[spec.Name] = v
				}
			}
		}
		var pop *float64
		if v, ok := pops[t.ID]; ok {
			p := v
			pop = &p
		}
		durationText := ""
		if t.Duration > 0 {
			durationText = fmt.Sprintf("%d:%02d", t.Duration/60, t.Duration%60)
		}
		decision := evaluator.Decide(t)
		rows = append(rows, &libRow{
			ID: t.ID, Title: t.Title, Artist: artist, Album: album, AlbumID: t.AlbumID,
			ArtistKey: artistKey, AlbumKey: albumKey, Year: t.Year, Duration: t.Duration,
			DurationText: durationText,
			Genres:       labels, GenreText: genreText, GenreForms: genreForms,
			Tags: tagValues, HasTags: hasTags, Pop: pop,
			Direct: decision.Direct, Plays: decision.Plays,
			Reason: decision.Reason, Overridden: decision.Overridden,
			Search: names.NameKey(artist + " " + album + " " + t.Title),
		})
	}

	// Draft stats describe what the current rules and draft overrides would play.
	statsArtists := map[string]bool{}
	statsAlbums := map[string]bool{}
	yearFrom, yearTo := 0, 0
	taggedCount := 0
	for _, row := range rows {
		if row.HasTags {
			taggedCount++
		}
		if !row.Plays {
			continue
		}
		statsArtists[row.ArtistKey] = true
		statsAlbums[row.AlbumKey] = true
		if row.Year != 0 {
			if yearFrom == 0 || row.Year < yearFrom {
				yearFrom = row.Year
			}
			if row.Year > yearTo {
				yearTo = row.Year
			}
		}
	}
	draft := libStats{
		Tracks: 0, Artists: len(statsArtists), Albums: len(statsAlbums),
		YearFrom: yearFrom, YearTo: yearTo,
	}
	for _, row := range rows {
		if row.Plays {
			draft.Tracks++
		}
	}

	// Range bounds come from the playable library so the full range is inactive.
	yearLo, yearHi := 0, 0
	durHi := 0
	for _, row := range rows {
		if row.Year != 0 {
			if yearLo == 0 || row.Year < yearLo {
				yearLo = row.Year
			}
			if row.Year > yearHi {
				yearHi = row.Year
			}
		}
		if row.Duration > durHi {
			durHi = row.Duration
		}
	}
	yearRange := buildRange(params, "year", "Year", "", "int", float64(yearLo), float64(yearHi), 1, yearLo != 0)
	durationRange := buildRange(params, "duration", "Length", "", "duration", 0, float64(durHi), 1, durHi > 0)
	popRange := buildRange(params, "pop", "Popularity", "", "percent", 0, 100, 1, len(pops) > 0)

	ranges := []*libRange{yearRange, durationRange, popRange}
	tagColumns := make([]libTagColumn, 0, len(libTagSpecs))
	tagRanges := make(map[string]*libRange, len(libTagSpecs))
	tagBounds := map[string][2]float64{}
	for _, spec := range libTagSpecs {
		low, high := math.Inf(1), math.Inf(-1)
		have := false
		for _, row := range rows {
			v, ok := row.Tags[spec.Name]
			if !ok {
				continue
			}
			have = true
			if v < low {
				low = v
			}
			if v > high {
				high = v
			}
		}
		if spec.Name == "loudness" {
			if have {
				low = math.Floor(low*10) / 10
				high = math.Ceil(high*10) / 10
				if high <= low {
					high = low + 1
				}
			} else {
				low, high = -40, 0
			}
		} else {
			low, high = 0, 1
		}
		tagBounds[spec.Name] = [2]float64{low, high}
		rng := buildRange(params, spec.Name, spec.Label, spec.Unit, spec.Format, low, high, spec.Step, have)
		ranges = append(ranges, rng)
		tagRanges[spec.Name] = rng
		tagColumns = append(tagColumns, libTagColumn{Key: spec.Name, Label: spec.Label, Unit: spec.Unit})
	}

	wantedGenres := map[string]bool{}
	for _, label := range selectedGenres {
		wantedGenres[genres.Fold(genres.Canonical(label, true))] = true
	}
	wantedArtists := selectedSet(selectedArtists, false)
	wantedAlbums := selectedSet(selectedAlbums, false)
	wantedTracks := selectedSet(selectedTracks, false)

	// Filter predicate. Each dropdown facet ignores its own selection so options
	// stay available to add another value, while every other active filter, range
	// and status narrows what the dropdown offers.
	qNeedle := names.NameKey(q)
	rowMatches := func(row *libRow, ignore string) bool {
		if q != "" && !strings.Contains(row.Search, qNeedle) {
			return false
		}
		if ignore != "artist" && len(wantedArtists) > 0 && !wantedArtists[row.ArtistKey] {
			return false
		}
		if ignore != "album" && len(wantedAlbums) > 0 && !wantedAlbums[row.AlbumKey] {
			return false
		}
		if ignore != "track" && len(wantedTracks) > 0 && !wantedTracks[row.ID] {
			return false
		}
		if ignore != "genre" && len(wantedGenres) > 0 {
			hit := false
			for form := range row.GenreForms {
				if wantedGenres[form] {
					hit = true
					break
				}
			}
			if !hit {
				return false
			}
		}
		if yearRange.Active {
			if row.Year == 0 || row.Year < int(math.Round(yearRange.Lo)) || row.Year > int(math.Round(yearRange.Hi)) {
				return false
			}
		}
		if durationRange.Active {
			if row.Duration == 0 || float64(row.Duration) < durationRange.Lo || float64(row.Duration) > durationRange.Hi {
				return false
			}
		}
		if popRange.Active {
			if row.Pop == nil || *row.Pop < popRange.Lo || *row.Pop > popRange.Hi {
				return false
			}
		}
		for _, spec := range libTagSpecs {
			rng := tagRanges[spec.Name]
			if !rng.Active {
				continue
			}
			v, ok := row.Tags[spec.Name]
			if !ok || v < rng.Lo || v > rng.Hi {
				return false
			}
		}
		if status == "included" && !row.Plays {
			return false
		}
		if status == "excluded" && row.Plays {
			return false
		}
		return true
	}

	filtered := make([]*libRow, 0, len(rows))
	for _, row := range rows {
		if rowMatches(row, "") {
			filtered = append(filtered, row)
		}
	}

	// Faceted dropdown options: a dimension's options come from rows that match
	// every active filter except that same dimension.
	artistFacet := map[string]int{}
	albumFacet := map[string]int{}
	trackFacet := map[string]bool{}
	genreFacet := map[string]int{}
	for _, row := range rows {
		if rowMatches(row, "artist") {
			artistFacet[row.ArtistKey]++
		}
		if rowMatches(row, "album") {
			albumFacet[row.AlbumKey]++
		}
		if rowMatches(row, "track") {
			trackFacet[row.ID] = true
		}
		if rowMatches(row, "genre") {
			for _, label := range row.Genres {
				genreFacet[label]++
			}
		}
	}
	optionsFor := func(counts map[string]int, labels map[string]string, selected []string) []libOption {
		out := make([]libOption, 0, len(counts))
		have := map[string]bool{}
		for key, count := range counts {
			label := labels[key]
			if label == "" {
				label = key
			}
			out = append(out, libOption{Value: key, Label: label, Count: strconv.Itoa(count)})
			have[key] = true
		}
		for _, key := range selected {
			if have[key] {
				continue
			}
			label := labels[key]
			if label == "" {
				label = key
			}
			out = append(out, libOption{Value: key, Label: label, Count: "0"})
			have[key] = true
		}
		return out
	}
	artistOptions := optionsFor(artistFacet, artistLabels, selectedArtists)
	sortOptions(artistOptions)
	albumOptions := optionsFor(albumFacet, albumLabels, selectedAlbums)
	sortOptions(albumOptions)
	trackCounts := map[string]int{}
	for id := range trackFacet {
		trackCounts[id] = 1
	}
	for _, id := range selectedTracks {
		if _, ok := trackCounts[id]; !ok {
			trackCounts[id] = 0
		}
	}
	trackOptions := make([]libOption, 0, len(trackCounts))
	for id := range trackCounts {
		trackOptions = append(trackOptions, libOption{Value: id, Label: trackLabels[id]})
		if trackLabels[id] == "" {
			trackOptions[len(trackOptions)-1].Label = id
		}
	}
	sort.SliceStable(trackOptions, func(i, j int) bool {
		return names.NameKey(trackOptions[i].Label) < names.NameKey(trackOptions[j].Label)
	})
	genreOptions := optionsFor(genreFacet, nil, selectedGenres)
	sortOptions(genreOptions)

	trackFacetCounts := map[string]int{}
	for id := range trackFacet {
		trackFacetCounts[id] = 1
	}
	facetsJSON, _ := json.Marshal(map[string]map[string]int{
		"artist": artistFacet,
		"album":  albumFacet,
		"track":  trackFacetCounts,
		"genre":  genreFacet,
	})

	// Sort.
	less := func(a, b *libRow) bool {
		switch sortKey {
		case "title":
			return names.NameKey(a.Title) < names.NameKey(b.Title)
		case "album":
			ka, kb := names.NameKey(a.Album), names.NameKey(b.Album)
			if ka == kb {
				return names.NameKey(a.Artist) < names.NameKey(b.Artist)
			}
			return ka < kb
		case "year":
			if a.Year == 0 {
				return false
			}
			if b.Year == 0 {
				return true
			}
			return a.Year < b.Year
		case "duration":
			return a.Duration < b.Duration
		case "state":
			if a.Plays != b.Plays {
				return !a.Plays
			}
			return names.NameKey(a.Title) < names.NameKey(b.Title)
		default:
			if spec, ok := tagpkg.Target[sortKey]; ok {
				_ = spec
				va, oka := a.Tags[sortKey]
				vb, okb := b.Tags[sortKey]
				if !oka && !okb {
					return names.NameKey(a.Title) < names.NameKey(b.Title)
				}
				if !oka {
					return false
				}
				if !okb {
					return true
				}
				if va == vb {
					return names.NameKey(a.Title) < names.NameKey(b.Title)
				}
				return va < vb
			}
			ka, kb := names.NameKey(a.Artist), names.NameKey(b.Artist)
			if ka == kb {
				ka, kb = names.NameKey(a.Album), names.NameKey(b.Album)
			}
			if ka == kb {
				ka, kb = names.NameKey(a.Title), names.NameKey(b.Title)
			}
			return ka < kb
		}
	}
	sort.SliceStable(filtered, func(i, j int) bool {
		if dir == "desc" {
			return less(filtered[j], filtered[i])
		}
		return less(filtered[i], filtered[j])
	})

	matchingIDs := make([]string, len(filtered))
	for i, row := range filtered {
		matchingIDs[i] = row.ID
	}
	total := len(filtered)
	pages := (total + stationLibraryPageSize - 1) / stationLibraryPageSize
	if pages < 1 {
		pages = 1
	}
	page := 1
	if raw := strings.TrimSpace(params.Get("page")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			page = n
		}
	}
	if page < 1 {
		page = 1
	}
	if page > pages {
		page = pages
	}
	start := (page - 1) * stationLibraryPageSize
	end := start + stationLibraryPageSize
	if end > total {
		end = total
	}
	pageRows := filtered[start:end]

	for _, row := range pageRows {
		cells := make([]libTagCell, 0, len(libTagSpecs))
		for _, spec := range libTagSpecs {
			bounds := tagBounds[spec.Name]
			value, ok := row.Tags[spec.Name]
			cell := libTagCell{Key: spec.Name, Label: spec.Label}
			if ok {
				span := bounds[1] - bounds[0]
				pct := 0.0
				if span > 0 {
					pct = (value - bounds[0]) / span * 100
				}
				if pct < 0 {
					pct = 0
				}
				if pct > 100 {
					pct = 100
				}
				cell.Has = true
				cell.Value = value
				cell.Pct = pct
				cell.Text = formatRangeValue(value, spec.Format)
				cell.Title = cell.Text + " " + spec.Name
				cell.Style = fmt.Sprintf("--v: %.0f%%", pct)
			} else {
				cell.Text = "—"
			}
			cells = append(cells, cell)
		}
		row.TagCells = cells
	}

	active := make([]libFilterChip, 0)
	if q != "" {
		active = append(active, libFilterChip{Key: "q", Label: "search", Value: q})
	}
	if len(selectedGenres) > 0 {
		active = append(active, libFilterChip{Key: "genre", Label: "genre", Value: strings.Join(selectedGenres, ", ")})
	}
	if len(selectedArtists) > 0 {
		labels := make([]string, 0, len(selectedArtists))
		for _, v := range selectedArtists {
			if label, ok := artistLabels[v]; ok {
				labels = append(labels, label)
			} else {
				labels = append(labels, v)
			}
		}
		active = append(active, libFilterChip{Key: "artist", Label: "artist", Value: strings.Join(labels, ", ")})
	}
	if len(selectedAlbums) > 0 {
		labels := make([]string, 0, len(selectedAlbums))
		for _, v := range selectedAlbums {
			if label, ok := albumLabels[v]; ok {
				labels = append(labels, label)
			} else {
				labels = append(labels, v)
			}
		}
		active = append(active, libFilterChip{Key: "album", Label: "album", Value: strings.Join(labels, ", ")})
	}
	if len(selectedTracks) > 0 {
		labels := make([]string, 0, len(selectedTracks))
		for _, v := range selectedTracks {
			if label, ok := trackLabels[v]; ok {
				labels = append(labels, label)
			} else {
				labels = append(labels, v)
			}
		}
		active = append(active, libFilterChip{Key: "track", Label: "track", Value: strings.Join(labels, ", ")})
	}
	for _, rng := range ranges {
		if !rng.Active {
			continue
		}
		value := rng.LoText + "–" + rng.HiText
		if rng.Unit != "" {
			value += " " + rng.Unit
		}
		active = append(active, libFilterChip{Key: rng.Key, Label: strings.ToLower(rng.Label), Value: value})
	}
	if status != "all" {
		active = append(active, libFilterChip{Key: "status", Label: "status", Value: status})
	}

	stale := make([]string, 0)
	seenStale := map[string]bool{}
	for _, id := range append(append([]string{}, sets.Include...), sets.Exclude...) {
		if !existingIDs[id] && !seenStale[id] {
			seenStale[id] = true
			stale = append(stale, id)
		}
	}

	tagPercent := 0.0
	if len(rows) > 0 {
		tagPercent = math.Round(float64(taggedCount)*1000/float64(len(rows))) / 10
	}
	return &libView{
		StationID: stationID,
		Rows:      pageRows, Total: total, Page: page, Pages: pages,
		Sort: sortKey, Dir: dir, Q: q, Status: status,
		GenreOptions: genreOptions, ArtistOptions: artistOptions,
		AlbumOptions: albumOptions, TrackOptions: trackOptions,
		SelectedGenres: selectedGenres, SelectedArtists: selectedArtists,
		SelectedAlbums: selectedAlbums, SelectedTracks: selectedTracks,
		Ranges: ranges, TagColumns: tagColumns, ActiveFilters: active,
		DraftStats: draft, Tagged: taggedCount, TrackTotal: len(rows),
		TagPercent: tagPercent, TagsEnabled: taggedCount > 0,
		Stale: stale, FacetJSON: string(facetsJSON), matchingIDs: matchingIDs,
	}
}

func applyLibraryAction(conn *sql.DB, stationID string, st *config.Station, params url.Values, sets lineupSets) lineupSets {
	action := strings.ToLower(strings.TrimSpace(params.Get("action")))
	key := strings.TrimSpace(params.Get("key"))
	switch action {
	case "include", "exclude", "clear":
		if key == "" {
			return sets
		}
		inc := removeString(sets.Include, key)
		exc := removeString(sets.Exclude, key)
		if action == "include" {
			inc = append(inc, key)
		} else if action == "exclude" {
			exc = append(exc, key)
		}
		inc, exc = config.NormalizeLineup(inc, exc)
		return lineupSets{Include: inc, Exclude: exc}
	case "clear_all":
		return lineupSets{}
	case "include_all", "exclude_all":
		view := buildLibrary(conn, stationID, st, sets, params)
		inc := append([]string{}, sets.Include...)
		exc := append([]string{}, sets.Exclude...)
		for _, id := range view.matchingIDs {
			if action == "include_all" {
				inc = removeString(inc, id)
				inc = append(inc, id)
				exc = removeString(exc, id)
			} else {
				exc = removeString(exc, id)
				exc = append(exc, id)
				inc = removeString(inc, id)
			}
		}
		inc, exc = config.NormalizeLineup(inc, exc)
		return lineupSets{Include: inc, Exclude: exc}
	}
	return sets
}

func removeString(list []string, value string) []string {
	out := list[:0]
	for _, item := range list {
		if item != value {
			out = append(out, item)
		}
	}
	return out
}

func handleAdminStationLibraryAction(w http.ResponseWriter, r *http.Request) {
	stationID := r.PathValue("station_id")
	var item map[string]any
	for _, candidate := range rawStations() {
		if pyStr(candidate["id"]) == stationID {
			item = candidate
			break
		}
	}
	if item == nil {
		http.Error(w, "no such station", http.StatusNotFound)
		return
	}
	parseAnyForm(r)
	params := requestParams(r)
	sets := lineupFromRequest(r, item)
	conn, err := state.Conn()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if action := strings.TrimSpace(params.Get("action")); action != "" {
		st := stationFromRequest(r, item, sets)
		sets = applyLibraryAction(conn, stationID, st, params, sets)
	}
	st := stationFromRequest(r, item, sets)
	itemWith := itemWithLineup(item, sets)
	view := buildLibrary(conn, stationID, st, sets, params)
	ctx := map[string]any{
		"item":    itemWith,
		"library": view,
		"lineup":  lineupSummaryFor(sets),
		"oob":     true,
	}
	renderFragment(w, r, "_station_library.html", ctx)
}

func handleAdminStationLibraryGet(w http.ResponseWriter, r *http.Request) {
	stationID := r.PathValue("station_id")
	var item map[string]any
	for _, candidate := range rawStations() {
		if pyStr(candidate["id"]) == stationID {
			item = candidate
			break
		}
	}
	if item == nil {
		http.Error(w, "no such station", http.StatusNotFound)
		return
	}
	parseAnyForm(r)
	params := requestParams(r)
	sets := lineupFromItem(item)
	conn, err := state.Conn()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	st, err := config.StationFromMap(item)
	if err != nil {
		st = &config.Station{ID: stationID}
	}
	view := buildLibrary(conn, stationID, st, sets, params)
	itemWith := itemWithLineup(item, sets)
	ctx := map[string]any{
		"item":    itemWith,
		"library": view,
		"lineup":  lineupSummaryFor(sets),
		"oob":     false,
	}
	renderFragment(w, r, "_station_library.html", ctx)
}
