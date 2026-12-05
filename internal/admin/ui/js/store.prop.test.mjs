// Property tests for the console config store; ids refer to
// docs/property-tests.md.
// Run: node --test internal/admin/ui/js/store.prop.test.mjs
// Self-contained (seeded generator, node:test): the repository has no JS
// package or runner. store.js imports browser modules by absolute path, so
// the test loads its source with those imports replaced by small stubs.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';

const src = readFileSync(new URL('./store.js', import.meta.url), 'utf8')
  .replace(/^import \{[^}]*\} from '\/admin\/js\/api\.js';$/m, 'const api = {};')
  .replace(/^import \{[^}]*\} from '\/admin\/js\/ui\.js';$/m,
    "const clone = (v) => (v === undefined ? undefined : JSON.parse(JSON.stringify(v)));\nconst sectionLabel = (s) => s;\nconst toast = () => {};");
assert.ok(!/^import /m.test(src), 'store.js has imports the test does not stub');
const { store } = await import('data:text/javascript;base64,' + Buffer.from(src).toString('base64'));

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

// TestProp_GeneralDraftKeepsTheWholeOTLPBlock: the general-settings draft
// built from the server config keeps every OTLP field, headers included, so
// saving the section does not drop the collector's auth headers; the form's
// own fields (endpoint, interval) are always present (5189cf9).
test('TestProp_GeneralDraftKeepsTheWholeOTLPBlock', () => {
  const r = rng(SEED);
  const pick = (xs) => xs[Math.floor(r() * xs.length)];
  for (let i = 0; i < CASES; i++) {
    let otlp = null;
    if (r() < 0.8) {
      otlp = {};
      if (r() < 0.8) otlp.endpoint = pick(['http://collector:4318', '', 'https://otel.example:4318']);
      if (r() < 0.5) otlp.interval = pick(['', '30s', '1m']);
      if (r() < 0.7) {
        otlp.headers = {};
        for (let k = Math.floor(r() * 3); k > 0; k--) otlp.headers[pick(['Authorization', 'X-Scope', 'api-key'])] = pick(['Bearer x', 'tenant-1', '']);
      }
      if (r() < 0.2) otlp.extra_field = pick([1, 'kept']);
    }
    store.server = { raw: { max_body_mb: 32, meter: otlp ? { otlp } : undefined } };
    const draft = store.getServerSection('general');
    const ctx = `seed ${SEED} case ${i}: otlp ${JSON.stringify(otlp)} -> ${JSON.stringify(draft.meter)}`;
    if (!otlp) {
      assert.equal(draft.meter.otlp, null, ctx);
      continue;
    }
    const want = { ...otlp, endpoint: otlp.endpoint || '', interval: otlp.interval || '' };
    assert.deepEqual(draft.meter.otlp, want, ctx);
  }
});
