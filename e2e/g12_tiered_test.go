package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeTierBackend struct {
	id   string
	srv  *httptest.Server
	down atomic.Bool

	mu   sync.Mutex
	reqs []map[string]any
}

func startFakeTierBackend(t *testing.T, id, healthPath string, ctxErrOnMarker bool) *fakeTierBackend {
	t.Helper()
	fb := &fakeTierBackend{id: id}
	fb.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if r.URL.Path != healthPath {
				http.NotFound(w, r)
				return
			}
			if fb.down.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"down"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model_path":"fake-` + id + `"}`))
			return
		}
		if fb.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"backend down"}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var reqObj map[string]any
		_ = json.Unmarshal(raw, &reqObj)
		fb.mu.Lock()
		fb.reqs = append(fb.reqs, reqObj)
		fb.mu.Unlock()

		if ctxErrOnMarker && strings.Contains(string(raw), "TRIGGER_CTX_400") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"This model's maximum context length is 1000 tokens. However, your messages resulted in 950 tokens and max_completion_tokens=200."}}`))
			return
		}

		if stream, _ := reqObj["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"deepseek-v3\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"[%s] \"},\"finish_reason\":null}]}\n\n", id)
			_, _ = fmt.Fprintf(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"deepseek-v3\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"stream-ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":140,\"completion_tokens\":8,\"prompt_tokens_details\":{\"cached_tokens\":30},\"total_tokens\":148}}\n\n")
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}

		promptToks := 80
		if id == "t2" {
			promptToks = 280
		}
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"id":      "chatcmpl-" + id,
			"object":  "chat.completion",
			"created": 1795000000,
			"model":   "deepseek-v3",
			"choices": []any{
				map[string]any{
					"index":         0,
					"finish_reason": "stop",
					"message": map[string]any{
						"role":    "assistant",
						"content": "[" + id + "] ok",
					},
				},
			},
			"usage": map[string]any{
				"prompt_tokens":     promptToks,
				"completion_tokens": 6,
				"total_tokens":      promptToks + 6,
				"prompt_tokens_details": map[string]any{
					"cached_tokens": 20,
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(fb.srv.Close)
	return fb
}

func (fb *fakeTierBackend) count() int {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return len(fb.reqs)
}

func (fb *fakeTierBackend) lastReq() map[string]any {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if len(fb.reqs) == 0 {
		return nil
	}
	return fb.reqs[len(fb.reqs)-1]
}

func TestG12TieredRouter(t *testing.T) {
	t.Parallel()
	rep := newReport(t, "G12-tiered-router", "G12 内置分层路由器 (Shadow & Active)",
		"验证 Shadow 模式旁路对比与日志落盘、热切换至 Active 保留前缀缓存、短/长请求分层、粘性滞回、400 超长自动重试、max_tokens 钳制、tools 规范化、健康探测故障转移以及 Starter 观察/钉选/预热。")

	t1 := startFakeTierBackend(t, "t1", "/get_server_info", true)
	t2 := startFakeTierBackend(t, "t2", "/health", false)

	var shadowHits atomic.Int32
	shadowBase := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		shadowHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Router-Backend", "t1")
		w.Header().Set("X-Router-Reason", "upstream-shadow-t1")
		_, _ = w.Write([]byte(`{"id":"shadow1","object":"chat.completion","created":1795000000,"model":"deepseek-v3","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"[shadow-base] ok"}}],"usage":{"prompt_tokens":110,"completion_tokens":4,"total_tokens":114,"prompt_tokens_details":{"cached_tokens":10}}}`))
	}))
	t.Cleanup(shadowBase.Close)

	adminAddr := freePort(t)
	cfgYAML := fmt.Sprintf(`
listen: {{LISTEN}}
mode: personal
admin:
  listen: %s
  session_ttl: 1h
providers:
  - name: ds
    base_url: %s/v1
    target: local
    models: [deepseek-v3]
    tiered:
      mode: shadow
      heavy_miss_threshold: 10000
      health_interval_sec: 1
      zh_think_anchor: false
      backends:
        - id: t1
          url: %s
          tier: 1
          max_context_tokens: 20000
          max_safe_input: 900
          promote_at: 200
          speed_score: 100
        - id: t2
          url: %s/v1
          health_path: /health
          tier: 2
          max_context_tokens: 65536
          max_safe_input: 3800
          promote_at: 3800
          demote_below: 120
          speed_score: 60
      starter_cache:
        enabled: true
        canonicalize_tools: true
        min_tokens: 80
        max_tokens: 8000
        min_hits: 2
        max_entries: 32
        keepalive_sec: 300
        check_interval_sec: 60
        startup_delay_sec: 60
        entry_ttl_hours: 24
default_group: main
routing_groups:
  main:
    type: order
    members: [ds/deepseek-v3]
`, adminAddr, shadowBase.URL, t1.srv.URL, t2.srv.URL)

	g := startGateway(t, cfgYAML, nil)
	adminBase := "http://" + adminAddr
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if resp, err := http.Get(adminBase + "/admin/"); err == nil {
			resp.Body.Close()
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	pwCmd := exec.Command(gatehouse, "admin", "set-password", "--config", filepath.Join(g.Dir, "config.yaml"))
	pwCmd.Stdin = strings.NewReader("admin12345\n")
	if out, err := pwCmd.CombinedOutput(); err != nil {
		t.Fatalf("admin set-password: %v\n%s", err, out)
	}

	jar, _ := cookiejar.New(nil)
	admClient := &http.Client{Jar: jar}
	doAdm := func(method, path string, body any) (int, map[string]any, string) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, adminBase+path, rdr)
		req.Header.Set("X-Gatehouse-Admin", "1")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := admClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		return resp.StatusCode, m, string(raw)
	}

	if st, _, raw := doAdm(http.MethodPost, "/admin/api/login", map[string]string{"username": "admin", "password": "admin12345"}); st != 200 {
		t.Fatalf("admin login failed: %d %s", st, raw)
	}

	rawKeyOut := g.CLI(t, "apikey", "create", "--json", "--name", "e2e-tiered")
	var keyRes struct {
		Key string `json:"key"`
	}
	if idx := strings.Index(rawKeyOut, "{"); idx < 0 || json.Unmarshal([]byte(rawKeyOut[idx:]), &keyRes) != nil || keyRes.Key == "" {
		t.Fatalf("apikey create --json output: %s", rawKeyOut)
	}
	tok := keyRes.Key

	// 8. Shadow mode: goes to base_url, X-Router-Backend returned, request_log records route_backend, warm returns 409
	sysStarter := "You are an expert systems architect working inside a strict workspace verification harness. " + strings.Repeat("Guideline alpha beta gamma delta. ", 14) // ~110+ est tokens
	shadowReq := map[string]any{
		"model": "ds/deepseek-v3",
		"messages": []any{
			map[string]any{"role": "system", "content": sysStarter},
			map[string]any{"role": "user", "content": "hi"},
		},
	}
	rSh := g.Chat(t, tok, shadowReq, map[string]string{"User-Agent": "claude-code/1.0"})
	_, logsMap, rawLogs := doAdm(http.MethodGet, "/admin/api/logs?limit=5", nil)
	logsArr, _ := logsMap["logs"].([]any)
	firstRouteBackend := ""
	if len(logsArr) > 0 {
		if row, _ := logsArr[0].(map[string]any); row != nil {
			firstRouteBackend = fmt.Sprint(row["route_backend"])
		}
	}
	_, tieredShadow, rawTieredShadow := doAdm(http.MethodGet, "/admin/api/tiered", nil)
	provsSh, _ := tieredShadow["providers"].([]any)
	if len(provsSh) == 0 {
		t.Fatalf("expected tiered provider status: %s", rawTieredShadow)
	}
	backends, _ := provsSh[0].(map[string]any)["backends"].([]any)
	probeHealth := map[string]bool{}
	for _, raw := range backends {
		backend, _ := raw.(map[string]any)
		probeHealth[fmt.Sprint(backend["id"])] = backend["healthy"] == true
	}
	rep.Check("默认 /get_server_info 与自定义 /health 同时通过健康探测",
		probeHealth["t1"] && probeHealth["t2"], "health=%v", probeHealth)
	cachedBeforeHot := 0
	if len(provsSh) > 0 {
		if p0, _ := provsSh[0].(map[string]any); p0 != nil {
			if c, ok := p0["cached_prefixes"].(float64); ok {
				cachedBeforeHot = int(c)
			}
		}
	}
	// Send second starter hit in shadow mode too (so starter qualifies >=2 hits)
	_ = g.Chat(t, tok, shadowReq, map[string]string{"User-Agent": "claude-code/1.0"})

	sWarmShadow, warmShMap, rawWarmSh := doAdm(http.MethodPost, "/admin/api/tiered/ds/starters/warm", map[string]any{"force": true})
	rep.Check("8. Shadow 模式转发至 base_url，返回 X-Router-Backend 且 request_log 写入 route_backend (warm 返回 409)",
		rSh.Status == 200 && shadowHits.Load() == 2 && t1.count() == 0 && t2.count() == 0 &&
			rSh.Header.Get("X-Router-Backend") == "t1" && firstRouteBackend == "t1" &&
			sWarmShadow == 409 && warmShMap["error"] == "shadow_mode",
		"status=%d hits=%d t1=%d t2=%d hdr=%q logRoute=%q warm=(%d,%s) logs=%s",
		rSh.Status, shadowHits.Load(), t1.count(), t2.count(), rSh.Header.Get("X-Router-Backend"),
		firstRouteBackend, sWarmShadow, rawWarmSh, rawLogs)

	// Re-read cached_prefixes right after 2 shadow completions before hot switch
	_, tieredBeforeHot, _ := doAdm(http.MethodGet, "/admin/api/tiered", nil)
	if provs, _ := tieredBeforeHot["providers"].([]any); len(provs) > 0 {
		if p0, _ := provs[0].(map[string]any); p0 != nil {
			if c, ok := p0["cached_prefixes"].(float64); ok {
				cachedBeforeHot = int(c)
			}
		}
	}
	_ = rawTieredShadow

	// 9. Hot-switch shadow -> active via PUT /admin/api/config/sections/providers keeps router & cached_prefixes
	_, cfgMap, rawCfg := doAdm(http.MethodGet, "/admin/api/config", nil)
	baseHash, _ := cfgMap["hash"].(string)
	cfgObj, _ := cfgMap["raw"].(map[string]any)
	provsList, _ := cfgObj["providers"].([]any)
	if len(provsList) == 0 {
		t.Fatalf("expected providers in config: %s", rawCfg)
	}
	dsCfg, _ := provsList[0].(map[string]any)
	dsTiered, _ := dsCfg["tiered"].(map[string]any)
	dsTiered["mode"] = "active"
	dsCfg["base_url"] = ""
	sPut, _, rawPut := doAdm(http.MethodPut, "/admin/api/config/sections/providers", map[string]any{
		"base_hash": baseHash,
		"data":      provsList,
	})
	_, tieredActive, rawTieredActive := doAdm(http.MethodGet, "/admin/api/tiered", nil)
	provsAct, _ := tieredActive["providers"].([]any)
	modeAfterHot := ""
	cachedAfterHot := 0
	if len(provsAct) > 0 {
		if p0, _ := provsAct[0].(map[string]any); p0 != nil {
			modeAfterHot = fmt.Sprint(p0["mode"])
			if c, ok := p0["cached_prefixes"].(float64); ok {
				cachedAfterHot = int(c)
			}
		}
	}
	rep.Check("9. 热切换 shadow -> active 成功且保留同一 Router 的前缀缓存 (cached_prefixes 未清零)",
		sPut == 200 && modeAfterHot == "active" && cachedBeforeHot > 0 && cachedAfterHot >= cachedBeforeHot,
		"put=%d(%s) mode=%q before=%d after=%d tiered=%s",
		sPut, rawPut, modeAfterHot, cachedBeforeHot, cachedAfterHot, rawTieredActive)

	// 1. Short request -> tier1
	rShort := g.Chat(t, tok, map[string]any{
		"model":    "ds/deepseek-v3",
		"messages": msgs("user", "short ping"),
	}, nil)
	rep.Check("1. 短请求命中 tier1 (t1)",
		rShort.Status == 200 && rShort.Header.Get("X-Router-Backend") == "t1" && strings.Contains(rShort.Content(), "[t1]"),
		"status=%d hdr=%q body=%s", rShort.Status, rShort.Header.Get("X-Router-Backend"), rShort.Content())

	// 2. Long request -> tier2 (with system+user+assistant+user >= 200 tokens, plus verify SSE stream)
	sessSys := "Session system context baseline anchor. " + strings.Repeat("Context clause ", 22) // ~110 tokens
	sessU1 := "User turn one prompt. " + strings.Repeat("Details about module ", 14)              // ~80 tokens (sys+u1 ~190 -> in [120, 200))
	longA1 := "Assistant turn one answer. " + strings.Repeat("Analysis paragraph ", 18)           // ~95 tokens
	longU2 := "User turn two follow up question asking for final summary."                        // total ~290 tokens >= 200
	longReq := map[string]any{
		"model": "ds/deepseek-v3",
		"messages": []any{
			map[string]any{"role": "system", "content": sessSys},
			map[string]any{"role": "user", "content": sessU1},
			map[string]any{"role": "assistant", "content": longA1},
			map[string]any{"role": "user", "content": longU2},
		},
	}
	rLong := g.Chat(t, tok, longReq, nil)
	rSSE := g.Chat(t, tok, map[string]any{
		"model":    "ds/deepseek-v3",
		"stream":   true,
		"messages": msgs("user", "short sse check"),
	}, nil)
	rep.Check("2. 长请求升级命中 tier2 (t2)，且 SSE 流式透传正常",
		rLong.Status == 200 && rLong.Header.Get("X-Router-Backend") == "t2" && strings.Contains(rLong.Content(), "[t2]") &&
			rSSE.Status == 200 && rSSE.Header.Get("X-Router-Backend") == "t1" && strings.Contains(string(rSSE.Raw), "stream-ok"),
		"status=%d hdr=%q reason=%q body=%s sse=%d", rLong.Status, rLong.Header.Get("X-Router-Backend"), rLong.Header.Get("X-Router-Reason"), rLong.Content(), rSSE.Status)

	// 3. Sticky hysteresis: same session prefix (hashes[1] == sessSys+sessU1, est ~150 in [demote_below 120, promote_at 200)) stays on tier2!
	stickyReq := map[string]any{
		"model": "ds/deepseek-v3",
		"messages": []any{
			map[string]any{"role": "system", "content": sessSys},
			map[string]any{"role": "user", "content": sessU1},
		},
	}
	rSticky := g.Chat(t, tok, stickyReq, nil)
	rep.Check("3. 同会话长度回落到 [demote_below, promote_at) 区间保持粘性滞回在 tier2",
		rSticky.Status == 200 && rSticky.Header.Get("X-Router-Backend") == "t2" && strings.Contains(rSticky.Header.Get("X-Router-Reason"), "sticky"),
		"status=%d hdr=%q reason=%q", rSticky.Status, rSticky.Header.Get("X-Router-Backend"), rSticky.Header.Get("X-Router-Reason"))

	// 4. Backend 400 context-length error retries on larger tier (t1 -> 400 -> t2 200)
	t1BeforeRetry := t1.count()
	t2BeforeRetry := t2.count()
	rRetry := g.Chat(t, tok, map[string]any{
		"model":    "ds/deepseek-v3",
		"messages": msgs("user", "TRIGGER_CTX_400 short"),
	}, nil)
	rep.Check("4. t1 返回 400 context-length 错误后自动重试更大 tier (t2) 并返回 200",
		rRetry.Status == 200 && rRetry.Header.Get("X-Router-Backend") == "t2" &&
			t1.count() == t1BeforeRetry+1 && t2.count() == t2BeforeRetry+1,
		"status=%d hdr=%q t1=%d->%d t2=%d->%d",
		rRetry.Status, rRetry.Header.Get("X-Router-Backend"), t1BeforeRetry, t1.count(), t2BeforeRetry, t2.count())

	// 5. max_tokens clamping on non-highest tier (t1 max_context_tokens=20000, max_tokens=18000 > safeCap gets clamped)
	rClamp := g.Chat(t, tok, map[string]any{
		"model":      "ds/deepseek-v3",
		"max_tokens": 18000,
		"messages":   msgs("user", "Clamp check prompt: "+strings.Repeat("token budget verification ", 12)),
	}, nil)
	t1LastClamp := t1.lastReq()
	clampedVal, _ := t1LastClamp["max_tokens"].(float64)
	rep.Check("5. 非最高 tier 请求 max_tokens 超窗时被安全钳制",
		rClamp.Status == 200 && rClamp.Header.Get("X-Router-Backend") == "t1" &&
			strings.HasPrefix(rClamp.Header.Get("X-Router-Max-Tokens-Clamped"), "18000->") &&
			clampedVal >= 8192 && clampedVal < 18000,
		"status=%d clampHdr=%q upstream_max_tokens=%v",
		rClamp.Status, rClamp.Header.Get("X-Router-Max-Tokens-Clamped"), t1LastClamp["max_tokens"])

	// 6. Canonicalize tools sorts tool declarations deterministically and flags header
	rTools := g.Chat(t, tok, map[string]any{
		"model":    "ds/deepseek-v3",
		"messages": msgs("user", "call tool"),
		"tools": []any{
			map[string]any{"type": "function", "function": map[string]any{"name": "zeta_tool", "parameters": map[string]any{"type": "object", "properties": map[string]any{"b": map[string]any{"type": "string"}, "a": map[string]any{"type": "string"}}}}},
			map[string]any{"type": "function", "function": map[string]any{"name": "alpha_tool", "parameters": map[string]any{"type": "object"}}},
		},
	}, nil)
	t1LastTools := t1.lastReq()
	firstToolName := ""
	if ts, _ := t1LastTools["tools"].([]any); len(ts) == 2 {
		if t0, _ := ts[0].(map[string]any); t0 != nil {
			if fn, _ := t0["function"].(map[string]any); fn != nil {
				firstToolName = fmt.Sprint(fn["name"])
			}
		}
	}
	rep.Check("6. tools 乱序传入时按规范化排序并带 X-Router-Tools-Canonicalized=1",
		rTools.Status == 200 && rTools.Header.Get("X-Router-Tools-Canonicalized") == "1" && firstToolName == "alpha_tool",
		"status=%d hdr=%q firstTool=%q", rTools.Status, rTools.Header.Get("X-Router-Tools-Canonicalized"), firstToolName)

	// 7. Backend down -> health probe marks t1 unhealthy -> short request goes straight to t2 without hitting t1 -> /admin/api/tiered shows healthy=false
	t1.down.Store(true)
	unhealthySeen := false
	probeDeadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(probeDeadline) {
		_, tm, _ := doAdm(http.MethodGet, "/admin/api/tiered", nil)
		if ps, _ := tm["providers"].([]any); len(ps) > 0 {
			if p0, _ := ps[0].(map[string]any); p0 != nil {
				if bs, _ := p0["backends"].([]any); len(bs) > 0 {
					if b0, _ := bs[0].(map[string]any); b0 != nil && b0["id"] == "t1" && b0["healthy"] == false {
						unhealthySeen = true
						break
					}
				}
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	t1CountDown := t1.count()
	rFailover := g.Chat(t, tok, map[string]any{
		"model":    "ds/deepseek-v3",
		"messages": msgs("user", "short while t1 down"),
	}, nil)
	rep.Check("7. t1 故障后健康探测标记为 unhealthy，短请求直接路由到 t2 且 /admin/api/tiered 可见",
		unhealthySeen && rFailover.Status == 200 && rFailover.Header.Get("X-Router-Backend") == "t2" && t1.count() == t1CountDown,
		"unhealthySeen=%v status=%d hdr=%q t1Hits=%d->%d",
		unhealthySeen, rFailover.Status, rFailover.Header.Get("X-Router-Backend"), t1CountDown, t1.count())

	// Bring t1 back healthy before starter warm so warm tests both backends
	t1.down.Store(false)
	rehealthyDeadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(rehealthyDeadline) {
		_, tm, _ := doAdm(http.MethodGet, "/admin/api/tiered", nil)
		if ps, _ := tm["providers"].([]any); len(ps) > 0 {
			if p0, _ := ps[0].(map[string]any); p0 != nil {
				if bs, _ := p0["backends"].([]any); len(bs) > 0 {
					if b0, _ := bs[0].(map[string]any); b0 != nil && b0["id"] == "t1" && b0["healthy"] == true {
						break
					}
				}
			}
		}
		time.Sleep(150 * time.Millisecond)
	}

	// 10. Starters: observe (already >=2 hits from claude-code/1.0 above), pin, warm (200 in active)
	_, stMap, rawSt := doAdm(http.MethodGet, "/admin/api/tiered/ds/starters", nil)
	stArr, _ := stMap["starters"].([]any)
	starterHash := ""
	if len(stArr) > 0 {
		if s0, _ := stArr[0].(map[string]any); s0 != nil {
			starterHash = fmt.Sprint(s0["hash"])
		}
	}
	sPin, pinMap, rawPin := doAdm(http.MethodPost, "/admin/api/tiered/ds/starters/pin", map[string]any{
		"hash":   starterHash,
		"pinned": true,
		"label":  "e2e-starter",
	})
	pinnedVal := false
	if stObj, _ := pinMap["starter"].(map[string]any); stObj != nil {
		pinnedVal, _ = stObj["pinned"].(bool)
	}
	sWarmAct, warmActMap, rawWarmAct := doAdm(http.MethodPost, "/admin/api/tiered/ds/starters/warm", map[string]any{
		"hash":  starterHash,
		"force": true,
	})
	warmResults, _ := warmActMap["results"].([]any)
	warmOK := len(warmResults) > 0
	for _, r := range warmResults {
		rm, _ := r.(map[string]any)
		if rm == nil || (rm["error"] != nil && fmt.Sprint(rm["error"]) != "") {
			warmOK = false
		}
	}
	rep.Check("10. Starter 自动观察入库，可 pin 钉选并在 active 模式下手动 warm 返回 200",
		starterHash != "" && sPin == 200 && pinnedVal && sWarmAct == 200 && warmOK,
		"starters=%d(%s) pin=(%d,%s) warm=(%d,%s)",
		len(stArr), rawSt, sPin, rawPin, sWarmAct, rawWarmAct)

	// 11. Hot-enable two-stage context compression -> Stage 1, bypass header, Stage 2 promotion, and checkpoint Admin API DELETE
	sumSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		summary := "## 1. 用户目标、硬约束与最新纠偏\n- E2E_HARD_RULE: preserve API contract.\n\n## 2. 已落地的事实变更\n- Checked `/srv/e2e.go`.\n\n## 3. 未完成待办\n- Finalize step 11.\n\n## 4. 关键结论\n- Compression active.\n\n## 5. 核心实体索引\n- `g12_tiered_test.go`: verification."
		respBody, _ := json.Marshal(map[string]any{
			"id": "sum-e2e",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]string{"role": "assistant", "content": summary},
				"finish_reason": "stop",
			}},
			"usage": map[string]int{"prompt_tokens": 120, "completion_tokens": 60, "total_tokens": 180},
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(respBody)
	}))
	defer sumSrv.Close()

	_, cfgMap2, _ := doAdm(http.MethodGet, "/admin/api/config", nil)
	baseHash2, _ := cfgMap2["hash"].(string)
	cfgObj2, _ := cfgMap2["raw"].(map[string]any)
	provsList2, _ := cfgObj2["providers"].([]any)
	dsCfg2, _ := provsList2[0].(map[string]any)
	dsTiered2, _ := dsCfg2["tiered"].(map[string]any)
	dsTiered2["context_compress"] = map[string]any{
		"enabled":                   true,
		"trigger_tokens":            600,
		"stage1_target_tokens":      250,
		"keep_recent_groups":        2,
		"keep_recent_min_tokens":    20,
		"keep_recent_max_tokens":    120,
		"tool_max_chars":            120,
		"stale_read_max_chars":      80,
		"assistant_max_chars":       140,
		"user_paste_max_chars":      140,
		"stage2_enabled":            true,
		"stage2_max_summary_tokens": 256,
		"summarizer_url":            sumSrv.URL,
	}
	sPutCC, _, rawPutCC := doAdm(http.MethodPut, "/admin/api/config/sections/providers", map[string]any{
		"base_hash": baseHash2,
		"data":      provsList2,
	})

	compTurns := []map[string]any{
		{"role": "user", "content": "E2E_HARD_RULE: preserve API contract forever."},
		{"role": "assistant", "content": strings.Repeat("Verbose step one analysis paragraph. ", 45)},
		{"role": "user", "content": strings.Repeat("Detailed spec clause beta. ", 45)},
		{"role": "assistant", "content": strings.Repeat("Verbose step two analysis output. ", 45)},
		{"role": "user", "content": "Recent follow up question."},
		{"role": "assistant", "content": "Short recent answer."},
		{"role": "user", "content": "Final recent check."},
	}
	compReq1 := map[string]any{
		"model":    "ds/deepseek-v3",
		"messages": compTurns,
	}
	rComp1 := g.Chat(t, tok, compReq1, nil)
	cpID1 := rComp1.Header.Get("X-Context-Checkpoint-Id")

	rNoComp := g.Chat(t, tok, compReq1, map[string]string{"X-No-Compress": "1"})

	// Poll /admin/api/tiered/ds/checkpoints until Stage 2 finishes (live defer delay is 1.5s)
	cpFullID := ""
	stage2Ready := false
	cpDeadline := time.Now().Add(7 * time.Second)
	var lastCPsRaw string
	for time.Now().Before(cpDeadline) {
		_, cpMap, rawCP := doAdm(http.MethodGet, "/admin/api/tiered/ds/checkpoints", nil)
		lastCPsRaw = rawCP
		if arr, _ := cpMap["checkpoints"].([]any); len(arr) > 0 {
			if c0, _ := arr[0].(map[string]any); c0 != nil {
				cpFullID = fmt.Sprint(c0["id"])
				if fmt.Sprint(c0["stage2_status"]) == "ready" {
					stage2Ready = true
					break
				}
			}
		}
		time.Sleep(150 * time.Millisecond)
	}

	compTurns2 := append(append([]map[string]any{}, compTurns...),
		map[string]any{"role": "assistant", "content": "Done."},
		map[string]any{"role": "user", "content": "Next turn after Stage 2."},
	)
	rComp2 := g.Chat(t, tok, map[string]any{
		"model":    "ds/deepseek-v3",
		"messages": compTurns2,
	}, nil)

	sDelCP, _, rawDelCP := doAdm(http.MethodDelete, "/admin/api/tiered/ds/checkpoints/"+cpFullID, nil)
	_, cpAfterDelMap, rawCPAfterDel := doAdm(http.MethodGet, "/admin/api/tiered/ds/checkpoints", nil)
	remainingCPs, _ := cpAfterDelMap["checkpoints"].([]any)

	rep.Check("11. 两阶段上下文压缩生效 (Stage1 -> X-No-Compress 绕过 -> Stage2 摘要升级 -> Checkpoint API 删除)",
		sPutCC == 200 &&
			rComp1.Status == 200 && rComp1.Header.Get("X-Context-Compressed") == "stage1" && cpID1 != "" &&
			rNoComp.Status == 200 && rNoComp.Header.Get("X-Context-Compressed") == "0" &&
			stage2Ready && cpFullID != "" &&
			rComp2.Status == 200 && rComp2.Header.Get("X-Context-Compressed") == "stage2" &&
			sDelCP == 200 && len(remainingCPs) == 0,
		"put=(%d,%s) r1=(%d,mode=%q,cp=%q) bypass=%q stage2=%v(%s) r2=(%d,mode=%q) del=(%d,%s) after=%s",
		sPutCC, rawPutCC, rComp1.Status, rComp1.Header.Get("X-Context-Compressed"), cpID1,
		rNoComp.Header.Get("X-Context-Compressed"), stage2Ready, lastCPsRaw,
		rComp2.Status, rComp2.Header.Get("X-Context-Compressed"), sDelCP, rawDelCP, rawCPAfterDel)
}

func TestG12StarterDedupAndAutoWarmup(t *testing.T) {
	t.Parallel()
	rep := newReport(t, "G12b-starter-warmup", "G12b Starter 缓存预热去重与自动预热",
		"验证 Starter 缓存预热的运行期去重（tools JSON 字段顺序差异、LCP 公共前缀合并）、达标后事件驱动即时自动预热（不依赖长周期轮询），以及后端故障恢复后自动重新预热。")

	var warmerReqs atomic.Int32
	t1 := &fakeTierBackend{id: "t1"}
	t1.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/get_server_info" {
			if t1.down.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"down"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model_path":"fake-t1"}`))
			return
		}
		if t1.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"down"}`))
			return
		}
		if strings.Contains(r.Header.Get("User-Agent"), "warmer") {
			warmerReqs.Add(1)
		}
		raw, _ := io.ReadAll(r.Body)
		var reqObj map[string]any
		_ = json.Unmarshal(raw, &reqObj)
		t1.mu.Lock()
		t1.reqs = append(t1.reqs, reqObj)
		t1.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-t1",
			"object":  "chat.completion",
			"created": 1795000000,
			"model":   "deepseek-v3",
			"choices": []any{map[string]any{
				"index":         0,
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": "[t1] ok"},
			}},
			"usage": map[string]any{
				"prompt_tokens":     1600,
				"completion_tokens": 1,
				"total_tokens":      1601,
				"prompt_tokens_details": map[string]any{
					"cached_tokens": 1200,
				},
			},
		})
	}))
	t.Cleanup(t1.srv.Close)

	adminAddr := freePort(t)
	cfgYAML := fmt.Sprintf(`
listen: {{LISTEN}}
mode: personal
admin:
  listen: %s
  session_ttl: 1h
providers:
  - name: ds
    target: local
    models: [deepseek-v3]
    tiered:
      mode: active
      heavy_miss_threshold: 10000
      health_interval_sec: 1
      zh_think_anchor: false
      backends:
        - id: t1
          url: %s
          tier: 1
          max_context_tokens: 200000
          max_safe_input: 180000
          promote_at: 180000
          speed_score: 100
      starter_cache:
        enabled: true
        canonicalize_tools: true
        min_tokens: 400
        max_tokens: 100000
        min_hits: 2
        max_entries: 32
        keepalive_sec: 240
        check_interval_sec: 60
        startup_delay_sec: 1
        entry_ttl_hours: 24
default_group: main
routing_groups:
  main:
    type: order
    members: [ds/deepseek-v3]
`, adminAddr, t1.srv.URL)

	g := startGateway(t, cfgYAML, nil)
	adminBase := "http://" + adminAddr
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if resp, err := http.Get(adminBase + "/admin/"); err == nil {
			resp.Body.Close()
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	pwCmd := exec.Command(gatehouse, "admin", "set-password", "--config", filepath.Join(g.Dir, "config.yaml"))
	pwCmd.Stdin = strings.NewReader("admin12345\n")
	if out, err := pwCmd.CombinedOutput(); err != nil {
		t.Fatalf("admin set-password: %v\n%s", err, out)
	}

	jar, _ := cookiejar.New(nil)
	admClient := &http.Client{Jar: jar}
	doAdm := func(method, path string, body any) (int, map[string]any, string) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, adminBase+path, rdr)
		req.Header.Set("X-Gatehouse-Admin", "1")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := admClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		return resp.StatusCode, m, string(raw)
	}
	if st, _, raw := doAdm(http.MethodPost, "/admin/api/login", map[string]string{"username": "admin", "password": "admin12345"}); st != 200 {
		t.Fatalf("admin login failed: %d %s", st, raw)
	}

	rawKeyOut := g.CLI(t, "apikey", "create", "--json", "--name", "e2e-starter-auto")
	var keyRes struct {
		Key string `json:"key"`
	}
	if idx := strings.Index(rawKeyOut, "{"); idx < 0 || json.Unmarshal([]byte(rawKeyOut[idx:]), &keyRes) != nil || keyRes.Key == "" {
		t.Fatalf("apikey create --json output: %s", rawKeyOut)
	}
	tok := keyRes.Key

	// Wait past startup_delay_sec=1 so the warmLoop enters its event-driven select loop (check_interval_sec=60).
	time.Sleep(1300 * time.Millisecond)

	// 1. Send two requests with the same long static prefix (>2048B), different dynamic tails,
	// and tools with different array order & JSON key order.
	staticPrefix := strings.Repeat("You are an automated verification agent operating inside precinct-gatehouse. Follow strict rules.\n", 36)
	rawReq1 := fmt.Sprintf(`{"model":"ds/deepseek-v3","messages":[{"role":"system","content":%q},{"role":"user","content":"run task 1"}],"tools":[{"type":"function","function":{"description":"run shell","name":"Bash"}},{"type":"function","function":{"description":"read file","name":"Read"}}]}`, staticPrefix+"\nWorkspace: /srv/repo-alpha\nSession: s-001")
	rawReq2 := fmt.Sprintf(`{"model":"ds/deepseek-v3","messages":[{"role":"system","content":%q},{"role":"user","content":"run task 2"}],"tools":[{"type":"function","function":{"name":"Read","description":"read file"}},{"type":"function","function":{"name":"Bash","description":"run shell"}}]}`, staticPrefix+"\nWorkspace: /srv/repo-beta\nSession: s-002")

	sendRawChat := func(rawBody string) int {
		req, _ := http.NewRequest(http.MethodPost, g.URL+"/chat/completions", strings.NewReader(rawBody))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "claude-code/2.0")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}
	st1 := sendRawChat(rawReq1)
	st2 := sendRawChat(rawReq2)

	// Poll up to 5s (far less than check_interval_sec=60) for event-driven auto-warmup to finish.
	autoWarmed := false
	var stArr []any
	var lastStRaw, lastTieredRaw string
	var totalWarms float64
	warmDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(warmDeadline) {
		_, stMap, rawSt := doAdm(http.MethodGet, "/admin/api/tiered/ds/starters", nil)
		_, tMap, rawT := doAdm(http.MethodGet, "/admin/api/tiered", nil)
		lastStRaw, lastTieredRaw = rawSt, rawT
		stArr, _ = stMap["starters"].([]any)
		if ps, _ := tMap["providers"].([]any); len(ps) > 0 {
			if p0, _ := ps[0].(map[string]any); p0 != nil {
				if sc, _ := p0["starter_cache"].(map[string]any); sc != nil {
					totalWarms, _ = sc["total_warms"].(float64)
				}
			}
		}
		if len(stArr) == 1 && totalWarms >= 1 && warmerReqs.Load() >= 1 {
			// last_warmed is omitted until the warm is recorded, and the starters
			// list is read before total_warms, so wait for the entry itself.
			if s0, _ := stArr[0].(map[string]any); s0 != nil && s0["last_warmed"] != nil && s0["last_warmed"] != "" {
				autoWarmed = true
				break
			}
		}
		time.Sleep(150 * time.Millisecond)
	}

	var s0Hits float64
	var s0Shrunk bool
	var s0Target string
	if len(stArr) == 1 {
		if s0, _ := stArr[0].(map[string]any); s0 != nil {
			s0Hits, _ = s0["hits"].(float64)
			s0Shrunk, _ = s0["lcp_shrunk"].(bool)
			s0Target = fmt.Sprint(s0["last_warm_target"])
		}
	}
	rep.Check("1. 乱序/不同键序 tools + 动态尾部请求合并去重为 1 条并做 LCP 收缩",
		st1 == 200 && st2 == 200 && len(stArr) == 1 && s0Hits == 2 && s0Shrunk,
		"st=(%d,%d) count=%d hits=%v shrunk=%v starters=%s", st1, st2, len(stArr), s0Hits, s0Shrunk, lastStRaw)

	rep.Check("2. 达标后无需手动调用 warm，5s 内事件驱动自动完成预热 (远小于 60s 轮询间隔)",
		autoWarmed && s0Target == "t1" && totalWarms >= 1 && warmerReqs.Load() >= 1,
		"autoWarmed=%v target=%q totalWarms=%v warmerReqs=%d tiered=%s",
		autoWarmed, s0Target, totalWarms, warmerReqs.Load(), lastTieredRaw)

	// 3. Backend goes down and recovers -> auto re-warm without waiting 60s poll
	warmsBeforeRecover := warmerReqs.Load()
	t1.down.Store(true)
	downDeadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(downDeadline) {
		_, tm, _ := doAdm(http.MethodGet, "/admin/api/tiered", nil)
		if ps, _ := tm["providers"].([]any); len(ps) > 0 {
			if p0, _ := ps[0].(map[string]any); p0 != nil {
				if bs, _ := p0["backends"].([]any); len(bs) > 0 {
					if b0, _ := bs[0].(map[string]any); b0 != nil && b0["healthy"] == false {
						break
					}
				}
			}
		}
		time.Sleep(150 * time.Millisecond)
	}

	t1.down.Store(false)
	rewarmed := false
	recoverDeadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(recoverDeadline) {
		if warmerReqs.Load() > warmsBeforeRecover {
			rewarmed = true
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	rep.Check("3. 后端 t1 故障恢复 healthy 后自动触发重新预热",
		rewarmed,
		"warmerReqs=%d->%d", warmsBeforeRecover, warmerReqs.Load())
}
