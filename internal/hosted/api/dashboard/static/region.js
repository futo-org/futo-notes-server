// Picks the storage region on the region step ([data-region-probe]): times
// a request to each region's storage service (its readiness probe, which
// answers without auth) and submits the fastest. The first request to a
// region pays for DNS, TCP and TLS, so it is not counted; the best of the
// rest is. A region that fails, answers other than 2xx (503 while draining)
// or takes over 3 seconds is skipped. When none answers, the form keeps the
// server's default. Without JavaScript the Continue button submits that
// default. With JavaScript, Continue stays hidden until it is needed: when
// the submission fails, or when the browser lacks what the probe uses.
(() => {
  "use strict";
  const tries = 4;

  async function roundTrip(endpoint) {
    const url = endpoint.replace(/\/+$/, "") + "/readyz";
    let best = Infinity;
    for (let i = 0; i < tries; i++) {
      const start = performance.now();
      try {
        // The probe allows any origin, so the status is readable.
        const res = await fetch(url, { cache: "no-store", credentials: "omit", signal: AbortSignal.timeout(3000) });
        if (!res.ok) return Infinity;
      } catch {
        return Infinity;
      }
      if (i > 0) best = Math.min(best, performance.now() - start);
    }
    return best;
  }

  function showProgress(form, probing) {
    form.querySelector("[data-probe-continue]").hidden = probing;
    form.querySelector("[data-probe-status]").hidden = !probing;
  }

  async function probe(form) {
    if (form.dataset.probing) return;
    form.dataset.probing = "true";
    // An older browser cannot time the regions: leave the default to Continue.
    if (!AbortSignal.timeout || !form.requestSubmit) {
      showProgress(form, false);
      return;
    }
    showProgress(form, true);
    // The dashboard's htmx swaps error responses too (into #alert), so only
    // the status tells a failed submission; a network failure has status 0.
    form.addEventListener("htmx:afterRequest", (event) => {
      const status = event.detail.xhr.status;
      if (status < 200 || status > 299) showProgress(form, false);
    });
    const regions = [...form.querySelectorAll("[data-region]")];
    const times = await Promise.all(regions.map((r) => roundTrip(r.dataset.endpoint)));
    const fastest = times.indexOf(Math.min(...times));
    if (times[fastest] !== Infinity) {
      form.elements.region_id.value = regions[fastest].dataset.region;
    }
    form.requestSubmit();
  }

  function scan(root) {
    for (const form of root.querySelectorAll("[data-region-probe]")) probe(form);
  }

  document.addEventListener("DOMContentLoaded", () => scan(document));
  document.addEventListener("htmx:load", (event) => scan(event.detail.elt));
})();
