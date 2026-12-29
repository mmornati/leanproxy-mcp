// LeanProxy admin: the things htmx does not do by itself.
(function () {
  "use strict";

  // 0. The session. A dashboard with a token (data-auth="required") answers
  //    only requests carrying "Authorization: Bearer <session>". The session
  //    id comes from the sign-in page (login.js) and lives in sessionStorage:
  //    this origin (host and port) and this tab only. It is never a cookie,
  //    which the browser would also send to every other service on the host.
  var SESSION_KEY = "leanproxy.dashboard.session";
  var authRequired = document.body.getAttribute("data-auth") === "required";

  function session() {
    try { return window.sessionStorage.getItem(SESSION_KEY) || ""; } catch (e) { return ""; }
  }
  function forget() {
    try { window.sessionStorage.removeItem(SESSION_KEY); } catch (e) { /* nothing to forget */ }
  }
  function show(id, on) {
    var el = document.getElementById(id);
    if (el) el.hidden = !on;
  }
  function render() {
    if (!authRequired) return;
    var signedIn = session() !== "";
    show("app", signedIn);
    show("sign-out", signedIn);
    show("signed-out", !signedIn);
  }
  function signedOut() {
    forget();
    render();
  }
  render();

  // Without a session there is nothing to ask for: the polls stop.
  document.addEventListener("htmx:beforeRequest", function (ev) {
    if (authRequired && session() === "") ev.preventDefault();
  });
  document.addEventListener("htmx:configRequest", function (ev) {
    var s = session();
    if (authRequired && s !== "") ev.detail.headers["Authorization"] = "Bearer " + s;
  });
  // 401: the session expired, was signed out, or the proxy restarted.
  document.addEventListener("htmx:afterRequest", function (ev) {
    if (authRequired && ev.detail.xhr && ev.detail.xhr.status === 401) signedOut();
  });
  document.addEventListener("click", function (ev) {
    if (!ev.target || ev.target.id !== "sign-out") return;
    var s = session();
    signedOut();
    if (s === "") return;
    // Ends the session in the proxy too; the tab is signed out either way.
    window.fetch("/logout", {
      method: "POST",
      headers: { "Authorization": "Bearer " + s },
      credentials: "omit",
      cache: "no-store"
    }).catch(function () { /* the session still expires by itself */ });
  });

  // 1. A polled fragment replaces its <details> elements, which would
  //    close whatever the reader had opened. Remember the open ones before
  //    each swap and reopen them after.
  var open = {};
  document.addEventListener("htmx:beforeSwap", function (ev) {
    var target = ev.detail.target;
    if (!target || !target.id) return;
    open[target.id] = Array.prototype.map.call(
      target.querySelectorAll("details[open][id]"),
      function (d) { return d.id; }
    );
  });
  document.addEventListener("htmx:afterSwap", function (ev) {
    var target = ev.detail.target;
    if (!target || !target.id || !open[target.id]) return;
    open[target.id].forEach(function (id) {
      var d = document.getElementById(id);
      if (d) d.open = true;
    });
  });

  // 2. The add-server form shows the fields of the chosen transport.
  function syncTransport(select) {
    var form = select.form;
    if (!form) return;
    form.querySelectorAll("[data-for-transport]").forEach(function (el) {
      var on = el.getAttribute("data-for-transport").split(" ").indexOf(select.value) !== -1;
      el.hidden = !on;
      el.querySelectorAll("input, textarea").forEach(function (f) { f.disabled = !on; });
    });
  }
  document.addEventListener("change", function (ev) {
    if (ev.target.matches && ev.target.matches("[data-transport-select]")) syncTransport(ev.target);
  });
  document.addEventListener("DOMContentLoaded", function () {
    document.querySelectorAll("[data-transport-select]").forEach(syncTransport);
  });

  // A successful add clears the form.
  document.addEventListener("htmx:afterRequest", function (ev) {
    var el = ev.detail.elt;
    if (el && el.tagName === "FORM" && ev.detail.successful && !document.querySelector("#flash .bad")) {
      el.reset();
      el.querySelectorAll("[data-transport-select]").forEach(syncTransport);
    }
  });
})();
