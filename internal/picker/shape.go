package picker

import (
	"math"

	"github.com/rxavier/spica/internal/model"
)

// Shape is a station's counts and the windows derived from them.
type Shape struct {
	Tracks            int            `json:"tracks"`
	Artists           int            `json:"artists"`
	Albums            int            `json:"albums"`
	Years             int            `json:"years"`
	Span              int            `json:"span"`
	ArtistWindow      int            `json:"artist_window"`
	TrackWindow       int            `json:"track_window"`
	RepeatWindow      int            `json:"repeat_window"`
	HalfLife          int            `json:"half_life"`
	TrackRepeatWindow int            `json:"track_repeat_window"`
	TrackHalfLife     int            `json:"track_half_life"`
	ArtistCounts      map[string]int `json:"-"`
}

func clamp(v, low, high int) int {
	return min(max(v, low), high)
}

func pyRound(x float64) int { return int(math.RoundToEven(x)) }

// ShapeOf derives the windows from the station's eligible rows.
func ShapeOf(rows []*model.Track) Shape {
	tracks := len(rows)
	artistsSet := map[string]bool{}
	artistCounts := map[string]int{}
	albumsSet := map[string]bool{}
	yearSet := map[int]bool{}
	minYear, maxYear := 0, 0
	for _, row := range rows {
		if key := EffectiveArtist(row); key != "" {
			artistsSet[key] = true
			artistCounts[key]++
		}
		if row.AlbumID != "" {
			albumsSet[row.AlbumID] = true
		}
		if year := EffectiveYear(row); year > 0 {
			yearSet[year] = true
			if minYear == 0 || year < minYear {
				minYear = year
			}
			if year > maxYear {
				maxYear = year
			}
		}
	}
	span := 0
	if len(yearSet) > 0 {
		span = maxYear - minYear
	}
	artists := len(artistsSet)

	artistWindow := clamp(pyRound(math.Sqrt(float64(max(1, artists)))), 12, 48)
	trackWindow := clamp(pyRound(math.Sqrt(float64(max(1, tracks)))), 48, 80)
	repeatWindow := trackWindow
	halfLife := max(4, pyRound(float64(repeatWindow)/3.3))
	trackRepeatWindow := 2 * trackWindow
	trackHalfLife := max(4, pyRound(float64(trackRepeatWindow)/3.3))
	return Shape{
		Tracks:            tracks,
		Artists:           artists,
		Albums:            len(albumsSet),
		Years:             len(yearSet),
		Span:              span,
		ArtistWindow:      artistWindow,
		TrackWindow:       trackWindow,
		RepeatWindow:      repeatWindow,
		HalfLife:          halfLife,
		TrackRepeatWindow: trackRepeatWindow,
		TrackHalfLife:     trackHalfLife,
		ArtistCounts:      artistCounts,
	}
}

// ArtistWeight is the artist's catalog share relative to an equal share: 1 is
// average, 2 means twice the average share of eligible station tracks.
func (s Shape) ArtistWeight(key string) float64 {
	if key == "" || s.Tracks <= 0 || s.Artists <= 0 {
		return 1
	}
	count := s.ArtistCounts[key]
	if count <= 0 {
		return 1
	}
	return float64(count) * float64(s.Artists) / float64(s.Tracks)
}

// ArtistSeatCount is the number of top-k seats a catalog-weighted artist gets.
// Below-average artists keep the single floor seat.
func (s Shape) ArtistSeatCount(key string) int {
	w := s.ArtistWeight(key)
	if w <= 1 {
		return 1
	}
	return pyRound(w)
}

// ArtistCooldown scales an artist guard window by sqrt(catalog share), never
// making a guard stricter than base.
func (s Shape) ArtistCooldown(key string, base int) int {
	if base <= 0 {
		return 0
	}
	w := s.ArtistWeight(key)
	if w <= 1 {
		return base
	}
	win := pyRound(float64(base) / math.Sqrt(w))
	if win < 1 {
		win = 1
	}
	return win
}
