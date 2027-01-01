package cues

import (
	"database/sql"
	"fmt"
	"log"
	"math"
	"os"
	"strings"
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

func openReader() (*sql.DB, error) {
	if !config.Analysis {
		return nil, nil
	}
	path := features.StorePath()
	readerMu.Lock()
	if readerPath == path && readerConn != nil {
		conn := readerConn
		readerMu.Unlock()
		return conn, nil
	}
	if readerConn != nil {
		_ = readerConn.Close()
		readerConn = nil
		readerPath = ""
	}
	readerMu.Unlock()
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	opened, err := features.Connect(path, false, true)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if opened == nil {
		return nil, nil
	}
	readerMu.Lock()
	if readerConn != nil {
		_ = opened.Close()
		conn := readerConn
		readerMu.Unlock()
		return conn, nil
	}
	readerConn = opened
	readerPath = path
	readerMu.Unlock()
	return opened, nil
}

// LoudnessForE returns the stored loudness scan for a track, or nil when it has
// not been scanned (or was stored by an older scan version), and reports real
// store read errors separately from absence.
func LoudnessForE(trackID string) (*Loudness, error) {
	if trackID == "" {
		return nil, nil
	}
	conn, err := openReader()
	if err != nil {
		return nil, err
	}
	if conn == nil {
		return nil, nil
	}
	row, err := store.LoudnessRowByTrack(conn, trackID)
	if err != nil {
		return nil, fmt.Errorf("loudness for %s: %w", trackID, err)
	}
	return FromRow(row), nil
}

// LoudnessFor returns the stored loudness scan for a track, or nil when it has
// not been scanned (or was stored by an older scan version). Read errors are
// logged so a broken store is not silently indistinguishable from no scan.
func LoudnessFor(trackID string) *Loudness {
	scan, err := LoudnessForE(trackID)
	if err != nil {
		log.Printf("cues: %v", err)
		return nil
	}
	return scan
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

// TrackIDAnnotation is the request metadata key carrying the exact library
// track id through Liquidsoap to the mixer's now file.
const TrackIDAnnotation = "liq_track_id"

func withTrackID(uri, trackID string) string {
	trackID = strings.TrimSpace(trackID)
	if uri == "" || trackID == "" {
		return uri
	}
	trackID = strings.NewReplacer("\\", "\\\\", `"`, `\"`, "\t", "", "\r", "", "\n", "").Replace(trackID)
	return gain.WithAnnotations(uri, TrackIDAnnotation+`="`+trackID+`"`)
}

// ForQueueURI annotates a picker-queue request with the station's cue points
// and exact library track id. Tracks without a loudness scan get no cues (the
// fixed crossfade and raw synthetic timeline); a disabled station gets the same
// treatment.
func ForQueueURI(st *config.Station, trackID, uri string) string {
	if uri == "" {
		return uri
	}
	c, ok := CueFor(st, trackID)
	if !ok {
		return withTrackID(gain.WithoutAutocue(uri), trackID)
	}
	return withTrackID(gain.WithAnnotations(uri, c.Metadata()), trackID)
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
		if rawStart > c.CueOut {
			rawStart = c.CueOut
		}
		return withTrackID(gain.WithAnnotations(uri, c.HandoffMetadata(rawStart)), trackID)
	}
	return withTrackID(gain.WithHandoffCue(uri, elapsed), trackID)
}

// ForHandoffSnapshot builds a frozen-cue handoff request from the cue values
// captured when the slot was materialised. Later station settings or analysis
// updates must not change where a mid-song handoff lands.
func ForHandoffSnapshot(uri, trackID string, c Cue, hasCue bool, elapsed float64) string {
	if uri == "" {
		return uri
	}
	if elapsed < 0 {
		elapsed = 0
	}
	if hasCue {
		rawStart := c.CueIn + elapsed
		if rawStart > c.CueOut {
			rawStart = c.CueOut
		}
		return withTrackID(gain.WithAnnotations(uri, c.HandoffMetadata(rawStart)), trackID)
	}
	return withTrackID(gain.WithHandoffCue(uri, elapsed), trackID)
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
