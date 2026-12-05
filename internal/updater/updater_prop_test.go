package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// Property tests for the updater; ids refer to docs/property-tests.md.

// TestProp_ParseImageRefSplitsEveryForm: registry, repository and reference
// come back exactly for any registry (with or without a port), repository
// depth, tag and digest; a digest wins over a tag written beside it, which is
// never left in the repository name (509e5f9).
func TestProp_ParseImageRefSplitsEveryForm(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		registry := rapid.SampledFrom([]string{"ghcr.io", "registry.example.com:5000", "localhost:5000", "127.0.0.1:8443"}).Draw(t, "registry")
		segs := rapid.SliceOfN(rapid.StringMatching(`[a-z0-9]([a-z0-9._-]{0,8}[a-z0-9])?`), 1, 3).Draw(t, "repo")
		repo := strings.Join(segs, "/")
		tag := ""
		if rapid.Bool().Draw(t, "hasTag") {
			tag = rapid.StringMatching(`[A-Za-z0-9_][A-Za-z0-9._-]{0,15}`).Draw(t, "tag")
		}
		digest := ""
		if rapid.Bool().Draw(t, "hasDigest") {
			digest = "sha256:" + rapid.StringMatching(`[0-9a-f]{64}`).Draw(t, "hex")
		}
		def := rapid.SampledFrom([]string{"", "latest", "stable"}).Draw(t, "defaultTag")
		ref := registry + "/" + repo
		if tag != "" {
			ref += ":" + tag
		}
		if digest != "" {
			ref += "@" + digest
		}
		if rapid.Bool().Draw(t, "scheme") {
			ref = "oci://" + ref
		}
		gotReg, gotRepo, gotRef, err := ParseImageRef(ref, def)
		if err != nil {
			t.Fatalf("ParseImageRef(%q): %v", ref, err)
		}
		wantRef := def
		if wantRef == "" {
			wantRef = "latest"
		}
		switch {
		case digest != "":
			wantRef = digest
		case tag != "" && wantRef == "latest":
			wantRef = tag
		}
		if gotReg != registry || gotRepo != repo || gotRef != wantRef {
			t.Fatalf("ParseImageRef(%q, %q) = %q %q %q, want %q %q %q", ref, def, gotReg, gotRepo, gotRef, registry, repo, wantRef)
		}
	})
}

func genSemver(t *rapid.T, label string) string {
	v := fmt.Sprintf("%d.%d.%d", rapid.IntRange(0, 3).Draw(t, label+"maj"), rapid.IntRange(0, 3).Draw(t, label+"min"), rapid.IntRange(0, 3).Draw(t, label+"pat"))
	if rapid.Bool().Draw(t, label+"pre") {
		v += "-" + rapid.SampledFrom([]string{"rc.1", "rc.2", "beta", "alpha.1", "1"}).Draw(t, label+"preid")
	}
	if rapid.Bool().Draw(t, label+"v") {
		v = "v" + v
	}
	return v
}

// TestProp_IsNewerVersion: between SemVer releases "newer" is a strict order
// (irreflexive, antisymmetric, agrees with CompareVersions); a manual-, local-
// or baseline- build accepts exactly the SemVer releases, and dev builds
// accept anything but themselves (f5d11e5: manual builds could never
// update).
func TestProp_IsNewerVersion(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		a, b := genSemver(t, "a"), genSemver(t, "b")
		if IsNewerVersion(a, a) {
			t.Fatalf("%s newer than itself", a)
		}
		if IsNewerVersion(a, b) && IsNewerVersion(b, a) {
			t.Fatalf("%s and %s both newer than each other", a, b)
		}
		cmp, ok := CompareVersions(a, b)
		if !ok || IsNewerVersion(a, b) != (cmp > 0) {
			t.Fatalf("IsNewerVersion(%s, %s)=%v, CompareVersions=%d,%v", a, b, IsNewerVersion(a, b), cmp, ok)
		}
		local := rapid.SampledFrom([]string{"manual-", "local-", "baseline-"}).Draw(t, "kind") + rapid.StringMatching(`[a-z0-9]{0,10}`).Draw(t, "suffix")
		remote := a
		valid := true
		if rapid.Bool().Draw(t, "badRemote") {
			remote = rapid.SampledFrom([]string{"latest", "1.2", "nightly-2026", "1.2.3-", "01.2.3", "main"}).Draw(t, "bad")
			valid = false
		}
		if got := IsNewerVersion(remote, local); got != valid {
			t.Fatalf("IsNewerVersion(%q, %q) = %v, want %v", remote, local, got, valid)
		}
		dev := rapid.SampledFrom([]string{"", "dev", "1.2.3-dev"}).Draw(t, "dev")
		if dev == "1.2.3-dev" {
			// a -dev suffix is also valid SemVer pre-release: ordinary order applies
			return
		}
		if got := IsNewerVersion(remote, dev); got != (strings.TrimSpace(remote) != dev) {
			t.Fatalf("IsNewerVersion(%q, %q) = %v", remote, dev, got)
		}
	})
}

// TestProp_SupervisorConfigIgnoresUnknownFields: the supervisor reads its
// few settings from a gateway config whatever other keys (from a newer or
// older gateway) appear at any level (#28, ce0fa1b: an unknown key made the
// supervisor fall back to defaults).
func TestProp_SupervisorConfigIgnoresUnknownFields(t *testing.T) {
	dir := t.TempDir()
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		n++
		listen := fmt.Sprintf("127.0.0.1:%d", rapid.IntRange(1024, 65000).Draw(t, "port"))
		admin := fmt.Sprintf("127.0.0.1:%d", rapid.IntRange(1024, 65000).Draw(t, "adminPort"))
		home := "/opt/gh-" + rapid.StringMatching(`[a-z]{1,8}`).Draw(t, "home")
		secs := rapid.IntRange(1, 120).Draw(t, "timeout")
		unknown := func(label, indent string) string {
			var b strings.Builder
			for i, k := 0, rapid.IntRange(0, 2).Draw(t, label); i < k; i++ {
				// the label keeps the top and tail keys (same level) apart: YAML
				// rejects a key defined twice in one mapping
				key := "future_" + label + "_" + rapid.StringMatching(`[a-z]{1,6}`).Draw(t, label+"key")
				val := rapid.SampledFrom([]string{"true", "42", "\"x\"", "[1, 2]", "\n" + indent + "  nested: 1"}).Draw(t, label+"val")
				fmt.Fprintf(&b, "%s%s_%d: %s\n", indent, key, i, val)
			}
			return b.String()
		}
		y := "listen: " + listen + "\n" + unknown("top", "") +
			"admin:\n  listen: " + admin + "\n" + unknown("admin", "  ") +
			"providers:\n  - name: p\n    base_url: http://127.0.0.1:1/v1\n" + unknown("prov", "    ") +
			"updater:\n  home_dir: " + home + "\n  health_timeout: " + fmt.Sprint(secs) + "s\n" + unknown("upd", "  ") +
			unknown("tail", "")
		path := filepath.Join(dir, fmt.Sprintf("c%d.yaml", n))
		if err := os.WriteFile(path, []byte(y), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadSupervisorConfig(path)
		if err != nil {
			t.Fatalf("config rejected:\n%s\n%v", y, err)
		}
		if cfg.Listen != listen || cfg.Admin.Listen != admin || cfg.Updater.HomeDir != home || cfg.Updater.HealthTimeout.D(0) != time.Duration(secs)*time.Second {
			t.Fatalf("config read as %+v from:\n%s", cfg, y)
		}
	})
}

// TestProp_ManifestMustMatchItsDigest: a manifest fetched by digest is
// accepted only when its bytes hash to that sha256 digest, and the digest
// reported is always the hash of the bytes received, never a header
// (509e5f9: registry-supplied Docker-Content-Digest was trusted).
func TestProp_ManifestMustMatchItsDigest(t *testing.T) {
	var mu sync.Mutex
	var body []byte
	var hdrDigest string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		b, h := body, hdrDigest
		mu.Unlock()
		if h != "" {
			w.Header().Set("Docker-Content-Digest", h)
		}
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		_, _ = w.Write(b)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	src := &OCISource{InsecureHTTP: true, HTTPClient: NewHTTPClient(0, nil)}
	rapid.Check(t, func(t *rapid.T) {
		mu.Lock()
		defer mu.Unlock()
		body = []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":"sha256:%s","size":%d}}`,
			strings.Repeat("a", 64), rapid.IntRange(0, 1000).Draw(t, "size")))
		sum := sha256.Sum256(body)
		real := "sha256:" + hex.EncodeToString(sum[:])
		other := "sha256:" + strings.Repeat("0", 64)
		hdrDigest = rapid.SampledFrom([]string{"", real, other}).Draw(t, "header")
		ref := rapid.SampledFrom([]string{"latest", real, real[:7] + strings.ToUpper(real[7:]), other, "sha512:" + strings.Repeat("1", 128)}).Draw(t, "ref")
		if rapid.Bool().Draw(t, "tamper") {
			body = append(body, ' ')
		}
		sum = sha256.Sum256(body)
		got := "sha256:" + hex.EncodeToString(sum[:])
		mu.Unlock()
		_, digest, err := src.fetchManifest(context.Background(), host, "smallti/gatehouse", ref)
		mu.Lock()
		byDigest := strings.Contains(ref, ":")
		wantOK := !byDigest || strings.EqualFold(ref, got)
		if (err == nil) != wantOK {
			t.Fatalf("ref %s, body hash %s, header %q: err %v", ref, got, hdrDigest, err)
		}
		if err == nil && digest != got {
			t.Fatalf("reported digest %s, body hash %s (header %q)", digest, got, hdrDigest)
		}
	})
}
