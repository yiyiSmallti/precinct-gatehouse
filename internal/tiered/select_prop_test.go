package tiered

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// Property tests for tiered backend selection and probing (D09 in
// docs/property-tests.md).

// TestProp_SelectionNeverPicksAnExcludedBackend: whatever the backends'
// health, tiers, capacities and load, and whatever set a failover has
// already excluded, selection never returns an excluded backend; it returns
// none only when every backend is excluded; and it prefers a healthy one
// whenever one is left (904daf6: with every backend unhealthy, the fallback
// returned the last backend even when the failover had just excluded it).
func TestProp_SelectionNeverPicksAnExcludedBackend(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(1, 5).Draw(t, "backends")
		backends := make([]resolvedBackend, n)
		exclude := map[string]bool{}
		for i := range backends {
			cfg := BackendConfig{
				ID:           fmt.Sprintf("b%d", i),
				Tier:         rapid.IntRange(1, 3).Draw(t, "tier"),
				MaxSafeInput: rapid.SampledFrom([]int{1000, 32000, 200000}).Draw(t, "maxSafe"),
				SpeedScore:   rapid.IntRange(0, 2).Draw(t, "speed"),
			}
			st := &BackendState{cfg: cfg}
			st.healthy.Store(rapid.Bool().Draw(t, "healthy"))
			st.activeReqs.Store(int64(rapid.IntRange(0, 2).Draw(t, "active")))
			backends[i] = resolvedBackend{cfg: cfg, state: st}
			if rapid.Bool().Draw(t, "excluded") {
				exclude[cfg.ID] = true
			}
		}
		total := rapid.SampledFrom([]int{100, 5000, 50000, 500000}).Draw(t, "totalEst")
		an := &RequestAnalysis{TotalEst: total, MissEst: rapid.IntRange(0, total).Draw(t, "missEst")}
		got, reason, _ := selectResolvedBackend(nil, backends, 24000, 0, time.Minute, an, exclude)
		left, healthyLeft := 0, 0
		for _, b := range backends {
			if !exclude[b.cfg.ID] {
				left++
				if b.state.healthy.Load() {
					healthyLeft++
				}
			}
		}
		if got == nil {
			if left > 0 {
				t.Fatalf("no backend selected (%s) with %d not excluded", reason, left)
			}
			return
		}
		if exclude[got.cfg.ID] {
			t.Fatalf("selected excluded backend %s (%s), exclude %v", got.cfg.ID, reason, exclude)
		}
		if healthyLeft > 0 && !got.state.healthy.Load() {
			t.Fatalf("selected unhealthy %s (%s) with %d healthy left", got.cfg.ID, reason, healthyLeft)
		}
	})
}

// TestProp_HealthProbesCarryTheProviderKey: health probes to the backends
// authenticate with the provider's current API key, also after a reload
// changed it, and send none when it has none (904daf6: probes went out
// unauthenticated, so keyed backends were marked down).
func TestProp_HealthProbesCarryTheProviderKey(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	defer up.Close()
	r := &Router{name: "p", log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	rapid.Check(t, func(t *rapid.T) {
		key := rapid.SampledFrom([]string{"", "sk-one", "sk-two"}).Draw(t, "key")
		r.cfgMu.Lock()
		r.apiKey = key
		r.cfgMu.Unlock()
		n := rapid.IntRange(1, 3).Draw(t, "backends")
		var bs []*BackendState
		for i := 0; i < n; i++ {
			bs = append(bs, &BackendState{cfg: BackendConfig{ID: fmt.Sprintf("b%d", i), URL: up.URL}})
		}
		mu.Lock()
		seen = nil
		mu.Unlock()
		probeBackends(bs, "", 0, r.getAPIKey(), &http.Client{Timeout: 5 * time.Second}, r.log, r.name)
		want := ""
		if key != "" {
			want = "Bearer " + key
		}
		mu.Lock()
		got := append([]string(nil), seen...)
		mu.Unlock()
		if len(got) < n {
			t.Fatalf("%d probes for %d backends", len(got), n)
		}
		for _, a := range got {
			if a != want {
				t.Fatalf("key %q: probe sent Authorization %q", key, a)
			}
		}
	})
}
