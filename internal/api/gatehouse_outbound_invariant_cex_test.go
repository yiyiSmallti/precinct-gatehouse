//go:build invariants_cex

package api

// 反例（gatehouse-core）：默认配置（external: mask）下，这些位置的敏感原值随请求到达外部模型。
// 运行：go test -tags invariants_cex ./internal/api/ -run TestCexOutbound -v

import (
	"bytes"
	"net/http"
	"testing"
)

func TestCexOutboundUncoveredSlots(t *testing.T) {
	const v = "13800138000"
	const mail = "alice@example.com"
	cases := []struct {
		name, path string
		body       map[string]any
		secret     string
	}{
		{"chat/non-object-message", "/v1/chat/completions", map[string]any{"model": "main", "messages": []any{v, map[string]any{"role": "user", "content": "hi"}}}, v},
		{"chat/string-content-part", "/v1/chat/completions", map[string]any{"model": "main", "messages": []any{map[string]any{"role": "user", "content": []any{v, map[string]any{"type": "text", "text": "hi"}}}}}, v},
		{"chat/input_text-part", "/v1/chat/completions", map[string]any{"model": "main", "messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": "电话 " + v}}}}}, v},
		{"chat/message-name", "/v1/chat/completions", map[string]any{"model": "main", "messages": []any{map[string]any{"role": "user", "name": mail, "content": "hi"}}}, mail},
		{"chat/reasoning_content-only", "/v1/chat/completions", map[string]any{"model": "main", "messages": []any{
			map[string]any{"role": "user", "content": "a"}, map[string]any{"role": "assistant", "content": "b", "reasoning_content": "电话 " + v}, map[string]any{"role": "user", "content": "c"}}}, v},
		{"chat/image_url-query", "/v1/chat/completions", map[string]any{"model": "main", "messages": []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "看图"}, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://img.example.com/a.png?owner=" + mail}}}}}}, mail},
		{"chat/user-field", "/v1/chat/completions", map[string]any{"model": "main", "user": mail, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}, mail},
		{"anthropic/thinking-block", "/v1/messages", map[string]any{"model": "main", "max_tokens": 8, "messages": []any{
			map[string]any{"role": "user", "content": "a"},
			map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "thinking", "thinking": "客户电话 " + v, "signature": "x"}, map[string]any{"type": "text", "text": "b"}}},
			map[string]any{"role": "user", "content": "c"}}}, v},
		{"anthropic/metadata.user_id", "/v1/messages", map[string]any{"model": "main", "max_tokens": 8, "metadata": map[string]any{"user_id": mail}, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}, mail},
		{"responses/reasoning-item", "/v1/responses", map[string]any{"model": "main", "input": []any{
			map[string]any{"type": "message", "role": "user", "content": "a"},
			map[string]any{"type": "reasoning", "summary": []any{map[string]any{"type": "summary_text", "text": "客户电话 " + v}}},
			map[string]any{"type": "message", "role": "assistant", "content": "b"},
			map[string]any{"type": "message", "role": "user", "content": "c"}}}, v},
		{"responses/json_schema-description", "/v1/responses", map[string]any{"model": "main", "input": "hi", "text": map[string]any{"format": map[string]any{
			"type": "json_schema", "name": "x", "schema": map[string]any{"type": "object", "description": "默认联系人 " + v}}}}, v},
	}
	env := newOutboundEnv(t, "")
	for _, c := range cases {
		rec := env.post(t, c.path, c.body, nil)
		bodies := env.take()
		if rec.Code != http.StatusOK {
			t.Logf("%s: gateway answered %d (upstream calls %d)", c.name, rec.Code, len(bodies))
		}
		for _, b := range bodies {
			if bytes.Contains(b, []byte(c.secret)) {
				t.Errorf("%s: raw %q reached the external model", c.name, c.secret)
			}
		}
	}
}

// CEX-M1：上游 usage 原样入账，不钳制负数。返回负 prompt_tokens 的上游（故障或不可信的
// BYO/本地服务）会让 Meter.TokensUsed 变小，令牌的 max_tokens 预算可被“回充”。
func TestCexMeterAcceptsNegativeUsage(t *testing.T) {
	env := newOutboundEnv(t, "")
	claims, err := env.srv.Pipeline.Tokens.Verify(env.tok)
	if err != nil {
		t.Fatal(err)
	}
	req := map[string]any{"model": "main", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	env.post(t, "/v1/chat/completions", req, nil)
	before, _ := env.srv.Pipeline.Meter.TokensUsed(claims.ID)
	env.mu.Lock()
	env.usage = map[string]any{"prompt_tokens": -1000000, "completion_tokens": 1, "total_tokens": 1}
	env.mu.Unlock()
	env.post(t, "/v1/chat/completions", req, nil)
	after, _ := env.srv.Pipeline.Meter.TokensUsed(claims.ID)
	if after < before {
		t.Fatalf("metered usage went backwards: %d -> %d", before, after)
	}
}
