// Top-bar version number and "Check for updates".
//
// The version comes from /health (a public endpoint the login page can reach too); the update check
// goes through /admin/api/version (the server queries GitHub on your behalf and caches for 6 hours) —
// the frontend CSP is connect-src 'self', so api.github.com was never allowed directly.
import { $ } from './dom.js';
import { api } from './api.js';
import { t } from './copy.js';

// renderVersion only changes the copy and triggers no network request.
//
// The version itself may already carry a v prefix (git describe --tags / docker build args both look
// like `v0.1.4+efa5d24`); unconditionally prepending another v would produce the live
// `vv0.1.4+efa5d24`. Prefix handling belongs to JS: the server only returns the build version it
// actually knows and does not format for the display layer.
export function renderVersion(v) {
  var s = String(v === undefined || v === null || v === "" ? "dev" : v).trim();
  var label = /^v/i.test(s) ? s : "v" + s;
  var sideVer = $("#appVersion");
  if (sideVer) sideVer.textContent = "AutoDeepAI " + label;
  var el = $("#version");
  if (!el) return;
  if (el.dataset) el.dataset.version = label;
  var isDev = /^v?dev$/i.test(s);
  if (typeof el.setAttribute === "function") {
    el.setAttribute("aria-label", isDev ? "GitHub repository" : "GitHub (" + label + ")");
  }
  if (!el.classList || !el.classList.contains("update")) {
    el.title = isDev ? "GitHub repository" : "GitHub · " + label;
  }
}

// checkUpdate checks for an update once; with a new version it turns the version number into a
// clickable highlighted badge.
//
// The jump target is **hard-coded** to the repo's releases page and does not forward the server's
// html_url: that is external input, and dynamically gluing it into window.open is an open-redirect
// surface. The latest release is already pinned at the top of the releases page, so we trade a little
// jump precision for one class of risk.
//
// Failures are silent: offline / repo unreachable / not signed in to the admin password should not
// raise an error in the console, and the version number stays readable.
const REPO_URL = "https://github.com/B3hnamR/AutoDeepAI";
const RELEASES_URL = "https://github.com/B3hnamR/AutoDeepAI/releases";

function defaultVersionTitle(el) {
  var label = el && el.dataset ? String(el.dataset.version || "") : "";
  if (!label || /^v?dev$/i.test(label)) return "GitHub repository";
  return "GitHub · " + label;
}

export function checkUpdate() {
  var el = $("#version");
  if (!el) return;
  api("/admin/api/version").then(function (r) {
    if (r.update_available) {
      el.classList.add("update");
      el.href = RELEASES_URL;
      el.title = t("New version {v} available — click to see the release", { v: r.latest });
      return;
    }
    el.classList.remove("update");
    el.href = REPO_URL;
    el.title = defaultVersionTitle(el);
  }).catch(function () {
    if (!el.classList || !el.classList.contains("update")) {
      el.title = defaultVersionTitle(el);
    }
  });
}
