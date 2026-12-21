package features

import (
	"database/sql"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/navidrome"
	"github.com/rxavier/spica/internal/store"
)

func setupStore(t *testing.T) (*sql.DB, string) {
	t.Helper()
	dir := t.TempDir()
	conn, err := Connect(filepath.Join(dir, "analysis.db"), true, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := RegisterDimensions(conn, []string{"low.0", "low.1", "low.2", "low.3"}, []string{"vec.0", "vec.1", "vec.2"}); err != nil {
		t.Fatal(err)
	}
	return conn, dir
}

func TestFeatureRoundTripAndWidthValidation(t *testing.T) {
	conn, _ := setupStore(t)
	f := Feature{
		TrackID: "a", Lowlevel: []float32{0.5, 1.5, 2.5, 3.5},
		Vectors: []float32{1.5, 2.5, 3.5}, Year: 1998, MD5: "abc", ReplayGain: ptr(-6.5),
	}
	if err := Save(conn, f); err != nil {
		t.Fatal(err)
	}
	got, err := Get(conn, "a")
	if err != nil || got == nil {
		t.Fatalf("get: %v %v", got, err)
	}
	if got.Year != 1998 || got.MD5 != "abc" || got.ReplayGain == nil || *got.ReplayGain != -6.5 {
		t.Fatalf("bad metadata: %+v", got)
	}
	if got.Lowlevel[2] != 2.5 || got.Vectors[1] != 2.5 {
		t.Fatalf("bad vectors")
	}
	bad := f
	bad.Lowlevel = []float32{1, 2, 3}
	if err := Save(conn, bad); err == nil {
		t.Fatal("expected width error")
	}
	if err := RegisterDimensions(conn, []string{"x", "x", "y", "z"}, nil); err == nil {
		t.Fatal("expected duplicate dimension error")
	}
	if err := RegisterDimensions(conn, []string{"other", "b", "c", "d"}, nil); err == nil {
		t.Fatal("expected changed dimensions error")
	}
	if got, _ := FindMD5(conn, "abc", ""); got == nil || got.TrackID != "a" {
		t.Fatal("md5 lookup failed")
	}
	if got, _ := FindMD5(conn, "abc", "other"); got != nil {
		t.Fatal("md5 lookup not version-scoped")
	}
}

func TestEmbeddingsRoundTripWidthAndTodo(t *testing.T) {
	conn, _ := setupStore(t)
	for i, id := range []string{"a", "c"} {
		if err := Save(conn, Feature{TrackID: id, Lowlevel: []float32{1, 2, 3, 4},
			Vectors: []float32{1, 2, 3}, Year: 1998 + i}); err != nil {
			t.Fatal(err)
		}
	}
	if err := SaveEmbedding(conn, "a", []float32{1, 2, 3}, "model-1", 1998); err != nil {
		t.Fatal(err)
	}
	if err := SaveEmbedding(conn, "c", []float32{4, 5, 6}, "model-1", 1999); err != nil {
		t.Fatal(err)
	}
	emb, err := EmbeddingsFor(conn, "model-1")
	if err != nil || len(emb.IDs) != 2 || emb.Width != 3 {
		t.Fatalf("embeddings: %+v %v", emb, err)
	}
	if emb.Vector("c")[1] != 5 {
		t.Fatalf("bad vector %v", emb.Vector("c"))
	}
	// floats round through float16 exactly for small integers
	if math.Abs(float64(emb.Vector("a")[2]-3)) > 1e-6 {
		t.Fatal("bad float16 value")
	}
	todo, err := EmbeddingTodo(conn, "model-1", "")
	if err != nil || len(todo) != 0 {
		t.Fatalf("todo should be empty: %v %v", todo, err)
	}
	if err := SaveEmbedding(conn, "c", []float32{4, 5, 6}, "model-1", 2000); err != nil {
		t.Fatal(err)
	}
	todo, _ = EmbeddingTodo(conn, "model-1", "")
	if len(todo) != 1 || todo[0].TrackID != "c" {
		t.Fatalf("changed year should need embedding: %v", todo)
	}
	if n, _ := CountEmbeddingTodo(conn, "model-2", ""); n != 2 {
		t.Fatalf("new model todo %d", n)
	}
}

func TestTodoCoverageAndPrune(t *testing.T) {
	conn, dir := setupStore(t)
	idx, err := navidrome.Connect(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if err := store.ReplaceTracks(idx, []model.Track{
		{ID: "a", URI: "http://n/a", Year: 2000, FetchedAt: 1},
		{ID: "b", URI: "", Year: 2000, FetchedAt: 2},
		{ID: "c", URI: "http://n/c", Year: 1990, FetchedAt: 3},
	}); err != nil {
		t.Fatal(err)
	}
	if err := Save(conn, Feature{TrackID: "a", Lowlevel: []float32{1, 2, 3, 4}, Vectors: []float32{1, 2, 3}}); err != nil {
		t.Fatal(err)
	}
	if err := Save(conn, Feature{TrackID: "b", Lowlevel: []float32{1, 2, 3, 4}, Vectors: []float32{1, 2, 3}}); err != nil {
		t.Fatal(err)
	}
	rows, err := Todo(idx, conn, -1, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ID != "c" {
		t.Fatalf("todo expected c, got %v", rows)
	}
	if empty, _ := Todo(idx, conn, 0, "", nil); len(empty) != 0 {
		t.Fatal("limit 0 must return empty slice")
	}
	if err := SaveSkip(conn, "c", "silent", ""); err != nil {
		t.Fatal(err)
	}
	if rows, _ := Todo(idx, conn, -1, "", nil); len(rows) != 0 {
		t.Fatal("skipped audio must not be in todo")
	}
	cov, err := Coverage(idx, conn)
	if err != nil {
		t.Fatal(err)
	}
	if cov["total"].(int) != 2 || cov["known"].(int) != 1 {
		t.Fatalf("coverage %v", cov)
	}
}

func TestDecodeF16PropagatesErrors(t *testing.T) {
	if _, err := DecodeF16([]byte{1}); err == nil {
		t.Fatal("odd-length float16 blob should error")
	}
}

func TestEnsureTagsErrorsOnShortScorerBatch(t *testing.T) {
	conn, _ := setupStore(t)
	if err := Save(conn, Feature{
		TrackID:  "a",
		Lowlevel: []float32{1, 2, 3, 4},
		Vectors:  []float32{1, 2, 3},
	}); err != nil {
		t.Fatal(err)
	}
	oldSelect := SelectRows
	SelectRows = func(lowlevel []float32, dims []string, vectors []float32, vectorDims []string) ([]float32, error) {
		return lowlevel, nil
	}
	defer func() { SelectRows = oldSelect }()
	if _, err := EnsureTags(conn, "v1", 0, nil,
		func(selected [][]float32) ([][9]float32, error) {
			return [][9]float32{}, nil
		}); err == nil {
		t.Fatal("short scorer result must error")
	}
	if pending, err := PendingTags(conn, "v1"); err != nil || pending != 1 {
		t.Fatalf("short result should not tag rows: pending=%d err=%v", pending, err)
	}
	if n, err := EnsureTags(conn, "v1", 0, nil,
		func(selected [][]float32) ([][9]float32, error) {
			out := make([][9]float32, len(selected))
			for i := range out {
				out[i] = [9]float32{1, 2, 3, 4, 5, 6, 7, 8, 9}
			}
			return out, nil
		}); err != nil || n != 1 {
		t.Fatalf("EnsureTags = %d, %v", n, err)
	}
}

func TestLegacyAnalysisSchemaIsMigrated(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "analysis.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec(`CREATE TABLE track_features (
		track_id TEXT PRIMARY KEY, audio_md5 TEXT NOT NULL DEFAULT '',
		extractor TEXT NOT NULL DEFAULT '', version TEXT NOT NULL,
		lowlevel BLOB NOT NULL, replay_gain REAL,
		year INTEGER NOT NULL DEFAULT 0, analyzed_at INTEGER NOT NULL DEFAULT 0);
		INSERT INTO track_features (track_id, version, lowlevel)
		VALUES ('old', 'ab-music-1.0/lowlevel/1', x'00000000');`)
	raw.Close()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := Connect(path, false, false)
	if err != nil || conn == nil {
		t.Fatalf("connect legacy: %v %v", conn, err)
	}
	defer conn.Close()
	// Migration added the vectors column and old empty-vector rows are skipped by
	// tag/embedding work lists instead of failing with SQL logic errors.
	if _, err := conn.Exec(`INSERT INTO feature_dims (kind, name, ordinal) VALUES ('low','l',0), ('vectors','v',0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := PendingTags(conn, "v1"); err != nil {
		t.Fatalf("pending tags on legacy store: %v", err)
	}
	if n, err := CountEmbeddingTodo(conn, "model", ""); err != nil || n != 0 {
		t.Fatalf("legacy rows are not current-version embeddings: n=%d err=%v", n, err)
	}
}

func TestCurrentTagsSharedCacheInvalidatesOnModelAndStoreStamp(t *testing.T) {
	dir := t.TempDir()
	oldState := config.StateDir
	config.StateDir = dir
	t.Cleanup(func() { config.StateDir = oldState })
	conn, err := Connect(StorePath(), true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := SaveTags(conn, "t1", [9]float32{1, 2, 3, 4, 5, 6, 7, 8, 9}, TagVersion("model-a")); err != nil {
		t.Fatal(err)
	}
	got := CurrentTags("model-a")
	if len(got) != 1 || len(got["t1"]) != 9 || got["t1"][0] != 1 || got["t1"][8] != 9 {
		t.Fatalf("model-a tags = %v", got)
	}
	if other := CurrentTags("model-b"); len(other) != 0 {
		t.Fatalf("model-b tags should be empty, got %v", other)
	}
	// A store change invalidates the shared cache without waiting for the TTL.
	if err := SaveTags(conn, "t2", [9]float32{2, 2, 2, 2, 2, 2, 2, 2, 2}, TagVersion("model-a")); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(StorePath(), future, future); err != nil {
		t.Fatal(err)
	}
	got = CurrentTags("model-a")
	if len(got) != 2 || got["t2"][0] != 2 {
		t.Fatalf("model-a tags after store change = %v", got)
	}
	// Changing the tagger model invalidates independently of the store stamp.
	if err := SaveTags(conn, "t3", [9]float32{3, 3, 3, 3, 3, 3, 3, 3, 3}, TagVersion("model-b")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(StorePath(), future.Add(time.Second), future.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	other := CurrentTags("model-b")
	if len(other) != 1 || other["t3"][0] != 3 {
		t.Fatalf("model-b tags = %v", other)
	}

	missingDir := t.TempDir()
	config.StateDir = missingDir
	if got := CurrentTags("model-a"); got != nil {
		t.Fatalf("missing store tags = %v, want nil", got)
	}
}

func ptr(v float64) *float64 { return &v }

var _ = config.Analysis

func TestLoudnessTodoCoverageMD5AndSkips(t *testing.T) {
	conn, dir := setupStore(t)
	idx, err := navidrome.Connect(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if err := store.ReplaceTracks(idx, []model.Track{
		{ID: "a", URI: "http://n/a", Year: 2000, FetchedAt: 1},
		{ID: "b", URI: "http://n/b", Year: 2000, FetchedAt: 2},
		{ID: "c", URI: "http://n/c", Year: 2000, FetchedAt: 3},
		{ID: "d", URI: "http://n/d", Year: 2000, FetchedAt: 4},
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b", "c", "d"} {
		if err := Save(conn, Feature{TrackID: id, MD5: "md5-" + id,
			Lowlevel: []float32{1, 2, 3, 4}, Vectors: []float32{1, 2, 3}}); err != nil {
			t.Fatal(err)
		}
	}
	version := "loud-v1"
	rows := []struct {
		id, md5 string
	}{
		{"a", "md5-a"},   // current and matching audio
		{"b", "old-md5"}, // audio was replaced
		{"c", "md5-c"},   // current but skipped on failure
	}
	for _, row := range rows {
		if err := store.InsertLoudness(conn, store.LoudnessRow{
			TrackID: row.id, AudioMD5: row.md5, Version: version, Momentary: []byte{1, 2},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := SaveSkip(conn, "c", "unreadable", version); err != nil {
		t.Fatal(err)
	}
	todo, err := LoudnessTodo(idx, conn, -1, version)
	if err != nil {
		t.Fatal(err)
	}
	if len(todo) != 2 || todo[0].ID != "d" && todo[0].ID != "b" {
		// PlayableRows is newest first: d before b.
		t.Fatalf("todo = %v", todo)
	}
	ids := map[string]bool{}
	for _, row := range todo {
		ids[row.ID] = true
	}
	if ids["a"] || ids["c"] || !ids["b"] || !ids["d"] {
		t.Fatalf("todo ids = %v", ids)
	}
	// A skip belongs to the scan version; a new version retries the track.
	// Bump b's stored version so only d and c (retried) remain absent.
	if err := store.InsertLoudness(conn, store.LoudnessRow{
		TrackID: "b", AudioMD5: "md5-b", Version: version, Momentary: []byte{1, 2},
	}); err != nil {
		t.Fatal(err)
	}
	todo, err = LoudnessTodo(idx, conn, -1, version)
	if err != nil || len(todo) != 1 || todo[0].ID != "d" {
		t.Fatalf("todo after md5 update = %v, %v", todo, err)
	}
	todo, err = LoudnessTodo(idx, conn, -1, "loud-v2")
	if err != nil || len(todo) != 4 {
		t.Fatalf("todo for new version = %v, %v", todo, err)
	}
}
