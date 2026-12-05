package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
	"pgregory.net/rapid"
)

// Property tests for the updater review rounds f4ff4c4, a5ea1a1, 25969dc,
// f5d11e5, 509e5f9, f02f555 and 4beb7e3 (U05a-U05m in
// docs/property-tests.md).

var discardLog = slog.New(slog.NewTextHandler(io.Discard, nil))

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// TestProp_RelativeHomeDirFollowsTheConfigFile: a relative updater.home_dir
// is resolved against the config file's directory, never the working
// directory, and the supervisor's --home (GATEHOUSE_HOME) is used when the
// config names none (f4ff4c4).
func TestProp_RelativeHomeDirFollowsTheConfigFile(t *testing.T) {
	old, had := os.LookupEnv(EnvHomeDir)
	defer func() {
		if had {
			os.Setenv(EnvHomeDir, old)
		} else {
			os.Unsetenv(EnvHomeDir)
		}
	}()
	seg := rapid.StringMatching(`[a-z][a-z0-9_]{0,6}`)
	rapid.Check(t, func(t *rapid.T) {
		cfgDir := "/" + strings.Join(rapid.SliceOfN(seg, 1, 3).Draw(t, "cfgDir"), "/")
		cfgPath := filepath.Join(cfgDir, "config.yaml")
		parts := rapid.SliceOfN(seg, 1, 3).Draw(t, "home")
		if rapid.Bool().Draw(t, "dotPrefix") {
			parts = append([]string{".."}, parts...)
		}
		rel := filepath.Join(parts...)
		exe := "/opt/tools/gatehouse"
		if got, want := ResolveHomeDir(rel, cfgPath, exe), filepath.Join(cfgDir, rel); got != want {
			t.Fatalf("home_dir %q with config %s: got %q, want %q", rel, cfgPath, got, want)
		}
		abs := "/" + rel
		if got := ResolveHomeDir(abs, cfgPath, exe); got != filepath.Clean(abs) {
			t.Fatalf("absolute home_dir %q: got %q", abs, got)
		}
		envHome := "/" + strings.Join(rapid.SliceOfN(seg, 1, 3).Draw(t, "envHome"), "/")
		os.Setenv(EnvHomeDir, envHome)
		if got := resolveManagerHome("", cfgPath, exe); got != envHome {
			t.Fatalf("GATEHOUSE_HOME=%s and no home_dir: got %q", envHome, got)
		}
		if got := resolveManagerHome(rel, cfgPath, exe); got != filepath.Join(cfgDir, rel) {
			t.Fatalf("home_dir %q must win over GATEHOUSE_HOME: got %q", rel, got)
		}
		os.Unsetenv(EnvHomeDir)
	})
}

// TestProp_FailedUpdateMatchPrefersDigest: a failed update suppresses an
// offered release by digest when both sides have one, and by version only
// otherwise, so a rebuilt image under the same version tag is retried
// (f4ff4c4, kept by f02f555's matchesFailedUpdate).
func TestProp_FailedUpdateMatchPrefersDigest(t *testing.T) {
	val := func(t *rapid.T, label string, pool ...string) string {
		return rapid.SampledFrom(append([]string{""}, pool...)).Draw(t, label)
	}
	rapid.Check(t, func(t *rapid.T) {
		var failed *FailedUpdate
		if rapid.IntRange(0, 5).Draw(t, "hasFailed") > 0 {
			failed = &FailedUpdate{Version: val(t, "fv", "v1", "v2", " v1 "), Digest: val(t, "fd", "sha256:a", "sha256:b")}
		}
		ver, dig := val(t, "ver", "v1", "v2"), val(t, "dig", "sha256:a", "sha256:b", "sha256:a ")
		got := matchesFailedUpdate(failed, ver, dig)
		want := false
		if failed != nil {
			fd, d := strings.TrimSpace(failed.Digest), strings.TrimSpace(dig)
			fv, v := strings.TrimSpace(failed.Version), strings.TrimSpace(ver)
			if fd != "" && d != "" {
				want = fd == d
			} else {
				want = fv != "" && fv == v
			}
		}
		if got != want {
			t.Fatalf("failed %+v, offered %q %q: matched=%v, want %v", failed, ver, dig, got, want)
		}
	})
}

// TestProp_ConfirmBootClearsPendingOnlyForTheRunningRelease: a process
// started outside the supervisor confirms a pending update only when its own
// executable is the target release's binary (or a byte-identical
// bin/gatehouse copy), never because version files already name the target
// (f5d11e5).
func TestProp_ConfirmBootClearsPendingOnlyForTheRunningRelease(t *testing.T) {
	t.Setenv(EnvSupervised, "")
	rapid.Check(t, func(t *rapid.T) {
		home, err := os.MkdirTemp("", "gh-confirm-prop-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(home)
		st := NewStore(home)
		st.PreflightFunc = func(context.Context, string, string) error { return nil }
		oldData := "old-binary"
		if rapid.Bool().Draw(t, "sameBytes") {
			oldData = "new-binary"
		}
		for _, r := range []struct{ ver, data string }{{"v1.0.0", oldData}, {"v2.0.0", "new-binary"}} {
			dir := filepath.Join(home, "stage-"+r.ver)
			_ = os.MkdirAll(dir, 0o755)
			art := stageArtifact(t, dir, r.ver, r.data, false, false)
			if _, err := st.Install(context.Background(), InstallRequest{Version: r.ver, Digest: "sha256:" + r.ver, Artifact: art, KeepReleases: 10, RecordPending: true}); err != nil {
				t.Fatal(err)
			}
		}
		target := filepath.Join(st.ReleasesDir(), "v2.0.0", binaryFilename())
		elsewhere := filepath.Join(home, "elsewhere-gatehouse")
		exe := ""
		want := false
		switch how := rapid.SampledFrom([]string{"binLink", "targetFile", "otherRelease", "copyElsewhere", "binCopySame", "binCopyDiff"}).Draw(t, "exe"); how {
		case "binLink":
			exe, want = st.BinLink(), true
		case "targetFile":
			exe, want = target, true
		case "otherRelease":
			exe = filepath.Join(st.ReleasesDir(), "v1.0.0", binaryFilename())
		case "copyElsewhere":
			_ = os.WriteFile(elsewhere, []byte("new-binary"), 0o755)
			exe = elsewhere
		case "binCopySame", "binCopyDiff":
			data := "new-binary"
			if how == "binCopyDiff" {
				data = "tampered-binary"
			}
			_ = os.Remove(st.BinLink())
			_ = os.WriteFile(st.BinLink(), []byte(data), 0o755)
			exe, want = st.BinLink(), how == "binCopySame"
		}
		curVer := rapid.SampledFrom([]string{"v1.0.0", "v2.0.0"}).Draw(t, "processVersion")
		m := NewManager(Deps{CurrentVersion: curVer, CurrentBinary: exe, StaticConfig: &config.Updater{HomeDir: home}, Log: discardLog})
		m.ConfirmBoot()
		p, err := st.ReadPending()
		if err != nil {
			t.Fatal(err)
		}
		if cleared := p == nil; cleared != want {
			t.Fatalf("running %s (process version %s): pending cleared=%v, want %v", exe, curVer, cleared, want)
		}
	})
}

// TestProp_PendingKeptWhileAutoRollbackFails: when a new release fails to
// start, the supervisor clears .update_pending only after it switched back
// to the previous release (and then records the failure); if that rollback
// fails the pending update stays for the next retry (25969dc).
func TestProp_PendingKeptWhileAutoRollbackFails(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel() // no backoff sleeps
	rapid.Check(t, func(t *rapid.T) {
		home, err := os.MkdirTemp("", "gh-pending-prop-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(home)
		st := NewStore(home)
		st.PreflightFunc = func(context.Context, string, string) error { return nil }
		installed := map[string]bool{}
		for _, v := range []string{"v1.0.0", "v2.0.0"} {
			if rapid.Bool().Draw(t, "install-"+v) || v == "v2.0.0" {
				dir := filepath.Join(home, "stage-"+v)
				_ = os.MkdirAll(dir, 0o755)
				if _, err := st.Install(context.Background(), InstallRequest{Version: v, Digest: "sha256:" + v, Artifact: stageArtifact(t, dir, v, "bin-"+v, false, false), KeepReleases: 10}); err != nil {
					t.Fatal(err)
				}
				installed[v] = true
			}
		}
		prev := rapid.SampledFrom([]string{"", "v1.0.0", "v2.0.0", "v0.9.0"}).Draw(t, "previous")
		pending := &PendingUpdate{TargetVersion: "v2.0.0", TargetDigest: "sha256:v2.0.0", PreviousVersion: prev, PreviousDigest: "sha256:" + prev}
		if err := st.WritePending(pending); err != nil {
			t.Fatal(err)
		}
		_, _ = handlePendingFailure(cancelled, st, pending, "start failed", 0, discardLog)
		p, _ := st.ReadPending()
		f, _ := st.ReadFailed()
		rollsBack := prev != "" && prev != pending.TargetVersion
		switch {
		case rollsBack && installed[prev]:
			if p != nil || f == nil || f.Version != "v2.0.0" || st.CurrentVersion() != prev {
				t.Fatalf("rollback to %s succeeded: pending %+v failed %+v current %s", prev, p, f, st.CurrentVersion())
			}
		case rollsBack:
			if p == nil || f != nil {
				t.Fatalf("rollback to missing %s failed: pending %+v (want kept), failed %+v (want none)", prev, p, f)
			}
		default:
			if p != nil {
				t.Fatalf("nothing to roll back to (previous %q): pending %+v not cleared", prev, p)
			}
		}
	})
}

// TestProp_HealthCheckAcceptsOnlyTheLaunchedHealthyChild: the supervisor's
// post-update health probe accepts only HTTP 200 with status "ok" (not
// "degraded", 4beb7e3), rejects an answer carrying another boot's ack and,
// for a newly launched release, one carrying no ack (f02f555: a stray
// instance on the port passed the probe), and accepts the launched release
// when it answers correctly.
func TestProp_HealthCheckAcceptsOnlyTheLaunchedHealthyChild(t *testing.T) {
	var mu sync.Mutex
	var code int
	var body, ack string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if ack != "" {
			w.Header().Set(HeaderBootAck, ack)
		}
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	client := srv.Client()
	rapid.Check(t, func(t *rapid.T) {
		nonce := rapid.SampledFrom([]string{"", "n0nce1", "n0nce2"}).Draw(t, "nonce")
		expect := healthExpectation{BootNonce: nonce}
		if rapid.Bool().Draw(t, "newRelease") {
			expect.ExpectedVersion = "v1.2.0"
			expect.RequireBootAck = nonce != ""
		}
		status := rapid.SampledFrom([]string{"ok", "ok", "ok", "degraded", "starting"}).Draw(t, "status")
		ver := rapid.SampledFrom([]string{"v1.2.0", "1.2.0", "v1.1.0", ""}).Draw(t, "version")
		ackKind := rapid.SampledFrom([]string{"none", "right", "other"}).Draw(t, "ack")
		c := rapid.SampledFrom([]int{200, 200, 200, 503}).Draw(t, "code")
		mu.Lock()
		code = c
		body = fmt.Sprintf(`{"status":%q,"version":%q,"detectors_unavailable":["d"]}`, status, ver)
		switch ackKind {
		case "none":
			ack = ""
		case "right":
			ack = BootAck(nonce)
		default:
			ack = BootAck("someone-else")
		}
		mu.Unlock()
		err := checkEndpointHealth(context.Background(), client, srv.URL, "", expect)
		if c != 200 || status != "ok" {
			if err == nil {
				t.Fatalf("HTTP %d status %q accepted", c, status)
			}
			return
		}
		if nonce != "" && ackKind == "other" && err == nil {
			t.Fatalf("answer acked another boot (nonce %q) accepted", nonce)
		}
		if expect.RequireBootAck && ackKind == "none" && err == nil {
			t.Fatalf("new release without boot ack accepted")
		}
		good := ver != "v1.1.0" && (expect.ExpectedVersion == "" || ver != "") && (nonce == "" || ackKind == "right")
		if good && err != nil {
			t.Fatalf("launched child answering %q version %q ack %s rejected: %v", status, ver, ackKind, err)
		}
	})
}

// TestProp_GitHubPinnedTagFetchesThatRelease: with updater.tag set, the
// GitHub source fetches exactly that release and refuses a draft; with no
// tag or "latest" it follows releases/latest (f4ff4c4: the tag was ignored).
func TestProp_GitHubPinnedTagFetchesThatRelease(t *testing.T) {
	var mu sync.Mutex
	draft := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		d := draft
		mu.Unlock()
		const p = "/repos/acme/gatehouse/releases/"
		switch {
		case r.URL.Path == p+"latest":
			_ = json.NewEncoder(w).Encode(ghRelease{TagName: "v9.9.9"})
		case strings.HasPrefix(r.URL.Path, p+"tags/"):
			_ = json.NewEncoder(w).Encode(ghRelease{TagName: strings.TrimPrefix(r.URL.Path, p+"tags/"), Draft: d})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	rapid.Check(t, func(t *rapid.T) {
		tag := rapid.SampledFrom([]string{"", "latest", "v1.2.3", "v1.3.0-rc.1", "v0.9.0"}).Draw(t, "tag")
		d := rapid.Bool().Draw(t, "draft")
		mu.Lock()
		draft = d
		mu.Unlock()
		g := &GitHubSource{Repo: "acme/gatehouse", Tag: tag, APIURL: srv.URL, HTTPClient: srv.Client()}
		rel, err := g.fetchRelease(context.Background())
		pinned := tag != "" && tag != "latest"
		switch {
		case pinned && d:
			if err == nil {
				t.Fatalf("draft release %s accepted", tag)
			}
		case pinned:
			if err != nil || rel.TagName != tag {
				t.Fatalf("pinned %s: got %+v err %v", tag, rel, err)
			}
		default:
			if err != nil || rel.TagName != "v9.9.9" {
				t.Fatalf("tag %q: got %+v err %v, want latest", tag, rel, err)
			}
		}
	})
}

// TestProp_GitHubAssetMustMatchItsDigest: a downloaded release asset is kept
// only when it fits the size limit and, when GitHub advertises a digest,
// hashes to that sha256 digest; a rejected download leaves no file behind
// (4beb7e3).
func TestProp_GitHubAssetMustMatchItsDigest(t *testing.T) {
	var mu sync.Mutex
	var payload []byte
	var chunked bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		b, c := payload, chunked
		mu.Unlock()
		if !c {
			w.Header().Set("Content-Length", fmt.Sprint(len(b)))
		} else {
			w.(http.Flusher).Flush()
		}
		_, _ = w.Write(b)
	}))
	defer srv.Close()
	dir := t.TempDir()
	rapid.Check(t, func(t *rapid.T) {
		data := rapid.SliceOfN(rapid.Byte(), 0, 64).Draw(t, "data")
		maxSize := max(1, int64(len(data)+rapid.IntRange(-2, 2).Draw(t, "maxSizeDelta")))
		real := "sha256:" + sha256Hex(data)
		dig := rapid.SampledFrom([]string{"", real, "sha256:" + strings.ToUpper(real[7:]), "sha256:" + sha256Hex(append(data, 'x')), "sha512:" + strings.Repeat("0", 128)}).Draw(t, "digest")
		ch := rapid.Bool().Draw(t, "chunked")
		mu.Lock()
		payload, chunked = data, ch
		mu.Unlock()
		dest := filepath.Join(dir, "asset")
		_ = os.Remove(dest)
		g := &GitHubSource{HTTPClient: srv.Client()}
		err := g.downloadAsset(context.Background(), &ghAsset{Name: "gatehouse.tar.gz", Digest: dig, BrowserDownloadURL: srv.URL}, dest, maxSize)
		want := int64(len(data)) <= maxSize && (dig == "" || (strings.HasPrefix(dig, "sha256:") && strings.EqualFold(dig, real)))
		if (err == nil) != want {
			t.Fatalf("%d bytes, max %d, digest %q (real %s): err %v", len(data), maxSize, dig, real, err)
		}
		if _, serr := os.Stat(dest); err != nil && serr == nil {
			t.Fatalf("rejected download (%v) left %s behind", err, dest)
		}
	})
}

// ociBlobServer serves one blob, a manifest and its config for an OCI
// registry reached over plain HTTP.
type ociBlobServer struct {
	mu       sync.Mutex
	blob     []byte
	chunked  bool
	config   []byte
	cfgRef   string
	manifest []byte
}

func (s *ociBlobServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b []byte
	switch {
	case strings.Contains(r.URL.Path, "/manifests/"):
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		b = s.manifest
	case s.cfgRef != "" && strings.HasSuffix(r.URL.Path, "/blobs/"+s.cfgRef):
		b = s.config
	default:
		b = s.blob
	}
	if !s.chunked {
		w.Header().Set("Content-Length", fmt.Sprint(len(b)))
		_, _ = w.Write(b)
		return
	}
	// flush before the body so the response really is chunked, without a
	// Content-Length the server would otherwise add
	w.(http.Flusher).Flush()
	_, _ = w.Write(b)
}

// TestProp_OCIBlobMustMatchItsManifestEntry: a layer is kept only when it
// hashes to its digest, fits the layer size limit and, when the manifest
// declares a size, has exactly that size; a rejected layer leaves no file
// behind (f02f555).
func TestProp_OCIBlobMustMatchItsManifestEntry(t *testing.T) {
	reg := &ociBlobServer{}
	srv := httptest.NewServer(reg)
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	dir := t.TempDir()
	rapid.Check(t, func(t *rapid.T) {
		data := rapid.SliceOfN(rapid.Byte(), 0, 64).Draw(t, "data")
		served := data
		if rapid.IntRange(0, 4).Draw(t, "tamper") == 0 {
			served = append(append([]byte(nil), data...), 'x')
		}
		maxSize := max(1, int64(len(data)+rapid.IntRange(-2, 2).Draw(t, "maxSizeDelta")))
		declared := int64(rapid.SampledFrom([]int{0, 0, len(data), len(data) - 1, len(data) + 1}).Draw(t, "declared"))
		ch := rapid.Bool().Draw(t, "chunked")
		reg.mu.Lock()
		reg.blob, reg.chunked = served, ch
		reg.mu.Unlock()
		dest := filepath.Join(dir, "layer")
		_ = os.Remove(dest)
		o := &OCISource{InsecureHTTP: true, HTTPClient: srv.Client(), MaxLayerSize: maxSize}
		err := o.downloadBlob(context.Background(), host, "smallti/gatehouse", "sha256:"+sha256Hex(data), declared, dest)
		n := int64(len(served))
		want := declared >= 0 && declared <= maxSize && n <= maxSize && (declared == 0 || declared == n) && string(served) == string(data)
		if (err == nil) != want {
			t.Fatalf("served %d bytes (tampered=%v), declared %d, max %d: err %v", n, len(served) != len(data), declared, maxSize, err)
		}
		if _, serr := os.Stat(dest); err != nil && serr == nil {
			t.Fatalf("rejected layer (%v) left %s behind", err, dest)
		}
	})
}

// TestProp_OCICheckTrustsOnlyVerifiedConfigAndNamesTheRef: the version and
// revision labels come from the image config only when the config blob
// hashes to the digest the manifest names, and the reported image URL uses
// "@" for a digest reference and ":" for a tag (509e5f9).
func TestProp_OCICheckTrustsOnlyVerifiedConfigAndNamesTheRef(t *testing.T) {
	reg := &ociBlobServer{}
	srv := httptest.NewServer(reg)
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	rapid.Check(t, func(t *rapid.T) {
		ver := rapid.SampledFrom([]string{"v1.2.3", "v2.0.0-rc.1"}).Draw(t, "version")
		cfg := []byte(fmt.Sprintf(`{"config":{"Labels":{"org.opencontainers.image.version":%q,"org.opencontainers.image.revision":"abc"}}}`, ver))
		cfgDigest := "sha256:" + sha256Hex(cfg)
		served := cfg
		if rapid.Bool().Draw(t, "tamperConfig") {
			served = []byte(`{"config":{"Labels":{"org.opencontainers.image.version":"v6.6.6","org.opencontainers.image.revision":"evil"}}}`)
		}
		manifest := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":%q,"size":%d},"layers":[]}`, cfgDigest, len(cfg)))
		mDigest := "sha256:" + sha256Hex(manifest)
		reg.mu.Lock()
		reg.manifest, reg.config, reg.cfgRef, reg.chunked = manifest, served, cfgDigest, false
		reg.mu.Unlock()
		tag := rapid.SampledFrom([]string{"latest", "v1.2.3", mDigest}).Draw(t, "ref")
		o := &OCISource{Image: host + "/smallti/gatehouse", Tag: tag, InsecureHTTP: true, HTTPClient: srv.Client()}
		info, err := o.Check(context.Background())
		if err != nil {
			t.Fatalf("check %s: %v", tag, err)
		}
		wantVer, wantRev := ver, "abc"
		if string(served) != string(cfg) {
			wantVer, wantRev = "", ""
		}
		if info.Version != wantVer || info.Commit != wantRev {
			t.Fatalf("config tampered=%v: version %q commit %q, want %q %q", string(served) != string(cfg), info.Version, info.Commit, wantVer, wantRev)
		}
		sep := ":"
		if strings.HasPrefix(tag, "sha256:") {
			sep = "@"
		}
		if want := host + "/smallti/gatehouse" + sep + tag; info.URL != want {
			t.Fatalf("ref %s: URL %q, want %q", tag, info.URL, want)
		}
	})
}

// scriptedSource is an ArtifactSource whose check result, downloaded
// artifact and side effects are set per case.
type scriptedSource struct {
	remote     RemoteInfo
	artifact   RemoteInfo
	failDL     bool
	onCheck    func()
	onDownload func()
	downloads  atomic.Int32
}

func (s *scriptedSource) Check(context.Context) (*RemoteInfo, error) {
	if s.onCheck != nil {
		s.onCheck()
	}
	cp := s.remote
	return &cp, nil
}

func (s *scriptedSource) Download(_ context.Context, outDir string) (*DownloadedArtifact, error) {
	s.downloads.Add(1)
	if s.onDownload != nil {
		s.onDownload()
	}
	if s.failDL {
		return nil, errors.New("injected download failure")
	}
	data := []byte("gatehouse-" + s.artifact.Version + "-" + s.artifact.Digest)
	bin := filepath.Join(outDir, binaryFilename())
	if err := os.WriteFile(bin, data, 0o755); err != nil {
		return nil, err
	}
	return &DownloadedArtifact{Version: s.artifact.Version, Remote: s.artifact, Verified: VerifiedArtifact{Version: s.artifact.Version, BinaryPath: bin, BinarySHA256: sha256Hex(data)}}, nil
}

type drainRecorder struct {
	mu    sync.Mutex
	calls []bool
}

func (d *drainRecorder) set(v bool) { d.mu.Lock(); d.calls = append(d.calls, v); d.mu.Unlock() }
func (d *drainRecorder) state() (bool, int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.calls) == 0 {
		return false, 0
	}
	return d.calls[len(d.calls)-1], len(d.calls)
}

// TestProp_ApplyNeedsARestartPathAndEndsDraining: an apply that needs a
// restart is refused before anything is downloaded when the gateway cannot
// restart itself (f4ff4c4); an apply that will restart stops admitting
// requests first and, whenever it then fails, admits them again and leaves
// no pending update behind (f4ff4c4), while a successful restart leaves
// admission closed for the restart (a5ea1a1, 4beb7e3).
func TestProp_ApplyNeedsARestartPathAndEndsDraining(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		home, err := os.MkdirTemp("", "gh-apply-prop-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(home)
		running := filepath.Join(home, "running-gatehouse")
		_ = os.WriteFile(running, []byte("running"), 0o755)
		src := &scriptedSource{
			remote:   RemoteInfo{Source: "oci", Version: "v0.2.0", Digest: "sha256:" + strings.Repeat("2", 64)},
			artifact: RemoteInfo{Source: "oci", Version: "v0.2.0", Digest: "sha256:" + strings.Repeat("2", 64)},
			failDL:   rapid.IntRange(0, 3).Draw(t, "failDownload") == 0,
		}
		drain := &drainRecorder{}
		var restarts atomic.Int32
		supervised := rapid.Bool().Draw(t, "supervised")
		manualOK := rapid.Bool().Draw(t, "manualRestartOK")
		deps := Deps{
			CurrentVersion:  "v0.1.0",
			CurrentBinary:   running,
			StaticConfig:    &config.Updater{Enabled: true, Source: "oci", Image: "registry.example.com/smallti/gatehouse", HomeDir: home},
			ManualRestartOK: manualOK,
			SetDraining:     drain.set,
			NewSource:       func(config.Updater, string) (ArtifactSource, error) { return src, nil },
			Log:             discardLog,
		}
		if supervised {
			deps.RequestRestart = func() { restarts.Add(1) }
		}
		m := NewManager(deps)
		failPreflight := rapid.IntRange(0, 3).Draw(t, "failPreflight") == 0
		m.Store().PreflightFunc = func(context.Context, string, string) error {
			if failPreflight {
				return errors.New("injected preflight failure")
			}
			return nil
		}
		// a non-empty directory at bin/gatehouse makes the cutover itself
		// fail, after admission was closed
		failInstall := rapid.IntRange(0, 3).Draw(t, "failInstall") == 0
		if failInstall {
			_ = os.MkdirAll(filepath.Join(m.Store().BinLink(), "occupied"), 0o755)
		}
		noRestart := rapid.Bool().Draw(t, "noRestart")
		res, err := m.Apply(context.Background(), ApplyOptions{NoRestart: noRestart, Force: rapid.Bool().Draw(t, "force")})
		draining, calls := drain.state()
		if !noRestart && !supervised && !manualOK {
			if !errors.Is(err, ErrRestartUnavailable) || src.downloads.Load() != 0 || m.Store().CurrentVersion() != "" || calls != 0 {
				t.Fatalf("unsupervised apply: err %v, downloads %d, current %q, drain calls %d", err, src.downloads.Load(), m.Store().CurrentVersion(), calls)
			}
			return
		}
		willRestart := !noRestart && supervised
		fails := src.failDL || failPreflight || failInstall
		if fails {
			if err == nil || m.Store().CurrentVersion() != "" {
				t.Fatalf("injected failure: err %v current %q", err, m.Store().CurrentVersion())
			}
			if draining {
				t.Fatalf("failed apply left admission closed (drain calls %v)", drain.calls)
			}
			if p, _ := m.Store().ReadPending(); p != nil {
				t.Fatalf("failed apply left a pending update %+v for the supervisor (f4ff4c4)", p)
			}
			return
		}
		if err != nil || !strings.HasPrefix(res.Version, "v0.2.0") {
			t.Fatalf("apply: %+v err %v", res, err)
		}
		if draining != willRestart {
			t.Fatalf("successful apply (restart=%v): admission closed=%v, drain calls %v", willRestart, draining, drain.calls)
		}
	})
}

// TestProp_BackgroundAutoApplyInstallsOnlyTheCheckedRelease: the background
// cycle installs an update only if auto-apply is still enabled after the
// check and still enabled right before the cutover (25969dc), the source did
// not change, and the downloaded artifact is the exact release that was
// checked, is still an update and is not a previously failed one (f02f555:
// a tag that moved between check and download was installed).
func TestProp_BackgroundAutoApplyInstallsOnlyTheCheckedRelease(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		home, err := os.MkdirTemp("", "gh-auto-prop-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(home)
		running := filepath.Join(home, "running-gatehouse")
		_ = os.WriteFile(running, []byte("running"), 0o755)
		cfg := &config.Updater{Enabled: true, AutoApply: true, Source: "oci", Image: "registry.example.com/smallti/gatehouse", HomeDir: home}
		checked := RemoteInfo{Source: "oci", Version: "v0.2.0", Digest: "sha256:" + strings.Repeat("2", 64)}
		got := checked
		drift := rapid.SampledFrom([]string{"none", "none", "digest", "version"}).Draw(t, "drift")
		switch drift {
		case "digest":
			got.Digest = "sha256:" + strings.Repeat("3", 64)
		case "version":
			got.Version = "v0.3.0"
		}
		toggle := rapid.SampledFrom([]string{"none", "none", "disable", "autoOff", "source"}).Draw(t, "toggle")
		when := rapid.SampledFrom([]string{"check", "download"}).Draw(t, "when")
		if toggle == "source" {
			when = "check"
		}
		flip := func() {
			switch toggle {
			case "disable":
				cfg.Enabled = false
			case "autoOff":
				cfg.AutoApply = false
			case "source":
				cfg.Source = "github"
				cfg.GitHubRepo = "acme/gatehouse"
			}
		}
		src := &scriptedSource{remote: checked, artifact: got}
		if when == "check" {
			src.onCheck = flip
		} else {
			src.onDownload = flip
		}
		m := NewManager(Deps{
			CurrentVersion: "v0.1.0",
			CurrentBinary:  running,
			StaticConfig:   cfg,
			RequestRestart: func() {},
			NewSource:      func(config.Updater, string) (ArtifactSource, error) { return src, nil },
			Log:            discardLog,
		})
		m.Store().PreflightFunc = func(context.Context, string, string) error { return nil }
		failedOn := rapid.SampledFrom([]string{"none", "none", "checked", "downloaded"}).Draw(t, "failedBefore")
		switch failedOn {
		case "checked":
			_ = m.Store().WriteFailed(&FailedUpdate{Version: checked.Version, Digest: checked.Digest, At: time.Now()})
		case "downloaded":
			_ = m.Store().WriteFailed(&FailedUpdate{Version: got.Version, Digest: got.Digest, At: time.Now()})
		}
		m.runBackgroundCycle(context.Background())
		installed := m.Store().CurrentVersion() != ""
		want := toggle == "none" && drift == "none" && failedOn == "none"
		if installed != want {
			t.Fatalf("toggle %s during %s, drift %s, failed %s: installed=%v (current %q), want %v",
				toggle, when, drift, failedOn, installed, m.Store().CurrentVersion(), want)
		}
	})
}
