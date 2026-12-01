// Browser sign-in panel (Google / Apple / DeepAI account -> callback URL is enrolled).

import { $, copyText, setBusy } from './dom.js';
import { toast } from './ui.js';
import { api } from './api.js';
import { t } from './copy.js';

var timer = null, clockTimer = null, sid = null, deadline = 0;

function stop() {
  if (timer) { clearInterval(timer); timer = null; }
  if (clockTimer) { clearInterval(clockTimer); clockTimer = null; }
  sid = null;
  var tm = $("#oauthTimer");
  if (tm) tm.textContent = "";
}

function updateTimer() {
  var tm = $("#oauthTimer");
  if (!tm || !deadline) return;
  var left = Math.max(0, Math.ceil((deadline - Date.now()) / 1000));
  var m = Math.floor(left / 60), s = left % 60;
  tm.textContent = left > 0
    ? t("Expires in {m}:{s}", { m: String(m), s: (s < 10 ? "0" : "") + s })
    : t("Expired");
}

function setStatus(msg) {
  var el = $("#oauthStatus");
  if (!el) return;
  el.textContent = msg;
}

function poll(refresh) {
  if (!sid) return;
  if (Date.now() > deadline) {
    stop();
    setStatus(t("Sign-in session expired, please retry."));
    return;
  }
  api("/admin/api/login/poll", { method: "POST", body: { session_id: sid } }).then(function (r) {
    if (r.status === "ok") {
      stop();
      $("#oauthPanel").classList.add("hidden");
      toast(t("Signed in: {user}", { user: (r.username || "") + (r.is_pro ? " (Pro)" : "") }), "ok");
      refresh();
    } else if (r.status === "error") {
      stop();
      setStatus(t("Sign-in failed: {msg}", { msg: r.error || t("Unknown error") }));
    } else if (r.status === "expired") {
      stop();
      setStatus(t("Sign-in session expired, please retry."));
    } else {
      setStatus(t("Waiting for browser sign-in…"));
    }
  }).catch(function (e) {
    stop();
    setStatus(t("Polling failed: {msg}", { msg: e.message }));
  });
}

export function initOAuth(opts) {
  var refresh = (opts && opts.refresh) || function () {};

  $("#oauthLogin").onclick = function () {
    var btn = $("#oauthLogin");
    setBusy(btn, true);
    api("/admin/api/login/start", { method: "POST", body: {} }).then(function (r) {
      stop();
      sid = r.session_id;
      deadline = Date.now() + (r.expires_in || 600) * 1000;
      var relUrl = r.open_url || ("/login/open?id=" + encodeURIComponent(r.session_id));
      var fullUrl = relUrl;
      try {
        fullUrl = new URL(relUrl, location.origin).href;
      } catch {
        fullUrl = location.origin + relUrl;
      }
      $("#oauthCallback").value = "";
      $("#oauthLink").value = fullUrl;
      var openEl = $("#oauthOpen");
      if (openEl) openEl.href = relUrl;
      setStatus(t("Waiting for browser sign-in…"));
      updateTimer();
      $("#oauthPanel").classList.remove("hidden");
      if (typeof window.open === "function") {
        window.open(relUrl, "_blank", "noopener,noreferrer");
      }
      timer = setInterval(function () { poll(refresh); }, 2000);
      clockTimer = setInterval(updateTimer, 1000);
    }).catch(function (e) { toast(t("Could not start sign-in: {msg}", { msg: e.message }), "err"); })
      .finally(function () { setBusy(btn, false); });
  };

  $("#oauthCopy").onclick = function () {
    var link = String(($("#oauthLink") || {}).value || "").trim();
    if (!link) { toast(t("Start a sign-in first, then copy the link"), "err"); return; }
    copyText(link).then(function () {
      toast(t("Sign-in link copied"), "ok");
    }).catch(function () {
      var el = $("#oauthLink");
      el.focus();
      el.select();
      toast(t("Copy failed; the link is selected, press Ctrl+C"), "err");
    });
  };

  $("#oauthCancel").onclick = function () { stop(); $("#oauthPanel").classList.add("hidden"); };

  $("#oauthPaste").onclick = function () {
    var raw = String(($("#oauthCallback") || {}).value || "").trim();
    if (!raw) { toast(t("Paste the callback URL first"), "err"); return; }
    if (!sid) { toast(t("Sign-in session expired, please retry."), "err"); return; }
    var btn = $("#oauthPaste");
    setBusy(btn, true);
    setStatus(t("Exchanging the pasted callback…"));
    api("/admin/api/login/callback", { method: "POST", body: { session_id: sid, callback: raw } }).then(function (r) {
      if (r.status === "expired") {
        stop();
        setStatus(t("Sign-in session expired, please retry."));
        return;
      }
      if (r.status !== "ok") {
        setStatus(t("Sign-in failed: {msg}", { msg: r.error || t("Unknown error") }));
        return;
      }
      stop();
      $("#oauthPanel").classList.add("hidden");
      $("#oauthCallback").value = "";
      toast(t("Signed in: {user}", { user: (r.username || "") + (r.is_pro ? " (Pro)" : "") }), "ok");
      refresh();
    }).catch(function (e) {
      var msg = (e && e.message) ? e.message : "";
      if (e && (e.status === 404 || e.status === 409 || e.status === 429 || e.status >= 500 ||
        msg.indexOf("already used") >= 0 || msg.indexOf("expired") >= 0)) {
        stop();
      }
      setStatus(t("Exchange failed: {msg}", { msg: msg }));
    })
      .finally(function () { setBusy(btn, false); });
  };
}
