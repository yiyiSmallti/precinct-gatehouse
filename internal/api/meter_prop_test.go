package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/audit"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/meter"
	"pgregory.net/rapid"
)

// Property tests for metering and auditing of provider calls (P08/P09 in
// docs/property-tests.md).

type meterCapture struct {
	mu   sync.Mutex
	recs []meter.Record
}

func (c *meterCapture) Export(r meter.Record) { c.mu.Lock(); c.recs = append(c.recs, r); c.mu.Unlock() }
func (c *meterCapture) of(id string) []meter.Record {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []meter.Record
	for _, r := range c.recs {
		if r.RequestID == id {
			out = append(out, r)
		}
	}
	return out
}

type auditCapture struct {
	mu   sync.Mutex
	recs []audit.Record
}

func (c *auditCapture) Write(r audit.Record) error {
	c.mu.Lock()
	c.recs = append(c.recs, r)
	c.mu.Unlock()
	return nil
}
func (c *auditCapture) of(id string) []audit.Record {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []audit.Record
	for _, r := range c.recs {
		if r.RequestID == id {
			out = append(out, r)
		}
	}
	return out
}

const upstreamSecret = "UPSTREAM-BODY-7f3a"

// TestProp_EveryProviderCallIsMeteredAndAuditedWithoutUpstreamBodies: each
// provider call is metered exactly once whatever happens to it: a 200 whose
// body breaks off while it is read (a243a08) and a stream cut after it began
// (dcf96e8) are metered and audited as failures, with the usage seen so far;
// an upstream that answers nothing, also when the caller's deadline passes
// first, gives 502 (9347339); and an upstream error
// body never reaches the audit record or a gateway error message (0924490).
func TestProp_EveryProviderCallIsMeteredAndAuditedWithoutUpstreamBodies(t *testing.T) {
	var mu sync.Mutex
	outcome := "ok"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqBody, _ := io.ReadAll(r.Body)
		mu.Lock()
		o := outcome
		mu.Unlock()
		if o == "ok" && bytes.Contains(reqBody, []byte(`"stream":true`)) {
			o = "streamOK"
		}
		const chunk = `data: {"id":"1","object":"chat.completion.chunk","model":"m1","choices":[{"index":0,"delta":{"content":"hel"}}],"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}` + "\n\n"
		switch o {
		case "ok":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"1","object":"chat.completion","model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}`)
		case "streamOK":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, chunk+"data: [DONE]\n\n")
		case "err500", "err503", "err400":
			code := map[string]int{"err500": 500, "err503": 503, "err400": 400}[o]
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_, _ = fmt.Fprintf(w, `{"error":{"message":"%s internal detail"}}`, upstreamSecret)
		case "deadline":
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		case "cutBody", "cutStream", "noResponse":
			conn, buf, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			switch o {
			case "cutBody":
				body := `{"id":"1","object":"chat.completion","model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"`
				fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body)+200, body)
			case "cutStream":
				fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", len(chunk), chunk)
			}
			_ = buf.Flush()
		}
	}))
	defer up.Close()
	srv, tok := newMidStreamTestServer(t, up.URL, 1)
	srv.Pipeline.SSEKeepaliveInitDelay = -1
	srv.Pipeline.SSEKeepaliveInterval = -1
	mc := &meterCapture{}
	srv.Pipeline.Meter.AddExporter(mc)
	ac := &auditCapture{}
	srv.Pipeline.Audit = ac

	rapid.Check(t, func(t *rapid.T) {
		o := rapid.SampledFrom([]string{"ok", "streamOK", "err500", "err503", "err400", "cutBody", "cutStream", "noResponse", "deadline"}).Draw(t, "upstream")
		mu.Lock()
		outcome = o
		mu.Unlock()
		stream := o == "streamOK" || o == "cutStream"
		if !stream && o != "cutBody" {
			stream = rapid.Bool().Draw(t, "clientStream")
		}
		body := fmt.Sprintf(`{"model":"p/m1","stream":%v,"messages":[{"role":"user","content":"hi"}]}`, stream)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		if o == "deadline" {
			// the caller's deadline passes while the provider has not answered
			ctx, cancel := context.WithTimeout(req.Context(), 30*time.Millisecond)
			defer cancel()
			req = req.WithContext(ctx)
		}
		rec := httptest.NewRecorder()
		srv.HTTP.Handler.ServeHTTP(rec, req)
		id := rec.Header().Get("X-Gatehouse-Request-Id")
		if id == "" {
			t.Fatalf("%s: no request id (HTTP %d %s)", o, rec.Code, rec.Body.String())
		}
		ms := mc.of(id)
		if len(ms) != 1 {
			t.Fatalf("%s (stream=%v): %d meter records for one provider call: %+v", o, stream, len(ms), ms)
		}
		success := o == "ok" || o == "streamOK"
		if (ms[0].Status == http.StatusOK) != success {
			t.Fatalf("%s: metered with status %d", o, ms[0].Status)
		}
		if o == "cutStream" && (ms[0].PromptTokens != 7 || ms[0].CompletionTokens != 2) {
			t.Fatalf("cut stream metered %d/%d tokens, want the 7/2 already reported", ms[0].PromptTokens, ms[0].CompletionTokens)
		}
		if (o == "noResponse" || o == "deadline") && !stream && rec.Code != http.StatusBadGateway {
			t.Fatalf("no upstream response: client got %d %s", rec.Code, rec.Body.String())
		}
		as := ac.of(id)
		if len(as) != 1 {
			t.Fatalf("%s: %d audit records", o, len(as))
		}
		if (as[0].Status == http.StatusOK) != success {
			t.Fatalf("%s: audited with status %d", o, as[0].Status)
		}
		raw, _ := json.Marshal(as[0])
		if strings.Contains(string(raw), upstreamSecret) {
			t.Fatalf("%s: audit record carries the upstream body: %s", o, raw)
		}
		// a provider's own 4xx answer is relayed as is; anything the gateway
		// writes itself must not quote the upstream body
		if o != "err400" && strings.Contains(rec.Body.String(), upstreamSecret) {
			t.Fatalf("%s: gateway error quotes the upstream body: %s", o, rec.Body.String())
		}
		if stream && success {
			sc := bufio.NewScanner(strings.NewReader(rec.Body.String()))
			done := false
			for sc.Scan() {
				done = done || sc.Text() == "data: [DONE]"
			}
			if !done {
				t.Fatalf("%s: stream did not finish: %s", o, rec.Body.String())
			}
		}
	})
}
