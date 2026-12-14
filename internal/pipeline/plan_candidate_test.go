package pipeline

import (
	"testing"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/policy"
)

// A channel the organization signed in binds no one: it routes by name or by
// group, for any member whose workspace may use external models. A member's
// own channel stays that member's, and only when addressed provider/model.
func TestPlanCandidate(t *testing.T) {
	org := func(user string) *policy.Context {
		return &policy.Context{Tenant: "t", User: user, DataClass: "public", AllowedGroups: []string{"external-strong"}, ByoAPI: true, ByoMaxClass: "internal", WorkspaceID: "ws", InstanceID: "mac"}
	}
	for _, tc := range []struct {
		name         string
		pc           *policy.Context
		owner        string
		subscription bool
		requested    string
		ref          string
		ok           bool
	}{
		{"ordinary channel", org("u"), "", false, "glm-5.3", "big/glm-5.3", true},
		{"org channel by group", org("u"), "", true, "glm-5.3", "big/glm-5.3", true},
		{"org channel by name", org("u"), "", true, "big/glm-5.3", "big/glm-5.3", true},
		{"member channel addressed", org("u"), "org:t/u", true, "big/gpt", "big/gpt", true},
		{"member channel by group", org("u"), "org:t/u", true, "gpt", "big/gpt", false},
		{"another member's channel", org("v"), "org:t/u", true, "big/gpt", "big/gpt", false},
		{"workspace without external models", &policy.Context{Tenant: "t", User: "u", AllowedGroups: []string{"internal"}, ByoAPI: true, ByoMaxClass: "internal", WorkspaceID: "ws", InstanceID: "mac"}, "", true, "x", "big/x", false},
	} {
		if got := planCandidate(tc.pc, tc.owner, tc.subscription, tc.requested, tc.ref, "public"); got != tc.ok {
			t.Fatalf("%s: %v", tc.name, got)
		}
	}
}
