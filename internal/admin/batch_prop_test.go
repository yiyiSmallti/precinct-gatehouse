package admin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/store"
	"pgregory.net/rapid"
)

// Property tests for batch configuration edits (G06 in
// docs/property-tests.md).

// TestProp_BatchSectionsApplyTogetherOrNotAtAll: the console saves edited
// sections in one batch (25381fd). For any edit of the routing and alias
// sections, including a group rename that both sections must follow, the
// batch validation and the batch save agree; a batch whose references all
// resolve is saved, with exactly the sections sent; and a batch that is
// refused leaves the running configuration as it was. Before the fix the
// sections were validated and saved one by one, so a rename that touched
// both could never be saved.
func TestProp_BatchSectionsApplyTogetherOrNotAtAll(t *testing.T) {
	dbDir := t.TempDir()
	db, err := store.Open(dbDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := SetPassword(db, "admin", "password-123"); err != nil {
		t.Fatal(err)
	}

	var cookie *http.Cookie // one admin session, reused by every case
	rapid.Check(t, func(rt *rapid.T) {
		dir, err := os.MkdirTemp("", "gh-batch-prop-")
		if err != nil {
			rt.Fatal(err)
		}
		defer os.RemoveAll(dir)
		mgr, _ := newTestLiveManager(t, dir, fmt.Sprintf(`
listen: 127.0.0.1:0
mode: personal
data_dir: %s
providers:
  - name: p
    base_url: http://127.0.0.1:18080/v1
    models: [m1]
default_group: main
routing_groups:
  main:
    members: [p/m1]
model_aliases:
  - match: friendly
    use: main
`, dir), nil)
		srv := New(Deps{DB: db, Live: mgr})
		if cookie == nil {
			login := httptest.NewRecorder()
			lreq := httptest.NewRequest(http.MethodPost, "/admin/api/login", bytes.NewReader([]byte(`{"username":"admin","password":"password-123"}`)))
			lreq.Header.Set("Content-Type", "application/json")
			srv.ServeHTTP(login, lreq)
			for _, c := range login.Result().Cookies() {
				if c.Name == cookieName {
					cookie = c
				}
			}
			if cookie == nil {
				rt.Fatalf("login failed: %d %s", login.Code, login.Body.String())
			}
		}
		call := func(method, path string, body any) *httptest.ResponseRecorder {
			b, _ := json.Marshal(body)
			req := httptest.NewRequest(method, path, bytes.NewReader(b))
			req.AddCookie(cookie)
			req.Header.Set("X-Gatehouse-Admin", "1")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			return rec
		}

		group := rapid.SampledFrom([]string{"main", "primary", "g2"}).Draw(rt, "group")
		withRouting := rapid.Bool().Draw(rt, "routing")
		withAliases := !withRouting || rapid.Bool().Draw(rt, "aliases")
		groups := map[string]bool{"main": true}
		def, use := "main", "main"
		sections := map[string]any{}
		if withRouting {
			groups = map[string]bool{group: true}
			def = rapid.SampledFrom([]string{group, group, "main", "ghost"}).Draw(rt, "default_group")
			sections["routing"] = map[string]any{
				"default_group":  def,
				"routing_groups": map[string]any{group: map[string]any{"members": []string{"p/m1"}}},
			}
		}
		if withAliases {
			use = rapid.SampledFrom([]string{group, group, "main", "ghost"}).Draw(rt, "alias_use")
			sections["aliases"] = []map[string]any{{"match": "friendly", "use": use}}
		}
		resolves := groups[def] && groups[use]

		before := mgr.Current().Cfg.Hash()
		val := call(http.MethodPost, "/admin/api/config/validate", map[string]any{"sections": sections})
		put := call(http.MethodPut, "/admin/api/config/sections", map[string]any{"base_hash": before, "sections": sections})
		if (val.Code == http.StatusOK) != (put.Code == http.StatusOK) {
			rt.Fatalf("validate says %d (%s) but save says %d (%s)", val.Code, val.Body.String(), put.Code, put.Body.String())
		}
		if resolves && put.Code != http.StatusOK {
			rt.Fatalf("batch with resolving references refused: %d %s", put.Code, put.Body.String())
		}
		cur := mgr.Current().Cfg
		if put.Code != http.StatusOK {
			if cur.Hash() != before {
				rt.Fatalf("refused batch (%d %s) changed the running configuration", put.Code, put.Body.String())
			}
			return
		}
		if cur.DefaultGroup != def || len(cur.RoutingGroups) != len(groups) || cur.RoutingGroups[group] == nil && withRouting {
			rt.Fatalf("saved routing default=%q groups=%v, want default=%q groups=%v", cur.DefaultGroup, cur.RoutingGroups, def, groups)
		}
		if len(cur.ModelAliases) != 1 || cur.ModelAliases[0].Match != "friendly" || cur.ModelAliases[0].Use != use {
			rt.Fatalf("saved aliases %+v, want friendly -> %s", cur.ModelAliases, use)
		}
	})
}
