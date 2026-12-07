package rules

import (
	"reflect"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"pgregory.net/rapid"
)

// Property tests for the scoped rule scan (perf 76a1a41) and the per-character
// lower-casing width check (fix 5228183). See docs/property-tests.md.

// textPieces are fragments that exercise every scope: literals of the secret
// patterns, digit runs, e-mail and IP shapes, plate starts, key/value
// keywords, and characters whose lower case changes width (İ shrinks, Ⱥ
// grows) or folds through non-ASCII (ſ, K).
var textPieces = []string{
	"hello", "World", " ", "\n", ", ", "：", "=", ": ", "\"", "'",
	"İ", "Ⱥ", "ſ", "K", "Σ", "ẞ", "中文", "京A", "京AB1234", "粤B·12345",
	"password", "PASSWORD", "Passwd", "pwd", "api_key", "Access-Key", "secret", "client_secret", "密码", "口令", "密钥",
	"hunter2hunter2", "s3cr3t-value", "abcDEF123456",
	"13812345678", "+86 138 1234 5678", "11010519491231002X", "4111111111111111", "6222 0212 3456 7890 128",
	"91350100M000100Y43", "订单号", "order_id: ",
	"alice@example.com", "Bob.Smith+x@Corp.Example.org", "@",
	"10.1.2.3", "192.168.0.1", "172.16.5.4", "8.8.8.8",
	"db.corp", "api.example.internal", "HOST.LAN",
	"Bearer ", "bearer abcdefghijklmnopqrstuvwxyz012345", "sk-abcdefghijklmnopqrstuvwx", "AKIA0123456789ABCDEF",
	"eyJhbGciOiJIUzI1.eyJzdWIiOiIxMjM0.abcdefghijk", "https://user:pa55word@host/x",
}

// hotPieces are drawn as often as all textPieces together: whole key/value
// secrets and the width-changing letters around them.
var hotPieces = []string{"İ", "Ⱥ", "password=hunter2hunter2", "api_key: abcDEF123456", "密码：s3cr3t-value ", "Bearer abcdefghijklmnopqrstuvwxyz0123", " "}

func genText(t *rapid.T) string {
	piece := rapid.OneOf(rapid.SampledFrom(textPieces), rapid.SampledFrom(hotPieces))
	parts := rapid.SliceOfN(piece, 0, 24).Draw(t, "parts")
	return strings.Join(parts, "")
}

// detectWholeText is the oracle: the same pack with every pattern run over the
// whole text (what Detect did before scopes were introduced).
func detectWholeText(d *Detector, text string) []Finding {
	saved := patterns
	defer func() { patterns = saved }()
	whole := make([]pattern, len(saved))
	for i, p := range saved {
		p.scope = nil
		whole[i] = p
	}
	patterns = whole
	// (the internal-domain pattern is scoped inside Detect itself and stays
	// scoped in the oracle)
	return d.Detect(text)
}

// TestProp_ScopedScanMatchesWholeText: a scope may narrow where a regexp runs
// but must never drop or move a match. With lower-casing that shifts byte
// offsets (İ/Ⱥ in the text), the key/value scan used to look for keywords at
// shifted offsets and miss secrets (5228183).
func TestProp_ScopedScanMatchesWholeText(t *testing.T) {
	d := New(nil)
	rapid.Check(t, func(t *rapid.T) {
		text := genText(t)
		got := d.Detect(text)
		want := detectWholeText(d, text)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("scoped findings differ from whole-text findings for %q:\n got  %v\n want %v", text, got, want)
		}
	})
}

// TestProp_LowerSameOffsetsKeepsEveryOffset: when LowerSameOffsets reports
// ok, every character boundary of the result is the same byte offset as in
// the input and each character is the lower case of the input character
// (5228183: equal total length is not enough).
func TestProp_LowerSameOffsetsKeepsEveryOffset(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := genText(t)
		if rapid.Bool().Draw(t, "invalidByte") {
			i := rapid.IntRange(0, len(s)).Draw(t, "at")
			s = s[:i] + "\xff" + s[i:]
		}
		lower, ok := LowerSameOffsets(s)
		if !ok {
			// it may only refuse when some character really changes width
			changes := false
			for _, r := range s {
				if r != utf8.RuneError && utf8.RuneLen(unicode.ToLower(r)) != utf8.RuneLen(r) {
					changes = true
				}
			}
			if !changes {
				t.Fatalf("refused %q although no character changes width", s)
			}
			return
		}
		if len(lower) != len(s) {
			t.Fatalf("length changed: %q -> %q", s, lower)
		}
		for i := 0; i < len(s); {
			r, n := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && n == 1 {
				if lower[i] != s[i] {
					t.Fatalf("invalid byte at %d not copied", i)
				}
				i++
				continue
			}
			lr, ln := utf8.DecodeRuneInString(lower[i:])
			if ln != n || lr != unicode.ToLower(r) {
				t.Fatalf("offset %d: %q lowered to %q (%d bytes, want %d) in %q", i, r, lr, ln, n, s)
			}
			i += n
		}
	})
}
