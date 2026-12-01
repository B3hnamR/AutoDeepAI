// Prefix-churn check: measure whether the client actually keeps a stable prefix.
//
// Background: with a cache hit rate of only 60–70%, cached/prompt alone cannot separate two very
// different causes —
//   A. the client rewrites system / tools every turn (the prefix changes, so a miss is inevitable);
//   B. the prefix is stable but the account changed / idle time exceeded the upstream TTL (the cache
//      partition moved).
// Since v0.1.29 the gateway records `affinity` (session stickiness id) and `prefix` (a short hash of the
// cacheable prefix) in request logs; grouping by affinity separates A from B:
//   - several distinct prefixes under one affinity  → A (the prefix is churning)
//   - exactly one prefix under one affinity         → prefix is stable, a 0 hit rate means B
//
// Usage:
//   ADMIN_PW=... node scripts/prefix-churn.mjs
//   GW=http://127.0.0.1:10087 ADMIN_PW=... LIMIT=500 node scripts/prefix-churn.mjs
//
// Note: these two log columns only appear **after a build containing that change is deployed**; older
// versions never emit them.

const GW = (process.env.GW || 'http://127.0.0.1:10087').replace(/\/+$/, '');
const PW = process.env.ADMIN_PW || process.env.AUTODEEP_ADMIN_PASSWORD || '';
const LIMIT = Number(process.env.LIMIT || 500);

if (!PW) {
  console.error('missing ADMIN_PW (or AUTODEEP_ADMIN_PASSWORD)');
  process.exit(2);
}

const res = await fetch(`${GW}/admin/api/logs?limit=${LIMIT}`, {
  headers: { 'X-Admin-Password': PW },
});
if (!res.ok) {
  console.error(`failed to fetch logs: HTTP ${res.status} ${await res.text()}`);
  process.exit(1);
}
const body = await res.json();
const logs = body.logs || [];

const pct = (n, d) => (d > 0 ? `${((100 * n) / d).toFixed(1)}%` : '—');
const compact = (n) => (n >= 1e9 ? `${(n / 1e9).toFixed(2)}B` : n >= 1e6 ? `${(n / 1e6).toFixed(2)}M` : n >= 1e3 ? `${(n / 1e3).toFixed(1)}K` : String(n));

// Only 200 requests that actually consumed prompt tokens are considered: other responses carry no usage,
// so a ratio over them would be meaningless.
const ok = logs.filter((l) => l.status === 200 && (l.tokens_in || 0) > 0);

const withAffinity = ok.filter((l) => l.affinity);
const withPrefix = ok.filter((l) => l.prefix);
const withAffinityOnly = withAffinity;
if (withAffinity.length === 0) {
  console.log(`${ok.length} samples are 200 but none of them has an affinity field.`);
  console.log('→ this means the build running in production predates the §94 change; deploy it first, then rerun.');
  process.exit(0);
}

// Group by affinity: request count, prefix count, requests per prefix, read-hit tokens.
//
// Only requests **carrying an affinity field** are counted: logs written before that deployment lack both
// columns, and mixing them in would look like one huge "stable prefix" session and skew the conclusion
// (in practice it flattens churn straight to 0).
const groups = new Map();
for (const l of withAffinityOnly) {
  const key = l.affinity || '(none)';
  let g = groups.get(key);
  if (!g) {
    g = { key, reqs: 0, prefixes: new Map(), tokIn: 0, cached: 0 };
    groups.set(key, g);
  }
  g.reqs += 1;
  g.tokIn += l.tokens_in || 0;
  g.cached += l.cached_tokens || 0;
  const p = l.prefix || '(none)';
  g.prefixes.set(p, (g.prefixes.get(p) || 0) + 1);
}

const rows = [...groups.values()].map((g) => {
  const top = Math.max(...g.prefixes.values());
  return {
    key: g.key,
    reqs: g.reqs,
    prefixes: g.prefixes.size,
    // churn = 1 − share of the most common prefix: 0 means the prefix never changed.
    churn: 1 - top / g.reqs,
    tokIn: g.tokIn,
    hit: g.tokIn > 0 ? g.cached / g.tokIn : 0,
  };
});

const multi = rows.filter((r) => r.prefixes > 1);
const multiReqs = multi.reduce((a, r) => a + r.reqs, 0);
const multiTok = multi.reduce((a, r) => a + r.tokIn, 0);
const multiCached = multi.reduce((a, r) => a + Math.round(r.hit * r.tokIn), 0);
const stable = rows.filter((r) => r.prefixes === 1);
const stableTok = stable.reduce((a, r) => a + r.tokIn, 0);
const stableCached = stable.reduce((a, r) => a + Math.round(r.hit * r.tokIn), 0);

const totalTok = ok.reduce((a, l) => a + (l.tokens_in || 0), 0);
const totalCached = ok.reduce((a, l) => a + (l.cached_tokens || 0), 0);
const legacy = ok.length - withAffinity.length;

console.log(`sample window: ${new Date(logs[0]?.time * 1000 || 0).toISOString()} ~ ${new Date(logs.at(-1)?.time * 1000 || 0).toISOString()}`);
console.log(`200 with usage: ${ok.length} · with affinity: ${withAffinity.length} · with prefix: ${withPrefix.length}`);
console.log(`overall hit rate: ${pct(totalCached, totalTok)} (${compact(totalCached)} / ${compact(totalTok)})`);
if (legacy > 0) console.log(`(${legacy} of them are pre-deployment logs without the fingerprint columns and were excluded from the grouped statistics)`);
console.log('');

console.log(`requests grouped: ${withAffinityOnly.length} (${withAffinityOnly.reduce((a, l) => a + (l.tokens_in || 0), 0) > 0 ? compact(withAffinityOnly.reduce((a, l) => a + (l.tokens_in || 0), 0)) : 0} token)`);
console.log(`sessions with a stable prefix: ${stable.length}, ${stable.reduce((a, r) => a + r.reqs, 0)} requests, hit ${pct(stableCached, stableTok)}`);
console.log(`sessions with a changing prefix: ${multi.length}, ${multiReqs} requests (${pct(multiReqs, ok.length)}), hit ${pct(multiCached, multiTok)}`);
console.log('');

if (multi.length) {
  console.log('sessions with the worst prefix churn (by request count):');
  console.log(`  ${'churn'.padStart(6)}  ${'reqs'.padStart(4)}  ${'prefix'.padStart(6)}  ${'hit%'.padStart(6)}   affinity`);
  for (const r of multi.sort((a, b) => b.reqs - a.reqs).slice(0, 10)) {
    console.log(`  ${pct(r.churn * 100, 100).padStart(6)}  ${String(r.reqs).padStart(4)}  ${String(r.prefixes).padStart(6)}  ${pct(r.hit * 100, 100).padStart(6)}   ${r.key}`);
  }
  console.log('');
  console.log('reading: high churn → the client rewrites system / tools every turn (fix client-side);');
  console.log('        only one prefix but still a low hit rate → account rotation or upstream TTL expiry (gateway/network side).');
} else {
  console.log('no prefix churn found: exactly one prefix per affinity.');
  console.log('so the hit-rate gap comes from cold starts / TTL expiry / account rotation, not from the client rewriting its prefix.');
}
