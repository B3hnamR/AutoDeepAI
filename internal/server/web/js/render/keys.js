// Gateway API key rendering.

import { $, mk, cell, row, pill, emptyRow, menuToggle, openMenu, copyText } from '../dom.js';
import { t } from '../copy.js';
import { fmtTime, fmtNum } from '../format.js';
import { sortCopy, sortState } from '../table.js';
import { keyOp, keySetGroup, keyReveal } from '../actions.js';
import { confirmDialog, promptDialog, secretDialog } from '../dialog.js';
import { toast } from '../ui.js';

export function keyMenu(k){
  var m = menuToggle("Actions");
  m.addEventListener("click", function(ev){
    ev.stopPropagation();
    openMenu(m, [
      { label: k.enabled ? "Disable" : "Enable", fn: function(){ keyOp("toggle", k.key); } },
      { label: "Change group", fn: function(){
        promptDialog({
          title: t("Change group"),
          label: t("Group bound to the API key (blank = all)"),
          value: k.group || "",
          okText: t("Save")
        }).then(function(g){
          if (g === null) return;
          keySetGroup(k.key, String(g).trim());
        });
      }},
      { sep: true },
      { label: "Delete", danger: true, fn: function(){
        confirmDialog({
          title: t("Delete key"),
          message: t("Delete this key?"),
          danger: true
        }).then(function(ok){
          if (ok) keyOp("key", k.key);
        });
      }}
    ]);
  });
  return m;
}

function keyCell(k){
  var td = cell("");
  var wrap = mk("div", "key-cell");
  var val = mk("span", "mono key-val", k.key || "");
  var revealed = "";
  var shown = false;

  function fetchFull(){
    if (revealed) return Promise.resolve(revealed);
    return keyReveal(k.key).then(function(full){
      if (full) revealed = full;
      return revealed;
    });
  }

  var toggleBtn = mk("button", "btn-mini", t("Show"));
  toggleBtn.type = "button";
  toggleBtn.setAttribute("aria-pressed", "false");
  toggleBtn.addEventListener("click", function(ev){
    ev.stopPropagation();
    if (shown) {
      shown = false;
      val.textContent = k.key || "";
      toggleBtn.textContent = t("Show");
      toggleBtn.setAttribute("aria-pressed", "false");
      return;
    }
    toggleBtn.disabled = true;
    fetchFull().then(function(full){
      toggleBtn.disabled = false;
      if (!full) return;
      shown = true;
      val.textContent = full;
      toggleBtn.textContent = t("Hide");
      toggleBtn.setAttribute("aria-pressed", "true");
    });
  });

  var copyBtn = mk("button", "btn-mini", t("Copy"));
  copyBtn.type = "button";
  copyBtn.addEventListener("click", function(ev){
    ev.stopPropagation();
    copyBtn.disabled = true;
    fetchFull().then(function(full){
      copyBtn.disabled = false;
      if (!full) return;
      return copyText(full).then(function(){
        toast(t("API key copied"), "ok");
      }).catch(function(){
        secretDialog({
          title: t("View full key"),
          message: t("Copy failed; copy the full API key below manually."),
          secret: full
        });
      });
    });
  });

  wrap.append(val, toggleBtn, copyBtn);
  td.appendChild(wrap);
  return td;
}

export function renderKeys(d){
  var tb = $("#keys");
  tb.textContent = "";
  var keys = sortCopy(d.keys || [], sortState.keys, {
    key: function(k){ return k.key || ""; },
    name: function(k){ return k.name || ""; },
    group: function(k){ return k.group || ""; },
    enabled: function(k){ return k.enabled ? 1 : 0; },
    requests: function(k){ return k.requests || 0; },
    created: function(k){ return k.created_at || 0; },
    last_used: function(k){ return k.last_used || 0; }
  });
  if (!keys.length) {
    tb.appendChild(emptyRow(8, "No API keys yet (while none are issued, /v1 allows keyless calls)"));
    return;
  }
  keys.forEach(function(k){
    var st = cell("");
    st.appendChild(pill(k.enabled ? "Enabled" : "Disabled", k.enabled ? "ok" : ""));
    var ops = cell("");
    ops.appendChild(keyMenu(k));
    tb.appendChild(row([
      keyCell(k),
      cell(k.name || "—", k.name ? "" : "muted"),
      cell(k.group || t("All"), "mono"),
      st,
      cell(fmtNum(k.requests), "mono"),
      cell(fmtTime(k.created_at), "muted"),
      cell(fmtTime(k.last_used), "muted"),
      ops
    ]));
  });
}
