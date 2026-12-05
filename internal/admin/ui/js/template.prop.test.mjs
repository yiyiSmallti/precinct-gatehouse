// Property tests for the key distribution template; ids refer to
// docs/property-tests.md.
// Run: node --test internal/admin/ui/js/template.prop.test.mjs
// Self-contained (seeded generator, node:test). template.js imports the
// browser ui module by absolute path, so the test loads its source with that
// import replaced by small stubs.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';

const src = readFileSync(new URL('./template.js', import.meta.url), 'utf8')
  .replace(/^import \{[^}]*\} from '\/admin\/js\/ui\.js';$/m,
    'const fmtDateTime = (v) => String(v);\nconst fmtNum = (v) => String(v);');
assert.ok(!/^import /m.test(src), 'template.js has imports the test does not stub');
const { renderDistributionTemplate } = await import('data:text/javascript;base64,' + Buffer.from(src).toString('base64'));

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

// a TOML line: blank, comment, [table], or key = "basic string"
const TOML_LINE = /^(?:\s*|#.*|\[[A-Za-z0-9_.-]+\]|[A-Za-z0-9_]+ = "(?:[^"\\\u0000-\u001f\u007f]|\\["\\btnfr]|\\u[0-9A-Fa-f]{4})*")$/;

// TestProp_DefaultTemplateCodexBlockIsValidTOML: whatever display name the
// branding settings hold (quotes, backslashes, newlines, any script), the
// Codex config.toml block of the default distribution template renders to
// lines that are each valid TOML, so the copied config loads (#29, 00cbeab:
// the display name went unescaped into a TOML string).
test('TestProp_DefaultTemplateCodexBlockIsValidTOML', () => {
  const r = rng(SEED);
  const pool = ['a', 'Z', '7', ' ', '网', '关', '"', '\\', '\n', '\t', "'", '#', '=', '[', ']', '{', '}', 'é', '😀'];
  for (let i = 0; i < CASES; i++) {
    const n = Math.floor(r() * 12);
    let name = '';
    for (let j = 0; j < n; j++) name += pool[Math.floor(r() * pool.length)];
    const host = ['llm.example', 'gw.example:8443', '127.0.0.1:7788'][Math.floor(r() * 3)];
    const out = renderDistributionTemplate({
      key: { id: 'k1', name: 'dev', key_prefix: 'sk-abc' },
      plainKey: 'sk-abc123',
      brandingState: { display_name: name, public_url: r() < 0.5 ? `https://${host}` : '' },
      rawConfig: { listen: '127.0.0.1:7788' },
    });
    const start = out.indexOf('# ~/.codex/config.toml');
    const end = out.indexOf('# 环境变量');
    assert.ok(start >= 0 && end > start, `case ${i}: no Codex block in ${JSON.stringify(out)}`);
    for (const line of out.slice(start, end).split('\n')) {
      assert.match(line, TOML_LINE, `case ${i} (seed ${SEED}), display name ${JSON.stringify(name)}: invalid TOML line ${JSON.stringify(line)}`);
    }
  }
});
