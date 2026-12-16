// Package ledger reads and writes the per-station JSONL ledgers: what played
// (history) and what the picker chose (picks). Both are bounded append-only tails,
// so readers walk backwards from the end of the file instead of parsing all of it.
package ledger

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/names"
)

// StampFormat is the one spelling of a ledger timestamp: UTC, second precision.
const StampFormat = "2006-01-02T15:04:05Z"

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
	zoneLayouts := []string{
		"2006-01-02T15:04:05.999999999Z07:00",
		"2006-01-02T15:04:05.999999999Z0700",
		"2006-01-02T15:04:05Z07:00",
		"2006-01-02T15:04:05Z0700",
	}
	for _, layout := range zoneLayouts {
		if t, err := time.Parse(layout, text); err == nil {
			return epochPointer(t)
		}
	}
	naiveLayouts := []string{
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02T15:04",
		"2006-01-02",
	}
	for _, layout := range naiveLayouts {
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

// ReadRecords returns the last count JSON objects, skipping corrupt or
// half-written lines.
func ReadRecords(path string, count int) []map[string]any {
	lines, err := ReadTail(path, count)
	if err != nil {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// RecentPicks returns the station's last n picks, oldest first. Omitting n reads
// the default 12.
func RecentPicks(station *config.Station, count ...int) []map[string]any {
	n := 12
	if len(count) > 0 {
		n = count[0]
	}
	return ReadRecords(PicksPath(station), n)
}

// PickFor returns the most recent pick for this track id (or title when no id is
// given), if it was chosen within the window.
func PickFor(station *config.Station, trackID, title string, within ...float64) map[string]any {
	window := 30 * 60.0
	if len(within) > 0 {
		window = within[0]
	}
	key := names.Norm(title)
	cutoff := float64(time.Now().UnixNano())/1e9 - window
	entries := RecentPicks(station, 40)
	for i := len(entries) - 1; i >= 0; i-- {
		entry := entries[i]
		at := ParseStamp(stringValue(entry["t"]))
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
			return entry
		}
	}
	return map[string]any{}
}

// ReasonFor returns the reason the picker gave for this track, if it picked it
// recently.
func ReasonFor(station *config.Station, trackID, title string) string {
	return orString(PickFor(station, trackID, title)["reason"])
}

func anyString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	default:
		return fmt.Sprint(x)
	}
}

func orString(v any) string {
	if !truthy(v) {
		return ""
	}
	return anyString(v)
}

func stringValue(v any) string { return anyString(v) }

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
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
	default:
		return true
	}
}
