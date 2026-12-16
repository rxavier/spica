package picker

import (
	"math"

	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/names"
)

// Shape is a station's counts and the windows derived from them.
type Shape struct {
	Tracks            int `json:"tracks"`
	Artists           int `json:"artists"`
	Albums            int `json:"albums"`
	Years             int `json:"years"`
	Span              int `json:"span"`
	ArtistWindow      int `json:"artist_window"`
	TrackWindow       int `json:"track_window"`
	RepeatWindow      int `json:"repeat_window"`
	HalfLife          int `json:"half_life"`
	TrackRepeatWindow int `json:"track_repeat_window"`
	TrackHalfLife     int `json:"track_half_life"`
	EscapeShort       int `json:"escape_short"`
	EscapeLong        int `json:"escape_long"`
	EscapeRadius      int `json:"escape_radius"`
	EscapeCooldown    int `json:"escape_cooldown"`
}

func clamp(v, low, high int) int {
	if v < low {
		return low
	}
	if v > high {
		return high
	}
	return v
}

func pyRound(x float64) int { return int(math.RoundToEven(x)) }

// ShapeOf derives the windows from the station's eligible rows.
func ShapeOf(rows []*model.Track) Shape {
	tracks := len(rows)
	artistsSet := map[string]bool{}
	albumsSet := map[string]bool{}
	yearSet := map[int]bool{}
	minYear, maxYear := 0, 0
	for _, row := range rows {
		name := row.AlbumArtist
		if name == "" {
			name = row.Artist
		}
		if key := names.NameKey(name); key != "" {
			artistsSet[key] = true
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

	artistWindow := clamp(pyRound(math.Sqrt(float64(maxInt(1, artists)))), 12, 48)
	trackWindow := clamp(pyRound(math.Sqrt(float64(maxInt(1, tracks)))), 48, 80)
	repeatWindow := trackWindow
	halfLife := maxInt(4, pyRound(float64(repeatWindow)/3.3))
	trackRepeatWindow := 2 * trackWindow
	trackHalfLife := maxInt(4, pyRound(float64(trackRepeatWindow)/3.3))
	escapeShort, escapeLong, escapeRadius := 2, 6, 10
	if span > 0 {
		escapeShort = clamp(pyRound(float64(span)/30.0), 1, 2)
		escapeLong = clamp(pyRound(float64(span)/10.0), 3, 6)
		escapeRadius = clamp(pyRound(float64(span)/6.0), 2, 10)
	}
	escapeCooldown := clamp(pyRound(float64(artistWindow)/2.0), 4, 12)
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
		EscapeShort:       escapeShort,
		EscapeLong:        escapeLong,
		EscapeRadius:      escapeRadius,
		EscapeCooldown:    escapeCooldown,
	}
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
