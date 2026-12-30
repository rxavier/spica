// Styled confirmation for htmx:hx-confirm and plain forms with data-confirm.
// Replaces the browser's native confirm dialogs.
(function () {
  const dialog = document.getElementById("confirm-dialog");
  const message = document.getElementById("confirm-message");
  if (!dialog || !message) return;
  let pending = null;

  function ask(text) {
    if (!dialog.showModal) return Promise.resolve(window.confirm(text));
    if (pending) {
      const old = pending;
      pending = null;
      old(false);
    }
    if (dialog.open) dialog.close("cancel");
    message.textContent = text;
    dialog.returnValue = "";
    return new Promise(function (resolve) {
      pending = resolve;
      dialog.showModal();
    });
  }

  dialog.addEventListener("close", function () {
    if (!pending || dialog.open) return;
    const resolve = pending;
    pending = null;
    resolve(dialog.returnValue === "confirm");
  });

  document.addEventListener("htmx:confirm", function (event) {
    const detail = event.detail || {};
    const ctx = detail.ctx || {};
    const question = ctx.confirm || detail.question;
    if (!question) return;
    event.preventDefault();
    ask(question).then(function (ok) {
      if (ok) {
        if (detail.issueRequest) detail.issueRequest();
      } else if (detail.dropRequest) {
        detail.dropRequest();
      }
    });
  });

  document.addEventListener("submit", function (event) {
    const form = event.target && event.target.closest ? event.target.closest("form[data-confirm]") : null;
    if (!form) return;
    if (form.dataset.confirmed === "1") {
      delete form.dataset.confirmed;
      return;
    }
    event.preventDefault();
    ask(form.dataset.confirm).then(function (ok) {
      if (!ok) return;
      form.dataset.confirmed = "1";
      if (form.requestSubmit) {
        form.addEventListener("invalid", function () {
          delete form.dataset.confirmed;
        }, { capture: true, once: true });
        form.requestSubmit();
      } else {
        form.submit();
      }
    });
  }, true);
})();
