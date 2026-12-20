// Package jobs wraps the jobs table: queue, lifecycle and human formatting.
package jobs

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/rxavier/spica/internal/store"
)

var KindLabels = map[string]string{
	"refresh":     "Library refresh",
	"popularity":  "Popularity",
	"musicbrainz": "MusicBrainz genres",
	"years":       "MusicBrainz years",
	"analysis":    "Audio analysis",
	"envelopes":   "Cue envelopes",
	"reembed":     "Re-embed changed years or model",
	"retag":       "Re-tag with the installed tagger",
}

var Kinds = []string{"refresh", "popularity", "musicbrainz", "years", "analysis", "envelopes", "reembed", "retag"}

var Sliced = map[string]bool{
	"analysis": true, "envelopes": true, "years": true, "musicbrainz": true, "reembed": true, "retag": true,
}

func validKind(kind string) bool {
	_, ok := KindLabels[kind]
	return ok
}

func EnsureSchema(conn *sql.DB) error { return store.EnsureJobSchema(conn) }

func Create(conn *sql.DB, kind string) (int64, error) {
	if !validKind(kind) {
		return 0, fmt.Errorf("unknown job kind %q; expected one of %v", kind, Kinds)
	}
	pending, err := store.PendingJob(conn, kind)
	if err != nil {
		return 0, err
	}
	if pending != nil {
		return *pending, nil
	}
	return store.InsertJob(conn, kind, time.Now().Unix())
}

func Claim(conn *sql.DB) (*store.Job, error) {
	return store.ClaimJob(conn, time.Now().Unix())
}

func Progress(conn *sql.DB, jobID int64, done, total int) error {
	return store.ProgressJob(conn, jobID, done, total)
}

func Finish(conn *sql.DB, jobID int64, result map[string]any) error {
	if result == nil {
		result = map[string]any{}
	}
	data, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return store.FinishJob(conn, jobID, time.Now().Unix(), string(data))
}

func Fail(conn *sql.DB, jobID int64, message string) error {
	if len(message) > 500 {
		message = message[:500]
	}
	return store.FailJob(conn, jobID, time.Now().Unix(), message)
}

func Last(conn *sql.DB, kind string) (*store.Job, error) {
	return store.LastJob(conn, kind)
}

func Get(conn *sql.DB, jobID int64) (*store.Job, error) {
	return store.GetJob(conn, jobID)
}

func UTCStamp(ts int64) string {
	if ts == 0 {
		return ""
	}
	return time.Unix(ts, 0).UTC().Format("2006-01-02T15:04:05Z")
}

func took(row store.Job) string {
	if row.StartedAt == nil {
		return ""
	}
	end := time.Now().Unix()
	if row.FinishedAt != nil {
		end = *row.FinishedAt
	}
	seconds := end - *row.StartedAt
	if seconds < 0 {
		seconds = 0
	}
	if seconds < 60 {
		return fmt.Sprintf("%ds", seconds)
	}
	minutes := seconds / 60
	rest := seconds % 60
	if minutes < 60 {
		if rest != 0 {
			return fmt.Sprintf("%dm %02ds", minutes, rest)
		}
		return fmt.Sprintf("%dm", minutes)
	}
	hours := minutes / 60
	rest = minutes % 60
	return fmt.Sprintf("%dh %02dm", hours, rest)
}

var words = map[string]string{
	"found": "with genres", "artists": "artists", "tracks": "tracks",
	"albums": "albums", "releases": "releases", "release_found": "releases found",
}

var zeroSilent = map[string]bool{
	"pruned": true, "failed": true, "artists": true, "found": true, "releases": true,
	"release_found": true, "tracks_from_release": true, "inferred": true,
}

func comma(n int64) string {
	s := fmt.Sprintf("%d", n)
	neg := ""
	if strings.HasPrefix(s, "-") {
		neg = "-"
		s = s[1:]
	}
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return neg + b.String()
}

type kv struct {
	key string
	val any
}

func orderedJSON(raw string) ([]kv, bool) {
	dec := json.NewDecoder(bytes.NewBufferString(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, false
	}
	out := make([]kv, 0)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, _ := keyTok.(string)
		var val any
		if err := dec.Decode(&val); err != nil {
			return nil, false
		}
		// Decode nested values with ordered maps where needed.
		out = append(out, kv{key, val})
	}
	return out, true
}

func note(row store.Job) string {
	raw := strings.TrimSpace(row.Result)
	if raw != "" {
		if pairs, ok := orderedJSON(raw); ok && len(pairs) > 0 {
			parts := make([]string, 0, len(pairs))
			for _, p := range pairs {
				key, value := p.key, p.val
				if key == "pools" {
					if m, ok := value.(map[string]any); ok && len(m) > 0 {
						keys := make([]string, 0, len(m))
						for k := range m {
							keys = append(keys, k)
						}
						sort.Strings(keys)
						sub := make([]string, 0, len(m))
						for _, k := range keys {
							sub = append(sub, fmt.Sprintf("%s %s", k, comma(toInt(m[k]))))
						}
						parts = append(parts, strings.Join(sub, ", ")+" in pools")
					}
					continue
				}
				switch v := value.(type) {
				case bool:
					if v {
						w := words[key]
						if w == "" {
							w = strings.ReplaceAll(key, "_", " ")
						}
						parts = append(parts, w)
					}
				case json.Number:
					n, _ := v.Int64()
					w := words[key]
					if w == "" {
						w = strings.ReplaceAll(key, "_", " ")
					}
					if n != 0 || !zeroSilent[key] {
						parts = append(parts, fmt.Sprintf("%s %s", comma(n), w))
					}
				case float64:
					n := int64(v)
					w := words[key]
					if w == "" {
						w = strings.ReplaceAll(key, "_", " ")
					}
					if n != 0 || !zeroSilent[key] {
						parts = append(parts, fmt.Sprintf("%s %s", comma(n), w))
					}
				default:
					parts = append(parts, fmt.Sprintf("%s %v", strings.ReplaceAll(key, "_", " "), value))
				}
			}
			return strings.Join(parts, " · ")
		}
		if !strings.HasPrefix(raw, "{") {
			return raw
		}
	}
	message := strings.TrimSpace(row.Message)
	if message != "" {
		return message
	}
	if row.Total != 0 {
		return fmt.Sprintf("%s of %s", comma(int64(row.Done)), comma(int64(row.Total)))
	}
	return ""
}

func toInt(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	case int:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	}
	return 0
}

// Recent returns decorated jobs in the shape the UI expects (ordered fields per job).
func Recent(conn *sql.DB, limit int) ([]map[string]any, error) {
	rows, err := store.RecentJobs(conn, limit)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		item := map[string]any{
			"id": row.ID, "kind": row.Kind, "status": row.Status,
			"total": row.Total, "done": row.Done, "message": row.Message,
			"result": row.Result, "created_at": row.CreatedAt,
			"started_at": row.StartedAt, "finished_at": row.FinishedAt,
		}
		if row.StartedAt != nil {
			item["started_iso"] = UTCStamp(*row.StartedAt)
		} else {
			item["started_iso"] = ""
		}
		finished := row.CreatedAt
		if row.FinishedAt != nil && *row.FinishedAt != 0 {
			finished = *row.FinishedAt
		}
		item["finished_iso"] = UTCStamp(finished)
		item["took"] = took(row)
		item["note"] = note(row)
		label := KindLabels[row.Kind]
		if label == "" {
			label = row.Kind
		}
		item["label"] = label
		out = append(out, item)
	}
	return out, nil
}
