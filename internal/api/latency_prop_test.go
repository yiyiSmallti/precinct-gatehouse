package api

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/quick"
	"time"
)

// TestProp_LatencyExcludesUpload: for every protocol and any upload time,
// latency_ms and ttft_ms are measured from the end of the request body read,
// so with an instant upstream latency_ms stays below body_read_ms and
// ttft_ms <= latency_ms (#22 8d95211, #24 226c64a: latency_ms included the
// client's upload). Few cases: each one waits for a real slow upload.
func TestProp_LatencyExcludesUpload(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte(`"stream":true`)) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"model\":\"m1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"model\":\"m1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1,\"total_tokens\":4}}\n\ndata: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`)
	}))
	defer up.Close()
	srv, tok := newMidStreamTestServer(t, up.URL, 0)
	srv.Pipeline.SSEKeepaliveInitDelay = -1
	srv.Pipeline.SSEKeepaliveInterval = -1

	cases := []struct{ path, body string }{
		{"/v1/chat/completions", `{"model":"p/m1","stream":true,"messages":[{"role":"user","content":"hello upload"}]}`},
		{"/v1/chat/completions", `{"model":"p/m1","stream":false,"messages":[{"role":"user","content":"hello upload"}]}`},
		{"/v1/responses", `{"model":"p/m1","stream":true,"input":"hello upload"}`},
		{"/v1/messages", `{"model":"p/m1","stream":true,"max_tokens":8,"messages":[{"role":"user","content":"hello upload"}]}`},
	}
	prop := func(which uint8, delayStep uint8, split uint8) bool {
		c := cases[int(which)%len(cases)]
		delay := time.Duration(40+int(delayStep)%50) * time.Millisecond
		payload := []byte(c.body)
		req, _ := http.NewRequest(http.MethodPost, "http://gatehouse.local"+c.path,
			newSlowSplitBodyReader(context.Background(), payload, 1+int(split)%(len(payload)-1), delay, nil))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.HTTP.Handler.ServeHTTP(rec, req)
		var status int
		var ttft, bodyRead, lat int64
		if err := srv.DB.QueryRow(`SELECT status, ttft_ms, body_read_ms, latency_ms FROM request_log ORDER BY id DESC LIMIT 1`).Scan(&status, &ttft, &bodyRead, &lat); err != nil {
			t.Fatalf("request_log: %v", err)
		}
		ok := rec.Code == http.StatusOK && status == http.StatusOK &&
			bodyRead >= delay.Milliseconds()-5 && lat < bodyRead && ttft <= lat
		if !ok {
			t.Logf("%s %s upload %v: http %d, logged status=%d body_read_ms=%d latency_ms=%d ttft_ms=%d", c.path, c.body, delay, rec.Code, status, bodyRead, lat, ttft)
		}
		return ok
	}
	if err := quick.Check(prop, &quick.Config{MaxCount: 8}); err != nil {
		t.Fatal(err)
	}
}
