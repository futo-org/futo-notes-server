// Drives the FUTO account, a Clerk account, in the pages that load clerk-js
// (the layout adds it, with the instance's publishable key, when the server
// has one).
//
// Manage FUTO account ([data-clerk-profile]) opens Clerk's UserProfile as a
// modal, but only for the account the page names (data-sub, the account's
// OIDC subject, which is its Clerk user id): the browser's Clerk session may
// be missing, or belong to another account. Missing, it offers Clerk's
// sign-in, which comes back to this page; another account's, it says so and
// offers to sign out of it ([data-clerk-sign-out]), which also comes back
// here. /account ([data-clerk-account]) starts this on load; the dashboard
// on a click. Each [data-clerk-root] shows where it stands by unhiding one
// of its [data-clerk-status], [data-clerk-signed-out], [data-clerk-mismatch],
// [data-clerk-ready] and [data-clerk-error].
//
// /account/sign-out ([data-clerk-sign-out-page]) signs the browser out of
// its Clerk session, then goes back to the app (data-return-url) or shows
// that it is signed out. It goes on even when that fails: the next sign-in
// asks for the account anyway (prompt=login).
(() => {
  "use strict";
  const roles = ["status", "signed-out", "mismatch", "ready", "error"];
  let loading = null;

  // clerk loads clerk-js once and resolves to the Clerk object. A sign-in
  // or sign-up comes back to this page; returnURL, an app's redirect, may
  // use the app's own scheme.
  function clerk(returnURL) {
    if (!loading) {
      loading = (async () => {
        const c = window.Clerk;
        const ui = window.__internal_ClerkUICtor;
        if (!c || typeof ui !== "function") throw new Error("clerk-js did not load");
        const here = window.location.href;
        const options = { ui: { ClerkUI: ui }, signInForceRedirectUrl: here, signUpForceRedirectUrl: here };
        if (returnURL) options.allowedRedirectProtocols = [new URL(returnURL).protocol];
        await c.load(options);
        return c;
      })();
    }
    return loading;
  }

  function show(root, role) {
    for (const name of roles) {
      for (const el of root.querySelectorAll(`[data-clerk-${name}]`)) el.hidden = name !== role;
    }
  }

  // manage opens sub's UserProfile, or says why it cannot.
  async function manage(root, sub) {
    show(root, "status");
    let c;
    try {
      c = await clerk();
    } catch (err) {
      console.error(err);
      show(root, "error");
      return;
    }
    if (!c.user) {
      show(root, "signed-out");
      c.openSignIn();
      return;
    }
    if (sub && c.user.id !== sub) {
      show(root, "mismatch");
      return;
    }
    show(root, "ready");
    c.openUserProfile();
  }

  // signOutHere ends the browser's Clerk session and loads this page again,
  // which then starts over.
  async function signOutHere(root) {
    show(root, "status");
    try {
      const c = await clerk();
      await c.signOut({ redirectUrl: window.location.href });
    } catch (err) {
      console.error(err);
      show(root, "error");
    }
  }

  // signOutPage signs out and then goes back to the app, or shows the
  // result. Clerk navigates to redirectUrl itself once it has ended a
  // session, so the page navigates only when Clerk had none or failed.
  async function signOutPage(page) {
    const back = page.dataset.returnUrl;
    let signedOut = false;
    let navigating = false;
    try {
      const c = await clerk(back);
      if (c.client && c.client.sessions.length > 0) {
        await c.signOut({ redirectUrl: back || window.location.href });
        navigating = true;
      }
      signedOut = true;
    } catch (err) {
      console.error(err);
    }
    if (back) {
      if (!navigating) window.location.assign(back);
      return;
    }
    page.querySelector("[data-signing-out]").hidden = true;
    page.querySelector("[data-signed-out]").hidden = false;
    page.querySelector("[data-signed-out-futo]").hidden = !signedOut;
  }

  document.addEventListener("click", (event) => {
    const button = event.target.closest("[data-clerk-profile], [data-clerk-sign-in], [data-clerk-sign-out]");
    const root = button && button.closest("[data-clerk-root]");
    if (!root) return;
    if (!document.querySelector("script[data-clerk-publishable-key]")) {
      // htmx swapped this in from a page whose document has no clerk-js:
      // load it as a page of its own.
      window.location.reload();
      return;
    }
    if (button.hasAttribute("data-clerk-profile")) {
      manage(root, button.dataset.sub);
    } else if (button.hasAttribute("data-clerk-sign-in")) {
      clerk().then((c) => c.openSignIn(), (err) => {
        console.error(err);
        show(root, "error");
      });
    } else {
      signOutHere(root);
    }
  });

  const start = () => {
    const page = document.querySelector("[data-clerk-account]");
    if (page) manage(page, page.dataset.sub);
    const signOut = document.querySelector("[data-clerk-sign-out-page]");
    if (signOut) signOutPage(signOut);
  };
  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", start);
  } else {
    start();
  }
})();
