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
	// An organization's own channel needs no device switch or special group:
	// it is governed by the ordinary model and group policy.
	noByo := &policy.Context{Tenant: "t", User: "u", DataClass: "public", AllowedGroups: []string{"external"}, ByoAPI: false, WorkspaceID: "ws", InstanceID: "mac"}
	if !planCandidate(noByo, "", true, "gpt", "big/gpt", "public") {
		t.Fatal("an organization's own channel must not require the device switch")
	}
	if planCandidate(noByo, "org:t/u", true, "big/gpt", "big/gpt", "public") {
		t.Fatal("a member's channel still needs the device switch")
	}
	if !planCandidate(noByo, "", false, "gpt", "big/gpt", "public") {
		t.Fatal("an ordinary channel is never gated here")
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
		{"org channel without external group", &policy.Context{Tenant: "t", User: "u", AllowedGroups: []string{"internal"}}, "", true, "x", "big/x", true},
		{"member channel addressed", org("u"), "org:t/u", true, "big/gpt", "big/gpt", true},
		{"member channel by group", org("u"), "org:t/u", true, "gpt", "big/gpt", false},
		{"another member's channel", org("v"), "org:t/u", true, "big/gpt", "big/gpt", false},
		{"bound channel, workspace without external models", &policy.Context{Tenant: "t", User: "u", AllowedGroups: []string{"internal"}, ByoAPI: true, ByoMaxClass: "internal", WorkspaceID: "ws", InstanceID: "mac"}, "org:t/u", true, "big/x", "big/x", false},
	} {
		if got := planCandidate(tc.pc, tc.owner, tc.subscription, tc.requested, tc.ref, "public"); got != tc.ok {
			t.Fatalf("%s: %v", tc.name, got)
		}
	}
}
