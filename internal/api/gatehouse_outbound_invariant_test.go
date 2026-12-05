package api

// 不变量（gatehouse-core）：INV-P1 出站请求不含注入的敏感原值（三种入口协议）；
// INV-P2 fail-closed：必需检测器缺失 / 检测器出错时，需要脱敏的请求被拒绝且上游收不到请求；
// INV-P3 回填只在本会话桶内生效。清单见 invariants/gatehouse-core.md。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
)

type outboundEnv struct {
	srv    *Server
	tok    string
	mu     sync.Mutex
	bodies [][]byte
	reply  func(body []byte) string // 上游回复的 assistant content
	usage  map[string]any           // 上游回复的 usage（nil 用默认值）
}

func (e *outboundEnv) take() [][]byte {
	e.mu.Lock()
	defer e.mu.Unlock()
	b := e.bodies
	e.bodies = nil
	return b
}

func newOutboundEnv(t *testing.T, redactionYAML string) *outboundEnv {
	t.Helper()
	env := &outboundEnv{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		env.mu.Lock()
		env.bodies = append(env.bodies, b)
		reply := env.reply
		usage := env.usage
		env.mu.Unlock()
		if usage == nil {
			usage = map[string]any{"prompt_tokens": 10, "completion_tokens": 2, "total_tokens": 12}
		}
		content := "ok"
		if reply != nil {
			content = reply(b)
		}
		resp := map[string]any{"id": "c1", "object": "chat.completion", "choices": []any{map[string]any{"index": 0,
			"message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}},
			"usage": usage}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(up.Close)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	raw := fmt.Sprintf(`
listen: 127.0.0.1:0
mode: personal
data_dir: %s
providers:
  - name: ext
    base_url: %s/v1
    target: external
    models: [m1]
default_group: main
routing_groups:
  main:
    members: [ext/m1]
redaction:
  mode_by_target: { local: audit, external: mask }
  terms: [ZephyrCorp]
%s`, dir, up.URL, redactionYAML)
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte(raw), cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Shutdown(context.Background()) })
	tok, _, err := srv.LocalToken()
	if err != nil {
		t.Fatal(err)
	}
	env.srv, env.tok = srv, tok
	return env
}

func (e *outboundEnv) post(t *testing.T, path string, body any, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	payload, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, "http://gatehouse.local"+path, bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+e.tok)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.srv.HTTP.Handler.ServeHTTP(rec, req)
	return rec
}

func obPhone(r *rand.Rand) string {
	b := []byte{'1', byte('3' + r.Intn(7))}
	for i := 0; i < 9; i++ {
		b = append(b, byte('0'+r.Intn(10)))
	}
	return string(b)
}

func obEmail(r *rand.Rand) string {
	const al = "abcdefghijklmnopqrstuvwxyz"
	var b strings.Builder
	for i := 0; i < 6; i++ {
		b.WriteByte(al[r.Intn(26)])
	}
	return b.String() + "@" + "example.com"
}

func obSecret(r *rand.Rand) string {
	switch r.Intn(3) {
	case 0:
		return obPhone(r)
	case 1:
		return obEmail(r)
	}
	return "ZephyrCorp"
}

// slot 是请求里一个会被脱敏覆盖的位置：给定秘密值，返回一个（入口路径, 请求体）。
type slot struct {
	name string
	path string
	make func(v string) map[string]any
}

func wrap(v string) string { return "前文 " + v + " 后文" }

var coveredSlots = []slot{
	{"chat/system", "/v1/chat/completions", func(v string) map[string]any {
		return map[string]any{"model": "main", "messages": []any{map[string]any{"role": "system", "content": wrap(v)}, map[string]any{"role": "user", "content": "hi"}}}
	}},
	{"chat/user-string", "/v1/chat/completions", func(v string) map[string]any {
		return map[string]any{"model": "main", "messages": []any{map[string]any{"role": "user", "content": wrap(v)}}}
	}},
	{"chat/user-text-part", "/v1/chat/completions", func(v string) map[string]any {
		return map[string]any{"model": "main", "messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": wrap(v)}}}}}
	}},
	{"chat/assistant+tool", "/v1/chat/completions", func(v string) map[string]any {
		args, _ := json.Marshal(map[string]any{"to": v, "note": wrap(v), "n": 1})
		return map[string]any{"model": "main", "messages": []any{
			map[string]any{"role": "user", "content": "go"},
			map[string]any{"role": "assistant", "content": wrap(v), "tool_calls": []any{map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": "send", "arguments": string(args)}}}},
			map[string]any{"role": "tool", "tool_call_id": "c1", "content": wrap(v)},
			map[string]any{"role": "user", "content": "next"},
		}}
	}},
	{"chat/tool-schema", "/v1/chat/completions", func(v string) map[string]any {
		return map[string]any{"model": "main", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
			"tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "f", "description": wrap(v),
				"parameters": map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string", "description": wrap(v), "examples": []any{v}, "default": v}}}}}}}
	}},
	{"anthropic/system+blocks", "/v1/messages", func(v string) map[string]any {
		return map[string]any{"model": "main", "max_tokens": 16, "system": []any{map[string]any{"type": "text", "text": wrap(v)}},
			"messages": []any{
				map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": wrap(v)}}},
				map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": wrap(v)}, map[string]any{"type": "tool_use", "id": "tu1", "name": "send", "input": map[string]any{"to": v}}}},
				map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "tu1", "content": wrap(v)}, map[string]any{"type": "text", "text": "ok"}}},
			},
			"tools": []any{map[string]any{"name": "send", "description": wrap(v), "input_schema": map[string]any{"type": "object", "properties": map[string]any{"to": map[string]any{"type": "string", "description": wrap(v)}}}}}}
	}},
	{"responses/items", "/v1/responses", func(v string) map[string]any {
		return map[string]any{"model": "main", "instructions": wrap(v), "input": []any{
			map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": wrap(v)}}},
			map[string]any{"type": "function_call", "call_id": "fc1", "name": "send", "arguments": fmt.Sprintf(`{"to":%q}`, v)},
			map[string]any{"type": "function_call_output", "call_id": "fc1", "output": wrap(v)},
			map[string]any{"type": "message", "role": "user", "content": "继续"},
		}, "tools": []any{map[string]any{"type": "function", "name": "send", "description": wrap(v), "parameters": map[string]any{"type": "object"}}}}
	}},
}

// INV-P1：在被覆盖的位置随机注入敏感值，上游收到的请求体里不含原值。
func TestInvOutboundNoRawValueCoveredSlots(t *testing.T) {
	env := newOutboundEnv(t, "")
	r := rand.New(rand.NewSource(42))
	for it := 0; it < 300; it++ {
		sl := coveredSlots[r.Intn(len(coveredSlots))]
		v := obSecret(r)
		rec := env.post(t, sl.path, sl.make(v), nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", sl.name, rec.Code, rec.Body.String())
		}
		bodies := env.take()
		if len(bodies) == 0 {
			t.Fatalf("%s: upstream not called", sl.name)
		}
		for _, b := range bodies {
			if bytes.Contains(b, []byte(v)) {
				t.Fatalf("INV-P1 %s: raw %q reached upstream: %s", sl.name, v, b)
			}
		}
	}
}

// INV-P3：上游回复里写出的占位符（含模型改写过的形式）对本会话回填为原值；换一个
// 会话（X-Gatehouse-Session 不同）就不回填。
func TestInvRestoreScopedToSession(t *testing.T) {
	env := newOutboundEnv(t, "")
	var lastPH string
	env.reply = func(b []byte) string {
		var o map[string]any
		_ = json.Unmarshal(b, &o)
		msgs, _ := o["messages"].([]any)
		for _, m := range msgs {
			if c, _ := m.(map[string]any)["content"].(string); strings.Contains(c, "{{PHONE_") {
				i := strings.Index(c, "{{PHONE_")
				lastPH = c[i : i+len("{{PHONE_")+8+2]
			}
		}
		return "号码 " + strings.Trim(lastPH, "{}")
	}
	body := map[string]any{"model": "main", "messages": []any{map[string]any{"role": "user", "content": "电话 13800138000"}}}
	rec := env.post(t, "/v1/chat/completions", body, map[string]string{"X-Gatehouse-Session": "s1"})
	if !strings.Contains(rec.Body.String(), "号码 13800138000") {
		t.Fatalf("not restored in own session: %s", rec.Body.String())
	}
	other := map[string]any{"model": "main", "messages": []any{map[string]any{"role": "user", "content": "电话 13900139000"}}}
	rec = env.post(t, "/v1/chat/completions", other, map[string]string{"X-Gatehouse-Session": "s2"})
	if strings.Contains(rec.Body.String(), "13800138000") {
		t.Fatalf("session s1's value restored into session s2: %s", rec.Body.String())
	}
}

// INV-M1：正常 usage 下，令牌累计用量（Meter.TokensUsed，个人模式预算 max_tokens 依据）单调不减。
func TestInvMeterTokensUsedMonotonic(t *testing.T) {
	env := newOutboundEnv(t, "")
	claims, err := env.srv.Pipeline.Tokens.Verify(env.tok)
	if err != nil {
		t.Fatal(err)
	}
	prev := int64(-1)
	for i := 0; i < 20; i++ {
		env.post(t, "/v1/chat/completions", map[string]any{"model": "main", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}, nil)
		n, err := env.srv.Pipeline.Meter.TokensUsed(claims.ID)
		if err != nil {
			t.Fatal(err)
		}
		if n < prev {
			t.Fatalf("TokensUsed decreased: %d -> %d", prev, n)
		}
		prev = n
	}
}

// INV-P2a：声明为必需的检测器不可用时，需要脱敏（mask）的请求返回 503，上游收不到任何请求。
func TestInvFailClosedMissingDetector(t *testing.T) {
	env := newOutboundEnv(t, "  detectors: [ner]\nplugins:\n  - name: ner\n    kind: detector\n    path: /nonexistent/ner\n    enabled: false\n")
	for _, sl := range coveredSlots {
		rec := env.post(t, sl.path, sl.make("13800138000"), nil)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s: want 503, got %d %s", sl.name, rec.Code, rec.Body.String())
		}
	}
	if n := len(env.take()); n != 0 {
		t.Fatalf("upstream called %d times while a required detector was missing", n)
	}
}
