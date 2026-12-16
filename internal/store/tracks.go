package store

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/rxavier/spica/internal/db"
	"github.com/rxavier/spica/internal/model"
)

// trackSelectColumns is the full tracks row in schema order, matching the
// Python default `SELECT *` while keeping the scan order explicit.
const trackSelectColumns = "id,uri,title,artist,album,album_id,track_no,year,genre,duration,fetched_at,mbz_album,mbz_recording,mbz_year,artist_id,album_artist,album_artist_id,album_artist_key,replaygain_gain,replaygain_peak,suffix"

// UntaggedTrack is a playable track with no label.
type UntaggedTrack struct {
	ID       string
	Artist   string
	MbzAlbum string
}

// TrackMissingYear is a playable track waiting for a first-release year.
type TrackMissingYear struct {
	ID           string
	Artist       string
	AlbumArtist  string
	Album        string
	Title        string
	MbzAlbum     string
	MbzRecording string
}

// YearSummary is the year breakdown over the playable library.
type YearSummary struct {
	Total    int
	First    int
	Fallback int
	Unknown  int
}

// PlayableRow is one fetchable track, for the analysis work list.
type PlayableRow struct {
	ID          string
	Artist      string
	AlbumArtist string
	URI         string
	FetchedAt   int64
	Duration    int
	Year        int
	MbzYear     int
	Suffix      string
}

// ArtistLabel is a (record artist, label, track count) aggregate.
type ArtistLabel struct {
	Artist string
	Label  string
	Count  int
}

// AlbumCoverRow is one album's cached Subsonic cover id.
type AlbumCoverRow struct {
	AlbumID string
	CoverID string
}

// IndexEntry is the small projection used to build the in-memory title index.
type IndexEntry struct {
	ID      string
	Title   string
	Artist  string
	AlbumID string
}

// RecordArtistRow is a track id with its record artist.
type RecordArtistRow struct {
	ID     string
	Artist string
}

// ArtistCount is a record artist and their track count.
type ArtistCount struct {
	Artist string
	Count  int
}

// ArtistAlbum is a distinct (record artist, album) pair.
type ArtistAlbum struct {
	Artist string
	Album  string
}

// MissingPopularityTrack is a track with a recording MBID and no ListenBrainz figure.
type MissingPopularityTrack struct {
	ID           string
	Artist       string
	Title        string
	MbzRecording string
}

// TrackPopularity is a playable track's ListenBrainz playcount.
type TrackPopularity struct {
	ID        string
	Artist    string
	Playcount int
}

// ArtistMBID is an artist name paired with a Navidrome artist id.
type ArtistMBID struct {
	Artist   string
	ArtistID string
}

// ArtistAlbumMBID is an artist with a release MBID but no artist MBID.
type ArtistAlbumMBID struct {
	Artist string
	Album  string
}

func scanTrack(scanner interface{ Scan(...any) error }) (*model.Track, error) {
	var (
		id, uri, title, artist, album, albumID sql.NullString
		trackNo, year, duration, fetchedAt     sql.NullInt64
		genre, mbzAlbum, mbzRecording          sql.NullString
		mbzYear                                sql.NullInt64
		artistID, albumArtist, albumArtistID   sql.NullString
		albumArtistKey                         sql.NullString
		replayGainGain, replayGainPeak         sql.NullFloat64
		suffix                                 sql.NullString
	)
	// Old indexes can carry NULLs where the model uses zero values, so scan
	// through Null types and normalise on the way out.
	if err := scanner.Scan(
		&id, &uri, &title, &artist, &album, &albumID,
		&trackNo, &year, &genre, &duration, &fetchedAt,
		&mbzAlbum, &mbzRecording, &mbzYear,
		&artistID, &albumArtist, &albumArtistID, &albumArtistKey,
		&replayGainGain, &replayGainPeak, &suffix,
	); err != nil {
		return nil, err
	}
	return &model.Track{
		ID:             textValue(id),
		URI:            textValue(uri),
		Title:          textValue(title),
		Artist:         textValue(artist),
		Album:          textValue(album),
		AlbumID:        textValue(albumID),
		TrackNo:        intValue(trackNo),
		Year:           intValue(year),
		Genre:          textValue(genre),
		Duration:       intValue(duration),
		FetchedAt:      fetchedAt.Int64,
		MbzAlbum:       textValue(mbzAlbum),
		MbzRecording:   textValue(mbzRecording),
		MbzYear:        intValue(mbzYear),
		ArtistID:       textValue(artistID),
		AlbumArtist:    textValue(albumArtist),
		AlbumArtistID:  textValue(albumArtistID),
		AlbumArtistKey: textValue(albumArtistKey),
		ReplayGainGain: floatPtr(replayGainGain),
		ReplayGainPeak: floatPtr(replayGainPeak),
		Suffix:         textValue(suffix),
	}, nil
}

// TrackByID reads one full track, returning nil when absent.
func TrackByID(conn *sql.DB, trackID string) (*model.Track, error) {
	if trackID == "" {
		return nil, nil
	}
	row := conn.QueryRow("SELECT "+trackSelectColumns+" FROM tracks WHERE id = ?", trackID)
	track, err := scanTrack(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return track, err
}

// TrackDurationByID reads only a track's duration, returning 0 when absent.
func TrackDurationByID(conn *sql.DB, trackID string) (int, error) {
	if trackID == "" {
		return 0, nil
	}
	var duration sql.NullInt64
	err := conn.QueryRow("SELECT duration FROM tracks WHERE id = ?", trackID).Scan(&duration)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return intValue(duration), nil
}

// TracksByIDs reads full tracks for the given ids.
func TracksByIDs(conn *sql.DB, ids []string) ([]model.Track, error) {
	filtered := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" {
			filtered = append(filtered, id)
		}
	}
	if len(filtered) == 0 {
		return []model.Track{}, nil
	}
	where, args := db.WhereIn("id", filtered)
	rows, err := conn.Query("SELECT "+trackSelectColumns+" FROM tracks WHERE "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]model.Track, 0)
	for rows.Next() {
		track, err := scanTrack(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *track)
	}
	return out, rows.Err()
}

// SetMBZYears writes one first-release year to every track that does not have one
// yet, returning the number of rows written.
func SetMBZYears(conn *sql.DB, trackIDs []string, year int) (int, error) {
	written := 0
	for start := 0; start < len(trackIDs); start += 500 {
		end := start + 500
		if end > len(trackIDs) {
			end = len(trackIDs)
		}
		batch := make([]string, 0, end-start)
		for _, id := range trackIDs[start:end] {
			if id != "" {
				batch = append(batch, id)
			}
		}
		if len(batch) == 0 {
			continue
		}
		where, args := db.WhereIn("id", batch)
		err := withTx(conn, func(tx *sql.Tx) error {
			res, err := tx.Exec(
				"UPDATE tracks SET mbz_year = ? WHERE "+where+
					" AND (mbz_year IS NULL OR mbz_year = 0)",
				append([]any{year}, args...)...)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			written += int(n)
			return nil
		})
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

// TracksMissingYear returns playable tracks with no first-release year yet,
// newest first.
func TracksMissingYear(conn *sql.DB) ([]TrackMissingYear, error) {
	rows, err := conn.Query(
		"SELECT id, artist, album_artist, album, title, mbz_album, mbz_recording" +
			" FROM tracks WHERE " + db.Playable + " AND (mbz_year IS NULL OR mbz_year = 0)" +
			" ORDER BY fetched_at DESC, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]TrackMissingYear, 0)
	for rows.Next() {
		var (
			id, artist, albumArtist, album, title, mbzAlbum, mbzRecording sql.NullString
		)
		if err := rows.Scan(&id, &artist, &albumArtist, &album, &title, &mbzAlbum, &mbzRecording); err != nil {
			return nil, err
		}
		out = append(out, TrackMissingYear{
			ID:           textValue(id),
			Artist:       textValue(artist),
			AlbumArtist:  textValue(albumArtist),
			Album:        textValue(album),
			Title:        textValue(title),
			MbzAlbum:     textValue(mbzAlbum),
			MbzRecording: textValue(mbzRecording),
		})
	}
	return out, rows.Err()
}

// YearsByIDs returns the year the model will see: first release when known, album
// year otherwise.
func YearsByIDs(conn *sql.DB, trackIDs []string) (map[string]int, error) {
	out := map[string]int{}
	ids := make([]string, 0, len(trackIDs))
	for _, id := range trackIDs {
		if id != "" {
			ids = append(ids, id)
		}
	}
	for start := 0; start < len(ids); start += 500 {
		end := start + 500
		if end > len(ids) {
			end = len(ids)
		}
		where, args := db.WhereIn("id", ids[start:end])
		rows, err := conn.Query(
			"SELECT id, mbz_year, year FROM tracks WHERE "+where, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var (
				id            sql.NullString
				mbzYear, year sql.NullInt64
			)
			if err := rows.Scan(&id, &mbzYear, &year); err != nil {
				rows.Close()
				return nil, err
			}
			y := intValue(mbzYear)
			if y == 0 {
				y = intValue(year)
			}
			out[textValue(id)] = y
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// YearCounts returns first-release, album-only and unknown years over the
// playable library.
func YearCounts(conn *sql.DB) (YearSummary, error) {
	var total, first, fallback, unknown sql.NullInt64
	err := conn.QueryRow(
		"SELECT COUNT(*) AS total,"+
			" SUM(CASE WHEN mbz_year > 0 THEN 1 ELSE 0 END) AS first,"+
			" SUM(CASE WHEN IFNULL(mbz_year, 0) = 0 AND IFNULL(year, 0) > 0"+
			"          THEN 1 ELSE 0 END) AS fallback,"+
			" SUM(CASE WHEN IFNULL(mbz_year, 0) = 0 AND IFNULL(year, 0) = 0"+
			"          THEN 1 ELSE 0 END) AS unknown"+
			" FROM tracks WHERE "+db.Playable,
	).Scan(&total, &first, &fallback, &unknown)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return YearSummary{}, err
	}
	return YearSummary{
		Total:    intValue(total),
		First:    intValue(first),
		Fallback: intValue(fallback),
		Unknown:  intValue(unknown),
	}, nil
}

// PlayableIDs returns the ids of tracks a station can actually fetch.
func PlayableIDs(conn *sql.DB) (map[string]struct{}, error) {
	rows, err := conn.Query("SELECT id FROM tracks WHERE " + db.Playable)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]struct{}{}
	for rows.Next() {
		var id sql.NullString
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[textValue(id)] = struct{}{}
	}
	return out, rows.Err()
}

// PlayableRows returns every fetchable track, newest first.
func PlayableRows(conn *sql.DB) ([]PlayableRow, error) {
	rows, err := conn.Query(
		"SELECT id, artist, album_artist, uri, fetched_at, duration, year, mbz_year," +
			" suffix FROM tracks WHERE " + db.Playable + " ORDER BY fetched_at DESC, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PlayableRow, 0)
	for rows.Next() {
		var (
			id, artist, albumArtist, uri, suffix sql.NullString
			fetchedAt                            sql.NullInt64
			duration, year, mbzYear              sql.NullInt64
		)
		if err := rows.Scan(
			&id, &artist, &albumArtist, &uri, &fetchedAt, &duration, &year,
			&mbzYear, &suffix,
		); err != nil {
			return nil, err
		}
		out = append(out, PlayableRow{
			ID:          textValue(id),
			Artist:      textValue(artist),
			AlbumArtist: textValue(albumArtist),
			URI:         textValue(uri),
			FetchedAt:   fetchedAt.Int64,
			Duration:    intValue(duration),
			Year:        intValue(year),
			MbzYear:     intValue(mbzYear),
			Suffix:      textValue(suffix),
		})
	}
	return out, rows.Err()
}

// LibrarySize counts all tracks, or only playable ones.
func LibrarySize(conn *sql.DB, playable bool) (int, error) {
	where := ""
	if playable {
		where = " WHERE " + db.Playable
	}
	var count int
	if err := conn.QueryRow("SELECT count(*) FROM tracks" + where).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

// UntaggedTracks returns playable tracks with no label.
func UntaggedTracks(conn *sql.DB) ([]UntaggedTrack, error) {
	artist := db.ArtistExpr("t")
	rows, err := conn.Query(
		fmt.Sprintf(`SELECT t.id, %s AS artist, t.mbz_album
            FROM tracks t
            WHERE t.%s
              AND NOT EXISTS (SELECT 1 FROM track_genres g WHERE g.track_id = t.id)
            ORDER BY t.mbz_album = '', t.album, t.track_no, t.id`, artist, db.Playable))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]UntaggedTrack, 0)
	for rows.Next() {
		var id, artistName, mbzAlbum sql.NullString
		if err := rows.Scan(&id, &artistName, &mbzAlbum); err != nil {
			return nil, err
		}
		out = append(out, UntaggedTrack{
			ID:       textValue(id),
			Artist:   textValue(artistName),
			MbzAlbum: textValue(mbzAlbum),
		})
	}
	return out, rows.Err()
}

// ArtistLabels returns (record artist, label, track count) over the tagged library.
func ArtistLabels(conn *sql.DB) ([]ArtistLabel, error) {
	artist := db.ArtistExpr("t")
	rows, err := conn.Query(
		fmt.Sprintf(`SELECT %s AS artist, g.label AS label, COUNT(*) AS c
            FROM tracks t JOIN track_genres g ON g.track_id = t.id
            WHERE t.%s
            GROUP BY artist, g.label`, artist, db.Playable))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ArtistLabel, 0)
	for rows.Next() {
		var artistName, label sql.NullString
		var count int
		if err := rows.Scan(&artistName, &label, &count); err != nil {
			return nil, err
		}
		out = append(out, ArtistLabel{
			Artist: textValue(artistName),
			Label:  textValue(label),
			Count:  count,
		})
	}
	return out, rows.Err()
}

// UntaggedCount counts tracks with no label, playable or not.
func UntaggedCount(conn *sql.DB) (int, error) {
	var count int
	err := conn.QueryRow(
		"SELECT COUNT(*) c FROM tracks t WHERE NOT EXISTS" +
			" (SELECT 1 FROM track_genres g WHERE g.track_id = t.id)").Scan(&count)
	return count, err
}

// AlbumName returns the album title for an album id, or "" when unknown.
func AlbumName(conn *sql.DB, albumID string) (string, error) {
	if albumID == "" {
		return "", nil
	}
	var album sql.NullString
	err := conn.QueryRow("SELECT album FROM tracks WHERE album_id = ? LIMIT 1", albumID).Scan(&album)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return textValue(album), nil
}

// AlbumCovers returns cover ids for many albums, batched to keep IN bounded.
func AlbumCovers(conn *sql.DB, albumIDs []string) ([]AlbumCoverRow, error) {
	ids := make([]string, 0, len(albumIDs))
	for _, id := range albumIDs {
		if id != "" {
			ids = append(ids, id)
		}
	}
	out := make([]AlbumCoverRow, 0)
	for start := 0; start < len(ids); start += 400 {
		end := start + 400
		if end > len(ids) {
			end = len(ids)
		}
		where, args := db.WhereIn("album_id", ids[start:end])
		rows, err := conn.Query("SELECT album_id, cover_id FROM album_art WHERE "+where, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var albumID, coverID sql.NullString
			if err := rows.Scan(&albumID, &coverID); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, AlbumCoverRow{
				AlbumID: textValue(albumID),
				CoverID: textValue(coverID),
			})
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// AlbumCover returns one album's cached cover id, or nil when absent.
func AlbumCover(conn *sql.DB, albumID string) (*string, error) {
	if albumID == "" {
		return nil, nil
	}
	var cover string
	err := conn.QueryRow("SELECT cover_id FROM album_art WHERE album_id = ?", albumID).Scan(&cover)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &cover, nil
}

// AllForIndex returns the columns needed to build the in-memory title index.
func AllForIndex(conn *sql.DB) ([]IndexEntry, error) {
	rows, err := conn.Query("SELECT id, title, artist, album_id FROM tracks")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]IndexEntry, 0)
	for rows.Next() {
		var id, title, artist, albumID sql.NullString
		if err := rows.Scan(&id, &title, &artist, &albumID); err != nil {
			return nil, err
		}
		out = append(out, IndexEntry{
			ID:      textValue(id),
			Title:   textValue(title),
			Artist:  textValue(artist),
			AlbumID: textValue(albumID),
		})
	}
	return out, rows.Err()
}

// PlayableTracks returns every fetchable track as a full model.Track.
func PlayableTracks(conn *sql.DB) ([]model.Track, error) {
	rows, err := conn.Query("SELECT " + trackSelectColumns + " FROM tracks WHERE " + db.Playable)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]model.Track, 0)
	for rows.Next() {
		track, err := scanTrack(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *track)
	}
	return out, rows.Err()
}

// RecordArtists returns every track's id and record artist.
func RecordArtists(conn *sql.DB) ([]RecordArtistRow, error) {
	artist := db.ArtistExpr("")
	rows, err := conn.Query(fmt.Sprintf("SELECT id, %s AS artist FROM tracks", artist))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]RecordArtistRow, 0)
	for rows.Next() {
		var id, artistName sql.NullString
		if err := rows.Scan(&id, &artistName); err != nil {
			return nil, err
		}
		out = append(out, RecordArtistRow{ID: textValue(id), Artist: textValue(artistName)})
	}
	return out, rows.Err()
}

// RecordArtistCounts returns artists with at least one track, most tracks first.
func RecordArtistCounts(conn *sql.DB) ([]ArtistCount, error) {
	artist := db.ArtistExpr("")
	rows, err := conn.Query(fmt.Sprintf(
		"SELECT %s AS artist, COUNT(*) c FROM tracks"+
			" WHERE %s != '' GROUP BY artist ORDER BY c DESC, artist", artist, artist))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ArtistCount, 0)
	for rows.Next() {
		var artistName sql.NullString
		var count int
		if err := rows.Scan(&artistName, &count); err != nil {
			return nil, err
		}
		out = append(out, ArtistCount{Artist: textValue(artistName), Count: count})
	}
	return out, rows.Err()
}

// RecordArtistAlbums returns distinct (record artist, non-empty album) pairs.
func RecordArtistAlbums(conn *sql.DB) ([]ArtistAlbum, error) {
	artist := db.ArtistExpr("")
	rows, err := conn.Query(fmt.Sprintf(
		"SELECT DISTINCT %s AS artist, album FROM tracks WHERE album != ''", artist))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ArtistAlbum, 0)
	for rows.Next() {
		var artistName, album sql.NullString
		if err := rows.Scan(&artistName, &album); err != nil {
			return nil, err
		}
		out = append(out, ArtistAlbum{Artist: textValue(artistName), Album: textValue(album)})
	}
	return out, rows.Err()
}

// TracksMissingPopularity returns tracks with a recording MBID and no ListenBrainz row.
func TracksMissingPopularity(conn *sql.DB) ([]MissingPopularityTrack, error) {
	artist := db.ArtistExpr("t")
	rows, err := conn.Query(fmt.Sprintf(`SELECT t.id, %s AS artist, t.title, t.mbz_recording
            FROM tracks t
            WHERE t.mbz_recording != ''
              AND NOT EXISTS (SELECT 1 FROM track_popularity p
                              WHERE p.track_id = t.id AND p.source = 'listenbrainz')`, artist))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]MissingPopularityTrack, 0)
	for rows.Next() {
		var id, artistName, title, mbzRecording sql.NullString
		if err := rows.Scan(&id, &artistName, &title, &mbzRecording); err != nil {
			return nil, err
		}
		out = append(out, MissingPopularityTrack{
			ID:           textValue(id),
			Artist:       textValue(artistName),
			Title:        textValue(title),
			MbzRecording: textValue(mbzRecording),
		})
	}
	return out, rows.Err()
}

// ListenBrainzPopularity returns every playable track with a ListenBrainz figure.
func ListenBrainzPopularity(conn *sql.DB) ([]TrackPopularity, error) {
	artist := db.ArtistExpr("t")
	rows, err := conn.Query(fmt.Sprintf(`SELECT t.id, %s AS artist, p.playcount
            FROM tracks t JOIN track_popularity p ON p.track_id = t.id
            WHERE t.%s AND p.source = 'listenbrainz'`, artist, db.Playable))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]TrackPopularity, 0)
	for rows.Next() {
		var id, artistName sql.NullString
		var playcount sql.NullInt64
		if err := rows.Scan(&id, &artistName, &playcount); err != nil {
			return nil, err
		}
		out = append(out, TrackPopularity{
			ID:        textValue(id),
			Artist:    textValue(artistName),
			Playcount: intValue(playcount),
		})
	}
	return out, rows.Err()
}

// ArtistsMissingMBID returns record artists not in artist_mbids for which an
// artist id is known.
func ArtistsMissingMBID(conn *sql.DB) ([]ArtistMBID, error) {
	artist := db.ArtistExpr("t")
	rows, err := conn.Query(fmt.Sprintf(`SELECT %s AS artist,
                   MIN(COALESCE(NULLIF(t.album_artist_id, ''), t.artist_id)) AS artist_id
            FROM tracks t
            LEFT JOIN artist_mbids a ON a.name = %s
            WHERE a.name IS NULL
              AND %s != ''
              AND COALESCE(NULLIF(t.album_artist_id, ''), t.artist_id) != ''
            GROUP BY artist`, artist, artist, artist))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ArtistMBID, 0)
	for rows.Next() {
		var artistName, artistID sql.NullString
		if err := rows.Scan(&artistName, &artistID); err != nil {
			return nil, err
		}
		out = append(out, ArtistMBID{
			Artist:   textValue(artistName),
			ArtistID: textValue(artistID),
		})
	}
	return out, rows.Err()
}

// ArtistsMissingMBIDWithAlbum returns record artists not in artist_mbids with a
// release MBID.
func ArtistsMissingMBIDWithAlbum(conn *sql.DB) ([]ArtistAlbumMBID, error) {
	artist := db.ArtistExpr("t")
	rows, err := conn.Query(fmt.Sprintf(`SELECT %s AS artist, MAX(t.mbz_album) AS album
            FROM tracks t
            LEFT JOIN artist_mbids a ON a.name = %s
            WHERE a.name IS NULL
              AND %s != ''
              AND t.mbz_album != ''
            GROUP BY artist`, artist, artist, artist))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ArtistAlbumMBID, 0)
	for rows.Next() {
		var artistName, album sql.NullString
		if err := rows.Scan(&artistName, &album); err != nil {
			return nil, err
		}
		out = append(out, ArtistAlbumMBID{
			Artist: textValue(artistName),
			Album:  textValue(album),
		})
	}
	return out, rows.Err()
}
