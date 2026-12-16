// Package popularity computes a track's rank among its artist's own tracks.
//
// A station can set a percentile band (min_popularity .. max_popularity). The
// rank is computed inside the artist, not across the library, so a niche act's
// best song is not filtered out for being less played than a mainstream one.
//
// Some artists are not worth ranking: fewer than five figures, a ceiling below
// a hundred plays, or half the tracks at zero. Those are left alone — every
// track of that artist passes the band. The same happens when the band would
// empty the station.
package popularity

import (
	"database/sql"
	"sort"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/store"
)

const (
	MinTracks    = 5
	MinCeiling   = 100
	MaxZeroShare = 0.5
)

// Item is one track's play count for the percentile calculation.
type Item struct {
	ID        string
	Playcount int
}

// Percentiles returns track id -> percentile within the artist: 0 least played,
// 100 most. Ties share the average position of their group, so a pile of
// zero-play tracks sits together at the bottom instead of being spread over a
// fake range.
func Percentiles(items []Item) map[string]float64 {
	total := len(items)
	out := make(map[string]float64, total)
	if total < 2 {
		for _, item := range items {
			out[item.ID] = 50.0
		}
		return out
	}
	ordered := make([]Item, total)
	copy(ordered, items)
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].Playcount < ordered[j].Playcount
	})
	for i := 0; i < total; {
		j := i
		for j+1 < total && ordered[j+1].Playcount == ordered[i].Playcount {
			j++
		}
		percentile := 100.0 * (float64(i+j) / 2.0) / float64(total-1)
		for k := i; k <= j; k++ {
			out[ordered[k].ID] = percentile
		}
		i = j + 1
	}
	return out
}

// Profiles returns track id -> relative percentile, only for artists worth
// ranking.
func Profiles(db *sql.DB) (map[string]float64, error) {
	rows, err := store.ListenBrainzPopularity(db)
	if err != nil {
		return nil, err
	}
	byArtist := map[string][]Item{}
	for _, row := range rows {
		byArtist[row.Artist] = append(byArtist[row.Artist], Item{
			ID:        row.ID,
			Playcount: row.Playcount,
		})
	}
	out := map[string]float64{}
	for _, items := range byArtist {
		count := len(items)
		ceiling := items[0].Playcount
		zeros := 0
		for _, item := range items {
			if item.Playcount > ceiling {
				ceiling = item.Playcount
			}
			if item.Playcount == 0 {
				zeros++
			}
		}
		if count < MinTracks || ceiling < MinCeiling ||
			float64(zeros)/float64(count) >= MaxZeroShare {
			continue
		}
		for id, percentile := range Percentiles(items) {
			out[id] = percentile
		}
	}
	return out, nil
}

// Limits is a station's percentile band.
type Limits struct {
	Low  int
	High int
}

// Band returns the station's percentile band, or nil when it is off or a no-op.
func Band(st *config.Station) *Limits {
	low := 0
	if st.MinPopularity != nil {
		low = *st.MinPopularity
	}
	high := 100
	if st.MaxPopularity != nil {
		high = *st.MaxPopularity
	}
	if low == 0 && high == 100 {
		return nil
	}
	return &Limits{Low: low, High: high}
}

// FilterRows keeps the rows inside the station's band; ignored artists and
// unknown tracks pass. A band that would empty the rows is ignored.
func FilterRows(db *sql.DB, rows []*model.Track, st *config.Station) []*model.Track {
	limits := Band(st)
	if limits == nil || len(rows) == 0 {
		return rows
	}
	rank, err := Profiles(db)
	if err != nil {
		return rows
	}
	kept := make([]*model.Track, 0, len(rows))
	for _, row := range rows {
		percentile, ok := rank[row.ID]
		if !ok || (float64(limits.Low) <= percentile && percentile <= float64(limits.High)) {
			kept = append(kept, row)
		}
	}
	if len(kept) == 0 {
		return rows
	}
	return kept
}
