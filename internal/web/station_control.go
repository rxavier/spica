package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/rxavier/spica/internal/air"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/directive"
	"github.com/rxavier/spica/internal/mixer"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/plays"
	"github.com/rxavier/spica/internal/queue"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/stationruntime"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/subsonic"
	"github.com/rxavier/spica/internal/synthetic"
	"github.com/rxavier/spica/internal/tags"
)

type controlError struct{ msg string }

func (e *controlError) Error() string { return e.msg }

func currentTrackID(st *config.Station) (string, error) {
	if synthetic.IsSynthetic(st) {
		return synthetic.CurrentTrackID(st), nil
	}
	if now := NowPlaying(st); now != nil {
		if id := pyStr(now["track_id"]); id != "" {
			return id, nil
		}
	}
	return queue.LatestUnskippedID(st)
}

func hasEnergyValue(tagMap map[string][]float32, id string) bool {
	vals, ok := tagMap[id]
	idx, hasIdx := tags.Target["energy"]
	return ok && hasIdx && idx < len(vals)
}

func validateDirectiveReference(st *config.Station, kind, ref string) error {
	lib, err := state.Library()
	if err != nil {
		return err
	}
	switch kind {
	case directive.KindEnergy:
		tagMap, err := lib.Tags()
		if err != nil {
			return err
		}
		if !hasEnergyValue(tagMap, ref) {
			return &controlError{"current track has no energy tag yet"}
		}
	case directive.KindStyle:
		emb, err := lib.Embeddings()
		if err != nil {
			return err
		}
		if emb == nil || !emb.Has(ref) {
			return &controlError{"current track has no embedding yet"}
		}
	}
	return nil
}

func exclusionState(st *config.Station, ref string, pending []string) (map[string]bool, string) {
	excluded := map[string]bool{}
	if ref != "" {
		excluded[ref] = true
	}
	queuedID := queue.QueuedID(st)
	displacedID := queuedID
	if queuedID != "" {
		excluded[queuedID] = true
	}
	for _, uri := range pending {
		id := subsonic.SongID(uri)
		if id == "" {
			continue
		}
		excluded[id] = true
		if displacedID == "" {
			displacedID = id
		}
	}
	return excluded, displacedID
}

func localQueueSnapshot(st *config.Station) (uri, label string) {
	data, err := os.ReadFile(st.QueueFile())
	if err != nil {
		return "", ""
	}
	uri = strings.TrimSpace(string(data))
	if uri == "" {
		return "", ""
	}
	if labelData, err := os.ReadFile(st.QueueLabelFile()); err == nil {
		label = strings.TrimSpace(string(labelData))
	}
	return uri, label
}

func labelForQueuedURI(st *config.Station, uri string) string {
	id := subsonic.SongID(uri)
	if id == "" {
		return ""
	}
	conn, err := state.Conn()
	if err != nil {
		return id
	}
	row, err := store.TrackByID(conn, id)
	if err != nil || row == nil {
		return id
	}
	if row.Artist != "" && row.Title != "" {
		return row.Artist + " - " + row.Title
	}
	if row.Title != "" {
		return row.Title
	}
	return id
}

// restoreWaiting puts back a waiting track when a pick could not be queued after
// the mixer's waiting queue was cleared. At most one track fits the local slot.
func restoreWaiting(st *config.Station, localURI, localLabel string, pending []string) {
	if localURI != "" {
		if _, err := queue.Replace(st, localURI, localLabel); err != nil {
			log.Printf("[%s] restore waiting track: %v", st.ID, err)
		}
		return
	}
	if len(pending) == 0 {
		return
	}
	if len(pending) > 1 {
		log.Printf("[%s] only restoring the first of %d cleared waiting requests", st.ID, len(pending))
	}
	uri := pending[0]
	if _, err := queue.Replace(st, uri, labelForQueuedURI(st, uri)); err != nil {
		log.Printf("[%s] restore pending mixer request: %v", st.ID, err)
	}
}

func restoreDirective(st *config.Station, previous *directive.State) {
	if err := directive.Restore(st, previous); err != nil {
		log.Printf("[%s] directive: restore after failed replacement: %v", st.ID, err)
	}
}

func validateDirectiveRequest(kind, direction string) (string, error) {
	switch kind {
	case directive.KindEnergy:
		if direction != directive.DirUp && direction != directive.DirDown {
			return "", &controlError{"energy direction must be up or down"}
		}
		return direction, nil
	case directive.KindStyle:
		return "", nil
	default:
		return "", &controlError{"unknown directive " + kind}
	}
}

func controlDirectiveRuntimeLocked(st *config.Station, mgr *stationruntime.Manager, kind, direction string, skip bool) (skipOutcome, error) {
	direction, err := validateDirectiveRequest(kind, direction)
	if err != nil {
		return skipOutcome{}, err
	}
	ref, err := currentTrackID(st)
	if err != nil {
		return skipOutcome{}, err
	}
	if ref == "" {
		return skipOutcome{}, &controlError{"nothing is on air"}
	}
	if err := validateDirectiveReference(st, kind, ref); err != nil {
		return skipOutcome{}, err
	}
	previous, err := directive.Load(st)
	if err != nil {
		return skipOutcome{}, err
	}
	next := directive.State{Kind: kind, Direction: direction, ReferenceID: ref, Remaining: picker.ContextSize}
	saved, err := directive.Save(st, next)
	if err != nil {
		return skipOutcome{}, err
	}
	if err := mgr.SetDirective(st.ID, stationruntime.ConvertDirective(&saved)); err != nil {
		restoreDirective(st, previous)
		_ = mgr.SetDirective(st.ID, stationruntime.ConvertDirective(previous))
		return skipOutcome{}, err
	}
	if err := mgr.ReplaceNext(st.ID); err != nil {
		restoreDirective(st, previous)
		_ = mgr.SetDirective(st.ID, stationruntime.ConvertDirective(previous))
		return skipOutcome{}, err
	}
	if !skip {
		return skipOutcome{}, nil
	}
	res, err := mgr.Skip(st.ID)
	if err != nil {
		return skipOutcome{}, err
	}
	pick := queuedTrackPick(st, res.TrackID)
	if pick != nil {
		pick.Reason = res.Reason
	}
	return skipOutcome{Pick: pick, Queued: res.Queued, Cut: res.Cut}, nil
}

func controlDirectiveLocked(st *config.Station, kind, direction string) (*directive.State, error) {
	if mgr := stationruntime.DefaultManager(); mgr != nil && mgr.Runtime(st.ID) != nil {
		if _, err := controlDirectiveRuntimeLocked(st, mgr, kind, direction, false); err != nil {
			return nil, err
		}
		return directive.Load(st)
	}
	direction, err := validateDirectiveRequest(kind, direction)
	if err != nil {
		return nil, err
	}
	if err := plays.SyncNow(st); err != nil {
		return nil, err
	}
	ref, err := currentTrackID(st)
	if err != nil {
		return nil, err
	}
	if ref == "" {
		return nil, &controlError{"nothing is on air"}
	}
	if err := validateDirectiveReference(st, kind, ref); err != nil {
		return nil, err
	}
	previous, err := directive.Load(st)
	if err != nil {
		return nil, err
	}
	next := directive.State{
		Kind: kind, Direction: direction, ReferenceID: ref, Remaining: picker.ContextSize,
	}
	if synthetic.IsSynthetic(st) {
		saved, err := directive.Save(st, next)
		if err != nil {
			return nil, err
		}
		return &saved, nil
	}
	pending := mixer.PendingURIs(st)
	if pending == nil {
		return nil, errors.New("could not read the waiting mixer queue")
	}
	hasQueued := queue.Queued(st) != ""
	if len(pending) == 0 && !hasQueued {
		saved, err := directive.Save(st, next)
		if err != nil {
			return nil, err
		}
		return &saved, nil
	}
	excluded, _ := exclusionState(st, ref, pending)
	lib, err := state.Library()
	if err != nil {
		return nil, err
	}
	logf := func(s string) { log.Printf("[%s] directive: %s", st.ID, s) }
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	pick, err := picker.PickNextWithOptions(lib, st, rng, nil, []string{}, true, logf,
		&picker.PickOptions{Directive: &next, ExcludeIDs: excluded})
	if err != nil {
		return nil, err
	}
	if pick == nil || !pick.DirectiveApplied {
		return nil, &controlError{"could not pick a track in the requested direction"}
	}
	next.Remaining--
	if next.Kind == directive.KindStyle && next.AnchorID == "" {
		next.AnchorID = pick.Track.ID
	}
	savedState, err := directive.Save(st, next)
	if err != nil {
		return nil, err
	}
	pick.DirectiveGeneration = savedState.Generation
	localURI, localLabel := localQueueSnapshot(st)
	waitingBefore := append([]string(nil), pending...)
	if !mixer.ClearWaiting(st) {
		restoreDirective(st, previous)
		restoreWaiting(st, localURI, localLabel, waitingBefore)
		return nil, errors.New("could not clear the waiting mixer queue")
	}
	aired := air.AirPick(st, air.Pick{
		Track: pick.Track, Reason: pick.Reason, Detail: pick.Detail(),
	}, true, logf)
	if !aired.OK {
		restoreDirective(st, previous)
		restoreWaiting(st, localURI, localLabel, waitingBefore)
		return nil, errors.New(aired.Why)
	}
	return &savedState, nil
}

func inMemoryReanchor(dir *directive.State, skipped, previous string) *directive.State {
	if dir == nil {
		return nil
	}
	copied := *dir
	if skipped != "" {
		copied.OnSkip(skipped, previous)
	}
	if !copied.Active() {
		return nil
	}
	return &copied
}

type skipOutcome struct {
	Pick   *picker.Pick
	Queued bool
	Cut    bool
}

func pendingHasTrack(uri, trackID, trackURI string) bool {
	if trackID != "" && subsonic.SongID(uri) == trackID {
		return true
	}
	if trackURI == "" {
		return false
	}
	return uri == trackURI || strings.HasSuffix(uri, ":"+trackURI)
}

func waitQueued(st *config.Station, trackID, trackURI string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if uris := mixer.PendingURIs(st); uris != nil {
			for _, uri := range uris {
				if pendingHasTrack(uri, trackID, trackURI) {
					return true
				}
			}
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func queuedTrackPick(st *config.Station, id string) *picker.Pick {
	if id == "" {
		return nil
	}
	conn, err := state.Conn()
	if err != nil {
		log.Printf("[%s] queued track lookup: %v", st.ID, err)
		return nil
	}
	row, err := store.TrackByID(conn, id)
	if err != nil || row == nil {
		if err != nil {
			log.Printf("[%s] queued track %s: %v", st.ID, id, err)
		}
		return nil
	}
	return &picker.Pick{Track: row, Reason: "Queued"}
}

func syntheticControlError(err error) error {
	if errors.Is(err, synthetic.ErrNotSynthetic) ||
		errors.Is(err, synthetic.ErrNothingPlayable) ||
		errors.Is(err, synthetic.ErrDirectiveUnavailable) {
		return &controlError{err.Error()}
	}
	return err
}

func restoreQueueState(st *config.Station, localURI, localLabel string, waitingBefore []string) {
	if err := queue.Clear(st); err != nil {
		log.Printf("[%s] restore queue: %v", st.ID, err)
	}
	if !mixer.ClearWaiting(st) {
		log.Printf("[%s] restore queue: could not clear the new waiting request", st.ID)
	}
	restoreWaiting(st, localURI, localLabel, waitingBefore)
}

func skipCurrent(st *config.Station) (skipOutcome, error) {
	unlock := state.LockStation(st.ID)
	defer unlock()
	return skipCurrentLocked(st)
}

func skipCurrentLocked(st *config.Station) (skipOutcome, error) {
	if mgr := stationruntime.DefaultManager(); mgr != nil && mgr.Runtime(st.ID) != nil {
		res, err := mgr.Skip(st.ID)
		if err != nil {
			return skipOutcome{}, err
		}
		pick := queuedTrackPick(st, res.TrackID)
		if pick != nil {
			pick.Reason = res.Reason
		}
		return skipOutcome{Pick: pick, Queued: res.Queued, Cut: res.Cut}, nil
	}
	if synthetic.IsSynthetic(st) {
		// A synthetic station has no mixer waiting queue; its clock is off air
		// and SkipNow picks the next track fresh under any active directive.
		pick, err := synthetic.SkipNowLocked(st)
		if err != nil {
			return skipOutcome{}, syntheticControlError(err)
		}
		return skipOutcome{Pick: pick, Cut: true}, nil
	}
	if err := plays.SyncNow(st); err != nil {
		return skipOutcome{}, err
	}
	skipped, err := currentTrackID(st)
	if err != nil {
		return skipOutcome{}, err
	}
	logf := func(s string) { log.Printf("[%s] skip: %s", st.ID, s) }
	dir, err := directive.Load(st)
	if err != nil {
		return skipOutcome{}, err
	}
	previous := ""
	if dir != nil && skipped != "" {
		previous, err = queue.LatestUnskippedID(st, skipped)
		if err != nil {
			return skipOutcome{}, err
		}
	}

	localURI, localLabel := localQueueSnapshot(st)
	waitingBefore := mixer.PendingURIs(st)
	if waitingBefore == nil {
		return skipOutcome{}, errors.New("could not read the waiting mixer queue")
	}
	queuedURI := ""
	if len(waitingBefore) > 0 {
		queuedURI = waitingBefore[0]
	} else if localURI != "" {
		if waitQueued(st, subsonic.SongID(localURI), localURI, time.Second) {
			for _, uri := range mixer.PendingURIs(st) {
				if pendingHasTrack(uri, subsonic.SongID(localURI), localURI) {
					queuedURI = uri
					break
				}
			}
		} else {
			log.Printf("[%s] skip: queued track was not confirmed ready in the mixer; picking fresh", st.ID)
		}
	}
	if queuedURI != "" {
		cut := mixer.Skip(st)
		if !cut {
			log.Printf("[%s] skip: mixer did not confirm the skip", st.ID)
		}
		if cut && skipped != "" {
			if err := queue.MarkSkipped(st, skipped); err != nil {
				log.Printf("[%s] skip: mark %s skipped: %v", st.ID, skipped, err)
			}
			if dir != nil {
				if _, rerr := directive.ReanchorOnSkip(st, skipped, previous, dir.Generation); rerr != nil {
					log.Printf("[%s] skip: reanchor directive: %v", st.ID, rerr)
				}
			}
		}
		return skipOutcome{Pick: queuedTrackPick(st, subsonic.SongID(queuedURI)), Queued: true, Cut: cut}, nil
	}

	pickDir := inMemoryReanchor(dir, skipped, previous)
	opts := &picker.PickOptions{Directive: pickDir}
	excluded := map[string]bool{}
	if skipped != "" {
		excluded[skipped] = true
	}
	if localID := subsonic.SongID(localURI); localID != "" {
		excluded[localID] = true
	}
	if len(excluded) > 0 {
		opts.ExcludeIDs = excluded
	}
	if skipped != "" {
		opts.SkipIDs = map[string]bool{skipped: true}
	}
	lib, err := state.Library()
	if err != nil {
		return skipOutcome{}, err
	}
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	pick, err := picker.PickNextWithOptions(lib, st, rng, nil, []string{}, true, logf, opts)
	if err != nil {
		return skipOutcome{}, err
	}
	if pick == nil {
		return skipOutcome{}, &controlError{"nothing playable"}
	}
	if !mixer.ClearWaiting(st) {
		restoreWaiting(st, localURI, localLabel, waitingBefore)
		return skipOutcome{}, errors.New("could not clear the waiting mixer queue")
	}
	detail := pick.Detail()
	staged, aired := air.StagePick(st, air.Pick{
		Track: pick.Track, Reason: pick.Reason, Detail: detail,
	}, true, logf)
	if !aired.OK {
		restoreWaiting(st, localURI, localLabel, waitingBefore)
		return skipOutcome{}, errors.New(aired.Why)
	}
	ready := waitQueued(st, pick.Track.ID, pick.Track.URI, time.Second)
	cut := false
	if ready {
		cut = mixer.Skip(st)
		if !cut {
			log.Printf("[%s] skip: mixer did not confirm the skip", st.ID)
		}
	} else {
		log.Printf("[%s] skip: fresh picker choice was not confirmed ready in the mixer", st.ID)
	}
	if !cut {
		restoreQueueState(st, localURI, localLabel, waitingBefore)
		return skipOutcome{Cut: false}, nil
	}
	if skipped != "" {
		if err := queue.MarkSkipped(st, skipped); err != nil {
			log.Printf("[%s] skip: mark %s skipped: %v", st.ID, skipped, err)
		}
	}
	if pick.DirectiveUnusable && dir != nil {
		if err := directive.Clear(st); err != nil {
			log.Printf("[%s] skip: clear unusable directive: %v", st.ID, err)
		}
		delete(detail, "directive_generation")
	} else {
		committed := dir
		if committed != nil && skipped != "" {
			if reanchored, rerr := directive.ReanchorOnSkip(st, skipped, previous, dir.Generation); rerr != nil {
				log.Printf("[%s] skip: reanchor directive: %v", st.ID, rerr)
			} else {
				committed = reanchored
			}
		}
		advanceDir := directive.AdvanceTarget(dir, pickDir, committed, skipped, previous)
		if pick.DirectiveApplied && advanceDir != nil {
			detail["directive_generation"] = advanceDir.Generation
			if err := directive.Advance(st, advanceDir.Generation, pick.Track.ID, pick.ResetStyleAnchor); err != nil {
				log.Printf("[%s] skip: advance directive: %v", st.ID, err)
			}
		} else {
			delete(detail, "directive_generation")
		}
	}
	staged.Commit()
	return skipOutcome{Pick: pick, Cut: true}, nil
}

func controlDirectiveSkipLiveLocked(st *config.Station, kind, direction string) (skipOutcome, error) {
	direction, err := validateDirectiveRequest(kind, direction)
	if err != nil {
		return skipOutcome{}, err
	}
	if err := plays.SyncNow(st); err != nil {
		return skipOutcome{}, err
	}
	ref, err := currentTrackID(st)
	if err != nil {
		return skipOutcome{}, err
	}
	if ref == "" {
		return skipOutcome{}, &controlError{"nothing is on air"}
	}
	if err := validateDirectiveReference(st, kind, ref); err != nil {
		return skipOutcome{}, err
	}
	previousDir, err := directive.Load(st)
	if err != nil {
		return skipOutcome{}, err
	}
	next := directive.State{Kind: kind, Direction: direction, ReferenceID: ref, Remaining: picker.ContextSize}
	pending := mixer.PendingURIs(st)
	if pending == nil {
		return skipOutcome{}, errors.New("could not read the waiting mixer queue")
	}
	localURI, localLabel := localQueueSnapshot(st)
	waitingBefore := append([]string(nil), pending...)
	excluded, _ := exclusionState(st, ref, pending)
	lib, err := state.Library()
	if err != nil {
		return skipOutcome{}, err
	}
	logf := func(s string) { log.Printf("[%s] directive: %s", st.ID, s) }
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	pick, err := picker.PickNextWithOptions(lib, st, rng, nil, []string{}, true, logf,
		&picker.PickOptions{Directive: &next, ExcludeIDs: excluded, SkipIDs: map[string]bool{ref: true}})
	if err != nil {
		return skipOutcome{}, err
	}
	if pick == nil || !pick.DirectiveApplied {
		return skipOutcome{}, &controlError{"could not pick a track in the requested direction"}
	}
	next.Remaining--
	if next.Kind == directive.KindStyle && next.AnchorID == "" {
		next.AnchorID = pick.Track.ID
	}
	savedState, err := directive.Save(st, next)
	if err != nil {
		return skipOutcome{}, err
	}
	pick.DirectiveGeneration = savedState.Generation
	if !mixer.ClearWaiting(st) {
		restoreDirective(st, previousDir)
		restoreWaiting(st, localURI, localLabel, waitingBefore)
		return skipOutcome{}, errors.New("could not clear the waiting mixer queue")
	}
	aired := air.AirPick(st, air.Pick{Track: pick.Track, Reason: pick.Reason, Detail: pick.Detail()}, true, logf)
	if !aired.OK {
		restoreDirective(st, previousDir)
		restoreWaiting(st, localURI, localLabel, waitingBefore)
		return skipOutcome{}, errors.New(aired.Why)
	}
	// If the cut is not confirmed the directive and its queued pick stay:
	// the pick will play after the current track and the response reports Cut=false.
	if !waitQueued(st, pick.Track.ID, pick.Track.URI, time.Second) {
		log.Printf("[%s] skip: fresh picker choice was not confirmed ready in the mixer", st.ID)
		return skipOutcome{Pick: pick}, nil
	}
	cut := mixer.Skip(st)
	if !cut {
		log.Printf("[%s] skip: mixer did not confirm the skip", st.ID)
		return skipOutcome{Pick: pick}, nil
	}
	if err := queue.MarkSkipped(st, ref); err != nil {
		log.Printf("[%s] skip: mark %s skipped: %v", st.ID, ref, err)
	}
	// "Also skip current" pressed during the reference track keeps the
	// directive anchored to that track rather than the earlier play.
	return skipOutcome{Pick: pick, Cut: true}, nil
}

func applyDirectiveControl(st *config.Station, kind, direction string, skip bool) (skipOutcome, error) {
	unlock := state.LockStation(st.ID)
	defer unlock()
	if mgr := stationruntime.DefaultManager(); mgr != nil && mgr.Runtime(st.ID) != nil {
		return controlDirectiveRuntimeLocked(st, mgr, kind, direction, skip)
	}
	if !skip {
		_, err := controlDirectiveLocked(st, kind, direction)
		return skipOutcome{}, err
	}
	direction, err := validateDirectiveRequest(kind, direction)
	if err != nil {
		return skipOutcome{}, err
	}
	if synthetic.IsSynthetic(st) {
		ref, err := currentTrackID(st)
		if err != nil {
			return skipOutcome{}, err
		}
		if ref == "" {
			return skipOutcome{}, &controlError{"nothing is on air"}
		}
		if err := validateDirectiveReference(st, kind, ref); err != nil {
			return skipOutcome{}, err
		}
		next := directive.State{Kind: kind, Direction: direction, ReferenceID: ref, Remaining: picker.ContextSize}
		pick, err := synthetic.ApplyDirectiveSkipLocked(st, next)
		if err != nil {
			return skipOutcome{}, syntheticControlError(err)
		}
		return skipOutcome{Pick: pick, Cut: true}, nil
	}
	return controlDirectiveSkipLiveLocked(st, kind, direction)
}

func trackLabel(st *config.Station, trackID string) string {
	conn, err := state.Conn()
	if err != nil {
		return trackID
	}
	row, err := store.TrackByID(conn, trackID)
	if err != nil || row == nil {
		return trackID
	}
	if row.Artist != "" && row.Title != "" {
		return row.Artist + " — " + row.Title
	}
	if row.Title != "" {
		return row.Title
	}
	return trackID
}

func directiveStatus(st *config.Station, dir *directive.State) map[string]any {
	if dir == nil {
		return nil
	}
	return map[string]any{
		"kind":         dir.Kind,
		"direction":    dir.Direction,
		"label":        dir.Label(),
		"remaining":    dir.Remaining,
		"reference":    trackLabel(st, dir.ReferenceID),
		"reference_id": dir.ReferenceID,
	}
}

func currentDirectiveView(st *config.Station) map[string]any {
	dir, err := directive.Load(st)
	if err != nil {
		log.Printf("web: load directive for %s: %v", st.ID, err)
		return nil
	}
	return directiveStatus(st, dir)
}

func controlAPIError(w http.ResponseWriter, r *http.Request, msg string, err error) {
	var ce *controlError
	if errors.As(err, &ce) {
		fastAPIError(w, http.StatusUnprocessableEntity, ce.msg)
		return
	}
	apiServerError(w, r, msg, err)
}

func handleSetDirective(w http.ResponseWriter, r *http.Request) {
	st, ok := StationOr404(w, r.PathValue("station_id"))
	if !ok {
		return
	}
	var body struct {
		Kind      string `json:"kind"`
		Direction string `json:"direction"`
		Skip      bool   `json:"skip"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		fastAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.Kind == "clear" {
		unlock := state.LockStation(st.ID)
		err := directive.Clear(st)
		unlock()
		if err == nil {
			if mgr := stationruntime.DefaultManager(); mgr != nil && mgr.Runtime(st.ID) != nil {
				_ = mgr.SetDirective(st.ID, nil)
			}
		}
		if err != nil {
			apiServerError(w, r, "could not clear directive", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"station": st.ID, "directive": nil})
		return
	}
	outcome, err := applyDirectiveControl(st, body.Kind, body.Direction, body.Skip)
	if err != nil {
		controlAPIError(w, r, "could not set directive", err)
		return
	}
	out := map[string]any{"station": st.ID, "directive": currentDirectiveView(st)}
	if body.Skip {
		out["skip"] = true
		out["cut"] = outcome.Cut
		if outcome.Pick != nil {
			out["id"] = outcome.Pick.Track.ID
			out["track"] = outcome.Pick.Track.AsLine()
			out["why"] = outcome.Pick.Reason
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func handleSkipNow(w http.ResponseWriter, r *http.Request) {
	st, ok := StationOr404(w, r.PathValue("station_id"))
	if !ok {
		return
	}
	outcome, err := skipCurrent(st)
	if err != nil {
		controlAPIError(w, r, "could not skip current track", err)
		return
	}
	out := map[string]any{
		"station":   st.ID,
		"cut":       outcome.Cut,
		"queued":    outcome.Queued,
		"directive": currentDirectiveView(st),
	}
	if outcome.Pick != nil {
		out["id"] = outcome.Pick.Track.ID
		out["track"] = outcome.Pick.Track.AsLine()
		out["why"] = outcome.Pick.Reason
	}
	writeJSON(w, http.StatusOK, out)
}

func handleStationControl(w http.ResponseWriter, r *http.Request) {
	if !parseURLFormOK(w, r) {
		return
	}
	st, ok := StationOr404(w, r.PathValue("station_id"))
	if !ok {
		return
	}
	action := postValue(r, "action")
	var message string
	var err error
	switch action {
	case "skip":
		outcome, skipErr := skipCurrent(st)
		err = skipErr
		if err == nil {
			if outcome.Cut {
				if outcome.Queued {
					message = "Skipped to the queued track."
				} else {
					message = "Skipped to a fresh picker choice."
				}
			} else if outcome.Queued {
				message = "Queued track kept; the mixer did not confirm cutting the current track."
			} else {
				message = "Skip did not go through; the current track was kept."
			}
		}
	case directive.KindEnergy, directive.KindStyle:
		skipRaw := strings.TrimSpace(postValue(r, "skip"))
		skip := skipRaw == "1" || strings.EqualFold(skipRaw, "true") ||
			strings.EqualFold(skipRaw, "on") || strings.EqualFold(skipRaw, "yes")
		outcome, dirErr := applyDirectiveControl(st, action, postValue(r, "direction"), skip)
		err = dirErr
		if err == nil {
			if skip {
				if outcome.Cut {
					message = "Pick directive set and current track skipped."
				} else {
					message = "Pick directive set; the mixer did not confirm cutting the current track."
				}
			} else {
				message = "Pick directive set for the next " + fmt.Sprint(picker.ContextSize) + " picks."
			}
		}
	case "clear":
		unlock := state.LockStation(st.ID)
		err = directive.Clear(st)
		unlock()
		if err == nil {
			message = "Pick directive cleared."
		}
	default:
		err = &controlError{"unknown action " + action}
	}
	if strings.EqualFold(postValue(r, "surface"), "list") {
		items, listErr := stationListItems()
		if listErr != nil {
			serverError(w, r, "could not load stations", listErr)
			return
		}
		for _, item := range items {
			if pyStr(item["id"]) != st.ID {
				continue
			}
			if err != nil {
				item["control_error"] = err.Error()
			} else if message != "" {
				item["control_message"] = message
			}
			break
		}
		renderFragment(w, r, "_station_list.html", map[string]any{"items": items})
		return
	}
	view := stationQueueView(st)
	if err != nil {
		view["control_error"] = err.Error()
	} else if message != "" {
		view["control_message"] = message
	}
	renderFragment(w, r, "_station_queue.html", map[string]any{"queue": view})
}
