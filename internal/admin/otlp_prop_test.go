package admin

import (
	"encoding/json"
	"maps"
	"testing"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
	"pgregory.net/rapid"
)

// Property tests for the general settings section (L03 in
// docs/property-tests.md).

// TestProp_GeneralSaveKeepsOTLPHeaders: the console edits only the OTLP
// endpoint and interval. A general save that sends an OTLP block without
// headers keeps the collector headers already configured (often its auth);
// one that sends headers replaces them; one that turns OTLP off or leaves
// the endpoint blank removes the block; one without a meter block leaves it
// alone (5189cf9).
func TestProp_GeneralSaveKeepsOTLPHeaders(t *testing.T) {
	headers := rapid.MapOfN(rapid.SampledFrom([]string{"Authorization", "X-Scope", "api-key"}), rapid.StringMatching(`[A-Za-z0-9 ]{0,12}`), 0, 3)
	rapid.Check(t, func(t *rapid.T) {
		raw := &config.Config{}
		var before map[string]string
		if rapid.Bool().Draw(t, "configured") {
			before = headers.Draw(t, "existing")
			raw.Meter.OTLP = &config.OTLP{Endpoint: "http://collector:4318", Headers: before}
		}
		gen := map[string]any{"max_body_mb": 32}
		want := raw.Meter.OTLP
		switch rapid.SampledFrom([]string{"noMeter", "off", "blankEndpoint", "edit", "editWithHeaders"}).Draw(t, "submission") {
		case "noMeter":
		case "off":
			gen["meter"] = map[string]any{"otlp": nil}
			want = nil
		case "blankEndpoint":
			gen["meter"] = map[string]any{"otlp": map[string]any{"endpoint": "  ", "interval": ""}}
			want = nil
		case "edit":
			ep := rapid.SampledFrom([]string{"http://collector:4318", "http://other:4318"}).Draw(t, "endpoint")
			gen["meter"] = map[string]any{"otlp": map[string]any{"endpoint": ep, "interval": "15s"}}
			want = &config.OTLP{Endpoint: ep, Headers: before}
		case "editWithHeaders":
			h := headers.Draw(t, "sent")
			gen["meter"] = map[string]any{"otlp": map[string]any{"endpoint": "http://collector:4318", "headers": h}}
			want = &config.OTLP{Endpoint: "http://collector:4318", Headers: h}
		}
		data, _ := json.Marshal(gen)
		if err := applySectionToRaw(raw, "general", data); err != nil {
			t.Fatalf("apply %s: %v", data, err)
		}
		got := raw.Meter.OTLP
		if (got == nil) != (want == nil) {
			t.Fatalf("after %s: otlp %+v, want %+v", data, got, want)
		}
		if got != nil && (got.Endpoint != want.Endpoint || !maps.Equal(got.Headers, want.Headers)) {
			t.Fatalf("after %s (headers before %v): otlp endpoint %q headers %v, want %q %v", data, before, got.Endpoint, got.Headers, want.Endpoint, want.Headers)
		}
	})
}
