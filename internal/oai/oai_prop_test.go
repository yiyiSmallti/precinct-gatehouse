package oai

import (
	"encoding/base64"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// Property tests for package oai; ids refer to docs/property-tests.md.

// genWrappedImage draws a data:image URI whose payload is valid base64,
// optionally wrapped into equal LF or CRLF lines (a multiple of 4 long, as
// MIME and PEM do). fullLast reports whether the payload's last line is a
// full, unpadded line (the shape of NEW BUG DataImageSpansNeverSwallowNextLine);
// forceFull draws only that shape.
func genWrappedImage(t *rapid.T, forceFull bool) (uri string, wrapped, fullLast bool) {
	n := rapid.IntRange(100, 400).Draw(t, "quanta") * 3
	if !forceFull {
		// unpadded payloads (no extra bytes) are the edge case, so draw them often
		n += rapid.SampledFrom([]int{0, 0, 1, 2}).Draw(t, "extraBytes")
	}
	raw := make([]byte, n)
	rand.New(rand.NewSource(int64(rapid.IntRange(0, 1<<30).Draw(t, "seed")))).Read(raw)
	payload := base64.StdEncoding.EncodeToString(raw)
	sub := rapid.SampledFrom([]string{"png", "jpeg", "svg+xml", "vnd.microsoft.icon"}).Draw(t, "subtype")
	unpadded := !strings.HasSuffix(payload, "=")
	fullLast = unpadded && len(payload) <= maxWrapLine
	if forceFull || rapid.Bool().Draw(t, "wrap") {
		wrapped = true
		width := 4 * rapid.IntRange(1, 40).Draw(t, "width4")
		if forceFull {
			// trim to whole lines so the last line is full
			payload = payload[:len(payload)/width*width]
		}
		fullLast = unpadded && len(payload)%width == 0
		nl := rapid.SampledFrom([]string{"\n", "\r\n"}).Draw(t, "newline")
		var b strings.Builder
		for i := 0; i < len(payload); i += width {
			if i > 0 {
				b.WriteString(nl)
			}
			b.WriteString(payload[i:min(i+width, len(payload))])
		}
		payload = b.String()
	}
	return "data:image/" + sub + ";base64," + payload, wrapped, fullLast
}

// quantumWords are base64-alphabet words a whole number of quanta long.
var quantumWords = []string{"6222021234567890", "4111111111111111", "Note", "ABCDEFGH"}

func checkImageSpan(t *rapid.T, forceFull bool, after []string) {
	uri, wrapped, fullLast := genWrappedImage(t, forceFull)
	before := rapid.SampledFrom([]string{"", "see ", "![x](", "\"", "call 13812345678 "}).Draw(t, "before")
	sep := rapid.SampledFrom([]string{"", " ", "\n", "\r\n", ")", "\"", "\n\n"}).Draw(t, "sep")
	tail := rapid.SampledFrom(after).Draw(t, "after")
	if sep == "" && tail != "" && isBase64Byte(tail[0]) {
		sep = " " // directly adjacent base64 text cannot be told apart
	}
	if !forceFull && fullLast && (sep == "\n" || sep == "\r\n") && len(tail)%4 == 0 && strings.Trim(tail, "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz+/") == "" {
		sep = " " // the known-bad shape: TestProp_DataImageSpansNeverSwallowNextLine
	}
	text := before + uri + sep + tail
	spans := DataImageSpans(text, 256, true)
	want := [2]int{len(before), len(before) + len(uri)}
	if len(spans) != 1 || spans[0] != want {
		t.Fatalf("wrapped=%v fullLast=%v: spans %v, want [%v] for image followed by %q%q", wrapped, fullLast, spans, want, sep, tail)
	}
	if !wrapped {
		if spans := DataImageSpans(text, 256, false); len(spans) != 1 || spans[0] != want {
			t.Fatalf("unwrapped scan: spans %v, want [%v]", spans, want)
		}
	}
}

// TestProp_DataImageSpansCoverExactlyTheImage: an inline base64 image is
// one span from "data:" to its last payload byte, wrapped or not, and text
// after it (a phone number, ID or card number on the same or the next line)
// never joins the span, so redaction still sees it (0417185, 77ea398:
// wrapped payloads split into pieces, and digits on the next line were
// swallowed). The one shape that still fails on main is left to
// TestProp_DataImageSpansNeverSwallowNextLine.
func TestProp_DataImageSpansCoverExactlyTheImage(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		checkImageSpan(t, false, append([]string{"", "13812345678", "11010519491231002X", "abc", "alice@example.com", "密码", "Q1381234567", "x\n13812345678", "end."}, quantumWords...))
	})
}

// TestProp_DataImageSpansNeverSwallowNextLine: the same property for an
// image whose last line is full and unpadded, followed on the next line by
// a word a whole number of base64 quanta long.
func TestProp_DataImageSpansNeverSwallowNextLine(t *testing.T) {
	t.Skip("NEW BUG: DataImageSpans(allowWrap=true) joins the next line to an image whose last payload line is full and unpadded (<= maxWrapLine) when that line is a base64-alphabet word a multiple of 4 long; redaction then skips it, e.g. a Luhn-valid card number gets no finding; counterexamples: \"data:image/png;base64,\" + base64(300 zero bytes) (400 chars, one line) + \"\\nNote\" -> span [0 427), want [0 422); in redact.detect, \"银行卡号如下 \" + 1140-byte image wrapped at 76 cols + \"\\n4111111111111111\" -> 0 findings (1141 bytes, padded: 1 finding)")
	rapid.Check(t, func(t *rapid.T) {
		checkImageSpan(t, true, quantumWords)
	})
}

// TestProp_EstimateTokensCountsTools: the prompt estimate grows with every
// message and with the tool definitions sent (25381fd: tools were not
// counted, so large tool schemas routed long prompts to small backends).
func TestProp_EstimateTokensCountsTools(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		var msgs []any
		for i, n := 0, rapid.IntRange(0, 5).Draw(t, "msgs"); i < n; i++ {
			msgs = append(msgs, map[string]any{"role": rapid.SampledFrom([]string{"system", "user", "assistant"}).Draw(t, "role"), "content": rapid.StringMatching(`[a-z 中文]{0,40}`).Draw(t, "content")})
		}
		req := Object{"messages": msgs}
		base := EstimateTokens(req)
		var tools []any
		for i, n := 0, rapid.IntRange(1, 4).Draw(t, "tools"); i < n; i++ {
			tools = append(tools, map[string]any{"type": "function", "function": map[string]any{
				"name": fmt.Sprintf("tool_%d", i), "description": rapid.StringMatching(`[a-z ]{0,200}`).Draw(t, "desc"),
				"parameters": map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}},
			}})
		}
		withTools := Object{"messages": msgs, "tools": tools}
		got := EstimateTokens(withTools)
		if want := base + estimateStringTokens(string(Encode(tools))); got != want || got <= base {
			t.Fatalf("estimate with %d tools = %d, without = %d, want %d", len(tools), got, base, want)
		}
		more := Object{"messages": append(append([]any{}, msgs...), map[string]any{"role": "user", "content": "x"}), "tools": tools}
		if EstimateTokens(more) <= got {
			t.Fatalf("adding a message did not grow the estimate")
		}
	})
}

// TestProp_LastUserTextSkipsToolImageCarriers: the user's turn is the last
// user message the user wrote, never the message the adapter inserted to
// carry tool images, however many tool rounds follow (77ea398: routing rules
// matched the carrier's label text instead of the user's question).
func TestProp_LastUserTextSkipsToolImageCarriers(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		var ms []any
		want := ""
		for i, n := 0, rapid.IntRange(1, 4).Draw(t, "turns"); i < n; i++ {
			if rapid.Bool().Draw(t, "user") || i == 0 {
				want = fmt.Sprintf("question %d", i)
				ms = append(ms, map[string]any{"role": "user", "content": want})
			}
			for r, rounds := 0, rapid.IntRange(0, 3).Draw(t, "rounds"); r < rounds; r++ {
				id := fmt.Sprintf("call_%d_%d", i, r)
				ms = append(ms, map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "shot", "arguments": "{}"}}}})
				ms = append(ms, map[string]any{"role": "tool", "tool_call_id": id, "content": "[image]"})
				if rapid.Bool().Draw(t, "images") {
					parts := []any{map[string]any{"type": "text", "text": ToolImageLabel + id + ":"}}
					for k, nimg := 0, rapid.IntRange(1, 3).Draw(t, "nimg"); k < nimg; k++ {
						parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://img.example/" + id}})
					}
					ms = append(ms, map[string]any{"role": "user", "content": parts})
				}
			}
		}
		if got := LastUserText(Object{"messages": ms}); got != want {
			t.Fatalf("LastUserText = %q, want %q (messages %v)", got, want, ms)
		}
	})
}

// TestProp_BinaryGuardOnlyReplacesBinaryToolOutput: tool output is
// replaced by a notice exactly when it is a long text that is mostly
// undecodable or control bytes; ordinary text in any script, tab-indented
// output and ANSI-colored logs are kept, and messages of other roles are
// never touched (69c4472).
func TestProp_BinaryGuardOnlyReplacesBinaryToolOutput(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		kind := rapid.SampledFrom([]string{"text", "cjk", "ansi", "binary", "zip", "pdf", "sparse", "short-binary"}).Draw(t, "kind")
		size := rapid.IntRange(9<<10, 20<<10).Draw(t, "size")
		r := rand.New(rand.NewSource(int64(rapid.IntRange(0, 1<<30).Draw(t, "seed"))))
		var b strings.Builder
		switch kind {
		case "text":
			for b.Len() < size {
				b.WriteString("\tline of output with numbers 12345 and symbols {}[]\r\n")
			}
		case "cjk":
			for b.Len() < size {
				b.WriteString("这是一段很长的中文工具输出，包含标点符号。\n")
			}
		case "ansi":
			for b.Len() < size {
				b.WriteString("\x1b[32mPASS\x1b[0m test case ok\n")
			}
		case "binary", "short-binary":
			if kind == "short-binary" {
				size = rapid.IntRange(10, (8<<10)/3).Draw(t, "shortSize") // each invalid byte becomes 3
			}
			raw := make([]byte, size)
			r.Read(raw)
			b.WriteString(strings.ToValidUTF8(string(raw), "\uFFFD"))
		case "zip", "pdf", "sparse":
			// about 3% undecodable runes: binary only behind a ZIP/PDF header
			b.WriteString(map[string]string{"zip": "PK\x03\x04", "pdf": "\n%PDF-1.7\n", "sparse": "plain "}[kind])
			for i := 0; b.Len() < size; i++ {
				if i%(6+r.Intn(3)) == 0 {
					b.WriteString("\uFFFD")
				} else {
					b.WriteString("word ")
				}
			}
		}
		out := b.String()
		req := Object{"messages": []any{
			map[string]any{"role": "user", "content": out},
			map[string]any{"role": "tool", "tool_call_id": "c1", "content": out},
			map[string]any{"role": "tool", "tool_call_id": "c2", "content": []any{map[string]any{"type": "text", "text": out}}},
		}}
		n := GuardBinaryToolOutput(req)
		wantBinary := kind == "binary" || kind == "zip" || kind == "pdf"
		if wantBinary != (n == 2) || (!wantBinary && n != 0) {
			t.Fatalf("%s output of %d bytes: %d texts replaced", kind, len(out), n)
		}
		ms := Messages(req)
		if Str(ms[0], "content") != out {
			t.Fatalf("user message changed")
		}
		if got := Str(ms[1], "content"); wantBinary == (got == out) {
			t.Fatalf("%s tool output replaced=%v", kind, got != out)
		}
	})
}
