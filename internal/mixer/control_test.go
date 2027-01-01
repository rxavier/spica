package mixer

import (
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"testing"
)

func controlReply(code string, gen uint64, boot, token, slot, observedToken, observedSlot, line string, qlen int, current bool, elapsed float64, reason string) string {
	cur := "0"
	if current {
		cur = "1"
	}
	return strings.Join([]string{
		code,
		strconv.FormatUint(gen, 10),
		base64.StdEncoding.EncodeToString([]byte(boot)),
		base64.StdEncoding.EncodeToString([]byte(token)),
		base64.StdEncoding.EncodeToString([]byte(slot)),
		base64.StdEncoding.EncodeToString([]byte(observedToken)),
		base64.StdEncoding.EncodeToString([]byte(observedSlot)),
		base64.StdEncoding.EncodeToString([]byte(line)),
		strconv.Itoa(qlen),
		cur,
		strconv.FormatFloat(elapsed, 'f', -1, 64),
		base64.StdEncoding.EncodeToString([]byte(reason)),
	}, "|")
}

func decodePayloadField(t *testing.T, parts []string, index int) string {
	t.Helper()
	if index >= len(parts) {
		t.Fatalf("payload has %d fields, want index %d: %v", len(parts), index, parts)
	}
	raw, err := base64.StdEncoding.DecodeString(parts[index])
	if err != nil {
		t.Fatalf("decode field %d: %v", index, err)
	}
	return string(raw)
}

func TestStationAttachWireProtocol(t *testing.T) {
	fake, addr := startTelnet(t, func(_ int, _ string) (string, bool) {
		return controlReply("ok", 7, "boot-1", "slot-7:7", "slot-7", "slot-7:7", "slot-7", "A - B", 0, true, 12.5, ""), false
	})
	setTelnet(t, addr)
	uri := `annotate:liq_slot_id="slot-7",liq_attach_id="slot-7:7",liq_cue_in=12.5:http://example/stream|weird?id=1`
	req := StationAttachCommand{
		Generation: 7,
		BootID:     "boot-1",
		Token:      "slot-7:7",
		SlotID:     "slot-7",
		URI:        uri,
		Codecs:     []string{"mp3", "opus"},
		Offset:     4.25,
	}
	status, err := StationAttach("example", req)
	if err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	got := append([]string(nil), fake.lines...)
	fake.mu.Unlock()
	if len(got) != 1 || !strings.HasPrefix(got[0], "ctl_example attach|7|") {
		t.Fatalf("commands = %v", got)
	}
	parts := strings.Split(strings.TrimPrefix(got[0], "ctl_example "), "|")
	if len(parts) != 8 {
		t.Fatalf("attach wire parts = %v", parts)
	}
	if decodePayloadField(t, parts, 2) != "boot-1" ||
		decodePayloadField(t, parts, 3) != "slot-7:7" ||
		decodePayloadField(t, parts, 4) != "slot-7" ||
		decodePayloadField(t, parts, 5) != uri ||
		decodePayloadField(t, parts, 6) != "mp3,opus" || parts[7] != "4.25" {
		t.Fatalf("decoded attach payload mismatch: %v", parts)
	}
	if status.Code != "ok" || status.Generation != 7 || status.BootID != "boot-1" ||
		status.Token != "slot-7:7" || status.SlotID != "slot-7" ||
		status.ObservedToken != "slot-7:7" || status.ObservedSlot != "slot-7" ||
		status.LastLine != "A - B" || status.QueueLen != 0 || !status.Current ||
		status.Elapsed != 12.5 {
		t.Fatalf("status = %+v", status)
	}
}

func TestStationEnqueueAndSkipWireProtocol(t *testing.T) {
	fake, addr := startTelnet(t, func(_ int, _ string) (string, bool) {
		return controlReply("ok", 4, "boot-1", "cur:4", "cur", "cur:4", "cur", "A - B", 1, true, 5, ""), false
	})
	setTelnet(t, addr)
	if _, err := StationEnqueue("example", 4, "boot-1", "next:4", "next", "http://example/next|uri"); err != nil {
		t.Fatal(err)
	}
	if _, err := StationSkip("example", 4, "boot-1"); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	got := append([]string(nil), fake.lines...)
	fake.mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("commands = %v", got)
	}
	parts := strings.Split(strings.TrimPrefix(got[0], "ctl_example "), "|")
	if len(parts) != 6 || parts[0] != "enqueue" || parts[1] != "4" {
		t.Fatalf("enqueue wire = %v", parts)
	}
	if decodePayloadField(t, parts, 4) != "next" || decodePayloadField(t, parts, 5) != "http://example/next|uri" {
		t.Fatalf("enqueue payload = %v", parts)
	}
	skipParts := strings.Split(strings.TrimPrefix(got[1], "ctl_example "), "|")
	if len(skipParts) != 3 || skipParts[0] != "skip" || skipParts[1] != "4" {
		t.Fatalf("skip wire = %v", skipParts)
	}
}

func TestStationControlCommandsAndErrors(t *testing.T) {
	fake, addr := startTelnet(t, func(_ int, line string) (string, bool) {
		if strings.Contains(line, " detach|") {
			return controlReply("error", 3, "boot-2", "", "", "", "", "", 0, false, 0, "stale_generation"), false
		}
		return controlReply("ok", 3, "boot-2", "tok", "slot", "", "", "", 0, false, 0, ""), false
	})
	setTelnet(t, addr)
	status, err := StationDetach("example", 2, "boot-2")
	var ce *ControlError
	if !errors.As(err, &ce) {
		t.Fatalf("detach error = %v, want ControlError", err)
	}
	if ce.Reason != "stale_generation" || status.Code != "error" || status.Generation != 3 {
		t.Fatalf("status = %+v err=%v", status, err)
	}
	if _, err := StationStartMount("example", 3, "boot-2", "opus"); err != nil {
		t.Fatal(err)
	}
	if _, err := StationStopMount("example", 3, "boot-2", "mp3"); err != nil {
		t.Fatal(err)
	}
	if _, err := StationControlStatusFor("example"); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	got := append([]string(nil), fake.lines...)
	fake.mu.Unlock()
	if len(got) != 4 {
		t.Fatalf("commands = %v", got)
	}
	if parts := strings.Split(got[1], "|"); parts[0] != "ctl_example start_mount" || parts[1] != "3" {
		t.Fatalf("start_mount wire = %v", parts)
	}
	if parts := strings.Split(got[2], "|"); parts[0] != "ctl_example stop_mount" || parts[1] != "3" {
		t.Fatalf("stop_mount wire = %v", parts)
	}
	if got[3] != "ctl_example status" {
		t.Fatalf("status line = %q", got[3])
	}
	if decodePayloadField(t, strings.Split(got[1], "|"), 3) != "opus" {
		t.Fatalf("codec not encoded: %q", got[1])
	}
}
