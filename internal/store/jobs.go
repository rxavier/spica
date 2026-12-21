package store

import (
	"database/sql"
	"errors"

	"github.com/rxavier/spica/internal/db"
)

// Job is one jobs row.
type Job struct {
	ID         int64  `json:"id"`
	Kind       string `json:"kind"`
	Status     string `json:"status"`
	Total      int    `json:"total"`
	Done       int    `json:"done"`
	Message    string `json:"message"`
	Result     string `json:"result"`
	CreatedAt  int64  `json:"created_at"`
	StartedAt  *int64 `json:"started_at"`
	FinishedAt *int64 `json:"finished_at"`
}

// CoverageCount are the raw counts behind the library page's coverage bars.
type CoverageCount struct {
	Total           int `json:"total"`
	GenreKnown      int `json:"genre_known"`
	PopularityKnown int `json:"popularity_known"`
}

// EnsureJobSchema creates the jobs table and its status index if absent.
func EnsureJobSchema(conn *sql.DB) error {
	return withTx(conn, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS jobs (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    kind       TEXT NOT NULL,
    status     TEXT NOT NULL DEFAULT 'queued',
    total      INTEGER NOT NULL DEFAULT 0,
    done       INTEGER NOT NULL DEFAULT 0,
    message    TEXT NOT NULL DEFAULT '',
    result     TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    started_at INTEGER,
    finished_at INTEGER
)`); err != nil {
			return err
		}
		if _, err := tx.Exec("CREATE INDEX IF NOT EXISTS jobs_status ON jobs(status)"); err != nil {
			return err
		}
		// Older builds could race jobs.Create and leave more than one pending
		// row of a kind. Keep the oldest so the unique guard can be installed.
		var indexed int
		if err := tx.QueryRow(
			"SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'jobs_one_pending_kind'",
		).Scan(&indexed); err != nil {
			return err
		}
		if indexed == 0 {
			if _, err := tx.Exec(`DELETE FROM jobs
				WHERE status IN ('queued','running')
				  AND id NOT IN (
				    SELECT MIN(id) FROM jobs
				    WHERE status IN ('queued','running')
				    GROUP BY kind
				  )`); err != nil {
				return err
			}
		}
		_, err := tx.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS jobs_one_pending_kind
			ON jobs(kind) WHERE status IN ('queued','running')`)
		return err
	})
}

func int64Ptr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	out := v.Int64
	return &out
}

func scanJob(scanner interface{ Scan(...any) error }) (*Job, error) {
	var (
		id, createdAt                 sql.NullInt64
		kind, status, message, result sql.NullString
		total, done                   sql.NullInt64
		startedAt, finishedAt         sql.NullInt64
	)
	if err := scanner.Scan(
		&id, &kind, &status, &total, &done, &message, &result,
		&createdAt, &startedAt, &finishedAt,
	); err != nil {
		return nil, err
	}
	return &Job{
		ID:         id.Int64,
		Kind:       textValue(kind),
		Status:     textValue(status),
		Total:      intValue(total),
		Done:       intValue(done),
		Message:    textValue(message),
		Result:     textValue(result),
		CreatedAt:  createdAt.Int64,
		StartedAt:  int64Ptr(startedAt),
		FinishedAt: int64Ptr(finishedAt),
	}, nil
}

// PendingJob returns the id of an existing queued or running job of this kind.
func PendingJob(conn *sql.DB, kind string) (*int64, error) {
	var id int64
	err := conn.QueryRow(
		"SELECT id FROM jobs WHERE kind = ? AND status IN ('queued','running') LIMIT 1",
		kind).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// InsertJob queues a job and returns its id.
func InsertJob(conn *sql.DB, kind string, createdAt int64) (int64, error) {
	res, err := conn.Exec(
		"INSERT INTO jobs (kind, status, created_at) VALUES (?, 'queued', ?)",
		kind, createdAt)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// CreateJob queues a job unless one of the same kind is already queued or
// running, returning the id of the pending or newly inserted job. The partial
// unique index makes the check and insert one statement, safe across processes.
func CreateJob(conn *sql.DB, kind string, createdAt int64) (int64, error) {
	for {
		res, err := conn.Exec(
			"INSERT OR IGNORE INTO jobs (kind, status, created_at) VALUES (?, 'queued', ?)",
			kind, createdAt)
		if err != nil {
			return 0, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		if n > 0 {
			return res.LastInsertId()
		}
		pending, err := PendingJob(conn, kind)
		if err != nil {
			return 0, err
		}
		if pending != nil {
			return *pending, nil
		}
		// The conflicting job finished between the insert and lookup; retry.
	}
}

// ClaimJob atomically takes the oldest queued job, returning nil when none.
func ClaimJob(conn *sql.DB, startedAt int64) (*Job, error) {
	row := conn.QueryRow(
		`UPDATE jobs SET status = 'running', started_at = ?
           WHERE id = (SELECT id FROM jobs WHERE status = 'queued' ORDER BY id LIMIT 1)
             AND status = 'queued'
           RETURNING *`,
		startedAt)
	job, err := scanJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return job, err
}

// ProgressJob updates a running job's done/total counters.
func ProgressJob(conn *sql.DB, jobID int64, done, total int) error {
	_, err := conn.Exec(
		"UPDATE jobs SET done = ?, total = ? WHERE id = ?", done, total, jobID)
	return err
}

// FinishJob marks a job done with its result payload.
func FinishJob(conn *sql.DB, jobID, finishedAt int64, result string) error {
	_, err := conn.Exec(
		"UPDATE jobs SET status = 'done', finished_at = ?, message = '', result = ?"+
			" WHERE id = ?",
		finishedAt, result, jobID)
	return err
}

// FailJob marks a job failed with a message.
func FailJob(conn *sql.DB, jobID, finishedAt int64, message string) error {
	_, err := conn.Exec(
		"UPDATE jobs SET status = 'failed', finished_at = ?, message = ? WHERE id = ?",
		finishedAt, message, jobID)
	return err
}

// LastJob returns the most recent job of a kind, whatever its status.
func LastJob(conn *sql.DB, kind string) (*Job, error) {
	row := conn.QueryRow("SELECT * FROM jobs WHERE kind = ? ORDER BY id DESC LIMIT 1", kind)
	job, err := scanJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return job, err
}

// GetJob returns one job by id, or nil when absent.
func GetJob(conn *sql.DB, jobID int64) (*Job, error) {
	row := conn.QueryRow("SELECT * FROM jobs WHERE id = ?", jobID)
	job, err := scanJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return job, err
}

// RecentJobs returns the latest jobs, newest first.
func RecentJobs(conn *sql.DB, limit int) ([]Job, error) {
	rows, err := conn.Query(
		"SELECT * FROM jobs ORDER BY id DESC LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Job, 0)
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *job)
	}
	return out, rows.Err()
}

// RequeueRunningJobs puts running jobs back in the queue, returning the count.
func RequeueRunningJobs(conn *sql.DB) (int, error) {
	res, err := conn.Exec(
		"UPDATE jobs SET status = 'queued', started_at = NULL WHERE status = 'running'")
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// CoverageCounts returns the raw coverage counts for the playable library.
func CoverageCounts(conn *sql.DB) (CoverageCount, error) {
	total, err := LibrarySize(conn, true)
	if err != nil {
		return CoverageCount{}, err
	}
	var genreKnown int
	err = conn.QueryRow(
		"SELECT COUNT(DISTINCT g.track_id) c FROM track_genres g" +
			" JOIN tracks t ON t.id = g.track_id WHERE t." + db.Playable).Scan(&genreKnown)
	if err != nil {
		return CoverageCount{}, err
	}
	// Join back to the index: the enrichment tables outlive a rebuild, and a stale
	// row is not a track this library can play.
	var popularityKnown int
	err = conn.QueryRow(
		"SELECT COUNT(DISTINCT p.track_id) c FROM track_popularity p" +
			" JOIN tracks t ON t.id = p.track_id WHERE t." + db.Playable +
			" AND p.source = 'listenbrainz'").Scan(&popularityKnown)
	if err != nil {
		return CoverageCount{}, err
	}
	return CoverageCount{
		Total:           total,
		GenreKnown:      genreKnown,
		PopularityKnown: popularityKnown,
	}, nil
}
