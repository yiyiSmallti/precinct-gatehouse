// Property tests for the access-key form; ids refer to docs/property-tests.md.
// Run: node --test internal/admin/ui/js/pages/keys.prop.test.mjs
// Self-contained (seeded generator, node:test): the repository has no JS
// package or runner, and keys.js imports browser modules, so the test
// evaluates the functions' own source text.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';

const src = readFileSync(new URL('./keys.js', import.meta.url), 'utf8');
function slice(startMarker) {
  const start = src.indexOf(startMarker);
  const end = src.indexOf('\n}\n', start) + 3;
  assert.ok(start >= 0 && end > start, `${startMarker} not found in keys.js`);
  return src.slice(start, end).replace(/^export /, '');
}
const { normalizeKeyScopes, modelAndGroupSuggestions } = new Function(
  `const effectiveRaw = () => ({});\n${slice('function globMatch')}\n${slice('export function normalizeKeyScopes')}\n${slice('export function modelAndGroupSuggestions')}\nreturn { normalizeKeyScopes, modelAndGroupSuggestions };`,
)();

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

const MODELS = ['p/m1', 'p/m2', 'q/big'];
const GROUPS = ['main', 'fast', 'cheap'];
const NAMES = ['friendly', 'smart', 'gpt-4o', 'gpt-4o-mini', 'claude*', 'gpt-*', 'auto', ...MODELS, ...GROUPS];

function genCase(r) {
  const pick = (xs) => xs[Math.floor(r() * xs.length)];
  const some = (xs, max) => Array.from({ length: Math.floor(r() * (max + 1)) }, () => pick(xs));
  const groupNames = Array.from(new Set(some(GROUPS, 3)));
  const routing_groups = Object.fromEntries(groupNames.map((g) => [g, { members: [pick(MODELS)] }]));
  const model_aliases = some(['friendly', 'smart', 'gpt-*', 'claude*', 'gpt-4o', '', 'auto'], 4).map((match) => ({
    match,
    use: pick([...MODELS, ...GROUPS, 'auto', '']),
  }));
  const raw = {
    providers: [{ name: 'p', models: ['m1', 'm2'] }, { name: 'q', models: ['big'] }],
    routing_groups,
    model_aliases,
    default_group: pick(['', ...groupNames]),
  };
  const pad = (s) => pick(['', ' ', '\t']) + s + pick(['', ' ']);
  const models = some([...NAMES, 'claude-3', 'gpt-4o-2024', ''], 5).map(pad);
  const groups = some([...GROUPS, '', ' main '], 2);
  return { models, groups, raw };
}

// What the gateway does with a requested name: the first alias whose match
// is the name or a glob over it (no "/" crossing) gives its target.
function aliasFor(raw, name) {
  for (const a of raw.model_aliases) {
    if (!a.match || !a.use) continue;
    if (a.match === name) return a;
    const re = new RegExp('^' + a.match.replace(/[.+^${}()|[\]\\]/g, '\\$&').replace(/\*/g, '[^/]*').replace(/\?/g, '[^/]') + '$');
    if (re.test(name)) return a;
  }
  return null;
}

// TestProp_KeyScopesStoreWhatAliasesResolveTo: a key limited to an alias name
// is stored with what that alias resolves to, since the gateway checks the
// scope after resolving aliases (25381fd); a name that resolves to a routing
// group, or "auto" with a default group, becomes a group scope; nothing
// blank or repeated is stored, and the groups chosen directly are kept.
test('TestProp_KeyScopesStoreWhatAliasesResolveTo', () => {
  const r = rng(SEED);
  for (let i = 0; i < CASES; i++) {
    const c = genCase(r);
    const got = normalizeKeyScopes(c.models, c.groups, c.raw);
    const ctx = `seed ${SEED} case ${i}: ${JSON.stringify(c)} -> ${JSON.stringify(got)}`;
    const isGroup = (n) => Object.prototype.hasOwnProperty.call(c.raw.routing_groups, n);
    assert.equal(new Set(got.models).size, got.models.length, `${ctx}: repeated model`);
    assert.equal(new Set(got.groups).size, got.groups.length, `${ctx}: repeated group`);
    for (const m of got.models) {
      assert.ok(m && m === m.trim(), `${ctx}: blank or untrimmed model ${JSON.stringify(m)}`);
      assert.ok(!isGroup(m), `${ctx}: routing group ${m} stored as a model`);
      assert.ok(!(m === 'auto' && c.raw.default_group), `${ctx}: auto stored as a model with a default group`);
    }
    for (const g of c.groups) {
      if (g.trim()) assert.ok(got.groups.includes(g.trim()), `${ctx}: chosen group ${g} dropped`);
    }
    for (const raw of c.models) {
      const name = raw.trim();
      if (!name) continue;
      const a = aliasFor(c.raw, name);
      const target = a ? a.use : name;
      if (a && a.use !== name) {
        assert.ok(!got.models.includes(name) || c.models.some((x) => x.trim() !== name && (aliasFor(c.raw, x.trim())?.use ?? x.trim()) === name),
          `${ctx}: alias name ${name} stored instead of ${a.use}`);
      }
      if (target === 'auto' && c.raw.default_group) {
        assert.ok(got.groups.includes(c.raw.default_group), `${ctx}: ${name} -> auto did not scope the default group`);
      } else if (isGroup(target)) {
        assert.ok(got.groups.includes(target), `${ctx}: ${name} -> group ${target} not scoped as a group`);
      } else {
        assert.ok(got.models.includes(target), `${ctx}: ${name} -> ${target} not scoped`);
      }
    }
  }
});

// TestProp_KeyModelSuggestionsAreProviderModels: the model suggestions offer
// only provider/model names and the groups only routing groups, never alias
// patterns, which a key scope cannot use as such (25381fd).
test('TestProp_KeyModelSuggestionsAreProviderModels', () => {
  const r = rng(SEED + 1);
  for (let i = 0; i < CASES; i++) {
    const c = genCase(r);
    const got = modelAndGroupSuggestions(c.raw);
    const ctx = `seed ${SEED + 1} case ${i}: ${JSON.stringify(c.raw)} -> ${JSON.stringify(got)}`;
    const want = c.raw.providers.flatMap((p) => p.models.map((m) => `${p.name}/${m}`));
    assert.deepEqual([...got.models].sort(), [...new Set(want)].sort(), ctx);
    assert.deepEqual([...got.groups].sort(), Object.keys(c.raw.routing_groups).sort(), ctx);
  }
});
