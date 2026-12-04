package config

import (
	"reflect"
	"testing"
)

// TestConfigReloadClassification mechanically enforces that every exported field
// on Config is explicitly classified as either hot-reloadable or restart-required.
// Replaces prose reload tables in README.md and docs/SPEC.md.
func TestConfigReloadClassification(t *testing.T) {
	// Fields handled (fully or partially) by RestartRequiredDiff:
	restartClassified := map[string]bool{
		"Listen":    true,
		"Mode":      true,
		"DataDir":   true,
		"Admin":     true, // admin.listen
		"Plugins":   true, // non-detector plugins
		"Redaction": true, // redaction.vault_persist (other redaction fields hot-reload)
		"Audit":     true, // audit.dir
		"Meter":     true, // meter.otlp
		"Org":       true,
	}
	// Fields that hot-reload without restart:
	hotReloadable := map[string]bool{
		"MaxBodyMB":      true,
		"RequestLogDays": true,
		"Providers":      true,
		"RoutingGroups":  true,
		"DefaultGroup":   true,
		"ModelAliases":   true,
		"Tokens":         true,
		"Updater":        true,
	}

	typ := reflect.TypeOf(Config{})
	seen := map[string]bool{}
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if !f.IsExported() {
			continue
		}
		seen[f.Name] = true
		if !restartClassified[f.Name] && !hotReloadable[f.Name] {
			t.Errorf("Config.%s is not classified in reload_classification_test.go; update RestartRequiredDiff if restart is needed, or add to hotReloadable", f.Name)
		}
	}
	for name := range restartClassified {
		if !seen[name] {
			t.Errorf("stale field %q in restartClassified", name)
		}
	}
	for name := range hotReloadable {
		if !seen[name] {
			t.Errorf("stale field %q in hotReloadable", name)
		}
	}

	// Spot-check that changing a restart-required field reports it and changing a hot-reload field does not.
	base := &Config{Listen: "127.0.0.1:8080", Mode: "personal", DefaultGroup: "a"}
	hot := &Config{Listen: "127.0.0.1:8080", Mode: "personal", DefaultGroup: "b"}
	if diff := RestartRequiredDiff(base, hot); len(diff) != 0 {
		t.Fatalf("hot-reloadable change unexpectedly flagged restart: %v", diff)
	}
	cold := &Config{Listen: "127.0.0.1:9090", Mode: "personal", DefaultGroup: "a"}
	if diff := RestartRequiredDiff(base, cold); len(diff) != 1 || diff[0] != "listen" {
		t.Fatalf("expected [listen], got %v", diff)
	}
}
