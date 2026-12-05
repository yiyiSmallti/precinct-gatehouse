package redact

import (
	"context"
	"strings"
	"testing"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/oai"
)

// prediction.content（Predicted Outputs）是发给模型的正文，字符串和文本片段两种形式都要脱敏。
func TestPredictionContentRedacted(t *testing.T) {
	e, err := New(config.Redaction{Terms: []string{"hunter2secret"}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, pred := range map[string]any{
		"string": map[string]any{"type": "content", "content": "pw = hunter2secret"},
		"parts":  map[string]any{"type": "content", "content": []any{map[string]any{"type": "text", "text": "pw = hunter2secret"}}},
	} {
		req := oai.Object{
			"messages":   []any{map[string]any{"role": "user", "content": "edit the file"}},
			"prediction": pred,
		}
		if _, err := e.Apply(context.Background(), req, ModeMask, []byte("k"), "v"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		out := string(oai.Encode(req))
		if strings.Contains(out, "hunter2secret") {
			t.Errorf("%s: prediction sent raw: %s", name, out)
		}
		if !strings.Contains(out, "pw = ") {
			t.Errorf("%s: surrounding text lost: %s", name, out)
		}
	}
}
