package config

import (
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// Property tests for configuration fixes; ids refer to docs/property-tests.md.

var (
	loopbackURLs = []string{"http://127.0.0.1:30000", "http://localhost:8000/v1", "https://[::1]:9/", "http://127.1.2.3"}
	externalURLs = []string{"https://api.example.com/v1", "http://10.0.0.5:30000", "http://127.0.0.1.evil.example", "http://localhost.evil.example:80", "https://gpu1:29999"}
)

// TestProp_DefaultTargetLocalOnlyWhenEveryDestinationIsLoopback: a provider
// whose target is inferred is "local" exactly when every host a request can
// reach is a loopback address: base_url (unless an active tiered router
// replaces it) and every tiered backend (98ca1f0: tiered backends were
// ignored, so remote backends behind a loopback base_url were "local" and
// received confidential traffic).
func TestProp_DefaultTargetLocalOnlyWhenEveryDestinationIsLoopback(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		p := &Provider{Name: "p"}
		baseLocal := rapid.Bool().Draw(t, "baseLocal")
		if baseLocal {
			p.BaseURL = rapid.SampledFrom(loopbackURLs).Draw(t, "base")
		} else {
			p.BaseURL = rapid.SampledFrom(externalURLs).Draw(t, "base")
		}
		reach := []string{p.BaseURL}
		if rapid.Bool().Draw(t, "tiered") {
			tc := &TieredConfig{Mode: rapid.SampledFrom([]string{"shadow", "active"}).Draw(t, "mode")}
			n := rapid.IntRange(0, 4).Draw(t, "nb")
			for i := 0; i < n; i++ {
				u := rapid.SampledFrom(append(append([]string{}, loopbackURLs...), externalURLs...)).Draw(t, fmt.Sprintf("b%d", i))
				tc.Backends = append(tc.Backends, TieredBackend{ID: fmt.Sprintf("b%d", i), URL: u, Tier: 1})
			}
			p.Tiered = tc
			if tc.Mode == "active" {
				reach = nil
			}
			for _, b := range tc.Backends {
				reach = append(reach, b.URL)
			}
			if n == 0 {
				reach = append(reach, "unknown://no-backend")
			}
		}
		allLocal := true
		for _, u := range reach {
			if !IsLoopbackURL(u) {
				allLocal = false
			}
		}
		got := DefaultProviderTarget(p)
		if (got == "local") != allLocal {
			t.Fatalf("target %q for base %q tiered %+v (reachable %v)", got, p.BaseURL, p.Tiered, reach)
		}
	})
}

// TestProp_TieredBackendsMaySharePerTierButNotIDs: any number of backends may
// share a tier; only empty or duplicate ids are rejected (226c64a / #23:
// duplicate tiers were refused, blocking multi-node tiers).
func TestProp_TieredBackendsMaySharePerTierButNotIDs(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(1, 6).Draw(t, "n")
		var bs []TieredBackend
		ids := map[string]int{}
		dupID := false
		for i := 0; i < n; i++ {
			id := rapid.SampledFrom([]string{"a", "b", "c", "d", "e", "f"}).Draw(t, fmt.Sprintf("id%d", i))
			if ids[id]++; ids[id] > 1 {
				dupID = true
			}
			bs = append(bs, TieredBackend{ID: id, URL: "http://127.0.0.1:3000" + fmt.Sprint(i), Tier: rapid.IntRange(1, 3).Draw(t, fmt.Sprintf("tier%d", i)), MaxSafeInput: 1000, PromoteAt: 500})
		}
		var problems []string
		add := func(f string, a ...any) { problems = append(problems, fmt.Sprintf(f, a...)) }
		validateTiered(add, &Provider{Name: "p", BaseURL: "http://127.0.0.1:29999", Tiered: &TieredConfig{Mode: "shadow", Backends: bs}})
		hasDup := false
		for _, p := range problems {
			if strings.Contains(p, "duplicate") && !strings.Contains(p, ".id:") {
				t.Fatalf("tier sharing rejected: %v (backends %+v)", problems, bs)
			}
			if strings.Contains(p, ".id: duplicate") {
				hasDup = true
			}
		}
		if hasDup != dupID || (!dupID && len(problems) > 0) {
			t.Fatalf("problems %v for backends %+v (duplicate ids: %v)", problems, bs, dupID)
		}
	})
}

// TestProp_MinConfidenceMustBeWithinUnitInterval: every min_confidence value
// outside [0, 1] is rejected, NaN and infinities included (fa5b199: a YAML
// .nan passed the range check and then dropped every scored finding).
func TestProp_MinConfidenceMustBeWithinUnitInterval(t *testing.T) {
	special := []float64{math.NaN(), math.Inf(1), math.Inf(-1), -0.0, 0, 1, math.Nextafter(1, 2), math.Nextafter(0, -1)}
	dir := t.TempDir()
	rapid.Check(t, func(t *rapid.T) {
		var v float64
		if rapid.Bool().Draw(t, "special") {
			v = rapid.SampledFrom(special).Draw(t, "v")
		} else {
			v = rapid.Float64Range(-2, 3).Draw(t, "v")
		}
		c := &Config{
			Plugins:   []Plugin{{Name: "ner", Kind: "detector", Path: "/bin/true"}},
			Redaction: Redaction{Sources: map[string]RedactionSource{"ner": {MinConfidence: map[string]float64{"person": v}}}},
		}
		c.path = filepath.Join(dir, "c.yaml")
		c.applyDefaults()
		bad := false
		for _, p := range c.Validate() {
			if strings.Contains(p, "min_confidence") {
				bad = true
			}
		}
		if want := !(v >= 0 && v <= 1); bad != want {
			t.Fatalf("min_confidence %v: rejected=%v, want %v", v, bad, want)
		}
	})
}

// TestProp_DetectorReferencesNeedDetectorPlugins: redaction.detectors and
// redaction.sources may only name plugins declared with kind detector, and a
// detector plugin may not take a built-in source name (8d0e94c, fa5b199).
func TestProp_DetectorReferencesNeedDetectorPlugins(t *testing.T) {
	kinds := []string{"detector", "auth_policy", "audit_sink", "provider", "hooks"}
	names := []string{"ner", "rules", "dictionary", "pii"}
	rapid.Check(t, func(t *rapid.T) {
		c := &Config{}
		declared := map[string]string{}
		for i, name := range names {
			if rapid.Bool().Draw(t, fmt.Sprintf("decl%d", i)) {
				k := rapid.SampledFrom(kinds).Draw(t, fmt.Sprintf("kind%d", i))
				c.Plugins = append(c.Plugins, Plugin{Name: name, Kind: k, Path: "/bin/true"})
				declared[name] = k
			}
		}
		ref := rapid.SampledFrom(names).Draw(t, "ref")
		if rapid.Bool().Draw(t, "viaSources") {
			c.Redaction.Sources = map[string]RedactionSource{ref: {}}
		} else {
			c.Redaction.Detectors = []string{ref}
		}
		c.path = "/tmp/c.yaml"
		c.applyDefaults()
		problems := strings.Join(c.Validate(), "\n")
		if wantRefErr := declared[ref] != "detector"; wantRefErr != strings.Contains(problems, "not declared under plugins with kind detector") {
			t.Fatalf("ref %q declared as %q: problems:\n%s", ref, declared[ref], problems)
		}
		reservedUsed := declared["rules"] == "detector" || declared["dictionary"] == "detector"
		if reservedUsed != strings.Contains(problems, "reserved for the built-in detector") {
			t.Fatalf("plugins %+v: problems:\n%s", c.Plugins, problems)
		}
	})
}

// TestProp_FallbackDNSExplicitListIsKept: an explicit updater.fallback_dns
// list, even an empty one (which disables fallback DNS), is kept through
// defaults and a YAML write-back; only an absent key means the built-in
// resolvers (a5ea1a1).
func TestProp_FallbackDNSExplicitListIsKept(t *testing.T) {
	dir := t.TempDir()
	rapid.Check(t, func(t *rapid.T) {
		set := rapid.Bool().Draw(t, "set")
		var entries []string
		y := "listen: 127.0.0.1:7788\n"
		if set {
			entries = rapid.SliceOfN(rapid.SampledFrom([]string{"1.1.1.1", " 8.8.8.8 ", "", "  ", "223.5.5.5"}), 0, 4).Draw(t, "entries")
			y += "updater:\n  fallback_dns: ["
			for i, e := range entries {
				if i > 0 {
					y += ", "
				}
				y += fmt.Sprintf("%q", e)
			}
			y += "]\n"
		}
		want := []string{"223.5.5.5", "119.29.29.29"}
		if set {
			want = []string{}
			for _, e := range entries {
				if s := strings.TrimSpace(e); s != "" {
					want = append(want, s)
				}
			}
		}
		c, err := Parse([]byte(y), filepath.Join(dir, "c.yaml"))
		if err != nil {
			t.Fatalf("Parse(%q): %v", y, err)
		}
		if got := c.Updater.EffectiveFallbackDNS(); !reflect.DeepEqual(got, want) {
			t.Fatalf("fallback_dns %q: got %q want %q", entries, got, want)
		}
		out, err := MarshalRaw(c.RawCopy())
		if err != nil {
			t.Fatal(err)
		}
		c2, err := Parse(out, filepath.Join(dir, "c.yaml"))
		if err != nil {
			t.Fatalf("re-Parse(%q): %v", out, err)
		}
		if got := c2.Updater.EffectiveFallbackDNS(); !reflect.DeepEqual(got, want) {
			t.Fatalf("after write-back %q: got %q want %q", out, got, want)
		}
	})
}
