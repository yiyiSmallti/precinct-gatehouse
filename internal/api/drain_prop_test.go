package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// Property tests for the update cutover (U05 in docs/property-tests.md).

// TestProp_DrainingAdmitsNothingNew: across any sequence of admission
// toggles, new requests and requests held open upstream, a request that
// arrives while the gateway drains for an update restart is refused with
// 503 service_restarting and Retry-After, one that arrives otherwise is
// admitted, and while draining the in-flight count never grows, so the
// updater's drain wait cannot be outrun (a5ea1a1).
func TestProp_DrainingAdmitsNothingNew(t *testing.T) {
	var mu sync.Mutex
	hold := make(chan struct{})
	holdNext := false // the next upstream call blocks until released
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		h, wait := hold, holdNext
		holdNext = false
		mu.Unlock()
		if wait {
			<-h
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"1","object":"chat.completion","model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer up.Close()
	srv, tok := newMidStreamTestServer(t, up.URL, 1)
	srv.Pipeline.SSEKeepaliveInitDelay = -1
	srv.Pipeline.SSEKeepaliveInterval = -1

	send := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(`{"model":"p/m1","messages":[{"role":"user","content":"hi"}]}`)))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.HTTP.Handler.ServeHTTP(rec, req)
		return rec
	}
	rapid.Check(t, func(t *rapid.T) {
		draining := false
		srv.SetDraining(false)
		var wg sync.WaitGroup
		release := func() {
			mu.Lock()
			close(hold)
			hold = make(chan struct{})
			mu.Unlock()
			wg.Wait()
		}
		defer release()
		ceiling := int64(-1)
		steps := rapid.IntRange(1, 12).Draw(t, "steps")
		for i := 0; i < steps; i++ {
			switch op := rapid.SampledFrom([]string{"toggle", "request", "request", "hold", "release"}).Draw(t, "op"); op {
			case "toggle":
				draining = !draining
				srv.SetDraining(draining)
				ceiling = -1
				if draining {
					ceiling = srv.Inflight()
				}
			case "request":
				rec := send()
				refused := rec.Code == http.StatusServiceUnavailable && strings.Contains(rec.Body.String(), "service_restarting")
				if refused != draining {
					t.Fatalf("step %d: draining=%v but request got %d %s", i, draining, rec.Code, rec.Body.String())
				}
				if refused && rec.Header().Get("Retry-After") == "" {
					t.Fatalf("step %d: refusal without Retry-After", i)
				}
			case "hold":
				if draining {
					continue
				}
				before := srv.Inflight()
				mu.Lock()
				holdNext = true
				mu.Unlock()
				wg.Add(1)
				go func() { defer wg.Done(); _ = send() }()
				deadline := time.Now().Add(5 * time.Second)
				consumed := func() bool { mu.Lock(); defer mu.Unlock(); return !holdNext }
				for !(srv.Inflight() > before && consumed()) && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
				if srv.Inflight() <= before || !consumed() {
					t.Fatalf("step %d: held request never reached upstream while counted in flight", i)
				}
			case "release":
				release()
			}
			if ceiling >= 0 && srv.Inflight() > ceiling {
				t.Fatalf("step %d: in-flight grew to %d while draining (was %d)", i, srv.Inflight(), ceiling)
			}
		}
		release()
		srv.SetDraining(false)
		if n := srv.Inflight(); n != 0 {
			t.Fatalf("in-flight %d after every request finished", n)
		}
	})
}

// TestProp_HealthzAcksOnlyItsOwnBootNonce: /healthz returns the boot ack
// only to a probe carrying this process's own boot nonce, so the supervisor
// can tell the child it launched from a stray instance on the same port
// (f02f555).
func TestProp_HealthzAcksOnlyItsOwnBootNonce(t *testing.T) {
	old, had := os.LookupEnv("GATEHOUSE_BOOT_NONCE")
	defer func() {
		if had {
			os.Setenv("GATEHOUSE_BOOT_NONCE", old)
		} else {
			os.Unsetenv("GATEHOUSE_BOOT_NONCE")
		}
	}()
	srv, _ := newMidStreamTestServer(t, "http://127.0.0.1:1", 1)
	rapid.Check(t, func(t *rapid.T) {
		nonce := rapid.StringMatching(`[0-9a-f]{0,12}`).Draw(t, "nonce")
		probe := rapid.SampledFrom([]string{"", nonce, nonce + "0", strings.ToUpper(nonce), "deadbeef"}).Draw(t, "probe")
		os.Setenv("GATEHOUSE_BOOT_NONCE", nonce)
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		if probe != "" {
			req.Header.Set("X-Gatehouse-Boot-Probe", probe)
		}
		rec := httptest.NewRecorder()
		srv.HTTP.Handler.ServeHTTP(rec, req)
		ack := rec.Header().Get("X-Gatehouse-Boot-Ack")
		want := ""
		if nonce != "" && probe == nonce {
			sum := sha256.Sum256([]byte("gatehouse-boot-ack:" + nonce))
			want = hex.EncodeToString(sum[:])
		}
		if ack != want {
			t.Fatalf("nonce %q probe %q: ack %q, want %q", nonce, probe, ack, want)
		}
	})
}
