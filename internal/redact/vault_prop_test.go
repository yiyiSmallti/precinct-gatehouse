package redact

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// propStore is an in-memory VaultStore that can fail every call or lose a
// bucket the way another process's expiry does.
type propStore struct {
	mu      sync.Mutex
	failing bool
	data    map[string]map[string]string
}

var errPropStore = errors.New("store unavailable")

func (s *propStore) BucketID(key string) string { return "id-" + key }

func (s *propStore) Touch(id string, _ time.Time, _ time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failing {
		return false, errPropStore
	}
	if _, ok := s.data[id]; !ok {
		s.data[id] = map[string]string{}
		return true, nil
	}
	return false, nil
}

func (s *propStore) Put(id, ph, val string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failing {
		return errPropStore
	}
	if s.data[id] == nil {
		s.data[id] = map[string]string{}
	}
	s.data[id][ph] = val
	return nil
}

func (s *propStore) Get(id, ph string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failing {
		return "", false, errPropStore
	}
	v, ok := s.data[id][ph]
	return v, ok, nil
}

func (s *propStore) Count(id string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.data[id]), nil
}

func (s *propStore) Sweep(time.Time) error { return nil }

// TestProp_PersistentVaultRecoversEveryMapping: whatever mix of new and
// changed mappings, store outages and expiry of the stored bucket by the
// other process, the live bucket always answers with the latest value, and
// once the store works again and the next request puts its mappings again
// (as redaction does on every request), a restarted gateway resolves every
// placeholder to its latest value (ac5d276: a write that failed was never
// retried, and a stored bucket expired under a live one stayed empty).
func TestProp_PersistentVaultRecoversEveryMapping(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		st := &propStore{data: map[string]map[string]string{}}
		const key = "user|session"
		v := NewVault(24 * time.Hour)
		v.SetStore(st, nil)
		model := map[string]string{}
		forceTouch := func() {
			// the stored activity time is due for an update (touchEvery passed)
			b := v.Bucket(key)
			b.mu.Lock()
			b.stored = time.Time{}
			b.mu.Unlock()
		}
		for i, n := 0, rapid.IntRange(1, 20).Draw(t, "steps"); i < n; i++ {
			switch op := rapid.SampledFrom([]string{"put", "put", "put", "fail", "recover", "expireStored", "request"}).Draw(t, "op"); op {
			case "put":
				ph := fmt.Sprintf("{PHONE_%d}", rapid.IntRange(0, 3).Draw(t, "ph"))
				val := fmt.Sprintf("1381234567%d", rapid.IntRange(0, 2).Draw(t, "val"))
				v.Bucket(key).Put(ph, val)
				model[ph] = val
			case "fail", "recover":
				st.mu.Lock()
				st.failing = op == "fail"
				st.mu.Unlock()
			case "expireStored":
				st.mu.Lock()
				delete(st.data, st.BucketID(key))
				st.mu.Unlock()
				forceTouch()
			case "request":
				v.Bucket(key)
			}
			b := v.Bucket(key)
			for ph, want := range model {
				if got, ok := b.Get(ph); !ok || got != want {
					t.Fatalf("step %d: live Get(%s) = %q,%v, want %q", i, ph, got, ok, want)
				}
			}
		}
		// the store works again; the next request touches the bucket and puts
		// its mappings again
		st.mu.Lock()
		st.failing = false
		st.mu.Unlock()
		b := v.Bucket(key)
		for ph, val := range model {
			b.Put(ph, val)
		}
		restarted := NewVault(24 * time.Hour)
		restarted.SetStore(st, nil)
		rb := restarted.Bucket(key)
		for ph, want := range model {
			if got, ok := rb.Get(ph); !ok || got != want {
				t.Fatalf("after restart Get(%s) = %q,%v, want %q (stored %v)", ph, got, ok, want, st.data)
			}
		}
	})
}

// TestProp_BucketExpiresAfterTheEngineTTL: a bucket idle longer than the TTL
// the caller passes (the live redaction.vault_ttl) is replaced by an empty
// one, and one idle for less keeps its mappings, whatever TTL the vault was
// created with (8b712bb: a hot-reloaded vault_ttl was ignored until restart).
func TestProp_BucketExpiresAfterTheEngineTTL(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		created := time.Duration(rapid.IntRange(1, 48).Draw(t, "createdTTLHours")) * time.Hour
		live := time.Duration(rapid.IntRange(1, 48).Draw(t, "liveTTLHours")) * time.Hour
		idle := time.Duration(rapid.IntRange(0, 50*60).Draw(t, "idleMinutes")) * time.Minute
		if d := idle - live; d > -time.Minute && d < time.Minute {
			idle += 2 * time.Minute // keep clear of the boundary while the test runs
		}
		v := NewVault(created)
		b := v.BucketWithTTL("k", live)
		b.Put("{NAME_1}", "Alice")
		b.mu.Lock()
		b.seen = time.Now().Add(-idle)
		b.mu.Unlock()
		got, ok := v.BucketWithTTL("k", live).Get("{NAME_1}")
		if wantKept := idle <= live; ok != wantKept || (ok && got != "Alice") {
			t.Fatalf("vault ttl %v, live ttl %v, idle %v: mapping kept=%v, want %v", created, live, idle, ok, wantKept)
		}
	})
}

// ttlStore records the expiry each Touch asks for and can delay writes.
type ttlStore struct {
	propStore
	touched []time.Duration
	delay   func()
}

func (s *ttlStore) Touch(id string, now time.Time, ttl time.Duration) (bool, error) {
	s.mu.Lock()
	s.touched = append(s.touched, ttl)
	s.mu.Unlock()
	return s.propStore.Touch(id, now, ttl)
}

func (s *ttlStore) Put(id, ph, val string) error {
	if s.delay != nil {
		s.delay()
	}
	return s.propStore.Put(id, ph, val)
}

// TestProp_StoredBucketOutlivesItsActivityLag: whatever sequence of
// vault_ttl values (hot reloads) the engine uses, the stored copy of a
// bucket is kept for at least the current TTL plus the longest activity
// throttle used so far, so a bucket still live in memory is never expired
// on disk (ac5d276 "do not expire stored mappings of a session still in
// use", "allow for the old throttle when vault_ttl is hot-reloaded shorter").
func TestProp_StoredBucketOutlivesItsActivityLag(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		st := &ttlStore{propStore: propStore{data: map[string]map[string]string{}}}
		start := time.Duration(rapid.IntRange(1, 600).Draw(t, "startTTLSeconds")) * time.Second
		v := NewVault(start)
		v.SetStore(st, nil)
		maxLag := touchEvery(start)
		for i, n := 0, rapid.IntRange(1, 8).Draw(t, "reloads"); i < n; i++ {
			ttl := time.Duration(rapid.IntRange(1, 600).Draw(t, "ttlSeconds")) * time.Second
			if rapid.Bool().Draw(t, "setTTL") {
				v.SetTTL(ttl)
			}
			maxLag = max(maxLag, touchEvery(ttl))
			b := v.BucketWithTTL("k", ttl)
			b.mu.Lock()
			b.stored = time.Time{} // the stored activity time is due
			b.mu.Unlock()
			st.mu.Lock()
			st.touched = nil
			st.mu.Unlock()
			v.BucketWithTTL("k", ttl)
			st.mu.Lock()
			touched := st.touched
			st.mu.Unlock()
			if len(touched) != 1 || touched[0] < ttl+maxLag {
				t.Fatalf("reload %d to %v: stored expiry %v, want >= %v (ttl + longest throttle %v)", i, ttl, touched, ttl+maxLag, maxLag)
			}
		}
	})
}

// TestProp_ConcurrentPutsLeaveStoreEqualToMemory: concurrent writes of
// different values to one placeholder (normalized variants of a value share
// it) leave the stored value equal to the value in memory, whatever order
// the store writes complete in (ac5d276 "serialize each write-through with
// its memory update"). Run with -race.
func TestProp_ConcurrentPutsLeaveStoreEqualToMemory(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		st := &ttlStore{propStore: propStore{data: map[string]map[string]string{}}}
		delays := rapid.SliceOfN(rapid.IntRange(0, 300), 8, 8).Draw(t, "delaysMicros")
		var mu sync.Mutex
		k := 0
		st.delay = func() {
			mu.Lock()
			d := delays[k%len(delays)]
			k++
			mu.Unlock()
			time.Sleep(time.Duration(d) * time.Microsecond)
		}
		v := NewVault(time.Hour)
		v.SetStore(st, nil)
		b := v.Bucket("k")
		writers := rapid.IntRange(2, 4).Draw(t, "writers")
		var wg sync.WaitGroup
		for w := 0; w < writers; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				for i := 0; i < 3; i++ {
					b.Put("{EMAIL_1}", fmt.Sprintf("Alice%d@example.com", (w+i)%3))
				}
			}(w)
		}
		wg.Wait()
		mem, _ := b.Get("{EMAIL_1}")
		stored, _, _ := st.Get(b.id, "{EMAIL_1}")
		if mem != stored {
			t.Fatalf("memory holds %q, store holds %q", mem, stored)
		}
	})
}
