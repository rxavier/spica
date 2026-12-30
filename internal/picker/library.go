package picker

import (
	"database/sql"
	"encoding/json"
	"fmt"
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
)

// Model hooks are wired by the app/worker so this package does not depend on the
// inference package directly (which keeps tests able to use fake scorers).
var (
	LoadRanker    func(directory string) (Scorer, error)
	RankerModelID func(directory string) (string, error)
	TaggerModelID func(directory string) (string, error)
)

type rowCacheEntry struct {
	at   time.Time
	rows []*model.Track
}

const (
	indexStampTTL      = 250 * time.Millisecond
	rowsCacheTTL       = 5 * time.Second
	transitionCacheTTL = time.Minute
)

type Library struct {
	Conn *sql.DB

	mu sync.Mutex

	stampCache  string
	stationRevs map[string]string
	labelsCache map[string][]string
	rowsCache   map[string]rowCacheEntry
	eraCache    map[string]EraBuckets
	durCache    map[string]DurationCDF
	shapeCache  map[string]Shape

	stampMu      sync.Mutex
	stampValue   string
	stampChecked time.Time

	featureMu   sync.RWMutex
	featureConn *sql.DB
	featureAt   time.Time
	embeddings  *EmbeddingsView
	embStamp    string
	embAt       time.Time
	rankModel   string
	ranker      Scorer
	bpmCache    map[string]float64
	bpmAt       time.Time
	transCache  map[string]TransitionScale
	transAt     map[string]time.Time
}

func NewLibrary(conn *sql.DB) *Library {
	return &Library{
		Conn:        conn,
		stationRevs: map[string]string{},
		rowsCache:   map[string]rowCacheEntry{},
		eraCache:    map[string]EraBuckets{},
		durCache:    map[string]DurationCDF{},
		shapeCache:  map[string]Shape{},
		transCache:  map[string]TransitionScale{},
		transAt:     map[string]time.Time{},
	}
}

func (l *Library) indexStamp() string {
	l.stampMu.Lock()
	if !l.stampChecked.IsZero() && time.Since(l.stampChecked) < indexStampTTL {
		stamp := l.stampValue
		l.stampMu.Unlock()
		return stamp
	}
	l.stampMu.Unlock()

	stamp := ""
	if info, err := os.Stat(filepath.Join(config.StateDir, "index.db")); err == nil {
		stamp = info.ModTime().Format(time.RFC3339Nano) + ":" + strconv.FormatInt(info.Size(), 10)
	}
	l.stampMu.Lock()
	l.stampValue = stamp
	l.stampChecked = time.Now()
	l.stampMu.Unlock()
	return stamp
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
	l.stationRevs = map[string]string{}
	l.rowsCache = map[string]rowCacheEntry{}
	l.shapeCache = map[string]Shape{}
	l.eraCache = map[string]EraBuckets{}
	l.durCache = map[string]DurationCDF{}
	l.transCache = map[string]TransitionScale{}
	l.transAt = map[string]time.Time{}
}

// keyForStationLocked keys station caches by station id and clears entries for
// a station when its content revision changes.
func (l *Library) keyForStationLocked(station *config.Station, rev string) string {
	key := "nil"
	if station != nil {
		if station.ID != "" {
			key = "station:" + station.ID
		} else {
			key = "\x00anonymous"
		}
	}
	if l.stationRevs[key] != rev {
		l.stationRevs[key] = rev
		delete(l.rowsCache, key)
		delete(l.shapeCache, key)
		delete(l.eraCache, key)
		delete(l.durCache, key)
		delete(l.transCache, key)
		delete(l.transAt, key)
	}
	return key
}

func (l *Library) LabelsByTrack() (map[string][]string, error) {
	stamp := l.indexStamp()
	l.mu.Lock()
	l.syncStampLocked(stamp)
	if l.labelsCache != nil {
		out := l.labelsCache
		l.mu.Unlock()
		return out, nil
	}
	l.mu.Unlock()
	data, err := store.LabelsByTrack(l.Conn)
	if err != nil {
		return nil, fmt.Errorf("load labels: %w", err)
	}
	l.mu.Lock()
	if l.stampCache == stamp {
		l.labelsCache = data
	}
	l.mu.Unlock()
	return data, nil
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
	labels, err := l.LabelsByTrack()
	if err != nil {
		return nil, err
	}
	return rules.StationMatcherWith(l.Conn, station, labels)
}

func (l *Library) stationRowsCached(station *config.Station, stamp, rev, key string) ([]*model.Track, error) {
	if station == nil {
		return l.PlayableTracks()
	}
	l.mu.Lock()
	entry, ok := l.rowsCache[key]
	if ok && time.Since(entry.at) < rowsCacheTTL {
		rows := entry.rows
		l.mu.Unlock()
		return rows, nil
	}
	l.mu.Unlock()
	m, err := l.matcher(station)
	if err != nil {
		return nil, fmt.Errorf("station %s rules: %w", station.ID, err)
	}
	rows, _, err := rules.StationMatchWith(l.Conn, station, m)
	if err != nil {
		return nil, fmt.Errorf("station %s match: %w", station.ID, err)
	}
	l.mu.Lock()
	if l.stampCache == stamp && l.stationRevs[key] == rev {
		l.rowsCache[key] = rowCacheEntry{at: time.Now(), rows: rows}
	}
	l.mu.Unlock()
	return rows, nil
}

// StationRows returns the station's eligible rows.
func (l *Library) StationRows(station *config.Station) ([]*model.Track, error) {
	if station == nil {
		return l.PlayableTracks()
	}
	stamp := l.indexStamp()
	rev := stationKey(station)
	l.mu.Lock()
	l.syncStampLocked(stamp)
	key := l.keyForStationLocked(station, rev)
	l.mu.Unlock()
	return l.stationRowsCached(station, stamp, rev, key)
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

func (l *Library) ShapeOf(station *config.Station) (Shape, error) {
	if station == nil {
		rows, err := l.PlayableTracks()
		if err != nil {
			return Shape{}, err
		}
		return ShapeOf(rows), nil
	}
	stamp := l.indexStamp()
	rev := stationKey(station)
	l.mu.Lock()
	l.syncStampLocked(stamp)
	key := l.keyForStationLocked(station, rev)
	if v, ok := l.shapeCache[key]; ok {
		l.mu.Unlock()
		return v, nil
	}
	l.mu.Unlock()
	rows, err := l.stationRowsCached(station, stamp, rev, key)
	if err != nil {
		return Shape{}, err
	}
	if len(rows) == 0 {
		rows, err = l.PlayableTracks()
		if err != nil {
			return Shape{}, err
		}
	}
	v := ShapeOf(rows)
	l.mu.Lock()
	if l.stampCache == stamp && l.stationRevs[key] == rev {
		l.shapeCache[key] = v
	}
	l.mu.Unlock()
	return v, nil
}

func (l *Library) EraBuckets(station *config.Station) (EraBuckets, error) {
	stamp := l.indexStamp()
	rev := "nil"
	if station != nil {
		rev = stationKey(station)
	}
	l.mu.Lock()
	l.syncStampLocked(stamp)
	key := l.keyForStationLocked(station, rev)
	if v, ok := l.eraCache[key]; ok {
		l.mu.Unlock()
		return v, nil
	}
	l.mu.Unlock()
	rows, err := l.stationRowsCached(station, stamp, rev, key)
	if err != nil {
		return EraBuckets{}, err
	}
	v := EraBucketsOf(rows, Buckets)
	l.mu.Lock()
	if l.stampCache == stamp && l.stationRevs[key] == rev {
		l.eraCache[key] = v
	}
	l.mu.Unlock()
	return v, nil
}

func (l *Library) DurationCDF(station *config.Station) (DurationCDF, error) {
	stamp := l.indexStamp()
	rev := "nil"
	if station != nil {
		rev = stationKey(station)
	}
	l.mu.Lock()
	l.syncStampLocked(stamp)
	key := l.keyForStationLocked(station, rev)
	if v, ok := l.durCache[key]; ok {
		l.mu.Unlock()
		return v, nil
	}
	l.mu.Unlock()
	rows, err := l.stationRowsCached(station, stamp, rev, key)
	if err != nil {
		return DurationCDF{}, err
	}
	if len(rows) == 0 {
		rows, err = l.PlayableTracks()
		if err != nil {
			return DurationCDF{}, err
		}
	}
	v := DurationCDFOf(rows)
	l.mu.Lock()
	if l.stampCache == stamp && l.stationRevs[key] == rev {
		l.durCache[key] = v
	}
	l.mu.Unlock()
	return v, nil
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
		opened, err := features.Connect("", false, true)
		if err != nil {
			l.featureMu.Unlock()
			return err
		}
		l.featureConn = opened
		l.featureAt = time.Now()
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

func (l *Library) modelID() (string, error) {
	if !config.Analysis || RankerModelID == nil {
		return "", nil
	}
	id, err := RankerModelID(config.RankerDir)
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", nil
	}
	l.mu.Lock()
	if id != l.rankModel {
		l.ranker = nil
		l.embeddings = nil
		l.rankModel = id
	}
	l.mu.Unlock()
	return id, nil
}

func (l *Library) Ranker() (Scorer, error) {
	if !config.Analysis || LoadRanker == nil {
		return nil, nil
	}
	model, err := l.modelID()
	if err != nil {
		return nil, err
	}
	if model == "" {
		return nil, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ranker == nil {
		ranker, err := LoadRanker(config.RankerDir)
		if err != nil {
			return nil, err
		}
		l.ranker = ranker
	}
	return l.ranker, nil
}

func (l *Library) Embeddings() (*EmbeddingsView, error) {
	model, err := l.modelID()
	if err != nil {
		return nil, err
	}
	if model == "" {
		return nil, nil
	}
	stamp := features.StoreStamp()
	l.mu.Lock()
	if l.embeddings != nil && l.embStamp == stamp && time.Since(l.embAt) <= time.Minute {
		v := l.embeddings
		l.mu.Unlock()
		return v, nil
	}
	l.mu.Unlock()
	var emb *features.Embeddings
	err = l.withFeatureStore(func(conn *sql.DB) error {
		var qerr error
		emb, qerr = features.EmbeddingsFor(conn, model)
		return qerr
	})
	if err != nil {
		return nil, err
	}
	if emb == nil {
		return nil, nil
	}
	view := &EmbeddingsView{IDs: emb.IDs, Rows: emb.Rows, Vectors: emb.Vectors, Width: emb.Width}
	l.mu.Lock()
	l.embeddings = view
	l.embStamp = stamp
	l.embAt = time.Now()
	l.mu.Unlock()
	return view, nil
}

// Tags returns the installed tagger's tag vectors indexed by track id. The
// returned map comes from the shared feature-store cache and must be read-only.
func (l *Library) Tags() (map[string][]float32, error) {
	if !config.Analysis || TaggerModelID == nil {
		return map[string][]float32{}, nil
	}
	id, err := TaggerModelID(config.TaggerDir)
	if err != nil {
		return nil, err
	}
	if id == "" {
		return map[string][]float32{}, nil
	}
	tags, err := features.CurrentTagsE(id)
	if err != nil {
		return nil, err
	}
	if tags == nil {
		return map[string][]float32{}, nil
	}
	return tags, nil
}

func (l *Library) BPM() (map[string]float64, error) {
	l.mu.Lock()
	if l.bpmCache != nil && time.Since(l.bpmAt) <= time.Minute {
		v := l.bpmCache
		l.mu.Unlock()
		return v, nil
	}
	l.mu.Unlock()
	out := map[string]float64{}
	err := l.withFeatureStore(func(conn *sql.DB) error {
		vals, err := features.ScalarByTrack(conn, "ll_rhythm_bpm")
		if err != nil {
			return err
		}
		if vals != nil {
			out = vals
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.bpmCache = out
	l.bpmAt = time.Now()
	l.mu.Unlock()
	return out, nil
}

func (l *Library) TransitionScale(station *config.Station) (TransitionScale, error) {
	stamp := l.indexStamp()
	rev := "nil"
	if station != nil {
		rev = stationKey(station)
	}
	l.mu.Lock()
	l.syncStampLocked(stamp)
	key := l.keyForStationLocked(station, rev)
	if v, ok := l.transCache[key]; ok && time.Since(l.transAt[key]) < transitionCacheTTL {
		l.mu.Unlock()
		return v, nil
	}
	l.mu.Unlock()
	rows, err := l.stationRowsCached(station, stamp, rev, key)
	if err != nil {
		return TransitionScale{}, err
	}
	if len(rows) == 0 {
		rows, err = l.PlayableTracks()
		if err != nil {
			return TransitionScale{}, err
		}
	}
	tagMap, err := l.Tags()
	if err != nil {
		return TransitionScale{}, err
	}
	bpmMap, err := l.BPM()
	if err != nil {
		return TransitionScale{}, err
	}
	v := TransitionScaleOf(rows, tagMap, bpmMap)
	l.mu.Lock()
	if l.stampCache == stamp && l.stationRevs[key] == rev {
		l.transCache[key] = v
		l.transAt[key] = time.Now()
	}
	l.mu.Unlock()
	return v, nil
}

func (l *Library) TracksByIDs(ids []string) (map[string]*model.Track, error) {
	rows, err := store.TracksByIDs(l.Conn, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*model.Track, len(rows))
	for i := range rows {
		out[rows[i].ID] = &rows[i]
	}
	return out, nil
}

// TracksInOrder returns full tracks in the requested id order, skipping ids no
// longer in the index. Rotation selection uses it to preserve the pool order.
func (l *Library) TracksInOrder(ids []string) ([]*model.Track, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := store.TracksByIDs(l.Conn, ids)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]model.Track, len(rows))
	for i := range rows {
		byID[rows[i].ID] = rows[i]
	}
	out := make([]*model.Track, 0, len(ids))
	for _, id := range ids {
		row, ok := byID[id]
		if !ok {
			continue
		}
		copied := row
		out = append(out, l.Full(&copied))
	}
	return out, nil
}

func (l *Library) ArtistsByIDs(ids []string) (map[string]string, error) {
	rows, err := store.TracksByIDs(l.Conn, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, row := range rows {
		name := row.AlbumArtist
		if name == "" {
			name = row.Artist
		}
		out[row.ID] = name
	}
	return out, nil
}

func (l *Library) AlbumOf(trackID string) (string, error) {
	row, err := store.TrackByID(l.Conn, trackID)
	if err != nil {
		return "", err
	}
	if row == nil {
		return "", nil
	}
	return row.AlbumID, nil
}

func (l *Library) DurationOf(trackID string) (int, error) {
	d, err := store.TrackDurationByID(l.Conn, trackID)
	if err != nil {
		return 0, err
	}
	return d, nil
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

// ReadRecentRotation reads a Recent slice with enough fallback-rotation airings
// for the rotation guard windows, while keeping the actual newest play as the
// current track. Picker picks are not counted in the rotation windows.
func (l *Library) ReadRecentRotation(station *config.Station, need int) Recent {
	plays := l.readPlaysFor(station, need, IsRotation)
	ahead := mixer.QueuedIDs(station)
	if ahead == nil {
		ahead = []string{}
	}
	return Recent{Plays: plays, Queued: ahead}
}

func (l *Library) readPlays(station *config.Station, need int) []map[string]any {
	return l.readPlaysFor(station, need, IsPick)
}

func (l *Library) readPlaysFor(station *config.Station, need int, match func(map[string]any) bool) []map[string]any {
	want := need
	if want < 1 {
		want = 1
	}
	grab := want * 2
	if grab < 64 {
		grab = 64
	}
	if grab > queue.PlaysKept {
		grab = queue.PlaysKept
	}
	for {
		plays := queue.Recent(station, grab)
		matched := 0
		for _, e := range plays {
			if match(e) {
				matched++
			}
		}
		if matched >= want || len(plays) < grab || grab >= queue.PlaysKept {
			return plays
		}
		grab *= 2
		if grab > queue.PlaysKept {
			grab = queue.PlaysKept
		}
	}
}
