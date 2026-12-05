package tiered

// 原反例测试修复后转正（见 invariants/gatehouse-tiered-admin.md），以及 INV-T-06' 的修复验证。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
)

func invTieredYAML(bs []config.TieredBackend) string {
	var b strings.Builder
	b.WriteString("providers:\n  - name: p\n    base_url: https://api.example.com/v1\n    models: [m1]\n    tiered:\n      mode: shadow\n      backends:\n")
	for _, be := range bs {
		fmt.Fprintf(&b, "        - {id: %s, url: \"http://127.0.0.1:30000\", tier: %d, max_safe_input: %d, promote_at: %d}\n", be.ID, be.Tier, be.MaxSafeInput, be.PromoteAt)
	}
	return b.String()
}

// invTieredValid reports whether config validation accepts these backends; any
// validation problem other than on tiered backends fails the test.
func invTieredValid(t *testing.T, bs []config.TieredBackend) bool {
	t.Helper()
	_, err := config.Parse([]byte(invTieredYAML(bs)), "inv.yaml")
	if err == nil {
		return true
	}
	var ve *config.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("parse: %v", err)
	}
	for _, p := range ve.Problems {
		if !strings.Contains(p, "tiered.backends") {
			t.Fatalf("unexpected validation problem: %s", p)
		}
	}
	return false
}

// INV-T-06'（CEX-T6 修复）：反例配置（高 tier 的 max_safe_input 小于低 tier）现在被配置校验拒绝；
// 并且对随机生成、**通过配置校验**的多后端配置（每 tier 可多个后端），tier 随输入长度单调不降。
func TestInvariant_TierMonotoneUnderValidatedConfig(t *testing.T) {
	cex := []config.TieredBackend{{ID: "t1", Tier: 1, PromoteAt: 100, MaxSafeInput: 500}, {ID: "t2", Tier: 2, PromoteAt: 1000, MaxSafeInput: 150}}
	if invTieredValid(t, cex) {
		t.Fatalf("CEX-T6 config (tier2 max_safe_input 150 < tier1 500) still passes config validation")
	}

	rng := rand.New(rand.NewSource(7))
	checked := 0
	for iter := 0; checked < 1500 && iter < 100000; iter++ {
		n := 1 + rng.Intn(5)
		var cfgs []config.TieredBackend
		for i := 0; i < n; i++ {
			cfgs = append(cfgs, config.TieredBackend{ID: fmt.Sprintf("b%d", i), Tier: 1 + rng.Intn(3), PromoteAt: 1 + rng.Intn(20), MaxSafeInput: 1 + rng.Intn(20)})
		}
		if !invTieredValid(t, cfgs) {
			continue
		}
		checked++
		var bs []resolvedBackend
		for _, c := range cfgs {
			st := &BackendState{}
			st.healthy.Store(true)
			bs = append(bs, resolvedBackend{cfg: BackendConfig{ID: c.ID, Tier: c.Tier, PromoteAt: c.PromoteAt, MaxSafeInput: c.MaxSafeInput}, state: st})
		}
		sort.SliceStable(bs, func(i, j int) bool { return bs[i].cfg.Tier < bs[j].cfg.Tier }) // 同 Router/Hub 的排序
		prev, prevEst := 0, 0
		for est := 0; est <= 22; est++ {
			rb, reason, _ := selectResolvedBackend(nil, bs, 1<<30, 4, 0, &RequestAnalysis{TotalEst: est}, nil)
			if rb.cfg.Tier < prev {
				t.Fatalf("INV-T-06' violated under a validated config %+v: est=%d -> tier %d, est=%d -> tier %d (%s)", cfgs, prevEst, prev, est, rb.cfg.Tier, reason)
			}
			prev, prevEst = rb.cfg.Tier, est
		}
	}
	if checked < 1500 {
		t.Fatalf("only %d validated configs generated", checked)
	}
}

// ---------- 以下为原 starter_cache_invariant_cex_test.go 中已修复的反例测试（CEX-T1..T5、T7） ----------

// CEX-T1：Delete/Pin 以“精确或前缀”匹配 hash，但不优先精确匹配；map 迭代顺序随机，
// 于是对一个**完整、精确**的 hash 调用 Delete 可能删掉另一个以它为前缀的条目（如 "<hash>-<8hex>"）。
// 状态通过真实路径构造：canonicalize_tools 从 false 打开时 normalizeStoredToolsLocked 生成 altHash。
func buildPrefixSiblings(t *testing.T) (*StarterCache, string, string) {
	r := invRouter(t, "", func(c *RouterConfig) { c.StarterCache.CanonicalizeTools = false })
	sc := r.starters
	h1, h2 := invSameHeadUnshrinkablePair()
	t1 := invTemplate(t, h1, []string{"Read", "Bash"}, "local", false) // 未排序
	t2 := invTemplate(t, h2, []string{"Bash", "Read"}, "local", false) // 已排序
	sc.Observe(t1)
	sc.Observe(t2)
	next := sc.getCfg()
	next.CanonicalizeTools = true
	sc.applyConfig(next)
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	var exact, sibling string
	for k := range sc.entries {
		if strings.Contains(k, "-") {
			sibling = k
		} else {
			exact = k
		}
	}
	if exact == "" || sibling == "" || !strings.HasPrefix(sibling, exact) {
		t.Fatalf("setup: expected entries H and H-xxxxxxxx, got %v", keysOf(sc.entries))
	}
	return sc, exact, sibling
}

func keysOf(m map[string]*StarterEntry) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestInvariantCEX_DeleteExactHashRemovesSibling(t *testing.T) {
	wrong := 0
	const trials = 40
	for i := 0; i < trials; i++ {
		sc, exact, sibling := buildPrefixSiblings(t)
		got, err := sc.Delete(exact)
		if err != nil {
			t.Fatal(err)
		}
		if got != exact {
			wrong++
			if wrong == 1 {
				t.Logf("Delete(%q) deleted %q instead", exact, got)
			}
			_ = sibling
		}
	}
	if wrong > 0 {
		t.Fatalf("INV-T-10 violated: Delete(exact hash) removed a different entry in %d/%d trials", wrong, trials)
	}
}

func TestInvariantCEX_PinExactHashPinsSibling(t *testing.T) {
	wrong := 0
	const trials = 40
	for i := 0; i < trials; i++ {
		sc, exact, _ := buildPrefixSiblings(t)
		v, err := sc.Pin(exact, true, "keep")
		if err != nil {
			t.Fatal(err)
		}
		if v.Hash != exact {
			wrong++
		}
	}
	if wrong > 0 {
		t.Fatalf("INV-T-10 violated: Pin(exact hash) pinned a different entry in %d/%d trials", wrong, trials)
	}
}

// CEX-T2：warmOne 用 WarmDue 开始时拷贝的快照去预热，结束时按 hash 把 NeedsWarm 清零、LastWarmed 置为 now，
// 但不检查条目在预热期间是否被 Observe 改写（LCP 收缩会把 NeedsWarm 置 true）。
// 结果：新（收缩后）的前缀被标记为“已预热”，而后端实际预热的是旧前缀。
func TestInvariantCEX_StaleWarmCompletionClearsNeedsWarm(t *testing.T) {
	arrived := make(chan string, 1)
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/get_server_info" || r.URL.Path == "/v1/models" {
			w.WriteHeader(200)
			return
		}
		b, _ := io.ReadAll(r.Body)
		arrived <- string(b)
		<-release
		_, _ = w.Write([]byte(`{"usage":{"prompt_tokens":2000,"prompt_tokens_details":{"cached_tokens":0}}}`))
	}))
	defer backend.Close()
	r := invRouter(t, backend.URL, nil)
	r.backends[0].healthy.Store(true)
	sc := r.starters
	s1, s2 := invShrinkablePair()
	t1 := invTemplate(t, s1, []string{"Bash"}, "local", true)
	t2 := invTemplate(t, s2, []string{"Bash"}, "local", true)
	sc.Observe(t1)
	sc.Observe(t1) // hits=2 -> qualified, NeedsWarm=true

	done := make(chan []WarmResult)
	go func() { done <- sc.WarmDue(false, "") }()
	warmedBody := <-arrived // 预热请求已发出，携带旧前缀（含 "/workspace/alpha"）

	sc.Observe(t2) // 并发请求：同一 family，LCP 收缩 -> SystemMsgs 改变、NeedsWarm=true
	sc.mu.RLock()
	e := sc.entries[t1.FamilyHash]
	shrunk := e.LCPShrunk && e.NeedsWarm
	sc.mu.RUnlock()
	if !shrunk {
		t.Fatalf("setup: expected concurrent Observe to LCP-shrink the entry")
	}
	close(release)
	<-done

	sc.mu.RLock()
	defer sc.mu.RUnlock()
	e = sc.entries[t1.FamilyHash]
	cur := extractMessagePlainText(e.SystemMsgs[0])
	if !strings.Contains(warmedBody, "/workspace/alpha") || strings.Contains(cur, "/workspace/alpha") {
		t.Fatalf("setup: unexpected contents")
	}
	if !e.NeedsWarm {
		t.Fatalf("INV-T-11 violated: entry SystemMsgs changed during warm-up (now %d bytes, LCP-shrunk) but warm completion set NeedsWarm=false, LastWarmed=%s, EstTokens=%d from the OLD prefix; the new prefix will not be warmed until keepalive expires",
			len(cur), e.LastWarmed.Format(time.RFC3339Nano), e.EstTokens)
	}
}

// CEX-T3：trimLocked 在新条目插入后立即按 (pinned, hits desc, lastSeen desc) 淘汰。
// 缓存被 MaxEntries 个 hits>=2 的条目占满后，任何新 family 每次出现都以 hits=1 插入并被立即淘汰，
// 永远到不了 MinHits，直到旧条目 TTL（默认 168h）过期——新客户端的前缀永远不会被预热。
func TestInvariantCEX_NewFamilyStarvedWhenCacheFull(t *testing.T) {
	r := invRouter(t, "", func(c *RouterConfig) { c.StarterCache.MaxEntries = 2; c.StarterCache.MinHits = 2 })
	sc := r.starters
	mk := func(tag string) *StarterTemplate {
		return invTemplate(t, tag+strings.Repeat(" static system prompt body", 100), nil, "local", true)
	}
	a, b, c := mk("AAAA"), mk("BBBB"), mk("CCCC")
	sc.Observe(a)
	sc.Observe(a)
	sc.Observe(b)
	sc.Observe(b)
	for i := 0; i < 50; i++ {
		sc.Observe(c)
	}
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	if e := sc.entries[c.FamilyHash]; e == nil || e.Hits < 2 {
		t.Fatalf("INV-T-12 violated: template C observed 50 times but is not tracked (entries=%d, MaxEntries=2); new families can never qualify while the cache is full of hits>=2 entries", len(sc.entries))
	}
}

// CEX-T4：直接命中分支（FamilyHash 相同 = 前 512 字节相同）在 LCP 收缩失败时仍给旧条目 Hits++，
// 而不像 findCompatMatchLocked 分支那样为不可合并的模板建立新条目。
// 结果：B 的请求被计入 A 的命中数并让 A 达到预热资格，B 本身永远不被追踪/预热。
func TestInvariantCEX_DirectHitCountsNonPrefixRequest(t *testing.T) {
	r := invRouter(t, "", nil)
	sc := r.starters
	h1, h2 := invSameHeadUnshrinkablePair()
	ta := invTemplate(t, h1, nil, "local", true)
	tb := invTemplate(t, h2, nil, "local", true)
	if ta.FamilyHash != tb.FamilyHash {
		t.Fatalf("setup: expected same family hash")
	}
	sc.Observe(ta)
	sc.Observe(tb)
	sc.Observe(tb)
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	var tracksB bool
	for _, e := range sc.entries {
		if systemMsgsNormalizedEqual(e.SystemMsgs, tb.SystemMsgs) {
			tracksB = true
		}
		if e.Hits > 1 && !isMsgPrefix(e.SystemMsgs, tb.SystemMsgs) && !isMsgPrefix(e.SystemMsgs, ta.SystemMsgs) {
			t.Logf("entry %s has hits=%d but its prefix is not shared by all counted requests", e.Hash[:12], e.Hits)
		}
	}
	a := sc.entries[ta.FamilyHash]
	if !tracksB {
		t.Fatalf("INV-T-13 violated: B (observed twice, same 512-byte head as A, diverging at byte 1000) is not tracked; A's entry absorbed its hits (A.hits=%d, A still holds A's full prompt=%v)",
			a.Hits, systemMsgsNormalizedEqual(a.SystemMsgs, ta.SystemMsgs))
	}
}

func isMsgPrefix(prefix, full []json.RawMessage) bool {
	if len(prefix) > len(full) {
		return false
	}
	for i := range prefix {
		p := extractMessagePlainText(prefix[i])
		f := extractMessagePlainText(full[i])
		if !strings.HasPrefix(f, p) {
			return false
		}
	}
	return true
}

// CEX-T5：同一 family 在 router target=local 时先后来自 origin=external 与 origin=local。
// Observe 的“新建”分支只在 origin 相同时才改用 altHash，origin 不同时直接用 FamilyHash 覆盖，
// 于是管理员 Pin 过的 external 条目（及其 hits/label）被一个 hits=1、未 pin 的 local 条目替换。
func TestInvariantCEX_OriginChangeOverwritesPinnedEntry(t *testing.T) {
	r := invRouter(t, "", nil)
	sc := r.starters
	s1, _ := invShrinkablePair()
	ext := invTemplate(t, s1, nil, "external", true)
	loc := invTemplate(t, s1, nil, "local", true)
	sc.Observe(ext)
	sc.Observe(ext)
	if _, err := sc.Pin(ext.FamilyHash, true, "prod-agent"); err != nil {
		t.Fatal(err)
	}
	sc.Observe(loc)
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	pinned := 0
	for _, e := range sc.entries {
		if e.Pinned {
			pinned++
		}
	}
	if pinned == 0 {
		e := sc.entries[ext.FamilyHash]
		t.Fatalf("INV-T-14 violated: pinned entry lost after one observation from a different origin (now origin=%s pinned=%v hits=%d label=%q, entries=%d)",
			e.OriginTarget, e.Pinned, e.Hits, e.Label, len(sc.entries))
	}
}

// CEX-T7：事件驱动唤醒可丢失。warmTrigger 的令牌被循环 goroutine 取走后，
// 若此时管理端 Warm(force=true) 正持有 warmRunMu，循环里的 WarmDue(false) TryLock 失败直接返回，
// 令牌就此消耗；新达到资格的条目要等 CheckIntervalSec 定时器（默认 30s，本测试 600s）才会预热。
// TLA+ 模型 StarterWarmLivenessNoTimer.cfg 给出同一条轨迹。
func TestInvariantCEX_TriggerLostWhileAdminWarmHoldsLock(t *testing.T) {
	var first sync.Once
	arrived := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	warmedBodies := 0
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/get_server_info" || r.URL.Path == "/v1/models" {
			w.WriteHeader(200)
			return
		}
		_, _ = io.ReadAll(r.Body)
		blocked := false
		first.Do(func() { blocked = true })
		if blocked {
			close(arrived)
			<-release
		}
		mu.Lock()
		warmedBodies++
		mu.Unlock()
		_, _ = w.Write([]byte(`{"usage":{"prompt_tokens":2000,"prompt_tokens_details":{"cached_tokens":0}}}`))
	}))
	defer backend.Close()
	r := invRouter(t, backend.URL, func(c *RouterConfig) {
		c.StarterCache.CheckIntervalSec = 600
		c.StarterCache.StartupDelaySec = 1
	})
	r.backends[0].healthy.Store(true)
	sc := r.starters
	ta := invTemplate(t, "AAAA"+strings.Repeat(" static system prompt body", 100), nil, "local", true)
	tb := invTemplate(t, "BBBB"+strings.Repeat(" static system prompt body", 100), nil, "local", true)
	sc.Observe(ta)
	sc.Observe(ta)
	sc.mu.Lock()
	sc.entries[ta.FamilyHash].NeedsWarm = false // 让启动时的那轮 WarmDue 不碰 A
	sc.entries[ta.FamilyHash].LastWarmed = time.Now()
	sc.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sc.syncWarmLoop(ctx, true)
	time.Sleep(1500 * time.Millisecond) // 等启动延迟那轮 WarmDue 结束，循环进入 select

	adminDone := make(chan struct{})
	go func() { sc.Warm(ta.FamilyHash, true); close(adminDone) }()
	<-arrived // 管理端强制预热 A，持有 warmRunMu

	sc.Observe(tb)
	sc.Observe(tb) // B 达到资格 -> NeedsWarm=true + triggerWarm()
	time.Sleep(300 * time.Millisecond)
	close(release)
	<-adminDone
	time.Sleep(1500 * time.Millisecond)

	sc.mu.RLock()
	b := sc.entries[tb.FamilyHash]
	needs, lw := b.NeedsWarm, b.LastWarmed
	sc.mu.RUnlock()
	if needs || lw.IsZero() {
		t.Fatalf("INV-T-15 violated: B qualified and triggered a warm-up, but %v later it is still unwarmed (NeedsWarm=%v); the trigger was consumed by a failed TryLock and the next attempt is the 600s timer",
			1800*time.Millisecond, needs)
	}
}
