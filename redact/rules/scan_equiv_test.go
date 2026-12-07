package rules

import (
	"math/rand"
	"os"
	"reflect"
	"strings"
	"testing"
)

// detectReference is Detect without scopes: every pattern's regexp runs over
// the whole text, which is the contract the scopes in scan.go must keep.
func detectReference(d *Detector, text string) []Finding {
	var out []Finding
	taken := func(s, e int) bool {
		for _, f := range out {
			if s < f.End && e > f.Start {
				return true
			}
		}
		return false
	}
	record := func(p pattern, m []int) {
		s, e := m[2*p.group], m[2*p.group+1]
		if s < 0 {
			return
		}
		if p.edge != nil && !p.edge(text, s, e) {
			return
		}
		if p.check != nil && !p.check(text[s:e]) {
			return
		}
		if p.ctx && orderCtx.MatchString(text[max(0, s-40):s]) {
			return
		}
		if taken(s, e) {
			return
		}
		out = append(out, Finding{Kind: p.kind, Start: s, End: e})
	}
	all := func(p pattern) {
		for _, m := range p.re.FindAllStringSubmatchIndex(text, -1) {
			record(p, m)
		}
	}
	for _, p := range patterns {
		all(p)
		if p.kind == Email {
			all(pattern{kind: Domain, re: d.domains})
		}
	}
	out = detectNumbers(text, out)
	sortFindings(out)
	return out
}

// equivPieces are fragments that sit at the edges of what the scopes look
// for: literals with and without a word boundary, case variants, separators
// that end runs, and non-ASCII text.
var equivPieces = []string{
	"sk-", "xsk-", "_sk-", "sk-proj-", "sk-ant-", "AKIA", "aAKIA", "LTAI", "AKID", "ghp_", "gho_", "ghu_", "ghs_", "ghr_",
	"github_pat_", "xoxa-", "xoxb-", "xoxp-", "xoxr-", "xoxs-", "AIza", "glpat-",
	"abcdefghijklmnopqrstuvwxyz", "ABCDEFGHIJKLMNOP", "0123456789", "0123456789abcdef0123456789ABCDEF0123456789",
	"eyJ", "xeyJ", ".eyJ", "eyJhbGciOiJIUzI1NiJ9", ".", "..", "-", "_", "=", "==", "/", "+", "~",
	"bearer", "Bearer", "BEARER", "xbearer", "_bearer", "Bearer  ", "bearer\t", "bearer\n",
	" ", "  ", "\n", "\t", ",", ";", ":", "：", "@", "@@", "://", "user:pa55word@", "https://",
	"password", "Password=", "密码：", "api_key", "secret", "PRIVATE KEY-----", "-----BEGIN RSA PRIVATE KEY-----", "-----END RSA PRIVATE KEY-----",
	"13812345678", "+86 138-1234-5678", "110101199003071233", "11010119900307002x", "6222021234567890128", "6222 0212 3456 7890 128",
	"91350100M000100Y43", "京A12345", "粤B·D12345", "zhang.wei@example.com", "a@b.co", "10.1.2.3", "172.16.0.1", "192.168.1.20", "256.1.1.1",
	"build-07.corp", "db.internal", "X.LAN", "host.intranet", "订单号", "order_id: ", "工单号：",
	"中文", "ſ", "K", "İ", "é", " ", "\xff",
}

func randomEquivText(r *rand.Rand) string {
	var b strings.Builder
	n := 1 + r.Intn(40)
	for i := 0; i < n; i++ {
		b.WriteString(equivPieces[r.Intn(len(equivPieces))])
	}
	return b.String()
}

func TestDetectMatchesReference(t *testing.T) {
	detectors := []*Detector{New(nil), New([]string{"example.internal", "corp"})}
	check := func(text string) {
		t.Helper()
		for _, d := range detectors {
			got, want := d.Detect(text), detectReference(d, text)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("Detect(%q)\n got %v\nwant %v", text, got, want)
			}
		}
	}
	check(benchText(16 << 10))
	if b, err := os.ReadFile("../../../e2e/fixtures/redaction/samples.tsv"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			check(line)
		}
		check(string(b))
	}
	r := rand.New(rand.NewSource(1))
	iters := 4000
	if testing.Short() {
		iters = 500
	}
	for i := 0; i < iters; i++ {
		check(randomEquivText(r))
	}
}

func FuzzDetectMatchesReference(f *testing.F) {
	for _, p := range equivPieces {
		f.Add(p)
	}
	f.Add(benchText(4 << 10))
	d := New(nil)
	f.Fuzz(func(t *testing.T, text string) {
		got, want := d.Detect(text), detectReference(d, text)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Detect(%q)\n got %v\nwant %v", text, got, want)
		}
	})
}
