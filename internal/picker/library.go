package picker

import (
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/features"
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
	station  *config.Station
	at       time.Time
	rows     []*model.Track
	fallback bool
}

type Library struct {
	Conn *sql.DB

	mu sync.Mutex

	stampCache   string
	labelsCache  map[string][]string
	aliasCached  int64
	matcherCache map[string]rules.Matcher
	rowsCache    map[string]rowCacheEntry
	eraCache     map[string]EraBuckets
	durCache     map[string]DurationCDF
	shapeCache   map[string]Shape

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
	return time.Unix(0, info.ModTime().UnixNano()).Format(time.RFC3339Nano) + ":" + itoa64(info.Size())
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [24]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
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
	if l.labelsCache != nil && l.stampCache == stamp {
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
	l.labelsCache = data
	l.stampCache = stamp
	l.mu.Unlock()
	return data
}

func (l *Library) matcher(station *config.Station) rules.Matcher {
	stamp := l.indexStamp()
	alias := l.currentAliasStamp()
	key := station.ID + "|" + stamp
	l.mu.Lock()
	m := l.matcherCache[key]
	need := m == nil || alias != l.aliasCached
	if need {
		labels := l.labelsCache
		l.mu.Unlock()
		if labels == nil {
			labels = l.LabelsByTrack()
		}
		m, _ = rules.StationMatcherWith(l.Conn, station, labels)
		l.mu.Lock()
		l.matcherCache[key] = m
		l.aliasCached = alias
		l.mu.Unlock()
		return m
	}
	l.mu.Unlock()
	return m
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
	l.mu.Lock()
	entry, ok := l.rowsCache[station.ID]
	if ok && entry.station == station && time.Since(entry.at) < 5*time.Second {
		rows := entry.rows
		l.mu.Unlock()
		return rows
	}
	l.mu.Unlock()
	rows, fallback := rules.StationMatch(l.Conn, station, l.matcher(station))
	l.mu.Lock()
	l.rowsCache[station.ID] = rowCacheEntry{station: station, at: time.Now(), rows: rows, fallback: fallback}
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
	key := station.ID + "|" + l.indexStamp()
	l.mu.Lock()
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
	l.shapeCache[key] = v
	l.mu.Unlock()
	return v
}

func (l *Library) EraBuckets(station *config.Station) EraBuckets {
	key := ""
	if station != nil {
		key = station.ID + "|" + l.indexStamp()
	}
	l.mu.Lock()
	if v, ok := l.eraCache[key]; ok {
		l.mu.Unlock()
		return v
	}
	l.mu.Unlock()
	v := EraBucketsOf(l.StationRows(station), Buckets)
	l.mu.Lock()
	l.eraCache[key] = v
	l.mu.Unlock()
	return v
}

func (l *Library) DurationCDF(station *config.Station) DurationCDF {
	key := ""
	if station != nil {
		key = station.ID + "|" + l.indexStamp()
	}
	l.mu.Lock()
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
	l.durCache[key] = v
	l.mu.Unlock()
	return v
}

func (l *Library) featureStore() *sql.DB {
	if !config.Analysis {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.featureConn == nil || time.Since(l.featureAt) > time.Minute {
		if l.featureConn != nil {
			_ = l.featureConn.Close()
		}
		l.featureAt = time.Now()
		conn, err := features.Connect("", false, true)
		if err != nil {
			l.featureConn = nil
		} else {
			l.featureConn = conn
		}
	}
	return l.featureConn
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
	storeConn := l.featureStore()
	model := l.modelID()
	if storeConn == nil || model == "" {
		return nil
	}
	l.mu.Lock()
	if l.embeddings != nil && time.Since(l.embAt) <= time.Minute {
		v := l.embeddings
		l.mu.Unlock()
		return v
	}
	l.mu.Unlock()
	emb, err := features.EmbeddingsFor(storeConn, model)
	if err != nil {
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
	storeConn := l.featureStore()
	if storeConn == nil {
		return map[string][]float32{}
	}
	l.mu.Lock()
	if l.tagsCache != nil && time.Since(l.tagsAt) <= time.Minute {
		v := l.tagsCache
		l.mu.Unlock()
		return v
	}
	l.mu.Unlock()
	out := map[string][]float32{}
	if TaggerModelID != nil {
		if id, err := TaggerModelID(config.TaggerDir); err == nil && id != "" {
			version := features.TagVersion(id)
			if rows, err := features.TagsByTrack(storeConn, version); err == nil {
				for id, vals := range rows {
					slice := make([]float32, 9)
					copy(slice, vals[:])
					out[id] = slice
				}
			}
		}
	}
	l.mu.Lock()
	l.tagsCache = out
	l.tagsAt = time.Now()
	l.mu.Unlock()
	return out
}

func (l *Library) BPM() map[string]float64 {
	storeConn := l.featureStore()
	if storeConn == nil {
		return map[string]float64{}
	}
	l.mu.Lock()
	if l.bpmCache != nil && time.Since(l.bpmAt) <= time.Minute {
		v := l.bpmCache
		l.mu.Unlock()
		return v
	}
	l.mu.Unlock()
	out, err := features.ScalarByTrack(storeConn, "ll_rhythm_bpm")
	if err != nil || out == nil {
		out = map[string]float64{}
	}
	l.mu.Lock()
	l.bpmCache = out
	l.bpmAt = time.Now()
	l.mu.Unlock()
	return out
}

func (l *Library) TransitionScale(station *config.Station) TransitionScale {
	key := ""
	if station != nil {
		key = station.ID + "|" + l.indexStamp()
	}
	l.mu.Lock()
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
	l.transCache[key] = v
	l.transAt[key] = time.Now()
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

func (l *Library) replayGain(trackID string) *float64 {
	storeConn := l.featureStore()
	if storeConn == nil {
		return nil
	}
	f, err := features.Get(storeConn, trackID)
	if err != nil || f == nil {
		return nil
	}
	return f.ReplayGain
}

func (l *Library) Full(row *model.Track) *model.Track {
	return Full(row, l.replayGain(row.ID))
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
