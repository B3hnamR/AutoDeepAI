// Overview page rendering: KPI cards, runtime health, endpoint latency, model catalog.

import { t } from './copy.js';
import { fmtTime, fmtNum, fmtCost, fmtCompact, fmtPercent, perSecondText } from './format.js';
import { $, mk, cell, row, pill, emptyRow, copyText } from './dom.js';
import { toast } from './ui.js';
import { sortState, sortCopy } from './table.js';
import { renderVersion } from './version.js';

function setHealth(cls, text) {
  var el = $("#health");
  if (!el) return;
  el.className = "badge " + cls;
  el.textContent = "";
  el.appendChild(mk("i", "dot"));
  el.appendChild(mk("span", null, text));
}

function renderHealth(h) {
  if (!h) return;
  var ready = h.ready || 0, total = h.accounts || 0;
  var degraded = h.degraded || 0;
  var healthCls = "";
  if (total === 0) healthCls = "";
  else if (ready > 0) healthCls = degraded > 0 ? "warn" : "ok";
  else healthCls = "warn";
  var text = degraded > 0
    ? t("Accounts {a}/{b} ready · {d} recent failures · models {c}", { a: ready, b: total, d: degraded, c: h.models || 0 })
    : t("Accounts {a}/{b} ready · models {c}", { a: ready, b: total, c: h.models || 0 });
  setHealth(healthCls, text);
  $("#health").title = text;
  var logoutBtn = $("#logout");
  if (logoutBtn) logoutBtn.classList.toggle("hidden", !h.admin_required);
  renderVersion(h.version);
}

export function loadHealth() {
  fetch("/health").then(function (r) { return r.json(); }).then(renderHealth)
    .catch(function () { setHealth("err", t("unreachable")); });
}

function renderSealBadge(d) {
  var el = $("#acctSealBadge");
  if (!el || d.encrypted === undefined) return;
  el.classList.remove("hidden", "ok", "warn");
  el.classList.add(d.encrypted ? "ok" : "warn");
  el.textContent = t(d.encrypted ? "State file is encrypted" : "State file is not encrypted");
}

function renderNavCounts(d) {
  var acctBadge = $("#navAcctBadge");
  if (acctBadge) {
    var total = Number(d.accounts || 0), ready = Number(d.ready || 0);
    if (total > 0) {
      acctBadge.textContent = ready + "/" + total;
      acctBadge.classList.remove("hidden", "warn");
      if (ready === 0) acctBadge.classList.add("warn");
    } else {
      acctBadge.classList.add("hidden");
    }
  }
  var keysBadge = $("#navKeysBadge");
  if (keysBadge) {
    var n = Array.isArray(d.keys) ? d.keys.length : 0;
    if (n > 0) {
      keysBadge.textContent = String(n);
      keysBadge.classList.remove("hidden");
    } else {
      keysBadge.classList.add("hidden");
    }
  }
}

export function renderOverview(d) {
  renderKpis(d);
  renderRuntime(d);
  renderEndpointLatency(d);
  renderModels(d);
  renderSealBadge(d);
  renderNavCounts(d);
}

function fmtMs(v) {
  return v > 0 ? String(Math.round(v)) : "—";
}

function runtimeItem(label, value, sub, cls) {
  var box = mk("div", "runtime-item" + (cls ? " " + cls : ""));
  box.appendChild(mk("div", "k", label));
  box.appendChild(mk("div", "v", value));
  if (sub) box.appendChild(mk("div", "s", sub));
  return box;
}

export function renderRuntime(d) {
  var box = $("#runtimeBody");
  if (!box) return;
  box.textContent = "";
  var lat = d.latency || {};
  var ci = d.checkin || {};
  var errs = d.upstream_errors || [];
  var top = errs.length ? errs[0] : null;
  var checkinCls = (ci.timeouts || 0) > 0 ? "warn" : "";
  var errCls = top && top.status >= 500 ? "err" : (top ? "warn" : "");

  box.appendChild(runtimeItem(
    t("Request latency P50 / P95"),
    fmtMs(lat.p50_ms) + " / " + fmtMs(lat.p95_ms) + " ms",
    t("P99 {v} ms", { v: fmtMs(lat.p99_ms) })));

  box.appendChild(runtimeItem(
    t("Check-in P95"),
    fmtMs(ci.p95_ms) + " ms",
    t("Attempts {a} · blocked {b} · timed out {x}", {
      a: fmtNum(ci.attempts), b: fmtNum(ci.blocked), x: fmtNum(ci.timeouts)
    }), checkinCls));

  box.appendChild(runtimeItem(
    t("Shape fallbacks"),
    fmtNum(d.fallback_total || 0),
    t("system-patch retries")));

  var drift = Number(d.lane_drift || 0);
  box.appendChild(runtimeItem(
    t("Upstream lane"),
    (d.lane || "—") + " / " + (d.lane_upstream || "—"),
    drift > 0
      ? t("Upstream is {n} ahead: the client already moved lanes — upgrade the gateway", { n: drift })
      : t("sent by gateway / reported by upstream"),
    drift > 0 ? "warn" : ""));

  box.appendChild(runtimeItem(
    t("Top upstream errors"),
    top ? top.code : t("none"),
    top ? (top.path + " ×" + fmtNum(top.count)) : t("No samples yet"), errCls));

  var cooling = Number(d.proxy_cooling || 0);
  var proofMode = d.proof || "off";
  var quotaDue = Number(d.quota_due || 0);
  box.appendChild(runtimeItem(
    t("Egress cooling / proof"),
    fmtNum(cooling),
    t("Proof {p} · {q} quota due", { p: proofMode, q: fmtNum(quotaDue) }),
    cooling > 0 ? "warn" : ""));

  var meta = $("#runtimeMeta");
  if (meta) meta.textContent = t("In-process metrics; reset on restart");
}

function renderEndpointLatency(d) {
  var strip = $("#endpointLatency");
  if (!strip) return;
  var byEp = d.latency_by_endpoint || {};
  var names = Object.keys(byEp).sort();
  strip.textContent = "";
  if (!names.length) {
    strip.classList.add("hidden");
    return;
  }
  strip.classList.remove("hidden");
  names.forEach(function (ep) {
    var m = byEp[ep] || {};
    var chip = mk("div", "ep-chip");
    chip.appendChild(mk("strong", null, ep));
    chip.appendChild(mk("span", null, "P50 " + fmtMs(m.p50_ms) + "ms · P95 " + fmtMs(m.p95_ms) + "ms"));
    strip.appendChild(chip);
  });
}

function hitRate(cached, total) {
  return total > 0 ? cached / total : NaN;
}

function freshTokens(s) {
  var fresh = (s.day_tokens_in || 0) - (s.day_cached_tokens || 0) - (s.day_cache_write_tokens || 0);
  return fresh > 0 ? fresh : 0;
}

function kpiBar(pct, tone) {
  var bar = mk("div", "kpi-bar");
  var fill = mk("div", "kpi-bar-fill" + (tone ? " " + tone : ""));
  var clamped = Math.max(0, Math.min(100, Number.isFinite(pct) ? pct : 0));
  fill.style.width = clamped.toFixed(1) + "%";
  bar.appendChild(fill);
  return bar;
}

function renderKpis(d) {
  var s = d.stats || {};
  var totReq = Number(s.total_requests || 0);
  var failReq = Number(s.failed_requests || 0);
  var failRatio = totReq > 0 ? (failReq / totReq) * 100 : 0;
  var ready = Number(d.ready || 0), totalAcct = Number(d.accounts || 0);
  var readyPct = totalAcct > 0 ? (ready / totalAcct) * 100 : 0;
  var dayHit = hitRate(s.day_cached_tokens, s.day_tokens_in);
  var dayHitPct = Number.isFinite(dayHit) ? dayHit * 100 : NaN;
  var allHit = hitRate(s.total_cached_tokens, s.total_tokens_in);

  var kpis = [
    {
      label: "Total requests",
      value: fmtNum(totReq),
      sub: totReq > 0 ? t("Success rate {p}", { p: (100 - failRatio).toFixed(1) + "%" }) : t("No traffic yet")
    },
    {
      label: "Failed requests",
      value: fmtNum(failReq),
      tone: failReq > 0 ? (failRatio >= 10 ? "err" : "warn") : "ok",
      sub: totReq > 0 ? t("{p} of total requests", { p: failRatio.toFixed(1) + "%" }) : t("0% error rate")
    },
    {
      label: "Output chars",
      value: fmtCompact(s.total_chars_out),
      sub: totReq > 0 ? t("~{n} chars / req", { n: fmtCompact(Math.round((s.total_chars_out || 0) / totReq)) }) : t("All-time output")
    },
    {
      label: "Total tokens in / out",
      value: fmtCompact(s.total_tokens_in) + " / " + fmtCompact(s.total_tokens_out),
      sub: t("All-time {r} cache hit", { r: fmtPercent(allHit, s.total_tokens_in > 0) })
    },
    {
      label: "Upstream cost",
      value: fmtCost(s.total_cost),
      sub: totReq > 0 && s.total_cost > 0 ? t("Avg {c} / req", { c: fmtCost(s.total_cost / totReq) }) : t("Cumulative estimate")
    },
    {
      label: "Accounts (ready/total)",
      value: ready + " / " + totalAcct,
      tone: totalAcct === 0 ? "" : (ready === 0 ? "err" : (ready < totalAcct ? "warn" : "ok")),
      sub: t("{f} fresh · {q} quota due", { f: fmtNum(d.quota_fresh || 0), q: fmtNum(d.quota_due || 0) }),
      bar: totalAcct > 0 ? kpiBar(readyPct, ready === 0 ? "err" : (ready < totalAcct ? "warn" : "ok")) : null
    },
    {
      label: "Today's tokens in / out",
      value: fmtCompact(s.day_tokens_in) + " / " + fmtCompact(s.day_tokens_out),
      sub: t("Read {c} · written {w}", { c: fmtCompact(s.day_cached_tokens), w: fmtCompact(s.day_cache_write_tokens) })
    },
    {
      label: "Cache hit rate (today)",
      value: fmtPercent(dayHit, s.day_tokens_in > 0),
      tone: Number.isFinite(dayHitPct) ? (dayHitPct >= 50 ? "ok" : (dayHitPct >= 20 ? "" : "warn")) : "",
      sub: t("Read {c} · write {w} · fresh {f}", {
        c: fmtCompact(s.day_cached_tokens),
        w: fmtCompact(s.day_cache_write_tokens),
        f: fmtCompact(freshTokens(s))
      }),
      bar: Number.isFinite(dayHitPct) ? kpiBar(dayHitPct, dayHitPct >= 50 ? "ok" : "warn") : null,
      title: t("read {c} · written {w} · fresh {f} / in {i} (all-time {r})", {
        c: fmtCompact(s.day_cached_tokens),
        w: fmtCompact(s.day_cache_write_tokens),
        f: fmtCompact(freshTokens(s)),
        i: fmtCompact(s.day_tokens_in),
        r: fmtPercent(allHit, s.total_tokens_in > 0)
      })
    }
  ];

  var box = $("#kpis");
  box.setAttribute("aria-busy", "false");
  box.textContent = "";
  kpis.forEach(function (k) {
    var c = mk("div", "kpi" + (k.tone ? " " + k.tone : ""));
    c.appendChild(mk("div", "k", k.label));
    c.appendChild(mk("div", "v", k.value));
    if (k.sub) c.appendChild(mk("div", "kpi-sub", k.sub));
    if (k.bar) c.appendChild(k.bar);
    if (k.title) c.title = k.title;
    box.appendChild(c);
  });
}

var modelSortGetters = {
  id: function (m) { return m.id || ""; },
  name: function (m) { return m.name || m.id || ""; },
  billing: function (m) { return m.premier ? 1 : 0; },
  theos: function (m) { return Number(m.theosPerRequest || 0); },
  theos2: function (m) { return perSecondText(m); },
  context: function (m) { return Number(m.contextWindow || 0); },
  max: function (m) { return Number(m.maxTokens || 0); },
  api: function (m) { return m.api || "chat"; },
  input: function (m) { return (m.input || []).join(",") + (m.reasoning ? ",r" : ""); }
};

function isModelFree(m, price) {
  return (m.free === undefined)
    ? (!m.premier && (price === "—" || String(price) === "0"))
    : Boolean(m.free);
}

function modelRow(m, defaultModel) {
  var price = (m.theosPerRequest === undefined || m.theosPerRequest === null) ? "—" : m.theosPerRequest;
  var free = isModelFree(m, price);

  var idCell = cell("");
  var idBtn = mk("span", "mono copyable", m.id);
  idBtn.title = t("Click to copy model ID");
  idBtn.tabIndex = 0;
  idBtn.setAttribute("role", "button");
  function doCopy() {
    copyText(m.id).then(function () {
      toast(t("Copied model ID: {id}", { id: m.id }), "ok");
    }).catch(function () { toast(t("Copy failed"), "err"); });
  }
  idBtn.addEventListener("click", doCopy);
  idBtn.addEventListener("keydown", function (ev) {
    if (ev.key === "Enter" || ev.key === " ") { ev.preventDefault(); doCopy(); }
  });
  idCell.appendChild(idBtn);
  if (defaultModel && m.id === defaultModel) {
    idCell.appendChild(mk("span", "badge accent", t("default")));
    idCell.classList.add("row");
  }

  var billingCell = cell("");
  billingCell.appendChild(pill(free ? "free" : "premier", free ? "ok" : "accent"));

  var inputCell = cell("");
  var chips = mk("div", "chips");
  (m.input || []).forEach(function (inp) {
    chips.appendChild(mk("span", "chip", inp));
  });
  if (m.reasoning) chips.appendChild(mk("span", "chip", t("reasoning")));
  if (!chips.children.length) chips.textContent = "—";
  inputCell.appendChild(chips);

  return row([
    idCell,
    cell(m.name || m.id),
    billingCell,
    cell(price, "mono"),
    cell(perSecondText(m), "mono muted"),
    cell(fmtNum(m.contextWindow), "mono"),
    cell(fmtNum(m.maxTokens), "mono"),
    cell(m.api || "chat", "mono muted"),
    inputCell
  ]);
}

export function renderModels(d) {
  if (!d) return;
  var allModels = d.models || [];
  var kw = String(($("#modelFilter") || {}).value || "").trim().toLowerCase();
  var tier = String(($("#modelBillingFilter") || {}).value || "").trim();

  var filtered = allModels.filter(function (m) {
    if (kw) {
      var hay = ((m.id || "") + " " + (m.name || "") + " " + (m.api || "")).toLowerCase();
      if (!hay.includes(kw)) return false;
    }
    if (tier) {
      var price = (m.theosPerRequest === undefined || m.theosPerRequest === null) ? "—" : m.theosPerRequest;
      var free = isModelFree(m, price);
      if (tier === "free" && !free) return false;
      if (tier === "premier" && free) return false;
    }
    return true;
  });

  $("#modelsMeta").textContent = t("{n}/{total} · Updated {t} · default {m}",
    { n: filtered.length, total: allModels.length, t: fmtTime(d.models_updated), m: d.default_model || "-" });
  var tb = $("#models");
  tb.textContent = "";
  var models = sortCopy(filtered, sortState.models, modelSortGetters);
  if (!models.length) {
    tb.appendChild(emptyRow(9, allModels.length ? "No models match the current filter" : "none"));
    return;
  }
  models.forEach(function (m) { tb.appendChild(modelRow(m, d.default_model)); });
}
