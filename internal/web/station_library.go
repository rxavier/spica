package web

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/genres"
	"github.com/rxavier/spica/internal/names"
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

// libTagMeta holds the presentation fields for the reliable tag targets; the
// target names and their order come from tags.ReliableTargets.
var libTagMeta = map[string]libTagSpec{
	"valence":          {Label: "Valence", Format: "float2", Step: 0.01},
	"energy":           {Label: "Energy", Format: "float2", Step: 0.01},
	"danceability":     {Label: "Dance", Format: "float2", Step: 0.01},
	"instrumentalness": {Label: "Instr.", Format: "float2", Step: 0.01},
	"acousticness":     {Label: "Acoustic", Format: "float2", Step: 0.01},
	"loudness":         {Label: "Loudness", Unit: "dB", Format: "float1", Step: 0.1},
}

var libTagSpecs = func() []libTagSpec {
	out := make([]libTagSpec, 0, len(tagpkg.ReliableTargets))
	for _, name := range tagpkg.ReliableTargets {
		meta, ok := libTagMeta[name]
		if !ok {
			panic("web: missing library tag spec for " + name)
		}
		meta.Name = name
		out = append(out, meta)
	}
	return out
}()

type lineupSets struct {
	Include, Exclude               []string // track overrides
	IncludeArtists, ExcludeArtists []string // artist rules
	IncludeAlbums, ExcludeAlbums   []string // album rules
}

type stationLineupSummary struct {
	IncludeTracks                  []string
	ExcludeTracks                  []string
	IncludeArtists, ExcludeArtists []string
	IncludeAlbums, ExcludeAlbums   []string

	IncludeJSON, ExcludeJSON               string
	IncludeArtistsJSON, ExcludeArtistsJSON string
	IncludeAlbumsJSON, ExcludeAlbumsJSON   string

	HasIncludes  bool
	IncludeCount int
	ExcludeCount int
	IncludeText  string
	ExcludeText  string

	IncludeArtistsCount, ExcludeArtistsCount int
	IncludeArtistsText, ExcludeArtistsText   string
	IncludeAlbumsCount, ExcludeAlbumsCount   int
	IncludeAlbumsText, ExcludeAlbumsText     string
}

func (s stationLineupSummary) HasRules() bool {
	return s.IncludeCount > 0 || s.ExcludeCount > 0 ||
		s.IncludeArtistsCount > 0 || s.ExcludeArtistsCount > 0 ||
		s.IncludeAlbumsCount > 0 || s.ExcludeAlbumsCount > 0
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

type libEntityRow struct {
	Key, Label, Sub string
	Rule            string // included, excluded or none
	Total, Included int
}

type libFilterChip struct {
	Key, Label, Value string
}

type libStats struct {
	Tracks, Artists, Albums, YearFrom, YearTo int
}

type libView struct {
	StationID string
	View      string

	Rows       []*libRow
	EntityRows []*libEntityRow
	Total      int
	Page       int
	Pages      int
	Sort       string
	Dir        string
	Q          string
	Status     string

	ArtistOptions []libOption
	AlbumOptions  []libOption
	TrackOptions  []libOption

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

	matchingIDs  []string
	matchingKeys []string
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

func marshalList(values []string) string {
	if values == nil {
		values = []string{}
	}
	b, _ := json.Marshal(values)
	return string(b)
}

func lineupSummaryFor(sets lineupSets) stationLineupSummary {
	return stationLineupSummary{
		IncludeTracks: sets.Include, ExcludeTracks: sets.Exclude,
		IncludeArtists: sets.IncludeArtists, ExcludeArtists: sets.ExcludeArtists,
		IncludeAlbums: sets.IncludeAlbums, ExcludeAlbums: sets.ExcludeAlbums,
		IncludeJSON: marshalList(sets.Include), ExcludeJSON: marshalList(sets.Exclude),
		IncludeArtistsJSON: marshalList(sets.IncludeArtists), ExcludeArtistsJSON: marshalList(sets.ExcludeArtists),
		IncludeAlbumsJSON: marshalList(sets.IncludeAlbums), ExcludeAlbumsJSON: marshalList(sets.ExcludeAlbums),
		HasIncludes:  len(sets.Include) > 0,
		IncludeCount: len(sets.Include), ExcludeCount: len(sets.Exclude),
		IncludeText:         plural(len(sets.Include), "track") + " included",
		ExcludeText:         plural(len(sets.Exclude), "track") + " excluded",
		IncludeArtistsCount: len(sets.IncludeArtists), ExcludeArtistsCount: len(sets.ExcludeArtists),
		IncludeArtistsText: plural(len(sets.IncludeArtists), "artist") + " included",
		ExcludeArtistsText: plural(len(sets.ExcludeArtists), "artist") + " excluded",
		IncludeAlbumsCount: len(sets.IncludeAlbums), ExcludeAlbumsCount: len(sets.ExcludeAlbums),
		IncludeAlbumsText: plural(len(sets.IncludeAlbums), "album") + " included",
		ExcludeAlbumsText: plural(len(sets.ExcludeAlbums), "album") + " excluded",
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
	tInc, tExc := config.NormalizeLineup(
		anyStringSlice(item["include_tracks"]), anyStringSlice(item["exclude_tracks"]))
	aInc, aExc := config.NormalizeLineup(
		anyStringSlice(item["include_artists"]), anyStringSlice(item["exclude_artists"]))
	bInc, bExc := config.NormalizeLineup(
		anyStringSlice(item["include_albums"]), anyStringSlice(item["exclude_albums"]))
	return lineupSets{
		Include: tInc, Exclude: tExc,
		IncludeArtists: aInc, ExcludeArtists: aExc,
		IncludeAlbums: bInc, ExcludeAlbums: bExc,
	}
}

func rawFormValues(r *http.Request, key string) ([]string, bool) {
	if r.MultipartForm != nil {
		if vals, ok := r.MultipartForm.Value[key]; ok {
			return vals, true
		}
	}
	if r.PostForm != nil {
		if vals, ok := r.PostForm[key]; ok {
			return vals, true
		}
	}
	return nil, false
}

func lineupFromRequest(r *http.Request, fallback map[string]any) lineupSets {
	base := lineupFromItem(fallback)
	pair := func(incKey, excKey string, fInc, fExc []string) ([]string, []string) {
		incVals, okInc := rawFormValues(r, incKey)
		excVals, okExc := rawFormValues(r, excKey)
		if okInc || okExc {
			return config.NormalizeLineup(parseIDList(incVals), parseIDList(excVals))
		}
		return fInc, fExc
	}
	out := lineupSets{}
	out.Include, out.Exclude = pair("include_tracks", "exclude_tracks", base.Include, base.Exclude)
	out.IncludeArtists, out.ExcludeArtists = pair("include_artists", "exclude_artists", base.IncludeArtists, base.ExcludeArtists)
	out.IncludeAlbums, out.ExcludeAlbums = pair("include_albums", "exclude_albums", base.IncludeAlbums, base.ExcludeAlbums)
	return out
}

func itemWithLineup(item map[string]any, sets lineupSets) map[string]any {
	out := make(map[string]any, len(item)+6)
	for k, v := range item {
		out[k] = v
	}
	out["include_tracks"] = append([]string{}, sets.Include...)
	out["exclude_tracks"] = append([]string{}, sets.Exclude...)
	out["include_artists"] = append([]string{}, sets.IncludeArtists...)
	out["exclude_artists"] = append([]string{}, sets.ExcludeArtists...)
	out["include_albums"] = append([]string{}, sets.IncludeAlbums...)
	out["exclude_albums"] = append([]string{}, sets.ExcludeAlbums...)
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

// currentTagMap returns the current tag rows through the shared picker library
// cache, converted to fixed rows for the table view. Nil means no current tags;
// read failures are returned instead of looking like an untagged library.
func currentTagMap() (map[string][tagpkg.TargetCount]float32, error) {
	lib, err := state.Library()
	if err != nil {
		return nil, err
	}
	if lib == nil {
		return nil, nil
	}
	rows, err := lib.Tags()
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	data := make(map[string][tagpkg.TargetCount]float32, len(rows))
	for trackID, vals := range rows {
		var row [tagpkg.TargetCount]float32
		copy(row[:], vals)
		data[trackID] = row
	}
	if len(data) == 0 {
		return nil, nil
	}
	return data, nil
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
		text := strconv.FormatFloat(value, 'f', 2, 64)
		text = strings.TrimRight(strings.TrimRight(text, "0"), ".")
		if text == "" || text == "-0" {
			text = "0"
		}
		return text + "%"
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

func sortOptions(options []libOption) {
	sort.SliceStable(options, func(i, j int) bool {
		return names.NameKey(options[i].Label) < names.NameKey(options[j].Label)
	})
}

func buildLibrary(conn *sql.DB, stationID string, st *config.Station, sets lineupSets, params url.Values) (*libView, error) {
	view := strings.ToLower(strings.TrimSpace(params.Get("view")))
	if view != "artist" && view != "album" {
		view = "track"
	}
	q := truncate(strings.TrimSpace(params.Get("q")), 80)
	selectedArtists := selectedList(params, "artist")
	selectedAlbums := selectedList(params, "album")
	selectedTracks := selectedList(params, "track")
	status := strings.ToLower(strings.TrimSpace(params.Get("status")))
	if status != "included" && status != "excluded" && status != "partial" {
		status = "all"
	}
	if view == "track" && status == "partial" {
		status = "all"
	}
	sortKey := strings.ToLower(strings.TrimSpace(params.Get("sort")))
	if view != "track" {
		sortKey = "name"
	}
	allowedSort := map[string]bool{
		"title": true, "artist": true, "album": true, "year": true,
		"duration": true, "state": true, "name": true,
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

	labelsByTrack, err := store.LabelsByTrack(conn)
	if err != nil {
		return nil, fmt.Errorf("labels by track: %w", err)
	}
	tagsByTrack, err := currentTagMap()
	if err != nil {
		return nil, fmt.Errorf("current tags: %w", err)
	}
	tagData := make(map[string][]float32, len(tagsByTrack))
	for id, vals := range tagsByTrack {
		slice := make([]float32, len(vals))
		copy(slice, vals[:])
		tagData[id] = slice
	}
	pops, err := popularity.Profiles(conn)
	if err != nil {
		return nil, fmt.Errorf("popularity profiles: %w", err)
	}
	evalStation := config.Station{}
	if st != nil {
		evalStation = *st
	}
	evalStation.ID = stationID
	evalStation.IncludeTracks = sets.Include
	evalStation.ExcludeTracks = sets.Exclude
	evalStation.IncludeArtists = sets.IncludeArtists
	evalStation.ExcludeArtists = sets.ExcludeArtists
	evalStation.IncludeAlbums = sets.IncludeAlbums
	evalStation.ExcludeAlbums = sets.ExcludeAlbums
	evaluator := rules.NewEvaluator(&evalStation, rules.Data{
		Labels: labelsByTrack, Pops: pops, Tags: tagData,
	})

	rawRows, err := store.PlayableTracks(conn)
	if err != nil {
		return nil, fmt.Errorf("playable tracks: %w", err)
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
		albumKey := rules.AlbumKey(t)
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

		labels := canonicalGenreLabels(labelsByTrack[t.ID])
		sort.SliceStable(labels, func(i, j int) bool {
			return strings.ToLower(labels[i]) < strings.ToLower(labels[j])
		})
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
	popRange := buildRange(params, "pop", "Popularity", "", "percent", 0, 100, 0.01, len(pops) > 0)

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

	wantedArtists := selectedSet(selectedArtists, false)
	wantedAlbums := selectedSet(selectedAlbums, false)
	wantedTracks := selectedSet(selectedTracks, false)

	// Filter predicate. Each dropdown facet ignores its own selection so options
	// stay available to add another value, while every other active filter, range
	// and track status narrows what the dropdown offers. Evaluate the common
	// predicates once per row and derive all facet flags and the row filter from
	// that result.
	qNeedle := names.NameKey(q)
	type rowMatch struct {
		base, artist, album, track, status bool
	}
	matches := make([]rowMatch, len(rows))
	artistFacet := map[string]int{}
	albumFacet := map[string]int{}
	trackFacet := map[string]int{}
	facetStatus := view == "track"
	matchRow := func(row *libRow) rowMatch {
		match := rowMatch{
			artist: len(wantedArtists) == 0 || wantedArtists[row.ArtistKey],
			album:  len(wantedAlbums) == 0 || wantedAlbums[row.AlbumKey],
			track:  len(wantedTracks) == 0 || wantedTracks[row.ID],
			status: !(status == "included" && !row.Plays) &&
				!(status == "excluded" && row.Plays),
		}
		if q != "" && !strings.Contains(row.Search, qNeedle) {
			return match
		}
		if yearRange.Active &&
			(row.Year == 0 || row.Year < int(math.Round(yearRange.Lo)) || row.Year > int(math.Round(yearRange.Hi))) {
			return match
		}
		if durationRange.Active &&
			(row.Duration == 0 || float64(row.Duration) < durationRange.Lo || float64(row.Duration) > durationRange.Hi) {
			return match
		}
		if popRange.Active && (row.Pop == nil || *row.Pop < popRange.Lo || *row.Pop > popRange.Hi) {
			return match
		}
		for _, spec := range libTagSpecs {
			rng := tagRanges[spec.Name]
			if !rng.Active {
				continue
			}
			v, ok := row.Tags[spec.Name]
			if !ok || v < rng.Lo || v > rng.Hi {
				return match
			}
		}
		match.base = true
		return match
	}
	for i, row := range rows {
		match := matchRow(row)
		matches[i] = match
		if !match.base {
			continue
		}
		facetStatusOK := !facetStatus || match.status
		if facetStatusOK && match.album && match.track {
			artistFacet[row.ArtistKey]++
		}
		if facetStatusOK && match.artist && match.track {
			albumFacet[row.AlbumKey]++
		}
		if facetStatusOK && match.artist && match.album {
			trackFacet[row.ID]++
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
	for _, id := range selectedTracks {
		if _, ok := trackFacet[id]; !ok {
			trackFacet[id] = 0
		}
	}
	trackOptions := make([]libOption, 0, len(trackFacet))
	for id := range trackFacet {
		trackOptions = append(trackOptions, libOption{Value: id, Label: trackLabels[id]})
		if trackLabels[id] == "" {
			trackOptions[len(trackOptions)-1].Label = id
		}
	}
	sort.SliceStable(trackOptions, func(i, j int) bool {
		return names.NameKey(trackOptions[i].Label) < names.NameKey(trackOptions[j].Label)
	})

	facetsJSON, _ := json.Marshal(map[string]map[string]int{
		"artist": artistFacet,
		"album":  albumFacet,
		"track":  trackFacet,
	})

	var filtered []*libRow
	var entityRows []*libEntityRow
	var matchingIDs []string
	var matchingKeys []string

	if view == "track" {
		filtered = make([]*libRow, 0, len(rows))
		for i, row := range rows {
			m := matches[i]
			if m.base && m.artist && m.album && m.track && m.status {
				filtered = append(filtered, row)
			}
		}
		sortRows := func() {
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
					if _, ok := tagpkg.Target[sortKey]; ok {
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
		}
		sortRows()
		matchingIDs = make([]string, len(filtered))
		for i, row := range filtered {
			matchingIDs[i] = row.ID
		}
	} else {
		includeArtists := map[string]bool{}
		excludeArtists := map[string]bool{}
		for _, name := range evalStation.IncludeArtists {
			includeArtists[rules.ArtistKey(name)] = true
		}
		for _, name := range evalStation.ExcludeArtists {
			excludeArtists[rules.ArtistKey(name)] = true
		}
		includeAlbums := map[string]bool{}
		excludeAlbums := map[string]bool{}
		for _, key := range evalStation.IncludeAlbums {
			includeAlbums[strings.TrimSpace(key)] = true
		}
		for _, key := range evalStation.ExcludeAlbums {
			excludeAlbums[strings.TrimSpace(key)] = true
		}

		type agg struct {
			row    *libEntityRow
			search string
		}
		groups := map[string]*agg{}
		for i, row := range rows {
			m := matches[i]
			if !(m.base && m.artist && m.album && m.track) {
				continue
			}
			var key, actionKey, label, sub string
			if view == "artist" {
				key = row.ArtistKey
				actionKey = row.ArtistKey
				label = row.Artist
			} else {
				key = row.AlbumKey
				actionKey = row.AlbumKey
				label = row.Album
				sub = row.Artist
			}
			group := groups[key]
			if group == nil {
				ruleState := "none"
				if view == "artist" {
					folded := rules.ArtistKey(row.Artist)
					if excludeArtists[folded] {
						ruleState = "excluded"
					} else if includeArtists[folded] {
						ruleState = "included"
					}
				} else {
					if excludeAlbums[actionKey] {
						ruleState = "excluded"
					} else if includeAlbums[actionKey] {
						ruleState = "included"
					}
				}
				group = &agg{
					row: &libEntityRow{
						Key: actionKey, Label: label, Sub: sub, Rule: ruleState,
					},
					search: names.NameKey(label + " " + sub),
				}
				groups[key] = group
			}
			group.row.Total++
			if row.Plays {
				group.row.Included++
			}
		}
		entityRows = make([]*libEntityRow, 0, len(groups))
		for _, group := range groups {
			row := group.row
			switch status {
			case "included":
				if row.Included != row.Total {
					continue
				}
			case "excluded":
				if row.Included != 0 {
					continue
				}
			case "partial":
				if row.Included == 0 || row.Included == row.Total {
					continue
				}
			}
			entityRows = append(entityRows, row)
		}
		sort.SliceStable(entityRows, func(i, j int) bool {
			ka := names.NameKey(entityRows[i].Label + " " + entityRows[i].Sub)
			kb := names.NameKey(entityRows[j].Label + " " + entityRows[j].Sub)
			return ka < kb
		})
		matchingKeys = make([]string, len(entityRows))
		for i, row := range entityRows {
			matchingKeys[i] = row.Key
		}
	}

	total := len(filtered)
	if view != "track" {
		total = len(entityRows)
	}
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
	var pageRows []*libRow
	var pageEntities []*libEntityRow
	if view == "track" {
		pageRows = filtered[start:end]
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
	} else {
		pageEntities = entityRows[start:end]
	}

	active := make([]libFilterChip, 0)
	if q != "" {
		active = append(active, libFilterChip{Key: "q", Label: "search", Value: q})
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
	for _, id := range sets.Include {
		if !existingIDs[id] && !seenStale[id] {
			seenStale[id] = true
			stale = append(stale, id)
		}
	}
	for _, id := range sets.Exclude {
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
		StationID: stationID, View: view,
		Rows: pageRows, EntityRows: pageEntities, Total: total, Page: page, Pages: pages,
		Sort: sortKey, Dir: dir, Q: q, Status: status,
		ArtistOptions: artistOptions, AlbumOptions: albumOptions, TrackOptions: trackOptions,
		SelectedArtists: selectedArtists, SelectedAlbums: selectedAlbums, SelectedTracks: selectedTracks,
		Ranges: ranges, TagColumns: tagColumns, ActiveFilters: active,
		DraftStats: draft, Tagged: taggedCount, TrackTotal: len(rows),
		TagPercent: tagPercent, TagsEnabled: taggedCount > 0,
		Stale: stale, FacetJSON: string(facetsJSON),
		matchingIDs: matchingIDs, matchingKeys: matchingKeys,
	}, nil
}

func applyBulkLineup(inc, exc, keys []string, mode string) ([]string, []string) {
	if len(keys) == 0 {
		return inc, exc
	}
	keyset := make(map[string]bool, len(keys))
	cleanKeys := make([]string, 0, len(keys))
	for _, key := range keys {
		if key == "" || keyset[key] {
			continue
		}
		keyset[key] = true
		cleanKeys = append(cleanKeys, key)
	}
	if len(cleanKeys) == 0 {
		return inc, exc
	}
	filter := func(list []string) []string {
		out := make([]string, 0, len(list))
		for _, item := range list {
			if !keyset[item] {
				out = append(out, item)
			}
		}
		return out
	}
	inc, exc = filter(inc), filter(exc)
	switch mode {
	case "include":
		inc = append(inc, cleanKeys...)
	case "exclude":
		exc = append(exc, cleanKeys...)
	}
	return config.NormalizeLineup(inc, exc)
}

func applyLibraryAction(view *libView, params url.Values, sets lineupSets) lineupSets {
	action := strings.ToLower(strings.TrimSpace(params.Get("action")))
	key := strings.TrimSpace(params.Get("key"))
	applyOne := func(inc, exc []string, itemKey, mode string) ([]string, []string) {
		if itemKey == "" {
			return inc, exc
		}
		inc = removeString(inc, itemKey)
		exc = removeString(exc, itemKey)
		if mode == "include" {
			inc = append(inc, itemKey)
		} else if mode == "exclude" {
			exc = append(exc, itemKey)
		}
		return config.NormalizeLineup(inc, exc)
	}
	switch action {
	case "include", "exclude", "clear":
		sets.Include, sets.Exclude = applyOne(sets.Include, sets.Exclude, key, action)
		return sets
	case "artist_include", "artist_exclude", "artist_clear":
		mode := strings.TrimPrefix(action, "artist_")
		clean := func(values []string) []string {
			want := rules.ArtistKey(key)
			out := make([]string, 0, len(values))
			for _, value := range values {
				if rules.ArtistKey(value) != want {
					out = append(out, value)
				}
			}
			return out
		}
		inc := clean(sets.IncludeArtists)
		exc := clean(sets.ExcludeArtists)
		if mode == "include" {
			inc = append(inc, key)
		} else if mode == "exclude" {
			exc = append(exc, key)
		}
		sets.IncludeArtists, sets.ExcludeArtists = config.NormalizeLineup(inc, exc)
		return sets
	case "album_include", "album_exclude", "album_clear":
		mode := strings.TrimPrefix(action, "album_")
		sets.IncludeAlbums, sets.ExcludeAlbums = applyOne(
			sets.IncludeAlbums, sets.ExcludeAlbums, key, mode)
		return sets
	case "clear_all":
		return lineupSets{}
	case "include_all", "exclude_all":
		if view == nil {
			return sets
		}
		mode := "include"
		if action == "exclude_all" {
			mode = "exclude"
		}
		switch view.View {
		case "artist":
			sets.IncludeArtists, sets.ExcludeArtists = applyBulkLineup(
				sets.IncludeArtists, sets.ExcludeArtists, view.matchingKeys, mode)
		case "album":
			sets.IncludeAlbums, sets.ExcludeAlbums = applyBulkLineup(
				sets.IncludeAlbums, sets.ExcludeAlbums, view.matchingKeys, mode)
		default:
			sets.Include, sets.Exclude = applyBulkLineup(
				sets.Include, sets.Exclude, view.matchingIDs, mode)
		}
		return sets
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
	raw, err := rawStations()
	if err != nil {
		serverError(w, r, "could not load stations", err)
		return
	}
	item := stationByID(raw, stationID)
	if item == nil {
		http.Error(w, "no such station", http.StatusNotFound)
		return
	}
	if !parseAnyFormOK(w, r) {
		return
	}
	params := requestParams(r)
	sets := lineupFromRequest(r, item)
	conn, ok := adminConn(w, r)
	if !ok {
		return
	}
	st, err := stationFromRequest(r, item, sets)
	if err != nil {
		serverError(w, r, "could not resolve station rules", err)
		return
	}
	action := strings.ToLower(strings.TrimSpace(params.Get("action")))
	var actionView *libView
	if action == "include_all" || action == "exclude_all" {
		actionView, err = buildLibrary(conn, stationID, st, sets, params)
		if err != nil {
			serverError(w, r, "could not build station library", err)
			return
		}
	}
	if action != "" {
		sets = applyLibraryAction(actionView, params, sets)
	}
	view, err := buildLibrary(conn, stationID, st, sets, params)
	if err != nil {
		serverError(w, r, "could not build station library", err)
		return
	}
	itemWith := itemWithLineup(item, sets)
	ctx := map[string]any{
		"item":    itemWith,
		"library": view,
		"lineup":  lineupSummaryFor(sets),
		"oob":     true,
	}
	renderFragment(w, r, "_station_library.html", ctx)
}

func buildTrackOptions(conn *sql.DB) ([]libOption, error) {
	rawRows, err := store.PlayableTracks(conn)
	if err != nil {
		return nil, fmt.Errorf("playable tracks: %w", err)
	}
	options := make([]libOption, 0, len(rawRows))
	for i := range rawRows {
		t := &rawRows[i]
		if !rules.Usable(t) {
			continue
		}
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
		options = append(options, libOption{
			Value: t.ID,
			Label: artist + " — " + t.Title + " (" + album + ")",
		})
	}
	sort.SliceStable(options, func(i, j int) bool {
		return names.NameKey(options[i].Label) < names.NameKey(options[j].Label)
	})
	return options, nil
}

// handleAdminStationLibraryOptions returns the full track option list under the
// draft station rules, regardless of the current table filters. The station form
// requests it when the track dropdown is opened, instead of shipping thousands
// of checkboxes with the page; applyFacets then hides the unavailable ones.
func handleAdminStationLibraryOptions(w http.ResponseWriter, r *http.Request) {
	stationID := r.PathValue("station_id")
	raw, err := rawStations()
	if err != nil {
		serverError(w, r, "could not load stations", err)
		return
	}
	item := stationByID(raw, stationID)
	if item == nil {
		http.Error(w, "no such station", http.StatusNotFound)
		return
	}
	if !parseAnyFormOK(w, r) {
		return
	}
	params := requestParams(r)
	selected := selectedList(params, "track")
	conn, ok := adminConn(w, r)
	if !ok {
		return
	}
	options, err := buildTrackOptions(conn)
	if err != nil {
		serverError(w, r, "could not load track options", err)
		return
	}
	have := make(map[string]bool, len(options))
	for _, opt := range options {
		have[opt.Value] = true
	}
	for _, id := range selected {
		if !have[id] {
			options = append(options, libOption{Value: id, Label: id})
		}
	}
	renderFragment(w, r, "_station_track_options.html", map[string]any{
		"options":  options,
		"selected": selected,
	})
}

func handleAdminStationLibraryGet(w http.ResponseWriter, r *http.Request) {
	stationID := r.PathValue("station_id")
	raw, err := rawStations()
	if err != nil {
		serverError(w, r, "could not load stations", err)
		return
	}
	item := stationByID(raw, stationID)
	if item == nil {
		http.Error(w, "no such station", http.StatusNotFound)
		return
	}
	if !parseAnyFormOK(w, r) {
		return
	}
	params := requestParams(r)
	sets := lineupFromItem(item)
	conn, ok := adminConn(w, r)
	if !ok {
		return
	}
	st, err := config.StationFromMap(item)
	if err != nil {
		serverError(w, r, "could not parse station configuration", err)
		return
	}
	view, err := buildLibrary(conn, stationID, st, sets, params)
	if err != nil {
		serverError(w, r, "could not build station library", err)
		return
	}
	itemWith := itemWithLineup(item, sets)
	ctx := map[string]any{
		"item":    itemWith,
		"library": view,
		"lineup":  lineupSummaryFor(sets),
		"oob":     false,
	}
	renderFragment(w, r, "_station_library.html", ctx)
}
