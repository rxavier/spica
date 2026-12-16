// Package db opens SQLite stores and holds the shared query fragments.
package db

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	_ "modernc.org/sqlite"
)

// Playable is the shared predicate for a fetchable track.
const Playable = "uri != ''"

func ArtistExpr(alias string) string {
	prefix := ""
	if alias != "" {
		prefix = alias + "."
	}
	return fmt.Sprintf("COALESCE(NULLIF(%salbum_artist, ''), %sartist)", prefix, prefix)
}

// WhereIn builds "column IN (?, ?, ...)" with a false predicate for an empty list.
func WhereIn(column string, values []string) (string, []any) {
	if len(values) == 0 {
		return "0", nil
	}
	args := make([]any, len(values))
	for i, v := range values {
		args[i] = v
	}
	return column + " IN (" + strings.TrimSuffix(strings.Repeat("?, ", len(values)), ", ") + ")", args
}

func dsn(path string, readonly bool, timeout float64) string {
	abs := path
	if p, err := filepath.Abs(path); err == nil {
		abs = p
	}
	q := url.Values{}
	if readonly {
		q.Set("mode", "ro")
	} else {
		q.Set("mode", "rwc")
	}
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", int(timeout*1000)))
	return "file:" + abs + "?" + q.Encode()
}

// OpenDB opens one SQLite connection pool.
func OpenDB(path string, readonly bool, timeout float64) (*sql.DB, error) {
	conn, err := sql.Open("sqlite", dsn(path, readonly, timeout))
	if err != nil {
		return nil, err
	}
	if readonly {
		conn.SetMaxOpenConns(4)
	} else {
		// SQLite is single-writer; keep the pool small and short-lived.
		conn.SetMaxOpenConns(4)
	}
	if err := conn.Ping(); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

var (
	readyMu sync.Mutex
	ready   = map[string]bool{}
)

// OpenStore opens an optional store: nil when it does not exist and create is false.
// ensure runs once per (path, inode) when creating.
func OpenStore(path string, create, readonly bool, timeout float64, ensure func(*sql.DB) error) (*sql.DB, error) {
	if path == "" {
		return nil, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			if !create {
				return nil, nil
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return nil, err
			}
		} else {
			return nil, err
		}
	}
	conn, err := OpenDB(path, readonly && info != nil, timeout)
	if err != nil {
		return nil, err
	}
	if !readonly && ensure != nil {
		if existed := info != nil; !existed || !isReady(path) {
			if err := ensure(conn); err != nil {
				conn.Close()
				return nil, err
			}
			markReady(path)
		}
	}
	return conn, nil
}

func isReady(key string) bool {
	readyMu.Lock()
	defer readyMu.Unlock()
	return ready[key]
}

func markReady(key string) {
	readyMu.Lock()
	ready[key] = true
	readyMu.Unlock()
}

// Coverage is the shape every coverage widget needs.
func Coverage(known, total int) map[string]any {
	remaining := total - known
	if remaining < 0 {
		remaining = 0
	}
	percent := 0.0
	if total != 0 {
		percent = float64(int(float64(known)*1000.0/float64(total)+0.5)) / 10.0
	}
	return map[string]any{
		"known":     known,
		"total":     total,
		"remaining": remaining,
		"percent":   percent,
	}
}
