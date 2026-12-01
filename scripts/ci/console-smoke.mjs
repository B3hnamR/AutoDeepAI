// DOM smoke test for the console (Node, no third-party dependencies).
//
// Why it exists: the console is pure frontend, and `go test` can only assert "this string is
// present". It cannot catch a ReferenceError or TypeError, which is exactly the breakage a module
// split causes — every file present, syntax valid, tests green, and a button blows up on click.
//
// How: run web/js/*.js against a minimal DOM stub. Importing a module executes all of its top-level
// wiring, then the four render functions are fed fixed data. Any uncaught exception makes the
// process exit non-zero.
//
// Usage: node scripts/ci/console-smoke.mjs
import { fileURLToPath, pathToFileURL } from 'node:url';
import { cpSync, mkdtempSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import path from 'node:path';

const here = path.dirname(fileURLToPath(import.meta.url));
const jsDir = path.join(here, '..', '..', 'internal', 'server', 'web', 'js');

/* ---------------- minimal DOM stub ---------------- */

class ClassList {
  constructor() { this.set = new Set(); }
  add(...v) { v.forEach((x) => this.set.add(x)); }
  remove(...v) { v.forEach((x) => this.set.delete(x)); }
  contains(v) { return this.set.has(v); }
  toggle(v, on) {
    // Boolean() rather than !!: matches the console's own style (no-extra-boolean-cast-js).
    const want = on === undefined ? !this.set.has(v) : Boolean(on);
    if (want) this.set.add(v); else this.set.delete(v);
  }
}

class El {
  constructor(tag) {
    this.tagName = String(tag || 'div').toUpperCase();
    this.children = [];
    this.attrs = {};
    this.classList = new ClassList();
    this.style = {};
    this.dataset = {};
    this._text = '';
    this.value = '';
    this.checked = false;
    this.disabled = false;
    this.className = '';
    this.parentNode = null;
    this.offsetWidth = 120;
    this.offsetHeight = 40;
  }
  appendChild(child) { if (child) { child.parentNode = this; this.children.push(child); } return child; }
  insertBefore(child, ref) {
    if (!child) return child;
    child.parentNode = this;
    const idx = this.children.indexOf(ref);
    if (idx >= 0) this.children.splice(idx, 0, child);
    else this.children.push(child);
    return child;
  }
  append(...kids) { kids.forEach((k) => this.appendChild(k)); }
  removeChild(child) { this.children = this.children.filter((c) => c !== child); if (child) child.parentNode = null; return child; }
  contains(node) {
    if (!node) return false;
    if (node === this) return true;
    return this.children.some((c) => typeof c.contains === 'function' && c.contains(node));
  }
  // textContent must clear children on assignment like a real DOM: the renderers reset a table with
  // tb.textContent = "". Without the clear, rows from the previous round survive and the assertions
  // would inspect content that is no longer on the page.
  get textContent() { return this._text; }
  set textContent(v) { this._text = String(v == null ? '' : v); this.children = []; }

  setAttribute(k, v) { this.attrs[k] = String(v); }
  getAttribute(k) { return this.attrs[k] ?? null; }
  addEventListener(type, fn) {
    this._listeners = this._listeners || {};
    (this._listeners[type] = this._listeners[type] || []).push(fn);
  }
  removeEventListener(type, fn) {
    if (!this._listeners || !this._listeners[type]) return;
    this._listeners[type] = this._listeners[type].filter((x) => x !== fn);
  }
  dispatchEvent(ev) {
    const list = (this._listeners && this._listeners[ev.type]) || [];
    list.forEach((fn) => fn(ev));
    if (ev.type === 'change' && typeof this.onchange === 'function') this.onchange(ev);
    return true;
  }
  getBoundingClientRect() { return { top: 0, bottom: 40, left: 0, right: 120 }; }
  querySelector() { return null; }
  querySelectorAll() { return []; }
  focus() {}
  select() {}
  submit() {}
  // <dialog>'s two native methods: the stub only has to not throw, assertions inspect the structure.
  showModal() { this.open = true; }
  close() { this.open = false; }
}

const bySelector = new Map();
const el = (sel) => {
  if (!bySelector.has(sel)) bySelector.set(sel, new El('div'));
  return bySelector.get(sel);
};

const document = {
  body: new El('body'),
  documentElement: new El('html'),
  createElement: (tag) => new El(tag),
  createTextNode: (t) => ({ nodeValue: t }),
  querySelector: (sel) => el(sel),
  querySelectorAll: () => [],
  getElementById: (id) => el('#' + id),
  addEventListener() {},
  createTreeWalker: () => ({ nextNode: () => null }),
};

globalThis.document = document;
globalThis.window = {
  innerWidth: 1280, innerHeight: 800,
  matchMedia: () => ({ matches: false, addEventListener() {} }),
  addEventListener() {},
};
// Node 22 exposes navigator as a read-only getter, so it has to be redefined.
Object.defineProperty(globalThis, 'navigator', { value: { language: 'en-US' }, configurable: true });
globalThis.location = { search: '', origin: 'http://127.0.0.1:10087', hash: '' };
globalThis.NodeFilter = { SHOW_TEXT: 4 };
globalThis.localStorage = { getItem: () => null, setItem() {}, removeItem() {} };
globalThis.sessionStorage = { getItem: () => null, setItem() {}, removeItem() {} };
globalThis.setInterval = () => 0;
globalThis.clearInterval = () => {};
// Every admin endpoint answers {}: refresh() then really runs the render path end to end.
globalThis.fetch = async () => ({ ok: true, status: 200, text: async () => '{}' });

/* ---------------- load web/js as ESM ---------------- */

// web/js uses `import` syntax but the directory has no package.json, so Node would parse it as CJS.
// Copying it to a temp dir with a {"type":"module"} package.json is the cheapest fix and leaves the
// repo untouched.
const tmp = mkdtempSync(path.join(tmpdir(), 'console-smoke-'));
const copy = path.join(tmp, 'js');
cpSync(jsDir, copy, { recursive: true });
writeFileSync(path.join(copy, 'package.json'), JSON.stringify({ type: 'module' }));

const load = (rel) => import(pathToFileURL(path.join(copy, rel)).href);

const failures = [];
const check = (name, fn) => {
  try {
    fn();
    console.log(`  PASS ${name}`);
  } catch (e) {
    failures.push(`${name}: ${e && e.message}`);
    console.log(`  FAIL ${name}: ${e && e.message}`);
  }
};
// checkAsync is check but awaits the async chain: a mutation's tail is a Promise, so a plain check
// would pass before the catch actually runs (which is how a stray `refresh is not a function` stayed
// hidden).
const checkAsync = async (name, fn) => {
  try {
    await fn();
    console.log(`  PASS ${name}`);
  } catch (e) {
    failures.push(`${name}: ${e && e.message}`);
    console.log(`  FAIL ${name}: ${e && e.message}`);
  }
};

console.log('console smoke:');

// 1) Top-level wiring: importing executes it (event binding, refresh chains).
//
// Mark the logs page as "current" first: app.js's start() decides from that class whether to run
// refreshLogs(), and otherwise the fetch + render chain is never exercised here. A real regression
// once hid here: a missing `import { renderLogs }` threw only when that line ran, and .catch turned
// it into "Logs load failed" while the endpoint was actually answering 200.
el('#tab-logs').classList.add('on');
await load('app.js');
await new Promise((r) => setTimeout(r, 0)); // let app.js's async chain finish
check('app.js top-level executes', () => {});
check('app.js refreshes the logs page on start', () => {
  const txt = String(el('#toast').textContent || '');
  if (txt.includes('Logs load failed:') || txt.includes('Logs render failed:')) {
    throw new Error('logs page fetch/render failed: ' + txt);
  }
  if (el('#logs').children.length === 0) throw new Error('no rows written to the logs table');
});

// 2) The render functions: feed fixed data, confirm they neither throw nor leave the table empty.
const accounts = await load('render/accounts.js');
const keys = await load('render/keys.js');
const logs = await load('render/logs.js');
const settings = await load('render/settings.js');
const format = await load('format.js');
// The three blocks split out of app.js (overview / login panel / settings form) are assembled once
// more here: the classic split failure is "every file present, logic correct, but nobody calls init*".
const overview = await load('overview.js');
const oauth = await load('oauth.js');
const settingsForm = await load('settings-form.js');
const dom = await load('dom.js');

check('renderAccounts with an empty list', () => {
  accounts.renderAccounts([], 0);
  if (el('#accounts').children.length === 0) throw new Error('no empty-state row written');
});
check('renderAccounts with data', () => {
  accounts.renderAccounts([{
    id: 'a1', name: 'n1', email: 'e@x.com', username: 'u1', group: 'default',
    source: 'manual', key: 'sk-abc', is_pro: true, plan: 'Pro', email_verified: true,
    theos: { balance: '200' }, status: 'ok', enabled: true, failures: 0, last_used: 0,
  }], 1);
  if (el('#accounts').children.length === 0) throw new Error('no data row written');
});
check('renderKeys', () => {
  keys.renderKeys({ keys: [{ key: 'sk-123...4567', name: 'k1', group: 'default', enabled: true, created_at: 0, last_used: 0, requests: 3 }] });
  const cell = el('#keys').children[0].children[0];
  const wrap = cell.children[0];
  if (!wrap || wrap.className !== 'key-cell') throw new Error('key column is missing its .key-cell container');
  if (wrap.children[0].textContent !== 'sk-123...4567') throw new Error('keys should show the masked value by default');
  if (wrap.children.length !== 3 || wrap.children[1].textContent !== 'Show' || wrap.children[2].textContent !== 'Copy') {
    throw new Error('key row is missing the Show / Copy buttons');
  }
});
check('renderLogs', () => {
  logs.renderLogs([{ time: 0, endpoint: 'chat', model: 'm', status: 200, account: 'a', prompt_len: 10, output_len: 20, tokens_in: 1, tokens_out: 2, cost: 0.1 }]);
});
check('renderSettings', () => {
  settings.renderSettings({ request_timeout_sec: 120, max_retries: 3, log_keep: 500, cors_origin: '*', strict_model: true });
});
// Inline menu: the "actions" button is the only entry point for account governance, so if it throws
// the whole table becomes read-only. A real regression: when menuEl moved to dom.js its declaration
// was dropped, so the first line of openMenu (closeMenu()) threw a ReferenceError and clicks did
// nothing at all.
check('inline menu open / close', () => {
  const anchor = el('#menu-anchor');
  dom.openMenu(anchor, [
    { label: 'Quota', fn() {} },
    { sep: true },
    { label: 'Delete', danger: true, fn() {} },
  ]);
  if (document.body.children.length !== 1) throw new Error('menu was not attached to body');
  dom.closeMenu();
  if (document.body.children.length !== 0) throw new Error('closeMenu did not clear the menu');
  dom.closeMenu(); // idempotent: closing twice must not throw
});

// Sidebar collapse: driven only by a class on body plus a CSS variable, so a missing handler leaves
// the button dead.
check('sidebar collapse / expand', () => {
  const btn = el('#sideToggle');
  if (typeof btn.onclick !== 'function') throw new Error('sidebar toggle is not wired');
  btn.onclick();
  if (!document.body.classList.contains('side-collapsed')) throw new Error('did not switch to the collapsed state');
  btn.onclick();
  if (document.body.classList.contains('side-collapsed')) throw new Error('did not switch back to expanded');
});

check('fmtCompact pure function', () => {
  if (format.fmtCompact(1500) !== '1.5K') throw new Error('fmtCompact(1500) = ' + format.fmtCompact(1500));
});
// Header version: `git describe` and the docker build args already carry a v prefix and the API
// returns it verbatim, so prepending another one produced `vv0.1.4+efa5d24` in production.
await checkAsync('the version gets at most one v prefix', async () => {
  const version = await load('version.js');
  const cases = [
    ['v0.1.4+efa5d24', 'v0.1.4+efa5d24'],
    ['0.1.4', 'v0.1.4'],
    ['V1.0.0', 'V1.0.0'],
    ['', 'vdev'],
    [undefined, 'vdev'],
  ];
  for (const [input, want] of cases) {
    version.renderVersion(input);
    const got = String(el('#version').dataset.version || '');
    if (got !== want) throw new Error(`renderVersion(${JSON.stringify(input)}) = ${got}, want ${want}`);
    const sideGot = String(el('#appVersion').textContent || '');
    if (sideGot !== 'AutoDeepAI ' + want) throw new Error(`#appVersion = ${sideGot}, want AutoDeepAI ${want}`);
  }
});
check('renderSettings keeps an explicit 0', () => {
  // 0 is a legitimate value ("rate limiting off"): it once used `|| ""`, which swallowed the setting
  // into an empty box that looked like it had never applied.
  settings.renderSettings({ request_timeout_sec: 0, max_retries: 0, log_keep: 0, rate_limit_rps: 0, rate_limit_burst: 0, key_concurrency: 0 });
  const zeros = ['#sRps', '#sBurst', '#sConcurrency'].filter((s) => el(s).value !== '0');
  if (zeros.length) throw new Error('explicit 0 was swallowed into an empty value: ' + zeros.join(','));
});
check('empty states render English copy', () => {
  // The empty state is the default view of a fresh install, and it is the one cell kind whose copy
  // comes straight from emptyRow(); a stray non-English character there would greet every new user.
  const cjk = /[\u4e00-\u9fff]/;
  logs.renderLogs([]);
  keys.renderKeys({ keys: [] });
  accounts.renderAccounts([], 0);
  overview.renderOverview({ stats: {}, models: [], keys: [] });
  const where = [];
  ['#logs', '#keys', '#accounts', '#models'].forEach((sel) => {
    const text = el(sel).children
      .map((r) => (r.children || []).map((c) => String(c.textContent || '')).join(' '))
      .join(' ');
    if (cjk.test(text)) where.push(sel + ': ' + text);
  });
  if (where.length) throw new Error('empty state still contains Chinese: ' + where.join(' | '));
});
check('perSecondText pure function', () => {
  const { perSecondText } = format;
  if (perSecondText({}) !== '—') throw new Error('an empty object should render as —');
  if (perSecondText({ theosPerSecond: {} }) !== '—') throw new Error('an empty map should render as —');
  if (perSecondText({ theosPerSecond: { standard: '0.5' } }) !== '0.5') throw new Error('a single tier should show only the number');
  if (perSecondText({ theosPerSecond: { a: '1', b: '2' } }) !== 'a: 1 · b: 2') throw new Error('multi-tier formatting is wrong');
});

check('renderOverview with empty data', () => {
  overview.renderOverview({ stats: {}, models: [], keys: [] });
  if (el('#kpis').children.length === 0) throw new Error('no KPI cards drawn');
});
check('renderOverview with models', () => {
  overview.renderOverview({
    stats: {}, keys: [], models_updated: 0,
    models: [{ id: 'm1', name: 'M1', reasoning: true, input: ['text'], contextWindow: 100, maxTokens: 10, theosPerRequest: '0' }],
  });
  if (el('#models').children.length === 0) throw new Error('no rows written to the model table');
});
check('loadHealth', () => {
  overview.loadHealth();
});
// Cache hit rate basis: the headline number is today's, the all-time figure moves into the tooltip.
// Production symptom: the card showed 15.1% (all-time 228.2M/1.51G) while the day itself was 94%
// (228.2M/242.4M) — one card mixing two different denominators.
check('the cache hit rate uses today\'s basis, all-time stays in the tooltip', () => {
  overview.renderOverview({
    stats: { total_tokens_in: 1000, total_cached_tokens: 100, day_tokens_in: 200, day_cached_tokens: 150 },
    models: [], keys: [],
  });
  const cards = el('#kpis').children.map((c) => ({
    k: String((c.children[0] || {}).textContent || ''),
    v: String((c.children[1] || {}).textContent || ''),
    title: String(c.title || ''),
  }));
  const hit = cards.find((c) => c.k.includes('Cache hit rate'));
  if (!hit) throw new Error('no cache hit rate card');
  if (hit.v !== '75.0%') throw new Error('today\'s hit rate = ' + hit.v + ' (want 75.0%)');
  if (!hit.title.includes('10.0%')) throw new Error('tooltip is missing the all-time hit rate: ' + hit.title);
});
// 499 = the client left first: neither success nor upstream failure, so the log uses the warn colour.
check('log 499 uses the warn colour', () => {
  logs.renderLogs([{
    time: 1, endpoint: 'chat', model: 'm', status: 499, latency_ms: 5, err: 'context canceled',
  }]);
  const badge = el('#logs').children[0].children[4].children[0];
  if (!String(badge.className || '').includes('badge')) throw new Error('status column is not a badge');
  if (!String(badge.className || '').includes('warn')) throw new Error('499 does not use the warn colour: ' + badge.className);
});
check('initOAuth / initSettingsForm can be mounted repeatedly', () => {
  oauth.initOAuth({ refresh() {} });
  settingsForm.initSettingsForm({ refresh() {} });
  if (typeof el('#oauthLogin').onclick !== 'function') throw new Error('login button is not wired');
  if (typeof el('#saveSettings').onclick !== 'function') throw new Error('settings save is not wired');
});

// Mutation tails: after the split, "refresh" can only arrive through setReload, so this pins that the
// injected value is actually called. A real regression left four places (accountOp / keyOp /
// finishCheckin / group reassignment) calling a bare `refresh()`, and the tail TypeError was eaten by
// .catch into "Failed: refresh is not a function" — which looks like a dead API.
await checkAsync('mutation tails use the injected reload', async () => {
  const actions = await load('actions.js');
  let reloads = 0;
  actions.setReload(() => { reloads++; });
  // The three oldest call sites first: they are where the bare refresh() had been left behind.
  await actions.accountOp('toggle', { id: 1 });
  await actions.keyOp('toggle', 'sk-x');
  await actions.finishCheckin(2, []);
  if (reloads !== 3) throw new Error(`3 tails triggered reload ${reloads} times (want 3)`);
  if (typeof actions.keySetGroup !== 'function') {
    throw new Error('actions.js does not export keySetGroup (reassigning a group must be "mutate + reload")');
  }
  await actions.keySetGroup('sk-x', 'grp');
  if (reloads !== 4) throw new Error(`reload ran ${reloads} times after the group change (want 4)`);
  const txt = String(el('#toast').textContent || '');
  if (txt.includes('is not a function')) throw new Error('a tail still calls a bare refresh: ' + txt);
  // Only the error prefix counts: finishCheckin's success copy legitimately mentions "0 failed".
  if (txt.includes('Failed:')) throw new Error('a mutation tail reported an error: ' + txt);
});

// Key 404 self-healing: when the target is already gone (deleted in another tab) one reload is
// required, otherwise the list keeps a ghost row that 404s on every click.
await checkAsync('a key operation that hits 404 still reloads', async () => {
  const actions = await load('actions.js');
  let reloads = 0;
  actions.setReload(() => { reloads++; });
  const saved = globalThis.fetch;
  globalThis.fetch = async () => ({
    ok: false,
    status: 404,
    text: async () => JSON.stringify({ error: { message: 'key not found', type: 'not_found_error' } }),
  });
  try {
    await actions.keyOp('toggle', 'sk-gone');
  } finally {
    globalThis.fetch = saved;
  }
  if (reloads !== 1) throw new Error(`reload ran ${reloads} times after the 404 (want 1)`);
  if (!String(el('#toast').textContent || '').includes('Failed:')) throw new Error('a 404 should still report an error');
});

// Proxy / machine-fingerprint dialog: the before → after fields must be a structured list, and a
// dangerous action must use the danger button. It used to be one concatenated sentence, which a long
// proxy host turned into mush and which never showed what the value would become.
await checkAsync('the exit-change dialog is a structured field list', async () => {
  const dialog = await load('dialog.js');
  const rows = [
    { label: 'Account', value: 'u***@x.com', mono: false },
    { label: 'Current exit', value: 'eu.gw.proxylane.dev:10001' },
    { label: 'New exit', value: 'Proxy pool random assignment' },
  ];

  // Not awaited: listeners are no-ops in the stub, so the Promise never settles (a real DOM settles it
  // from the button).
  dialog.confirmDialog({ title: 'Reassign proxy', rows: rows, message: 'After switching the exit…', okText: 'Reassign' });
  const card = document.body.children.at(-1).children[0];
  const list = card.children.find((c) => c.className === 'dialog-rows');
  if (!list) throw new Error('no dialog-rows list');
  if (list.children.length !== rows.length) {
    throw new Error(`field count = ${list.children.length}, want ${rows.length}`);
  }
  const first = list.children[0];
  if (String(first.children[0].textContent) !== 'Account') throw new Error('wrong label: ' + first.children[0].textContent);
  if (String(first.children[1].textContent) !== 'u***@x.com') throw new Error('wrong value: ' + first.children[1].textContent);
  if (String(first.children[1].className || '') !== '') throw new Error('mono:false must not add the monospace class');
  if (String(list.children[1].children[1].className || '') !== 'mono') throw new Error('the proxy host should be monospace');
  const actions2 = card.children.find((c) => c.className === 'dialog-actions');
  const okBtn = actions2.children.at(-1);
  if (!String(okBtn.className || '').includes('primary')) throw new Error('the confirm button is not primary: ' + okBtn.className);
  if (String(okBtn.textContent) !== 'Reassign') throw new Error('confirm button copy = ' + okBtn.textContent);

  // Dangerous actions (clearing the proxy / deleting): same entry point, but the button turns danger.
  dialog.confirmDialog({ title: 'Clear proxy', rows: rows, danger: true, okText: 'Clear proxy' });
  const card2 = document.body.children.at(-1).children[0];
  const actions3 = card2.children.find((c) => c.className === 'dialog-actions');
  const okBtn2 = actions3.children.at(-1);
  if (!String(okBtn2.className || '').includes('danger')) throw new Error('the dangerous action does not use the danger button: ' + okBtn2.className);
});

// The logs empty state must span all 13 columns of #logTable (it stayed at 12 after the session
// column was added).
check('logs empty-state row colspan = 13', () => {
  logs.renderLogs([]);
  const td = el('#logs').children[0].children[0];
  if (td.colSpan !== 13) throw new Error('logs empty-state colSpan = ' + td.colSpan + ' (want 13)');
});

// A newly created API key is a modal that does not auto-dismiss (read-only key box plus a one-click
// copy button).
await checkAsync('secretDialog shows the one-time key and a copy button', async () => {
  const dialog = await load('dialog.js');
  dialog.secretDialog({ title: 'API key created', message: 'Save it now', secret: 'sk-test-once-123' });
  const card = document.body.children.at(-1).children[0];
  const input = card.children.find((c) => c.tagName === 'INPUT');
  if (!input || input.value !== 'sk-test-once-123' || !input.readOnly) {
    throw new Error('secretDialog is missing the read-only key input');
  }
  const actionsBar = card.children.find((c) => c.className === 'dialog-actions');
  if (!actionsBar || actionsBar.children.length < 2) {
    throw new Error('secretDialog is missing the copy / close buttons');
  }
});

// Dynamic copy (toasts, settings placeholders, quota hints) must stay English too.
await checkAsync('dynamic copy stays English', async () => {
  const actions = await load('actions.js');
  const cjk = /[\u4e00-\u9fff]/;
  actions.setReload(() => {});
  await actions.finishCheckin(3, [{ name: 'a1', err: 'timeout' }]);
  const toastTxt = String(el('#toast').textContent || '');
  if (cjk.test(toastTxt)) throw new Error('finishCheckin toast still contains Chinese: ' + toastTxt);

  settings.renderSettings({ admin_password_set: true });
  if (cjk.test(String(el('#sPw').placeholder || ''))) {
    throw new Error('#sPw placeholder still contains Chinese: ' + el('#sPw').placeholder);
  }

  accounts.renderAccounts([{
    id: 'a2', name: 'n2', email: 'e@x.com', username: 'u2', group: 'default',
    source: 'manual', key: 'sk-abc', is_pro: false, plan: 'Free', email_verified: true,
    theos: { balance: '10', refresh_at: '2026-11-28T00:00:00Z' },
    status: 'ok', enabled: true, failures: 0, last_used: 0,
  }], 1);
  const rowTitle = String(el('#accounts').children[0].title || '');
  if (cjk.test(rowTitle)) throw new Error('account row title still contains Chinese: ' + rowTitle);
});

// The overview runtime health card must include the 6th card (egress cooling / proof) and keep the
// account seal badge in sync with the encrypted state.
check('the overview shows egress cooling / proof and the encrypted-state badge', () => {
  overview.renderOverview({
    stats: {}, models: [], keys: [],
    proxy_cooling: 2, proof: 'helper', quota_due: 5, encrypted: true,
  });
  if (el('#runtimeBody').children.length !== 6) {
    throw new Error('runtime health card count = ' + el('#runtimeBody').children.length + ' (want 6)');
  }
  const seal = el('#acctSealBadge');
  if (!seal.classList.contains('ok')) throw new Error('encrypted=true should give the badge the ok class');
  if (!String(seal.textContent || '').includes('State file is encrypted')) throw new Error('badge copy is wrong: ' + seal.textContent);
});

// On-demand key reveal goes through POST /admin/api/keys {action:"reveal", key}, and the English
// button copy must match.
await checkAsync('keyReveal fetches the full key on demand', async () => {
  const actions = await load('actions.js');
  const prevFetch = globalThis.fetch;
  let seen = null;
  globalThis.fetch = async (url, init) => {
    seen = { url, method: init && init.method, body: init && init.body };
    return { ok: true, status: 200, text: async () => JSON.stringify({ ok: true, key: 'sk-full-revealed-secret-9999' }) };
  };
  try {
    const full = await actions.keyReveal('sk-ful...9999');
    if (full !== 'sk-full-revealed-secret-9999') throw new Error('keyReveal returned the wrong value: ' + full);
    if (!seen || seen.url !== '/admin/api/keys' || seen.method !== 'POST') throw new Error('keyReveal used the wrong path / method');
    const body = JSON.parse(seen.body);
    if (body.action !== 'reveal' || body.key !== 'sk-ful...9999') throw new Error('keyReveal sent the wrong body: ' + seen.body);

    keys.renderKeys({ keys: [{ key: 'sk-ful...9999', name: 'k1', group: 'default', enabled: true, created_at: 0, last_used: 0, requests: 1 }] });
    const wrap = el('#keys').children[0].children[0].children[0];
    if (wrap.children[1].textContent !== 'Show' || wrap.children[2].textContent !== 'Copy') {
      throw new Error('key buttons have the wrong copy: ' + wrap.children[1].textContent + '/' + wrap.children[2].textContent);
    }
  } finally {
    globalThis.fetch = prevFetch;
  }
});

check('renderLogs preserves newest-first server order', () => {
  logs.renderLogs([
    { time: 300, endpoint: 'chat', model: 'newest', status: 200, latency_ms: 10 },
    { time: 100, endpoint: 'chat', model: 'oldest', status: 200, latency_ms: 10 },
  ]);
  const firstModel = String(el('#logs').children[0].children[2].textContent || '');
  if (firstModel !== 'newest') throw new Error('expected newest log first, got: ' + firstModel);
});

await checkAsync('version check preserves release tooltip and points update to /releases', async () => {
  const version = await load('version.js');
  const prevFetch = globalThis.fetch;
  try {
    version.renderVersion('1.2.3');
    globalThis.fetch = async () => ({ ok: true, status: 200, text: async () => JSON.stringify({ update_available: false }) });
    version.checkUpdate();
    await new Promise((r) => setTimeout(r, 0));
    if (el('#version').title !== 'GitHub · v1.2.3') {
      throw new Error('release tooltip clobbered: ' + el('#version').title);
    }
    globalThis.fetch = async () => ({ ok: true, status: 200, text: async () => JSON.stringify({ update_available: true, latest: 'v1.3.0' }) });
    version.checkUpdate();
    await new Promise((r) => setTimeout(r, 0));
    if (!String(el('#version').href || '').endsWith('/releases')) {
      throw new Error('update link did not point to /releases: ' + el('#version').href);
    }
  } finally {
    globalThis.fetch = prevFetch;
  }
});

await checkAsync('custom select dropdown opens, updates value, and fires change', async () => {
  const selMod = await load('select.js');
  const host = new El('div');
  const sel = new El('select');
  sel.className = 'w-140';
  sel.setAttribute('aria-label', 'Filter by billing tier');
  const o1 = new El('option'); o1.value = ''; o1.textContent = 'All tiers';
  const o2 = new El('option'); o2.value = 'free'; o2.textContent = 'Free tier';
  const o3 = new El('option'); o3.value = 'premier'; o3.textContent = 'Premier';
  sel.append(o1, o2, o3);
  sel.options = [o1, o2, o3];
  sel.value = '';
  host.appendChild(sel);

  let changed = 0;
  sel.onchange = () => { changed++; };

  const inst = selMod.enhanceSelect(sel);
  if (!inst || inst.btn.children[0].textContent !== 'All tiers') {
    throw new Error('initial label mismatch');
  }
  inst.open();
  const menu = document.body.children.find((c) => c.className === 'select-menu');
  if (!menu || menu.children.length !== 3) {
    throw new Error('dropdown menu did not render 3 options');
  }
  // Click the 2nd option ("Free tier").
  menu.children[1].dispatchEvent({ type: 'click', preventDefault() {}, stopPropagation() {} });
  if (sel.value !== 'free' || changed !== 1) {
    throw new Error(`expected value=free and changed=1, got value=${sel.value} changed=${changed}`);
  }
  if (inst.btn.children[0].textContent !== 'Free tier') {
    throw new Error('trigger label did not update: ' + inst.btn.children[0].textContent);
  }
  // Programmatic value update + syncSelect.
  sel.value = 'premier';
  selMod.syncSelect(sel);
  if (inst.btn.children[0].textContent !== 'Premier') {
    throw new Error('syncSelect did not update label: ' + inst.btn.children[0].textContent);
  }
});

if (failures.length) {
  console.error(`\n${failures.length} failure(s):`);
  failures.forEach((f) => console.error('  - ' + f));
  process.exit(1);
}
console.log('\nall checks passed');
