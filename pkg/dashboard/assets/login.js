// LeanProxy admin sign-in: trades the one-time code of /login?code=... for
// a session id kept in this tab's sessionStorage (see app.js).
(function () {
  "use strict";

  var SESSION_KEY = "leanproxy.dashboard.session";
  var status = document.getElementById("login-status");

  function fail(message) {
    if (status) status.textContent = message + " Run `leanproxy-mcp daemon open` for a new sign-in link.";
  }

  var code = new URLSearchParams(window.location.search).get("code") || "";
  // The code leaves the address bar and the history entry before anything
  // else happens.
  try { window.history.replaceState(null, "", "/login"); } catch (e) { /* keep going */ }

  if (code === "") {
    var has = "";
    try { has = window.sessionStorage.getItem(SESSION_KEY) || ""; } catch (e) { /* none */ }
    if (has !== "") { window.location.replace("/"); return; }
    fail("This sign-in link has no code.");
    return;
  }

  window.fetch("/login/session", {
    method: "POST",
    headers: { "Content-Type": "application/x-www-form-urlencoded" },
    body: "code=" + encodeURIComponent(code),
    credentials: "omit",
    cache: "no-store"
  }).then(function (resp) {
    if (resp.status === 429) throw new Error("Too many failed sign-in attempts: wait a minute.");
    if (!resp.ok) throw new Error("This sign-in link was already used or has expired.");
    return resp.text();
  }).then(function (id) {
    id = id.trim();
    if (id === "") throw new Error("The dashboard did not open a session.");
    window.sessionStorage.setItem(SESSION_KEY, id);
    window.location.replace("/");
  }).catch(function (err) {
    fail(err && err.message ? err.message : "Sign-in failed.");
  });
})();
