// Theme bootstrap script (classic script, not a module).
//
// Why a separate file: the theme must land on <html data-theme> before the first paint, otherwise
// light-mode users see a flash of dark on every refresh (FOUC). An inline script would run earliest,
// but the CSP forbids inline scripts; a synchronous external script in head also runs before
// rendering and still counts as 'self'.
//
// Failures are always silent: this script only affects first-frame colour and no exception should
// impact console usability.
(function () {
  try {
    var mode = localStorage.getItem("autodeepai_theme");
    if (mode !== "light" && mode !== "dark") {
      mode = (window.matchMedia && window.matchMedia("(prefers-color-scheme: light)").matches) ? "light" : "dark";
    }
    document.documentElement.setAttribute("data-theme", mode);
  } catch { /* localStorage unavailable in private mode: keep the default on <html> */ }
})();
