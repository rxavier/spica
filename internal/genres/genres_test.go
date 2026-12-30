package genres

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/db"
	"github.com/rxavier/spica/internal/store"
)

func withStateDir(t *testing.T) string {
	t.Helper()
	old := config.StateDir
	dir := t.TempDir()
	config.StateDir = dir
	ResetCache()
	t.Cleanup(func() {
		config.StateDir = old
		ResetCache()
	})
	return dir
}

func newIndexDB(t *testing.T) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "index.db")
	conn, err := db.OpenDB(path, false, 5)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := store.EnsureIndexSchema(conn, path); err != nil {
		conn.Close()
		t.Fatalf("ensure schema: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func TestFold(t *testing.T) {
	cases := map[string]string{
		"Post-Rock":   "post rock",
		"post  rock":  "post rock",
		"  Post Rock": "post rock",
		"R&B":         "r and b",
		"Drum & Bass": "drum and bass",
		"Future+Pop":  "future and pop",
		"foo__bar":    "foo  bar", // underscores become spaces after separator collapse
		"!!!":         "",
		"":            "",
		"Рок":         "рок",
		"ロック":         "ロック",
		"روك":         "روك",
	}
	for in, want := range cases {
		if got := Fold(in); got != want {
			t.Errorf("Fold(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBuiltinAndOperatorResolution(t *testing.T) {
	dir := withStateDir(t)
	if got := Canonical("prog", true); got != "Progressive Rock" {
		t.Fatalf("prog = %q", got)
	}
	if got, src := resolve("PostRock", false); got != "Post Rock" || src != "builtin" {
		t.Fatalf("PostRock = %q/%q", got, src)
	}
	if got, src := resolve("Math Rock", false); got != "Math Rock" || src != "library" {
		t.Fatalf("Math Rock = %q/%q", got, src)
	}
	if got, src := resolve("", false); got != "" || src != "library" {
		t.Fatalf("empty = %q/%q", got, src)
	}
	// Operator alias wins over builtin, and is skipped when operator=false.
	path := filepath.Join(dir, "genre-aliases.json")
	if err := os.WriteFile(path, []byte(`{"aliases":[{"from":"Post Rock","to":" Art Rock "}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	ResetCache()
	if got := Canonical("post-rock", true); got != "Art Rock" {
		t.Fatalf("operator canonical = %q", got)
	}
	if got := Canonical("post-rock", false); got != "Post Rock" {
		t.Fatalf("library canonical = %q", got)
	}
	exp := Explain(" Post-Rock ")
	want := map[string]any{"raw": "Post-Rock", "key": "post rock", "canonical": "Art Rock", "source": "operator"}
	if !reflect.DeepEqual(exp, want) {
		t.Fatalf("Explain = %#v, want %#v", exp, want)
	}
	// A raw list file is accepted too, and malformed files clear aliases.
	if err := os.WriteFile(path, []byte(`[{"from":"Nu Disco","to":"Electronic"}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	ResetCache()
	if got := OperatorAliases()["nu disco"]; got != "Electronic" {
		t.Fatalf("list aliases = %v", OperatorAliases())
	}
	if err := os.WriteFile(path, []byte(`{bad`), 0o644); err != nil {
		t.Fatal(err)
	}
	ResetCache()
	if got := OperatorAliases(); len(got) != 0 {
		t.Fatalf("malformed aliases = %v", got)
	}
}

func TestLabelsOf(t *testing.T) {
	withStateDir(t)
	cases := []struct {
		raw  string
		want []string
	}{
		{"New Wave, Post-Disco; Nu Disco | Synth Pop / R&B/Soul", []string{"New Wave", "Post-Disco", "Nu Disco", "Synth Pop", "R&B/Soul"}},
		{"Post-Rock, post_rock", []string{"Post Rock"}},
		{"prog, PROG, progressive", []string{"Progressive Rock"}},
		{"Indie, indie", []string{"Indie"}},
		{"", []string{}},
		{"a|b", []string{"a|b"}},
	}
	for _, tc := range cases {
		got := LabelsOf(tc.raw, true)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("LabelsOf(%q) = %#v, want %#v", tc.raw, got, tc.want)
		}
	}
}

func TestIsGenreLike(t *testing.T) {
	withStateDir(t)
	for _, bad := range []string{"seen live", "Instrumental", "British", "1980s", "atmospheric"} {
		if IsGenreLike(bad) {
			t.Errorf("%q should not be genre-like", bad)
		}
	}
	for _, good := range []string{"Post Rock", "Progressive Rock", "Рок"} {
		if !IsGenreLike(good) {
			t.Errorf("%q should be genre-like", good)
		}
	}
}

func TestDominantLabels(t *testing.T) {
	freq := map[string]int{"A": 3, "B": 2, "C": 1}
	got := DominantLabels(freq, 6, 0.25, 2)
	if !reflect.DeepEqual(got, []string{"A", "B"}) {
		t.Fatalf("got %v", got)
	}
	got = DominantLabels(freq, 6, 0.5, 2)
	if !reflect.DeepEqual(got, []string{"A"}) {
		t.Fatalf("got %v", got)
	}
	// Ties are deterministic and limit keeps the highest counts.
	got = DominantLabels(map[string]int{"B": 5, "A": 5, "C": 1}, 11, 0.0, 2)
	if !reflect.DeepEqual(got, []string{"A", "B"}) {
		t.Fatalf("tie ordering: %v", got)
	}
	got = DominantLabelsMin(map[string]int{"A": 3, "B": 2, "C": 1}, 6, 2, 0.0, 3)
	if !reflect.DeepEqual(got, []string{"A", "B"}) {
		t.Fatalf("DominantLabelsMin: %v", got)
	}
	// total 0 disables the share check.
	got = DominantLabels(map[string]int{"X": 1}, 0, 0.9, 3)
	if !reflect.DeepEqual(got, []string{"X"}) {
		t.Fatalf("total 0: %v", got)
	}
}

func TestCoversAndTargets(t *testing.T) {
	withStateDir(t)
	targets := Targets([]string{"Punk"})
	if !Covers("Punk Rock", targets[0]) || !Covers("Pop Punk", targets[0]) {
		t.Fatal("specific labels should refine the target")
	}
	if Covers("Pop", targets[0]) {
		t.Fatal("broader label must not match")
	}
	if Covers("Trap", Targets([]string{"Rap"})[0]) {
		t.Fatal("not a word boundary")
	}
	if !Matches([]string{"Pop Punk"}, targets) {
		t.Fatal("Matches should be OR over labels/targets")
	}
	// Builtin spelling applies to the station side.
	tg := Targets([]string{"post-rock"})
	if !reflect.DeepEqual(tg, [][]string{{"post", "rock"}}) {
		t.Fatalf("targets = %#v", tg)
	}
	if got := Targets([]string{"", "   "}); len(got) != 0 {
		t.Fatalf("empty targets = %#v", got)
	}
}

func TestPretty(t *testing.T) {
	cases := map[string]string{
		"rock":             "Rock",
		"Progressive Rock": "Progressive Rock",
		"r&b":              "R&B",
		"R&B":              "R&B",
		"idm":              "IDM",
		"ROCK":             "ROCK",
		"post-rock":        "Post Rock",
		"neo_prog":         "Neo Prog",
		"dj":               "DJ",
		"synthpop":         "SYNTHPOP",
		"":                 "",
	}
	for in, want := range cases {
		if got := Pretty(in); got != want {
			t.Errorf("Pretty(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAliasEditingAndMerge(t *testing.T) {
	withStateDir(t)
	conn := newIndexDB(t)
	if err := store.InsertLabels(conn, []store.LabelPair{
		{TrackID: "t1", Label: "Indie"}, {TrackID: "t1", Label: "Rock"},
		{TrackID: "t2", Label: "Indie"}, {TrackID: "t3", Label: "Rock"},
	}, "tag"); err != nil {
		t.Fatal(err)
	}

	covered, err := MergeE(conn, []string{"Indie"}, "rock")
	if err != nil {
		t.Fatal(err)
	}
	if covered != 2 { // distinct label rows matching the old canon or new alias
		t.Fatalf("covered = %d", covered)
	}
	// Stored labels are left alone; the alias file holds the folded rule.
	if !hasLabel(t, conn, "t1", "Indie") {
		t.Fatal("Indie label was rewritten without relabel")
	}
	path := AliasPath()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Aliases []map[string]string `json:"aliases"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if len(raw.Aliases) != 1 || raw.Aliases[0]["from"] != "indie" || raw.Aliases[0]["to"] != "Rock" {
		t.Fatalf("aliases = %#v", raw.Aliases)
	}
	if Canonical("Indie", true) != "Rock" || Canonical("Indie", false) != "Indie" {
		t.Fatal("alias did not resolve as expected")
	}

	// Merge only records the alias; stored rows stay as the library spelled them.
	if _, err := MergeE(conn, []string{"Indie"}, "Rock"); err != nil {
		t.Fatal(err)
	}
	if !hasLabel(t, conn, "t1", "Indie") || !hasLabel(t, conn, "t2", "Indie") {
		t.Fatal("merge rewrote stored labels")
	}

	// Merging into the same name records no rule.
	before := OperatorAliases()
	same, err := MergeE(conn, []string{"Rock"}, "Rock")
	if err != nil {
		t.Fatal(err)
	}
	if same != 0 {
		t.Fatalf("same-name merge covered %d", same)
	}
	if !reflect.DeepEqual(before, OperatorAliases()) {
		t.Fatal("same-name merge changed aliases")
	}

	// RemoveAliasE folds the source typed by the operator.
	removed, err := RemoveAliasE(" INDIE ")
	if err != nil {
		t.Fatal(err)
	}
	if !removed {
		t.Fatal("RemoveAliasE reported no rule")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	removed, err = RemoveAliasE("indie")
	if err != nil {
		t.Fatal(err)
	}
	if removed {
		t.Fatal("second RemoveAliasE should find nothing")
	}
	if got := OperatorAliases(); len(got) != 0 {
		t.Fatalf("aliases after delete = %v", got)
	}
}

func TestAddAliasReplacesAndPreservesOtherKeys(t *testing.T) {
	withStateDir(t)
	path := AliasPath()
	if err := os.WriteFile(path, []byte(`{"version": 1, "aliases": [{"from": "other", "to": "Thing"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	ResetCache()
	if err := AddAlias("Post Rock", "Rock"); err != nil {
		t.Fatal(err)
	}
	if err := AddAlias("POST ROCK", "Electronic"); err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	data, _ := os.ReadFile(path)
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if raw["version"] == nil {
		t.Fatal("other top-level keys were not preserved")
	}
	aliases := raw["aliases"].([]any)
	if len(aliases) != 2 {
		t.Fatalf("aliases = %#v", aliases)
	}
	got := OperatorAliases()
	if got["post rock"] != "Electronic" || got["other"] != "Thing" {
		t.Fatalf("aliases map = %v", got)
	}
}

func TestAddAliasPreservesArrayFormatAndFoldsSources(t *testing.T) {
	withStateDir(t)
	path := AliasPath()
	if err := os.WriteFile(path, []byte(`[{"from":"Nu Disco","to":"Electronic"},{"from":"Post Rock","to":"Art Rock"}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	ResetCache()
	if err := AddAlias("Post Rock", "Shoegaze"); err != nil {
		t.Fatal(err)
	}
	if got := OperatorAliases(); got["nu disco"] != "Electronic" || got["post rock"] != "Shoegaze" {
		t.Fatalf("aliases = %v", got)
	}
	removed, err := RemoveAliasE("nu disco")
	if err != nil || !removed {
		t.Fatalf("remove = %v, %v", removed, err)
	}
	if got := OperatorAliases(); len(got) != 1 || got["post rock"] != "Shoegaze" {
		t.Fatalf("aliases after remove = %v", got)
	}
}

func TestAliasEditsFailClosedOnCorruptFile(t *testing.T) {
	withStateDir(t)
	path := AliasPath()
	if err := os.WriteFile(path, []byte(`{broken`), 0o644); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	if err := AddAlias("Post Rock", "Shoegaze"); err == nil {
		t.Fatal("AddAlias overwrote a corrupt alias file")
	}
	if _, err := RemoveAliasE("post rock"); err == nil {
		t.Fatal("RemoveAliasE rewrote a corrupt alias file")
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatalf("corrupt alias file changed: %q", after)
	}
}

func TestUnifySpellings(t *testing.T) {
	withStateDir(t)
	conn := newIndexDB(t)
	if err := store.InsertLabels(conn, []store.LabelPair{
		{TrackID: "a", Label: "Progressive rock"},
		{TrackID: "b", Label: "Progressive rock"},
		{TrackID: "c", Label: "Progressive Rock"},
		{TrackID: "d", Label: "Progressive Rock"},
		{TrackID: "e", Label: "Progressive Rock"},
		{TrackID: "f", Label: "industrial rock"},
		{TrackID: "g", Label: "industrial rock"},
		{TrackID: "h", Label: "industrial rock"},
		{TrackID: "i", Label: "Industrial Rock"},
	}, "tag"); err != nil {
		t.Fatal(err)
	}
	merged, err := UnifySpellings(conn)
	if err != nil {
		t.Fatal(err)
	}
	if merged != 2 {
		t.Fatalf("merged = %d, want 2", merged)
	}
	rows, err := store.LabelCounts(conn)
	if err != nil {
		t.Fatal(err)
	}
	var labels []string
	for _, row := range rows {
		labels = append(labels, row.Label)
	}
	sort.Strings(labels)
	want := []string{"Industrial Rock", "Progressive Rock"}
	if !reflect.DeepEqual(labels, want) {
		t.Fatalf("labels = %v, want %v", labels, want)
	}
	merged, err = UnifySpellings(conn)
	if err != nil {
		t.Fatal(err)
	}
	if merged != 0 {
		t.Fatalf("second unify = %d", merged)
	}
}

func TestCorruptAliasFileKeepsLastGoodCache(t *testing.T) {
	dir := withStateDir(t)
	oldInterval := aliasCheckInterval
	defer func() {
		aliasCheckInterval = oldInterval
		ResetCache()
	}()
	aliasCheckInterval = 0
	path := filepath.Join(dir, "genre-aliases.json")
	if err := os.WriteFile(path, []byte(`{"aliases":[{"from":"Post Rock","to":"Art Rock"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := Canonical("Post Rock", true); got != "Art Rock" {
		t.Fatalf("initial alias = %q", got)
	}
	if err := os.WriteFile(path, []byte(`{broken`), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	if got := Canonical("Post Rock", true); got != "Art Rock" {
		t.Fatalf("corrupt alias file dropped the last good cache: %q", got)
	}
}

func TestAliasStampCacheRefreshesAfterInterval(t *testing.T) {
	dir := withStateDir(t)
	oldInterval := aliasCheckInterval
	defer func() {
		aliasCheckInterval = oldInterval
		ResetCache()
	}()
	aliasCheckInterval = time.Hour
	path := filepath.Join(dir, "genre-aliases.json")
	if err := os.WriteFile(path, []byte(`{"aliases":[{"from":"Post Rock","to":"Art Rock"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := Canonical("Post Rock", true); got != "Art Rock" {
		t.Fatalf("initial alias = %q", got)
	}
	if err := os.WriteFile(path, []byte(`{"aliases":[{"from":"Post Rock","to":"Shoegaze"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	// Within the check interval the cached alias is used without a stat.
	if got := Canonical("Post Rock", true); got != "Art Rock" {
		t.Fatalf("cached alias = %q, want Art Rock", got)
	}
	aliasCheckInterval = 0
	if got := Canonical("Post Rock", true); got != "Shoegaze" {
		t.Fatalf("refreshed alias = %q", got)
	}
}

func hasLabel(t *testing.T, conn *sql.DB, trackID, label string) bool {
	t.Helper()
	var n int
	if err := conn.QueryRow(
		"SELECT COUNT(*) FROM track_genres WHERE track_id = ? AND label = ?",
		trackID, label).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}
