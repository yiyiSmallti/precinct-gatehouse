package e2e

import (
	"bufio"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// Keep the upstream HTTP body open after the last SSE event so a real client
// can close at the protocol boundary before the gateway sees transport EOF.
func TestStreamCompletionAccounting(t *testing.T) {
	rep := newReport(t, "stream-completion", "流式结束与用量核对", "通过真实网关收发 SSE，按请求 ID 核对网关记录与客户端结果。")
	for _, tc := range []struct {
		name                                 string
		finish, usage, terminal, streamError bool
		status                               int
		code                                 string
	}{
		{"done_after_usage", true, true, true, false, 200, ""},
		{"done_without_finish", false, false, true, false, 200, ""},
		{"cancel_during_output", false, false, false, false, 499, "client_disconnected"},
		{"cancel_before_usage", true, false, false, false, 499, "client_disconnected"},
		{"cancel_after_usage_before_done", true, true, false, false, 499, "client_disconnected"},
		{"upstream_error_then_done", false, false, true, true, 502, "upstream_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const content = `data: {"choices":[{"index":0,"delta":{"content":"ok"}}]}`
			const finish = `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
			const usage = `data: {"choices":[],"usage":{"prompt_tokens":307,"completion_tokens":512,"total_tokens":819}}`
			events := []string{content}
			if tc.finish {
				events = append(events, finish)
			}
			if tc.usage {
				events = append(events, usage)
			}
			if tc.streamError {
				events = append(events, `data: {"error":{"message":"provider error"}}`)
			}
			if tc.terminal {
				events = append(events, "data: [DONE]")
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, strings.Join(events, "\n\n")+"\n\n")
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
				case <-time.After(5 * time.Second):
				}
			}))
			t.Cleanup(upstream.Close)
			g := startGateway(t, fmt.Sprintf(g7Config, "", upstream.URL+"/v1"), nil)
			req, err := http.NewRequest(http.MethodPost, g.URL+"/chat/completions", strings.NewReader(`{"model":"p/model-a","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hello"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-API-Key", g.Token)
			resp, err := (&http.Client{Timeout: 8 * time.Second}).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			id := resp.Header.Get("X-Gatehouse-Request-Id")
			if resp.StatusCode != 200 || id == "" {
				t.Fatalf("unexpected response %d", resp.StatusCode)
			}
			scanner := bufio.NewScanner(resp.Body)
			for _, want := range events {
				if !scanner.Scan() || scanner.Text() != want {
					t.Fatalf("missing expected SSE data, error %v", scanner.Err())
				}
				if !scanner.Scan() || scanner.Text() != "" {
					t.Fatal("missing SSE event boundary")
				}
			}
			resp.Body.Close()
			db, err := sql.Open("sqlite", "file:"+filepath.Join(g.Dir, "gatehouse.db")+"?mode=ro&_pragma=busy_timeout(2000)")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var status, input, output int
			var code string
			deadline := time.Now().Add(3 * time.Second)
			for {
				err = db.QueryRow("SELECT status,error_code,prompt_tokens,completion_tokens FROM request_log WHERE request_id=?", id).Scan(&status, &code, &input, &output)
				if err != sql.ErrNoRows || time.Now().After(deadline) {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if err != nil {
				t.Fatal(err)
			}
			ok := status == tc.status && code == tc.code && (!tc.usage || input == 307 && output == 512)
			rep.Check(tc.name, ok, "status=%d code=%s input=%d output=%d", status, code, input, output)
			if !ok {
				t.Fail()
			}
		})
	}
}
