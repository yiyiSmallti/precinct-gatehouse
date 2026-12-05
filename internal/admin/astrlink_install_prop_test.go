package admin

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"pgregory.net/rapid"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/live"
)

// Property tests for the AstrLink installer's ONNX Runtime source and its
// DNS (M03 and M04 in docs/property-tests.md).

// ortArchive builds an archive of the kind name says (.tgz/.tar.gz or a
// zip/wheel) holding lib under a directory, with content as its bytes.
func ortArchive(t interface{ Fatalf(string, ...any) }, name, lib, content string) []byte {
	var buf bytes.Buffer
	if strings.HasSuffix(name, ".zip") || strings.HasSuffix(name, ".whl") {
		zw := zip.NewWriter(&buf)
		for _, f := range []struct{ n, c string }{{"onnxruntime/__init__.py", "#"}, {"onnxruntime/capi/" + lib, content}} {
			w, err := zw.Create(f.n)
			if err != nil {
				t.Fatalf("zip: %v", err)
			}
			_, _ = io.WriteString(w, f.c)
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("zip: %v", err)
		}
		return buf.Bytes()
	}
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range []struct{ n, c string }{{"onnxruntime/README", "#"}, {"onnxruntime/lib/" + lib, content}} {
		if err := tw.WriteHeader(&tar.Header{Name: f.n, Mode: 0o644, Size: int64(len(f.c)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatalf("tar: %v", err)
		}
		_, _ = io.WriteString(tw, f.c)
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

// archiveTransport answers each URL with a scripted outcome: "ok" serves the
// archive body kept for that URL; it records the order of the requests.
type archiveTransport struct {
	mu      sync.Mutex
	outcome map[string]string
	body    map[string][]byte
	tried   []string
}

func (s *archiveTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	u := r.URL.String()
	s.mu.Lock()
	s.tried = append(s.tried, u)
	o, b := s.outcome[u], s.body[u]
	s.mu.Unlock()
	switch o {
	case "ok":
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b)), Request: r}, nil
	case "404":
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	case "neterr":
		return nil, fmt.Errorf("connection reset")
	}
	return &http.Response{StatusCode: 502, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
}

// TestProp_ORTFallsBackToPyPIWheels: the ONNX Runtime library comes from the
// GitHub release (through the mirrors in order, stopping at a 404) when any
// of them serves it; when none does, from the first PyPI mirror that serves
// the platform's onnxruntime wheel, the library taken out of the wheel; the
// installed library is exactly the one from that source, PyPI is not asked
// when GitHub served it, and the install fails only when every source
// failed (6dc5e67: a GitHub outage left the install failing although PyPI
// mirrors carry the same library).
func TestProp_ORTFallsBackToPyPIWheels(t *testing.T) {
	t.Setenv("GATEHOUSE_ASTRLINK_ORT_BASE", "")
	dir := t.TempDir()
	plats := make([]string, 0, len(astrlinkPlatforms))
	for p := range astrlinkPlatforms {
		plats = append(plats, p)
	}
	slices.Sort(plats)
	outcomes := []string{"ok", "404", "502", "neterr"}
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		n++
		spec := astrlinkPlatforms[rapid.SampledFrom(plats).Draw(t, "platform")]
		tr := &archiveTransport{outcome: map[string]string{}, body: map[string][]byte{}}
		raw := fmt.Sprintf("https://github.com/microsoft/onnxruntime/releases/download/v%s/%s", astrlinkORTVersion, spec.ORTArchive)
		var ghURLs, pypiURLs []string
		for _, m := range ghMirrorCandidates("") {
			ghURLs = append(ghURLs, applyGHMirror(raw, m))
		}
		for _, b := range defaultPyPIBases {
			pypiURLs = append(pypiURLs, strings.TrimRight(b, "/")+spec.ORTWheelPath)
		}
		// expected walk
		var want []string
		installed := ""
		ghDone := false
		for i, u := range ghURLs {
			o := rapid.SampledFrom(outcomes).Draw(t, fmt.Sprintf("gh%d", i))
			tr.outcome[u] = o
			content := fmt.Sprintf("lib from github #%d %d", i, n)
			tr.body[u] = ortArchive(t, spec.ORTArchive, spec.ORTLibName, content)
			if ghDone {
				continue
			}
			want = append(want, u)
			if o == "ok" {
				installed, ghDone = content, true
			} else if o == "404" {
				ghDone = true
			}
		}
		for i, u := range pypiURLs {
			o := rapid.SampledFrom(outcomes).Draw(t, fmt.Sprintf("pypi%d", i))
			tr.outcome[u] = o
			content := fmt.Sprintf("lib from pypi #%d %d", i, n)
			tr.body[u] = ortArchive(t, ".whl", spec.ORTLibName, content)
			if installed != "" {
				continue
			}
			want = append(want, u)
			if o == "ok" {
				installed = content
			}
		}
		dst := filepath.Join(dir, strconv.Itoa(n), spec.ORTLibName)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		err := ensureAstrlinkORT(context.Background(), &http.Client{Transport: tr}, dst, spec, "")
		got, _ := os.ReadFile(dst)
		ctx := fmt.Sprintf("outcomes %v, tried %v", tr.outcome, tr.tried)
		if installed == "" {
			if err == nil {
				t.Fatalf("every source failed but the install succeeded with %q: %s", got, ctx)
			}
		} else if err != nil || string(got) != installed {
			t.Fatalf("installed %q (err %v), want %q: %s", got, err, installed, ctx)
		}
		if !slices.Equal(tr.tried, want) {
			t.Fatalf("tried %v, want %v (outcomes %v)", tr.tried, want, tr.outcome)
		}
		entries, _ := os.ReadDir(filepath.Dir(dst))
		for _, e := range entries {
			if e.Name() != spec.ORTLibName {
				t.Fatalf("left behind %s: %s", e.Name(), ctx)
			}
		}
	})
}

// dnsStub is a minimal UDP DNS server: it answers A queries for the names it
// knows with 127.0.0.1, AAAA queries for them with no records, and anything
// else with NXDOMAIN.
type dnsStub struct {
	conn  net.PacketConn
	mu    sync.Mutex
	names map[string]bool
	asked map[string]int
}

func startDNSStub(t *testing.T) *dnsStub {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &dnsStub{conn: pc, names: map[string]bool{}, asked: map[string]int{}}
	t.Cleanup(func() { pc.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if resp := s.answer(buf[:n]); resp != nil {
				_, _ = pc.WriteTo(resp, from)
			}
		}
	}()
	return s
}

func (s *dnsStub) addr() string { return s.conn.LocalAddr().String() }

func (s *dnsStub) answer(q []byte) []byte {
	if len(q) < 12 || binary.BigEndian.Uint16(q[4:6]) != 1 {
		return nil
	}
	var labels []string
	i := 12
	for i < len(q) && q[i] != 0 {
		l := int(q[i])
		if l > 63 || i+1+l > len(q) {
			return nil
		}
		labels = append(labels, string(q[i+1:i+1+l]))
		i += 1 + l
	}
	if i+5 > len(q) {
		return nil
	}
	qEnd := i + 5
	qtype := binary.BigEndian.Uint16(q[i+1 : i+3])
	name := strings.ToLower(strings.Join(labels, "."))
	s.mu.Lock()
	known := s.names[name]
	s.asked[name]++
	s.mu.Unlock()
	resp := append([]byte{}, q[:2]...)
	flags := uint16(0x8180) // response, recursion desired and available
	if !known {
		flags |= 3 // NXDOMAIN
	}
	an := uint16(0)
	if known && qtype == 1 {
		an = 1
	}
	resp = binary.BigEndian.AppendUint16(resp, flags)
	resp = binary.BigEndian.AppendUint16(resp, 1)
	resp = binary.BigEndian.AppendUint16(resp, an)
	resp = binary.BigEndian.AppendUint16(resp, 0)
	resp = binary.BigEndian.AppendUint16(resp, 0)
	resp = append(resp, q[12:qEnd]...)
	if an == 1 {
		resp = append(resp, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 127, 0, 0, 1)
	}
	return resp
}

// TestProp_AstrlinkInstallResolvesThroughTheFallbackDNS: when the system
// resolver cannot resolve the download hosts, the one-click AstrLink install
// resolves them through the configured updater.fallback_dns servers (dead
// servers before a working one are skipped) and completes with exactly the
// files the hosts served (3f1d095: the installer used a plain HTTP client
// and failed wherever the system DNS could not reach GitHub or the model
// mirror, although the updater's fallback DNS was configured).
func TestProp_AstrlinkInstallResolvesThroughTheFallbackDNS(t *testing.T) {
	spec, ok := astrlinkPlatforms[runtime.GOOS+"/"+runtime.GOARCH]
	if !ok {
		t.Skip("no one-click install for " + runtime.GOOS + "/" + runtime.GOARCH)
	}
	dns := startDNSStub(t)
	// a UDP port with nobody listening: a dead DNS server
	dead, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := dead.LocalAddr().String()
	dead.Close()

	var mu sync.Mutex
	served := map[string]string{} // path suffix -> content
	hosts := map[string]int{}
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hosts[strings.ToLower(r.Host)]++
		var body string
		found := false
		for suffix, c := range served {
			if strings.HasSuffix(r.URL.Path, suffix) {
				body, found = c, true
				break
			}
		}
		mu.Unlock()
		if !found {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	defer web.Close()
	_, port, _ := net.SplitHostPort(web.Listener.Addr().String())

	for _, k := range []string{"GATEHOUSE_ASTRLINK_GH_BASE", "GATEHOUSE_ASTRLINK_ORT_BASE", "GATEHOUSE_ASTRLINK_SKIP_SHA256"} {
		t.Setenv(k, "")
	}
	root := t.TempDir()
	n := 0
	rapid.Check(t, func(t *rapid.T) {
		n++
		label := func(what string) string {
			return what + "-" + rapid.StringMatching(`[a-z0-9]{3,10}`).Draw(t, what) + "-" + strconv.Itoa(n) + ".invalid"
		}
		ghHost, ortHost, hfHost := label("gh"), label("ort"), label("hf")
		dns.mu.Lock()
		for _, h := range []string{ghHost, ortHost, hfHost} {
			dns.names[h] = true
		}
		dns.mu.Unlock()
		var servers []string
		for i, k := 0, rapid.IntRange(0, 2).Draw(t, "deadServers"); i < k; i++ {
			servers = append(servers, deadAddr)
		}
		servers = append(servers, dns.addr())
		if rapid.Bool().Draw(t, "trailingDead") {
			servers = append(servers, deadAddr)
		}

		token := strconv.Itoa(n) + "-" + rapid.StringMatching(`[a-z]{4}`).Draw(t, "token")
		files := map[string]string{"/" + spec.ReleaseAsset: "binary " + token}
		files["/"+spec.ORTArchive] = string(ortArchive(t, spec.ORTArchive, spec.ORTLibName, "ort "+token))
		for _, mf := range astrlinkModelFiles {
			files["/int8/"+mf.Name] = "model " + mf.Name + " " + token
		}
		mu.Lock()
		served = files
		clear(hosts)
		mu.Unlock()

		os.Setenv("GATEHOUSE_ASTRLINK_GH_BASE", "http://"+net.JoinHostPort(ghHost, port)+"/releases")
		os.Setenv("GATEHOUSE_ASTRLINK_ORT_BASE", "http://"+net.JoinHostPort(ortHost, port))
		os.Setenv("GATEHOUSE_ASTRLINK_SKIP_SHA256", "1")

		dir := filepath.Join(root, strconv.Itoa(n))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		quoted := make([]string, len(servers))
		for i, s := range servers {
			quoted[i] = strconv.Quote(s)
		}
		raw := fmt.Sprintf("listen: 127.0.0.1:0\nmode: personal\ndata_dir: %s\nupdater:\n  fallback_dns: [%s]\nproviders:\n  - name: local\n    base_url: http://127.0.0.1:11434/v1\n    target: local\n    models: [m]\n", dir, strings.Join(quoted, ", "))
		cfgPath := filepath.Join(dir, "config.yaml")
		if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Parse([]byte(raw), cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		mgr, err := live.New(cfg, func(next *config.Config, _ *live.Snapshot) (*live.Snapshot, error) {
			return &live.Snapshot{Cfg: next}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		s := New(Deps{Live: mgr, Version: "v0.9." + strconv.Itoa(n)})
		s.runAstrlinkInstall(spec, astrlinkInstallReq{MaxAction: "audit", HFMirror: "http://" + net.JoinHostPort(hfHost, port)})
		installing, step, msg, errStr := s.astrlink.snapshot()
		mu.Lock()
		asked := fmt.Sprint(hosts)
		mu.Unlock()
		ctx := fmt.Sprintf("fallback_dns %v, hosts %s/%s/%s, served hosts %s", servers, ghHost, ortHost, hfHost, asked)
		if installing || step != "done" {
			t.Fatalf("install ended at %q: %s %s: %s", step, msg, errStr, ctx)
		}
		paths := resolveAstrlinkPaths(mgr.Status().Snapshot.Cfg, spec)
		check := func(path, want string) {
			got, err := os.ReadFile(path)
			if err != nil || string(got) != want {
				t.Fatalf("%s holds %q (%v), want %q: %s", path, got, err, want, ctx)
			}
		}
		check(paths.BinPath, "binary "+token)
		check(paths.ORTPath, "ort "+token)
		for _, mf := range astrlinkModelFiles {
			check(filepath.Join(paths.ModelDir, mf.Name), "model "+mf.Name+" "+token)
		}
		if !slices.Contains(mgr.Status().Snapshot.Cfg.Redaction.Detectors, "astrlink") {
			t.Fatalf("installed but not configured: %s", ctx)
		}
		mu.Lock()
		defer mu.Unlock()
		for _, h := range []string{ghHost, ortHost, hfHost} {
			if hosts[net.JoinHostPort(h, port)] == 0 {
				t.Fatalf("nothing fetched from %s: %s", h, ctx)
			}
		}
	})
}
