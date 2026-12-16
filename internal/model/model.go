// Package model holds the small shared data types.
package model

import "fmt"

// Track is one indexed library track (the full tracks row).
type Track struct {
	ID             string   `json:"id"`
	URI            string   `json:"uri"`
	Title          string   `json:"title"`
	Artist         string   `json:"artist"`
	Album          string   `json:"album"`
	AlbumID        string   `json:"album_id"`
	TrackNo        int      `json:"track_no"`
	Year           int      `json:"year"`
	Genre          string   `json:"genre"`
	Duration       int      `json:"duration"`
	FetchedAt      int64    `json:"fetched_at"`
	MbzAlbum       string   `json:"mbz_album"`
	MbzRecording   string   `json:"mbz_recording"`
	MbzYear        int      `json:"mbz_year"`
	ArtistID       string   `json:"artist_id"`
	AlbumArtist    string   `json:"album_artist"`
	AlbumArtistID  string   `json:"album_artist_id"`
	AlbumArtistKey string   `json:"album_artist_key"`
	ReplayGainGain *float64 `json:"replaygain_gain"`
	ReplayGainPeak *float64 `json:"replaygain_peak"`
	Suffix         string   `json:"suffix"`
}

// RecordArtist is the album artist when set, else the track artist.
func (t *Track) RecordArtist() string {
	if t.AlbumArtist != "" {
		return t.AlbumArtist
	}
	return t.Artist
}

// AsLine formats the track for display in history and logs.
func (t *Track) AsLine() string {
	year := "?"
	if t.Year != 0 {
		year = fmt.Sprintf("%d", t.Year)
	}
	return fmt.Sprintf("%s — %s (%s)", t.Title, t.Artist, year)
}

// EffectiveYear is the first release when known, album year otherwise.
func (t *Track) EffectiveYear() int {
	if t.MbzYear != 0 {
		return t.MbzYear
	}
	return t.Year
}

// HistoryEntry is one ledger record.
type HistoryEntry struct {
	T             string             `json:"t"`
	ID            string             `json:"id"`
	Title         string             `json:"title"`
	Artist        string             `json:"artist"`
	Source        string             `json:"source,omitempty"`
	Why           string             `json:"why,omitempty"`
	Reason        string             `json:"reason,omitempty"`
	Presence      string             `json:"presence,omitempty"`
	Strategy      string             `json:"strategy,omitempty"`
	Coverage      *float64           `json:"coverage,omitempty"`
	Score         *float64           `json:"score,omitempty"`
	Post          *float64           `json:"post,omitempty"`
	Ceiling       *float64           `json:"ceiling,omitempty"`
	Year          *int               `json:"year,omitempty"`
	PenaltyDetail map[string]float64 `json:"penalty_detail,omitempty"`
	YearEscape    bool               `json:"year_escape,omitempty"`
	ArtistRank    *int               `json:"artist_rank,omitempty"`
	Candidates    *int               `json:"candidates,omitempty"`
	Penalties     []string           `json:"penalties,omitempty"`
	Top           []map[string]any   `json:"top,omitempty"`
}
