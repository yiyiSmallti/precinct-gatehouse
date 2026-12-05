// Property test for the request log page; ids refer to docs/property-tests.md.
// Run: node --test internal/admin/ui/js/pages/logs.prop.test.mjs
// Self-contained (seeded generator, node:test): the repository has no JS
// package or runner. outputSpeed is not exported and logs.js imports browser
// modules, so the test evaluates the function's own source text.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';

const src = readFileSync(new URL('./logs.js', import.meta.url), 'utf8');
const start = src.indexOf('const MIN_GEN_MS');
const end = src.indexOf('\n}\n', src.indexOf('function outputSpeed', start)) + 3;
assert.ok(start >= 0 && end > start, 'outputSpeed not found in logs.js');
const outputSpeed = new Function(`${src.slice(start, end)}\nreturn outputSpeed;`)();

// mulberry32: a small seeded PRNG, so a failure is reproducible from its seed
function rng(seed) {
  let a = seed >>> 0;
  return () => {
    a = (a + 0x6d2b79f5) >>> 0;
    let t = a;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}
const SEED = Number(process.env.PROP_SEED || 20261205);
const CASES = Number(process.env.PROP_CASES || 2000);

function genRecord(r) {
  const pick = (xs) => xs[Math.floor(r() * xs.length)];
  const num = (max) => pick([0, 1, 49, 50, 51, Math.floor(r() * max)]);
  return {
    stream: r() < 0.6,
    completion_tokens: pick([0, -1, num(5000)]),
    latency_ms: num(120000),
    ttft_ms: num(60000),
    body_read_ms: pick([0, undefined, num(200000)]),
    request_bytes: num(50_000_000),
  };
}

// TestProp_OutputSpeedUsesServiceTime: tok/s never depends on the upload
// (body_read_ms): latency_ms is service time from the end of the body read
// (#24 226c64a; #22 8d95211 had subtracted the upload while latency_ms still
// included it). Streams with a first token and a generation span of at least
// 50 ms are timed from the first token; everything else over latency_ms;
// no output or no latency gives no speed.
test('TestProp_OutputSpeedUsesServiceTime', () => {
  const r = rng(SEED);
  for (let i = 0; i < CASES; i++) {
    const rec = genRecord(r);
    const got = outputSpeed(rec);
    const ctx = `seed ${SEED} case ${i}: ${JSON.stringify(rec)} -> ${JSON.stringify(got)}`;
    const out = Number(rec.completion_tokens || 0);
    const lat = Number(rec.latency_ms || 0);
    if (out <= 0 || lat <= 0) {
      assert.equal(got, null, ctx);
      continue;
    }
    const gen = lat - rec.ttft_ms;
    const want = rec.stream && rec.ttft_ms > 0 && gen >= 50
      ? { tps: (out * 1000) / gen, basis: 'gen' }
      : { tps: (out * 1000) / lat, basis: 'e2e' };
    assert.deepEqual(got, want, ctx);
    for (const upload of [0, 1, rec.latency_ms, 10 * rec.latency_ms + 7]) {
      assert.deepEqual(outputSpeed({ ...rec, body_read_ms: upload }), got, `${ctx} with body_read_ms=${upload}`);
    }
  }
});
