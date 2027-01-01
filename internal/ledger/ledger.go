// Package ledger reads and writes the per-station JSONL ledgers: what played
// (history) and what the picker chose (picks). Both are bounded append-only tails,
// so readers walk backwards from the end of the file instead of parsing all of it.
package ledger

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"math"
	"os"
	"strings"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/jsonval"
	"github.com/rxavier/spica/internal/names"
)

// StampFormat is the one spelling of a ledger timestamp: UTC, second precision.
const StampFormat = "2006-01-02T15:04:05Z"

// History source values. Picker picks and fallback rotations keep separate
// guard histories and are counted independently.
const (
	SourcePicker   = "picker"
	SourceRotation = "fallback_rotation"
)

// UTCStamp formats a Unix timestamp (or the current time when omitted) as a ledger
// timestamp. Fractional seconds are discarded toward negative infinity, matching
// Python's time.gmtime.
func UTCStamp(when ...float64) string {
	var t time.Time
	if len(when) == 0 {
		t = time.Now().UTC()
	} else {
		t = time.Unix(int64(math.Floor(when[0])), 0).UTC()
	}
	return t.Format(StampFormat)
}

var (
	parseZoneLayouts = [...]string{
		"2006-01-02T15:04:05.999999999Z07:00",
		"2006-01-02T15:04:05.999999999Z0700",
		"2006-01-02T15:04:05Z07:00",
		"2006-01-02T15:04:05Z0700",
	}
	parseNaiveLayouts = [...]string{
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02T15:04",
		"2006-01-02",
	}
)

// ParseStamp turns a ledger timestamp into epoch seconds, or nil when it is
// unusable. It accepts the ISO-8601 forms datetime.fromisoformat accepts.
func ParseStamp(raw string) *float64 {
	text := strings.TrimSpace(raw)
	if text == "" {
		return nil
	}
	text = strings.ReplaceAll(text, "Z", "+00:00")
	if len(text) > 10 && (text[10] == ' ' || text[10] == 't') {
		text = text[:10] + "T" + text[11:]
	}
	for _, layout := range parseZoneLayouts {
		if t, err := time.Parse(layout, text); err == nil {
			return epochPointer(t)
		}
	}
	for _, layout := range parseNaiveLayouts {
		if t, err := time.ParseInLocation(layout, text, time.Local); err == nil {
			return epochPointer(t)
		}
	}
	return nil
}

func epochPointer(t time.Time) *float64 {
	v := float64(t.Unix())
	if n := t.Nanosecond(); n != 0 {
		v += float64(n) / 1e9
	}
	return &v
}

// PicksPath is the pick ledger beside a station's play ledger.
func PicksPath(station *config.Station) string {
	return station.PicksFile()
}

// ReadTail returns the last count non-empty lines of a file without reading the
// rest. A window that starts mid-line drops that line, and a line without its
// terminating newline is treated as still being written.
func ReadTail(path string, count int, block ...int) ([]string, error) {
	blockSize := 65536
	if len(block) > 0 {
		blockSize = block[0]
	}
	if blockSize <= 0 {
		blockSize = 65536
	}
	fh, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{}, nil
		}
		return nil, err
	}
	defer fh.Close()

	pos, err := fh.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, err
	}
	var buf []byte
	for pos > 0 && bytes.Count(buf, []byte{'\n'}) <= count {
		step := int64(blockSize)
		if step > pos {
			step = pos
		}
		pos -= step
		chunk := make([]byte, step)
		if _, err := fh.ReadAt(chunk, pos); err != nil && err != io.EOF {
			return nil, err
		}
		buf = append(chunk, buf...)
	}
	lines := bytes.Split(buf, []byte{'\n'})
	if pos > 0 && len(lines) > 0 {
		lines = lines[1:] // the first one was cut by the window
	}
	if len(lines) > 0 && !bytes.HasSuffix(buf, []byte{'\n'}) {
		lines = lines[:len(lines)-1] // a record still being written
	}
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		out = append(out, strings.ToValidUTF8(string(line), "\uFFFD"))
	}
	if count > 0 && len(out) > count {
		out = out[len(out)-count:]
	}
	return out, nil
}

// ReadRecordsE returns the last count JSON objects, skipping corrupt or
// half-written lines, and reports tail-read errors.
func ReadRecordsE(path string, count int) ([]map[string]any, error) {
	lines, err := ReadTail(path, count)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		out = append(out, entry)
	}
	return out, nil
}

// ReadRecords is ReadRecordsE for callers that treat read errors as empty.
func ReadRecords(path string, count int) []map[string]any {
	out, err := ReadRecordsE(path, count)
	if err != nil {
		log.Printf("ledger: read %s: %v", path, err)
		return []map[string]any{}
	}
	return out
}

// RecentPicksE returns the station's last n picks, oldest first, reporting read
// errors. Omitting n reads the default 12.
func RecentPicksE(station *config.Station, count ...int) ([]map[string]any, error) {
	n := 12
	if len(count) > 0 {
		n = count[0]
	}
	return ReadRecordsE(PicksPath(station), n)
}

// RecentPicks is RecentPicksE for callers that treat read errors as empty.
func RecentPicks(station *config.Station, count ...int) []map[string]any {
	out, err := RecentPicksE(station, count...)
	if err != nil {
		log.Printf("ledger: %v", err)
		return []map[string]any{}
	}
	return out
}

// PickDirective is the directive metadata carried by a pick-ledger entry.
type PickDirective struct {
	Generation  int64
	ResetAnchor bool
}

// DirectiveForPick returns the directive metadata of the newest pick matching
// the track, if that pick was chosen under a directive.
func DirectiveForPick(station *config.Station, trackID, title string) (PickDirective, bool) {
	lines, err := ReadTail(PicksPath(station), 40)
	if err != nil {
		log.Printf("ledger: read picks %s: %v", PicksPath(station), err)
		return PickDirective{}, false
	}
	key := names.Norm(title)
	for i := len(lines) - 1; i >= 0; i-- {
		var entry struct {
			ID          string      `json:"id"`
			Title       string      `json:"title"`
			Generation  json.Number `json:"directive_generation"`
			ResetAnchor bool        `json:"reset_style_anchor"`
		}
		if json.Unmarshal([]byte(lines[i]), &entry) != nil {
			continue
		}
		matched := false
		if trackID != "" {
			matched = entry.ID == trackID
		} else {
			matched = key != "" && names.Norm(entry.Title) == key
		}
		if !matched {
			continue
		}
		if entry.Generation == "" {
			return PickDirective{}, false
		}
		generation, err := entry.Generation.Int64()
		if err != nil || generation <= 0 {
			return PickDirective{}, false
		}
		return PickDirective{Generation: generation, ResetAnchor: entry.ResetAnchor}, true
	}
	return PickDirective{}, false
}

// PickForE returns the most recent pick for this track id (or title when no id
// is given), if it was chosen within the window, reporting read errors.
func PickForE(station *config.Station, trackID, title string, within ...float64) (map[string]any, error) {
	window := 30 * 60.0
	if len(within) > 0 {
		window = within[0]
	}
	key := names.Norm(title)
	cutoff := float64(time.Now().UnixNano())/1e9 - window
	entries, err := RecentPicksE(station, 40)
	if err != nil {
		return nil, err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		entry := entries[i]
		at := ParseStamp(jsonval.String(entry["t"]))
		if at == nil {
			continue
		}
		if *at < cutoff {
			break
		}
		var matched bool
		if trackID != "" {
			matched = orString(entry["id"]) == trackID
		} else {
			matched = key != "" && names.Norm(orString(entry["title"])) == key
		}
		if matched {
			return entry, nil
		}
	}
	return map[string]any{}, nil
}

// PickFor returns the most recent pick for this track id, or an empty map when
// absent or unreadable.
func PickFor(station *config.Station, trackID, title string, within ...float64) map[string]any {
	entry, err := PickForE(station, trackID, title, within...)
	if err != nil {
		log.Printf("ledger: %v", err)
		return map[string]any{}
	}
	return entry
}

// ReasonForE returns the pick reason and reports ledger read errors.
func ReasonForE(station *config.Station, trackID, title string) (string, error) {
	entry, err := PickForE(station, trackID, title)
	if err != nil {
		return "", err
	}
	return orString(entry["reason"]), nil
}

// ReasonFor returns the reason the picker gave for this track, if it picked it
// recently.
func ReasonFor(station *config.Station, trackID, title string) string {
	reason, err := ReasonForE(station, trackID, title)
	if err != nil {
		log.Printf("ledger: %v", err)
		return ""
	}
	return reason
}

func orString(v any) string {
	if !jsonval.Truthy(v) {
		return ""
	}
	return jsonval.String(v)
}
