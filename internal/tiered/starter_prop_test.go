package tiered

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// Property tests for the starter cache (D07 in docs/property-tests.md).

// starterClients are agents with distinct system prompts (no common prefix,
// so no LCP merging) and overlapping tool sets.
var starterClients = []struct {
	sys   string
	tools []string
}{
	{"Alpha agent. " + strings.Repeat("Follow the alpha rules. ", 40), []string{"Bash", "Read", "Write"}},
	{"Beta agent. " + strings.Repeat("Follow the beta rules. ", 40), []string{"Read", "Grep"}},
	{"Gamma agent. " + strings.Repeat("Follow the gamma rules. ", 40), []string{"Bash", "Read", "Write"}},
}

// TestProp_StarterEntriesFollowTheToolCanonicalization drives a starter
// cache through client requests that list their tools in any order, live
// toggles of canonicalize_tools, and requests whose template was extracted
// under the other setting (a reload landing between extraction and Observe).
// After every step:
//   - each entry is stored under its own hash;
//   - every observed request is accounted to an entry of its own
//     compatibility group, never folded into an entry whose tools differ
//     from what canonicalization makes of the request's (#39 7bd8371:
//     direct-hit compat validation);
//   - while canonicalize_tools is on (and no template from the other setting
//     arrived since it was turned on), every retained entry holds its tools in
//     canonical order (normalize retained tools arrays) and is stored under
//     the family hash a live request with those tools and system messages
//     computes (rekey starter entries after tools normalization).
func TestProp_StarterEntriesFollowTheToolCanonicalization(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		canon := rapid.Bool().Draw(t, "canonInitially")
		sc := &StarterCache{
			cfg:         StarterCacheConfig{Enabled: true, CanonicalizeTools: canon, MinTokens: 1, MaxTokens: 1 << 30, MinHits: 1, MaxEntries: 1000, EntryTTLHours: 1000},
			router:      &Router{name: "p", target: "local", log: slog.New(slog.NewTextHandler(io.Discard, nil))},
			entries:     map[string]*StarterEntry{},
			warmTrigger: make(chan struct{}, 1),
		}
		clean := canon // no template from the other setting since canonicalization was turned on
		steps := rapid.IntRange(1, 12).Draw(t, "steps")
		for i := 0; i < steps; i++ {
			op := rapid.SampledFrom([]string{"observe", "observe", "observe", "toggle", "observeRace"}).Draw(t, "op")
			if op == "toggle" {
				next := sc.getCfg()
				next.CanonicalizeTools = !next.CanonicalizeTools
				sc.applyConfig(next)
				canon = next.CanonicalizeTools
				clean = canon
				checkStarters(t, sc, i, op, canon && clean)
				continue
			}
			c := starterClients[rapid.IntRange(0, len(starterClients)-1).Draw(t, "client")]
			names := rapid.Permutation(c.tools).Draw(t, "toolOrder")
			var tools []map[string]any
			for _, n := range names {
				tools = append(tools, map[string]any{"type": "function", "function": map[string]any{"name": n, "description": "tool " + n}})
			}
			body, _ := json.Marshal(map[string]any{
				"model":    "m",
				"messages": []map[string]any{{"role": "system", "content": c.sys}, {"role": "user", "content": "hi"}},
				"tools":    tools,
			})
			extractCanon := canon
			if op == "observeRace" {
				extractCanon = !canon
				if canon {
					clean = false
				}
			}
			if extractCanon {
				// the hub sorts the request's tools before extracting the template
				body, _, _ = canonicalizeTools(body)
			}
			tmpl := extractStarterTemplateWithOptions(body, "client/1", 1, 1<<30, extractCanon)
			if tmpl == nil {
				t.Fatalf("step %d: no template", i)
			}
			sc.Observe(tmpl)
			want := starterCompatKey("local", tmpl.Model, tmpl.ExtraOpts, tmpl.Tools, canon)
			sc.mu.RLock()
			found := false
			for _, e := range sc.entries {
				if sc.entryCompatKey(e) == want && systemMsgsNormalizedEqual(e.SystemMsgs, tmpl.SystemMsgs) {
					found = true
				}
			}
			sc.mu.RUnlock()
			if !found {
				t.Fatalf("step %d %s (canon=%v, template canon=%v, tools %v): request accounted to no entry of its compatibility group", i, op, canon, extractCanon, names)
			}
			checkStarters(t, sc, i, op, canon && clean)
		}
	})
}

func checkStarters(t *rapid.T, sc *StarterCache, step int, op string, canonical bool) {
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	keys := make([]string, 0, len(sc.entries))
	for k := range sc.entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		e := sc.entries[k]
		if e.Hash != k {
			t.Fatalf("step %d %s: entry stored under %s carries hash %s", step, op, k, e.Hash)
		}
		if !canonical {
			continue
		}
		if sorted, changed := sortToolsArray(e.Tools); changed {
			t.Fatalf("step %d %s: canonicalize_tools on but entry %s keeps tools %s (canonical %s)", step, op, k, e.Tools, sorted)
		}
		fam := computeStarterFamilyHash(e.Model, e.ExtraOpts, e.Tools, e.SystemMsgs, true)
		if k != fam && !strings.HasPrefix(k, fam+"-") {
			t.Fatalf("step %d %s: entry with tools %s stored under %s, a live request computes family %s", step, op, compactTools(e.Tools), k, fam)
		}
	}
}

func compactTools(raw json.RawMessage) string {
	var b bytes.Buffer
	if json.Compact(&b, raw) != nil {
		return string(raw)
	}
	return fmt.Sprintf("%.120s", b.String())
}
