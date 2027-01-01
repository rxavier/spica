package station

import (
	"bufio"
	"context"
	"encoding/base64"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/mixer"
)

func stationControlReply(code string, gen uint64, boot, token, slot, obsToken, obsSlot, line string, qlen int, current bool, elapsed float64, reason string) string {
	cur := "0"
	if current {
		cur = "1"
	}
	enc := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	return strings.Join([]string{
		code, strconv.FormatUint(gen, 10), enc(boot), enc(token), enc(slot),
		enc(obsToken), enc(obsSlot), enc(line), strconv.Itoa(qlen), cur,
		strconv.FormatFloat(elapsed, 'f', -1, 64), enc(reason),
	}, "|")
}

func startStationFake(t *testing.T, handler func(int, string) string) (func() []string, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var lines []string
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimRight(line, "\r\n")
					mu.Lock()
					lines = append(lines, line)
					idx := len(lines)
					mu.Unlock()
					reply := handler(idx, line)
					if _, err := c.Write([]byte(reply + "\r\nEND\r\n")); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}, ln.Addr().String()
}

func setStationMixer(t *testing.T, addr string) {
	t.Helper()
	old := config.LiqTelnet
	config.LiqTelnet = addr
	mixer.CloseSession()
	t.Cleanup(func() {
		mixer.CloseSession()
		config.LiqTelnet = old
	})
}

func TestMixerPortAttachWaitsForObservedToken(t *testing.T) {
	statusCalls := 0
	lines, addr := startStationFake(t, func(_ int, line string) string {
		if strings.HasPrefix(line, "ctl_s attach|") {
			return stationControlReply("ok", 4, "boot-1", "s:4", "s", "", "", "", 1, false, 0, "")
		}
		if line == "ctl_s status" {
			statusCalls++
			if statusCalls == 1 {
				return stationControlReply("ok", 4, "boot-1", "s:4", "s", "", "", "", 0, false, 0, "")
			}
			return stationControlReply("ok", 4, "boot-1", "s:4", "s", "s:4", "s", "A - B", 0, true, 2.5, "")
		}
		return stationControlReply("error", 0, "", "", "", "", "", "", 0, false, 0, "unexpected")
	})
	setStationMixer(t, addr)
	port := MixerPort{StationID: "s", PollEvery: time.Millisecond, Timeout: time.Second}
	req := AttachRequest{
		Generation: 4,
		BootID:     "boot-1",
		Token:      "s:4",
		Slot:       Slot{ID: "s", URI: "http://example/audio", Cue: CueSnapshot{}},
		Offset:     1500 * time.Millisecond,
		Codecs:     []string{"mp3"},
	}
	res := port.Attach(context.Background(), req)
	if res.Err != "" || res.Dirty || res.Token != "s:4" || res.SlotID != "s" || res.ObservedOffset != 2500*time.Millisecond || res.BootID != "boot-1" {
		t.Fatalf("attach result = %+v", res)
	}
	if statusCalls < 2 {
		t.Fatalf("attach did not wait for observed token: statusCalls=%d", statusCalls)
	}
	got := lines()
	var attachLine string
	for _, line := range got {
		if strings.HasPrefix(line, "ctl_s attach|") {
			attachLine = line
		}
	}
	if attachLine == "" {
		t.Fatalf("no attach line in %v", got)
	}
	parts := strings.Split(strings.TrimPrefix(attachLine, "ctl_s "), "|")
	rawURI, err := base64.StdEncoding.DecodeString(parts[5])
	if err != nil {
		t.Fatal(err)
	}
	uri := string(rawURI)
	if !strings.Contains(uri, `liq_slot_id="s"`) || !strings.Contains(uri, `liq_attach_id="s:4"`) {
		t.Fatalf("attach URI missing tokens: %q", uri)
	}
}

func TestMixerPortAttachAppliesOffsetAndHandoffCue(t *testing.T) {
	lines, addr := startStationFake(t, func(_ int, line string) string {
		if strings.HasPrefix(line, "ctl_s attach|") {
			return stationControlReply("ok", 4, "boot-1", "s:4", "s", "s:4", "s", "", 0, true, 0, "")
		}
		if line == "ctl_s status" {
			return stationControlReply("ok", 4, "boot-1", "s:4", "s", "s:4", "s", "A - B", 0, true, 0, "")
		}
		return stationControlReply("error", 0, "", "", "", "", "", "", 0, false, 0, "unexpected")
	})
	setStationMixer(t, addr)
	port := MixerPort{StationID: "s", Timeout: time.Second}
	res := port.Attach(context.Background(), AttachRequest{
		Generation: 4, BootID: "boot-1", Token: "s:4",
		Slot:   Slot{ID: "s", TrackID: "t1", URI: "annotate:liq_track_id=\"t1\":http://example/raw", BaseURI: "http://example/raw"},
		Offset: 2500 * time.Millisecond,
		Codecs: []string{"mp3"},
	})
	if res.Err != "" || res.Dirty {
		t.Fatalf("attach result = %+v", res)
	}
	var attachLine string
	for _, line := range lines() {
		if strings.HasPrefix(line, "ctl_s attach|") {
			attachLine = line
		}
	}
	parts := strings.Split(strings.TrimPrefix(attachLine, "ctl_s "), "|")
	rawURI, err := base64.StdEncoding.DecodeString(parts[5])
	if err != nil {
		t.Fatal(err)
	}
	uri := string(rawURI)
	if !strings.Contains(uri, "liq_cue_in=2.5") || !strings.Contains(uri, `liq_handoff="1"`) {
		t.Fatalf("mid-song attach URI missing handoff offset: %q", uri)
	}
	if !strings.Contains(uri, `liq_track_id="t1"`) {
		t.Fatalf("mid-song attach URI missing track id: %q", uri)
	}
}

func TestMixerPortAttachRejectionIsDirty(t *testing.T) {
	_, addr := startStationFake(t, func(_ int, line string) string {
		return stationControlReply("error", 2, "boot-1", "", "", "", "", "", 0, false, 0, "stale_generation")
	})
	setStationMixer(t, addr)
	port := MixerPort{StationID: "s", Timeout: time.Second}
	res := port.Attach(context.Background(), AttachRequest{
		Generation: 1, BootID: "boot-1", Token: "s:1", Slot: Slot{ID: "s", URI: "u"},
	})
	if !res.Dirty || res.Err == "" {
		t.Fatalf("rejected attach result = %+v", res)
	}
}

func TestMixerPortDetachConfirmsClean(t *testing.T) {
	_, addr := startStationFake(t, func(_ int, line string) string {
		if strings.HasPrefix(line, "ctl_s detach|") {
			return stationControlReply("ok", 5, "boot-1", "", "", "", "", "", 0, false, 0, "")
		}
		return stationControlReply("error", 0, "", "", "", "", "", "", 0, false, 0, "unexpected")
	})
	setStationMixer(t, addr)
	port := MixerPort{StationID: "s"}
	res := port.Detach(context.Background(), DetachRequest{Generation: 5, BootID: "boot-1", Reason: "no demand"})
	if res.Err != "" || res.DirtyReason != "" || !res.Clean || res.Generation != 5 {
		t.Fatalf("detach result = %+v", res)
	}
}

func TestMixerPortDetachWithTokenStillSetIsDirty(t *testing.T) {
	_, addr := startStationFake(t, func(_ int, line string) string {
		return stationControlReply("ok", 5, "boot-1", "still:5", "s", "", "", "", 0, false, 0, "")
	})
	setStationMixer(t, addr)
	port := MixerPort{StationID: "s"}
	res := port.Detach(context.Background(), DetachRequest{Generation: 5, BootID: "boot-1"})
	if res.Clean || res.DirtyReason == "" {
		t.Fatalf("dirty detach result = %+v", res)
	}
}
