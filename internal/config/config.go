// Package config holds the process environment and the station rack.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

func envTrim(key, def string) string { return strings.TrimSpace(env(key, def)) }

func envBool(key, def string) bool {
	v := strings.ToLower(strings.TrimSpace(env(key, def)))
	return !(v == "0" || v == "false" || v == "no" || v == "off" || v == "")
}

func envInt(key string, def int) int {
	v := strings.TrimSpace(env(key, ""))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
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
		return def
	}
	return f
}

// Paths and upstream endpoints.
var (
	StateDir  = filepath.Clean(env("SPICA_STATE", "./state"))
	ConfigDir = filepath.Clean(env("SPICA_CONFIG", "./config"))

	NavidromeURL  = strings.TrimRight(env("NAVIDROME_URL", "http://127.0.0.1:4533"), "/")
	NavidromeUser = env("NAVIDROME_USER", "")
	NavidromePass = env("NAVIDROME_PASS", "")

	IcecastURL        = strings.TrimRight(env("ICECAST_URL", "http://127.0.0.1:8020"), "/")
	IcecastOutputHost = env("ICECAST_OUTPUT_HOST", "icecast")
	IcecastOutputPort = envInt("ICECAST_OUTPUT_PORT", 8000)

	PublicURL = strings.TrimRight(env("SPICA_PUBLIC_URL", ""), "/")

	Indexable = envBool("SPICA_INDEXABLE", "0")

	MBUserAgent = env("MB_USER_AGENT", "Spica/1.0 ( https://github.com/rxavier/spica )")
)

// Audio analysis.
var (
	Analysis              = envBool("SPICA_ANALYSIS", "1")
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
	Loudness           = envBool("SPICA_LOUDNESS", "1")
	LoudnessTargetLUFS = envFloat("SPICA_LOUDNESS_TARGET", -14)
	LoudnessMaxBoostDB = 6.0
	LoudnessMaxCutDB   = 12.0
)

// Web UI and loop timings.
var (
	AdminPassword     = env("SPICA_ADMIN_PASSWORD", "")
	SessionSecretFile = filepath.Join(StateDir, ".session-secret")
	SessionHours      = 12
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

// Station is one row of stations.json.
type Station struct {
	ID                  string   `json:"id"`
	Name                string   `json:"name"`
	Tagline             string   `json:"tagline,omitempty"`
	Tags                []string `json:"tags,omitempty"`
	Language            string   `json:"language,omitempty"`
	Country             string   `json:"country,omitempty"`
	Logo                string   `json:"logo,omitempty"`
	Genres              []string `json:"include_genres,omitempty"`
	Artists             []string `json:"include_artists,omitempty"`
	ExcludeGenres       []string `json:"exclude_genres,omitempty"`
	ExcludeArtists      []string `json:"exclude_artists,omitempty"`
	YearFrom            *int     `json:"year_from,omitempty"`
	YearTo              *int     `json:"year_to,omitempty"`
	MinDuration         *int     `json:"min_duration,omitempty"`
	MaxDuration         *int     `json:"max_duration,omitempty"`
	MinPopularity       *int     `json:"min_popularity,omitempty"`
	MaxPopularity       *int     `json:"max_popularity,omitempty"`
	Streams             []string `json:"streams,omitempty"`
	PickMode            string   `json:"pick_mode,omitempty"`
	PickK               int      `json:"pick_k,omitempty"`
	PickTemperature     float64  `json:"pick_temperature,omitempty"`
	AlwaysPick          *bool    `json:"always_pick,omitempty"`
	PenalizeGenre       *bool    `json:"penalize_genre,omitempty"`
	PenalizeYear        *bool    `json:"penalize_year,omitempty"`
	PenalizeArtist      *bool    `json:"penalize_artist,omitempty"`
	ExcludeInstrumental bool     `json:"exclude_instrumental,omitempty"`
	PenalizeTransition  bool     `json:"penalize_transition,omitempty"`

	// resolved defaults
	StreamSet         []string `json:"-"`
	AlwaysPickVal     bool     `json:"-"`
	PenalizeGenreVal  bool     `json:"-"`
	PenalizeYearVal   bool     `json:"-"`
	PenalizeArtistVal bool     `json:"-"`
}

func (s *Station) Validate() error {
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
		return fmt.Errorf("min_popularity must be 0..100, got %d", *s.MinPopularity)
	}
	if s.MaxPopularity != nil && (*s.MaxPopularity < 0 || *s.MaxPopularity > 100) {
		return fmt.Errorf("max_popularity must be 0..100, got %d", *s.MaxPopularity)
	}
	if s.MinPopularity != nil && s.MaxPopularity != nil && *s.MinPopularity > *s.MaxPopularity {
		return fmt.Errorf("min_popularity %d > max_popularity %d", *s.MinPopularity, *s.MaxPopularity)
	}
	return nil
}

// PenalizeTransitionVal reports the resolved transition-penalty toggle.
func (s *Station) PenalizeTransitionVal() bool { return s.PenalizeTransition }

func (s *Station) MountFor(codec string) string {
	ext := CodecExt[codec]
	if ext == "" {
		ext = "mp3"
	}
	return "/" + s.ID + "." + ext
}

func (s *Station) Mounts() []string {
	out := make([]string, len(s.StreamSet))
	for i, c := range s.StreamSet {
		out[i] = s.MountFor(c)
	}
	return out
}

// Mount is the default stream.
func (s *Station) Mount() string { return s.MountFor(s.StreamSet[0]) }

func (s *Station) HasCodec(codec string) bool {
	for _, c := range s.StreamSet {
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

func ParseTags(values any) []string {
	var parts []string
	switch v := values.(type) {
	case string:
		v = strings.ReplaceAll(v, ";", ",")
		parts = strings.Split(v, ",")
	case []any:
		for _, x := range v {
			parts = append(parts, fmt.Sprint(x))
		}
	case []string:
		parts = v
	}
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
		return []string{fmt.Sprint(x)}
	}
}

func asIntPtr(v any) *int {
	switch x := v.(type) {
	case nil:
		return nil
	case float64:
		n := int(x)
		return &n
	case int:
		return &x
	}
	return nil
}

func asString(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

func asBool(v any, def bool) bool {
	if v == nil {
		return def
	}
	if b, ok := v.(bool); ok {
		return b
	}
	return def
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
		st := &Station{
			ID:                  asString(item["id"]),
			Name:                asString(item["name"]),
			Tagline:             strings.TrimSpace(asString(item["tagline"])),
			Tags:                ParseTags(item["tags"]),
			Language:            strings.TrimSpace(asString(item["language"])),
			Country:             strings.ToUpper(strings.TrimSpace(asString(item["country"]))),
			Logo:                strings.TrimSpace(asString(item["logo"])),
			Genres:              asStringSlice(item["include_genres"]),
			Artists:             asStringSlice(item["include_artists"]),
			ExcludeGenres:       asStringSlice(item["exclude_genres"]),
			ExcludeArtists:      asStringSlice(item["exclude_artists"]),
			YearFrom:            asIntPtr(item["year_from"]),
			YearTo:              asIntPtr(item["year_to"]),
			MinDuration:         asIntPtr(item["min_duration"]),
			MaxDuration:         asIntPtr(item["max_duration"]),
			MinPopularity:       asIntPtr(item["min_popularity"]),
			MaxPopularity:       asIntPtr(item["max_popularity"]),
			Streams:             ParseCodecs(item["streams"]),
			PickMode:            strings.ToLower(asString(item["pick_mode"])),
			ExcludeInstrumental: asBool(item["exclude_instrumental"], false),
			PenalizeTransition:  asBool(item["penalize_transition"], false),
		}
		if st.PickMode == "" {
			st.PickMode = "topk"
		}
		if v, ok := item["pick_k"]; ok && v != nil {
			switch x := v.(type) {
			case float64:
				st.PickK = int(x)
			case int:
				st.PickK = x
			}
		}
		if st.PickK == 0 {
			st.PickK = DefaultPickK
		}
		if v, ok := item["pick_temperature"]; ok && v != nil {
			switch x := v.(type) {
			case float64:
				st.PickTemperature = x
			case int:
				st.PickTemperature = float64(x)
			}
		}
		if st.PickTemperature == 0 {
			st.PickTemperature = DefaultPickTemperature
		}
		st.AlwaysPickVal = asBool(item["always_pick"], true)
		st.PenalizeGenreVal = asBool(item["penalize_genre"], false)
		st.PenalizeYearVal = asBool(item["penalize_year"], true)
		st.PenalizeArtistVal = asBool(item["penalize_artist"], true)
		st.StreamSet = st.Streams
		if len(st.StreamSet) == 0 {
			st.StreamSet = append([]string(nil), DefaultCodecs...)
		}
		if err := st.Validate(); err != nil {
			return nil, fmt.Errorf("station %s: %w", st.ID, err)
		}
		out = append(out, st)
	}
	return out, nil
}

func EnsureDirs() error {
	for _, sub := range []string{"pools", "queue", "history", "logs", "now"} {
		if err := os.MkdirAll(filepath.Join(StateDir, sub), 0o755); err != nil {
			return err
		}
	}
	return nil
}
