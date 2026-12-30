// Package db opens SQLite stores and holds the shared query fragments.
package db

import (
	"database/sql"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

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
		q.Set("_txlock", "immediate")
		q.Add("_pragma", "journal_mode(WAL)")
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
	// SQLite is single-writer; keep the pool small and short-lived.
	conn.SetMaxOpenConns(4)
	if err := conn.Ping(); err != nil {
		conn.Close()
		return nil, err
	}
	if !readonly && path != ":memory:" {
		_ = os.Chmod(path, 0o600)
	}
	return conn, nil
}

var (
	readyMu sync.Mutex
	ready   = map[string]bool{}
)

func fileKey(path string, info os.FileInfo) string {
	inode := uint64(0)
	size := int64(0)
	var mtime int64
	if info != nil {
		size = info.Size()
		mtime = info.ModTime().UnixNano()
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			inode = st.Ino
		}
	}
	return fmt.Sprintf("%s:%d:%d:%d", path, inode, size, mtime)
}

func pathStamp(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return path + "|missing"
	}
	stamp := fileKey(path, info)
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		stamp += fmt.Sprintf(":%d:%d", st.Ctim.Sec, st.Ctim.Nsec)
	}
	return stamp
}

// FileStamp identifies a SQLite database version including its WAL file, whose
// writes do not change the main database file until a checkpoint.
func FileStamp(path string) string {
	return pathStamp(path) + "|" + pathStamp(path+"-wal")
}

// OpenStore opens an optional store: nil when it does not exist and create is
// false, or when it is opened read-only and missing. ensure runs once per
// (path, inode) on writable opens so legacy stores migrate consistently.
func OpenStore(path string, create, readonly bool, timeout float64, ensure func(*sql.DB) error) (*sql.DB, error) {
	if path == "" {
		return nil, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
		if readonly || !create {
			return nil, nil
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
	} else if !create && readonly && info.IsDir() {
		return nil, nil
	}
	conn, err := OpenDB(path, readonly, timeout)
	if err != nil {
		return nil, err
	}
	if !readonly && ensure != nil {
		// Re-stat so a file created above has its real inode identity.
		infoAfter, _ := os.Stat(path)
		key := fileKey(path, infoAfter)
		if info == nil || !isReady(key) {
			if err := ensure(conn); err != nil {
				conn.Close()
				return nil, err
			}
			markReady(key)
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
		percent = math.RoundToEven(float64(known)*1000.0/float64(total)) / 10.0
	}
	return map[string]any{
		"known":     known,
		"total":     total,
		"remaining": remaining,
		"percent":   percent,
	}
}
