// Package simulate replays the production pick path autoregressively over a
// synthetic history, reporting variety and repeat-health metrics.
package simulate

import (
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"math/rand"
	"os"
	"sort"
	"strings"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/queue"
	"github.com/rxavier/spica/internal/state"
)

type countRow struct {
	Key   string
	Count int
}

func topCounts(counts map[string]int, limit int) []countRow {
	rows := make([]countRow, 0, len(counts))
	for k, v := range counts {
		rows = append(rows, countRow{k, v})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Count != rows[j].Count {
			return rows[i].Count > rows[j].Count
		}
		return rows[i].Key < rows[j].Key
	})
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows
}

func countRowsToPairs(rows []countRow) [][]any {
	out := make([][]any, len(rows))
	for i, row := range rows {
		out[i] = []any{row.Key, row.Count}
	}
	return out
}

func entropy(counts map[string]int) float64 {
	total := 0
	for _, n := range counts {
		total += n
	}
	if total == 0 {
		return 0
	}
	h := 0.0
	for _, n := range counts {
		if n == 0 {
			continue
		}
		p := float64(n) / float64(total)
		h -= p * math.Log2(p)
	}
	return h
}

func cosine(a, b []float32) float64 {
	na, nb := 0.0, 0.0
	dot := 0.0
	for i := range a {
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
		dot += float64(a[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

func gaps(sequence []string) (int, int) {
	last := map[string]int{}
	smallest := -1
	for i, key := range sequence {
		if prev, ok := last[key]; ok {
			g := i - prev
			if smallest == -1 || g < smallest {
				smallest = g
			}
		}
		last[key] = i
	}
	unique := map[string]bool{}
	for _, s := range sequence {
		unique[s] = true
	}
	return smallest, len(sequence) - len(unique)
}

func meanWindow(values []float64, lo, hi int) *float64 {
	if lo < 0 {
		lo = 0
	}
	if hi > len(values) {
		hi = len(values)
	}
	if lo >= hi {
		return nil
	}
	s := 0.0
	for _, v := range values[lo:hi] {
		s += v
	}
	v := math.Round(s/float64(hi-lo)*1000) / 1000
	return &v
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }

type options struct {
	steps  int
	seed   int64
	start  []string
	escape bool
	chain  bool
	minP   float64
	pool   int
}

// Run simulates ordinary picker picks and returns the Python-compatible report.
func Run(station *config.Station, lib *picker.Library, opts options) (map[string]any, error) {
	embeddings := lib.Embeddings()
	if embeddings == nil {
		return nil, fmt.Errorf("no embeddings: run the analysis job first")
	}
	var history []map[string]any
	if len(opts.start) > 0 {
		for _, id := range opts.start {
			history = append(history, map[string]any{"id": id})
		}
	} else {
		for _, e := range queue.Recent(station, picker.ContextSize) {
			copyEntry := map[string]any{}
			for k, v := range e {
				copyEntry[k] = v
			}
			history = append(history, copyEntry)
		}
	}
	var pickOpts *picker.PickOptions
	if opts.minP > 0 {
		poolSize := opts.pool
		if poolSize < 1 {
			poolSize = 64
		}
		pickOpts = &picker.PickOptions{
			TopCandidates: func(scores []float32, st *config.Station, rows []*model.Track, rng *rand.Rand, artists []string) []int {
				if rows == nil || st.PickMode != "topk" {
					return picker.TopCandidates(scores, st, rows, rng, artists)
				}
				k := poolSize
				if k > len(scores) {
					k = len(scores)
				}
				return picker.Diverse(scores, rows, k, rng, artists)
			},
			Draw: func(scores []float32, top []int, st *config.Station, rng *rand.Rand) int {
				if len(top) <= 1 {
					return top[0]
				}
				maxScore := scores[top[0]]
				for _, idx := range top[1:] {
					if scores[idx] > maxScore {
						maxScore = scores[idx]
					}
				}
				temp := st.PickTemperature
				if temp < 0.05 {
					temp = 0.05
				}
				weights := make([]float64, len(top))
				maxW := 0.0
				for i, idx := range top {
					w := math.Exp((float64(scores[idx]) - float64(maxScore)) / temp)
					weights[i] = w
					if w > maxW {
						maxW = w
					}
				}
				filtered := top[:0]
				kept := make([]float64, 0, len(top))
				for i := range top {
					if weights[i] >= opts.minP*maxW {
						filtered = append(filtered, top[i])
						kept = append(kept, weights[i])
					}
				}
				if len(filtered) == 0 {
					return top[0]
				}
				return picker.Draw(scores, filtered, st, rng)
			},
		}
	}
	rng := rand.New(rand.NewSource(opts.seed))
	picks := make([]*picker.Pick, 0, opts.steps)
	for i := 0; i < opts.steps; i++ {
		escape := opts.escape
		pick, err := picker.PickNextWithOptions(lib, station, rng, history, []string{}, &escape, opts.chain, nil, pickOpts)
		if err != nil {
			return nil, err
		}
		if pick == nil {
			break
		}
		picks = append(picks, pick)
		history = append(history, map[string]any{"id": pick.Track.ID})
	}

	ids := make([]string, len(picks))
	for i, p := range picks {
		ids[i] = p.Track.ID
	}
	artists := lib.ArtistsByIDs(ids)
	labels := lib.LabelsByTrack()
	tracksByID := lib.TracksByIDs(ids)
	durations := map[string]int{}
	for id, row := range tracksByID {
		durations[id] = row.Duration
	}
	cdf := lib.DurationCDF(station)
	short := make([]bool, len(ids))
	for i, id := range ids {
		short[i] = cdf.Shortness(durations[id]) > 0
	}
	shortAfterShort := 0
	for i := 1; i < len(short); i++ {
		if short[i-1] && short[i] {
			shortAfterShort++
		}
	}
	primaryLabels := make([]string, len(ids))
	for i, id := range ids {
		if ls := labels[id]; len(ls) > 0 {
			primaryLabels[i] = ls[0]
		}
	}
	stationLabels := map[string]int{}
	for _, row := range lib.StationRows(station) {
		for _, label := range labels[row.ID] {
			stationLabels[label]++
		}
	}
	vectors := make([][]float32, 0, len(ids))
	for _, id := range ids {
		if embeddings.Has(id) {
			vectors = append(vectors, embeddings.Vector(id))
		}
	}
	consecutive := make([]float64, 0)
	for i := 1; i < len(vectors); i++ {
		consecutive = append(consecutive, cosine(vectors[i-1], vectors[i]))
	}
	toFirst := make([]float64, 0)
	if len(vectors) > 0 {
		for _, v := range vectors {
			toFirst = append(toFirst, cosine(vectors[0], v))
		}
	}
	artistSeq := make([]string, len(ids))
	for i, id := range ids {
		artistSeq[i] = artists[id]
	}
	artistGap, artistRepeats := gaps(artistSeq)
	trackGap, trackRepeats := gaps(ids)

	buckets := lib.EraBuckets(station)
	genres := map[string]int{}
	eras := map[string]int{}
	for _, id := range ids {
		row := tracksByID[id]
		if row == nil {
			continue
		}
		if row.Genre != "" {
			genres[row.Genre]++
		}
		if era := buckets.Of(picker.EffectiveYear(row)); era >= 0 {
			eras[fmt.Sprintf("%d", era)]++
		}
	}
	ratios := make([]float64, 0)
	penalized := 0
	for _, p := range picks {
		if p.Score != nil && p.Ceiling != nil && *p.Ceiling != 0 {
			ratios = append(ratios, *p.Score / *p.Ceiling)
		}
		if len(p.Penalties) > 0 {
			penalized++
		}
	}
	streak, best := 0, 0
	previous := ""
	for _, label := range primaryLabels {
		if label != "" && label == previous {
			streak++
			if streak > best {
				best = streak
			}
		} else {
			streak = 0
		}
		previous = label
	}
	pickLabels := map[string]int{}
	for _, id := range ids {
		for _, label := range labels[id] {
			pickLabels[label]++
		}
	}
	shape := lib.ShapeOf(station)
	strategies := map[string]int{}
	covSum := 0.0
	seats := make([]any, 0, len(picks))
	for _, p := range picks {
		strategies[p.Strategy]++
		if p.Coverage != nil {
			covSum += *p.Coverage
		}
		seat := any(nil)
		for i, cand := range p.Top {
			if id, _ := cand["id"].(string); id == p.Track.ID {
				seat = i + 1
				break
			}
		}
		seats = append(seats, seat)
	}
	distinctArtists := map[string]bool{}
	for _, name := range artists {
		distinctArtists[name] = true
	}
	distinctTracks := map[string]bool{}
	for _, id := range ids {
		distinctTracks[id] = true
	}
	coverage := 0.0
	if len(picks) > 0 {
		coverage = round3(covSum / float64(len(picks)))
	}
	var scoreRatio any
	if len(ratios) > 0 {
		s := 0.0
		for _, r := range ratios {
			s += r
		}
		scoreRatio = round3(s / float64(len(ratios)))
	}
	penaltyLabels := picker.Enabled(station)
	if station.ExcludeInstrumental {
		penaltyLabels = append(penaltyLabels, "instrumental")
	}
	if station.PenalizeTransitionVal() {
		penaltyLabels = append(penaltyLabels, "transition")
	}
	var sampler any
	if opts.minP > 0 {
		sampler = map[string]any{"min_p": opts.minP, "pool": opts.pool}
	}
	topGenres := make([][]any, 0)
	for _, row := range topCounts(genres, 6) {
		topGenres = append(topGenres, []any{row.Key, row.Count})
	}
	topEras := make([][]any, 0)
	for _, row := range topCounts(eras, 6) {
		topEras = append(topEras, []any{row.Key, row.Count})
	}
	out := map[string]any{
		"station": station.ID, "steps": len(ids), "mode": station.PickMode,
		"k": station.PickK, "temperature": station.PickTemperature,
		"sampler": sampler, "seed": opts.seed, "strategies": strategies,
		"chain": opts.chain, "short_picks": countTrue(short),
		"short_after_short": shortAfterShort, "coverage": coverage,
		"distinct_artists": len(distinctArtists), "distinct_tracks": len(distinctTracks),
		"artist_min_gap": nullableInt(artistGap), "artist_repeats": artistRepeats,
		"track_min_gap": nullableInt(trackGap), "track_repeats": trackRepeats,
		"longest_label_streak":  best,
		"pick_label_entropy":    round3(entropy(pickLabels)),
		"station_label_entropy": round3(entropy(stationLabels)),
		"top_pick_labels":       countRowsToPairs(topCounts(pickLabels, 8)),
		"top_station_labels":    countRowsToPairs(topCounts(stationLabels, 8)),
		"cosine_consecutive":    meanWindow(consecutive, 0, len(consecutive)),
		"cosine_to_first_head":  meanWindow(toFirst, 0, 10),
		"cosine_to_first_mid":   meanWindow(toFirst, 10, 50),
		"cosine_to_first_tail":  meanWindow(toFirst, 50, len(toFirst)),
		"cosine_to_first_last":  nil,
		"penalties":             penaltyLabels, "penalized_picks": penalized,
		"artist_window": shape.ArtistWindow, "track_window": shape.TrackWindow,
		"repeat_window": shape.RepeatWindow, "half_life": shape.HalfLife,
		"top_genres": topGenres, "top_eras": topEras,
		"score_ratio": scoreRatio, "seats": seats, "picks": ids,
	}
	if len(toFirst) > 0 {
		out["cosine_to_first_last"] = round3(toFirst[len(toFirst)-1])
	}
	return out, nil
}

func countTrue(values []bool) int {
	n := 0
	for _, v := range values {
		if v {
			n++
		}
	}
	return n
}

func nullableInt(v int) any {
	if v < 0 {
		return nil
	}
	return v
}

func reportText(result map[string]any) string {
	var b strings.Builder
	sampler := ""
	if sm, ok := result["sampler"].(map[string]any); ok && sm != nil {
		sampler = fmt.Sprintf(" [min-p %v pool %v]", sm["min_p"], sm["pool"])
	}
	fmt.Fprintf(&b, "station %v: %v picks, %v k=%v T=%v%s seed=%v\n",
		result["station"], result["steps"], result["mode"], result["k"],
		result["temperature"], sampler, result["seed"])
	fmt.Fprintf(&b, "  strategies %v  coverage %v\n", result["strategies"], result["coverage"])
	fmt.Fprintf(&b, "  %v tracks, %v artists\n", result["distinct_tracks"], result["distinct_artists"])
	fmt.Fprintf(&b, "  short picks %v, short-after-short %v (chain %v)\n",
		result["short_picks"], result["short_after_short"], result["chain"])
	fmt.Fprintf(&b, "  artist: min gap %v, %v repeats  | track: min gap %v, %v repeats\n",
		result["artist_min_gap"], result["artist_repeats"], result["track_min_gap"], result["track_repeats"])
	fmt.Fprintf(&b, "  label entropy: picks %v vs station %v; longest same-label streak %v\n",
		result["pick_label_entropy"], result["station_label_entropy"], result["longest_label_streak"])
	fmt.Fprintf(&b, "  top pick labels: %v\n", result["top_pick_labels"])
	fmt.Fprintf(&b, "  station labels: %v\n", result["top_station_labels"])
	fmt.Fprintf(&b, "  cosine: consecutive %v, head %v mid %v tail %v last %v\n",
		result["cosine_consecutive"], result["cosine_to_first_head"],
		result["cosine_to_first_mid"], result["cosine_to_first_tail"], result["cosine_to_first_last"])
	fmt.Fprintf(&b, "  windows: artist %v / track %v / repeat %v (half-life %v)\n",
		result["artist_window"], result["track_window"], result["repeat_window"], result["half_life"])
	penalties, _ := result["penalties"].([]string)
	joined := "off"
	if len(penalties) > 0 {
		joined = strings.Join(penalties, ", ")
	}
	fmt.Fprintf(&b, "  penalties: %s applied %v/%v\n", joined, result["penalized_picks"], result["steps"])
	fmt.Fprintf(&b, "  genres %v  eras %v  score ratio %v\n",
		result["top_genres"], result["top_eras"], result["score_ratio"])
	return b.String()
}

// Main is the `spica simulate` command.
func Main(args []string) int {
	fs := flag.NewFlagSet("simulate", flag.ContinueOnError)
	stationID := fs.String("station", "", "station id")
	steps := fs.Int("steps", 200, "picks")
	seed := fs.Int64("seed", 0, "RNG seed")
	mode := fs.String("mode", "", "topk or argmax")
	k := fs.Int("k", 0, "top k")
	temperature := fs.Float64("temperature", -1, "sampling temperature")
	penalizeGenre := fs.Bool("penalize-genre", false, "")
	penalizeYear := fs.Bool("penalize-year", false, "")
	penalizeArtist := fs.Bool("penalize-artist", false, "")
	excludeInstrumental := fs.Bool("exclude-instrumental", false, "")
	penalizeTransition := fs.Bool("penalize-transition", false, "")
	yearEscape := fs.Bool("year-escape", false, "")
	noChain := fs.Bool("no-chain", false, "")
	minP := fs.Float64("min-p", 0, "")
	pool := fs.Int("pool", 64, "")
	startRaw := fs.String("start", "", "")
	asJSON := fs.Bool("json", false, "")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *stationID == "" {
		fmt.Fprintln(os.Stderr, "usage: spica simulate --station <id> [flags]")
		return 2
	}
	stations, err := config.LoadStations("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	var found *config.Station
	for _, st := range stations {
		if st.ID == *stationID {
			found = st
		}
	}
	if found == nil {
		fmt.Fprintf(os.Stderr, "no station %q\n", *stationID)
		return 2
	}
	st := *found
	if *mode != "" {
		st.PickMode = *mode
	}
	if *k != 0 {
		st.PickK = *k
	}
	if *temperature >= 0 {
		st.PickTemperature = *temperature
	}
	if *penalizeGenre {
		st.PenalizeGenreVal = true
	}
	if *penalizeYear {
		st.PenalizeYearVal = true
	}
	if *penalizeArtist {
		st.PenalizeArtistVal = true
	}
	if *excludeInstrumental {
		st.ExcludeInstrumental = true
	}
	if *penalizeTransition {
		st.PenalizeTransition = true
	}
	var start []string
	for _, part := range strings.Split(*startRaw, ",") {
		if p := strings.TrimSpace(part); p != "" {
			start = append(start, p)
		}
	}
	conn, err := state.Conn()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	result, err := Run(&st, picker.NewLibrary(conn), options{
		steps: *steps, seed: *seed, start: start, escape: *yearEscape,
		chain: !*noChain, minP: *minP, pool: *pool,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if *asJSON {
		data, _ := json.MarshalIndent(result, "", "  ")
		fmt.Println(string(data))
	} else {
		fmt.Print(reportText(result))
	}
	return 0
}
