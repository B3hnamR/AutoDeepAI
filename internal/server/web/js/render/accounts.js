// Account rendering: server-paginated table + inline action menu + detail inspector.

import { $, mk, cell, row, pill, emptyRow, menuToggle, openMenu } from '../dom.js';
import { t } from '../copy.js';
import { fmtTime, theosText } from '../format.js';
import { ui } from '../state.js';
import { accountOp, checkin } from '../actions.js';
import { toast } from '../ui.js';
import { confirmDialog, promptDialog, detailDialog } from '../dialog.js';

function whoOf(a){
  return show(a.email || a.name || a.id, maskEmail);
}

function inspectAccount(a){
  var rows = [
    { label: t("ID"), value: a.id || "—" },
    { label: t("Email / Name"), value: whoOf(a) || "—", mono: false },
    { label: t("Username"), value: show(a.username) || "—" },
    { label: t("Group"), value: a.group || "default" },
    { label: t("Source"), value: a.source || "—", mono: false },
    { label: t("Key"), value: a.key || "—" },
    { label: t("Plan / Verified"), value: (a.is_pro ? "Pro" : (a.plan || "Free")) + " · " + t(a.email_verified ? "verified" : "unverified"), mono: false },
    { label: t("Status"), value: (a.enabled ? (a.status || "error") : "disabled") + " (" + t("{n} failures", { n: a.failures || 0 }) + ")", mono: false },
    { label: t("Theos balance"), value: theosText(a.theos) + (a.theos && a.theos.granted ? " (granted " + a.theos.granted + ")" : "") },
    { label: t("Quota refresh"), value: (a.theos && a.theos.refresh_at) ? a.theos.refresh_at : "—" },
    { label: t("Quota stale"), value: a.quota_due ? t("Yes (due for refresh)") : t("No (fresh)"), mono: false },
    { label: t("Proxy"), value: a.proxy || t("Direct") },
    { label: t("Fingerprint"), value: a.fingerprint || "—" },
    { label: t("Machine ID"), value: a.machine || (a.has_machine ? t("Configured") : t("None")) },
    { label: t("Last used"), value: fmtTime(a.last_used) },
    { label: t("Registered"), value: fmtTime(a.registered_at) }
  ];
  if (a.note) rows.push({ label: t("Note"), value: a.note, mono: false });
  detailDialog({
    title: t("Account details"),
    rows: rows,
    errorText: a.last_err || ""
  });
}

function rebindProxy(a){
  confirmDialog({
    title: a.proxy ? t("Rebind proxy") : t("Bind proxy"),
    rows: [
      { label: t("Account"), value: whoOf(a), mono: false },
      { label: t("Current exit"), value: a.proxy || t("Direct") },
      { label: t("New exit"), value: t("Random assignment from the proxy pool") }
    ],
    message: a.proxy
      ? t("After switching the exit, all subsequent requests from this account go through the new proxy (the old exit is no longer used).")
      : t("After assignment, all subsequent requests from this account go through a proxy."),
    okText: a.proxy ? t("Reassign") : t("Assign")
  }).then(function(ok){
    if (ok) accountOp("assign-proxy", {id: a.id, reassign: Boolean(a.proxy)});
  });
}

function clearProxy(a){
  confirmDialog({
    title: t("Clear proxy"),
    rows: [
      { label: t("Account"), value: whoOf(a), mono: false },
      { label: t("Current exit"), value: a.proxy },
      { label: t("New exit"), value: t("Direct") }
    ],
    message: t("After clearing, this account returns to direct and no longer goes through the proxy pool."),
    okText: t("Clear proxy"),
    danger: true
  }).then(function(ok){ if (ok) accountOp("assign-proxy", {id: a.id, clear: true}); });
}

function assignMachine(a){
  confirmDialog({
    title: t("Assign machine ID"),
    rows: [
      { label: t("Account"), value: whoOf(a), mono: false },
      { label: t("Current machine"), value: a.machine || t("None") },
      { label: t("New machine"), value: t("Generate dedicated ID") }
    ],
    message: t("Only fills empty values; existing IDs are never overwritten."),
    okText: t("Assign")
  }).then(function(ok){ if (ok) accountOp("assign-machine", {id: a.id}); });
}

function editGroup(a){
  promptDialog({title: t("Change group"), label: t("New group name"), value: a.group || "default", okText: t("Save")})
    .then(function(g){
      if (g === null) return;
      g = String(g).trim();
      if (!g) { toast(t("Group cannot be blank"), "err"); return; }
      accountOp("set-group", {id: a.id, group: g});
    });
}

function markVerified(a){
  confirmDialog({title: t("Confirm"), message: t("Mark {name} as e-mail verified?", {name: a.name || a.id})})
    .then(function(ok){ if (ok) accountOp("mark-verified", {id: a.id, email: a.email}); });
}

function removeAccount(a){
  confirmDialog({
    title: t("Delete account"),
    message: t("Delete account {name}?", {name: a.name || a.email || a.id}),
    danger: true
  }).then(function(ok){ if (ok) accountOp("remove", {id: a.id}); });
}

export function rowMenu(a){
  var m = menuToggle("Actions");
  m.addEventListener("click", function(ev){
    ev.stopPropagation();
    var items = [
      { label: "Inspect details", fn: function(){ inspectAccount(a); } },
      { label: "Quota", fn: function(){ checkin(a.id); } },
      { label: a.enabled ? "Disable" : "Enable", fn: function(){ accountOp("toggle", {id:a.id}); } }
    ];
    if (a.failures > 0 || a.last_err || a.status === "error" || a.status === "blocked") {
      items.push({ label: "Clear errors", fn: function(){ accountOp("clear-errors", {id:a.id}); } });
    }
    items.push({ sep: true });
    items.push({ label: a.proxy ? "Rebind proxy" : "Bind proxy", fn: function(){ rebindProxy(a); } });
    if (a.proxy) {
      items.push({ label: "Clear proxy", fn: function(){ clearProxy(a); } });
    }
    if (!a.has_machine) {
      items.push({ label: "Assign machine ID", fn: function(){ assignMachine(a); } });
    }
    items.push({ label: "Change group", fn: function(){ editGroup(a); } });
    if (!a.email_verified) {
      items.push({ label: "Mark verified", fn: function(){ markVerified(a); } });
    }
    items.push({ sep: true });
    items.push({ label: "Delete", danger: true, fn: function(){ removeAccount(a); } });
    openMenu(m, items);
  });
  return m;
}

export function maskEmail(s){
  s = String(s || "");
  var at = s.indexOf("@");
  if (at <= 0) return maskWord(s);
  return s.slice(0, 1) + "***" + s.slice(at);
}

export function maskWord(s){
  s = String(s || "");
  if (!s) return "";
  if (s.length <= 2) return s.slice(0, 1) + "*";
  return s.slice(0, 1) + "***" + (s.length > 4 ? s.slice(-1) : "");
}

function show(s, maskFn){
  if (!ui.mask) return s;
  return (maskFn || maskWord)(s);
}

export function renderAccounts(items, total){
  var tb = $("#accounts");
  tb.textContent = "";
  var accts = items || [];
  if (!accts.length) {
    tb.appendChild(emptyRow(10, total ? "No data on this page" : "No accounts yet — click \"Import desktop creds\" or \"Browser sign-in\""));
    updateAcctPager(total || 0);
    return;
  }
  accts.forEach(function(a){
    var statusCell = cell("");
    var statusWrap = mk("div", "row");
    if (a.enabled) {
      var okStatus = a.status === "ok";
      var label = a.status || "error";
      if (a.status === "unknown") label = "untested";
      var statusCls = "err";
      if (a.status === "unknown") statusCls = "warn";
      else if (okStatus) statusCls = "ok";
      statusWrap.appendChild(pill(label, statusCls));
    } else {
      statusWrap.appendChild(pill("disabled"));
    }
    if (a.last_err) {
      var errBtn = mk("button", "btn-mini err", t("Error"));
      errBtn.type = "button";
      errBtn.title = a.last_err;
      errBtn.addEventListener("click", function(ev){
        ev.stopPropagation();
        inspectAccount(a);
      });
      statusWrap.appendChild(errBtn);
    }
    statusCell.appendChild(statusWrap);

    var ops = cell("");
    ops.appendChild(rowMenu(a));

    var acctCell = cell("");
    var nameLink = mk("div", "copyable", show(a.email || a.name, maskEmail));
    nameLink.title = t("Click to inspect account details");
    nameLink.tabIndex = 0;
    nameLink.setAttribute("role", "button");
    nameLink.addEventListener("click", function(ev){ ev.stopPropagation(); inspectAccount(a); });
    nameLink.addEventListener("keydown", function(ev){
      if (ev.key === "Enter" || ev.key === " ") { ev.preventDefault(); inspectAccount(a); }
    });
    acctCell.appendChild(nameLink);
    acctCell.appendChild(mk("div", "muted mono", show(a.username) || ""));
    if (a.proxy) acctCell.appendChild(mk("div", "muted mono", a.proxy + (a.fingerprint ? " · " + a.fingerprint : "")));

    var planCell = cell("");
    var planWrap = mk("div", "chips");
    planWrap.appendChild(mk("span", a.is_pro ? "badge accent" : "badge", a.is_pro ? "Pro" : (a.plan || "Free")));
    if (a.email_verified) {
      planWrap.appendChild(mk("span", "badge ok", t("verified")));
    } else if (a.email || a.source === "register") {
      planWrap.appendChild(mk("span", "badge warn", t("unverified")));
    }
    planCell.appendChild(planWrap);

    var theosCell = cell("", "mono");
    var theosWrap = mk("div", "row");
    theosWrap.appendChild(mk("span", null, theosText(a.theos)));
    if (a.quota_due) {
      var stale = mk("span", "badge warn", t("due"));
      stale.title = t("Quota snapshot is due for refresh");
      theosWrap.appendChild(stale);
    }
    theosCell.appendChild(theosWrap);

    var r = row([
      acctCell, cell(a.group || "default", "mono"), cell(a.source, "muted"),
      cell(a.key, "mono"), planCell, theosCell,
      statusCell, cell(a.failures, "mono"), cell(fmtTime(a.last_used), "muted"), ops
    ]);
    if (a.last_err) r.title = a.last_err;
    if (a.theos && a.theos.refresh_at) r.title = (a.last_err ? a.last_err + "\n" : "") + t("Quota refresh: {t}", { t: a.theos.refresh_at });
    tb.appendChild(r);
  });
  updateAcctPager(total || 0);
}

export function updateAcctPager(total){
  var info = $("#acctInfo"), prev = $("#acctPrev"), next = $("#acctNext");
  if (!info || !prev || !next) return;
  var pages = Math.max(1, Math.ceil(total / ui.acctPageSize));
  if (!total) {
    info.textContent = t("{n} accounts", {n: 0});
    prev.disabled = true;
    next.disabled = true;
    return;
  }
  var from = ui.acctPage * ui.acctPageSize + 1;
  var to = Math.min(from + ui.acctPageSize - 1, total);
  info.textContent = t("{n} accounts · page {p}/{t} · showing {a}-{b}",
    {n: total, p: ui.acctPage + 1, t: pages, a: from, b: to});
  prev.disabled = ui.acctPage <= 0;
  next.disabled = ui.acctPage >= pages - 1;
}
