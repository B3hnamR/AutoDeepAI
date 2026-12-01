// Theme and layout: light / dark, sidebar collapse, mobile drawer.
//
// This is all pure DOM side effects (localStorage + class toggles) and never touches the fetch layer,
// so it can stand alone as a module: app.js only "assembles in order". The pre-first-frame data-theme is
// written by theme-boot.js, and this module only handles runtime switching; both share the same key
// and selector conventions.

import { $ } from './dom.js';

const THEME_KEY = "autodeepai_theme";
const SIDE_KEY = "autodeepai_sidebar";

// applyTheme switches the theme and syncs the icon / copy.
export function applyTheme(mode) {
  document.documentElement.setAttribute("data-theme", mode);
  var moon = $("#themeIconMoon"), sun = $("#themeIconSun"), label = $("#themeLabel");
  // Use a class rather than style.display: the HTML now uses the .hidden utility class (the CSP
  // forbids inline styles).
  if (moon) moon.classList.toggle("hidden", mode === "light");
  if (sun) sun.classList.toggle("hidden", mode !== "light");
  if (label) label.textContent = mode === "light" ? "Light" : "Dark";
}

// initTheme binds the theme button: prefer the last choice, follow the system if never chosen.
export function initTheme() {
  var mode = null;
  try { mode = localStorage.getItem(THEME_KEY); } catch { /* ignore in private mode */ }
  if (mode !== "light" && mode !== "dark") {
    mode = (window.matchMedia && window.matchMedia("(prefers-color-scheme: light)").matches) ? "light" : "dark";
  }
  applyTheme(mode);

  $("#theme").onclick = function () {
    var next = document.documentElement.getAttribute("data-theme") === "light" ? "dark" : "light";
    applyTheme(next);
    try { localStorage.setItem(THEME_KEY, next); } catch { /* ignore in private mode */ }
  };
}

// initSidebar binds desktop sidebar collapse / expand.
//
// The collapsed state only toggles one class on body: the CSS swaps --sidebar for --sidebar-min, so the
// sidebar width and the .main left margin change together (220ms transition) and JS never measures.
export function initSidebar() {
  function applySide(collapsed) {
    document.body.classList.toggle("side-collapsed", !!collapsed);
    var b = $("#sideToggle");
    if (b) {
      b.setAttribute("aria-expanded", collapsed ? "false" : "true");
      b.setAttribute("aria-label", collapsed ? "Expand sidebar" : "Collapse sidebar");
    }
  }

  $("#sideToggle").onclick = function () {
    var next = !document.body.classList.contains("side-collapsed");
    applySide(next);
    try { localStorage.setItem(SIDE_KEY, next ? "collapsed" : "expanded"); } catch { /* ignore in private mode */ }
  };

  var saved = null;
  try { saved = localStorage.getItem(SIDE_KEY); } catch { /* ignore in private mode */ }
  if (saved === "collapsed") applySide(true);
}

// initDrawer binds the mobile sidebar drawer.
export function initDrawer() {
  var toggle = $("#navToggle");
  var sidebar = $("#sidebar");
  var scrim = $("#scrim");
  if (!toggle || !sidebar || !scrim) return;

  function setOpen(open) {
    sidebar.classList.toggle("open", open);
    scrim.classList.toggle("on", open);
  }
  toggle.addEventListener("click", function () { setOpen(!sidebar.classList.contains("open")); });
  scrim.addEventListener("click", function () { setOpen(false); });
  document.querySelectorAll("nav.nav button").forEach(function (b) {
    b.addEventListener("click", function () { setOpen(false); });
  });
  document.addEventListener("keydown", function (e) { if (e.key === "Escape") setOpen(false); });
  // Deep links (#accounts?…) are handled centrally by start() in app.js.
}
