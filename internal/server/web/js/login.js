// Login page script: verify the admin password once, and on success keep it in this tab and enter
// the console.

const KEY = "autodeepai_pw";
const THEME_KEY = "autodeepai_theme";

const form = document.getElementById("loginForm");
const input = document.getElementById("loginPw");
const errBox = document.getElementById("loginErr");
const capsBox = document.getElementById("loginCaps");
const goBtn = document.getElementById("loginGo");
const eyeBtn = document.getElementById("loginEye");
const eyeShow = document.getElementById("loginEyeShow");
const eyeHide = document.getElementById("loginEyeHide");
const themeBtn = document.getElementById("loginTheme");
const themeMoon = document.getElementById("loginThemeMoon");
const themeSun = document.getElementById("loginThemeSun");
const themeLabel = document.getElementById("loginThemeLabel");
const msg = document.body.dataset;

function syncTheme(mode) {
  document.documentElement.setAttribute("data-theme", mode);
  if (themeMoon) themeMoon.classList.toggle("hidden", mode === "light");
  if (themeSun) themeSun.classList.toggle("hidden", mode !== "light");
  if (themeLabel) themeLabel.textContent = mode === "light" ? "Light" : "Dark";
}

(function initLoginTheme() {
  const cur = document.documentElement.getAttribute("data-theme") === "light" ? "light" : "dark";
  syncTheme(cur);
  if (themeBtn) {
    themeBtn.addEventListener("click", function () {
      const next = document.documentElement.getAttribute("data-theme") === "light" ? "dark" : "light";
      syncTheme(next);
      try { localStorage.setItem(THEME_KEY, next); } catch { /* ignore */ }
    });
  }
})();

function showError(text) {
  errBox.textContent = text;
  errBox.hidden = false;
  input.focus();
  input.select();
}

function clearError() {
  errBox.hidden = true;
  errBox.textContent = "";
}

function setBusy(busy) {
  goBtn.disabled = busy;
  goBtn.classList.toggle("loading", busy);
}

if (eyeBtn) {
  eyeBtn.addEventListener("click", function () {
    const show = input.type === "password";
    input.type = show ? "text" : "password";
    eyeBtn.setAttribute("aria-pressed", show ? "true" : "false");
    eyeBtn.setAttribute("aria-label", show ? "Hide password" : "Show password");
    eyeBtn.title = show ? "Hide password" : "Show password";
    if (eyeShow) eyeShow.classList.toggle("hidden", show);
    if (eyeHide) eyeHide.classList.toggle("hidden", !show);
    input.focus();
  });
}

function updateCaps(ev) {
  if (!capsBox || typeof ev.getModifierState !== "function") return;
  capsBox.classList.toggle("hidden", !ev.getModifierState("CapsLock"));
}
input.addEventListener("keydown", updateCaps);
input.addEventListener("keyup", updateCaps);

async function verify(password) {
  const res = await fetch("/admin/api/auth", {
    method: "POST",
    headers: { "Content-Type": "application/json", "X-Admin-Password": password },
    body: "{}",
  });
  return res.ok;
}

async function submit(ev) {
  ev.preventDefault();
  const password = input.value;
  if (!password.trim()) {
    showError(msg.msgEmpty || "required");
    return;
  }
  clearError();
  setBusy(true);
  let ok = false;
  try {
    ok = await verify(password);
  } catch {
    setBusy(false);
    showError(msg.msgNet || "network");
    return;
  }
  setBusy(false);
  if (!ok) {
    showError(msg.msgBad || "invalid");
    return;
  }
  try { sessionStorage.setItem(KEY, password); } catch { /* private mode */ }
  location.replace("/");
}

(function resume() {
  let saved = "";
  try { saved = sessionStorage.getItem(KEY) || ""; } catch { /* ignore */ }
  if (!saved) return;
  verify(saved).then(function (ok) {
    if (ok) location.replace("/");
    else { try { sessionStorage.removeItem(KEY); } catch { /* ignore */ } }
  }).catch(function () { /* stay on login page */ });
})();

form.addEventListener("submit", submit);
input.addEventListener("input", clearError);
