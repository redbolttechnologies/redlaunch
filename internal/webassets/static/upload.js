// Shows the progress of a form that uploads a file. Without this script, the
// browser submits the form by itself. The server answers with JSON: the next
// page in "location", or a message in "error".
(() => {
  document.querySelectorAll("[data-upload-form]").forEach((form) => {
    const input = form.querySelector('input[type="file"]');
    const submit = form.querySelector('button[type="submit"]');
    const status = form.querySelector("[data-upload-status]");
    const alert = form.querySelector("[data-upload-error]");

    const announce = (text, live) => {
      status.setAttribute("aria-live", live ? "polite" : "off");
      status.textContent = text;
      status.hidden = text === "";
    };
    const finish = (message) => {
      announce("", false);
      alert.textContent = message;
      alert.hidden = false;
      submit.disabled = false;
      form.removeAttribute("aria-busy");
    };

    input.addEventListener("change", () => {
      const file = input.files[0];
      const limit = Number(input.dataset.maxSize);
      input.setCustomValidity(file && file.size > limit ? `Choose a zip file of up to ${limit / 1024 / 1024} MB.` : "");
      input.reportValidity();
    });

    form.addEventListener("submit", (event) => {
      if (!input.files[0]) return;
      event.preventDefault();
      if (submit.disabled) return;
      alert.hidden = true;
      submit.disabled = true;
      form.setAttribute("aria-busy", "true");
      announce("Uploading…", true);

      const request = new XMLHttpRequest();
      request.upload.addEventListener("progress", (progress) => {
        if (progress.lengthComputable) announce(`Uploading… ${Math.floor((progress.loaded / progress.total) * 100)}%`, false);
      });
      request.upload.addEventListener("load", () => announce("Deploying…", true));
      request.addEventListener("load", () => {
        let answer = {};
        try {
          answer = JSON.parse(request.responseText);
        } catch (_) {
          // An expired session or page answers with something else.
        }
        if (answer.location) {
          window.location.assign(answer.location);
          return;
        }
        finish(answer.error || "The upload was not accepted. Reload the page and try again.");
      });
      request.addEventListener("error", () => finish("The connection was lost. Reload the page to see whether the files were deployed."));
      request.open("POST", form.action);
      request.setRequestHeader("X-Requested-With", "XMLHttpRequest");
      request.send(new FormData(form));
    });

    // The browser can restore a page that was left during an upload.
    window.addEventListener("pageshow", (event) => {
      if (event.persisted) {
        submit.disabled = false;
        form.removeAttribute("aria-busy");
        announce("", false);
      }
    });
  });
})();
