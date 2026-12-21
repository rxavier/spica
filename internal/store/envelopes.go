package store

import (
	"database/sql"
	"errors"
)

// EnvelopeRow is one track_envelopes row: a compact loudness envelope computed
// once from the audio. Momentary is the encoded 10 Hz loudness curve; the cues
// package owns its encoding.
type EnvelopeRow struct {
	TrackID    string
	AudioMD5   string
	Version    string
	Duration   float64
	Integrated float64
	TruePeak   float64
	StepMS     int
	Momentary  []byte
	UpdatedAt  int64
}

// InsertEnvelope replaces one track_envelopes row.
func InsertEnvelope(conn *sql.DB, row EnvelopeRow) error {
	if row.StepMS <= 0 {
		row.StepMS = 100
	}
	_, err := conn.Exec(
		"INSERT OR REPLACE INTO track_envelopes"+
			" (track_id, audio_md5, version, duration, integrated, true_peak,"+
			" step_ms, momentary, updated_at) VALUES (?,?,?,?,?,?,?,?,?)",
		row.TrackID, row.AudioMD5, row.Version, row.Duration, row.Integrated,
		row.TruePeak, row.StepMS, row.Momentary, row.UpdatedAt)
	return err
}

// EnvelopeRowByTrack reads one track's envelope, or nil when absent.
func EnvelopeRowByTrack(conn *sql.DB, trackID string) (*EnvelopeRow, error) {
	row := conn.QueryRow(
		"SELECT track_id, audio_md5, version, duration, integrated, true_peak,"+
			" step_ms, momentary, updated_at FROM track_envelopes WHERE track_id = ?",
		trackID)
	var (
		id, md5, version sql.NullString
		duration         sql.NullFloat64
		integrated       sql.NullFloat64
		truePeak         sql.NullFloat64
		stepMS, updated  sql.NullInt64
		momentary        []byte
	)
	err := row.Scan(&id, &md5, &version, &duration, &integrated, &truePeak, &stepMS,
		&momentary, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &EnvelopeRow{
		TrackID:    textValue(id),
		AudioMD5:   textValue(md5),
		Version:    textValue(version),
		Duration:   duration.Float64,
		Integrated: integrated.Float64,
		TruePeak:   truePeak.Float64,
		StepMS:     intValue(stepMS),
		Momentary:  momentary,
		UpdatedAt:  updated.Int64,
	}, nil
}

// EnvelopeMeasurement is the loudness measurement stored with an envelope:
// integrated loudness (LUFS) and true peak (dBTP).
type EnvelopeMeasurement struct {
	Integrated float64
	TruePeak   float64
}

// EnvelopeMeasurements returns the loudness measurements for every track whose
// stored envelope has the requested version.
func EnvelopeMeasurements(conn *sql.DB, version string) (map[string]EnvelopeMeasurement, error) {
	rows, err := conn.Query(
		"SELECT track_id, integrated, true_peak FROM track_envelopes WHERE version = ?", version)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]EnvelopeMeasurement{}
	for rows.Next() {
		var id sql.NullString
		var integrated, peak sql.NullFloat64
		if err := rows.Scan(&id, &integrated, &peak); err != nil {
			return nil, err
		}
		out[textValue(id)] = EnvelopeMeasurement{
			Integrated: integrated.Float64,
			TruePeak:   peak.Float64,
		}
	}
	return out, rows.Err()
}

// EnvelopeVersions returns every track's stored envelope version, so the
// backfill can find missing or stale envelopes without reading the blobs.
func EnvelopeVersions(conn *sql.DB) (map[string]string, error) {
	rows, err := conn.Query("SELECT track_id, version FROM track_envelopes")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, version sql.NullString
		if err := rows.Scan(&id, &version); err != nil {
			return nil, err
		}
		out[textValue(id)] = textValue(version)
	}
	return out, rows.Err()
}
