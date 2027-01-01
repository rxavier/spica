package station

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/cues"
	"github.com/rxavier/spica/internal/gain"
	"github.com/rxavier/spica/internal/mixer"
)

// MixerPort adapts the station actor transport port to the mixer control
// handler commands.
type MixerPort struct {
	StationID string
	Station   *config.Station
	PollEvery time.Duration
	Timeout   time.Duration
}

func annotateTokenURI(uri, slotID, token string) string {
	esc := func(s string) string {
		return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\r", "", "\n", "").Replace(s)
	}
	extra := fmt.Sprintf(`liq_slot_id="%s",liq_attach_id="%s"`, esc(slotID), esc(token))
	return gain.WithAnnotations(uri, extra)
}

func cueFromSnapshot(s CueSnapshot) cues.Cue {
	return cues.Cue{
		CueIn:            s.CueIn.Seconds(),
		CueOut:           s.CueOut.Seconds(),
		FadeIn:           s.FadeIn.Seconds(),
		FadeOut:          s.FadeOut.Seconds(),
		FadeOutStartNext: s.FadeOutStartNext.Seconds(),
		FadeOutDelay:     s.FadeOutDelay.Seconds(),
	}
}

// Attach sends one generation-gated attach and waits for the source metadata to
// confirm the requested slot/attach token.
func (p MixerPort) Attach(ctx context.Context, req AttachRequest) AttachResult {
	if err := ctx.Err(); err != nil {
		return AttachResult{BootID: req.BootID, Generation: req.Generation, Err: err.Error(), Dirty: true}
	}
	codecs := req.Codecs
	uri := req.Slot.URI
	if req.Offset > 0 {
		base := req.Slot.BaseURI
		if base == "" {
			base = req.Slot.URI
		}
		uri = cues.ForHandoffSnapshot(base, req.Slot.TrackID, cueFromSnapshot(req.Slot.Cue),
			req.Slot.Cue.HasCue, req.Offset.Seconds())
	}
	cmd := mixer.StationAttachCommand{
		Generation: req.Generation,
		BootID:     req.BootID,
		Token:      req.Token,
		SlotID:     string(req.Slot.ID),
		URI:        annotateTokenURI(uri, string(req.Slot.ID), req.Token),
		Codecs:     codecs,
		Offset:     req.Offset.Seconds(),
	}
	var status mixer.StationControlStatus
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		status, err = mixer.StationAttach(p.StationID, cmd)
		if err == nil {
			break
		}
		var ce *mixer.ControlError
		if !errors.As(err, &ce) {
			return attachFailure(req, status, err)
		}
		if ce.Reason == "stale_boot" && status.BootID != "" && status.BootID != cmd.BootID {
			cmd.BootID = status.BootID
			continue
		}
		if ce.Reason == "stale_generation" && status.Generation >= cmd.Generation {
			cmd.Generation = status.Generation + 1
			continue
		}
		return attachFailure(req, status, err)
	}
	if err != nil {
		return attachFailure(req, status, err)
	}
	poll := p.PollEvery
	if poll <= 0 {
		poll = 50 * time.Millisecond
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		if status.Code != "ok" {
			return attachFailure(req, status, fmt.Errorf("mixer attach rejected: %s", status.Reason))
		}
		if status.Generation != cmd.Generation {
			return attachFailure(req, status, fmt.Errorf("mixer accepted generation %d, want %d", status.Generation, cmd.Generation))
		}
		if status.ObservedToken == req.Token && status.ObservedSlot == string(req.Slot.ID) {
			return AttachResult{
				BootID:         status.BootID,
				Generation:     status.Generation,
				Token:          status.Token,
				SlotID:         SlotID(status.SlotID),
				ObservedOffset: time.Duration(status.Elapsed * float64(time.Second)),
			}
		}
		if err := ctx.Err(); err != nil {
			return attachFailure(req, status, err)
		}
		if time.Now().After(deadline) {
			return attachFailure(req, status, fmt.Errorf("attach token was not observed before timeout"))
		}
		select {
		case <-ctx.Done():
			return attachFailure(req, status, ctx.Err())
		case <-time.After(poll):
		}
		status, err = mixer.StationControlStatusFor(p.StationID)
		if err != nil {
			return AttachResult{
				BootID:     req.BootID,
				Generation: req.Generation,
				SlotID:     req.Slot.ID,
				Err:        err.Error(),
				Dirty:      true,
			}
		}
	}
}

func attachFailure(req AttachRequest, status mixer.StationControlStatus, err error) AttachResult {
	res := AttachResult{
		BootID:     req.BootID,
		Generation: req.Generation,
		Token:      req.Token,
		SlotID:     req.Slot.ID,
		Err:        err.Error(),
		Dirty:      true,
	}
	if status.Code != "" {
		res.BootID = status.BootID
		res.Generation = status.Generation
		res.Token = status.Token
		res.SlotID = SlotID(status.SlotID)
	}
	return res
}

// Detach stops station mounts and clears the request source, returning clean
// only when the handler confirms the requested generation and no active token.
func (p MixerPort) Detach(ctx context.Context, req DetachRequest) DetachResult {
	if err := ctx.Err(); err != nil {
		return DetachResult{BootID: req.BootID, Generation: req.Generation, Err: err.Error()}
	}
	gen, boot := req.Generation, req.BootID
	var status mixer.StationControlStatus
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		status, err = mixer.StationDetach(p.StationID, gen, boot)
		if err == nil {
			break
		}
		var ce *mixer.ControlError
		if !errors.As(err, &ce) {
			break
		}
		if ce.Reason == "stale_boot" && status.BootID != "" && status.BootID != boot {
			boot = status.BootID
			gen = status.Generation + 1
			if gen <= req.Generation {
				gen = req.Generation + 1
			}
			continue
		}
		if ce.Reason == "stale_generation" && status.Generation >= gen {
			gen = status.Generation + 1
			continue
		}
		break
	}
	if err != nil {
		res := DetachResult{BootID: boot, Generation: gen, Err: err.Error(), DirtyReason: err.Error()}
		if status.Code != "" {
			res.BootID = status.BootID
			res.Generation = status.Generation
		}
		return res
	}
	if status.Generation != gen || status.Token != "" {
		return DetachResult{
			BootID:      status.BootID,
			Generation:  status.Generation,
			DirtyReason: fmt.Sprintf("source still attached token=%q generation=%d", status.Token, status.Generation),
		}
	}
	return DetachResult{BootID: status.BootID, Generation: status.Generation, Clean: true}
}

func mixerAmbiguousApplied(stationID string, reqGeneration uint64, bootID string) bool {
	status, err := mixer.StationControlStatusFor(stationID)
	return err == nil && status.Generation == reqGeneration && status.BootID == bootID
}

// Enqueue adds the next request to the active source without resetting it.
func (p MixerPort) Enqueue(ctx context.Context, req EnqueueRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	boot := req.BootID
	slotURI := annotateTokenURI(req.Slot.URI, string(req.Slot.ID), req.Token)
	status, err := mixer.StationEnqueue(p.StationID, req.Generation, boot, req.Token,
		string(req.Slot.ID), slotURI)
	if err != nil {
		var ce *mixer.ControlError
		if errors.As(err, &ce) && ce.Reason == "stale_boot" && status.BootID != "" && status.BootID != boot {
			boot = status.BootID
			status, err = mixer.StationEnqueue(p.StationID, req.Generation, boot, req.Token,
				string(req.Slot.ID), slotURI)
		}
		if err != nil {
			var ce2 *mixer.ControlError
			if errors.As(err, &ce2) {
				return err
			}
			if mixerAmbiguousApplied(p.StationID, req.Generation, boot) {
				return nil
			}
			return err
		}
	}
	return nil
}

// Skip cuts the current source track.
func (p MixerPort) Skip(ctx context.Context, req SkipRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	boot := req.BootID
	status, err := mixer.StationSkip(p.StationID, req.Generation, boot)
	if err != nil {
		var ce *mixer.ControlError
		if errors.As(err, &ce) && ce.Reason == "stale_boot" && status.BootID != "" && status.BootID != boot {
			boot = status.BootID
			status, err = mixer.StationSkip(p.StationID, req.Generation, boot)
		}
		if err != nil {
			var ce2 *mixer.ControlError
			if errors.As(err, &ce2) {
				return err
			}
			if mixerAmbiguousApplied(p.StationID, req.Generation, boot) {
				return nil
			}
			return err
		}
	}
	return nil
}

// ClearWaiting clears waiting requests without resetting the current source.
func (p MixerPort) ClearWaiting(ctx context.Context, req ClearWaitingRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	boot := req.BootID
	status, err := mixer.StationClearWaiting(p.StationID, req.Generation, boot, string(req.SlotID))
	if err != nil {
		var ce *mixer.ControlError
		if errors.As(err, &ce) {
			if ce.Reason == "already_current" {
				return ErrTargetAlreadyCurrent
			}
			if ce.Reason == "stale_boot" && status.BootID != "" && status.BootID != boot {
				boot = status.BootID
				status, err = mixer.StationClearWaiting(p.StationID, req.Generation, boot, string(req.SlotID))
			}
		}
		if err != nil {
			var ce2 *mixer.ControlError
			if errors.As(err, &ce2) {
				if ce2.Reason == "already_current" {
					return ErrTargetAlreadyCurrent
				}
				return err
			}
			if mixerAmbiguousApplied(p.StationID, req.Generation, boot) {
				return nil
			}
			return err
		}
	}
	return nil
}

// Observe reads the station control handler readback.
func (p MixerPort) Observe(ctx context.Context) (TransportObservation, error) {
	if err := ctx.Err(); err != nil {
		return TransportObservation{}, err
	}
	status, err := mixer.StationControlStatusFor(p.StationID)
	if err != nil {
		return TransportObservation{}, err
	}
	return TransportObservation{
		BootID:        status.BootID,
		Generation:    status.Generation,
		Token:         status.Token,
		SlotID:        SlotID(status.SlotID),
		ObservedToken: status.ObservedToken,
		ObservedSlot:  SlotID(status.ObservedSlot),
		LastLine:      status.LastLine,
		QueueLen:      status.QueueLen,
		Current:       status.Current,
		Elapsed:       time.Duration(status.Elapsed * float64(time.Second)),
	}, nil
}

// SetMount starts or stops one encoder mount without resetting the source.
func (p MixerPort) SetMount(ctx context.Context, req MountRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	boot := req.BootID
	call := func() (mixer.StationControlStatus, error) {
		if req.Start {
			return mixer.StationStartMount(p.StationID, req.Generation, boot, req.Codec)
		}
		return mixer.StationStopMount(p.StationID, req.Generation, boot, req.Codec)
	}
	status, err := call()
	if err != nil {
		var ce *mixer.ControlError
		if errors.As(err, &ce) && ce.Reason == "stale_boot" && status.BootID != "" && status.BootID != boot {
			boot = status.BootID
			status, err = call()
		}
		if err != nil {
			var ce2 *mixer.ControlError
			if errors.As(err, &ce2) {
				return err
			}
			if mixerAmbiguousApplied(p.StationID, req.Generation, boot) {
				return nil
			}
			return err
		}
	}
	return nil
}

// StartMount starts one additional encoder mount without resetting the source.
func (p MixerPort) StartMount(generation uint64, bootID, codec string) error {
	_, err := mixer.StationStartMount(p.StationID, generation, bootID, codec)
	return err
}

// StopMount stops one encoder mount without resetting the source.
func (p MixerPort) StopMount(generation uint64, bootID, codec string) error {
	_, err := mixer.StationStopMount(p.StationID, generation, bootID, codec)
	return err
}
