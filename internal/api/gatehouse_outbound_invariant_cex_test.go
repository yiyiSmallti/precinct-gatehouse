//go:build invariants_cex

package api

// 反例（gatehouse-core）：默认配置（external: mask）下，这些位置的敏感原值随请求到达外部模型。
// 运行：go test -tags invariants_cex ./internal/api/ -run TestCexOutbound -v

import (
	"bytes"
	"net/http"
	"testing"
)

// 图片 URL 里的查询串（未修）：图片按设计原样发出（审计记 "image input sent unredacted"），
// 改写 URL 会让上游取不到图片，属于删功能，留作反例。
func TestCexOutboundImageURLQuery(t *testing.T) {
	const v = "13800138000"
	const mail = "alice@example.com"
	cases := []struct {
		name, path string
		body       map[string]any
		secret     string
	}{
		{"chat/image_url-query", "/v1/chat/completions", map[string]any{"model": "main", "messages": []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "看图"}, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://img.example.com/a.png?owner=" + mail}}}}}}, mail},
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
