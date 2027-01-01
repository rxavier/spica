//go:build integration

package stationruntime

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/liqgen"
	"github.com/rxavier/spica/internal/mixer"
	"github.com/rxavier/spica/internal/station"
)

const (
	itLiquidsoapImage = "savonet/liquidsoap:v2.4.7"
	itIcecastImage    = "infiniteproject/icecast@sha256:cd506cf3dfe31ce05fd37d7e672dbd1213e7255cc93d28ecf5a3b547af4e162c"
)

func itRun(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeTone(t *testing.T, path string, freq float64, seconds int) {
	t.Helper()
	const rate = 44100
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	write := func(v any) {
		if err := binary.Write(f, binary.LittleEndian, v); err != nil {
			t.Fatal(err)
		}
	}
	dataLen := uint32(rate * seconds * 2 * 2)
	write([4]byte{'R', 'I', 'F', 'F'})
	write(uint32(36 + dataLen))
	write([4]byte{'W', 'A', 'V', 'E'})
	write([4]byte{'f', 'm', 't', ' '})
	write(uint32(16))
	write(uint16(1))
	write(uint16(2))
	write(uint32(rate))
	write(uint32(rate * 2 * 2))
	write(uint16(4))
	write(uint16(16))
	write([4]byte{'d', 'a', 't', 'a'})
	write(dataLen)
	buf := make([]byte, 0, 4096)
	for i := 0; i < rate*seconds; i++ {
		v := int16(12000 * math.Sin(2*math.Pi*freq*float64(i)/rate))
		buf = buf[:0]
		buf = binary.LittleEndian.AppendUint16(buf, uint16(v))
		buf = binary.LittleEndian.AppendUint16(buf, uint16(v))
		if _, err := f.Write(buf); err != nil {
			t.Fatal(err)
		}
	}
}

func writeToneStep(t *testing.T, path string, firstFreq, secondFreq float64, switchSecond, seconds int) {
	t.Helper()
	const rate = 44100
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	write := func(v any) {
		if err := binary.Write(f, binary.LittleEndian, v); err != nil {
			t.Fatal(err)
		}
	}
	dataLen := uint32(rate * seconds * 2 * 2)
	write([4]byte{'R', 'I', 'F', 'F'})
	write(uint32(36 + dataLen))
	write([4]byte{'W', 'A', 'V', 'E'})
	write([4]byte{'f', 'm', 't', ' '})
	write(uint32(16))
	write(uint16(1))
	write(uint16(2))
	write(uint32(rate))
	write(uint32(rate * 2 * 2))
	write(uint16(4))
	write(uint16(16))
	write([4]byte{'d', 'a', 't', 'a'})
	write(dataLen)
	buf := make([]byte, 0, 4096)
	for i := 0; i < rate*seconds; i++ {
		freq := firstFreq
		if i >= rate*switchSecond {
			freq = secondFreq
		}
		v := int16(12000 * math.Sin(2*math.Pi*freq*float64(i)/rate))
		buf = buf[:0]
		buf = binary.LittleEndian.AppendUint16(buf, uint16(v))
		buf = binary.LittleEndian.AppendUint16(buf, uint16(v))
		if _, err := f.Write(buf); err != nil {
			t.Fatal(err)
		}
	}
}

func dominantToneHz(t *testing.T, raw []byte, sampleRate float64) float64 {
	t.Helper()
	if len(raw) < 4 {
		t.Fatalf("no decoded audio: %d bytes", len(raw))
	}
	samples := len(raw) / 2
	if samples == 0 {
		t.Fatal("no decoded samples")
	}
	crossings := 0
	armed := false
	for i := 0; i+1 < len(raw); i += 2 {
		v := int16(binary.LittleEndian.Uint16(raw[i : i+2]))
		if v < -1000 {
			armed = true
		}
		if armed && v > 1000 {
			crossings++
			armed = false
		}
	}
	seconds := float64(samples) / sampleRate
	return float64(crossings) / seconds
}

func captureStreamToneHz(t *testing.T, url string) float64 {
	t.Helper()
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error",
		"-rw_timeout", "5000000", "-i", url, "-t", "1.0", "-f", "s16le", "-ac", "1", "-ar", "44100", "pipe:1")
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			t.Fatalf("decode listener stream %s: %v: %s", url, err, ee.Stderr)
		}
		t.Fatalf("decode listener stream %s: %v", url, err)
	}
	return dominantToneHz(t, out, 44100)
}

type itSelector struct {
	tracks []string
	index  int
}

func (s *itSelector) Select(_ context.Context, _ station.SelectionInput) (station.Slot, error) {
	if s.index >= len(s.tracks) {
		s.index = 0
	}
	id := s.tracks[s.index]
	s.index++
	return station.Slot{
		TrackID: id,
		URI:     "/data/" + id + ".wav",
		Reason:  "Integration",
		Cue:     station.CueSnapshot{EffectiveDuration: 10 * time.Second},
	}, nil
}

func TestRealLiquidsoapControlLifecycle(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker unavailable")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeToneStep(t, filepath.Join(dir, "t1.wav"), 440, 880, 5, 10)
	writeTone(t, filepath.Join(dir, "t2.wav"), 660, 10)
	icecast := `<?xml version="1.0" encoding="UTF-8"?>
<icecast>
  <location>Test</location><admin>admin@example.com</admin><hostname>localhost</hostname>
  <limits><clients>25</clients><sources>8</sources><queue-size>524288</queue-size><client-timeout>30</client-timeout><header-timeout>15</header-timeout><source-timeout>10</source-timeout><burst-size>65536</burst-size></limits>
  <authentication><source-password>secret</source-password><relay-password>secret</relay-password><admin-user>admin</admin-user><admin-password>secret</admin-password></authentication>
  <listen-socket><port>8000</port></listen-socket>
  <paths><logdir>/tmp</logdir><webroot>/usr/share/icecast/web</webroot><adminroot>/usr/share/icecast/admin</adminroot></paths>
  <logging><accesslog>access.log</accesslog><errorlog>error.log</errorlog><loglevel>3</loglevel></logging>
</icecast>`
	if err := os.WriteFile(filepath.Join(dir, "icecast.xml"), []byte(icecast), 0o644); err != nil {
		t.Fatal(err)
	}

	oldState, oldConfig := config.StateDir, config.ConfigDir
	oldHost, oldPort, oldPublic := config.IcecastOutputHost, config.IcecastOutputPort, config.PublicURL
	oldRate := config.StreamRate
	oldTelnet := config.LiqTelnet
	config.StateDir, config.ConfigDir = dir, dir
	config.IcecastOutputHost, config.IcecastOutputPort, config.PublicURL, config.StreamRate = "icecast", 8000, "", 44100
	defer func() {
		config.StateDir, config.ConfigDir = oldState, oldConfig
		config.IcecastOutputHost, config.IcecastOutputPort, config.PublicURL = oldHost, oldPort, oldPublic
		config.StreamRate = oldRate
		config.LiqTelnet = oldTelnet
		mixer.CloseSession()
	}()
	stations := []*config.Station{{ID: "it", Name: "IT", StreamSet: []string{"mp3"}}}
	if err := os.WriteFile(filepath.Join(dir, "spica.liq"), []byte(liqgen.Render(stations, "secret")), 0o644); err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	telnetPort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	iceLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	icePort := iceLn.Addr().(*net.TCPAddr).Port
	_ = iceLn.Close()
	suffix := fmt.Sprintf("%d", os.Getpid())
	netName := "spica-it-net-" + suffix
	iceName := "spica-it-ice-" + suffix
	mixName := "spica-it-mix-" + suffix
	itRun(t, "network", "create", netName)
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", mixName, iceName).Run()
		_ = exec.Command("docker", "network", "rm", netName).Run()
	})
	itRun(t, "run", "-d", "--name", iceName, "--network", netName, "--network-alias", "icecast",
		"--user", "100:65533",
		"-p", fmt.Sprintf("127.0.0.1:%d:8000", icePort),
		"-v", filepath.Join(dir, "icecast.xml")+":/etc/icecast.xml:ro", itIcecastImage)
	itRun(t, "run", "-d", "--name", mixName, "--network", netName,
		"-p", fmt.Sprintf("127.0.0.1:%d:1234", telnetPort),
		"-v", dir+":/data", "-w", "/data", itLiquidsoapImage, "/data/spica.liq")
	config.LiqTelnet = fmt.Sprintf("127.0.0.1:%d", telnetPort)
	mixer.CloseSession()

	var boot string
	deadline := time.Now().Add(15 * time.Second)
	for {
		st, err := mixer.StationControlStatusFor("it")
		if err == nil && st.BootID != "" {
			boot = st.BootID
			break
		}
		if time.Now().After(deadline) {
			logs, _ := exec.Command("docker", "logs", mixName).CombinedOutput()
			t.Fatalf("mixer did not expose control handler: %v\n%s", err, logs)
		}
		time.Sleep(200 * time.Millisecond)
	}

	machine := station.NewMachine("it", station.Policy{
		PickOffAir: true,
		IdleGrace:  300 * time.Millisecond,
		Codecs:     []string{"mp3"},
	})
	rt := station.NewRuntime(machine, station.MixerPort{StationID: "it", Station: stations[0], PollEvery: 20 * time.Millisecond, Timeout: 5 * time.Second},
		boot, &itSelector{tracks: []string{"t1", "t2", "t3"}}, time.Now)
	defer rt.Close()
	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	if err := rt.Listen(true); err != nil {
		t.Fatal(err)
	}
	wait := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(12 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			_ = rt.Tick()
			time.Sleep(50 * time.Millisecond)
		}
		d, _ := rt.Diagnostics()
		st, _ := mixer.StationControlStatusFor("it")
		logs, _ := exec.Command("docker", "logs", "--tail", "80", mixName).CombinedOutput()
		t.Fatalf("timed out waiting for %s: diag=%+v status=%+v\nlogs:\n%s", what, d, st, logs)
	}
	wait("attached", func() bool {
		tr, _ := rt.Transport()
		return tr.Phase == station.TransportAttached
	})
	st, err := mixer.StationControlStatusFor("it")
	if err != nil {
		t.Fatal(err)
	}
	if st.Token == "" || st.ObservedToken != st.Token || !st.Current {
		t.Fatalf("attached status = %+v", st)
	}
	snap, _ := rt.Snapshot()
	if snap.Current == nil || snap.Current.TrackID != "t1" || !snap.Airings[0].Heard {
		t.Fatalf("runtime after attach: current=%+v airings=%+v", snap.Current, snap.Airings)
	}

	// Let the actor enqueue the next slot, then park and reconnect while t1 is
	// already in its second (880 Hz) half. The reattached listener must hear the
	// second half, not restart t1 from 0, and the dispatched next must survive.
	wait("next dispatched", func() bool {
		snap, _ := rt.Snapshot()
		return len(snap.Queued) == 1 && snap.Queued[0].Status == station.SlotDispatched
	})
	time.Sleep(4200 * time.Millisecond)
	if err := rt.Listen(false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(350 * time.Millisecond)
	wait("parked before mid-song reconnect", func() bool {
		tr, _ := rt.Transport()
		return tr.Phase == station.TransportParked
	})
	if err := rt.Listen(true); err != nil {
		t.Fatal(err)
	}
	wait("reattached mid-song", func() bool {
		tr, _ := rt.Transport()
		return tr.Phase == station.TransportAttached
	})
	mid, err := mixer.StationControlStatusFor("it")
	if err != nil {
		t.Fatal(err)
	}
	if mid.Elapsed < 4.0 || mid.Elapsed > 8.0 {
		t.Fatalf("mixer logical elapsed after mid-song reattach = %.1fs, want the ongoing position", mid.Elapsed)
	}
	freq := captureStreamToneHz(t, fmt.Sprintf("http://127.0.0.1:%d/it.mp3", icePort))
	if freq < 650 || freq > 1100 {
		t.Fatalf("mid-song handoff tone = %.0f Hz, want ~880 Hz (not restarted 440 Hz)", freq)
	}
	wait("next still dispatched after reattach", func() bool {
		snap, _ := rt.Snapshot()
		return len(snap.Queued) == 1 && snap.Queued[0].Status == station.SlotDispatched
	})
	res, err := rt.Skip()
	if err != nil || res.TrackID != "t2" || !res.Cut {
		t.Fatalf("skip result = %+v err=%v", res, err)
	}
	wait("observed skip transition", func() bool {
		snap, _ := rt.Snapshot()
		return snap.Current != nil && snap.Current.TrackID == "t2"
	})
	snap, _ = rt.Snapshot()
	if len(snap.Airings) < 2 || !snap.Airings[0].Skipped || !snap.Airings[1].Active() {
		t.Fatalf("airings after skip = %+v", snap.Airings)
	}

	// Stop demand and verify the grace detach clears the mixer source.
	if err := rt.Listen(false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(350 * time.Millisecond)
	wait("parked after grace", func() bool {
		tr, _ := rt.Transport()
		return tr.Phase == station.TransportParked
	})
	st, err = mixer.StationControlStatusFor("it")
	if err != nil {
		t.Fatal(err)
	}
	if st.Token != "" {
		t.Fatalf("detached status still has token: %+v", st)
	}

	// Reconnect and ensure the ongoing slot is attached again through a fresh
	// handoff request.
	if err := rt.Listen(true); err != nil {
		t.Fatal(err)
	}
	wait("reattached", func() bool {
		tr, _ := rt.Transport()
		return tr.Phase == station.TransportAttached
	})
	st, err = mixer.StationControlStatusFor("it")
	if err != nil {
		t.Fatal(err)
	}
	if st.Token == "" || st.ObservedToken != st.Token || !st.Current {
		t.Fatalf("reattached status = %+v", st)
	}

	// Restart the mixer process while the station is attached. The runtime must
	// notice the boot change, clean/re-attach, and preserve the current slot.
	oldBoot := boot
	snap, _ = rt.Snapshot()
	wantSlot := snap.Current.ID
	itRun(t, "restart", mixName)
	mixer.CloseSession()
	deadline = time.Now().Add(15 * time.Second)
	var newBoot string
	for {
		status, serr := mixer.StationControlStatusFor("it")
		if serr == nil && status.BootID != "" && status.BootID != oldBoot {
			newBoot = status.BootID
			break
		}
		if time.Now().After(deadline) {
			logs, _ := exec.Command("docker", "logs", "--tail", "40", mixName).CombinedOutput()
			t.Fatalf("mixer did not come back with a new boot: %v\n%s", serr, logs)
		}
		time.Sleep(150 * time.Millisecond)
	}
	wait("recovered on new mixer boot", func() bool {
		tr, _ := rt.Transport()
		return tr.Phase == station.TransportAttached && tr.BootID == newBoot && tr.ActiveSlot == wantSlot
	})
	st, err = mixer.StationControlStatusFor("it")
	if err != nil {
		t.Fatal(err)
	}
	if st.Token == "" || st.ObservedToken != st.Token || !st.Current || st.BootID != newBoot {
		t.Fatalf("status after mixer restart = %+v", st)
	}
	freq = captureStreamToneHz(t, fmt.Sprintf("http://127.0.0.1:%d/it.mp3", icePort))
	if freq < 520 || freq > 800 {
		t.Fatalf("tone after mixer restart = %.0f Hz, want ~660 Hz (t2 preserved)", freq)
	}
}
