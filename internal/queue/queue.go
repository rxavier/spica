// Package queue writes the per-station queue slot and the bounded JSONL history
// and pick ledgers. One queue file is one slot: the first writer wins and a second
// push is refused rather than overwriting a track the mixer has not taken yet.
package queue

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"

	"github.com/rxavier/spica/internal/atomic"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/ledger"
	"github.com/rxavier/spica/internal/subsonic"
)

// Ledger tail bounds. A file is rewritten only once it outgrows the byte cap.
const (
	PlaysKept     = 10_000
	PlaysMaxBytes = 3_500_000
	PicksKept     = 2_500
	PicksMaxBytes = 25_000_000
)

// DupeAnnounceS is how close two identical announces may be before they are the
// same play repeated after a restart.
const DupeAnnounceS = 120.0

var (
	historyLock sync.Mutex
	picksLock   sync.Mutex
)

func _write(station *config.Station, uri, label string) error {
	// The label goes first, so the queue file existing means its label exists too.
	if err := atomic.Write(station.QueueLabelFile(), strings.TrimSpace(label)+"\n", nil); err != nil {
		return err
	}
	return atomic.Write(station.QueueFile(), uri+"\n", nil)
}

// Push hands the mixer the next track. False when one is already waiting.
func Push(station *config.Station, uri, label string) (bool, error) {
	if _, err := os.Stat(station.QueueFile()); err == nil {
		return false, nil
	}
	if err := _write(station, uri, label); err != nil {
		return false, err
	}
	return true, nil
}

// Replace takes the slot whether or not it is free and returns the track id it
// displaced.
func Replace(station *config.Station, uri, label string) (string, error) {
	displaced := ""
	if data, err := os.ReadFile(station.QueueFile()); err == nil {
		displaced = subsonic.SongID(strings.TrimSpace(string(data)))
	}
	if err := _write(station, uri, label); err != nil {
		return displaced, err
	}
	return displaced, nil
}

// Clear drops an unconsumed queue slot. The URI file is overwritten with an empty
// slot instead of unlinked so the Liquidsoap poll never races a missing file.
func Clear(station *config.Station) {
	if _, err := os.Stat(station.QueueFile()); err != nil {
		return
	}
	_ = atomic.Write(station.QueueFile(), "", nil)
	_ = os.Remove(station.QueueLabelFile())
}

// Queued returns the label of the track waiting for the mixer, or "" once taken.
func Queued(station *config.Station) string {
	if _, err := os.Stat(station.QueueFile()); err != nil {
		return ""
	}
	data, err := os.ReadFile(station.QueueLabelFile())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func trim(path string, keep, maxBytes int64) {
	info, err := os.Stat(path)
	if err != nil || info.Size() <= maxBytes {
		return
	}
	lines, err := ledger.ReadTail(path, int(keep))
	if err != nil {
		return
	}
	var b strings.Builder
	for _, line := range lines {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	_ = atomic.Write(path, b.String(), nil)
}

type historyEntry struct {
	T      string `json:"t"`
	ID     string `json:"id"`
	Title  string `json:"title"`
	Artist string `json:"artist"`
	Source string `json:"source"`
	Why    string `json:"why"`
}

// Record appends one play to a station's history ledger.
func Record(station *config.Station, trackID, title, artist, source, why string) error {
	if err := os.MkdirAll(filepath.Dir(station.HistoryFile()), 0o755); err != nil {
		return err
	}
	entry := historyEntry{
		T:      ledger.UTCStamp(),
		ID:     trackID,
		Title:  title,
		Artist: artist,
		Source: source,
		Why:    why,
	}
	data, err := encodeJSONLine(entry)
	if err != nil {
		return err
	}
	historyLock.Lock()
	defer historyLock.Unlock()
	fh, err := os.OpenFile(station.HistoryFile(), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666)
	if err != nil {
		return err
	}
	if _, err := fh.Write(data); err != nil {
		_ = fh.Close()
		return err
	}
	if err := fh.Close(); err != nil {
		return err
	}
	trim(station.HistoryFile(), PlaysKept, PlaysMaxBytes)
	return nil
}

// SplitTitle splits Icecast's "Artist - Song" into its parts.
func SplitTitle(raw string) (artist, song string) {
	raw = strings.TrimSpace(raw)
	if idx := strings.Index(raw, " - "); idx >= 0 {
		return strings.TrimSpace(raw[:idx]), strings.TrimSpace(raw[idx+3:])
	}
	return "", raw
}

type pickEntry struct {
	T             string             `json:"t"`
	ID            string             `json:"id"`
	Title         string             `json:"title"`
	Artist        string             `json:"artist"`
	Reason        string             `json:"reason"`
	Presence      string             `json:"presence"`
	Strategy      string             `json:"strategy,omitempty"`
	Coverage      any                `json:"coverage,omitempty"`
	Score         any                `json:"score,omitempty"`
	Post          any                `json:"post,omitempty"`
	Ceiling       any                `json:"ceiling,omitempty"`
	Year          any                `json:"year,omitempty"`
	PenaltyDetail map[string]float64 `json:"penalty_detail,omitempty"`
	YearEscape    bool               `json:"year_escape,omitempty"`
	ArtistRank    *int               `json:"artist_rank,omitempty"`
	Candidates    any                `json:"candidates,omitempty"`
	Penalties     any                `json:"penalties,omitempty"`
	Top           any                `json:"top,omitempty"`
}

// RecordPick appends what the picker chose to the station's pick ledger.
func RecordPick(station *config.Station, trackID, title, artist, reason, presence string,
	detail map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(station.HistoryFile()), 0o755); err != nil {
		return err
	}
	entry := pickEntry{
		T:        ledger.UTCStamp(),
		ID:       trackID,
		Title:    title,
		Artist:   artist,
		Reason:   reason,
		Presence: presence,
	}
	if len(detail) > 0 {
		if v, ok := detail["strategy"]; ok && truthy(v) {
			entry.Strategy = truncateRunes(anyString(v), 24)
		}
		if v, ok := detail["coverage"]; ok && !isNil(v) {
			entry.Coverage = v
		}
		if v, ok := detail["score"]; ok && !isNil(v) {
			entry.Score = v
		}
		if v, ok := detail["post"]; ok && !isNil(v) {
			entry.Post = v
		}
		if v, ok := detail["ceiling"]; ok && !isNil(v) {
			entry.Ceiling = v
		}
		if v, ok := detail["year"]; ok && !isNil(v) {
			entry.Year = v
		}
		if v, ok := detail["penalty_detail"]; ok && truthy(v) {
			if penalties := penaltyDetail(v); len(penalties) > 0 {
				entry.PenaltyDetail = penalties
			}
		}
		if v, ok := detail["year_escape"]; ok && truthy(v) {
			entry.YearEscape = true
		}
		if v, ok := detail["artist_rank"]; ok && !isNil(v) {
			if n, ok := toInt(v); ok {
				entry.ArtistRank = &n
			}
		}
		if v, ok := detail["candidates"]; ok && !isNil(v) {
			entry.Candidates = v
		}
		if v, ok := detail["penalties"]; ok && truthy(v) {
			if list, ok := truncateSlice(v, 12); ok && len(list) > 0 {
				entry.Penalties = list
			}
		}
		if v, ok := detail["top"]; ok && truthy(v) {
			if list, ok := truncateSlice(v, 64); ok && len(list) > 0 {
				entry.Top = list
			}
		}
	}
	data, err := encodeJSONLine(entry)
	if err != nil {
		return err
	}
	picksLock.Lock()
	defer picksLock.Unlock()
	fh, err := os.OpenFile(station.PicksFile(), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666)
	if err != nil {
		return err
	}
	if _, err := fh.Write(data); err != nil {
		_ = fh.Close()
		return err
	}
	if err := fh.Close(); err != nil {
		return err
	}
	trim(station.PicksFile(), PicksKept, PicksMaxBytes)
	return nil
}

// Recent returns the last n plays, newest last, collapsing a restart's
// re-announce of the same track within DupeAnnounceS.
func Recent(station *config.Station, count ...int) []map[string]any {
	want := 20
	if len(count) > 0 {
		want = count[0]
	}
	if want < 1 {
		want = 1
	}
	grab := want + 4
	for {
		out := make([]map[string]any, 0, grab)
		lines, err := ledger.ReadTail(station.HistoryFile(), grab)
		if err != nil {
			return out
		}
		for _, line := range lines {
			var entry map[string]any
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				continue
			}
			if len(out) > 0 {
				last := out[len(out)-1]
				if reflect.DeepEqual(last["artist"], entry["artist"]) &&
					reflect.DeepEqual(last["title"], entry["title"]) {
					first := ledger.ParseStamp(anyString(last["t"]))
					second := ledger.ParseStamp(anyString(entry["t"]))
					if first == nil || second == nil || *second-*first <= DupeAnnounceS {
						continue
					}
				}
			}
			out = append(out, entry)
		}
		if len(out) >= want || len(lines) < grab {
			if len(out) > want {
				return out[len(out)-want:]
			}
			return out
		}
		grab *= 2
	}
}

// RecentIDs returns the ids of the last n plays.
func RecentIDs(station *config.Station, count ...int) map[string]struct{} {
	n := 40
	if len(count) > 0 {
		n = count[0]
	}
	out := make(map[string]struct{})
	for _, entry := range Recent(station, n) {
		if v, ok := entry["id"]; ok && truthy(v) {
			out[anyString(v)] = struct{}{}
		}
	}
	return out
}

func encodeJSONLine(value any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func roundTo(value float64, digits int) float64 {
	text := strconv.FormatFloat(value, 'f', digits, 64)
	rounded, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return value
	}
	return rounded
}

func penaltyDetail(v any) map[string]float64 {
	out := make(map[string]float64)
	switch m := v.(type) {
	case map[string]any:
		for name, value := range m {
			if f, ok := toFloat(value); ok {
				out[fmt.Sprint(name)] = roundTo(f, 3)
			}
		}
	case map[string]float64:
		for name, value := range m {
			out[name] = roundTo(value, 3)
		}
	case map[string]int:
		for name, value := range m {
			out[name] = roundTo(float64(value), 3)
		}
	default:
		rv := reflect.ValueOf(v)
		if rv.IsValid() && rv.Kind() == reflect.Map && rv.Type().Key().Kind() == reflect.String {
			iter := rv.MapRange()
			for iter.Next() {
				if f, ok := toFloat(iter.Value().Interface()); ok {
					out[iter.Key().String()] = roundTo(f, 3)
				}
			}
		}
	}
	return out
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	}
	rv := reflect.ValueOf(v)
	if rv.IsValid() {
		switch rv.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			return float64(rv.Int()), true
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			return float64(rv.Uint()), true
		case reflect.Float32, reflect.Float64:
			return rv.Float(), true
		}
	}
	return 0, false
}

func toInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(math.Trunc(x)), true
	case float32:
		return int(math.Trunc(float64(x))), true
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n), true
		}
		if f, err := x.Float64(); err == nil {
			return int(math.Trunc(f)), true
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n, true
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
			return int(math.Trunc(f)), true
		}
	}
	return 0, false
}

func truncateSlice(v any, limit int) ([]any, bool) {
	rv := reflect.ValueOf(v)
	if !rv.IsValid() {
		return nil, false
	}
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return nil, false
	}
	n := rv.Len()
	if n > limit {
		n = limit
	}
	out := make([]any, n)
	for i := 0; i < n; i++ {
		out[i] = rv.Index(i).Interface()
	}
	return out, true
}

func truncateRunes(s string, limit int) string {
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit])
}

func isNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Ptr, reflect.Slice:
		return rv.IsNil()
	}
	return false
}

func truthy(v any) bool {
	if isNil(v) {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case float32:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case json.Number:
		f, err := x.Float64()
		return err == nil && f != 0
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice, reflect.Array, reflect.Map:
		return rv.Len() > 0
	case reflect.Ptr, reflect.Interface:
		return !rv.IsNil()
	}
	return true
}

func anyString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}
