// Console main module (assembly layer).

import { t } from './copy.js';
import { ui } from './state.js';
import { $ } from './dom.js';
import { sortState } from './table.js';
import { toast } from './ui.js';
import { api, pw } from './api.js';
import { setReload } from './actions.js';
import { renderAccounts } from './render/accounts.js';
import { renderKeys } from './render/keys.js';
import { renderLogs } from './render/logs.js';
import { renderSettings } from './render/settings.js';
import { renderOverview, loadHealth } from './overview.js';
import { initOAuth } from './oauth.js';
import { initSettingsForm } from './settings-form.js';
import { checkUpdate } from './version.js';
import { initEvents } from './events.js';
import { initTheme, initSidebar, initDrawer } from './theme.js';
import { initAccountPager } from './pager.js';
import { initSelects, syncSelect } from './select.js';

var state = {};

function updateSyncClock() {
  var el = $("#lastSync");
  if (!el) return;
  var d = new Date();
  var p = function (n) { return (n < 10 ? "0" : "") + n; };
  el.textContent = t("Synced {t}", { t: p(d.getHours()) + ":" + p(d.getMinutes()) + ":" + p(d.getSeconds()) });
  el.classList.remove("hidden");
}

/* ================= page state (URL sync) ================= */
function readHash() {
  var h = String(location.hash || "").replace(/^#/, "");
  var i = h.indexOf("?");
  var tab = i >= 0 ? h.slice(0, i) : h;
  var qs = i >= 0 ? h.slice(i + 1) : "";
  var params;
  try { params = new URLSearchParams(qs); } catch { params = new URLSearchParams(); }
  return { tab: tab, params: params };
}

function writeHash(tab, params) {
  var qs = params ? params.toString() : "";
  var next = "#" + tab + (qs ? "?" + qs : "");
  if (location.hash === next) return;
  try { history.replaceState(null, "", next); } catch { location.hash = next; }
}

function currentAcctParams() {
  var p = new URLSearchParams();
  if (ui.acctPage > 0) p.set("page", String(ui.acctPage));
  var g = String(($("#acctGroup") || {}).value || "").trim();
  var s = String(($("#acctStatus") || {}).value || "").trim();
  var q = String(($("#acctQuery") || {}).value || "").trim();
  if (g) p.set("group", g);
  if (s) p.set("status", s);
  if (q) p.set("q", q);
  return p;
}

function currentLogParams() {
  var p = new URLSearchParams();
  var pairs = [["endpoint", "#logEndpoint"], ["account", "#logAccount"],
    ["min_status", "#logMinStatus"], ["q", "#logKeyword"], ["since", "#logSince"]];
  pairs.forEach(function (kv) {
    var v = String(($(kv[1]) || {}).value || "").trim();
    if (v) p.set(kv[0], v);
  });
  var lim = String(($("#logLimit") || {}).value || "").trim();
  if (lim) p.set("limit", lim);
  return p;
}

function syncHash(tab) {
  if (tab === "accounts") writeHash(tab, currentAcctParams());
  else if (tab === "logs") writeHash(tab, currentLogParams());
  else writeHash(tab, null);
}

function restoreFromHash() {
  var h = readHash();
  if (h.tab === "logs") {
    var m = { endpoint: "#logEndpoint", account: "#logAccount", min_status: "#logMinStatus",
      q: "#logKeyword", since: "#logSince", limit: "#logLimit" };
    h.params.forEach(function (v, k) {
      var el = m[k] ? $(m[k]) : null;
      if (el) { el.value = v; syncSelect(el); }
    });
    var minSt = parseInt(($("#logMinStatus") || {}).value || "0", 10);
    var errBtn = $("#logErrOnly");
    if (errBtn && minSt >= 400) {
      errBtn.classList.add("on");
      errBtn.setAttribute("aria-pressed", "true");
    }
  }
  if (h.tab === "accounts") {
    var page = parseInt(h.params.get("page") || "0", 10);
    if (page > 0) ui.acctPage = page;
    var map = { group: "#acctGroup", status: "#acctStatus", q: "#acctQuery" };
    Object.keys(map).forEach(function (k) {
      var el = $(map[k]);
      if (el && h.params.get(k)) { el.value = h.params.get(k); syncSelect(el); }
    });
  }
  return h.tab;
}

/* ================= fetching ================= */
function refresh() {
  var overview = api("/admin/api/overview").then(function (d) {
    state.overview = d;
    renderOverview(d);
    renderKeys(d);
    renderSettings(d.settings || {});
    loadHealth();
    updateSyncClock();
  }).catch(function (e) {
    toast(t("Load failed: ") + e.message, "err");
  });
  return Promise.all([overview, loadAccounts()]);
}

function loadAccounts() {
  var q = "offset=" + (ui.acctPage * ui.acctPageSize) + "&limit=" + ui.acctPageSize;
  var st = sortState.accounts;
  if (st.key) q += "&sort=" + encodeURIComponent(st.key) + "&order=" + (st.desc ? "desc" : "asc");
  var g = String(($("#acctGroup") || {}).value || "").trim();
  var s = String(($("#acctStatus") || {}).value || "").trim();
  var kw = String(($("#acctQuery") || {}).value || "").trim();
  if (g) q += "&group=" + encodeURIComponent(g);
  if (s) q += "&status=" + encodeURIComponent(s);
  if (kw) q += "&q=" + encodeURIComponent(kw);
  return api("/admin/api/accounts?" + q).catch(function (e) {
    toast(t("Load failed: ") + e.message, "err");
    return null;
  }).then(function (page) {
    if (!page) return;
    var items = page.items || [];
    var total = page.total || 0;
    if (!items.length && total > 0 && ui.acctPage > 0) {
      ui.acctPage = Math.max(0, Math.ceil(total / ui.acctPageSize) - 1);
      syncHash("accounts");
      return loadAccounts();
    }
    state.accounts = { items: items, total: total };
    try {
      renderAccounts(items, total);
    } catch (e) {
      toast(t("Account render failed: ") + e.message, "err");
    }
    return page;
  });
}

function refreshLogs() {
  var q = "limit=" + encodeURIComponent($("#logLimit").value);
  var ep = $("#logEndpoint").value;
  if (ep) q += "&endpoint=" + encodeURIComponent(ep);
  var acc = $("#logAccount").value.trim();
  if (acc) q += "&account=" + encodeURIComponent(acc);
  var minStatus = $("#logMinStatus").value.trim();
  if (minStatus) q += "&min_status=" + encodeURIComponent(minStatus);
  var kw = $("#logKeyword").value.trim();
  if (kw) q += "&q=" + encodeURIComponent(kw);
  var since = $("#logSince").value;
  if (since) {
    var ts = Math.floor(new Date(since).getTime() / 1000);
    if (ts > 0) q += "&since=" + ts;
  }
  return api("/admin/api/logs?" + q).catch(function (e) {
    toast(t("Logs load failed: ") + e.message, "err");
    return null;
  }).then(function (d) {
    if (!d) return;
    state.logs = d.logs || [];
    try {
      renderLogs(state.logs);
    } catch (e) {
      toast(t("Logs render failed: ") + e.message, "err");
    }
  });
}

/* ================= assembly ================= */
initMenusAndPanels();

function initMenusAndPanels() {
  initTheme();
  initSidebar();
  initDrawer();
  initEvents({
    refresh: refresh,
    loadAccounts: loadAccounts,
    refreshLogs: refreshLogs,
    syncHash: syncHash,
    state: state,
  });
  initAccountPager(function () {
    syncHash("accounts");
    loadAccounts();
  });
  initOAuth({ refresh: refresh });
  initSettingsForm({ refresh: refresh });
  initSelects();
  setReload(refresh);
  var baseUrlEl = $("#apiBaseUrl");
  if (baseUrlEl) baseUrlEl.textContent = location.origin + "/v1";
}

/* ================= health heartbeat ================= */
var healthTimer = null;
function startHealthPolling() {
  if (healthTimer) return;
  healthTimer = setInterval(function () {
    if (document.visibilityState === "visible") loadHealth();
  }, 20000);
}
document.addEventListener("visibilitychange", function () {
  if (document.visibilityState === "visible") loadHealth();
});

function start() {
  var want = restoreFromHash();
  if (want) {
    var target = document.querySelector('nav.nav button[data-tab="' + want + '"]');
    if (target && !target.classList.contains("on")) target.click();
  }
  refresh();
  if ($("#tab-logs").classList.contains("on")) refreshLogs();
  startHealthPolling();
  checkUpdate();
}

if (pw()) {
  start();
} else {
  fetch("/health").then(function (r) { return r.json(); }).then(function (h) {
    if (h && h.admin_required) { location.replace("/login"); return; }
    start();
  }).catch(start);
}
