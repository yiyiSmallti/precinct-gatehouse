package tiered

// 隐式不变量审查（区域 gatehouse-tiered-admin）——会通过的不变量测试。
// 清单见 invariants/gatehouse-tiered-admin.md；反例测试在 *_invariant_cex_test.go
// （需要 -tags invariants_cex）。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/quick"
	"time"
	"unicode/utf8"
)

// ---------- 公共辅助（cex 测试也复用） ----------

func invRouter(t testing.TB, backendURL string, mut func(*RouterConfig)) *Router {
	t.Helper()
	if backendURL == "" {
		backendURL = "http://127.0.0.1:1"
	}
	persist := filepath.Join(t.TempDir(), "starters.json")
	cfg := RouterConfig{
		Mode:               "active",
		HeavyMissThreshold: 24000,
		Backends: []BackendConfig{
			{ID: "b1", URL: backendURL, Tier: 1, MaxContextTokens: 204800, MaxSafeInput: 185000, PromoteAt: 150000, SpeedScore: 55},
		},
		StarterCache: &StarterCacheConfig{
			Enabled:           true,
			CanonicalizeTools: true,
			MinTokens:         32,
			MaxTokens:         1000000,
			MinHits:           2,
			MaxEntries:        16,
			KeepAliveSec:      240,
			PersistPath:       persist,
		},
	}
	if mut != nil {
		mut(&cfg)
	}
	r, err := newRouter("inv", cfg, persist, nil, nil)
	if err != nil {
		t.Fatalf("newRouter: %v", err)
	}
	return r
}

// invTemplate 走真实的请求路径：canonicalizeTools -> extractStarterTemplateWithOptions。
func invTemplate(t testing.TB, sys string, toolNames []string, origin string, canon bool) *StarterTemplate {
	t.Helper()
	body := map[string]any{
		"model": "m1",
		"messages": []map[string]any{
			{"role": "system", "content": sys},
			{"role": "user", "content": "hi"},
		},
	}
	if len(toolNames) > 0 {
		var tools []map[string]any
		for _, n := range toolNames {
			tools = append(tools, map[string]any{"type": "function", "function": map[string]any{"name": n, "description": "d-" + n}})
		}
		body["tools"] = tools
	}
	raw, _ := json.Marshal(body)
	if canon {
		raw, _, _ = canonicalizeTools(raw)
	}
	tm := extractStarterTemplateWithOptions(raw, "inv-agent/1.0", 32, 1000000, canon)
	if tm == nil {
		t.Fatalf("nil template")
	}
	tm.OriginTarget = origin
	return tm
}

// 共享开头 >2048 字节、末尾不同的两段 system prompt（可 LCP 收缩）。
func invShrinkablePair() (string, string) {
	static := strings.Repeat("You are an expert coding agent with strict safety and verification rules.\n", 80)
	return static + "\nWorking directory: /workspace/alpha\nGit branch: main",
		static + "\nWorking directory: /workspace/beta\nGit branch: dev"
}

// 共享开头 1000 字节（>512 字节的 family head）、在 2048 字节之前分叉的两段 prompt（不可收缩）。
func invSameHeadUnshrinkablePair() (string, string) {
	head := strings.Repeat("H", 1000)
	return head + strings.Repeat("A ", 1500), head + strings.Repeat("B ", 1500)
}

func checkEntriesKeyed(t testing.TB, sc *StarterCache) {
	t.Helper()
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	for k, e := range sc.entries {
		if e == nil || e.Hash != k {
			t.Fatalf("INV-T-03 violated: entries[%q].Hash=%q", k, func() string {
				if e == nil {
					return "<nil>"
				}
				return e.Hash
			}())
		}
	}
}

// ---------- INV-T-01：commonPrefixClean 返回值是两者公共前缀且是合法 UTF-8 ----------

func checkCommonPrefixClean(t testing.TB, a, b string) {
	p := commonPrefixClean(a, b)
	if !strings.HasPrefix(a, p) || !strings.HasPrefix(b, p) {
		t.Fatalf("commonPrefixClean(%q,%q)=%q is not a common prefix", a, b, p)
	}
	if utf8.ValidString(a) && utf8.ValidString(b) && !utf8.ValidString(p) {
		t.Fatalf("commonPrefixClean produced invalid UTF-8 %q from valid inputs", p)
	}
}

func TestInvariant_CommonPrefixClean(t *testing.T) {
	alpha := []string{"a", "b", " ", "\n", "\t", "中", "文", "é", " "}
	rng := rand.New(rand.NewSource(1))
	gen := func(n int) string {
		var sb strings.Builder
		for i := 0; i < n; i++ {
			sb.WriteString(alpha[rng.Intn(len(alpha))])
		}
		return sb.String()
	}
	for i := 0; i < 20000; i++ {
		base := gen(rng.Intn(400))
		a := base + gen(rng.Intn(50))
		b := base + gen(rng.Intn(50))
		checkCommonPrefixClean(t, a, b)
	}
	if err := quick.Check(func(a, b string) bool {
		p := commonPrefixClean(a, b)
		return strings.HasPrefix(a, p) && strings.HasPrefix(b, p)
	}, &quick.Config{MaxCount: 20000}); err != nil {
		t.Fatal(err)
	}
}

func FuzzCommonPrefixClean(f *testing.F) {
	f.Add("abc def\nxyz", "abc def\nxyw")
	f.Add("中文前缀甲", "中文前缀乙")
	f.Fuzz(func(t *testing.T, a, b string) { checkCommonPrefixClean(t, a, b) })
}

// ---------- INV-T-02：canonicalizeTools 幂等、只重排 tools、不改变其他语义 ----------

func decodeAny(t testing.TB, b []byte) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("decode %s: %v", b, err)
	}
	return v
}

func canonStrings(arr []any) []string {
	out := make([]string, len(arr))
	for i, x := range arr {
		b, _ := json.Marshal(x)
		out[i] = string(b)
	}
	sort.Strings(out)
	return out
}

func TestInvariant_CanonicalizeToolsIdempotentAndSemantic(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	names := []string{"Bash", "Read", "Write", "Edit", "a<b>&c", "中文", "", "Read"}
	for iter := 0; iter < 5000; iter++ {
		n := rng.Intn(6)
		var tools []map[string]any
		for i := 0; i < n; i++ {
			tool := map[string]any{"type": "function", "function": map[string]any{"name": names[rng.Intn(len(names))], "parameters": map[string]any{"z": i, "a": rng.Float64()}}}
			if rng.Intn(4) == 0 {
				tool = map[string]any{"type": "custom", "name": names[rng.Intn(len(names))], "namespace": map[string]any{"name": "ns" + fmt.Sprint(rng.Intn(3))}}
			}
			tools = append(tools, tool)
		}
		body := map[string]any{"model": "m", "messages": []any{map[string]any{"role": "user", "content": "x"}}, "tools": tools, "temperature": 0.5}
		raw, _ := json.Marshal(body)
		out, changed, cnt := canonicalizeTools(raw)
		if cnt != n {
			t.Fatalf("count=%d want %d", cnt, n)
		}
		out2, changed2, _ := canonicalizeTools(out)
		if changed2 || !bytes.Equal(out, out2) {
			t.Fatalf("not idempotent: %s -> %s", out, out2)
		}
		a := decodeAny(t, raw).(map[string]any)
		b := decodeAny(t, out).(map[string]any)
		at, bt := a["tools"], b["tools"]
		delete(a, "tools")
		delete(b, "tools")
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("non-tools fields changed: %v vs %v", a, b)
		}
		if n > 0 {
			if !reflect.DeepEqual(canonStrings(at.([]any)), canonStrings(bt.([]any))) {
				t.Fatalf("tools multiset changed")
			}
			keys := make([]string, 0)
			var arr []json.RawMessage
			var top map[string]json.RawMessage
			_ = json.Unmarshal(out, &top)
			_ = json.Unmarshal(top["tools"], &arr)
			for _, x := range arr {
				keys = append(keys, extractToolSortKey(x))
			}
			if !sort.StringsAreSorted(keys) {
				t.Fatalf("tools not sorted after canonicalize: %v", keys)
			}
		}
		if !changed && !bytes.Equal(out, raw) {
			t.Fatalf("changed=false but bytes differ")
		}
	}
}

// ---------- INV-T-04：warm 后 seed 的 prefix hash 与真实请求 analyzeChatBody 的 hash 一致 ----------

func reorderJSONObject(t testing.TB, raw []byte, rng *rand.Rand) []byte {
	// 输出键顺序随机、带空白的等价 JSON。
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		t.Fatal(err)
	}
	var write func(*bytes.Buffer, any)
	write = func(buf *bytes.Buffer, v any) {
		switch x := v.(type) {
		case map[string]any:
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			rng.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })
			buf.WriteString("{ ")
			for i, k := range keys {
				if i > 0 {
					buf.WriteString(" ,\n")
				}
				kb, _ := json.Marshal(k)
				buf.Write(kb)
				buf.WriteString(" : ")
				write(buf, x[k])
			}
			buf.WriteString(" }")
		case []any:
			buf.WriteString("[ ")
			for i, e := range x {
				if i > 0 {
					buf.WriteString(", ")
				}
				write(buf, e)
			}
			buf.WriteString(" ]")
		default:
			b, _ := json.Marshal(x)
			buf.Write(b)
		}
	}
	var buf bytes.Buffer
	write(&buf, v)
	return buf.Bytes()
}

func TestInvariant_SeedPrefixMatchesAnalyze(t *testing.T) {
	r := invRouter(t, "", nil)
	rng := rand.New(rand.NewSource(3))
	for iter := 0; iter < 300; iter++ {
		r.mu.Lock()
		r.prefixes = map[string]*PrefixEntry{}
		r.mu.Unlock()
		nsys := 1 + rng.Intn(3)
		var sys []json.RawMessage
		var msgs []json.RawMessage
		for i := 0; i < nsys; i++ {
			m, _ := json.Marshal(map[string]any{"role": "system", "content": fmt.Sprintf("sys<%d> & %s", i, strings.Repeat("规则", rng.Intn(20))), "name": "n"})
			sys = append(sys, m)
			msgs = append(msgs, reorderJSONObject(t, m, rng))
		}
		tools, _ := json.Marshal([]any{map[string]any{"type": "function", "function": map[string]any{"name": "Bash", "x": 1}}})
		user, _ := json.Marshal(map[string]any{"role": "user", "content": "q"})
		msgs = append(msgs, user)
		body, _ := json.Marshal(map[string]any{"messages": msgs, "tools": json.RawMessage(reorderJSONObject(t, tools, rng))})
		r.seedWarmedPrefix(tools, sys, 1234, "b1")
		an, ok := r.analyzeChatBody(body)
		if !ok {
			t.Fatal("analyze failed")
		}
		if an.CachedEst != 1234 {
			t.Fatalf("iter %d: seeded prefix not recognised (CachedEst=%d)", iter, an.CachedEst)
		}
	}
}

// ---------- INV-T-05/06：分层选择的安全性与确定性；有序配置下的层级单调性 ----------

type selInput struct {
	backends []resolvedBackend
	exclude  map[string]bool
	an       *RequestAnalysis
}

func genSelInput(rng *rand.Rand, ordered bool) selInput {
	n := 1 + rng.Intn(5)
	var bs []resolvedBackend
	promote := 0
	safe := 0
	for i := 0; i < n; i++ {
		tier := 1 + rng.Intn(3)
		if ordered {
			tier = 1 + i
			promote += 1 + rng.Intn(50000)
			safe += 1 + rng.Intn(80000)
		} else {
			promote = 1 + rng.Intn(200000)
			safe = 1 + rng.Intn(200000)
		}
		st := &BackendState{}
		st.healthy.Store(rng.Intn(5) != 0)
		bs = append(bs, resolvedBackend{cfg: BackendConfig{ID: fmt.Sprintf("b%d", i), Tier: tier, PromoteAt: promote, MaxSafeInput: safe, SpeedScore: rng.Intn(3)}, state: st})
	}
	sort.SliceStable(bs, func(i, j int) bool { return bs[i].cfg.Tier < bs[j].cfg.Tier })
	ex := map[string]bool{}
	for _, b := range bs {
		if rng.Intn(6) == 0 {
			ex[b.cfg.ID] = true
		}
	}
	tot := rng.Intn(300000)
	return selInput{backends: bs, exclude: ex, an: &RequestAnalysis{TotalEst: tot, MissEst: rng.Intn(tot + 1)}}
}

func TestInvariant_SelectBackendSafetyAndDeterminism(t *testing.T) {
	rng := rand.New(rand.NewSource(4))
	for iter := 0; iter < 50000; iter++ {
		in := genSelInput(rng, false)
		rb, reason, _ := selectResolvedBackend(nil, in.backends, 24000, 4, 0, in.an, in.exclude)
		rb2, reason2, _ := selectResolvedBackend(nil, in.backends, 24000, 4, 0, in.an, in.exclude)
		if (rb == nil) != (rb2 == nil) || (rb != nil && rb.cfg.ID != rb2.cfg.ID) || reason != reason2 {
			t.Fatalf("non-deterministic selection")
		}
		anyNonExcluded, anyHealthy, anyEligible := false, false, false
		for _, b := range in.backends {
			if in.exclude[b.cfg.ID] {
				continue
			}
			anyNonExcluded = true
			if b.state.healthy.Load() {
				anyHealthy = true
				if in.an.TotalEst <= b.cfg.MaxSafeInput {
					anyEligible = true
				}
			}
		}
		if !anyNonExcluded {
			if rb != nil {
				t.Fatalf("returned %s though everything excluded", rb.cfg.ID)
			}
			continue
		}
		if rb == nil || in.exclude[rb.cfg.ID] {
			t.Fatalf("returned nil/excluded backend (%v) while a non-excluded one exists; reason=%s", rb, reason)
		}
		if anyHealthy && !rb.state.healthy.Load() {
			t.Fatalf("returned unhealthy %s though a healthy one exists", rb.cfg.ID)
		}
		if anyEligible && in.an.TotalEst > rb.cfg.MaxSafeInput {
			t.Fatalf("returned %s with MaxSafeInput %d < TotalEst %d though an eligible backend exists (reason=%s)", rb.cfg.ID, rb.cfg.MaxSafeInput, in.an.TotalEst, reason)
		}
	}
}

func TestInvariant_SelectBackendTierMonotoneWhenConfigOrdered(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	for iter := 0; iter < 30000; iter++ {
		in := genSelInput(rng, true)
		for _, b := range in.backends {
			b.state.healthy.Store(true)
		}
		a := rng.Intn(400000)
		c := a + rng.Intn(400000)
		ra, _, _ := selectResolvedBackend(nil, in.backends, 1<<30, 4, 0, &RequestAnalysis{TotalEst: a}, nil)
		rc, _, _ := selectResolvedBackend(nil, in.backends, 1<<30, 4, 0, &RequestAnalysis{TotalEst: c}, nil)
		if ra.cfg.Tier > rc.cfg.Tier {
			t.Fatalf("tier not monotone: est %d -> tier %d, est %d -> tier %d", a, ra.cfg.Tier, c, rc.cfg.Tier)
		}
	}
}

// ---------- INV-T-07：dedupe / normalize 保持 Σhits 守恒、Pinned 不丢、键与 Hash 一致 ----------

func TestInvariant_DedupeConservesHitsAndPins(t *testing.T) {
	rng := rand.New(rand.NewSource(6))
	s1, s2 := invShrinkablePair()
	h1, h2 := invSameHeadUnshrinkablePair()
	prompts := []string{s1, s2, h1, h2, s1[:3000], "short prompt " + strings.Repeat("x", 300)}
	toolSets := [][]string{nil, {"Bash", "Read"}, {"Read", "Bash"}}
	for iter := 0; iter < 200; iter++ {
		r := invRouter(t, "", func(c *RouterConfig) { c.StarterCache.CanonicalizeTools = false; c.StarterCache.MaxEntries = 1000 })
		sc := r.starters
		sc.mu.Lock()
		var hits int64
		pinnedBefore := 0
		for i := 0; i < 2+rng.Intn(6); i++ {
			tm := invTemplate(t, prompts[rng.Intn(len(prompts))], toolSets[rng.Intn(len(toolSets))], "local", false)
			k := fmt.Sprintf("%032x", rng.Uint64()) // 与真实 key 一样是互不相同的 hex（见报告：k[:8] 相同时 altHash 会碰撞）
			_ = tm.FamilyHash
			e := &StarterEntry{Hash: k, OriginTarget: "local", Model: tm.Model, SystemMsgs: tm.SystemMsgs, Tools: tm.Tools, ExtraOpts: tm.ExtraOpts, Hits: int64(1 + rng.Intn(5)), Pinned: rng.Intn(4) == 0, LastSeen: time.Unix(int64(rng.Intn(3)), 0)}
			hits += e.Hits
			if e.Pinned {
				pinnedBefore++
			}
			sc.entries[k] = e
		}
		sc.cfg.CanonicalizeTools = true
		sc.normalizeStoredToolsLocked()
		sc.dedupeLocked()
		var after int64
		pinnedAfter := 0
		for k, e := range sc.entries {
			if e.Hash != k {
				t.Fatalf("key/hash mismatch %q vs %q", k, e.Hash)
			}
			after += e.Hits
			if e.Pinned {
				pinnedAfter++
			}
		}
		sc.mu.Unlock()
		if after != hits {
			t.Fatalf("Σhits not conserved: %d -> %d", hits, after)
		}
		if pinnedBefore > 0 && pinnedAfter == 0 {
			t.Fatalf("all pins lost by dedupe")
		}
	}
}

// ---------- INV-T-08：Observe / WarmDue / Pin / Delete / Summary 并发无数据竞争、WarmDue 互斥 ----------

func TestInvariant_StarterCacheConcurrentRace(t *testing.T) {
	var inFlight, maxInFlight int32
	var mu sync.Mutex
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/get_server_info" || r.URL.Path == "/v1/models" {
			w.WriteHeader(200)
			return
		}
		mu.Lock()
		inFlight++
		if inFlight > maxInFlight {
			maxInFlight = inFlight
		}
		mu.Unlock()
		time.Sleep(2 * time.Millisecond)
		mu.Lock()
		inFlight--
		mu.Unlock()
		_, _ = w.Write([]byte(`{"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":0}}}`))
	}))
	defer backend.Close()
	r := invRouter(t, backend.URL, func(c *RouterConfig) { c.StarterCache.MinHits = 1 })
	r.backends[0].healthy.Store(true)
	sc := r.starters
	s1, s2 := invShrinkablePair()
	h1, h2 := invSameHeadUnshrinkablePair()
	tmpls := []*StarterTemplate{
		invTemplate(t, s1, []string{"Bash"}, "local", true), invTemplate(t, s2, []string{"Bash"}, "local", true),
		invTemplate(t, h1, nil, "local", true), invTemplate(t, h2, nil, "local", true),
	}
	var wg sync.WaitGroup
	deadline := time.Now().Add(400 * time.Millisecond)
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(g)))
			for time.Now().Before(deadline) {
				switch rng.Intn(6) {
				case 0, 1:
					sc.Observe(tmpls[rng.Intn(len(tmpls))])
				case 2:
					sc.WarmDue(rng.Intn(2) == 0, "")
				case 3:
					for _, v := range sc.List() {
						_, _ = sc.Pin(v.Hash, rng.Intn(2) == 0, "")
					}
				case 4:
					if l := sc.List(); len(l) > 0 && rng.Intn(4) == 0 {
						_, _ = sc.Delete(l[0].Hash)
					}
				case 5:
					_ = sc.Summary()
					sc.OnBackendRecovered("b1")
				}
			}
		}(g)
	}
	wg.Wait()
	checkEntriesKeyed(t, sc)
	if maxInFlight > 1 {
		t.Fatalf("WarmDue mutual exclusion violated: %d concurrent warm requests", maxInFlight)
	}
}

// ---------- INV-T-09：syncWarmLoop 启停不泄漏 goroutine，重复启动幂等 ----------

func TestInvariant_WarmLoopNoGoroutineLeak(t *testing.T) {
	r := invRouter(t, "", func(c *RouterConfig) { c.StarterCache.StartupDelaySec = 3600 })
	sc := r.starters
	runtime.GC()
	base := runtime.NumGoroutine()
	for i := 0; i < 200; i++ {
		ctx := t.Context()
		sc.syncWarmLoop(ctx, true)
		sc.syncWarmLoop(ctx, true) // 幂等：第二次不应再起一个
		sc.triggerWarm()
		sc.syncWarmLoop(ctx, false)
	}
	var n int
	for i := 0; i < 50; i++ {
		n = runtime.NumGoroutine()
		if n <= base+1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n > base+1 {
		t.Fatalf("goroutine leak: before=%d after=%d", base, n)
	}
}

// INV-T-15 的对照组：没有并发的管理端预热时，事件驱动唤醒在 1.8s 内完成预热
// （证明 CEX-T7 中的失败确实来自 TryLock 丢令牌，而不是测试环境）。
func TestInvariant_TriggerWarmsPromptlyWithoutContention(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/get_server_info" || r.URL.Path == "/v1/models" {
			w.WriteHeader(200)
			return
		}
		_, _ = w.Write([]byte(`{"usage":{"prompt_tokens":2000,"prompt_tokens_details":{"cached_tokens":0}}}`))
	}))
	defer backend.Close()
	r := invRouter(t, backend.URL, func(c *RouterConfig) {
		c.StarterCache.CheckIntervalSec = 600
		c.StarterCache.StartupDelaySec = 1
	})
	r.backends[0].healthy.Store(true)
	sc := r.starters
	tb := invTemplate(t, "BBBB"+strings.Repeat(" static system prompt body", 100), nil, "local", true)
	sc.syncWarmLoop(t.Context(), true)
	defer sc.syncWarmLoop(t.Context(), false)
	time.Sleep(1500 * time.Millisecond)
	sc.Observe(tb)
	sc.Observe(tb)
	time.Sleep(1800 * time.Millisecond)
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	if b := sc.entries[tb.FamilyHash]; b.NeedsWarm || b.LastWarmed.IsZero() {
		t.Fatalf("control: qualified starter not warmed promptly")
	}
}
