package web

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"log"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/air"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/enrich"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/genres"
	"github.com/rxavier/spica/internal/icecast"
	"github.com/rxavier/spica/internal/ledger"
	"github.com/rxavier/spica/internal/live"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/presence"
	"github.com/rxavier/spica/internal/rules"
	"github.com/rxavier/spica/internal/settings"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/subsonic"
	"github.com/rxavier/spica/internal/synthetic"
	"golang.org/x/crypto/bcrypt"
)

var testAdminHash = func() string {
	hash, err := bcrypt.GenerateFromPassword([]byte("let-me-in"), bcrypt.MinCost)
	if err != nil {
		panic(err)
	}
	return string(hash)
}()

type env struct {
	cfg   string
	state string
	h     http.Handler
}

func setupWeb(t *testing.T, stations string) *env {
	t.Helper()
	dir := t.TempDir()
	oldState, oldConfig := config.StateDir, config.ConfigDir
	oldSecret, oldPublic := config.SessionSecretFile, config.PublicURL
	oldLiq := config.LiqTelnet
	oldIce := config.IcecastURL
	oldAnalysis, oldIndexable := config.Analysis, config.Indexable
	oldWarn := rules.Warnf
	oldOnAir := stationOnAirFn
	stationOnAirFn = func(*config.Station) bool { return true }
	rules.Warnf = func(string, ...any) {}

	config.StateDir = filepath.Join(dir, "state")
	config.ConfigDir = filepath.Join(dir, "config")
	if err := os.MkdirAll(config.StateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(config.ConfigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	config.SessionSecretFile = filepath.Join(config.StateDir, ".session-secret")
	config.PublicURL = "https://radio.example"
	config.LiqTelnet = "bad"
	config.IcecastURL = "http://127.0.0.1:1"
	config.Analysis = true
	config.Indexable = false
	settings.ResetCache()
	if _, err := settings.SetAdmin("admin", testAdminHash); err != nil {
		t.Fatal(err)
	}
	if err := settings.SetSubsonic(settings.Subsonic{
		URL: "http://127.0.0.1:1", Auth: settings.AuthPassword, Username: "u", Password: "p",
	}); err != nil {
		t.Fatal(err)
	}
	if stations != "" {
		if err := os.WriteFile(filepath.Join(config.ConfigDir, "stations.json"), []byte(stations), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	state.Reset()
	genres.ResetCache()
	presence.Reset()
	live.Reset()
	synthetic.Reset()
	subsonic.ResetSalt()
	air.LastClear()
	t.Cleanup(func() {
		state.Reset()
		genres.ResetCache()
		presence.Reset()
		live.Reset()
		synthetic.Reset()
		air.LastClear()
		config.StateDir, config.ConfigDir = oldState, oldConfig
		config.SessionSecretFile, config.PublicURL = oldSecret, oldPublic
		config.LiqTelnet = oldLiq
		config.IcecastURL = oldIce
		config.Analysis, config.Indexable = oldAnalysis, oldIndexable
		settings.ResetCache()
		stationOnAirFn = oldOnAir
		rules.Warnf = oldWarn
	})
	return &env{
		cfg:   config.ConfigDir,
		state: config.StateDir,
		h:     Handler(),
	}
}

func setTestOnAir(t *testing.T, mounts map[string]int) {
	t.Helper()
	sources := make([]map[string]any, 0, len(mounts))
	for mount, listeners := range mounts {
		sources = append(sources, map[string]any{
			"listenurl": "http://icecast" + mount,
			"listeners": listeners,
			"title":     "Now Playing",
		})
	}
	payload, err := json.Marshal(map[string]any{"icestats": map[string]any{"source": sources}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status-json.xsl" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	old := config.IcecastURL
	config.IcecastURL = srv.URL
	icecast.Reset()
	icecast.Refresh()
	t.Cleanup(func() {
		srv.Close()
		config.IcecastURL = old
		icecast.Reset()
	})
}

func setSubsonicURL(t *testing.T, rawURL string) {
	t.Helper()
	if err := settings.SetSubsonic(settings.Subsonic{
		URL: rawURL, Auth: settings.AuthPassword, Username: "u", Password: "p",
	}); err != nil {
		t.Fatal(err)
	}
}

func (e *env) do(method, target, body, ct string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func (e *env) login(t *testing.T) *http.Cookie {
	t.Helper()
	form := url.Values{"username": {"admin"}, "password": {"let-me-in"}}.Encode()
	rec := e.do(http.MethodPost, "/admin/login", form, "application/x-www-form-urlencoded")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == "radio_admin" {
			return &http.Cookie{Name: c.Name, Value: c.Value}
		}
	}
	t.Fatal("login set no admin cookie")
	return nil
}

func (e *env) conn(t *testing.T) *sql.DB {
	t.Helper()
	conn, err := state.Conn()
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func seedTrack(t *testing.T, conn *sql.DB, id, title, artist, album string, year, duration int) {
	t.Helper()
	_, err := conn.Exec(
		`INSERT OR REPLACE INTO tracks
		 (id, uri, title, artist, album, album_id, track_no, year, genre, duration,
		  album_artist, album_artist_key)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, "http://subsonic/"+id+".flac", title, artist, album, "alb-"+id, 1,
		year, "rock", duration, artist, strings.ToLower(artist),
	)
	if err != nil {
		t.Fatal(err)
	}
}

func readStationsFile(t *testing.T, cfg string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(cfg, "stations.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Stations []map[string]any `json:"stations"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Stations
}

func startTelnetWithLog(t *testing.T, replies map[string]string) (string, func() []string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var mu sync.Mutex
	var lines []string
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimRight(line, "\r\n")
					mu.Lock()
					lines = append(lines, line)
					mu.Unlock()
					reply := replies[line]
					if reply == "" {
						reply = "ERROR unknown"
					}
					if _, err := conn.Write([]byte(reply + "\r\nEND\r\n")); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().String(), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}
}

func startTelnet(t *testing.T, replies map[string]string) string {
	t.Helper()
	addr, _ := startTelnetWithLog(t, replies)
	return addr
}

func fakeSubsonic(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := strings.TrimPrefix(r.URL.Path, "/rest/")
		w.Header().Set("Content-Type", "application/json")
		switch method {
		case "getScanStatus":
			_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok","scanStatus":{"lastScan":"2026-12-16T10:00:00Z","count":3}}}`))
		case "getAlbumList2":
			_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok","albumList2":{"album":[]}}}`))
		case "getAlbum":
			_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok","album":{"song":[]}}}`))
		default:
			_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok"}}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

const twoStations = `{"stations":[
 {"id":"example","name":"Example"},
 {"id":"library","name":"Everything"}
]}`

func TestPublicBaseUsesProxySchemeAndValidatesHost(t *testing.T) {
	old := config.PublicURL
	config.PublicURL = ""
	defer func() { config.PublicURL = old }()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "radio.example"
	req.Header.Set("X-Forwarded-Proto", "https")
	if got := PublicBase(req); got != "https://radio.example" {
		t.Fatalf("PublicBase with proxy TLS = %q", got)
	}
	req.Host = "bad host"
	if got := PublicBase(req); got != "" {
		t.Fatalf("PublicBase accepted an invalid host: %q", got)
	}
}

func TestPagesTemplatesAndAuth(t *testing.T) {
	e := setupWeb(t, twoStations)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "One", "A", "Record", 2020, 200)
	history := filepath.Join(e.state, "history", "example.jsonl")
	if err := os.MkdirAll(filepath.Dir(history), 0o755); err != nil {
		t.Fatal(err)
	}
	rows := []map[string]any{
		{"t": "2026-11-24T18:00:00Z", "id": "t1", "title": "Rotation", "artist": "C", "source": "fallback_rotation", "why": ""},
		{"t": "2026-11-24T18:05:00Z", "id": "t1", "title": "One", "artist": "A", "source": "picker", "why": "the ranker"},
	}
	var lines bytes.Buffer
	for _, row := range rows {
		data, _ := json.Marshal(row)
		lines.Write(data)
		lines.WriteByte('\n')
	}
	if err := os.WriteFile(history, lines.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	// Public pages.
	rec := e.do(http.MethodGet, "/", "", "")
	if rec.Code != 303 || rec.Header().Get("Location") != "/s/example" {
		t.Fatalf("/ => %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = e.do(http.MethodGet, "/s/example", "", "")
	if rec.Code != 200 {
		t.Fatalf("/s/example => %d body=%s", rec.Code, rec.Body.String())
	}
	page := rec.Body.String()
	for _, want := range []string{
		`property="og:title"`, `property="og:url"`, `href="/logo/example.png"`,
		"Rotation", "One", "Pick", "data-station=\"example\"",
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("station page missing %q", want)
		}
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("html cache-control=%q", got)
	}
	for _, target := range []string{"/s/example/body", "/s/example/live", "/s/example/history"} {
		rec = e.do(http.MethodGet, target, "", "")
		if rec.Code != 200 || rec.Body.Len() == 0 {
			t.Fatalf("%s => %d", target, rec.Code)
		}
	}
	// Static assets are embedded and JS/CSS revalidate.
	rec = e.do(http.MethodGet, "/static/style.css", "", "")
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("style.css => %d cache=%q", rec.Code, rec.Header().Get("Cache-Control"))
	}

	// Auth gates.
	rec = e.do(http.MethodGet, "/admin", "", "")
	if rec.Code != 303 || rec.Header().Get("Location") != "/admin/login" {
		t.Fatalf("unauth /admin => %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = e.do(http.MethodPost, "/admin/jobs", "kind=refresh", "application/x-www-form-urlencoded")
	if rec.Code != 401 {
		t.Fatalf("unauth write => %d", rec.Code)
	}
	rec = e.do(http.MethodPost, "/admin/login", url.Values{"username": {"admin"}, "password": {"nope"}}.Encode(),
		"application/x-www-form-urlencoded")
	if rec.Code != 401 || strings.Contains(rec.Header().Get("Set-Cookie"), "radio_admin") {
		t.Fatalf("wrong password => %d cookie=%q", rec.Code, rec.Header().Get("Set-Cookie"))
	}
	cookie := e.login(t)

	// Admin pages render.
	rec = e.do(http.MethodGet, "/admin", "", "", cookie)
	if rec.Code != 303 || rec.Header().Get("Location") != "/admin/stations" {
		t.Fatalf("/admin => %d %q", rec.Code, rec.Header().Get("Location"))
	}
	for _, target := range []string{
		"/admin/jobs", "/admin/genres", "/admin/stations",
		"/admin/stations/example",
		"/admin/stations/example?tab=tracks",
		"/admin/stations/example?tab=picker",
		"/admin/stations/example?tab=queue",
	} {
		rec = e.do(http.MethodGet, target, "", "", cookie)
		if rec.Code != 200 || rec.Body.Len() == 0 {
			t.Fatalf("%s => %d body=%s", target, rec.Code, rec.Body.String())
		}
	}
	for _, old := range []string{"/admin/queue?station=example", "/admin/library"} {
		rec = e.do(http.MethodGet, old, "", "", cookie)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("removed route %s => %d", old, rec.Code)
		}
	}
	listPage := e.do(http.MethodGet, "/admin/stations", "", "", cookie).Body.String()
	for _, want := range []string{
		"station-list", "station-facts", "rotation", "streams", "picker",
		"?tab=queue", "whole library",
	} {
		if !strings.Contains(listPage, want) {
			t.Fatalf("station list missing %q", want)
		}
	}
	formPage := e.do(http.MethodGet, "/admin/stations/example", "", "", cookie).Body.String()
	for _, want := range []string{
		"data-multiselect", `name="tagline"`, `name="tags"`, `name="language"`,
		`name="country"`, "/example.pls", "All stations (M3U)", `id="station-library"`,
		`name="include_tracks"`, `name="include_artists"`, `name="include_albums"`,
		`name="artist"`, `name="album"`,
		`data-options-src="/admin/stations/example/library/options"`,
		`data-station-tabs`, `data-tab="general"`, `data-tab="tracks"`,
		`data-tab="picker"`, `data-tab="queue"`, `id="panel-general"`,
		`id="panel-tracks"`, `id="panel-picker"`, `id="panel-queue"`,
		`>Tracks</button>`, `>Picker</button>`,
		"post-hoc filters, just like tags", "Post-hoc filter applied after",
		`>pick method</label>`, "topK (adds diversity)", "argmax (always top score)",
		"Both toggles depend on a weighted combination",
		`<details class="lib-fold">`, `form="station-logo-form"`,
		`form="station-delete-form"`, "/static/station-tabs.js",
	} {
		if !strings.Contains(formPage, want) {
			t.Fatalf("station form missing %q", want)
		}
	}
	if strings.Contains(formPage, `<details class="lib-fold" open`) {
		t.Fatal("library table is open by default")
	}
	jobsPage := e.do(http.MethodGet, "/admin/jobs", "", "", cookie).Body.String()
	for _, want := range []string{
		"<h1>Jobs</h1>", "Recent jobs", `hx-get="/admin/jobs/recent"`,
	} {
		if !strings.Contains(jobsPage, want) {
			t.Fatalf("jobs page missing %q", want)
		}
	}
	/* The track list is lazy-loaded when its dropdown opens, not rendered with
	   every station page. */
	rec = e.do(http.MethodPost, "/admin/stations/example/library/options", "",
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `name="track"`) ||
		!strings.Contains(rec.Body.String(), "One") {
		t.Fatalf("track options => %d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Spica-Fragment") != "1" {
		t.Fatalf("track options missing fragment marker: %q", rec.Header().Get("X-Spica-Fragment"))
	}
	// Unknown station is a 404.
	rec = e.do(http.MethodGet, "/admin/stations/ghost", "", "", cookie)
	if rec.Code != 404 {
		t.Fatalf("ghost station => %d", rec.Code)
	}

	// Admin jobs list/create.
	rec = e.do(http.MethodGet, "/admin/jobs/recent", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `class="data jobs"`) ||
		rec.Header().Get("X-Spica-Fragment") != "1" {
		t.Fatalf("jobs recent => %d hdr=%q body=%s", rec.Code, rec.Header().Get("X-Spica-Fragment"), rec.Body.String())
	}
	rec = e.do(http.MethodPost, "/admin/jobs", "kind=refresh", "application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 {
		t.Fatalf("job create => %d", rec.Code)
	}
	rec = e.do(http.MethodPost, "/admin/jobs", "kind=make-coffee", "application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "make-coffee") {
		t.Fatalf("bad job => %d %s", rec.Code, rec.Body.String())
	}

	// Logout.
	rec = e.do(http.MethodPost, "/admin/logout", "", "", cookie)
	if rec.Code != 303 || rec.Header().Get("Location") != "/" {
		t.Fatalf("logout => %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = e.do(http.MethodGet, "/admin/settings", "", "", cookie)
	if rec.Code != 303 {
		t.Fatalf("session survived logout: %d", rec.Code)
	}
}

func TestAdminLibraryAndQueue(t *testing.T) {
	e := setupWeb(t, twoStations)
	srv := fakeSubsonic(t)
	setSubsonicURL(t, srv.URL)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "Title", "Artist", "Record", 2003, 200)
	picks := filepath.Join(e.state, "history", "example.picks.jsonl")
	if err := os.MkdirAll(filepath.Dir(picks), 0o755); err != nil {
		t.Fatal(err)
	}
	entry := map[string]any{
		"t": "2026-11-17T19:25:10Z", "id": "t1", "title": "Title", "artist": "Artist",
		"reason": "Because.", "strategy": "topk",
		"penalties":   []string{"year", "style anchoring", "transition", "fragment chain"},
		"year_escape": true, "style_escape": true, "year": 2003, "score": 2.8, "post": 2.1, "ceiling": 3.0,
		"artist_rank":    3,
		"penalty_detail": map[string]float64{"year": 0.4, "style anchoring": 0.25, "transition": 0.3, "fragment chain": 0.0},
		"top": []map[string]any{{"id": "t1", "artist": "Artist", "title": "Title",
			"year": 2003, "raw": 2.8, "score": 1.5}},
	}
	data, _ := json.Marshal(entry)
	if err := os.WriteFile(picks, append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	history := filepath.Join(e.state, "history", "example.jsonl")
	if err := os.WriteFile(history, []byte(
		`{"t":"2026-11-17T19:28:00Z","id":"rot1","title":"Rotation Song","artist":"Rot Artist","source":"fallback_rotation","why":""}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cookie := e.login(t)
	queue := e.do(http.MethodGet, "/admin/stations/example?tab=queue", "", "", cookie)
	if queue.Code != 200 {
		t.Fatalf("queue tab => %d", queue.Code)
	}
	page := queue.Body.String()
	for _, want := range []string{
		`id="panel-queue"`, "2026-11-17", "selection: topk",
		"1.500", "raw 2.800", "post 2.100", "best raw 3.000", "Title (2003)",
		"costs:", "year 0.400", "style anchoring 0.250", "What's next",
		"penalties evaluated: year, style anchoring, transition, fragment chain",
		"fragment chain 0.000", "year escape: fired", "style escape: fired", "artist seat: rank 3",
		`id="show-rotations"`, `class="queue-row rotation-row"`, "Rotation Song", ">Rotation<",
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("queue tab missing %q", want)
		}
	}
	if strings.Contains(page, `id="show-rotations" checked`) {
		t.Fatal("rotation toggle should be off by default")
	}
	library := e.do(http.MethodGet, "/admin/jobs", "", "", cookie)
	if library.Code != 200 {
		t.Fatalf("jobs => %d %s", library.Code, library.Body.String())
	}
	libPage := library.Body.String()
	for _, want := range []string{
		"How the picker works", "What the picker knows", "Fetch MB", "Years",
		"Fetch years", "top rank scores", "max rank score", "Audio analysis", "Analyze",
	} {
		if !strings.Contains(libPage, want) {
			t.Fatalf("jobs page missing %q", want)
		}
	}
	if strings.Contains(libPage, "Automatic audio analysis is paused") {
		t.Fatal("jobs page paused analysis unexpectedly")
	}
}

func TestAdminGenresAndReload(t *testing.T) {
	e := setupWeb(t, `{"stations":[{"id":"example","name":"Example"}]}`)
	t.Setenv("ICECAST_SOURCE_PASSWORD", "test-source-password")
	conn := e.conn(t)
	for _, row := range []struct {
		id, title, artist, album string
		year, duration           int
	}{
		{"t1", "First", "Band A", "Record", 2001, 210},
		{"t2", "Second", "Band B", "Record", 2002, 240},
		{"t3", "Third", "Band C", "Other", 1999, 180},
	} {
		seedTrack(t, conn, row.id, row.title, row.artist, row.album, row.year, row.duration)
	}
	for _, row := range [][3]string{
		{"t1", "Indie", "file"}, {"t1", "Rock", "file"},
		{"t2", "Indie", "file"}, {"t3", "Rock", "file"},
	} {
		if _, err := conn.Exec("INSERT OR REPLACE INTO track_genres (track_id, label, source) VALUES (?,?,?)", row[0], row[1], row[2]); err != nil {
			t.Fatal(err)
		}
	}
	cookie := e.login(t)
	rec := e.do(http.MethodGet, "/admin/genres", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Indie") || !strings.Contains(rec.Body.String(), "Rock") {
		t.Fatalf("genres page => %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "explore-labels") || strings.Contains(rec.Body.String(), "<h2>Explore</h2>") {
		t.Fatal("genres tab still renders the Explore section")
	}
	if strings.Contains(rec.Body.String(), `name="relabel"`) {
		t.Fatal("genres tab still renders the relabel checkbox")
	}

	merge := url.Values{"labels": {"Indie"}, "into": {"Rock"}}.Encode()
	rec = e.do(http.MethodPost, "/admin/genres/merge", merge, "application/x-www-form-urlencoded", cookie)
	if rec.Code != 303 {
		t.Fatalf("merge => %d", rec.Code)
	}
	aliasData, err := os.ReadFile(filepath.Join(e.state, "genre-aliases.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(aliasData), `"from": "indie"`) ||
		!strings.Contains(string(aliasData), `"to": "Rock"`) {
		t.Fatalf("aliases=%s", aliasData)
	}
	var hasIndie int
	if err := conn.QueryRow("SELECT COUNT(*) FROM track_genres WHERE track_id='t1' AND label='Indie'").Scan(&hasIndie); err != nil || hasIndie != 1 {
		t.Fatalf("merge should keep fine label: %d err=%v", hasIndie, err)
	}

	rec = e.do(http.MethodPost, "/admin/genres/add", url.Values{"source": {"Post Rock"}, "target": {"Rock"}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 303 {
		t.Fatalf("add => %d", rec.Code)
	}
	rec = e.do(http.MethodPost, "/admin/genres/delete", url.Values{"source": {" POST ROCK "}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 303 {
		t.Fatalf("delete alias => %d", rec.Code)
	}
	aliasData, _ = os.ReadFile(filepath.Join(e.state, "genre-aliases.json"))
	if strings.Contains(string(aliasData), "post rock") {
		t.Fatalf("alias not removed: %s", aliasData)
	}

	rec = e.do(http.MethodPost, "/admin/genres/assign", url.Values{"tracks": {"t3"}, "label": {"Shoegaze"}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 {
		t.Fatalf("assign => %d", rec.Code)
	}
	var source string
	if err := conn.QueryRow("SELECT source FROM track_genres WHERE track_id='t3' AND label='Shoegaze'").Scan(&source); err != nil || source != "manual" {
		t.Fatalf("assign source=%q err=%v", source, err)
	}
	rec = e.do(http.MethodPost, "/admin/genres/unassign", url.Values{"tracks": {"t1"}, "label": {"Indie"}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 {
		t.Fatalf("unassign => %d", rec.Code)
	}
	var veto int
	if err := conn.QueryRow("SELECT COUNT(*) FROM track_genre_veto WHERE track_id='t1' AND label='Indie'").Scan(&veto); err != nil || veto != 1 {
		t.Fatalf("veto=%d err=%v", veto, err)
	}
	rec = e.do(http.MethodGet, "/admin/genres/tracks?label=Rock", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "First") || !strings.Contains(rec.Body.String(), "Third") {
		t.Fatalf("explore => %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(http.MethodGet, "/admin/genres/tracks", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Pick one or more genres") {
		t.Fatalf("explore empty => %d", rec.Code)
	}

	// Reload writes spica.liq.
	rec = e.do(http.MethodPost, "/admin/reload", "", "", cookie)
	if rec.Code != 200 {
		t.Fatalf("reload => %d", rec.Code)
	}
	liq, err := os.ReadFile(filepath.Join(e.cfg, "spica.liq"))
	if err != nil || !strings.Contains(string(liq), "queue") {
		t.Fatalf("spica.liq err=%v content=%q", err, liq)
	}

	// App-level jobs API over JSON.
	rec = e.do(http.MethodPost, "/admin/api/jobs", `{"kind":"refresh"}`, "application/json", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("POST /admin/api/jobs => %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(http.MethodPost, "/admin/api/jobs", `{"kind":"nope"}`, "application/json", cookie)
	if rec.Code != 400 {
		t.Fatalf("bad POST /admin/api/jobs => %d", rec.Code)
	}
	rec = e.do(http.MethodGet, "/admin/api/jobs?limit=5", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "refresh") {
		t.Fatalf("GET /admin/api/jobs => %d %s", rec.Code, rec.Body.String())
	}

	// Admin rebuild against a fake Subsonic server.
	srv := fakeSubsonic(t)
	setSubsonicURL(t, srv.URL)
	rec = e.do(http.MethodPost, "/admin/rebuild", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Index: 0 tracks") {
		t.Fatalf("admin rebuild => %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(http.MethodPost, "/admin/api/rebuild", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"tracks":0`) {
		t.Fatalf("admin api rebuild => %d %s", rec.Code, rec.Body.String())
	}
}

func TestAdminStationsCRUDAndLogo(t *testing.T) {
	e := setupWeb(t, twoStations)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "Title", "Artist A", "Album", 1995, 200)
	if _, err := conn.Exec(`INSERT INTO track_genres (track_id, label, source) VALUES ('t1','Rock','tag'),('t1','Pop','tag')`); err != nil {
		t.Fatal(err)
	}
	cookie := e.login(t)

	rec := e.do(http.MethodPost, "/admin/new-station",
		url.Values{"name": {"Late Shift"}, "new_id": {"late"}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 303 || rec.Header().Get("Location") != "/admin/stations/late?made=1" {
		t.Fatalf("create => %d %q", rec.Code, rec.Header().Get("Location"))
	}
	stations := readStationsFile(t, e.cfg)
	ids := []string{}
	for _, st := range stations {
		ids = append(ids, pyStr(st["id"]))
	}
	if !contains(ids, "late") {
		t.Fatalf("created station missing: %v", ids)
	}
	rec = e.do(http.MethodPost, "/admin/new-station",
		url.Values{"name": {"???"}, "new_id": {""}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 303 {
		t.Fatalf("invalid create => %d", rec.Code)
	}
	if len(readStationsFile(t, e.cfg)) != len(stations) {
		t.Fatal("invalid create changed stations.json")
	}

	form := url.Values{
		"name": {"Example"}, "tagline": {"Example radio"}, "tags": {"indie, post-punk"},
		"language": {"en"}, "country": {"gb"},
		"always_pick": {"on"}, "penalize_artist": {"on"},
		"penalize_transition": {"on"}, "prevent_style_anchoring": {"on"},
		"weight_artists_by_catalog": {"on"},
		"genres":                    {"Rock"}, "exclude_genres": {"Pop"},
		"include_artists": {"Artist A"}, "exclude_artists": {"Artist B"},
		"year_from": {"1990"}, "year_to": {"1999"},
		"min_duration": {"90"}, "max_duration": {"600"},
		"min_popularity": {"10.5"}, "max_popularity": {"90.25"},
		"tag_min_valence": {"0.2"}, "tag_max_valence": {"0.8"},
		"tag_min_loudness": {"-10"}, "tag_max_loudness": {"-3"},
		"include_tracks": {`["t1", "t2", "t2"]`}, "exclude_tracks": {`["t2"]`},
		"stream_codec": {"mp3", "opus"},
	}
	rec = e.do(http.MethodPost, "/admin/stations/example", form.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 {
		t.Fatalf("save => %d %s", rec.Code, rec.Body.String())
	}
	byID := map[string]map[string]any{}
	for _, st := range readStationsFile(t, e.cfg) {
		byID[pyStr(st["id"])] = st
	}
	ex := byID["example"]
	if pyStr(ex["tagline"]) != "Example radio" || pyStr(ex["country"]) != "GB" ||
		pyStr(ex["language"]) != "en" {
		t.Fatalf("saved identity=%v", ex)
	}
	if fmt.Sprint(ex["tags"]) != "[indie post-punk]" {
		t.Fatalf("saved tags=%v", ex["tags"])
	}
	if ex["always_pick"] != true || ex["penalize_artist"] != true ||
		ex["prevent_style_anchoring"] != true || ex["penalize_transition"] != true ||
		ex["weight_artists_by_catalog"] != true {
		t.Fatalf("saved flags=%v", ex)
	}

	if fmt.Sprint(ex["include_tracks"]) != "[t1]" || fmt.Sprint(ex["exclude_tracks"]) != "[t2]" {
		t.Fatalf("saved lineup=%v", ex)
	}
	if fmt.Sprint(ex["include_genres"]) != "[Rock]" || fmt.Sprint(ex["exclude_genres"]) != "[Pop]" ||
		fmt.Sprint(ex["include_artists"]) != "[Artist A]" || fmt.Sprint(ex["exclude_artists"]) != "[Artist B]" {
		t.Fatalf("saved rules=%v", ex)
	}
	if intOrZero(ex["year_from"]) != 1990 || intOrZero(ex["year_to"]) != 1999 ||
		intOrZero(ex["min_duration"]) != 90 || intOrZero(ex["max_duration"]) != 600 ||
		ex["min_popularity"] != 10.5 || ex["max_popularity"] != 90.25 {
		t.Fatalf("saved bounds=%v", ex)
	}
	ranges, _ := ex["tag_ranges"].(map[string]any)
	valence, _ := ranges["valence"].(map[string]any)
	loudness, _ := ranges["loudness"].(map[string]any)
	if valence == nil || valence["min"] != 0.2 || valence["max"] != 0.8 ||
		loudness == nil || loudness["min"] != -10.0 || loudness["max"] != -3.0 {
		t.Fatalf("saved tag_ranges=%v", ex["tag_ranges"])
	}
	if _, ok := ex["saved_at"]; ok {
		t.Fatalf("saved_at should not be written: %v", ex)
	}
	if fmt.Sprint(ex["streams"]) != "[mp3 opus]" {
		t.Fatalf("saved streams=%v", ex["streams"])
	}
	// Unchecked always_pick is saved as false.
	rec = e.do(http.MethodPost, "/admin/stations/example",
		url.Values{"name": {"Example"}, "tagline": {"Example radio"}, "tags": {"indie, post-punk"},
			"language": {"en"}, "country": {"gb"}, "stream_codec": {"mp3", "opus"}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 {
		t.Fatalf("save2 => %d", rec.Code)
	}
	for _, st := range readStationsFile(t, e.cfg) {
		if pyStr(st["id"]) == "example" && st["always_pick"] != false {
			t.Fatalf("always_pick=%v", st["always_pick"])
		}
	}

	// Logo upload, serve, remove.
	image := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte("0"), 24)...)
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("logo", "logo.png")
	_, _ = part.Write(image)
	_ = mw.WriteField("action", "upload")
	_ = mw.Close()
	rec = e.do(http.MethodPost, "/admin/stations/example/logo", body.String(), mw.FormDataContentType(), cookie)
	if rec.Code != 303 || !strings.HasPrefix(rec.Header().Get("Location"), "/admin/stations/example?saved=") {
		t.Fatalf("logo upload => %d %q", rec.Code, rec.Header().Get("Location"))
	}
	var logoPath string
	for _, st := range readStationsFile(t, e.cfg) {
		if pyStr(st["id"]) == "example" {
			logoPath = pyStr(st["logo"])
		}
	}
	if !strings.HasPrefix(logoPath, "logos/") {
		t.Fatalf("logo path=%q", logoPath)
	}
	rec = e.do(http.MethodGet, "/logo/example.png", "", "")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" || !bytes.Equal(rec.Body.Bytes(), image) {
		t.Fatalf("served logo => %d %q bytes=%d", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}
	rec = e.do(http.MethodPost, "/admin/stations/example/logo",
		url.Values{"action": {"delete"}}.Encode(), "application/x-www-form-urlencoded", cookie)
	if rec.Code != 303 {
		t.Fatalf("logo delete => %d", rec.Code)
	}
	for _, st := range readStationsFile(t, e.cfg) {
		if pyStr(st["id"]) == "example" && pyStr(st["logo"]) != "" {
			t.Fatalf("logo not cleared: %v", st["logo"])
		}
	}
	if matches, _ := filepath.Glob(filepath.Join(e.cfg, "logos", "*.png")); len(matches) != 0 {
		t.Fatalf("logo not pruned: %v", matches)
	}
	// Bad image is refused.
	body.Reset()
	mw = multipart.NewWriter(&body)
	part, _ = mw.CreateFormFile("logo", "notes.txt")
	_, _ = part.Write([]byte("not an image"))
	_ = mw.WriteField("action", "upload")
	_ = mw.Close()
	rec = e.do(http.MethodPost, "/admin/stations/example/logo", body.String(), mw.FormDataContentType(), cookie)
	if rec.Code != 303 || !strings.Contains(rec.Header().Get("Location"), "error=") {
		t.Fatalf("bad logo => %d %q", rec.Code, rec.Header().Get("Location"))
	}

	// Rename moves station files.
	for _, rel := range []string{
		"pools/example.m3u", "history/example.jsonl", "history/example.picks.jsonl",
		"queue/example.txt", "queue/example.label",
		"now/example.txt", "now/example.handoff", "now/example.offset",
	} {
		path := filepath.Join(e.state, rel)
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rec = e.do(http.MethodPost, "/admin/stations/example",
		url.Values{"name": {"Example"}, "new_id": {"renamed"}, "stream_codec": {"mp3", "opus"}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 {
		t.Fatalf("rename => %d %s", rec.Code, rec.Body.String())
	}
	if !strings.HasPrefix(rec.Header().Get("HX-Redirect"), "/admin/stations/renamed?saved=") {
		t.Fatalf("HX-Redirect=%q", rec.Header().Get("HX-Redirect"))
	}
	renamed := readStationsFile(t, e.cfg)
	foundRenamed := false
	for _, st := range renamed {
		if pyStr(st["id"]) == "renamed" {
			foundRenamed = true
		}
		if pyStr(st["id"]) == "example" {
			t.Fatal("old id still present after rename")
		}
	}
	if !foundRenamed {
		t.Fatal("renamed station missing")
	}
	for _, rel := range []string{
		"pools/renamed.m3u", "history/renamed.jsonl", "history/renamed.picks.jsonl",
		"queue/renamed.txt", "queue/renamed.label",
		"now/renamed.txt", "now/renamed.handoff", "now/renamed.offset",
	} {
		if _, err := os.Stat(filepath.Join(e.state, rel)); err != nil {
			t.Fatalf("moved file %s missing: %v", rel, err)
		}
	}
	for _, rel := range []string{
		"pools/example.m3u", "history/example.jsonl", "history/example.picks.jsonl",
		"queue/example.txt", "queue/example.label",
		"now/example.txt", "now/example.handoff", "now/example.offset",
	} {
		if _, err := os.Stat(filepath.Join(e.state, rel)); !os.IsNotExist(err) {
			t.Fatalf("old state file %s still present: %v", rel, err)
		}
	}

	// Delete removes only the station and refuses the last one.
	rec = e.do(http.MethodPost, "/admin/stations/library/delete", "", "", cookie)
	if rec.Code != 303 || rec.Header().Get("Location") != "/admin/stations?deleted=library" {
		t.Fatalf("delete => %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if len(readStationsFile(t, e.cfg)) != 2 {
		t.Fatalf("delete count=%d", len(readStationsFile(t, e.cfg)))
	}
	rec = e.do(http.MethodPost, "/admin/stations/late/delete", "", "", cookie)
	if rec.Code != 303 {
		t.Fatalf("delete late => %d", rec.Code)
	}
	left := readStationsFile(t, e.cfg)
	if len(left) != 1 || pyStr(left[0]["id"]) != "renamed" {
		t.Fatalf("delete left=%v", left)
	}
	rec = e.do(http.MethodPost, "/admin/stations/renamed/delete", "", "", cookie)
	if rec.Code != 303 || !strings.Contains(rec.Header().Get("Location"), "error=") {
		t.Fatalf("last station delete => %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if len(readStationsFile(t, e.cfg)) != 1 {
		t.Fatal("last station was deleted")
	}
}

func TestAdminStationCopy(t *testing.T) {
	const stations = `{"stations":[{
		"id":"alt","name":"Alternative","tagline":"Guitars","tags":["indie"],
		"language":"en","country":"GB","logo":"logos/custom.png",
		"include_genres":["Rock"],"exclude_genres":["Pop"],
		"include_artists":["Artist A"],"exclude_artists":["Artist B"],
		"include_albums":["Album"],"exclude_albums":[],
		"year_from":1990,"year_to":1999,"min_duration":60,"max_duration":360,
		"min_popularity":1,"max_popularity":95,
		"tag_ranges":{"energy":{"min":0.2,"max":0.9}},
		"include_tracks":["t1"],"exclude_tracks":["t2"],
		"streams":["mp3","opus"],"pick_mode":"topk","pick_k":12,
		"pick_temperature":0.7,"always_pick":true,"penalize_artist":true,
		"penalize_transition":false,"prevent_style_anchoring":true,
		"cue_preset":"gentle","cue_max_intro_trim":5,"cue_max_outro_trim":10,
		"cue_max_overlap":2
	}]}`
	e := setupWeb(t, stations)
	cookie := e.login(t)

	rec := e.do(http.MethodGet, "/admin/stations", "", "", cookie)
	if rec.Code != 200 {
		t.Fatalf("station list => %d", rec.Code)
	}
	page := rec.Body.String()
	for _, want := range []string{
		`action="/admin/stations/alt/copy"`,
		`data-copy-name="Alternative copy"`,
		`data-copy-id="alt-copy"`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("station list missing %q", want)
		}
	}

	// No fields: derive a distinct name and id from the source station.
	rec = e.do(http.MethodPost, "/admin/stations/alt/copy", "", "", cookie)
	if rec.Code != 303 || rec.Header().Get("Location") != "/admin/stations?copied=alt-copy" {
		t.Fatalf("copy => %d %q", rec.Code, rec.Header().Get("Location"))
	}
	items := readStationsFile(t, e.cfg)
	if len(items) != 2 {
		t.Fatalf("copy count=%d", len(items))
	}
	source := items[0]
	copied := items[1]
	if pyStr(copied["id"]) != "alt-copy" || pyStr(copied["name"]) != "Alternative copy" {
		t.Fatalf("copy identity=%v/%v", copied["id"], copied["name"])
	}
	normalized := func(item map[string]any) map[string]any {
		out := map[string]any{}
		for k, v := range item {
			if k == "id" || k == "name" {
				continue
			}
			out[k] = v
		}
		return out
	}
	wantJSON, _ := json.Marshal(normalized(source))
	gotJSON, _ := json.Marshal(normalized(copied))
	if string(wantJSON) != string(gotJSON) {
		t.Fatalf("copy config differs\nwant %s\ngot  %s", wantJSON, gotJSON)
	}

	// Explicit name and id.
	rec = e.do(http.MethodPost, "/admin/stations/alt/copy",
		url.Values{"name": {"Alt Two"}, "new_id": {"alt-two"}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 303 || rec.Header().Get("Location") != "/admin/stations?copied=alt-two" {
		t.Fatalf("named copy => %d %q", rec.Code, rec.Header().Get("Location"))
	}
	items = readStationsFile(t, e.cfg)
	if len(items) != 3 || pyStr(items[2]["id"]) != "alt-two" || pyStr(items[2]["name"]) != "Alt Two" {
		t.Fatalf("named copy=%v", items)
	}

	// An existing id is refused instead of silently overwriting.
	rec = e.do(http.MethodPost, "/admin/stations/alt/copy",
		url.Values{"name": {"Again"}, "new_id": {"alt-two"}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 303 || !strings.HasPrefix(rec.Header().Get("Location"), "/admin/stations?error=") {
		t.Fatalf("duplicate copy id => %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if len(readStationsFile(t, e.cfg)) != 3 {
		t.Fatal("duplicate copy id changed stations.json")
	}

	// The next suggested copy avoids both the source and existing copies.
	rec = e.do(http.MethodGet, "/admin/stations", "", "", cookie)
	if rec.Code != 200 {
		t.Fatalf("station list after copies => %d", rec.Code)
	}
	page = rec.Body.String()
	for _, want := range []string{
		`data-copy-name="Alternative copy 2"`,
		`data-copy-id="alt-copy-2"`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("next copy suggestion missing %q", want)
		}
	}

	rec = e.do(http.MethodPost, "/admin/stations/alt/copy", "", "", cookie)
	if rec.Code != 303 || rec.Header().Get("Location") != "/admin/stations?copied=alt-copy-2" {
		t.Fatalf("second default copy => %d %q", rec.Code, rec.Header().Get("Location"))
	}
	items = readStationsFile(t, e.cfg)
	if len(items) != 4 || pyStr(items[3]["name"]) != "Alternative copy 2" {
		t.Fatalf("second default copy=%v", items)
	}

	rec = e.do(http.MethodPost, "/admin/stations/missing/copy", "", "", cookie)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing source copy => %d", rec.Code)
	}
}

func TestAdminStationCopyRollsBackOnPoolFailure(t *testing.T) {
	e := setupWeb(t, twoStations)
	cookie := e.login(t)
	// A file where the pools directory belongs makes rebuildPools fail.
	if err := os.WriteFile(filepath.Join(e.state, "pools"), []byte("blocked"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := e.do(http.MethodPost, "/admin/stations/example/copy", "", "", cookie)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("copy with failing pools => %d %s", rec.Code, rec.Body.String())
	}
	items := readStationsFile(t, e.cfg)
	if len(items) != 2 {
		t.Fatalf("failed copy was not rolled back: %v", items)
	}
	for _, item := range items {
		if pyStr(item["id"]) == "example-copy" {
			t.Fatalf("failed copy remained on disk: %v", item)
		}
	}
}

func TestAdminStationCopyConcurrent(t *testing.T) {
	e := setupWeb(t, `{"stations":[{"id":"example","name":"Example"}]}`)
	cookie := e.login(t)
	const copies = 6
	codes := make([]int, copies)
	locations := make([]string, copies)
	var wg sync.WaitGroup
	for i := 0; i < copies; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec := e.do(http.MethodPost, "/admin/stations/example/copy", "", "", cookie)
			codes[i] = rec.Code
			locations[i] = rec.Header().Get("Location")
		}(i)
	}
	wg.Wait()
	seenIDs := map[string]bool{}
	for i := 0; i < copies; i++ {
		if codes[i] != http.StatusSeeOther {
			t.Fatalf("concurrent copy %d => %d", i, codes[i])
		}
		seenIDs[locations[i]] = true
	}
	if len(seenIDs) != copies {
		t.Fatalf("concurrent copies collided: %v", locations)
	}
	items := readStationsFile(t, e.cfg)
	if len(items) != copies+1 {
		t.Fatalf("concurrent copies lost updates: got %d stations, want %d", len(items), copies+1)
	}
	ids := map[string]bool{}
	names := map[string]bool{}
	for _, item := range items {
		id := pyStr(item["id"])
		name := pyStr(item["name"])
		if ids[id] {
			t.Fatalf("duplicate station id %q", id)
		}
		if names[name] {
			t.Fatalf("duplicate station name %q", name)
		}
		ids[id] = true
		names[name] = true
	}
}

func TestDefaultStationLogoOverlay(t *testing.T) {
	e := setupWeb(t, `{"stations":[
		{"id":"example","name":"Example"},
		{"id":"long","name":"A Very Long Station Name That Needs Wrapping"}
	]}`)
	staticLogo, err := staticFS.ReadFile("static/logo-300.png")
	if err != nil {
		t.Fatal(err)
	}
	rec := e.do(http.MethodGet, "/logo/example.png", "", "")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("default logo => %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	body := rec.Body.Bytes()
	if bytes.Equal(body, staticLogo) {
		t.Fatal("default station logo is still the bare Spica mark")
	}
	img, err := png.Decode(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("decode default logo: %v", err)
	}
	if b := img.Bounds(); b.Dx() != 300 || b.Dy() != 300 {
		t.Fatalf("default logo bounds=%v", b)
	}
	_, _, _, alpha := img.At(1, 150).RGBA()
	if alpha == 0 || alpha == 0xffff {
		t.Fatalf("middle overlay band alpha=%d, want translucent", alpha)
	}
	again := e.do(http.MethodGet, "/logo/example.png", "", "")
	if again.Code != 200 || !bytes.Equal(again.Body.Bytes(), body) {
		t.Fatal("default logo output is not stable")
	}

	long := e.do(http.MethodGet, "/logo/long.png", "", "")
	if long.Code != 200 || long.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("long-name default logo => %d %q", long.Code, long.Header().Get("Content-Type"))
	}
	if bytes.Equal(long.Body.Bytes(), body) {
		t.Fatal("different station names produced the same default logo")
	}
	if img, err := png.Decode(bytes.NewReader(long.Body.Bytes())); err != nil {
		t.Fatalf("decode long-name logo: %v", err)
	} else if b := img.Bounds(); b.Dx() != 300 || b.Dy() != 300 {
		t.Fatalf("long-name logo bounds=%v", b)
	}
}

func TestStationLibraryFiltersAndActions(t *testing.T) {
	e := setupWeb(t, twoStations)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "AlphaSong", "Alpha", "First", 2001, 210)
	seedTrack(t, conn, "t2", "BetaSong", "Beta", "Second", 2002, 220)
	seedTrack(t, conn, "t3", "AlphaOther", "Alpha", "First", 2003, 230)
	if _, err := conn.Exec(`INSERT INTO track_genres (track_id, label, source) VALUES ('t1','Rock','tag'),('t2','Pop','tag'),('t3','Rock','tag')`); err != nil {
		t.Fatal(err)
	}

	// Facets are scoped by the other active filters: selecting an artist narrows
	// album/track/genre options, while the artist list still lets another artist
	// be added (its own filter is ignored).
	view, err := buildLibrary(conn, "example", &config.Station{ID: "example", Name: "Example"},
		lineupSets{}, url.Values{"artist": {"alpha"}})
	if err != nil {
		t.Fatal(err)
	}
	albumVals := []string{}
	for _, o := range view.AlbumOptions {
		albumVals = append(albumVals, o.Value)
	}
	if !contains(albumVals, "alb-t1") || !contains(albumVals, "alb-t3") || contains(albumVals, "alb-t2") {
		t.Fatalf("album facets for artist=alpha: %v", albumVals)
	}
	trackVals := []string{}
	for _, o := range view.TrackOptions {
		trackVals = append(trackVals, o.Value)
	}
	if !contains(trackVals, "t1") || !contains(trackVals, "t3") || contains(trackVals, "t2") {
		t.Fatalf("track facets for artist=alpha: %v", trackVals)
	}
	if len(view.FacetJSON) == 0 || !strings.Contains(view.FacetJSON, `"t1":1`) {
		t.Fatalf("facet JSON = %q", view.FacetJSON)
	}
	cookie := e.login(t)

	form := e.do(http.MethodGet, "/admin/stations/example", "", "", cookie)
	if form.Code != 200 {
		t.Fatalf("station form => %d", form.Code)
	}
	page := form.Body.String()
	for _, want := range []string{
		"AlphaSong", "BetaSong", "Include all 3", "whole library",
		"Post-hoc filters applied after the rules above",
		"post-hoc filters, just like tags",
		`name="include_tracks"`, `hx-post="/admin/stations/example/library`,
		`id="confirm-dialog"`, `id="library-facets"`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("library page missing %q", want)
		}
	}

	// Dropdown filters narrow the table.
	for query, pair := range map[string][2]string{
		"artist=alpha": {"AlphaSong", "BetaSong"},
		"album=alb-t2": {"BetaSong", "AlphaSong"},
		"track=t3":     {"AlphaOther", "AlphaSong"},
		"q=beta":       {"BetaSong", "AlphaSong"},
	} {
		want, deny := pair[0], pair[1]
		rec := e.do(http.MethodGet, "/admin/stations/example/library?"+query, "", "", cookie)
		body := rec.Body.String()
		if rec.Code != 200 || !strings.Contains(body, want) || strings.Contains(body, deny) {
			t.Fatalf("filter %s want %s deny %s => %d %s", query, want, deny, rec.Code, body)
		}
	}
	// Empty include list means whole library; status=included still shows all.
	// status=excluded should show nothing.
	rec := e.do(http.MethodGet, "/admin/stations/example/library?status=excluded", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "No rows match") {
		t.Fatalf("status excluded => %d %s", rec.Code, rec.Body.String())
	}

	// Row include edits the draft and returns the OOB hidden state.
	rec = e.do(http.MethodPost, "/admin/stations/example/library?action=include&key=t1",
		url.Values{"include_tracks": {`[]`}, "exclude_tracks": {`[]`}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 {
		t.Fatalf("row include => %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `hx-swap-oob="true"`) || !strings.Contains(body, "1 track included") ||
		!strings.Contains(body, `value="&#34;t1&#34;"`) && !strings.Contains(body, `value="[&#34;t1&#34;]"`) {
		t.Fatalf("row include body = %s", body)
	}
	if !strings.Contains(body, "track include override") || strings.Contains(body, "not playing") {
		t.Fatalf("row include should show an explicit override reason: %s", body)
	}

	// Bulk exclude applies to every matching row, not just the visible page.
	rec = e.do(http.MethodPost, "/admin/stations/example/library?action=exclude_all&artist=alpha",
		url.Values{"include_tracks": {`[]`}, "exclude_tracks": {`[]`}, "artist": {"alpha"}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 {
		t.Fatalf("bulk exclude => %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "2 tracks excluded") {
		t.Fatalf("bulk exclude body=%s", rec.Body.String())
	}

	// Clear overrides removes only track overrides, not station rules.
	rec = e.do(http.MethodPost, "/admin/stations/example/library?action=clear_all&page=1",
		url.Values{"include_tracks": {`["t1"]`}, "exclude_tracks": {`["t2"]`}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "no overrides or entity rules") {
		t.Fatalf("clear overrides => %d %s", rec.Code, rec.Body.String())
	}

	// Rules that resolve to nothing are refused by Save.
	bad := url.Values{"name": {"Example"}, "include_artists": {"Nobody"},
		"include_tracks": {`[]`}, "exclude_tracks": {`[]`}, "stream_codec": {"mp3"}}
	rec = e.do(http.MethodPost, "/admin/stations/example", bad.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Nothing would play") {
		t.Fatalf("invalid rules save => %d %s", rec.Code, rec.Body.String())
	}
	for _, st := range readStationsFile(t, e.cfg) {
		if pyStr(st["id"]) == "example" && fmt.Sprint(st["include_artists"]) == "[Nobody]" {
			t.Fatal("invalid rules were written")
		}
	}
	good := url.Values{"name": {"Example"}, "genres": {"Rock"},
		"include_tracks": {`["t1","t2"]`}, "exclude_tracks": {`["t2"]`}, "stream_codec": {"mp3"}}
	rec = e.do(http.MethodPost, "/admin/stations/example", good.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Saved") ||
		!strings.Contains(rec.Body.String(), `hx-swap-oob="outerHTML"`) ||
		!strings.Contains(rec.Body.String(), `<div class="track">2 tracks</div>`) {
		t.Fatalf("valid rules save => %d %s", rec.Code, rec.Body.String())
	}
	for _, st := range readStationsFile(t, e.cfg) {
		if pyStr(st["id"]) == "example" &&
			(fmt.Sprint(st["include_tracks"]) != "[t1]" || fmt.Sprint(st["exclude_tracks"]) != "[t2]" ||
				fmt.Sprint(st["include_genres"]) != "[Rock]") {
			t.Fatalf("saved station=%v", st)
		}
	}
}

func TestStationLibraryRulesAndOverrides(t *testing.T) {
	e := setupWeb(t, `{"stations":[{"id":"example","name":"Example","include_genres":["Rock"],"exclude_artists":["Alpha"]}]}`)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "AlphaSong", "Alpha", "First", 2001, 210)
	seedTrack(t, conn, "t2", "BetaPop", "Beta", "Second", 2002, 220)
	seedTrack(t, conn, "t3", "BetaRock", "Beta", "Third", 2003, 230)
	if _, err := conn.Exec(`INSERT INTO track_genres (track_id, label, source) VALUES ('t1','Rock','tag'),('t2','Pop','tag'),('t3','Rock','tag')`); err != nil {
		t.Fatal(err)
	}
	cookie := e.login(t)

	// Reason column explains the winning rule.
	page := e.do(http.MethodGet, "/admin/stations/example/library", "", "", cookie).Body.String()
	if !strings.Contains(page, "artist exclude: Alpha") || !strings.Contains(page, "genre include: Rock") ||
		!strings.Contains(page, "no include rule matched") {
		t.Fatalf("rule reasons missing: %s", page)
	}
	inc := e.do(http.MethodGet, "/admin/stations/example/library?status=included", "", "", cookie).Body.String()
	if !strings.Contains(inc, "BetaRock") || strings.Contains(inc, "AlphaSong") || strings.Contains(inc, "BetaPop") {
		t.Fatalf("status=included => %s", inc)
	}
	exc := e.do(http.MethodGet, "/admin/stations/example/library?status=excluded", "", "", cookie).Body.String()
	if !strings.Contains(exc, "AlphaSong") || !strings.Contains(exc, "BetaPop") || strings.Contains(exc, "BetaRock") {
		t.Fatalf("status=excluded => %s", exc)
	}

	// A row include posts the rules from the form and previews draft overrides.
	form := url.Values{
		"genres": {"Rock"}, "exclude_artists": {"Alpha"},
		"include_tracks": {`[]`}, "exclude_tracks": {`[]`},
	}
	rec := e.do(http.MethodPost, "/admin/stations/example/library?action=include&key=t1",
		form.Encode(), "application/x-www-form-urlencoded", cookie)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "track include override") ||
		!strings.Contains(body, "1 track included") {
		t.Fatalf("row include override => %d %s", rec.Code, body)
	}
	form.Set("include_tracks", `["t1"]`)
	rec = e.do(http.MethodPost, "/admin/stations/example/library?action=exclude&key=t3",
		form.Encode(), "application/x-www-form-urlencoded", cookie)
	body = rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "track exclude override") ||
		!strings.Contains(body, "1 track excluded") {
		t.Fatalf("row exclude override => %d %s", rec.Code, body)
	}
	if !strings.Contains(body, "track include override") {
		t.Fatalf("draft include override lost: %s", body)
	}
}

func TestStationLibraryTagRuleReasons(t *testing.T) {
	e := setupWeb(t, `{"stations":[{"id":"example","name":"Example","tag_ranges":{"valence":{"min":0.5}}}]}`)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "Bright", "A", "A", 2020, 200)
	seedTrack(t, conn, "t2", "Dark", "B", "B", 2020, 200)
	oldTagID := picker.TaggerModelID
	picker.TaggerModelID = func(string) (string, error) { return "fake", nil }
	t.Cleanup(func() { picker.TaggerModelID = oldTagID })
	storeConn, err := features.Connect("", true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer storeConn.Close()
	version := features.TagVersion("fake")
	if err := store.InsertTags(storeConn, []store.TagRow{
		{TrackID: "t1", Version: version, Values: [6]float32{0.9, 0.8, 0.7, 0.1, 0.2, -8}},
		{TrackID: "t2", Version: version, Values: [6]float32{0.1, 0.2, 0.3, 0.1, 0.2, -8}},
	}); err != nil {
		t.Fatal(err)
	}
	cookie := e.login(t)
	body := e.do(http.MethodGet, "/admin/stations/example/library", "", "", cookie).Body.String()
	if !strings.Contains(body, "Bright") || !strings.Contains(body, "valence 0.10 below 0.50") {
		t.Fatalf("tag rule reason missing: %s", body)
	}
}

func TestStationLibraryArtistAndAlbumViews(t *testing.T) {
	e := setupWeb(t, `{"stations":[{"id":"example","name":"Example","include_genres":["Rock"]}]}`)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "AlphaOne", "Alpha", "Shared", 2001, 210)
	seedTrack(t, conn, "t2", "AlphaTwo", "Alpha", "Shared", 2002, 220)
	seedTrack(t, conn, "t3", "BetaOne", "Beta", "Other", 2003, 230)
	if _, err := conn.Exec(`UPDATE tracks SET album_id='alb-shared' WHERE id IN ('t1','t2')`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`INSERT INTO track_genres (track_id, label, source) VALUES ('t1','Rock','tag'),('t2','Rock','tag'),('t3','Pop','tag')`); err != nil {
		t.Fatal(err)
	}
	cookie := e.login(t)

	// Genre filter is gone from the table controls.
	page := e.do(http.MethodGet, "/admin/stations/example", "", "", cookie).Body.String()
	if strings.Contains(page, `name="genre"`) {
		t.Fatalf("genre table filter should be gone: %s", page)
	}
	// Artist view aggregates tracks and has a rule state.
	artistView := e.do(http.MethodGet, "/admin/stations/example/library?view=artist", "", "", cookie)
	body := artistView.Body.String()
	if artistView.Code != 200 || !strings.Contains(body, "Alpha") || !strings.Contains(body, "Beta") ||
		!strings.Contains(body, "2 included") || !strings.Contains(body, "no rule") {
		t.Fatalf("artist view => %d %s", artistView.Code, body)
	}

	base := url.Values{
		"genres":         {"Rock"},
		"include_tracks": {`[]`}, "exclude_tracks": {`[]`},
		"include_artists": {`[]`}, "exclude_artists": {`[]`},
		"include_albums": {`[]`}, "exclude_albums": {`[]`},
		"view": {"artist"},
	}
	// Including an artist row adds an artist rule for future tracks too.
	rec := e.do(http.MethodPost, "/admin/stations/example/library?action=artist_include&key=Alpha&view=artist",
		base.Encode(), "application/x-www-form-urlencoded", cookie)
	body = rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "1 artist included") ||
		!strings.Contains(body, "included rule") ||
		!(strings.Contains(body, `value="[&#34;Alpha&#34;]"`) || strings.Contains(body, `value="[&quot;Alpha&quot;]"`)) {
		t.Fatalf("artist include => %d %s", rec.Code, body)
	}
	// Excluding another artist row drafts an artist exclude rule.
	base.Set("include_artists", `["Alpha"]`)
	rec = e.do(http.MethodPost, "/admin/stations/example/library?action=artist_exclude&key=Beta&view=artist",
		base.Encode(), "application/x-www-form-urlencoded", cookie)
	body = rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "1 artist included") ||
		!strings.Contains(body, "1 artist excluded") || !strings.Contains(body, "excluded rule") {
		t.Fatalf("artist exclude => %d %s", rec.Code, body)
	}

	// Bulk artist actions write artist rules for every matching entity row.
	bulk := url.Values{
		"genres":         {"Rock"},
		"include_tracks": {`[]`}, "exclude_tracks": {`[]`},
		"include_artists": {`[]`}, "exclude_artists": {`[]`},
		"include_albums": {`[]`}, "exclude_albums": {`[]`},
		"view": {"artist"},
	}
	rec = e.do(http.MethodPost, "/admin/stations/example/library?action=include_all&view=artist&page=1",
		bulk.Encode(), "application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "2 artists included") {
		t.Fatalf("bulk artist include => %d %s", rec.Code, rec.Body.String())
	}

	// Album view uses album ids and includes every track on the album.
	albumView := e.do(http.MethodGet, "/admin/stations/example/library?view=album", "", "", cookie)
	body = albumView.Body.String()
	if albumView.Code != 200 || !strings.Contains(body, "Shared") ||
		!strings.Contains(body, "2 included") || !strings.Contains(body, "Other") {
		t.Fatalf("album view => %d %s", albumView.Code, body)
	}
	albumForm := url.Values{
		"genres":         {"Rock"},
		"include_tracks": {`[]`}, "exclude_tracks": {`[]`},
		"include_artists": {`[]`}, "exclude_artists": {`[]`},
		"include_albums": {`[]`}, "exclude_albums": {`[]`},
		"view": {"album"},
	}
	rec = e.do(http.MethodPost, "/admin/stations/example/library?action=album_include&key=alb-shared&view=album",
		albumForm.Encode(), "application/x-www-form-urlencoded", cookie)
	body = rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "1 album included") ||
		!strings.Contains(body, "included rule") || !strings.Contains(body, `alb-shared`) {
		t.Fatalf("album include => %d %s", rec.Code, body)
	}

	// Saving persists artist and album rules.
	saved := url.Values{
		"name": {"Example"}, "genres": {"Rock"},
		"include_tracks": {`[]`}, "exclude_tracks": {`[]`},
		"include_artists": {`["Alpha"]`}, "exclude_artists": {`[]`},
		"include_albums": {`["alb-shared"]`}, "exclude_albums": {`[]`},
		"stream_codec": {"mp3"},
	}
	rec = e.do(http.MethodPost, "/admin/stations/example", saved.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Saved") {
		t.Fatalf("save entity rules => %d %s", rec.Code, rec.Body.String())
	}
	for _, st := range readStationsFile(t, e.cfg) {
		if pyStr(st["id"]) == "example" &&
			(fmt.Sprint(st["include_artists"]) != "[Alpha]" ||
				fmt.Sprint(st["include_albums"]) != "[alb-shared]") {
			t.Fatalf("saved entity rules = %v", st)
		}
	}
}

func TestStationLibraryEntityRuleStatusFilter(t *testing.T) {
	e := setupWeb(t, `{"stations":[{"id":"example","name":"Example","include_artists":["Alpha"],"exclude_albums":["alb-beta"]}]}`)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "AlphaOne", "Alpha", "Shared", 2001, 210)
	seedTrack(t, conn, "t2", "BetaOne", "Beta", "Other", 2002, 210)
	if _, err := conn.Exec(`UPDATE tracks SET album_id='alb-beta' WHERE id='t2'`); err != nil {
		t.Fatal(err)
	}
	cookie := e.login(t)
	inc := e.do(http.MethodGet, "/admin/stations/example/library?view=artist&status=included", "", "", cookie).Body.String()
	if !strings.Contains(inc, "Alpha") || strings.Contains(inc, "Beta") {
		t.Fatalf("artist status=included => %s", inc)
	}
	exc := e.do(http.MethodGet, "/admin/stations/example/library?view=album&status=excluded", "", "", cookie).Body.String()
	if !strings.Contains(exc, "Other") || strings.Contains(exc, "Shared") {
		t.Fatalf("album status=excluded => %s", exc)
	}
}

func TestStationLibraryEntityStatusUsesEffectiveOutcome(t *testing.T) {
	e := setupWeb(t, `{"stations":[{"id":"example","name":"Example","include_genres":["Rock"]}]}`)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "MixedRock", "Mixed", "A", 2001, 210)
	seedTrack(t, conn, "t2", "MixedPop", "Mixed", "B", 2002, 210)
	seedTrack(t, conn, "t3", "PureRock", "RockOnly", "C", 2003, 210)
	seedTrack(t, conn, "t4", "PurePop", "PopOnly", "D", 2004, 210)
	if _, err := conn.Exec(`INSERT INTO track_genres (track_id, label, source) VALUES
		('t1','Rock','tag'),('t2','Pop','tag'),('t3','Rock','tag'),('t4','Pop','tag')`); err != nil {
		t.Fatal(err)
	}
	cookie := e.login(t)
	inc := e.do(http.MethodGet, "/admin/stations/example/library?view=artist&status=included", "", "", cookie).Body.String()
	if !strings.Contains(inc, "RockOnly") || strings.Contains(inc, "Mixed") || strings.Contains(inc, "PopOnly") {
		t.Fatalf("status=included should show fully included rows: %s", inc)
	}
	part := e.do(http.MethodGet, "/admin/stations/example/library?view=artist&status=partial", "", "", cookie).Body.String()
	if !strings.Contains(part, "Mixed") || strings.Contains(part, "RockOnly") || strings.Contains(part, "PopOnly") {
		t.Fatalf("status=partial should show mixed rows: %s", part)
	}
	if !strings.Contains(part, "1 included") || !strings.Contains(part, "1 excluded") ||
		!strings.Contains(part, "Partial") {
		t.Fatalf("mixed artist counts or partial tab missing: %s", part)
	}
	exc := e.do(http.MethodGet, "/admin/stations/example/library?view=artist&status=excluded", "", "", cookie).Body.String()
	if !strings.Contains(exc, "PopOnly") || strings.Contains(exc, "Mixed") || strings.Contains(exc, "RockOnly") {
		t.Fatalf("status=excluded should show fully excluded rows: %s", exc)
	}
	trackView := e.do(http.MethodGet, "/admin/stations/example/library?view=track&status=partial", "", "", cookie).Body.String()
	if strings.Contains(trackView, ">Partial<") || !strings.Contains(trackView, "MixedRock") {
		t.Fatalf("track view should ignore partial status: %s", trackView)
	}
}

func TestStationGenreSelectionFollowsCanonicalMappings(t *testing.T) {
	e := setupWeb(t, `{"stations":[{"id":"example","name":"Example","include_genres":["Nu Disco"]}]}`)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "DiscoOne", "Alpha", "First", 2001, 210)
	seedTrack(t, conn, "t2", "ElectronicTwo", "Beta", "Second", 2002, 210)
	seedTrack(t, conn, "t3", "RockThree", "Gamma", "Third", 2003, 210)
	if _, err := conn.Exec(`INSERT INTO track_genres (track_id, label, source) VALUES
		('t1','Nu Disco','tag'),('t2','Electronic','tag'),('t3','Rock','tag')`); err != nil {
		t.Fatal(err)
	}
	if err := genres.AddAlias("Nu Disco", "Electronic"); err != nil {
		t.Fatal(err)
	}
	cookie := e.login(t)

	page := e.do(http.MethodGet, "/admin/stations/example", "", "", cookie).Body.String()
	if !strings.Contains(page, `value="Electronic"`) || strings.Contains(page, `value="Nu Disco"`) {
		t.Fatalf("station genre options should be canonical only: %s", page)
	}
	if !strings.Contains(page, "raw labels: Electronic, Nu Disco") {
		t.Fatalf("canonical option should list raw members: %s", page)
	}
	// Old saved raw rule canonicalises and catches both labels.
	if !strings.Contains(page, "genre include: Electronic") {
		t.Fatalf("old rule should match canonical genre reasons: %s", page)
	}
	form := url.Values{
		"name": {"Example"}, "genres": {"Electronic"}, "stream_codec": {"mp3"},
	}
	rec := e.do(http.MethodPost, "/admin/stations/example", form.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Saved") {
		t.Fatalf("save canonical genre => %d %s", rec.Code, rec.Body.String())
	}
	for _, st := range readStationsFile(t, e.cfg) {
		if pyStr(st["id"]) == "example" && fmt.Sprint(st["include_genres"]) != "[Electronic]" {
			t.Fatalf("saved canonical genre=%v", st)
		}
	}
	body := e.do(http.MethodGet, "/admin/stations/example/library?status=included", "", "", cookie).Body.String()
	if !strings.Contains(body, "DiscoOne") || !strings.Contains(body, "ElectronicTwo") ||
		strings.Contains(body, "RockThree") || !strings.Contains(body, "genre include: Electronic") {
		t.Fatalf("saved canonical rule should include aliased tracks: %s", body)
	}
	if !strings.Contains(body, `title="Electronic">Electronic</td>`) || strings.Contains(body, "Nu Disco") {
		t.Fatalf("table genre column should show canonical genre: %s", body)
	}
}

func TestAdminGenresMergeSwapsFragment(t *testing.T) {
	e := setupWeb(t, `{"stations":[{"id":"example","name":"Example"}]}`)
	conn := e.conn(t)
	for _, id := range []string{"t1", "t2", "t3"} {
		seedTrack(t, conn, id, "Title "+id, "Band", "Record", 2000, 200)
	}
	if _, err := conn.Exec(`INSERT INTO track_genres (track_id, label, source) VALUES
		('t1','Indie','tag'),('t2','Indie','tag'),('t3','Rock','tag')`); err != nil {
		t.Fatal(err)
	}
	cookie := e.login(t)
	body := url.Values{"labels": {"Indie"}, "into": {"Rock"}}.Encode()
	req := httptest.NewRequest(http.MethodPost, "/admin/genres/merge", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	out := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(out, `id="genre-admin"`) ||
		!strings.Contains(out, "2 labels now answer Rock") ||
		strings.Contains(out, "<html") || strings.Contains(out, "<!doctype") {
		t.Fatalf("htmx merge swap => %d %s", rec.Code, out)
	}
}

func TestGenreMutationReportsPoolRebuildFailure(t *testing.T) {
	e := setupWeb(t, `{"stations":[{"id":"example","name":"Example"}]}`)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "Title", "Band", "Record", 2000, 200)
	if _, err := conn.Exec(`INSERT INTO track_genres (track_id, label, source) VALUES ('t1','Indie','tag')`); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.state, "pools"), []byte("blocked"), 0o644); err != nil {
		t.Fatal(err)
	}
	cookie := e.login(t)
	req := httptest.NewRequest(http.MethodPost, "/admin/genres/merge",
		strings.NewReader(url.Values{"labels": {"Indie"}, "into": {"Rock"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "genre change was saved") {
		t.Fatalf("pool failure response => %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(e.state, "genre-aliases.json")); err != nil {
		t.Fatalf("genre change did not persist: %v", err)
	}
}

func TestStationRenameRefusesExistingDestinationState(t *testing.T) {
	e := setupWeb(t, twoStations)
	_ = e.conn(t)
	for _, id := range []string{"example", "renamed"} {
		path := filepath.Join(e.state, "now", id+".txt")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(id+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cookie := e.login(t)
	rec := e.do(http.MethodPost, "/admin/stations/example",
		url.Values{"name": {"Example"}, "new_id": {"renamed"}, "tab": {"general"}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("rename into existing state => %d %s", rec.Code, rec.Body.String())
	}
	stations := readStationsFile(t, e.cfg)
	ids := []string{}
	for _, st := range stations {
		ids = append(ids, pyStr(st["id"]))
	}
	if strings.Join(ids, ",") != "example,library" {
		t.Fatalf("failed rename changed stations: %v", ids)
	}
	if data, _ := os.ReadFile(filepath.Join(e.state, "now", "renamed.txt")); string(data) != "renamed\n" {
		t.Fatalf("destination state overwritten: %q", data)
	}
}

func TestAdminGenresBlankInputsAreRejected(t *testing.T) {
	e := setupWeb(t, `{"stations":[{"id":"example","name":"Example"}]}`)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "Title", "Band", "Record", 2000, 200)
	if _, err := conn.Exec(`INSERT INTO track_genres (track_id, label, source) VALUES ('t1','Indie','tag')`); err != nil {
		t.Fatal(err)
	}
	cookie := e.login(t)
	post := func(path string, form url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("HX-Request", "true")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, req)
		return rec
	}
	rec := post("/admin/genres/merge", url.Values{"labels": {"Indie"}, "into": {"  "}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Enter a genre to merge into") {
		t.Fatalf("blank merge => %d %s", rec.Code, rec.Body.String())
	}
	rec = post("/admin/genres/add", url.Values{"source": {" "}, "target": {"Rock"}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Enter both a source and a target") {
		t.Fatalf("blank add => %d %s", rec.Code, rec.Body.String())
	}
	rec = post("/admin/genres/delete", url.Values{"source": {""}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Enter a genre rule to delete") {
		t.Fatalf("blank delete => %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(e.state, "genre-aliases.json")); !os.IsNotExist(err) {
		t.Fatalf("blank genre input changed the alias file: %v", err)
	}
}

func TestMediaPlaylistsLogosAndStreamInfo(t *testing.T) {
	stations := `{"stations":[{
		"id":"example","name":"Example","tagline":"Example radio",
		"tags":["indie","post-punk"],"language":"en","country":"GB"
	}]}`
	e := setupWeb(t, stations)
	rec := e.do(http.MethodGet, "/example.m3u", "", "")
	wantM3U := "#EXTM3U\n#EXTINF:-1,Example\nhttps://radio.example/listen/example\n"
	if rec.Code != 200 || rec.Body.String() != wantM3U || rec.Header().Get("Content-Type") != "audio/x-mpegurl" {
		t.Fatalf("/example.m3u => %d %q %q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	all := e.do(http.MethodGet, "/stations.m3u", "", "").Body.String()
	for _, want := range []string{
		`tvg-id="example"`, `tvg-name="Example"`,
		`tvg-logo="https://radio.example/logo/example.png"`,
		`group-title="indie"`, `radio="true"`,
	} {
		if !strings.Contains(all, want) {
			t.Fatalf("stations.m3u missing %q: %s", want, all)
		}
	}
	if strings.Contains(all, "http://") {
		t.Fatal("stations.m3u leaked http://")
	}
	pls := e.do(http.MethodGet, "/example.pls", "", "").Body.String()
	for _, want := range []string{"Title1=Example", "File1=https://radio.example/listen/example", "Length1=-1"} {
		if !strings.Contains(pls, want) {
			t.Fatalf("pls missing %q", want)
		}
	}
	xspf := e.do(http.MethodGet, "/example.xspf", "", "").Body.String()
	for _, want := range []string{
		"<title>Example</title>",
		"<image>https://radio.example/logo/example.png</image>",
		"<info>https://radio.example/s/example</info>",
	} {
		if !strings.Contains(xspf, want) {
			t.Fatalf("xspf missing %q", want)
		}
	}

	rec = e.do(http.MethodGet, "/s/example/streaminfo.json", "", "")
	var info map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	checks := map[string]any{
		"icy-version": 2.0, "icy-name": "Example", "icy-description": "Example radio",
		"icy-genre": "indie, post-punk", "icy-language-codes": "en", "icy-country-code": "GB",
		"icy-main-stream-url": "https://radio.example/listen/example",
		"icy-logo":            "https://radio.example/logo/example.png",
		"icy-index-metadata":  0.0, "icy-do-not-index": 1.0,
	}
	for key, want := range checks {
		if info[key] != want {
			t.Fatalf("streaminfo[%s]=%v want %v", key, info[key], want)
		}
	}
	if rec.Header().Get("Cache-Control") != "public, max-age=60" {
		t.Fatalf("streaminfo cache-control=%q", rec.Header().Get("Cache-Control"))
	}
	config.Indexable = true
	rec = e.do(http.MethodGet, "/s/example/streaminfo.json", "", "")
	info = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &info)
	if info["icy-index-metadata"] != 1.0 || info["icy-do-not-index"] != 0.0 {
		t.Fatalf("indexable streaminfo=%v", info)
	}

	// Uploaded logo served, external logo redirects, traversal falls back to mark.
	item := readStationsFile(t, e.cfg)[0]
	image := []byte("\x89PNG\r\n\x1a\n" + "012345678901234567890123")
	_ = os.MkdirAll(filepath.Join(e.cfg, "logos"), 0o755)
	_ = os.WriteFile(filepath.Join(e.cfg, "logos", "abc123.png"), image, 0o644)
	item["logo"] = "logos/abc123.png"
	_ = writeStations([]map[string]any{item})
	_, _ = state.ReloadStations()
	rec = e.do(http.MethodGet, "/logo/example.png", "", "")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" || !bytes.Equal(rec.Body.Bytes(), image) {
		t.Fatalf("uploaded logo => %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	item["logo"] = "https://cdn.example/example.png"
	_ = writeStations([]map[string]any{item})
	_, _ = state.ReloadStations()
	rec = e.do(http.MethodGet, "/logo/example.png", "", "")
	if rec.Code != 302 || rec.Header().Get("Location") != "https://cdn.example/example.png" {
		t.Fatalf("external logo => %d %q", rec.Code, rec.Header().Get("Location"))
	}
	item["logo"] = "../../etc/passwd"
	_ = writeStations([]map[string]any{item})
	_, _ = state.ReloadStations()
	rec = e.do(http.MethodGet, "/logo/example.png", "", "")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" ||
		!bytes.HasPrefix(rec.Body.Bytes(), []byte("\x89PNG")) || bytes.Contains(rec.Body.Bytes(), []byte("root:")) {
		t.Fatalf("traversal logo => %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
}

func TestStatusAndCompatAPI(t *testing.T) {
	e := setupWeb(t, `{"stations":[{"id":"example","name":"Example","tagline":"Example radio","tags":["indie","post-punk"],"language":"en","country":"GB"}]}`)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "One", "A", "Record", 2020, 200)
	seedTrack(t, conn, "t2", "Two", "B", "Record", 2020, 240)
	seedTrack(t, conn, "t3", "Three", "C", "Record", 2020, 180)
	if _, err := conn.Exec("INSERT OR REPLACE INTO album_art (album_id, cover_id) VALUES ('alb-t2','cover_abc_12345')"); err != nil {
		t.Fatal(err)
	}

	fired := time.Now().Add(-120 * time.Second)
	nowFile := filepath.Join(e.state, "now", "example.txt")
	_ = os.MkdirAll(filepath.Dir(nowFile), 0o755)
	if err := os.WriteFile(nowFile, []byte("B - Two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(nowFile, fired, fired); err != nil {
		t.Fatal(err)
	}
	history := filepath.Join(e.state, "history", "example.jsonl")
	_ = os.MkdirAll(filepath.Dir(history), 0o755)
	var lines bytes.Buffer
	for _, row := range []map[string]any{
		{"t": ledger.UTCStamp(float64(fired.Unix()) - 300), "id": "t1", "title": "One", "artist": "A", "source": "picker", "why": ""},
		{"t": ledger.UTCStamp(float64(fired.Unix()) + 20), "id": "t2", "title": "Two", "artist": "B", "source": "picker", "why": ""},
	} {
		data, _ := json.Marshal(row)
		lines.Write(data)
		lines.WriteByte('\n')
	}
	if err := os.WriteFile(history, lines.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	addr := startTelnet(t, map[string]string{
		"q_example.queue":     "28",
		"request.metadata 28": `status="ready"` + "\n" + `initial_uri="http://n/rest/stream?id=t3"`,
	})
	config.LiqTelnet = addr
	cookie := e.login(t)

	rec := e.do(http.MethodGet, "/admin/api/status", "", "", cookie)
	if rec.Code != 200 {
		t.Fatalf("/admin/api/status => %d %s", rec.Code, rec.Body.String())
	}
	var status map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	st := status["stations"].(map[string]any)["example"].(map[string]any)
	if st["description"] != "Example radio" || st["language"] != "en" || st["country"] != "GB" {
		t.Fatalf("status identity=%v", st)
	}
	if st["artist"] != "B" || st["title"] != "Two" || intOrZero(st["duration"]) != 240 {
		t.Fatalf("status track=%v", st)
	}
	elapsed, _ := asFloat(st["elapsed"])
	if math.Abs(elapsed-120) > 2 {
		t.Fatalf("status elapsed=%v", st["elapsed"])
	}
	startedAt, _ := st["started_at"].(string)
	startedEpoch := ledger.ParseStamp(startedAt)
	if startedEpoch == nil || math.Abs(*startedEpoch-(float64(time.Now().Unix())-120)) > 3 {
		t.Fatalf("status started_at=%q", startedAt)
	}
	streams := st["streams"].([]any)
	if streams[0].(map[string]any)["url"] != "https://radio.example/listen/example" {
		t.Fatalf("status stream=%v", streams[0])
	}
	if st["next"].(map[string]any)["title"] != "Three" {
		t.Fatalf("status next=%v", st["next"])
	}
	hist := st["history"].([]any)
	if hist[0].(map[string]any)["title"] != "Two" ||
		hist[0].(map[string]any)["played_at"] != startedAt ||
		hist[1].(map[string]any)["title"] != "One" {
		t.Fatalf("status history=%v", hist)
	}

	rec = e.do(http.MethodGet, "/api/nowplaying/example", "", "")
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("compat => %d cache=%q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	station := body["station"].(map[string]any)
	if station["listen_url"] != "https://radio.example/listen/example" ||
		station["playlist_pls_url"] != "https://radio.example/example.pls" ||
		station["playlist_m3u_url"] != "https://radio.example/example.m3u" ||
		station["is_public"] != true {
		t.Fatalf("compat station=%v", station)
	}
	mount := station["mounts"].([]any)[0].(map[string]any)
	if mount["url"] != "https://radio.example/listen/example" || mount["path"] != "/example.mp3" ||
		intOrZero(mount["listeners"]) != 0 {
		t.Fatalf("compat mount=%v", mount)
	}
	if body["live"].(map[string]any)["art"] != nil || body["live"].(map[string]any)["is_live"] != false {
		t.Fatalf("compat live=%v", body["live"])
	}
	np := body["now_playing"].(map[string]any)
	if np["song"].(map[string]any)["title"] != "Two" ||
		np["song"].(map[string]any)["artist"] != "B" ||
		np["song"].(map[string]any)["text"] != "B - Two" ||
		!strings.Contains(pyStr(np["song"].(map[string]any)["art"]), "/art/alb-t2") ||
		intOrZero(np["duration"]) != 240 || np["sh_id"] != 0.0 || np["playlist"] != "" {
		t.Fatalf("compat now_playing=%v", np)
	}
	if _, ok := np["played_at"].(float64); !ok {
		t.Fatalf("compat played_at not int: %v", np["played_at"])
	}
	songHist := body["song_history"].([]any)
	if songHist[0].(map[string]any)["played_at"] != np["played_at"] ||
		songHist[0].(map[string]any)["song"].(map[string]any)["title"] != "Two" {
		t.Fatalf("compat history=%v", songHist)
	}
	next := body["playing_next"].(map[string]any)
	if next["song"].(map[string]any)["title"] != "Three" || next["song"].(map[string]any)["text"] != "C - Three" {
		t.Fatalf("compat playing_next=%v", next)
	}
	if body["is_online"] != false {
		t.Fatalf("compat is_online=%v", body["is_online"])
	}

	rec = e.do(http.MethodGet, "/api/nowplaying", "", "")
	var list []map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list) != 1 || list[0]["station"].(map[string]any)["id"] != "example" {
		t.Fatalf("compat list=%v", list)
	}

	// Other JSON routes.
	rec = e.do(http.MethodGet, "/health", "", "")
	var health map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &health)
	if health["ok"] != true || health["stations"].([]any)[0] != "example" {
		t.Fatalf("health=%v", health)
	}
	rec = e.do(http.MethodGet, "/admin/api/coverage", "", "", cookie)
	var cov map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &cov)
	for _, key := range []string{"genres", "years", "popularity"} {
		if _, ok := cov[key]; !ok {
			t.Fatalf("coverage missing %s: %v", key, cov)
		}
	}
	rec = e.do(http.MethodGet, "/admin/api/aliases", "", "", cookie)
	var aliases map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &aliases)
	if _, ok := aliases["operator"]; !ok {
		t.Fatalf("aliases=%v", aliases)
	}
	rec = e.do(http.MethodGet, "/admin/api/genres", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "untagged_tracks") {
		t.Fatalf("/admin/api/genres => %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(http.MethodGet, "/s/example/state", "", "")
	if rec.Code != 200 {
		t.Fatalf("state => %d", rec.Code)
	}
	rec = e.do(http.MethodPost, "/s/example/hear", "", "")
	if rec.Code != 204 {
		t.Fatalf("hear => %d", rec.Code)
	}

	// Forced pick.
	rec = e.do(http.MethodPost, "/admin/api/pick/example", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"station":"example"`) {
		t.Fatalf("pick => %d %s", rec.Code, rec.Body.String())
	}
}

func TestLogoutRejectsUnauthenticatedAndCrossSite(t *testing.T) {
	e := setupWeb(t, twoStations)
	cookie := e.login(t)

	rec := e.do(http.MethodPost, "/admin/logout", "", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth logout => %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.do(http.MethodGet, "/admin/settings", "", "", cookie); rec.Code != 200 {
		t.Fatalf("unauth logout revoked the session: %d", rec.Code)
	}

	req := httptest.NewRequest(http.MethodPost, "/admin/logout", nil)
	req.Header.Set("Origin", "https://evil.example")
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site logout => %d", rec.Code)
	}
	if rec := e.do(http.MethodGet, "/admin/settings", "", "", cookie); rec.Code != 200 {
		t.Fatalf("cross-site logout revoked the session: %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/admin/jobs", strings.NewReader("kind=refresh"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site admin POST => %d", rec.Code)
	}

	rec = e.do(http.MethodPost, "/admin/logout", "", "", cookie)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("logout => %d", rec.Code)
	}
}

func TestLoginRateLimit(t *testing.T) {
	e := setupWeb(t, twoStations)
	form := url.Values{"username": {"admin"}, "password": {"wrong-pass"}}.Encode()
	var last *httptest.ResponseRecorder
	for i := 0; i < 11; i++ {
		last = e.do(http.MethodPost, "/admin/login", form, "application/x-www-form-urlencoded")
	}
	if last.Code != http.StatusTooManyRequests || last.Header().Get("Retry-After") == "" {
		t.Fatalf("rate limit => %d retry=%q", last.Code, last.Header().Get("Retry-After"))
	}
}

func TestPublicStreamParametersAreValidated(t *testing.T) {
	e := setupWeb(t, `{"stations":[{"id":"example","name":"Example","streams":["mp3"]}]}`)
	for _, target := range []string{
		"/s/example/start?stream=mp3%0Ashutdown",
		"/s/example/start?stream=opus",
		"/s/example/state?stream=opus",
	} {
		method := http.MethodPost
		if strings.Contains(target, "/state") {
			method = http.MethodGet
		}
		rec := e.do(method, target, "", "")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s => %d %s", method, target, rec.Code, rec.Body.String())
		}
	}
	rec := e.do(http.MethodGet, "/health", "", "")
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" ||
		rec.Header().Get("X-Frame-Options") != "DENY" ||
		rec.Header().Get("Content-Security-Policy") == "" {
		t.Fatalf("security headers missing: %v", rec.Header())
	}
}

func TestAdminSubtreeRequiresSessionAndRootProcessRoutesAreGone(t *testing.T) {
	e := setupWeb(t, twoStations)

	for _, target := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/admin/api/status", ""},
		{http.MethodPost, "/admin/api/pick/example", ""},
		{http.MethodPost, "/admin/api/rebuild", ""},
		{http.MethodPost, "/admin/api/liq", ""},
		{http.MethodPost, "/admin/api/enrich", ""},
		{http.MethodGet, "/admin/api/jobs", ""},
		{http.MethodPost, "/admin/api/jobs", `{"kind":"refresh"}`},
		{http.MethodGet, "/admin/api/coverage", ""},
		{http.MethodGet, "/admin/api/genres", ""},
		{http.MethodGet, "/admin/api/aliases", ""},
	} {
		rec := e.do(target.method, target.path, target.body, "application/json")
		if rec.Code != http.StatusUnauthorized ||
			!strings.Contains(rec.Body.String(), "admin login required") {
			t.Fatalf("unauth %s %s => %d %s", target.method, target.path, rec.Code, rec.Body.String())
		}
	}

	for _, target := range []string{
		"/admin/jobs", "/admin/jobs/recent", "/admin/stations",
		"/admin/stations/example", "/admin/genres", "/admin/genres/tracks",
	} {
		rec := e.do(http.MethodGet, target, "", "")
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/login" {
			t.Fatalf("unauth GET %s => %d %q", target, rec.Code, rec.Header().Get("Location"))
		}
	}
	if rec := e.do(http.MethodPost, "/admin/rebuild", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth POST /admin/rebuild => %d", rec.Code)
	}

	// Public routes stay open.
	if rec := e.do(http.MethodGet, "/health", "", ""); rec.Code != 200 {
		t.Fatalf("/health => %d", rec.Code)
	}
	if rec := e.do(http.MethodGet, "/api/nowplaying", "", ""); rec.Code != 200 {
		t.Fatalf("/api/nowplaying => %d", rec.Code)
	}

	// The legacy root process API no longer exists.
	for _, target := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/status"},
		{http.MethodPost, "/pick/example"},
		{http.MethodPost, "/rebuild"},
		{http.MethodPost, "/liq"},
		{http.MethodPost, "/enrich"},
		{http.MethodGet, "/genres"},
		{http.MethodGet, "/aliases"},
		{http.MethodGet, "/coverage"},
		{http.MethodPost, "/jobs"},
		{http.MethodGet, "/jobs"},
	} {
		rec := e.do(target.method, target.path, "", "")
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("legacy %s %s => %d %s", target.method, target.path, rec.Code, rec.Body.String())
		}
	}
}

func TestEnrichReportsProviderLookupErrors(t *testing.T) {
	e := setupWeb(t, twoStations)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "Song", "Artist", "Album", 2020, 200)
	if _, err := conn.Exec(`UPDATE tracks SET artist_id='art-1', mbz_album='rel-1' WHERE id='t1'`); err != nil {
		t.Fatal(err)
	}
	oldSubsonic := enrich.SubsonicGetArtist
	oldMBGet := enrich.MBGet
	oldSleep := enrich.Sleep
	enrich.SubsonicGetArtist = func(context.Context, string) (map[string]any, error) {
		return nil, errors.New("subsonic unavailable")
	}
	enrich.MBGet = func(string) (any, error) {
		return nil, errors.New("musicbrainz unavailable")
	}
	enrich.Sleep = func(time.Duration) {}
	t.Cleanup(func() {
		enrich.SubsonicGetArtist = oldSubsonic
		enrich.MBGet = oldMBGet
		enrich.Sleep = oldSleep
		enrich.ResetThrottle()
	})
	enrich.ResetThrottle()
	cookie := e.login(t)
	var logBuf bytes.Buffer
	oldLog := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(oldLog)
	rec := e.do(http.MethodPost, "/admin/api/enrich", "", "", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("/admin/api/enrich => %d %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("/admin/api/enrich body: %v", err)
	}
	if body["from_subsonic"] != float64(0) || body["musicbrainz_resolved"] != float64(0) ||
		body["requested"] != float64(1) || body["failed"] != float64(2) {
		t.Fatalf("/admin/api/enrich body = %#v", body)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "lookup Subsonic artist MBID") ||
		!strings.Contains(logs, "lookup release artist MBID") {
		t.Fatalf("lookup failures not logged distinctly: %q", logs)
	}
	if strings.Contains(logs, "remember") {
		t.Fatalf("lookup failures logged as remember failures: %q", logs)
	}
}

func TestArtCacheAndMissingMarker(t *testing.T) {
	e := setupWeb(t, twoStations)
	conn := e.conn(t)
	if _, err := conn.Exec(`INSERT OR REPLACE INTO album_art (album_id, cover_id) VALUES
		('alb1','cover_1'),('alb2','cover_missing'),('alb3','cover_missing3')`); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		mu.Lock()
		hits[id]++
		mu.Unlock()
		if id == "cover_1" {
			w.WriteHeader(200)
			_, _ = w.Write([]byte("JPEGDATA"))
			return
		}
		w.WriteHeader(404)
	}))
	t.Cleanup(srv.Close)
	setSubsonicURL(t, srv.URL)
	if err := os.WriteFile(filepath.Join(e.state, ".subsonic-salt"), []byte("abcd1234\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	rec := e.do(http.MethodGet, "/art/alb1?size=96", "", "")
	if rec.Code != 200 || rec.Body.String() != "JPEGDATA" || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("art => %d %q %q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "public, max-age=300" {
		t.Fatalf("art cache=%q", rec.Header().Get("Cache-Control"))
	}
	coverTag := md5.Sum([]byte("cover_1"))
	if _, err := os.Stat(filepath.Join(e.state, "art", fmt.Sprintf("alb1-%x-96.jpg", coverTag[:4]))); err != nil {
		t.Fatalf("cached art missing: %v", err)
	}
	rec = e.do(http.MethodGet, "/art/alb1?size=96", "", "")
	if rec.Code != 200 || rec.Body.String() != "JPEGDATA" {
		t.Fatalf("second art => %d", rec.Code)
	}
	mu.Lock()
	if hits["cover_1"] != 1 {
		t.Fatalf("art was refetched: %v", hits)
	}
	mu.Unlock()

	rec = e.do(http.MethodGet, "/art/alb2", "", "")
	if rec.Code != 404 || rec.Header().Get("Cache-Control") != "public, max-age=86400" {
		t.Fatalf("missing art => %d %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	missingHash := md5.Sum([]byte("cover_missing"))
	missing2 := fmt.Sprintf("alb2-%x.none", missingHash[:4])
	if _, err := os.Stat(filepath.Join(e.state, "art", missing2)); err != nil {
		t.Fatalf("missing marker absent: %v", err)
	}
	mu.Lock()
	before := hits["alb2"]
	mu.Unlock()
	rec = e.do(http.MethodGet, "/art/alb2", "", "")
	if rec.Code != 404 {
		t.Fatalf("missing art second => %d", rec.Code)
	}
	mu.Lock()
	if hits["alb2"] != before {
		t.Fatalf("missing marker not honoured: %v", hits)
	}
	mu.Unlock()
	// A failed missing-marker write is logged and still returns 404. A
	// non-empty stale directory at the marker path makes the final rename fail.
	blockerHash := md5.Sum([]byte("cover_missing3"))
	blocker := filepath.Join(e.state, "art", fmt.Sprintf("alb3-%x.none", blockerHash[:4]))
	if err := os.MkdirAll(blocker, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blocker, "blocker"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(blocker, old, old); err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	oldLog := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(oldLog)
	rec = e.do(http.MethodGet, "/art/alb3", "", "")
	if rec.Code != 404 {
		t.Fatalf("missing art with marker write failure => %d", rec.Code)
	}
	if info, err := os.Stat(blocker); err != nil || info.Mode().IsRegular() {
		t.Fatalf("missing marker should not have become a regular file: %v %v", info, err)
	}
	if !strings.Contains(logBuf.String(), "write missing-cover marker failed") {
		t.Fatalf("missing marker write failure not logged: %q", logBuf.String())
	}
	rec = e.do(http.MethodGet, "/art/bad%24id", "", "")
	if rec.Code != 404 {
		t.Fatalf("bad album id => %d", rec.Code)
	}
	mu.Lock()
	beforeUnknown := len(hits)
	mu.Unlock()
	rec = e.do(http.MethodGet, "/art/ghost", "", "")
	if rec.Code != 404 {
		t.Fatalf("unknown album => %d", rec.Code)
	}
	mu.Lock()
	if len(hits) != beforeUnknown {
		t.Fatalf("unknown album reached Subsonic: %v", hits)
	}
	mu.Unlock()
	if matches, _ := filepath.Glob(filepath.Join(e.state, "art", "ghost*")); len(matches) != 0 {
		t.Fatalf("unknown album created art files: %v", matches)
	}
}

func TestRelayPassesMetadataAndCORS(t *testing.T) {
	e := setupWeb(t, `{"stations":[{"id":"relaytest","name":"Example","tagline":"Example radio","tags":["indie","alternative"]}]}`)
	var mu sync.Mutex
	var sawMetadata string
	ice := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status-json.xsl":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"icestats":{"source":[{"listenurl":"http://icecast/relaytest.mp3","listeners":0,"title":""}]}}`))
		case "/relaytest.mp3":
			mu.Lock()
			sawMetadata = r.Header.Get("Icy-MetaData")
			mu.Unlock()
			w.Header().Set("Icy-Br", "192")
			w.Header().Set("Icy-Description", "Café · 中")
			w.Header().Set("Icy-Genre", "indie, alternative")
			w.Header().Set("Icy-URL", "https://radio.example/s/relaytest")
			w.Header().Set("Ice-Audio-Info", "channels=2;bitrate=192")
			if r.Header.Get("Icy-MetaData") == "1" {
				w.Header().Set("Icy-Metaint", "16000")
			}
			w.WriteHeader(200)
			_, _ = w.Write([]byte("abc"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			_, _ = w.Write([]byte("def"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ice.Close)
	config.IcecastURL = ice.URL

	rec := e.do(http.MethodGet, "/listen/relaytest", "", "")
	_ = rec
	// The plain recorder request has no metadata header.
	req := httptest.NewRequest(http.MethodGet, "/listen/relaytest", nil)
	req.Header.Set("Icy-MetaData", "1")
	rec = httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.String() != "abcdef" {
		t.Fatalf("relay => %d body=%q", rec.Code, rec.Body.String())
	}
	mu.Lock()
	got := sawMetadata
	mu.Unlock()
	if got != "1" {
		t.Fatalf("upstream Icy-MetaData=%q", got)
	}
	for key, want := range map[string]string{
		"icy-metaint":                 "16000",
		"icy-br":                      "192",
		"icy-description":             "Café · 中",
		"icy-genre":                   "indie, alternative",
		"icy-url":                     "https://radio.example/s/relaytest",
		"icy-name":                    "Example",
		"access-control-allow-origin": "*",
	} {
		if rec.Header().Get(key) != want {
			t.Fatalf("relay header %s=%q want %q", key, rec.Header().Get(key), want)
		}
	}
	if !strings.HasPrefix(rec.Header().Get("ice-audio-info"), "channels=2") {
		t.Fatalf("ice-audio-info=%q", rec.Header().Get("ice-audio-info"))
	}
	if rec.Header().Get("Content-Type") != "audio/mpeg" {
		t.Fatalf("relay content-type=%q", rec.Header().Get("Content-Type"))
	}

	req = httptest.NewRequest(http.MethodGet, "/listen/relaytest", nil)
	req.Header.Set("Icy-MetaData", "0")
	rec = httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.String() != "abcdef" {
		t.Fatalf("relay no-meta => %d body=%q", rec.Code, rec.Body.String())
	}
	mu.Lock()
	got = sawMetadata
	mu.Unlock()
	if got != "" {
		t.Fatalf("upstream got metadata header %q when client said 0", got)
	}
	if rec.Header().Get("icy-metaint") != "" {
		t.Fatalf("relay leaked icy-metaint: %q", rec.Header().Get("icy-metaint"))
	}

	rec = e.do(http.MethodOptions, "/listen/relaytest", "", "")
	if rec.Code != 204 || rec.Header().Get("Access-Control-Allow-Origin") != "*" ||
		!strings.Contains(rec.Header().Get("Access-Control-Allow-Headers"), "Icy-MetaData") {
		t.Fatalf("options => %d %q", rec.Code, rec.Header().Get("Access-Control-Allow-Headers"))
	}
	if headerText("Café · 中") != "Café · 中" || headerText("one\r\ntwo") != "onetwo" {
		t.Fatal("headerText did not preserve sanitized text")
	}
}

func TestStationAndAdminFormFragments(t *testing.T) {
	e := setupWeb(t, twoStations)
	cookie := e.login(t)
	rec := e.do(http.MethodGet, "/admin/stations/example?error=oops", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "oops") {
		t.Fatalf("station form error flash => %d", rec.Code)
	}
	rec = e.do(http.MethodPost, "/admin/stations/example/logo",
		url.Values{}.Encode(), "application/x-www-form-urlencoded", cookie)
	if rec.Code != 303 || !strings.Contains(rec.Header().Get("Location"), "error=") {
		t.Fatalf("logo with no file => %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = e.do(http.MethodGet, "/s/example/body", "", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "/s/library/body") {
		t.Fatalf("station body fragments => %d", rec.Code)
	}
	rec = e.do(http.MethodGet, "/s/example/live", "", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `<div data-track="`) {
		t.Fatalf("live fragment => %d", rec.Code)
	}
	rec = e.do(http.MethodGet, "/s/example/history", "", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "No plays yet") {
		t.Fatalf("empty history fragment => %d", rec.Code)
	}
	rec = e.do(http.MethodGet, "/admin/genres/tracks?label=Rock", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "nothing under those labels") {
		t.Fatalf("empty explorer => %d", rec.Code)
	}
	rec = e.do(http.MethodPost, "/admin/jobs", "kind=refresh", "application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "refresh") {
		t.Fatalf("jobs fragment => %d", rec.Code)
	}
	// /admin/api/liq refuses without the source password.
	rec = e.do(http.MethodPost, "/admin/api/liq", "", "", cookie)
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "ICECAST_SOURCE_PASSWORD") {
		t.Fatalf("/admin/api/liq => %d %s", rec.Code, rec.Body.String())
	}
	// /admin/api/enrich has no missing artists.
	rec = e.do(http.MethodPost, "/admin/api/enrich", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"requested":0`) {
		t.Fatalf("/admin/api/enrich => %d %s", rec.Code, rec.Body.String())
	}
}

func TestMalformedFormsAreRejectedWithoutWriting(t *testing.T) {
	e := setupWeb(t, twoStations)
	cookie := e.login(t)
	stationsPath := filepath.Join(config.ConfigDir, "stations.json")
	before, err := os.ReadFile(stationsPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []struct {
		method string
		path   string
		body   string
		ct     string
		cookie *http.Cookie
	}{
		{http.MethodPost, "/admin/stations/example", "name=%zz", "application/x-www-form-urlencoded", cookie},
		{http.MethodPost, "/admin/stations/example", "broken", "multipart/form-data; boundary=b", cookie},
		{http.MethodPost, "/admin/new-station", "name=%zz", "application/x-www-form-urlencoded", cookie},
		{http.MethodPost, "/admin/jobs", "kind=%zz", "application/x-www-form-urlencoded", cookie},
		{http.MethodPost, "/admin/genres/add", "source=%zz", "application/x-www-form-urlencoded", cookie},
		{http.MethodPost, "/admin/stations/example/library", "action=%zz", "application/x-www-form-urlencoded", cookie},
		{http.MethodPost, "/admin/stations/example/logo", "action=%zz", "application/x-www-form-urlencoded", cookie},
	} {
		rec := e.do(target.method, target.path, target.body, target.ct, target.cookie)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s %s => %d %s", target.method, target.path, rec.Code, rec.Body.String())
		}
	}
	rec := e.do(http.MethodPost, "/admin/login", "password=%zz", "application/x-www-form-urlencoded")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed login => %d %s", rec.Code, rec.Body.String())
	}
	after, err := os.ReadFile(stationsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("malformed form changed stations.json:\nbefore=%s\nafter=%s", before, after)
	}
}

func TestStationLibraryTagFilters(t *testing.T) {
	e := setupWeb(t, twoStations)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "Bright", "A", "A", 2020, 200)
	seedTrack(t, conn, "t2", "Dark", "B", "B", 2020, 200)
	oldTagID := picker.TaggerModelID
	picker.TaggerModelID = func(string) (string, error) { return "fake", nil }
	t.Cleanup(func() { picker.TaggerModelID = oldTagID })
	storeConn, err := features.Connect("", true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer storeConn.Close()
	version := features.TagVersion("fake")
	if err := store.InsertTags(storeConn, []store.TagRow{
		{TrackID: "t1", Version: version, Values: [6]float32{0.9, 0.8, 0.7, 0.1, 0.2, -8}},
		{TrackID: "t2", Version: version, Values: [6]float32{0.1, 0.2, 0.3, 0.1, 0.2, -8}},
	}); err != nil {
		t.Fatal(err)
	}
	cookie := e.login(t)
	rec := e.do(http.MethodGet, "/admin/stations/example/library?valence_min=0.5", "", "", cookie)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "Bright") || strings.Contains(body, "Dark") {
		t.Fatalf("valence filter => %d %s", rec.Code, body)
	}
	if !strings.Contains(body, "0.90") || !strings.Contains(body, "2 of 2 tracks tagged") {
		t.Fatalf("tag column/coverage missing: %s", body)
	}
	rec = e.do(http.MethodGet, "/admin/stations/example/library", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Dark") || !strings.Contains(rec.Body.String(), "0.10") {
		t.Fatalf("unfiltered tags => %d %s", rec.Code, rec.Body.String())
	}
}

func TestStationRenameFailedSaveLeavesState(t *testing.T) {
	e := setupWeb(t, twoStations)
	_ = e.conn(t)
	cookie := e.login(t)
	rels := []string{
		"pools/example.m3u", "history/example.jsonl", "history/example.picks.jsonl",
		"queue/example.txt", "queue/example.label",
		"now/example.txt", "now/example.handoff", "now/example.offset",
	}
	for _, rel := range rels {
		path := filepath.Join(e.state, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Make writing into the config directory fail after rawStations succeeds.
	if os.Geteuid() == 0 {
		t.Skip("root can write into a read-only config directory")
	}
	if err := os.Chmod(e.cfg, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(e.cfg, 0o755) })
	rec := e.do(http.MethodPost, "/admin/stations/example",
		url.Values{"name": {"Example"}, "new_id": {"renamed"}, "stream_codec": {"mp3"}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("failed save => %d %s", rec.Code, rec.Body.String())
	}
	for _, st := range readStationsFile(t, e.cfg) {
		if pyStr(st["id"]) == "renamed" {
			t.Fatal("rename was saved despite write failure")
		}
	}
	for _, rel := range rels {
		if _, err := os.Stat(filepath.Join(e.state, rel)); err != nil {
			t.Fatalf("old state file %s moved after failed save: %v", rel, err)
		}
		newRel := strings.Replace(rel, "example", "renamed", 1)
		if _, err := os.Stat(filepath.Join(e.state, newRel)); !os.IsNotExist(err) {
			t.Fatalf("new state file %s exists after failed save: %v", newRel, err)
		}
	}
}

func TestKnownLabelsErrorsAbortStationSave(t *testing.T) {
	e := setupWeb(t, `{"stations":[{"id":"example","name":"Example","include_genres":["Rock"]}]}`)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "Title", "Artist", "Album", 2000, 200)
	if _, err := conn.Exec(`INSERT INTO track_genres (track_id, label, source) VALUES ('t1','Rock','tag')`); err != nil {
		t.Fatal(err)
	}
	cookie := e.login(t)
	path := filepath.Join(e.cfg, "stations.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec("DROP TABLE track_genres"); err != nil {
		t.Fatal(err)
	}
	rec := e.do(http.MethodPost, "/admin/stations/example",
		url.Values{"name": {"Example"}, "genres": {"Rock"}, "stream_codec": {"mp3"}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("save with broken labels => %d %s", rec.Code, rec.Body.String())
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("failed label lookup changed stations.json:\nbefore=%s\nafter=%s", before, after)
	}
	rec = e.do(http.MethodPost, "/admin/stations/example/library?action=clear_all",
		url.Values{"name": {"Example"}, "genres": {"Rock"}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("library action with broken labels => %d %s", rec.Code, rec.Body.String())
	}
}

func TestCorruptStationsConfigSurfacesErrorsWithoutOverwrite(t *testing.T) {
	e := setupWeb(t, twoStations)
	cookie := e.login(t)
	path := filepath.Join(e.cfg, "stations.json")
	corrupt := []byte(`{"stations": [`)
	if err := os.WriteFile(path, corrupt, 0o644); err != nil {
		t.Fatal(err)
	}
	before := append([]byte(nil), corrupt...)
	for _, target := range []struct {
		method string
		path   string
		body   string
		ct     string
	}{
		{http.MethodGet, "/admin/stations", "", ""},
		{http.MethodGet, "/admin/stations/example", "", ""},
		{http.MethodGet, "/admin/stations/example/library", "", ""},
		{http.MethodPost, "/admin/new-station", "name=New&new_id=new", "application/x-www-form-urlencoded"},
		{http.MethodPost, "/admin/stations/example", "name=Example&stream_codec=mp3", "application/x-www-form-urlencoded"},
		{http.MethodPost, "/admin/stations/example/delete", "", ""},
	} {
		rec := e.do(target.method, target.path, target.body, target.ct, cookie)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("%s %s with corrupt config => %d %s", target.method, target.path, rec.Code, rec.Body.String())
		}
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("corrupt stations.json was overwritten:\nbefore=%s\nafter=%s", before, after)
	}
	// A missing config file is also an error, not an empty rack to overwrite.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if rec := e.do(http.MethodGet, "/admin/stations", "", "", cookie); rec.Code != http.StatusInternalServerError {
		t.Fatalf("missing config list => %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.do(http.MethodPost, "/admin/new-station", "name=New&new_id=new",
		"application/x-www-form-urlencoded", cookie); rec.Code != http.StatusInternalServerError {
		t.Fatalf("missing config create => %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("missing stations.json was created: %v", err)
	}
}

func TestApplyStationScriptMessages(t *testing.T) {
	e := setupWeb(t, twoStations)
	t.Setenv("ICECAST_SOURCE_PASSWORD", "test-source-password")
	path := filepath.Join(e.cfg, "stations.json")
	valid, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if msg := applyStationScript(); msg != "could not reload stations" {
		t.Fatalf("reload failure message = %q", msg)
	}
	if err := os.WriteFile(path, valid, 0o644); err != nil {
		t.Fatal(err)
	}
	parentFile := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(parentFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPICA_LIQ", filepath.Join(parentFile, "spica.liq"))
	if msg := applyStationScript(); msg != "could not write spica.liq" {
		t.Fatalf("script write failure message = %q", msg)
	}
	t.Setenv("SPICA_LIQ", filepath.Join(t.TempDir(), "spica.liq"))
	oldClose := mixerClose
	mixerClose = func() error { panic("boom") }
	defer func() { mixerClose = oldClose }()
	if msg := applyStationScript(); msg != "mixer close failed" {
		t.Fatalf("mixer close failure message = %q", msg)
	}
}

func TestPoolPreviewSurfacesQueryErrors(t *testing.T) {
	e := setupWeb(t, `{"stations":[{"id":"example","name":"Example"}]}`)
	conn := e.conn(t)
	if _, err := conn.Exec("DROP TABLE track_genres"); err != nil {
		t.Fatal(err)
	}
	if _, err := poolPreview(&config.Station{ID: "example", Name: "Example"}); err == nil {
		t.Fatal("poolPreview hid a query error as an empty preview")
	}
}

func TestStatusCompatShareStationSnapshot(t *testing.T) {
	e := setupWeb(t, `{"stations":[{"id":"example","name":"Example","tagline":"Example radio"}]}`)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "One", "A", "Record", 2020, 200)
	seedTrack(t, conn, "t2", "Two", "B", "Record", 2020, 240)
	fired := time.Now().Add(-90 * time.Second)
	history := filepath.Join(e.state, "history", "example.jsonl")
	if err := os.MkdirAll(filepath.Dir(history), 0o755); err != nil {
		t.Fatal(err)
	}
	var lines bytes.Buffer
	for _, row := range []map[string]any{
		{"t": ledger.UTCStamp(float64(fired.Unix()) - 60), "id": "t1", "title": "One", "artist": "A", "source": "picker", "why": ""},
		{"t": ledger.UTCStamp(float64(fired.Unix())), "id": "t2", "title": "Two", "artist": "B", "source": "picker", "why": ""},
	} {
		data, _ := json.Marshal(row)
		lines.Write(data)
		lines.WriteByte('\n')
	}
	if err := os.WriteFile(history, lines.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	pool := filepath.Join(e.state, "pools", "example.m3u")
	if err := os.MkdirAll(filepath.Dir(pool), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pool, []byte("a\nb\nc\n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cookie := e.login(t)

	// No now file: timing falls back to the latest play in history.
	rec := e.do(http.MethodGet, "/admin/api/status", "", "", cookie)
	if rec.Code != 200 {
		t.Fatalf("/admin/api/status => %d %s", rec.Code, rec.Body.String())
	}
	var status map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	st := status["stations"].(map[string]any)["example"].(map[string]any)
	if st["artist"] != "B" || st["title"] != "Two" || intOrZero(st["duration"]) != 240 {
		t.Fatalf("status track=%v", st)
	}
	if intOrZero(st["pool"]) != 3 {
		t.Fatalf("status pool=%v", st["pool"])
	}
	started := ledger.ParseStamp(pyStr(st["started_at"]))
	if started == nil || math.Abs(*started-float64(fired.Unix())) > 2 {
		t.Fatalf("status started_at=%q", st["started_at"])
	}
	elapsed, _ := asFloat(st["elapsed"])
	if math.Abs(elapsed-90) > 3 {
		t.Fatalf("status elapsed=%v", st["elapsed"])
	}
	statusHistory := st["history"].([]any)
	if len(statusHistory) != 2 || statusHistory[0].(map[string]any)["title"] != "Two" {
		t.Fatalf("status history=%v", statusHistory)
	}

	rec = e.do(http.MethodGet, "/api/nowplaying/example", "", "")
	if rec.Code != 200 {
		t.Fatalf("/api/nowplaying => %d %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	np := body["now_playing"].(map[string]any)
	song := np["song"].(map[string]any)
	if song["artist"] != st["artist"] || song["title"] != st["title"] || intOrZero(np["duration"]) != 240 {
		t.Fatalf("compat now_playing diverged from status: np=%v status=%v", np, st)
	}
	if math.Abs(asFloatOrZero(np["elapsed"])-elapsed) > 1 {
		t.Fatalf("compat elapsed=%v status elapsed=%v", np["elapsed"], elapsed)
	}
	if intOrZero(np["played_at"]) != int(*started) {
		t.Fatalf("compat played_at=%v status started=%v", np["played_at"], *started)
	}
	hist := body["song_history"].([]any)
	if len(hist) != 2 {
		t.Fatalf("compat history=%v", hist)
	}
	first := hist[0].(map[string]any)
	if first["song"].(map[string]any)["title"] != "Two" ||
		intOrZero(first["played_at"]) != int(*started) {
		t.Fatalf("compat history first=%v", first)
	}
}

func asFloatOrZero(v any) float64 {
	f, _ := asFloat(v)
	return f
}

func subsonicWithLibrary(t *testing.T, goodKey string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := strings.TrimPrefix(r.URL.Path, "/rest/")
		w.Header().Set("Content-Type", "application/json")
		if method != "getOpenSubsonicExtensions" {
			if key := r.URL.Query().Get("apiKey"); key != "" && key != goodKey {
				_, _ = w.Write([]byte(`{"subsonic-response":{"status":"failed","error":{"code":44,"message":"invalid key"}}}`))
				return
			}
		}
		switch method {
		case "getOpenSubsonicExtensions":
			_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok","openSubsonicExtensions":[{"name":"apiKeyAuthentication","versions":[1]}]}}`))
		case "ping":
			_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok","type":"navidrome","version":"1.16.1","serverVersion":"0.65.0","openSubsonic":true}}`))
		case "getScanStatus":
			_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok","scanStatus":{"lastScan":"2026-12-16T10:00:00Z","count":1}}}`))
		case "getAlbumList2":
			_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok","albumList2":{"album":[{"id":"al1","name":"Record","artist":"Artist","albumArtist":"Artist","albumArtists":[{"id":"ar1","name":"Artist"}],"coverArt":"al1_1"}]}}}`))
		case "getAlbum":
			_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok","album":{"id":"al1","name":"Record","artist":"Artist","albumArtists":[{"id":"ar1","name":"Artist"}],"song":[{"id":"t1","title":"One","artist":"Artist","album":"Record","albumId":"al1","artistId":"ar1","albumArtists":[{"id":"ar1","name":"Artist"}],"track":1,"year":2020,"duration":200,"suffix":"flac","genre":"Rock"}]}}}`))
		default:
			_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok"}}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestFirstRunSetupAndOnboarding(t *testing.T) {
	e := setupWeb(t, twoStations)
	if err := settings.Update(func(f *settings.File) error {
		f.Admin = settings.Admin{}
		f.Subsonic = settings.Subsonic{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	rec := e.do(http.MethodGet, "/admin", "", "")
	if rec.Code != 303 || rec.Header().Get("Location") != "/admin/login" {
		t.Fatalf("unauth /admin => %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = e.do(http.MethodGet, "/admin/login", "", "")
	page := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(page, "Create admin account") ||
		!strings.Contains(page, `action="/admin/setup"`) ||
		!strings.Contains(page, `name="username"`) ||
		!strings.Contains(page, `name="setup_token"`) {
		t.Fatalf("setup form => %d %s", rec.Code, page)
	}
	tokenBytes, err := os.ReadFile(filepath.Join(e.state, "setup-token"))
	if err != nil {
		t.Fatalf("setup token file: %v", err)
	}
	setupToken := strings.TrimSpace(string(tokenBytes))
	if len(setupToken) != 48 {
		t.Fatalf("setup token=%q", setupToken)
	}
	rec = e.do(http.MethodPost, "/admin/setup",
		url.Values{"username": {"rafael"}, "password": {"secret12"}, "password_confirm": {"secret12"}}.Encode(),
		"application/x-www-form-urlencoded")
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), "setup token") {
		t.Fatalf("setup without token => %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(http.MethodPost, "/admin/setup",
		url.Values{"setup_token": {"wrong"}, "username": {"rafael"}, "password": {"secret12"}, "password_confirm": {"secret12"}}.Encode(),
		"application/x-www-form-urlencoded")
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), "setup token") {
		t.Fatalf("setup wrong token => %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(http.MethodPost, "/admin/setup",
		url.Values{"setup_token": {setupToken}, "username": {"rafael"}, "password": {"secret12"}, "password_confirm": {"other"}}.Encode(),
		"application/x-www-form-urlencoded")
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), "do not match") {
		t.Fatalf("mismatched setup => %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(http.MethodPost, "/admin/setup",
		url.Values{"setup_token": {setupToken}, "username": {"rafael"}, "password": {"secret12"}, "password_confirm": {"secret12"}}.Encode(),
		"application/x-www-form-urlencoded")
	if rec.Code != 303 || rec.Header().Get("Location") != "/admin/settings?setup=1" {
		t.Fatalf("setup => %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(e.state, "setup-token")); !os.IsNotExist(err) {
		t.Fatalf("setup token survived setup: %v", err)
	}
	cookie := &http.Cookie{Name: "radio_admin", Value: ""}
	for _, c := range rec.Result().Cookies() {
		if c.Name == "radio_admin" {
			cookie.Value = c.Value
			if c.MaxAge != 30*24*3600 || !c.HttpOnly {
				t.Fatalf("session cookie MaxAge=%d HttpOnly=%v", c.MaxAge, c.HttpOnly)
			}
		}
	}
	if cookie.Value == "" {
		t.Fatal("setup issued no cookie")
	}
	rec = e.do(http.MethodGet, "/admin/settings?setup=1", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Subsonic server connection") ||
		!strings.Contains(rec.Body.String(), "Not connected yet") ||
		!strings.Contains(rec.Body.String(), "Admin account created") {
		t.Fatalf("settings after setup => %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(http.MethodGet, "/admin", "", "", cookie)
	if rec.Code != 303 || rec.Header().Get("Location") != "/admin/settings" {
		t.Fatalf("/admin before connection => %d %q", rec.Code, rec.Header().Get("Location"))
	}

	srv := subsonicWithLibrary(t, "nds_new")
	rec = e.do(http.MethodPost, "/admin/settings/subsonic",
		url.Values{
			"url": {srv.URL}, "auth": {"api_key"}, "api_key": {"nds_new"}, "action": {"save"},
		}.Encode(), "application/x-www-form-urlencoded", cookie)
	if rec.Code != 303 || rec.Header().Get("Location") != "/admin/settings?connected=1" {
		t.Fatalf("save connection => %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	rec = e.do(http.MethodGet, "/admin/settings?connected=1", "", "", cookie)
	page = rec.Body.String()
	for _, want := range []string{
		"Subsonic server connected", "analyzing your library in the background",
		"better station definitions and picker behavior", `href="/admin/jobs"`, `href="/admin/stations"`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("connected page missing %q: %s", want, page)
		}
	}
	if strings.Contains(page, "nds_new") {
		t.Fatal("settings page leaked the API key")
	}
	nav, err := settings.SubsonicSettings()
	if err != nil || nav.URL != srv.URL || nav.Auth != settings.AuthAPIKey || nav.APIKey != "nds_new" {
		t.Fatalf("saved server = %#v err=%v", nav, err)
	}
	conn := e.conn(t)
	var uri string
	if err := conn.QueryRow("SELECT uri FROM tracks WHERE id='t1'").Scan(&uri); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(uri)
	if err != nil || u.Query().Get("apiKey") != "nds_new" || u.Query().Has("u") {
		t.Fatalf("track uri = %q err=%v", uri, err)
	}
	kinds := map[string]bool{}
	rows, err := conn.Query("SELECT kind FROM jobs")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var kind string
		if err := rows.Scan(&kind); err != nil {
			t.Fatal(err)
		}
		kinds[kind] = true
	}
	rows.Close()
	for _, kind := range []string{"years", "musicbrainz", "popularity", "analysis"} {
		if !kinds[kind] {
			t.Fatalf("initial %s job not queued: %v", kind, kinds)
		}
	}
}

func TestSettingsAPIAndAccountChange(t *testing.T) {
	e := setupWeb(t, twoStations)
	cookie := e.login(t)
	srv := subsonicWithLibrary(t, "nds_api")

	rec := e.do(http.MethodGet, "/admin/api/settings/subsonic", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"configured":true`) ||
		strings.Contains(rec.Body.String(), `"Password":"p"`) ||
		strings.Contains(rec.Body.String(), `"p"`) {
		t.Fatalf("GET settings => %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(http.MethodPost, "/admin/api/settings/subsonic/test", `{"url":"`+srv.URL+`","auth":"api_key","api_key":"nds_api"}`,
		"application/json", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"server_version":"0.65.0"`) {
		t.Fatalf("test API => %d %s", rec.Code, rec.Body.String())
	}
	if nav, _ := settings.SubsonicSettings(); nav.Auth != settings.AuthPassword {
		t.Fatalf("test changed saved settings: %#v", nav)
	}
	rec = e.do(http.MethodPut, "/admin/api/settings/subsonic",
		`{"url":"`+srv.URL+`","auth":"api_key","api_key":"nds_api"}`, "application/json", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"tracks":1`) {
		t.Fatalf("PUT settings => %d %s", rec.Code, rec.Body.String())
	}
	if nav, _ := settings.SubsonicSettings(); nav.Auth != settings.AuthAPIKey || nav.Username != "" || nav.Password != "" {
		t.Fatalf("password credentials survived API-key switch: %#v", nav)
	}
	rec = e.do(http.MethodGet, "/admin/api/settings/subsonic", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"api_key_set":true`) ||
		strings.Contains(rec.Body.String(), "nds_api") {
		t.Fatalf("GET saved settings => %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(http.MethodPut, "/admin/api/settings/subsonic",
		`{"url":"`+srv.URL+`","auth":"api_key","api_key":"nds_bad"}`, "application/json", cookie)
	if rec.Code != 422 {
		t.Fatalf("bad key PUT => %d %s", rec.Code, rec.Body.String())
	}
	if nav, _ := settings.SubsonicSettings(); nav.APIKey != "nds_api" {
		t.Fatalf("bad key changed saved key: %#v", nav)
	}

	// Test UI does not save and reports the server version.
	rec = e.do(http.MethodPost, "/admin/settings/subsonic",
		url.Values{"url": {srv.URL}, "auth": {"api_key"}, "api_key": {"nds_api"}, "action": {"test"}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Connected to Navidrome 0.65.0") {
		t.Fatalf("UI test => %d %s", rec.Code, rec.Body.String())
	}

	// Admin credential change through the API invalidates the old login and
	// issues a fresh cookie.
	rec = e.do(http.MethodPut, "/admin/api/settings/admin",
		`{"current_password":"let-me-in","username":"rafael","new_password":"newpass12"}`,
		"application/json", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"username":"rafael"`) {
		t.Fatalf("change admin => %d %s", rec.Code, rec.Body.String())
	}
	var newCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "radio_admin" {
			newCookie = &http.Cookie{Name: c.Name, Value: c.Value}
		}
	}
	if newCookie == nil {
		t.Fatal("admin change issued no cookie")
	}
	rec = e.do(http.MethodGet, "/admin/settings", "", "", cookie)
	if rec.Code != 303 {
		t.Fatalf("old session survived password change: %d", rec.Code)
	}
	rec = e.do(http.MethodGet, "/admin/settings", "", "", newCookie)
	if rec.Code != 200 {
		t.Fatalf("new session rejected: %d", rec.Code)
	}
	rec = e.do(http.MethodPost, "/admin/login",
		url.Values{"username": {"rafael"}, "password": {"newpass12"}}.Encode(),
		"application/x-www-form-urlencoded")
	if rec.Code != 303 {
		t.Fatalf("login with new password => %d %s", rec.Code, rec.Body.String())
	}
}

func TestListenBrainzTokenSettings(t *testing.T) {
	e := setupWeb(t, twoStations)
	cookie := e.login(t)
	conn := e.conn(t)
	seedTrack(t, conn, "t1", "Song", "Band", "Album", 2020, 180)
	if err := store.ReplacePopularity(conn, []store.PopularityEntry{{
		TrackID: "t1", Playcount: 10, Users: 1, Source: "listenbrainz", FetchedAt: 1,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := store.ReplaceArtistPopularity(conn, []store.ArtistPopularityEntry{{
		Artist: "Band", Denominator: store.ArtistDenominatorTotal,
		Playcount: 1000, Source: "listenbrainz", FetchedAt: 1,
	}}); err != nil {
		t.Fatal(err)
	}
	rec := e.do(http.MethodGet, "/admin/settings", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "ListenBrainz") ||
		!strings.Contains(rec.Body.String(), "No token") {
		t.Fatalf("settings page => %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(http.MethodGet, "/admin/stations/example", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "How this is measured:") ||
		!strings.Contains(rec.Body.String(), "artist&#39;s total listens") {
		t.Fatalf("station popularity measure (total) => %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(http.MethodPost, "/admin/settings/listenbrainz",
		url.Values{"token": {"bad token"}, "action": {"save"}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "no spaces") {
		t.Fatalf("bad token => %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(http.MethodPost, "/admin/settings/listenbrainz",
		url.Values{"token": {"lb-secret"}, "action": {"save"}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 303 || rec.Header().Get("Location") != "/admin/settings?saved=listenbrainz" {
		t.Fatalf("save token => %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if token, err := settings.ListenBrainzToken(); err != nil || token != "lb-secret" {
		t.Fatalf("saved token = %q, %v", token, err)
	}
	if entries, err := store.ArtistPopularity(conn, store.ArtistDenominatorTotal); err != nil || len(entries) != 0 {
		t.Fatalf("totals were not invalidated: %v, %v", entries, err)
	}
	if pending, err := store.PendingJob(conn, "popularity"); err != nil || pending == nil {
		t.Fatalf("popularity job not queued: %v, %v", pending, err)
	}
	rec = e.do(http.MethodGet, "/admin/settings?saved=listenbrainz", "", "", cookie)
	page := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(page, "Token saved") ||
		!strings.Contains(page, "saved — leave blank to keep") || strings.Contains(page, "lb-secret") {
		t.Fatalf("settings page after token => %d %s", rec.Code, page)
	}
	rec = e.do(http.MethodGet, "/admin/stations/example", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "How this is measured:") ||
		!strings.Contains(rec.Body.String(), "artist&#39;s top recording") {
		t.Fatalf("station popularity measure (peak) => %d %s", rec.Code, rec.Body.String())
	}
	// A blank token keeps the saved value; remove clears it.
	rec = e.do(http.MethodPost, "/admin/settings/listenbrainz",
		url.Values{"token": {""}, "action": {"save"}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 303 {
		t.Fatalf("blank token => %d %s", rec.Code, rec.Body.String())
	}
	if token, _ := settings.ListenBrainzToken(); token != "lb-secret" {
		t.Fatalf("blank token changed saved value: %q", token)
	}
	if err := store.ReplaceArtistPopularity(conn, []store.ArtistPopularityEntry{{
		Artist: "Band", Denominator: store.ArtistDenominatorPeak,
		Playcount: 500, Source: "listenbrainz", FetchedAt: 2,
	}}); err != nil {
		t.Fatal(err)
	}
	rec = e.do(http.MethodPost, "/admin/settings/listenbrainz",
		url.Values{"action": {"clear"}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 303 || rec.Header().Get("Location") != "/admin/settings?saved=listenbrainz_removed" {
		t.Fatalf("clear token => %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if token, _ := settings.ListenBrainzToken(); token != "" {
		t.Fatalf("cleared token = %q", token)
	}
	if entries, err := store.ArtistPopularity(conn, store.ArtistDenominatorPeak); err != nil || len(entries) != 0 {
		t.Fatalf("peak rows survived token removal: %v, %v", entries, err)
	}
	if requested, err := store.Meta(conn, store.PopularityRefreshMeta, ""); err != nil || requested != "1" {
		t.Fatalf("refresh request after clear = %q, %v", requested, err)
	}
	rec = e.do(http.MethodGet, "/admin/settings?saved=listenbrainz_removed", "", "", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "ListenBrainz token removed") {
		t.Fatalf("settings page after remove => %d %s", rec.Code, rec.Body.String())
	}
}

func TestSettingsSwapPasswordToAPIKeyFromForm(t *testing.T) {
	e := setupWeb(t, twoStations)
	cookie := e.login(t)
	srv := subsonicWithLibrary(t, "nds_swap")
	if err := settings.SetSubsonic(settings.Subsonic{
		URL: srv.URL, Auth: settings.AuthPassword, Username: "olduser", Password: "old-pw-secret",
	}); err != nil {
		t.Fatal(err)
	}
	// The browser still submits the hidden password-mode fields when the
	// operator switches the select to API key.
	rec := e.do(http.MethodPost, "/admin/settings/subsonic",
		url.Values{
			"url": {srv.URL}, "auth": {"api_key"}, "api_key": {"nds_swap"},
			"username": {"olduser"}, "password": {"old-pw-secret"}, "action": {"save"},
		}.Encode(), "application/x-www-form-urlencoded", cookie)
	if rec.Code != 303 || rec.Header().Get("Location") != "/admin/settings?connected=1" {
		t.Fatalf("swap form save => %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	nav, err := settings.SubsonicSettings()
	if err != nil {
		t.Fatal(err)
	}
	if nav.Auth != settings.AuthAPIKey || nav.APIKey != "nds_swap" || nav.Username != "" || nav.Password != "" {
		t.Fatalf("swapped settings = %#v", nav)
	}
	raw, err := os.ReadFile(settings.Path())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "old-pw-secret") || strings.Contains(string(raw), "olduser") {
		t.Fatalf("old password-mode credentials stayed in settings: %s", raw)
	}
	conn := e.conn(t)
	var uri string
	if err := conn.QueryRow("SELECT uri FROM tracks WHERE id='t1'").Scan(&uri); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(uri, "apiKey=nds_swap") || strings.Contains(uri, "u=") || strings.Contains(uri, "t=") {
		t.Fatalf("track URI after swap = %q", uri)
	}
}

func TestCorruptSettingsDoNotLookLikeFreshInstall(t *testing.T) {
	e := setupWeb(t, twoStations)
	if err := os.WriteFile(settings.Path(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings.ResetCache()
	rec := e.do(http.MethodGet, "/admin/login", "", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("corrupt settings login => %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `action="/admin/setup"`) {
		t.Fatal("corrupt settings rendered the first-run setup form")
	}
}

func TestFailedRebuildRestoresPreviousConnection(t *testing.T) {
	e := setupWeb(t, twoStations)
	cookie := e.login(t)
	previous, _ := settings.SubsonicSettings()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := strings.TrimPrefix(r.URL.Path, "/rest/")
		w.Header().Set("Content-Type", "application/json")
		switch method {
		case "getOpenSubsonicExtensions":
			_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok","openSubsonicExtensions":[{"name":"apiKeyAuthentication","versions":[1]}]}}`))
		case "ping":
			_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok","type":"navidrome","serverVersion":"0.65.0","openSubsonic":true}}`))
		case "getScanStatus":
			_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok","scanStatus":{}}}`))
		default:
			_, _ = w.Write([]byte(`{"subsonic-response":{"status":"failed","error":{"code":0,"message":"boom"}}}`))
		}
	}))
	defer srv.Close()
	rec := e.do(http.MethodPost, "/admin/settings/subsonic",
		url.Values{"url": {srv.URL}, "auth": {"api_key"}, "api_key": {"nds_fail"}, "action": {"save"}}.Encode(),
		"application/x-www-form-urlencoded", cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "connection was not saved") {
		t.Fatalf("failed rebuild response => %d %s", rec.Code, rec.Body.String())
	}
	after, err := settings.SubsonicSettings()
	if err != nil {
		t.Fatal(err)
	}
	if after != previous {
		t.Fatalf("previous connection not restored: %#v != %#v", after, previous)
	}
}
