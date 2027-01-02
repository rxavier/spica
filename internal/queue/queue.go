// Package queue writes the per-station queue slot and the bounded JSONL history
// and pick ledgers. One queue file is one slot: the first writer wins and a second
// push is refused rather than overwriting a track the mixer has not taken yet.
package queue

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/rxavier/spica/internal/atomic"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/jsonval"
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
	slotLocks   sync.Map // map[string]*sync.Mutex keyed by queue file path
)

func lockSlot(station *config.Station) func() {
	value, _ := slotLocks.LoadOrStore(station.QueueFile(), &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func _write(station *config.Station, uri, label string) error {
	// The label goes first, so the queue file existing means its label exists too.
	if err := atomic.Write(station.QueueLabelFile(), strings.TrimSpace(label)+"\n", nil); err != nil {
		return err
	}
	return atomic.Write(station.QueueFile(), uri+"\n", nil)
}

// Push hands the mixer the next track. False when one is already waiting.
func Push(station *config.Station, uri, label string) (bool, error) {
	unlock := lockSlot(station)
	defer unlock()
	if data, err := os.ReadFile(station.QueueFile()); err == nil {
		if strings.TrimSpace(string(data)) != "" {
			return false, nil
		}
	} else if !os.IsNotExist(err) {
		return false, err
	}
	if err := _write(station, uri, label); err != nil {
		_ = os.Remove(station.QueueLabelFile())
		return false, err
	}
	return true, nil
}

// Replace takes the slot whether or not it is free and returns the track id it
// displaced.
func Replace(station *config.Station, uri, label string) (string, error) {
	unlock := lockSlot(station)
	defer unlock()
	displaced := ""
	if data, err := os.ReadFile(station.QueueFile()); err == nil {
		displaced = subsonic.SongID(strings.TrimSpace(string(data)))
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("read queue slot: %w", err)
	}
	oldLabel, labelErr := os.ReadFile(station.QueueLabelFile())
	if err := _write(station, uri, label); err != nil {
		if labelErr == nil {
			_ = atomic.Write(station.QueueLabelFile(), string(oldLabel), nil)
		} else {
			_ = os.Remove(station.QueueLabelFile())
		}
		return displaced, err
	}
	return displaced, nil
}

// Clear drops an unconsumed queue slot. The URI file is overwritten with an empty
// slot instead of unlinked so the Liquidsoap poll never races a missing file.
func Clear(station *config.Station) error {
	unlock := lockSlot(station)
	defer unlock()
	if _, err := os.Stat(station.QueueFile()); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat queue slot: %w", err)
	}
	if err := atomic.Write(station.QueueFile(), "", nil); err != nil {
		return fmt.Errorf("clear queue slot: %w", err)
	}
	if err := os.Remove(station.QueueLabelFile()); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("clear queue label: %w", err)
	}
	return nil
}

// Queued returns the label of the track waiting for the mixer, or "" once taken.
func Queued(station *config.Station) string {
	unlock := lockSlot(station)
	defer unlock()
	if _, err := os.Stat(station.QueueFile()); err != nil {
		return ""
	}
	data, err := os.ReadFile(station.QueueLabelFile())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// QueuedID returns the library id in the local queue slot, or "" when absent.
func QueuedID(station *config.Station) string {
	unlock := lockSlot(station)
	defer unlock()
	data, err := os.ReadFile(station.QueueFile())
	if err != nil {
		return ""
	}
	return subsonic.SongID(strings.TrimSpace(string(data)))
}

func trim(path string, keep, maxBytes int64) {
	info, err := os.Stat(path)
	if err != nil || info.Size() <= maxBytes {
		return
	}
	lines, err := ledger.ReadTail(path, int(keep))
	if err != nil {
		log.Printf("queue: trim %s: %v", path, err)
		return
	}
	var b strings.Builder
	for _, line := range lines {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	if err := atomic.Write(path, b.String(), nil); err != nil {
		log.Printf("queue: trim %s: %v", path, err)
	}
}

type historyEntry struct {
	T           string `json:"t"`
	ID          string `json:"id"`
	Title       string `json:"title"`
	Artist      string `json:"artist"`
	Source      string `json:"source"`
	Why         string `json:"why"`
	YearEscape  bool   `json:"year_escape,omitempty"`
	StyleEscape bool   `json:"style_escape,omitempty"`
	Boundary    bool   `json:"boundary,omitempty"`
	OffAir      bool   `json:"offair,omitempty"`
}

func appendHistory(station *config.Station, entry historyEntry) error {
	if err := os.MkdirAll(filepath.Dir(station.HistoryFile()), 0o755); err != nil {
		return err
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

// Record appends one play to a station's history ledger.
func Record(station *config.Station, trackID, title, artist, source, why string) error {
	entry := historyEntry{
		T:      ledger.UTCStamp(),
		ID:     trackID,
		Title:  title,
		Artist: artist,
		Source: source,
		Why:    why,
	}
	if source == ledger.SourcePicker || source == "" {
		pick, pickErr := ledger.PickForE(station, trackID, title)
		if pickErr != nil {
			log.Printf("queue: read pick for %s: %v", trackID, pickErr)
		} else if len(pick) > 0 {
			entry.YearEscape = jsonval.Truthy(pick["year_escape"])
			entry.StyleEscape = jsonval.Truthy(pick["style_escape"])
		}
	}
	return appendHistory(station, entry)
}

// RecordOffAir appends one play from the synthetic off-air timeline.
func RecordOffAir(station *config.Station, trackID, title, artist, source, why string,
	yearEscape, styleEscape bool) error {
	return appendHistory(station, historyEntry{
		T:           ledger.UTCStamp(),
		ID:          trackID,
		Title:       title,
		Artist:      artist,
		Source:      source,
		Why:         why,
		YearEscape:  yearEscape,
		StyleEscape: styleEscape,
		OffAir:      true,
	})
}

// NowLine formats a track start for the mixer's now file. The library track id
// rides after a tab so play history can record the exact row it aired instead of
// guessing between duplicate artist/title rows.
func NowLine(id, artist, title string) string {
	line := artist + " - " + title
	id = strings.NewReplacer("\t", "", "\r", "", "\n", "").Replace(strings.TrimSpace(id))
	if id == "" {
		return line
	}
	return line + "\t" + id
}

// SplitNowLine splits a now-file line into its optional track id and the
// Icecast-style "Artist - Song" parts. Legacy lines without the tab id return
// an empty id.
func SplitNowLine(raw string) (id, artist, song string) {
	raw = strings.TrimSpace(raw)
	if idx := strings.LastIndexByte(raw, '\t'); idx >= 0 {
		id = strings.TrimSpace(raw[idx+1:])
		raw = strings.TrimSpace(raw[:idx])
	}
	if idx := strings.Index(raw, " - "); idx >= 0 {
		return id, strings.TrimSpace(raw[:idx]), strings.TrimSpace(raw[idx+3:])
	}
	return id, "", raw
}

// SplitTitle splits Icecast's "Artist - Song" into its parts, ignoring an
// optional trailing now-file track id.
func SplitTitle(raw string) (artist, song string) {
	_, artist, song = SplitNowLine(raw)
	return artist, song
}

// WithoutNowID strips the optional trailing track-id field from a now line for
// display or API output.
func WithoutNowID(raw string) string {
	raw = strings.TrimSpace(raw)
	if idx := strings.LastIndexByte(raw, '\t'); idx >= 0 {
		return strings.TrimSpace(raw[:idx])
	}
	return raw
}

type pickEntry struct {
	T             string             `json:"t"`
	ID            string             `json:"id"`
	Title         string             `json:"title"`
	Artist        string             `json:"artist"`
	Reason        string             `json:"reason"`
	Presence      string             `json:"presence"`
	OffAir        bool               `json:"offair,omitempty"`
	Strategy      string             `json:"strategy,omitempty"`
	Coverage      any                `json:"coverage,omitempty"`
	Score         any                `json:"score,omitempty"`
	Post          any                `json:"post,omitempty"`
	Ceiling       any                `json:"ceiling,omitempty"`
	Year          any                `json:"year,omitempty"`
	PenaltyDetail map[string]float64 `json:"penalty_detail,omitempty"`
	YearEscape    bool               `json:"year_escape,omitempty"`
	StyleEscape   bool               `json:"style_escape,omitempty"`
	DirectiveGen  int64              `json:"directive_generation,omitempty"`
	ResetAnchor   bool               `json:"reset_style_anchor,omitempty"`
	ArtistRank    *int               `json:"artist_rank,omitempty"`
	Candidates    any                `json:"candidates,omitempty"`
	Penalties     any                `json:"penalties,omitempty"`
	Top           any                `json:"top,omitempty"`
}

// RecordPick appends what the picker chose to the station's pick ledger.
func RecordPick(station *config.Station, trackID, title, artist, reason, presence string,
	detail map[string]any) error {
	return recordPick(station, trackID, title, artist, reason, presence, detail, false)
}

// RecordPickOffAir appends an off-air picker choice to the same pick ledger.
func RecordPickOffAir(station *config.Station, trackID, title, artist, reason string,
	detail map[string]any) error {
	return recordPick(station, trackID, title, artist, reason, "", detail, true)
}

func recordPick(station *config.Station, trackID, title, artist, reason, presence string,
	detail map[string]any, offAir bool) error {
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
		OffAir:   offAir,
	}
	if len(detail) > 0 {
		if v, ok := detail["strategy"]; ok && jsonval.Truthy(v) {
			entry.Strategy = truncateRunes(jsonval.String(v), 24)
		}
		if v, ok := detail["coverage"]; ok && v != nil {
			entry.Coverage = v
		}
		if v, ok := detail["score"]; ok && v != nil {
			entry.Score = v
		}
		if v, ok := detail["post"]; ok && v != nil {
			entry.Post = v
		}
		if v, ok := detail["ceiling"]; ok && v != nil {
			entry.Ceiling = v
		}
		if v, ok := detail["year"]; ok && v != nil {
			entry.Year = v
		}
		if v, ok := detail["penalty_detail"]; ok && jsonval.Truthy(v) {
			if penalties := penaltyDetail(v); len(penalties) > 0 {
				entry.PenaltyDetail = penalties
			}
		}
		if v, ok := detail["year_escape"]; ok && jsonval.Truthy(v) {
			entry.YearEscape = true
		}
		if v, ok := detail["style_escape"]; ok && jsonval.Truthy(v) {
			entry.StyleEscape = true
		}
		if v, ok := detail["directive_generation"]; ok {
			if n, ok := toInt(v); ok {
				entry.DirectiveGen = int64(n)
			}
		}
		if v, ok := detail["reset_style_anchor"]; ok && jsonval.Truthy(v) {
			entry.ResetAnchor = true
		}
		if v, ok := detail["artist_rank"]; ok && v != nil {
			if n, ok := toInt(v); ok {
				entry.ArtistRank = &n
			}
		}
		if v, ok := detail["candidates"]; ok && v != nil {
			entry.Candidates = v
		}
		if v, ok := detail["penalties"]; ok && jsonval.Truthy(v) {
			if list := truncateStrings(v, 12); len(list) > 0 {
				entry.Penalties = list
			}
		}
		if v, ok := detail["top"]; ok && jsonval.Truthy(v) {
			if list := truncateTop(v, 64); len(list) > 0 {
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

func editHistory(station *config.Station, edit func(lines [][]byte) (bool, error)) error {
	historyLock.Lock()
	defer historyLock.Unlock()
	return editHistoryLocked(station.HistoryFile(), edit)
}

func editHistoryLocked(path string, edit func(lines [][]byte) (bool, error)) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	data = bytes.TrimRight(data, "\n")
	if len(data) == 0 {
		return nil
	}
	lines := bytes.Split(data, []byte("\n"))
	changed, err := edit(lines)
	if err != nil || !changed {
		return err
	}
	info, statErr := os.Stat(path)
	mode := os.FileMode(0o644)
	if statErr == nil {
		mode = info.Mode().Perm()
	}
	out := append(bytes.Join(lines, []byte("\n")), '\n')
	return atomic.WriteBytes(path, out, &mode)
}

// MarkSkipped flags the newest play as skipped when it is trackID, along with
// a contiguous duplicate-announce tail of the same id. An older matching airing
// separated by another track is never rewritten.
func MarkSkipped(station *config.Station, trackID string) error {
	return editLatestRun(station, trackID, "skipped", "")
}

// MarkBoundary flags the newest play as the boundary track a listener joined
// during, so the picker's hard guards keep counting that airing after it leaves
// the current-track slot. Empty trackID marks the newest play.
func MarkBoundary(station *config.Station, trackID string) error {
	if strings.TrimSpace(trackID) != "" {
		if err := editLatestRun(station, trackID, "boundary", ""); err != nil {
			return err
		}
		if tail, err := ledger.ReadTail(station.HistoryFile(), 1); err == nil && len(tail) == 1 {
			var entry map[string]any
			if json.Unmarshal([]byte(tail[0]), &entry) == nil &&
				jsonval.Truthy(entry["boundary"]) && jsonval.MapString(entry, "id") == trackID {
				return nil
			}
		}
		log.Printf("queue: boundary track %s is not the newest history play", trackID)
		return nil
	}
	return editLatestRun(station, "", "boundary", "")
}

func editLatestRun(station *config.Station, trackID, field, newerID string) error {
	trackID = strings.TrimSpace(trackID)
	if trackID == "" && field != "boundary" {
		return nil
	}
	return editHistory(station, func(lines [][]byte) (bool, error) {
		indexes := make([]int, 0, 2)
		entries := make([]map[string]any, 0, 2)
		for i := len(lines) - 1; i >= 0 && len(indexes) < 2; i-- {
			if len(bytes.TrimSpace(lines[i])) == 0 {
				continue
			}
			var entry map[string]any
			if err := json.Unmarshal(lines[i], &entry); err != nil {
				continue
			}
			indexes = append(indexes, i)
			entries = append(entries, entry)
		}
		if len(indexes) == 0 {
			return false, nil
		}
		target := indexes[0]
		targetEntry := entries[0]
		if trackID != "" && jsonval.MapString(targetEntry, "id") != trackID {
			if newerID == "" || len(indexes) < 2 || jsonval.MapString(targetEntry, "id") != newerID ||
				jsonval.MapString(entries[1], "id") != trackID {
				return false, nil
			}
			target = indexes[1]
			targetEntry = entries[1]
		}
		latestStamp := ledger.ParseStamp(jsonval.String(targetEntry["t"]))
		changed := false
		for i := target; i >= 0; i-- {
			var entry map[string]any
			if err := json.Unmarshal(lines[i], &entry); err != nil {
				break
			}
			if trackID != "" && jsonval.MapString(entry, "id") != trackID {
				break
			}
			if i != target {
				if trackID == "" || latestStamp == nil {
					break
				}
				stamp := ledger.ParseStamp(jsonval.String(entry["t"]))
				if stamp == nil || math.Abs(*latestStamp-*stamp) > DupeAnnounceS {
					break
				}
			}
			if jsonval.Truthy(entry[field]) {
				continue
			}
			entry[field] = true
			encoded, err := encodeJSONLine(entry)
			if err != nil {
				return false, err
			}
			lines[i] = bytes.TrimSuffix(encoded, []byte("\n"))
			changed = true
		}
		return changed, nil
	})
}

// LatestUnskippedID returns the id of the most recent play not marked skipped,
// optionally ignoring the given ids.
func LatestUnskippedID(station *config.Station, exclude ...string) (string, error) {
	ignored := map[string]bool{}
	for _, id := range exclude {
		if id != "" {
			ignored[id] = true
		}
	}
	entries, err := RecentE(station, 16)
	if err != nil {
		return "", err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if jsonval.Truthy(entries[i]["skipped"]) {
			continue
		}
		if id := jsonval.MapString(entries[i], "id"); id != "" && !ignored[id] {
			return id, nil
		}
	}
	return "", nil
}

func samePlay(a, b map[string]any) bool {
	idA, idB := jsonval.MapString(a, "id"), jsonval.MapString(b, "id")
	if idA != "" && idB != "" {
		return idA == idB
	}
	return jsonval.String(a["artist"]) == jsonval.String(b["artist"]) &&
		jsonval.String(a["title"]) == jsonval.String(b["title"])
}

// RecentE returns the last n plays, newest last, collapsing a restart's
// re-announce of the same track within DupeAnnounceS, and reports read errors
// instead of turning them into an empty history.
func RecentE(station *config.Station, count ...int) ([]map[string]any, error) {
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
			return nil, fmt.Errorf("read history: %w", err)
		}
		for _, line := range lines {
			var entry map[string]any
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				continue
			}
			if len(out) > 0 {
				last := out[len(out)-1]
				if jsonval.Truthy(last["skipped"]) == jsonval.Truthy(entry["skipped"]) &&
					jsonval.Truthy(last["offair"]) == jsonval.Truthy(entry["offair"]) &&
					samePlay(last, entry) {
					first := ledger.ParseStamp(jsonval.String(last["t"]))
					second := ledger.ParseStamp(jsonval.String(entry["t"]))
					if first == nil || second == nil || *second-*first <= DupeAnnounceS {
						if jsonval.Truthy(entry["boundary"]) {
							last["boundary"] = true
						}
						continue
					}
				}
			}
			out = append(out, entry)
		}
		if len(out) >= want || len(lines) < grab {
			if len(out) > want {
				return out[len(out)-want:], nil
			}
			return out, nil
		}
		grab *= 2
	}
}

// Recent is RecentE for callers that treat a read failure as no history; the
// failure is logged so it is not invisible.
func Recent(station *config.Station, count ...int) []map[string]any {
	out, err := RecentE(station, count...)
	if err != nil {
		log.Printf("queue: %v", err)
		return []map[string]any{}
	}
	return out
}

func recentMatching(station *config.Station, count int, match func(map[string]any) bool) ([]map[string]any, error) {
	want := count
	if want < 1 {
		want = 1
	}
	grab := want * 4
	if grab < 20 {
		grab = 20
	}
	for {
		all, err := RecentE(station, grab)
		if err != nil {
			return nil, err
		}
		out := make([]map[string]any, 0, len(all))
		for _, entry := range all {
			if match(entry) {
				out = append(out, entry)
			}
		}
		if len(out) >= want || grab >= PlaysKept || len(all) < grab {
			if len(out) > want {
				out = out[len(out)-want:]
			}
			return out, nil
		}
		grab *= 2
		if grab > PlaysKept {
			grab = PlaysKept
		}
	}
}

// RecentOffAirE returns the newest off-air history rows, oldest first.
func RecentOffAirE(station *config.Station, count int) ([]map[string]any, error) {
	return recentMatching(station, count, func(entry map[string]any) bool {
		return jsonval.Truthy(entry["offair"])
	})
}

// RecentLiveE returns the newest live history rows, oldest first. Off-air rows
// are ignored unless they are the listener-join boundary that is on air.
func RecentLiveE(station *config.Station, count int) ([]map[string]any, error) {
	return recentMatching(station, count, func(entry map[string]any) bool {
		return !jsonval.Truthy(entry["offair"]) || jsonval.Truthy(entry["boundary"])
	})
}

// RecentLive is RecentLiveE with read failures logged as empty history.
func RecentLive(station *config.Station, count int) []map[string]any {
	out, err := RecentLiveE(station, count)
	if err != nil {
		log.Printf("queue: %v", err)
		return []map[string]any{}
	}
	return out
}

// RecentIDs returns the ids of the last n plays.
func RecentIDs(station *config.Station, count ...int) map[string]struct{} {
	n := 40
	if len(count) > 0 {
		n = count[0]
	}
	out := make(map[string]struct{})
	for _, entry := range Recent(station, n) {
		if v, ok := entry["id"]; ok && jsonval.Truthy(v) {
			out[jsonval.String(v)] = struct{}{}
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
	case map[string]float64:
		for name, value := range m {
			out[name] = roundTo(value, 3)
		}
	case map[string]int:
		for name, value := range m {
			out[name] = roundTo(float64(value), 3)
		}
	case map[string]any:
		for name, value := range m {
			if f, ok := toFloat(value); ok {
				out[name] = roundTo(f, 3)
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
	}
	return 0, false
}

func truncateStrings(v any, limit int) []string {
	switch x := v.(type) {
	case []string:
		n := len(x)
		if n > limit {
			n = limit
		}
		out := make([]string, n)
		copy(out, x[:n])
		return out
	case []any:
		n := len(x)
		if n > limit {
			n = limit
		}
		out := make([]string, n)
		for i := 0; i < n; i++ {
			out[i] = jsonval.String(x[i])
		}
		return out
	}
	return nil
}

func truncateTop(v any, limit int) []map[string]any {
	switch x := v.(type) {
	case []map[string]any:
		n := len(x)
		if n > limit {
			n = limit
		}
		out := make([]map[string]any, n)
		copy(out, x[:n])
		return out
	case []any:
		n := len(x)
		if n > limit {
			n = limit
		}
		out := make([]map[string]any, 0, n)
		for i := 0; i < n; i++ {
			if m, ok := x[i].(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

func truncateRunes(s string, limit int) string {
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit])
}
