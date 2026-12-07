# Spica frontend — design direction (handoff brief)

Status: **implemented** on `feat-radio-face`. This document is the contract the frontend
pass was built against; §12 records where the implementation had to leave the sketch.
Everything under "Implementer latitude" is yours to tune. Snippets are starting points,
not final code — adapt them to the existing class/DOM contract in §8.

Companion artifacts: the reference photo used for sampling is cached at
`/tmp/opencode/spica-st600.jpg` (ephemeral; re-download from §1 if gone). Palette hexes
below were sampled from that photo and from `spica/static/logo-300.png` /
`spica/static/spica.svg`, not invented.

---

## 1. The reference object

Spica is named after the **Spica Transistor Six (ST-600)** — Sanritsu Electric Co.
(Japan), sold in Argentina from the late 1950s through the 60s, later also assembled
locally by NIVIKO S.A. It is one of the four canonical Argentine portable radios
(alongside the Noblex Carina, Noblex 7 Mares and Tonomac Platino). The cultural object
is: *a small rectangular transistor radio in a brown leather carry case with visible
stitching and a leather handle, carried to the train, the sidewalk and the football
match.* The bare object (case off) is what the UI should quote.

### What the object looks like (visual vocabulary to quote)

From the front-view photo (radiomuseum image 1433091):

- **Cabinet:** ivory/neutral-warm plastic, rounded rectangle, slightly wedged; soft
  plastic shading, no hard speculars.
- **Faceplate:** gold/brass anodized metal panel inset in the cabinet, occupying most
  of the front.
- **Grille (left ~55%):** fine *horizontal* brass ribs over a **red backing**; outline
  is a D-shape — straight-ish left edge, big semicircular right edge. The red reads
  *through* the ribs. This is the single strongest color gesture on the object.
- **Dial (right ~45%):** circular, brass bezel, ivory face, **condensed black
  numerals** (5.5…16, ×100 kHz), tick marks, **red concentric bullseye at center**,
  thin **red needle** pivoting at center, brand name in spaced caps at the dial's foot.
- **Chin:** embossed spaced caps `TRANSISTOR SIX` in the ivory plastic below the plate.
- **Controls:** slide switch and knob on the *top edge* of the cabinet (period-correct
  control grammar: slide switches and rotary knobs, not pills and dropdowns).
- **Case variant:** brown leather, contrast stitching, leather handle and earphone
  pouch. (Context only — see locked decision: no leather in the UI.)

Dial pointer variants shipped as arrows, 5-point and 3-point stars (radiomuseum notes).
The repo's four-point star (`spica.svg`, `logo-300.png`) is in that family — **the
existing logo is the style anchor**: flat illustration, subtle grain, brass ramp,
signal red. Match its rendering language, not a photograph.

### Sources

| ref | url | what to look at |
|---|---|---|
| Model page + 60 photos | https://www.radiomuseum.org/r/sanritz_spica_st600st_60.html | front gold version (image id 1433091), as-found (347817), leather case (1132240), dial variants |
| Direct front photo | https://www.radiomuseum.org/images/radio/sanritsu_elec/spica_st600_1433091.jpg | grille D-shape, rib pitch, bullseye, needle, chin caps |
| Cultural context (ES) | https://www.elsuplemento.com/mega/sumario/nostalgia/spica | leather case, handle, how it was carried/used |
| The Argentine podium (ES) | https://vintaradio.com/la-noblex-7-mares-una-transoceanica-first-class | Spica vs Carina vs 7 Mares; stitched leather, metal fronts |
| Variant history | https://antiqueradios.com/forums/viewtopic.php?t=63641 | ST-600/ST-608, dial star/arrow variants, Super 7 grille |
| In-repo anchor | `spica/static/spica.svg`, `spica/static/logo-300.png` | brass gradient stops (`#f3dda8 → #c8a462 → #6b4b1f`), red stops (`#c2402f → #a3221c → #7a1611`), grain |

Do not commit downloaded photos to the repo (member-uploaded, rights unclear); cite URLs.

---

## 2. Current-state audit (why it reads unfinished / 90s)

Evidence, so the implementer knows what is being replaced and why:

1. **Hard cuts everywhere.** `spica/templates/_station_body.html` swaps
   `hx-swap="outerHTML"` / `innerHTML` with no `transition:true`. The vendored
   `htmx.min.js` is **2.0.4 and already contains View Transitions support**
   (`startViewTransition` present in the bundle) — unused. Cover pops, play button is
   destroyed/re-wired, ledger re-renders at a new height and the page jumps.
2. **Admin is a multi-page 1998 app.** `base.html:28-32` nav links are plain `<a href>`:
   full reload, scroll reset, background flash. htmx exists only on the listener page.
3. **Motion vocabulary = one blinking pill + six 4px bars.** Every other state change
   teleports. Modern feel comes from state *transitions*, not from a framework.
4. **CSS is archaeology.** `spica/static/style.css`:
   - `--cream` used at line 251 (`.format select`) but **never defined** → color silently
     falls back; the fmt select renders wrong today.
   - lines 42–51: dead aliases (`--surface`, `--cream-on-dark`, …) from an older theme.
   - `.hero-art.noart` styled three times (≈170, 651, 679); `.info .song.quiet` twice;
     a whole patch layer "refinements after the first look" from line 644.
   - Result: components from different eras of one file disagree → "uncommitted".
5. **Palette is not the object's.** Primary is terracotta/leather `#bf5c35`, which
   appears nowhere on the radio. The leather topbar is the only skeuomorphic gesture
   and connects to nothing below it; below it are generic underline tabs and cards.
6. **Type voice is admin-tool, not instrument.** Three system families; mono micro-caps
   as the identity voice; nothing echoes the dial's condensed numerals or the embossed
   spaced caps.
7. **Composition ignores the object.** Centered square cover + underline tabs = generic
   streaming page. The object's grammar (grille left / dial right / switches on the
   edge / chin caps) is unused.

The 90s feel is **not htmx**. htmx stays (server fragments, no SPA, no build step).
What is missing is a continuity layer (§6) and a committed visual language (§3–5).

---

## 3. Locked decisions

1. **Full radio face** on the listener page: the page *is* the object (grille, dial,
   needle, preset keys, slide switches, chin caps). Not a reskin of the current layout.
2. **Warm light wall** backdrop (not a dark room). Contrast comes from brass, red, ink
   and cabinet shadow — not from a dark background. One light theme across the site.
3. **Flat-illustration rendering**, matching `logo-300.png`: soft gradients + grain,
   no photoreal leather/stitching/speculars. No leather topbar band.
4. **htmx stays**; add View Transitions + boost (§6). No SPA, no framework, no build
   step, no CDN (fonts self-hosted like htmx is vendored).
   **Version pin (owner decision 2026-12-06): migrate vendored htmx 2.0.4 → 4.0.2 as
   the first commit of the frontend pass**, before the visual work. Provenance:
   https://github.com/bigskysoftware/htmx/releases/download/v4.0.2/htmx.min.js
   (37,477 bytes, sha256 `fd25ba3fe5e44768756f23862a6daa4f928192199a121e825e882e719bc8aabd`).
   No `htmx-2-compat` shim: the migration surface here is two event listeners and a
   small inheritance audit — do it properly. Run the official checker first:
   `npx htmx.org@4.0.2 upgrade-check -- ./spica` (covers .html and .js).
   Migration locks:
   - player.js events rename: `htmx:afterSwap` → `htmx:after:swap`,
     `htmx:afterSettle` → `htmx:after:settle`. `htmx.trigger()` still exists in 4.
   - Inheritance is explicit: every hoisted attribute in §6's boost snippet carries
     `:inherited`. Audit templates for other hoisted `hx-*` (checker flags them).
   - Restore 2.x error behavior for this pass: `htmx.config.noSwap = [204, 304, '4xx', '5xx']`
     (admin refusals stay flashes/redirects; error-as-fragment is a later improvement).
   - `every 5s [cond]` polling filters work again since 4.0.1 (4.0.0 broke them — our
     exact pattern); smoke-test visibility-gated polling on 4.0.2.
   - 4.x gives us morph in core (`innerMorph`/`outerMorph`), which §6 now uses.
   **No CSS library exists and none may be added**: `style.css` is hand-written, there
   is no package.json/build/CDN. A framework would fight the bespoke object design and
   break the no-build-step decision.
5. **Admin console shares tokens/type/components but stays utilitarian.** No cabinet
   metaphor where people work. Tables stay tables.
6. **Palette/type per §4–5**, with the measured contrast ratios as hard floors
   (≥4.5:1 for body text, ≥3:1 for large text).
7. **Round cover in the dial bullseye** is the hero art; the ledger keeps square thumbs.
   Off-air shows the star (`spica.svg` geometry) in the bullseye.
8. Rewrite `style.css` as **one committed layer**: delete the alias block, the patch
   layer, and all duplicate rules. No new patch sections appended later.

### Implementer latitude

Exact wall hue within ±10 of the given hex; needle arc degrees; rib pitch; ledger thumb
size; whether volume is a recessed slot slider (preferred, keeps `input[type=range]`)
or a rotary knob (only if keyboard/AT behavior stays correct); micro-timings within the
ranges in §7.

---

## 4. Tokens (measured)

Sampled provenance: logo quantized dominant colors = red `#af0f0b`, brass ramp
`#885d32 / #caa065 / #edd29e / #f3dcad`, maroon shade `#4b150a`; photo neutral ivory
cluster `#dbd5ca` (cabinet + dial face). Wall is chosen (not sampled) to sit one value
step below the cabinet so the object separates on a light page.

Contrast ratios (computed, WCAG 2.1):

```
ink   #241a12 on ivory #f2ecdf  14.49     soft  #5f5140 on ivory   6.52
red   #af0f0b on ivory          6.16     brass_ink #6b4b1f on ivory 6.73
ivory on red                    6.16     ivory on brass_deep       4.88
ink   on wall                  11.97     red on wall               5.09
brass_ink on wall               5.56     red_lit #c64f3d on ivory  3.89  (large text / graphics ONLY)
```

Snippet — replace the whole `:root` block (keep `--noise` as-is, it is good):

```css
:root {
  color-scheme: light;
  /* wall + cabinet */
  --wall:        #e3d7bf;   /* warm plaster, one value step under the cabinet */
  --wall-hi:     #ece2cd;   /* top of the wall gradient */
  --ivory:       #f2ecdf;   /* cabinet plastic, dial face, cards */
  --ivory-2:     #faf6ec;   /* lit ivory: key tops, card highlights */
  --ivory-3:     #e6ddc9;   /* recessed ivory: slots, wells, table zebra */
  /* ink */
  --ink:         #241a12;
  --soft:        #5f5140;   /* secondary text (6.5:1 on ivory) */
  --faint:       #8a7a63;   /* decorative only, never body text */
  /* brass ramp (from spica.svg / logo) */
  --brass:       #caa065;
  --brass-lit:   #edd29e;
  --brass-deep:  #885d32;
  --brass-ink:   #6b4b1f;   /* brass AS TEXT on ivory (6.7:1) */
  /* signal red — the only accent */
  --red:         #af0f0b;
  --red-lit:     #c64f3d;   /* large text / graphics only (3.9:1) */
  --maroon:      #4b150a;   /* red shade, edges, off-state lamp */
  /* hairlines */
  --line:        rgba(36, 26, 18, .16);
  --line-soft:   rgba(36, 26, 18, .08);
  --brass-line:  rgba(136, 93, 50, .35);
  /* type */
  --display: "Oswald", "Arial Narrow", system-ui, sans-serif;  /* self-hosted, §5 */
  --sans: system-ui, -apple-system, "Segoe UI", Roboto, "Helvetica Neue", Arial, sans-serif;
  --mono: ui-monospace, SFMono-Regular, "SF Mono", Menlo, Consolas, "Liberation Mono", monospace;
  /* shape */
  --r-cabinet: 22px;
  --r-plate: 14px;
  --r-key: 7px;
  /* object shadows: one contact + one ambient, always warm */
  --shadow-object: 0 1px 2px rgba(75, 21, 10, .18), 0 18px 40px rgba(75, 21, 10, .16);
  --shadow-key: 0 1px 0 rgba(75, 21, 10, .22), inset 0 1px 0 rgba(255, 252, 244, .8);
  --noise: url("data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' width='160' height='160'%3E%3Cfilter id='n'%3E%3CfeTurbulence type='fractalNoise' baseFrequency='0.9' numOctaves='2' stitchTiles='stitch'/%3E%3CfeColorMatrix type='saturate' values='0'/%3E%3C/filter%3E%3Crect width='160' height='160' filter='url(%23n)' opacity='0.5'/%3E%3C/svg%3E");
}
```

Rules of use: **red is a signal, never a surface** (needle, lamp, live pill, danger,
grille backing). Brass is metal: plate, bezel, ribs, hairlines, slot tracks — never a
text color except `--brass-ink`. Ivory is every surface. `--red-lit` and `--faint`
must never carry body text.

---

## 5. Typography

One self-hosted display face carries the identity; system sans carries utility; mono
is demoted to tabular data only (ledger clocks, scores, slugs).

- **Display: Oswald** (OFL; Alternate Gothic lineage — the condensed grotesque of
  mid-century dial numerals and signage). Variable weight 400–600, latin subset.
  Alternate if Oswald feels too web-default: Barlow Condensed (OFL). Pick one, commit.
- Usage map:
  - dial numerals + preset numbers: Oswald 500, tabular figures
  - labels / artist / admin h2-h3 / nav: Oswald 600 uppercase, letter-spacing .14–.3em
  - song title: Oswald 600, sentence case, `clamp(1.5rem, 3vw, 2.3rem)`
  - chin wordmark: Oswald 500 uppercase .34em (the `TRANSISTOR SIX` emboss)
  - body, buttons, forms, tables: `--sans`
  - clocks/scores/slug: `--mono` (data only, never the identity voice)

Self-host snippet (no CDN at runtime; same philosophy as vendored htmx):

```sh
# variable woff2, latin subset
curl -sA "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0 Safari/537.36" \
  "https://fonts.googleapis.com/css2?family=Oswald:wght@400..600&display=swap"
# → copy the latin woff2 URL from the response, then:
curl -o spica/static/oswald-latin.woff2 "<that url>"
curl -o spica/static/OFL.txt https://raw.githubusercontent.com/google/fonts/main/ofl/oswald/OFL.txt
```

```css
@font-face {
  font-family: "Oswald";
  src: url("/static/oswald-latin.woff2") format("woff2");
  font-weight: 400 600;
  font-style: normal;
  font-display: swap;
}
```

---

## 6. Continuity layer (the actual 90s fix)

htmx 2.0.4 ships View Transitions. Use them; add persistent identity so swaps read as
one instrument changing state, not a document being replaced.

1. **Morph first, view transitions second.** On htmx 4 the DOM survives swaps, so
   most continuity is plain CSS on persisting nodes; VT is only for content that
   truly replaces (cover image, song title, admin pages).
   - Preset keys: `hx-swap="outerMorph"` on `#station`. The player bar, dial, needle
     and grille nodes persist → the needle sweep is a CSS transition on a live node
     (no VT group needed), and player.js never re-wires (`dataset.wired` survives).
   - `#live`: `hx-swap="innerMorph transition:true"` with named groups for the cover
     and song (below).
   - `#hist`: `hx-swap="innerMorph"` — rows diff in place; only inserted rows are new
     nodes, so a CSS entrance animation runs once per new row, never per poll.
   - Mark `.fmt` and `.volume` with `hx-morph-skip` so the listener's chosen format
     and volume survive station switches (an improvement over today's reset). Verify
     skip semantics on 4.0.2; if they differ, restore both from player state in
     `init()` instead.

```css
.dial .cover   { view-transition-name: cover; }
.now .song     { view-transition-name: song; }
::view-transition-old(cover), ::view-transition-new(cover) { animation-duration: .28s; }
::view-transition-old(song),  ::view-transition-new(song)  { animation-duration: .2s; }
@media (prefers-reduced-motion: reduce) {
  *, *::before, *::after { transition-duration: .01ms !important; animation-duration: .01ms !important; }
  ::view-transition-group(*), ::view-transition-old(*), ::view-transition-new(*) { animation: none !important; }
}
```

2. **Listener swaps** (`_station_body.html`, `#live`, `#hist`): per item 1 —
   `outerMorph` / `innerMorph transition:true` / `innerMorph`. No `transition:true` on
   the station morph itself: persisting nodes should transition, not crossfade.
3. **Admin navigation without reloads, without killing the audio element.**
   The `<audio id="stream">` lives in `base.html` *outside* `main.shell` — keep it that
   way. Boost only inside the shell, selecting the shell:

```html
{# admin pages only (block in base.html or the admin template).
   htmx 4: inheritance is explicit — every hoisted attribute needs :inherited. #}
<main class="shell" hx-boost:inherited="true" hx-target:inherited="main.shell"
      hx-select:inherited="main.shell" hx-swap:inherited="innerHTML transition:true"
      hx-push-url:inherited="true">
```

   Nav links inherit boost from the shell if moved inside it, or carry the same
   attributes on `nav.sitenav`. Never put `hx-boost` on `<body>`: the default body
   swap would destroy `#stream` and the player state.
4. **Stable slots** so 5s/60s polls never shift layout:
   `#live { min-height: 19rem; }` (desktop; tune to the new now-block),
   `#hist { min-height: 24rem; }`, `.now .song { min-height: 2.6em; }`.
5. **Ledger freshness, not ledger flicker.** With `innerMorph`, existing rows are
   untouched and only genuinely new rows are inserted, so a plain entrance animation
   on the row runs once per new row: `.ledger li { animation: row-in .25s both; }`
   with `@keyframes row-in { from { opacity: 0; transform: translateY(4px); } }`.
   No `.fresh` class bookkeeping needed (that was the 2.x destroy-recreate workaround).
6. **Press states everywhere**: keys/buttons `:active { transform: translateY(1px); }`
   plus shadow loss; `:focus-visible { outline: 2px solid var(--red); outline-offset: 2px; }`.
7. Fallback: browsers without View Transitions (Firefox at time of writing) get today's
   instant swap. No polyfill.

---

## 7. Composition + motion spec (listener page)

```
 wall (--wall, subtle vertical gradient + grain)
 ┌──────────────────────────────────────────────────────────┐
 │ cabinet  (ivory, --r-cabinet, plastic shading, shadow)   │
 │  ┌────────────────────────────────────────────────────┐  │
 │  │ brass faceplate (--r-plate, brass ramp + grain)    │  │
 │  │  ┌──────────────────┐    ┌──────────────────┐      │  │
 │  │  │ GRILLE           │    │ DIAL             │      │  │
 │  │  │ horizontal ribs  │    │ brass bezel      │      │  │
 │  │  │ over red backing │    │ ivory face,ticks │      │  │
 │  │  │ D-shape; backlight│   │ numerals=presets │      │  │
 │  │  │ = audio level    │    │ round cover in   │      │  │
 │  │  │                  │    │ red bullseye +   │      │  │
 │  │  │                  │    │ red needle       │      │  │
 │  │  └──────────────────┘    └──────────────────┘      │  │
 │  │  [1 EVERYTHING] [2 …] [3 …]   ← preset keys row    │  │
 │  └────────────────────────────────────────────────────┘  │
 │  chin: (●play)   S P I C A · TRANSISTOR SIX   [fmt][vol] │
 └──────────────────────────────────────────────────────────┘
 now-label:  ARTIST IN CAPS (red) / Song title (Oswald 600) / meta (mono, soft)
 ledger:     printed log on an ivory sheet, square thumbs, tabular clocks
```

- **Cabinet** max-width ≈ 56rem, centered; padding ≈ 1.1rem; ivory with a top-light
  gradient (`--ivory-2 → --ivory → --ivory-3`) and `--shadow-object`.
- **Grille = the level meter.** Replace the six `#vu i` bars. Ribs static; a red
  backlight layer behind them breathes with the smoothed RMS player.js already
  computes. D-shape: `border-radius: 1rem 46% 46% 1rem / 1rem 50% 50% 1rem;`
- **Dial = the station selector.** Needle angle maps preset index across an arc
  (suggest −55°…+55°). Numerals print preset numbers at their angles (Jinja loop);
  tick marks between. Round cover (`object-fit: cover`, circular) inside the red
  bullseye rings; off-air → the four-point star from `spica.svg`. Needle sweeps on
  tune: `outerMorph` keeps the `.dial` node alive, so the CSS transition on `rotate`
  runs on a live node — no view-transition group required.
- **Preset keys** replace the underline tabs: cream rectangular keys, brass hairline,
  preset number + name in Oswald caps; `.is-on` = red lamp dot lit + key slightly
  depressed. Wrap on narrow screens; dial arc recomputes from index either way.
- **fmt = slide switch**, period-correct: segmented radio group (2–3 positions) in a
  recessed ivory slot with a cream slider; labels MP3/OPUS/FLAC printed above in
  Oswald caps. (Replaces `.format select`; see §8 for the player.js contract change.)
- **volume** = recessed brass-slot `input[type=range]` with cream thumb (keep the
  element; restyle track/thumb; update `paint()` colors, §8).
- **play** = 56px round red pushbutton, brass ring, ivory icon; `.is-playing` shows
  stop square; press travel 1px.
- **chin wordmark**: `SPICA` spaced caps + small `TRANSISTOR SIX`, embossed
  (`color: rgba(ink,.28); text-shadow: 0 1px 0 rgba(255,252,244,.7)`).
- **now-label + ledger** below the cabinet as printed paper: ivory sheet, brass
  hairline top, ledger grid keeps current columns (`time | thumb | who | src`).

### Motion table (diegetic: motion is the radio's mechanics)

| event | element | property | timing |
|---|---|---|---|
| tune / preset change | needle | rotate | 600ms cubic-bezier(.2,.8,.2,1) |
| track change | cover | VT crossfade | 280ms ease |
| audio level | grille backlight | opacity .25→1, scaleY .2→1 | rAF, existing smoothing (player.js `level`) |
| go live | lamp / live pill | glow + color | 300ms ease |
| press key/button | key | translateY 1px + shadow | 80ms |
| fmt switch | slider | translateX | 160ms cubic-bezier(.3,.7,.3,1) |
| new ledger row | row | opacity/translateY | 250ms |
| tuning state | dial backlight | soft pulse (replaces blink) | 1.1s steps(2) or sine |

All gated by `prefers-reduced-motion` (§6).

### Snippets

Grille (ribs + backlight level):

```css
.grille {
  position: relative; overflow: hidden;
  border-radius: 1rem 46% 46% 1rem / 1rem 50% 50% 1rem;
  background: var(--maroon);
  box-shadow: inset 0 0 0 1px var(--brass-line), inset 0 2px 8px rgba(75,21,10,.4);
}
.grille::before {              /* red backlight, driven by --level (0..1) */
  content: ""; position: absolute; inset: 0;
  background: radial-gradient(120% 90% at 30% 60%, var(--red-lit), var(--red) 70%);
  opacity: calc(.25 + .75 * var(--level, 0));
  transform: scaleY(calc(.2 + .8 * var(--level, 0)));
  transform-origin: 50% 100%;
}
.grille::after {               /* brass ribs over the backing */
  content: ""; position: absolute; inset: 0;
  background: repeating-linear-gradient(180deg,
    var(--brass) 0 2px, var(--brass-deep) 2px 3px, transparent 3px 6px);
  mix-blend-mode: normal; opacity: .92;
}
```

Dial (HTML skeleton; ticks/numerals via Jinja loop over `stations`):

```html
<div class="dial" style="--needle: {{ needle_deg }}deg">
  <svg class="face" viewBox="0 0 100 100" aria-hidden="true">
    <!-- bezel + face + ticks + preset numerals at their angles -->
  </svg>
  <span class="bullseye">
    {% if cover %}<img class="cover" src="{{ cover }}" alt="">{% else %}
    <svg class="cover star" viewBox="0 0 100 100"><path d="M50 10 L58 42 L90 50 L58 58 L50 90 L42 58 L10 50 L42 42 Z"/></svg>{% endif %}
  </span>
  <span class="needle" aria-hidden="true"></span>
</div>
```

```css
.dial { position: relative; aspect-ratio: 1; border-radius: 50%;
  background: radial-gradient(circle at 35% 30%, var(--ivory-2), var(--ivory) 60%, var(--ivory-3));
  box-shadow: 0 0 0 3px var(--brass), 0 0 0 4px var(--brass-deep), var(--shadow-key); }
.dial .needle { position: absolute; left: 50%; top: 50%; width: 2px; height: 46%;
  background: linear-gradient(var(--red-lit), var(--red)); transform-origin: 50% 0%;
  transform: rotate(var(--needle, 0deg)); translate: -50% 0;
  transition: transform .6s cubic-bezier(.2,.8,.2,1); }
.dial .bullseye { position: absolute; inset: 24%; border-radius: 50%; overflow: hidden;
  box-shadow: 0 0 0 2px var(--red), 0 0 0 5px var(--ivory), 0 0 0 6px var(--red); }
.dial .cover { width: 100%; height: 100%; object-fit: cover; display: block; }
```

Preset key:

```css
.key { position: relative; display: flex; gap: .5rem; align-items: center;
  padding: .5rem .8rem; border-radius: var(--r-key);
  background: linear-gradient(var(--ivory-2), var(--ivory));
  border: 1px solid var(--brass-line); box-shadow: var(--shadow-key);
  font: 600 .78rem/1 var(--display); letter-spacing: .12em; text-transform: uppercase;
  color: var(--soft); cursor: pointer; }
.key .num { font-weight: 500; color: var(--brass-ink); font-variant-numeric: tabular-nums; }
.key::before { content: ""; width: 6px; height: 6px; border-radius: 50%;
  background: var(--maroon); opacity: .35; }        /* lamp, off */
.key.is-on { color: var(--ink); transform: translateY(1px);
  box-shadow: inset 0 1px 3px rgba(75,21,10,.18); }
.key.is-on::before { background: var(--red); opacity: 1;
  box-shadow: 0 0 6px rgba(175,15,11,.7); }          /* lamp, lit */
.key:active { transform: translateY(2px); }
```

Needle angle + grille level (player.js additions; keep everything else):

```js
function setNeedle() {
  const keys = [...document.querySelectorAll(".presets .key")];
  const i = keys.findIndex((k) => k.classList.contains("is-on"));
  const n = Math.max(keys.length - 1, 1);
  const deg = -55 + 110 * (Math.max(i, 0) / n);
  document.querySelector(".dial")?.style.setProperty("--needle", deg.toFixed(1) + "deg");
}
// setArc replacement: one smoothed value onto the grille backlight
function setArc(v) {
  document.querySelector(".grille")?.style.setProperty("--level", Math.max(0, Math.min(1, v)).toFixed(2));
}
```

fmt slide switch (replaces `.format select`):

```html
<fieldset class="fmt" role="radiogroup" aria-label="stream format">
  {% for c in station.stream_set %}
  <label><input type="radio" name="fmt" value="{{ c }}" {% if loop.first %}checked{% endif %}>
    <span>{{ labels[c] }}</span></label>
  {% endfor %}
  <i class="slider" aria-hidden="true"></i>
</fieldset>
```

```js
// chosenStream() replacement
function chosenStream() {
  return document.querySelector('[data-player] input[name="fmt"]:checked')?.value || "";
}
```

(`.fmt` CSS: recessed `--ivory-3` slot, labels in Oswald caps above, `.slider` cream
block translated to the checked index; set `--pos` from JS on change, transition 160ms.)

---

## 8. Implementation contract (do not break these)

- **player.js DOM contract** (currently relied upon): `[data-player]` with
  `data-station/name/start/state`, `.play`, `.pill`, `.volume input`,
  `dataset.ready` / `dataset.wired`, `#vu i` (→ becomes `.grille`), `.format select`
  (→ becomes `input[name=fmt]`). Update `setArc`, `chosenStream`, and the volume
  `paint()` gradient (currently hardcodes cream `rgba(239,228,207,…)` at
  `player.js:279` — repaint for the brass slot: filled `--brass`, rest `--ivory-3`).
  Add `setNeedle()` to `init()`. Keep the presence/beat/relay logic untouched.
- **htmx 4 surface in player.js**: listeners rename to `htmx:after:swap` and
  `htmx:after:settle`; `htmx.trigger()` is unchanged. Set once at startup:
  `htmx.config.noSwap = [204, 304, '4xx', '5xx'];` (2.x error behavior for this pass).
- **Morph consequences**: with `outerMorph` the player bar node persists, so
  `dataset.wired` stays `"1"` and its listeners survive station switches; `init()` on
  `htmx:after:settle` still runs `tuneStation()` / `setNeedle()` against the updated
  `data-station`. Keep the `wireBar()` guard as a no-op safety net (history restore
  swaps body content and produces a fresh bar node).
- **base.html fallback path** (lines 44–63): the 3s no-player fallback replaces
  `[data-player]` with a native `<audio controls>`; keep it working (it queries
  `[data-player]` and `dataset.station`).
- **htmx endpoints unchanged**: `/s/{id}/body|live|history|start|state|hear`,
  `/listen/...`. Fragment template names and Jinja contexts stay; only markup/classes
  inside them change. `#live [data-track]` hidden marker must survive (`_live.html`).
- **Templates**: `base.html`, `_station_body.html`, `_now.html`, `_history*.html`
  restructure freely; admin templates keep structure, restyle via tokens/components.
  Tests assert no markup (verified: no class/markup assertions in `tests/`), but route
  tests render templates — keep contexts identical.
- **Meta**: update `theme-color` to `--wall`; favicon/logo assets unchanged.
- **`hx-preserve` on `<audio id="stream">`** (base.html): any body-level swap — history
  restore in 2.x *or* 4.x, or a mis-scoped boost — replaces the playing element and
  desyncs player.js (which holds a reference to the old node). Preserve it, and verify
  back/forward while playing as part of the smoke test.
- **style.css**: full rewrite, single layer. Delete alias block, patch layer, dupes.
  Admin component classes (`.paper/.panel/.studio/.ledger/.chip/.ms/…`) keep their
  names so admin templates need no edits beyond optional heading markup.
- **No CDN, no build step, no SPA.** Fonts and htmx vendored in `spica/static/`.

## 9. Acceptance checklist

- [ ] Listener page reads as the Spica object at a glance: ivory cabinet, brass plate,
      ribbed grille with red backing, circular dial with needle + round cover, chin caps.
- [ ] Tuning sweeps the needle and crossfades the cover; no hard cut, no layout jump
      on 5s/60s polls; admin nav changes without full reload and without stopping audio.
- [ ] Grille backlight moves with audio; stops at rest; `prefers-reduced-motion` kills
      all of it gracefully.
- [ ] Every text pair meets the §4 ratios; `--red-lit`/`--faint` never carry body text.
- [ ] fmt switch and volume are keyboard-operable with visible focus; play/stop aria
      labels unchanged; fallback `<audio>` path still works with JS disabled/broken.
- [ ] Admin console: same tokens, utilitarian layout, tables intact, no cabinet metaphor.
- [ ] `style.css` has one layer: no undefined vars, no dead aliases, no duplicate rules.
- [ ] Oswald (or chosen alternate) self-hosted with OFL.txt; no runtime CDN requests.
- [ ] htmx 4.0.2 vendored (digest per §3); `upgrade-check` clean; events renamed;
      `noSwap` set; visibility-gated polling filters honored; back/forward while
      playing keeps audio alive (`hx-preserve`).
- [ ] Station switch morphs: player bar node persists (no re-wire), volume and fmt
      survive, needle sweeps on the live node, ledger rows diff without flicker.

## 10. Known tradeoffs (accepted)

- View Transitions unsupported → instant swaps (today's behavior). Acceptable.
- Round cover crop loses square-art detail; dial is the hero, ledger keeps squares.
- Light wall means cabinet separation relies on shadow + brass plate, not value
  contrast against a dark room; keep `--shadow-object` generous.
- Skeuomorphic controls cost some CSS; flat-illustration rendering (not photoreal)
  is the guard against kitsch. If a detail starts looking like a novelty toy, flatten it.

---

## 11. htmx 4 evaluation (researched 2026-12-06)

Sources: four.htmx.org announcement (2026-08-28) + `/docs/whats-new-in-htmx-4/`,
GitHub release notes v4.0.0/4.0.1/4.0.2, InfoQ 2026-09-18.

**What is genuinely good in 4:**
- **Morphing swaps built in** (idiomorph integrated): updates diff the DOM in place,
  preserving focus, scroll, running CSS transitions. Attacks the same problem as our
  continuity layer (ledger/live updates without destroy-recreate). *But reachable on
  2.x as the idiomorph extension.*
- **`<hx-partial>`**: one response, several targets, cleaner than OOB. *Backported to
  2.0.11.*
- **fetch() core**: native streaming (`hx-multipart`), smaller core (≈37 KB min vs
  ≈50 KB for 2.0.4), 60 s default request timeout (2.x could hang forever).
- **Honest history**: back/forward re-fetches from the server instead of restoring a
  localStorage/sessionStorage DOM snapshot. For a live radio page this is the right
  semantics — restored state is what is on air *now*, not a stale snapshot. 4-exclusive.
- **`hx-status` / error swapping**: 4xx/5xx HTML swaps into the target by default, so
  refusals can be hypermedia fragments. 4-exclusive default (configurable both ways).
- **Explicit attribute inheritance (`:inherited`)**: no silent hoisting surprises.
- **Standardized events** (`htmx:phase:action`), **hx-live** bindings, **htmax.js**
  bundle, rewritten SSE/WS, `hx-preload`, `hx-download`, `hx-csp`.
- **Migration tooling**: `npx htmx.org@4 upgrade-check` scans Jinja + JS for old event
  names/inheritance/removed attrs; official upgrade agent skills exist.
- **No EOL pressure either way**: 2.x supported indefinitely; npm `latest` stays 2.x
  until early 2027, 4.x is `next`.

**What it would cost this app:**
- player.js listens to `htmx:afterSwap` / `htmx:afterSettle` → renames (or the
  `htmx-2-compat` shim, whose event-timing fixes were still landing in 4.0.1).
- Inheritance audit of hoisted `hx-target`/`hx-trigger` (small here, nonzero).
- Error-swap default: admin 4xx/5xx HTML would start landing in swap targets unless
  `htmx.config.noSwap = [204, 304, '4xx', '5xx']` or intentional error fragments.
- Young-line churn, concrete: 4.0.0 broke `every Ns [condition]` trigger filters —
  *exactly* our visibility-gated polling pattern — fixed in 4.0.1; a Chrome 124–156
  swap failure fixed only in 4.0.2 (2026-11-18).
- History restore swaps body content in both majors → the `hx-preserve` item in §8
  is required regardless of version.

**Owner decision (2026-12-06): migrate to 4.0.2 now**, as the first commit of the
frontend pass (§3). Accepted rationale: morph-in-core simplifies the continuity layer
(persisting player bar/needle, in-place ledger diffing, format/volume preservation),
honest history suits a live radio page, and the migration surface is contained (two
event listeners, small inheritance audit, official checker). Churn risk accepted with
mitigations: pin 4.0.2 exactly (digest in §3), smoke-test the visibility-gated polling
filters and back/forward-while-playing, keep `noSwap` at 2.x behavior for this pass.

**Migration order (hard rule):** (1) vendor 4.0.2 + config + event renames +
`:inherited` audit + `hx-preserve`; tests and manual smoke against the *old* visual
design. (2) Only then the visual/continuity work of §4–7. Never mix the migration and
the redesign in one commit — if something breaks, you must know which layer did it.
---

## 12. As built (2026-12-07)

The migration landed as its own commit, then the visual pass. Two sketches did not
survive contact with the implementation, and neither changes the direction:

- **Boost is scoped to `nav.sitenav`, not `main.shell`.** On htmx 4 an inherited
  `hx-select` reaches every request made inside the shell, so the artists pager and the
  job fragments were selected against `main.shell` and swapped empty. The nav carries
  the four `:inherited` attributes instead; the console's fragment links and forms keep
  their own semantics. The swap is `outerHTML` on `main.shell`: `hx-select` returns the
  matched element itself, so `innerHTML` nested a second `<main>` inside the first.
- **The leather case is in** (owner decision, 2026-12-07). The first pass quoted the
  bare cabinet; the review asked for the object people know. The radio now sits in a
  tan leather sleeve with contrast stitching and a stitched handle, and the speaker is
  punched straight through the leather: a grid of holes, dark at rest and glowing red
  through the holes with the level. The grain is a real CC0 leather texture
  (ambientCG Leather023, see `spica/static/leather.txt`), tinted by the case colours
  rather than left photoreal. The brass rib grille and the brass faceplate are gone;
  the dial, the preset keys and the ivory chin remain. This supersedes the case-off
  reading of §3.3.
- **The dial cover crossfades in JS, not through a view-transition group.** The dial is
  outside `#live` (so the 5 s poll does not repaint the needle), which means the node
  that htmx transitions is not the node whose artwork changes. `syncCover()` copies the
  new URL from `#live [data-cover]` and crossfades a second layer over the old one. The
  song title still uses the `song` view-transition group.
- `hx-morph-skip` is not used on `.fmt`: it keeps the whole old node, which is wrong for
  a station that publishes different codecs. `restoreSettings()` re-applies the
  listener's format (falling back to the first available) and volume after every swap.
