// Serializes the admin pick controls and keeps their flash/feedback visible.
(function () {
  let fallbackTimer = 0;

  function control(ev) {
    const ctx = ev && ev.detail && ev.detail.ctx;
    const el = (ctx && ctx.sourceElement) || (ev && ev.target);
    return el && el.closest ? el.closest("button[hx-post]") : null;
  }

  function controls() {
    return document.querySelectorAll(
      ".queue-actions button[hx-post], .station-control-buttons button[hx-post]"
    );
  }

  function setBusy(busy) {
    if (busy) document.body.dataset.controlBusy = "1";
    else delete document.body.dataset.controlBusy;
    controls().forEach(function (button) {
      button.disabled = busy;
    });
  }

  function armFlashDismiss(root) {
    if (!root || !root.querySelectorAll) return;
    root.querySelectorAll(".queue-controls .flash, .station-controls .flash").forEach(function (flash) {
      if (flash.dataset.dismissing) return;
      flash.dataset.dismissing = "1";
      setTimeout(function () { flash.remove(); }, 8000);
    });
  }

  document.addEventListener("click", function (event) {
    const btn = event.target && event.target.closest
      ? event.target.closest("button[hx-post]")
      : null;
    if (!btn || !btn.closest(".queue-actions, .station-control-buttons")) return;
    if (document.body.dataset.controlBusy) {
      event.preventDefault();
      event.stopPropagation();
      return;
    }
    document.body.dataset.controlBusy = "1";
    clearTimeout(fallbackTimer);
    fallbackTimer = setTimeout(function () {
      if (!document.querySelector(".htmx-request")) setBusy(false);
    }, 1500);
  }, true);

  document.addEventListener("htmx:before:request", function (event) {
    const btn = control(event);
    if (!btn || !btn.closest(".queue-actions, .station-control-buttons")) return;
    setBusy(true);
  });

  document.addEventListener("htmx:finally:request", function (event) {
    const btn = control(event);
    if (!btn || !btn.closest(".queue-actions, .station-control-buttons")) return;
    clearTimeout(fallbackTimer);
    setBusy(false);
  });

  document.addEventListener("htmx:after:swap", function (event) {
    armFlashDismiss(event.target);
  });
})();
