// Custom accessible dropdown UI for native <select> elements.
//
// Keeps the underlying <select> in the DOM as the source of truth so existing
// .value reads/writes, onchange handlers, and form state stay intact while
// replacing the OS-native popup with a themed popover matching .menu.

import { mk, closeMenu } from './dom.js';

let openState = null;
let wiredGlobal = false;

function chevronIcon() {
  if (typeof document.createElementNS !== "function") return null;
  var ns = "http://www.w3.org/2000/svg";
  var svg = document.createElementNS(ns, "svg");
  svg.setAttribute("class", "select-chev");
  svg.setAttribute("viewBox", "0 0 24 24");
  svg.setAttribute("fill", "none");
  svg.setAttribute("stroke", "currentColor");
  svg.setAttribute("stroke-width", "2");
  svg.setAttribute("stroke-linecap", "round");
  svg.setAttribute("stroke-linejoin", "round");
  svg.setAttribute("aria-hidden", "true");
  var p = document.createElementNS(ns, "path");
  p.setAttribute("d", "m6 9 6 6 6-6");
  svg.appendChild(p);
  return svg;
}

function checkIcon() {
  if (typeof document.createElementNS !== "function") return null;
  var ns = "http://www.w3.org/2000/svg";
  var svg = document.createElementNS(ns, "svg");
  svg.setAttribute("class", "select-check");
  svg.setAttribute("viewBox", "0 0 24 24");
  svg.setAttribute("fill", "none");
  svg.setAttribute("stroke", "currentColor");
  svg.setAttribute("stroke-width", "2.4");
  svg.setAttribute("stroke-linecap", "round");
  svg.setAttribute("stroke-linejoin", "round");
  svg.setAttribute("aria-hidden", "true");
  var p = document.createElementNS(ns, "path");
  p.setAttribute("d", "M20 6 9 17l-5-5");
  svg.appendChild(p);
  return svg;
}

function getOptions(sel) {
  if (!sel) return [];
  if (sel.options && sel.options.length !== undefined) return Array.from(sel.options);
  return Array.from(sel.children || []).filter(function (c) {
    return c && String(c.tagName || "").toUpperCase() === "OPTION";
  });
}

function currentOption(sel) {
  var opts = getOptions(sel);
  if (!opts.length) return null;
  if (typeof sel.selectedIndex === "number" && sel.selectedIndex >= 0 && sel.selectedIndex < opts.length) {
    return opts[sel.selectedIndex];
  }
  var val = String(sel.value == null ? "" : sel.value);
  for (var i = 0; i < opts.length; i++) {
    if (String(opts[i].value == null ? opts[i].textContent : opts[i].value) === val) return opts[i];
  }
  return opts[0];
}

function dispatchSelectChange(sel) {
  var ev;
  if (typeof Event === "function") {
    ev = new Event("change", { bubbles: true });
  } else {
    ev = { type: "change", target: sel };
  }
  if (typeof sel.dispatchEvent === "function") {
    sel.dispatchEvent(ev);
  } else if (typeof sel.onchange === "function") {
    sel.onchange(ev);
  }
}

export function closeSelect(restoreFocus) {
  if (!openState) return;
  var st = openState;
  openState = null;
  if (st.menu && st.menu.parentNode) st.menu.parentNode.removeChild(st.menu);
  if (st.btn && st.btn.setAttribute) {
    st.btn.setAttribute("aria-expanded", "false");
    if (st.btn.classList) st.btn.classList.remove("open");
  }
  if (restoreFocus && st.btn && typeof st.btn.focus === "function") {
    st.btn.focus();
  }
}

export function syncSelect(sel) {
  if (!sel || !sel.__customSelect) return;
  sel.__customSelect.sync();
}

function wireGlobals() {
  if (wiredGlobal) return;
  wiredGlobal = true;
  document.addEventListener("click", function (ev) {
    if (!openState) return;
    var t = ev && ev.target;
    if (t && openState.menu && typeof openState.menu.contains === "function" && openState.menu.contains(t)) return;
    if (t && openState.btn && typeof openState.btn.contains === "function" && openState.btn.contains(t)) return;
    closeSelect(false);
  });
  document.addEventListener("keydown", function (ev) {
    if (ev && ev.key === "Escape" && openState) {
      ev.preventDefault();
      closeSelect(true);
    }
  });
  document.addEventListener("autodeepai:menu-open", function () {
    closeSelect(false);
  });
  window.addEventListener("resize", function () { closeSelect(false); });
  window.addEventListener("scroll", function (ev) {
    if (!openState) return;
    if (ev && ev.target && openState.menu &&
        (ev.target === openState.menu || (typeof openState.menu.contains === "function" && openState.menu.contains(ev.target)))) {
      return;
    }
    closeSelect(false);
  }, true);
}

function hookValueProperty(sel, onSync) {
  if (typeof HTMLSelectElement !== "function" || !(sel instanceof HTMLSelectElement)) return;
  var proto = HTMLSelectElement.prototype;
  var valDesc = Object.getOwnPropertyDescriptor(proto, "value");
  if (valDesc && valDesc.get && valDesc.set) {
    Object.defineProperty(sel, "value", {
      configurable: true,
      get: function () { return valDesc.get.call(this); },
      set: function (v) { valDesc.set.call(this, v); onSync(); }
    });
  }
  var idxDesc = Object.getOwnPropertyDescriptor(proto, "selectedIndex");
  if (idxDesc && idxDesc.get && idxDesc.set) {
    Object.defineProperty(sel, "selectedIndex", {
      configurable: true,
      get: function () { return idxDesc.get.call(this); },
      set: function (v) { idxDesc.set.call(this, v); onSync(); }
    });
  }
}

function positionMenu(menu, btn, compact) {
  var r = btn.getBoundingClientRect();
  var minW = Math.max(r.width || 0, compact ? 92 : 152);
  var maxW = Math.max(120, (window.innerWidth || 1280) - 16);
  menu.style.minWidth = Math.min(minW, maxW) + "px";
  menu.style.maxWidth = maxW + "px";

  var mw = Math.max(menu.offsetWidth || 0, Math.min(minW, maxW));
  var mh = menu.offsetHeight || 160;
  var vw = window.innerWidth || 1280;
  var vh = window.innerHeight || 800;

  var left = r.left;
  if (left + mw > vw - 8) left = Math.max(8, r.right - mw);
  left = Math.max(8, Math.min(left, vw - mw - 8));

  var spaceBelow = vh - r.bottom - 10;
  var spaceAbove = r.top - 10;
  var openAbove = spaceBelow < mh && spaceAbove > spaceBelow;
  var top = openAbove ? Math.max(8, r.top - mh - 6) : Math.min(vh - 8 - Math.min(mh, spaceBelow), r.bottom + 6);

  menu.style.left = Math.round(left) + "px";
  menu.style.top = Math.round(top) + "px";
  if (menu.classList) menu.classList.toggle("is-above", openAbove);
}

export function enhanceSelect(sel) {
  if (!sel || sel.__customSelect) return null;
  if (!sel.parentNode || typeof sel.parentNode.insertBefore !== "function") return null;

  wireGlobals();

  var wrap = mk("div", "select-box");
  var compact = false;
  var rawClass = String(sel.className || "").trim();
  if (rawClass) {
    var keep = [];
    rawClass.split(/\s+/).forEach(function (c) {
      if (/^w-/.test(c)) {
        wrap.classList.add(c);
        if (c === "w-auto") compact = true;
      } else {
        keep.push(c);
      }
    });
    sel.className = keep.join(" ");
  }

  var btn = mk("button", "select-trigger");
  btn.type = "button";
  btn.setAttribute("role", "combobox");
  btn.setAttribute("aria-haspopup", "listbox");
  btn.setAttribute("aria-expanded", "false");
  var ariaLabel = sel.getAttribute ? sel.getAttribute("aria-label") : null;
  if (ariaLabel) btn.setAttribute("aria-label", ariaLabel);
  else if (sel.id) {
    var lbl = document.querySelector('label[for="' + sel.id + '"]');
    if (lbl && lbl.textContent) btn.setAttribute("aria-label", lbl.textContent.trim());
  }

  var labelEl = mk("span", "select-label");
  btn.appendChild(labelEl);
  var chev = chevronIcon();
  if (chev) btn.appendChild(chev);

  sel.parentNode.insertBefore(wrap, sel);
  wrap.appendChild(sel);
  wrap.appendChild(btn);

  if (sel.classList) sel.classList.add("select-native");
  sel.tabIndex = -1;
  if (sel.setAttribute) sel.setAttribute("aria-hidden", "true");

  function sync() {
    var cur = currentOption(sel);
    labelEl.textContent = cur ? String(cur.textContent || "").trim() : "";
    btn.disabled = !!sel.disabled;
    btn.title = labelEl.textContent;
  }

  function commit(opt) {
    if (!opt || opt.disabled) return;
    var nextVal = opt.value == null ? String(opt.textContent || "") : String(opt.value);
    var changed = String(sel.value == null ? "" : sel.value) !== nextVal;
    sel.value = nextVal;
    sync();
    closeSelect(true);
    if (changed) dispatchSelectChange(sel);
  }

  function open(focusMode) {
    if (sel.disabled) return;
    if (openState && openState.sel === sel) {
      closeSelect(true);
      return;
    }
    closeMenu();
    closeSelect(false);

    var opts = getOptions(sel);
    if (!opts.length) return;

    var menu = mk("div", "select-menu");
    menu.setAttribute("role", "listbox");
    if (ariaLabel) menu.setAttribute("aria-label", ariaLabel);

    var cur = currentOption(sel);
    var buttons = [];
    var activeBtn = null;

    opts.forEach(function (opt) {
      var isSel = opt === cur;
      var item = mk("button", "select-opt" + (isSel ? " is-selected" : ""));
      item.type = "button";
      item.setAttribute("role", "option");
      item.setAttribute("aria-selected", isSel ? "true" : "false");
      if (opt.disabled) item.disabled = true;

      var txt = mk("span", "select-opt-label", String(opt.textContent || "").trim());
      item.appendChild(txt);
      var chk = checkIcon();
      if (chk) item.appendChild(chk);

      item.addEventListener("click", function (ev) {
        if (ev) { ev.preventDefault(); ev.stopPropagation(); }
        commit(opt);
      });
      menu.appendChild(item);
      if (!opt.disabled) {
        buttons.push({ btn: item, opt: opt, text: String(opt.textContent || "").trim().toLowerCase() });
        if (isSel) activeBtn = item;
      }
    });

    document.body.appendChild(menu);
    positionMenu(menu, btn, compact);

    btn.setAttribute("aria-expanded", "true");
    if (btn.classList) btn.classList.add("open");
    openState = { sel: sel, btn: btn, menu: menu };

    var typeBuf = "";
    var typeTimer = null;
    function focusIndex(idx) {
      if (!buttons.length) return;
      var target = buttons[(idx + buttons.length) % buttons.length].btn;
      target.focus();
      if (typeof target.scrollIntoView === "function") target.scrollIntoView({ block: "nearest" });
    }

    menu.addEventListener("keydown", function (ev) {
      if (!buttons.length) return;
      var curIdx = buttons.findIndex(function (b) { return b.btn === document.activeElement; });
      if (ev.key === "ArrowDown") { ev.preventDefault(); focusIndex(curIdx < 0 ? 0 : curIdx + 1); }
      else if (ev.key === "ArrowUp") { ev.preventDefault(); focusIndex(curIdx < 0 ? buttons.length - 1 : curIdx - 1); }
      else if (ev.key === "Home") { ev.preventDefault(); focusIndex(0); }
      else if (ev.key === "End") { ev.preventDefault(); focusIndex(buttons.length - 1); }
      else if (ev.key === "Tab") { closeSelect(false); }
      else if (ev.key === "Enter" || ev.key === " ") {
        ev.preventDefault();
        if (curIdx >= 0) commit(buttons[curIdx].opt);
      } else if (ev.key && ev.key.length === 1 && !ev.ctrlKey && !ev.metaKey && !ev.altKey) {
        ev.preventDefault();
        typeBuf += ev.key.toLowerCase();
        clearTimeout(typeTimer);
        typeTimer = setTimeout(function () { typeBuf = ""; }, 500);
        var match = buttons.findIndex(function (b) { return b.text.startsWith(typeBuf); });
        if (match < 0) match = buttons.findIndex(function (b) { return b.text.indexOf(typeBuf) >= 0; });
        if (match >= 0) focusIndex(match);
      }
    });

    if (buttons.length) {
      var target = activeBtn || buttons[0].btn;
      if (focusMode === "first") target = buttons[0].btn;
      else if (focusMode === "last") target = buttons[buttons.length - 1].btn;
      target.focus();
      if (typeof target.scrollIntoView === "function") target.scrollIntoView({ block: "nearest" });
    }
  }

  btn.addEventListener("click", function (ev) {
    if (ev) { ev.preventDefault(); ev.stopPropagation(); }
    open();
  });

  btn.addEventListener("keydown", function (ev) {
    if (ev.key === "ArrowDown" || ev.key === "ArrowUp" || ev.key === "Enter" || ev.key === " ") {
      ev.preventDefault();
      open();
    } else if (ev.key === "Home") {
      ev.preventDefault();
      open("first");
    } else if (ev.key === "End") {
      ev.preventDefault();
      open("last");
    }
  });

  // Clicking an associated <label for="id"> clicks the hidden <select>: route it to the custom trigger.
  sel.addEventListener("click", function (ev) {
    if (ev) { ev.preventDefault(); ev.stopPropagation(); }
    if (!sel.disabled) {
      btn.focus();
      open();
    }
  });
  sel.addEventListener("change", sync);

  hookValueProperty(sel, sync);

  if (typeof MutationObserver === "function") {
    var obs = new MutationObserver(sync);
    obs.observe(sel, { attributes: true, attributeFilter: ["disabled"], childList: true, subtree: true });
  }

  var api = { wrap: wrap, btn: btn, sync: sync, open: open };
  sel.__customSelect = api;
  sync();
  return api;
}

export function initSelects(root) {
  var scope = root || document;
  if (!scope || typeof scope.querySelectorAll !== "function") return;
  Array.from(scope.querySelectorAll("select")).forEach(function (sel) {
    enhanceSelect(sel);
  });
}
