// Event wiring: navigation, top-bar buttons, account / log / model filters, table sorting, shortcuts.

import { $, openMenu, closeMenu, copyText, setBusy } from './dom.js';
import { ui } from './state.js';
import { t } from './copy.js';
import { sortState, markSort, toggleSort } from './table.js';
import { toast } from './ui.js';
import { confirmDialog, promptDialog, secretDialog } from './dialog.js';
import { api, clearPw } from './api.js';
import { accountOp, checkin } from './actions.js';
import { renderModels } from './overview.js';
import { renderKeys } from './render/keys.js';
import { renderLogs } from './render/logs.js';

const TAB_TITLES = {
  overview: "Overview",
  accounts: "Accounts",
  keys: "API Keys",
  logs: "Logs",
  settings: "Settings"
};

function debounce(fn, ms) {
  var timer = null;
  return function () {
    clearTimeout(timer);
    timer = setTimeout(fn, ms);
  };
}

export function initEvents(ctx) {
  initMenus();
  initNav(ctx);
  initTopBar(ctx);
  initFilters(ctx);
  initSorting(ctx);
  initPrefs(ctx);
  initShortcuts(ctx);
}

function initMenus() {
  document.addEventListener("click", function () { closeMenu(); });
  document.addEventListener("keydown", function (e) { if (e.key === "Escape") closeMenu(true); });
  window.addEventListener("resize", function () { closeMenu(); });
  window.addEventListener("scroll", function (ev) {
    if (ev && ev.target && ev.target.classList && ev.target.classList.contains("menu")) return;
    closeMenu();
  }, true);
}

function initNav(ctx) {
  var loadAccounts = ctx.loadAccounts;
  var refreshLogs = ctx.refreshLogs;
  var syncHash = ctx.syncHash;

  document.querySelectorAll("nav button").forEach(function (b) {
    b.onclick = function () {
      document.querySelectorAll("nav button").forEach(function (x) {
        x.classList.remove("on");
        x.removeAttribute("aria-current");
      });
      document.querySelectorAll("section").forEach(function (x) { x.classList.remove("on"); });
      b.classList.add("on");
      b.setAttribute("aria-current", "page");
      var tab = b.dataset.tab;
      $("#tab-" + tab).classList.add("on");
      var topTitle = $("#topTitle");
      if (topTitle) topTitle.textContent = t(TAB_TITLES[tab] || tab);
      if (tab === "logs") refreshLogs();
      if (tab === "accounts") loadAccounts();
      syncHash(tab);
    };
  });
}

function initTopBar(ctx) {
  var refresh = ctx.refresh;
  var refreshLogs = ctx.refreshLogs;

  $("#logout").onclick = function () {
    clearPw();
    location.replace("/login");
  };
  $("#refresh").onclick = function () {
    var btn = $("#refresh");
    setBusy(btn, true);
    var p = refresh();
    if ($("#tab-logs").classList.contains("on")) p = Promise.all([p, refreshLogs()]);
    Promise.resolve(p).finally(function () { setBusy(btn, false); });
  };
  $("#importLocal").onclick = function () {
    var btn = $("#importLocal");
    setBusy(btn, true);
    Promise.resolve(accountOp("import", {})).finally(function () { setBusy(btn, false); });
  };
  $("#addManual").onclick = function () {
    var key = $("#manualKey").value.trim();
    if (!key) { toast(t("Enter an API key"), "err"); return; }
    var btn = $("#addManual");
    var grp = $("#manualGroup") ? $("#manualGroup").value.trim() : "";
    setBusy(btn, true);
    var body = { api_key: key, name: $("#manualName").value.trim() };
    if (grp) body.group = grp;
    accountOp("manual", body).then(function (ok) {
      if (!ok) return;
      $("#manualKey").value = ""; $("#manualName").value = "";
      if ($("#manualGroup")) $("#manualGroup").value = "";
    }).finally(function () { setBusy(btn, false); });
  };
  $("#checkinAll").onclick = function () {
    var btn = $("#checkinAll");
    setBusy(btn, true);
    Promise.resolve(checkin(null)).finally(function () { setBusy(btn, false); });
  };
  $("#acctBulk").onclick = function (ev) {
    if (ev && ev.stopPropagation) ev.stopPropagation();
    var grp = String(($("#acctGroup") || {}).value || "").trim();
    var scope = grp || t("Entire pool");
    var items = [
      { label: "Refresh stale quota", fn: function () {
        checkin(grp ? { group: grp, stale_only: true } : { stale_only: true });
      }}
    ];
    if (grp) {
      items.push({ label: "Refresh group quota", fn: function () {
        checkin({ group: grp });
      }});
    }
    items.push({ sep: true });
    items.push(
      { label: "Bulk bind proxies", fn: function () {
        confirmDialog({
          title: t("Bulk bind proxies"),
          rows: [
            { label: t("Scope"), value: scope, mono: Boolean(grp) },
            { label: t("New exit"), value: t("Random assignment from the proxy pool") }
          ],
          message: t("Assigns exits only to accounts without a proxy, leaving existing config untouched."),
          okText: t("Assign")
        }).then(function (ok) {
          if (ok) accountOp("assign-proxy", grp ? { group: grp } : {});
        });
      }},
      { label: "Bulk rebind proxies", danger: true, fn: function () {
        confirmDialog({
          title: t("Bulk rebind proxies"),
          rows: [
            { label: t("Scope"), value: scope, mono: Boolean(grp) },
            { label: t("New exit"), value: t("Random assignment from the proxy pool") }
          ],
          message: t("Overwrites the existing proxies of every account in scope; subsequent requests move to the newly assigned exit."),
          okText: t("Reassign"),
          danger: true
        }).then(function (ok) {
          if (ok) accountOp("assign-proxy", grp ? { group: grp, reassign: true } : { reassign: true });
        });
      }},
      { label: "Bulk assign machine IDs", fn: function () {
        confirmDialog({
          title: t("Bulk assign machine IDs"),
          rows: [
            { label: t("Scope"), value: t("Entire pool"), mono: false },
            { label: t("New machine"), value: t("Generate dedicated ID") }
          ],
          message: t("Generates dedicated IDs for accounts in the entire pool that lack a machine fingerprint (existing fingerprints are not overwritten)."),
          okText: t("Assign")
        }).then(function (ok) {
          if (ok) accountOp("assign-machine", {});
        });
      }}
    );
    if (grp) {
      items.push({ sep: true });
      items.push({ label: "Move current group", fn: function () {
        promptDialog({
          title: t("Move current group"),
          message: t("Move all accounts in group {g} to a new group", { g: grp }),
          label: t("New group name"),
          value: "default",
          okText: t("Save")
        }).then(function (next) {
          if (next === null) return;
          next = String(next).trim();
          if (!next) { toast(t("Group cannot be blank"), "err"); return; }
          accountOp("set-group", { from_group: grp, group: next });
        });
      }});
    }
    openMenu($("#acctBulk"), items);
  };
  $("#refreshModels").onclick = function () {
    var btn = $("#refreshModels");
    setBusy(btn, true);
    toast(t("Refreshing catalog from upstream…"));
    api("/admin/api/models", { method: "POST", body: {} }).then(function (r) {
      toast(t("Model catalog updated: {n} models", { n: r.count }), "ok");
      return refresh();
    }).catch(function (e) { toast(t("Refresh failed: {msg}", { msg: e.message }), "err"); })
      .finally(function () { setBusy(btn, false); });
  };
  $("#addKey").onclick = function () {
    var btn = $("#addKey");
    setBusy(btn, true);
    api("/admin/api/keys", { method: "POST", body: { name: $("#keyName").value.trim(), group: $("#keyGroup").value.trim() } }).then(function (r) {
      $("#keyName").value = "";
      secretDialog({
        title: t("API key created"),
        message: t("API key created — copy it now, or reveal/copy it anytime from the list."),
        secret: r.key
      });
      return refresh();
    }).catch(function (e) { toast(t("Create failed: {msg}", { msg: e.message }), "err"); })
      .finally(function () { setBusy(btn, false); });
  };

  var copyBaseBtn = $("#copyBaseUrl");
  if (copyBaseBtn) {
    copyBaseBtn.onclick = function () {
      var url = location.origin + "/v1";
      copyText(url).then(function () {
        toast(t("Copied Base URL: {u}", { u: url }), "ok");
      }).catch(function () {
        toast(t("Copy failed"), "err");
      });
    };
  }

  $("#reloadLogs").onclick = function () {
    var btn = $("#reloadLogs");
    setBusy(btn, true);
    Promise.resolve(refreshLogs()).finally(function () { setBusy(btn, false); });
  };

  var liveTimer = null;
  function setLive(on) {
    if (on && !liveTimer) {
      liveTimer = setInterval(function () {
        if (document.visibilityState !== "visible") return;
        if (!$("#tab-logs").classList.contains("on")) return;
        refreshLogs();
      }, 5000);
    } else if (!on && liveTimer) {
      clearInterval(liveTimer);
      liveTimer = null;
    }
    var b = $("#logLive");
    if (b) {
      b.setAttribute("aria-pressed", on ? "true" : "false");
      b.classList.toggle("on", on);
    }
  }
  $("#logLive").onclick = function () {
    var on = $("#logLive").getAttribute("aria-pressed") !== "true";
    setLive(on);
    if (on) refreshLogs();
  };
  $("#clearLogs").onclick = function () {
    confirmDialog({title: t("Clear"), message: t("Clear all logs?"), danger: true}).then(function (ok) {
      if (!ok) return;
      api("/admin/api/logs", { method: "DELETE" }).then(function () { toast(t("Cleared"), "ok"); return refreshLogs(); })
        .catch(function (e) { toast(t("Failed: {msg}", { msg: e.message }), "err"); });
    });
  };
  $("#clearStats").onclick = function () {
    confirmDialog({title: t("Reset stats"), message: t("Reset statistics?"), danger: true}).then(function (ok) {
      if (!ok) return;
      api("/admin/api/stats", { method: "DELETE" }).then(function () { toast(t("Reset"), "ok"); return refresh(); })
        .catch(function (e) { toast(t("Failed: {msg}", { msg: e.message }), "err"); });
    });
  };
  $("#logLimit").onchange = refreshLogs;
}

function initFilters(ctx) {
  var loadAccounts = ctx.loadAccounts;
  var refreshLogs = ctx.refreshLogs;
  var syncHash = ctx.syncHash;
  var state = ctx.state || {};

  /* ---- Model catalog filters ---- */
  var modelFilter = $("#modelFilter");
  var modelBilling = $("#modelBillingFilter");
  if (modelFilter) {
    modelFilter.oninput = debounce(function () {
      if (state.overview) renderModels(state.overview);
    }, 150);
  }
  if (modelBilling) {
    modelBilling.onchange = function () {
      if (state.overview) renderModels(state.overview);
    };
  }

  /* ---- Account filters ---- */
  function applyAcctFilters() {
    ui.acctPage = 0;
    syncHash("accounts");
    loadAccounts();
  }
  $("#acctFilterApply").onclick = applyAcctFilters;
  $("#acctFilterClear").onclick = function () {
    $("#acctGroup").value = ""; $("#acctStatus").value = ""; $("#acctQuery").value = "";
    applyAcctFilters();
  };
  $("#acctStatus").onchange = applyAcctFilters;

  var acctQueryDebounced = debounce(applyAcctFilters, 250);
  $("#acctGroup").onkeydown = $("#acctQuery").onkeydown = function (ev) {
    if (ev.key === "Enter") applyAcctFilters();
  };
  $("#acctGroup").oninput = $("#acctQuery").oninput = acctQueryDebounced;

  /* ---- Log filters ---- */
  function syncErrOnlyBtn() {
    var b = $("#logErrOnly");
    if (!b) return;
    var v = parseInt($("#logMinStatus").value || "0", 10);
    var on = v >= 400;
    b.classList.toggle("on", on);
    b.setAttribute("aria-pressed", on ? "true" : "false");
  }
  var errBtn = $("#logErrOnly");
  if (errBtn) {
    errBtn.onclick = function () {
      var cur = parseInt($("#logMinStatus").value || "0", 10);
      $("#logMinStatus").value = cur >= 400 ? "" : "400";
      syncErrOnlyBtn();
      syncHash("logs");
      refreshLogs();
    };
  }
  $("#logFilterApply").onclick = function () { syncErrOnlyBtn(); syncHash("logs"); refreshLogs(); };
  $("#logFilterClear").onclick = function () {
    $("#logEndpoint").value = ""; $("#logAccount").value = ""; $("#logMinStatus").value = "";
    $("#logKeyword").value = ""; $("#logSince").value = "";
    syncErrOnlyBtn();
    syncHash("logs");
    refreshLogs();
  };
  $("#logEndpoint").onchange = function () { syncHash("logs"); refreshLogs(); };
  $("#logSince").onchange = function () { syncHash("logs"); refreshLogs(); };
  $("#logMinStatus").onchange = function () { syncErrOnlyBtn(); syncHash("logs"); refreshLogs(); };
  var logQueryDebounced = debounce(function () { syncHash("logs"); refreshLogs(); }, 250);
  $("#logKeyword").onkeydown = $("#logAccount").onkeydown = $("#logMinStatus").onkeydown = function (ev) {
    if (ev.key === "Enter") { syncErrOnlyBtn(); syncHash("logs"); refreshLogs(); }
  };
  $("#logKeyword").oninput = $("#logAccount").oninput = logQueryDebounced;
}

function initSorting(ctx) {
  var loadAccounts = ctx.loadAccounts;
  var state = ctx.state || {};
  function wireSort(sel, name, onChange) {
    document.querySelectorAll(sel + " th[data-sort]").forEach(function (th) {
      th.tabIndex = 0;
      th.setAttribute("aria-sort", "none");
      function trigger() {
        toggleSort(name, th.getAttribute("data-sort"));
        markSort(sel, sortState[name]);
        onChange();
      }
      th.addEventListener("click", trigger);
      th.addEventListener("keydown", function (ev) {
        if (ev.key === "Enter" || ev.key === " ") {
          ev.preventDefault();
          trigger();
        }
      });
    });
  }
  wireSort("#acctTable", "accounts", function () { ui.acctPage = 0; loadAccounts(); });
  wireSort("#modelTable", "models", function () { if (state.overview) renderModels(state.overview); });
  wireSort("#keyTable", "keys", function () { if (state.overview) renderKeys(state.overview); });
  wireSort("#logTable", "logs", function () { renderLogs(state.logs || []); });
}

function initPrefs(ctx) {
  var loadAccounts = ctx.loadAccounts;
  $("#acctMask").checked = !!ui.mask;
  $("#acctMask").onchange = function () {
    ui.mask = !!this.checked;
    try { localStorage.setItem("autodeepai_acct_mask", ui.mask ? "1" : "0"); } catch { /* ignore */ }
    loadAccounts();
  };
}

function initShortcuts() {
  document.addEventListener("keydown", function (ev) {
    if (ev.ctrlKey || ev.metaKey || ev.altKey) return;
    var tag = (ev.target && ev.target.tagName) ? ev.target.tagName.toUpperCase() : "";
    if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") return;
    if (document.querySelector("dialog[open], .select-menu, .menu")) return;

    var tabs = ["overview", "accounts", "keys", "logs", "settings"];
    var idx = parseInt(ev.key, 10);
    if (idx >= 1 && idx <= tabs.length) {
      var btn = document.querySelector('nav.nav button[data-tab="' + tabs[idx - 1] + '"]');
      if (btn) btn.click();
      return;
    }
    if (ev.key === "/") {
      var search = null;
      if ($("#tab-accounts").classList.contains("on")) search = $("#acctQuery");
      else if ($("#tab-logs").classList.contains("on")) search = $("#logKeyword");
      else if ($("#tab-overview").classList.contains("on")) search = $("#modelFilter");
      if (search) { ev.preventDefault(); search.focus(); search.select(); }
      return;
    }
    if (ev.key === "r" || ev.key === "R") {
      var ref = $("#refresh");
      if (ref && !ref.disabled) ref.click();
    }
  });
}
