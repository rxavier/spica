package mixer

import (
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
)

// StationControlStatus is the mixer-side readback for one station control
// handler. Token/Slot are the accepted source identity; ObservedToken/Slot are
// the values last stamped by source metadata.
type StationControlStatus struct {
	Code          string
	Generation    uint64
	BootID        string
	Token         string
	SlotID        string
	ObservedToken string
	ObservedSlot  string
	LastLine      string
	QueueLen      int
	Current       bool
	Elapsed       float64
	Reason        string
}

// ControlError reports a mixer handler rejection while still returning the
// status readback that accompanied it.
type ControlError struct {
	Status StationControlStatus
	Reason string
}

func (e *ControlError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("mixer control: %s (%s)", e.Status.Code, e.Reason)
	}
	return fmt.Sprintf("mixer control: %s", e.Status.Code)
}

// StationAttachCommand is the wire request for an idempotent attach.
type StationAttachCommand struct {
	Generation uint64
	BootID     string
	Token      string
	SlotID     string
	URI        string
	Codecs     []string
	Offset     float64
}

func b64(value string) string { return base64.StdEncoding.EncodeToString([]byte(value)) }

func decodeField(fields []string, index int) (string, error) {
	if index >= len(fields) {
		return "", fmt.Errorf("mixer control reply has %d fields, want %d", len(fields), index+1)
	}
	raw, err := base64.StdEncoding.DecodeString(fields[index])
	if err != nil {
		return "", fmt.Errorf("mixer control field %d: %w", index, err)
	}
	return string(raw), nil
}

func parseControlStatus(reply string) (StationControlStatus, error) {
	fields := strings.Split(strings.TrimSpace(reply), "|")
	if len(fields) != 12 {
		return StationControlStatus{}, fmt.Errorf("mixer control reply has %d fields, want 12: %q", len(fields), reply)
	}
	status := StationControlStatus{Code: fields[0]}
	var err error
	if status.Generation, err = strconv.ParseUint(fields[1], 10, 64); err != nil {
		return StationControlStatus{}, fmt.Errorf("mixer control generation: %w", err)
	}
	if status.BootID, err = decodeField(fields, 2); err != nil {
		return StationControlStatus{}, err
	}
	if status.Token, err = decodeField(fields, 3); err != nil {
		return StationControlStatus{}, err
	}
	if status.SlotID, err = decodeField(fields, 4); err != nil {
		return StationControlStatus{}, err
	}
	if status.ObservedToken, err = decodeField(fields, 5); err != nil {
		return StationControlStatus{}, err
	}
	if status.ObservedSlot, err = decodeField(fields, 6); err != nil {
		return StationControlStatus{}, err
	}
	if status.LastLine, err = decodeField(fields, 7); err != nil {
		return StationControlStatus{}, err
	}
	if status.QueueLen, err = strconv.Atoi(fields[8]); err != nil {
		return StationControlStatus{}, fmt.Errorf("mixer control queue length: %w", err)
	}
	status.Current = fields[9] == "1"
	if status.Elapsed, err = strconv.ParseFloat(fields[10], 64); err != nil {
		return StationControlStatus{}, fmt.Errorf("mixer control elapsed: %w", err)
	}
	if status.Reason, err = decodeField(fields, 11); err != nil {
		return StationControlStatus{}, err
	}
	return status, nil
}

func stationControl(stationID, payload string) (StationControlStatus, error) {
	if stationID == "" || strings.ContainsAny(stationID, " \t\r\n|") {
		return StationControlStatus{}, fmt.Errorf("invalid station id %q", stationID)
	}
	reply, err := Command("ctl_" + stationID + " " + payload)
	if err != nil {
		return StationControlStatus{}, err
	}
	status, err := parseControlStatus(reply)
	if err != nil {
		return StationControlStatus{}, err
	}
	if status.Code != "ok" {
		return status, &ControlError{Status: status, Reason: status.Reason}
	}
	return status, nil
}

// StationControlStatusFor asks the station handler for its current readback.
func StationControlStatusFor(stationID string) (StationControlStatus, error) {
	return stationControl(stationID, "status")
}

// StationAttach sends one idempotent attach operation to the station handler.
func StationAttach(stationID string, req StationAttachCommand) (StationControlStatus, error) {
	payload := "attach|" + strconv.FormatUint(req.Generation, 10) + "|" +
		b64(req.BootID) + "|" + b64(req.Token) + "|" + b64(req.SlotID) + "|" +
		b64(req.URI) + "|" + b64(strings.Join(req.Codecs, ",")) + "|" +
		strconv.FormatFloat(req.Offset, 'g', -1, 64)
	return stationControl(stationID, payload)
}

// StationDetach clears the station queue/source and stops station encoders.
func StationDetach(stationID string, generation uint64, bootID string) (StationControlStatus, error) {
	payload := "detach|" + strconv.FormatUint(generation, 10) + "|" + b64(bootID)
	return stationControl(stationID, payload)
}

// StationEnqueue asks the station handler to append the next request without
// resetting the active source. Repeating the same generation/token is
// idempotent.
func StationEnqueue(stationID string, generation uint64, bootID, token, slotID, uri string) (StationControlStatus, error) {
	payload := "enqueue|" + strconv.FormatUint(generation, 10) + "|" +
		b64(bootID) + "|" + b64(token) + "|" + b64(slotID) + "|" + b64(uri)
	return stationControl(stationID, payload)
}

// StationSkip asks the station handler to cut the current source track.
func StationSkip(stationID string, generation uint64, bootID string) (StationControlStatus, error) {
	payload := "skip|" + strconv.FormatUint(generation, 10) + "|" + b64(bootID)
	return stationControl(stationID, payload)
}

// StationClearWaiting clears waiting requests without resetting the current
// source track.
func StationClearWaiting(stationID string, generation uint64, bootID, slotID string) (StationControlStatus, error) {
	payload := "clear_waiting|" + strconv.FormatUint(generation, 10) + "|" + b64(bootID) + "|" + b64(slotID)
	return stationControl(stationID, payload)
}

// StationStartMount starts one additional encoder mount without resetting the
// station source.
func StationStartMount(stationID string, generation uint64, bootID, codec string) (StationControlStatus, error) {
	return stationMount(stationID, "start_mount", generation, bootID, codec)
}

// StationStopMount stops one encoder mount without resetting the station
// source.
func StationStopMount(stationID string, generation uint64, bootID, codec string) (StationControlStatus, error) {
	return stationMount(stationID, "stop_mount", generation, bootID, codec)
}

func stationMount(stationID, op string, generation uint64, bootID, codec string) (StationControlStatus, error) {
	payload := op + "|" + strconv.FormatUint(generation, 10) + "|" + b64(bootID) + "|" + b64(codec)
	return stationControl(stationID, payload)
}
