// Admin API call layer: unified auth header, error normalisation, GET dedupe on the same path.
//
// There is only one password source: this tab's sessionStorage (written by the login page). The
// console no longer has a top-bar password input, so this file no longer reads the DOM either — a 401
// always clears the password and goes back to the login page.
//
// Structure: one fetch → decodeResponse normalises → api() only handles dedupe / timeout / retry.
// The first request and the retry share one normalisation path, so error copy cannot fork again.

import { t } from './copy.js';

const PW_KEY = "autodeepai_pw";
const LOGIN_PATH = "/login";
const RETRY_DELAY_MS = 300;

const inflight = {};

// ERROR_EN is the error category copy shown in the console.
//
// Backend messages are terse and aimed at API clients, so the console classifies by error.type — a
// stable machine field — and keeps the original in err.detail (logged to the browser console for
// debugging). Users see the correct error category plus the HTTP status code instead of a raw
// upstream sentence.
const ERROR_EN = {
  setup_required: "Gateway has no API keys yet — create one in the console first",
  invalid_request_error: "Request rejected by the gateway",
  upstream_error: "Upstream request failed",
  server_error: "Internal gateway error",
  rate_limit_error: "Rate limited — please retry later",
  email_unverified: "All accounts need email verification upstream",
  social_login_required: "Upstream now requires Google/Apple sign-in"
};

// pw returns the password remembered by the current tab (empty string if none).
export function pw() {
  try { return (sessionStorage.getItem(PW_KEY) || "").trim(); } catch { return ""; }
}

// setPw remembers the password (called after a successful login / future "change password").
export function setPw(v) {
  try { sessionStorage.setItem(PW_KEY, String(v)); } catch { /* private mode: only affects the next refresh */ }
}

// clearPw forgets the password.
export function clearPw() {
  try { sessionStorage.removeItem(PW_KEY); } catch { /* ignore in private mode */ }
}

// toLogin returns to the login page (no redirect if already there, avoiding a refresh loop).
function toLogin() {
  if (location.pathname !== LOGIN_PATH) location.replace(LOGIN_PATH);
}

// apiTimeout timeout caps: GET 15s / others 90s.
//
// Without a timeout a hung fetch would leave the UI stuck on stale state forever, and a 401 would
// never arrive to trigger the return to the login page.
function apiTimeout(method) {
  return method === "GET" ? 15000 : 90000;
}

// makeError normalises a non-2xx response into a frontend error (with status / type / detail).
//
// detail always keeps the backend message: in the UI it is logged to the browser console to help
// debugging while toasts show the normalised category plus HTTP status.
function makeError(status, payload, raw) {
  var detail = (payload && payload.error && payload.error.message) || raw || ("HTTP " + status);
  var type = (payload && payload.error && payload.error.type) || "";
  var msg = (ERROR_EN[type] || "Request failed") + " (HTTP " + status + ")";
  if (msg !== detail) console.warn("[api]", detail);
  var err = new Error(msg);
  err.status = status;
  err.detail = detail;
  err.type = type;
  return err;
}

// timeoutError is a readable stand-in for AbortError (keeps status=0 for retry decisions).
function timeoutError() {
  var e = new Error(t("Request timed out (the server did not respond within the limit)"));
  e.status = 0;
  return e;
}

// decodeResponse parses the response body; throws the normalised error for non-2xx.
//
// 401 is handled centrally here: clear the password and go to the login page, so the console does not
// spin forever. The retry path also goes through here, so a 401 on a retry likewise redirects to
// login (the old implementation only handled the first path).
function decodeResponse(r) {
  return r.text().then(function (txt) {
    var j = null;
    try { j = JSON.parse(txt); } catch { /* non-JSON error body: fall back to the raw text */ }
    if (!r.ok) {
      if (r.status === 401) {
        clearPw();
        toLogin();
      }
      throw makeError(r.status, j, txt);
    }
    return j;
  });
}

// fetchJSON sends one request and normalises the result (without retry).
function fetchJSON(path, method, headers, signal, body) {
  return fetch(path, {
    method: method,
    headers: headers,
    signal: signal,
    body: body
  }).then(decodeResponse).catch(function (e) {
    if (e && e.name === "AbortError") throw timeoutError();
    throw e;
  });
}

// isTransient decides whether a retry is worthwhile: network errors (status=0) and 5xx.
//
// 401 is excluded — decodeResponse has already cleared the password and redirected to login.
function isTransient(e) {
  return !e || e.status === 0 || e.status >= 500;
}

function sleep(ms) {
  return new Promise(function (resolve) { setTimeout(resolve, ms); });
}

export function api(path, opts) {
  opts = opts || {};
  var method = opts.method || "GET";
  // The dedupe key must include the query string: concurrent GETs with different filters cannot share
  // one promise.
  var dedupeKey = method + " " + path;
  if (method === "GET" && inflight[dedupeKey]) return inflight[dedupeKey];

  var headers = { "Content-Type": "application/json" };
  var secret = pw();
  if (secret) headers["X-Admin-Password"] = secret;
  var body = opts.body ? JSON.stringify(opts.body) : undefined;

  // Each attempt gets its own AbortController so a retry after timeout does not reuse an aborted signal.
  var timer = null;

  function arm() {
    if (timer) { clearTimeout(timer); timer = null; }
    if (typeof AbortController !== "function") return undefined;
    var ctrl = new AbortController();
    timer = setTimeout(function () { ctrl.abort(); }, apiTimeout(method));
    return ctrl.signal;
  }
  function disarm() {
    if (timer) { clearTimeout(timer); timer = null; }
  }

  var p = fetchJSON(path, method, headers, arm(), body).then(function (v) {
    disarm();
    return v;
  }, function (e) {
    disarm();
    // GET is idempotent: retry once on network errors / 5xx (300ms backoff).
    // POST is not retried: replaying actions like create key or clear logs causes problems.
    if (method !== "GET" || !isTransient(e)) throw e;
    return sleep(RETRY_DELAY_MS).then(function () {
      // The retry carries no body: only GET reaches here.
      return fetchJSON(path, method, headers, arm()).then(function (v) {
        disarm();
        return v;
      }, function (e2) {
        disarm();
        throw e2;
      });
    });
  });

  if (method === "GET") {
    inflight[dedupeKey] = p;
    var done = function () { delete inflight[dedupeKey]; };
    p.then(done, done);
  }
  return p;
}
