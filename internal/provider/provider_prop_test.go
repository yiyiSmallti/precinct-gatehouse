package provider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
	"pgregory.net/rapid"
)

// Property tests for providers; ids refer to docs/property-tests.md.

// TestProp_ProviderNeverFollowsRedirects: whatever redirect status and
// target a provider answers with, the request body and API key never reach
// the other host, and the call fails with that status as a non-retryable
// upstream error (68e55e8: a redirect replayed the body outside the
// provider's trust boundary).
func TestProp_ProviderNeverFollowsRedirects(t *testing.T) {
	var mu sync.Mutex
	var leaked []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		leaked = append(leaked, r.Method+" "+r.Header.Get("Authorization")+" "+string(b))
		mu.Unlock()
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer other.Close()
	var code int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		c := code
		mu.Unlock()
		http.Redirect(w, r, other.URL+"/v1/chat/completions", c)
	}))
	defer upstream.Close()
	reg, err := NewRegistry(&config.Config{Providers: []config.Provider{{Name: "p", BaseURL: upstream.URL + "/v1", KeyRef: "k", Models: []string{"m"}}}},
		func(string) (string, error) { return "sk-secret", nil })
	if err != nil {
		t.Fatal(err)
	}
	p, _, _ := reg.Lookup("p/m")
	rapid.Check(t, func(t *rapid.T) {
		c := rapid.SampledFrom([]int{301, 302, 303, 307, 308}).Draw(t, "status")
		mu.Lock()
		code, leaked = c, nil
		mu.Unlock()
		resp, err := p.Chat(context.Background(), []byte(`{"model":"m","messages":[{"role":"user","content":"secret prompt"}]}`))
		if resp != nil {
			resp.Body.Close()
		}
		mu.Lock()
		l := leaked
		mu.Unlock()
		if len(l) != 0 {
			t.Fatalf("redirect %d followed: other host got %q", c, l)
		}
		var ue *UpstreamError
		if !errors.As(err, &ue) || ue.Status != c || ue.Retryable {
			t.Fatalf("redirect %d: err %v, want a non-retryable upstream error with status %d", c, err, c)
		}
	})
}
