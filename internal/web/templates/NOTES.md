# Go web templates (`internal/web/templates`)

These are the ported versions of the 17 Jinja templates from `spica/templates/`.
The static assets in `../static` are an untouched copy of `spica/static/`.

Everything is plain `html/template` with contextual autoescaping. No
`text/template` and no `template.HTML` are used; handlers must not wrap user data
in `template.HTML`.

## Parsing / executing

The base layout is `base.html` and defines blocks `title`, `favicon`, `head`,
`main_class`, `nav` (default admin navigation) and `body`. Page files define
those blocks and a template named after their own filename which invokes
`base.html`.

**Important:** every page overrides the same block names (`title`, `body`, ...).
Do **not** `ParseFS` all page files into one shared template set; parse
`base.html` + `_*.html` once, then `Clone()` the base set per full page and parse
that one page file into the clone. Partials all have unique names and can be
executed directly from the base set.

```go
import (
    "embed"
    "html/template"
)

//go:embed templates/*.html
var templateFS embed.FS

var funcs = template.FuncMap{
    // see "Required FuncMap" below
}

var baseTpl = template.Must(
    template.New("base.html").Funcs(funcs).ParseFS(
        templateFS, "templates/base.html", "templates/_*.html",
    ),
)

// Cache these at startup (one clone per full page).
func loadPage(name string) *template.Template {
    t := template.Must(baseTpl.Clone())
    return template.Must(t.ParseFS(templateFS, "templates/"+name))
}
```

Pages: `station.html`, `login.html`, `admin_stations.html`, `admin_genres.html`,
`admin_jobs.html`, `admin_station.html`, `admin_settings.html`.

Usage:

```go
pages["station.html"].ExecuteTemplate(w, "station.html", data) // or "base.html"
```

The per-page clone also contains all partials, so it can render both full pages
and fragments. Direct fragment routes (`/s/{id}/body`, `/s/{id}/live`,
`/s/{id}/history`, `/admin/jobs`, `/admin/.../artists`, `/admin/genres/tracks`,
etc.) can execute on `baseTpl` directly:

```go
baseTpl.ExecuteTemplate(w, "_station_body.html", stationContext)
baseTpl.ExecuteTemplate(w, "_station_artists.html", artistPage)
```

`base.html` also has a `"base"` alias template. Executing `"base.html"`/`"base"`
on a page clone renders that page's overrides.

`templates/*.html` is embeddable from the parent package (`internal/web`) with
`//go:embed templates/*.html` and `//go:embed static/*`.

## View data conventions

Use `map[string]any` for the root context and nested view objects, with the
lowercase Python key names (`snake_case`). Go structs with exported fields
(`ID`, `Name`) will **not** match `.station.id` / `.station.name`; normalize
rows/stations into maps (or define your own view maps) before executing.

Numbers should be Go `int` (except coverage percentages / scores / temperatures
which are `float64`; `int` also works where only `printf3`/`comma` render them).
Booleans should be Go `bool`. Absent optional map keys behave as `nil`/false in
conditionals; `get` supplies Python `.get(...)` defaults. Scores `0.0` are
distinct from `nil` (the templates check `ne .score nil` / `ne .post nil`, so
scores must stay `float64` or `nil`, not `int`-vs-nil aliases).

Base/page context keys:

- `here` (string): request path, used by `base.html` to detect `/admin` area
  and highlight the active admin nav link. Required by every page template.
- `query` (`map[string]string`): request query parameters, used by
  `admin_stations.html` (`deleted`, `error`) and `admin_station.html`
  (`error`, `saved`). Safe to omit/empty for other pages.
- `thumb` is baked into `_history_row.html` as literal `96` (Python global
  `THUMB_SIZE`); `hero` is not referenced by any template.

## Template names, keys, and shapes

### `base.html` (layout + `base` alias)

- Keys: `here` string. `nav` block computes admin area from `here`; active links
  use `hasPrefix`; `/admin/login` hides the nav (`hasSuffix "/login"`).
- Blocks overridden by pages: `title`, `favicon`, `head`, `main_class`, `body`.

### `station.html`

- Extends base. Keys: `station`, `stations`, `now`, `labels`, `history`,
  `og_description`, `og_url`, `og_image`, `here` (and optional `query`,`pool`).
- `station`: `{id, name, stream_set []string}`.
- `stations`: `[]station`.
- `now`: `{listeners int, artist, song, title, queued, source_label, track_id,
  album_id, cover_tag}` (empty strings/nil/0 allowed).
- `labels`: `map[string]string` codec → label (`audio.CodecLabel` style).
- `history`: `[]historyItem` (see `_history_row.html`).
- `og_image`: may be empty string/nil.

### `_station_body.html`

- Keys: `station`, `stations`, `now`, `labels`, `history` (same shapes as
  `station.html`). `pool` is unused by the template.
- Stream format radios only render when `len(station.stream_set) > 1`; first
  codec gets `checked`; label looked up with `index labels codec`.
- Uses `add` for 1-based preset numbering (`printf "%02d"`).

### `_live.html` / `_now.html`

- Keys: `now` only (same `now` shape as above).
- `_live.html` includes `_now.html` and emits `<div data-track="{{now.track_id}}" hidden>`.
- Cover URL is `/art/<album_id>?v=<cover_tag>` when `now.album_id` is truthy,
  else `""` (set as `$cover` inside the template).

### `_history.html` / `_history_row.html`

- `_history.html` keys: `history []historyItem`. Empty/missing → empty-state.
- It invokes `_history_row.html` with `.` set to each item.
- `_history_row.html` item keys: `current bool`, `stamp string` (UTC stamp,
  optional), `clock string` (optional), `album_id string`, `cover_tag string`,
  `artist string`, `title string`, `source string` (already display label,
  e.g. "Pick"/"Rotation").

### `_jobs.html`

- Keys: `jobs []job`, optional `error string`.
- Job keys: `label`, `kind`, `status`, `note` (string), `total` int, `done` int,
  `finished_iso` string, `took` string. `note` wins over `done/total`, `done`/
  `total` use `comma` thousands formatting; em dash fallbacks match Python.

### `_saved.html`

- Keys: `message string` (extra keys such as `station_id` are ignored).

### `_genre_tracks.html`

- Keys:
  - `labels []string` (selected/expanded labels; empty/nil → prompt).
  - `all_labels []string` (for hand-assign select).
  - `tracks []track` where track = `{id, artist, album, title, genres []string}`.
  - `total int`, `albums int`.
- `tracks` uses `join " · " .genres`; footer shows when `total > len(tracks)`.

### `_station_artists.html`

- Keys (flat when executed directly):
  - `items []{name string, tracks int}`
  - `page int`, `pages int`, `station_id string`, `q string`.
- `admin_station.html` includes this with `.station_artists_page` as dot, so
  `station_artists_page` must be this same flat shape (it already includes
  `station_id`, `items`, `page`, `pages`, `q`; `total` is optional/unused).
- `q` is processed with `urlencode`; previous/next URLs use `sub`/`add`.

### `admin_genres.html`

- Keys:
  - `msg string` (optional)
  - `counts`: `[]{label string, tracks int, albums int, members []{label string, tracks int}}`
  - `operator map[string]string` (`source → target`; iteration order is Go's
    sorted map order, unlike Python insertion order)
  - `untagged int`, `total_tracks int`
  - `builtin_count` is not used by the template.
- `comma` formats member/track/album counts; some raw counts print as integers
  where Python did (`counts` in explore list, `len counts`, etc.).

### `admin_jobs.html`

- The old `admin_library.html` page, renamed Jobs.

- Keys:
  - `coverage`:
    - `genres`: `{percent number, known int, total int}`
    - `years`: `{percent number, known int, total int, fallback int, unknown int}`
    - `popularity`: `{percent number, known int, total int}`
    - `analysis` (optional map; truthy only when present): `{features:
      {percent, known, total}, embeddings (optional): {percent}}`
  - `coverage_floor` int, `analysis_enabled bool`
  - `jobs []job` (same shape as `_jobs.html`)
  - `index_tracks` int, `library_scan string`, `library_error string`,
    `check_minutes int`
  - `library_tracks` is accepted but not rendered (matches Python template).
- Percentages are inserted as text and in inline CSS `width: <percent>%`.

### `_station_queue.html`

- Included by `admin_station.html`'s Queue tab; reads `.queue` (one view). The
  view shape is the old `admin_queue.html` view:
  - `station`: `{id, name}`
  - `now`: `{artist, song, title, album, year}`
  - `next`: `{artist, title, album, year}`
  - `listeners int`, `present_reason string`
  - `directive map|nil`: active pick directive `{kind, direction, label, remaining,
    reference, reference_id}` from `stationQueueView`; `nil` when none
  - `stick_picks int`: number of picks a directive applies for (`picker.ContextSize`)
  - `control_message`, `control_error` strings (optional, set by
    `POST /admin/stations/{id}/control` fragment responses)
  - `picks []pick`:
    - `at`, `t`, `id`, `title`, `artist`, `year` (display strings/ints),
      `why`, `strategy` strings
    - `score`, `post`, `ceiling`: `float64` or `nil` (0.0 is not nil; render with
      `printf3`; `ceiling` nil falls back to `0.0`)
    - `penalty_detail map[string]float64` (iterated sorted by Go; optional/empty)
    - `year_escape bool`, `style_escape bool`, `artist_rank int|nil`, `penalties []string`
    - `top []{id, score float64, raw float64|nil, artist, title, year}`
      (`raw`/`year` accessed via `get`, so keys may be absent/nil; a candidate is
      marked `picked` when `id` matches the pick's `id`).
- `p.strategy in ("topk","argmax")` is `eqAny`; `p.score is not none` is
  `ne .score nil`.

### `admin_station.html`

- Keys:
  - `item` station record map (see fields below)
  - `preview`: `{tracks int, artists int, albums int, years [2]int|[]int}`
  - `active_tab string`, `queue map` (see `_station_queue.html`)
    (index 0/1; if index 0 is 0/falsy the year range is omitted)
  - `all_labels`: `[]{label string, n int}` — **Go adaptation**: the Python
    context holds `(label, count)` tuples, which Go templates cannot unpack;
    handlers must pass a slice of maps with `label` and `n` keys (used in the
    Play/Never play genre checkboxes).
  - `all_artists []string`
  - `station_artists_page` flat shape for `_station_artists.html`
    (`station_id`, `items`, `page`, `pages`, `q`)
  - `codecs []string` (e.g. `["mp3","opus","flac"]`)
  - `labels map[string]string`, `extensions map[string]string`
  - `base string`, `logo_tag string`
  - `query map[string]string` (`error`, `saved`)
  - `station` is passed by Python but the template uses `item` (and `item.id`).
- `item` fields:
  - `id`, `name` (required)
  - `tagline`, `language`, `country` (strings; missing treated as `""`)
  - `tags []string`
  - `include_genres`, `exclude_genres`, `include_artists`, `exclude_artists`
    `[]string` (nil-safe via `contains`)
  - `pick_mode string` (`nil`/empty/"topk" selects topk, "argmax" selects argmax)
  - `pick_k int` (0/missing → 16), `pick_temperature float64` (0/missing → 0.5)
  - `always_pick bool` (missing → **true** via `get .item "always_pick" true`)
  - `penalize_artist`, `prevent_style_anchoring`, `penalize_transition`,
    `weight_artists_by_catalog` bool
  - `year_from`, `year_to` int|nil (empty rendered as `""`)
  - `min_duration`, `max_duration`, `min_popularity`, `max_popularity`
    int|nil; `nil` renders `""`, `0` renders `"0"` (no `with`/truthiness
    shortcut).
  - `streams []string`; empty/nil defaults to `["mp3"]` checked.
  - `logo` string (non-empty shows Remove button via `get .item "logo"`).
- Forms/JS hooks preserved: `data-multiselect`, stream/delete forms,
  `/static/multiselect.js`, `/static/station-library.js`, `/static/station-tabs.js`.
- Tabs: `.active_tab` picks the visible panel (`general`, `tracks`, `picker`,
  `queue`). The form wraps the editable panels; the Queue panel, logo and delete
  forms live outside it, so Queue controls never submit station fields. Queue
  pick-control buttons use `hx-post="/admin/stations/{id}/control"` with
  `hx-vals` for `skip`, `energy` (`direction` up/down), `style` and `clear`,
  targeting `#queue-view`; that view polls `/admin/stations/{id}/queue`.

### `admin_stations.html` / `_station_list.html`

- Keys: `items []station`, optional `query map[string]string` (`deleted`, `copied`,
  `error`).
- Station rows include `{id, name, tagline, logo_tag, copy_name, copy_id, on_air,
  listeners, now, tracks, artists, albums, streams, rules, picker}` plus optional
  `directive` (`{kind, direction, label, remaining, reference, reference_id}`) and
  `control_message` / `control_error` for the pick-control feedback. The list
  partial renders the `#station-list` wrapper and its card controls target it
  with `hx-post="/admin/stations/{id}/control"` and `surface=list`.
- The Copy button submits a hidden form (`data-copy-open`,
  `data-copy-name`, `data-copy-id`) to `/admin/stations/{id}/copy`. The page's
  copy dialog intercepts that submit to let the operator name the copy; without
  JavaScript the form posts directly and the server derives the name and id.

### `login.html`

- Keys: `error string`, `here` (for base nav hiding; `/admin/login`).

## Required FuncMap

```go
func comma(v any) string
// Thousands-separated integer string, e.g. 1234567 -> "1,234,567".
// Accept int/int64/float64 (whole numbers).

func join(sep string, items any) string
// Join a slice of strings ([]string or []any) with sep. nil/empty -> "".

func urlencode(s string) string
// Query-component escaping with spaces as %20 (Python/Jinja urlencode):
// strings.ReplaceAll(url.QueryEscape(s), "+", "%20").

func replace(s, old, new string) string      // strings.ReplaceAll
func slice16(s string) string                // first 16 runes/bytes (ASCII timestamps)
func add(a, b int) int                        // used for 1-based index/page+1
func sub(a, b int) int                        // page-1
func hasPrefix(s, prefix string) bool         // strings.HasPrefix (base nav)
func hasSuffix(s, suffix string) bool         // strings.HasSuffix (login detection)

func contains(list any, item any) bool
// Membership test for []string/[]any; nil -> false.
// Handles numeric int/int64/float64 equality too.

func eqAny(v any, opts ...any) bool
// True if v equals any opt; must support nil == nil for missing item.pick_mode.

func get(m map[string]any, key string, fallback ...any) any
// Python dict.get: returns m[key] if present (even if nil/false), else fallback
// (or nil when no fallback). Called with map[string]any, e.g.:
//   get .item "always_pick" true
//   get .c "raw"
//   get .item "tagline" ""

func printf3(v any) string
// fmt.Sprintf("%.3f", numeric(v)); nil -> "0.000"; accepts int/int64/float64.
// (Used instead of Go printf on score values so nil/int inputs are safe.)
```

Go built-ins used directly: `len`, `index`, `printf` (for `%02d`), `and`,
`or`, `not`, `eq`, `ne`, `lt`, `gt`. `or .now.song .now.title "Off air"` and
`or .item.pick_k 16` rely on Go's `or` returning the first truthy argument or
the last argument.

### Reference `eqAny` / `get` behavior notes

- Missing map keys evaluate to `nil`; `ne .item.min_duration nil` is true for
  `0`, so optional numeric fields distinguish nil from zero correctly.
- In `get`, a key that exists with value `nil` must return `nil` (not the
  fallback); only a missing key returns the fallback. This matches Python
  `.get(key, default)`.
- Scores/post/ceiling use `ne .score nil`, so handler maps must contain `nil`
  or a `float64` (including `0.0`).

## Porting notes / intentional differences

- Jinja `{% include %}` calls become `{{template "..." .}}` (or explicit
  data for `_station_artists.html`).
- Jinja `loop.index`/`loop.first`/`loop.last` become `add $i 1` / `$i == 0` /
  `add $i 1 < len`.
- Jinja `{% set %}` becomes Go `$x := ...` / `$x = ...`; inline script blocks
  are byte-for-byte unchanged (verified against `spica/templates`).
- Map iteration (`operator`, `penalty_detail`) is sorted by key in Go instead
  of Python insertion order.
- All HTML ids, classes, `hx-*` attributes, forms, input names, script URLs and
  `data-*` hooks match the Jinja templates; whitespace differs slightly.
- Static JS/CSS/HTML assets in `../static` are copied unchanged from
  `spica/static`.
