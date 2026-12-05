package tiered

import (
	"fmt"
	"testing"
	"time"
)

func TestGCCachesCapsSessions(t *testing.T) {
	r := &Router{
		prefixes: map[string]*PrefixEntry{},
		sessions: map[string]*SessionEntry{},
	}
	now := time.Now()
	n := maxSessionEntries + 10
	for i := 0; i < n; i++ {
		// Session i was last used i seconds ago, all well inside sessionTTL.
		r.sessions[fmt.Sprintf("s%d", i)] = &SessionEntry{UpdatedAt: now.Add(-time.Duration(i) * time.Second)}
	}
	r.gcCaches()
	if got, want := len(r.sessions), n-n/2; got != want {
		t.Fatalf("sessions after gc = %d, want %d", got, want)
	}
	if _, ok := r.sessions["s0"]; !ok {
		t.Fatal("the most recently used session was evicted")
	}
	if _, ok := r.sessions[fmt.Sprintf("s%d", n-1)]; ok {
		t.Fatal("the least recently used session survived")
	}
}

func TestGCCachesKeepsSessionsUnderCap(t *testing.T) {
	r := &Router{
		prefixes: map[string]*PrefixEntry{},
		sessions: map[string]*SessionEntry{"live": {UpdatedAt: time.Now()}, "stale": {UpdatedAt: time.Now().Add(-sessionTTL - time.Minute)}},
	}
	r.gcCaches()
	if _, ok := r.sessions["live"]; !ok || len(r.sessions) != 1 {
		t.Fatalf("sessions after gc = %v, want only live", r.sessions)
	}
}
