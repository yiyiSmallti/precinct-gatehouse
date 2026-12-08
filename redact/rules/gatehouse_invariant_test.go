package rules

// 不变量（gatehouse-core）：INV-S1 作用域优化不丢、不增匹配；INV-S2 Normalize 幂等；
// INV-S3 Detect 输出有序且不重叠。清单见 invariants/gatehouse-core.md。

import (
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

// refDetect 与 Detect 完全相同，只是每个模式都在整段文本上跑未锚定的正则
// （scan.go 声称 scope 只是加速，结果应与此逐项相等）。
func refDetect(d *Detector, text string) []Finding {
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
		v := text[s:e]
		if p.edge != nil && !p.edge(text, s, e) {
			return
		}
		if p.check != nil && !p.check(v) {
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
	run := func(p pattern) {
		for _, m := range p.re.FindAllStringSubmatchIndex(text, -1) {
			record(p, m)
		}
	}
	for _, p := range patterns {
		run(p)
		if p.kind == Email {
			run(pattern{kind: Domain, re: d.domains})
		}
	}
	// the number passes (numbers.go) run on the whole text in Detect too
	out = detectNumbers(text, out)
	sortFindings(out)
	return out
}

var scopeFrags = []string{
	"13800138000", "138 0013 8000", "+86 139-0013-9000", "86", "1", "0", "7", "123456", "6214830212345671", "6214 8302 1234 5671",
	"11010519491231002X", "91350100M000100Y43", "x", "X", "@", ".", "-", "_", " ", "  ", "\n", "a.b", "foo@bar.com", "ops@a.corp",
	"db.corp", "srv1.prod.internal", "LOCAL", "intranet", "10.1.2.3", "192.168.0.1", "172.16.5.4", "999.1.1.1",
	"password=hunter22", "PASSWORD: s3cr3t!x", "密码：abcdef1", "api_key=", "Authorization: Bearer abcdefghijklmnopqrstuvwxyz0123",
	"sk-abcdefghijklmnopqrstuvwxyz", "AKIAABCDEFGHIJKLMNOP", "eyJhbGciOiJIUzI1.eyJzdWIiOiIx.abcdefghijk",
	"https://u:pa55word@h.example/x", "-----BEGIN RSA PRIVATE KEY-----\nMIIB\n-----END RSA PRIVATE KEY-----",
	"京A12345", "粤B·D12345", "沪Z", "订单号", "order_id: ", "工单", "ſ", "K", "İ", "Ⱥ", "的", "电话", "😀", "\xff", "ghp_", "AIza",
}

func randScopeText(r *rand.Rand) string {
	var b strings.Builder
	for i := r.Intn(14); i >= 0; i-- {
		b.WriteString(scopeFrags[r.Intn(len(scopeFrags))])
	}
	return b.String()
}

func checkScopeEquiv(t *testing.T, d *Detector, s string) {
	got, want := d.Detect(s), refDetect(d, s)
	if !reflect.DeepEqual(got, want) && !(len(got) == 0 && len(want) == 0) {
		t.Fatalf("INV-S1 scope changed findings for %q:\n scoped %+v\n whole  %+v", s, got, want)
	}
	for i := range got {
		if got[i].Start < 0 || got[i].End > len(s) || got[i].Start >= got[i].End {
			t.Fatalf("INV-S3 bad span %+v in %q", got[i], s)
		}
		if i > 0 && (got[i].Start < got[i-1].Start || got[i].Start < got[i-1].End) {
			t.Fatalf("INV-S3 unsorted or overlapping %+v in %q", got, s)
		}
	}
}

func TestInvScopeEquivalence(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for _, dom := range [][]string{nil, {"example.internal"}, {"Corp", ".lan"}, {"内网"}} {
		d := New(dom)
		for it := 0; it < 20000; it++ {
			checkScopeEquiv(t, d, randScopeText(r))
		}
	}
}

func FuzzInvScopeEquivalence(f *testing.F) {
	for _, s := range scopeFrags {
		f.Add(s)
	}
	f.Add("ops@a.corp 13800138000 password=hunter22 京A12345")
	d := New(nil)
	f.Fuzz(func(t *testing.T, s string) {
		checkScopeEquiv(t, d, s)
	})
}

// INV-S2：Normalize 幂等，且同一类别下规范化相同的两个值得到同一占位符（由 Placeholder 定义直接得到）。
func TestInvNormalizeIdempotent(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	for it := 0; it < 50000; it++ {
		s := randScopeText(r)
		for _, k := range []string{Phone, BankCard, IDCard, USCC, Email, Domain, IP, Secret, "TERM"} {
			n := Normalize(k, s)
			if Normalize(k, n) != n {
				t.Fatalf("Normalize(%s) not idempotent on %q: %q -> %q", k, s, n, Normalize(k, n))
			}
			if utf8.ValidString(s) && !utf8.ValidString(n) {
				t.Fatalf("Normalize(%s) produced invalid UTF-8 from %q", k, s)
			}
		}
	}
}

// INV-S4（已证明，穷举）：LowerSameOffsets 返回 ok 时每个字节偏移不变，即对每个码点
// 小写后的 UTF-8 长度等于原长度——对全部 Unicode 码点穷举检查实现所依赖的前提。
func TestInvLowerSameOffsetsExhaustive(t *testing.T) {
	for r := rune(0); r <= utf8.MaxRune; r++ {
		if r >= 0xD800 && r <= 0xDFFF {
			continue
		}
		s := string(r) + "a"
		l, ok := LowerSameOffsets(s)
		if ok && len(l) != len(s) {
			t.Fatalf("U+%04X: ok but length changed", r)
		}
	}
}
