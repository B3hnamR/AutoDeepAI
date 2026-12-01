// Settings page form fill + alias JSON status indicator.

import { $ } from '../dom.js';
import { t } from '../copy.js';
import { syncSelect } from '../select.js';

export function updateAliasesBadge() {
  var badge = $("#sAliasesStatus");
  var ta = $("#sAliases");
  if (!badge || !ta) return;
  badge.classList.remove("ok", "err");
  try {
    var parsed = JSON.parse(ta.value || "{}");
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
      badge.classList.add("err");
      badge.textContent = t("Must be JSON object");
      return false;
    }
    badge.classList.add("ok");
    badge.textContent = t("Valid JSON ({n})", { n: Object.keys(parsed).length });
    return true;
  } catch {
    badge.classList.add("err");
    badge.textContent = t("Invalid JSON");
    return false;
  }
}

export function renderSettings(s){
  var num = function(v){ return (v === undefined || v === null) ? "" : String(v); };
  $("#sTimeout").value = num(s.request_timeout_sec);
  $("#sRetries").value = num(s.max_retries);
  $("#sLogKeep").value = num(s.log_keep);
  $("#sCors").value = s.cors_origin || "";
  $("#sFallback").value = s.fallback_model || "";
  $("#sStrict").checked = !!s.strict_model;
  $("#sRps").value = num(s.rate_limit_rps);
  $("#sBurst").value = num(s.rate_limit_burst);
  $("#sConcurrency").value = num(s.key_concurrency);
  $("#sCheckinBlock").value = num(s.checkin_block_ms);
  $("#sBodyCap").value = num(s.context_body_bytes);
  $("#sBodyCapMode").value = s.body_cap_mode || "warn";
  syncSelect($("#sBodyCapMode"));
  $("#sNonStream").value = num(s.nonstream_budget_sec);
  $("#sStreamIdle").value = num(s.stream_idle_sec);
  $("#sFirstByte").value = num(s.first_byte_sec);
  $("#sPresetShape").checked = !!s.preset_desktop_shape;
  if ($("#sShowInTray")) $("#sShowInTray").checked = !!s.show_in_tray;
  if ($("#sCloseToTray")) $("#sCloseToTray").checked = !!s.close_to_tray;
  $("#sAliases").value = JSON.stringify(s.model_aliases || {}, null, 2);
  updateAliasesBadge();
  var pw = $("#sPw");
  var phKey = s.admin_password_set ? "Set; leave blank to keep" : "Not set";
  pw.__ph = phKey;
  pw.placeholder = t(phKey);
}
