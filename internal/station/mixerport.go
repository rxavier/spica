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
		uri = cues.ForHandoffURI(p.Station, req.Slot.TrackID, base, req.Offset.Seconds())
	}
	cmd := mixer.StationAttachCommand{
		Generation: req.Generation,
		BootID:     req.BootID,
		Token:      req.Token,
		SlotID:     string(req.Slot.ID),
		URI:        annotateTokenURI(uri, string(req.Slot.ID), req.Token),
		Codecs:     codecs,
	}
	status, err := mixer.StationAttach(p.StationID, cmd)
	if err != nil {
		var ce *mixer.ControlError
		if errors.As(err, &ce) && ce.Reason == "stale_boot" && status.BootID != "" && status.BootID != cmd.BootID {
			cmd.BootID = status.BootID
			status, err = mixer.StationAttach(p.StationID, cmd)
		}
		if err != nil {
			return attachFailure(req, status, err)
		}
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
		if status.Generation != req.Generation {
			return attachFailure(req, status, fmt.Errorf("mixer accepted generation %d, want %d", status.Generation, req.Generation))
		}
		if status.ObservedToken == req.Token && status.ObservedSlot == string(req.Slot.ID) {
			return AttachResult{
				BootID:         status.BootID,
				Generation:     status.Generation,
				Token:          status.Token,
				SlotID:         SlotID(status.SlotID),
				ObservedOffset: req.Offset,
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
		BootID:         req.BootID,
		Generation:     req.Generation,
		Token:          req.Token,
		SlotID:         req.Slot.ID,
		ObservedOffset: req.Offset,
		Err:            err.Error(),
		Dirty:          true,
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
	status, err := mixer.StationDetach(p.StationID, req.Generation, req.BootID)
	if err != nil {
		var ce *mixer.ControlError
		if errors.As(err, &ce) && ce.Reason == "stale_boot" && status.BootID != "" && status.BootID != req.BootID {
			return DetachResult{BootID: status.BootID, Generation: req.Generation, Clean: true}
		}
		res := DetachResult{BootID: req.BootID, Generation: req.Generation, Err: err.Error(), DirtyReason: err.Error()}
		if status.Code != "" {
			res.BootID = status.BootID
			res.Generation = status.Generation
		}
		return res
	}
	if status.Generation != req.Generation || status.Token != "" {
		return DetachResult{
			BootID:      status.BootID,
			Generation:  status.Generation,
			DirtyReason: fmt.Sprintf("source still attached token=%q generation=%d", status.Token, status.Generation),
		}
	}
	return DetachResult{BootID: status.BootID, Generation: status.Generation, Clean: true}
}

// Enqueue adds the next request to the active source without resetting it.
func (p MixerPort) Enqueue(ctx context.Context, req EnqueueRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := mixer.StationEnqueue(p.StationID, req.Generation, req.BootID, req.Token,
		string(req.Slot.ID), annotateTokenURI(req.Slot.URI, string(req.Slot.ID), req.Token))
	return err
}

// Skip cuts the current source track.
func (p MixerPort) Skip(ctx context.Context, req SkipRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := mixer.StationSkip(p.StationID, req.Generation, req.BootID)
	return err
}

// ClearWaiting clears waiting requests without resetting the current source.
func (p MixerPort) ClearWaiting(ctx context.Context, req ClearWaitingRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := mixer.StationClearWaiting(p.StationID, req.Generation, req.BootID)
	return err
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
