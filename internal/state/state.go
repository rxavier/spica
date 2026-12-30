// Package state holds the process-wide handles shared by the API, UI and pick loop.
package state

import (
	"database/sql"
	"path/filepath"
	"strings"
	"sync"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/db"
	"github.com/rxavier/spica/internal/library"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/names"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/store"
)

type trackIndex struct {
	byBoth     map[[2]string]model.Track
	byTitle    map[string]model.Track
	byID       map[string]model.Track
	loose      map[[2]string]model.Track
	looseTitle map[string]model.Track
	byArtist   map[string][]model.Track
}

type state struct {
	conn        *sql.DB
	stations    []*config.Station
	tracks      *trackIndex
	tracksStamp string
	library     *picker.Library
}

var (
	mu            sync.Mutex
	tracksBuildMu sync.Mutex
	cur           state
	stationOps    sync.Map // station id -> *sync.Mutex
)

// LockStation serializes station control mutations across the web handlers,
// pick loop and synthetic clock. The returned function unlocks.
func LockStation(id string) func() {
	value, _ := stationOps.LoadOrStore(id, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func DBPath() string { return filepath.Join(config.StateDir, "index.db") }

// Reset drops every cached handle (used between temporary state dirs in tests).
func Reset() {
	tracksBuildMu.Lock()
	defer tracksBuildMu.Unlock()
	mu.Lock()
	defer mu.Unlock()
	if cur.conn != nil {
		_ = cur.conn.Close()
	}
	cur = state{}
}

func connLocked() (*sql.DB, error) {
	if cur.conn == nil {
		conn, err := library.Connect(DBPath())
		if err != nil {
			return nil, err
		}
		cur.conn = conn
	}
	return cur.conn, nil
}

func Conn() (*sql.DB, error) {
	mu.Lock()
	defer mu.Unlock()
	return connLocked()
}

func Stations() ([]*config.Station, error) {
	mu.Lock()
	defer mu.Unlock()
	if cur.stations == nil {
		stations, err := config.LoadStations("")
		if err != nil {
			return nil, err
		}
		cur.stations = stations
	}
	return cur.stations, nil
}

func ReloadStations() ([]*config.Station, error) {
	mu.Lock()
	defer mu.Unlock()
	stations, err := config.LoadStations("")
	if err != nil {
		return nil, err
	}
	cur.stations = stations
	return stations, nil
}

func buildTrackIndex(idx []store.IndexEntry) *trackIndex {
	ti := &trackIndex{
		byBoth: map[[2]string]model.Track{}, byTitle: map[string]model.Track{},
		byID: map[string]model.Track{}, loose: map[[2]string]model.Track{},
		looseTitle: map[string]model.Track{}, byArtist: map[string][]model.Track{},
	}
	for _, r := range idx {
		t := model.Track{ID: r.ID, Title: r.Title, Artist: r.Artist, AlbumID: r.AlbumID}
		k := [2]string{names.Norm(r.Artist), names.Norm(r.Title)}
		if _, ok := ti.byBoth[k]; !ok {
			ti.byBoth[k] = t
		}
		if _, ok := ti.byTitle[names.Norm(r.Title)]; !ok {
			ti.byTitle[names.Norm(r.Title)] = t
		}
		lk := [2]string{names.NormLoose(r.Artist), names.NormLoose(r.Title)}
		if _, ok := ti.loose[lk]; !ok {
			ti.loose[lk] = t
		}
		if _, ok := ti.looseTitle[names.NormLoose(r.Title)]; !ok {
			ti.looseTitle[names.NormLoose(r.Title)] = t
		}
		ti.byArtist[names.Norm(r.Artist)] = append(ti.byArtist[names.Norm(r.Artist)], t)
		ti.byID[r.ID] = t
	}
	return ti
}

func tracks() (*trackIndex, error) {
	stamp := db.FileStamp(DBPath())
	mu.Lock()
	ti := cur.tracks
	tiStamp := cur.tracksStamp
	mu.Unlock()
	if ti != nil && tiStamp == stamp {
		return ti, nil
	}

	tracksBuildMu.Lock()
	defer tracksBuildMu.Unlock()
	mu.Lock()
	ti = cur.tracks
	tiStamp = cur.tracksStamp
	conn, err := connLocked()
	mu.Unlock()
	if err != nil {
		return nil, err
	}
	if ti != nil && tiStamp == stamp {
		return ti, nil
	}
	idx, err := store.AllForIndex(conn)
	if err != nil {
		return nil, err
	}
	ti = buildTrackIndex(idx)
	mu.Lock()
	cur.tracks = ti
	cur.tracksStamp = stamp
	mu.Unlock()
	return ti, nil
}

func ForgetTracks() {
	tracksBuildMu.Lock()
	defer tracksBuildMu.Unlock()
	mu.Lock()
	cur.tracks = nil
	cur.tracksStamp = ""
	mu.Unlock()
}

// FindTrackByID looks up an exact library row in the in-memory index.
func FindTrackByID(id string) (*model.Track, error) {
	if id == "" {
		return nil, nil
	}
	ti, err := tracks()
	if err != nil {
		return nil, err
	}
	hit, ok := ti.byID[id]
	if !ok {
		return nil, nil
	}
	return &hit, nil
}

// FindTrack looks up a track named by Icecast in the in-memory title index.
// Artist-aware matches are tried before title-only matches so a duplicate title
// by another artist cannot win over a looser match for the named artist.
func FindTrack(artist, title string) (*model.Track, error) {
	ti, err := tracks()
	if err != nil {
		return nil, err
	}
	if title == "" {
		return nil, nil
	}
	if artist != "" {
		if t, exists := ti.byBoth[[2]string{names.Norm(artist), names.Norm(title)}]; exists {
			return &t, nil
		}
		if t, exists := ti.loose[[2]string{names.NormLoose(artist), names.NormLoose(title)}]; exists {
			return &t, nil
		}
		for _, row := range ti.byArtist[names.Norm(artist)] {
			if names.WildcardMatch(title, row.Title) {
				copyRow := row
				return &copyRow, nil
			}
		}
	}
	if t, exists := ti.byTitle[names.Norm(title)]; exists {
		return &t, nil
	}
	if t, exists := ti.looseTitle[names.NormLoose(title)]; exists {
		return &t, nil
	}
	return nil, nil
}

func CoverFor(albumID string) string {
	if albumID == "" {
		return albumID
	}
	conn, err := Conn()
	if err != nil {
		return albumID
	}
	cover, err := store.AlbumCover(conn, albumID)
	if err != nil || cover == nil {
		return albumID
	}
	return *cover
}

// CoverForKnown returns the stored cover id for an indexed album, or "" when the
// album is unknown or the index could not be read.
func CoverForKnown(albumID string) string {
	if albumID == "" {
		return ""
	}
	conn, err := Conn()
	if err != nil {
		return ""
	}
	cover, err := store.AlbumCover(conn, albumID)
	if err != nil || cover == nil {
		return ""
	}
	return *cover
}

func CoverTag(albumID string) string {
	cover := CoverFor(albumID)
	if idx := strings.LastIndex(cover, "_"); idx >= 0 {
		tag := cover[idx+1:]
		if len(tag) > 10 {
			tag = tag[:10]
		}
		return tag
	}
	return "0"
}

func CoverTags(albumIDs []string) map[string]string {
	ids := make([]string, 0, len(albumIDs))
	seen := map[string]bool{}
	for _, id := range albumIDs {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	covers := map[string]string{}
	if conn, err := Conn(); err == nil {
		if rows, err := store.AlbumCovers(conn, ids); err == nil {
			for _, row := range rows {
				covers[row.AlbumID] = row.CoverID
			}
		}
	}
	out := map[string]string{}
	for id := range seen {
		cover := covers[id]
		if cover == "" {
			cover = id
		}
		tag := "0"
		if idx := strings.LastIndex(cover, "_"); idx >= 0 {
			tag = cover[idx+1:]
			if len(tag) > 10 {
				tag = tag[:10]
			}
		}
		out[id] = tag
	}
	return out
}

func AlbumFor(trackID string) string {
	ti, err := tracks()
	if err != nil {
		return ""
	}
	row, ok := ti.byID[trackID]
	if !ok {
		return ""
	}
	return row.AlbumID
}

// Library returns the shared picker library for the current index connection.
func Library() (*picker.Library, error) {
	conn, err := Conn()
	if err != nil {
		return nil, err
	}
	mu.Lock()
	defer mu.Unlock()
	if cur.library == nil || cur.library.Conn != conn {
		cur.library = picker.NewLibrary(conn)
	}
	return cur.library, nil
}
