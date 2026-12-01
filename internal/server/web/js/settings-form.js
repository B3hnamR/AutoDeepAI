// Save action and helpers for the settings form.

import { $, setBusy } from './dom.js';
import { toast } from './ui.js';
import { api, setPw } from './api.js';
import { t } from './copy.js';
import { renderSettings, updateAliasesBadge } from './render/settings.js';

export function initSettingsForm(opts) {
  var refresh = (opts && opts.refresh) || function () {};

  var aliasesTa = $("#sAliases");
  if (aliasesTa) {
    aliasesTa.addEventListener("input", updateAliasesBadge);
  }

  var fmtBtn = $("#sAliasesFmt");
  if (fmtBtn) {
    fmtBtn.onclick = function () {
      try {
        var parsed = JSON.parse(($("#sAliases").value || "{}").trim() || "{}");
        $("#sAliases").value = JSON.stringify(parsed, null, 2);
        updateAliasesBadge();
      } catch {
        toast(t("Model aliases are not valid JSON"), "err");
      }
    };
  }

  var pwEye = $("#sPwEye");
  if (pwEye) {
    pwEye.onclick = function () {
      var pwInput = $("#sPw");
      if (!pwInput) return;
      var show = pwInput.type === "password";
      pwInput.type = show ? "text" : "password";
      pwEye.setAttribute("aria-pressed", show ? "true" : "false");
      pwEye.setAttribute("aria-label", show ? "Hide password" : "Show password");
      pwEye.title = show ? "Hide password" : "Show password";
      var eyeShow = $("#sPwEyeShow"), eyeHide = $("#sPwEyeHide");
      if (eyeShow) eyeShow.classList.toggle("hidden", show);
      if (eyeHide) eyeHide.classList.toggle("hidden", !show);
      pwInput.focus();
    };
  }

  $("#saveSettings").onclick = function () {
    var aliases;
    try { aliases = JSON.parse($("#sAliases").value || "{}"); }
    catch { toast(t("Model aliases are not valid JSON"), "err"); return; }
    if (!aliases || typeof aliases !== "object" || Array.isArray(aliases)) {
      toast(t("Model aliases must be a JSON object"), "err");
      return;
    }
    var body = {
      model_aliases: aliases,
      request_timeout_sec: parseInt($("#sTimeout").value, 10) || 0,
      max_retries: parseInt($("#sRetries").value, 10) || 0,
      log_keep: parseInt($("#sLogKeep").value, 10) || 0,
      cors_origin: $("#sCors").value.trim(),
      fallback_model: $("#sFallback").value.trim(),
      strict_model: $("#sStrict").checked,
      rate_limit_rps: parseFloat($("#sRps").value) || 0,
      rate_limit_burst: parseInt($("#sBurst").value, 10) || 0,
      key_concurrency: parseInt($("#sConcurrency").value, 10) || 0,
      checkin_block_ms: parseInt($("#sCheckinBlock").value, 10) || 0,
      context_body_bytes: parseInt($("#sBodyCap").value, 10) || 0,
      body_cap_mode: $("#sBodyCapMode").value,
      nonstream_budget_sec: parseInt($("#sNonStream").value, 10) || 0,
      stream_idle_sec: parseInt($("#sStreamIdle").value, 10) || 0,
      first_byte_sec: parseInt($("#sFirstByte").value, 10) || 0,
      preset_desktop_shape: $("#sPresetShape").checked,
      show_in_tray: !!($("#sShowInTray") && $("#sShowInTray").checked),
      close_to_tray: !!($("#sCloseToTray") && $("#sCloseToTray").checked)
    };
    var np = $("#sPw").value;
    if (np !== "") body.admin_password = np;
    var btn = $("#saveSettings");
    setBusy(btn, true);
    api("/admin/api/settings", { method: "POST", body: body }).then(function (r) {
      $("#sPw").value = "";
      toast(t("Settings saved"), "ok");
      renderSettings(r.settings || {});
      if (np !== "") setPw(np);
      return refresh();
    }).catch(function (e) { toast(t("Save failed: {msg}", { msg: e.message }), "err"); })
      .finally(function () { setBusy(btn, false); });
  };
}
