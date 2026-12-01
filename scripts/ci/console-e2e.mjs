// Drive headless Chrome over CDP to verify the console's real interactions (not just screenshots):
//   - any JS exceptions / console.error on the page
//   - the account table renders rows
//   - clicking "⋯" opens the action menu
//   - clicking a header re-requests with sort/order params
//   - ?lang=en switches the copy
// Usage: node scripts/console-e2e.mjs <baseURL> <shotDir>
const BASE = process.argv[2] || "http://127.0.0.1:10087";
const SHOT = process.argv[3] || "bin/shots";
const DEBUG = "http://127.0.0.1:9222";

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

async function targets() {
  // The local Chrome DevTools Protocol endpoint is plain-text HTTP only (127.0.0.1:9222, no
  // credentials, never off-host), so Semgrep's react-insecure-request is a false positive here.
  // pi-lens-ignore: typescript.react.security.react-insecure-request.react-insecure-request
  const r = await fetch(DEBUG + "/json/list");
  return r.json();
}

function connect(wsUrl) {
  return new Promise((resolve, reject) => {
    const ws = new WebSocket(wsUrl);
    ws.onopen = () => resolve(ws);
    ws.onerror = (e) => reject(e);
  });
}

let seq = 0;
function send(ws, method, params) {
  const id = ++seq;
  return new Promise((resolve) => {
    const onMsg = (ev) => {
      let m;
      try { m = JSON.parse(ev.data); } catch { return; }  // ignore malformed frames
      if (m.id === id) { ws.removeEventListener("message", onMsg); resolve(m.result); }
    };
    ws.addEventListener("message", onMsg);
    ws.send(JSON.stringify({ id, method, params: params || {} }));
  });
}

async function evaluate(ws, expr) {
  const r = await send(ws, "Runtime.evaluate", { expression: expr, returnByValue: true, awaitPromise: true });
  if (r && r.exceptionDetails) throw new Error(r.exceptionDetails.text || "eval error");
  return r && r.result ? r.result.value : undefined;
}

async function shot(ws, name) {
  const r = await send(ws, "Page.captureScreenshot", { format: "png" });
  const fs = await import("node:fs");
  fs.writeFileSync(`${SHOT}/${name}.png`, Buffer.from(r.data, "base64"));
  console.log("  shot:", name);
}

async function navigate(ws, url) {
  await send(ws, "Page.enable");
  const bust = (url.includes("?") ? "&" : "?") + "cb=" + Date.now();
  await send(ws, "Page.navigate", { url: url.replace("#", bust + "#") });
  await sleep(2500);
}

const problems = [];
const requests = [];

(async () => {
  const list = await targets();
  const page = list.find((t) => t.type === "page");
  if (!page) throw new Error("no usable page target");
  const ws = await connect(page.webSocketDebuggerUrl);

  ws.addEventListener("message", (ev) => {
    let m;
    try { m = JSON.parse(ev.data); } catch { return; }  // ignore malformed frames
    if (m.method === "Runtime.exceptionThrown") {
      const d = m.params.exceptionDetails;
      problems.push("exception: " + (d.exception?.description || d.text) +
        " @" + (d.url || "inline") + ":" + d.lineNumber + ":" + d.columnNumber);
    }
    if (m.method === "Runtime.consoleAPICalled" && m.params.type === "error") {
      problems.push("console.error: " + m.params.args.map((a) => a.value ?? a.description).join(" "));
    }
    if (m.method === "Network.requestWillBeSent" && m.params.request.url.includes("/admin/api/accounts")) {
      requests.push(m.params.request.url);
    }
  });

  await send(ws, "Runtime.enable");
  await send(ws, "Network.enable");
  await send(ws, "Network.setCacheDisabled", { cacheDisabled: true });
  await send(ws, "Log.enable");
  await send(ws, "Emulation.setDeviceMetricsOverride", { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });

  // ---- default-language page ----
  await navigate(ws, BASE + "/#accounts");
  const rows = await evaluate(ws, `document.querySelectorAll("#accounts tr").length`);
  const navLabel = await evaluate(ws, `document.querySelector('nav.nav button[data-tab=overview]').textContent.trim()`);
  console.log("  rows:", rows, "| nav:", navLabel);

  // Open the first row's menu
  const hasToggle = await evaluate(ws, `!!document.querySelector("#accounts .menu-toggle")`);
  if (!hasToggle) problems.push("account row did not render the ⋯ menu button");
  else await evaluate(ws, `document.querySelector("#accounts .menu-toggle").click()`);
  await sleep(300);
  const menuItems = await evaluate(ws, `Array.from(document.querySelectorAll(".menu .menu-item")).map(function(b){return b.textContent})`);
  console.log("  menu:", JSON.stringify(menuItems));
  if (!menuItems || menuItems.length === 0) problems.push("row menu rendered no items");
  await shot(ws, "cdp-menu-zh");

  // Close the menu, then sort by clicking a header
  await evaluate(ws, `document.body.click()`);
  requests.length = 0;
  const hasTh = await evaluate(ws, `!!document.querySelector('#acctTable th[data-sort=theos]')`);
  if (!hasTh) problems.push("no sortable theos header found");
  else await evaluate(ws, `document.querySelector('#acctTable th[data-sort=theos]').click()`);
  await sleep(1200);
  const sorted = requests.filter((u) => u.includes("sort=theos"));
  console.log("  sort request:", sorted.length ? sorted.at(-1).split("?")[1] : "(none)");
  if (!sorted.length) problems.push("clicking the header issued no request with sort=theos");
  const arrow = await evaluate(ws, `document.querySelector('#acctTable th[data-sort=theos]').className`);
  if (!String(arrow).includes("asc")) problems.push("header sort indicator not updated: " + arrow);

  // ---- English page ----
  await navigate(ws, BASE + "/?lang=en#accounts");
  const enNav = await evaluate(ws, `document.querySelector('nav.nav button[data-tab=overview]').textContent.trim()`);
  const enTh = await evaluate(ws, `document.querySelector('#acctTable th[data-sort=account]').textContent.trim()`);
  const enKpi = await evaluate(ws, `document.querySelector("#kpis .k").textContent.trim()`);
  console.log("  en nav:", enNav, "| en th:", enTh, "| en kpi:", enKpi);
  if (enNav !== "Overview") problems.push("English nav not applied: " + enNav);
  if (enTh !== "Account") problems.push("English header not applied: " + enTh);
  // KPI labels are rendered by JS, so they are the easiest thing to leave untranslated (a static check
  // cannot see them).
  if (enKpi !== "Total requests") problems.push("English KPI label not translated: " + enKpi);
  await shot(ws, "cdp-accounts-en");

  // English overview page
  await navigate(ws, BASE + "/?lang=en#overview");
  await shot(ws, "cdp-overview-en");

  ws.close();

  if (problems.length) {
    console.log("\n❌ problems:");
    problems.forEach((p) => console.log("  -", p));
    process.exitCode = 1;
  } else {
    console.log("\n✅ all interaction checks passed");
  }
})().catch((e) => { console.error("FAILED:", e.message); process.exitCode = 1; });
