// Package navidrome is the library index, built from Navidrome's Subsonic API.
//
// Navidrome is treated as a service, not as a filesystem: the index is paged out
// of getAlbumList2 + getAlbum, and every track is played by handing Liquidsoap a
// rest/stream?id=... URL. Nothing here reads Navidrome's database, its storage
// layout, or a mount of the music tree.
//
// The index itself is disposable: a rebuild drops it and re-pages the library, so
// a schema or API change breaks a rebuild, not the data.
package navidrome

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/rxavier/spica/internal/db"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/names"
	"github.com/rxavier/spica/internal/store"
)

// A rebuild that lost albums is retried after this long instead of on the next
// check, so one transient failure does not rebuild the library every 15 minutes.
const IndexRetryS = 3600

// Track is one indexed library track (the full tracks row). It aliases the
// shared model type, which the picker and the rest of the Go port use.
type Track = model.Track

// NameKey is re-exported from names for parity with Python callers that reached
// it through the navidrome module.
var NameKey = names.NameKey

// Fill a track's missing genre from the level above, but only when that level
// agrees strongly: the label must cover at least half the tagged tracks of the
// album (preferred) or the artist, and at most three labels are taken. These
// live in `track_genres` with source='album' or 'artist', so a real tag always
// wins and a later cleanup simply stops using the inherited ones.
const (
	GenreFillMinShare    = 0.5
	GenreFillMax         = 3
	GenreFillMinCoverage = 0.25
)

// Connect opens index.db, creating its directories and schemas.
func Connect(dbPath string) (*sql.DB, error) {
	if dir := filepath.Dir(dbPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	// The API runs picks in worker goroutines, so the handle must be usable
	// across them. Reads dominate; writes happen only on /rebuild.
	conn, err := db.OpenDB(dbPath, false, 5.0)
	if err != nil {
		return nil, err
	}
	if err := store.EnsureIndexSchema(conn, dbPath); err != nil {
		conn.Close()
		return nil, err
	}
	if err := store.EnsureEnrichmentSchema(conn); err != nil {
		conn.Close()
		return nil, err
	}
	if err := store.EnsureJobSchema(conn); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// ---------------------------------------------------------------- loose JSON

// Subsonic JSON may return numbers as strings (and Python's int()/str()
// coercions accept both). These helpers reproduce those coercions on top of
// decoding into map[string]any.
func looseString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(x), 'f', -1, 32)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case json.Number:
		return x.String()
	case bool:
		if x {
			return "True"
		}
		return "False"
	default:
		return fmt.Sprint(x)
	}
}

func looseTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return x != ""
	case bool:
		return x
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
		if err == nil {
			return f != 0
		}
		return x.String() != ""
	default:
		return true
	}
}

func looseInt(v any) int {
	switch x := v.(type) {
	case nil:
		return 0
	case float64:
		return int(x)
	case float32:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return int(i)
		}
		if f, err := x.Float64(); err == nil {
			return int(f)
		}
		return 0
	case bool:
		if x {
			return 1
		}
		return 0
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0
		}
		if i, err := strconv.Atoi(s); err == nil {
			return i
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return int(f)
		}
		return 0
	default:
		return 0
	}
}

// orValue mirrors Python's `a or b or ...`: the first truthy value, else nil.
func orValue(values ...any) any {
	for _, v := range values {
		if looseTruthy(v) {
			return v
		}
	}
	return nil
}

// orString mirrors `str(a or b or "")`.
func orString(values ...any) string {
	return looseString(orValue(values...))
}

func asObject(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

func asSlice(v any) []any {
	if s, ok := v.([]any); ok {
		return s
	}
	return nil
}

// tagNumber is a numeric ReplayGain field, or nil for anything a tag parser
// would reject. Like Python it rejects bools and numeric strings.
func tagNumber(v any) *float64 {
	switch x := v.(type) {
	case float64:
		f := x
		return &f
	case float32:
		f := float64(x)
		return &f
	case int:
		f := float64(x)
		return &f
	case int64:
		f := float64(x)
		return &f
	default:
		return nil
	}
}
