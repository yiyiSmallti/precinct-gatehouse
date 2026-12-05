package plugin

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/audit"
	"pgregory.net/rapid"
)

// Property tests for the plugin host; ids refer to docs/property-tests.md.

// TestProp_DetectorScoreIsAlwaysAProbability: whatever float32 a detector
// plugin returns as confidence (NaN, ±Inf, negative, above 1, subnormal),
// the score the gateway keeps lies in [0, 1], equals the plugin's value when
// that is already in [0, 1], never orders two scores the other way round, and
// encodes into an audit record (fa5b199: a NaN or Inf confidence made the
// audit record fail to encode).
func TestProp_DetectorScoreIsAlwaysAProbability(t *testing.T) {
	gen := rapid.OneOf(
		rapid.Float32Range(0, 1),
		rapid.Custom(func(t *rapid.T) float32 { return math.Float32frombits(rapid.Uint32().Draw(t, "bits")) }),
		rapid.SampledFrom([]float32{float32(math.NaN()), float32(math.Inf(1)), float32(math.Inf(-1)), -0.0, 1, -1, 2, math.SmallestNonzeroFloat32, math.MaxFloat32}),
	)
	rapid.Check(t, func(t *rapid.T) {
		a, b := gen.Draw(t, "a"), gen.Draw(t, "b")
		sa, sb := score(a), score(b)
		for _, c := range [][2]float32{{a, sa}, {b, sb}} {
			in, got := c[0], c[1]
			if !(got >= 0 && got <= 1) {
				t.Fatalf("score(%v) = %v, outside [0, 1]", in, got)
			}
			if in >= 0 && in <= 1 && got != in {
				t.Fatalf("score(%v) = %v, want it unchanged", in, got)
			}
			rec := audit.Record{Redaction: &audit.Redaction{Samples: []audit.Sample{{Kind: "NAME", Length: 3, Action: "mask", Source: "p", Confidence: got}}}}
			if _, err := json.Marshal(rec); err != nil {
				t.Fatalf("audit record with score(%v) = %v does not encode: %v", in, got, err)
			}
		}
		finite := func(f float32) bool { return !math.IsNaN(float64(f)) && !math.IsInf(float64(f), 0) }
		if finite(a) && finite(b) && a < b && sa > sb {
			t.Fatalf("score(%v)=%v > score(%v)=%v", a, sa, b, sb)
		}
	})
}
