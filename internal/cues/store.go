package cues

import (
	"database/sql"
	"math"
	"os"
	"sync"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/gain"
	"github.com/rxavier/spica/internal/store"
)

var (
	readerMu   sync.Mutex
	readerPath string
	readerConn *sql.DB
)

// ResetStore forgets the cached read-only analysis.db handle (tests use it
// when they replace the store at the same path).
func ResetStore() {
	readerMu.Lock()
	if readerConn != nil {
		_ = readerConn.Close()
	}
	readerConn = nil
	readerPath = ""
	readerMu.Unlock()
}

func openReader() *sql.DB {
	if !config.Analysis {
		return nil
	}
	path := features.StorePath()
	readerMu.Lock()
	if readerPath == path && readerConn != nil {
		conn := readerConn
		readerMu.Unlock()
		return conn
	}
	if readerConn != nil {
		_ = readerConn.Close()
		readerConn = nil
		readerPath = ""
	}
	readerMu.Unlock()
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	opened, err := features.Connect(path, false, true)
	if err != nil || opened == nil {
		return nil
	}
	readerMu.Lock()
	if readerConn != nil {
		_ = opened.Close()
		conn := readerConn
		readerMu.Unlock()
		return conn
	}
	readerConn = opened
	readerPath = path
	readerMu.Unlock()
	return opened
}

// LoudnessFor returns the stored loudness scan for a track, or nil when it has
// not been scanned (or was stored by an older scan version).
func LoudnessFor(trackID string) *Loudness {
	if trackID == "" {
		return nil
	}
	conn := openReader()
	if conn == nil {
		return nil
	}
	row, err := store.LoudnessRowByTrack(conn, trackID)
	if err != nil {
		return nil
	}
	return FromRow(row)
}

// CueFor computes the cue points for a track under a station's policy.
func CueFor(st *config.Station, trackID string) (Cue, bool) {
	p := PolicyFor(st)
	if p.Disabled() {
		return Cue{}, false
	}
	scan := LoudnessFor(trackID)
	if scan == nil {
		return Cue{}, false
	}
	return Compute(scan, p)
}

// ForQueueURI annotates a picker-queue request with the station's cue points.
// Tracks without a loudness scan get no cues (the fixed crossfade and raw
// synthetic timeline); a disabled station gets the same treatment.
func ForQueueURI(st *config.Station, trackID, uri string) string {
	if uri == "" {
		return uri
	}
	c, ok := CueFor(st, trackID)
	if !ok {
		return gain.WithoutAutocue(uri)
	}
	return gain.WithAnnotations(uri, c.Metadata())
}

// ForPoolURIWithRow annotates a fallback-rotation request using an already
// loaded loudness row, avoiding a per-track query during pool rebuilds.
func ForPoolURIWithRow(st *config.Station, trackID, uri string, row *store.LoudnessRow) string {
	if uri == "" {
		return uri
	}
	scan := FromRow(row)
	if scan == nil {
		return gain.WithoutAutocue(uri)
	}
	if c, ok := Compute(scan, PolicyFor(st)); ok {
		return gain.WithAnnotations(uri, c.Metadata())
	}
	return gain.WithoutAutocue(uri)
}

// ForPoolURI annotates a fallback-rotation request using a single lookup.
func ForPoolURI(st *config.Station, trackID, uri string) string {
	if uri == "" {
		return uri
	}
	c, ok := CueFor(st, trackID)
	if !ok {
		return gain.WithoutAutocue(uri)
	}
	return gain.WithAnnotations(uri, c.Metadata())
}

// ForHandoffURI builds a synthetic off-air handoff request. With a loudness
// scan, elapsed is measured from the track's effective start, so the request
// cue-in lands on the matching raw position and keeps the cue-out and fades.
// The handoff marker makes the mixer skip the parked old track, and autocue is
// explicitly disabled so the join never waits for analysis.
func ForHandoffURI(st *config.Station, trackID, uri string, elapsed float64) string {
	if uri == "" {
		return uri
	}
	if elapsed < 0 {
		elapsed = 0
	}
	if c, ok := CueFor(st, trackID); ok {
		rawStart := c.CueIn + elapsed
		if rawStart < c.CueIn {
			rawStart = c.CueIn
		}
		if rawStart > c.CueOut {
			rawStart = c.CueOut
		}
		return gain.WithAnnotations(uri, c.HandoffMetadata(rawStart))
	}
	return gain.WithHandoffCue(uri, elapsed)
}

// OnAirDuration returns how many seconds a track occupies the station clock
// under a station's cue policy, falling back to the catalog duration when no
// usable loudness scan exists.
func OnAirDuration(st *config.Station, trackID string, catalog int) int {
	if catalog <= 0 {
		catalog = 180
	}
	if c, ok := CueFor(st, trackID); ok {
		d := c.OnAirDuration()
		if d >= 1 {
			return int(math.Round(d))
		}
	}
	return catalog
}
