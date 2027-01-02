// Package mixer speaks to Liquidsoap's control server: queue counts, stage/encoder
// switches and the mixer's now-playing file offset tracker.
package mixer

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rxavier/spica/internal/atomic"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/subsonic"
)

type sessionAddress struct {
	host string
	port int
}

var (
	sessionMu   sync.Mutex
	sessionConn net.Conn
	sessionAddr sessionAddress
)

func dropSession() {
	if sessionConn != nil {
		_ = sessionConn.Close()
	}
	sessionConn = nil
	sessionAddr = sessionAddress{}
}

type noSendError struct{ err error }

func (e *noSendError) Error() string { return e.err.Error() }
func (e *noSendError) Unwrap() error { return e.err }

var (
	errMixerTimeout = errors.New("timed out waiting for mixer")
	errMixerClosed  = errors.New("mixer closed the control connection")
)

func exchange(conn net.Conn, line string, timeout float64) (string, error) {
	deadline := time.Now().Add(time.Duration(timeout * float64(time.Second)))
	if err := conn.SetDeadline(deadline); err != nil {
		return "", &noSendError{err}
	}
	n, err := conn.Write([]byte(line + "\n"))
	if err != nil {
		if n == 0 {
			return "", &noSendError{err}
		}
		return "", err
	}
	buf := make([]byte, 0, 256)
	chunk := make([]byte, 4096)
	for !bytes.Contains(buf, []byte("END\r\n")) {
		n, err := conn.Read(chunk)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				return "", errMixerTimeout
			}
			if err == io.EOF || n == 0 {
				if len(buf) == 0 {
					return "", errMixerClosed
				}
				return "", fmt.Errorf("mixer closed after a partial reply")
			}
			return "", err
		}
		if n == 0 {
			if len(buf) == 0 {
				return "", errMixerClosed
			}
			return "", fmt.Errorf("mixer closed after a partial reply")
		}
		buf = append(buf, chunk[:n]...)
	}
	text := strings.ReplaceAll(string(buf), "END\r\n", "")
	text = strings.ReplaceAll(text, "\r", "")
	return strings.TrimSpace(strings.ToValidUTF8(text, "\uFFFD")), nil
}

func telnetAddress(raw string) (sessionAddress, error) {
	idx := strings.LastIndex(raw, ":")
	if idx < 0 {
		return sessionAddress{}, fmt.Errorf("invalid LIQ_TELNET %q", raw)
	}
	host := raw[:idx]
	port, err := strconv.Atoi(raw[idx+1:])
	if err != nil {
		return sessionAddress{}, err
	}
	return sessionAddress{host: host, port: port}, nil
}

// Command sends one command and returns its reply without the END sentinel. One
// persistent telnet connection is shared and reopened once if it is stale before
// delivery. A read timeout is returned instead of replaying a non-idempotent
// command that may already have executed.
func Command(line string, timeouts ...float64) (string, error) {
	if line == "" || strings.ContainsAny(line, "\r\n") {
		return "", fmt.Errorf("invalid mixer command")
	}
	timeout := 3.0
	if len(timeouts) > 0 {
		timeout = timeouts[0]
	}
	addr, err := telnetAddress(config.LiqTelnet)
	if err != nil {
		return "", err
	}
	sessionMu.Lock()
	defer sessionMu.Unlock()
	if sessionConn != nil && sessionAddr == addr {
		reply, err := exchange(sessionConn, line, timeout)
		if err == nil {
			return reply, nil
		}
		var noSend *noSendError
		retry := errors.As(err, &noSend)
		dropSession()
		if !retry {
			return "", err
		}
	}
	dropSession()
	conn, err := net.DialTimeout("tcp",
		net.JoinHostPort(addr.host, strconv.Itoa(addr.port)),
		time.Duration(timeout*float64(time.Second)))
	if err != nil {
		return "", err
	}
	sessionConn = conn
	sessionAddr = addr
	reply, err := exchange(conn, line, timeout)
	if err != nil {
		dropSession()
		return "", err
	}
	return reply, nil
}

func stationCodecs(station *config.Station) []string {
	if len(station.StreamSet) == 0 {
		return config.DefaultCodecs
	}
	return station.StreamSet
}

func switches(station *config.Station, codec, verb string) bool {
	allowed := stationCodecs(station)
	codecs := allowed
	if codec != "" {
		valid := false
		for _, one := range allowed {
			if one == codec {
				valid = true
				break
			}
		}
		if !valid || codec == "" || strings.ContainsAny(codec, " \t\r\n") {
			return false
		}
		codecs = []string{codec}
	}
	ok := true
	for _, one := range codecs {
		if one == "" || strings.ContainsAny(one, " \t\r\n") {
			return false
		}
		reply, err := Command(fmt.Sprintf("out_%s_%s.%s", station.ID, one, verb))
		if err != nil {
			return false
		}
		ok = ok && !strings.HasPrefix(reply, "ERROR")
	}
	return ok
}

// Start opens one stream's Icecast source, or all of them when codec is omitted.
func Start(station *config.Station, codec ...string) bool {
	one := ""
	if len(codec) > 0 {
		one = codec[0]
	}
	return switches(station, one, "start")
}

// Stop closes one stream's Icecast source, or all of them.
func Stop(station *config.Station, codec ...string) bool {
	one := ""
	if len(codec) > 0 {
		one = codec[0]
	}
	return switches(station, one, "stop")
}

// StartStage starts the silent staging clock used to settle a handoff.
func StartStage(station *config.Station) bool {
	reply, err := Command(fmt.Sprintf("stage_%s.start", station.ID))
	if err != nil {
		return false
	}
	return !strings.HasPrefix(reply, "ERROR")
}

// StopStage stops the staging clock.
func StopStage(station *config.Station) bool {
	reply, err := Command(fmt.Sprintf("stage_%s.stop", station.ID))
	if err != nil {
		return false
	}
	return !strings.HasPrefix(reply, "ERROR")
}

// LiveLine is the line the station source most recently stamped.
func LiveLine(station *config.Station) string {
	reply, err := Command(fmt.Sprintf("live_line_%s", station.ID))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(reply)
}

// AllRIDs returns every request id Liquidsoap knows, or nil on control failure.
func AllRIDs() map[int]struct{} {
	reply, err := Command("request.all")
	if err != nil {
		return nil
	}
	out := make(map[int]struct{})
	for _, token := range strings.Fields(reply) {
		if !isDigits(token) {
			continue
		}
		rid, err := strconv.Atoi(token)
		if err != nil {
			continue
		}
		out[rid] = struct{}{}
	}
	return out
}

// WaitNewRequest waits for a freshly queued request with this URI to become
// ready, returning its id and true. Request ids are shared across all stations.
func WaitNewRequest(before map[int]struct{}, uri string, timeouts ...float64) (int, bool) {
	timeout := 4.0
	if len(timeouts) > 0 {
		timeout = timeouts[0]
	}
	deadline := time.Now().Add(time.Duration(timeout * float64(time.Second)))
	for time.Now().Before(deadline) {
		reply, err := Command("request.all")
		if err != nil {
			return 0, false
		}
		for _, token := range strings.Fields(reply) {
			if !isDigits(token) {
				continue
			}
			rid, err := strconv.Atoi(token)
			if err != nil {
				continue
			}
			if before != nil {
				if _, seen := before[rid]; seen {
					continue
				}
			}
			meta, err := Command(fmt.Sprintf("request.metadata %d", rid))
			if err != nil {
				return 0, false
			}
			if InitialURI(meta) != uri {
				continue
			}
			if strings.Contains(meta, `status="ready"`) {
				return rid, true
			}
			if strings.Contains(meta, `status="failed"`) {
				return 0, false
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	return 0, false
}

// PendingRIDs returns request ids waiting in the station's queue, in order, or
// nil on control failure.
func PendingRIDs(station *config.Station) []string {
	reply, err := Command(fmt.Sprintf("q_%s.queue", station.ID))
	if err != nil {
		return nil
	}
	if strings.HasPrefix(reply, "ERROR") {
		return nil
	}
	out := make([]string, 0)
	for _, token := range strings.Fields(reply) {
		if isDigits(token) {
			out = append(out, token)
		}
	}
	return out
}

// FlushAndSkip clears the station's waiting queue and cuts its current track.
// A stopped output leaves that current request loaded in the source; cutting it
// lets the next queued handoff request play without resuming the parked track.
func FlushAndSkip(station *config.Station) bool {
	reply, err := Command(fmt.Sprintf("q_%s.flush_and_skip", station.ID))
	if err != nil {
		return false
	}
	return !strings.HasPrefix(reply, "ERROR")
}

// ClearWaiting removes every waiting request from the station's queue, keeping
// the current one.
func ClearWaiting(station *config.Station) bool {
	rids := PendingRIDs(station)
	if rids == nil {
		return false
	}
	for _, rid := range rids {
		reply, err := Command(fmt.Sprintf("q_%s.remove %s", station.ID, rid))
		if err != nil {
			return false
		}
		// ERROR here usually means Liquidsoap already consumed this request
		// between the listing and the remove; keep clearing the rest.
		if strings.HasPrefix(reply, "ERROR") {
			log.Printf("mixer: clear waiting %s rid %s: %s", station.ID, rid, reply)
		}
	}
	return true
}

// Skip skips the station's current track on whichever output is actually
// running: the staging clock during a synthetic handoff, or the live encoder
// output. A stopped output accepts .skip with "Done" and does nothing, so the
// active one has to be chosen from its status.
func Skip(station *config.Station) bool {
	// Prefer a live encoder over the staging output so a stale stage left on
	// after a failed handoff cannot swallow a later skip.
	var liveErr, liveSkipFailed bool
	for _, codec := range stationCodecs(station) {
		target := fmt.Sprintf("out_%s_%s", station.ID, codec)
		reply, err := Command(target + ".status")
		if err != nil {
			liveErr = true
			continue
		}
		if strings.HasPrefix(reply, "ERROR") || strings.TrimSpace(reply) != "on" {
			continue
		}
		reply, err = Command(target + ".skip")
		if err != nil || strings.HasPrefix(reply, "ERROR") {
			liveSkipFailed = true
			continue
		}
		return true
	}
	if liveErr || liveSkipFailed {
		return false
	}
	stage := "stage_" + station.ID
	reply, err := Command(stage + ".status")
	if err != nil || strings.HasPrefix(reply, "ERROR") || strings.TrimSpace(reply) != "on" {
		return false
	}
	reply, err = Command(stage + ".skip")
	return err == nil && !strings.HasPrefix(reply, "ERROR")
}

// InitialURI extracts and unescapes a request's initial_uri from its metadata.
func InitialURI(metadata string) string {
	const marker = `initial_uri="`
	start := strings.Index(metadata, marker)
	if start < 0 {
		return ""
	}
	i := start + len(marker)
	var out strings.Builder
	closed := false
	for i < len(metadata) {
		ch := metadata[i]
		if ch == '\\' {
			if i+1 >= len(metadata) {
				return ""
			}
			out.WriteByte(metadata[i+1])
			i += 2
			continue
		}
		if ch == '"' {
			closed = true
			break
		}
		out.WriteByte(ch)
		i++
	}
	if !closed {
		return ""
	}
	return out.String()
}

// PendingURIs returns the URIs waiting in the station's queue, in play order, or
// nil when the control server did not answer.
func PendingURIs(station *config.Station) []string {
	rids := PendingRIDs(station)
	if rids == nil {
		return nil
	}
	out := make([]string, 0, len(rids))
	for _, rid := range rids {
		meta, err := Command("request.metadata " + rid)
		if err != nil {
			return nil
		}
		uri := InitialURI(meta)
		if uri != "" {
			out = append(out, uri)
		}
	}
	return out
}

// QueuedIDs returns the library ids of requests waiting, in play order, or nil
// when the control server did not answer.
func QueuedIDs(station *config.Station) []string {
	uris := PendingURIs(station)
	if uris == nil {
		return nil
	}
	out := make([]string, 0, len(uris))
	for _, uri := range uris {
		if id := subsonic.SongID(uri); id != "" {
			out = append(out, id)
		}
	}
	return out
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

var (
	nowLock    sync.Mutex
	nowOffsets = make(map[string]int64)
)

func offsetFile(station *config.Station) string {
	now := station.NowFile()
	return strings.TrimSuffix(now, filepath.Ext(now)) + ".offset"
}

func loadOffset(station *config.Station, size int64) (int64, error) {
	path := offsetFile(station)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return size, nil
		}
		return size, fmt.Errorf("read %s: %w", path, err)
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return 0, nil
	}
	saved, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return size, fmt.Errorf("parse %s: %w", path, err)
	}
	if saved < 0 || saved > size {
		return size, fmt.Errorf("offset %d out of range for size %d in %s", saved, size, path)
	}
	return saved, nil
}

func saveOffset(station *config.Station, offset int64) error {
	return atomic.Write(offsetFile(station), strconv.FormatInt(offset, 10)+"\n", nil)
}

func nowTailLocked(station *config.Station) string {
	path := station.NowFile()
	fh, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer fh.Close()
	end, err := fh.Seek(0, io.SeekEnd)
	if err != nil {
		return ""
	}
	start := end - 4096
	if start < 0 {
		start = 0
	}
	if _, err := fh.Seek(start, io.SeekStart); err != nil {
		return ""
	}
	chunk, err := io.ReadAll(fh)
	if err != nil {
		return ""
	}
	lines := bytes.Split(chunk, []byte{'\n'})
	if start > 0 && len(lines) > 0 {
		lines = lines[1:]
	}
	if len(lines) > 0 && !bytes.HasSuffix(chunk, []byte{'\n'}) {
		lines = lines[:len(lines)-1]
	}
	for i := len(lines) - 1; i >= 0; i-- {
		text := strings.TrimSpace(strings.ToValidUTF8(string(lines[i]), "\uFFFD"))
		if text != "" {
			return text
		}
	}
	return ""
}

// NowTail returns the last track the mixer stamped, without consuming it.
func NowTail(station *config.Station) string {
	nowLock.Lock()
	defer nowLock.Unlock()
	return nowTailLocked(station)
}

func nowLinesLocked(station *config.Station) []string {
	path := station.NowFile()
	info, err := os.Stat(path)
	if err != nil {
		return []string{}
	}
	size := info.Size()
	offset, ok := nowOffsets[station.ID]
	if !ok {
		saved, err := loadOffset(station, size)
		if err != nil {
			log.Printf("mixer: %s: %v; starting at the current end of the now file", station.ID, err)
		}
		offset = saved
		nowOffsets[station.ID] = offset
		if _, err := os.Stat(offsetFile(station)); os.IsNotExist(err) {
			if err := saveOffset(station, offset); err != nil {
				log.Printf("mixer: %s: save offset: %v", station.ID, err)
			}
		}
	}
	if offset > size {
		offset = 0
		nowOffsets[station.ID] = 0
	}
	out := make([]string, 0)
	if size > offset {
		fh, err := os.Open(path)
		if err != nil {
			return []string{}
		}
		if _, err := fh.Seek(offset, io.SeekStart); err != nil {
			_ = fh.Close()
			return []string{}
		}
		chunk, err := io.ReadAll(io.LimitReader(fh, size-offset))
		_ = fh.Close()
		if err != nil {
			return []string{}
		}
		cut := bytes.LastIndexByte(chunk, '\n')
		if cut >= 0 {
			for _, raw := range bytes.Split(chunk[:cut], []byte{'\n'}) {
				line := strings.TrimSpace(strings.ToValidUTF8(string(raw), "\uFFFD"))
				if line != "" {
					out = append(out, line)
				}
			}
			offset += int64(cut + 1)
			nowOffsets[station.ID] = offset
			if err := saveOffset(station, offset); err != nil {
				log.Printf("mixer: %s: save offset: %v", station.ID, err)
			}
		}
	}

	// Rotate only once everything has been consumed; keep the current line and
	// its mtime for now_tail/now_timing.
	if size > 512_000 && offset >= size {
		tail := nowTailLocked(station)
		kept := []byte{}
		if tail != "" {
			kept = []byte(tail + "\n")
		}
		if info, err := os.Stat(path); err == nil {
			atime := info.ModTime()
			mtime := info.ModTime()
			if st, ok := info.Sys().(*syscall.Stat_t); ok {
				atime = time.Unix(st.Atim.Sec, st.Atim.Nsec)
				mtime = time.Unix(st.Mtim.Sec, st.Mtim.Nsec)
			}
			mode := info.Mode().Perm()
			if err := atomic.Write(path, string(kept), &mode); err != nil {
				log.Printf("mixer: %s: rotate now file: %v", station.ID, err)
			} else {
				if err := os.Chtimes(path, atime, mtime); err != nil {
					log.Printf("mixer: %s: restore now mtime: %v", station.ID, err)
				}
				nowOffsets[station.ID] = int64(len(kept))
				if err := saveOffset(station, int64(len(kept))); err != nil {
					log.Printf("mixer: %s: save rotated offset: %v", station.ID, err)
				}
			}
		}
	}
	return out
}

// AppendNow records a live track start and advances the reader to the new end
// so plays.SyncNow does not replay it. A non-zero startedAt restores the
// track's real start time to the file mtime, as with a mid-track handoff.
func AppendNow(station *config.Station, line string, startedAt float64) error {
	line = strings.TrimSpace(line)
	if line == "" {
		return nil
	}
	path := station.NowFile()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	nowLock.Lock()
	defer nowLock.Unlock()
	fh, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666)
	if err != nil {
		return err
	}
	if _, err := fh.Write([]byte(line + "\n")); err != nil {
		_ = fh.Close()
		return err
	}
	if err := fh.Close(); err != nil {
		return err
	}
	if startedAt > 0 {
		sec := int64(startedAt)
		nsec := int64((startedAt - float64(sec)) * 1e9)
		t := time.Unix(sec, nsec)
		if err := os.Chtimes(path, t, t); err != nil {
			return err
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	nowOffsets[station.ID] = info.Size()
	return saveOffset(station, info.Size())
}

// NowLines returns tracks the mixer has started since the last call, oldest first.
func NowLines(station *config.Station) []string {
	nowLock.Lock()
	defer nowLock.Unlock()
	return nowLinesLocked(station)
}

// Close asks Liquidsoap to exit and drops the shared control connection.
func Close() error {
	_, err := Command("shutdown")
	CloseSession()
	return err
}

// CloseSession drops the shared control connection without stopping the mixer.
func CloseSession() {
	sessionMu.Lock()
	dropSession()
	sessionMu.Unlock()
}
