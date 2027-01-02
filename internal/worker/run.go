package worker

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/analyzer"
	"github.com/rxavier/spica/internal/bootstrap"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/cues"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/library"
	"github.com/rxavier/spica/internal/models"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/subsonic"
	"github.com/rxavier/spica/internal/years"
)

const (
	PollSeconds = 5
	ModelCheckS = 60
	ModelScanS  = 900
	ModelRetryS = 900
	RetryS      = 3600
	LeaseHeartS = 15
	LeaseStaleS = 120
	LeaseScanS  = 30
)

func newWorkerID() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err == nil {
		return hex.EncodeToString(raw[:])
	}
	return fmt.Sprintf("worker-%d-%d", os.Getpid(), time.Now().UnixNano())
}

type jobOwnerKey struct{}

func withJobOwner(ctx context.Context, owner string) context.Context {
	return context.WithValue(ctx, jobOwnerKey{}, owner)
}

func jobOwner(ctx context.Context) string {
	owner, _ := ctx.Value(jobOwnerKey{}).(string)
	return owner
}

func startLeaseHeartbeat(ctx context.Context, conn *sql.DB, jobID int64, owner string, logf func(string)) (context.Context, func()) {
	leaseCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Duration(LeaseHeartS) * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-leaseCtx.Done():
				return
			case <-ticker.C:
				if err := store.TouchLease(conn, jobID, owner, time.Now().Unix()); err != nil {
					if logf != nil {
						logf("worker lease: " + err.Error())
					}
					if errors.Is(err, store.ErrLeaseNotHeld) {
						cancel()
						return
					}
				}
			}
		}
	}()
	return leaseCtx, func() {
		cancel()
		<-done
	}
}

var Handlers = map[string]Handler{
	"refresh":     RunRefresh,
	"popularity":  RunPopularity,
	"musicbrainz": RunMusicbrainz,
	"years":       RunYears,
	"analysis":    RunAnalysis,
	"loudness":    RunLoudness,
	"reembed":     RunReembed,
	"retag":       RunRetag,
}

var analysisUnavailable = false

type followup struct {
	kind    string
	counter func(*sql.DB) (int, error)
	label   string
}

var Followups = []followup{
	{"years", MissingYears, "release year check(s) waiting"},
	{"musicbrainz", MissingMusicbrainz, "artist(s) and release(s) without genres"},
	{"popularity", MissingPopularity, "track(s) without a listen count or artist(s) without a popularity figure"},
}

func due(conn *sql.DB, kind string, enabled bool, backlog func() (int, error)) bool {
	if !enabled {
		return false
	}
	pending, err := store.PendingJob(conn, kind)
	if err == nil && pending != nil {
		return false
	}
	last, err := jobs.Last(conn, kind)
	if err == nil && last != nil && last.Status == "failed" {
		finished := int64(0)
		if last.FinishedAt != nil {
			finished = *last.FinishedAt
		}
		if float64(time.Now().Unix()-finished) < RetryS {
			return false
		}
	}
	n, err := backlog()
	if err != nil {
		fmt.Printf("%s: could not count the backlog: %v\n", kind, err)
		return false
	}
	return n > 0
}

func analysisDue(conn *sql.DB) bool {
	if config.ExtractorBinary != "" {
		if info, err := os.Stat(config.ExtractorBinary); err != nil || info.IsDir() {
			if !analysisUnavailable {
				fmt.Printf("analysis: SPICA_EXTRACTOR points to %s, which does not exist\n", config.ExtractorBinary)
				analysisUnavailable = true
			}
			return false
		}
	}
	if !analyzer.Available(config.ExtractorBinary, config.BundledExtractor) {
		if !analysisUnavailable {
			fmt.Println("analysis: no extractor for this platform — the backfill is off")
			analysisUnavailable = true
		}
		return false
	}
	analysisUnavailable = false
	backlog := func() (int, error) {
		fs, err := features.Connect("", false, true)
		if err != nil {
			return 0, fmt.Errorf("open feature store: %w", err)
		}
		if fs == nil {
			return store.LibrarySize(conn, true)
		}
		defer fs.Close()
		pending, err := years.PendingTrackIDs(conn)
		if err != nil {
			return 0, err
		}
		version := ""
		id, err := models.TaggerModelID(config.TaggerDir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, fmt.Errorf("resolve tagger model: %w", err)
		}
		if err == nil && id != "" {
			version = features.TagVersion(id)
		}
		tagsPending := 0
		if version != "" {
			n, err := features.PendingTags(fs, version)
			if err != nil {
				return 0, fmt.Errorf("count pending tags: %w", err)
			}
			tagsPending = n
		}
		rows, err := features.Todo(conn, fs, -1, "", pending)
		if err != nil {
			return 0, err
		}
		return len(rows) + tagsPending, nil
	}
	return due(conn, "analysis", config.Analysis, backlog)
}

func mapString(m map[string]any, key string) string {
	v := m[key]
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func mapInt(m map[string]any, key string) int {
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	case string:
		var n int
		fmt.Sscanf(v, "%d", &n)
		return n
	}
	return 0
}

func mapBool(m map[string]any, key string) bool {
	switch v := m[key].(type) {
	case bool:
		return v
	case string:
		l := v
		return !(l == "" || l == "0" || l == "false" || l == "False" || l == "no" || l == "off")
	case float64:
		return v != 0
	}
	return false
}

// progressReporter updates job progress and logs the first write failure once
// without aborting the job.
type progressReporter struct {
	conn  *sql.DB
	jobID int64
	owner string
	total int
	log   func(string)
	warn  sync.Once
}

func newProgressReporter(ctx context.Context, conn *sql.DB, jobID int64, total int, log func(string)) *progressReporter {
	if log == nil {
		log = func(string) {}
	}
	return &progressReporter{
		conn: conn, jobID: jobID, owner: jobOwner(ctx), total: total, log: log,
	}
}

func (p *progressReporter) report(done int) {
	if err := jobs.Progress(p.conn, p.jobID, p.owner, done, p.total); err != nil {
		p.warn.Do(func() { p.log("progress: " + err.Error()) })
	}
}

// StaleReason explains why the index should be rebuilt, or "" when current.
func StaleReason(conn *sql.DB) (string, error) {
	status, err := subsonic.ScanStatus(context.Background())
	if err != nil {
		return "", err
	}
	if mapBool(status, "scanning") {
		return "", nil
	}
	lastScan := mapString(status, "lastScan")
	indexedScan, err := store.Meta(conn, "last_scan", "")
	if err != nil {
		return "", err
	}
	if lastScan != "" && lastScan != indexedScan {
		return "Subsonic server scanned at " + lastScan, nil
	}
	failed, err := store.Meta(conn, "scan_failed", "")
	if err != nil {
		return "", err
	}
	if failed != "" {
		retryAfterRaw, err := store.Meta(conn, "scan_retry_after", "0")
		if err != nil {
			return "", err
		}
		var retryAfter int64
		fmt.Sscanf(retryAfterRaw, "%d", &retryAfter)
		if retryAfter > time.Now().Unix() {
			return "", nil
		}
		return "retrying the albums that failed", nil
	}
	have, err := store.LibrarySize(conn, true)
	if err != nil {
		return "", err
	}
	theirs := mapInt(status, "count")
	if theirs != 0 && theirs != have {
		return fmt.Sprintf("library has %d tracks, index has %d", theirs, have), nil
	}
	return "", nil
}

func retryDue(conn *sql.DB, kind string, after int64) bool {
	last, err := jobs.Last(conn, kind)
	if err != nil || last == nil || last.Status != "failed" {
		return false
	}
	finished := int64(0)
	if last.FinishedAt != nil {
		finished = *last.FinishedAt
	}
	return time.Now().Unix()-finished > after
}

// queueModelBacklog scans the feature store and queues jobs for the work the
// installed models imply: re-embed, re-tag and missing loudness scans.
func queueModelBacklog(conn *sql.DB) error {
	fs, err := features.Connect("", false, true)
	if err != nil {
		return err
	}
	if fs == nil {
		return nil
	}
	defer fs.Close()
	var errs []error
	model, err := models.RankerModelID(config.RankerDir)
	if err != nil {
		errs = append(errs, fmt.Errorf("ranker model: %w", err))
	} else {
		remaining, err := features.CountEmbeddingTodo(fs, model, "")
		if err != nil {
			errs = append(errs, fmt.Errorf("embedding backlog: %w", err))
		} else if remaining > 0 {
			fmt.Printf("%d track(s) to embed for %s — queueing\n", remaining, model)
			if _, err := jobs.Create(conn, "reembed"); err != nil {
				errs = append(errs, fmt.Errorf("queue reembed: %w", err))
			}
		}
	}
	taggerID, err := models.TaggerModelID(config.TaggerDir)
	if err != nil {
		errs = append(errs, fmt.Errorf("tagger model: %w", err))
	} else if taggerID != "" {
		version := features.TagVersion(taggerID)
		pending, err := features.PendingTags(fs, version)
		if err != nil {
			errs = append(errs, fmt.Errorf("tag backlog: %w", err))
		} else if pending > 0 {
			fmt.Printf("%d track(s) to tag for %s — queueing\n", pending, version)
			if _, err := jobs.Create(conn, "retag"); err != nil {
				errs = append(errs, fmt.Errorf("queue retag: %w", err))
			}
		}
	}
	if cues.Available() {
		missing, err := missingLoudnessCount(conn, fs)
		if err != nil {
			errs = append(errs, fmt.Errorf("loudness backlog: %w", err))
		} else if missing > 0 {
			fmt.Printf("%d track(s) without loudness scans — queueing\n", missing)
			if _, err := jobs.Create(conn, "loudness"); err != nil {
				errs = append(errs, fmt.Errorf("queue loudness: %w", err))
			}
		}
	}
	return errors.Join(errs...)
}

// QueueModelWork queues the work a changed model implies: re-embed and re-tag.
func QueueModelWork(conn *sql.DB) {
	if !config.Analysis {
		return
	}
	logf := func(s string) { fmt.Println(s) }
	if err := models.SyncPinned(logf); err != nil {
		fmt.Printf("model sync failed: %v\n", err)
		return
	}
	if err := queueModelBacklog(conn); err != nil {
		fmt.Printf("model caches: %v\n", err)
	}
}

// modelWatcher tracks the installed model revisions so the idle loop only syncs
// when a pin or the live model link actually changes, and only scans the
// feature store periodically instead of every poll.
type modelWatcher struct {
	synced   map[string]string
	lastScan int64
	retryAt  int64
}

func modelStateKey(kind, directory string) (string, error) {
	revision, err := models.Revision(kind, "")
	if err != nil {
		return "", err
	}
	ready := true
	for _, name := range models.FilesForKind(kind) {
		info, statErr := os.Stat(filepath.Join(directory, name))
		if statErr != nil || !info.Mode().IsRegular() {
			ready = false
			break
		}
	}
	link, _ := os.Readlink(directory)
	return fmt.Sprintf("%s|%t|%s", revision, ready, link), nil
}

func modelStateKeys() (map[string]string, error) {
	keys := make(map[string]string, 2)
	for _, item := range []struct {
		kind string
		dir  string
	}{
		{models.KindRanker, config.RankerDir},
		{models.KindTagger, config.TaggerDir},
	} {
		key, err := modelStateKey(item.kind, item.dir)
		if err != nil {
			return nil, err
		}
		keys[item.kind] = key
	}
	return keys, nil
}

func sameModelKeys(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for kind, value := range a {
		if b[kind] != value {
			return false
		}
	}
	return true
}

func newModelWatcher(conn *sql.DB) *modelWatcher {
	w := &modelWatcher{}
	if !config.Analysis {
		return w
	}
	now := time.Now().Unix()
	logf := func(s string) { fmt.Println(s) }
	if err := models.SyncPinned(logf); err != nil {
		fmt.Printf("model sync failed: %v\n", err)
		w.retryAt = now + ModelRetryS
		return w
	}
	w.synced, _ = modelStateKeys()
	w.lastScan = now
	if err := queueModelBacklog(conn); err != nil {
		fmt.Printf("model caches: %v\n", err)
	}
	return w
}

func (w *modelWatcher) poll(conn *sql.DB, now int64) {
	if !config.Analysis {
		return
	}
	keys, keyErr := modelStateKeys()
	changed := keyErr != nil || !sameModelKeys(keys, w.synced)
	if changed && now >= w.retryAt {
		if keyErr != nil {
			fmt.Printf("model check failed: %v\n", keyErr)
		}
		logf := func(s string) { fmt.Println(s) }
		if err := models.SyncPinned(logf); err != nil {
			fmt.Printf("model sync failed: %v\n", err)
			w.retryAt = now + ModelRetryS
			return
		}
		w.retryAt = 0
		w.synced, _ = modelStateKeys()
		w.lastScan = now
		if err := queueModelBacklog(conn); err != nil {
			fmt.Printf("model caches: %v\n", err)
		}
		return
	}
	if now-w.lastScan >= ModelScanS {
		w.lastScan = now
		if err := queueModelBacklog(conn); err != nil {
			fmt.Printf("model caches: %v\n", err)
		}
	}
}

func QueueFollowups(conn *sql.DB, seen map[string]int) bool {
	queued := false
	for _, f := range Followups {
		missing, err := f.counter(conn)
		if err != nil {
			fmt.Printf("%s: could not count the backlog: %v\n", f.kind, err)
			continue
		}
		prev := -1
		if v, ok := seen[f.kind]; ok {
			prev = v
		}
		dueNow := (missing > 0 && missing > prev) || retryDue(conn, f.kind, RetryS)
		seen[f.kind] = missing
		if dueNow {
			fmt.Printf("%d %s — queueing\n", missing, f.label)
			if _, err := jobs.Create(conn, f.kind); err != nil {
				fmt.Printf("could not queue %s: %v\n", f.kind, err)
			} else {
				queued = true
			}
			break
		}
	}
	if requested, err := store.Meta(conn, store.PopularityRefreshMeta, ""); err != nil {
		fmt.Printf("popularity: could not read refresh request: %v\n", err)
	} else if requested == "1" {
		if pending, err := store.PendingJob(conn, "popularity"); err != nil {
			fmt.Printf("popularity: could not check pending job: %v\n", err)
		} else if pending == nil {
			if _, err := jobs.Create(conn, "popularity"); err != nil {
				fmt.Printf("could not queue popularity refresh: %v\n", err)
			} else {
				queued = true
			}
		}
	}
	if analysisDue(conn) {
		fmt.Println("audio analysis backlog — queueing")
		if _, err := jobs.Create(conn, "analysis"); err != nil {
			fmt.Printf("could not queue analysis: %v\n", err)
		} else {
			queued = true
		}
	}
	return queued
}

func Main() int { return MainContext(context.Background()) }

// MainContext runs the worker loop until ctx is cancelled.
func MainContext(ctx context.Context) int {
	picker.RankerModelID = models.RankerModelID
	picker.TaggerModelID = models.TaggerModelID
	if _, err := bootstrap.Ensure(false); err != nil {
		fmt.Printf("worker: %v\n", err)
		return 1
	}
	conn, err := library.Connect(config.StateDir + "/index.db")
	if err != nil {
		fmt.Printf("worker: %v\n", err)
		return 1
	}
	if err := jobs.EnsureSchema(conn); err != nil {
		fmt.Printf("worker: %v\n", err)
		return 1
	}
	owner := newWorkerID()
	requeueStale := func(now int64) {
		if stale, err := store.RequeueStaleJobs(conn, now, LeaseStaleS); err != nil {
			fmt.Printf("could not requeue stale jobs: %v\n", err)
		} else if stale > 0 {
			fmt.Printf("%d stale job(s) queued again\n", stale)
		}
	}
	requeueStale(time.Now().Unix())
	if err := features.EnsureExistingStore(); err != nil {
		fmt.Printf("analysis store migration: %v\n", err)
	}
	modelWatch := newModelWatcher(conn)
	fmt.Printf("worker ready — polling for jobs every %ds\n", PollSeconds)
	lastStale := int64(0)
	lastIdle := int64(0)
	lastModels := int64(0)
	lastLeaseScan := time.Now().Unix()
	seen := map[string]int{}
	for _, f := range Followups {
		if n, err := f.counter(conn); err == nil {
			seen[f.kind] = n
		} else {
			seen[f.kind] = 0
		}
	}
	for {
		if ctx.Err() != nil {
			return 0
		}
		now := time.Now().Unix()
		if now-lastLeaseScan >= LeaseScanS {
			lastLeaseScan = now
			requeueStale(now)
		}
		if now-lastStale > int64(config.RefreshCheckS) {
			lastStale = now
			why, err := StaleReason(conn)
			if err != nil {
				fmt.Printf("staleness check failed: %v\n", err)
				why = ""
			}
			if why != "" {
				fmt.Printf("index stale (%s) — queueing refresh\n", why)
				if _, err := jobs.Create(conn, "refresh"); err != nil {
					fmt.Printf("could not queue refresh: %v\n", err)
				}
			}
		}
		job, err := jobs.Claim(conn, owner)
		if err != nil {
			fmt.Printf("could not claim a job: %v\n", err)
			if sleepCtx(ctx, PollSeconds) {
				return 0
			}
			continue
		}
		if job == nil {
			if time.Now().Unix()-lastModels > ModelCheckS {
				now := time.Now().Unix()
				lastModels = now
				modelWatch.poll(conn, now)
			}
			if time.Now().Unix()-lastIdle > int64(config.RefreshCheckS) {
				lastIdle = time.Now().Unix()
				if QueueFollowups(conn, seen) {
					continue
				}
			}
			if sleepCtx(ctx, PollSeconds) {
				return 0
			}
			continue
		}
		kind, jobID := job.Kind, job.ID
		fmt.Printf("job %d %s: start\n", jobID, kind)
		var result map[string]any
		handler := Handlers[kind]
		if handler == nil {
			msg := "no handler for job kind " + kind
			if failErr := jobs.Fail(conn, jobID, owner, msg); failErr != nil {
				fmt.Printf("job %d %s: FAILED %s (could not record failure: %v)\n", jobID, kind, msg, failErr)
			} else {
				fmt.Printf("job %d %s: FAILED no handler\n", jobID, kind)
			}
			continue
		}
		jobCtx := withJobOwner(ctx, owner)
		leaseCtx, stopLease := startLeaseHeartbeat(jobCtx, conn, jobID, owner, func(s string) { log.Print(s) })
		err = func() (runErr error) {
			defer func() {
				if r := recover(); r != nil {
					runErr = fmt.Errorf("panic: %v", r)
				}
			}()
			result, runErr = handler(leaseCtx, conn, jobID, func(s string) { log.Print(s) })
			return runErr
		}()
		stopLease()
		if err != nil && (ctx.Err() != nil || errors.Is(err, context.Canceled)) {
			result = nil
			if qerr := jobs.Requeue(conn, jobID, owner); qerr != nil {
				fmt.Printf("job %d %s: interrupted (could not requeue: %v)\n", jobID, kind, qerr)
			} else {
				fmt.Printf("job %d %s: interrupted\n", jobID, kind)
			}
		} else if err != nil {
			if failErr := jobs.Fail(conn, jobID, owner, err.Error()); failErr != nil {
				fmt.Printf("job %d %s: FAILED %v (could not record failure: %v)\n", jobID, kind, err, failErr)
			} else {
				fmt.Printf("job %d %s: FAILED %v\n", jobID, kind, err)
			}
		} else if finishErr := jobs.Finish(conn, jobID, owner, result); finishErr != nil {
			fmt.Printf("job %d %s: could not record completion: %v\n", jobID, kind, finishErr)
		} else {
			fmt.Printf("job %d %s: done %v\n", jobID, kind, result)
		}
		if jobs.Sliced[kind] && result != nil {
			if rem, ok := result["remaining"].(int); ok && rem > 0 {
				transient := false
				if failed, ok := result["failed"].(int); ok && failed > 0 {
					transient = true
				}
				if !transient {
					QueueFollowups(conn, seen)
					if _, err := jobs.Create(conn, kind); err != nil {
						fmt.Printf("job %d %s: could not requeue: %v\n", jobID, kind, err)
					}
				}
			}
		}
		lastIdle = 0
		if err == nil {
			// Let the next idle tick check the backlog without waiting for the
			// periodic scan interval after a job changed library or model state.
			modelWatch.lastScan = 0
			lastModels = 0
		}
	}
}

func sleepCtx(ctx context.Context, seconds int) bool {
	timer := time.NewTimer(time.Duration(seconds) * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return true
	case <-timer.C:
		return false
	}
}
