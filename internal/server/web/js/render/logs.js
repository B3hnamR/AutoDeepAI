// Request log rendering, summary strip, and row detail inspector.

import { $, mk, cell, row, pill, emptyRow } from '../dom.js';
import { t } from '../copy.js';
import { fmtTime, fmtNum, fmtCost, fmtCompact } from '../format.js';
import { sortCopy, sortState } from '../table.js';
import { detailDialog } from '../dialog.js';

var logSortGetters = {
  time: function(l){ return l.time || 0; },
  endpoint: function(l){ return l.endpoint || ""; },
  model: function(l){ return l.model || ""; },
  stream: function(l){ return l.stream ? 1 : 0; },
  status: function(l){ return l.status || 0; },
  latency: function(l){ return l.latency_ms || 0; },
  messages: function(l){ return l.messages || 0; },
  chars: function(l){ return (l.prompt_len || 0) + (l.output_len || 0); },
  tokens: function(l){ return (l.tokens_in || 0) + (l.tokens_out || 0); },
  cost: function(l){ return l.cost || 0; },
  account: function(l){ return l.account || ""; },
  err: function(l){ return l.err || ""; }
};

function renderLogsSummary(list) {
  var bar = $("#logsSummary");
  if (!bar) return;
  bar.textContent = "";
  if (!list.length) {
    bar.classList.add("hidden");
    return;
  }
  bar.classList.remove("hidden");
  var errs = 0, gone = 0, latSum = 0, tokIn = 0, tokOut = 0, cost = 0;
  list.forEach(function (l) {
    if (l.status === 499) gone++;
    else if (l.status >= 400) errs++;
    latSum += Number(l.latency_ms || 0);
    tokIn += Number(l.tokens_in || 0);
    tokOut += Number(l.tokens_out || 0);
    cost += Number(l.cost || 0);
  });
  var avgLat = Math.round(latSum / list.length);
  var items = [
    [t("Shown"), fmtNum(list.length)],
    [t("Errors"), fmtNum(errs) + (gone ? " (+" + fmtNum(gone) + " canceled)" : "")],
    [t("Avg latency"), fmtNum(avgLat) + "ms"],
    [t("Tokens in / out"), fmtCompact(tokIn) + " / " + fmtCompact(tokOut)],
    [t("Cost"), fmtCost(cost)]
  ];
  items.forEach(function (it) {
    var span = mk("span");
    span.appendChild(document.createTextNode(it[0] + ": "));
    span.appendChild(mk("strong", null, it[1]));
    bar.appendChild(span);
  });
}

function inspectLog(l) {
  var rows = [
    { label: t("Time"), value: fmtTime(l.time) },
    { label: t("Endpoint"), value: l.endpoint || "-" },
    { label: t("Model"), value: l.model || "-" },
    { label: t("Stream"), value: t(l.stream ? "yes" : "no"), mono: false },
    { label: t("Status"), value: String(l.status || "-") },
    { label: t("Latency"), value: fmtNum(l.latency_ms || 0) + " ms" },
    { label: t("Messages"), value: String(l.messages || 0) + (l.system ? " (system prompt present)" : " (no system prompt)"), mono: false },
    { label: t("Outbound body"), value: (l.body_bytes ? fmtNum(l.body_bytes) + " B" : "—") + (l.compacted ? " · compacted" : (l.body_near_cap ? " · near cap" : "")) },
    { label: t("Chars in / out"), value: fmtNum(l.prompt_len) + " / " + fmtNum(l.output_len) },
    { label: t("Tokens in / out"), value: fmtNum(l.tokens_in) + " / " + fmtNum(l.tokens_out) },
    { label: t("Cache read / write"), value: fmtNum(l.cached_tokens || 0) + " / " + fmtNum(l.cache_write_tokens || 0) },
    { label: t("Cost"), value: fmtCost(l.cost) },
    { label: t("Account"), value: l.account || "-" },
    { label: t("Session affinity"), value: l.affinity || "-" },
    { label: t("Prefix hash"), value: l.prefix || "-" }
  ];
  if (l.key) rows.push({ label: t("API Key"), value: l.key });
  if (l.ip) rows.push({ label: t("Client IP"), value: l.ip });
  if (l.ua) rows.push({ label: t("User-Agent"), value: l.ua });

  detailDialog({
    title: t("Request log details"),
    rows: rows,
    errorText: l.err || ""
  });
}

export function renderLogs(logs){
  var tb = $("#logs");
  tb.textContent = "";
  var list = logs || [];
  renderLogsSummary(list);
  if (!list.length) { tb.appendChild(emptyRow(13, "No logs yet")); return; }
  if (sortState.logs.key) {
    list = sortCopy(list, sortState.logs, logSortGetters);
  } else {
    list = list.slice();
  }
  list.forEach(function(l){ tb.appendChild(logRow(l)); });
}

function statusCell(l){
  var statusCls = l.status >= 400 ? "err" : "ok";
  if (l.status === 499) statusCls = "warn";
  var st = cell("");
  st.appendChild(pill(l.status, statusCls));
  return st;
}

function historyCell(l){
  var n = l.messages || 0;
  var c = cell(String(n) + (l.system ? " · sys" : ""), "mono muted");
  c.title = t("Messages fed back: {n} ({s})", { n: fmtNum(n), s: l.system ? t("with system prompt") : t("no system prompt") });
  return c;
}

function countCell(a, b){
  var c = cell(fmtCompact(a) + " / " + fmtCompact(b), "mono");
  c.title = fmtNum(a) + " / " + fmtNum(b);
  return c;
}

function sessionCell(l){
  if (!l.affinity && !l.prefix) return cell("-", "mono muted");
  var a = shortHash(l.affinity), p = shortHash(l.prefix);
  var c = cell(a + (p === "-" ? "" : " / " + p), "mono muted");
  c.title = t("Session {a} · prefix {p}; a changing prefix each turn = client rewriting system / tools; stable prefix with 0 hits = account switch or expired upstream TTL", {
    a: l.affinity || "-", p: l.prefix || "-"
  });
  return c;
}

function shortHash(v){
  if (!v) return "-";
  return v.length > 13 ? v.slice(0, 13) + "…" : v;
}

function logRow(l){
  var errCell = cell(l.err || "", "muted trunc");
  if (l.err) errCell.title = l.err;
  var charsCell = countCell(l.prompt_len, l.output_len);
  charsCell.classList.add("col-chars");
  var lat = Number(l.latency_ms || 0);
  var latCell = cell(fmtNum(lat) + "ms", "mono" + (lat >= 15000 ? " warn" : ""));
  var r = row([
    cell(fmtTime(l.time), "muted"),
    cell(l.endpoint || "-", "mono muted"),
    cell(l.model, "mono"),
    cell(t(l.stream ? "yes" : "no"), "mono col-stream"),
    statusCell(l),
    latCell,
    historyCell(l),
    charsCell,
    countCell(l.tokens_in, l.tokens_out),
    cell(fmtCost(l.cost), "mono col-cost"),
    sessionCell(l),
    cell(l.account, "mono"),
    errCell
  ]);
  r.classList.add("clickable");
  r.tabIndex = 0;
  r.title = t("Click to inspect full request telemetry");
  r.addEventListener("click", function () { inspectLog(l); });
  r.addEventListener("keydown", function (ev) {
    if (ev.key === "Enter" || ev.key === " ") {
      ev.preventDefault();
      inspectLog(l);
    }
  });
  return r;
}
