// Package genres normalises and matches genre labels.
//
// Labels come from whatever the library carries and are messy in predictable
// ways. Three layers normalise them, cheapest first:
//
//  1. Fold: case, padding and separators away, so "Post-Rock" and "post  rock"
//     are one key.
//  2. Builtin: a deliberately short list of obvious equivalences (spelling,
//     abbreviation, translation noise). Never genre judgement.
//  3. Operator aliases in state/genre-aliases.json. They win over Builtin, so
//     an operator can always overrule a builtin guess.
//
// Matching is one-directional: a track label may be more specific than the
// station asked for, never broader.
package genres

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/rxavier/spica/internal/atomic"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/jsonval"
	"github.com/rxavier/spica/internal/store"
)

// Fold is the comparison key: case, punctuation and padding fold; '&' and '+'
// read as "and". Letters in any script survive, so "Рок", "ロック" and "روك"
// keep their own keys instead of folding to the empty string.
func Fold(label string) string {
	s := strings.TrimSpace(label)
	s = strings.ToLower(s)
	s = strings.ReplaceAll(s, "&", " and ")
	s = strings.ReplaceAll(s, "+", " and ")

	var b strings.Builder
	inSep := false
	for _, r := range s {
		if isWordRune(r) || r == '&' {
			if inSep {
				b.WriteByte(' ')
				inSep = false
			}
			b.WriteRune(r)
		} else {
			inSep = true
		}
	}
	// Python replaces runs of non-word characters with one space, then turns
	// underscores into spaces without collapsing again.
	out := strings.ReplaceAll(b.String(), "_", " ")
	return strings.TrimSpace(out)
}

// isWordRune mirrors Python's Unicode \w: alphanumerics and underscore.
func isWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsNumber(r)
}

// Words splits a label into its folded words.
func Words(label string) []string {
	parts := strings.Split(Fold(label), " ")
	out := parts[:0]
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// IsGenreLike rejects provider tags that are not genres before importing them.
func IsGenreLike(label string) bool {
	_, bad := NonGenre[Fold(label)]
	return !bad
}

// ---------------------------------------------------------------- layer 3: file

// AliasPath is where the operator's alias file lives. The path follows
// config.StateDir so tests and deployments that move state are honoured.
func AliasPath() string {
	return filepath.Join(config.StateDir, "genre-aliases.json")
}

type resolveKey struct {
	key      string
	operator bool
	stamp    uint64
}

type resolveResult struct {
	canonical string
	source    string
}

var aliasCache = struct {
	sync.Mutex
	path     string
	loaded   bool
	exists   bool
	mtime    time.Time
	checked  time.Time
	gen      uint64
	aliases  map[string]string
	resolved map[resolveKey]resolveResult
}{
	gen:      1,
	aliases:  map[string]string{},
	resolved: map[resolveKey]resolveResult{},
}

// aliasCheckInterval bounds how often resolution re-stats the alias file.
// Operator edits through this package call ResetCache immediately; a direct
// external edit becomes visible within this window.
var aliasCheckInterval = time.Second

// ResetCache forgets the cached aliases and resolutions. Tests move the file
// between temporary states.
func ResetCache() {
	aliasCache.Lock()
	defer aliasCache.Unlock()
	aliasCache.path = ""
	aliasCache.loaded = false
	aliasCache.exists = false
	aliasCache.mtime = time.Time{}
	aliasCache.checked = time.Time{}
	aliasCache.gen++
	aliasCache.aliases = map[string]string{}
	aliasCache.resolved = map[resolveKey]resolveResult{}
}

// aliasesLocked refreshes the cached alias map when the file changed. The
// caller holds aliasCache.Lock().
func aliasesLocked(path string) (map[string]string, uint64) {
	if aliasCache.loaded && aliasCache.path == path &&
		time.Since(aliasCache.checked) < aliasCheckInterval {
		return aliasCache.aliases, aliasCache.gen
	}
	info, err := os.Stat(path)
	aliasCache.checked = time.Now()
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("genres: stat aliases %s: %v", path, err)
			if aliasCache.loaded && aliasCache.path == path {
				return aliasCache.aliases, aliasCache.gen
			}
		}
		if !aliasCache.loaded || aliasCache.path != path || aliasCache.exists {
			aliasCache.path = path
			aliasCache.loaded = true
			aliasCache.exists = false
			aliasCache.mtime = time.Time{}
			aliasCache.gen++
			aliasCache.aliases = map[string]string{}
			aliasCache.resolved = map[resolveKey]resolveResult{}
		}
		return aliasCache.aliases, aliasCache.gen
	}
	if aliasCache.loaded && aliasCache.path == path && aliasCache.exists &&
		aliasCache.mtime.Equal(info.ModTime()) {
		return aliasCache.aliases, aliasCache.gen
	}
	aliases, err := parseAliasFile(path)
	if err != nil {
		log.Printf("genres: %v", err)
		if aliasCache.loaded && aliasCache.path == path && aliasCache.exists {
			aliasCache.mtime = info.ModTime()
			return aliasCache.aliases, aliasCache.gen
		}
		aliases = map[string]string{}
	}
	aliasCache.path = path
	aliasCache.loaded = true
	aliasCache.exists = true
	aliasCache.mtime = info.ModTime()
	aliasCache.gen++
	aliasCache.aliases = aliases
	aliasCache.resolved = map[resolveKey]resolveResult{}
	return aliases, aliasCache.gen
}

func parseAliasDocument(data []byte, path string) (map[string]any, []any, error) {
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, nil, fmt.Errorf("parse %s: %w", path, err)
	}
	switch v := raw.(type) {
	case map[string]any:
		rules := []any{}
		if aliases, ok := v["aliases"]; ok {
			arr, ok := aliases.([]any)
			if !ok {
				return nil, nil, fmt.Errorf("parse %s: aliases must be an array", path)
			}
			rules = append(rules, arr...)
		}
		return v, rules, nil
	case []any:
		rules := append([]any(nil), v...)
		return map[string]any{"aliases": rules}, rules, nil
	default:
		return nil, nil, fmt.Errorf("parse %s: expected an object or array of aliases", path)
	}
}

func parseAliasFile(path string) (map[string]string, error) {
	out := map[string]string{}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	_, rules, err := parseAliasDocument(data, path)
	if err != nil {
		return nil, err
	}
	for _, item := range rules {
		rule, ok := item.(map[string]any)
		if !ok {
			continue
		}
		srcVal := rule["from"]
		dstVal := rule["to"]
		if !jsonval.Truthy(srcVal) || !jsonval.Truthy(dstVal) {
			continue
		}
		out[Fold(jsonval.PyString(srcVal))] = strings.TrimSpace(jsonval.PyString(dstVal))
	}
	return out, nil
}

// OperatorAliases returns the operator's folded source -> canonical target map,
// re-reading the file only when it changes.
func OperatorAliases() map[string]string {
	return OperatorAliasesAt(AliasPath())
}

// OperatorAliasesAt reads operator aliases from an explicit path. It shares the
// same mtime cache as OperatorAliases.
func OperatorAliasesAt(path string) map[string]string {
	aliasCache.Lock()
	defer aliasCache.Unlock()
	aliases, _ := aliasesLocked(path)
	out := make(map[string]string, len(aliases))
	for k, v := range aliases {
		out[k] = v
	}
	return out
}

// ---------------------------------------------------------------- resolution

func resolve(label string, operator bool) (string, string) {
	text := strings.TrimSpace(label)
	if text == "" {
		return "", "library"
	}
	key := Fold(text)

	aliasCache.Lock()
	defer aliasCache.Unlock()

	stamp := uint64(0)
	if operator {
		user, gen := aliasesLocked(AliasPath())
		stamp = gen
		if v, ok := user[key]; ok {
			return v, "operator"
		}
	}
	rkey := resolveKey{key: key, operator: operator, stamp: stamp}
	if cached, ok := aliasCache.resolved[rkey]; ok {
		return cached.canonical, cached.source
	}

	var result resolveResult
	if v, ok := Builtin[key]; ok {
		result = resolveResult{v, "builtin"}
	} else if v, ok := Builtin[strings.ReplaceAll(key, " ", "")]; ok {
		result = resolveResult{v, "builtin"}
	} else {
		result = resolveResult{text, "library"}
	}
	aliasCache.resolved[rkey] = result
	return result.canonical, result.source
}

// Canonical resolves a label: operator rule, then builtin, then the label
// spelled as the library has it.
//
// operator=false skips the operator's alias file. Aliases are a rollup for
// station selection, not a rewrite of the library's vocabulary.
func Canonical(label string, operator bool) string {
	canon, _ := resolve(label, operator)
	return canon
}

// LabelsOf splits one tag value into canonical labels.
//
// Tags are frequently multi-valued inside one string ("New Wave, Post-Disco,
// Nu Disco"), so commas, semicolons, a bracketed pipe and a spaced slash
// separate. A bare hyphen or slash never does.
func LabelsOf(raw string, operator bool) []string {
	out := make([]string, 0)
	seen := map[string]bool{}
	for _, part := range splitRawLabels(raw) {
		label := Canonical(part, operator)
		if label == "" {
			continue
		}
		lower := strings.ToLower(label)
		if !seen[lower] {
			seen[lower] = true
			out = append(out, label)
		}
	}
	return out
}

func splitRawLabels(raw string) []string {
	runes := []rune(raw)
	out := make([]string, 0)
	start := 0
	for i := 0; i < len(runes); {
		r := runes[i]
		if r == ';' || r == ',' {
			out = append(out, string(runes[start:i]))
			i++
			start = i
			continue
		}
		if (r == '|' || r == '/') && i > start && i+1 < len(runes) &&
			unicode.IsSpace(runes[i-1]) && unicode.IsSpace(runes[i+1]) {
			// Consume the whitespace on both sides like \s[|/]\s.
			out = append(out, string(runes[start:i-1]))
			i += 2
			start = i
			continue
		}
		i++
	}
	out = append(out, string(runes[start:]))
	return out
}

// Targets turns a station's genre words into canonical word lists, ready for
// Covers.
func Targets(stationGenres []string) [][]string {
	out := make([][]string, 0, len(stationGenres))
	for _, g := range stationGenres {
		if Fold(g) == "" {
			continue
		}
		out = append(out, Words(Canonical(g, true)))
	}
	return out
}

// DominantLabels returns the labels worth copying: frequent enough by count and
// by share. limit is applied before the filters, as Counter.most_common does in
// Python.
func DominantLabels(freq map[string]int, total int, minShare float64, limit int) []string {
	return DominantLabelsMin(freq, total, 1, minShare, limit)
}

// DominantLabelsMin is DominantLabels with an explicit minimum track count.
func DominantLabelsMin(freq map[string]int, total, minCount int, minShare float64, limit int) []string {
	type entry struct {
		label string
		count int
	}
	entries := make([]entry, 0, len(freq))
	for label, count := range freq {
		entries = append(entries, entry{label, count})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].count != entries[j].count {
			return entries[i].count > entries[j].count
		}
		return entries[i].label < entries[j].label
	})
	if limit >= 0 && len(entries) > limit {
		entries = entries[:limit]
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.count < minCount {
			continue
		}
		if total != 0 && float64(e.count) < float64(total)*minShare {
			continue
		}
		out = append(out, e.label)
	}
	return out
}

// Covers is true when the label is the target or refines it (contiguous word
// slice).
func Covers(label string, targetWords []string) bool {
	if len(targetWords) == 0 {
		return false
	}
	words := Words(label)
	n := len(targetWords)
	if n > len(words) {
		return false
	}
	for i := 0; i <= len(words)-n; i++ {
		match := true
		for j := 0; j < n; j++ {
			if words[i+j] != targetWords[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// Matches is true when any label covers any target — OR within a station's
// genre list.
func Matches(labels []string, targetSets [][]string) bool {
	for _, label := range labels {
		for _, target := range targetSets {
			if Covers(label, target) {
				return true
			}
		}
	}
	return false
}

// Explain reports why a raw label resolves the way it does — for /genres and
// the admin console. The keys match the Python dict: raw, key, canonical,
// source.
func Explain(raw string) map[string]any {
	text := strings.TrimSpace(raw)
	canon, source := resolve(text, true)
	return map[string]any{
		"raw":       text,
		"key":       Fold(text),
		"canonical": canon,
		"source":    source,
	}
}

// Pretty applies one house style to the vocabulary: "rock" and
// "Progressive Rock" agree.
func Pretty(label string) string {
	words := strings.Fields(label)
	out := make([]string, 0, len(words))
	for _, word := range words {
		if isUpperWord(word) && len([]rune(word)) >= 2 && len([]rune(word)) <= 4 {
			out = append(out, word)
			continue
		}
		lower := strings.ToLower(word)
		if _, ok := acronyms[lower]; ok {
			out = append(out, strings.ToUpper(word))
			continue
		}
		parts := splitWord(word)
		for i, p := range parts {
			runes := []rune(p)
			if len(runes) == 0 {
				continue
			}
			runes[0] = unicode.ToUpper(runes[0])
			parts[i] = string(runes)
		}
		out = append(out, strings.Join(parts, " "))
	}
	return strings.Join(out, " ")
}

func isUpperWord(word string) bool {
	hasCased := false
	for _, r := range word {
		if unicode.IsUpper(r) {
			hasCased = true
			continue
		}
		if unicode.IsLower(r) || unicode.IsTitle(r) {
			return false
		}
	}
	return hasCased
}

func splitWord(word string) []string {
	out := make([]string, 0, 1)
	start := -1
	flush := func(i int) {
		if start >= 0 && i > start {
			out = append(out, string([]rune(word)[start:i]))
		}
		start = -1
	}
	runes := []rune(word)
	for i, r := range runes {
		if isWordSeparator(r) {
			flush(i)
			continue
		}
		if start < 0 {
			start = i
		}
	}
	flush(len(runes))
	return out
}

func isWordSeparator(r rune) bool {
	return r == '-' || r == '_' || (r >= '\u2010' && r <= '\u2015')
}

// ---------------------------------------------------------------- spellings

// UnifySpellings collapses case and spacing variants to the spelling the
// library uses most. It runs in a transaction of its own; callers already
// inside a transaction should use UnifySpellingsTx.
func UnifySpellings(db *sql.DB) (int, error) {
	var merged int
	err := store.WithTx(db, func(tx *sql.Tx) error {
		var err error
		merged, err = UnifySpellingsTx(tx)
		return err
	})
	return merged, err
}

// UnifySpellingsTx collapses spelling variants inside the caller's transaction.
func UnifySpellingsTx(tx *sql.Tx) (int, error) {
	rows, err := store.LabelCountsTx(tx)
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	type winner struct {
		label string
		count int
	}
	best := map[string]winner{}
	for _, row := range rows {
		key := Fold(row.Label)
		if key == "" {
			continue
		}
		current, ok := best[key]
		if !ok || row.Count > current.count ||
			(row.Count == current.count && row.Label < current.label) {
			best[key] = winner{row.Label, row.Count}
		}
	}
	merged := 0
	for _, row := range rows {
		w, ok := best[Fold(row.Label)]
		if !ok {
			continue
		}
		target := Pretty(w.label)
		if row.Label == target {
			continue
		}
		if err := store.RelabelTx(tx, target, row.Label); err != nil {
			return merged, err
		}
		merged++
	}
	return merged, nil
}

// ---------------------------------------------------------------- alias editing

func writeAliasFile(path string, raw map[string]any) error {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(raw); err != nil {
		return err
	}
	return atomic.Write(path, b.String(), nil)
}

var aliasWriteMu sync.Mutex

func withAliasWriteLock(path string, fn func() error) error {
	aliasWriteMu.Lock()
	defer aliasWriteMu.Unlock()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, ".genre-aliases.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	return fn()
}

func readAliasFile(path string) (map[string]any, []any, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]any{"aliases": []any{}}, nil, false, nil
		}
		return nil, nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	raw, rules, err := parseAliasDocument(data, path)
	if err != nil {
		return nil, nil, true, err
	}
	return raw, rules, true, nil
}

func upsertAliasRule(rules []any, source, target string) []any {
	key := Fold(source)
	out := make([]any, 0, len(rules)+1)
	for _, item := range rules {
		if entry, ok := item.(map[string]any); ok {
			if from, ok := entry["from"].(string); ok && Fold(from) == key {
				continue
			}
		}
		out = append(out, item)
	}
	return append(out, map[string]any{"from": key, "to": target})
}

// AddAlias remembers one operator rule (folded source -> target), so a rebuild
// does not undo a merge. Existing rules for the same folded source are
// replaced. The target is stored verbatim; Merge applies Pretty first.
func AddAlias(source, target string) error {
	path := AliasPath()
	return withAliasWriteLock(path, func() error {
		raw, rules, _, err := readAliasFile(path)
		if err != nil {
			return err
		}
		raw["aliases"] = upsertAliasRule(rules, source, target)
		if err := writeAliasFile(path, raw); err != nil {
			return err
		}
		ResetCache()
		return nil
	})
}

// RemoveAliasE forgets the operator rule for source. It returns changed=false
// with a nil error when no matching rule exists, and a non-nil error when the
// alias file could not be read or written.
func RemoveAliasE(source string) (bool, error) {
	path := AliasPath()
	removed := false
	err := withAliasWriteLock(path, func() error {
		raw, rules, exists, err := readAliasFile(path)
		if err != nil {
			return err
		}
		if !exists {
			return nil
		}
		key := Fold(source)
		kept := make([]any, 0, len(rules))
		for _, item := range rules {
			if entry, ok := item.(map[string]any); ok {
				if from, ok := entry["from"].(string); ok && Fold(from) == key {
					continue
				}
			}
			kept = append(kept, item)
		}
		if len(kept) == len(rules) {
			return nil
		}
		raw["aliases"] = kept
		if err := writeAliasFile(path, raw); err != nil {
			return err
		}
		removed = true
		ResetCache()
		return nil
	})
	return removed, err
}

// MergeE folds any number of labels (raw tags or canonical names) into one
// canonical name by recording operator alias rules. Stored labels are not
// rewritten: station selection, rule matching and display all follow the
// canonical rollup, and a rebuild reuses the same rule.
//
// Returns how many stored labels the rule now covers.
func MergeE(db *sql.DB, labels []string, into string) (int, error) {
	target := Pretty(strings.TrimSpace(into))
	if target == "" {
		return 0, nil
	}
	counts, err := store.LabelCounts(db)
	if err != nil {
		return 0, err
	}
	path := AliasPath()
	covered := 0
	err = withAliasWriteLock(path, func() error {
		raw, rules, _, err := readAliasFile(path)
		if err != nil {
			return err
		}
		changed := false
		seen := map[string]bool{}
		for _, label := range labels {
			label = strings.TrimSpace(label)
			if label == "" {
				continue
			}
			canon := Canonical(label, false)
			if Fold(canon) == Fold(target) {
				continue // already there: nothing to move, nothing worth remembering
			}
			key := Fold(label)
			if seen[key] {
				continue
			}
			seen[key] = true
			rules = upsertAliasRule(rules, label, target)
			changed = true
			keys := map[string]bool{
				Fold(canon):                  true,
				Fold(target):                 true,
				Fold(Canonical(label, true)): true,
			}
			for _, row := range counts {
				if keys[Fold(row.Label)] {
					covered++
				}
			}
		}
		if !changed {
			return nil
		}
		raw["aliases"] = rules
		if err := writeAliasFile(path, raw); err != nil {
			return err
		}
		ResetCache()
		return nil
	})
	if err != nil {
		return 0, err
	}
	return covered, nil
}
