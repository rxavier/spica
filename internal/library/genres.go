package library

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/rxavier/spica/internal/genres"
	"github.com/rxavier/spica/internal/jsonval"
	"github.com/rxavier/spica/internal/store"
)

// LabelsByTrack returns every track's stored labels, in one pass.
func LabelsByTrack(conn *sql.DB) (map[string][]string, error) {
	return store.LabelsByTrack(conn)
}

// ---------------------------------------------------------------- MusicBrainz genres

// GenreVote is one provider genre name with its MusicBrainz vote count.
type GenreVote struct {
	Name  string `json:"name"`
	Votes int    `json:"votes"`
}

// MBGenresByArtist returns each cached artist's MusicBrainz genre-vote list.
func MBGenresByArtist(conn *sql.DB) (map[string][]GenreVote, error) {
	rows, err := store.MBGenreRows(conn)
	if err != nil {
		return nil, err
	}
	return parseMBGenreRows(rows)
}

func parseMBGenreRows(rows []store.MBGenreRow) (map[string][]GenreVote, error) {
	out := map[string][]GenreVote{}
	for _, row := range rows {
		text := strings.TrimSpace(row.Genres)
		if text == "" || text == "null" || text[0] != '[' {
			return nil, fmt.Errorf("mb_artist_genres %s: expected a JSON array", row.ArtistKey)
		}
		var entries []any
		if err := json.Unmarshal([]byte(text), &entries); err != nil {
			return nil, fmt.Errorf("mb_artist_genres %s: %w", row.ArtistKey, err)
		}
		list := make([]GenreVote, 0, len(entries))
		for _, entry := range entries {
			if m, ok := entry.(map[string]any); ok {
				name, hasName := m["name"]
				if !hasName {
					continue
				}
				list = append(list, GenreVote{
					Name:  jsonval.PyString(name),
					Votes: looseInt(m["votes"]),
				})
			} else {
				list = append(list, GenreVote{Name: jsonval.PyString(entry), Votes: 0})
			}
		}
		if len(list) > 0 {
			out[row.ArtistKey] = list
		}
	}
	return out, nil
}

// SelectMB returns the artist's genre, singular: whatever MusicBrainz votes for
// most. Ties keep every tied name, because a tie is the data saying it cannot
// choose between them.
func SelectMB(list []GenreVote) []string {
	ranked := append([]GenreVote(nil), list...)
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].Votes != ranked[j].Votes {
			return ranked[i].Votes > ranked[j].Votes
		}
		return ranked[i].Name < ranked[j].Name
	})
	if len(ranked) == 0 {
		return []string{}
	}
	top := ranked[0].Votes
	out := make([]string, 0)
	for _, entry := range ranked {
		if entry.Votes != top {
			break
		}
		out = append(out, entry.Name)
	}
	return out
}

func canonicalEntries(entries []GenreVote) []GenreVote {
	merged := map[string]int{}
	order := make([]string, 0)
	for _, entry := range entries {
		if !genres.IsGenreLike(entry.Name) {
			continue // instrumental, atmospheric, cover — true, not a genre
		}
		name := genres.Canonical(entry.Name, false)
		if name == "" {
			continue
		}
		existing, ok := merged[name]
		if !ok {
			order = append(order, name)
			votes := entry.Votes
			if votes < 0 {
				votes = 0
			}
			merged[name] = votes
		} else if entry.Votes > existing {
			merged[name] = entry.Votes
		}
	}
	out := make([]GenreVote, 0, len(order))
	for _, name := range order {
		out = append(out, GenreVote{Name: name, Votes: merged[name]})
	}
	return out
}

// ApplyGenrePrecedence applies one source per track, in the order the operator
// asked for. A file tag is the operator's own assertion and wins outright. Where
// there is no tag, MusicBrainz speaks next.
func ApplyGenrePrecedence(conn *sql.DB, logf func(string)) (map[string]int, error) {
	var out map[string]int
	err := store.WithTx(conn, func(tx *sql.Tx) error {
		var err error
		out, err = ApplyGenrePrecedenceTx(tx, logf)
		return err
	})
	return out, err
}

// ApplyGenrePrecedenceTx applies precedence inside the caller's transaction.
func ApplyGenrePrecedenceTx(tx *sql.Tx, logf func(string)) (map[string]int, error) {
	if logf == nil {
		logf = func(string) {}
	}
	rawRows, err := store.MBGenreRowsTx(tx)
	if err != nil {
		return nil, err
	}
	rawMB, err := parseMBGenreRows(rawRows)
	if err != nil {
		return nil, err
	}
	mb := map[string][]string{}
	for key, vals := range rawMB {
		names := SelectMB(canonicalEntries(vals))
		if len(names) > 0 {
			mb[key] = names
		}
	}

	rows, err := store.RecordArtistsTx(tx)
	if err != nil {
		return nil, err
	}
	informedIDs := make([]string, 0)
	pairs := make([]store.LabelPair, 0)
	for _, row := range rows {
		names := mb[genres.Fold(row.Artist)]
		if len(names) == 0 {
			// No MusicBrainz answer: the file tag (or nothing) stands.
			continue
		}
		// MusicBrainz is consulted for every artist it knows, file tag or not.
		informedIDs = append(informedIDs, row.ID)
		for _, name := range names {
			pairs = append(pairs, store.LabelPair{TrackID: row.ID, Label: name})
		}
	}
	informed := len(informedIDs)
	tagged := 0
	if informed > 0 {
		if err := store.DeleteNonTagLabelsTx(tx, informedIDs); err != nil {
			return nil, err
		}
		if err := store.InsertLabelsTx(tx, pairs, "musicbrainz"); err != nil {
			return nil, err
		}
		tagged, err = store.CountWithSourceTx(tx, "tag", informedIDs)
		if err != nil {
			return nil, err
		}
	}

	vetoRows, err := store.VetoesTx(tx)
	if err != nil {
		return nil, err
	}
	vetoes := map[string]map[string]bool{}
	for _, row := range vetoRows {
		keys := vetoes[row.TrackID]
		if keys == nil {
			keys = map[string]bool{}
			vetoes[row.TrackID] = keys
		}
		keys[genres.Fold(genres.Canonical(row.Label, true))] = true
	}
	removed := 0
	if len(vetoes) > 0 {
		allRows, err := store.AllLabelRowsTx(tx)
		if err != nil {
			return nil, err
		}
		doomed := make([]store.LabelPair, 0)
		for _, row := range allRows {
			keys := vetoes[row.TrackID]
			if len(keys) == 0 {
				continue
			}
			if keys[genres.Fold(genres.Canonical(row.Label, true))] {
				doomed = append(doomed, store.LabelPair{TrackID: row.TrackID, Label: row.Label})
			}
		}
		if len(doomed) > 0 {
			removed, err = store.DeleteLabelsTx(tx, doomed)
			if err != nil {
				return nil, err
			}
		}
	}

	if removed > 0 {
		logf(fmt.Sprintf("genres: %d label(s) kept out by hand", removed))
	}
	logf(fmt.Sprintf(
		"genres: musicbrainz informed %d track(s), %d of them also carry a file tag",
		informed, tagged))
	return map[string]int{"musicbrainz": informed, "with_file_tag": tagged}, nil
}

// ---------------------------------------------------------------- console reports

// ReportLabelMember is one stored label nested under a collapsed rollup.
type ReportLabelMember struct {
	Label  string `json:"label"`
	Tracks int    `json:"tracks"`
}

// ReportLabel is one collapsed vocabulary entry.
type ReportLabel struct {
	Label   string              `json:"label"`
	Tracks  int                 `json:"tracks"`
	Members []ReportLabelMember `json:"members"`
}

// ReportRawGenre is one raw library spelling with its track count.
type ReportRawGenre struct {
	Raw       string `json:"raw"`
	Tracks    int    `json:"tracks"`
	Canonical string `json:"canonical"`
}

// ReportSource is the per-source track/label count.
type ReportSource struct {
	Tracks int `json:"tracks"`
	Labels int `json:"labels"`
}

// GenreReportResult matches the Python genre_report dict's JSON shape.
type GenreReportResult struct {
	Labels         []ReportLabel           `json:"labels"`
	Raw            []ReportRawGenre        `json:"raw"`
	Unmapped       []ReportRawGenre        `json:"unmapped"`
	Sources        map[string]ReportSource `json:"sources"`
	UntaggedTracks int                     `json:"untagged_tracks"`
}

type collapsedEntry struct {
	tracks  int
	members map[string]int
}

// GenreReport is the operator's vocabulary plus the raw labels behind it — the
// console's data.
func GenreReport(conn *sql.DB) (GenreReportResult, error) {
	rawCounts, err := store.RawGenreCounts(conn)
	if err != nil {
		return GenreReportResult{}, err
	}
	counts, err := store.LabelCounts(conn)
	if err != nil {
		return GenreReportResult{}, err
	}
	collapsed := map[string]*collapsedEntry{}
	for _, row := range counts {
		name := genres.Pretty(genres.Canonical(row.Label, true))
		entry := collapsed[name]
		if entry == nil {
			entry = &collapsedEntry{members: map[string]int{}}
			collapsed[name] = entry
		}
		entry.tracks += row.Count
		entry.members[row.Label] = row.Count
	}

	raw := make([]ReportRawGenre, 0, len(rawCounts))
	unmapped := make([]ReportRawGenre, 0)
	for _, row := range rawCounts {
		item := ReportRawGenre{
			Raw:       row.Genre,
			Tracks:    row.Count,
			Canonical: genres.Canonical(row.Genre, true),
		}
		raw = append(raw, item)
		explanation := genres.Explain(row.Genre)
		if source, _ := explanation["source"].(string); source == "library" {
			unmapped = append(unmapped, item)
		}
	}

	sourceRows, err := store.LabelSourceCounts(conn)
	if err != nil {
		return GenreReportResult{}, err
	}
	sources := make(map[string]ReportSource, len(sourceRows))
	for _, row := range sourceRows {
		sources[row.Source] = ReportSource{Tracks: row.Tracks, Labels: row.Labels}
	}

	untagged, err := store.UntaggedCount(conn)
	if err != nil {
		return GenreReportResult{}, err
	}

	names := make([]string, 0, len(collapsed))
	for name := range collapsed {
		names = append(names, name)
	}
	sort.SliceStable(names, func(i, j int) bool {
		a, b := collapsed[names[i]], collapsed[names[j]]
		if a.tracks != b.tracks {
			return a.tracks > b.tracks
		}
		return names[i] < names[j]
	})
	labels := make([]ReportLabel, 0, len(names))
	for _, name := range names {
		entry := collapsed[name]
		memberNames := make([]string, 0, len(entry.members))
		for member := range entry.members {
			memberNames = append(memberNames, member)
		}
		sort.SliceStable(memberNames, func(i, j int) bool {
			ci, cj := entry.members[memberNames[i]], entry.members[memberNames[j]]
			if ci != cj {
				return ci > cj
			}
			return memberNames[i] < memberNames[j]
		})
		members := make([]ReportLabelMember, 0, len(memberNames))
		for _, member := range memberNames {
			if member == name {
				continue
			}
			members = append(members, ReportLabelMember{
				Label:  member,
				Tracks: entry.members[member],
			})
		}
		labels = append(labels, ReportLabel{
			Label:   name,
			Tracks:  entry.tracks,
			Members: members,
		})
	}

	return GenreReportResult{
		Labels:         labels,
		Raw:            raw,
		Unmapped:       unmapped,
		Sources:        sources,
		UntaggedTracks: untagged,
	}, nil
}

// ExplorerTrack is one row of the genre track explorer.
type ExplorerTrack struct {
	ID     string   `json:"id"`
	Artist string   `json:"artist"`
	Album  string   `json:"album"`
	Title  string   `json:"title"`
	Year   int      `json:"year"`
	Genres []string `json:"genres"`
}

// LabelExplorerResult matches the Python label_explorer dict's JSON shape.
type LabelExplorerResult struct {
	Tracks []ExplorerTrack `json:"tracks"`
	Total  int             `json:"total"`
	Albums int             `json:"albums"`
}

var sourceWords = map[string]string{
	"tag":           "file",
	"artist":        "artist tag",
	"album":         "album tag",
	"manual":        "by hand",
	"musicbrainz":   "musicbrainz",
	"release-group": "release group",
	"inferred":      "inferred",
}

func membersByRollup(conn *sql.DB) (map[string][]string, error) {
	distinct, err := store.DistinctLabels(conn)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, label := range distinct {
		key := genres.Fold(genres.Canonical(label, true))
		out[key] = append(out[key], label)
	}
	return out, nil
}

// LabelExplorer returns every track carrying any of these labels, each with all
// of its own genres and where each of those came from. The optional limit
// defaults to 500 like the Python signature.
func LabelExplorer(conn *sql.DB, labels []string, limit ...int) (LabelExplorerResult, error) {
	maxRows := 500
	if len(limit) > 0 {
		maxRows = limit[0]
	}
	filtered := make([]string, 0, len(labels))
	for _, label := range labels {
		if label != "" {
			filtered = append(filtered, label)
		}
	}
	if len(filtered) == 0 {
		return LabelExplorerResult{Tracks: []ExplorerTrack{}, Total: 0, Albums: 0}, nil
	}

	members, err := membersByRollup(conn)
	if err != nil {
		return LabelExplorerResult{}, err
	}
	expanded := make([]string, 0)
	for _, name := range filtered {
		found := members[genres.Fold(genres.Canonical(name, true))]
		if len(found) == 0 {
			found = []string{name}
		}
		for _, label := range found {
			seen := false
			for _, existing := range expanded {
				if existing == label {
					seen = true
					break
				}
			}
			if !seen {
				expanded = append(expanded, label)
			}
		}
	}

	total, err := store.ExplorerTotal(conn, expanded)
	if err != nil {
		return LabelExplorerResult{}, err
	}
	albumCount, err := store.ExplorerAlbums(conn, expanded)
	if err != nil {
		return LabelExplorerResult{}, err
	}
	rawRows, err := store.ExplorerRows(conn, expanded, maxRows)
	if err != nil {
		return LabelExplorerResult{}, err
	}

	ids := make([]string, 0, len(rawRows))
	for _, row := range rawRows {
		ids = append(ids, row.ID)
	}
	genreRows, err := store.GenresForTracks(conn, ids)
	if err != nil {
		return LabelExplorerResult{}, err
	}
	byTrack := map[string][]string{}
	for _, g := range genreRows {
		words := make([]string, 0)
		for _, source := range strings.Split(g.Sources, ",") {
			if source == "" {
				continue
			}
			if word, ok := sourceWords[source]; ok {
				words = append(words, word)
			} else {
				words = append(words, source)
			}
		}
		text := g.Label
		if len(words) > 0 {
			text = fmt.Sprintf("%s (%s)", g.Label, strings.Join(words, ", "))
		}
		byTrack[g.TrackID] = append(byTrack[g.TrackID], text)
	}

	tracks := make([]ExplorerTrack, 0, len(rawRows))
	for _, row := range rawRows {
		genreList := append([]string(nil), byTrack[row.ID]...)
		if genreList == nil {
			genreList = []string{}
		}
		sort.SliceStable(genreList, func(i, j int) bool {
			return foldCaser.String(genreList[i]) < foldCaser.String(genreList[j])
		})
		tracks = append(tracks, ExplorerTrack{
			ID: row.ID, Artist: row.Artist, Album: row.Album,
			Title: row.Title, Year: row.Year, Genres: genreList,
		})
	}
	return LabelExplorerResult{
		Tracks: tracks,
		Total:  total,
		Albums: albumCount,
	}, nil
}
