package e2e

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// The warmer must observe the same successful streams as the usage ledger,
// even when the client closes before the upstream finishes its HTTP body.
func TestStreamStarterCompletion(t *testing.T) {
	rep := newReport(t, "stream-starter", "流式请求与自动预热", "分层路由只采集已成功的系统前缀，验证真实客户端在结束标记处关闭连接的行为。")
	const privateTail = "private-follow-up"
	warmed := make(chan []byte, 8)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/get_server_info" {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"model_path":"m"}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(r.UserAgent(), "warmer") {
			warmed <- body
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1024,"completion_tokens":1}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"answer\"}}]}\n\n")
		if bytes.Contains(body, []byte("upstream-error")) {
			io.WriteString(w, "data: {\"error\":{\"message\":\"bad\"}}\n\n")
		}
		if !bytes.Contains(body, []byte("cancel-early")) {
			io.WriteString(w, "data: [DONE]\n\n")
		}
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(8 * time.Second):
		}
	}))
	t.Cleanup(upstream.Close)
	cfg := fmt.Sprintf(`
listen: {{LISTEN}}
mode: personal
providers:
  - name: ds
    target: local
    models: [m]
    tiered:
      mode: active
      health_interval_sec: 1
      backends:
        - id: local
          url: %s
          tier: 1
          max_context_tokens: 131072
          max_safe_input: 131072
          promote_at: 131072
      starter_cache:
        enabled: true
        min_tokens: 128
        min_hits: 2
        startup_delay_sec: 1
        check_interval_sec: 60
        persist_path: {{DIR}}/starters.json
default_group: main
routing_groups:
  main:
    members: [ds/m]
`, upstream.URL)
	g := startGateway(t, cfg, nil)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(g.Dir, "gatehouse.db")+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sys := strings.Repeat("Write a concise explanation of each technical term. ", 80)
	call := func(label string, want int) {
		t.Helper()
		body := fmt.Sprintf(`{"model":"ds/m","stream":true,"messages":[{"role":"system","content":%q},{"role":"user","content":%q}]}`, sys, privateTail+label)
		req, err := http.NewRequest(http.MethodPost, g.URL+"/chat/completions", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-API-Key", g.Token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("gateway HTTP %d", resp.StatusCode)
		}
		scan := bufio.NewScanner(resp.Body)
		reached := false
		for scan.Scan() {
			if (label == "cancel-early" && strings.Contains(scan.Text(), "answer")) || scan.Text() == "data: [DONE]" {
				reached = true
				break
			}
		}
		resp.Body.Close()
		if !reached {
			t.Fatal("no stream event")
		}
		var status int
		deadline := time.Now().Add(3 * time.Second)
		for {
			err = db.QueryRow("SELECT status FROM request_log WHERE request_id=?", resp.Header.Get("X-Gatehouse-Request-Id")).Scan(&status)
			if err != sql.ErrNoRows || time.Now().After(deadline) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err != nil {
			t.Fatal(err)
		}
		rep.Check(label, status == want, "status=%d", status)
	}
	call("cancel-early", 499)
	call("upstream-error", 502)
	call("success-1", 200)
	call("success-2", 200)
	select {
	case payload := <-warmed:
		rep.Check("只预热系统前缀", !bytes.Contains(payload, []byte(privateTail)) && bytes.Contains(payload, []byte(sys)), "size=%d", len(payload))
	case <-time.After(4 * time.Second):
		t.Fatal("two completed streams did not trigger warmup")
	}
	// Let the initial warm finish and publish its own snapshot. A later
	// exact match must persist even if no further warm-up is necessary.
	path := filepath.Join(g.Dir, "starters.json")
	deadline := time.Now().Add(4 * time.Second)
	for {
		data, readErr := os.ReadFile(path)
		var saved []struct {
			Hits           int
			LastWarmPrompt int `json:"last_warm_prompt"`
		}
		if readErr == nil && json.Unmarshal(data, &saved) == nil &&
			len(saved) == 1 && saved[0].Hits == 2 && saved[0].LastWarmPrompt == 1024 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("missing snapshot of two successful streams after warm-up")
		}
		time.Sleep(10 * time.Millisecond)
	}
	call("success-3", 200)
	g.Stop()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var entries []struct{ Hits int }
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatal(err)
	}
	rep.Check("三次有效请求均已保存，取消和错误不计入，无重复预热", len(entries) == 1 && entries[0].Hits == 3 && len(warmed) == 0 && !bytes.Contains(raw, []byte(privateTail)), "entries=%v extra_warmups=%d", entries, len(warmed))
}
