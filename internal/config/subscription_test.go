package config

import (
	"strings"
	"testing"
)

// A subscription channel's upstream depends on the mode: a personal gateway
// signs into the Codex plan's backend (an older direct-API channel stays
// valid), and an organization's member binding keeps the direct API only.
func TestSubscriptionBaseByMode(t *testing.T) {
	cfg := func(mode, base, owner string) string {
		policy := ""
		if mode == "org" {
			policy = `plugins:
  - name: cloister
    kind: auth_policy
    path: /nonexistent/cloister
`
		}
		return "mode: " + mode + `
` + policy + `providers:
  - name: chatgpt
    base_url: ` + base + `
    target: external
    subscription: s1
    owner: ` + owner + `
    models: [gpt-6.1-sol]
`
	}
	for _, tc := range []struct {
		name, mode, base, owner string
		ok                      bool
	}{
		{"personal codex", "personal", "https://chatgpt.com/backend-api/codex", "key:k1", true},
		{"personal direct", "personal", "https://api.openai.com/v1", "key:k1", true},
		{"personal elsewhere", "personal", "https://example.com/v1", "key:k1", false},
		{"org direct", "org", "https://api.openai.com/v1", "org:t/u", true},
		{"org codex", "org", "https://chatgpt.com/backend-api/codex", "org:t/u", false},
		{"org unbound", "org", "https://api.openai.com/v1", "", true},
		{"personal unbound", "personal", "https://chatgpt.com/backend-api/codex", "", false},
	} {
		_, err := Parse([]byte(cfg(tc.mode, tc.base, tc.owner)), "gatehouse.yml")
		if tc.ok && err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !tc.ok && (err == nil || !strings.Contains(err.Error(), "subscriptions require an external target")) {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}
}
