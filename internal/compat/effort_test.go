package compat

import (
	"fmt"
	"testing"
)

func TestMessagesExplicitEffort(t *testing.T) {
	for _, effort := range []string{"low", "medium", "high", "xhigh", "max", "off", ""} {
		req, _, err := DecodeAnthropic([]byte(fmt.Sprintf(`{"model":"example","messages":[{"role":"user","content":"test"}],"thinking":{"type":"enabled"},"output_config":{"effort":%q}}`, effort)))
		if err != nil {
			t.Fatal(err)
		}
		want := effort
		if want == "" {
			want = "high"
		} else if want == "off" {
			want = "none"
		}
		if req["reasoning_effort"] != want {
			t.Fatalf("%q got %v", effort, req["reasoning_effort"])
		}
	}
}
