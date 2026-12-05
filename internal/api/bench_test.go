package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
)

// The benchmarks below measure the overhead the gateway adds to one request:
// auth → route → redact → provider → restore → meter → audit, with the
// upstream answered in memory (no sockets) so the numbers are the gateway's
// own cost. BenchmarkGatewayLoopback keeps a real loopback upstream for an
// end-to-end figure.

const benchNonStreamResp = `{"id":"c1","object":"chat.completion","created":1700000000,"model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"Sure, I can help with that. Here is a short answer that echoes nothing sensitive."},"finish_reason":"stop"}],"usage":{"prompt_tokens":120,"completion_tokens":20,"total_tokens":140}}`

func benchStreamResp() []byte {
	var b bytes.Buffer
	words := strings.Fields("Sure , I can help with that . Here is a short streamed answer that is split into many small deltas like a real model would emit them one token at a time")
	for _, w := range words {
		c, _ := json.Marshal(map[string]any{"id": "c1", "object": "chat.completion.chunk", "created": 1700000000, "model": "m1",
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": w + " "}}}})
		fmt.Fprintf(&b, "data: %s\n\n", c)
	}
	b.WriteString(`data: {"id":"c1","object":"chat.completion.chunk","created":1700000000,"model":"m1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n")
	b.WriteString(`data: {"id":"c1","object":"chat.completion.chunk","created":1700000000,"model":"m1","choices":[],"usage":{"prompt_tokens":120,"completion_tokens":32,"total_tokens":152}}` + "\n\n")
	b.WriteString("data: [DONE]\n\n")
	return b.Bytes()
}

// memUpstream answers provider calls in memory.
type memUpstream struct {
	stream []byte
}

func (m *memUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(r.Body)
	r.Body.Close()
	h := http.Header{}
	var out []byte
	if bytes.Contains(body, []byte(`"stream":true`)) {
		h.Set("Content-Type", "text/event-stream")
		out = m.stream
	} else {
		h.Set("Content-Type", "application/json")
		out = []byte(benchNonStreamResp)
	}
	return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(bytes.NewReader(out)), ContentLength: int64(len(out)), Request: r}, nil
}

type benchGateway struct {
	srv     *Server
	handler http.Handler
	token   string
}

// newBenchGateway starts a gateway with one provider "p" (model m1) whose
// target and redaction mode are given. upstreamURL "" answers in memory.
func newBenchGateway(b *testing.B, target, mode, upstreamURL string) *benchGateway {
	b.Helper()
	dir := b.TempDir()
	base := upstreamURL
	if base == "" {
		base = "http://upstream.invalid/v1"
	}
	raw := fmt.Sprintf(`
listen: 127.0.0.1:0
mode: personal
data_dir: %s
audit:
  dir: %s
providers:
  - name: p
    base_url: %s
    target: %s
    models: [m1]
default_group: main
routing_groups:
  main:
    members: [p/m1]
redaction:
  mode_by_target: { local: %s, external: %s }
`, dir, filepath.Join(dir, "audit"), base, target, mode, mode)
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		b.Fatal(err)
	}
	cfg, err := config.Parse([]byte(raw), cfgPath)
	if err != nil {
		b.Fatal(err)
	}
	srv, err := New(cfg, "bench", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { srv.Shutdown(context.Background()) })
	if upstreamURL == "" {
		srv.Live.Current().Reg.SetTransport("p", &memUpstream{stream: benchStreamResp()})
	}
	tok, _, err := srv.LocalToken()
	if err != nil {
		b.Fatal(err)
	}
	return &benchGateway{srv: srv, handler: srv.HTTP.Handler, token: tok}
}

// benchPrompt builds a chat request of roughly size bytes: a multi-turn
// conversation with code, prose and a sprinkling of PII (phones, emails, ID
// numbers, keys) like a real coding-agent prompt.
func benchPrompt(size int, stream bool) []byte {
	return benchConversation(size, stream, false)(0)
}

// benchConversation returns a request builder for iteration i. Every
// iteration ends with a new user message, as each turn of a real
// conversation does; the history before it repeats unless cold, in which
// case every message is new (a fresh conversation each time).
func benchConversation(size int, stream, cold bool) func(i int) []byte {
	para := []string{
		"请帮我检查一下这个函数的实现，联系人张伟，手机号 13812345678，邮箱 zhang.wei@example.com。",
		"func handle(w http.ResponseWriter, r *http.Request) { body, _ := io.ReadAll(r.Body); w.Write(body) }",
		"The deployment failed on host build-07 with exit status 2; see the log excerpt below for details.",
		"客户身份证号 110101199003074578，银行卡 6222020200112233445，请勿外传。",
		"export OPENAI_API_KEY=sk-proj-abcdefghijklmnopqrstuvwxyz0123456789ABCD and rerun the job.",
		"Lorem ipsum dolor sit amet, consectetur adipiscing elit, sed do eiusmod tempor incididunt ut labore.",
		"for i := 0; i < len(items); i++ { if items[i].ID == id { return items[i], nil } }",
		"会议纪要：下周一上午十点在三楼会议室讨论季度规划，请各位提前准备材料。",
	}
	var contents []string
	n := 0
	for turn := 0; n < size; turn++ {
		var sb strings.Builder
		for i := 0; i < 8 && sb.Len() < 2048; i++ {
			sb.WriteString(para[(turn+i)%len(para)])
			sb.WriteByte('\n')
		}
		contents = append(contents, sb.String())
		n += sb.Len()
	}
	if len(contents)%2 == 0 {
		contents = contents[:len(contents)-1] // the new message below is the user's turn
	}
	build := func(i int) []byte {
		msgs := []any{map[string]any{"role": "system", "content": "You are a helpful coding assistant."}}
		for t, c := range contents {
			role := "user"
			if t%2 == 1 {
				role = "assistant"
			}
			if cold {
				c = fmt.Sprintf("[%d] %s", i, c)
			}
			msgs = append(msgs, map[string]any{"role": role, "content": c})
		}
		msgs = append(msgs, map[string]any{"role": "assistant", "content": "好的，请继续。"})
		msgs = append(msgs, map[string]any{"role": "user", "content": fmt.Sprintf("第 %d 轮：继续，回电 1391234%04d。", i, i%10000)})
		req := map[string]any{"model": "p/m1", "messages": msgs}
		if stream {
			req["stream"] = true
		}
		out, _ := json.Marshal(req)
		return out
	}
	if cold {
		return build
	}
	// only the last message changes: build the prefix once and splice
	tmpl := build(0)
	last := bytes.LastIndex(tmpl, []byte(`{"content":"第 `))
	prefix := append([]byte(nil), tmpl[:last]...)
	return func(i int) []byte {
		full := build(i)
		return append(append([]byte(nil), prefix...), full[bytes.LastIndex(full, []byte(`{"content":"第 `)):]...)
	}
}

func (g *benchGateway) do(b *testing.B, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	g.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		b.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	return rec
}

func BenchmarkGatewayChat(b *testing.B) {
	cases := []struct {
		name   string
		target string
		mode   string
		stream bool
		size   int
		cold   bool
	}{
		{"nonstream/redact=off/small", "local", "off", false, 512, false},
		{"nonstream/redact=mask/small", "external", "mask", false, 512, false},
		{"stream/redact=off/small", "local", "off", true, 512, false},
		{"stream/redact=mask/small", "external", "mask", true, 512, false},
		{"nonstream/redact=off/64KiB", "local", "off", false, 64 << 10, false},
		{"nonstream/redact=mask/64KiB", "external", "mask", false, 64 << 10, false},
		{"nonstream/redact=mask/64KiB-cold", "external", "mask", false, 64 << 10, true},
		{"nonstream/redact=mask/1MiB", "external", "mask", false, 1 << 20, false},
		{"nonstream/redact=mask/1MiB-cold", "external", "mask", false, 1 << 20, true},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			g := newBenchGateway(b, c.target, c.mode, "")
			next := benchConversation(c.size, c.stream, c.cold)
			// requests are built up front so the timing is the gateway's alone
			const distinct = 64
			bodies := make([][]byte, distinct)
			for i := range bodies {
				bodies[i] = next(i + 1)
			}
			g.do(b, next(0)) // warm up
			if c.cold {
				// a cold body must not repeat within the run
				for len(bodies) < b.N {
					bodies = append(bodies, next(len(bodies)+1))
				}
			}
			b.SetBytes(int64(len(bodies[0])))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				g.do(b, bodies[i%len(bodies)])
			}
		})
	}
}

func BenchmarkGatewayChatParallel(b *testing.B) {
	for _, mode := range []string{"off", "mask"} {
		b.Run("redact="+mode, func(b *testing.B) {
			target := "local"
			if mode == "mask" {
				target = "external"
			}
			g := newBenchGateway(b, target, mode, "")
			body := benchPrompt(512, false)
			g.do(b, body)
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					g.do(b, body)
				}
			})
		})
	}
}

// BenchmarkGatewayLoopback sends requests over real loopback sockets: client
// → gateway → fake upstream.
func BenchmarkGatewayLoopback(b *testing.B) {
	stream := benchStreamResp()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte(`"stream":true`)) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Write(stream)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(benchNonStreamResp))
	}))
	b.Cleanup(up.Close)
	for _, c := range []struct {
		name   string
		stream bool
	}{{"nonstream", false}, {"stream", true}} {
		b.Run(c.name, func(b *testing.B) {
			g := newBenchGateway(b, "local", "off", up.URL+"/v1")
			ts := httptest.NewServer(g.handler)
			b.Cleanup(ts.Close)
			body := benchPrompt(512, c.stream)
			client := ts.Client()
			call := func() {
				req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", bytes.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+g.token)
				resp, err := client.Do(req)
				if err != nil {
					b.Fatal(err)
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 200 {
					b.Fatalf("status %d", resp.StatusCode)
				}
			}
			call()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				call()
			}
		})
	}
}

// BenchmarkGatewayLoopbackParallel is the loopback benchmark with many
// clients at once, as on a shared gateway: the provider client's idle
// connection pool decides whether upstream connections are reused.
func BenchmarkGatewayLoopbackParallel(b *testing.B) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(benchNonStreamResp))
	}))
	b.Cleanup(up.Close)
	g := newBenchGateway(b, "local", "off", up.URL+"/v1")
	ts := httptest.NewUnstartedServer(g.handler)
	ts.Start()
	b.Cleanup(ts.Close)
	body := benchPrompt(512, false)
	tr := &http.Transport{MaxIdleConnsPerHost: 64}
	b.Cleanup(tr.CloseIdleConnections)
	client := &http.Client{Transport: tr}
	var conns atomic.Int64
	up.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	b.ReportAllocs()
	b.SetParallelism(4) // 4×GOMAXPROCS concurrent clients
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+g.token)
			resp, err := client.Do(req)
			if err != nil {
				b.Error(err)
				return
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 {
				b.Errorf("status %d", resp.StatusCode)
				return
			}
		}
	})
	b.StopTimer()
	b.ReportMetric(float64(conns.Load())/float64(b.N), "upstream-conns/op")
}
