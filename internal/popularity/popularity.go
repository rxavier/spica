// Package popularity scores a track against its artist's ListenBrainz
// denominator.
//
// A track's score is its ListenBrainz play count as a percentage of the
// artist's denominator: the artist's most played recording when a token was
// configured, otherwise the artist's total ListenBrainz listens. Either way a
// deep cut on a greatest-hits album no longer ranks low just because it is one
// of the few tracks owned from that artist. Artists without a stored
// denominator fall back to a percentile among their owned tracks, where some
// artists are not worth ranking: fewer than five figures, a ceiling below a
// hundred plays, or half the tracks at zero. Those are left out of the
// profiles.
package popularity

import (
	"database/sql"
	"sort"

	"github.com/rxavier/spica/internal/settings"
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

// relativeToDenominator returns track id -> play count as a percentage of the
// artist's denominator, clamped at 100.
func relativeToDenominator(items []Item, denominator int) map[string]float64 {
	out := make(map[string]float64, len(items))
	if denominator <= 0 {
		return out
	}
	for _, item := range items {
		score := 100.0 * float64(item.Playcount) / float64(denominator)
		if score > 100 {
			score = 100
		}
		out[item.ID] = score
	}
	return out
}

// Profiles returns track id -> popularity score. An artist with a ListenBrainz
// denominator scores each owned track against it; the rest fall back to an
// owned-track percentile, only for artists worth ranking.
func Profiles(db *sql.DB) (map[string]float64, error) {
	rows, err := store.ListenBrainzPopularity(db)
	if err != nil {
		return nil, err
	}
	token, err := settings.ListenBrainzToken()
	if err != nil {
		return nil, err
	}
	denominator := store.ArtistDenominatorTotal
	if token != "" {
		denominator = store.ArtistDenominatorPeak
	}
	denominators, err := store.ArtistPopularity(db, denominator)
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
	for artist, items := range byArtist {
		if denom := denominators[artist]; denom.Playcount > 0 {
			for id, score := range relativeToDenominator(items, denom.Playcount) {
				out[id] = score
			}
			continue
		}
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
