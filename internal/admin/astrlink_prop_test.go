package admin

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"pgregory.net/rapid"
)

// Property tests for the AstrLink installer downloads; ids refer to
// docs/property-tests.md.

// scriptedTransport answers each URL with a scripted outcome and records the
// order of the requests.
type scriptedTransport struct {
	mu      sync.Mutex
	outcome map[string]string // url -> ok | 404 | 500 | neterr
	tried   []string
}

func (s *scriptedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	u := r.URL.String()
	s.mu.Lock()
	s.tried = append(s.tried, u)
	o := s.outcome[u]
	s.mu.Unlock()
	switch o {
	case "ok":
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("from " + u)), Request: r}, nil
	case "404":
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	case "neterr":
		return nil, errors.New("connection reset")
	}
	return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
}

// TestProp_GitHubDownloadsFallBackThroughMirrors: a GitHub download tries the
// configured mirror (if any), then GitHub itself, then each built-in mirror,
// each mirror once however it is written, stops at the first success (whose
// bytes are the file) and stops at a 404; a URL that is not on GitHub is
// fetched once through the configured mirror (23ad207, 6dc5e67).
func TestProp_GitHubDownloadsFallBackThroughMirrors(t *testing.T) {
	dir := t.TempDir()
	rapid.Check(t, func(t *rapid.T) {
		// the install API trims gh_mirror before it gets here
		mirror := rapid.SampledFrom([]string{"", "https://mirror.example/", "https://mirror.example", defaultGHMirrors[0], strings.TrimRight(defaultGHMirrors[1], "/")}).Draw(t, "ghMirror")
		onGitHub := rapid.IntRange(0, 4).Draw(t, "notGitHub") != 0
		raw := "https://github.com/acme/astrlink/releases/download/v1/astrlink.tar.gz"
		if !onGitHub {
			raw = "https://objects.example.com/astrlink.tar.gz"
		}
		cands := ghMirrorCandidates(mirror)
		// configured mirror first, then GitHub itself, and every built-in
		// mirror, none twice (a trailing slash does not make a new mirror)
		m := strings.TrimSpace(mirror)
		direct := 0
		if m != "" {
			direct = 1
			if cands[0] != m {
				t.Fatalf("ghMirrorCandidates(%q) = %q: configured mirror not first", mirror, cands)
			}
		}
		if len(cands) <= direct || cands[direct] != "" {
			t.Fatalf("ghMirrorCandidates(%q) = %q: GitHub itself not tried right after the configured mirror", mirror, cands)
		}
		keys := map[string]bool{}
		for _, c := range cands {
			if keys[strings.TrimRight(c, "/")] {
				t.Fatalf("ghMirrorCandidates(%q) = %q: %q twice", mirror, cands, c)
			}
			keys[strings.TrimRight(c, "/")] = true
		}
		for _, d := range defaultGHMirrors {
			if !keys[strings.TrimRight(d, "/")] {
				t.Fatalf("ghMirrorCandidates(%q) = %q: built-in mirror %q missing", mirror, cands, d)
			}
		}
		tr := &scriptedTransport{outcome: map[string]string{}}
		var urls []string
		if onGitHub {
			for _, m := range cands {
				urls = append(urls, applyGHMirror(raw, m))
			}
		} else {
			urls = []string{applyGHMirror(raw, mirror)}
		}
		for _, u := range urls {
			tr.outcome[u] = rapid.SampledFrom([]string{"ok", "404", "500", "neterr"}).Draw(t, "outcome")
		}
		dst := filepath.Join(dir, "astrlink")
		_ = os.Remove(dst)
		err := downloadGitHubFile(context.Background(), &http.Client{Transport: tr}, raw, mirror, dst, "", 0o644)
		// expected: the URLs in order up to the first success or 404
		var wantTried []string
		wantOK := false
		for _, u := range urls {
			wantTried = append(wantTried, u)
			if o := tr.outcome[u]; o == "ok" || o == "404" {
				wantOK = o == "ok"
				break
			}
		}
		if !slices.Equal(tr.tried, wantTried) {
			t.Fatalf("mirror %q: tried %q, want %q (outcomes %v)", mirror, tr.tried, wantTried, tr.outcome)
		}
		if (err == nil) != wantOK {
			t.Fatalf("mirror %q: err %v, want success=%v (outcomes %v)", mirror, err, wantOK, tr.outcome)
		}
		if wantOK {
			b, rerr := os.ReadFile(dst)
			if rerr != nil || string(b) != "from "+wantTried[len(wantTried)-1] {
				t.Fatalf("file holds %q (%v), want the body of %s", b, rerr, wantTried[len(wantTried)-1])
			}
		}
	})
}
