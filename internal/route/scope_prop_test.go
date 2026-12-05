package route

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/oai"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/provider"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/redact"
	"pgregory.net/rapid"
)

type failingDetector struct{ calls atomic.Int64 }

func (d *failingDetector) Name() string { return "ner" }
func (d *failingDetector) Detect(context.Context, string) ([]redact.Finding, error) {
	d.calls.Add(1)
	return nil, errors.New("context deadline exceeded")
}

// TestProp_ClassifierRedactionSharesDetectorDegradation: the intent
// classifier's redaction runs in the request's redaction scope, so a
// rules_only detector that fails while the classifier text is redacted is
// not called again for any of the request's provider attempts, and every
// attempt's report keeps the degradation alert (fa5b199; R14 in
// docs/property-tests.md). The Prepare hook below mirrors the one
// internal/api/server.go installs.
func TestProp_ClassifierRedactionSharesDetectorDegradation(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		det := &failingDetector{}
		red, err := redact.New(config.Redaction{Sources: map[string]config.RedactionSource{"ner": {OnError: redact.OnErrorRulesOnly}}}, []redact.ExternalDetector{det}, nil)
		if err != nil {
			t.Fatal(err)
		}
		cfg := &config.Config{
			Providers:     []config.Provider{{Name: "cls", BaseURL: "http://classifier.invalid/v1", Target: "local", Models: []string{"c"}}},
			RoutingGroups: map[string]*config.RoutingGroup{"g": {Type: "order", Members: []string{"p/a", "p/b"}, Classifier: "cls/c", Rules: []config.Rule{{Name: "code", Intent: "coding", Use: "p/b"}}}},
		}
		reg, err := provider.NewRegistry(cfg, func(string) (string, error) { return "", nil })
		if err != nil {
			t.Fatal(err)
		}
		answer := rapid.IntRange(0, 1).Draw(t, "answer")
		reg.SetPlugin("cls", func(context.Context, []byte) (*http.Response, error) {
			resp := fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":"%d"}}],"usage":{"prompt_tokens":5,"completion_tokens":1}}`, answer)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(resp))}, nil
		})
		r := New(cfg, reg)
		var prepared atomic.Int64
		r.Prepare = func(ctx context.Context, text, target, dataClass string) (string, error) {
			prepared.Add(1)
			req := oai.Object{"messages": []any{map[string]any{"role": "user", "content": text}}}
			if _, err := red.Apply(ctx, req, red.Mode(target, dataClass), []byte("0123456789abcdef0123456789abcdef"), "classifier"); err != nil {
				return "", err
			}
			return oai.Text(oai.Messages(req)[0]), nil
		}
		question := rapid.SampledFrom([]string{"fix the bug", "hello", "写个函数"}).Draw(t, "question")
		req := oai.Object{"model": "g", "messages": []any{map[string]any{"role": "user", "content": question}}}
		ctx := redact.WithRequestScope(context.Background())
		if _, err := r.Decide(ctx, req, Meta{Now: time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local)}); err != nil {
			t.Fatal(err)
		}
		if prepared.Load() != 1 {
			t.Fatalf("classifier text prepared %d times", prepared.Load())
		}
		attempts := rapid.IntRange(1, 4).Draw(t, "attempts")
		for i := 0; i < attempts; i++ {
			mode := rapid.SampledFrom([]string{redact.ModeMask, redact.ModeAudit, redact.ModeOff}).Draw(t, "mode")
			res, err := red.Apply(ctx, oai.Object{"messages": []any{map[string]any{"role": "user", "content": question}}}, mode, []byte("0123456789abcdef0123456789abcdef"), "attempt")
			if err != nil {
				t.Fatalf("attempt %d: %v", i, err)
			}
			if !strings.Contains(strings.Join(res.Report.Alerts, "\n"), "detector ner") {
				t.Fatalf("attempt %d report lacks the degradation alert: %v", i, res.Report.Alerts)
			}
		}
		if c := det.calls.Load(); c != 1 {
			t.Fatalf("failed rules_only detector called %d times for one request (classifier + %d attempts)", c, attempts)
		}
	})
}
