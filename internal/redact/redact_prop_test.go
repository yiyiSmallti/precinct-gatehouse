package redact

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/yiyiSmallti/precinct-gatehouse/internal/audit"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/oai"
)

// Property tests for redaction fixes. Fix ids refer to docs/property-tests.md.

const (
	propPhone  = "13812345678"
	propEmail  = "alice@example.com"
	propSecret = "hunter2hunter2"
)

var propKey = []byte("prop-user-key")

func mustEngine(t interface {
	Fatalf(string, ...any)
}, cfg config.Redaction, ext ...ExternalDetector) *Engine {
	e, err := New(cfg, ext, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return e
}

// ---------------------------------------------------------------------------
// tool-call arguments (0924490, dcf96e8, 68e55e8)

// jsonVal is a generated JSON document plus the PII it holds.
func genJSON(t *rapid.T, depth int, label string) any {
	kind := rapid.IntRange(0, 9).Draw(t, label+"_kind")
	if depth <= 0 && kind >= 7 {
		kind = 0
	}
	switch kind {
	case 0, 1:
		return rapid.SampledFrom([]string{"hello", "a\"quoted\" word", "路径 /tmp/x", "tab\there", "call " + propPhone + " now", "mail " + propEmail, propPhone, "x<y>&z"}).Draw(t, label+"_str")
	case 2:
		return json.Number(rapid.SampledFrom([]string{"0", "42", "-7", "3.5", propPhone}).Draw(t, label+"_num"))
	case 3:
		return rapid.Bool().Draw(t, label+"_bool")
	case 4:
		return nil
	case 5, 6:
		return rapid.SampledFrom([]string{"ok", "", "中文", propEmail}).Draw(t, label+"_str2")
	case 7, 8:
		n := rapid.IntRange(0, 4).Draw(t, label+"_n")
		m := map[string]any{}
		for i := 0; i < n; i++ {
			k := rapid.SampledFrom([]string{"name", "note", "password", "api_key", "list", "n", "x", "路径"}).Draw(t, fmt.Sprintf("%s_k%d", label, i))
			if k == "password" || k == "api_key" {
				m[k] = propSecret
				continue
			}
			m[k] = genJSON(t, depth-1, fmt.Sprintf("%s_%d", label, i))
		}
		return m
	default:
		n := rapid.IntRange(0, 4).Draw(t, label+"_n")
		a := make([]any, n)
		for i := range a {
			a[i] = genJSON(t, depth-1, fmt.Sprintf("%s_%d", label, i))
		}
		return a
	}
}

// encodeJSON writes v as JSON, optionally writing every digit and '@' inside
// strings as a \u escape (a detector that scans the raw text cannot see them).
func encodeJSON(b *strings.Builder, v any, escape bool) {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		fmt.Fprint(b, x)
	case json.Number:
		b.WriteString(string(x))
	case string:
		var buf strings.Builder
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(x)
		s := strings.TrimSuffix(buf.String(), "\n")
		if escape {
			var e strings.Builder
			for _, r := range s[1 : len(s)-1] {
				if r >= '0' && r <= '9' || r == '@' {
					fmt.Fprintf(&e, `\u%04x`, r)
				} else {
					e.WriteRune(r)
				}
			}
			s = `"` + e.String() + `"`
		}
		b.WriteString(s)
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			kb, _ := json.Marshal(k)
			b.Write(kb)
			b.WriteByte(':')
			encodeJSON(b, x[k], escape)
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			encodeJSON(b, e, escape)
		}
		b.WriteByte(']')
	}
}

// shape returns the JSON structure with leaves erased: object keys and
// array lengths must survive redaction.
func shape(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			out[k] = shape(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = shape(e)
		}
		return out
	}
	return "leaf"
}

func leaves(v any, out *[]string) {
	switch x := v.(type) {
	case map[string]any:
		for _, e := range x {
			leaves(e, out)
		}
	case []any:
		for _, e := range x {
			leaves(e, out)
		}
	case string:
		*out = append(*out, x)
	case json.Number:
		*out = append(*out, x.String())
	}
}

// TestProp_ToolArgumentsRedactedAsJSON: tool-call arguments are redacted
// value by value. Whatever the document looks like, the result is valid JSON
// with the same keys and shape, no PII survives (escaped strings and numbers
// included), and a secret under a "password" key is masked even though the
// value alone is not secret-shaped (B: 0924490 / dcf96e8 / 68e55e8).
func TestProp_ToolArgumentsRedactedAsJSON(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		var terms []string
		if rapid.Bool().Draw(t, "keyPrefixTerm") {
			// a dictionary term spanning the synthetic "key: " prefix (68e55e8)
			terms = []string{"password: " + propSecret[:7]}
		}
		e := mustEngine(t, config.Redaction{Terms: terms})
		doc := map[string]any{"q": genJSON(t, 3, "root")}
		if rapid.Bool().Draw(t, "withPassword") {
			doc["password"] = propSecret
		}
		var b strings.Builder
		encodeJSON(&b, doc, rapid.Bool().Draw(t, "escape"))
		args := b.String()
		req := oai.Object{"messages": []any{map[string]any{"role": "assistant", "content": "", "tool_calls": []any{
			map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": "f", "arguments": args}},
		}}}}
		if _, err := e.Apply(context.Background(), req, ModeMask, propKey, "v"); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		out := req["messages"].([]any)[0].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)["arguments"].(string)
		if !json.Valid([]byte(out)) {
			t.Fatalf("arguments are not valid JSON after redaction:\n in  %s\n out %s", args, out)
		}
		in, _ := oai.DecodeValue([]byte(args))
		got, _ := oai.DecodeValue([]byte(out))
		if fmt.Sprint(shape(in)) != fmt.Sprint(shape(got)) {
			t.Fatalf("JSON shape/keys changed:\n in  %s\n out %s", args, out)
		}
		var ls []string
		leaves(got, &ls)
		for _, l := range ls {
			for _, pii := range []string{propPhone, propEmail, propSecret} {
				if strings.Contains(l, pii) {
					t.Fatalf("%q survived in %q (args %s -> %s)", pii, l, args, out)
				}
			}
		}
	})
}

// ---------------------------------------------------------------------------
// tool parameter schemas (9347339)

func genSchema(t *rapid.T, depth int, label string) (map[string]any, []string) {
	s := map[string]any{"type": rapid.SampledFrom([]string{"object", "string", "integer"}).Draw(t, label+"_type")}
	var names []string
	text := func(l string) any {
		return rapid.SampledFrom([]string{"plain words", "call " + propPhone, "write to " + propEmail}).Draw(t, l)
	}
	for _, k := range []string{"description", "title"} {
		if rapid.Bool().Draw(t, label+"_"+k) {
			s[k] = text(label + "_" + k + "_v")
		}
	}
	for _, k := range []string{"examples", "default", "example"} {
		if rapid.IntRange(0, 3).Draw(t, label+"_"+k) == 0 {
			s[k] = []any{text(label + "_" + k + "_v"), map[string]any{"nested": text(label + "_" + k + "_n")}}
		}
	}
	if depth > 0 && rapid.Bool().Draw(t, label+"_props") {
		props := map[string]any{}
		n := rapid.IntRange(1, 3).Draw(t, label+"_np")
		for i := 0; i < n; i++ {
			name := rapid.SampledFrom([]string{"phone", "email", "user_name", "description", "title", "default"}).Draw(t, fmt.Sprintf("%s_pn%d", label, i))
			sub, subNames := genSchema(t, depth-1, fmt.Sprintf("%s_%d", label, i))
			props[name] = sub
			names = append(names, name)
			names = append(names, subNames...)
		}
		s["properties"] = props
	}
	return s, names
}

// TestProp_ToolSchemaTextRedacted: descriptions, titles, examples and
// defaults inside tool parameter schemas are redacted at any depth, while
// property names and types are left alone (9347339).
func TestProp_ToolSchemaTextRedacted(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		e := mustEngine(t, config.Redaction{})
		schema, _ := genSchema(t, 3, "s")
		before := string(oai.Encode(shape(schema)))
		req := oai.Object{
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
			"tools":    []any{map[string]any{"type": "function", "function": map[string]any{"name": "f", "parameters": schema}}},
		}
		if _, err := e.Apply(context.Background(), req, ModeMask, propKey, "v"); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		enc := string(oai.Encode(schema))
		if strings.Contains(enc, propPhone) || strings.Contains(enc, propEmail) {
			t.Fatalf("PII left in tool schema: %s", enc)
		}
		if after := string(oai.Encode(shape(schema))); after != before {
			t.Fatalf("schema names/structure changed:\n %s\n %s", before, after)
		}
		var types []string
		var walk func(any)
		walk = func(v any) {
			if m, ok := v.(map[string]any); ok {
				if ty, ok := m["type"].(string); ok {
					types = append(types, ty)
				}
				if p, ok := m["properties"].(map[string]any); ok {
					for _, s := range p {
						walk(s)
					}
				}
			}
		}
		walk(schema)
		for _, ty := range types {
			if strings.Contains(ty, "{{") {
				t.Fatalf("type rewritten: %q", ty)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// overlapping findings (0d4e681)

// spanDetector reports fixed findings for any text.
type spanDetector struct {
	name  string
	fs    []Finding
	calls atomic.Int64
	err   error
}

func (d *spanDetector) Name() string { return d.name }
func (d *spanDetector) Detect(_ context.Context, text string) ([]Finding, error) {
	d.calls.Add(1)
	if d.err != nil {
		return nil, d.err
	}
	var out []Finding
	for _, f := range d.fs {
		if f.End <= len(text) {
			out = append(out, f)
		}
	}
	return out, nil
}

var canonicalPH = regexp.MustCompile(`\{\{[A-Z]+(?:_[A-Z]+)*_[a-z2-7]{8}\}\}`)

// TestProp_OverlappingFindingsKeepBlockAndMaskUnion: findings may overlap
// arbitrarily. A request with any blocking finding is refused, and otherwise
// every byte of every masked finding is replaced by a placeholder that
// restores the original text exactly (0d4e681).
func TestProp_OverlappingFindingsKeepBlockAndMaskUnion(t *testing.T) {
	kinds := []string{"AA", "BB", "CC", "DD"}
	rapid.Check(t, func(t *rapid.T) {
		cats := map[string]string{}
		for _, k := range kinds {
			cats[strings.ToLower(k)] = rapid.SampledFrom([]string{"mask", "mask", "warn", "block", "keep"}).Draw(t, "cat_"+k)
		}
		n := rapid.IntRange(8, 40).Draw(t, "len")
		text := rapid.StringOfN(rapid.RuneFrom([]rune("abcdefghijklmnopqrstuvwxyz .")), n, n, n).Draw(t, "text")
		nf := rapid.IntRange(1, 6).Draw(t, "nf")
		var fs []Finding
		for i := 0; i < nf; i++ {
			s := rapid.IntRange(0, n-1).Draw(t, fmt.Sprintf("s%d", i))
			en := rapid.IntRange(s+1, n).Draw(t, fmt.Sprintf("e%d", i))
			fs = append(fs, Finding{Kind: rapid.SampledFrom(kinds).Draw(t, fmt.Sprintf("k%d", i)), Start: s, End: en, Source: "spans"})
		}
		det := &spanDetector{name: "spans", fs: fs}
		e := mustEngine(t, config.Redaction{Categories: cats}, det)
		req := oai.Object{"messages": []any{map[string]any{"role": "user", "content": text}}}
		_, err := e.Apply(context.Background(), req, ModeMask, propKey, "ov")
		wantBlock := false
		for _, f := range fs {
			if cats[strings.ToLower(f.Kind)] == "block" {
				wantBlock = true
			}
		}
		var re *Error
		if wantBlock {
			if !errors.As(err, &re) || re.Status != 400 {
				t.Fatalf("blocking finding dropped: findings %v cats %v err %v", fs, cats, err)
			}
			return
		}
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		out := req["messages"].([]any)[0].(map[string]any)["content"].(string)
		bucket := e.Vault.Bucket("ov")
		masked := make([]bool, n)
		var rebuilt strings.Builder
		pos, last := 0, 0
		for _, ix := range canonicalPH.FindAllStringIndex(out, -1) {
			lit := out[last:ix[0]]
			rebuilt.WriteString(lit)
			pos += len(lit)
			v, ok := bucket.Get(out[ix[0]:ix[1]])
			if !ok {
				t.Fatalf("placeholder %s not in vault", out[ix[0]:ix[1]])
			}
			rebuilt.WriteString(v)
			for i := pos; i < pos+len(v) && i < n; i++ {
				masked[i] = true
			}
			pos += len(v)
			last = ix[1]
		}
		rebuilt.WriteString(out[last:])
		if rebuilt.String() != text {
			t.Fatalf("restoring placeholders does not give the original text:\n text %q\n out  %q", text, out)
		}
		for _, f := range fs {
			if cats[strings.ToLower(f.Kind)] != "mask" {
				continue
			}
			for i := f.Start; i < f.End; i++ {
				if !masked[i] {
					t.Fatalf("byte %d of masked finding %v left in clear: text %q out %q (findings %v cats %v)", i, f, text, out, fs, cats)
				}
			}
		}
	})
}

// ---------------------------------------------------------------------------
// malformed tool_calls (f7bf16e)

// TestProp_MalformedToolCallsRejected: any non-object tool_calls entry is a
// 400 invalid_request, never a panic, wherever it sits in the history; the
// response restore path tolerates them too (f7bf16e).
func TestProp_MalformedToolCallsRejected(t *testing.T) {
	bad := []any{nil, 1.5, "str", true, []any{"x"}, json.Number("3")}
	rapid.Check(t, func(t *rapid.T) {
		e := mustEngine(t, config.Redaction{})
		n := rapid.IntRange(1, 5).Draw(t, "n")
		var tcs []any
		hasBad := false
		for i := 0; i < n; i++ {
			if rapid.Bool().Draw(t, fmt.Sprintf("bad%d", i)) {
				tcs = append(tcs, rapid.SampledFrom(bad).Draw(t, fmt.Sprintf("v%d", i)))
				hasBad = true
			} else {
				tcs = append(tcs, map[string]any{"id": "c", "type": "function", "function": map[string]any{"name": "f", "arguments": `{"a":"` + propPhone + `"}`}})
			}
		}
		msgs := []any{map[string]any{"role": "user", "content": "hi"}, map[string]any{"role": "assistant", "content": "", "tool_calls": tcs}}
		req := oai.Object{"messages": msgs}
		var err error
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("Apply panicked on tool_calls %v: %v", tcs, r)
				}
			}()
			_, err = e.Apply(context.Background(), req, ModeMask, propKey, "m")
		}()
		var re *Error
		if hasBad {
			if !errors.As(err, &re) || re.Status != 400 || re.Code != "invalid_request" {
				t.Fatalf("want 400 invalid_request for %v, got %v", tcs, err)
			}
		} else if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		e.Vault.Bucket("m").Put(Placeholder(propKey, "PHONE", propPhone), propPhone)
		resp := oai.Object{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "x", "tool_calls": tcs}}}}
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("Restore panicked on tool_calls %v: %v", tcs, r)
				}
			}()
			e.Restore(resp, "m", &audit.Redaction{Counts: map[string]int{}})
		}()
	})
}

// ---------------------------------------------------------------------------
// dictionary terms (0924490)

// TestProp_BlankDictionaryTermsIgnored: blank inline terms are ignored; the
// dictionary only reports non-empty spans equal (ASCII case-insensitively)
// to a configured term (0924490: an empty term matched at every offset).
func TestProp_BlankDictionaryTermsIgnored(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		terms := rapid.SliceOfN(rapid.SampledFrom([]string{"", " ", "\t", "  \n", "Acme", "project X", "张三"}), 1, 5).Draw(t, "terms")
		e := mustEngine(t, config.Redaction{Terms: terms})
		for _, term := range e.terms {
			if strings.TrimSpace(term) == "" || term != strings.TrimSpace(term) {
				t.Fatalf("blank or untrimmed dictionary term %q kept from %q", term, terms)
			}
		}
		text := strings.Join(rapid.SliceOfN(rapid.SampledFrom([]string{"acme", "ACME", " ", "Project x", "张三", "hello", "\n"}), 0, 10).Draw(t, "text"), "")
		done := make(chan []Finding, 1)
		go func() {
			fs, _, _ := e.detect(context.Background(), text, &detectRun{degraded: map[string]string{}})
			done <- fs
		}()
		var fs []Finding
		select {
		case fs = <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("dictionary matching did not finish for terms %q text %q", terms, text)
		}
		for _, f := range fs {
			if f.Kind != Term {
				continue
			}
			v := text[f.Start:f.End]
			ok := false
			for _, term := range terms {
				if tt := strings.TrimSpace(term); tt != "" && strings.EqualFold(v, tt) {
					ok = true
				}
			}
			if f.End <= f.Start || !ok {
				t.Fatalf("bad dictionary finding %v (%q) for terms %q", f, v, terms)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// inline base64 images (0417185, 77ea398)

const b64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

// genImageURI returns a data URI whose payload is base64-shaped, may embed a
// phone-number-looking run, and may be wrapped into lines of equal length.
func genImageURI(t *rapid.T) (uri string, payloadLen int) {
	quanta := rapid.IntRange(1, 700).Draw(t, "quanta")
	payload := []byte(rapid.StringOfN(rapid.RuneFrom([]rune(b64Alphabet)), quanta*4, quanta*4, quanta*4).Draw(t, "payload"))
	if quanta*4 > 20 && rapid.Bool().Draw(t, "embedPhone") {
		at := rapid.IntRange(0, quanta*4-len(propPhone)-3).Draw(t, "phoneAt")
		copy(payload[at:], "Q"+propPhone+"Q")
	}
	if rapid.Bool().Draw(t, "padded") {
		payload[len(payload)-1] = '='
	}
	body := string(payload)
	if rapid.Bool().Draw(t, "wrap") {
		line := 4 * rapid.IntRange(1, 30).Draw(t, "lineQuanta")
		brk := rapid.SampledFrom([]string{"\n", "\r\n"}).Draw(t, "brk")
		var b strings.Builder
		for i := 0; i < len(body); i += line {
			if i > 0 {
				b.WriteString(brk)
			}
			b.WriteString(body[i:min(i+line, len(body))])
		}
		body = b.String()
	}
	return "data:image/" + rapid.SampledFrom([]string{"png", "jpeg", "svg+xml"}).Draw(t, "subtype") + ";base64," + body, len(payload)
}

// TestProp_InlineImageSkippedButSurroundingPIIDetected: base64 image payloads
// of 1 KiB or more are never scanned or rewritten, and PII right before or
// after an image (same line, next line, after a space) is still found at its
// exact offsets (0417185, 77ea398).
func TestProp_InlineImageSkippedButSurroundingPIIDetected(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		e := mustEngine(t, config.Redaction{})
		uri, payloadLen := genImageURI(t)
		pre := rapid.SampledFrom([]string{"", "call " + propPhone + " ", "电话" + propPhone + "：", propEmail + "\n"}).Draw(t, "pre")
		sep := rapid.SampledFrom([]string{" ", "\n", "\r\n", "\t", ", ", ")"}).Draw(t, "sep")
		suf := rapid.SampledFrom([]string{propPhone, "phone: " + propPhone, "tel " + propPhone + " end", propEmail, "电话 " + propPhone}).Draw(t, "suf")
		text := pre + uri + sep + suf
		fs, _, err := e.detect(context.Background(), text, &detectRun{degraded: map[string]string{}})
		if err != nil {
			t.Fatal(err)
		}
		imgStart := len(pre)
		imgEnd := imgStart + len(uri)
		found := func(off int, v string) bool {
			for _, f := range fs {
				if f.Start == off && f.End == off+len(v) {
					return true
				}
			}
			return false
		}
		for _, pii := range []string{propPhone, propEmail} {
			if i := strings.Index(pre, pii); i >= 0 && !found(i, pii) {
				t.Fatalf("PII before the image not found at %d: %q (findings %v)", i, text[:min(len(text), 200)], fs)
			}
			if i := strings.Index(suf, pii); i >= 0 && !found(imgEnd+len(sep)+i, pii) {
				t.Fatalf("PII after the image not found (sep %q, suf %q, payload %d): findings %v", sep, suf, payloadLen, fs)
			}
		}
		if payloadLen < inlineImageMin {
			return
		}
		// After a wrap, an unpadded last line is scanned like the text after
		// the image (it cannot be told apart from a base64 word on the next
		// line), so only the payload before it is guaranteed to be skipped.
		skipped := uri
		if i := strings.LastIndexByte(uri, '\n'); i >= 0 && !strings.HasSuffix(uri, "=") {
			skipped = strings.TrimSuffix(uri[:i], "\r")
		}
		skipEnd := imgStart + len(skipped)
		for _, f := range fs {
			if f.Start < skipEnd && f.End > imgStart {
				t.Fatalf("finding %v inside the image payload [%d,%d)", f, imgStart, skipEnd)
			}
		}
		req := oai.Object{"messages": []any{map[string]any{"role": "user", "content": text}}}
		if _, err := e.Apply(context.Background(), req, ModeMask, propKey, "img"); err != nil {
			t.Fatal(err)
		}
		out := req["messages"].([]any)[0].(map[string]any)["content"].(string)
		if !strings.Contains(out, skipped) {
			t.Fatalf("image payload rewritten by redaction")
		}
		rest := strings.Replace(out, skipped, "", 1)
		if len(skipped) == len(uri) && (strings.Contains(rest, propPhone) || strings.Contains(rest, propEmail)) {
			t.Fatalf("PII around the image left unmasked: %q", strings.Replace(out, uri, "<img>", 1))
		}
		if len(skipped) < len(uri) && (strings.Count(rest, propPhone) > strings.Count(uri[len(skipped):], propPhone) || strings.Contains(rest, propEmail)) {
			t.Fatalf("PII around the image left unmasked: %q", strings.Replace(out, skipped, "<img>", 1))
		}
	})
}

// ---------------------------------------------------------------------------
// placeholder restore (#41 d710b1b)

// TestProp_RestoreTextToleratesBraceVariants: a placeholder of this turn is
// restored whether the model kept both braces, wrote one, left them
// unbalanced, dropped them (standing alone), added spaces or changed case;
// look-alikes not in the bucket and bare ones glued into a longer word are
// left untouched (#41).
func TestProp_RestoreTextToleratesBraceVariants(t *testing.T) {
	kinds := []string{"PHONE", "EMAIL", "ID_CARD", "SECRET", "TERM"}
	rapid.Check(t, func(t *rapid.T) {
		bucket := NewVault(time.Hour).Bucket("r")
		type ph struct{ kind, hash, value string }
		var phs []ph
		for i := 0; i < rapid.IntRange(1, 4).Draw(t, "nvals"); i++ {
			kind := rapid.SampledFrom(kinds).Draw(t, fmt.Sprintf("kind%d", i))
			v := fmt.Sprintf("value-%d-%s", i, rapid.StringMatching(`[a-z0-9]{1,6}`).Draw(t, fmt.Sprintf("val%d", i)))
			p := Placeholder(propKey, kind, v)
			bucket.Put(p, v)
			hash := p[len("{{")+len(kind)+1 : len(p)-2]
			phs = append(phs, ph{kind, hash, v})
		}
		var in, want strings.Builder
		for i := 0; i < rapid.IntRange(1, 8).Draw(t, "nseg"); i++ {
			if i > 0 {
				sep := rapid.SampledFrom([]string{" ", ", ", "\n", " | ", ": ", "（", "\""}).Draw(t, fmt.Sprintf("sep%d", i))
				in.WriteString(sep)
				want.WriteString(sep)
			}
			p := phs[rapid.IntRange(0, len(phs)-1).Draw(t, fmt.Sprintf("which%d", i))]
			kind, hash := p.kind, p.hash
			switch rapid.IntRange(0, 2).Draw(t, fmt.Sprintf("case%d", i)) {
			case 1:
				kind = strings.ToLower(kind)
			case 2:
				hash = strings.ToUpper(hash)
			}
			core := kind + "_" + hash
			form := rapid.IntRange(0, 9).Draw(t, fmt.Sprintf("form%d", i))
			switch form {
			case 0:
				in.WriteString("{{" + core + "}}")
			case 1:
				in.WriteString("{" + core + "}")
			case 2:
				in.WriteString("{{" + core + "}")
			case 3:
				in.WriteString("{" + core + "}}")
			case 4:
				in.WriteString("{{ " + core + " }}")
			case 5:
				in.WriteString(core)
			}
			if form <= 5 {
				want.WriteString(p.value)
				continue
			}
			var s string
			switch form {
			case 6: // look-alike whose hash is not in the bucket (has a 1, never base32)
				s = "{{" + p.kind + "_ab1" + p.hash[3:] + "}}"
			case 7: // a different hash of valid base32 letters
				s = "{" + p.kind + "_" + strings.Repeat("z", 8) + "}"
			case 8: // bare, glued to a following word character
				s = core + "x"
			default: // bare, glued to a preceding word character
				s = "x" + core
			}
			in.WriteString(s)
			want.WriteString(s)
		}
		got, _ := RestoreText(in.String(), bucket, nil)
		if got != want.String() {
			t.Fatalf("RestoreText(%q):\n got  %q\n want %q", in.String(), got, want.String())
		}
	})
}

// TestProp_AddHintOnceAtEndOfFirstSystemMessage: the placeholder hint is
// appended once, to the end of the first system/developer message (so a
// cached prefix still matches), or added as a new first message (#41).
func TestProp_AddHintOnceAtEndOfFirstSystemMessage(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		msgs := []any{}
		for i := 0; i < rapid.IntRange(0, 5).Draw(t, "n"); i++ {
			role := rapid.SampledFrom([]string{"system", "developer", "user", "assistant"}).Draw(t, fmt.Sprintf("role%d", i))
			var content any = fmt.Sprintf("m%d\n", i)
			if rapid.Bool().Draw(t, fmt.Sprintf("parts%d", i)) {
				content = []any{map[string]any{"type": "text", "text": fmt.Sprintf("p%d", i)}}
			}
			msgs = append(msgs, map[string]any{"role": role, "content": content})
		}
		before := string(oai.Encode(msgs))
		req := oai.Object{"messages": oai.Clone(msgs)}
		times := rapid.IntRange(1, 3).Draw(t, "times")
		for i := 0; i < times; i++ {
			AddHint(req)
		}
		enc := string(oai.Encode(req["messages"]))
		if c := strings.Count(enc, Hint); c != 1 {
			t.Fatalf("hint appears %d times after %d calls: %s", c, times, enc)
		}
		out := req["messages"].([]any)
		first := -1
		for i, m := range msgs {
			if r := m.(map[string]any)["role"]; r == "system" || r == "developer" {
				first = i
				break
			}
		}
		if first < 0 {
			if len(out) != len(msgs)+1 || out[0].(map[string]any)["role"] != "system" || string(oai.Encode(out[1:])) != before {
				t.Fatalf("without a system message the hint must be a new first system message: %s", enc)
			}
			return
		}
		if len(out) != len(msgs) {
			t.Fatalf("message count changed: %s", enc)
		}
		for i := range msgs {
			if i == first {
				continue
			}
			if string(oai.Encode(out[i])) != string(oai.Encode(msgs[i])) {
				t.Fatalf("message %d changed: %s", i, enc)
			}
		}
		orig := msgs[first].(map[string]any)["content"]
		switch c := out[first].(map[string]any)["content"].(type) {
		case string:
			if !strings.HasPrefix(c, strings.TrimRight(orig.(string), "\n")) || !strings.HasSuffix(c, Hint) {
				t.Fatalf("hint not appended at the end of %q: %q", orig, c)
			}
		case []any:
			if last := c[len(c)-1].(map[string]any); last["text"] != Hint || len(c) != len(orig.([]any))+1 {
				t.Fatalf("hint part not appended: %v", c)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// detector sources (fa5b199)

// TestProp_RulesOnlyDetectorWaitedForOncePerRequest: a rules_only detector
// that fails is called at most once per client request, however many texts
// and Apply calls (classifier, failover candidates) the request has, and
// every report of the request carries the alert (fa5b199).
func TestProp_RulesOnlyDetectorWaitedForOncePerRequest(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		det := &spanDetector{name: "ner", err: errors.New("deadline exceeded")}
		e := mustEngine(t, config.Redaction{Sources: map[string]config.RedactionSource{"ner": {OnError: OnErrorRulesOnly}}}, det)
		ctx := WithRequestScope(context.Background())
		calls := rapid.IntRange(1, 5).Draw(t, "applies")
		for i := 0; i < calls; i++ {
			var msgs []any
			for j := 0; j < rapid.IntRange(1, 4).Draw(t, fmt.Sprintf("msgs%d", i)); j++ {
				msgs = append(msgs, map[string]any{"role": "user", "content": fmt.Sprintf("text %d %d", i, j)})
			}
			mode := rapid.SampledFrom([]string{ModeMask, ModeAudit, ModeOff}).Draw(t, fmt.Sprintf("mode%d", i))
			res, err := e.Apply(ctx, oai.Object{"messages": msgs}, mode, propKey, "d")
			if err != nil {
				t.Fatalf("Apply %d: %v", i, err)
			}
			if det.calls.Load() > 0 && !strings.Contains(strings.Join(res.Report.Alerts, "\n"), "detector ner") {
				t.Fatalf("report %d lacks the degradation alert: %v", i, res.Report.Alerts)
			}
		}
		if c := det.calls.Load(); c > 1 {
			t.Fatalf("failed rules_only detector called %d times in one request", c)
		}
	})
}

// TestProp_SourcesNeverApplyToBuiltinFindings: redaction.sources settings
// only tune plugin findings; whatever is configured under the names "rules"
// or "dictionary", a rule-detected secret under a block policy still blocks
// (fa5b199: a plugin's max_action must not downgrade built-in blocking).
func TestProp_SourcesNeverApplyToBuiltinFindings(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		src := map[string]config.RedactionSource{}
		for _, name := range []string{SourceRules, SourceDictionary, "ner"} {
			if rapid.Bool().Draw(t, "has_"+name) {
				src[name] = config.RedactionSource{
					MaxAction:     rapid.SampledFrom([]string{"", "audit", "warn", "mask"}).Draw(t, "max_"+name),
					MinConfidence: map[string]float64{"default": rapid.Float64Range(0, 1).Draw(t, "min_"+name)},
				}
			}
		}
		var terms []string
		text := "password=" + propSecret
		if rapid.Bool().Draw(t, "term") {
			terms = []string{"Secret Project"}
			text += " Secret Project"
		}
		e := mustEngine(t, config.Redaction{Categories: map[string]string{"secret": "block", "term": "block"}, Terms: terms, Sources: src})
		_, err := e.Apply(context.Background(), oai.Object{"messages": []any{map[string]any{"role": "user", "content": text}}}, ModeMask, propKey, "s")
		var re *Error
		if !errors.As(err, &re) || re.Status != 400 {
			t.Fatalf("built-in blocking finding downgraded by sources %v: err %v", src, err)
		}
	})
}

// TestInlineImageThenCardOnNextLine: a card number on the line after a
// wrapped image whose last line is unpadded is still found (found by
// TestProp_DataImageSpansNeverSwallowNextLine: it joined the image's span).
func TestInlineImageThenCardOnNextLine(t *testing.T) {
	e := mustEngine(t, config.Redaction{})
	payload := base64.StdEncoding.EncodeToString(make([]byte, 1140))
	var b strings.Builder
	for i := 0; i < len(payload); i += 76 {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(payload[i:min(i+76, len(payload))])
	}
	text := "银行卡号如下 data:image/png;base64," + b.String() + "\n4111111111111111"
	fs, _, err := e.detect(context.Background(), text, &detectRun{degraded: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	at := strings.LastIndex(text, "4111111111111111")
	for _, f := range fs {
		if f.Start == at && f.End == at+16 {
			return
		}
	}
	t.Fatalf("card number after the image not found: %v", fs)
}
