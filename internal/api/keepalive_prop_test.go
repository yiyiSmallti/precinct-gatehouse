package api

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
	"pgregory.net/rapid"
)

// Property tests for SSE keepalives and failover (P07 in
// docs/property-tests.md).

// TestProp_KeepaliveNeverCostsTheFailover: two providers in an ordered
// group; each answers a stream or fails with 503, after a delay that may
// outlast the keepalive start, and keepalives may be disabled. Whatever
// happens, the client of a streaming request gets the stream of the first
// provider that answers, and only that stream, ending in [DONE], also when
// keepalives already went out before the first provider failed (f4b39f0:
// once a keepalive was written, a failure ended the request instead of
// failing over); when every provider fails after keepalives began, the
// stream ends with an upstream_error event and [DONE]; with keepalives
// disabled none is sent (e4aaaf2); and the request log records the winner,
// or 502.
func TestProp_KeepaliveNeverCostsTheFailover(t *testing.T) {
	dir := t.TempDir()
	type behaviour struct {
		fail  bool
		delay time.Duration
	}
	var mu sync.Mutex
	plan := map[string]behaviour{}
	mk := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			mu.Lock()
			b := plan[name]
			mu.Unlock()
			select {
			case <-time.After(b.delay):
			case <-r.Context().Done():
				return
			}
			if b.fail {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, name+" overloaded")
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"from-%s\"}}]}\n\n", name)
			fmt.Fprintf(w, "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1,\"total_tokens\":4}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
	}
	p1, p2 := mk("p1"), mk("p2")
	defer p1.Close()
	defer p2.Close()
	cfgRaw := fmt.Sprintf(`
listen: 127.0.0.1:0
mode: personal
data_dir: %s
providers:
  - name: p1
    base_url: %s/v1
    target: local
    models: [m1]
  - name: p2
    base_url: %s/v1
    target: local
    models: [m2]
default_group: main
routing_groups:
  main:
    type: order
    members: [p1/m1, p2/m2]
`, dir, p1.URL, p2.URL)
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgRaw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte(cfgRaw), cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown(context.Background())
	tok, _, err := srv.LocalToken()
	if err != nil {
		t.Fatal(err)
	}

	rapid.Check(t, func(t *rapid.T) {
		delays := []time.Duration{0, 2 * time.Millisecond, 40 * time.Millisecond}
		b1 := behaviour{fail: rapid.Bool().Draw(t, "p1fails"), delay: rapid.SampledFrom(delays).Draw(t, "p1delay")}
		b2 := behaviour{fail: rapid.Bool().Draw(t, "p2fails"), delay: rapid.SampledFrom(delays).Draw(t, "p2delay")}
		keepalive := rapid.Bool().Draw(t, "keepalive")
		mu.Lock()
		plan["p1"], plan["p2"] = b1, b2
		mu.Unlock()
		if keepalive {
			srv.Pipeline.SSEKeepaliveInitDelay = 10 * time.Millisecond
			srv.Pipeline.SSEKeepaliveInterval = 5 * time.Millisecond
		} else {
			srv.Pipeline.SSEKeepaliveInitDelay = -1
			srv.Pipeline.SSEKeepaliveInterval = -1
		}
		// a failure puts a provider in cooldown; every case starts from healthy
		srv.Live.Current().Reg.MarkOK("p1/m1")
		srv.Live.Current().Reg.MarkOK("p2/m2")

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(`{"model":"main","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.HTTP.Handler.ServeHTTP(rec, req)
		body := rec.Body.String()
		id := rec.Header().Get("X-Gatehouse-Request-Id")
		var logStatus int
		var logModel string
		if err := srv.DB.QueryRow(`SELECT status, model FROM request_log WHERE request_id = ?`, id).Scan(&logStatus, &logModel); err != nil {
			t.Fatalf("request log for %q: %v", id, err)
		}
		ctx := fmt.Sprintf("p1 %+v, p2 %+v, keepalive %v: HTTP %d, log %d %s, body %q", b1, b2, keepalive, rec.Code, logStatus, logModel, body)
		if !keepalive && strings.Contains(body, ": keepalive") {
			t.Fatalf("keepalive disabled but sent: %s", ctx)
		}
		winner := ""
		switch {
		case !b1.fail:
			winner = "p1"
		case !b2.fail:
			winner = "p2"
		}
		if winner == "" {
			if logStatus != http.StatusBadGateway {
				t.Fatalf("every provider failed, logged %d: %s", logStatus, ctx)
			}
			if strings.Contains(body, ": keepalive") && (!strings.Contains(body, `"upstream_error"`) || !strings.HasSuffix(body, "data: [DONE]\n\n")) {
				t.Fatalf("every provider failed after keepalives: stream not ended with an error event: %s", ctx)
			}
			if !strings.Contains(body, ": keepalive") && rec.Code != http.StatusBadGateway {
				t.Fatalf("every provider failed: %s", ctx)
			}
			return
		}
		loser := map[string]string{"p1": "p2", "p2": "p1"}[winner]
		if rec.Code != http.StatusOK || !strings.Contains(body, "from-"+winner) || strings.Contains(body, "from-"+loser) || strings.Contains(body, "upstream_error") || !strings.HasSuffix(body, "data: [DONE]\n\n") {
			t.Fatalf("want the stream of %s only: %s", winner, ctx)
		}
		if logStatus != http.StatusOK || logModel != winner+"/m"+winner[1:] {
			t.Fatalf("request log does not record winner %s: %s", winner, ctx)
		}
	})
}
