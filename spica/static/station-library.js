// The station line-up browser: dual-thumb range controls and filter ergonomics.
// Membership is server-side; this file only keeps the sliders readable and stops
// Enter from submitting the whole station form by accident.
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
    const outLow = pair.querySelector('[data-out-min]');
    const outHigh = pair.querySelector('[data-out-max]');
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
    const unit = pair.dataset.unit || "";
    if (outLow) outLow.textContent = format(lo, kind, unit);
    if (outHigh) outHigh.textContent = format(hi, kind, unit);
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
  // htmx trigger, and nowhere else in this panel.
  document.querySelectorAll(".lib-controls input, .lib-controls select").forEach(
    function (control) {
      control.addEventListener("keydown", function (event) {
        if (event.key !== "Enter") return;
        event.preventDefault();
        if (control.classList.contains("lib-search")) {
          // Native search fires on Enter; preventDefault on keydown can swallow
          // it, so hand htmx the event it is listening for.
          control.dispatchEvent(new Event("search", { bubbles: true }));
        }
      });
    }
  );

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
    if (key === "genre") {
      form.querySelectorAll('input[name="genre"]').forEach(function (box) {
        box.checked = false;
      });
      const box = [...form.querySelectorAll("[data-multiselect]")].find(
        (node) => node.querySelector('input[name="genre"]')
      );
      if (box) box.dispatchEvent(new Event("change", { bubbles: true }));
      return;
    }
    if (key === "status") {
      const select = form.querySelector('select[name="status"]');
      if (!select) return;
      select.value = "all";
      select.dispatchEvent(new Event("change", { bubbles: true }));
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
})();
