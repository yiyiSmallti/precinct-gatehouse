package admin

import (
	"net/http/httptest"
	"testing"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/api"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/store"
)

// A ZCode sign-in's channel: the GLM Coding Plan key goes to the settings
// store, the provider points at it at BigModel's coding endpoint, and the
// whole thing lands through one serialized apply.
func TestApplyZCodeWritesProviderAndKey(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	yaml := `
listen: 127.0.0.1:0
mode: personal
data_dir: ` + dir + `
providers:
  - name: local
    base_url: https://api.deepseek.com/anthropic
    models: [deepseek-v4-pro]
`
	mgr, cfgPath := newTestLiveManager(t, dir, yaml, func(ref string) (string, error) {
		return api.ResolveKey(db, ref)
	})
	srv := New(Deps{DB: db, Live: mgr})
	hash := mgr.Status().Hash

	rec := httptest.NewRecorder()
	if !srv.applyZCode(rec, planRequest{Name: "zcode", Hash: hash, Models: []string{"glm-5.3", "glm-5.3-flash"}}, "id.secret") {
		t.Fatalf("apply failed: %d %s", rec.Code, rec.Body.String())
	}
	if v, err := getSetting(db, "provider_key:zcode"); err != nil || v != "id.secret" {
		t.Fatalf("the key: %q %v", v, err)
	}
	applied, err := config.MarshalRaw(mgr.Status().Snapshot.Cfg.RawCopy())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := config.Parse(applied, cfgPath)
	if err != nil {
		t.Fatalf("the applied config does not parse: %v", err)
	}
	var found *config.Provider
	for i := range raw.Providers {
		if raw.Providers[i].Name == "zcode" {
			found = &raw.Providers[i]
		}
	}
	if found == nil {
		t.Fatalf("the channel is not in the config")
	}
	if found.BaseURL != "https://open.bigmodel.cn/api/coding/paas/v4" || found.KeyRef != "db:zcode" || found.Target != "external" {
		t.Fatalf("the channel: %+v", found)
	}
	if len(found.Models) != 2 || found.Models[0] != "glm-5.3" {
		t.Fatalf("the models: %v", found.Models)
	}
	// A name already in the config is refused, and no key is left behind.
	rec = httptest.NewRecorder()
	if srv.applyZCode(rec, planRequest{Name: "zcode", Hash: mgr.Status().Hash, Models: []string{"glm-5.3"}}, "other") {
		t.Fatal("a duplicate name should be refused")
	}
	if v, _ := getSetting(db, "provider_key:zcode"); v != "id.secret" {
		t.Fatalf("a refused apply changed the key: %q", v)
	}
}
