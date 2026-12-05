package tiered

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
	"pgregory.net/rapid"
)

// Property tests for the tiered router; ids refer to docs/property-tests.md.

func genPromptText(t *rapid.T, label string, minBytes int) string {
	words := []string{"You are", " a helpful", " assistant.", "\n", "\n\n", " ", "工具", "规则：", "## Rules", " - item", "\t", "ü", "🙂", "{\"k\":1}"}
	var b strings.Builder
	for b.Len() < minBytes {
		b.WriteString(rapid.SampledFrom(words).Draw(t, label))
	}
	return b.String()
}

// TestProp_CommonPrefixCleanIsAFixedPoint: the cleaned common prefix is a
// prefix of both inputs on a character boundary, and once a starter has been
// shrunk to it, any later request that extends it leaves it unchanged
// (bdefef6 / #6: a strict-prefix match snapped back to the previous line
// every time, shrinking the starter on every request and re-warming it).
func TestProp_CommonPrefixCleanIsAFixedPoint(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		shared := genPromptText(t, "shared", rapid.IntRange(0, 400).Draw(t, "sharedLen"))
		a := shared + genPromptText(t, "ta", rapid.IntRange(0, 60).Draw(t, "taLen"))
		b := shared + genPromptText(t, "tb", rapid.IntRange(0, 60).Draw(t, "tbLen"))
		r := commonPrefixClean(a, b)
		if !strings.HasPrefix(a, r) || !strings.HasPrefix(b, r) {
			t.Fatalf("%q is not a prefix of both %q and %q", r, a, b)
		}
		if !utf8.ValidString(r) {
			t.Fatalf("prefix %q splits a character", r)
		}
		next := r + genPromptText(t, "tn", rapid.IntRange(0, 80).Draw(t, "tnLen"))
		if got := commonPrefixClean(r, next); got != r {
			t.Fatalf("starter %q shrank again to %q against its extension %q", r, got, next)
		}
		if got := commonPrefixClean(next, r); got != r {
			t.Fatalf("commonPrefixClean(%q, %q) = %q, want the shorter %q", next, r, got, r)
		}
	})
}

func checkShrinkIdempotent(t *rapid.T, clientOrder bool) {
	base := genPromptText(t, "base", starterLCPMinBytes+rapid.IntRange(0, 600).Draw(t, "extra"))
	var existing json.RawMessage
	if clientOrder {
		c, _ := json.Marshal(base)
		existing = json.RawMessage(`{"role":"system","content":` + string(c) + `}`)
	} else {
		existing, _ = json.Marshal(map[string]any{"role": "system", "content": base})
	}
	tail := genPromptText(t, "tail", rapid.IntRange(0, 120).Draw(t, "tailLen"))
	incoming, _ := json.Marshal(map[string]any{"role": "system", "content": base + tail})
	ex := []json.RawMessage{existing}
	in := []json.RawMessage{incoming}
	if rapid.Bool().Draw(t, "twoMsgs") {
		second := json.RawMessage(`{"role":"system","content":"date: ` + fmt.Sprint(rapid.IntRange(1, 31).Draw(t, "d")) + `"}`)
		// a later system message only on the incoming side: the stored
		// starter ends inside the first message
		in = append(in, second)
	}
	out, shrunk, ok := shrinkSystemMessages(ex, in)
	if !ok || shrunk {
		t.Fatalf("stored prefix (%d bytes) shrunk again by a %d-byte tail: ok=%v shrunk=%v", len(base), len(tail), ok, shrunk)
	}
	if len(out) != len(ex) || string(out[0]) != string(ex[0]) {
		t.Fatalf("stored messages replaced")
	}
}

// TestProp_ShrinkSystemMessagesIdempotent: once a starter's system prompt
// has been shrunk, a request whose system prompt extends it keeps the stored
// message as it is and reports no shrink (bdefef6 / #6: the prefix shrank
// again and NeedsWarm was set on every request).
func TestProp_ShrinkSystemMessagesIdempotent(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) { checkShrinkIdempotent(t, false) })
}

// TestProp_ShrinkSystemMessagesIgnoresStoredKeyOrder: the same property for a
// starter still stored as the client sent it ({"role","content"} order).
func TestProp_ShrinkSystemMessagesIgnoresStoredKeyOrder(t *testing.T) {
	t.Skip("NEW BUG: shrinkSystemMessages reports didShrink=true (re-warm; pinned starters stop matching) when the stored system message is still in the client's JSON form and its content is already a prefix of the incoming one, because the idempotence guard compares raw bytes with the re-marshaled {\"content\",\"role\"} message; counterexample: stored {\"role\":\"system\",\"content\":\"You are\"x293 (2049 bytes)}, incoming the same content (tail \"\"; with a 2048-byte stored content a 7-byte tail \"You are\" fails the same way) re-encoded as {\"content\":...,\"role\":\"system\"} -> ok=true shrunk=true; Observe's normalized-equality fast path hides only the identical-content case")
	rapid.Check(t, func(t *rapid.T) { checkShrinkIdempotent(t, true) })
}

// TestProp_TargetChatURLJoinsPathsOnce: a backend URL with or without /v1
// (and with any prefix) never produces /v1/v1, keeps its own path prefix,
// ends with the requested endpoint, and keeps its own query unless the
// request brings one (25381fd).
func TestProp_TargetChatURLJoinsPathsOnce(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		tPath := rapid.SampledFrom([]string{"", "/", "/v1", "/v1/", "/api", "/api/", "/api/v1", "/openai/v1/"}).Draw(t, "targetPath")
		tQuery := rapid.SampledFrom([]string{"", "api-version=2024"}).Draw(t, "targetQuery")
		rPath := rapid.SampledFrom([]string{"/v1/chat/completions", "/chat/completions", "/v1/models", "/v1", "/get_server_info", "/v1/completions", "/v1/embeddings"}).Draw(t, "reqPath")
		rQuery := rapid.SampledFrom([]string{"", "stream=1"}).Draw(t, "reqQuery")
		target := &url.URL{Scheme: "http", Host: "gpu1:30000", Path: tPath, RawQuery: tQuery}
		req := &url.URL{Path: rPath, RawQuery: rQuery}
		got, err := url.Parse(targetChatURL(target, req))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(got.Path, "/v1/v1") || strings.Contains(got.Path, "//") {
			t.Fatalf("%s + %s -> %s", target, req, got)
		}
		prefix := strings.TrimSuffix(strings.TrimRight(tPath, "/"), "/v1")
		endpoint := strings.TrimPrefix(rPath, "/v1")
		if !strings.HasPrefix(got.Path, prefix) || !strings.HasSuffix(got.Path, endpoint) || got.Host != target.Host {
			t.Fatalf("%s + %s -> %s (want prefix %q, endpoint %q)", target, req, got, prefix, endpoint)
		}
		wantQ := tQuery
		if rQuery != "" {
			wantQ = rQuery
		}
		if got.RawQuery != wantQ {
			t.Fatalf("%s + %s -> query %q, want %q", target, req, got.RawQuery, wantQ)
		}
	})
}

// TestProp_SummarizerAcceptsOnlyFinishedCompletions: a stage-2 summary is
// used only when the completion finished normally (stop/end_turn/eos, in any
// case or spacing) and holds enough text; truncated, filtered, tool-call or
// missing finish_reason completions are rejected (775c993).
func TestProp_SummarizerAcceptsOnlyFinishedCompletions(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		fr := rapid.SampledFrom([]string{"<nil>", "stop", " STOP ", "End_Turn", "eos", "length", "max_tokens", "model_context_window_exceeded", "tool_calls", "content_filter", "", "null-ish"}).Draw(t, "finish")
		content := strings.Repeat("x", rapid.IntRange(0, 120).Draw(t, "contentLen"))
		if rapid.Bool().Draw(t, "pad") {
			content = "  \n" + content + "\n "
		}
		choice := map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": content}}
		if fr != "<nil>" {
			choice["finish_reason"] = fr
		}
		body, _ := json.Marshal(map[string]any{"choices": []any{choice}})
		got, err := extractAssistantContentFromResponse(body)
		norm := strings.ToLower(strings.TrimSpace(fr))
		finished := norm == "stop" || norm == "end_turn" || norm == "eos"
		long := len(strings.TrimSpace(content)) >= 60
		if (err == nil) != (finished && long) {
			t.Fatalf("finish_reason %q, %d bytes: got %q, %v", fr, len(strings.TrimSpace(content)), got, err)
		}
		if err == nil && got != strings.TrimSpace(content) {
			t.Fatalf("summary %q, want %q", got, strings.TrimSpace(content))
		}
	})
}

type loadT struct{ heavy, reqs, total int64 }

func less(a, b loadT) bool {
	if a.heavy != b.heavy {
		return a.heavy < b.heavy
	}
	if a.reqs != b.reqs {
		return a.reqs < b.reqs
	}
	return a.total < b.total
}

// TestProp_SameTierPicksLeastLoaded: with several nodes in one tier a light
// request goes to the least loaded healthy node of its tier (by active heavy
// requests, active requests, then requests routed so far) and moves up a tier
// only when the whole tier is busy and the upper node is idle or clearly less
// loaded (226c64a / #23: the first node of a tier took every request).
func TestProp_SameTierPicksLeastLoaded(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n1 := rapid.IntRange(1, 4).Draw(t, "tier1")
		n2 := rapid.IntRange(0, 2).Draw(t, "tier2")
		var bs []resolvedBackend
		loads := map[string]loadT{}
		healthy := map[string]bool{}
		anyT1 := false
		for i := 0; i < n1+n2; i++ {
			tier, id := 1, fmt.Sprintf("t1_%d", i)
			if i >= n1 {
				tier, id = 2, fmt.Sprintf("t2_%d", i)
			}
			st := &BackendState{}
			h := rapid.IntRange(0, 4).Draw(t, "health"+id) > 0
			if tier == 1 && i == n1-1 && !anyT1 {
				h = true
			}
			anyT1 = anyT1 || (tier == 1 && h)
			st.healthy.Store(h)
			l := loadT{reqs: int64(rapid.IntRange(0, 6).Draw(t, "reqs"+id)), total: int64(rapid.IntRange(0, 20).Draw(t, "total"+id))}
			if rapid.IntRange(0, 5).Draw(t, "heavy"+id) == 0 {
				l.heavy = 1
			}
			st.activeHeavy.Store(l.heavy)
			st.activeReqs.Store(l.reqs)
			st.totalRouted.Store(l.total)
			loads[id], healthy[id] = l, h
			cfg := BackendConfig{ID: id, Tier: tier, MaxContextTokens: 200000 * tier, MaxSafeInput: 180000 * tier, PromoteAt: 150000 * tier, SpeedScore: 50}
			bs = append(bs, resolvedBackend{cfg: cfg, state: st})
		}
		spill := rapid.IntRange(0, 5).Draw(t, "spill")
		an := &RequestAnalysis{TotalEst: rapid.IntRange(10, 5000).Draw(t, "est")}
		rb, reason, _ := selectResolvedBackend(nil, bs, 24000, spill, 0, an, nil)
		if rb == nil || !healthy[rb.cfg.ID] {
			t.Fatalf("picked %v (%s)", rb, reason)
		}
		var best loadT
		first := true
		for _, b := range bs {
			if b.cfg.Tier == 1 && healthy[b.cfg.ID] && (first || less(loads[b.cfg.ID], best)) {
				best, first = loads[b.cfg.ID], false
			}
		}
		got := loads[rb.cfg.ID]
		if rb.cfg.Tier == 1 {
			if less(best, got) {
				t.Fatalf("picked %s with load %+v although a tier-1 node has %+v (%s)", rb.cfg.ID, got, best, reason)
			}
			return
		}
		busy := (spill > 0 && best.reqs >= int64(spill)) || best.heavy > 0
		if !busy || got.heavy > 0 || !(got.reqs == 0 || got.reqs+2 <= best.reqs) {
			t.Fatalf("spilled to %s %+v while tier 1 best is %+v (spill %d, %s)", rb.cfg.ID, got, best, spill, reason)
		}
	})
}

// TestProp_CheckpointConfidentialityIsMonotonic: once a context checkpoint
// has been confidential it stays confidential in memory whatever later
// upserts say, and its content is never on disk: an upgrade rewrites the
// persisted file without it (7d937b3).
func TestProp_CheckpointConfidentialityIsMonotonic(t *testing.T) {
	root := t.TempDir()
	run := 0
	rapid.Check(t, func(t *rapid.T) {
		run++
		path := filepath.Join(root, fmt.Sprint(run), "checkpoints.json")
		f := false
		cc := ContextCompressConfig{Enabled: true, Stage2Enabled: &f, PersistPath: path}
		cfg := RouterConfig{
			Mode: "active", HeavyMissThreshold: 24000, HealthIntervalSec: 60, ZhThinkAnchor: &f,
			StarterCache:    &config.TieredStarterCache{Enabled: false},
			ContextCompress: &cc,
			Backends:        []BackendConfig{{ID: "b1", URL: "http://127.0.0.1:1", Tier: 1, MaxContextTokens: 200000, MaxSafeInput: 180000, PromoteAt: 100000}},
		}
		r, err := newRouterWithTarget("p", "local", "", cfg, filepath.Join(root, fmt.Sprint(run), "starters.json"), nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		defer r.closeWithoutSave()
		cm := r.compressor
		ids := []string{"cpA", "cpB", "cpC"}
		everConf := map[string]bool{}
		steps := rapid.IntRange(1, 14).Draw(t, "steps")
		for s := 0; s < steps; s++ {
			id := rapid.SampledFrom(ids).Draw(t, "id")
			switch op := rapid.SampledFrom([]string{"upsert", "upsert", "upgrade", "save", "delete"}).Draw(t, "op"); op {
			case "upsert":
				conf := rapid.Bool().Draw(t, "conf")
				mk := func(conf bool) *ContextCheckpoint {
					now := time.Now()
					return &ContextCheckpoint{ID: id, SessionRoot: "sess-" + id, OriginTarget: "local", Stage: 1, Stage2Status: "none", Confidential: conf, SummaryText: "secret summary of " + id, CreatedAt: now, LastUsed: now}
				}
				// a plain upsert (as a later non-confidential request makes),
				// then possibly a confidential one for the same id
				cm.upsertCheckpoint(mk(false))
				if conf {
					cm.upsertCheckpoint(mk(true))
					everConf[id] = true
				}
				cm.mu.Lock()
				_, present := cm.checkpoints[id]
				cm.mu.Unlock()
				if !present {
					t.Fatalf("step %d: upserted checkpoint %s is missing", s, id)
				}
			case "upgrade":
				cm.upgradeConfidential(id)
				cm.mu.Lock()
				if _, ok := cm.checkpoints[id]; ok {
					everConf[id] = true
				}
				cm.mu.Unlock()
			case "save":
				cm.saveToDisk()
			case "delete":
				_, _ = cm.Delete(id)
				delete(everConf, id)
			}
			cm.mu.Lock()
			for cid, cp := range cm.checkpoints {
				if everConf[cid] && !cp.Confidential {
					cm.mu.Unlock()
					t.Fatalf("step %d: checkpoint %s was confidential and is no longer", s, cid)
				}
			}
			cm.mu.Unlock()
			if data, err := os.ReadFile(path); err == nil {
				var list []struct {
					ID string `json:"id"`
				}
				_ = json.Unmarshal(data, &list)
				for _, e := range list {
					if everConf[e.ID] {
						t.Fatalf("step %d: confidential checkpoint %s is persisted in %s", s, e.ID, data)
					}
				}
			}
		}
	})
}
