package store

import (
	"database/sql"
	"errors"
	"math"
)

// LoudnessRow is one track_loudness row: a compact loudness curve and
// measurement computed once from the audio. Momentary is the encoded 10 Hz
// momentary loudness and Timestamps holds each frame's time in milliseconds when
// ffmpeg reported one; Integrated is LUFS and TruePeak is dBTP. NaN in either
// measurement means the scan could not determine it.
type LoudnessRow struct {
	TrackID    string
	AudioMD5   string
	Version    string
	Duration   float64
	Integrated float64
	TruePeak   float64
	StepMS     int
	Momentary  []byte
	Timestamps []byte
	UpdatedAt  int64
}

// LoudnessState is the version and audio fingerprint of a stored loudness scan.
type LoudnessState struct {
	Version  string
	AudioMD5 string
}

func nullableLoudness(v float64) any {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	return v
}

func loudnessFloat(v sql.NullFloat64) float64 {
	if !v.Valid {
		return math.NaN()
	}
	return v.Float64
}

// InsertLoudness replaces one track_loudness row.
func InsertLoudness(conn *sql.DB, row LoudnessRow) error {
	if row.StepMS <= 0 {
		row.StepMS = 100
	}
	_, err := conn.Exec(
		"INSERT OR REPLACE INTO track_loudness"+
			" (track_id, audio_md5, version, duration, integrated, true_peak,"+
			" step_ms, momentary, timestamps, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?)",
		row.TrackID, row.AudioMD5, row.Version, row.Duration,
		nullableLoudness(row.Integrated), nullableLoudness(row.TruePeak),
		row.StepMS, row.Momentary, row.Timestamps, row.UpdatedAt)
	return err
}

// LoudnessRowByTrack reads one track's loudness scan, or nil when absent.
func LoudnessRowByTrack(conn *sql.DB, trackID string) (*LoudnessRow, error) {
	row := conn.QueryRow(
		"SELECT track_id, audio_md5, version, duration, integrated, true_peak,"+
			" step_ms, momentary, timestamps, updated_at FROM track_loudness WHERE track_id = ?",
		trackID)
	return scanLoudnessRow(row)
}

func scanLoudnessRow(scanner interface{ Scan(...any) error }) (*LoudnessRow, error) {
	var (
		id, md5, version sql.NullString
		duration         sql.NullFloat64
		integrated       sql.NullFloat64
		truePeak         sql.NullFloat64
		stepMS, updated  sql.NullInt64
		momentary, times []byte
	)
	err := scanner.Scan(&id, &md5, &version, &duration, &integrated, &truePeak,
		&stepMS, &momentary, &times, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &LoudnessRow{
		TrackID:    textValue(id),
		AudioMD5:   textValue(md5),
		Version:    textValue(version),
		Duration:   duration.Float64,
		Integrated: loudnessFloat(integrated),
		TruePeak:   loudnessFloat(truePeak),
		StepMS:     intValue(stepMS),
		Momentary:  momentary,
		Timestamps: times,
		UpdatedAt:  updated.Int64,
	}, nil
}

// LoudnessRows returns every stored loudness row for the given version.
func LoudnessRows(conn *sql.DB, version string) (map[string]LoudnessRow, error) {
	found, err := queryRows(conn,
		"SELECT track_id, audio_md5, version, duration, integrated, true_peak,"+
			" step_ms, momentary, timestamps, updated_at FROM track_loudness WHERE version = ?",
		func(rows *sql.Rows) (LoudnessRow, error) {
			row, err := scanLoudnessRow(rows)
			if err != nil {
				return LoudnessRow{}, err
			}
			return *row, nil
		}, version)
	if err != nil {
		return nil, err
	}
	out := map[string]LoudnessRow{}
	for _, row := range found {
		out[row.TrackID] = row
	}
	return out, nil
}

// LoudnessStates returns every track's stored loudness version and audio md5,
// so the backfill can find missing, stale or replaced scans without reading
// the curves.
func LoudnessStates(conn *sql.DB) (map[string]LoudnessState, error) {
	type row struct {
		id    string
		state LoudnessState
	}
	found, err := queryRows(conn, "SELECT track_id, version, audio_md5 FROM track_loudness",
		func(rows *sql.Rows) (row, error) {
			var id, version, md5 sql.NullString
			if err := rows.Scan(&id, &version, &md5); err != nil {
				return row{}, err
			}
			return row{
				id:    textValue(id),
				state: LoudnessState{Version: textValue(version), AudioMD5: textValue(md5)},
			}, nil
		})
	if err != nil {
		return nil, err
	}
	out := map[string]LoudnessState{}
	for _, r := range found {
		out[r.id] = r.state
	}
	return out, nil
}
