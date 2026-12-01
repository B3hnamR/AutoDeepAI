// Cache-hit drill-down: split "today's hit rate" into distributions by model / endpoint / hour / key.
//
// Why this script exists: the console only exposes one aggregate number (day_cached / day_tokens_in).
// A low value there can mean three completely different things, with completely different fixes:
//   1. the upstream never reports the cache field (cached stays 0) — only changing model / endpoint helps;
//   2. prefixes are no longer reused (each tenant builds its own prompt) — that is traffic shape, not a bug;
//   3. some path drops the usage payload (tokens_in present but cached missing) — that is the real defect.
// The aggregate alone cannot tell these three apart, so we break the data down per dimension and look at
// the share with no cache reported.
//
// Data source: /admin/api/logs (server-side decrypted LogEntry values, including tokens_in / cached_tokens).
// Usage:
//   node scripts/cache-hit.mjs --selftest
//   AUTODEEP_ADMIN_PASSWORD=xxx node scripts/cache-hit.mjs               # today
//   node scripts/cache-hit.mjs --base http://127.0.0.1:10087 --hours 24
//
// Note: the day boundary follows the gateway's local date (UTC by default inside containers).

import { pathToFileURL } from 'node:url';

const DEFAULT_BASE = process.env.AUTODEEP_BASE || 'http://127.0.0.1:10087';

// percent formats cached/total with one decimal; with no samples it returns — (never draw it as 0%).
export function percent(cached, total) {
  if (!(total > 0)) return '—';
  return ((cached / total) * 100).toFixed(1) + '%';
}

// bucket is the aggregate result for a group of log entries.
function bucket() {
  return { entries: 0, used: 0, tokensIn: 0, cached: 0, noCache: 0, zeroUsage: 0 };
}

function add(b, e) {
  b.entries++;
  const tin = Number(e.tokens_in) || 0;
  const cached = Number(e.cached_tokens) || 0;
  if (tin <= 0) {
    // The upstream returned no usage (the trailing streaming frame was lost / the upstream omitted it):
    // count it in neither the numerator nor the denominator.
    b.zeroUsage++;
    return;
  }
  b.used++;
  b.tokensIn += tin;
  b.cached += Math.min(cached, tin);
  if (cached <= 0) b.noCache++;
}

// aggregate folds an array of log entries into an overall row plus four dimension buckets (pure
// function, unit-testable).
//
// entries only needs time / model / endpoint / key / tokens_in / cached_tokens.
export function aggregate(entries, opts) {
  const o = opts || {};
  const hoursOf = o.hours || 0;
  const total = bucket();
  const dims = { model: new Map(), endpoint: new Map(), hour: new Map(), key: new Map() };
  const now = o.now || Date.now();

  for (const e of entries || []) {
    if (!e) continue;
    // Count only samples inside the window: the log API has its own since parameter, but the
    // cross-day / timezone semantics have to be pinned down here.
    if (hoursOf > 0 && (now - (Number(e.time) || 0) * 1000) / 3600000 > hoursOf) continue;
    add(total, e);
    const hourKey = hourLabel(e.time);
    const pairs = [
      ['model', e.model || '-'],
      ['endpoint', e.endpoint || '-'],
      ['hour', hourKey],
      ['key', e.key || '-'],
    ];
    for (const [dim, k] of pairs) {
      const m = dims[dim];
      if (!m.has(k)) m.set(k, bucket());
      add(m.get(k), e);
    }
  }
  return { total: total, model: dims.model, endpoint: dims.endpoint, hour: dims.hour, key: dims.key };
}

// hourLabel buckets by hour in the gateway's local timezone (consistent with the gateway when the script
// runs on the same host).
function hourLabel(sec) {
  const d = new Date((Number(sec) || 0) * 1000);
  const two = (n) => String(n).padStart(2, '0');
  return `${two(d.getMonth() + 1)}-${two(d.getDate())} ${two(d.getHours())}:00`;
}

// topRows turns a Map into the top n rows by tokensIn descending (plus one "Other" roll-up).
function topRows(map, n) {
  const rows = [...map.entries()].sort((a, b) => b[1].tokensIn - a[1].tokensIn);
  if (rows.length <= n) return rows;
  const head = rows.slice(0, n);
  const rest = bucket();
  for (const [, b] of rows.slice(n)) {
    rest.entries += b.entries;
    rest.used += b.used;
    rest.tokensIn += b.tokensIn;
    rest.cached += b.cached;
    rest.noCache += b.noCache;
    rest.zeroUsage += b.zeroUsage;
  }
  head.push([`Other (${rows.length - n} items)`, rest]);
  return head;
}

function pad(s, n) {
  s = String(s);
  // Wide (CJK) characters count as two columns so tables still line up in the terminal.
  const width = [...s].reduce((w, ch) => w + (ch.charCodeAt(0) > 0x2e80 ? 2 : 1), 0);
  return s + ' '.repeat(Math.max(0, n - width));
}

function printTable(title, rows) {
  console.log(`\n${title}`);
  console.log(`  ${pad('Item', 26)}${pad('Reqs', 8)}${pad('Tokens in', 12)}${pad('Hit rate', 9)}No-cache share`);
  for (const [k, b] of rows) {
    const noCache = b.used > 0 ? percent(b.noCache, b.used) : '—';
    console.log(
      `  ${pad(k, 26)}${pad(b.entries, 8)}${pad(fmt(b.tokensIn), 12)}` +
      `${pad(percent(b.cached, b.tokensIn), 9)}${noCache}`
    );
  }
}

function fmt(n) {
  if (n >= 1e6) return (n / 1e6).toFixed(2) + 'M';
  if (n >= 1e3) return (n / 1e3).toFixed(1) + 'K';
  return String(n);
}

function summary(agg) {
  const t = agg.total;
  console.log(`Overall: hit rate ${percent(t.cached, t.tokensIn)}` +
    ` (${fmt(t.cached)} hit / ${fmt(t.tokensIn)} in)`);
  console.log(`  ${t.entries} log entries: ${t.used} with usage, ${t.zeroUsage} without; ` +
    `${t.noCache} of those with usage report cached=0 (${percent(t.noCache, t.used)})`);
  if (t.noCache / Math.max(t.used, 1) > 0.5) {
    console.log('  ⚠ over half the samples have cached=0: check the per-model breakdown below — most likely the upstream simply never reports the cache field.');
  }
}

function report(agg) {
  summary(agg);
  printTable('By model (top 10, by tokens in)', topRows(agg.model, 10));
  printTable('By endpoint', topRows(agg.endpoint, 10));
  printTable('By key', topRows(agg.key, 10));
  printTable('By hour (last 12)', [...agg.hour.entries()].sort().slice(-12));
}

/* ---------------- self-test ---------------- */

function selftest() {
  const now = Date.UTC(2026, 10, 14, 3, 0, 0);
  const t = (h) => Math.floor((now - h * 3600000) / 1000);
  const entries = [
    { time: t(0.5), model: 'm1', endpoint: 'responses', key: 'k1', tokens_in: 1000, cached_tokens: 800 },
    { time: t(0.4), model: 'm1', endpoint: 'responses', key: 'k1', tokens_in: 1000, cached_tokens: 0 },
    { time: t(0.3), model: 'm2', endpoint: 'chat', key: 'k2', tokens_in: 0, cached_tokens: 0 },
    { time: t(0.2), model: 'm2', endpoint: 'chat', key: 'k2', tokens_in: 500, cached_tokens: 500 },
    { time: t(0.1), model: 'm2', endpoint: 'chat', key: 'k2', tokens_in: 500 },
  ];
  const agg = aggregate(entries, { now });
  const checks = [
    ['total tokens in', agg.total.tokensIn, 3000],
    ['total cached', agg.total.cached, 1300],
    ['entries with usage', agg.total.used, 4],
    ['entries without usage', agg.total.zeroUsage, 1],
    ['cached=0 entries', agg.total.noCache, 2],
    ['m1 hit rate', percent(agg.model.get('m1').cached, agg.model.get('m1').tokensIn), '40.0%'],
    ['m2 hit rate', percent(agg.model.get('m2').cached, agg.model.get('m2').tokensIn), '50.0%'],
    ['display with no samples', percent(0, 0), '—'],
    ['window filter', aggregate(entries, { now, hours: 0.35 }).total.entries, 3],
  ];
  let bad = 0;
  for (const [name, got, want] of checks) {
    if (got !== want) {
      bad++;
      console.error(`  FAIL ${name}: ${got} != ${want}`);
    }
  }
  if (bad) process.exit(1);
  console.log(`self-test passed (${checks.length} checks)`);
  report(agg);
}

/* ---------------- CLI ---------------- */

function parseArgs(argv) {
  const out = { base: DEFAULT_BASE, hours: 0, limit: 20000, selftest: false };
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (a === '--selftest') out.selftest = true;
    else if (a === '--base') out.base = argv[++i];
    else if (a === '--hours') out.hours = Number(argv[++i]);
    else if (a === '--limit') out.limit = Number(argv[++i]);
    else if (a === '--help' || a === '-h') {
      console.log('Usage: node scripts/cache-hit.mjs [--base URL] [--hours N] [--limit N] [--selftest]');
      console.log('The admin password is read from AUTODEEP_ADMIN_PASSWORD (may be left empty on loopback).');
      process.exit(0);
    }
  }
  return out;
}

async function main() {
  const args = parseArgs(process.argv.slice(2));
  if (args.selftest) return selftest();

  // --hours is converted into since: the API only understands Unix seconds, so the timezone semantics
  // are left to the gateway itself.
  const since = args.hours > 0 ? Math.floor(Date.now() / 1000 - args.hours * 3600) : 0;
  const url = `${args.base.replace(/\/$/, '')}/admin/api/logs?limit=${args.limit}` +
    (since ? `&since=${since}` : '');
  const headers = {};
  if (process.env.AUTODEEP_ADMIN_PASSWORD) {
    headers['X-Admin-Password'] = process.env.AUTODEEP_ADMIN_PASSWORD;
  }

  let payload;
  try {
    const res = await fetch(url, { headers });
    if (!res.ok) {
      console.error(`request to ${url} failed: HTTP ${res.status}`);
      const hint = res.status === 401 ? '(admin password missing or wrong; set AUTODEEP_ADMIN_PASSWORD)' : '';
      console.error(hint);
      process.exit(2);
    }
    payload = await res.json();
  } catch (err) {
    console.error(`request to ${url} failed: ${err && err.message}`);
    process.exit(2);
  }

  const entries = (payload && payload.logs) || [];
  if (!entries.length) {
    console.error('no log samples (no requests inside the window, or the data file is empty)');
    process.exit(3);
  }
  console.log(`${args.base} · ${entries.length} samples` +
    (args.hours ? ` · last ${args.hours} hours` : ' · all'));
  report(aggregate(entries, { hours: args.hours }));
}

// Run the CLI only when executed directly (when imported, only the pure functions are exported, which
// keeps unit testing easy).
//
// pathToFileURL throws TypeError on non-path input (and Windows relative paths are not resolved on their
// own either), so wrap it: a failed call just means "not the entry point", which is safer than letting the
// script blow up in an import scenario.
function isEntryPoint() {
  if (!process.argv[1]) return false;
  try {
    return import.meta.url === pathToFileURL(process.argv[1]).href;
  } catch {
    return false;
  }
}

if (isEntryPoint()) {
  await main();
}
