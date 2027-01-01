// Package config holds the process environment and the station rack.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/rxavier/spica/internal/jsonval"
	"github.com/rxavier/spica/internal/tags"
)

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

// envTruthy mirrors Python's `value.strip().lower() not in ("0","false","no","off")`;
// empty is false only for fields whose Python expression includes "" (INDEXABLE).
func envTruthy(key, def string, emptyBool bool) bool {
	v := strings.ToLower(strings.TrimSpace(env(key, def)))
	if v == "" {
		return emptyBool
	}
	return !(v == "0" || v == "false" || v == "no" || v == "off")
}

func envInt(key string, def int) int {
	v := strings.TrimSpace(env(key, ""))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spica: %s=%q is not an integer; using %d\n", key, v, def)
		return def
	}
	return n
}

func envFloat(key string, def float64) float64 {
	v := strings.TrimSpace(env(key, ""))
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spica: %s=%q is not a number; using %g\n", key, v, def)
		return def
	}
	return f
}

// Paths and upstream endpoints.
var (
	StateDir  = filepath.Clean(env("SPICA_STATE", "./state"))
	ConfigDir = filepath.Clean(env("SPICA_CONFIG", "./config"))

	IcecastURL        = strings.TrimRight(env("ICECAST_URL", "http://127.0.0.1:8020"), "/")
	IcecastOutputHost = env("ICECAST_OUTPUT_HOST", "icecast")
	IcecastOutputPort = envInt("ICECAST_OUTPUT_PORT", 8000)

	PublicURL = strings.TrimRight(env("SPICA_PUBLIC_URL", ""), "/")

	Indexable = envTruthy("SPICA_INDEXABLE", "0", false)

	MBUserAgent = env("MB_USER_AGENT", "Spica/1.0 ( https://github.com/rxavier/spica )")
)

// Audio analysis.
var (
	Analysis              = envTruthy("SPICA_ANALYSIS", "1", true)
	ModelsDir             = filepath.Join(StateDir, "models")
	ExtractDir            = filepath.Join(StateDir, "extract")
	ExtractorDir          = filepath.Join(ModelsDir, "extractor")
	BundledExtractor      = "/opt/spica-extractor/streaming_extractor_music"
	ExtractorBinary       = strings.TrimSpace(env("SPICA_EXTRACTOR", ""))
	RankerDir             = filepath.Join(ModelsDir, "ranker")
	TaggerDir             = filepath.Join(ModelsDir, "tagger")
	BackfillSlice         = 200
	AnalysisSlice         = BackfillSlice
	YearsSlice            = BackfillSlice
	MBSlice               = BackfillSlice
	AnalysisWorkers       = analysisWorkers()
	AnalysisCoverageFloor = 0.5
	RankerChunk           = 8192
)

func analysisWorkers() int {
	if n := envInt("SPICA_ANALYSIS_WORKERS", 0); n != 0 {
		return n
	}
	if runtime.NumCPU() < 2 {
		return 1
	}
	return 2
}

// Gain.
var (
	Loudness              = envTruthy("SPICA_LOUDNESS", "1", true)
	LoudnessTargetLUFS    = envFloat("SPICA_LOUDNESS_TARGET", -14)
	LoudnessPeakCeilingDB = envFloat("SPICA_LOUDNESS_CEILING", -1.0)
)

// Web UI and loop timings.
var (
	SessionSecretFile = filepath.Join(StateDir, ".session-secret")
	SessionHours      = 30 * 24
	LiqTelnet         = env("LIQ_TELNET", "mixer:1234")
	PollS             = 20
	PickCooldown      = 240
	KeepAhead         = 1
	IdleStopS         = 90
	RefreshCheckS     = 900
	IcecastPollS      = 2.0
	MinTrackS         = 30
	MBCacheTTLS       = 30 * 86400
	MBGenresTTLS      = MBCacheTTLS
	MBYearsTTLS       = MBCacheTTLS
)

var (
	CodecExt      = map[string]string{"mp3": "mp3", "opus": "opus", "flac": "flac"}
	CodecMedia    = map[string]string{"mp3": "audio/mpeg", "opus": "audio/ogg", "flac": "audio/ogg"}
	CodecBitrate  = map[string]int{"mp3": 192, "opus": 128}
	CodecLabel    = map[string]string{"mp3": "MP3 192k", "opus": "Opus 128k", "flac": "FLAC"}
	Codecs        = []string{"mp3", "opus", "flac"}
	DefaultCodecs = []string{"mp3"}
	StreamRate    = envInt("SPICA_STREAM_RATE", 44100)
)

const (
	DefaultPickK           = 16
	DefaultPickTemperature = 0.5
)

// TagRange is an inclusive post-hoc range for one tagger output. Nil means
// unbounded on that side; tracks without a value pass.
type TagRange struct {
	Min *float64 `json:"min,omitempty"`
	Max *float64 `json:"max,omitempty"`
}

// Station is one row of stations.json.
type Station struct {
	ID                     string              `json:"id"`
	Name                   string              `json:"name"`
	Tagline                string              `json:"tagline,omitempty"`
	Tags                   []string            `json:"tags,omitempty"`
	Language               string              `json:"language,omitempty"`
	Country                string              `json:"country,omitempty"`
	Logo                   string              `json:"logo,omitempty"`
	IncludeGenres          []string            `json:"include_genres,omitempty"`
	ExcludeGenres          []string            `json:"exclude_genres,omitempty"`
	IncludeArtists         []string            `json:"include_artists,omitempty"`
	ExcludeArtists         []string            `json:"exclude_artists,omitempty"`
	IncludeAlbums          []string            `json:"include_albums,omitempty"`
	ExcludeAlbums          []string            `json:"exclude_albums,omitempty"`
	YearFrom               *int                `json:"year_from,omitempty"`
	YearTo                 *int                `json:"year_to,omitempty"`
	MinDuration            *int                `json:"min_duration,omitempty"`
	MaxDuration            *int                `json:"max_duration,omitempty"`
	MinPopularity          *float64            `json:"min_popularity,omitempty"`
	MaxPopularity          *float64            `json:"max_popularity,omitempty"`
	TagRanges              map[string]TagRange `json:"tag_ranges,omitempty"`
	IncludeTracks          []string            `json:"include_tracks,omitempty"`
	ExcludeTracks          []string            `json:"exclude_tracks,omitempty"`
	Streams                []string            `json:"streams,omitempty"`
	PickMode               string              `json:"pick_mode,omitempty"`
	PickK                  int                 `json:"pick_k,omitempty"`
	PickTemperature        float64             `json:"pick_temperature,omitempty"`
	AlwaysPick             *bool               `json:"always_pick,omitempty"`
	PenalizeArtist         *bool               `json:"penalize_artist,omitempty"`
	PenalizeTransition     bool                `json:"penalize_transition,omitempty"`
	PreventStyleAnchoring  *bool               `json:"prevent_style_anchoring,omitempty"`
	WeightArtistsByCatalog *bool               `json:"weight_artists_by_catalog,omitempty"`
	// Transition cue policy: off/gentle/standard/aggressive. Empty means standard.
	// Intro/outro trim caps are optional limits in seconds; 0 means no cap.
	// CueMaxOverlap 0 keeps the preset's maximum overlap.
	CuePreset       string  `json:"cue_preset,omitempty"`
	CueMaxIntroTrim float64 `json:"cue_max_intro_trim,omitempty"`
	CueMaxOutroTrim float64 `json:"cue_max_outro_trim,omitempty"`
	CueMaxOverlap   float64 `json:"cue_max_overlap,omitempty"`

	// resolved defaults
	StreamSet                 []string `json:"-"`
	AlwaysPickVal             bool     `json:"-"`
	PenalizeArtistVal         bool     `json:"-"`
	PreventStyleAnchoringVal  bool     `json:"-"`
	WeightArtistsByCatalogVal bool     `json:"-"`
}

var stationIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

func (s *Station) Validate() error {
	if !stationIDRe.MatchString(s.ID) {
		return fmt.Errorf("station id %q must be 1-64 letters, digits, '_' or '-'", s.ID)
	}
	if s.PickMode != "topk" && s.PickMode != "argmax" {
		return fmt.Errorf("unknown pick mode %q", s.PickMode)
	}
	if s.PickK < 1 || s.PickK > 500 {
		return fmt.Errorf("pick_k must be 1..500, got %d", s.PickK)
	}
	if s.PickTemperature < 0.05 || s.PickTemperature > 5.0 {
		return fmt.Errorf("pick_temperature must be 0.05..5, got %g", s.PickTemperature)
	}
	if s.MinDuration != nil && *s.MinDuration < 0 {
		return fmt.Errorf("min_duration must be >= 0, got %d", *s.MinDuration)
	}
	if s.MaxDuration != nil && *s.MaxDuration < 0 {
		return fmt.Errorf("max_duration must be >= 0, got %d", *s.MaxDuration)
	}
	if s.MinDuration != nil && s.MaxDuration != nil && *s.MinDuration > *s.MaxDuration {
		return fmt.Errorf("min_duration %d > max_duration %d", *s.MinDuration, *s.MaxDuration)
	}
	if s.MinPopularity != nil && (*s.MinPopularity < 0 || *s.MinPopularity > 100) {
		return fmt.Errorf("min_popularity must be 0..100, got %g", *s.MinPopularity)
	}
	if s.MaxPopularity != nil && (*s.MaxPopularity < 0 || *s.MaxPopularity > 100) {
		return fmt.Errorf("max_popularity must be 0..100, got %g", *s.MaxPopularity)
	}
	switch s.CuePreset {
	case "", "off", "gentle", "standard", "aggressive":
	default:
		return fmt.Errorf("unknown cue_preset %q", s.CuePreset)
	}
	if s.CueMaxIntroTrim < 0 || s.CueMaxIntroTrim > 3600 {
		return fmt.Errorf("cue_max_intro_trim must be 0..3600 seconds, got %g", s.CueMaxIntroTrim)
	}
	if s.CueMaxOutroTrim < 0 || s.CueMaxOutroTrim > 3600 {
		return fmt.Errorf("cue_max_outro_trim must be 0..3600 seconds, got %g", s.CueMaxOutroTrim)
	}
	if s.CueMaxOverlap < 0 || s.CueMaxOverlap > 60 {
		return fmt.Errorf("cue_max_overlap must be 0..60 seconds, got %g", s.CueMaxOverlap)
	}
	if s.MinPopularity != nil && s.MaxPopularity != nil && *s.MinPopularity > *s.MaxPopularity {
		return fmt.Errorf("min_popularity %g > max_popularity %g", *s.MinPopularity, *s.MaxPopularity)
	}
	for name, rng := range s.TagRanges {
		if _, ok := tags.Target[name]; !ok {
			continue
		}
		if rng.Min != nil && rng.Max != nil && *rng.Min > *rng.Max {
			return fmt.Errorf("tag_ranges.%s: min %g > max %g", name, *rng.Min, *rng.Max)
		}
	}
	return nil
}

func cleanTrackIDs(vals []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		id := strings.TrimSpace(v)
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// NormalizeLineup trims and deduplicates the track lists, and makes excludes win
// over includes so a track is never in both.
func NormalizeLineup(include, exclude []string) ([]string, []string) {
	exclude = cleanTrackIDs(exclude)
	blocked := map[string]bool{}
	for _, id := range exclude {
		blocked[id] = true
	}
	cleanInclude := cleanTrackIDs(include)
	if len(blocked) > 0 {
		kept := cleanInclude[:0]
		for _, id := range cleanInclude {
			if !blocked[id] {
				kept = append(kept, id)
			}
		}
		cleanInclude = kept
	}
	return cleanInclude, exclude
}

// PenalizeTransitionVal reports the resolved transition-penalty toggle.
func (s *Station) PenalizeTransitionVal() bool { return s.PenalizeTransition }

func effectiveStreams(s *Station) []string {
	if len(s.StreamSet) > 0 {
		return s.StreamSet
	}
	return DefaultCodecs
}

func (s *Station) MountFor(codec string) string {
	ext := CodecExt[codec]
	if ext == "" {
		ext = "mp3"
	}
	return "/" + s.ID + "." + ext
}

func (s *Station) Mounts() []string {
	streams := effectiveStreams(s)
	out := make([]string, len(streams))
	for i, c := range streams {
		out[i] = s.MountFor(c)
	}
	return out
}

// Mount is the default stream.
func (s *Station) Mount() string { return s.MountFor(effectiveStreams(s)[0]) }

func (s *Station) HasCodec(codec string) bool {
	for _, c := range effectiveStreams(s) {
		if c == codec {
			return true
		}
	}
	return false
}

func (s *Station) PoolFile() string {
	return filepath.Join(StateDir, "pools", s.ID+".m3u")
}
func (s *Station) QueueFile() string {
	return filepath.Join(StateDir, "queue", s.ID+".txt")
}
func (s *Station) QueueLabelFile() string {
	return strings.TrimSuffix(s.QueueFile(), filepath.Ext(s.QueueFile())) + ".label"
}
func (s *Station) HistoryFile() string {
	return filepath.Join(StateDir, "history", s.ID+".jsonl")
}
func (s *Station) PicksFile() string {
	return strings.TrimSuffix(s.HistoryFile(), filepath.Ext(s.HistoryFile())) + ".picks.jsonl"
}
func (s *Station) NowFile() string {
	return filepath.Join(StateDir, "now", s.ID+".txt")
}
func (s *Station) HandoffFile() string {
	return filepath.Join(StateDir, "now", s.ID+".handoff")
}
func (s *Station) DirectiveFile() string {
	return filepath.Join(StateDir, "directives", s.ID+".json")
}

func ParseTags(values any) []string {
	var parts []string
	switch v := values.(type) {
	case string:
		v = strings.ReplaceAll(v, ";", ",")
		parts = strings.Split(v, ",")
	case []any:
		for _, x := range v {
			if x == nil {
				continue
			}
			parts = append(parts, fmt.Sprint(x))
		}
	case []string:
		return normalizeTags(v)
	}
	return normalizeTags(parts)
}

func normalizeTags(parts []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		tag := strings.Join(strings.Fields(p), " ")
		key := strings.ToLower(tag)
		if tag != "" && !seen[key] {
			seen[key] = true
			out = append(out, tag)
		}
	}
	return out
}

func ParseCodecs(raw any) []string {
	wanted := map[string]bool{}
	switch v := raw.(type) {
	case []any:
		for _, item := range v {
			switch x := item.(type) {
			case map[string]any:
				if c, ok := x["codec"].(string); ok {
					item = c
				} else {
					item = ""
				}
			}
			codec := strings.ToLower(strings.TrimSpace(fmt.Sprint(item)))
			if _, ok := CodecExt[codec]; ok {
				wanted[codec] = true
			}
		}
	case []string:
		for _, item := range v {
			codec := strings.ToLower(strings.TrimSpace(item))
			if _, ok := CodecExt[codec]; ok {
				wanted[codec] = true
			}
		}
	}
	out := make([]string, 0, len(wanted))
	for _, c := range Codecs {
		if wanted[c] {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return append([]string(nil), DefaultCodecs...)
	}
	return out
}

func asStringSlice(v any) []string {
	switch x := v.(type) {
	case nil:
		return nil
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			out = append(out, fmt.Sprint(e))
		}
		return out
	case []string:
		return x
	default:
		text := jsonval.String(x)
		if text == "" {
			return nil
		}
		return []string{text}
	}
}

func asIntPtr(v any) *int {
	if v == nil {
		return nil
	}
	if f, ok := numberFloat(v); ok {
		n := int(f)
		return &n
	}
	return nil
}

func asFloatPtr(v any) *float64 {
	if v == nil {
		return nil
	}
	if f, ok := numberFloat(v); ok {
		return &f
	}
	return nil
}

func pyTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case int:
		return x != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	default:
		return true
	}
}

func boolField(item map[string]any, key string, def bool) bool {
	v, ok := item[key]
	if !ok {
		return def
	}
	return pyTruthy(v)
}

func floatField(item map[string]any, key string, def float64) float64 {
	v, ok := item[key]
	if !ok {
		return def
	}
	if f, ok := numberFloat(v); ok {
		return f
	}
	return def
}

func numberFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

func parseTagRanges(v any) map[string]TagRange {
	raw, ok := v.(map[string]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	known := map[string]bool{}
	for _, name := range tags.ReliableTargets {
		known[name] = true
	}
	out := map[string]TagRange{}
	for name, entry := range raw {
		if !known[name] {
			continue
		}
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		var r TagRange
		if f, ok := numberFloat(m["min"]); ok {
			r.Min = &f
		}
		if f, ok := numberFloat(m["max"]); ok {
			r.Max = &f
		}
		if r.Min != nil && r.Max != nil && *r.Min > *r.Max {
			*r.Min, *r.Max = *r.Max, *r.Min
		}
		if r.Min != nil || r.Max != nil {
			out[name] = r
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// StationFromMap parses one raw stations.json entry with the same coercions and
// defaults LoadStations applies.
func StationFromMap(item map[string]any) (*Station, error) {
	st := &Station{
		ID:                 jsonval.String(item["id"]),
		Name:               jsonval.String(item["name"]),
		Tagline:            strings.TrimSpace(jsonval.String(item["tagline"])),
		Tags:               ParseTags(item["tags"]),
		Language:           strings.TrimSpace(jsonval.String(item["language"])),
		Country:            strings.ToUpper(strings.TrimSpace(jsonval.String(item["country"]))),
		Logo:               strings.TrimSpace(jsonval.String(item["logo"])),
		IncludeGenres:      asStringSlice(item["include_genres"]),
		ExcludeGenres:      asStringSlice(item["exclude_genres"]),
		IncludeArtists:     asStringSlice(item["include_artists"]),
		ExcludeArtists:     asStringSlice(item["exclude_artists"]),
		IncludeAlbums:      asStringSlice(item["include_albums"]),
		ExcludeAlbums:      asStringSlice(item["exclude_albums"]),
		YearFrom:           asIntPtr(item["year_from"]),
		YearTo:             asIntPtr(item["year_to"]),
		MinDuration:        asIntPtr(item["min_duration"]),
		MaxDuration:        asIntPtr(item["max_duration"]),
		MinPopularity:      asFloatPtr(item["min_popularity"]),
		MaxPopularity:      asFloatPtr(item["max_popularity"]),
		TagRanges:          parseTagRanges(item["tag_ranges"]),
		Streams:            ParseCodecs(item["streams"]),
		PickMode:           strings.ToLower(jsonval.String(item["pick_mode"])),
		PenalizeTransition: boolField(item, "penalize_transition", false),
		CuePreset:          strings.ToLower(strings.TrimSpace(jsonval.String(item["cue_preset"]))),
		CueMaxIntroTrim:    floatField(item, "cue_max_intro_trim", 0),
		CueMaxOutroTrim:    floatField(item, "cue_max_outro_trim", 0),
		CueMaxOverlap:      floatField(item, "cue_max_overlap", 0),
	}
	if st.CuePreset == "" {
		st.CuePreset = "standard"
	}
	st.IncludeArtists, st.ExcludeArtists = NormalizeLineup(st.IncludeArtists, st.ExcludeArtists)
	st.IncludeAlbums, st.ExcludeAlbums = NormalizeLineup(st.IncludeAlbums, st.ExcludeAlbums)
	st.IncludeTracks, st.ExcludeTracks = NormalizeLineup(
		asStringSlice(item["include_tracks"]), asStringSlice(item["exclude_tracks"]))
	if st.PickMode == "" {
		st.PickMode = "topk"
	}
	st.PickK = DefaultPickK
	if v, ok := item["pick_k"]; ok && pyTruthy(v) {
		if f, ok := numberFloat(v); ok {
			st.PickK = int(f)
		}
	}
	st.PickTemperature = DefaultPickTemperature
	if v, ok := item["pick_temperature"]; ok && pyTruthy(v) {
		if f, ok := numberFloat(v); ok {
			st.PickTemperature = f
		}
	}
	st.AlwaysPickVal = boolField(item, "always_pick", true)
	st.PenalizeArtistVal = boolField(item, "penalize_artist", true)
	st.PreventStyleAnchoringVal = boolField(item, "prevent_style_anchoring", true)
	st.WeightArtistsByCatalogVal = boolField(item, "weight_artists_by_catalog", false)
	st.StreamSet = st.Streams
	if err := st.Validate(); err != nil {
		return nil, fmt.Errorf("station %s: %w", st.ID, err)
	}
	return st, nil
}

// LoadStations reads stations.json (or the given path).
func LoadStations(path string) ([]*Station, error) {
	if path == "" {
		path = filepath.Join(ConfigDir, "stations.json")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Stations []map[string]any `json:"stations"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	out := make([]*Station, 0, len(doc.Stations))
	for _, item := range doc.Stations {
		st, err := StationFromMap(item)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, nil
}

func EnsureDirs() error {
	dirs := []string{StateDir}
	for _, sub := range []string{"pools", "queue", "history", "logs", "now", "directives", "art", "models", "extract"} {
		dirs = append(dirs, filepath.Join(StateDir, sub))
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("state directory %s: %w", dir, err)
		}
	}
	for _, dir := range dirs {
		fh, err := os.CreateTemp(dir, ".write-check-*")
		if err != nil {
			return fmt.Errorf("state directory %s is not writable: %w", dir, err)
		}
		name := fh.Name()
		if err := fh.Close(); err != nil {
			_ = os.Remove(name)
			return fmt.Errorf("state directory %s: %w", dir, err)
		}
		if err := os.Remove(name); err != nil {
			return fmt.Errorf("state directory %s: %w", dir, err)
		}
	}
	return nil
}
