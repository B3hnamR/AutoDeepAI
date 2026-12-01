// DOM building helpers and inline menus.
//
// Always createElement + textContent, never string-concatenated HTML.

import { t } from './copy.js';

export const $ = (s) => document.querySelector(s);

let menuEl = null;
let menuAnchor = null;

function dotsIcon() {
  if (typeof document.createElementNS !== "function") return null;
  var ns = "http://www.w3.org/2000/svg";
  var svg = document.createElementNS(ns, "svg");
  svg.setAttribute("viewBox", "0 0 24 24");
  svg.setAttribute("fill", "currentColor");
  svg.setAttribute("aria-hidden", "true");
  [5, 12, 19].forEach(function (cx) {
    var c = document.createElementNS(ns, "circle");
    c.setAttribute("cx", String(cx));
    c.setAttribute("cy", "12");
    c.setAttribute("r", "1.75");
    svg.appendChild(c);
  });
  return svg;
}

export function menuToggle(title){
  var m = mk("button", "menu-toggle");
  m.type = "button";
  m.title = t(title);
  m.setAttribute("aria-label", t(title));
  var icon = dotsIcon();
  if (icon) m.appendChild(icon);
  else m.textContent = "⋯";
  return m;
}

export function setBusy(el, busy){
  if (!el) return;
  el.disabled = !!busy;
  if (el.classList) el.classList.toggle("loading", !!busy);
}

export function closeMenu(restoreFocus){
  var hadMenu = !!menuEl;
  if (menuEl && menuEl.parentNode) menuEl.parentNode.removeChild(menuEl);
  menuEl = null;
  var anchor = menuAnchor;
  if (anchor && anchor.setAttribute) {
    anchor.setAttribute("aria-expanded", "false");
    menuAnchor = null;
  }
  if (restoreFocus && hadMenu && anchor && typeof anchor.focus === "function") {
    anchor.focus();
  }
}

export function openMenu(anchor, items){
  closeMenu();
  if (typeof CustomEvent === "function" && typeof document.dispatchEvent === "function") {
    document.dispatchEvent(new CustomEvent("autodeepai:menu-open"));
  }
  var m = mk("div", "menu");
  m.setAttribute("role", "menu");
  var buttons = [];
  items.forEach(function(it){
    if (it.sep){ m.appendChild(mk("div", "menu-sep")); return; }
    var b = mk("button", "menu-item" + (it.danger ? " danger" : ""), t(it.label));
    b.type = "button";
    b.setAttribute("role", "menuitem");
    b.addEventListener("click", function(ev){ ev.stopPropagation(); closeMenu(); it.fn(); });
    buttons.push(b);
    m.appendChild(b);
  });
  document.body.appendChild(m);
  var r = anchor.getBoundingClientRect();
  var mw = m.offsetWidth, mh = m.offsetHeight;
  var left = Math.max(8, Math.min(r.right - mw, window.innerWidth - mw - 8));
  var top = r.bottom + 6;
  var openAbove = top + mh > window.innerHeight - 8;
  if (openAbove) top = Math.max(8, r.top - mh - 6);
  m.style.left = left + "px";
  m.style.top = top + "px";
  if (m.classList) m.classList.toggle("is-above", openAbove);
  menuEl = m;
  menuAnchor = anchor;
  if (anchor && anchor.setAttribute) {
    anchor.setAttribute("aria-haspopup", "menu");
    anchor.setAttribute("aria-expanded", "true");
  }
  m.addEventListener("keydown", function(ev){
    if (!buttons.length) return;
    var i = buttons.indexOf(document.activeElement);
    if (ev.key === "ArrowDown") { ev.preventDefault(); buttons[(i + 1 + buttons.length) % buttons.length].focus(); }
    else if (ev.key === "ArrowUp") { ev.preventDefault(); buttons[(i - 1 + buttons.length) % buttons.length].focus(); }
    else if (ev.key === "Home") { ev.preventDefault(); buttons[0].focus(); }
    else if (ev.key === "End") { ev.preventDefault(); buttons[buttons.length - 1].focus(); }
    else if (ev.key === "Tab") { closeMenu(); }
  });
  if (buttons.length) buttons[0].focus();
}

export function mk(tag, cls, text){
  var n = document.createElement(tag);
  if (cls) n.className = cls;
  if (text !== undefined && text !== null) n.textContent = String(text);
  return n;
}

export function cell(text, cls){ return mk("td", cls, text); }

export function row(cells){
  var r = mk("tr");
  for (var i = 0; i < cells.length; i++) r.appendChild(cells[i]);
  return r;
}

export function pill(text, cls){ return mk("span", "badge " + (cls||""), text); }

export function copyText(text){
  if (navigator.clipboard && navigator.clipboard.writeText) return navigator.clipboard.writeText(text);
  return new Promise(function(resolve, reject){
    var ta = document.createElement("textarea");
    ta.value = text;
    ta.setAttribute("readonly", "");
    ta.style.position = "fixed";
    ta.style.top = "-1000px";
    ta.style.opacity = "0";
    document.body.appendChild(ta);
    ta.select();
    var ok = false;
    try { ok = document.execCommand("copy"); } catch { /* ignore */ }
    document.body.removeChild(ta);
    if (ok) resolve(); else reject(new Error("copy unsupported"));
  });
}

export function emptyRow(cols, text){
  var c = cell(t(text), "empty");
  c.colSpan = cols;
  var r = mk("tr");
  r.appendChild(c);
  return r;
}
