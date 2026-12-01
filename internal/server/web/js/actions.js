// Account / API key mutation actions and quota probing.

import { api } from './api.js';
import { toast } from './ui.js';
import { t } from './copy.js';

let reload = function () { return Promise.resolve(); };
export function setReload(fn) { if (typeof fn === "function") reload = fn; }

export function accountOp(action, extra){
  var body = { action: action };
  if (extra) for (var k in extra) body[k] = extra[k];
  return api("/admin/api/accounts", {method:"POST", body:body}).then(function(r){
    if (r && r.ok === false) {
      toast(t("Account not found"), "err");
      return Promise.resolve(reload()).then(function(){ return false; });
    }
    if (r && typeof r.assigned === "number") {
      toast(t("Action complete: assigned {n} accounts", { n: r.assigned }), "ok");
    } else if (r && typeof r.cleared === "number") {
      toast(t("Action complete: cleared proxies from {n} accounts", { n: r.cleared }), "ok");
    } else if (r && typeof r.moved === "number") {
      toast(t("Action complete: moved {n} accounts", { n: r.moved }), "ok");
    } else if (r && typeof r.count === "number") {
      toast(t("Imported {n} account(s)", { n: r.count }), "ok");
    } else {
      toast(t("Operation succeeded"), "ok");
    }
    return Promise.resolve(reload()).then(function(){ return true; });
  }).catch(function(e){
    toast(t("Failed: {msg}", { msg: e.message }), "err");
    if (e && e.status === 404) return Promise.resolve(reload()).then(function(){ return false; });
    return false;
  });
}

export function keyOp(kind, key){
  return api("/admin/api/keys?" + kind + "=" + encodeURIComponent(key), {method:"DELETE"})
    .then(function(){ toast(t("Operation succeeded"), "ok"); return reload(); })
    .catch(function(e){
      toast(t("Failed: {msg}", { msg: e.message }), "err");
      if (e && e.status === 404) return reload();
    });
}

export function keySetGroup(key, group){
  return api("/admin/api/keys", {method:"POST", body:{action:"set-group", key:key, group:group}})
    .then(function(){ toast(t("Operation succeeded"), "ok"); return reload(); })
    .catch(function(e){
      toast(t("Failed: {msg}", { msg: e.message }), "err");
      if (e && e.status === 404) return reload();
    });
}

export function keyReveal(key){
  return api("/admin/api/keys", {method:"POST", body:{action:"reveal", key:key}})
    .then(function(r){ return (r && r.key) ? String(r.key) : ""; })
    .catch(function(e){
      toast(t("Failed: {msg}", { msg: e.message }), "err");
      if (e && e.status === 404) reload();
      return "";
    });
}

export function checkin(target){
  var opts = (target && typeof target === "object") ? target : (target ? { id: target } : {});
  if (opts.id) {
    toast(t("Querying upstream quota…"));
    return api("/admin/api/checkin", {method:"POST", body:{id:opts.id}}).then(function(r){
      return finishCheckin(r.probed || 0, (r.results || []).filter(function(x){ return !x.ok; }));
    }).catch(function(e){ toast(t("Query failed: {msg}", { msg: e.message }), "err"); });
  }
  toast(t("Querying upstream quota…"));
  var done = 0, bad = [], rounds = 0;
  function step(){
    rounds++;
    var reqBody = { limit: 100 };
    if (opts.group) reqBody.group = opts.group;
    if (opts.stale_only) reqBody.stale_only = true;
    return api("/admin/api/checkin", {method:"POST", body:reqBody}).then(function(r){
      done += r.probed || 0;
      bad = bad.concat((r.results || []).filter(function(x){ return !x.ok; }));
      if (r.remaining > 0 && rounds < 30) return step();
      return finishCheckin(done, bad);
    });
  }
  return step().catch(function(e){ toast(t("Query failed: {msg}", { msg: e.message }), "err"); });
}

export function finishCheckin(done, bad){
  var detail = bad.length
    ? "\n" + bad.slice(0, 5).map(function(x){ return x.name + ": " + x.err; }).join("\n")
    : "";
  toast(t("Quota refresh complete: {n} accounts, {f} failed", { n: done, f: bad.length }) + detail,
    bad.length ? "err" : "ok");
  return reload();
}
