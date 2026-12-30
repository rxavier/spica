// Station sections as client-side tabs. The editable panels stay in the form;
// the Queue panel is outside it and uses independent htmx requests. The active
// tab is mirrored into the hidden field (for rename redirects) and the URL.
(function () {
  const root = document.querySelector("[data-station-tabs]");
  if (!root) return;
  const tabs = Array.from(root.querySelectorAll("[data-tab]"));
  const panels = Array.from(root.querySelectorAll("[data-tab-panel]"));
  if (!tabs.length || !panels.length) return;
  const activeInput = document.getElementById("station-active-tab");

  function activate(name, remember) {
    if (!tabs.some((tab) => tab.dataset.tab === name)) {
      name = tabs[0].dataset.tab;
      remember = true;
    }
    tabs.forEach(function (tab) {
      const on = tab.dataset.tab === name;
      tab.classList.toggle("on", on);
      tab.setAttribute("aria-selected", on ? "true" : "false");
      tab.tabIndex = on ? 0 : -1;
    });
    panels.forEach(function (panel) {
      panel.hidden = panel.dataset.tabPanel !== name;
    });
    if (activeInput) activeInput.value = name;
    if (remember) {
      const url = new URL(window.location.href);
      if (name === "general") url.searchParams.delete("tab");
      else url.searchParams.set("tab", name);
      history.replaceState(null, "", url.pathname + url.search + url.hash);
    }
  }

  tabs.forEach(function (tab, index) {
    tab.addEventListener("click", function () { activate(tab.dataset.tab, true); });
    tab.addEventListener("keydown", function (event) {
      let next = null;
      if (event.key === "ArrowRight") next = tabs[(index + 1) % tabs.length];
      if (event.key === "ArrowLeft") next = tabs[(index - 1 + tabs.length) % tabs.length];
      if (event.key === "Home") next = tabs[0];
      if (event.key === "End") next = tabs[tabs.length - 1];
      if (!next) return;
      event.preventDefault();
      next.focus();
      activate(next.dataset.tab, true);
    });
  });

  const rawTab = new URLSearchParams(window.location.search).get("tab");
  const normalized = rawTab === null ? "" : rawTab.trim().toLowerCase();
  const initial = normalized ||
    (tabs.find((tab) => tab.classList.contains("on")) || tabs[0]).dataset.tab;
  const canonical = initial === "general" ? "" : initial;
  activate(initial, rawTab !== null && rawTab !== canonical);
})();
