package web

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/atomic"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/db"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/genres"
	"github.com/rxavier/spica/internal/icecast"
	"github.com/rxavier/spica/internal/ledger"
	"github.com/rxavier/spica/internal/liqgen"
	"github.com/rxavier/spica/internal/live"
	"github.com/rxavier/spica/internal/mixer"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/names"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/pool"
	"github.com/rxavier/spica/internal/queue"
	"github.com/rxavier/spica/internal/rules"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/synthetic"
	"github.com/rxavier/spica/internal/years"
)

const (
	CoverSize = 600
	ThumbSize = 96
)

var albumIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

var sourceLabels = map[string]string{
	ledger.SourcePicker:   "Pick",
	ledger.SourceRotation: "Rotation",
}

func sourceLabel(source string) string {
	if label, ok := sourceLabels[source]; ok {
		return label
	}
	return source
}

// stationOnAirIn reports whether a station is live and has at least one
// listener in the given Icecast snapshot.
func stationOnAirIn(st *config.Station, states map[string]icecast.MountState) bool {
	if live.IsSynthetic(st) {
		return false
	}
	_, _, live := icecast.LiveMount(states, st)
	return live && icecast.TotalListeners(states, st) > 0
}

var stationOnAirFn = func(st *config.Station) bool {
	return stationOnAirIn(st, icecast.ListenStates())
}

func stationOnAir(st *config.Station) bool {
	return stationOnAirFn(st)
}

func requireOnAir(st *config.Station) error {
	if !stationOnAir(st) {
		return &controlError{"station is off air"}
	}
	return nil
}

func artDir() string {
	return filepath.Join(config.StateDir, "art")
}

func validPublicHost(host string) bool {
	if host == "" || strings.ContainsAny(host, " \t\r\n/\\") {
		return false
	}
	u, err := url.Parse("//" + host)
	return err == nil && u.Host == host && u.Hostname() != ""
}

// PublicBase is the address listeners use, never the proxy's http:// view of it.
func PublicBase(r *http.Request) string {
	if config.PublicURL != "" {
		return strings.TrimRight(config.PublicURL, "/")
	}
	scheme := "http"
	if isHTTPS(r) {
		scheme = "https"
	}
	host := r.Host
	if host == "" {
		host = r.URL.Host
	}
	if !validPublicHost(host) {
		return ""
	}
	return scheme + "://" + strings.TrimRight(host, "/")
}

// StationLogoURL is one stable address per station for playlists, directories
// and link previews.
func StationLogoURL(base string, station *config.Station) string {
	return base + "/logo/" + station.ID + ".png"
}

// StationStreamURL is the always-on relay URL, with the codec suffix only when
// it is not the default.
func StationStreamURL(base string, station *config.Station, codec string) string {
	u := base + "/listen/" + station.ID
	if codec != "" && (len(station.StreamSet) == 0 || codec != station.StreamSet[0]) {
		u += "/" + codec
	}
	return u
}

func fastAPIError(w http.ResponseWriter, status int, detail any) {
	fastAPIErrorHeaders(w, status, detail, nil)
}

// serverError logs the underlying failure and writes a stable message to the
// client instead of leaking filesystem or SQLite details.
func serverError(w http.ResponseWriter, r *http.Request, msg string, err error) {
	log.Printf("web: %s %s: %s: %v", r.Method, r.URL.Path, msg, err)
	http.Error(w, msg, http.StatusInternalServerError)
}

func apiServerError(w http.ResponseWriter, r *http.Request, msg string, err error) {
	log.Printf("web: %s %s: %s: %v", r.Method, r.URL.Path, msg, err)
	fastAPIError(w, http.StatusInternalServerError, msg)
}

func fastAPIErrorHeaders(w http.ResponseWriter, status int, detail any, headers map[string]string) {
	for k, v := range headers {
		w.Header().Set(k, v)
	}
	w.Header().Set("Content-Type", "application/json")
	writeJSONBytes(w, status, map[string]any{"detail": detail})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	writeJSONBytes(w, status, value)
}

func writeJSONBytes(w http.ResponseWriter, status int, value any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		http.Error(w, "json encode error", http.StatusInternalServerError)
		return
	}
	data := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func redirectTo(w http.ResponseWriter, location string, status int) {
	w.Header().Set("Location", location)
	w.WriteHeader(status)
}

// StationOr404 looks up a station by id, writing a FastAPI-shaped 404 when it
// is unknown.
func StationOr404(w http.ResponseWriter, stationID string) (*config.Station, bool) {
	stations, err := state.Stations()
	if err != nil {
		log.Printf("web: load stations failed: %v", err)
		fastAPIError(w, http.StatusInternalServerError, "could not load stations")
		return nil, false
	}
	for _, st := range stations {
		if st.ID == stationID {
			return st, true
		}
	}
	fastAPIError(w, http.StatusNotFound, "unknown station "+stationID)
	return nil, false
}

func stationToMap(st *config.Station) map[string]any {
	return map[string]any{
		"id":         st.ID,
		"name":       st.Name,
		"stream_set": st.StreamSet,
	}
}

func copyStrings(items []string) []string {
	out := make([]string, len(items))
	copy(out, items)
	return out
}

func stationMaps(stations []*config.Station) []map[string]any {
	out := make([]map[string]any, 0, len(stations))
	for _, st := range stations {
		out = append(out, stationToMap(st))
	}
	return out
}

// NextTrack is the track waiting for the mixer, with the fields an API wants.
func NextTrack(st *config.Station) map[string]any {
	if live.IsSynthetic(st) {
		return nil
	}
	var waiting []string
	func() {
		defer func() {
			if r := recover(); r != nil {
				waiting = nil
			}
		}()
		waiting = mixer.QueuedIDs(st)
	}()
	if len(waiting) == 0 {
		return nil
	}
	conn, err := state.Conn()
	if err != nil {
		return nil
	}
	row, err := store.TrackByID(conn, waiting[0])
	if err != nil || row == nil {
		return nil
	}
	return map[string]any{
		"id":       row.ID,
		"artist":   row.Artist,
		"title":    row.Title,
		"album":    row.Album,
		"album_id": state.AlbumFor(row.ID),
		"duration": row.Duration,
	}
}

// buildNowTiming reports when the current track started and how long it runs,
// reusing a pre-read recent-plays tail when recent is non-nil (even empty).
func buildNowTiming(st *config.Station, now map[string]any, recent []map[string]any) map[string]any {
	if live.IsSynthetic(st) {
		if e, ok := synthetic.Current(st); ok && e.TrackID != "" {
			started := e.StartedAt
			elapsed := int(float64(time.Now().UnixNano())/1e9 - started)
			if elapsed < 0 {
				elapsed = 0
			}
			if e.Duration > 0 && elapsed > e.Duration {
				elapsed = e.Duration
			}
			return map[string]any{
				"started_at":    ledger.UTCStamp(started),
				"started_epoch": int(started),
				"elapsed":       elapsed,
				"duration":      e.Duration,
			}
		}
	}
	var started *float64
	if info, err := os.Stat(st.NowFile()); err == nil {
		v := float64(info.ModTime().UnixNano()) / 1e9
		started = &v
	}
	if started == nil {
		played := recent
		if played == nil {
			played = queue.Recent(st, 1)
		}
		if len(played) > 0 {
			last := played[len(played)-1]
			started = ledger.ParseStamp(pyStr(last["t"]))
		}
	}
	duration := 0
	trackID := pyStr(now["track_id"])
	if trackID != "" {
		if conn, err := state.Conn(); err == nil {
			if d, err := store.TrackDurationByID(conn, trackID); err == nil {
				duration = d
			}
		}
	}
	var elapsed any
	if started != nil {
		nowSecs := float64(time.Now().UnixNano()) / 1e9
		e := int(nowSecs - *started)
		if e < 0 {
			e = 0
		}
		if duration > 0 && e > duration {
			e = duration
		}
		elapsed = e
	}
	var startedAt string
	var startedEpoch any
	if started != nil {
		startedAt = ledger.UTCStamp(*started)
		startedEpoch = int(*started)
	}
	return map[string]any{
		"started_at":    startedAt,
		"started_epoch": startedEpoch,
		"elapsed":       elapsed,
		"duration":      duration,
	}
}

// buildHistoryItems shapes a pre-read recent-plays tail for an API, newest
// first.
func buildHistoryItems(st *config.Station, limit int, currentTrackID string, currentStarted *float64, played []map[string]any) []map[string]any {
	if limit < 1 {
		limit = 1
	}
	if len(played) > limit {
		played = played[len(played)-limit:]
	}
	rows := make([]map[string]any, 0, len(played))
	for i := len(played) - 1; i >= 0; i-- {
		rows = append(rows, played[i])
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		if id := pyStr(row["id"]); id != "" {
			ids = append(ids, id)
		}
	}
	conn, connErr := state.Conn()
	known := map[string]*trackBrief{}
	if len(ids) > 0 && connErr == nil {
		if tracks, err := store.TracksByIDs(conn, ids); err == nil {
			for i := range tracks {
				tr := &tracks[i]
				known[tr.ID] = &trackBrief{
					ID: tr.ID, Album: tr.Album, AlbumID: tr.AlbumID, Duration: tr.Duration,
				}
			}
		} else {
			log.Printf("web: history tracks lookup failed: %v", err)
		}
	}
	out := make([]map[string]any, 0, len(rows))
	missingAlbums := map[string]bool{}
	for _, row := range rows {
		id := pyStr(row["id"])
		data := known[id]
		artist := pyStr(row["artist"])
		title := pyStr(row["title"])
		albumID := ""
		album := ""
		duration := 0
		if data != nil {
			albumID = data.AlbumID
			album = data.Album
			duration = data.Duration
		}
		if albumID == "" {
			albumID = state.AlbumFor(id)
		}
		if albumID == "" {
			if found, _ := state.FindTrack(artist, title); found != nil {
				albumID = found.AlbumID
				artist, title = found.Artist, found.Title
			}
		}
		if album == "" && albumID != "" {
			missingAlbums[albumID] = true
		}
		playedAt := ledger.ParseStamp(pyStr(row["t"]))
		if data != nil && data.ID == currentTrackID && currentStarted != nil {
			v := *currentStarted
			playedAt = &v
		}
		var playedAtVal any
		iso := ""
		if playedAt != nil {
			playedAtVal = *playedAt
			if *playedAt != 0 {
				iso = ledger.UTCStamp(*playedAt)
			}
		}
		src := pyStr(row["source"])
		out = append(out, map[string]any{
			"id":            id,
			"artist":        artist,
			"title":         title,
			"album":         album,
			"album_id":      albumID,
			"duration":      duration,
			"played_at":     playedAtVal,
			"played_at_iso": iso,
			"source":        src,
			"source_label":  sourceLabel(src),
		})
	}
	if len(missingAlbums) > 0 && connErr == nil {
		albumIDs := make([]string, 0, len(missingAlbums))
		for id := range missingAlbums {
			albumIDs = append(albumIDs, id)
		}
		names := batchAlbumNames(conn, albumIDs)
		for _, row := range out {
			if pyStr(row["album"]) == "" {
				if name := names[pyStr(row["album_id"])]; name != "" {
					row["album"] = name
				}
			}
		}
	}
	albumIDs := make([]string, 0, len(out))
	for _, row := range out {
		albumIDs = append(albumIDs, pyStr(row["album_id"]))
	}
	covers := state.CoverTags(albumIDs)
	for _, row := range out {
		albumID := pyStr(row["album_id"])
		tag := covers[albumID]
		if tag == "" {
			tag = "0"
		}
		row["cover_tag"] = tag
	}
	return out
}

func batchAlbumNames(conn *sql.DB, albumIDs []string) map[string]string {
	out := map[string]string{}
	for start := 0; start < len(albumIDs); start += 400 {
		end := start + 400
		if end > len(albumIDs) {
			end = len(albumIDs)
		}
		where, args := db.WhereIn("album_id", albumIDs[start:end])
		rows, err := conn.Query("SELECT DISTINCT album_id, album FROM tracks WHERE "+where, args...)
		if err != nil {
			log.Printf("web: album name lookup failed: %v", err)
			continue
		}
		for rows.Next() {
			var albumID, album sql.NullString
			if err := rows.Scan(&albumID, &album); err != nil {
				log.Printf("web: album name scan failed: %v", err)
				break
			}
			if albumID.Valid && album.Valid && out[albumID.String] == "" {
				out[albumID.String] = album.String
			}
		}
		_ = rows.Close()
	}
	return out
}

type trackBrief struct {
	ID       string
	Album    string
	AlbumID  string
	Duration int
}

// ApiSong is one track in the shape the JSON surfaces use, with an absolute
// cover URL.
func ApiSong(row map[string]any, base string) map[string]any {
	albumID := pyStr(row["album_id"])
	artist := pyStr(row["artist"])
	title := pyStr(row["title"])
	art := ""
	if albumID != "" {
		art = base + "/art/" + albumID
		var tag string
		if v, ok := row["cover_tag"]; !ok || v == nil {
			tag = state.CoverTag(albumID)
		} else {
			tag = pyStr(v)
		}
		if tag != "" {
			art += "?v=" + tag
		}
	}
	text := ""
	if artist != "" && title != "" {
		text = artist + " - " + title
	} else if artist != "" {
		text = artist
	} else if title != "" {
		text = title
	}
	return map[string]any{
		"id":       pyStr(row["id"]),
		"title":    title,
		"artist":   artist,
		"album":    pyStr(row["album"]),
		"text":     text,
		"art":      art,
		"duration": intOrZero(row["duration"]),
	}
}

// NowPlaying describes what is on air for a station.
func NowPlaying(st *config.Station, states ...map[string]icecast.MountState) map[string]any {
	snap := mountSnapshot(states...)
	_, mountState, live := icecast.LiveMount(snap, st)
	return buildNowPlaying(st, mountState, live, queue.Recent(st, 1))
}

func mountSnapshot(states ...map[string]icecast.MountState) map[string]icecast.MountState {
	if len(states) > 0 && states[0] != nil {
		return states[0]
	}
	return icecast.ListenStates()
}

// buildNowPlaying shapes the on-air description from precomputed mount state
// and an optional pre-read recent-plays tail.
func buildNowPlaying(st *config.Station, mountState icecast.MountState, liveMount bool, recent []map[string]any) map[string]any {
	var raw, nowID, artist, song string
	entry := map[string]any{}
	if live.IsSynthetic(st) {
		if e, ok := synthetic.Current(st); ok && e.TrackID != "" {
			raw = e.Line
			nowID = e.TrackID
			artist = e.Artist
			song = e.Title
			entry = map[string]any{
				"id": e.TrackID, "title": e.Title, "artist": e.Artist,
				"source": e.Source, "why": e.Why,
			}
		}
	} else {
		tail := mixer.NowTail(st)
		if id, _, _ := queue.SplitNowLine(tail); id != "" {
			raw = tail
		}
		if raw == "" && liveMount {
			raw = strings.TrimSpace(mountState.Title)
		}
		if raw == "" {
			raw = tail
		}
		if strings.Contains(raw, "://") {
			raw = ""
		}
		nowID, artist, song = queue.SplitNowLine(raw)
		raw = queue.WithoutNowID(raw)
	}
	var tr *model.Track
	if nowID != "" {
		tr, _ = state.FindTrackByID(nowID)
	} else if raw != "" {
		tr, _ = state.FindTrack(artist, song)
	}
	if tr != nil {
		artist, song = tr.Artist, tr.Title
	}
	if !live.IsSynthetic(st) {
		var last map[string]any
		if len(recent) > 0 {
			last = recent[len(recent)-1]
		}
		if raw == "" && last != nil {
			artist = pyStr(last["artist"])
			song = pyStr(last["title"])
			entry = last
		} else if last != nil {
			if nowID != "" {
				if pyStr(last["id"]) == nowID {
					entry = last
				}
			} else if names.Norm(pyStr(last["artist"])+" "+pyStr(last["title"])) ==
				names.Norm(artist+" "+song) {
				entry = last
			}
		}
	}

	trackID := nowID
	if trackID == "" {
		if id := pyStr(entry["id"]); id != "" {
			trackID = id
		} else if tr != nil {
			trackID = tr.ID
		}
	}
	albumID := ""
	if trackID != "" {
		albumID = state.AlbumFor(trackID)
	}
	if albumID == "" && tr != nil {
		albumID = tr.AlbumID
	}

	if len(entry) == 0 && (song != "" || raw != "") {
		titleForPick := song
		if titleForPick == "" {
			titleForPick = raw
		}
		if pick := ledger.PickFor(st, trackID, titleForPick); len(pick) > 0 {
			entry = map[string]any{"source": ledger.SourcePicker, "why": pick["reason"]}
		} else {
			entry = map[string]any{"source": ledger.SourceRotation, "why": ""}
		}
	}

	album := ""
	if albumID != "" {
		if conn, err := state.Conn(); err == nil {
			album, _ = store.AlbumName(conn, albumID)
		}
	}

	source := pyStr(entry["source"])
	queued := NextTrack(st)
	queuedLabel := ""
	if queued != nil {
		queuedLabel = pyStr(queued["artist"]) + " — " + pyStr(queued["title"])
	} else {
		queuedLabel = queue.Queued(st)
	}
	listeners := 0
	if liveMount {
		listeners = mountState.Listeners
	}
	return map[string]any{
		"listeners": listeners,
		"title":     raw,
		"artist":    artist,
		"song":      song,
		"album":     album,
		// Python's in-memory title index carries only four columns, so its
		// now_playing "year" is always empty; keep the same shape.
		"year":         "",
		"queued":       queuedLabel,
		"queued_track": queued,
		"why":          pyStr(entry["why"]),
		"source":       source,
		"source_label": sourceLabel(source),
		"track_id":     trackID,
		"album_id":     albumID,
		"cover_tag":    state.CoverTag(albumID),
	}
}

// stationSnapshot is one station's shared per-request status snapshot. Building
// it reads history once and computes now/timing/history from that same tail.
type stationSnapshot struct {
	Now     map[string]any
	Timing  map[string]any
	History []map[string]any
	Pool    int
	Live    bool
	Mount   icecast.MountState
}

// buildStationSnapshot computes the per-station view shared by the status and
// compatibility endpoints. includePool is false for callers that never render
// the pool count, avoiding an extra pool-file scan.
func buildStationSnapshot(st *config.Station, states map[string]icecast.MountState, includePool bool) stationSnapshot {
	_, mountState, live := icecast.LiveMount(states, st)
	recent := queue.Recent(st, 10)
	now := buildNowPlaying(st, mountState, live, recent)
	timing := buildNowTiming(st, now, recent)
	history := buildHistoryItems(st, 10, pyStr(now["track_id"]), timingStartedPtr(timing), recent)
	snap := stationSnapshot{
		Now: now, Timing: timing, History: history, Live: live, Mount: mountState,
	}
	if includePool {
		snap.Pool = PoolSize(st)
	}
	return snap
}

// HistoryOf is most recent first, with the cover and a current flag.
func HistoryOf(st *config.Station, limit int, now map[string]any) []map[string]any {
	live := ""
	if now != nil {
		live = names.Norm(pyStr(now["artist"]) + " " + pyStr(now["song"]))
	}
	played := queue.Recent(st, limit)
	rows := make([]map[string]any, 0, len(played))
	for i := len(played) - 1; i >= 0; i-- {
		row := map[string]any{}
		for k, v := range played[i] {
			row[k] = v
		}
		stamp := pyStr(row["t"])
		row["stamp"] = stamp
		clock := ""
		if moment := ledger.ParseStamp(stamp); moment != nil {
			clock = time.Unix(int64(math.Floor(*moment)), 0).UTC().Format("15:04")
		}
		row["clock"] = clock
		albumID := state.AlbumFor(pyStr(row["id"]))
		if albumID == "" {
			if found, _ := state.FindTrack(pyStr(row["artist"]), pyStr(row["title"])); found != nil {
				albumID = found.AlbumID
				row["artist"] = found.Artist
				row["title"] = found.Title
			}
		}
		row["album_id"] = albumID
		row["current"] = live != "" &&
			names.Norm(pyStr(row["artist"])+" "+pyStr(row["title"])) == live
		rawSource := pyStr(row["source"])
		row["source_raw"] = rawSource
		row["source"] = sourceLabel(rawSource)
		rows = append(rows, row)
	}
	albumIDs := make([]string, 0, len(rows))
	for _, row := range rows {
		albumIDs = append(albumIDs, pyStr(row["album_id"]))
	}
	tags := state.CoverTags(albumIDs)
	for _, row := range rows {
		tag := tags[pyStr(row["album_id"])]
		if tag == "" {
			tag = "0"
		}
		row["cover_tag"] = tag
	}
	return rows
}

// StreamStates is one row per stream the station publishes.
func StreamStates(st *config.Station, states map[string]icecast.MountState) []map[string]any {
	out := make([]map[string]any, 0, len(st.StreamSet))
	for _, codec := range st.StreamSet {
		mount := st.MountFor(codec)
		listeners := 0
		live := false
		if ms, ok := states[mount]; ok {
			listeners = ms.Listeners
			live = true
		}
		out = append(out, map[string]any{
			"codec":     codec,
			"label":     config.CodecLabel[codec],
			"mount":     mount,
			"listeners": listeners,
			"live":      live,
		})
	}
	return out
}

// PoolSize counts the non-empty lines in the station's fallback pool.
func PoolSize(st *config.Station) int {
	data, err := os.ReadFile(st.PoolFile())
	if err != nil {
		return 0
	}
	count := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) != "" {
			count++
		}
	}
	return count
}

func poolPreview(st *config.Station) (map[string]any, error) {
	conn, err := state.Conn()
	if err != nil {
		return nil, fmt.Errorf("index unavailable: %w", err)
	}
	rows, _, err := rules.StationMatchWith(conn, st)
	if err != nil {
		return nil, fmt.Errorf("station preview: %w", err)
	}
	artists := map[string]bool{}
	albums := map[string]bool{}
	minYear, maxYear := 0, 0
	for _, r := range rows {
		artist := r.AlbumArtist
		if artist == "" {
			artist = r.Artist
		}
		if artist == "" {
			artist = "?"
		}
		album := r.Album
		if album == "" {
			album = "?"
		}
		artists[artist] = true
		albums[artist+" — "+album] = true
		if r.Year != 0 {
			if minYear == 0 || r.Year < minYear {
				minYear = r.Year
			}
			if r.Year > maxYear {
				maxYear = r.Year
			}
		}
	}
	return map[string]any{
		"tracks":  len(rows),
		"artists": len(artists),
		"albums":  len(albums),
		"years":   []int{minYear, maxYear},
	}, nil
}

func stationContext(st *config.Station) map[string]any {
	now := NowPlaying(st)
	stations, err := state.Stations()
	if err != nil {
		log.Printf("web: load stations for station context: %v", err)
	}
	return map[string]any{
		"station":  stationToMap(st),
		"stations": stationMaps(stations),
		"now":      now,
		"labels":   config.CodecLabel,
		"history":  HistoryOf(st, 15, now),
		"pool":     PoolSize(st),
	}
}

func packCounts(known, total int) map[string]any {
	remaining := total - known
	if remaining < 0 {
		remaining = 0
	}
	percent := 0.0
	if total != 0 {
		percent = math.Floor(float64(known)*1000.0/float64(total)) / 10.0
	}
	return map[string]any{
		"known":     known,
		"total":     total,
		"remaining": remaining,
		"percent":   percent,
	}
}

var coverageCache struct {
	sync.Mutex
	conn *sql.DB
	at   time.Time
	data map[string]any
}

// CoverageContext combines genre, feature and embedding coverage for both the
// API and the library page. The SQL counts are cached for five seconds for the
// current connection; replacing the connection invalidates the entry.
func CoverageContext(conn *sql.DB) (map[string]any, error) {
	now := time.Now()
	coverageCache.Lock()
	if coverageCache.conn == conn && coverageCache.data != nil &&
		now.Sub(coverageCache.at) < 5*time.Second {
		base := coverageCache.data
		coverageCache.Unlock()
		out := make(map[string]any, len(base)+1)
		for k, v := range base {
			out[k] = v
		}
		addAnalysisCoverage(conn, out)
		return out, nil
	}
	coverageCache.Unlock()

	counts, err := store.CoverageCounts(conn)
	if err != nil {
		return nil, fmt.Errorf("coverage counts: %w", err)
	}
	out := map[string]any{
		"genres":     packCounts(counts.GenreKnown, counts.Total),
		"popularity": packCounts(counts.PopularityKnown, counts.Total),
	}
	ys, err := years.Status(conn)
	if err != nil {
		return nil, fmt.Errorf("year coverage: %w", err)
	}
	out["years"] = map[string]any{
		"known": ys.Known, "fallback": ys.Fallback, "unknown": ys.Unknown,
		"total": ys.Total, "percent": ys.Percent, "pending": ys.Pending,
	}
	coverageCache.Lock()
	coverageCache.conn = conn
	coverageCache.at = now
	coverageCache.data = out
	coverageCache.Unlock()
	result := make(map[string]any, len(out)+1)
	for k, v := range out {
		result[k] = v
	}
	addAnalysisCoverage(conn, result)
	return result, nil
}

func addAnalysisCoverage(conn *sql.DB, out map[string]any) {
	extra := features.CoverageFor(conn, func(dir string) (string, error) {
		if picker.RankerModelID == nil {
			return "", fmt.Errorf("ranker model id hook not wired")
		}
		return picker.RankerModelID(dir)
	})
	if extra != nil {
		out["analysis"] = extra
	}
}

var stationsFileMu sync.Mutex

// lockStations serializes every stations.json read-modify-write. Callers hold
// it across the load, mutation and save so concurrent admin requests cannot
// drop each other's station or create duplicate ids.
func lockStations() func() {
	stationsFileMu.Lock()
	return stationsFileMu.Unlock
}

func cloneStationList(raw []map[string]any) ([]map[string]any, error) {
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		clone, err := cloneStationItem(item)
		if err != nil {
			return nil, err
		}
		out = append(out, clone)
	}
	return out, nil
}

func restoreStations(before []map[string]any) error {
	if err := writeStations(before); err != nil {
		log.Printf("web: rollback stations.json failed: %v", err)
		return err
	}
	if _, err := state.ReloadStations(); err != nil {
		log.Printf("web: reload stations after rollback failed: %v", err)
		return err
	}
	return nil
}

func restartMixerNote(op string) string {
	note := applyStationScript()
	if note != "" && !strings.HasPrefix(note, "The mixer") {
		log.Printf("web: %s: %s", op, note)
	}
	return note
}

func writeStations(items []map[string]any) error {
	if items == nil {
		items = []map[string]any{}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(map[string]any{"stations": items}); err != nil {
		return err
	}
	return atomic.Write(filepath.Join(config.ConfigDir, "stations.json"), buf.String(), nil)
}

func rawStations() ([]map[string]any, error) {
	path := filepath.Join(config.ConfigDir, "stations.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read stations.json: %w", err)
	}
	var doc struct {
		Stations []map[string]any `json:"stations"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse stations.json: %w", err)
	}
	if doc.Stations == nil {
		return []map[string]any{}, nil
	}
	return doc.Stations, nil
}

func stationByID(raw []map[string]any, id string) map[string]any {
	for _, item := range raw {
		if pyStr(item["id"]) == id {
			return item
		}
	}
	return nil
}

func adminConn(w http.ResponseWriter, r *http.Request) (*sql.DB, bool) {
	conn, err := state.Conn()
	if err != nil {
		serverError(w, r, "index unavailable", err)
		return nil, false
	}
	return conn, true
}

func apiConn(w http.ResponseWriter, r *http.Request) (*sql.DB, bool) {
	conn, err := state.Conn()
	if err != nil {
		apiServerError(w, r, "index unavailable", err)
		return nil, false
	}
	return conn, true
}

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

func slugify(text string) string {
	cleaned := slugRe.ReplaceAllString(strings.ToLower(strings.TrimSpace(text)), "-")
	cleaned = strings.Trim(cleaned, "-")
	if len(cleaned) > 32 {
		cleaned = cleaned[:32]
	}
	return cleaned
}

type stateMove struct {
	src, dst, label string
}

type stationStatePair struct {
	folder, suffix string
}

// stationStatePairs is the canonical list of per-station state files.
var stationStatePairs = []stationStatePair{
	{"pools", ".m3u"},
	{"queue", ".txt"},
	{"queue", ".label"},
	{"history", ".jsonl"},
	{"history", ".picks.jsonl"},
	{"now", ".txt"},
	{"now", ".handoff"},
	{"now", ".offset"},
	{"directives", ".json"},
}

func stationStatePath(stationID string, pair stationStatePair) string {
	return filepath.Join(config.StateDir, pair.folder, stationID+pair.suffix)
}

// moveState renames every per-station state file from oldID to newID. It skips
// files that do not exist, refuses to overwrite an existing destination, and
// rolls back earlier renames if a move fails so the station's state stays in one
// place.
func moveState(oldID, newID string) ([]string, error) {
	moved := []stateMove{}
	rollback := func() {
		for i := len(moved) - 1; i >= 0; i-- {
			if err := os.Rename(moved[i].dst, moved[i].src); err != nil {
				log.Printf("web: rollback state move %s -> %s failed: %v", moved[i].dst, moved[i].src, err)
			}
		}
	}
	for _, pair := range stationStatePairs {
		src := stationStatePath(oldID, pair)
		dst := stationStatePath(newID, pair)
		if _, err := os.Stat(src); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			rollback()
			return nil, fmt.Errorf("stat %s: %w", src, err)
		}
		if _, err := os.Stat(dst); err == nil {
			rollback()
			return nil, fmt.Errorf("destination state file %s already exists", dst)
		} else if !os.IsNotExist(err) {
			rollback()
			return nil, fmt.Errorf("stat %s: %w", dst, err)
		}
		if err := os.Rename(src, dst); err != nil {
			rollback()
			return nil, fmt.Errorf("move %s: %w", pair.folder+"/"+oldID+pair.suffix, err)
		}
		moved = append(moved, stateMove{
			src: src, dst: dst, label: pair.folder + "/" + newID + pair.suffix,
		})
	}
	out := make([]string, 0, len(moved))
	for _, item := range moved {
		out = append(out, item.label)
	}
	return out, nil
}

var mixerClose = mixer.Close

func applyStationScript() string {
	stations, err := state.ReloadStations()
	if err != nil {
		log.Printf("web: reload stations for script failed: %v", err)
		return "could not reload stations"
	}
	if _, err := liqgen.Write(stations, ""); err != nil {
		log.Printf("web: write liquidsoap script failed: %v", err)
		return "could not write spica.liq"
	}
	return restartMixer()
}

func restartMixer() string {
	var closeErr error
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("web: mixer close panic: %v", r)
				panicked = true
			}
		}()
		closeErr = mixerClose()
	}()
	if panicked {
		return "mixer close failed"
	}
	if closeErr != nil {
		log.Printf("web: mixer close failed: %v", closeErr)
		return "could not restart the mixer: " + closeErr.Error()
	}
	return "The mixer was told to restart; every station returns in a few seconds."
}

func intOrNone(value string) *int {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	digits := value
	if strings.HasPrefix(digits, "-") {
		digits = digits[1:]
	}
	if digits == "" {
		return nil
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return nil
		}
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		return nil
	}
	return &n
}

// canonicalGenreLabel is the operator-facing name of a genre after aliases and
// builtin canonicalisation, the same rollup the Genres page displays.
func canonicalGenreLabel(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	return genres.Pretty(genres.Canonical(name, true))
}

// canonicalGenreLabels folds a list to canonical display labels, deduplicated
// in first-seen order.
func canonicalGenreLabels(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		name := canonicalGenreLabel(value)
		if name == "" {
			continue
		}
		key := genres.Fold(name)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, name)
	}
	return out
}

// KnownLabels keeps only labels the library actually has, matching canonical
// rollups the same way the console offers them.
func KnownLabels(names []string) ([]string, error) {
	conn, err := state.Conn()
	if err != nil {
		return nil, fmt.Errorf("index unavailable: %w", err)
	}
	stored, err := store.KnownLabels(conn)
	if err != nil {
		return nil, fmt.Errorf("known labels: %w", err)
	}
	canonical := map[string]bool{}
	for _, label := range stored {
		canonical[genres.Fold(genres.Canonical(label, true))] = true
	}
	seen := map[string]bool{}
	out := []string{}
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if canonical[genres.Fold(genres.Canonical(name, true))] && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out, nil
}

func rebuildPools() (map[string]int, error) {
	stations, err := state.ReloadStations()
	if err != nil {
		return nil, err
	}
	conn, err := state.Conn()
	if err != nil {
		return nil, err
	}
	return pool.WritePools(conn, stations, func(s string) { log.Print(s) })
}

func genreCounts(conn *sql.DB) ([]map[string]any, error) {
	counts, err := store.LabelCounts(conn)
	if err != nil {
		return nil, fmt.Errorf("label counts: %w", err)
	}
	type entry struct {
		tracks  int
		members map[string]int
	}
	rolled := map[string]*entry{}
	for _, row := range counts {
		name := genres.Pretty(genres.Canonical(row.Label, true))
		e := rolled[name]
		if e == nil {
			e = &entry{members: map[string]int{}}
			rolled[name] = e
		}
		e.tracks += row.Count
		e.members[row.Label] = row.Count
	}
	albums := map[string]map[string]bool{}
	sources := map[string]map[string]bool{}
	sourceRows, err := store.AlbumGenreSources(conn)
	if err != nil {
		return nil, fmt.Errorf("album genre sources: %w", err)
	}
	for _, row := range sourceRows {
		name := genres.Pretty(genres.Canonical(row.Label, true))
		if albums[name] == nil {
			albums[name] = map[string]bool{}
		}
		albums[name][row.AlbumID] = true
		if sources[name] == nil {
			sources[name] = map[string]bool{}
		}
		sources[name][row.Source] = true
	}
	names := make([]string, 0, len(rolled))
	for name := range rolled {
		names = append(names, name)
	}
	sort.SliceStable(names, func(i, j int) bool {
		a, b := rolled[names[i]], rolled[names[j]]
		if a.tracks != b.tracks {
			return a.tracks > b.tracks
		}
		return names[i] < names[j]
	})
	out := make([]map[string]any, 0, len(names))
	for _, name := range names {
		e := rolled[name]
		memberNames := make([]string, 0, len(e.members))
		for m := range e.members {
			memberNames = append(memberNames, m)
		}
		sort.SliceStable(memberNames, func(i, j int) bool {
			ci, cj := e.members[memberNames[i]], e.members[memberNames[j]]
			if ci != cj {
				return ci > cj
			}
			return memberNames[i] < memberNames[j]
		})
		members := make([]map[string]any, 0, len(memberNames))
		for _, m := range memberNames {
			if m == name {
				continue
			}
			members = append(members, map[string]any{"label": m, "tracks": e.members[m]})
		}
		srcList := make([]string, 0, len(sources[name]))
		for s := range sources[name] {
			srcList = append(srcList, s)
		}
		sort.Strings(srcList)
		out = append(out, map[string]any{
			"label":   name,
			"tracks":  e.tracks,
			"albums":  len(albums[name]),
			"sources": srcList,
			"members": members,
		})
	}
	return out, nil
}
