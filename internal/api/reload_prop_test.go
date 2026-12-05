package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/meter"
	"pgregory.net/rapid"
)

// Property tests for live configuration reload (G06 in docs/property-tests.md).

// TestProp_LiveReloadAppliesDetectorsAndRetention: across any sequence of
// live reloads that change the required redaction detectors and the request
// log retention, interleaved with old request-log rows, the running server
// follows the configuration it currently holds (98ca1f0):
//   - /healthz reports exactly the required detectors that are not running,
//     each once, and "degraded" only while there is one; with fail_closed a
//     request to an external target is refused only while one is missing;
//   - a reload that sets request_log_days prunes the rows older than it,
//     and keeps the newer ones.
func TestProp_LiveReloadAppliesDetectorsAndRetention(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
	}))
	defer up.Close()
	cfgText := func(detectors []string, days int) string {
		return fmt.Sprintf(`
listen: 127.0.0.1:0
mode: personal
data_dir: %s
request_log_days: %d
providers:
  - name: cloud
    base_url: %s/v1
    target: external
    models: [m1]
default_group: main
routing_groups:
  main:
    members: [cloud/m1]
plugins:
  - name: ner
    kind: detector
    path: /nonexistent/ner
    enabled: false
  - name: ocr
    kind: detector
    path: /nonexistent/ocr
    enabled: false
redaction:
  mode_by_target: { local: audit, external: mask }
  detectors: [%s]
  fail_closed: true
`, dir, days, up.URL, strings.Join(detectors, ", "))
	}
	raw0 := cfgText(nil, 0)
	if err := os.WriteFile(cfgPath, []byte(raw0), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte(raw0), cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown(context.Background())
	tok, _, err := srv.LocalToken()
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.HTTP.Handler)
	defer ts.Close()

	chat := func() int {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", bytes.NewReader([]byte(`{"model":"cloud/m1","messages":[{"role":"user","content":"hello"}]}`)))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return -1
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}
	health := func() (string, []string) {
		resp, err := http.Get(ts.URL + "/healthz")
		if err != nil {
			return "<" + err.Error() + ">", nil
		}
		defer resp.Body.Close()
		var m struct {
			Status      string   `json:"status"`
			Unavailable []string `json:"detectors_unavailable"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&m)
		return m.Status, m.Unavailable
	}
	rowIDs := func() map[string]bool {
		rows, err := srv.DB.Query(`SELECT request_id FROM request_log`)
		if err != nil {
			return nil
		}
		defer rows.Close()
		out := map[string]bool{}
		for rows.Next() {
			var id string
			_ = rows.Scan(&id)
			out[id] = true
		}
		return out
	}

	seq := 0
	rapid.Check(t, func(t *rapid.T) {
		if _, err := srv.DB.Exec(`DELETE FROM request_log`); err != nil {
			t.Fatal(err)
		}
		ages := map[string]int{} // request id -> age in days
		steps := rapid.IntRange(1, 8).Draw(t, "steps")
		for i := 0; i < steps; i++ {
			if rapid.IntRange(0, 2).Draw(t, "insert") == 0 {
				seq++
				id := fmt.Sprintf("req_prop_%d", seq)
				age := rapid.SampledFrom([]int{1, 5, 10, 40}).Draw(t, "age")
				if err := srv.Pipeline.Meter.LogRequest(meter.RequestLogEntry{RequestID: id, Time: time.Now().Add(-time.Duration(age)*24*time.Hour - time.Hour), Status: 200, Admitted: true}); err != nil {
					t.Fatal(err)
				}
				ages[id] = age
				continue
			}
			required := rapid.SliceOfN(rapid.SampledFrom([]string{"ner", "ocr"}), 0, 3).Draw(t, "detectors")
			days := rapid.SampledFrom([]int{0, 3, 7, 30}).Draw(t, "days")
			if _, err := srv.Live.Apply([]byte(cfgText(required, days)), "prop", srv.Live.Current().Cfg.Hash()); err != nil {
				t.Fatalf("step %d: apply detectors=%v days=%d: %v", i, required, days, err)
			}
			var want []string
			for _, d := range required {
				if !slices.Contains(want, d) {
					want = append(want, d)
				}
			}
			status, unavail := health()
			if !slices.Equal(unavail, want) && !(len(unavail) == 0 && len(want) == 0) {
				t.Fatalf("step %d: detectors=%v: /healthz lists unavailable %v, want %v", i, required, unavail, want)
			}
			if (status == "degraded") != (len(want) > 0) {
				t.Fatalf("step %d: detectors=%v: /healthz status %q", i, required, status)
			}
			if code := chat(); (code == http.StatusServiceUnavailable) != (len(want) > 0) || (len(want) == 0 && code != http.StatusOK) {
				t.Fatalf("step %d: detectors=%v: request got %d", i, required, code)
			}
			if days == 0 {
				continue
			}
			expired := func(ids map[string]bool) []string {
				var out []string
				for id, age := range ages {
					if age > days && ids[id] {
						out = append(out, id)
					}
				}
				return out
			}
			deadline := time.Now().Add(3 * time.Second)
			ids := rowIDs()
			for len(expired(ids)) > 0 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
				ids = rowIDs()
			}
			if left := expired(ids); len(left) > 0 {
				t.Fatalf("step %d: reload to request_log_days=%d left rows older than that: %v", i, days, left)
			}
			for id, age := range ages {
				if age > days {
					delete(ages, id)
				} else if !ids[id] {
					t.Fatalf("step %d: request_log_days=%d pruned %s, only %d days old", i, days, id, age)
				}
			}
		}
	})
}
