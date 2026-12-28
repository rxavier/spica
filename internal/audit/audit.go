// Package audit re-ranks recorded picks under the old and new transition
// penalties, so the effect can be measured against what actually aired.
package audit

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/jsonval"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/stats"
	"github.com/rxavier/spica/internal/tags"
)

const (
	OldWeight   = 8.0
	OldDeadband = 0.15
)

func loadRecords(path string) ([]map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return []map[string]any{}, nil
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	out := make([]map[string]any, 0)
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, i+1, err)
		}
		out = append(out, row)
	}
	return out, nil
}

func fieldFloat(m map[string]any, key string) float64 {
	switch v := m[key].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	}
	return 0
}

func onAir(plays []map[string]any, stamp string) map[string]any {
	for i := len(plays) - 1; i >= 0; i-- {
		if jsonval.MapString(plays[i], "t") <= stamp {
			return plays[i]
		}
	}
	return nil
}

func oldCost(trackID string, tagMap map[string][]float32, onAirTrack map[string]any) float64 {
	candidate := tagMap[trackID]
	var last []float32
	if onAirTrack != nil {
		last = tagMap[jsonval.MapString(onAirTrack, "id")]
	}
	if candidate == nil || last == nil {
		return 0
	}
	e := tags.Target["energy"]
	v := tags.Target["valence"]
	de := candidate[e] - last[e]
	if de < 0 {
		de = -de
	}
	dv := candidate[v] - last[v]
	if dv < 0 {
		dv = -dv
	}
	jump := de
	if dv > jump {
		jump = dv
	}
	if jump <= OldDeadband {
		return 0
	}
	return OldWeight * float64(jump-OldDeadband)
}

type auditEntry struct {
	ID     string
	Artist string
	Title  string
	Old    float64
	New    float64
	Score  float64
}

func newCost(trackID string, tagMap map[string][]float32, bpm map[string]float64,
	scale picker.TransitionScale, onAirTrack map[string]any) float64 {
	recent := []string{}
	if onAirTrack != nil {
		recent = []string{jsonval.MapString(onAirTrack, "id")}
	}
	return float64(picker.TransitionPenalty(
		[]*model.Track{{ID: trackID}}, tagMap, bpm, &scale, recent, 0, 0, nil)[0])
}

type Result struct {
	Station     string
	Audited     int
	Scale       picker.TransitionScale
	OldMean     float64
	NewMean     float64
	OldMedian   float64
	NewMedian   float64
	Increased   int
	Top1Changes int
	LostTopK    int
	GainedTopK  int
	Examples    []Example
}

type Example struct {
	Delta  float64
	Artist string
	Title  string
	Old    float64
	New    float64
}

// Run audits one station's pick log against its play history.
func Run(station *config.Station, lib *picker.Library, limit int) (Result, error) {
	picks, err := loadRecords(station.PicksFile())
	if err != nil {
		return Result{}, err
	}
	plays, err := loadRecords(station.HistoryFile())
	if err != nil {
		return Result{}, err
	}
	if limit > 0 && len(picks) > limit {
		picks = picks[len(picks)-limit:]
	}
	tagMap, err := lib.Tags()
	if err != nil {
		return Result{}, err
	}
	bpm, err := lib.BPM()
	if err != nil {
		return Result{}, err
	}
	scale, err := lib.TransitionScale(station)
	if err != nil {
		return Result{}, err
	}
	var oldCosts, newCosts []float64
	top1Changes, lostTopK, gainedTopK, audited := 0, 0, 0, 0
	examples := make([]Example, 0)

	for _, pick := range picks {
		topRaw, _ := pick["top"].([]any)
		if len(topRaw) == 0 {
			continue
		}
		air := onAir(plays, jsonval.MapString(pick, "t"))
		if air == nil {
			continue
		}
		entries := make([]auditEntry, 0, len(topRaw))
		for _, raw := range topRaw {
			entry, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			trackID := jsonval.MapString(entry, "id")
			if trackID == "" {
				continue
			}
			old := oldCost(trackID, tagMap, air)
			newVal := newCost(trackID, tagMap, bpm, scale, air)
			score := fieldFloat(entry, "score")
			entries = append(entries, auditEntry{
				ID: trackID, Artist: jsonval.MapString(entry, "artist"),
				Title: jsonval.MapString(entry, "title"),
				Old:   old, New: newVal, Score: score - old + newVal,
			})
		}
		chosenID := jsonval.MapString(pick, "id")
		var chosen *auditEntry
		for i := range entries {
			if entries[i].ID == chosenID {
				chosen = &entries[i]
				break
			}
		}
		if chosen == nil {
			old := oldCost(chosenID, tagMap, air)
			newVal := newCost(chosenID, tagMap, bpm, scale, air)
			post, hasPost := pick["post"].(float64)
			rawScore, _ := pick["score"].(float64)
			score := rawScore
			if hasPost {
				score = post
			}
			entries = append(entries, auditEntry{
				ID: chosenID, Artist: jsonval.MapString(pick, "artist"),
				Title: jsonval.MapString(pick, "title"),
				Old:   old, New: newVal, Score: score - old + newVal,
			})
			chosen = &entries[len(entries)-1]
		}
		if len(entries) == 0 {
			continue
		}
		sort.SliceStable(entries, func(i, j int) bool { return entries[i].Score > entries[j].Score })
		k := station.PickK
		if k < 1 {
			k = 1
		}
		if k > len(entries) {
			k = len(entries)
		}
		oldTop1 := entries[0]
		oldTop1Score := entries[0].Score - entries[0].New + entries[0].Old
		for _, e := range entries[1:] {
			oldScore := e.Score - e.New + e.Old
			if oldScore > oldTop1Score {
				oldTop1 = e
				oldTop1Score = oldScore
			}
		}
		if oldTop1.ID != entries[0].ID {
			top1Changes++
		}
		oldOrder := append([]auditEntry(nil), entries...)
		sort.SliceStable(oldOrder, func(i, j int) bool {
			return oldOrder[i].Score-oldOrder[i].New+oldOrder[i].Old >
				oldOrder[j].Score-oldOrder[j].New+oldOrder[j].Old
		})
		if k > len(oldOrder) {
			k = len(oldOrder)
		}
		oldK, newK := map[string]bool{}, map[string]bool{}
		for _, e := range oldOrder[:k] {
			oldK[e.ID] = true
		}
		for _, e := range entries[:k] {
			newK[e.ID] = true
		}
		if oldK[chosen.ID] && !newK[chosen.ID] {
			lostTopK++
		}
		if !oldK[chosen.ID] && newK[chosen.ID] {
			gainedTopK++
		}
		oldCosts = append(oldCosts, chosen.Old)
		newCosts = append(newCosts, chosen.New)
		audited++
		examples = append(examples, Example{
			Delta: chosen.New - chosen.Old, Artist: chosen.Artist,
			Title: chosen.Title, Old: chosen.Old, New: chosen.New,
		})
	}
	sort.SliceStable(examples, func(i, j int) bool { return examples[i].Delta > examples[j].Delta })
	if len(examples) > 8 {
		examples = examples[:8]
	}
	increased := 0
	for i := range oldCosts {
		if newCosts[i] > oldCosts[i]+1e-9 {
			increased++
		}
	}
	return Result{
		Station: station.ID, Audited: audited, Scale: scale,
		OldMean: stats.Mean(oldCosts), NewMean: stats.Mean(newCosts),
		OldMedian: stats.Median(oldCosts), NewMedian: stats.Median(newCosts),
		Increased: increased, Top1Changes: top1Changes,
		LostTopK: lostTopK, GainedTopK: gainedTopK, Examples: examples,
	}, nil
}

func (r Result) JSON() map[string]any {
	examples := make([]map[string]any, len(r.Examples))
	for i, e := range r.Examples {
		examples[i] = map[string]any{
			"delta": e.Delta, "artist": e.Artist, "title": e.Title,
			"old": e.Old, "new": e.New,
		}
	}
	return map[string]any{
		"station": r.Station, "audited": r.Audited,
		"scale": map[string]float64{
			"energy": r.Scale.Energy, "valence": r.Scale.Valence,
			"acousticness": r.Scale.Acousticness,
			"danceability": r.Scale.Danceability, "bpm": r.Scale.BPM,
		},
		"old_mean": r.OldMean, "new_mean": r.NewMean,
		"old_median": r.OldMedian, "new_median": r.NewMedian,
		"increased": r.Increased, "top1_changes": r.Top1Changes,
		"lost_topk": r.LostTopK, "gained_topk": r.GainedTopK,
		"examples": examples,
	}
}

func (r Result) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "station %s: %d picks\n", r.Station, r.Audited)
	fmt.Fprintf(&b, "  scale: energy %.3f valence %.3f acousticness %.3f danceability %.3f bpm %.3f\n",
		r.Scale.Energy, r.Scale.Valence, r.Scale.Acousticness, r.Scale.Danceability, r.Scale.BPM)
	fmt.Fprintf(&b, "  chosen cost old mean/median %.3f/%.3f; new %.3f/%.3f; increased %d\n",
		r.OldMean, r.OldMedian, r.NewMean, r.NewMedian, r.Increased)
	fmt.Fprintf(&b, "  top-1 changed %d; chosen lost top-k %d, gained %d\n",
		r.Top1Changes, r.LostTopK, r.GainedTopK)
	b.WriteString("  largest increases:\n")
	for _, e := range r.Examples {
		fmt.Fprintf(&b, "    %+.3f  %s — %s  (%.2f → %.2f)\n", e.Delta, e.Artist, e.Title, e.Old, e.New)
	}
	return b.String()
}
