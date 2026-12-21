package picker

import (
	"database/sql"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/cues"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/gain"
	"github.com/rxavier/spica/internal/mixer"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/queue"
	"github.com/rxavier/spica/internal/rules"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/tags"
)

// Model hooks are wired by the app/worker so this package does not depend on the
// inference package directly (which keeps tests able to use fake scorers).
var (
	LoadRanker    func(directory string) (Scorer, error)
	RankerModelID func(directory string) (string, error)
	TaggerModelID func(directory string) (string, error)
)

type rowCacheEntry struct {
	at       time.Time
	rows     []*model.Track
	fallback bool
}

type Library struct {
	Conn *sql.DB

	mu sync.Mutex

	stampCache   string
	labelsCache  map[string][]string
	matcherCache map[string]rules.Matcher
	rowsCache    map[string]rowCacheEntry
	eraCache     map[string]EraBuckets
	durCache     map[string]DurationCDF
	shapeCache   map[string]Shape

	featureMu   sync.RWMutex
	featureConn *sql.DB
	featureAt   time.Time
	embeddings  *EmbeddingsView
	embAt       time.Time
	rankModel   string
	ranker      Scorer
	tagsCache   map[string][]float32
	tagsAt      time.Time
	bpmCache    map[string]float64
	bpmAt       time.Time
	transCache  map[string]TransitionScale
	transAt     map[string]time.Time
}

func NewLibrary(conn *sql.DB) *Library {
	return &Library{
		Conn:         conn,
		rowsCache:    map[string]rowCacheEntry{},
		matcherCache: map[string]rules.Matcher{},
		eraCache:     map[string]EraBuckets{},
		durCache:     map[string]DurationCDF{},
		shapeCache:   map[string]Shape{},
		transCache:   map[string]TransitionScale{},
		transAt:      map[string]time.Time{},
	}
}

func (l *Library) ConnValue() interface{} { return l.Conn }

func (l *Library) indexStamp() string {
	info, err := os.Stat(filepath.Join(config.StateDir, "index.db"))
	if err != nil {
		return ""
	}
	return info.ModTime().Format(time.RFC3339Nano) + ":" + strconv.FormatInt(info.Size(), 10)
}

// syncStampLocked clears the index-derived caches when the index changes. It
// keeps the cached data keyed only by station, so old index revisions cannot
// accumulate in the maps.
func (l *Library) syncStampLocked(stamp string) {
	if l.stampCache == stamp {
		return
	}
	l.stampCache = stamp
	l.labelsCache = nil
	l.rowsCache = map[string]rowCacheEntry{}
	l.shapeCache = map[string]Shape{}
	l.eraCache = map[string]EraBuckets{}
	l.durCache = map[string]DurationCDF{}
	l.transCache = map[string]TransitionScale{}
	l.transAt = map[string]time.Time{}
}

func (l *Library) currentAliasStamp() int64 {
	info, err := os.Stat(filepath.Join(config.StateDir, "genre-aliases.json"))
	if err != nil {
		return 0
	}
	return info.ModTime().UnixNano()
}

func (l *Library) LabelsByTrack() map[string][]string {
	stamp := l.indexStamp()
	l.mu.Lock()
	l.syncStampLocked(stamp)
	if l.labelsCache != nil {
		out := l.labelsCache
		l.mu.Unlock()
		return out
	}
	l.mu.Unlock()
	data, err := store.LabelsByTrack(l.Conn)
	if err != nil {
		data = map[string][]string{}
	}
	l.mu.Lock()
	if l.stampCache == stamp {
		l.labelsCache = data
	}
	l.mu.Unlock()
	return data
}

func stationKey(st *config.Station) string {
	if st == nil {
		return "nil"
	}
	b, _ := json.Marshal(st)
	return st.ID + "|" + string(b)
}

func (l *Library) matcher(station *config.Station) (rules.Matcher, error) {
	// Build the predicate from the current labels, popularity and tags. The
	// station rows are cached for a few seconds by StationRows, so this stays
	// cheap while still picking up newly analysed tag rows.
	labels := l.LabelsByTrack()
	return rules.StationMatcherWith(l.Conn, station, labels)
}

// StationRows returns the station's eligible rows.
func (l *Library) StationRows(station *config.Station) []*model.Track {
	if station == nil {
		rows, err := l.PlayableTracks()
		if err != nil {
			return nil
		}
		return rows
	}
	stamp := l.indexStamp()
	key := stationKey(station)
	l.mu.Lock()
	l.syncStampLocked(stamp)
	entry, ok := l.rowsCache[key]
	if ok && time.Since(entry.at) < 5*time.Second {
		rows := entry.rows
		l.mu.Unlock()
		return rows
	}
	l.mu.Unlock()
	m, err := l.matcher(station)
	if err != nil {
		log.Printf("picker: station %s rules: %v", station.ID, err)
		return nil
	}
	rows, fallback, err := rules.StationMatchWith(l.Conn, station, m)
	if err != nil {
		log.Printf("picker: station %s match: %v", station.ID, err)
		return nil
	}
	l.mu.Lock()
	if l.stampCache == stamp {
		l.rowsCache[key] = rowCacheEntry{at: time.Now(), rows: rows, fallback: fallback}
	}
	l.mu.Unlock()
	return rows
}

func (l *Library) PlayableTracks() ([]*model.Track, error) {
	rows, err := store.PlayableTracks(l.Conn)
	if err != nil {
		return nil, err
	}
	out := make([]*model.Track, len(rows))
	for i := range rows {
		out[i] = &rows[i]
	}
	return out, nil
}

func (l *Library) ShapeOf(station *config.Station) Shape {
	if station == nil {
		rows, _ := l.PlayableTracks()
		return ShapeOf(rows)
	}
	stamp := l.indexStamp()
	key := stationKey(station)
	l.mu.Lock()
	l.syncStampLocked(stamp)
	if v, ok := l.shapeCache[key]; ok {
		l.mu.Unlock()
		return v
	}
	l.mu.Unlock()
	rows := l.StationRows(station)
	if len(rows) == 0 {
		rows, _ = l.PlayableTracks()
	}
	v := ShapeOf(rows)
	l.mu.Lock()
	if l.stampCache == stamp {
		l.shapeCache[key] = v
	}
	l.mu.Unlock()
	return v
}

func (l *Library) EraBuckets(station *config.Station) EraBuckets {
	stamp := l.indexStamp()
	key := "nil"
	if station != nil {
		key = stationKey(station)
	}
	l.mu.Lock()
	l.syncStampLocked(stamp)
	if v, ok := l.eraCache[key]; ok {
		l.mu.Unlock()
		return v
	}
	l.mu.Unlock()
	v := EraBucketsOf(l.StationRows(station), Buckets)
	l.mu.Lock()
	if l.stampCache == stamp {
		l.eraCache[key] = v
	}
	l.mu.Unlock()
	return v
}

func (l *Library) DurationCDF(station *config.Station) DurationCDF {
	stamp := l.indexStamp()
	key := "nil"
	if station != nil {
		key = stationKey(station)
	}
	l.mu.Lock()
	l.syncStampLocked(stamp)
	if v, ok := l.durCache[key]; ok {
		l.mu.Unlock()
		return v
	}
	l.mu.Unlock()
	rows := l.StationRows(station)
	if len(rows) == 0 {
		rows, _ = l.PlayableTracks()
	}
	v := DurationCDFOf(rows)
	l.mu.Lock()
	if l.stampCache == stamp {
		l.durCache[key] = v
	}
	l.mu.Unlock()
	return v
}

// withFeatureStore runs fn against the cached read-only feature store. A
// write-locked replacement closes the old connection only after all readers
// have finished with it.
func (l *Library) withFeatureStore(fn func(*sql.DB) error) error {
	if !config.Analysis {
		return nil
	}
	l.featureMu.RLock()
	conn := l.featureConn
	if conn != nil && time.Since(l.featureAt) <= time.Minute {
		defer l.featureMu.RUnlock()
		return fn(conn)
	}
	l.featureMu.RUnlock()
	l.featureMu.Lock()
	if l.featureConn == nil || time.Since(l.featureAt) > time.Minute {
		if l.featureConn != nil {
			_ = l.featureConn.Close()
			l.featureConn = nil
		}
		l.featureAt = time.Now()
		opened, err := features.Connect("", false, true)
		if err == nil {
			l.featureConn = opened
		}
	}
	conn = l.featureConn
	l.featureMu.Unlock()
	if conn == nil {
		return nil
	}
	l.featureMu.RLock()
	defer l.featureMu.RUnlock()
	return fn(conn)
}

func (l *Library) modelID() string {
	if !config.Analysis || RankerModelID == nil {
		return ""
	}
	id, err := RankerModelID(config.RankerDir)
	if err != nil {
		return ""
	}
	l.mu.Lock()
	if id != l.rankModel {
		l.ranker = nil
		l.embeddings = nil
		l.rankModel = id
	}
	l.mu.Unlock()
	return id
}

func (l *Library) Ranker() Scorer {
	if !config.Analysis || l.modelID() == "" || LoadRanker == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ranker == nil {
		ranker, err := LoadRanker(config.RankerDir)
		if err != nil {
			return nil
		}
		l.ranker = ranker
	}
	return l.ranker
}

func (l *Library) Embeddings() *EmbeddingsView {
	model := l.modelID()
	if model == "" {
		return nil
	}
	l.mu.Lock()
	if l.embeddings != nil && time.Since(l.embAt) <= time.Minute {
		v := l.embeddings
		l.mu.Unlock()
		return v
	}
	l.mu.Unlock()
	var emb *features.Embeddings
	err := l.withFeatureStore(func(conn *sql.DB) error {
		var qerr error
		emb, qerr = features.EmbeddingsFor(conn, model)
		return qerr
	})
	if err != nil || emb == nil {
		return nil
	}
	view := &EmbeddingsView{IDs: emb.IDs, Rows: emb.Rows, Vectors: emb.Vectors, Width: emb.Width}
	l.mu.Lock()
	l.embeddings = view
	l.embAt = time.Now()
	l.mu.Unlock()
	return view
}

func (l *Library) Tags() map[string][]float32 {
	l.mu.Lock()
	if l.tagsCache != nil && time.Since(l.tagsAt) <= time.Minute {
		v := l.tagsCache
		l.mu.Unlock()
		return v
	}
	l.mu.Unlock()
	out := map[string][]float32{}
	_ = l.withFeatureStore(func(conn *sql.DB) error {
		if TaggerModelID != nil {
			if id, err := TaggerModelID(config.TaggerDir); err == nil && id != "" {
				version := features.TagVersion(id)
				if rows, err := features.TagsByTrack(conn, version); err == nil {
					for id, vals := range rows {
						slice := make([]float32, 9)
						copy(slice, vals[:])
						out[id] = slice
					}
				}
			}
		}
		return nil
	})
	l.mu.Lock()
	l.tagsCache = out
	l.tagsAt = time.Now()
	l.mu.Unlock()
	return out
}

func (l *Library) BPM() map[string]float64 {
	l.mu.Lock()
	if l.bpmCache != nil && time.Since(l.bpmAt) <= time.Minute {
		v := l.bpmCache
		l.mu.Unlock()
		return v
	}
	l.mu.Unlock()
	out := map[string]float64{}
	_ = l.withFeatureStore(func(conn *sql.DB) error {
		vals, err := features.ScalarByTrack(conn, "ll_rhythm_bpm")
		if err == nil && vals != nil {
			out = vals
		}
		return nil
	})
	l.mu.Lock()
	l.bpmCache = out
	l.bpmAt = time.Now()
	l.mu.Unlock()
	return out
}

func (l *Library) TransitionScale(station *config.Station) TransitionScale {
	stamp := l.indexStamp()
	key := "nil"
	if station != nil {
		key = stationKey(station)
	}
	l.mu.Lock()
	l.syncStampLocked(stamp)
	if v, ok := l.transCache[key]; ok && time.Since(l.transAt[key]) < time.Minute {
		l.mu.Unlock()
		return v
	}
	l.mu.Unlock()
	rows := l.StationRows(station)
	if len(rows) == 0 {
		rows, _ = l.PlayableTracks()
	}
	v := TransitionScaleOf(rows, l.Tags(), l.BPM())
	l.mu.Lock()
	if l.stampCache == stamp {
		l.transCache[key] = v
		l.transAt[key] = time.Now()
	}
	l.mu.Unlock()
	return v
}

func (l *Library) TracksByIDs(ids []string) map[string]*model.Track {
	rows, err := store.TracksByIDs(l.Conn, ids)
	if err != nil {
		return map[string]*model.Track{}
	}
	out := make(map[string]*model.Track, len(rows))
	for i := range rows {
		out[rows[i].ID] = &rows[i]
	}
	return out
}

func (l *Library) ArtistsByIDs(ids []string) map[string]string {
	rows, err := store.TracksByIDs(l.Conn, ids)
	if err != nil {
		return map[string]string{}
	}
	out := make(map[string]string, len(rows))
	for _, row := range rows {
		name := row.AlbumArtist
		if name == "" {
			name = row.Artist
		}
		out[row.ID] = name
	}
	return out
}

func (l *Library) AlbumOf(trackID string) string {
	row, err := store.TrackByID(l.Conn, trackID)
	if err != nil || row == nil {
		return ""
	}
	return row.AlbumID
}

func (l *Library) DurationOf(trackID string) int {
	d, err := store.TrackDurationByID(l.Conn, trackID)
	if err != nil {
		return 0
	}
	return d
}

func (l *Library) measurement(trackID string) *gain.Measurement {
	scan := cues.LoudnessFor(trackID)
	if scan == nil {
		return nil
	}
	return &gain.Measurement{IntegratedLUFS: scan.Integrated, TruePeakDBTP: scan.TruePeak}
}

func (l *Library) Full(row *model.Track) *model.Track {
	return Full(row, l.measurement(row.ID))
}

// ReadRecent reads the live ledger slice (or uses simulation overrides).
func (l *Library) ReadRecent(station *config.Station, history []map[string]any, queued []string, need int) Recent {
	var plays []map[string]any
	if history != nil {
		plays = append([]map[string]any(nil), history...)
	} else {
		plays = l.readPlays(station, need)
	}
	var ahead []string
	if queued != nil {
		ahead = append([]string(nil), queued...)
	} else {
		ahead = mixer.QueuedIDs(station)
		if ahead == nil {
			ahead = []string{}
		}
	}
	return Recent{Plays: plays, Queued: ahead}
}

func (l *Library) readPlays(station *config.Station, need int) []map[string]any {
	want := need
	if want < 1 {
		want = 1
	}
	grab := want * 2
	if grab < 64 {
		grab = 64
	}
	for {
		plays := queue.Recent(station, grab)
		picks := 0
		for _, e := range plays {
			if IsPick(e) {
				picks++
			}
		}
		if picks >= want || len(plays) < grab {
			return plays
		}
		grab *= 2
	}
}

// AllTags exposes the tag target constants for callers that don't import tags.
func TagTargets() []string { return tags.Targets }
