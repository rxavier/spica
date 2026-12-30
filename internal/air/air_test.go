package air

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/presence"
	"github.com/rxavier/spica/internal/queue"
)

func setupStation(t *testing.T) *config.Station {
	t.Helper()
	dir := t.TempDir()
	old := config.StateDir
	config.StateDir = dir
	LastClear()
	presence.Reset()
	t.Cleanup(func() {
		LastClear()
		presence.Reset()
		config.StateDir = old
	})
	return &config.Station{ID: "example", Name: "Example", StreamSet: []string{"mp3"}}
}

func makePick(id string) Pick {
	return Pick{
		Track: &model.Track{
			ID: id, URI: "http://subsonic/" + id, Title: "Title", Artist: "Artist",
			Album: "Album", AlbumID: "al1", TrackNo: 1, Year: 2000, Genre: "Rock", Duration: 200,
		},
		Reason: "the ranker",
		Detail: map[string]any{"strategy": "topk", "coverage": 0.8},
	}
}

func readPicks(t *testing.T, st *config.Station) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(st.PicksFile())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	out := make([]map[string]any, 0)
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		out = append(out, entry)
	}
	return out
}

func TestBackgroundPickWaitsForFreeSlot(t *testing.T) {
	st := setupStation(t)
	if _, err := queue.Push(st, "http://subsonic/existing", "Existing"); err != nil {
		t.Fatal(err)
	}
	aired := AirPick(st, makePick("t1"), false, func(string) {})
	if aired.OK {
		t.Fatalf("expected refusal")
	}
	if !strings.Contains(aired.Why, "already waiting") {
		t.Fatalf("why=%q", aired.Why)
	}
	if len(readPicks(t, st)) != 0 {
		t.Fatalf("dropped pick must not be logged")
	}
	if len(LastGet(st.ID)) != 0 {
		t.Fatalf("last summary should be untouched: %v", LastGet(st.ID))
	}
}

func TestForcedPickDisplacesAndRewinds(t *testing.T) {
	st := setupStation(t)
	if err := os.MkdirAll(filepath.Dir(st.PoolFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	oldURI := "http://subsonic/rest/stream?id=displaced-id"
	otherURI := "http://subsonic/rest/stream?id=other"
	pool := oldURI + "\n" + otherURI + "\n"
	if err := os.WriteFile(st.PoolFile(), []byte(pool), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := queue.Push(st, oldURI, "Old"); err != nil {
		t.Fatal(err)
	}
	aired := AirPick(st, makePick("t1"), true, func(string) {})
	if !aired.OK {
		t.Fatalf("expected ok, why=%q", aired.Why)
	}
	if aired.Displaced != "displaced-id" {
		t.Fatalf("displaced=%q", aired.Displaced)
	}
	// The displaced track is back at the head of the pool.
	poolData, _ := os.ReadFile(st.PoolFile())
	if !strings.HasPrefix(string(poolData), oldURI+"\n") {
		t.Fatalf("pool=%q", poolData)
	}
	picks := readPicks(t, st)
	if len(picks) != 1 {
		t.Fatalf("picks=%v", picks)
	}
	if picks[0]["id"] != "t1" || picks[0]["reason"] != "the ranker" || picks[0]["strategy"] != "topk" {
		t.Fatalf("pick entry=%v", picks[0])
	}
	last := LastGet(st.ID)
	queued, _ := last["queued"].(string)
	if !strings.HasPrefix(queued, "Title") {
		t.Fatalf("last=%v", last)
	}
	if last["why"] != "the ranker" {
		t.Fatalf("last=%v", last)
	}
	if _, ok := last["pushed"].(float64); !ok {
		t.Fatalf("last missing pushed float: %v", last)
	}
	if _, ok := last["listeners"].(int); !ok {
		t.Fatalf("last missing listeners int: %v", last)
	}
	if _, ok := last["at"].(string); !ok {
		t.Fatalf("last missing at string: %v", last)
	}
}

func TestAirRotationQueuesWithoutPickLedger(t *testing.T) {
	st := setupStation(t)
	if err := os.MkdirAll(filepath.Dir(st.PoolFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	track := &model.Track{
		ID: "t1", URI: "http://subsonic/t1", Title: "Title", Artist: "Artist",
		Album: "Album", AlbumID: "al1", Duration: 200,
	}
	aired := AirRotation(st, track, func(string) {})
	if !aired.OK {
		t.Fatalf("air rotation failed: %s", aired.Why)
	}
	body, err := os.ReadFile(st.QueueFile())
	if err != nil || !strings.Contains(string(body), "http://subsonic/t1") {
		t.Fatalf("queue=%q err=%v", body, err)
	}
	if picks := readPicks(t, st); len(picks) != 0 {
		t.Fatalf("rotation wrote a pick ledger entry: %v", picks)
	}
	last := LastGet(st.ID)
	if last["why"] != "Rotation" {
		t.Fatalf("last=%v", last)
	}
	second := AirRotation(st, track, func(string) {})
	if second.OK {
		t.Fatal("second rotation push should be refused")
	}
}

func TestBackgroundPickPushesAndLogs(t *testing.T) {
	st := setupStation(t)
	aired := AirPick(st, makePick("t1"), false, func(string) {})
	if !aired.OK {
		t.Fatalf("why=%q", aired.Why)
	}
	body, err := os.ReadFile(st.QueueFile())
	wantQueue := "annotate:liq_track_id=\"t1\",liq_disable_autocue=\"1\":http://subsonic/t1\n"
	if err != nil || string(body) != wantQueue {
		t.Fatalf("queue=%q err=%v", body, err)
	}
	if len(readPicks(t, st)) != 1 {
		t.Fatalf("pick not logged")
	}
	// Second background pick is refused.
	second := AirPick(st, makePick("t2"), false, func(string) {})
	if second.OK {
		t.Fatalf("second push should be refused")
	}
}
