package route

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/oai"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/provider"
	"pgregory.net/rapid"
)

// Property tests for routing; ids refer to docs/property-tests.md.

func propRouter() *Router {
	yes := true
	cfg := &config.Config{
		DefaultGroup: "g",
		RoutingGroups: map[string]*config.RoutingGroup{
			"g": {Type: "usage", Members: []string{"p/a", "p/b"}, Rules: []config.Rule{
				{Name: "img", HasImage: &yes, Use: "p/vision"},
				{Name: "think", Reasoning: &yes, Use: "p/think"},
				{Name: "ide", Source: "ide", Use: "p/ide"},
			}},
		},
	}
	return New(cfg, nil)
}

type propTurn struct {
	meta      Meta
	req       oai.Object
	reasoning bool
	turn      []string // conversation up to the last user message
}

// genTurn draws a request to group g: a conversation of user questions,
// optionally followed by tool rounds (whose output may hold an image).
func genTurn(t *rapid.T, label string, now time.Time) propTurn {
	var ms []any
	var turn []string
	for i, n := 0, rapid.IntRange(1, 3).Draw(t, label+"users"); i < n; i++ {
		q := rapid.SampledFrom([]string{"hi", "fix the bug", "看图"}).Draw(t, label+"q")
		if rapid.IntRange(0, 9).Draw(t, label+"userImage") == 0 {
			ms = append(ms, map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": q},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://img.example/a.png"}},
			}})
			q += "+img"
		} else {
			ms = append(ms, map[string]any{"role": "user", "content": q})
		}
		turn = append(turn, q)
		if i < n-1 {
			ms = append(ms, map[string]any{"role": "assistant", "content": "ok"})
			turn = append(turn, "a:ok")
		}
	}
	for r, rounds := 0, rapid.IntRange(0, 2).Draw(t, label+"toolRounds"); r < rounds; r++ {
		id := fmt.Sprintf("call_%d", r)
		ms = append(ms,
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "shot", "arguments": "{}"}}}},
		)
		if rapid.IntRange(0, 3).Draw(t, label+"toolImage") == 0 {
			ms = append(ms, map[string]any{"role": "tool", "tool_call_id": id, "content": []any{
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://img.example/" + id}},
			}})
		} else {
			ms = append(ms, map[string]any{"role": "tool", "tool_call_id": id, "content": "done"})
		}
	}
	req := oai.Object{"model": rapid.SampledFrom([]string{"g", "auto"}).Draw(t, label+"model"), "messages": ms}
	reasoning := rapid.Bool().Draw(t, label+"reasoning")
	if reasoning {
		switch rapid.IntRange(0, 2).Draw(t, label+"reasoningField") {
		case 0:
			req["reasoning_effort"] = "high"
		case 1:
			req["reasoning"] = map[string]any{"effort": "high"}
		default:
			req["thinking"] = map[string]any{"type": "enabled"}
		}
	}
	return propTurn{
		meta: Meta{
			Session:   rapid.SampledFrom([]string{"", "s1", "s2"}).Draw(t, label+"session"),
			Source:    rapid.SampledFrom([]string{"", "ide", "cli"}).Draw(t, label+"source"),
			DataClass: rapid.SampledFrom([]string{"", "internal", "confidential"}).Draw(t, label+"dataClass"),
			Now:       now,
		},
		req: req, reasoning: reasoning, turn: turn,
	}
}

// TestProp_TurnCacheReusesOnlyTheSameTurn: a second request reuses the first
// one's routing decision exactly when it continues the same turn (same
// conversation up to the last user message, tool rounds aside) with the same
// session, source, data class, reasoning and image input, within TurnTTL,
// and a reused decision keeps its candidate order even when usage
// accounting has since reordered the usage group (0924490 source and
// candidates, dcf96e8 TTL, 9347339 reasoning and image, f7bf16e data class).
func TestProp_TurnCacheReusesOnlyTheSameTurn(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		r := propRouter()
		t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local)
		a := genTurn(t, "a", t0)
		var b propTurn
		if rapid.IntRange(0, 4).Draw(t, "unrelated") == 0 {
			b = genTurn(t, "b", t0)
		} else {
			// the same request with one thing changed (or nothing), so both
			// hits and near misses are common
			b = a
			b.req = oai.Object{}
			for k, v := range a.req {
				b.req[k] = v
			}
			ms := append([]any(nil), a.req["messages"].([]any)...)
			change := rapid.SampledFrom([]string{"none", "session", "source", "dataClass", "reasoning", "toolImage", "toolRound", "newUser"}).Draw(t, "change")
			switch change {
			case "session":
				b.meta.Session += "x"
			case "source":
				b.meta.Source = map[string]string{"": "cli", "cli": "", "ide": "cli"}[b.meta.Source]
			case "dataClass":
				b.meta.DataClass = map[string]string{"": "confidential", "internal": "confidential", "confidential": "internal"}[b.meta.DataClass]
			case "reasoning":
				b.reasoning = !b.reasoning
				delete(b.req, "reasoning_effort")
				delete(b.req, "reasoning")
				delete(b.req, "thinking")
				if b.reasoning {
					b.req["reasoning_effort"] = "low"
				}
			case "toolImage", "toolRound":
				var content any = "done"
				if change == "toolImage" {
					content = []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://img.example/late"}}}
				}
				ms = append(ms,
					map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": "late", "type": "function", "function": map[string]any{"name": "shot", "arguments": "{}"}}}},
					map[string]any{"role": "tool", "tool_call_id": "late", "content": content})
			case "newUser":
				ms = append(ms, map[string]any{"role": "assistant", "content": "ok"}, map[string]any{"role": "user", "content": "next"})
				b.turn = nil // a different turn
			}
			b.req["messages"] = ms
		}
		b.meta.Now = t0.Add(time.Duration(rapid.SampledFrom([]int{0, 1, 29*60 + 59, 30 * 60, 31 * 60}).Draw(t, "laterSeconds")) * time.Second)
		da, err := r.Decide(context.Background(), a.req, a.meta)
		if err != nil {
			t.Fatal(err)
		}
		want := slices.Clone(da.Candidates)
		// usage accounting between the calls reorders the usage group
		for _, m := range da.Candidates {
			if m == "p/a" || m == "p/b" {
				r.Account(m, 1000)
				break
			}
		}
		db, err := r.Decide(context.Background(), b.req, b.meta)
		if err != nil {
			t.Fatal(err)
		}
		ma, mb := a.meta, b.meta
		ma.Now, mb.Now = time.Time{}, time.Time{}
		same := ma == mb && a.reasoning == b.reasoning && oai.HasImage(a.req) == oai.HasImage(b.req) &&
			slices.Equal(a.turn, b.turn) && b.meta.Now.Sub(t0) < TurnTTL
		hit := strings.HasPrefix(db.Reason, "turn-cached")
		if hit != same {
			t.Fatalf("second request reused=%v, want %v\nfirst  %+v reasoning=%v image=%v turn=%q\nsecond %+v reasoning=%v image=%v turn=%q",
				hit, same, a.meta, a.reasoning, oai.HasImage(a.req), a.turn, b.meta, b.reasoning, oai.HasImage(b.req), b.turn)
		}
		if hit && !slices.Equal(db.Candidates, want) {
			t.Fatalf("reused candidates %v, want %v", db.Candidates, want)
		}
	})
}

// TestProp_UsageCreditsEachGroupOnce: tokens accounted to a model are
// credited once to the model and once to every group that lists it directly,
// however many groups nest that group (dcf96e8: nested usage groups were
// credited once per parent, or not at all).
func TestProp_UsageCreditsEachGroupOnce(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		models := []string{"p/a", "p/b", "p/c"}
		groups := map[string]*config.RoutingGroup{}
		names := []string{"g0", "g1", "g2", "g3"}
		for i, name := range names {
			var members []string
			for _, m := range models {
				if rapid.Bool().Draw(t, name+m) {
					members = append(members, m)
					if rapid.IntRange(0, 4).Draw(t, name+m+"dup") == 0 {
						members = append(members, m) // listed twice
					}
				}
			}
			for _, sub := range names[i+1:] { // nest only later groups: no cycles
				if rapid.IntRange(0, 2).Draw(t, name+sub) == 0 {
					members = append(members, sub)
				}
			}
			groups[name] = &config.RoutingGroup{Type: "usage", Members: members}
		}
		r := New(&config.Config{RoutingGroups: groups}, nil)
		want := map[string]float64{}
		for i, n := 0, rapid.IntRange(1, 6).Draw(t, "charges"); i < n; i++ {
			m := rapid.SampledFrom(models).Draw(t, "model")
			tok := rapid.IntRange(1, 1000).Draw(t, "tokens")
			r.Account(m, tok)
			want[m] += float64(tok)
			for _, name := range names {
				if slices.Contains(groups[name].Members, m) {
					want[name] += float64(tok)
				}
			}
		}
		for _, k := range append(append([]string(nil), models...), names...) {
			if r.used[k] != want[k] {
				t.Fatalf("used[%s] = %v, want %v (groups %v)", k, r.used[k], want[k], groups)
			}
		}
	})
}

// TestProp_DecisionsStayWithinGroupMembers: every candidate a request to a
// group can be routed to, through any rule, is listed by Members, which an
// org policy uses to allow a group (6fc14e8: rule targets outside the
// members were missing, so allowing a group broke its rule routing).
func TestProp_DecisionsStayWithinGroupMembers(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		r := propRouter()
		turn := genTurn(t, "a", time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local))
		d, err := r.Decide(context.Background(), turn.req, turn.meta)
		if err != nil {
			t.Fatal(err)
		}
		members := r.Members("g")
		for _, c := range d.Candidates {
			if !slices.Contains(members, c) {
				t.Fatalf("candidate %s (rule %q) not in Members(g) = %v", c, d.Rule, members)
			}
		}
	})
}

// TestProp_ClassifierSeesOnlyEligibleRulesAndNoConfidentialText: the intent
// classifier is offered exactly the intent rules whose other conditions hold,
// is never called for a confidential request when it is an external model,
// is metered (ClassifierModel) only when it was called, and its answer picks
// the matching rule unless an earlier rule already matched (0924490
// classifier data class, 9347339 classifier choices, 68e55e8 classifier
// metering).
func TestProp_ClassifierSeesOnlyEligibleRulesAndNoConfidentialText(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		yes, no := true, false
		target := rapid.SampledFrom([]string{"local", "external"}).Draw(t, "classifierTarget")
		var rules []config.Rule
		for i, n := 0, rapid.IntRange(1, 5).Draw(t, "rules"); i < n; i++ {
			rule := config.Rule{Name: fmt.Sprintf("r%d", i), Use: fmt.Sprintf("p/use%d", i)}
			switch rapid.IntRange(0, 3).Draw(t, "cond") {
			case 1:
				rule.Reasoning = []*bool{&yes, &no}[rapid.IntRange(0, 1).Draw(t, "reasoningWant")]
			case 2:
				rule.Source = rapid.SampledFrom([]string{"ide", "cli"}).Draw(t, "sourceWant")
			case 3:
				rule.HasImage = []*bool{&yes, &no}[rapid.IntRange(0, 1).Draw(t, "imageWant")]
			}
			if rapid.IntRange(0, 3).Draw(t, "hasIntent") != 0 {
				rule.Intent = fmt.Sprintf("intent-%d", i)
			}
			rules = append(rules, rule)
		}
		cfg := &config.Config{
			Providers:     []config.Provider{{Name: "cls", BaseURL: "http://classifier.invalid/v1", Target: target, Models: []string{"c"}}},
			RoutingGroups: map[string]*config.RoutingGroup{"g": {Type: "order", Members: []string{"p/a"}, Classifier: "cls/c", Rules: rules}},
		}
		reg, err := provider.NewRegistry(cfg, func(string) (string, error) { return "", nil })
		if err != nil {
			t.Fatal(err)
		}
		answer := rapid.IntRange(0, len(rules)+1).Draw(t, "answer")
		var prompts []string
		reg.SetPlugin("cls", func(_ context.Context, body []byte) (*http.Response, error) {
			o, _ := oai.Decode(body)
			prompts = append(prompts, oai.Text(oai.Messages(o)[0]))
			resp := fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":"%d"}}],"usage":{"prompt_tokens":5,"completion_tokens":1}}`, answer)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(resp))}, nil
		})
		r := New(cfg, reg)
		turn := genTurn(t, "a", time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local))
		turn.req["model"] = "g"
		d, err := r.Decide(context.Background(), turn.req, turn.meta)
		if err != nil {
			t.Fatal(err)
		}
		// reference: which rules' deterministic conditions hold
		image := oai.HasImage(turn.req)
		holds := func(rule config.Rule) bool {
			return (rule.Reasoning == nil || *rule.Reasoning == turn.reasoning) &&
				(rule.Source == "" || rule.Source == turn.meta.Source) &&
				(rule.HasImage == nil || *rule.HasImage == image)
		}
		var eligible []int
		for i, rule := range rules {
			if holds(rule) && rule.Intent != "" {
				eligible = append(eligible, i)
			}
		}
		// the classifier is asked when the first rule that holds has an intent
		asked := false
		for _, rule := range rules {
			if holds(rule) {
				asked = rule.Intent != ""
				break
			}
		}
		skipped := asked && turn.meta.DataClass == "confidential" && target != "local"
		called := asked && !skipped
		if called != (len(prompts) == 1) || len(prompts) > 1 {
			t.Fatalf("classifier called %d times, want called=%v (data class %q, target %s)", len(prompts), called, turn.meta.DataClass, target)
		}
		if (d.ClassifierModel != "") != called {
			t.Fatalf("ClassifierModel %q, classifier called=%v", d.ClassifierModel, called)
		}
		if skipped && !strings.HasPrefix(d.ClassifierError, "skipped") {
			t.Fatalf("confidential request with external classifier: ClassifierError %q", d.ClassifierError)
		}
		if called {
			for i, rule := range rules {
				offered := strings.Contains(prompts[0], rule.Intent+"\n")
				if rule.Intent != "" && offered != slices.Contains(eligible, i) {
					t.Fatalf("rule %d (%+v) offered=%v, eligible %v; prompt:\n%s", i, rule, offered, eligible, prompts[0])
				}
			}
		}
		classified := -1
		if called && answer >= 1 && answer <= len(eligible) {
			classified = eligible[answer-1]
		}
		wantRule := ""
		for i, rule := range rules {
			if holds(rule) && (rule.Intent == "" || i == classified) {
				wantRule = rule.Name
				break
			}
		}
		if d.Rule != wantRule {
			t.Fatalf("matched rule %q, want %q (eligible %v, answer %d, called %v)", d.Rule, wantRule, eligible, answer, called)
		}
	})
}
