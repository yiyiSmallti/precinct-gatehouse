package keys

import (
	"errors"
	"fmt"
	"testing"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/store"
	"pgregory.net/rapid"
)

// Property tests for the key store; ids refer to docs/property-tests.md.

// TestProp_LookupNeverServesAStaleKey: whatever sequence of creates,
// lookups, disables, enables, resets and deletes, and whichever of those
// changes lands while a Lookup is between its database read and its cache
// write, every later Lookup agrees with the database: a disabled key is
// refused, a deleted key or a reset key's old secret is not found, and the
// new secret works (25381fd: a change racing a Lookup was cached for the
// cache TTL).
func TestProp_LookupNeverServesAStaleKey(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		n++
		s := NewStore(db)
		defer s.Close()
		type modelKey struct {
			id      string
			plain   string
			old     []string // secrets replaced by Reset
			enabled bool
			deleted bool
		}
		var ks []*modelKey
		create := func() {
			plain, k, err := s.Create(CreateOpts{Name: fmt.Sprintf("p%d-%d", n, len(ks))})
			if err != nil {
				t.Fatal(err)
			}
			ks = append(ks, &modelKey{id: k.ID, plain: plain, enabled: true})
		}
		create()
		mutate := func(m *modelKey, op string) {
			if m.deleted {
				return
			}
			switch op {
			case "disable", "enable":
				if err := s.SetEnabled(m.id, op == "enable"); err != nil {
					t.Fatal(err)
				}
				m.enabled = op == "enable"
			case "reset":
				plain, _, err := s.Reset(m.id)
				if err != nil {
					t.Fatal(err)
				}
				m.old = append(m.old, m.plain)
				m.plain = plain
			case "delete":
				if err := s.Delete(m.id); err != nil {
					t.Fatal(err)
				}
				m.deleted = true
			}
		}
		check := func(step int) {
			for i, m := range ks {
				_, err := s.Lookup(m.plain)
				var want error
				switch {
				case m.deleted:
					want = ErrNotFound
				case !m.enabled:
					want = ErrDisabled
				}
				if !errors.Is(err, want) && !(want == nil && err == nil) {
					t.Fatalf("step %d key %d (enabled=%v deleted=%v): Lookup error %v, want %v", step, i, m.enabled, m.deleted, err, want)
				}
				for _, old := range m.old {
					if _, err := s.Lookup(old); !errors.Is(err, ErrNotFound) {
						t.Fatalf("step %d key %d: old secret after reset: %v, want not found", step, i, err)
					}
				}
			}
		}
		ops := []string{"lookup", "disable", "enable", "reset", "delete", "create"}
		for step, steps := 0, rapid.IntRange(1, 12).Draw(t, "steps"); step < steps; step++ {
			m := ks[rapid.IntRange(0, len(ks)-1).Draw(t, "key")]
			switch op := rapid.SampledFrom(ops).Draw(t, "op"); op {
			case "create":
				create()
			case "lookup":
				// a change to this or another key lands while Lookup is
				// between its read and its cache write
				other := ks[rapid.IntRange(0, len(ks)-1).Draw(t, "racingKey")]
				racing := rapid.SampledFrom(ops[1:5]).Draw(t, "racingOp")
				fired := false
				s.testAfterLookupScan = func() {
					s.testAfterLookupScan = nil
					fired = true
					mutate(other, racing)
				}
				_, _ = s.Lookup(m.plain)
				s.testAfterLookupScan = nil
				if !fired { // served from the cache: the change simply follows
					mutate(other, racing)
				}
			default:
				mutate(m, op)
			}
			check(step)
		}
	})
}
