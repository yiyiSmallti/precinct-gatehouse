package tiered

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// renderJSON writes v as JSON with object keys in a drawn order and drawn
// whitespace, the way different clients serialize the same request.
func renderJSON(t *rapid.T, v any) string {
	ws := func() string { return rapid.SampledFrom([]string{"", "", " ", "\n  "}).Draw(t, "ws") }
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		keys = rapid.Permutation(keys).Draw(t, "keyOrder")
		parts := make([]string, len(keys))
		for i, k := range keys {
			kb, _ := json.Marshal(k)
			parts[i] = ws() + string(kb) + ":" + ws() + renderJSON(t, x[k])
		}
		return "{" + strings.Join(parts, ",") + ws() + "}"
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = ws() + renderJSON(t, e)
		}
		return "[" + strings.Join(parts, ",") + ws() + "]"
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}

// TestProp_WarmedPrefixMatchesClientKeyOrder: a prefix the router records
// when it warms a starter (tools and system messages) is found again by a
// client request carrying the same tools and system messages, whatever key
// order and whitespace either side serialized them with, and with the
// conversation that follows (#39 7bd8371: routing tools and message prefix
// hashes used the raw byte order, so warmed prefixes never matched).
func TestProp_WarmedPrefixMatchesClientKeyOrder(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		var tools []any
		for i, n := 0, rapid.IntRange(0, 3).Draw(t, "tools"); i < n; i++ {
			tools = append(tools, map[string]any{"type": "function", "function": map[string]any{
				"name": fmt.Sprintf("tool_%d", i), "description": rapid.StringMatching(`[a-z ]{0,30}`).Draw(t, "desc"),
				"parameters": map[string]any{"type": "object", "required": []any{"q"}, "properties": map[string]any{"q": map[string]any{"type": "string"}, "n": map[string]any{"type": "integer", "minimum": 1}}},
			}})
		}
		var sys []any
		for i, n := 0, rapid.IntRange(1, 3).Draw(t, "sys"); i < n; i++ {
			m := map[string]any{"role": "system", "content": rapid.StringMatching(`[A-Za-z 中文]{1,60}`).Draw(t, "sysText")}
			if rapid.Bool().Draw(t, "named") {
				m["name"] = "policy"
			}
			sys = append(sys, m)
		}
		var warmTools json.RawMessage
		if len(tools) > 0 {
			warmTools = json.RawMessage(renderJSON(t, tools))
		}
		warmSys := make([]json.RawMessage, len(sys))
		for i, m := range sys {
			warmSys[i] = json.RawMessage(renderJSON(t, m))
		}
		total := rapid.IntRange(1, 200000).Draw(t, "warmTokens")
		r := &Router{prefixes: map[string]*PrefixEntry{}}
		r.seedWarmedPrefix(warmTools, warmSys, total, "b1")

		body := map[string]any{"model": "m", "messages": append(append([]any(nil), sys...), map[string]any{"role": "user", "content": "hello"})}
		if len(tools) > 0 {
			body["tools"] = tools
		}
		a, ok := r.analyzeChatBody([]byte(renderJSON(t, body)))
		if !ok {
			t.Fatal("request not analyzed")
		}
		if a.CachedEst != total {
			t.Fatalf("client request found cached %d tokens, want the warmed %d (warm tools %s, warm system %s)", a.CachedEst, total, warmTools, warmSys)
		}
	})
}
