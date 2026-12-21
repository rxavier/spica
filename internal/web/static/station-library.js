// The station library browser: dual-thumb range controls and filter ergonomics.
// Rule evaluation is server-side; this file only keeps the sliders readable and
// stops Enter from submitting the whole station form by accident.
(function () {
  function format(value, kind, unit) {
    const number = Number(value);
    let text;
    if (kind === "int") text = String(Math.round(number));
    else if (kind === "float1") text = number.toFixed(1);
    else if (kind === "float2") text = number.toFixed(2);
    else if (kind === "percent") text = Math.round(number) + "%";
    else if (kind === "duration") {
      const seconds = Math.max(0, Math.round(number));
      text = Math.floor(seconds / 60) + ":" + String(seconds % 60).padStart(2, "0");
    } else text = String(number);
    return unit ? text + " " + unit : text;
  }

  function sync(pair) {
    const low = pair.querySelector('[data-range-low]');
    const high = pair.querySelector('[data-range-high]');
    const numLow = pair.querySelector('[data-range-num="min"]');
    const numHigh = pair.querySelector('[data-range-num="max"]');
    if (!low || !high) return;

    let lo = Number(low.value);
    let hi = Number(high.value);
    if (lo > hi) {
      if (document.activeElement === low) hi = lo;
      else lo = hi;
    }
    low.value = lo;
    high.value = hi;

    const min = Number(low.min || 0);
    const max = Number(low.max || 1);
    const span = max - min || 1;
    pair.style.setProperty("--lo", ((lo - min) / span) * 100 + "%");
    pair.style.setProperty("--hi", ((hi - min) / span) * 100 + "%");

    const kind = pair.dataset.format || "float2";
    if (numLow) numLow.value = format(lo, kind, "");
    if (numHigh) numHigh.value = format(hi, kind, "");
  }

  function parseNumber(text, kind) {
    const raw = String(text).trim();
    if (kind === "duration") {
      const parts = raw.split(":");
      if (parts.length === 2) {
        const minutes = Number(parts[0]);
        const seconds = Number(parts[1]);
        if (Number.isFinite(minutes) && Number.isFinite(seconds)) {
          return minutes * 60 + seconds;
        }
      }
    }
    if (kind === "percent") return Number(raw.replace("%", ""));
    return Number(raw);
  }

  function applyNumber(pair, side, input) {
    const low = pair.querySelector('[data-range-low]');
    const high = pair.querySelector('[data-range-high]');
    if (!low || !high) return;
    const kind = pair.dataset.format || "float2";
    const value = parseNumber(input.value, kind);
    if (!Number.isFinite(value)) {
      sync(pair);
      return;
    }
    const min = Number(low.min || 0);
    const max = Number(low.max || 1);
    if (side === "min") {
      low.value = Math.min(Math.max(value, min), Number(high.value));
    } else {
      high.value = Math.max(Math.min(value, max), Number(low.value));
    }
    sync(pair);
    (side === "min" ? low : high).dispatchEvent(new Event("change", { bubbles: true }));
  }

  document.querySelectorAll("[data-range]").forEach(function (pair) {
    const inputs = pair.querySelectorAll('input[type="range"]');
    const low = inputs[0];
    const high = inputs[1];
    if (!low || !high) return;
    // The two inputs are rendered as name_min/name_max; tag them here so the
    // rest of the script does not depend on ordering inside the DOM.
    low.dataset.rangeLow = "";
    high.dataset.rangeHigh = "";

    [low, high].forEach(function (input) {
      input.addEventListener("input", function () { sync(pair); });
    });

    [["min", pair.querySelector('[data-range-num="min"]')],
     ["max", pair.querySelector('[data-range-num="max"]')]].forEach(function (entry) {
      const side = entry[0];
      const input = entry[1];
      if (!input) return;
      input.addEventListener("change", function () { applyNumber(pair, side, input); });
      input.addEventListener("keydown", function (event) {
        if (event.key !== "Enter") return;
        event.preventDefault();
        applyNumber(pair, side, input);
      });
    });

    const reset = pair.querySelector("[data-range-reset]");
    if (reset) {
      reset.addEventListener("click", function () {
        low.value = low.min;
        high.value = high.max;
        sync(pair);
        // The max input carries the htmx trigger; changing it programmatically
        // does not fire one, so dispatch the event the request listens for.
        high.dispatchEvent(new Event("change", { bubbles: true }));
      });
    }

    sync(pair);
  });

  // A filter is not a form submission. Enter belongs to the search field's own
  // htmx trigger, and nowhere else in this panel. Delegated so controls inserted
  // later (the lazy track options) get the same guard.
  document.addEventListener("keydown", function (event) {
    if (event.key !== "Enter") return;
    const target = event.target;
    if (!(target instanceof Element)) return;
    const control = target.closest(".lib-controls input, .lib-controls select");
    if (!control) return;
    event.preventDefault();
    if (control.classList.contains("lib-search")) {
      // Native search fires on Enter; preventDefault on keydown can swallow
      // it, so hand htmx the event it is listening for.
      control.dispatchEvent(new Event("search", { bubbles: true }));
    }
  });

  // A row action swaps the table fragment, which replaces the scroll container
  // and would otherwise jump the reader back to the first row. Filter changes
  // start at the top on purpose; row actions keep their place.
  let keepScroll = null;
  document.addEventListener("htmx:before:request", function (event) {
    const source = event.target;
    if (!(source instanceof Element) || !source.closest(".row-act")) return;
    const box = document.querySelector("#station-library .lineup-scroll");
    keepScroll = { box: box ? box.scrollTop : 0, window: window.scrollY };
  });
  document.addEventListener("htmx:after:swap", function () {
    if (!keepScroll) return;
    const saved = keepScroll;
    keepScroll = null;
    const box = document.querySelector("#station-library .lineup-scroll");
    if (box) box.scrollTop = saved.box;
    if (Math.abs(window.scrollY - saved.window) > 1) window.scrollTo(0, saved.window);
  });

  // An active filter is a pill, and a pill clears its own filter. The controls
  // live outside the swapped fragment, so reset them here and let their existing
  // htmx trigger issue the request.
  function clearFilter(form, key) {
    if (key === "q") {
      const input = form.querySelector(".lib-search");
      if (!input) return;
      input.value = "";
      input.dispatchEvent(new Event("search", { bubbles: true }));
      return;
    }
    if (["artist", "album", "track"].includes(key)) {
      form.querySelectorAll('input[name="' + key + '"]').forEach(function (box) {
        box.checked = false;
      });
      const box = [...form.querySelectorAll("[data-multiselect]")].find(
        (node) => node.querySelector('input[name="' + key + '"]')
      );
      if (box) box.dispatchEvent(new Event("change", { bubbles: true }));
      return;
    }
    if (key === "status") {
      const all = form.querySelector('input[name="status"][value="all"]');
      if (!all) return;
      all.checked = true;
      all.dispatchEvent(new Event("change", { bubbles: true }));
      return;
    }
    const low = form.querySelector('input[name="' + key + '_min"]');
    const high = form.querySelector('input[name="' + key + '_max"]');
    if (!low || !high) return;
    low.value = low.min;
    high.value = high.max;
    low.dispatchEvent(new Event("input", { bubbles: true }));
    high.dispatchEvent(new Event("input", { bubbles: true }));
    high.dispatchEvent(new Event("change", { bubbles: true }));
  }

  document.addEventListener("click", function (event) {
    const chip = event.target.closest("[data-clear-filter]");
    if (!chip) return;
    event.preventDefault();
    const form = chip.closest("form");
    if (form) clearFilter(form, chip.dataset.clearFilter);
  });

  // Faceted dropdowns: the server sends the values available after the current
  // filters (excluding each dropdown's own selection). Hide unavailable options
  // without rebuilding the controls, so an open dropdown stays open and its
  // search input keeps focus.
  function applyFacets() {
    const holder = document.getElementById("library-facets");
    if (!holder) return;
    let facets;
    try { facets = JSON.parse(holder.dataset.facets || "{}"); } catch (e) { return; }
    ["artist", "album", "track"].forEach(function (dim) {
      const counts = facets[dim] || {};
      document.querySelectorAll('.lib-dropdowns input[name="' + dim + '"]').forEach(function (input) {
        const label = input.closest("label");
        if (!label) return;
        const n = Object.prototype.hasOwnProperty.call(counts, input.value) ? counts[input.value] : 0;
        label.dataset.available = (n > 0 || input.checked) ? "1" : "0";
        const sub = label.querySelector(".sub");
        if (sub) sub.textContent = "· " + n;
      });
    });
  }
  document.addEventListener("htmx:after:swap", applyFacets);
  document.addEventListener("htmx:after:settle", applyFacets);
  applyFacets();

  // The track dropdown holds thousands of options; load them only when the
  // dropdown is opened. The toggle event does not bubble, so listen in capture
  // phase on the document; this also survives htmx navigation.
  document.addEventListener("toggle", function (event) {
    const details = event.target;
    if (!(details instanceof HTMLDetailsElement) || !details.open) return;
    const holder = details.querySelector("[data-options-src]");
    if (!holder || holder.dataset.loaded === "1" || holder.dataset.loading === "1") return;
    const box = details.closest("[data-multiselect]");
    const form = details.closest("form");
    holder.dataset.loading = "1";
    const hint = holder.querySelector(".ms-options-hint");
    if (hint) hint.textContent = "Loading tracks…";
    const body = form ? new URLSearchParams(new FormData(form)) : new URLSearchParams();
    fetch(holder.dataset.optionsSrc, {
      method: "POST",
      credentials: "same-origin",
      headers: {"Content-Type": "application/x-www-form-urlencoded"},
      body: body
    }).then(function (response) {
      if (!response.ok) throw new Error("HTTP " + response.status);
      if (response.redirected || response.headers.get("X-Spica-Fragment") !== "1") {
        throw new Error("session expired");
      }
      return response.text();
    }).then(function (html) {
      holder.innerHTML = html;
      holder.dataset.loaded = "1";
      holder.dataset.loading = "";
      if (box) box.dispatchEvent(new CustomEvent("ms:refresh"));
      applyFacets();
      const filter = box ? box.querySelector(".ms-filter") : null;
      if (filter && filter.value.trim() !== "") {
        filter.dispatchEvent(new Event("input"));
      }
    }).catch(function () {
      holder.dataset.loading = "";
      if (hint) hint.textContent = "Could not load tracks; close and reopen to retry.";
    });
  }, true);
})();
