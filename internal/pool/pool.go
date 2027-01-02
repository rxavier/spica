// Package pool builds and rotates each station's fallback rotation.
package pool

import (
	"container/heap"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"golang.org/x/crypto/blake2b"

	"github.com/rxavier/spica/internal/atomic"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/jsonval"
	"github.com/rxavier/spica/internal/mixer"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/names"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/queue"
	"github.com/rxavier/spica/internal/rules"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/subsonic"
)

func score(station *config.Station, row *model.Track, salt uint64) float64 {
	h, _ := blake2b.New(8, nil)
	fmt.Fprintf(h, "%s|%d|%s", station.ID, salt, row.ID)
	sum := h.Sum(nil)
	return float64(binary.BigEndian.Uint64(sum)) / 18446744073709551616.0
}

type heapItem struct {
	key   float64
	index int
}

type minHeapByKey []heapItem

func (h minHeapByKey) Len() int { return len(h) }
func (h minHeapByKey) Less(i, j int) bool {
	if h[i].key != h[j].key {
		return h[i].key < h[j].key
	}
	return h[i].index < h[j].index
}
func (h minHeapByKey) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *minHeapByKey) Push(x any)   { *h = append(*h, x.(heapItem)) }
func (h *minHeapByKey) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

func randomSalt() uint64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return binary.LittleEndian.Uint64(b[:])
}

func artistOf(row *model.Track) string {
	if row.AlbumArtist != "" {
		return row.AlbumArtist
	}
	return row.Artist
}

// Order returns a fresh random order for every rebuild, with spacing rules.
func Order(station *config.Station, rows []*model.Track, salt uint64, seedArtists []string, seedAlbum string, shape picker.Shape) []*model.Track {
	artistWindow := shape.ArtistWindow
	if artistWindow == 0 {
		shape = picker.ShapeOf(rows)
		artistWindow = shape.ArtistWindow
	}
	weighted := station != nil && station.WeightArtistsByCatalogVal
	cooldown := func(name string) int {
		if !weighted {
			return artistWindow
		}
		return shape.ArtistCooldown(names.NameKey(name), artistWindow)
	}
	scores := make([]float64, len(rows))
	for i, row := range rows {
		scores[i] = score(station, row, salt)
	}
	ranked := make([]int, len(rows))
	for i := range ranked {
		ranked[i] = i
	}
	sort.SliceStable(ranked, func(a, b int) bool { return scores[ranked[a]] < scores[ranked[b]] })

	seed := seedArtists
	if len(seed) > artistWindow {
		seed = seed[len(seed)-artistWindow:]
	}
	seedUntil := map[string]int{}
	for i, name := range seed {
		age := len(seed) - 1 - i
		wait := cooldown(name) - age
		if wait > seedUntil[name] {
			seedUntil[name] = wait
		}
	}
	albumUntil := map[string]int{}
	if seedAlbum != "" {
		albumUntil[seedAlbum] = 1
	}

	available := &minHeapByKey{}
	deferred := &minHeapByKey{}
	taken := make([]bool, len(rows))
	for index, row := range rows {
		artist := artistOf(row)
		wait := seedUntil[artist]
		if albumUntil[row.AlbumID] > wait {
			wait = albumUntil[row.AlbumID]
		}
		if wait > 0 {
			heap.Push(deferred, heapItem{float64(wait), index})
		} else {
			heap.Push(available, heapItem{scores[index], index})
		}
	}
	out := make([]*model.Track, 0, len(rows))
	lastArtist := map[string]int{}
	lastAlbum := map[string]int{}
	fallback := 0
	step := 0
	for len(out) < len(rows) {
		for deferred.Len() > 0 && (*deferred)[0].key <= float64(step) {
			item := heap.Pop(deferred).(heapItem)
			if !taken[item.index] {
				heap.Push(available, heapItem{scores[item.index], item.index})
			}
		}
		chosen := -1
		for available.Len() > 0 {
			item := heap.Pop(available).(heapItem)
			index := item.index
			if taken[index] {
				continue
			}
			row := rows[index]
			artist := artistOf(row)
			la, ok := lastArtist[artist]
			if !ok {
				la = -1000
			}
			lb, ok := lastAlbum[row.AlbumID]
			if !ok {
				lb = -1000
			}
			wait := la + cooldown(artist) + 1
			if lb+2 > wait {
				wait = lb + 2
			}
			if wait <= step {
				chosen = index
				break
			}
			heap.Push(deferred, heapItem{float64(wait), index})
		}
		if chosen == -1 {
			for fallback < len(ranked) && taken[ranked[fallback]] {
				fallback++
			}
			if fallback < len(ranked) {
				chosen = ranked[fallback]
				fallback++
			}
		}
		if chosen == -1 {
			break
		}
		row := rows[chosen]
		taken[chosen] = true
		out = append(out, row)
		lastArtist[artistOf(row)] = step
		lastAlbum[row.AlbumID] = step
		step++
	}
	return out
}

func readPool(st *config.Station) ([]string, error) {
	data, err := os.ReadFile(st.PoolFile())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	lines := strings.Split(string(data), "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out, nil
}

// RotationIDs returns the fallback rotation's track ids in pool order.
func RotationIDs(st *config.Station) ([]string, error) {
	lines, err := readPool(st)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(lines))
	for _, line := range lines {
		if id := subsonic.SongID(line); id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// SelectRotation picks the next rotation track from pool order under the
// rotation guard ladder.
func SelectRotation(st *config.Station, lib *picker.Library) (*model.Track, error) {
	ids, err := RotationIDs(st)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := lib.TracksInOrder(ids)
	if err != nil {
		return nil, err
	}
	return lib.SelectRotation(st, rows)
}

func indexOf(lines []string, trackID string) int {
	for i, line := range lines {
		if subsonic.SongID(line) == trackID {
			return i
		}
	}
	return -1
}

func onAirID(st *config.Station, rows []*model.Track) string {
	id, artist, title := queue.SplitNowLine(mixer.NowTail(st))
	if id != "" {
		return id
	}
	if title == "" {
		return ""
	}
	wantedTitle := names.NameKey(title)
	byTitle := make([]*model.Track, 0)
	for _, row := range rows {
		if names.NameKey(row.Title) == wantedTitle {
			byTitle = append(byTitle, row)
		}
	}
	if len(byTitle) == 0 {
		return ""
	}
	wantedArtist := names.NameKey(artist)
	exact := make([]*model.Track, 0)
	for _, row := range byTitle {
		if names.NameKey(row.Artist) == wantedArtist {
			exact = append(exact, row)
		}
	}
	chosen := exact
	if len(chosen) == 0 {
		chosen = byTitle
	}
	if len(chosen) == 1 {
		return chosen[0].ID
	}
	return ""
}

func rewrite(st *config.Station, lines []string) error {
	return atomic.Write(st.PoolFile(), strings.Join(lines, "\n")+"\n", nil)
}

func rotateAfter(st *config.Station, trackID string) (bool, error) {
	unlock, err := lockPool(st)
	if err != nil {
		return false, err
	}
	defer unlock()
	lines, err := readPool(st)
	if err != nil {
		return false, err
	}
	if len(lines) < 2 {
		return false, nil
	}
	at := indexOf(lines, trackID)
	if at < 0 {
		return false, nil
	}
	rotated := append(append([]string{}, lines[at+1:]...), lines[:at+1]...)
	if slices.Equal(rotated, lines) {
		return false, nil
	}
	if err := rewrite(st, rotated); err != nil {
		return false, err
	}
	return true, nil
}

func rotateTo(st *config.Station, trackID string) (bool, error) {
	unlock, err := lockPool(st)
	if err != nil {
		return false, err
	}
	defer unlock()
	lines, err := readPool(st)
	if err != nil {
		return false, err
	}
	if len(lines) < 2 {
		return false, nil
	}
	at := indexOf(lines, trackID)
	if at <= 0 {
		return false, nil
	}
	rotated := append(append([]string{}, lines[at:]...), lines[:at]...)
	if err := rewrite(st, rotated); err != nil {
		return false, err
	}
	return true, nil
}

func SkipPast(stations []*config.Station, trackID string, log func(string)) error {
	if trackID == "" {
		return nil
	}
	var errs []error
	for _, st := range stations {
		rotated, err := rotateAfter(st, trackID)
		if err != nil {
			errs = append(errs, fmt.Errorf("pool %s: skip past %s: %w", st.ID, trackID, err))
			continue
		}
		if rotated && log != nil {
			log("pool " + st.ID + ": skipped past " + trackID)
		}
	}
	return errors.Join(errs...)
}

func RewindTo(st *config.Station, trackID string, log func(string)) bool {
	if trackID == "" {
		return false
	}
	rotated, err := rotateTo(st, trackID)
	if err != nil {
		if log != nil {
			log("pool " + st.ID + ": rewind to " + trackID + ": " + err.Error())
		}
		return false
	}
	if rotated {
		if log != nil {
			log("pool " + st.ID + ": " + trackID + " is back at the head")
		}
		return true
	}
	return false
}

// ResumeAfterNowPlaying rotates each pool so its head follows the track on air.
func ResumeAfterNowPlaying(conn *sql.DB, stations []*config.Station, log func(string)) error {
	var errs []error
	for _, st := range stations {
		rows, _, err := rules.StationMatchWith(conn, st)
		if err != nil {
			errs = append(errs, fmt.Errorf("pool %s: load rows: %w", st.ID, err))
			continue
		}
		current := onAirID(st, rows)
		if current != "" {
			rotated, err := rotateAfter(st, current)
			if err != nil {
				errs = append(errs, fmt.Errorf("pool %s: resume after %s: %w", st.ID, current, err))
				continue
			}
			if rotated && log != nil {
				log("pool " + st.ID + ": resumes after the track on air")
			}
			continue
		}
		played, err := queue.RecentLiveE(st, 1)
		if err != nil {
			errs = append(errs, fmt.Errorf("pool %s: read history: %w", st.ID, err))
			continue
		}
		if len(played) > 0 {
			last := played[len(played)-1]
			id := jsonval.MapString(last, "id")
			if id != "" {
				rotated, err := rotateAfter(st, id)
				if err != nil {
					errs = append(errs, fmt.Errorf("pool %s: resume after %s: %w", st.ID, id, err))
					continue
				}
				if rotated && log != nil {
					log("pool " + st.ID + ": resumed after " + jsonval.MapString(last, "artist") + " — " + jsonval.MapString(last, "title"))
				}
			}
		}
	}
	return errors.Join(errs...)
}

func recentContext(conn *sql.DB, station *config.Station, sh picker.Shape) (map[string]bool, []string, string, error) {
	need := sh.TrackWindow
	if sh.ArtistWindow > need {
		need = sh.ArtistWindow
	}
	recent, err := queue.RecentLiveE(station, need)
	if err != nil {
		return nil, nil, "", fmt.Errorf("read history: %w", err)
	}
	entries := make([]map[string]any, len(recent))
	for i := range recent {
		entries[i] = recent[len(recent)-1-i]
	}
	avoid := map[string]bool{}
	for i, e := range entries {
		if i >= sh.TrackWindow {
			break
		}
		if id := jsonval.MapString(e, "id"); id != "" {
			avoid[id] = true
		}
	}
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		if id := jsonval.MapString(e, "id"); id != "" {
			ids = append(ids, id)
		}
	}
	rowsByID := map[string]*model.Track{}
	rows, err := store.TracksByIDs(conn, ids)
	if err != nil {
		return nil, nil, "", fmt.Errorf("load recent tracks: %w", err)
	}
	for i := range rows {
		rowsByID[rows[i].ID] = &rows[i]
	}
	artists := make([]string, 0)
	album := ""
	for _, e := range entries {
		row := rowsByID[jsonval.MapString(e, "id")]
		name := ""
		if row != nil {
			name = artistOf(row)
		} else {
			name = jsonval.MapString(e, "artist")
		}
		if name != "" && len(artists) < sh.ArtistWindow {
			artists = append(artists, name)
		}
		if album == "" && row != nil && row.AlbumID != "" {
			album = row.AlbumID
		}
	}
	// entries are newest-first; Order expects seedArtists oldest-first so the
	// most recently played artist gets the longest initial wait.
	slices.Reverse(artists)
	return avoid, artists, album, nil
}

// WritePools rebuilds every station's fallback rotation. A failure restores
// the pools already rewritten by this call so a rejected station config cannot
// leave rotations half-updated.
func WritePools(conn *sql.DB, stations []*config.Station, log func(string)) (map[string]int, error) {
	if log == nil {
		log = func(string) {}
	}
	type poolBackup struct {
		st      *config.Station
		data    []byte
		mode    os.FileMode
		existed bool
	}
	counts := map[string]int{}
	backups := make([]poolBackup, 0, len(stations))
	restore := func() error {
		var errs []error
		for i := len(backups) - 1; i >= 0; i-- {
			b := backups[i]
			unlock, err := lockPool(b.st)
			if err != nil {
				errs = append(errs, fmt.Errorf("pool %s: restore lock: %w", b.st.ID, err))
				continue
			}
			if b.existed {
				mode := b.mode
				if err := atomic.WriteBytes(b.st.PoolFile(), b.data, &mode); err != nil {
					errs = append(errs, fmt.Errorf("pool %s: restore: %w", b.st.ID, err))
				}
			} else if err := os.Remove(b.st.PoolFile()); err != nil && !os.IsNotExist(err) {
				errs = append(errs, fmt.Errorf("pool %s: remove new pool: %w", b.st.ID, err))
			}
			unlock()
		}
		return errors.Join(errs...)
	}
	for _, st := range stations {
		count, backup, err := func() (int, poolBackup, error) {
			unlock, err := lockPool(st)
			if err != nil {
				return 0, poolBackup{}, fmt.Errorf("pool %s: %w", st.ID, err)
			}
			defer unlock()
			rows, _, err := rules.StationMatchWith(conn, st)
			if err != nil {
				return 0, poolBackup{}, fmt.Errorf("pool %s: load rows: %w", st.ID, err)
			}
			known := rows
			stShape := picker.ShapeOf(known)
			avoid, recentArtists, lastAlbum, err := recentContext(conn, st, stShape)
			if err != nil {
				return 0, poolBackup{}, fmt.Errorf("pool %s: %w", st.ID, err)
			}
			if len(avoid) > 0 {
				kept := make([]*model.Track, 0, len(rows))
				for _, r := range rows {
					if !avoid[r.ID] {
						kept = append(kept, r)
					}
				}
				minKeep := len(rows) / 2
				if minKeep < 1 {
					minKeep = 1
				}
				if len(kept) >= minKeep {
					rows = kept
				}
			}
			ordered := Order(st, rows, randomSalt(), recentArtists, lastAlbum, stShape)
			entries := make([]*model.Track, 0, len(ordered))
			seen := map[string]bool{}
			for _, r := range ordered {
				if seen[r.ID] {
					continue
				}
				seen[r.ID] = true
				entries = append(entries, r)
			}
			if current := onAirID(st, known); current != "" {
				for i, r := range entries {
					if r.ID == current {
						entries = append(append([]*model.Track{}, entries[i+1:]...), entries[:i+1]...)
						break
					}
				}
			}
			backup := poolBackup{st: st, mode: 0o644}
			if data, rerr := os.ReadFile(st.PoolFile()); rerr == nil {
				backup.data = data
				backup.existed = true
				if info, statErr := os.Stat(st.PoolFile()); statErr == nil {
					backup.mode = info.Mode().Perm()
				}
			} else if !os.IsNotExist(rerr) {
				return 0, poolBackup{}, fmt.Errorf("pool %s: read previous: %w", st.ID, rerr)
			}
			uris := make([]string, len(entries))
			for i, r := range entries {
				uris[i] = r.URI
			}
			if err := rewrite(st, uris); err != nil {
				return 0, backup, fmt.Errorf("pool %s: write: %w", st.ID, err)
			}
			log(fmt.Sprintf("pool %s: %d tracks", st.ID, len(entries)))
			return len(entries), backup, nil
		}()
		if err != nil {
			log(err.Error())
			if backup.st != nil {
				backups = append(backups, backup)
			}
			if rerr := restore(); rerr != nil {
				log(rerr.Error())
				err = errors.Join(err, rerr)
			}
			return nil, err
		}
		backups = append(backups, backup)
		counts[st.ID] = count
	}
	return counts, nil
}
