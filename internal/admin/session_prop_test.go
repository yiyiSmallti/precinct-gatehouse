package admin

import (
	"fmt"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// Property tests for admin sessions (M06 in docs/property-tests.md).

type modelSession struct {
	tok    string
	issued time.Time
	ttl    time.Duration
	pass   string
	dead   bool
}

// TestProp_SessionsEndWithThePasswordAndTheLiveTTL: across logins, password
// changes, live session_ttl reloads and the passing of time, a session is
// accepted only while it is younger than both the TTL it was issued with and
// the session_ttl now configured (904daf6: a shorter session_ttl applied
// only to new logins), and only while the password it was issued under is
// still the admin password (48b9c6f: other sessions survived a password
// change). A session once refused stays refused.
func TestProp_SessionsEndWithThePasswordAndTheLiveTTL(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		a := newAuthStore(12 * time.Hour)
		now := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
		pass := "hash-0"
		maxTTL := rapid.SampledFrom([]time.Duration{time.Hour, 2 * time.Hour, 12 * time.Hour}).Draw(t, "sessionTTL")
		var sessions []*modelSession
		steps := rapid.IntRange(1, 20).Draw(t, "steps")
		for i := 0; i < steps; i++ {
			op := "login"
			if len(sessions) > 0 {
				op = rapid.SampledFrom([]string{"login", "changePassword", "reloadTTL", "advance", "advance"}).Draw(t, "op")
			}
			switch op {
			case "login":
				tok, err := a.createSession("admin", pass, maxTTL, now)
				if err != nil {
					t.Fatal(err)
				}
				sessions = append(sessions, &modelSession{tok: tok, issued: now, ttl: maxTTL, pass: pass})
			case "changePassword":
				pass = fmt.Sprintf("hash-%d", i+1)
			case "reloadTTL":
				maxTTL = rapid.SampledFrom([]time.Duration{30 * time.Minute, time.Hour, 2 * time.Hour, 12 * time.Hour}).Draw(t, "sessionTTL")
			case "advance":
				now = now.Add(time.Duration(rapid.SampledFrom([]int{1, 20, 45, 61, 130}).Draw(t, "minutes")) * time.Minute)
			}
			// every session is checked after every step
			for _, s := range sessions {
				age := now.Sub(s.issued)
				want := !s.dead && age <= s.ttl && age <= maxTTL && s.pass == pass
				user, ok := a.verifySession(s.tok, pass, maxTTL, 0, false, now)
				if ok != want || (ok && user != "admin") {
					t.Fatalf("step %d %s: session issued %s ago with ttl %s under %s; session_ttl now %s, password %s: accepted=%v, want %v", i, op, age, s.ttl, s.pass, maxTTL, pass, ok, want)
				}
				if !ok {
					s.dead = true
				}
			}
		}
	})
}
