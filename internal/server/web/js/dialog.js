// Console dialogs: native <dialog> instead of window.confirm / window.prompt.

import { t } from './copy.js';
import { copyText } from './dom.js';
import { toast } from './ui.js';

let active = null;

function mk(tag, cls, text) {
  var el = document.createElement(tag);
  if (cls) el.className = cls;
  if (text !== undefined && text !== null) el.textContent = text;
  return el;
}

function closeActive() {
  if (!active) return;
  var el = active;
  active = null;
  if (el.open) el.close("");
  if (el.parentNode) el.parentNode.removeChild(el);
}

function buildRowsList(rows) {
  var list = mk("dl", "dialog-rows");
  rows.forEach(function (r) {
    if (!r) return;
    var item = mk("div", "dialog-row");
    item.appendChild(mk("dt", null, r.label || ""));
    var dd = mk("dd", r.mono === false ? null : "mono", r.value === undefined ? "" : String(r.value));
    if (r.title) dd.title = r.title;
    item.append(dd);
    list.append(item);
  });
  return list;
}

function openDialog(opts) {
  closeActive();
  opts = opts || {};

  var dialog = mk("dialog", "dialog");
  var form = mk("form", "dialog-card");
  form.method = "dialog";

  var title = mk("h2", "dialog-title", opts.title || "");
  form.appendChild(title);

  if (opts.message) {
    form.appendChild(mk("p", "dialog-message", opts.message));
  }

  if (opts.rows && opts.rows.length) {
    form.append(buildRowsList(opts.rows));
  }

  var input = null;
  if (opts.input) {
    var field = mk("label", "dialog-field");
    if (opts.label) field.appendChild(mk("span", null, opts.label));
    input = mk("input", "dialog-input");
    input.type = "text";
    input.value = opts.value || "";
    input.placeholder = opts.placeholder || "";
    input.autocomplete = "off";
    field.appendChild(input);
    form.appendChild(field);
  }

  var actions = mk("div", "dialog-actions");
  var cancel = mk("button", "btn", opts.cancelText || t("Cancel"));
  cancel.type = "button";
  var ok = mk("button", "btn " + (opts.danger ? "danger" : "primary"), opts.okText || t("OK"));
  ok.type = "submit";
  actions.appendChild(cancel);
  actions.appendChild(ok);
  form.appendChild(actions);

  dialog.appendChild(form);
  document.body.appendChild(dialog);
  active = dialog;

  return new Promise(function (resolve) {
    var settled = false;
    function finish(value) {
      if (settled) return;
      settled = true;
      closeActive();
      resolve(value);
    }

    cancel.addEventListener("click", function () { finish(opts.input ? null : false); });
    dialog.addEventListener("click", function (ev) {
      if (ev.target === dialog) finish(opts.input ? null : false);
    });
    dialog.addEventListener("cancel", function (ev) {
      ev.preventDefault();
      finish(opts.input ? null : false);
    });
    form.addEventListener("submit", function (ev) {
      ev.preventDefault();
      finish(opts.input ? String(input.value) : true);
    });
    dialog.showModal();
    if (input) {
      input.focus();
      input.select();
    } else {
      ok.focus();
    }
  });
}

export function confirmDialog(opts) {
  return openDialog(opts);
}

export function promptDialog(opts) {
  return openDialog(Object.assign({}, opts, { input: true }));
}

export function detailDialog(opts) {
  closeActive();
  opts = opts || {};

  var dialog = mk("dialog", "dialog");
  var form = mk("form", "dialog-card");
  form.method = "dialog";

  form.appendChild(mk("h2", "dialog-title", opts.title || ""));
  if (opts.message) {
    form.appendChild(mk("p", "dialog-message", opts.message));
  }
  if (opts.rows && opts.rows.length) {
    form.append(buildRowsList(opts.rows));
  }
  if (opts.errorText) {
    form.appendChild(mk("pre", "dialog-err", opts.errorText));
  }

  var actions = mk("div", "dialog-actions");
  if (opts.errorText) {
    var copyErrBtn = mk("button", "btn", t("Copy error"));
    copyErrBtn.type = "button";
    copyErrBtn.addEventListener("click", function () {
      copyText(opts.errorText).then(function () {
        toast(t("Error copied"), "ok");
      }).catch(function () {
        toast(t("Copy failed"), "err");
      });
    });
    actions.appendChild(copyErrBtn);
  }
  var closeBtn = mk("button", "btn primary", opts.closeText || t("Close"));
  closeBtn.type = "submit";
  actions.appendChild(closeBtn);
  form.appendChild(actions);

  dialog.appendChild(form);
  document.body.appendChild(dialog);
  active = dialog;

  return new Promise(function (resolve) {
    var settled = false;
    function finish() {
      if (settled) return;
      settled = true;
      closeActive();
      resolve();
    }
    dialog.addEventListener("click", function (ev) {
      if (ev.target === dialog) finish();
    });
    dialog.addEventListener("cancel", function (ev) {
      ev.preventDefault();
      finish();
    });
    form.addEventListener("submit", function (ev) {
      ev.preventDefault();
      finish();
    });
    dialog.showModal();
    closeBtn.focus();
  });
}

export function secretDialog(opts) {
  closeActive();
  opts = opts || {};

  var dialog = mk("dialog", "dialog");
  var form = mk("form", "dialog-card");
  form.method = "dialog";

  form.appendChild(mk("h2", "dialog-title", opts.title || ""));
  if (opts.message) {
    form.appendChild(mk("p", "dialog-message", opts.message));
  }

  var input = mk("input", "dialog-input");
  input.type = "text";
  input.readOnly = true;
  input.spellcheck = false;
  input.value = opts.secret || "";
  form.appendChild(input);

  var actions = mk("div", "dialog-actions");
  var copyBtn = mk("button", "btn", opts.copyText || t("Copy API key"));
  copyBtn.type = "button";
  var closeBtn = mk("button", "btn primary", opts.closeText || t("Close"));
  closeBtn.type = "submit";
  actions.appendChild(copyBtn);
  actions.appendChild(closeBtn);
  form.appendChild(actions);

  dialog.appendChild(form);
  document.body.appendChild(dialog);
  active = dialog;

  copyBtn.addEventListener("click", function () {
    copyText(input.value).then(function () {
      toast(t("API key copied"), "ok");
    }).catch(function () {
      input.focus();
      input.select();
      toast(t("Copy failed; the API key is selected, press Ctrl+C"), "err");
    });
  });

  return new Promise(function (resolve) {
    var settled = false;
    function finish() {
      if (settled) return;
      settled = true;
      closeActive();
      resolve();
    }
    dialog.addEventListener("cancel", function (ev) {
      ev.preventDefault();
      finish();
    });
    form.addEventListener("submit", function (ev) {
      ev.preventDefault();
      finish();
    });
    dialog.showModal();
    input.focus();
    input.select();
  });
}
