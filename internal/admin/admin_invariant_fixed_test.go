package admin

// 隐式不变量审查（区域 gatehouse-tiered-admin）——admin 包原反例测试（CEX-A1/A2/A3），
// 修复后转为普通测试。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func invWrongLogin(srv http.Handler, remote string, hdr map[string]string) int {
	req := httptest.NewRequest(http.MethodPost, "/admin/api/login", strings.NewReader(`{"username":"admin","password":"wrong"}`))
	req.RemoteAddr = remote
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec.Code
}

// CEX-A1（INV-A-06）：同一真实客户端经“追加式”反向代理（nginx 常见配置
// proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for，即“客户端自带值, 真实IP”）
// 连续失败 maxFails(5) 次后应被锁定（429）。clientIP 取 XFF 的最左项（客户端可控），
// 攻击者每次换一个伪造值即可无限尝试。
func TestInvariantCEX_LockoutBypassViaForwardedFor(t *testing.T) {
	srv, _ := invServer(t)
	const realClient = "203.0.113.7"
	codes := map[int]int{}
	for i := 0; i < 12; i++ {
		spoof := fmt.Sprintf("198.51.100.%d", i)
		codes[invWrongLogin(srv, "127.0.0.1:40000", map[string]string{"X-Forwarded-For": spoof + ", " + realClient})]++
	}
	if codes[http.StatusTooManyRequests] == 0 {
		t.Fatalf("12 failed logins from the same real client %s through an appending proxy were never locked out: %v (want 429 after %d)", realClient, codes, maxFails)
	}
}

// CEX-A2（INV-A-07）：锁定阈值是“每 IP 每分钟最多评估 maxFails 次错误口令”。
// login 中 isLocked 检查与 recordFail 之间隔着一次 PBKDF2（600k 次迭代），check-then-act 非原子，
// 并发请求全部在任何一次 recordFail 之前通过检查。
func TestInvariantCEX_LockoutCheckThenActRace(t *testing.T) {
	srv, _ := invServer(t)
	const n = 24
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[int]int{}
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			c := invWrongLogin(srv, "192.0.2.10:5555", nil)
			mu.Lock()
			codes[c]++
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()
	if codes[http.StatusUnauthorized] > maxFails {
		t.Fatalf("%d concurrent wrong-password attempts from one IP: %d were evaluated (401), want <= %d; codes=%v",
			n, codes[http.StatusUnauthorized], maxFails, codes)
	}
}

// CEX-A3（INV-A-04 的细化）：GET /admin/api/config -> 原样 PUT providers 段，配置应不变。
// extra_body 中超过 2^53 的整数经 json.Unmarshal 进 map[string]any 变成 float64，精度丢失，
// 写回 YAML 后上游请求体里的数值被悄悄改变。
func TestInvariantCEX_ExtraBodyBigIntLostOnRoundTrip(t *testing.T) {
	y := strings.Replace(invRichYAML, "seed: 42", "seed: 9007199254740993", 1)
	srv, tok := invLiveServer(t, y)
	_, got := invDo(t, srv, tok, http.MethodGet, "/admin/api/config", nil)
	var hash string
	_ = json.Unmarshal(got["hash"], &hash)
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(got["raw"], &raw)
	if !strings.Contains(string(raw["providers"]), "9007199254740993") {
		t.Fatalf("precondition: GET should expose exact value, got %s", raw["providers"])
	}
	code, res := invDo(t, srv, tok, http.MethodPut, "/admin/api/config/sections", map[string]any{
		"base_hash": hash, "sections": map[string]json.RawMessage{"providers": raw["providers"]},
	})
	if code != 200 {
		t.Fatalf("PUT -> %d %v", code, res)
	}
	_, yr := invDo(t, srv, tok, http.MethodGet, "/admin/api/config/yaml", nil)
	var after string
	_ = json.Unmarshal(yr["yaml"], &after)
	if !strings.Contains(after, "9007199254740993") {
		i := strings.Index(after, "seed")
		t.Fatalf("unchanged GET->PUT altered extra_body.seed: want 9007199254740993, written YAML has %q", after[i:i+40])
	}
}

// 补充：修复 CEX-A2 后（按 IP 串行化口令评估），同一 IP 的并发正确登录仍全部成功，不会被误锁。
func TestLockoutSerializationKeepsConcurrentValidLogins(t *testing.T) {
	srv, _ := invServer(t)
	const n = 8
	var wg sync.WaitGroup
	codes := make(chan int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, _ := invLogin(t, srv, "192.0.2.20:5555", "")
			codes <- c
		}()
	}
	wg.Wait()
	close(codes)
	for c := range codes {
		if c != http.StatusOK {
			t.Fatalf("concurrent valid login from one IP got %d, want 200", c)
		}
	}
}
