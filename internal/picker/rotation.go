package picker

import (
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/model"
)

// RotationTrack returns the first track in the station's ordered pool that
// survives the rotation guard ladder. The ladder matches the picker's: track
// window + artist window + album adjacency, relaxing windows only when nothing
// would remain. Picker picks and rotation airings are tracked separately, but
// the current track and queued tracks block both.
func RotationTrack(src GuardSources, station *config.Station, shape Shape, ordered []*model.Track, recent Recent) (*model.Track, error) {
	if len(ordered) == 0 {
		return nil, nil
	}
	for _, rung := range ladder(shape) {
		tp, ap := rung.trackPicks, rung.artistPicks
		blocked, err := RotationGuardsFor(src, station, &tp, &ap, rung.albums, recent)
		if err != nil {
			return nil, err
		}
		for _, row := range ordered {
			if row != nil && blocked.Allows(row) {
				return row, nil
			}
		}
	}
	// Match the picker's last-resort behaviour: if even the most relaxed rung
	// leaves nothing, keep the rotation moving from the head of the pool.
	return ordered[0], nil
}

// SelectRotation loads the rotation guard history and picks from ordered.
func (l *Library) SelectRotation(station *config.Station, ordered []*model.Track) (*model.Track, error) {
	if len(ordered) == 0 {
		return nil, nil
	}
	shape, err := l.ShapeOf(station)
	if err != nil {
		return nil, err
	}
	need := shape.TrackWindow
	if shape.ArtistWindow > need {
		need = shape.ArtistWindow
	}
	recent := l.ReadRecentRotation(station, need)
	return RotationTrack(l, station, shape, ordered, recent)
}
